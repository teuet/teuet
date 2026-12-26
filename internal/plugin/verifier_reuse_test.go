package plugin

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
)

// setupReuseRepo creates a one-commit repository: its tree never changes across the
// calls this test makes.
func setupReuseRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		out, err := merge.RunGit(t.Context(), repo, args...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out)
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("tree\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("init", "-b", "main")
	git("add", "-A")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "base")
	return repo
}

// countedProbe returns a check spec that appends one line to counterPath each time it
// actually runs, so the test can tell a reused result apart from a re-executed one.
func countedProbe(counterPath string) string {
	return "echo run >> " + domain.ShellQuote(filepath.ToSlash(counterPath))
}

func readCounter(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(strings.Split(strings.TrimRight(string(data), "\n"), "\n"))
}

func TestLegacyJSONProbePassIsNotReused(t *testing.T) {
	const spec = "go test -json -run '^TestRenamed$' ./..."
	casRoot := t.TempDir()
	tree := probeTreeSHA(t.Context(), setupReuseRepo(t), "HEAD")
	if tree == "" {
		t.Fatal("missing fixture tree")
	}
	dir := filepath.Join(casRoot, "probe-cache")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	entry, err := json.Marshal(probeCacheEntry{
		Result: domain.VerificationPass, Artifact: domain.Artifact{SHA256: domain.Hash(tree)},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, key := cas.Envelope(domain.ArtifactAcceptanceReceipt, 1, []byte(tree+"\x00"+spec))
	if err := os.WriteFile(filepath.Join(dir, string(key)), entry, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, reused := reusedProbeResult(casRoot, tree, spec, false); reused {
		t.Fatal("reused legacy JSON probe pass")
	}
}

// TestProbeResultReusedForSameTreeAndCommand proves a probe result keyed by (tree
// SHA, probe command) is reused rather than re-run on the same tree, and that the
// reuse is recorded on the result as ReusedFrom (SPEC §4, requirement 2). It covers
// the exact scenarios the dossier calls out: pre-merge vs. post-merge verification of
// an identical tree, and a re-verify after a no-op rebase.
func TestProbeResultReusedForSameTreeAndCommand(t *testing.T) {
	repo := setupReuseRepo(t)
	casRoot := t.TempDir()
	counter := filepath.Join(t.TempDir(), "counter")
	spec := countedProbe(counter)
	verifier := NewCommandVerifier(casRoot)
	req := VerifyRequest{
		Check:    domain.Check{Kind: domain.CheckProbe, Required: true, Spec: spec},
		Worktree: repo,
	}

	first, err := verifier.Verify(t.Context(), req)
	if err != nil {
		t.Fatalf("first verify: %v", err)
	}
	if first.Result != domain.VerificationPass {
		t.Fatalf("first result = %v, want pass", first.Result)
	}
	if first.ReusedFrom != "" {
		t.Fatalf("first run must not report a reuse, got %q", first.ReusedFrom)
	}
	if got := readCounter(t, counter); got != 1 {
		t.Fatalf("probe ran %d times after the first verify, want 1", got)
	}

	second, err := verifier.Verify(t.Context(), req)
	if err != nil {
		t.Fatalf("second verify: %v", err)
	}
	if second.Result != domain.VerificationPass {
		t.Fatalf("second result = %v, want pass", second.Result)
	}
	if second.ReusedFrom == "" {
		t.Fatal("second run on the same tree and command must report reused_from")
	}
	if len(first.Evidence) != 1 || second.ReusedFrom != first.Evidence[0].SHA256 {
		t.Fatalf("reused_from = %q, want the first run's evidence hash %q", second.ReusedFrom, first.Evidence[0].SHA256)
	}
	if got := readCounter(t, counter); got != 1 {
		t.Fatalf("probe ran %d times after the second verify, want still 1 (command must not re-run)", got)
	}

	// A different command against the same tree is a cache miss (key includes the
	// command): it must actually run, never silently report someone else's result.
	otherCounter := filepath.Join(t.TempDir(), "other-counter")
	other, err := verifier.Verify(t.Context(), VerifyRequest{
		Check:    domain.Check{Kind: domain.CheckProbe, Required: true, Spec: countedProbe(otherCounter)},
		Worktree: repo,
	})
	if err != nil {
		t.Fatalf("different-command verify: %v", err)
	}
	if other.ReusedFrom != "" {
		t.Fatalf("a different command must not reuse the first command's result, got %q", other.ReusedFrom)
	}
	if got := readCounter(t, otherCounter); got != 1 {
		t.Fatalf("different-command probe ran %d times, want 1", got)
	}

	// HasPlainPass sees the verifier's recorded plain pass, and RecordPass is reused by Verify.
	if !HasPlainPass(t.Context(), casRoot, repo, "HEAD", req.Check) {
		t.Fatal("HasPlainPass = false for a recorded plain pass, want true")
	}
	recordedCounter := filepath.Join(t.TempDir(), "recorded-counter")
	recordedReq := VerifyRequest{
		Check:    domain.Check{Kind: domain.CheckProbe, Required: true, Spec: countedProbe(recordedCounter)},
		Worktree: repo,
	}
	RecordPass(t.Context(), casRoot, recordedReq, RunCommandResult{ExitCode: 0})
	if !HasPlainPass(t.Context(), casRoot, repo, "HEAD", recordedReq.Check) {
		t.Fatal("HasPlainPass = false after RecordPass, want true")
	}
	reused, err := verifier.Verify(t.Context(), recordedReq)
	if err != nil || reused.Result != domain.VerificationPass || reused.ReusedFrom == "" || readCounter(t, recordedCounter) != 0 {
		t.Fatalf("Verify after RecordPass = %+v, err=%v, runs=%d; want reused pass with 0 runs", reused, err, readCounter(t, recordedCounter))
	}
	for _, nonPlain := range []domain.Check{
		{ID: "fob", Kind: domain.CheckProbe, Required: true, Spec: spec, FailOnBase: true},
		{ID: "mut", Kind: domain.CheckMutation, Required: true, Spec: spec},
		{ID: domain.ScopedCheckID, Kind: domain.CheckProbe, Required: true, Spec: spec},
	} {
		if HasPlainPass(t.Context(), casRoot, repo, "HEAD", nonPlain) {
			t.Fatalf("HasPlainPass = true for %+v, want false", nonPlain)
		}
	}
}

// TestFailedProbeIsNotReused proves a failed probe runs again on the same tree and command,
// so the one retry L0 grants a failed check can see a repaired script outside the tree, and
// that the pass which follows is reused.
func TestFailedProbeIsNotReused(t *testing.T) {
	repo := setupReuseRepo(t)
	outside := t.TempDir()
	counter := filepath.Join(outside, "counter")
	script := filepath.Join(outside, "check.sh")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write(countedProbe(counter) + "\nexit 1\n")
	verifier := NewCommandVerifier(t.TempDir())
	req := VerifyRequest{
		Check:    domain.Check{Kind: domain.CheckProbe, Required: true, Spec: "sh " + domain.ShellQuote(filepath.ToSlash(script))},
		Worktree: repo,
	}
	verify := func(want domain.VerificationResult, runs int, reused bool) {
		t.Helper()
		res, err := verifier.Verify(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		if res.Result != want || (res.ReusedFrom != "") != reused || readCounter(t, counter) != runs {
			t.Fatalf("result %v reused %q runs %d, want %v reused %v runs %d",
				res.Result, res.ReusedFrom, readCounter(t, counter), want, reused, runs)
		}
	}
	verify(domain.VerificationFail, 1, false)
	verify(domain.VerificationFail, 2, false)
	write(countedProbe(counter) + "\nexit 0\n")
	verify(domain.VerificationPass, 3, false)
	verify(domain.VerificationPass, 3, true)
}
