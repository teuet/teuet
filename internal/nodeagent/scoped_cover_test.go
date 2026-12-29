package nodeagent

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

func TestUndeclaredScopedCheckOmitsCoveredPackages(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	const mod = "example.invalid/cover"
	writeFiles(t, repo, map[string]string{
		goModule:            "module " + mod + "\n\ngo 1.21\n",
		"root.go":           "package root\n\nfunc Root() int { return 1 }\n",
		"root_test.go":      pkgFile(passingTest, "root"),
		"pkg/a/a.go":        "package a\n\nfunc A() int { return 1 }\n",
		"pkg/a/a_test.go":   pkgFile(passingTest, "a"),
		"pkg/b/b.go":        "package b\n\nimport \"" + mod + "/pkg/a\"\n\nfunc B() int { return a.A() }\n",
		"pkg/b/b_test.go":   pkgFile(passingTest, "b"),
		"other/c/c.go":      "package c\n\nimport \"" + mod + "/pkg/a\"\n\nfunc C() int { return a.A() }\n",
		"other/c/c_test.go": pkgFile(passingTest, "c"),
		"other/d/d.go":      "package d\n\nfunc D() int { return 1 }\n",
		"other/d/d_test.go": pkgFile(passingTest, "d"),
	})
	gitIn(t, repo, "init", "-q", "-b", "main")
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-q", "-m", "base")

	// Delivery modifies pkg/a, so scoped packages are pkg/a, pkg/b, and other/c.
	gitIn(t, repo, "checkout", "-q", "-b", "delivery")
	writeFiles(t, repo, map[string]string{
		"pkg/a/a.go": "package a\n\nfunc A() int { return 2 }\n",
	})
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-q", "-m", "delivery")
	deliveryOID := gitIn(t, repo, "rev-parse", "HEAD")

	// Delivery with a failing test in other/c (uncovered by pkg/...).
	gitIn(t, repo, "checkout", "-q", "-b", "delivery-fail-c", deliveryOID)
	writeFiles(t, repo, map[string]string{
		"other/c/c_test.go": pkgFile(failingTest, "c"),
	})
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-q", "-m", "break c")
	failCOID := gitIn(t, repo, "rev-parse", "HEAD")

	// Delivery with a failing test in pkg/a (covered by declared check).
	gitIn(t, repo, "checkout", "-q", "-b", "delivery-fail-a", deliveryOID)
	writeFiles(t, repo, map[string]string{
		"pkg/a/a_test.go": pkgFile(failingTest, "a"),
	})
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-q", "-m", "break a")
	failAOID := gitIn(t, repo, "rev-parse", "HEAD")

	// Delivery touching only the root package.
	gitIn(t, repo, "checkout", "-q", "-b", "delivery-root", "main")
	writeFiles(t, repo, map[string]string{
		"root.go": "package root\n\nfunc Root() int { return 2 }\n",
	})
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-q", "-m", "change root")
	rootOID := gitIn(t, repo, "rev-parse", "HEAD")

	gitIn(t, repo, "checkout", "-q", "main")

	casRoot := t.TempDir()
	runVerify := func(t *testing.T, runID domain.ID, oid string, checks []domain.Check) kernel.RunReceipt {
		t.Helper()
		commitHash := storeCommitEnvelope(t, casRoot, oid)
		brief, err := json.Marshal(verifyBriefPayload{
			RepoID:         "repo-1",
			BaseRef:        "refs/heads/main",
			DeliverySHA256: commitHash,
			CommitSHA256:   commitHash,
			Checks:         checks,
		})
		if err != nil {
			t.Fatal(err)
		}
		verifier := plugin.NewCommandVerifier(casRoot)
		if len(checks) == 1 && checks[0].ID == "chk-strict" {
			// Run the original command text and write real receipts, with a Go
			// stand-in for cases in which only the command arguments matter.
			bin := t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, "go"), []byte("#!/bin/sh\ntest \"$1\" = test\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			commandVerifier := verifier
			verifier = verifyFunc(func(ctx context.Context, req plugin.VerifyRequest) (plugin.VerifyResult, error) {
				req.Env["PATH"] = bin + string(os.PathListSeparator) + os.Getenv("PATH")
				return commandVerifier.Verify(ctx, req)
			})
		}
		ag := New(Config{
			NodeID:    "node-1",
			RepoRoots: map[domain.ID]string{"repo-1": repo},
			CASRoot:   casRoot,
			Machine:   scopedTestMachine,
		}, &fakeKernelClient{}, nil, NewGitWorktreeManager(t.TempDir()), nil, verifier, fixedClock{baseTime}).(*agent)
		run := domain.Run{ID: runID, Role: domain.RunVerifier, DossierID: ptr(domain.ID("d-1")), IntentRev: 1, LeaseEpoch: 1}
		return ag.executeRun(t.Context(), run, kernel.PullLeaseResult{Brief: string(brief)})
	}

	readCovered := func(t *testing.T, body string) map[string]domain.ID {
		t.Helper()
		var ev struct {
			CoveredBy map[string]domain.ID `json:"covered_by"`
		}
		if err := json.Unmarshal([]byte(body), &ev); err != nil {
			t.Fatalf("unmarshal scoped evidence: %v", err)
		}
		return ev.CoveredBy
	}

	t.Run("full coverage omits command and names covering check", func(t *testing.T) {
		checks := []domain.Check{
			{ID: "chk-all", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true},
		}
		receipt := runVerify(t, "run-full", deliveryOID, checks)
		if receipt.Outcome != domain.RunSucceeded {
			t.Fatalf("outcome = %v (%+v), want succeeded", receipt.Outcome, receipt)
		}
		spec, body := scopedEvidenceForReceipt(t, casRoot, receipt)
		if spec != domain.ScopedCheckSpec {
			t.Fatalf("scoped spec = %q, want %q (no command should run)", spec, domain.ScopedCheckSpec)
		}
		wantCovered := map[string]domain.ID{
			mod + "/pkg/a":   "chk-all",
			mod + "/pkg/b":   "chk-all",
			mod + "/other/c": "chk-all",
		}
		if got := readCovered(t, body); !maps.Equal(got, wantCovered) {
			t.Fatalf("covered_by = %v, want %v", got, wantCovered)
		}
		if !strings.Contains(body, "chk-all") {
			t.Fatalf("receipt body should name covering check chk-all: %s", body)
		}
	})

	t.Run("partial coverage runs only uncovered packages and catches regressions", func(t *testing.T) {
		checks := []domain.Check{
			{ID: "chk-pkg", Kind: domain.CheckProbe, Spec: "go test ./pkg/...", Required: true},
		}
		receipt := runVerify(t, "run-partial", deliveryOID, checks)
		if receipt.Outcome != domain.RunSucceeded {
			t.Fatalf("outcome = %v (%+v), want succeeded", receipt.Outcome, receipt)
		}
		spec, body := scopedEvidenceForReceipt(t, casRoot, receipt)
		wantSpec := "go test " + mod + "/other/c"
		if spec != wantSpec {
			t.Fatalf("scoped spec = %q, want %q", spec, wantSpec)
		}
		wantCovered := map[string]domain.ID{
			mod + "/pkg/a": "chk-pkg",
			mod + "/pkg/b": "chk-pkg",
		}
		if got := readCovered(t, body); !maps.Equal(got, wantCovered) {
			t.Fatalf("covered_by = %v, want %v", got, wantCovered)
		}

		// Failure in uncovered package still fails the scoped check.
		failReceipt := runVerify(t, "run-partial-fail", failCOID, checks)
		var scopedResult domain.VerificationResult
		for _, p := range failReceipt.Probes {
			if p.CheckID == domain.ScopedCheckID {
				scopedResult = p.Result
			}
		}
		if scopedResult != domain.VerificationFail {
			t.Fatalf("uncovered regression result = %v, want fail", scopedResult)
		}
	})

	t.Run("non-plain options and env do not cover scoped check", func(t *testing.T) {
		wantAll := "go test " + strings.Join([]string{mod + "/other/c", mod + "/pkg/a", mod + "/pkg/b"}, " ")
		for _, tc := range []struct {
			name, spec string
		}{
			{"race", "go test -race ./..."},
			{"run filter", "go test -run=Test ./..."},
			{"short", "go test -short ./..."},
			{"tags", "go test -tags=custom ./..."},
			{"env prefix", "CHECK_MODE=local go test ./..."},
			{"count=1", "go test -count=1 ./..."},
			{"count=0", "go test -count=0 ./..."},
		} {
			t.Run(tc.name, func(t *testing.T) {
				checks := []domain.Check{
					{ID: "chk-strict", Kind: domain.CheckProbe, Spec: tc.spec, Required: true},
				}
				receipt := runVerify(t, domain.ID("run-"+tc.name), deliveryOID, checks)
				if receipt.Outcome != domain.RunSucceeded {
					t.Fatalf("outcome = %v (%+v), want succeeded", receipt.Outcome, receipt)
				}
				spec, body := scopedEvidenceForReceipt(t, casRoot, receipt)
				if spec != wantAll {
					t.Fatalf("scoped spec = %q, want %q", spec, wantAll)
				}
				if got := readCovered(t, body); len(got) != 0 {
					t.Fatalf("covered_by = %v, want empty", got)
				}
			})
		}
	})

	t.Run("failed declared check is judged as today and does not cover", func(t *testing.T) {
		checks := []domain.Check{
			{ID: "chk-pkg", Kind: domain.CheckProbe, Spec: "go test ./pkg/...", Required: true},
		}
		receipt := runVerify(t, "run-fail-declared", failAOID, checks)
		var declaredResult, scopedResult domain.VerificationResult
		for _, p := range receipt.Probes {
			switch p.CheckID {
			case "chk-pkg":
				declaredResult = p.Result
			case domain.ScopedCheckID:
				scopedResult = p.Result
			}
		}
		if declaredResult != domain.VerificationFail {
			t.Fatalf("declared check result = %v, want fail", declaredResult)
		}
		if scopedResult != domain.VerificationFail {
			t.Fatalf("scoped check result = %v, want fail", scopedResult)
		}
		spec, body := scopedEvidenceForReceipt(t, casRoot, receipt)
		if !slices.Contains(strings.Fields(spec), mod+"/pkg/a") {
			t.Fatalf("scoped spec = %q, want %s/pkg/a still tested", spec, mod)
		}
		if got := readCovered(t, body); len(got) != 0 {
			t.Fatalf("covered_by = %v, want empty", got)
		}
	})

	t.Run("declared scoped check is not narrowed", func(t *testing.T) {
		checks := []domain.Check{
			{ID: "chk-all", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true},
			{ID: domain.ScopedCheckID, Kind: domain.CheckProbe, Spec: domain.ScopedCheckSpec, Required: true},
		}
		receipt := runVerify(t, "run-declared-scope", deliveryOID, checks)
		spec, body := scopedEvidenceForReceipt(t, casRoot, receipt)
		wantAll := "go test " + strings.Join([]string{mod + "/other/c", mod + "/pkg/a", mod + "/pkg/b"}, " ")
		if spec != wantAll {
			t.Fatalf("declared scoped spec = %q, want %q", spec, wantAll)
		}
		if got := readCovered(t, body); len(got) != 0 {
			t.Fatalf("covered_by = %v, want empty", got)
		}
	})

	t.Run("multiline declared command does not cover scoped check", func(t *testing.T) {
		checks := []domain.Check{
			{ID: "chk-multi", Kind: domain.CheckProbe, Spec: "go test ./pkg/a\ngo test ./other/d", Required: true},
		}
		receipt := runVerify(t, "run-multiline", failAOID, checks)
		var declaredResult, scopedResult domain.VerificationResult
		for _, p := range receipt.Probes {
			switch p.CheckID {
			case "chk-multi":
				declaredResult = p.Result
			case domain.ScopedCheckID:
				scopedResult = p.Result
			}
		}
		if declaredResult != domain.VerificationPass {
			t.Fatalf("multiline declared check result = %v, want pass (last command passes)", declaredResult)
		}
		if scopedResult != domain.VerificationFail {
			t.Fatalf("scoped check result = %v, want fail (regression in pkg/a must not be skipped)", scopedResult)
		}
		_, body := scopedEvidenceForReceipt(t, casRoot, receipt)
		if got := readCovered(t, body); len(got) != 0 {
			t.Fatalf("covered_by = %v, want empty", got)
		}
	})

	t.Run("dot slash covers root package", func(t *testing.T) {
		checks := []domain.Check{
			{ID: "chk-root", Kind: domain.CheckProbe, Spec: "go test ./", Required: true},
		}
		receipt := runVerify(t, "run-root", rootOID, checks)
		if receipt.Outcome != domain.RunSucceeded {
			t.Fatalf("outcome = %v (%+v), want succeeded", receipt.Outcome, receipt)
		}
		spec, body := scopedEvidenceForReceipt(t, casRoot, receipt)
		if spec != domain.ScopedCheckSpec {
			t.Fatalf("scoped spec = %q, want %q", spec, domain.ScopedCheckSpec)
		}
		wantCovered := map[string]domain.ID{mod: "chk-root"}
		if got := readCovered(t, body); !maps.Equal(got, wantCovered) {
			t.Fatalf("covered_by = %v, want %v", got, wantCovered)
		}
	})
}
