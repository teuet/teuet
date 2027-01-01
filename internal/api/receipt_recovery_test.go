package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

type receiptVerifier func(context.Context, plugin.VerifyRequest) (plugin.VerifyResult, error)

func (verify receiptVerifier) Verify(ctx context.Context, req plugin.VerifyRequest) (plugin.VerifyResult, error) {
	return verify(ctx, req)
}

func TestFinishedReceiptSurvivesServerOutage(t *testing.T) {
	for _, outage := range []string{"presign", "upload", "receipt"} {
		t.Run(outage, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
			defer cancel()
			root := t.TempDir()
			evidence, hash := cas.Envelope(domain.ArtifactAcceptanceReceipt, 1, []byte(`{"stdout":"check passed"}`))
			if err := os.WriteFile(filepath.Join(root, string(hash)), evidence, 0o600); err != nil {
				t.Fatal(err)
			}
			artifact := domain.Artifact{
				SHA256: hash, CASRef: "cas:sha256:" + string(hash), Size: int64(len(evidence)),
				Type: domain.ArtifactAcceptanceReceipt, SchemaVer: 1, SecretScan: domain.ScanClean,
			}
			delivery := domain.SHA256Hex([]byte("delivery under test"))
			dossier := domain.ID("dossier")
			run := domain.Run{ID: "verifier", DossierID: &dossier, Role: domain.RunVerifier, LeaseEpoch: 3}
			var verifies int
			verifier := receiptVerifier(func(context.Context, plugin.VerifyRequest) (plugin.VerifyResult, error) {
				verifies++
				return plugin.VerifyResult{Result: domain.VerificationPass, Evidence: []domain.Artifact{artifact}}, nil
			})

			var mu sync.Mutex
			attempts := map[string]int{}
			var firstReceipt []byte
			var uploaded bool
			receiptPending := make(chan struct{})
			renewed := make(chan struct{})
			var markPending, markRenewed sync.Once
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				step := map[string]string{"/api/v1/cas/presign": "presign", "/upload": "upload", "/node/receipt": "receipt"}[r.URL.Path]
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				attempts[step]++
				attempt := attempts[step]
				mu.Unlock()
				switch r.URL.Path {
				case "/api/v1/health":
					version := domain.ReadContractVersion
					select {
					case <-receiptPending:
						if outage == "receipt" {
							version++
						}
					default:
					}
					writeJSON(w, r, http.StatusOK, HealthStatus{OK: true, ContractVersion: version})
				case "/node/repositories":
					writeJSON(w, r, http.StatusOK, rpcEnvelope{Result: json.RawMessage(`[]`)})
				case "/node/pull-lease":
					brief := fmt.Sprintf(`{"checks":[{"id":"probe"}],"delivery_sha256":%q}`, delivery)
					result, err := json.Marshal(kernel.PullLeaseResult{Leased: true, Run: &run, Brief: brief})
					if err != nil {
						t.Error(err)
						break
					}
					writeJSON(w, r, http.StatusOK, rpcEnvelope{Result: result})
				case "/node/heartbeat":
					var heartbeat kernel.HeartbeatRequest
					if err := json.Unmarshal(body, &heartbeat); err != nil {
						t.Error(err)
						break
					}
					select {
					case <-receiptPending:
						if slices.ContainsFunc(heartbeat.Leases, func(lease domain.LeaseHeartbeat) bool {
							return lease.RunID == run.ID && lease.LeaseEpoch == run.LeaseEpoch
						}) {
							markRenewed.Do(func() { close(renewed) })
						}
					default:
					}
					writeJSON(w, r, http.StatusOK, rpcEnvelope{Result: json.RawMessage(`{}`)})
				case "/node/live-messages":
					writeJSON(w, r, http.StatusOK, rpcEnvelope{Result: json.RawMessage(`{}`)})
				case "/api/v1/cas/presign":
					if outage == step && attempt <= 2 {
						if attempt == 1 {
							writeError(w, r, errUnavailable)
						} else {
							w.WriteHeader(http.StatusTooManyRequests)
						}
						return
					}
					signed := cas.PresignedURL{URL: "http://" + r.Host + "/upload"}
					if outage == step && attempt == 3 {
						// The upload server accepts this address despite the node's clock being ahead.
						signed.ExpiresAt = time.Now().Add(-time.Minute)
					}
					writeJSON(w, r, http.StatusOK, signed)
				case "/upload":
					if !bytes.Equal(body, evidence) {
						t.Errorf("PUT body = %q, want %q", body, evidence)
					}
					if outage == step && attempt <= 2 {
						w.WriteHeader(http.StatusBadGateway)
						return
					}
					mu.Lock()
					uploaded = true
					mu.Unlock()
					w.WriteHeader(http.StatusNoContent)
				case "/node/receipt":
					var receipt kernel.RunReceipt
					if err := json.Unmarshal(body, &receipt); err != nil {
						t.Error(err)
						break
					}
					mu.Lock()
					if attempt == 1 {
						firstReceipt = body
					}
					sameReceipt := bytes.Equal(firstReceipt, body)
					ready := uploaded
					mu.Unlock()
					if !ready || !sameReceipt || receipt.Outcome != domain.RunSucceeded ||
						receipt.LeaseEpoch != run.LeaseEpoch || len(receipt.Artifacts) != 1 || receipt.Artifacts[0].SHA256 != hash ||
						len(receipt.Probes) != 1 || receipt.Probes[0].Result != domain.VerificationPass ||
						receipt.Probes[0].DeliverySHA256 != delivery || receipt.Probes[0].EvidenceSHA256 != hash {
						t.Errorf("receipt lost or changed finished evidence: %+v", receipt)
						break
					}
					markPending.Do(func() { close(receiptPending) })
					if outage == step && attempt <= 2 {
						writeError(w, r, errUnavailable)
						return
					}
					select {
					case <-renewed:
						writeJSON(w, r, http.StatusOK, rpcEnvelope{Result: json.RawMessage(`{}`)})
					case <-r.Context().Done():
					}
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			client, err := NewClient(ClientConfig{BaseURL: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.RepositoryIDs(ctx); err != nil {
				t.Fatal(err)
			}
			node := nodeagent.New(nodeagent.Config{NodeID: "node", CASRoot: root, HeartbeatInterval: 10 * time.Millisecond},
				client, nil, nil, nil, verifier, nil)
			if worked, err := node.RunOnce(ctx); !worked || err != nil {
				t.Fatalf("RunOnce = %v, %v", worked, err)
			}
			if outage == "receipt" {
				if _, err := client.RepositoryIDs(ctx); !errors.Is(err, ErrViewContractMismatch) {
					t.Fatalf("startup check after the server upgrade = %v, want version mismatch", err)
				}
			}
			const want = 3
			mu.Lock()
			got := attempts[outage]
			mu.Unlock()
			if verifies != 1 || got != want {
				t.Fatalf("check ran %d times, %s attempted %d times, want 1 check and %d attempts", verifies, outage, got, want)
			}
		})
	}
}
