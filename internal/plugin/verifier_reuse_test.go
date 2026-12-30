package plugin

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
)

// setupReuseRepo creates a one-commit Go module repository: its tree never changes across the
// calls this test makes. The test inside the module optionally appends to TEST_COUNTER and
// fails when TEST_FAIL=1 so tests can observe real execution vs cache reuse.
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
	files := map[string]string{
		"go.mod": "module example.invalid/reuse\n\ngo 1.24\n",
		"reuse_test.go": `package reuse

import (
	"os"
	"testing"
)

func TestReuseFixture(t *testing.T) {
	if os.Getenv("TEUET_ITEM_BASE") != os.Getenv("TEST_EXPECTED_BASE") {
		t.Fatal("unexpected item base")
	}
	if path := os.Getenv("TEST_COUNTER"); path != "" {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString("run\n")
		_ = f.Close()
	}
	if os.Getenv("TEST_FAIL") == "1" {
		t.Fatal("forced failure")
	}
}
`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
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

func TestVerifyEnvOmitsUnknownItemBase(t *testing.T) {
	t.Setenv("TEUET_ITEM_BASE", strings.Repeat("a", 40))
	for _, base := range []string{"", "main"} {
		env := VerifyEnv(VerifyRequest{ItemBase: base, Env: map[string]string{"TEUET_ITEM_BASE": "override"}})
		if slices.ContainsFunc(env, func(entry string) bool { return strings.HasPrefix(entry, "TEUET_ITEM_BASE=") }) {
			t.Fatalf("unexpected item base for %q", base)
		}
	}
}

func TestLegacyProbePassIsNotReused(t *testing.T) {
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
	for _, rawKey := range []string{tree + "\x00" + spec, "probe-v3\x00" + tree + "\x00" + spec, "probe-v4\x00" + tree + "\x00" + spec} {
		_, key := cas.Envelope(domain.ArtifactAcceptanceReceipt, 1, []byte(rawKey))
		if err := os.WriteFile(filepath.Join(dir, string(key)), entry, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, reused := reusedProbeResult(casRoot, tree, "", spec, false); reused {
		t.Fatal("reused probe pass stored under an older cache rule")
	}
}

// Reuse of a plain Go command requires the same tree, item base and command (SPEC §4.11).
func TestProbeResultReusedForSameTreeAndPlainGoCommand(t *testing.T) {
	for _, spec := range []string{"go test ./...", "go test -cover ./..."} {
		t.Run(spec, func(t *testing.T) {
			checkPlainGoReuse(t, spec)
		})
	}
}

func checkPlainGoReuse(t *testing.T, spec string) {
	t.Helper()
	repo := setupReuseRepo(t)
	casRoot := t.TempDir()
	counter := filepath.Join(t.TempDir(), "counter")
	verifier := NewCommandVerifier(casRoot)
	req := VerifyRequest{
		Check:    domain.Check{Kind: domain.CheckProbe, Required: true, Spec: spec},
		Worktree: repo,
		Env:      map[string]string{"TEST_COUNTER": counter},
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

	base, err := merge.RunGit(t.Context(), repo, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	req.ItemBase = strings.TrimSpace(base)
	req.Env["TEST_EXPECTED_BASE"] = req.ItemBase
	withBase, err := verifier.Verify(t.Context(), req)
	if err != nil || withBase.Result != domain.VerificationPass || withBase.ReusedFrom != "" || readCounter(t, counter) != 2 {
		t.Fatalf("new item base must run the check again: %+v, %v", withBase, err)
	}
	// A different plain Go command against the same tree is a cache miss: it must run.
	otherCounter := filepath.Join(t.TempDir(), "other-counter")
	other, err := verifier.Verify(t.Context(), VerifyRequest{
		Check:    domain.Check{Kind: domain.CheckProbe, Required: true, Spec: "go test -v ./..."},
		Worktree: repo,
		Env:      map[string]string{"TEST_COUNTER": otherCounter},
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
}

// TestFailedProbeIsNotReused proves a failed reusable probe runs again on the same tree
// and command, and that the pass which follows is reused.
func TestFailedProbeIsNotReused(t *testing.T) {
	repo := setupReuseRepo(t)
	counter := filepath.Join(t.TempDir(), "counter")
	verifier := NewCommandVerifier(t.TempDir())
	verify := func(fail bool, want domain.VerificationResult, runs int, reused bool) {
		t.Helper()
		env := map[string]string{"TEST_COUNTER": counter}
		if fail {
			env["TEST_FAIL"] = "1"
		}
		res, err := verifier.Verify(t.Context(), VerifyRequest{
			Check:    domain.Check{Kind: domain.CheckProbe, Required: true, Spec: "go test ./..."},
			Worktree: repo,
			Env:      env,
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Result != want || (res.ReusedFrom != "") != reused || readCounter(t, counter) != runs {
			t.Fatalf("result %v reused %q runs %d, want %v reused %v runs %d",
				res.Result, res.ReusedFrom, readCounter(t, counter), want, reused, runs)
		}
	}
	verify(true, domain.VerificationFail, 1, false)
	verify(true, domain.VerificationFail, 2, false)
	verify(false, domain.VerificationPass, 3, false)
	verify(false, domain.VerificationPass, 3, true)
}

// TestOutsideScriptProbeIsNotReused proves a probe running an outside script is never reused,
// both when the script changes on disk and when it stays unchanged (because it may read other
// files outside the tested tree).
func TestOutsideScriptProbeIsNotReused(t *testing.T) {
	repo := setupReuseRepo(t)
	outside := t.TempDir()
	counter := filepath.Join(outside, "counter")
	rules := filepath.Join(outside, "rules.txt")
	script := filepath.Join(outside, "check.sh")
	if err := os.WriteFile(rules, []byte("ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeScript := func(body string) {
		t.Helper()
		if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	scriptBody := countedProbe(counter) + "\ngrep -qx ok " + domain.ShellQuote(filepath.ToSlash(rules)) + "\n"
	writeScript(scriptBody)

	verifier := NewCommandVerifier(t.TempDir())
	req := VerifyRequest{
		Check:    domain.Check{Kind: domain.CheckProbe, Required: true, Spec: "sh " + domain.ShellQuote(filepath.ToSlash(script))},
		Worktree: repo,
	}
	verify := func(want domain.VerificationResult, runs int) {
		t.Helper()
		res, err := verifier.Verify(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		if res.Result != want || res.ReusedFrom != "" || readCounter(t, counter) != runs {
			t.Fatalf("result %v reused %q runs %d, want %v reused '' runs %d",
				res.Result, res.ReusedFrom, readCounter(t, counter), want, runs)
		}
	}

	// First run passes.
	verify(domain.VerificationPass, 1)
	// Script is unchanged, yet may read other files: must run again.
	verify(domain.VerificationPass, 2)
	// An outside file read by the unchanged script changes: the check runs and fails.
	if err := os.WriteFile(rules, []byte("reject\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	verify(domain.VerificationFail, 3)
	// Restore rules so it passes, then change only the script itself: must run again and fail.
	if err := os.WriteFile(rules, []byte("ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	verify(domain.VerificationPass, 4)
	writeScript(countedProbe(counter) + "\nexit 1\n")
	verify(domain.VerificationFail, 5)
}

func TestReusableGoCommand(t *testing.T) {
	for _, tc := range []struct {
		spec string
		want bool
	}{
		{"go test ./...", true},
		{"go test -race -v -count=1 ./internal/plugin", true},
		{"go test -run '^TestFoo$' ./...", true},
		{"go test -run='TestFoo|TestBar' ./...", true},
		{"go test -run=TestFoo|/outside/check ./...", false},
		{"go test -run TestFoo|/outside/check ./...", false},
		{"go test -run=TestFoo -timeout=2m -parallel=2 ./pkg/...", true},
		{"go test -short -failfast -vet=off -tags=integration .", true},
		{"go vet ./...", true},
		{"go vet -tags=linux ./internal/...", true},
		{"go build ./...", true},
		{"go build -race ./cmd/teuet", true},
		{"sh /outside/check.sh", false},
		{"/outside/check-words", false},
		{"./scripts/check.sh", false},
		{"make check", false},
		{"go test ./... && /outside/check.sh", false},
		{"go test ./...\ngo vet ./...", false},
		{"FOO=/outside/rules go test ./...", false},
		{"go test -exec=/outside/script ./...", false},
		{"go test -C /outside ./...", false},
		{"go vet -vettool=/outside/vet ./...", false},
		{"go build -overlay=/outside/overlay.json ./...", false},
		{"go build -o /outside/bin ./...", false},
		{"go test ../other", false},
		{"go test ./pkg/../..", false},
		{"go test /abs/pkg", false},
		{"go test ./... -custom=/outside/file", false},
		{"go test -run='$(evil)' ./...", false},
		{"go test -run=$EVIL ./...", false},
	} {
		if got := reusableGoCommand(tc.spec); got != tc.want {
			t.Errorf("reusableGoCommand(%q) = %v, want %v", tc.spec, got, tc.want)
		}
	}
}
