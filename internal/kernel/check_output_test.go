package kernel

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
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
		for _, want := range []string{"TestAlice (example.invalid/broken)", "alice_test.go:12: got 1, want 2", oid} {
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
			[]string{"TestAlice (example.invalid/a)", "a_test.go:1: one", "TestBob (example.invalid/a)", "b_test.go:2: two", "example.invalid/b [build failed]"}, []string{"passed"}},
		{"example", map[string]any{"exit_code": 1, "stdout": "--- FAIL: ExampleAlice (0.00s)\ngot:\none\nwant:\ntwo\nFAIL\nFAIL\texample.invalid/a\t0.1s\n"},
			[]string{"ExampleAlice (example.invalid/a)", "got:\none\nwant:\ntwo"}, nil},
		{"verbose", map[string]any{"exit_code": 1, "stdout": "=== RUN   TestBob\n    b_test.go:2: fine\n--- PASS: TestBob (0.00s)\n=== RUN   TestAlice\n    a_test.go:1: one\n--- FAIL: TestAlice (0.00s)\nFAIL\nFAIL\texample.invalid/a\t0.1s\n"},
			[]string{"TestAlice (example.invalid/a)\n    a_test.go:1: one"}, []string{"fine", "TestBob"}},
		{"panic", map[string]any{"exit_code": 1, "stdout": "--- FAIL: TestAlice (0.00s)\npanic: boom [recovered]\n\tpanic: boom\n\ngoroutine 7 [running]:\nexample.invalid/a.f()\n\t/src/a.go:7 +0x1\nFAIL\texample.invalid/a\t0.1s\n"},
			[]string{"TestAlice (example.invalid/a)", "panic: boom", "/src/a.go:7"}, nil},
		{"time limit", map[string]any{"exit_code": 1, "stdout": "panic: test timed out after 1s\n\trunning tests:\n\t\tTestAlice (1s)\n" + strings.Repeat("\tframe\n", 2000) + "FAIL\texample.invalid/a\t1s\n"},
			[]string{"test timed out", "TestAlice (1s)", "example.invalid/a"}, nil},
		{"many tests", map[string]any{"exit_code": 1, "stdout": many + "FAIL\texample.invalid/a\t0.1s\n"},
			[]string{"Test00", "a_test.go:0:", "more failed tests"}, []string{"Test39"}},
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
