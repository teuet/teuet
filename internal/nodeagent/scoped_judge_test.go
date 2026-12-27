package nodeagent

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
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
	out, err := merge.RunGitCombined(t.Context(), func() *exec.Cmd {
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-c", "user.name=alice", "-c", "user.email=alice@example.invalid"}, args...)...)
		cmd.Dir = dir
		return cmd
	})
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
	gitIn(t, dir, "commit", "-q", "--allow-empty", "-m", "delivery")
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
	if verdict, report := checkVerdict(domain.Check{ID: domain.ScopedCheckID}, res, false); verdict != domain.VerificationFail || !report {
		t.Fatal("the node does not report the regression as a probe")
	}
}

func TestScopedCheckComparesFailuresOnRedBase(t *testing.T) {
	const pkg = "example.invalid/scoped/a"
	const named = "package a\nimport \"testing\"\nfunc TestAlice(t *testing.T) { t.Fatal(\"broken\") }\n"
	const extra = "func TestBob(t *testing.T) { t.Fatal(\"new failure\") }\n"
	const subtest = "package a\nimport \"testing\"\nfunc TestAlice(t *testing.T) {\n" +
		"t.Run(\"existing\", func(t *testing.T) { t.Fatal(\"broken\") })\n"
	const unnamed = "package a\nimport (\"os\"; \"testing\")\nfunc TestMain(*testing.M) { os.Exit(1) }\n"
	for _, tc := range []struct {
		name, base, delivery, reason string
		result                       domain.VerificationResult
	}{
		{"new failure", named, named + extra, "regressions: " + pkg + ".TestBob", domain.VerificationFail},
		{"same failure", named, named, "red on the base already, skipped: " + pkg + ".TestAlice", domain.VerificationPass},
		{"new subtest failure", subtest + "}\n", subtest + "t.Run(\"new\", func(t *testing.T) { t.Fatal(\"broken\") })\n}\n", "regressions: " + pkg + ".TestAlice/new", domain.VerificationFail},
		{"base does not compile", pkgFile(brokenBuild, "a"), named, "base did not build", domain.VerificationInconclusive},
		{"repair compiles and passes", pkgFile(brokenBuild, "a"), pkgFile(passingTest, "a"), "", domain.VerificationPass},
		{"base names no tests", unnamed, named, "base named no failing tests", domain.VerificationInconclusive},
		{"delivery names no tests", named, unnamed, "delivery named no failing tests", domain.VerificationInconclusive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newScopedFixture(t,
				map[string]string{"a/a.go": "package a\n", "a/a_test.go": tc.base},
				map[string]string{"a/a.go": "package a\nconst Changed = 1\n", "a/a_test.go": tc.delivery})
			res := f.verify(t)
			verdict, report := checkVerdict(domain.Check{ID: domain.ScopedCheckID}, res, false)
			if verdict != tc.result || !report || res.Regression != (tc.result == domain.VerificationFail) {
				t.Fatalf("verdict = %v, report = %t, regression = %t, want reported %v", verdict, report, res.Regression, tc.result)
			}
			ev := f.evidence(t, res)
			if !strings.Contains(ev, tc.reason) {
				t.Fatalf("evidence does not contain %q:\n%s", tc.reason, ev)
			}
			if tc.name == "new failure" && !strings.Contains(ev, "red on the base already, skipped: "+pkg+".TestAlice") {
				t.Fatalf("evidence does not show the shared failure alongside the regression:\n%s", ev)
			}
		})
	}
}

func TestScopedRetryRunsOnlyNamedTests(t *testing.T) {
	const base = `package a
import ("os"; "testing")
func record(t *testing.T, tree string) {
	f, err := os.OpenFile(os.Getenv("SCOPED_CALLS"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil { t.Fatal(err) }
	defer f.Close()
	if _, err := f.WriteString(tree + " " + t.Name() + "\n"); err != nil { t.Fatal(err) }
}
func TestAlice(t *testing.T) {
	record(t, "base")
	t.Run("shared", func(t *testing.T) { t.Fatal("broken") })
}
func TestAliceExtra(t *testing.T) { record(t, "base") }
`
	delivery := strings.ReplaceAll(base, `record(t, "base")`, `record(t, "delivery")`) + `
func TestBob(t *testing.T) { record(t, "delivery"); t.Fatal("new test") }
func TestCarol(t *testing.T) {
	record(t, "delivery")
	if _, err := os.Stat("seen"); os.IsNotExist(err) {
		if err := os.WriteFile("seen", nil, 0600); err != nil { t.Fatal(err) }
		t.Fatal("first run only")
	}
}
`
	log := filepath.Join(t.TempDir(), "calls")
	t.Setenv("SCOPED_CALLS", log)
	f := newScopedFixture(t, map[string]string{"a/a_test.go": base}, map[string]string{"a/a_test.go": delivery})
	res := f.verify(t)
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.FieldsFunc(strings.TrimSpace(string(calls)), func(r rune) bool { return r == '\n' })
	slices.Sort(got)
	want := []string{"base TestAlice", "delivery TestAlice", "delivery TestAlice", "delivery TestAliceExtra",
		"delivery TestBob", "delivery TestBob", "delivery TestCarol", "delivery TestCarol"}
	if !slices.Equal(got, want) {
		t.Fatalf("test executions = %q, want %q", got, want)
	}
	ev := f.evidence(t, res)
	for _, want := range []string{"example.invalid/scoped/a.TestAlice/shared", "regressions: example.invalid/scoped/a.TestBob",
		`"wavering_tests":["TestCarol"]`} {
		if !res.Regression || !strings.Contains(ev, want) {
			t.Fatalf("regression = %t, want %q in receipt:\n%s", res.Regression, want, ev)
		}
	}
}

func TestScopedRetryVerdict(t *testing.T) {
	t.Run("pass on the second run", func(t *testing.T) {
		flaky := "package a\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestIt(t *testing.T) {\n" +
			"\tif _, err := os.Stat(\"seen.marker\"); err != nil {\n\t\t_ = os.WriteFile(\"seen.marker\", nil, 0o600)\n\t\tt.Fatal(\"first run\")\n\t}\n}\n"
		f := newScopedFixture(t,
			map[string]string{"a/a.go": "package a\n", "a/a_test.go": pkgFile(passingTest, "a")},
			map[string]string{"a/a_test.go": flaky})
		res := f.verify(t)
		verdict, report := checkVerdict(domain.Check{ID: domain.ScopedCheckID}, res, false)
		if res.Result != domain.VerificationPass || res.Regression || verdict != domain.VerificationPass || !report {
			t.Fatalf("result = %v regression = %v, want a reported pass:\n%s", res.Result, res.Regression, f.evidence(t, res))
		}
		if ev := f.evidence(t, res); !strings.Contains(ev, "--- FAIL: TestIt") ||
			!strings.Contains(ev, `"unstable":["example.invalid/scoped/a"]`) {
			t.Fatalf("receipt does not identify the wavering test and package:\n%s", ev)
		}
	})
	t.Run("base fails too", func(t *testing.T) {
		f := newScopedFixture(t,
			map[string]string{"a/a.go": "package a\n", "a/a_test.go": pkgFile(failingTest, "a")},
			map[string]string{"a/a.go": "package a\n\nconst X = 1\n"})
		res := f.verify(t)
		if res.Result != domain.VerificationPass || res.Regression {
			t.Fatalf("result = %v regression = %v, want a pass with the base failure skipped", res.Result, res.Regression)
		}
		if ev := f.evidence(t, res); !strings.Contains(ev, `"skipped_broken_base":["example.invalid/scoped/a"]`) {
			t.Fatalf("evidence does not record the skipped package:\n%s", ev)
		}
	})
}

// A removed package is not tested itself; what used it is, and a forgotten import fails.
func TestScopedCheckOfRemovedPackage(t *testing.T) {
	const module = "example.invalid/scoped/"
	importing := func(name, dep string) string {
		return "package " + name + "\n\nimport _ \"" + module + dep + "\"\n"
	}
	remove := func(t *testing.T, base, delivery map[string]string) scopedFixture {
		t.Helper()
		base["gone/gone.go"] = "package gone\n"
		base["gone/gone_test.go"] = pkgFile(passingTest, "gone")
		f := newScopedFixture(t, base, delivery)
		gitIn(t, f.worktree, "rm", "-q", "-r", "gone")
		gitIn(t, f.worktree, "commit", "-q", "--amend", "--allow-empty", "-m", "delivery")
		return f
	}
	base := func() map[string]string {
		return map[string]string{
			"user/user.go": importing("user", "gone"), "user/user_test.go": pkgFile(passingTest, "user"),
			"top/top.go": importing("top", "user"), "top/top_test.go": pkgFile(passingTest, "top"),
			"other/other.go": "package other\n",
		}
	}

	t.Run("import dropped", func(t *testing.T) {
		f := remove(t, base(), map[string]string{"user/user.go": "package user\n"})
		check, err := ScopedVerifyCheck(t.Context(), f.worktree, f.base)
		if err != nil || check == nil || check.Spec != "go test "+module+"top "+module+"user" {
			t.Fatalf("ScopedVerifyCheck = %+v, %v, want top and user only", check, err)
		}
		if res := f.verify(t); res.Result != domain.VerificationPass {
			t.Fatalf("result = %v, want pass:\n%s", res.Result, f.evidence(t, res))
		}
	})
	t.Run("import forgotten", func(t *testing.T) {
		files := base()
		files["intest/intest.go"] = "package intest\n"
		files["intest/intest_test.go"] = importing("intest", "gone")
		f := remove(t, files, nil)
		res := f.verify(t)
		want := `"regressions":["` + module + `intest","` + module + `top","` + module + `user"]`
		if ev := f.evidence(t, res); !res.Regression || !strings.Contains(ev, want) {
			t.Fatalf("regression = %v, want %s:\n%s", res.Regression, want, ev)
		}
	})
	t.Run("nothing left to test", func(t *testing.T) {
		f := remove(t, map[string]string{"other/other.go": "package other\n"}, nil)
		if check, err := ScopedVerifyCheck(t.Context(), f.worktree, f.base); err != nil || check != nil {
			t.Fatalf("ScopedVerifyCheck = %+v, %v, want no check", check, err)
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
	if !strings.Contains(ev, `"regressions":["example.invalid/scoped/y.TestIt"]`) ||
		!strings.Contains(ev, `"skipped_broken_base":["example.invalid/scoped/x"]`) {
		t.Fatalf("evidence must report only y and skip x:\n%s", ev)
	}
}

// An undeclared scoped check is judged by running, never by reusing a result recorded for the
// same tree and command: only an untracked file differs between the two verifies.
func TestUndeclaredScopedCheckNeverReusesRecordedResult(t *testing.T) {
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

func storeCommitEnvelope(t *testing.T, casRoot, oid string) domain.Hash {
	t.Helper()
	body := []byte("commit\x001\x00" + oid + "\n")
	sum := sha256.Sum256(body)
	hash := domain.Hash(hex.EncodeToString(sum[:]))
	if err := os.WriteFile(filepath.Join(casRoot, string(hash)), body, 0o600); err != nil {
		t.Fatal(err)
	}
	return hash
}

func scopedEvidenceForReceipt(t *testing.T, casRoot string, receipt kernel.RunReceipt) (spec string, evidence string) {
	t.Helper()
	for _, art := range receipt.Artifacts {
		if art.Type != domain.ArtifactAcceptanceReceipt {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(casRoot, string(art.SHA256)))
		if err != nil {
			t.Fatal(err)
		}
		prefix, _ := cas.Envelope(art.Type, art.SchemaVer, nil)
		body, ok := bytes.CutPrefix(raw, prefix)
		if !ok {
			t.Fatalf("acceptance receipt %s lacks its CAS envelope", art.SHA256)
		}
		var hdr struct {
			CheckID   domain.ID `json:"check_id"`
			CheckSpec string    `json:"check_spec"`
		}
		if err := json.Unmarshal(body, &hdr); err == nil && hdr.CheckID == domain.ScopedCheckID {
			return hdr.CheckSpec, string(body)
		}
	}
	t.Fatalf("no scoped evidence artifact in receipt: %+v", receipt.Artifacts)
	return "", ""
}

func TestScopedCheckIgnoresFailuresRepairedOnMain(t *testing.T) {
	repo := t.TempDir()
	writeFiles(t, repo, map[string]string{
		goModule:                    "module example.invalid/alice\n\ngo 1.21\n",
		"broken/broken.go":          "package broken\n",
		"broken/broken_test.go":     pkgFile(failingTest, "broken"),
		"clean/clean.go":            "package clean\n",
		"clean/clean_test.go":       pkgFile(passingTest, "clean"),
		"mainonly/mainonly.go":      "package mainonly\n",
		"mainonly/mainonly_test.go": pkgFile(passingTest, "mainonly"),
	})
	gitIn(t, repo, "init", "-q", "-b", "main")
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-q", "-m", "base")
	baseOID := gitIn(t, repo, "rev-parse", "HEAD")
	gitIn(t, repo, "branch", "release")

	// Delivery 1 branches from the older base and touches broken (which already fails on base).
	gitIn(t, repo, "checkout", "-q", "-b", "alice-delivery", baseOID)
	writeFiles(t, repo, map[string]string{"broken/broken.go": "package broken\n\nconst Alice = 1\n"})
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-q", "-m", "alice delivery")
	deliveryNoRegOID := gitIn(t, repo, "rev-parse", "HEAD")

	// Delivery 2 also branches from the older base, touches broken, and breaks clean.
	gitIn(t, repo, "checkout", "-q", "-b", "bob-delivery", baseOID)
	writeFiles(t, repo, map[string]string{
		"broken/broken.go":    "package broken\n\nconst Bob = 1\n",
		"clean/clean_test.go": pkgFile(failingTest, "clean"),
	})
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-q", "-m", "bob delivery")
	deliveryNewRegOID := gitIn(t, repo, "rev-parse", "HEAD")

	// Main advances: repairs broken and modifies mainonly.
	gitIn(t, repo, "checkout", "-q", "main")
	writeFiles(t, repo, map[string]string{
		"broken/broken_test.go": pkgFile(passingTest, "broken"),
		"mainonly/mainonly.go":  "package mainonly\n\nconst MainOnly = 1\n",
		"repaired.marker":       "repaired\n",
	})
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-q", "-m", "main repairs broken")

	// Fix-forward delivery builds on main (after main repaired broken) and breaks broken again.
	gitIn(t, repo, "checkout", "-q", "-b", "alice-fixforward", "main")
	writeFiles(t, repo, map[string]string{
		"broken/broken_test.go": pkgFile(failingTest, "broken"),
		"repair.txt":            "repair\n",
	})
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-q", "-m", "alice fix-forward breaks broken")
	deliveryFixForwardOID := gitIn(t, repo, "rev-parse", "HEAD")
	// Clean delivery builds on main and touches clean (which passes).
	// Log a per-run string in clean_test.go so Go's test cache does not turn the duration into "(cached)".
	gitIn(t, repo, "checkout", "-q", "-b", "alice-pass", "main")
	writeFiles(t, repo, map[string]string{
		"clean/clean_test.go": fmt.Sprintf("package clean\n\nimport \"testing\"\n\nfunc TestPass(t *testing.T) { t.Log(%q) }\n", t.TempDir()),
	})
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-q", "-m", "alice clean change")
	deliveryPassOID := gitIn(t, repo, "rev-parse", "HEAD")
	gitIn(t, repo, "checkout", "-q", "main")

	casRoot := t.TempDir()
	ag := New(Config{
		NodeID:    "node-1",
		RepoRoots: map[domain.ID]string{"repo-1": repo},
		CASRoot:   casRoot,
	}, &fakeKernelClient{}, nil, NewGitWorktreeManager(t.TempDir()), nil, plugin.NewCommandVerifier(casRoot), fixedClock{baseTime}).(*agent)

	defaultChecks := []domain.Check{{ID: "ok", Kind: domain.CheckProbe, Spec: "true", Required: true}}
	runVerify := func(runID, dossierID domain.ID, commitOID, baseRef string, checks []domain.Check) kernel.RunReceipt {
		t.Helper()
		commitHash := storeCommitEnvelope(t, casRoot, commitOID)
		brief, err := json.Marshal(verifyBriefPayload{
			DeliverySHA256: commitHash,
			CommitSHA256:   commitHash,
			RepoID:         "repo-1",
			BaseRef:        baseRef,
			Checks:         checks,
		})
		if err != nil {
			t.Fatal(err)
		}
		run := domain.Run{ID: runID, Role: domain.RunVerifier, DossierID: ptr(dossierID), IntentRev: 1, LeaseEpoch: 1}
		return ag.executeRun(t.Context(), run, kernel.PullLeaseResult{Brief: string(brief)})
	}

	t.Run("failure repaired on main is not a regression and main-only package is out of scope", func(t *testing.T) {
		receipt := runVerify("run-alice", "d-alice", deliveryNoRegOID, "refs/heads/main", defaultChecks)
		if receipt.Outcome != domain.RunSucceeded {
			t.Fatalf("outcome = %v (%+v), want succeeded", receipt.Outcome, receipt)
		}
		if !slices.ContainsFunc(receipt.Probes, func(p kernel.ProbeEvidence) bool {
			return p.CheckID == domain.ScopedCheckID && p.Result == domain.VerificationPass
		}) {
			t.Fatalf("missing scoped pass: %+v", receipt.Probes)
		}
		if !slices.Equal(receipt.PackagesBrokenOnBase, []string{"example.invalid/alice/broken"}) {
			t.Fatalf("PackagesBrokenOnBase = %v, want [example.invalid/alice/broken]", receipt.PackagesBrokenOnBase)
		}
		spec, ev := scopedEvidenceForReceipt(t, casRoot, receipt)
		if strings.Contains(spec, "example.invalid/alice/mainonly") {
			t.Fatalf("main-only package leaked into scoped check spec: %s", spec)
		}
		if !strings.Contains(ev, `"skipped_broken_base":["example.invalid/alice/broken"]`) {
			t.Fatalf("evidence did not record broken base skip:\n%s", ev)
		}
	})

	t.Run("new failure in delivery is still a regression", func(t *testing.T) {
		receipt := runVerify("run-bob", "d-bob", deliveryNewRegOID, "refs/heads/main", defaultChecks)
		if receipt.Outcome != domain.RunSucceeded {
			t.Fatalf("outcome = %v (%+v), want succeeded", receipt.Outcome, receipt)
		}
		var found bool
		for _, p := range receipt.Probes {
			if p.CheckID == domain.ScopedCheckID {
				found = true
				if p.Result != domain.VerificationFail {
					t.Fatalf("scoped probe result = %v, want fail", p.Result)
				}
			}
		}
		if !found {
			t.Fatalf("expected scoped regression probe in receipt: %+v", receipt.Probes)
		}
		if !slices.Equal(receipt.PackagesBrokenOnBase, []string{"example.invalid/alice/broken"}) {
			t.Fatalf("PackagesBrokenOnBase = %v, want [example.invalid/alice/broken]", receipt.PackagesBrokenOnBase)
		}
		spec, ev := scopedEvidenceForReceipt(t, casRoot, receipt)
		if strings.Contains(spec, "example.invalid/alice/mainonly") {
			t.Fatalf("main-only package leaked into scoped check spec: %s", spec)
		}
		if !strings.Contains(ev, `"regressions":["example.invalid/alice/clean.TestIt"]`) {
			t.Fatalf("evidence missing clean regression:\n%s", ev)
		}
	})

	t.Run("fix-forward delivery breaking repaired package is a regression", func(t *testing.T) {
		checks := []domain.Check{{ID: "fob", Kind: domain.CheckProbe, Spec: "test -f repair.txt", Required: true, FailOnBase: true}}
		receipt := runVerify("run-fixforward", "d-alice", deliveryFixForwardOID, "refs/heads/main", checks)
		if receipt.Outcome != domain.RunSucceeded {
			t.Fatalf("outcome = %v (%+v), want succeeded", receipt.Outcome, receipt)
		}
		var foundFob, foundScoped bool
		for _, p := range receipt.Probes {
			switch p.CheckID {
			case "fob":
				foundFob = true
				if p.Result != domain.VerificationPass {
					t.Fatalf("fail_on_base probe result = %v, want pass against recorded base", p.Result)
				}
			case domain.ScopedCheckID:
				foundScoped = true
				if p.Result != domain.VerificationFail {
					t.Fatalf("scoped probe result = %v, want fail", p.Result)
				}
			}
		}
		if !foundFob {
			t.Fatalf("expected fail_on_base probe in receipt: %+v", receipt.Probes)
		}
		if !foundScoped {
			t.Fatalf("expected scoped regression probe in receipt: %+v", receipt.Probes)
		}
		if len(receipt.PackagesBrokenOnBase) != 0 {
			t.Fatalf("PackagesBrokenOnBase = %v, want empty", receipt.PackagesBrokenOnBase)
		}
		_, ev := scopedEvidenceForReceipt(t, casRoot, receipt)
		if !strings.Contains(ev, `"regressions":["example.invalid/alice/broken.TestIt"]`) {
			t.Fatalf("evidence missing broken regression:\n%s", ev)
		}
	})

	t.Run("the item's own protected branch is the base, not main", func(t *testing.T) {
		// The release branch keeps the state before the repair, so the marker exists on main only.
		checks := []domain.Check{{ID: "fob", Kind: domain.CheckProbe, Spec: "test -f repaired.marker", Required: true, FailOnBase: true}}
		// Release never had the repair, so there the delivery repeats what is on the branch and breaks nothing.
		for ref, want := range map[string]map[domain.ID]domain.VerificationResult{
			"refs/heads/release": {"fob": domain.VerificationPass, domain.ScopedCheckID: domain.VerificationPass},
			"refs/heads/main":    {"fob": domain.VerificationFail, domain.ScopedCheckID: domain.VerificationFail},
		} {
			got := map[domain.ID]domain.VerificationResult{}
			for _, p := range runVerify(domain.ID("run-"+filepath.Base(ref)), "d-bob", deliveryFixForwardOID, ref, checks).Probes {
				got[p.CheckID] = p.Result
			}
			if !maps.Equal(got, want) {
				t.Fatalf("%s: results = %v, want %v", ref, got, want)
			}
		}
	})

	t.Run("passing scoped go test reports timing probe", func(t *testing.T) {
		receipt := runVerify("run-pass", "d-alice", deliveryPassOID, "refs/heads/main", defaultChecks)
		if receipt.Outcome != domain.RunSucceeded {
			t.Fatalf("outcome = %v (%+v), want succeeded", receipt.Outcome, receipt)
		}
		var scoped *kernel.ProbeEvidence
		for i := range receipt.Probes {
			if receipt.Probes[i].CheckID == domain.ScopedCheckID {
				scoped = &receipt.Probes[i]
			}
		}
		if scoped == nil {
			t.Fatalf("expected passing scoped probe in receipt: %+v", receipt.Probes)
		}
		if scoped.Result != domain.VerificationPass {
			t.Fatalf("scoped probe result = %v, want pass", scoped.Result)
		}
		if scoped.DurationMs == nil || *scoped.DurationMs < 0 {
			t.Fatalf("scoped probe DurationMs = %v, want non-nil >= 0", scoped.DurationMs)
		}
		if _, ok := scoped.PackageDurations["example.invalid/alice/clean"]; !ok {
			t.Fatalf("scoped probe PackageDurations = %v, want example.invalid/alice/clean", scoped.PackageDurations)
		}
	})
}

// TestScopedCheckLooksAtEachRepository delivers over three repositories: one package that fails on
// its base, a new failure in another repository, which is not reported, and a repository without a base.
func TestScopedCheckLooksAtEachRepository(t *testing.T) {
	casRoot := t.TempDir()
	payload := verifyBriefPayload{
		Deliveries: map[domain.ID]domain.Hash{}, BaseRefs: map[domain.ID]string{"repo-3": "refs/heads/absent"},
		Checks: []domain.Check{{ID: "ok", Kind: domain.CheckProbe, Spec: "true", Required: true}},
	}
	roots := map[domain.ID]string{}
	for id, onBase := range map[domain.ID]string{"repo-1": failingTest, "repo-2": passingTest, "repo-3": failingTest} {
		repo := t.TempDir()
		module := "example.invalid/" + string(id)
		writeFiles(t, repo, map[string]string{
			goModule: "module " + module + "\n\ngo 1.21\n", "p/p.go": "package p\n", "p/p_test.go": pkgFile(onBase, "p"),
		})
		gitIn(t, repo, "init", "-q", "-b", "main")
		gitIn(t, repo, "add", "-A")
		gitIn(t, repo, "commit", "-q", "-m", "base")
		gitIn(t, repo, "checkout", "-q", "-b", "delivery")
		writeFiles(t, repo, map[string]string{"p/p.go": "package p\n\nconst P = 1\n", "p/p_test.go": pkgFile(failingTest, "p")})
		gitIn(t, repo, "add", "-A")
		gitIn(t, repo, "commit", "-q", "-m", "delivery")
		payload.Deliveries[id] = storeCommitEnvelope(t, casRoot, gitIn(t, repo, "rev-parse", "HEAD"))
		payload.BaseRefs[id] = cmp.Or(payload.BaseRefs[id], "refs/heads/main")
		gitIn(t, repo, "checkout", "-q", "main")
		roots[id] = repo
	}
	brief, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	ag := New(Config{NodeID: "node-1", RepoRoots: roots, CASRoot: casRoot}, &fakeKernelClient{}, nil,
		NewGitWorktreeManager(t.TempDir()), nil, plugin.NewCommandVerifier(casRoot), fixedClock{baseTime}).(*agent)
	run := domain.Run{ID: "run-1", Role: domain.RunVerifier, DossierID: ptr(domain.ID("d-1")), IntentRev: 1, LeaseEpoch: 1}
	receipt := ag.executeRun(t.Context(), run, kernel.PullLeaseResult{Brief: string(brief)})
	if receipt.Outcome != domain.RunSucceeded || len(receipt.Probes) != 1 || receipt.Probes[0].Result != domain.VerificationPass {
		t.Fatalf("receipt = %+v, want only the item's own check", receipt)
	}
	evidence, err := os.ReadFile(filepath.Join(casRoot, string(receipt.Probes[0].EvidenceSHA256)))
	if err != nil {
		t.Fatal(err)
	}
	for id, root := range roots {
		if want := gitIn(t, root, "rev-parse", "delivery") + " in " + string(id); !strings.Contains(string(evidence), want) {
			t.Errorf("evidence lacks the commit %q: %s", want, evidence)
		}
	}
	got := receipt.RepoPackagesBrokenOnBase
	if len(got) != 1 || !slices.Equal(got["repo-1"], []string{"example.invalid/repo-1/p"}) {
		t.Fatalf("packages broken on base = %v, want those of repo-1 only", got)
	}
}
