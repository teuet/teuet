package nodeagent

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/work"
)

type presignFunc func(context.Context, domain.Hash, int64) (cas.PresignedURL, error)

func (f presignFunc) PresignCASUpload(ctx context.Context, hash domain.Hash, size int64) (cas.PresignedURL, error) {
	return f(ctx, hash, size)
}

type uploadKernelClient struct {
	*fakeKernelClient
	CASPresigner
}

func testCASScan(_ domain.ArtifactType, body []byte) ([]byte, domain.SecretScan) {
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

func TestUploadWithNodeClockAhead(t *testing.T) {
	if err := uploadWithNodeClockAhead(t, false); err != nil {
		t.Fatal(err)
	}
}

func TestRefusedUploadNotRetriedForNodeClock(t *testing.T) {
	if err := uploadWithNodeClockAhead(t, true); err != uploadStatusError(http.StatusForbidden) {
		t.Fatalf("upload = %v, want HTTP 403", err)
	}
}

func uploadWithNodeClockAhead(t *testing.T, expired bool) error {
	t.Helper()
	issued := fixedClock{time.Now().Add(-2 * cas.DefaultPresignTTL)}
	serverTime := issued.Now()
	if expired {
		serverTime = serverTime.Add(2 * cas.DefaultPresignTTL)
	}
	content, hash := cas.Envelope(domain.ArtifactLog, 1, []byte("result"))
	artifact := domain.Artifact{SHA256: hash, Size: int64(len(content))}
	secret := []byte("test signing key")
	var puts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		puts.Add(1)
		q := r.URL.Query()
		expires, err := strconv.ParseInt(q.Get("expires"), 10, 64)
		if err != nil || !cas.VerifyLocalSignature(secret, r.Method, hash, expires, q.Get("sig"), serverTime) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	store, err := cas.NewLocal(cas.LocalConfig{
		Root: t.TempDir(), BaseURL: server.URL, SigningSecret: secret, Clock: issued,
	})
	if err != nil {
		t.Fatal(err)
	}
	var requests int
	presigner := presignFunc(func(ctx context.Context, hash domain.Hash, size int64) (cas.PresignedURL, error) {
		requests++
		if requests > 1 {
			t.Fatalf("requested another address after %d PUTs", puts.Load())
		}
		return store.PresignUpload(ctx, hash, size, cas.DefaultPresignTTL)
	})
	err = putPresigned(t.Context(), presigner, server.Client(), artifact, content)
	if puts.Load() != 1 {
		t.Fatalf("sent %d PUTs, want one", puts.Load())
	}
	return err
}

func TestPrepareUploadRejectsUnsafeStaging(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
		kind    domain.ArtifactType
		mutate  func(*domain.Artifact)
		want    error
	}{
		{name: "malformed address", mutate: func(a *domain.Artifact) { a.SHA256 = "../file" }, want: cas.ErrInvalidRef},
		{name: "wrong size", mutate: func(a *domain.Artifact) { a.Size++ }, want: cas.ErrDigestMismatch},
		{name: "false redaction", mutate: func(a *domain.Artifact) { a.SecretScan = domain.ScanRedacted }, want: cas.ErrInvalidRef},
		{name: "changed digest", content: "original", want: cas.ErrDigestMismatch},
		{name: "immutable credential", content: "Bearer sample-token", kind: domain.ArtifactCommit, want: cas.ErrSecretBlocked},
		{name: "private key header", content: "-----BEGIN PRIVATE KEY-----", want: cas.ErrSecretBlocked},
		{name: "redaction breaks JSON", content: `{"stdout":"password=sample-password"}`, want: cas.ErrSecretBlocked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			kind := cmp.Or(tc.kind, domain.ArtifactLog)
			content, _ := cas.Envelope(kind, 1, []byte(tc.content))
			art := stageTestArtifact(t, root, kind, content)
			if tc.mutate != nil {
				tc.mutate(&art)
			}
			if tc.name == "changed digest" {
				content[len(content)-1] ^= 1
				if err := os.WriteFile(filepath.Join(root, string(art.SHA256)), content, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if _, _, err := prepareUpload(t.Context(), &nodeStore{}, root, art, testCASScan); !errors.Is(err, tc.want) {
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
	var uploadMu sync.Mutex
	uploaded := make(map[domain.Hash]struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("sig") != "remote-worker-test" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		body, err := io.ReadAll(r.Body)
		hash := fmt.Sprintf("%x", sha256.Sum256(body))
		if err != nil || r.Method != http.MethodPut || r.URL.Path != "/api/v1/cas/objects/"+hash ||
			r.ContentLength != int64(len(body)) || r.Header.Get("Authorization") != "" {
			t.Errorf("invalid object PUT: %s %s, size %d, error %v", r.Method, r.URL.Path, r.ContentLength, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		uploadMu.Lock()
		uploaded[domain.Hash(hash)] = struct{}{}
		uploadMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	var presignAttempts int
	presigner := presignFunc(func(_ context.Context, hash domain.Hash, size int64) (cas.PresignedURL, error) {
		if len(client.receipts) != 0 {
			t.Fatal("receipt arrived before upload")
		}
		presignAttempts++
		if presignAttempts == 1 {
			return cas.PresignedURL{}, io.ErrUnexpectedEOF
		}
		info, err := os.Stat(filepath.Join(casRoot, string(hash)))
		if err != nil || info.Size() != size {
			t.Fatalf("presign %s for size %d: %v", hash, size, err)
		}
		return cas.PresignedURL{Method: http.MethodPut, URL: server.URL + "/api/v1/cas/objects/" + string(hash) + "?sig=remote-worker-test"}, nil
	})
	var commits int
	runtime := &fakeRuntime{startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
		commits++
		writeFile(t, req.CWD, "guide.txt", fmt.Sprintf("delivery %d\n", commits))
		testGit(t, req.CWD, "add", "guide.txt")
		testGit(t, req.CWD, "commit", "-m", "Write the guide")
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
	}}
	host := &fakeHost{
		runtimes: map[string]*fakeRuntime{"fake": runtime}, qualifyRes: map[string]plugin.ProbeSuiteResult{"fake": {Passed: true}},
	}
	ag := New(Config{NodeID: "node", CASRoot: casRoot, RepoRoots: repos, Runtimes: []RuntimeSpec{{Name: "fake", Command: "fake"}}},
		&uploadKernelClient{client, presigner}, host, NewGitWorktreeManager(t.TempDir()), nil, nil, fixedClock{baseTime}).(*agent)
	ag.scanContent = testCASScan
	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatal(err)
	}
	if worked, err := ag.RunOnce(t.Context()); !worked || err != nil || len(client.receipts) != 1 {
		t.Fatalf("RunOnce = %v, %v, receipts = %+v", worked, err, client.receipts)
	}
	receipt := client.receipts[0]
	if commits != len(repos) || presignAttempts != len(receipt.Artifacts)+1 {
		t.Fatalf("made %d commits and %d address requests for %d repos and %d artifacts", commits, presignAttempts, len(repos), len(receipt.Artifacts))
	}
	if receipt.Outcome != domain.RunSucceeded || receipt.LeaseEpoch != run.LeaseEpoch || receipt.DeliverySHA256 == nil ||
		len(receipt.RepoDeliveries) != 2 || len(receipt.Artifacts) != 5 {
		t.Fatalf("delivery receipt = %+v", receipt)
	}
	uploadMu.Lock()
	for _, art := range receipt.Artifacts {
		if _, ok := uploaded[art.SHA256]; !ok {
			uploadMu.Unlock()
			t.Fatalf("artifact %s was not uploaded before receipt", art.SHA256)
		}
	}
	uploadMu.Unlock()
	if manifest := fmt.Sprintf("%x", sha256.Sum256(plugin.DeliveryManifest(receipt.RepoDeliveries, ""))); string(*receipt.DeliverySHA256) != manifest {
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
			var uploads atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if uploads.Add(1) > 1 {
					t.Error("upload was repeated after a lasting response")
					w.WriteHeader(http.StatusNoContent)
					return
				}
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
				&uploadKernelClient{fakeKernelClient: client}, nil, nil, nil, verifier, fixedClock{baseTime}).(*agent)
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

func TestWithheldEvidenceIsNotEnvironment(t *testing.T) {
	runWithheldVerifier := func(t *testing.T, rawEvidence []byte) (kernel.Service, domain.Dossier) {
		t.Helper()
		ctx := t.Context()
		db := openTestLedger(t)

		clk := fixedClock{baseTime}
		ids := &atomicIDs{}
		svc := kernel.New(db, clk, ids, kernel.Config{}, nil, work.New(ids))

		alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
		nodeActor := domain.Principal{ID: "node-alice", Kind: domain.PrincipalNode}
		repoDir := testRepository(t)
		repo, err := svc.RegisterRepository(ctx, alice, repoDir)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.RegisterNode(ctx, alice, kernel.RegisterNodeRequest{
			ID: nodeActor.ID, Owner: alice.ID, TokenHash: domain.SHA256Hex([]byte("alice-token")),
			AcceptFrom: []domain.ID{alice.ID}, Repos: []domain.ID{repo.ID}, Runtimes: []string{"fake"},
		}); err != nil {
			t.Fatal(err)
		}

		obj, err := svc.CreateObjective(ctx, alice, "Evidence upload", 1)
		if err != nil {
			t.Fatal(err)
		}
		kr, err := svc.CreateKeyResult(ctx, alice, obj.ID, "Keep items unparked on withheld evidence")
		if err != nil {
			t.Fatal(err)
		}
		d, err := svc.CreateDossier(ctx, alice, domain.DossierDraft{
			KRID:  kr.ID,
			Owner: alice.ID,
			Intent: domain.IntentDraft{
				Goal: "Verify evidence withholding",
				Acceptance: []domain.Check{{
					ID: "unit-check", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true, FailOnBase: true,
				}},
			},
			RepoTargets: []domain.RepoTarget{{RepoID: repo.ID, PathsHint: []string{"alice.txt"}}},
		})
		if err != nil {
			t.Fatal(err)
		}

		casRoot := t.TempDir()
		// Deliver a commit via a normal worker run so L0 schedules the real verifier run.
		workerRT := &fakeRuntime{
			probeResp: plugin.ProbeResponse{OK: true},
			startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
				if err := os.WriteFile(filepath.Join(req.CWD, "alice.txt"), []byte("alice\n"), 0o600); err != nil {
					return err
				}
				testGit(t, req.CWD, "add", "alice.txt")
				testGit(t, req.CWD, "commit", "-m", "alice delivery")
				return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			},
		}
		host := &fakeHost{
			runtimes:   map[string]*fakeRuntime{"fake": workerRT},
			qualifyRes: map[string]plugin.ProbeSuiteResult{"fake": {Passed: true}},
		}
		direct := directLedgerClient{fakeKernelClient: &fakeKernelClient{}, svc: svc, node: nodeActor}
		workerAg := New(Config{
			NodeID: nodeActor.ID, CASRoot: casRoot,
			RepoRoots: map[domain.ID]string{repo.ID: repoDir},
			Runtimes:  []RuntimeSpec{{Name: "fake", Command: "fake", PoolID: "pool-alice", Models: []string{"m-1"}}},
		}, direct, host, NewGitWorktreeManager(t.TempDir()), nil, nil, clk)
		if err := workerAg.Qualify(ctx); err != nil {
			t.Fatal(err)
		}
		if err := svc.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
		if worked, err := workerAg.RunOnce(ctx); !worked || err != nil {
			t.Fatalf("worker RunOnce = %v, %v", worked, err)
		}

		art := stageTestArtifact(t, casRoot, domain.ArtifactAcceptanceReceipt, rawEvidence)

		presignCalled := false
		presigner := presignFunc(func(context.Context, domain.Hash, int64) (cas.PresignedURL, error) {
			presignCalled = true
			return cas.PresignedURL{}, errors.New("presigner must not be called for blocked evidence")
		})
		verifier := &fakeVerifier{results: map[domain.ID]plugin.VerifyResult{
			"unit-check": {Result: domain.VerificationPass, Evidence: []domain.Artifact{art}},
		}}

		uploadClient := struct {
			directLedgerClient
			CASPresigner
		}{
			directLedgerClient: direct,
			CASPresigner:       presigner,
		}
		verifierAg := New(Config{
			NodeID: nodeActor.ID, CASRoot: casRoot, CASPresigner: presigner,
			RepoRoots: map[domain.ID]string{repo.ID: repoDir},
		}, uploadClient, nil, NewGitWorktreeManager(t.TempDir()), nil, verifier, clk)

		if landing, err := svc.PullLease(ctx, nodeActor, kernel.PullLeaseRequest{NodeID: nodeActor.ID}); err != nil || landing.Run == nil || landing.Run.Role != domain.RunMerge {
			t.Fatalf("landing lease = %+v, %v", landing.Run, err)
		}
		if worked, err := verifierAg.RunOnce(ctx); !worked || err != nil {
			t.Fatalf("verifier RunOnce = %v, %v", worked, err)
		}
		if presignCalled {
			t.Fatal("presigner was called for withheld evidence")
		}
		if err := svc.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
		return svc, d
	}

	t.Run("json evidence is verification_defect and not parked", func(t *testing.T) {
		ctx := t.Context()
		keyBody := "MIIEpAIBAAKCAQEA" + "withheldbody"
		pem := "-----BEGIN " + "RSA PRIVATE KEY-----\n" + keyBody + "\n-----END " + "RSA PRIVATE KEY-----"
		rawEvidence, err := json.Marshal(map[string]any{"stdout": pem, "exit_code": 0})
		if err != nil {
			t.Fatal(err)
		}

		svc, d := runWithheldVerifier(t, rawEvidence)

		view, err := svc.DossierView(ctx, d.ID)
		if err != nil {
			t.Fatal(err)
		}
		var openVerifiers int
		for _, r := range view.Runs {
			if r.Role == domain.RunVerifier && r.EndedAt == nil {
				openVerifiers++
			}
		}
		if openVerifiers != 0 {
			t.Fatalf("expected 0 queued/running retry verifier runs, got %d", openVerifiers)
		}

		got, err := svc.Dossier(ctx, d.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.State == domain.DossierParked {
			t.Fatalf("dossier was parked (%+v) on withheld evidence", got.ParkReason)
		}
		if len(got.Attempts) == 0 {
			t.Fatalf("expected recorded verification_defect attempt on dossier, got none")
		}
		last := got.Attempts[len(got.Attempts)-1]
		if last.FailureClass == nil || *last.FailureClass != domain.FailureVerificationDefect {
			t.Fatalf("attempt failure class = %v, want %q", last.FailureClass, domain.FailureVerificationDefect)
		}
		if !strings.Contains(last.LearnedHypothesis, "unit-check") {
			t.Fatalf("attempt hypothesis %q does not name check unit-check", last.LearnedHypothesis)
		}
		if !strings.Contains(last.LearnedHypothesis, "private_key") {
			t.Fatalf("attempt hypothesis %q does not name rule kind private_key", last.LearnedHypothesis)
		}
		if strings.Contains(last.LearnedHypothesis, keyBody) || strings.Contains(last.LearnedHypothesis, "BEGIN RSA") {
			t.Fatalf("attempt hypothesis %q leaked matched secret text", last.LearnedHypothesis)
		}
	})

	t.Run("non-json evidence keeps environment failure handling", func(t *testing.T) {
		ctx := t.Context()
		keyBody := "MIIEpAIBAAKCAQEA" + "nonjsonbody"
		rawEvidence := []byte("plain log output\n-----BEGIN " + "RSA PRIVATE KEY-----\n" + keyBody + "\n-----END " + "RSA PRIVATE KEY-----\n")

		svc, d := runWithheldVerifier(t, rawEvidence)

		view, err := svc.DossierView(ctx, d.ID)
		if err != nil {
			t.Fatal(err)
		}
		var failedVerifier *domain.Run
		var openVerifiers int
		for i := range view.Runs {
			r := &view.Runs[i]
			if r.Role != domain.RunVerifier {
				continue
			}
			if r.EndedAt == nil {
				openVerifiers++
			} else if r.Outcome != nil && *r.Outcome == domain.RunFailed {
				failedVerifier = r
			}
		}
		if failedVerifier == nil {
			t.Fatal("expected a failed verifier run for withheld non-JSON evidence")
		}
		if failedVerifier.ErrorClass != string(plugin.ErrorEnvironment) {
			t.Fatalf("failed verifier error class = %q, want %q", failedVerifier.ErrorClass, plugin.ErrorEnvironment)
		}
		wantMsg := "upload receipt artifacts: artifact 1: artifact blocked by secret scan"
		if failedVerifier.ErrorMessage != wantMsg {
			t.Fatalf("failed verifier error message = %q, want %q", failedVerifier.ErrorMessage, wantMsg)
		}
		if openVerifiers != 1 {
			t.Fatalf("expected 1 queued retry verifier run after environment failure, got %d", openVerifiers)
		}
		got, err := svc.Dossier(ctx, d.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, att := range got.Attempts {
			if att.FailureClass != nil && *att.FailureClass == domain.FailureVerificationDefect {
				t.Fatalf("non-JSON withheld evidence must not record verification_defect attempt: %+v", att)
			}
		}
	})
}
