package nodeagent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

type presignFunc func(context.Context, domain.Hash, int64) (cas.PresignedURL, error)

func (f presignFunc) PresignCASUpload(ctx context.Context, hash domain.Hash, size int64) (cas.PresignedURL, error) {
	return f(ctx, hash, size)
}

type uploadKernelClient struct {
	*fakeKernelClient
	CASPresigner
}

func testCASScan(body []byte) ([]byte, domain.SecretScan) {
	if bytes.Contains(body, []byte("-----BEGIN PRIVATE KEY-----")) {
		return nil, domain.ScanBlocked
	}
	redacted, count := domain.RedactText(string(body))
	if count > 0 {
		return []byte(redacted), domain.ScanRedacted
	}
	return body, domain.ScanClean
}

func stageTestArtifact(t *testing.T, root string, kind domain.ArtifactType, content []byte) domain.Artifact {
	t.Helper()
	hash := fmt.Sprintf("%x", sha256.Sum256(content))
	if err := os.WriteFile(filepath.Join(root, hash), content, 0o600); err != nil {
		t.Fatal(err)
	}
	return domain.Artifact{
		SHA256: domain.Hash(hash), CASRef: "cas:sha256:" + hash, Size: int64(len(content)),
		Type: kind, SchemaVer: 1, RetentionClass: "evidence", SecretScan: domain.ScanClean,
	}
}

func TestPrepareUploadRejectsUnsafeStaging(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
		draft   bool
		mutate  func(*domain.Artifact)
		want    error
	}{
		{name: "malformed address", mutate: func(a *domain.Artifact) { a.SHA256 = "../file" }, want: cas.ErrInvalidRef},
		{name: "wrong size", mutate: func(a *domain.Artifact) { a.Size++ }, want: cas.ErrDigestMismatch},
		{name: "false redaction", mutate: func(a *domain.Artifact) { a.SecretScan = domain.ScanRedacted }, want: cas.ErrInvalidRef},
		{name: "changed digest", content: "original", want: cas.ErrDigestMismatch},
		{name: "immutable credential", content: "Bearer sample-token", want: cas.ErrSecretBlocked},
		{name: "private key header", content: "-----BEGIN PRIVATE KEY-----", draft: true, want: cas.ErrSecretBlocked},
		{name: "redaction breaks JSON", content: `{"stdout":"password=sample-password"}`, draft: true, want: cas.ErrSecretBlocked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			content, _ := cas.Envelope(domain.ArtifactLog, 1, []byte(tc.content))
			art := stageTestArtifact(t, root, domain.ArtifactLog, content)
			if tc.mutate != nil {
				tc.mutate(&art)
			}
			if tc.name == "changed digest" {
				content[len(content)-1] ^= 1
				if err := os.WriteFile(filepath.Join(root, string(art.SHA256)), content, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if _, _, err := prepareUpload(t.Context(), root, art, testCASScan, tc.draft); !errors.Is(err, tc.want) {
				t.Fatalf("prepareUpload = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestRemoteWorkerUploadsDeliveryBeforeReceipt(t *testing.T) {
	casRoot := t.TempDir()
	repos := map[domain.ID]string{"first": testRepository(t), "second": testRepository(t)}
	run := domain.Run{ID: "worker", DossierID: ptr(domain.ID("dossier")), Role: domain.RunWorker, Runtime: "fake", LeaseEpoch: 3}
	client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
		Leased: true, Run: &run, PathClaims: []domain.PathClaim{{RepoID: "first"}, {RepoID: "second"}},
	}}}
	uploaded := make(chan domain.Hash, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		hash := fmt.Sprintf("%x", sha256.Sum256(body))
		if err != nil || r.Method != http.MethodPut || r.URL.Path != "/bucket/"+hash ||
			r.ContentLength != int64(len(body)) || r.Header.Get("X-Test-Signed") != "fixture" || r.Header.Get("Authorization") != "" {
			t.Errorf("invalid object PUT: %s %s, size %d, error %v", r.Method, r.URL.Path, r.ContentLength, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case uploaded <- domain.Hash(hash):
		default:
			t.Error("unexpected extra object PUT")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	presigner := presignFunc(func(_ context.Context, hash domain.Hash, size int64) (cas.PresignedURL, error) {
		if len(client.receipts) != 0 {
			t.Fatal("receipt arrived before upload")
		}
		info, err := os.Stat(filepath.Join(casRoot, string(hash)))
		if err != nil || info.Size() != size {
			t.Fatalf("presign %s for size %d: %v", hash, size, err)
		}
		return cas.PresignedURL{Method: http.MethodPut, URL: server.URL + "/bucket/" + string(hash),
			Headers: map[string]string{"X-Test-Signed": "fixture"}}, nil
	})
	var commits int
	runtime := &fakeRuntime{startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
		commits++
		testGit(t, req.CWD, "commit", "--allow-empty", "-m", fmt.Sprintf("delivery %d", commits))
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
	}}
	host := &fakeHost{
		runtimes: map[string]*fakeRuntime{"fake": runtime}, qualifyRes: map[string]plugin.ProbeSuiteResult{"fake": {Passed: true}},
	}
	ag := New(Config{NodeID: "node", CASRoot: casRoot, RepoRoots: repos, Runtimes: []RuntimeSpec{{Name: "fake", Command: "fake"}}},
		&uploadKernelClient{client, presigner}, host, nil, NewGitWorktreeManager(t.TempDir()), nil, nil, fixedClock{baseTime}).(*agent)
	ag.scanContent = testCASScan
	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatal(err)
	}
	if worked, err := ag.RunOnce(t.Context()); !worked || err != nil || len(client.receipts) != 1 {
		t.Fatalf("RunOnce = %v, %v, receipts = %+v", worked, err, client.receipts)
	}
	receipt := client.receipts[0]
	if receipt.Outcome != domain.RunSucceeded || receipt.LeaseEpoch != run.LeaseEpoch || receipt.DeliverySHA256 == nil ||
		len(receipt.RepoDeliveries) != 2 || len(receipt.Artifacts) != 3 || len(uploaded) != 3 {
		t.Fatalf("delivery receipt = %+v, uploaded = %d", receipt, len(uploaded))
	}
	for _, art := range receipt.Artifacts {
		if got := <-uploaded; got != art.SHA256 {
			t.Fatalf("uploaded %s, want %s", got, art.SHA256)
		}
	}
	if manifest := fmt.Sprintf("%x", sha256.Sum256(plugin.DeliveryManifest(receipt.RepoDeliveries))); string(*receipt.DeliverySHA256) != manifest {
		t.Fatalf("delivery manifest hash = %s, want %s", *receipt.DeliverySHA256, manifest)
	}
}

func TestRemoteVerifierReceiptUsesUploadedEvidence(t *testing.T) {
	for _, code := range []int{http.StatusNoContent, http.StatusForbidden, http.StatusTemporaryRedirect} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			root := t.TempDir()
			const raw = `{"stdout":"Bearer sample-token"}`
			art := stageTestArtifact(t, root, domain.ArtifactAcceptanceReceipt, []byte(raw))
			wantBody, wantHash := cas.Envelope(art.Type, art.SchemaVer, []byte(`{"stdout":"[REDACTED_TOKEN]"}`))
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/cas/objects/"+string(wantHash) {
					t.Errorf("unexpected upload destination %s", r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				body, err := io.ReadAll(r.Body)
				if err != nil || !bytes.Equal(body, wantBody) {
					t.Errorf("uploaded body = %q, %v, want %q", body, err, wantBody)
				}
				w.Header().Set("Location", "/redirected")
				w.WriteHeader(code)
			}))
			defer server.Close()
			presigner := presignFunc(func(_ context.Context, hash domain.Hash, size int64) (cas.PresignedURL, error) {
				if hash != wantHash || size != int64(len(wantBody)) {
					t.Fatalf("presign %s, %d, want %s, %d", hash, size, wantHash, len(wantBody))
				}
				return cas.PresignedURL{Method: http.MethodPut, URL: server.URL + "/api/v1/cas/objects/" + string(hash) + "?sig=upload-fixture"}, nil
			})
			verifier := &fakeVerifier{results: map[domain.ID]plugin.VerifyResult{
				"probe": {Result: domain.VerificationPass, Evidence: []domain.Artifact{art}},
			}}
			run := domain.Run{ID: "verifier", Role: domain.RunVerifier, DossierID: ptr(domain.ID("dossier")), LeaseEpoch: 2}
			client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{Leased: true, Run: &run, Brief: `{"checks":[{"id":"probe"}]}`}}}
			ag := New(Config{NodeID: "node", CASRoot: root, CASPresigner: presigner, HTTPClient: server.Client()},
				&uploadKernelClient{fakeKernelClient: client}, nil, nil, nil, nil, verifier, fixedClock{baseTime}).(*agent)
			ag.scanContent = testCASScan
			if worked, err := ag.RunOnce(t.Context()); !worked || err != nil || len(client.receipts) != 1 {
				t.Fatalf("RunOnce = %v, %v, receipts = %+v", worked, err, client.receipts)
			}
			receipt := client.receipts[0]
			if code == http.StatusNoContent {
				if receipt.Outcome != domain.RunSucceeded || len(receipt.Artifacts) != 1 || len(receipt.Probes) != 1 ||
					receipt.Artifacts[0].SecretScan != domain.ScanRedacted || receipt.Artifacts[0].SHA256 != wantHash ||
					receipt.Probes[0].EvidenceSHA256 != wantHash {
					t.Fatalf("verified receipt = %+v", receipt)
				}
				return
			}
			if receipt.Outcome != domain.RunFailed || receipt.ErrorClass != string(plugin.ErrorEnvironment) ||
				len(receipt.Artifacts) != 0 || len(receipt.Probes) != 0 || receipt.LeaseEpoch != run.LeaseEpoch ||
				strings.Contains(receipt.ErrorMessage, "upload-fixture") || !strings.Contains(receipt.ErrorMessage, fmt.Sprintf("HTTP %d", code)) {
				t.Fatalf("failed upload receipt = %+v", receipt)
			}
		})
	}
}
