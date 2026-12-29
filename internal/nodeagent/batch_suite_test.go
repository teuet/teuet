package nodeagent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

// headRecordingVerifier answers every check with result and records the commit the
// check's worktree was checked out at when it ran.
type headRecordingVerifier struct {
	result domain.VerificationResult
	heads  []string
}

func (v *headRecordingVerifier) Verify(ctx context.Context, req plugin.VerifyRequest) (plugin.VerifyResult, error) {
	head, err := merge.RunGit(ctx, req.Worktree, "rev-parse", "HEAD")
	if err != nil {
		return plugin.VerifyResult{}, err
	}
	v.heads = append(v.heads, strings.TrimSpace(head))
	return plugin.VerifyResult{Result: v.result}, nil
}

// TestBatchSuiteVerifierRunChecksOutMainHead is the regression for the batch suite
// never running (SPEC §4.11): sweepBatchSuite enqueues a dossierless
// verifier run whose brief carries only the team's verifier scripts, and the node
// used to end every one as an environment failure "verifier run lacks dossier id".
// The node must run the checks on a scratch checkout of main's head (not the repo's
// current HEAD) and report the probe result, green or red, as a completed verifier.
func TestBatchSuiteVerifierRunChecksOutMainHead(t *testing.T) {
	ctx := context.Background()
	repo, _ := initTestRepo(t)
	other, _ := initTestRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "merged.txt"), []byte("merged\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "."}, {"commit", "-m", "merged"}} {
		if _, err := merge.RunGit(ctx, repo, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	mainOID, err := merge.RunGit(ctx, repo, "rev-parse", "refs/heads/main")
	if err != nil {
		t.Fatal(err)
	}
	// The repository's own checkout sits elsewhere: the suite must still see main.
	if _, err := merge.RunGit(ctx, repo, "checkout", "-q", "-b", "elsewhere", "HEAD~1"); err != nil {
		t.Fatal(err)
	}
	// The exact brief renderLeaseBrief sends for a batch-suite run.
	brief, err := json.Marshal(map[string]any{
		"repo_id": "repo-1", "base_ref": "refs/heads/main",
		"checks": []domain.Check{{ID: "full-suite", Kind: domain.CheckProbe, Required: true, Spec: "go test ./..."}},
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []domain.VerificationResult{domain.VerificationPass, domain.VerificationFail} {
		t.Run(string(want), func(t *testing.T) {
			client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
				Leased: true,
				Run:    &domain.Run{ID: "run-batch", Role: domain.RunVerifier, LeaseEpoch: 1},
				Brief:  string(brief),
			}}}
			ver := &headRecordingVerifier{result: want}
			ag := New(Config{NodeID: "node-1", RepoRoots: map[domain.ID]string{"repo-0": other, "repo-1": repo}},
				client, nil, nil, nil, ver, fixedClock{time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)})
			if worked, err := ag.RunOnce(t.Context()); !worked || err != nil {
				t.Fatalf("RunOnce = (%v, %v)", worked, err)
			}
			if len(client.receipts) != 1 {
				t.Fatalf("receipts = %+v", client.receipts)
			}
			got := client.receipts[0]
			if got.Outcome != domain.RunSucceeded || got.ErrorClass != "" {
				t.Fatalf("batch-suite receipt = %s/%s %q, want a completed verifier", got.Outcome, got.ErrorClass, got.ErrorMessage)
			}
			if len(got.Probes) != 1 || got.Probes[0].CheckID != "full-suite" || got.Probes[0].Result != want || got.Probes[0].TestedCommit != strings.TrimSpace(mainOID) {
				t.Fatalf("probes = %+v, want full-suite=%s", got.Probes, want)
			}
			calls := 1
			if want == domain.VerificationFail {
				calls = 2 // retry the failed head before reporting the missing baseline
			}
			if len(ver.heads) != calls || strings.Join(ver.heads, "") != strings.Repeat(strings.TrimSpace(mainOID), calls) {
				t.Fatalf("suite ran at %v, want main's head %s", ver.heads, strings.TrimSpace(mainOID))
			}
		})
	}

	t.Run("shadow verifier still needs a dossier", func(t *testing.T) {
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
			Leased: true,
			Run:    &domain.Run{ID: "run-shadow", Role: domain.RunVerifier, LeaseEpoch: 1, ShadowProposalID: ptr(domain.ID("sp-1"))},
			Brief:  string(brief),
		}}}
		ver := &headRecordingVerifier{result: domain.VerificationPass}
		ag := New(Config{NodeID: "node-1", RepoRoots: map[domain.ID]string{"repo-1": repo}},
			client, nil, nil, nil, ver, fixedClock{time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)})
		if _, err := ag.RunOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
		if len(client.receipts) != 1 || client.receipts[0].ErrorMessage != "verifier run lacks dossier id" || len(ver.heads) != 0 {
			t.Fatalf("receipts = %+v, verify calls = %d", client.receipts, len(ver.heads))
		}
	})
}

func TestRepairRunPassesWhenTheFailedTestIsGone(t *testing.T) {
	t.Parallel()
	repo, _ := initTestRepo(t)
	branch := domain.RepoBranch{RepoID: "repo-1", Branch: "refs/heads/main"}
	for _, tc := range []struct {
		trigger string
		want    domain.VerificationResult
	}{
		{domain.RepairBatchSuiteKind(branch), domain.VerificationPass},
		{domain.BatchSuiteKind(branch), domain.VerificationInconclusive},
	} {
		run := domain.Run{ID: "run-batch", Role: domain.RunVerifier, TriggerKind: tc.trigger, LeaseEpoch: 1}.Classified()
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{Leased: true, Run: &run,
			Brief: `{"repo_id":"repo-1","base_ref":"refs/heads/main","checks":[{"id":"full-suite","kind":"probe","required":true,"spec":"echo 'ok example.invalid/batch 0.01s [no tests to run]' # go test"}]}`}}}
		casRoot := t.TempDir()
		ag := New(Config{NodeID: "node-1", CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo-1": repo}},
			client, nil, nil, nil, plugin.NewCommandVerifier(casRoot), fixedClock{time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)})
		if worked, err := ag.RunOnce(t.Context()); !worked || err != nil {
			t.Fatalf("RunOnce = (%v, %v)", worked, err)
		}
		if len(client.receipts) != 1 || len(client.receipts[0].Probes) != 1 || client.receipts[0].Probes[0].Result != tc.want {
			t.Fatalf("%s: receipts = %+v, want %s", tc.trigger, client.receipts, tc.want)
		}
	}
}

func TestBatchSuiteRetriesOnlyFailedTests(t *testing.T) {
	t.Parallel()
	repo, green := initTestRepo(t)
	gitIn(t, repo, "commit", "--allow-empty", "-m", "batch head")
	head := gitIn(t, repo, "rev-parse", "HEAD")
	for _, scenario := range []string{"load", "repeated", "unnamed", "new-test", "new-package", "distinct", "known", "mixed", "whole-red", "whole-flaky", "env-unset", "go-work", "vendor", "first-only", "unrunnable", "no-failing-test"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			bin := t.TempDir()
			log := filepath.Join(bin, "calls")
			if err := os.WriteFile(filepath.Join(bin, "go"), []byte(`#!/bin/sh
commit=$(git rev-parse HEAD)
echo "$commit $*" >> "$BATCH_CALLS"
case "$BATCH_SCENARIO" in
    unrunnable)
        exit 127 ;;
    no-failing-test)
        case "$*" in
            *-run=*) echo 'FAIL example.invalid/batch [build failed]'; exit 1 ;;
        esac ;;
    whole-flaky)
        if [ "$(wc -l < "$BATCH_CALLS")" -gt 1 ]; then exit 0; fi ;;
    env-unset)
        if [ "${GOWORK+x}" ]; then exit 2; fi ;;
    go-work)
        if [ "$GOWORK" != off ]; then exit 2; fi ;;
esac
if [ "$commit" != "$BATCH_HEAD" ]; then
    case "$BATCH_SCENARIO" in
    new-test)
        echo 'ok example.invalid/batch 0.01s [no tests to run]'
        exit 0 ;;
    new-package|distinct|mixed)
        case "$*" in
            *TestAlice*) printf '%s\n' '--- FAIL: TestAlice (0.01s)' 'FAIL example.invalid/batch 0.01s'; exit 1 ;;
            *TestBob*)
                echo 'no required module provides package example.invalid/batch/newpkg; to add it:' >&2
                echo 'FAIL example.invalid/batch/newpkg [setup failed]'
                exit 1 ;;
        esac
        ;;
    esac
    echo 'ok  example.invalid/batch 0.01s'
    exit 0
fi
if [ "$BATCH_SCENARIO" = unnamed ]; then
    echo 'setup failed'
    exit 1
fi
case "$*" in
    *-run=\^TestAlice\$*)
        if { [ "$BATCH_SCENARIO" = distinct ] || [ "$BATCH_SCENARIO" = mixed ] || [ "$BATCH_SCENARIO" = first-only ]; }; then
            printf '%s\n' '--- FAIL: TestAlice (0.01s)' 'FAIL example.invalid/batch 0.01s'
            exit 1
        fi
        echo 'ok  example.invalid/batch 0.01s'
        exit 0
        ;;
    *-run=\^TestBob\$*)
        if [ "$BATCH_SCENARIO" = load ] || [ "$BATCH_SCENARIO" = first-only ]; then
            echo 'ok  example.invalid/batch 0.01s'
            exit 0
        fi
        ;;
    *)
        echo '--- FAIL: TestAlice (0.01s)'
        ;;
esac
if [ "$BATCH_SCENARIO" = new-package ] || { [ "$BATCH_SCENARIO" = distinct ] || [ "$BATCH_SCENARIO" = mixed ]; }; then
    case "$*" in
        *TestAlice*) exit 0 ;;
        *TestBob*) ;;
        *) echo 'FAIL example.invalid/batch 0.01s' ;;
    esac
    printf '%s\n' '--- FAIL: TestBob (0.01s)' 'FAIL example.invalid/batch/newpkg 0.01s'
    exit 1
fi
printf '%s\n' '--- FAIL: TestBob (0.01s)' 'FAIL example.invalid/batch 0.01s'
exit 1
`), 0o700); err != nil {
				t.Fatal(err)
			}
			spec := "go test -race ./..."
			switch scenario {
			case "whole-red", "whole-flaky":
				spec = "go test -short -race ./..."
			case "env-unset":
				spec = "env -u GOWORK " + spec
			case "go-work":
				spec = "GOWORK=off " + spec
			case "vendor":
				spec = "go test -mod=vendor -race ./..."
			}
			var known map[domain.ID][]string
			switch scenario {
			case "known":
				known = map[domain.ID][]string{"full-suite": {"example.invalid/batch TestBob"}}
			case "mixed":
				known = map[domain.ID][]string{"full-suite": {"example.invalid/batch TestAlice"}}
			}
			brief, err := json.Marshal(verifyBriefPayload{
				Checks: []domain.Check{{ID: "full-suite", Kind: domain.CheckProbe, Required: true, Spec: spec}},
				RepoID: "repo-1", BaseRef: "refs/heads/main", BatchGreenCommit: green, BatchMergeCommits: []string{head}, BatchKnownTests: known,
			})
			if err != nil {
				t.Fatal(err)
			}
			client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
				Leased: true, Run: &domain.Run{ID: "run-batch", Role: domain.RunVerifier, Kind: domain.KindBatchSuite, LeaseEpoch: 1},
				Brief: string(brief),
			}}}
			casRoot := t.TempDir()
			commandVerifier := plugin.NewCommandVerifier(casRoot)
			verifier := verifyFunc(func(ctx context.Context, req plugin.VerifyRequest) (plugin.VerifyResult, error) {
				req.Env["PATH"] = bin + string(os.PathListSeparator) + os.Getenv("PATH")
				req.Env["BATCH_CALLS"] = log
				req.Env["BATCH_HEAD"] = head
				req.Env["BATCH_SCENARIO"] = scenario
				switch scenario {
				case "env-unset":
					req.Env["GOWORK"] = "off"
				case "go-work":
					req.Env["GOWORK"] = ""
				}
				return commandVerifier.Verify(ctx, req)
			})
			ag := New(Config{NodeID: "node-1", CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo-1": repo}},
				client, nil, nil, nil, verifier, fixedClock{time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)})
			if worked, err := ag.RunOnce(t.Context()); !worked || err != nil {
				t.Fatalf("RunOnce = (%v, %v)", worked, err)
			}
			calls, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			const full = " test -race ./...\n"
			const alice = " test -count=1 -race -run=^TestAlice$ example.invalid/batch\n"
			const bob = " test -count=1 -race -run=^TestBob$ example.invalid/batch\n"
			wantCalls, wantResult, wantReason, wantCulprit := head+full+head+alice+head+bob, domain.VerificationPass, kernel.BatchFlaky, ""
			if slices.Contains([]string{"repeated", "new-test", "env-unset", "go-work", "vendor"}, scenario) {
				wantCalls, wantResult, wantReason, wantCulprit = wantCalls+green+bob+green+bob, domain.VerificationFail, "", head
			}
			if scenario == "known" {
				wantResult, wantReason = domain.VerificationFail, kernel.BatchKnown
			}
			if scenario == "unnamed" {
				wantCalls, wantResult, wantReason, wantCulprit = head+full+head+full+green+full+green+full, domain.VerificationFail, "", head
			}
			if scenario == "new-package" || scenario == "distinct" || scenario == "mixed" {
				newBob := strings.Replace(bob, "example.invalid/batch", "example.invalid/batch/newpkg", 1)
				wantCalls = head + full + head + alice + head + newBob
				if scenario == "distinct" {
					wantCalls += green + alice
				}
				wantCalls += green + newBob + green + newBob
				wantResult, wantReason, wantCulprit = domain.VerificationFail, "", head
			}
			switch scenario {
			case "whole-red":
				whole := " test -short -race ./...\n"
				wantCalls, wantResult, wantReason, wantCulprit = head+whole+head+whole+green+whole+green+whole, domain.VerificationFail, "", head
			case "whole-flaky":
				whole := " test -short -race ./...\n"
				wantCalls = head + whole + head + whole
			case "first-only":
				wantCalls, wantResult, wantReason, wantCulprit = wantCalls+green+alice+green+alice, domain.VerificationFail, "", head
			case "unrunnable":
				wantCalls, wantResult, wantReason = head+full, domain.VerificationInconclusive, kernel.BatchCannotRun
			case "no-failing-test":
				wantResult, wantReason = domain.VerificationInconclusive, kernel.BatchUnconfirmed
			case "vendor":
				wantCalls = strings.ReplaceAll(wantCalls, " -race", " -mod=vendor -race")
			}
			if string(calls) != wantCalls {
				t.Errorf("commands ran:\n%s\nwant:\n%s", calls, wantCalls)
			}
			if len(client.receipts) != 1 || len(client.receipts[0].Probes) != 1 {
				t.Fatalf("receipts = %+v", client.receipts)
			}
			probe := client.receipts[0].Probes[0]
			if probe.Result != wantResult || probe.BatchFailure == nil ||
				probe.BatchFailure.Reason != wantReason || probe.BatchFailure.Culprit != wantCulprit {
				t.Fatalf("probe = %+v, trace = %+v, want result %s, reason %q, culprit %q",
					probe, probe.BatchFailure, wantResult, wantReason, wantCulprit)
			}
			if scenario == "mixed" && !slices.Equal(probe.BatchFailure.Tests, []string{"example.invalid/batch/newpkg TestBob"}) {
				t.Fatalf("reported tests = %v, want only the new failure", probe.BatchFailure.Tests)
			}
			trials := probe.BatchFailure.Trials
			if scenario == "unrunnable" {
				if len(trials) != 0 {
					t.Fatalf("unrunnable command recorded retries: %+v", trials)
				}
				return
			}
			if len(trials) == 0 || trials[0].Commit != head || trials[0].Result != wantResult || trials[0].Evidence == "" {
				t.Fatalf("missing evidence for the %s retry at %s: %+v", wantResult, head, trials)
			}
		})
	}
}
