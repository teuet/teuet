package nodeagent

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

type artifactFetchClient struct {
	*fakeKernelClient
	content map[domain.Hash][]byte
	err     error
	calls   int
}

func (c *artifactFetchClient) NodeArtifact(_ context.Context, hash domain.Hash) ([]byte, error) {
	c.calls++
	if c.err != nil {
		return nil, c.err
	}
	b, ok := c.content[hash]
	if !ok {
		return nil, errors.New("not found")
	}
	return b, nil
}

func TestNodeStoreFallbackReadWriteAndWrongHash(t *testing.T) {
	repo := testRepository(t)
	oid := testGit(t, repo, "rev-parse", "HEAD")

	sourceCAS := t.TempDir()
	commitArt, err := plugin.PutCommit(sourceCAS, oid)
	if err != nil {
		t.Fatal(err)
	}
	commitBytes, err := os.ReadFile(filepath.Join(sourceCAS, string(commitArt.SHA256)))
	if err != nil {
		t.Fatal(err)
	}
	unreachableStore := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(unreachableStore, []byte("blocked"), 0o600); err != nil {
		t.Fatal(err)
	}

	dossierID := domain.ID("item-alice")
	reviewPull := kernel.PullLeaseResult{
		Leased: true,
		Run: &domain.Run{
			ID: "run-review", DossierID: &dossierID, Role: domain.RunReviewer,
			Runtime: "fake", PoolID: "pool-alice", LeaseEpoch: 1, IntentRev: 1,
		},
		Brief:           "Review bob's commit.",
		ReviewArtifact:  commitArt.SHA256,
		DeliverySHA256s: map[domain.ID]domain.Hash{"repo-1": commitArt.SHA256},
		RepoIDs:         []domain.ID{"repo-1"},
	}

	newUploadServer := func(t *testing.T) (CASPresigner, *http.Client, func(domain.Hash) []byte) {
		t.Helper()
		var mu sync.Mutex
		uploaded := map[domain.Hash][]byte{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			mu.Lock()
			uploaded[domain.Hash(strings.TrimPrefix(r.URL.Path, "/"))] = body
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(srv.Close)
		presigner := presignFunc(func(_ context.Context, hash domain.Hash, _ int64) (cas.PresignedURL, error) {
			return cas.PresignedURL{Method: http.MethodPut, URL: srv.URL + "/" + string(hash)}, nil
		})
		return presigner, srv.Client(), func(h domain.Hash) []byte {
			mu.Lock()
			defer mu.Unlock()
			return uploaded[h]
		}
	}

	runLease := func(t *testing.T, pull kernel.PullLeaseResult, content map[domain.Hash][]byte, fetchErr error,
		presigner CASPresigner, httpClient *http.Client, handler func(context.Context, plugin.StartRequest, func(plugin.Event) error) error,
	) (kernel.RunReceipt, int) {
		t.Helper()
		client := &artifactFetchClient{
			fakeKernelClient: &fakeKernelClient{pulls: []kernel.PullLeaseResult{pull}},
			content:          content,
			err:              fetchErr,
		}
		rt := &fakeRuntime{probeResp: plugin.ProbeResponse{OK: true}, startHandler: handler}
		host := &fakeHost{
			runtimes:   map[string]*fakeRuntime{"fake": rt},
			qualifyRes: map[string]plugin.ProbeSuiteResult{"fake": {Passed: true}},
		}
		ag := New(Config{
			NodeID: "node-alice", CASRoot: unreachableStore,
			CASPresigner: presigner, HTTPClient: httpClient,
			RepoRoots: map[domain.ID]string{"repo-1": repo},
			Runtimes:  []RuntimeSpec{{Name: "fake", Command: "fake"}},
		}, client, host, nil, NewGitWorktreeManager(t.TempDir()), nil, nil, fixedClock{baseTime})
		if err := ag.Qualify(t.Context()); err != nil {
			t.Fatalf("Qualify: %v", err)
		}
		if _, err := ag.RunOnce(t.Context()); err != nil {
			t.Fatalf("RunOnce: %v", err)
		}
		if len(client.receipts) != 1 {
			t.Fatalf("receipts = %d, want 1", len(client.receipts))
		}
		return client.receipts[0], client.calls
	}

	t.Run("unreachable store falls back to ledger for read and presigner for write", func(t *testing.T) {
		presigner, httpClient, uploaded := newUploadServer(t)
		receipt, calls := runLease(t, reviewPull, map[domain.Hash][]byte{commitArt.SHA256: commitBytes}, nil, presigner, httpClient,
			func(_ context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
				_ = emit(plugin.Event{Output: "Reviewed README.md:1.\nReview-Disposition: approve"})
				return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			})
		if calls != 1 {
			t.Fatalf("NodeArtifact calls = %d, want 1", calls)
		}
		if receipt.Outcome != domain.RunSucceeded || receipt.Review == nil || receipt.Review.Decision != domain.DecisionApprove {
			t.Fatalf("receipt = %+v, want succeeded approve", receipt)
		}
		if len(receipt.Artifacts) != 1 || domain.SHA256Hex(uploaded(receipt.Artifacts[0].SHA256)) != receipt.Artifacts[0].SHA256 {
			t.Fatalf("transcript was not uploaded via presigner: %+v", receipt.Artifacts)
		}
	})

	t.Run("unreachable store at writing uploads worker delivery via presigner", func(t *testing.T) {
		presigner, httpClient, uploaded := newUploadServer(t)
		workerPull := kernel.PullLeaseResult{
			Leased: true,
			Run: &domain.Run{
				ID: "run-worker", DossierID: &dossierID, Role: domain.RunWorker,
				Runtime: "fake", PoolID: "pool-alice", LeaseEpoch: 1, IntentRev: 1,
			},
			Brief:    "Write alice.txt.",
			RepoIDs:  []domain.ID{"repo-1"},
			BaseRefs: map[domain.ID]string{"repo-1": "refs/heads/main"},
		}
		receipt, _ := runLease(t, workerPull, nil, nil, presigner, httpClient,
			func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
				if err := os.WriteFile(filepath.Join(req.CWD, "alice.txt"), []byte("hello from alice\n"), 0o600); err != nil {
					return err
				}
				testGit(t, req.CWD, "add", "alice.txt")
				testGit(t, req.CWD, "commit", "-m", "alice change")
				return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			})
		if receipt.Outcome != domain.RunSucceeded || receipt.DeliverySHA256 == nil {
			t.Fatalf("worker receipt = %+v, want succeeded delivery", receipt)
		}
		if len(uploaded(*receipt.DeliverySHA256)) == 0 {
			t.Fatalf("delivery artifact %s was not uploaded", *receipt.DeliverySHA256)
		}
	})

	t.Run("wrong hash from ledger fails environment after one fetch", func(t *testing.T) {
		receipt, calls := runLease(t, reviewPull, map[domain.Hash][]byte{commitArt.SHA256: []byte("corrupted bytes")}, nil, nil, nil, nil)
		if calls != 1 {
			t.Fatalf("NodeArtifact calls = %d, want 1", calls)
		}
		if receipt.Outcome != domain.RunFailed || receipt.ErrorClass != string(plugin.ErrorEnvironment) ||
			!strings.Contains(receipt.ErrorMessage, "does not match its hash") {
			t.Fatalf("receipt = %+v, want environment hash mismatch", receipt)
		}
	})

	t.Run("partial local bundle unpacks missing blob with one fetch when store is unwritable", func(t *testing.T) {
		srcDir := t.TempDir()
		want := map[string]string{"a-alice.txt": "first\n", "b-bob.txt": "middle\n", "c-alice.txt": "last\n"}
		for name, body := range want {
			if err := os.WriteFile(filepath.Join(srcDir, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		bundleCAS := t.TempDir()
		manifest, _, list, err := plugin.PutBundle(bundleCAS, srcDir)
		if err != nil {
			t.Fatal(err)
		}
		localCAS := t.TempDir()
		copyObj := func(dst string, h domain.Hash) []byte {
			b, err := os.ReadFile(filepath.Join(bundleCAS, string(h)))
			if err != nil {
				t.Fatal(err)
			}
			if dst != "" {
				if err := os.WriteFile(filepath.Join(dst, string(h)), b, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			return b
		}
		copyObj(localCAS, manifest.SHA256)
		var missing domain.Hash
		var missingBytes []byte
		for _, f := range list {
			if f.Path == "b-bob.txt" {
				missing = f.ArtifactSHA256
				missingBytes = copyObj("", missing)
				// A directory at the object path fails both Get and rename even as root.
				if err := os.Mkdir(filepath.Join(localCAS, string(missing)), 0o700); err != nil {
					t.Fatal(err)
				}
			} else {
				copyObj(localCAS, f.ArtifactSHA256)
			}
		}
		client := &artifactFetchClient{
			fakeKernelClient: &fakeKernelClient{},
			content:          map[domain.Hash][]byte{missing: missingBytes},
		}
		ag := &agent{cfg: Config{NodeID: "node-alice", CASRoot: localCAS}, client: client}
		dest := t.TempDir()
		paths, err := ag.unpackBundle(t.Context(), manifest.SHA256, dest)
		if err != nil {
			t.Fatalf("unpackBundle: %v", err)
		}
		if client.calls != 1 || len(paths) != 3 {
			t.Fatalf("calls=%d paths=%v, want 1 call and 3 paths", client.calls, paths)
		}
		for name, body := range want {
			got, err := os.ReadFile(filepath.Join(dest, name))
			if err != nil || string(got) != body {
				t.Fatalf("unpacked %s = (%q, %v), want %q", name, got, err, body)
			}
		}
	})
}
