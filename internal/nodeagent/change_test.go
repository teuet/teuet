package nodeagent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

func initTestRepo(t *testing.T) (string, string) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	setup := [][]string{
		{"init", "-b", "main"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test User"},
	}
	for _, args := range append(setup, testcmd.GitMaintenanceConfigCommands()...) {
		if _, err := merge.RunGit(ctx, dir, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := merge.RunGit(ctx, dir, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := merge.RunGit(ctx, dir, "commit", "-m", "base"); err != nil {
		t.Fatal(err)
	}
	baseOID, err := merge.RunGit(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return dir, strings.TrimSpace(baseOID)
}

func TestInitTestRepoDisablesGitMaintenance(t *testing.T) {
	dir, _ := initTestRepo(t)
	for _, config := range []struct{ key, want string }{
		{"maintenance.auto", "false"},
		{"gc.auto", "0"},
	} {
		out, err := merge.RunGit(t.Context(), dir, "config", "--local", "--get", config.key)
		if got := strings.TrimSpace(out); err != nil || got != config.want {
			t.Errorf("local Git config %s = %q, want %q (error: %v)", config.key, got, config.want, err)
		}
	}
}

func TestNodeCollectWorkerChangePatchAndNumstat(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("stages binary-safe secret-redacted patch and numstat with tests", func(t *testing.T) {
		repoDir, baseOID := initTestRepo(t)
		casRoot := t.TempDir()

		// Add a Go file containing a redactable secret, a Go test file, a doc, and a binary file.
		if err := os.MkdirAll(filepath.Join(repoDir, "internal/dispatch"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(repoDir, "docs"), 0o700); err != nil {
			t.Fatal(err)
		}
		secret := "sk-ant-api03-ZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZ"
		if err := os.WriteFile(filepath.Join(repoDir, "internal/dispatch/feature.go"), []byte("package dispatch\n// token "+secret+"\nfunc Feature() {}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, "internal/dispatch/feature_test.go"), []byte("package dispatch\nimport \"testing\"\nfunc TestFeatureWorks(t *testing.T) {}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, "docs/feature.md"), []byte("# Feature\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, "blob.bin"), []byte{0x89, 0x50, 0x4e, 0x47, 0x00, 0x01, 0x02, 0x03}, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := merge.RunGit(ctx, repoDir, "add", "."); err != nil {
			t.Fatal(err)
		}
		if _, err := merge.RunGit(ctx, repoDir, "commit", "-m", "deliver feature"); err != nil {
			t.Fatal(err)
		}

		ag := &agent{cfg: Config{CASRoot: casRoot}, scanContent: cas.ScanContent}
		patchArt, stats, withheld, err := ag.collectWorkerChange(ctx, repoDir, "HEAD", baseOID)
		if err != nil {
			t.Fatalf("collectWorkerChange: %v", err)
		}
		if withheld != "" {
			t.Fatalf("withheld = %q, want empty", withheld)
		}
		if patchArt == nil || patchArt.Type != domain.ArtifactPatch {
			t.Fatalf("expected ArtifactPatch, got %+v", patchArt)
		}
		if patchArt.SecretScan != domain.ScanRedacted {
			t.Fatalf("SecretScan = %q, want %q", patchArt.SecretScan, domain.ScanRedacted)
		}

		raw, err := os.ReadFile(filepath.Join(casRoot, string(patchArt.SHA256)))
		if err != nil {
			t.Fatalf("read staged patch: %v", err)
		}
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("staged patch leaked secret: %s", raw)
		}
		if !bytes.Contains(raw, []byte("[REDACTED")) {
			t.Fatalf("staged patch missing redaction marker: %s", raw)
		}
		if !bytes.Contains(raw, []byte("Binary files")) {
			t.Fatalf("staged patch not binary-safe: %s", raw)
		}

		var foundBin, foundTest bool
		for _, st := range stats {
			if st.Path == "blob.bin" {
				foundBin = st.Binary && st.Added == 0 && st.Deleted == 0
			}
			if st.Path == "internal/dispatch/feature_test.go" {
				foundTest = slices.Equal(st.Tests, []string{"TestFeatureWorks"})
			}
		}
		if !foundBin {
			t.Fatalf("missing binary FileStat in %+v", stats)
		}
		if !foundTest {
			t.Fatalf("missing extracted test name in %+v", stats)
		}
	})

	t.Run("withholds private key header in patch without error", func(t *testing.T) {
		repoDir, baseOID := initTestRepo(t)
		casRoot := t.TempDir()
		if err := os.WriteFile(filepath.Join(repoDir, "key.pem"), []byte("-----BEGIN RSA PRIVATE KEY-----\nabc\n-----END RSA PRIVATE KEY-----\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := merge.RunGit(ctx, repoDir, "add", "."); err != nil {
			t.Fatal(err)
		}
		if _, err := merge.RunGit(ctx, repoDir, "commit", "-m", "leaked key"); err != nil {
			t.Fatal(err)
		}
		ag := &agent{cfg: Config{CASRoot: casRoot}, scanContent: cas.ScanContent}
		patchArt, stats, withheld, err := ag.collectWorkerChange(ctx, repoDir, "HEAD", baseOID)
		if err != nil {
			t.Fatalf("collectWorkerChange err = %v, want nil", err)
		}
		if patchArt != nil {
			t.Fatalf("collectWorkerChange patchArt = %+v, want nil", patchArt)
		}
		if withheld != domain.PatchWithheldSecretScan {
			t.Fatalf("collectWorkerChange withheld = %q, want %q", withheld, domain.PatchWithheldSecretScan)
		}
		if len(stats) != 1 || stats[0].Path != "key.pem" {
			t.Fatalf("collectWorkerChange stats = %+v, want key.pem stat", stats)
		}
		entries, err := os.ReadDir(casRoot)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("casRoot received %d objects for blocked patch, want 0", len(entries))
		}
	})

	t.Run("caps oversized diff cleanly", func(t *testing.T) {
		big := bytes.Repeat([]byte("a"), maxPatchBytes+4096)
		capped := capPatchBytes(big, maxPatchBytes)
		if len(capped) > maxPatchBytes {
			t.Fatalf("capped len = %d > %d", len(capped), maxPatchBytes)
		}
		if !bytes.Contains(capped, []byte("[diff truncated]")) {
			t.Fatalf("capped patch missing truncation marker")
		}
	})
}

// TestDocHunksUseWiderContext verifies the owner decision's third requirement: a changed
// markdown doc path's diff hunk carries wider unified context (-U10) than a changed code path's
// hunk (git's normal 3-line context), so "Read the design" shows more surrounding text while
// code review stays at the usual width.
func TestDocHunksUseWiderContext(t *testing.T) {
	ctx := context.Background()
	repoDir, _ := initTestRepo(t)
	casRoot := t.TempDir()

	numbered := func(n int) string {
		var b strings.Builder
		for i := 1; i <= n; i++ {
			fmt.Fprintf(&b, "line %d\n", i)
		}
		return b.String()
	}
	const lines = 40
	if err := os.MkdirAll(filepath.Join(repoDir, "docs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "docs/design.md"), []byte(numbered(lines)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "code.go"), []byte(numbered(lines)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := merge.RunGit(ctx, repoDir, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := merge.RunGit(ctx, repoDir, "commit", "-m", "seed"); err != nil {
		t.Fatal(err)
	}
	seedOID, err := merge.RunGit(ctx, repoDir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	baseOID := strings.TrimSpace(seedOID)

	replaceMiddleLine := func(path string) {
		lns := strings.Split(strings.TrimSuffix(numbered(lines), "\n"), "\n")
		lns[lines/2] = "CHANGED"
		if err := os.WriteFile(filepath.Join(repoDir, path), []byte(strings.Join(lns, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	replaceMiddleLine("docs/design.md")
	replaceMiddleLine("code.go")
	if _, err := merge.RunGit(ctx, repoDir, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := merge.RunGit(ctx, repoDir, "commit", "-m", "edit"); err != nil {
		t.Fatal(err)
	}

	ag := &agent{cfg: Config{CASRoot: casRoot}, scanContent: cas.ScanContent}
	patchArt, _, withheld, err := ag.collectWorkerChange(ctx, repoDir, "HEAD", baseOID)
	if err != nil || withheld != "" || patchArt == nil {
		t.Fatalf("collectWorkerChange = (%+v, withheld=%q, err=%v)", patchArt, withheld, err)
	}
	raw, err := os.ReadFile(filepath.Join(casRoot, string(patchArt.SHA256)))
	if err != nil {
		t.Fatal(err)
	}

	hunkContextLines := func(patch, file string) int {
		section := patch
		if idx := strings.Index(patch, "diff --git a/"+file); idx >= 0 {
			section = patch[idx:]
			if next := strings.Index(section[1:], "\ndiff --git a/"); next >= 0 {
				section = section[:next+1]
			}
		}
		n := 0
		for _, line := range strings.Split(section, "\n") {
			if strings.HasPrefix(line, " ") {
				n++
			}
		}
		return n
	}

	docCtx := hunkContextLines(string(raw), "docs/design.md")
	codeCtx := hunkContextLines(string(raw), "code.go")
	if docCtx <= codeCtx {
		t.Fatalf("doc hunk context lines = %d, code hunk context lines = %d, want doc wider", docCtx, codeCtx)
	}
	if docCtx < 2*docDiffContextLines-2 {
		t.Fatalf("doc hunk context lines = %d, want close to %d (2x -U%d)", docCtx, 2*docDiffContextLines, docDiffContextLines)
	}
}

func TestBlockedPatchWithholdsPatchButDelivers(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("blocked patch withholds patch artifact and delivers commit, stats, closeout, and reason", func(t *testing.T) {
		repoDir, _ := initTestRepo(t)
		casRoot := t.TempDir()
		secretFixture := "-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEAtestfixturesecret\n-----END RSA PRIVATE KEY-----\n"

		var uploadMu sync.Mutex
		uploaded := make(map[domain.Hash][]byte)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPut || !strings.HasPrefix(r.URL.Path, "/cas/") || r.URL.Query().Get("sig") != "blocked-patch-test" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			hash := domain.Hash(strings.TrimPrefix(r.URL.Path, "/cas/"))
			uploadMu.Lock()
			uploaded[hash] = body
			uploadMu.Unlock()
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		presigner := presignFunc(func(_ context.Context, hash domain.Hash, _ int64) (cas.PresignedURL, error) {
			return cas.PresignedURL{Method: http.MethodPut, URL: srv.URL + "/cas/" + string(hash) + "?sig=blocked-patch-test"}, nil
		})

		run := domain.Run{ID: "run-blocked", LeaseEpoch: 1, Role: domain.RunWorker, Runtime: "fake", DossierID: ptr(domain.ID("dos-1"))}
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
			Leased:     true,
			Run:        &run,
			Brief:      "add redaction fixture test",
			PathClaims: []domain.PathClaim{{RepoID: "repo"}},
		}}}
		closeout := strings.Join([]string{
			"Changed: Added credential-fixture redaction test.",
			"Decision: Kept fixture inline in test file.",
			"Evidence: TestRedactionFixture.",
			"Risk: none",
		}, "\n")
		rt := &fakeRuntime{probeResp: plugin.ProbeResponse{OK: true}, startHandler: func(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
			testDir := filepath.Join(req.CWD, "internal/security")
			if err := os.MkdirAll(testDir, 0o700); err != nil {
				return err
			}
			src := "package security\nimport \"testing\"\nconst fixture = `" + secretFixture + "`\nfunc TestRedactionFixture(t *testing.T) { _ = fixture }\n"
			if err := os.WriteFile(filepath.Join(testDir, "redact_test.go"), []byte(src), 0o600); err != nil {
				return err
			}
			if _, err := merge.RunGit(ctx, req.CWD, "add", "."); err != nil {
				return err
			}
			if _, err := merge.RunGit(ctx, req.CWD, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "add redaction fixture test"); err != nil {
				return err
			}
			if err := emit(plugin.Event{Output: "done", Approach: closeout}); err != nil {
				return err
			}
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		}}

		ag := New(Config{
			NodeID:       "node",
			CASRoot:      casRoot,
			CASPresigner: presigner,
			HTTPClient:   srv.Client(),
			RepoRoots:    map[domain.ID]string{"repo": repoDir},
			Runtimes:     []RuntimeSpec{{Name: "fake", Command: "fake"}},
		}, client, &fakeHost{
			runtimes:   map[string]*fakeRuntime{"fake": rt},
			qualifyRes: map[string]plugin.ProbeSuiteResult{"fake": {Passed: true}},
		}, NewGitWorktreeManager(t.TempDir()), nil, nil, nil)
		if err := ag.Qualify(ctx); err != nil {
			t.Fatalf("Qualify: %v", err)
		}

		worked, err := ag.RunOnce(ctx)
		if err != nil || !worked {
			t.Fatalf("RunOnce = (%v, %v), want (true, nil)", worked, err)
		}
		if len(client.receipts) != 1 {
			t.Fatalf("got %d receipts, want 1", len(client.receipts))
		}
		receipt := client.receipts[0]
		if receipt.Outcome != domain.RunSucceeded {
			t.Fatalf("receipt.Outcome = %q (err=%q), want %q", receipt.Outcome, receipt.ErrorMessage, domain.RunSucceeded)
		}
		if receipt.DeliverySHA256 == nil {
			t.Fatal("expected non-nil DeliverySHA256")
		}
		if receipt.PatchWithheld != domain.PatchWithheldSecretScan {
			t.Fatalf("receipt.PatchWithheld = %q, want %q", receipt.PatchWithheld, domain.PatchWithheldSecretScan)
		}
		// The commit is the delivery; the run's transcript tee also uploads as a
		// log artifact (SPEC §9.1, §11.3), but still carries no patch object.
		if len(receipt.Artifacts) != 2 {
			t.Fatalf("receipt.Artifacts = %+v, want commit and log artifacts only", receipt.Artifacts)
		}
		for _, art := range receipt.Artifacts {
			if art.Type != domain.ArtifactCommit && art.Type != domain.ArtifactLog {
				t.Fatalf("receipt.Artifacts = %+v, want only commit and log artifacts", receipt.Artifacts)
			}
		}

		// Requirement 2: CAS store (both local staging and remote uploads) received no patch object and no secret content.
		stagedEntries, err := os.ReadDir(casRoot)
		if err != nil {
			t.Fatal(err)
		}
		if len(stagedEntries) != 2 {
			t.Fatalf("casRoot entries = %v, want commit and log, no patch", stagedEntries)
		}
		for _, entry := range stagedEntries {
			raw, err := os.ReadFile(filepath.Join(casRoot, entry.Name()))
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(raw, []byte("PRIVATE KEY")) || bytes.Contains(raw, []byte("testfixturesecret")) {
				t.Fatalf("casRoot object %s leaked secret content", entry.Name())
			}
		}
		uploadMu.Lock()
		uploadedCopy := make(map[domain.Hash][]byte, len(uploaded))
		for hash, body := range uploaded {
			uploadedCopy[hash] = body
		}
		uploadMu.Unlock()

		if _, ok := uploadedCopy[*receipt.DeliverySHA256]; !ok {
			t.Fatalf("remote CAS missing commit upload %s", *receipt.DeliverySHA256)
		}
		var logArt domain.Artifact
		for _, art := range receipt.Artifacts {
			if art.Type == domain.ArtifactLog {
				logArt = art
				break
			}
		}
		if _, ok := uploadedCopy[logArt.SHA256]; !ok {
			t.Fatalf("remote CAS missing final log upload %s", logArt.SHA256)
		}
		patchPrefix := []byte(string(domain.ArtifactPatch) + "\x00")
		logPrefix := []byte(string(domain.ArtifactLog) + "\x00")
		for hash, body := range uploadedCopy {
			if got := domain.SHA256Hex(body); got != hash {
				t.Fatalf("remote CAS upload %s has body digest %s", hash, got)
			}
			if bytes.HasPrefix(body, patchPrefix) {
				t.Fatalf("remote CAS received withheld patch upload %s", hash)
			}
			if hash != *receipt.DeliverySHA256 && hash != logArt.SHA256 && !bytes.HasPrefix(body, logPrefix) {
				t.Fatalf("unexpected CAS upload hash %s, want commit %s or a log artifact", hash, *receipt.DeliverySHA256)
			}
			if bytes.Contains(body, []byte("PRIVATE KEY")) || bytes.Contains(body, []byte("testfixturesecret")) {
				t.Fatalf("remote CAS upload %s leaked secret content", hash)
			}
		}

		// Requirement 1: numstat, areas, closeout, and patch_withheld reason are all preserved.
		summary := domain.DeriveChangeSummary(domain.ParseApproachCloseout(receipt.Approach), receipt.FileStats, "", receipt.PatchWithheld)
		if summary == nil {
			t.Fatal("expected non-nil ChangeSummary")
		}
		if summary.PatchRef != "" {
			t.Fatalf("summary.PatchRef = %q, want empty", summary.PatchRef)
		}
		if summary.PatchWithheld != domain.PatchWithheldSecretScan {
			t.Fatalf("summary.PatchWithheld = %q, want %q", summary.PatchWithheld, domain.PatchWithheldSecretScan)
		}
		if summary.Closeout == nil || summary.Closeout.Changed != "Added credential-fixture redaction test." {
			t.Fatalf("summary.Closeout = %+v", summary.Closeout)
		}
		if summary.Totals == nil || summary.Totals.Files != 1 || summary.Totals.Added == 0 {
			t.Fatalf("summary.Totals = %+v", summary.Totals)
		}
		if len(summary.Areas) != 1 || summary.Areas[0].Component != "internal/security" {
			t.Fatalf("summary.Areas = %+v", summary.Areas)
		}
		if !slices.Equal(summary.TestsAdded, []string{"TestRedactionFixture"}) {
			t.Fatalf("summary.TestsAdded = %v, want [TestRedactionFixture]", summary.TestsAdded)
		}
		rawSummary, err := json.Marshal(summary)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(rawSummary), `"patch_withheld":"secret_scan"`) || strings.Contains(string(rawSummary), `"patch_ref"`) {
			t.Fatalf("summary JSON = %s", rawSummary)
		}
	})

	t.Run("redacted non-blocked patch still uploads as before", func(t *testing.T) {
		repoDir, _ := initTestRepo(t)
		casRoot := t.TempDir()
		secret := "sk-ant-api03-ZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZ"

		run := domain.Run{ID: "run-redacted", LeaseEpoch: 1, Role: domain.RunWorker, Runtime: "fake", DossierID: ptr(domain.ID("dos-2"))}
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
			Leased:     true,
			Run:        &run,
			Brief:      "add redactable token test",
			PathClaims: []domain.PathClaim{{RepoID: "repo"}},
		}}}
		rt := &fakeRuntime{probeResp: plugin.ProbeResponse{OK: true}, startHandler: func(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
			if err := os.WriteFile(filepath.Join(req.CWD, "token.txt"), []byte("token="+secret+"\n"), 0o600); err != nil {
				return err
			}
			if _, err := merge.RunGit(ctx, req.CWD, "add", "."); err != nil {
				return err
			}
			if _, err := merge.RunGit(ctx, req.CWD, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "add token", "-m", "It reads "+secret); err != nil {
				return err
			}
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		}}

		ag := New(Config{
			NodeID:    "node",
			CASRoot:   casRoot,
			RepoRoots: map[domain.ID]string{"repo": repoDir},
			Runtimes:  []RuntimeSpec{{Name: "fake", Command: "fake"}},
		}, client, &fakeHost{
			runtimes:   map[string]*fakeRuntime{"fake": rt},
			qualifyRes: map[string]plugin.ProbeSuiteResult{"fake": {Passed: true}},
		}, NewGitWorktreeManager(t.TempDir()), nil, nil, nil)
		if err := ag.Qualify(ctx); err != nil {
			t.Fatalf("Qualify: %v", err)
		}

		worked, err := ag.RunOnce(ctx)
		if err != nil || !worked || len(client.receipts) != 1 {
			t.Fatalf("RunOnce = (%v, %v), receipts=%d", worked, err, len(client.receipts))
		}
		receipt := client.receipts[0]
		if receipt.Outcome != domain.RunSucceeded || receipt.PatchWithheld != "" {
			t.Fatalf("receipt outcome=%q withheld=%q, want succeeded and empty withheld", receipt.Outcome, receipt.PatchWithheld)
		}
		var patchArt *domain.Artifact
		for i := range receipt.Artifacts {
			if receipt.Artifacts[i].Type == domain.ArtifactPatch {
				patchArt = &receipt.Artifacts[i]
			}
		}
		if patchArt == nil || patchArt.SecretScan != domain.ScanRedacted {
			t.Fatalf("expected redacted ArtifactPatch, got %+v", receipt.Artifacts)
		}
		raw, err := os.ReadFile(filepath.Join(casRoot, string(patchArt.SHA256)))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw, []byte(secret)) || !bytes.Contains(raw, []byte("[REDACTED")) {
			t.Fatalf("staged redacted patch unexpected content: %s", raw)
		}
		// The commit names its patch and hands its message over after the same scan.
		if len(receipt.Commits) != 1 || receipt.Commits[0].CommitSHA256 != *receipt.DeliverySHA256 || receipt.Commits[0].PatchSHA256 != patchArt.SHA256 {
			t.Fatalf("receipt.Commits = %+v, want the delivery with patch %s", receipt.Commits, patchArt.SHA256)
		}
		if message := receipt.Commits[0].Message; !strings.HasPrefix(message, "add token\n\nIt reads [REDACTED") || strings.Contains(message, secret) {
			t.Fatalf("commit message = %q", message)
		}
	})
}
