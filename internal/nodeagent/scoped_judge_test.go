package nodeagent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
)

const (
	passingTest = "package %s\n\nimport \"testing\"\n\nfunc TestIt(t *testing.T) {}\n"
	failingTest = "package %s\n\nimport \"testing\"\n\nfunc TestIt(t *testing.T) { t.Fatal(\"broken\") }\n"
	brokenBuild = "package %s\n\nfunc Broken() int { return missing }\n"
	goModule    = "go.mod"
)

func pkgFile(format, name string) string { return strings.ReplaceAll(format, "%s", name) }

type scopedFixture struct {
	worktree, base, casRoot string
	verifier                plugin.Verifier
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		path := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=alice", "-c", "user.email=alice@example.invalid"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// newScopedFixture commits base, then delivery on top of it, in one throwaway Go module.
func newScopedFixture(t *testing.T, base, delivery map[string]string) scopedFixture {
	t.Helper()
	dir := t.TempDir()
	base[goModule] = "module example.invalid/scoped\n\ngo 1.21\n"
	writeFiles(t, dir, base)
	gitIn(t, dir, "init", "-q")
	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "commit", "-q", "-m", "base")
	baseOID := gitIn(t, dir, "rev-parse", "HEAD")
	writeFiles(t, dir, delivery)
	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "commit", "-q", "-m", "delivery")
	casRoot := t.TempDir()
	return scopedFixture{worktree: dir, base: baseOID, casRoot: casRoot, verifier: plugin.NewCommandVerifier(casRoot)}
}

func (f scopedFixture) verify(t *testing.T) plugin.VerifyResult {
	t.Helper()
	check, err := ScopedVerifyCheck(context.Background(), f.worktree, f.base)
	if err != nil || check == nil {
		t.Fatalf("ScopedVerifyCheck = %v, %v", check, err)
	}
	res, err := f.verifier.Verify(context.Background(), plugin.VerifyRequest{
		RunID: "run-alice", LeaseEpoch: 1, DossierID: "d-alice", IntentRev: 1,
		DeliverySHA256: domain.Hash(strings.Repeat("a", 64)), Check: *check, Worktree: f.worktree, BaseOID: f.base,
	})
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	return res
}

func (f scopedFixture) evidence(t *testing.T, res plugin.VerifyResult) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.casRoot, string(res.Evidence[0].SHA256)))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestScopedRegressionIsReported(t *testing.T) {
	f := newScopedFixture(t,
		map[string]string{"a/a.go": "package a\n", "a/a_test.go": pkgFile(passingTest, "a")},
		map[string]string{"a/a_test.go": pkgFile(failingTest, "a"), "n/n.go": "package n\n", "n/n_test.go": pkgFile(failingTest, "n")})
	res := f.verify(t)
	if res.Result != domain.VerificationFail || !res.Regression {
		t.Fatalf("result = %v regression = %v, want a reported regression", res.Result, res.Regression)
	}
	ev := f.evidence(t, res)
	for _, pkg := range []string{"example.invalid/scoped/a", "example.invalid/scoped/n"} {
		if !strings.Contains(ev, pkg) {
			t.Fatalf("evidence does not name regression %s:\n%s", pkg, ev)
		}
	}
	if !reportsRegression(domain.Check{ID: domain.ScopedCheckID}, res) {
		t.Fatal("the node does not report the regression as a probe")
	}
}

func TestScopedFailureWithoutRegressionIsNotReported(t *testing.T) {
	t.Run("pass on the second run", func(t *testing.T) {
		flaky := "package a\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestIt(t *testing.T) {\n" +
			"\tif _, err := os.Stat(\"seen.marker\"); err != nil {\n\t\t_ = os.WriteFile(\"seen.marker\", nil, 0o600)\n\t\tt.Fatal(\"first run\")\n\t}\n}\n"
		f := newScopedFixture(t,
			map[string]string{"a/a.go": "package a\n", "a/a_test.go": pkgFile(passingTest, "a")},
			map[string]string{"a/a_test.go": flaky})
		res := f.verify(t)
		if res.Result != domain.VerificationFail || res.Regression || reportsRegression(domain.Check{ID: domain.ScopedCheckID}, res) {
			t.Fatalf("result = %v regression = %v, want an unreported failure", res.Result, res.Regression)
		}
	})
	t.Run("base fails too", func(t *testing.T) {
		f := newScopedFixture(t,
			map[string]string{"a/a.go": "package a\n", "a/a_test.go": pkgFile(failingTest, "a")},
			map[string]string{"a/a.go": "package a\n\nconst X = 1\n"})
		res := f.verify(t)
		if res.Result != domain.VerificationFail || res.Regression {
			t.Fatalf("result = %v regression = %v, want an unreported failure", res.Result, res.Regression)
		}
		if ev := f.evidence(t, res); !strings.Contains(ev, `"skipped_broken_base":["example.invalid/scoped/a"]`) {
			t.Fatalf("evidence does not record the skipped package:\n%s", ev)
		}
	})
}

func TestScopedCheckJudgesPackagesSeparately(t *testing.T) {
	f := newScopedFixture(t,
		map[string]string{
			"x/x.go": pkgFile(brokenBuild, "x"), "x/x_test.go": pkgFile(passingTest, "x"),
			"y/y.go": "package y\n", "y/y_test.go": pkgFile(passingTest, "y"),
		},
		map[string]string{
			"x/x.go": "package x\n", "x/x_test.go": pkgFile(failingTest, "x"),
			"y/y_test.go": pkgFile(failingTest, "y"),
		})
	res := f.verify(t)
	if !res.Regression {
		t.Fatal("the regression in y was hidden by the package that does not compile on the base")
	}
	ev := f.evidence(t, res)
	if !strings.Contains(ev, `"regressions":["example.invalid/scoped/y"]`) ||
		!strings.Contains(ev, `"skipped_broken_base":["example.invalid/scoped/x"]`) {
		t.Fatalf("evidence must report only y and skip x:\n%s", ev)
	}
}

// The scoped check is judged by running, never by reusing a result recorded for the same
// tree and command: only an untracked file differs between the two verifies.
func TestScopedCheckNeverReusesRecordedResult(t *testing.T) {
	guarded := "package a\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestIt(t *testing.T) {\n" +
		"\tif _, err := os.Stat(\"fail.marker\"); err == nil {\n\t\tt.Fatal(\"marked\")\n\t}\n}\n"
	f := newScopedFixture(t,
		map[string]string{"a/a.go": "package a\n", "a/a_test.go": pkgFile(passingTest, "a")},
		map[string]string{"a/a_test.go": guarded})
	marker := filepath.Join(f.worktree, "a", "fail.marker")
	writeFiles(t, f.worktree, map[string]string{"a/fail.marker": "x"})
	if res := f.verify(t); !res.Regression {
		t.Fatalf("marked tree: result = %v regression = %v, want a regression", res.Result, res.Regression)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if res := f.verify(t); res.Result != domain.VerificationPass || res.ReusedFrom != "" {
		t.Fatalf("unmarked tree: result = %v reused = %q, want a fresh pass", res.Result, res.ReusedFrom)
	}
}
