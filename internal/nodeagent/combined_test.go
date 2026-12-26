package nodeagent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
)

// combinedModule is a repository holding a small Go module: package b depends on a, c is
// independent. Every package test appends a line to marker when it runs, so a test counts
// how many times the node ran go test.
type combinedModule struct {
	repo, marker string
	checks       []domain.Check
}

func newCombinedModule(t *testing.T) combinedModule {
	t.Helper()
	m := combinedModule{repo: testRepository(t), marker: filepath.Join(t.TempDir(), "runs")}
	testFile := func(pkg, body string) string {
		return fmt.Sprintf(`package %s

import (
	"os"
	"testing"
)

func init() {
	f, _ := os.OpenFile(%q, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	f.WriteString("run\n")
	f.Close()
}

%s
`, pkg, m.marker, body)
	}
	writeFiles(t, m.repo, map[string]string{
		"go.mod":      "module example.invalid/m\n\ngo 1.21\n",
		"a/a.go":      "package a\n\nfunc Limit() int { return 10 }\n",
		"b/b.go":      "package b\n\nimport \"example.invalid/m/a\"\n\nfunc Double() int { return 2 * a.Limit() }\n",
		"b/b_test.go": testFile("b", "func TestDouble(t *testing.T) {\n\tif Double() != 20 {\n\t\tt.Fatal(Double())\n\t}\n}"),
		"c/c.go":      "package c\n\nfunc One() int { return 1 }\n",
		"c/c_test.go": testFile("c", "func TestOne(t *testing.T) {\n\tif One() != 1 {\n\t\tt.Fatal(One())\n\t}\n}"),
	})
	testGit(t, m.repo, "add", ".")
	testGit(t, m.repo, "commit", "-m", "module")
	return m
}

func (m combinedModule) runs(t *testing.T) int {
	t.Helper()
	raw, err := os.ReadFile(m.marker)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return strings.Count(string(raw), "run\n")
}

// commit simulates a human changing the checked out branch, even between merge attempts.
func (m combinedModule) commit(t *testing.T, msg string, files map[string]string) string {
	t.Helper()
	writeFiles(t, m.repo, files)
	testGit(t, m.repo, "add", ".")
	testGit(t, m.repo, "-c", "core.hooksPath="+os.DevNull, "commit", "-m", msg)
	return testGit(t, m.repo, "rev-parse", "HEAD")
}

// branch commits files on a new fleet branch cut from main and returns to main.
func (m combinedModule) branch(t *testing.T, name, msg string, files map[string]string) string {
	t.Helper()
	testGit(t, m.repo, "checkout", "-b", "fleet/"+name, "main")
	oid := m.commit(t, msg, files)
	testGit(t, m.repo, "checkout", "main")
	return oid
}

// land runs one merge of the fleet branch, with its Git backend wrapped by wrap if set.
func (m combinedModule) land(t *testing.T, name, oid string, wrap func(merge.Git) merge.Git) (merge.RunResult, *fakeKernelClient) {
	t.Helper()
	client := &fakeKernelClient{checkResult: kernel.CheckSideEffectResult{Allowed: true}}
	git := NewLocalGit(client)
	if wrap != nil {
		git = wrap(git)
	}
	candidate := merge.Candidate{
		DossierID: domain.ID(name), RunID: "worker", IntentRev: 1, Branch: "fleet/" + name, CommitOID: oid, TargetRef: "refs/heads/main", Checks: m.checks,
	}
	res, err := merge.NewRunner(git, NewFence(client)).Execute(t.Context(), m.repo, "merge-1", 1, "", candidate)
	if err != nil {
		t.Fatal(err)
	}
	return res, client
}

// Item A changes how b computes Double and updates its test; item B, built on the commit
// before A, adds a test of the old behavior. Each passes alone; together they fail.
func (m combinedModule) timeline(t *testing.T) (a, b string) {
	t.Helper()
	b = m.branch(t, "bob", "add old behavior test", map[string]string{
		"b/extra_test.go": "package b\n\nimport (\n\t\"testing\"\n\n\t\"example.invalid/m/a\"\n)\n\nfunc TestDoubleIsTwice(t *testing.T) {\n\tif Double() != 2*a.Limit() {\n\t\tt.Fatal(Double())\n\t}\n}\n",
	})
	a = m.commit(t, "triple", map[string]string{
		"b/b.go":      "package b\n\nimport \"example.invalid/m/a\"\n\nfunc Double() int { return 3 * a.Limit() }\n",
		"b/b_test.go": strings.Replace(readFile(t, m.repo, "b/b_test.go"), "!= 20", "!= 30", 1),
	})
	return a, b
}

func readFile(t *testing.T, dir, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestReplayedOverlapIsTestedBeforePublish(t *testing.T) {
	m := newCombinedModule(t)
	a, b := m.timeline(t)

	res, client := m.land(t, "bob", b, nil)
	if res.State != domain.SideEffectFenceRejected {
		t.Fatalf("result = %+v, want B rejected", res)
	}
	if got := testGit(t, m.repo, "rev-parse", "main"); got != a {
		t.Fatalf("main = %s, want it to stay at A (%s)", got, a)
	}
	last := client.recordSideEffect[len(client.recordSideEffect)-1]
	tip, failures, ok := merge.ParseCombinedFailure(last.Reason)
	if last.State != domain.SideEffectFenceRejected || !ok || tip != a ||
		!strings.Contains(failures, "example.invalid/m/b: TestDoubleIsTwice") {
		t.Fatalf("recorded = %+v, want fence_rejected combined_failure at %s naming b and its test", last, a)
	}
	if m.runs(t) == 0 {
		t.Fatal("no go test ran")
	}
}

func TestReplayWithoutOverlapRunsNoTest(t *testing.T) {
	t.Run("fast-forward", func(t *testing.T) {
		m := newCombinedModule(t)
		b := m.branch(t, "bob", "touch b", map[string]string{"b/b.go": "package b\n\nimport \"example.invalid/m/a\"\n\nfunc Double() int { return a.Limit() * 2 }\n"})
		res, _ := m.land(t, "bob", b, nil)
		if res.State != domain.SideEffectCommitted || m.runs(t) != 0 {
			t.Fatalf("state %s, go test runs %d; want a fast-forward and no test", res.State, m.runs(t))
		}
	})
	t.Run("disjoint packages", func(t *testing.T) {
		m := newCombinedModule(t)
		b := m.branch(t, "bob", "touch b", map[string]string{"b/b.go": "package b\n\nimport \"example.invalid/m/a\"\n\nfunc Double() int { return a.Limit() * 2 }\n"})
		m.commit(t, "touch c", map[string]string{"c/c.go": "package c\n\nfunc One() int { return 1 + 0 }\n"})
		res, _ := m.land(t, "bob", b, nil)
		if res.State != domain.SideEffectCommitted || m.runs(t) != 0 {
			t.Fatalf("state %s, go test runs %d; want a replay and no test", res.State, m.runs(t))
		}
	})
	t.Run("main moved without Go files", func(t *testing.T) {
		m := newCombinedModule(t)
		b := m.branch(t, "bob", "touch b", map[string]string{"b/b.go": "package b\n\nimport \"example.invalid/m/a\"\n\nfunc Double() int { return a.Limit() * 2 }\n"})
		m.commit(t, "notes", map[string]string{"README.md": "notes\n"})
		res, _ := m.land(t, "bob", b, nil)
		if res.State != domain.SideEffectCommitted || m.runs(t) != 0 {
			t.Fatalf("state %s, go test runs %d; want a replay and no test", res.State, m.runs(t))
		}
	})
	t.Run("no module at the root", func(t *testing.T) {
		repo := testRepository(t)
		oid := deliver(t, repo, "fleet/bob", "main", "b/b.go", "package b\n", "A <a@example.invalid>")
		testGit(t, repo, "checkout", "main")
		deliver(t, repo, "fleet/alice", "main", "b/c.go", "package b\n", "B <b@example.invalid>")
		testGit(t, repo, "checkout", "main")
		testGit(t, repo, "merge", "--ff-only", "fleet/alice")
		res, client := combinedModule{repo: repo}.land(t, "bob", oid, nil)
		if res.State != domain.SideEffectCommitted {
			t.Fatalf("result = %+v, want a plain replay", res)
		}
		if last := client.recordSideEffect[len(client.recordSideEffect)-1]; !strings.Contains(last.Reason, "combined test skipped: no Go module") {
			t.Fatalf("reason = %q, want it to say that nothing was tested", last.Reason)
		}
	})
}

func TestReplayWithScopedGoMarkerUsesGoDefault(t *testing.T) {
	m := newCombinedModule(t)
	m.checks = []domain.Check{{ID: domain.ScopedCheckID, Kind: domain.CheckProbe, Required: true, Spec: domain.ScopedCheckSpec}}
	b := m.branch(t, "bob", "add test", map[string]string{"b/extra_test.go": "package b\n\nimport \"testing\"\n\nfunc TestExtra(t *testing.T) {}\n"})
	m.commit(t, "touch a", map[string]string{"a/a.go": "package a\n\nfunc Limit() int { return 5 + 5 }\n"})

	res, _ := m.land(t, "bob", b, nil)
	if runs := m.runs(t); res.State != domain.SideEffectCommitted || runs != 1 {
		t.Fatalf("state %s, go test runs %d; want a committed replay tested once", res.State, runs)
	}
}

// The declared scoped check still tests the merged code when another command check passes there.
func TestReplayRunsScopedGoBesideOtherChecks(t *testing.T) {
	m := newCombinedModule(t)
	m.checks = []domain.Check{
		{ID: "vet", Kind: domain.CheckProbe, Required: true, Spec: "go vet ./..."},
		{ID: domain.ScopedCheckID, Kind: domain.CheckProbe, Required: true, Spec: domain.ScopedCheckSpec},
	}
	a, b := m.timeline(t)
	res, client := m.land(t, "bob", b, nil)
	last := client.recordSideEffect[len(client.recordSideEffect)-1]
	if tip, failures, ok := merge.ParseCombinedFailure(last.Reason); res.State != domain.SideEffectFenceRejected || !ok || tip != a ||
		!strings.Contains(failures, "example.invalid/m/b: TestDoubleIsTwice") {
		t.Fatalf("state %s, reason %q; want a rejection that names the failed test", res.State, last.Reason)
	}
	if got := testGit(t, m.repo, "rev-parse", "main"); got != a {
		t.Fatalf("main = %s, want it to stay at %s", got, a)
	}
}

// A command check of the item takes the place of go test in a Go module, also when neither side
// changes a Go file.
func TestCheckOfTheItemReplacesTheGoDefault(t *testing.T) {
	m := newCombinedModule(t)
	m.checks = []domain.Check{{ID: "config", Kind: domain.CheckProbe, Required: true, Spec: "! { test -e alice.conf && test -e bob.conf; }"}}
	b := m.branch(t, "bob", "add bob", map[string]string{"bob.conf": "bob\n"})
	m.commit(t, "add alice", map[string]string{"alice.conf": "alice\n"})
	res, client := m.land(t, "bob", b, nil)
	last := client.recordSideEffect[len(client.recordSideEffect)-1]
	if _, failures, ok := merge.ParseCombinedFailure(last.Reason); res.State != domain.SideEffectFenceRejected || !ok || !strings.Contains(failures, "config: ") {
		t.Fatalf("state %s, reason %q; want a rejection that names the check", res.State, last.Reason)
	}
	if m.runs(t) != 0 {
		t.Fatalf("go test ran %d times beside the check", m.runs(t))
	}
}

// The command checks of the item judge the replayed delivery: a check that fails there and
// passes on the tip rejects it, one that fails on the tip as well does not.
func TestReplayIsTestedWithTheChecksOfTheItem(t *testing.T) {
	for _, tc := range []struct {
		name, spec string
		want       domain.SideEffectState
	}{
		{"passes", "test -e alice.txt && test -e bob.txt", domain.SideEffectCommitted},
		{"fails only together", "! { test -e alice.txt && test -e bob.txt; }", domain.SideEffectFenceRejected},
		{"fails on the tip too", "test ! -e alice.txt", domain.SideEffectCommitted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := combinedModule{repo: testRepository(t), checks: []domain.Check{{ID: "fits", Kind: domain.CheckProbe, Required: true, Spec: tc.spec}}}
			b := m.branch(t, "bob", "add bob", map[string]string{"bob.txt": "bob\n"})
			a := m.commit(t, "add alice", map[string]string{"alice.txt": "alice\n"})
			res, client := m.land(t, "bob", b, nil)
			last := client.recordSideEffect[len(client.recordSideEffect)-1]
			if res.State != tc.want || strings.Contains(last.Reason, "skipped") {
				t.Fatalf("state %s, reason %q; want %s after a test", res.State, last.Reason, tc.want)
			}
			if tip, failures, ok := merge.ParseCombinedFailure(last.Reason); ok != (tc.want == domain.SideEffectFenceRejected) || ok && (tip != a || !strings.Contains(failures, "fits: ")) {
				t.Fatalf("reason = %q, want the tip and the failed check only for a rejection", last.Reason)
			}
		})
	}
}

func TestReplayRejectionKeepsTheFailedCheckOutput(t *testing.T) {
	root := t.TempDir()
	log := filepath.Join(root, "runs")
	spec := "if test -e alice.txt && test -e bob.txt; then echo run >> " + domain.ShellQuote(log) +
		"; if test $(wc -l < " + domain.ShellQuote(log) + ") -eq 1; then echo first-candidate; exit 7; fi" +
		"; head -c 5000000 /dev/zero | tr '\\000' x; echo second-candidate; exit 7; fi; echo base-passed"
	m := combinedModule{repo: testRepository(t), checks: []domain.Check{{ID: "fits", Kind: domain.CheckProbe, Required: true, Spec: spec}}}
	commit := m.branch(t, "bob", "add bob", map[string]string{"bob.txt": "bob\n"})
	m.commit(t, "add alice", map[string]string{"alice.txt": "alice\n"})
	client := &fakeKernelClient{checkResult: kernel.CheckSideEffectResult{Allowed: true}}
	for _, casRoot := range []string{root, filepath.Join(root, "runs")} {
		a := New(Config{NodeID: "node", CASRoot: casRoot}, client, nil, nil,
			merge.NewRunner(NewLocalGit(client), NewFence(client)), nil, fixedClock{baseTime}).(*agent)
		candidate := merge.Candidate{DossierID: "bob", RunID: "worker", IntentRev: 1, Branch: "fleet/bob",
			CommitOID: commit, TargetRef: "refs/heads/main", Checks: m.checks}
		run := domain.Run{ID: "merge-1", Role: domain.RunMerge, LeaseEpoch: 1, IntentRev: 1}
		receipt := a.executeMergeBatch(t.Context(), run, mergeBatchInput{Batch: merge.Batch{
			RepoID: "repo", TargetRef: candidate.TargetRef, Candidates: []merge.Candidate{candidate},
		}}, m.repo, "")
		last := client.recordSideEffect[len(client.recordSideEffect)-1]
		if receipt.Outcome != domain.RunFailed || last.State != domain.SideEffectFenceRejected ||
			!strings.Contains(last.Reason, "fits: exit code 7 after ") {
			t.Fatalf("receipt = %+v, rejection = %q", receipt, last.Reason)
		}
		_, hash, found := strings.Cut(strings.TrimSuffix(last.Reason, ")"), "cas:sha256:")
		if casRoot != root {
			if found || !strings.Contains(last.Reason, "output could not be stored") {
				t.Fatalf("unwritable store: %q", last.Reason)
			}
			continue
		}
		if !found {
			t.Fatalf("missing output reference in %q", last.Reason)
		}
		body := readFile(t, root, hash)
		_, body, _ = strings.Cut(body, "acceptance_receipt\x001\x00")
		var output struct{ Stdout string }
		if err := json.Unmarshal([]byte(body), &output); err != nil {
			t.Fatal(err)
		}
		body = output.Stdout
		if !strings.Contains(body, "second-candidate") || strings.Contains(body, "first-candidate") ||
			strings.Contains(body, "base-passed") || !strings.Contains(body, "[output cut]") {
			t.Fatalf("wrong output (tail %q)", body[len(body)-min(len(body), 120):])
		}
	}
}

// movingGit advances main right after a passing VerifyTempRef, as if another item merged
// while go test ran.
type movingGit struct {
	merge.Git
	advance func(call int)
	calls   int
}

func (g *movingGit) VerifyTempRef(ctx context.Context, repoRoot, tempRef, tip string, c merge.Candidate) error {
	if err := g.Git.VerifyTempRef(ctx, repoRoot, tempRef, tip, c); err != nil {
		return err
	}
	g.calls++
	g.advance(g.calls)
	return nil
}

func TestMainMovingDuringCombinedTest(t *testing.T) {
	// B touches b; A (already on main) touches b too, so B overlaps and is tested.
	setup := func(t *testing.T) (combinedModule, string) {
		m := newCombinedModule(t)
		b := m.branch(t, "bob", "add test", map[string]string{"b/extra_test.go": "package b\n\nimport \"testing\"\n\nfunc TestExtra(t *testing.T) {}\n"})
		m.commit(t, "touch b", map[string]string{"b/b.go": "package b\n\nimport \"example.invalid/m/a\"\n\nfunc Double() int { return a.Limit() * 2 }\n"})
		return m, b
	}
	move := func(m combinedModule, file, body string) func(int) {
		return func(call int) {
			m.commit(t, fmt.Sprintf("move %d", call), map[string]string{file: fmt.Sprintf("%s// %d\n", body, call)})
		}
	}
	bBody := "package b\n\nimport \"example.invalid/m/a\"\n\nfunc Double() int { return a.Limit() * 2 }\n"
	cBody := "package c\n\nfunc One() int { return 1 }\n"

	t.Run("overlapping commit", func(t *testing.T) {
		m, b := setup(t)
		git := &movingGit{}
		git.advance = func(call int) {
			if call == 1 {
				move(m, "b/b.go", bBody)(call)
			}
		}
		res, _ := m.land(t, "bob", b, func(g merge.Git) merge.Git { git.Git = g; return git })
		if res.State != domain.SideEffectCommitted || m.runs(t) != 2 {
			t.Fatalf("state %s, go test runs %d; want a retest after the overlapping move", res.State, m.runs(t))
		}
	})
	t.Run("unrelated commit", func(t *testing.T) {
		m, b := setup(t)
		git := &movingGit{}
		git.advance = func(call int) {
			if call == 1 {
				move(m, "c/c.go", cBody)(call)
			}
		}
		res, _ := m.land(t, "bob", b, func(g merge.Git) merge.Git { git.Git = g; return git })
		if res.State != domain.SideEffectCommitted || m.runs(t) != 1 {
			t.Fatalf("state %s, go test runs %d; want no retest after an unrelated move", res.State, m.runs(t))
		}
	})
	t.Run("limit", func(t *testing.T) {
		m, b := setup(t)
		git := &movingGit{}
		git.advance = func(call int) { move(m, "b/b.go", bBody)(call) }
		res, _ := m.land(t, "bob", b, func(g merge.Git) merge.Git { git.Git = g; return git })
		if res.State != domain.SideEffectFenceRejected || !res.StaleBase || m.runs(t) != git.calls || git.calls < 2 {
			t.Fatalf("result = %+v, go test runs %d, builds %d; want a stale base after every overlapping move was retested", res, m.runs(t), git.calls)
		}
	})
}
