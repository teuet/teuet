package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// thirtyPassed is the output of a suite in which thirty packages pass and one in their middle fails.
func thirtyPassed(failure string) string {
	var out strings.Builder
	for i := range 30 {
		if i == 15 {
			out.WriteString(failure)
		}
		fmt.Fprintf(&out, "ok  \texample.invalid/passed%02d\t0.1s\n", i)
	}
	return out.String() + "FAIL\n"
}

// Whoever decides about a failed check, and the worker who repairs it, read what failed.
func TestBriefsNameWhatFailedInACheck(t *testing.T) {
	ff, d, commit := preMergeFixture(t)
	ctx := t.Context()
	cfg := &ff.svc.(*service).cfg
	objects := unwrap(cas.NewLocal(cas.LocalConfig{Root: t.TempDir()}))(t)
	cfg.CAS = objects

	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-strong", NodeID: ff.node.ID, Runtime: "fake",
		ModelCapabilities: []domain.ModelCapability{{Name: "strong", Tier: domain.TierStrong}}, OK: true,
	}))(t)

	oid := strings.Repeat("c", 40)
	evidence := string(unwrap(json.Marshal(map[string]any{"commit": oid, "exit_code": 1, "stdout": thirtyPassed(
		"--- FAIL: TestAlice (0.02s)\n    alice_test.go:12: got 1, want 2\nFAIL\nFAIL\texample.invalid/broken\t0.1s\n")}))(t))
	for attempt := range 2 { // the first failure repeats the check
		lease := ff.leasePreMergeVerifier()
		a := casArtifact(t, objects, domain.ArtifactAcceptanceReceipt, evidence+strings.Repeat(" ", attempt))
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, preMergeProbeReceipt(lease, commit, a, domain.VerificationFail)))(t)
	}

	cfg.Dispatch, cfg.Coord = dispatch.New(ff.ids), coord.New(ff.ids)
	ff.clock.at = ff.clock.at.Add(coord.CoalesceWindow)
	check(t, ff.svc.Sweep(ctx))

	names := func(role domain.RunRole) *domain.Run {
		t.Helper()
		pull := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		if !pull.Leased || pull.Run.Role != role {
			t.Fatalf("leased %+v, want a %s", pull.Run, role)
		}
		for _, want := range []string{"--- FAIL: TestAlice", "example.invalid/broken", "alice_test.go:12: got 1, want 2", oid} {
			if n := strings.Count(pull.Brief, want); n != 1 {
				t.Errorf("the brief of the %s has %q %d times, want once:\n%s", role, want, n, pull.Brief)
			}
		}
		if strings.Contains(pull.Brief, "example.invalid/passed") {
			t.Errorf("the brief of the %s has the output of passed packages:\n%s", role, pull.Brief)
		}
		return pull.Run
	}
	run := names(domain.RunCoordinator)
	unwrap(ff.svc.ApplyCoordinatorDecision(ctx, ff.nodeAct, ApplyCoordinatorDecisionRequest{
		RunID: run.ID, LeaseEpoch: run.LeaseEpoch,
		Decision: domain.CoordinatorDecision{DossierID: d.ID, BaseRev: ff.dossier(d.ID).Rev, Decision: domain.CoordPatch, Brief: "Repair the count."},
	}))(t)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded}))(t)
	check(t, ff.svc.Sweep(ctx))
	names(domain.RunWorker)
}

// postMergeFailureEvidence returns a receipt with a distinct assertion for each attempt.
func postMergeFailureEvidence(t *testing.T, objects cas.Store, oid, message string) domain.Artifact {
	t.Helper()
	raw := unwrap(json.Marshal(map[string]any{
		"commit": oid, "exit_code": 1,
		"stdout": "--- FAIL: TestAlice (0.02s)\n    alice_test.go:12: " + message + "\nFAIL\nFAIL\texample.invalid/broken\t0.1s\n",
	}))(t)
	return casArtifact(t, objects, domain.ArtifactAcceptanceReceipt, string(raw))
}

func checkPostMergeWorkerBrief(t *testing.T, ff *fleetFixture, oid string) {
	t.Helper()
	unwrap(ff.svc.ReportProbe(t.Context(), ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-strong", NodeID: ff.node.ID, Runtime: "fake", AllowedRepos: []domain.ID{"repo-1"},
		ModelCapabilities: []domain.ModelCapability{{Name: "strong", Tier: domain.TierStrong}}, OK: true,
	}))(t)
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
	brief := pullReviewFixtureRole(t, ff, domain.RunWorker).Brief
	if strings.Contains(brief, "alice_test.go:12: first failure") {
		t.Errorf("worker brief includes the first failure:\n%s", brief)
	}
	for _, want := range []string{oid, "TestAlice", "alice_test.go:12: second failure"} {
		if n := strings.Count(brief, want); n != 1 {
			t.Errorf("worker brief contains %q %d times, want once:\n%s", want, n, brief)
		}
	}
}

func TestFailedOutput(t *testing.T) {
	many := ""
	for i := range 40 {
		many += fmt.Sprintf("--- FAIL: Test%02d (0.00s)\n    a_test.go:%d: %s\n", i, i, strings.Repeat("long ", 200))
	}
	for _, tc := range []struct {
		name         string
		evidence     map[string]any
		want, absent []string
	}{
		{"several tests", map[string]any{"exit_code": 1, "stdout": thirtyPassed(
			"--- FAIL: TestAlice (0.00s)\n    --- FAIL: TestAlice/sub (0.00s)\n        a_test.go:1: one\n--- FAIL: TestBob (0.00s)\n    b_test.go:2: two\nFAIL\nFAIL\texample.invalid/a\t0.1s\nFAIL\texample.invalid/b [build failed]\n")},
			[]string{"--- FAIL: TestAlice", "    --- FAIL: TestAlice/sub", "a_test.go:1: one", "--- FAIL: TestBob", "b_test.go:2: two", "example.invalid/b [build failed]"}, []string{"passed"}},
		{"example", map[string]any{"exit_code": 1, "stdout": "--- FAIL: ExampleAlice (0.00s)\ngot:\none\nwant:\ntwo\nFAIL\nFAIL\texample.invalid/a\t0.1s\n"},
			[]string{"--- FAIL: ExampleAlice", "got:\none\nwant:\ntwo"}, nil},
		{"verbose", map[string]any{"exit_code": 1, "stdout": "=== RUN   TestBob\n    b_test.go:2: fine\n--- PASS: TestBob (0.00s)\n=== RUN   TestAlice\n    a_test.go:1: one\n--- FAIL: TestAlice (0.00s)\nFAIL\nFAIL\texample.invalid/a\t0.1s\n"},
			[]string{"--- FAIL: TestAlice (0.00s)\n    a_test.go:1: one"}, nil},
		{"panic", map[string]any{"exit_code": 1, "stdout": "--- FAIL: TestAlice (0.00s)\npanic: boom [recovered]\n\tpanic: boom\n\ngoroutine 7 [running]:\nexample.invalid/a.f()\n\t/src/a.go:7 +0x1\nFAIL\texample.invalid/a\t0.1s\n"},
			[]string{"--- FAIL: TestAlice", "panic: boom", "/src/a.go:7"}, nil},
		{"time limit", map[string]any{"exit_code": 1, "stdout": "panic: test timed out after 1s\n\trunning tests:\n\t\tTestAlice (1s)\n" + strings.Repeat("\tframe\n", 2000) + "FAIL\texample.invalid/a\t1s\n"},
			[]string{"test timed out", "TestAlice (1s)", "example.invalid/a"}, nil},
		{"many tests", map[string]any{"exit_code": 1, "stdout": many + "FAIL\texample.invalid/a\t0.1s\n"},
			[]string{"Test00", "a_test.go:0:", "FAIL\texample.invalid/a"}, nil},
		{"no test", map[string]any{"exit_code": 2, "stdout": thirtyPassed("") + strings.Repeat("early\n", 1000), "stderr": "vet: a.go:3:5: undefined: x\n"},
			[]string{"[earlier output cut]", "a.go:3:5: undefined: x"}, []string{"passed"}},
		{"passes on the base", map[string]any{"fail_on_base": map[string]any{"reason": "the probe passes on the base", "delivery": map[string]any{"stdout": "all is well"}}},
			[]string{"the probe passes on the base"}, []string{"all is well"}},
		{"silent", map[string]any{"exit_code": 3}, []string{"exit code 3, no output"}, nil},
		{"secret", map[string]any{"exit_code": 1, "stdout": "password=hunter2hunter2"}, []string{"[REDACTED_CREDENTIAL]"}, []string{"hunter2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := failedOutput(unwrap(json.Marshal(tc.evidence))(t))
			if len(got) > failedOutputMax+2*failedTestMin {
				t.Errorf("%d bytes", len(got))
			}
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("lacks %q:\n%s", want, got)
				}
			}
			for _, absent := range tc.absent {
				if strings.Contains(got, absent) {
					t.Errorf("has %q:\n%s", absent, got)
				}
			}
		})
	}
}

func TestOutputEnd(t *testing.T) {
	const tailPad = "trailing diagnostic output line\n"
	longTail := strings.Repeat(tailPad, 100) + "FAIL\texample.invalid/a\t0.9s\n"

	var twenty strings.Builder
	for i := range 20 {
		fmt.Fprintf(&twenty, "--- FAIL: TestCase%02d (0.01s)\n    a_test.go:%d: %s\n", i, i+1, strings.Repeat("err ", 45))
	}
	var hundred strings.Builder
	for i := range 100 {
		fmt.Fprintf(&hundred, "--- FAIL: TestMany%03d (0.01s)\n    m_test.go:%d: boom\n", i, i+1)
	}

	t.Run("few failed tests precede tail", func(t *testing.T) {
		out := checkOutput{Stdout: "--- FAIL: TestAlice (0.01s)\n    alice_test.go:12: got 1, want 2\n--- FAIL: TestBob (0.02s)\n    bob_test.go:34: bad count\n" + longTail}
		got := outputEnd(out)
		if len(got) > failedOutputMax {
			t.Fatalf("len = %d, want <= %d", len(got), failedOutputMax)
		}
		for _, want := range []string{"--- FAIL: TestAlice (0.01s)", "alice_test.go:12: got 1, want 2", "--- FAIL: TestBob (0.02s)", "bob_test.go:34: bad count", "[earlier output cut]", "FAIL\texample.invalid/a\t0.9s"} {
			if !strings.Contains(got, want) {
				t.Errorf("missing %q:\n%s", want, got)
			}
		}
		if strings.Index(got, "--- FAIL: TestBob") > strings.Index(got, "[earlier output cut]") {
			t.Errorf("failed tests must precede cut tail:\n%s", got)
		}
	})

	t.Run("twenty failed tests list all names before errors and count omitted", func(t *testing.T) {
		out := checkOutput{Stdout: twenty.String() + longTail}
		got := outputEnd(out)
		if len(got) > failedOutputMax {
			t.Fatalf("len = %d, want <= %d", len(got), failedOutputMax)
		}
		firstErr := strings.Index(got, "a_test.go:")
		if firstErr < 0 {
			t.Fatalf("missing error lines:\n%s", got)
		}
		for i := range 20 {
			name := fmt.Sprintf("--- FAIL: TestCase%02d", i)
			idx := strings.Index(got, name)
			if idx < 0 {
				t.Errorf("missing %q:\n%s", name, got)
			} else if idx > firstErr {
				t.Errorf("%q at %d comes after first error at %d:\n%s", name, idx, firstErr, got)
			}
		}
		if !strings.Contains(got, "omitted") {
			t.Errorf("missing omitted count:\n%s", got)
		}
		if !strings.Contains(got, "FAIL\texample.invalid/a\t0.9s") {
			t.Errorf("missing end of output:\n%s", got)
		}
	})

	t.Run("hundred failed tests state omitted count", func(t *testing.T) {
		out := checkOutput{Stdout: hundred.String() + longTail}
		got := outputEnd(out)
		if len(got) > failedOutputMax {
			t.Fatalf("len = %d, want <= %d", len(got), failedOutputMax)
		}
		for _, want := range []string{"--- FAIL: TestMany000", "more failed tests", "FAIL\texample.invalid/a\t0.9s"} {
			if !strings.Contains(got, want) {
				t.Errorf("missing %q:\n%s", want, got)
			}
		}
	})

	t.Run("panic without FAIL keeps first lines", func(t *testing.T) {
		out := checkOutput{Stdout: "panic: runtime error: boom\n\ngoroutine 7 [running]:\nexample.invalid/a.f()\n\t/src/a.go:7 +0x1\n" + strings.Repeat("\tframe()\n", 400) + "FAIL\texample.invalid/a\t0.5s\n"}
		got := outputEnd(out)
		if len(got) > failedOutputMax {
			t.Fatalf("len = %d, want <= %d", len(got), failedOutputMax)
		}
		if !strings.HasPrefix(got, "panic: runtime error: boom") {
			t.Errorf("must start with panic line:\n%s", got)
		}
		for _, want := range []string{"/src/a.go:7", "[earlier output cut]", "FAIL\texample.invalid/a\t0.5s"} {
			if !strings.Contains(got, want) {
				t.Errorf("missing %q:\n%s", want, got)
			}
		}
	})

	t.Run("build error without FAIL keeps first lines", func(t *testing.T) {
		out := checkOutput{Stderr: "# example.invalid/a [example.invalid/a.test]\ninternal/a/a.go:10:5: undefined: foo\n" + strings.Repeat("internal/a/a.go:99:1: extra error\n", 100) + "FAIL\texample.invalid/a [build failed]\n"}
		got := outputEnd(out)
		if len(got) > failedOutputMax {
			t.Fatalf("len = %d, want <= %d", len(got), failedOutputMax)
		}
		if !strings.HasPrefix(got, "# example.invalid/a") {
			t.Errorf("must start with build error header:\n%s", got)
		}
		for _, want := range []string{"internal/a/a.go:10:5: undefined: foo", "[earlier output cut]", "FAIL\texample.invalid/a [build failed]"} {
			if !strings.Contains(got, want) {
				t.Errorf("missing %q:\n%s", want, got)
			}
		}
	})

	t.Run("data race without FAIL keeps first lines", func(t *testing.T) {
		out := checkOutput{Spec: "make test", Stderr: "==================\nWARNING: DATA RACE\nRead at 0x00c00001 by goroutine 7:\n  example.invalid/a.f()\n      /src/a.go:12 +0x20\n" + strings.Repeat("  stack line\n", 300) + "Found 1 data race(s)\nFAIL\texample.invalid/a\t0.2s\n"}
		got := outputEnd(out)
		if len(got) > failedOutputMax {
			t.Fatalf("len = %d, want <= %d", len(got), failedOutputMax)
		}
		if !strings.HasPrefix(got, "WARNING: DATA RACE") {
			t.Errorf("must start with data race header:\n%s", got)
		}
		for _, want := range []string{"Read at 0x00c00001", "[earlier output cut]", "Found 1 data race(s)"} {
			if !strings.Contains(got, want) {
				t.Errorf("missing %q:\n%s", want, got)
			}
		}
	})

	t.Run("non-go check unchanged", func(t *testing.T) {
		raw := strings.Repeat("early line\n", 300) + "final non-go error"
		got := outputEnd(checkOutput{Stdout: raw})
		want := "[earlier output cut] " + raw[len(raw)-failedOutputMax:]
		if got != want {
			t.Fatalf("non-go check output changed:\ngot len=%d prefix=%q\nwant len=%d prefix=%q", len(got), got[:min(40, len(got))], len(want), want[:min(40, len(want))])
		}
	})

	t.Run("secrets redacted", func(t *testing.T) {
		out := checkOutput{Stdout: "--- FAIL: TestSecret (0.01s)\n    s_test.go:5: password=hunter2hunter2\n" + strings.Repeat("pad\n", 600) + "password=secretsecret2\n"}
		got := outputEnd(out)
		for _, absent := range []string{"hunter2", "secretsecret2"} {
			if strings.Contains(got, absent) {
				t.Errorf("leaked %q:\n%s", absent, got)
			}
		}
		for _, want := range []string{"--- FAIL: TestSecret", "[REDACTED_CREDENTIAL]"} {
			if !strings.Contains(got, want) {
				t.Errorf("missing %q:\n%s", want, got)
			}
		}
	})

	t.Run("short go test output not duplicated", func(t *testing.T) {
		out := checkOutput{Stdout: "--- FAIL: TestAlice (0.01s)\n    a_test.go:1: boom\nFAIL\nFAIL\texample.invalid/a\t0.1s\n"}
		got := outputEnd(out)
		if n := strings.Count(got, "--- FAIL: TestAlice"); n != 1 {
			t.Errorf("TestAlice appeared %d times, want 1:\n%s", n, got)
		}
	})
}

func TestCombinedFailureReworkBriefNamesFailedTestsFirst(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	objects := unwrap(cas.NewLocal(cas.LocalConfig{Root: t.TempDir()}))(t)
	ff.svc.(*service).cfg.CAS = objects

	var out strings.Builder
	for i := range 20 {
		fmt.Fprintf(&out, "--- FAIL: TestCase%02d (0.01s)\n    a_test.go:%d: %s\n", i, i+1, strings.Repeat("detail ", 30))
	}
	out.WriteString(strings.Repeat("trailing log line\n", 200))
	out.WriteString("FAIL\texample.invalid/pkg\t1.2s\n")
	rawEvidence := unwrap(json.Marshal(map[string]any{"exit_code": 1, "stdout": out.String()}))(t)
	artifact := casArtifact(t, objects, domain.ArtifactAcceptanceReceipt, string(rawEvidence))

	var brief string
	plain := *ff.dispatch
	ff.dispatch.enqueueFn = func(ctx context.Context, tx store.Tx, req dispatch.EnqueueRequest) (dispatch.EnqueueResult, error) {
		if req.Role == domain.RunWorker && req.Provenance == domain.RunFromRework {
			brief = req.BriefOverride
		}
		return plain.Enqueue(ctx, tx, req)
	}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, ff.repoDraft()))(t)
	d.State, d.WaitingOn = domain.DossierDelivered, domain.WaitL2
	put(&ff.db.tx.dossiers, d.ID, d)
	nonce := string(ff.ids.NewID())
	run := domain.Run{ID: ff.ids.NewID(), DossierID: &d.ID, Role: domain.RunMerge, Runtime: "merge", NodeID: ff.node.ID,
		LeaseEpoch: 1, LeaseNonceHash: dispatch.LeaseNonceHash(nonce), RouterStateVer: dispatch.RouterStateVer,
		PolicyPackVer: d.PolicyPackVer, IntentRev: d.Intent.Rev, QueuedAt: ff.clock.at}
	put(&ff.db.tx.runs, run.ID, run)
	op := domain.Hash(strings.Repeat("b", 64))
	put(&ff.db.tx.sideEffects, op, domain.SideEffect{OpID: op, DossierID: d.ID, RunID: run.ID, LeaseEpoch: 1,
		IntentRev: d.Intent.Rev, Action: domain.ActionMerge, Target: "refs/heads/main", State: domain.SideEffectRequested,
		RequestedAt: ff.clock.at, UpdatedAt: ff.clock.at, LeaseNonceHash: run.LeaseNonceHash, NodeID: ff.node.ID})
	tip := strings.Repeat("c", 40)
	reason := "combined_failure tip=" + tip + " scoped-go-test: exit code 1 after 2s (" + artifact.CASRef + ")"
	req := RecordSideEffectRequest{OpID: op, RunID: run.ID, LeaseEpoch: 1, LeaseNonce: nonce,
		State: domain.SideEffectFenceRejected, ResultRef: tip, Reason: reason, CheckArtifacts: []domain.Artifact{artifact}}
	for range 2 {
		unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, req))(t)
	}
	for i := range 20 {
		name := fmt.Sprintf("--- FAIL: TestCase%02d", i)
		if !strings.Contains(brief, name) {
			t.Errorf("rework brief missing %q:\n%s", name, brief)
		}
	}
	if !strings.Contains(brief, "FAIL\texample.invalid/pkg\t1.2s") {
		t.Errorf("rework brief missing tail:\n%s", brief)
	}
}

func TestCheckOutputReworkRegressions(t *testing.T) {
	t.Run("verifier keeps late names and tail", func(t *testing.T) {
		var output strings.Builder
		for i := range 20 {
			fmt.Fprintf(&output, "--- FAIL: TestCase%02d (0.01s)\n    sample_test.go:12: %s\n", i, strings.Repeat("detail ", 50))
		}
		output.WriteString("FAIL\texample.invalid/pkg\t1s\n")
		evidence := unwrap(json.Marshal(map[string]any{"check_spec": "go test ./...", "exit_code": 1, "stdout": output.String()}))(t)
		got := failedOutput(evidence)
		if !strings.Contains(got, "--- FAIL: TestCase19") || !strings.HasSuffix(got, "FAIL\texample.invalid/pkg\t1s") ||
			strings.Index(got, "--- FAIL: TestCase19") > strings.Index(got, "sample_test.go:12") {
			t.Errorf("want all names before the errors and the package result last:\n%s", got)
		}
	})

	t.Run("table cases precede their errors", func(t *testing.T) {
		var output strings.Builder
		output.WriteString("--- FAIL: TestTable (0.01s)\n")
		for i := range 20 {
			fmt.Fprintf(&output, "    --- FAIL: TestTable/case%02d (0.01s)\n        sample_test.go:12: %s\n", i, strings.Repeat("detail ", 50))
		}
		output.WriteString("FAIL\texample.invalid/pkg\t1s\n")
		got := outputEnd(checkOutput{Stdout: output.String()})
		lastCase, firstError := strings.Index(got, "--- FAIL: TestTable/case19"), strings.Index(got, "sample_test.go:12")
		if lastCase < 0 || firstError < lastCase || !strings.Contains(got, "errors omitted") {
			t.Errorf("want the case names before the errors and an omission count:\n%s", got)
		}
	})

	for _, tc := range []struct{ spec, diagnostic string }{
		{"go vet ./...", "# example.invalid/pkg\nsample.go:10:5: undefined: value\n"},
		{"go run .", "panic: invalid input\n"},
	} {
		t.Run(tc.spec+" keeps its tail", func(t *testing.T) {
			raw := tc.diagnostic + strings.Repeat("trailing output\n", 200) + "last line"
			evidence := unwrap(json.Marshal(map[string]any{"check_spec": tc.spec, "exit_code": 1, "stderr": raw}))(t)
			out, _, _ := readEvidence(evidence)
			want := "[earlier output cut] " + raw[len(raw)-failedOutputMax:]
			if got := outputEnd(out); got != want {
				t.Errorf("want the command's original tail-only summary, got prefix %.80q", got)
			}
		})
	}
}
