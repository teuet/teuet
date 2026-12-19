package merge

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestRunnerFastForward(t *testing.T) {
	h := newHarness()
	c := cand("d1", 2)
	c.IntentRev = 3
	res, err := h.run(t.Context(), batchOf(c))
	if err != nil {
		t.Fatal(err)
	}
	if ids(res.Committed) != "d1" || res.Bisected || len(res.Rejected) != 0 || len(res.Unknown) != 0 {
		t.Fatalf("result = %+v", res)
	}
	if res.PublishedOID != h.git.tip || h.git.tip == oidN(1) {
		t.Fatalf("published %q tip %q", res.PublishedOID, h.git.tip)
	}
	if len(h.git.pushes) != 1 || len(h.git.live) != 0 {
		t.Fatalf("pushes %d live %#v", len(h.git.pushes), h.git.live)
	}
	wantOp := domain.SideEffectOpID(c.DossierID, c.IntentRev, domain.ActionMerge, "refs/heads/main")
	if len(h.fence.checks) != 2 || h.fence.checks[0].OpID != wantOp || h.fence.checks[1].OpID != wantOp {
		t.Fatalf("checks = %+v", h.fence.checks)
	}
	chk := h.fence.checks[0]
	if chk.RunID != "merge-run" || chk.LeaseEpoch != 7 || chk.DossierID != "d1" || chk.IntentRev != 3 ||
		chk.Action != domain.ActionMerge || chk.Target != "refs/heads/main" {
		t.Fatalf("fence request = %+v", chk)
	}
	if chk.RunID == c.RunID {
		t.Fatal("fence run id used the worker run instead of the merge lease")
	}
	if len(h.fence.outcomes) != 1 || h.fence.outcomes[0].State != domain.SideEffectCommitted ||
		h.fence.outcomes[0].OpID != wantOp || h.fence.outcomes[0].ResultRef != res.PublishedOID ||
		h.fence.outcomes[0].LeaseEpoch != 7 || h.fence.outcomes[0].RunID != "merge-run" {
		t.Fatalf("outcomes = %+v", h.fence.outcomes)
	}
	want := []string{
		"check d1 true requested",
		"query absent",
		"fetch refs/heads/main",
		"create refs/teuet/tmp/1",
		"apply d1",
		"message " + oidN(21),
		"verify refs/teuet/tmp/1",
		"query absent",
		"check d1 true requested",
		"push refs/heads/main",
		"record committed d1",
		"delete refs/teuet/tmp/1",
	}
	if strings.Join(h.tr.lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("events:\n%s", strings.Join(h.tr.lines, "\n"))
	}

	// A second call is a successor: it observes the op id and does not push again.
	before := len(h.git.pushes)
	res, err = h.run(t.Context(), batchOf(c))
	if err != nil {
		t.Fatal(err)
	}
	if ids(res.Committed) != "d1" || len(h.git.pushes) != before {
		t.Fatalf("retry pushed again: result %+v pushes %d", res, len(h.git.pushes))
	}
	if h.fence.outcomes[len(h.fence.outcomes)-1].State != domain.SideEffectCommitted {
		t.Fatalf("successor did not record the observed commit: %+v", h.fence.outcomes)
	}
}

func TestRunnerRefusesUnsafePublish(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*harness, *Batch)
		wantErr error
	}{
		{name: "fleet target", mutate: func(_ *harness, b *Batch) { b.TargetRef = "refs/heads/fleet/queue" }, wantErr: ErrFleetTarget},
		{name: "short fleet target", mutate: func(_ *harness, b *Batch) { b.TargetRef = "fleet/queue" }, wantErr: ErrFleetTarget},
		{name: "unsafe target", mutate: func(_ *harness, b *Batch) { b.TargetRef = "refs/heads/main\n" }, wantErr: ErrInvalidRef},
		{name: "batch of five", mutate: func(_ *harness, b *Batch) {
			b.Candidates = []Candidate{cand("a", 1), cand("b", 2), cand("c", 3), cand("d", 4), cand("e", 5)}
		}, wantErr: ErrBatchTooLarge},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness()
			b := batchOf(cand("d1", 2))
			tc.mutate(h, &b)
			_, err := h.run(t.Context(), b)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if len(h.tr.lines) != 0 || h.git.tip != oidN(1) {
				t.Fatalf("refused publish still acted: events %v tip %s", h.tr.lines, h.git.tip)
			}
		})
	}
}

func TestRunnerInputGuards(t *testing.T) {
	h := newHarness()
	ctx := t.Context()
	if _, err := NewRunner(nil, h.git, h.fence).Execute(ctx, "/tmp/repo", "merge-run", 7, batchOf(cand("d1", 2))); !errors.Is(err, errRunnerDeps) {
		t.Fatalf("nil planner: %v", err)
	}
	if _, err := NewRunner(NewPlanner(), nil, h.fence).Execute(ctx, "/tmp/repo", "merge-run", 7, batchOf(cand("d1", 2))); !errors.Is(err, errRunnerDeps) {
		t.Fatalf("nil git: %v", err)
	}
	if _, err := h.runner.Execute(ctx, "  ", "merge-run", 7, batchOf(cand("d1", 2))); !errors.Is(err, errRepoRoot) {
		t.Fatalf("blank root: %v", err)
	}
	if _, err := h.runner.Execute(ctx, "/tmp/repo", "", 7, batchOf(cand("d1", 2))); !errors.Is(err, errMergeRun) {
		t.Fatalf("blank run: %v", err)
	}
	if _, err := h.runner.Execute(ctx, "/tmp/repo", "merge-run", 0, batchOf(cand("d1", 2))); !errors.Is(err, errLeaseEpoch) {
		t.Fatalf("epoch 0: %v", err)
	}
	if len(h.tr.lines) != 0 {
		t.Fatalf("guards called git or fence: %v", h.tr.lines)
	}
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := h.run(ctx, batchOf(cand("d1", 2))); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
}

func TestRunnerFenceRejectsBeforeFetch(t *testing.T) {
	h := newHarness()
	h.fence.decide = func(int, FenceCheckRequest) FenceCheckResult {
		return FenceCheckResult{Allowed: false, State: domain.SideEffectFenceRejected, Reason: "stale lease epoch"}
	}
	rejected := cand("d1", 2)
	protected := cand("nope", 3)
	protected.Branch = "refs/heads/release"
	dup := cand("d1", 4)
	res, err := h.run(t.Context(), batchOf(rejected, protected, dup))
	if err != nil {
		t.Fatal(err)
	}
	if ids(res.Rejected) != "nope,d1,d1" {
		t.Fatalf("rejected %s", ids(res.Rejected))
	}
	if ids(res.Committed) != "" || len(h.git.pushes) != 0 || h.git.tip != oidN(1) {
		t.Fatalf("published despite fence rejection: %+v tip %s", res, h.git.tip)
	}
	if countPrefix(h.tr.lines, "fetch ") != 0 || countPrefix(h.tr.lines, "push ") != 0 {
		t.Fatalf("git ran after rejection:\n%s", strings.Join(h.tr.lines, "\n"))
	}
	if len(h.fence.outcomes) != 0 {
		t.Fatalf("runner recorded a fence rejection itself: %+v", h.fence.outcomes)
	}
	if len(h.fence.checks) != 1 || h.fence.checks[0].DossierID != "d1" {
		t.Fatalf("checks = %+v", h.fence.checks)
	}
	got := map[string]bool{}
	for _, c := range res.Rejected {
		got[string(c.DossierID)+":"+c.Branch] = true
	}
	if !got["nope:refs/heads/release"] || !got["d1:refs/heads/fleet/d1/run"] {
		t.Fatalf("rejected set = %+v", res.Rejected)
	}
}

func TestRunnerRevokesBeforePush(t *testing.T) {
	h := newHarness()
	var checks int
	h.fence.decide = func(int, FenceCheckRequest) FenceCheckResult {
		checks++
		if checks >= 2 {
			return FenceCheckResult{Allowed: false, State: domain.SideEffectFenceRejected, Reason: "dossier parked"}
		}
		return FenceCheckResult{Allowed: true, State: domain.SideEffectRequested}
	}
	res, err := h.run(t.Context(), batchOf(cand("d1", 2)))
	if err != nil {
		t.Fatal(err)
	}
	if ids(res.Rejected) != "d1" || len(h.git.pushes) != 0 || h.git.tip != oidN(1) {
		t.Fatalf("push survived a stale pre-publish check: %+v tip %s events\n%s", res, h.git.tip, strings.Join(h.tr.lines, "\n"))
	}
	if len(h.git.live) != 0 {
		t.Fatalf("temporary ref leaked: %#v", h.git.live)
	}
	if countPrefix(h.tr.lines, "push ") != 0 {
		t.Fatal(strings.Join(h.tr.lines, "\n"))
	}
}

func TestRunnerBisect(t *testing.T) {
	t.Run("apply conflict", func(t *testing.T) {
		h := newHarness()
		h.git.failApply["d3"] = true
		res, err := h.run(t.Context(), batchOf(cand("d1", 2), cand("d2", 3), cand("d3", 4), cand("d4", 5)))
		if err != nil {
			t.Fatal(err)
		}
		if !res.Bisected {
			t.Fatal("expected bisection")
		}
		if ids(res.Committed) != "d1,d2,d4" || ids(res.Rejected) != "d3" {
			t.Fatalf("committed %s rejected %s", ids(res.Committed), ids(res.Rejected))
		}
		if len(h.git.pushes) != 3 || h.git.tip == oidN(1) {
			t.Fatalf("pushes %d tip %s", len(h.git.pushes), h.git.tip)
		}
		assertPushesAreProtected(t, h)
	})

	t.Run("combined verify failure", func(t *testing.T) {
		h := newHarness()
		h.git.failTogether = true
		res, err := h.run(t.Context(), batchOf(cand("d1", 2), cand("d2", 3)))
		if err != nil {
			t.Fatal(err)
		}
		if !res.Bisected || ids(res.Committed) != "d1,d2" || len(res.Rejected) != 0 {
			t.Fatalf("result = committed %s rejected %s bisected %v", ids(res.Committed), ids(res.Rejected), res.Bisected)
		}
		if len(h.git.pushes) != 2 {
			t.Fatalf("pushes = %d", len(h.git.pushes))
		}
	})

	t.Run("singleton conflict is not bisected", func(t *testing.T) {
		h := newHarness()
		h.git.failApply["d1"] = true
		res, err := h.run(t.Context(), batchOf(cand("d1", 2)))
		if err != nil {
			t.Fatal(err)
		}
		if res.Bisected || ids(res.Rejected) != "d1" || len(h.git.pushes) != 0 || h.git.tip != oidN(1) {
			t.Fatalf("result %+v tip %s", res, h.git.tip)
		}
	})
}

// TestMergeRejectsHandleOrWIPCommitMessage covers the commit-message guard
// (AGENTS.md "Commits and history"): a candidate whose commit message carries a
// planning handle, or a Git WIP/fixup!/squash! marker, is rejected rather than
// published, and a bad candidate inside a larger batch is isolated by bisection
// rather than failing the whole run.
func TestMergeRejectsHandleOrWIPCommitMessage(t *testing.T) {
	cases := []struct {
		name string
		msg  string
	}{
		{"planning handle", "O12.KR3.W7 land the thing"},
		{"wip marker", "WIP: land the thing"},
		{"fixup marker", "fixup! land the thing"},
		{"squash marker", "squash! land the thing"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness()
			h.git.messages["d1"] = tc.msg
			res, err := h.run(t.Context(), batchOf(cand("d1", 2)))
			if err != nil {
				t.Fatal(err)
			}
			if ids(res.Rejected) != "d1" || len(res.Committed) != 0 || len(h.git.pushes) != 0 {
				t.Fatalf("result = %+v pushes %d", res, len(h.git.pushes))
			}
			if last := h.fence.outcomes[len(h.fence.outcomes)-1]; last.Reason != ReasonForbiddenCommitMessage {
				t.Fatalf("outcomes = %+v, want reason %s", h.fence.outcomes, ReasonForbiddenCommitMessage)
			}
		})
	}

	t.Run("isolated by bisection in a batch", func(t *testing.T) {
		h := newHarness()
		h.git.messages["d3"] = "WIP checkpoint"
		res, err := h.run(t.Context(), batchOf(cand("d1", 2), cand("d2", 3), cand("d3", 4), cand("d4", 5)))
		if err != nil {
			t.Fatal(err)
		}
		if !res.Bisected || ids(res.Committed) != "d1,d2,d4" || ids(res.Rejected) != "d3" {
			t.Fatalf("committed %s rejected %s bisected %v", ids(res.Committed), ids(res.Rejected), res.Bisected)
		}
	})
}

func TestRunnerOneFenceRejectionLeavesTheRest(t *testing.T) {
	h := newHarness()
	h.fence.decide = func(_ int, req FenceCheckRequest) FenceCheckResult {
		if req.DossierID == "d2" {
			return FenceCheckResult{Allowed: false, State: domain.SideEffectFenceRejected, Reason: "open contest"}
		}
		return FenceCheckResult{Allowed: true, State: domain.SideEffectRequested}
	}
	res, err := h.run(t.Context(), batchOf(cand("d1", 2), cand("d2", 3), cand("d3", 4)))
	if err != nil {
		t.Fatal(err)
	}
	if ids(res.Committed) != "d1,d3" || ids(res.Rejected) != "d2" || res.Bisected {
		t.Fatalf("committed %s rejected %s bisected %v", ids(res.Committed), ids(res.Rejected), res.Bisected)
	}
	for _, op := range h.git.pushes {
		if op == domain.SideEffectOpID("d2", 1, domain.ActionMerge, "refs/heads/main") {
			t.Fatal("rejected dossier was pushed")
		}
	}
	if len(h.git.pushes) != 2 {
		t.Fatalf("pushes = %d", len(h.git.pushes))
	}
}

func TestRunnerOutcomeUnknown(t *testing.T) {
	c1 := cand("d1", 2)
	c2 := cand("d2", 3)
	op1 := domain.SideEffectOpID(c1.DossierID, c1.IntentRev, domain.ActionMerge, "refs/heads/main")

	t.Run("undetermined before push", func(t *testing.T) {
		h := newHarness()
		h.git.unknown[op1] = true
		res, err := h.run(t.Context(), batchOf(c1))
		if !errors.Is(err, ErrOutcomeUnknown) {
			t.Fatalf("err = %v", err)
		}
		if ids(res.Unknown) != "d1" || len(h.git.pushes) != 0 || countPrefix(h.tr.lines, "fetch ") != 0 {
			t.Fatalf("result %+v events\n%s", res, strings.Join(h.tr.lines, "\n"))
		}
		if len(h.fence.outcomes) != 1 || h.fence.outcomes[0].State != domain.SideEffectOutcomeUnknown {
			t.Fatalf("outcomes %+v", h.fence.outcomes)
		}
		if h.git.tip != oidN(1) {
			t.Fatalf("tip moved to %s", h.git.tip)
		}
	})

	t.Run("undetermined operation does not block another candidate", func(t *testing.T) {
		h := newHarness()
		h.git.unknown[op1] = true
		res, err := h.run(t.Context(), batchOf(c1, c2))
		if !errors.Is(err, ErrOutcomeUnknown) || ids(res.Unknown) != "d1" || ids(res.Committed) != "d2" {
			t.Fatalf("result %+v, err %v", res, err)
		}
		op2 := domain.SideEffectOpID(c2.DossierID, c2.IntentRev, domain.ActionMerge, "refs/heads/main")
		if len(h.git.pushes) != 1 || h.git.pushes[0] != op2 {
			t.Fatalf("pushes %v, want only %s", h.git.pushes, op2)
		}
	})

	t.Run("lost push stays undetermined", func(t *testing.T) {
		h := newHarness()
		h.git.unknownPushes = 1
		h.git.unknownAfterPush = true
		res, err := h.run(t.Context(), batchOf(c1, c2))
		if !errors.Is(err, ErrOutcomeUnknown) {
			t.Fatalf("err = %v", err)
		}
		if len(h.git.pushes) != 1 {
			t.Fatalf("pushes = %d, want 1\n%s", len(h.git.pushes), strings.Join(h.tr.lines, "\n"))
		}
		if ids(res.Unknown) != "d1" || ids(res.Committed) != "" {
			t.Fatalf("result committed %s unknown %s", ids(res.Committed), ids(res.Unknown))
		}
		if h.fence.outcomes[len(h.fence.outcomes)-1].State != domain.SideEffectOutcomeUnknown {
			t.Fatalf("outcomes %+v", h.fence.outcomes)
		}
		if h.git.tip != oidN(1) {
			t.Fatalf("tip moved on an undetermined push: %s", h.git.tip)
		}
	})

	t.Run("lost push observed on the target", func(t *testing.T) {
		h := newHarness()
		h.git.unknownPushes = 1
		h.git.stampUnknown = true
		res, err := h.run(t.Context(), batchOf(c1))
		if err != nil {
			t.Fatal(err)
		}
		if ids(res.Committed) != "d1" || len(h.git.pushes) != 1 || res.PublishedOID == "" {
			t.Fatalf("result %+v pushes %d", res, len(h.git.pushes))
		}
		if h.fence.outcomes[len(h.fence.outcomes)-1].State != domain.SideEffectCommitted {
			t.Fatalf("outcomes %+v", h.fence.outcomes)
		}
	})

	t.Run("lost push known absent is not retried", func(t *testing.T) {
		h := newHarness()
		h.git.unknownPushes = 1
		res, err := h.run(t.Context(), batchOf(c1, c2))
		if !errors.Is(err, ErrLostPushNotRetried) {
			t.Fatalf("err = %v", err)
		}
		if len(h.git.pushes) != 1 || ids(res.Committed) != "" || ids(res.Unknown) != "" {
			t.Fatalf("pushes %d result committed %s unknown %s", len(h.git.pushes), ids(res.Committed), ids(res.Unknown))
		}
		for _, o := range h.fence.outcomes {
			if o.State == domain.SideEffectOutcomeUnknown || o.State == domain.SideEffectCommitted {
				t.Fatalf("recorded %s after a known-absent lost push", o.State)
			}
		}
	})

	t.Run("already suspended by the kernel", func(t *testing.T) {
		h := newHarness()
		h.fence.decide = func(int, FenceCheckRequest) FenceCheckResult {
			return FenceCheckResult{Allowed: false, State: domain.SideEffectOutcomeUnknown, Reason: "still suspended"}
		}
		res, err := h.run(t.Context(), batchOf(c1))
		if !errors.Is(err, ErrOutcomeUnknown) {
			t.Fatalf("err = %v", err)
		}
		if ids(res.Unknown) != "d1" || len(h.git.pushes) != 0 || len(h.fence.outcomes) != 0 || countPrefix(h.tr.lines, "fetch ") != 0 {
			t.Fatalf("result %+v outcomes %+v events\n%s", res, h.fence.outcomes, strings.Join(h.tr.lines, "\n"))
		}
	})
}

func TestRunnerQueryAndTransportErrors(t *testing.T) {
	h := newHarness()
	h.git.queryErr = errors.New("target unreadable")
	if res, err := h.run(t.Context(), batchOf(cand("d1", 2))); !errors.Is(err, ErrOutcomeUnknown) ||
		len(res.Unknown) != 1 || len(h.fence.outcomes) != 1 || h.fence.outcomes[0].State != domain.SideEffectOutcomeUnknown ||
		len(h.git.pushes) != 0 || countPrefix(h.tr.lines, "fetch ") != 0 {
		t.Fatalf("query error still published: %v\n%s", err, strings.Join(h.tr.lines, "\n"))
	}

	h = newHarness()
	h.fence.checkErr = errors.New("kernel unavailable")
	if _, err := h.run(t.Context(), batchOf(cand("d1", 2))); err == nil || countPrefix(h.tr.lines, "fetch ") != 0 || len(h.git.pushes) != 0 {
		t.Fatalf("check error still published: %v", err)
	}

	h = newHarness()
	h.git.fetchErr = errors.New("remote unavailable")
	if _, err := h.run(t.Context(), batchOf(cand("d1", 2))); err == nil || len(h.git.pushes) != 0 {
		t.Fatalf("fetch error still published: %v", err)
	}

	h = newHarness()
	h.git.rejectPush = true
	res, err := h.run(t.Context(), batchOf(cand("d1", 2)))
	if err != nil || ids(res.Rejected) != "d1" || len(h.git.pushes) != 1 || h.git.tip != oidN(1) {
		t.Fatalf("err %v result %+v tip %s", err, res, h.git.tip)
	}

	h = newHarness()
	h.git.genericPushErr = true
	if _, err := h.run(t.Context(), batchOf(cand("d1", 2))); err == nil || len(h.git.pushes) != 1 || h.git.tip != oidN(1) {
		t.Fatalf("generic push err %v pushes %d", err, len(h.git.pushes))
	}

	h = newHarness()
	h.git.emptyOID = true
	if _, err := h.run(t.Context(), batchOf(cand("d1", 2))); !errors.Is(err, errEmptyPush) || h.git.tip != oidN(1) {
		t.Fatalf("empty oid err %v tip %s", err, h.git.tip)
	}

	h = newHarness()
	h.fence.recordErr = errors.New("ledger full")
	res, err = h.run(t.Context(), batchOf(cand("d1", 2)))
	if err == nil || ids(res.Committed) != "d1" || len(h.git.pushes) != 1 || res.PublishedOID == "" {
		t.Fatalf("record failure hid the publish: err %v result %+v", err, res)
	}

	h = newHarness()
	h.git.badTemp = true
	if _, err := h.run(t.Context(), batchOf(cand("d1", 2))); !errors.Is(err, errTempRef) || len(h.git.pushes) != 0 {
		t.Fatalf("bad temp err %v pushes %d", err, len(h.git.pushes))
	}

	h = newHarness()
	h.git.tip = ""
	if _, err := h.run(t.Context(), batchOf(cand("d1", 2))); !errors.Is(err, errEmptyTip) || len(h.git.pushes) != 0 {
		t.Fatalf("empty tip err %v", err)
	}
}

func TestRunnerCancelBeforePush(t *testing.T) {
	h := newHarness()
	ctx, cancel := context.WithCancel(t.Context())
	h.fence.cancel = cancel
	h.fence.cancelOn = 2
	_, err := h.run(ctx, batchOf(cand("d1", 2)))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if len(h.git.pushes) != 0 || h.git.tip != oidN(1) {
		t.Fatalf("cancelled run published: pushes %d tip %s", len(h.git.pushes), h.git.tip)
	}
}

func TestRunnerBisectMustShrink(t *testing.T) {
	h := newHarness()
	h.git.failTogether = true
	h.runner = NewRunner(stuckPlanner{}, h.git, h.fence)
	_, err := h.run(t.Context(), batchOf(cand("d1", 2), cand("d2", 3)))
	if !errors.Is(err, errBisect) {
		t.Fatalf("err = %v", err)
	}
	if len(h.git.pushes) != 0 || h.git.tip != oidN(1) {
		t.Fatalf("stuck bisect published: pushes %d tip %s", len(h.git.pushes), h.git.tip)
	}
}

func TestRunnerPlansThenPublishes(t *testing.T) {
	h := newHarness()
	var in []Candidate
	for _, id := range []string{"a", "b", "c", "d", "e", "f"} {
		in = append(in, cand(id, len(in)+2))
	}
	batches := NewPlanner().PlanBatches("repo-1", "refs/heads/main", in, 4)
	if len(batches) != 2 || len(batches[0].Candidates) != 4 || len(batches[1].Candidates) != 2 {
		t.Fatalf("plan = %d batches", len(batches))
	}
	var committed []string
	for _, b := range batches {
		res, err := h.run(t.Context(), b)
		if err != nil {
			t.Fatal(err)
		}
		if res.Bisected {
			t.Fatal("clean batches were bisected")
		}
		committed = append(committed, ids(res.Committed))
	}
	if strings.Join(committed, "|") != "a,b,c,d|e,f" {
		t.Fatalf("committed %s", strings.Join(committed, "|"))
	}
	if len(h.git.pushes) != 6 {
		t.Fatalf("pushes = %d", len(h.git.pushes))
	}
	assertPushesAreProtected(t, h)
}

func TestRunnerAlreadyCommittedBatch(t *testing.T) {
	h := newHarness()
	c := cand("d1", 2)
	op := domain.SideEffectOpID(c.DossierID, c.IntentRev, domain.ActionMerge, "refs/heads/main")
	h.git.ops[op] = oidN(8)
	h.git.tip = oidN(8)
	res, err := h.run(t.Context(), batchOf(c, cand("d2", 3)))
	if err != nil {
		t.Fatal(err)
	}
	if ids(res.Committed) != "d1,d2" || len(h.git.pushes) != 1 {
		t.Fatalf("committed %s pushes %d events\n%s", ids(res.Committed), len(h.git.pushes), strings.Join(h.tr.lines, "\n"))
	}
	if h.git.pushes[0] == op {
		t.Fatal("already committed op was pushed")
	}
}

// TestMergeAutoRebasesOntoMovedMainAndPublishes covers the case where main moves between
// the fetch that builds the temporary ref and the push's CAS check: the runner rebuilds
// onto the new tip and republishes itself, inside one Execute call, instead of reporting
// a stale-base rejection that would send the dossier back to a worker (SPEC §4.9).
func TestMergeAutoRebasesOntoMovedMainAndPublishes(t *testing.T) {
	h := newHarness()
	h.git.staleBasePushes = 1
	c := cand("d1", 2)

	res, err := h.run(t.Context(), batchOf(c))
	if err != nil {
		t.Fatal(err)
	}
	if ids(res.Committed) != "d1" || len(res.Rejected) != 0 || len(res.StaleBase) != 0 || res.Bisected {
		t.Fatalf("result = %+v", res)
	}
	if res.PublishedOID == "" || res.PublishedOID != h.git.tip {
		t.Fatalf("published %q tip %q", res.PublishedOID, h.git.tip)
	}
	// Two full build-and-push cycles: the first one losing the race, the second landing
	// on the tip the runner rebuilt against after the loss.
	if len(h.git.pushes) != 2 || countPrefix(h.tr.lines, "fetch ") != 2 ||
		countPrefix(h.tr.lines, "apply d1") != 2 || countPrefix(h.tr.lines, "verify ") != 2 {
		t.Fatalf("pushes %d events\n%s", len(h.git.pushes), strings.Join(h.tr.lines, "\n"))
	}
	if len(h.git.live) != 0 {
		t.Fatalf("temporary ref leaked: %#v", h.git.live)
	}
	// The lost race itself is never recorded as a failure: only the final commit is.
	if len(h.fence.outcomes) != 1 || h.fence.outcomes[0].State != domain.SideEffectCommitted {
		t.Fatalf("outcomes = %+v", h.fence.outcomes)
	}
}

// TestMergeRebaseConflictReturnsToWorker covers a stale-base push whose rebuild onto the
// moved tip no longer applies: a genuine conflict git cannot resolve, distinct from the
// stale-base race itself, so it is rejected and goes back to a worker rather than retried
// again by the runner.
func TestMergeRebaseConflictReturnsToWorker(t *testing.T) {
	h := newHarness()
	h.git.staleBasePushes = 1
	h.git.failApplyFrom["d1"] = 2 // the first build succeeds; the rebuild after the race does not.
	c := cand("d1", 2)

	res, err := h.run(t.Context(), batchOf(c))
	if err != nil {
		t.Fatal(err)
	}
	if ids(res.Rejected) != "d1" || len(res.Committed) != 0 || len(res.StaleBase) != 0 {
		t.Fatalf("result = %+v", res)
	}
	if len(h.git.pushes) != 1 || h.git.pushes[0] != domain.SideEffectOpID(c.DossierID, c.IntentRev, domain.ActionMerge, "refs/heads/main") {
		t.Fatalf("pushes = %v", h.git.pushes)
	}
	if len(h.git.live) != 0 {
		t.Fatalf("temporary ref leaked: %#v", h.git.live)
	}
	if len(h.fence.outcomes) != 1 || h.fence.outcomes[0].State != domain.SideEffectFenceRejected ||
		h.fence.outcomes[0].Reason != ReasonRebaseConflict {
		t.Fatalf("outcomes = %+v", h.fence.outcomes)
	}
}

// TestMergeRebaseVerifyFailureReturnsToWorker covers the other half of
// TestMergeRebaseConflictReturnsToWorker: a stale-base push whose rebuild onto the moved tip
// applies clean but then fails VerifyTempRef is just as genuine a rebase conflict as one that
// fails to apply -- the candidate already applied and verified once before the race, so a
// second failure, of either kind, after the runner's own in-run rebase is not an unconfirmed
// guess. This is distinct from a bare first-attempt replay confirmation (ErrTextConflict before
// any push was ever attempted), which only confirms on a repeated apply failure.
func TestMergeRebaseVerifyFailureReturnsToWorker(t *testing.T) {
	h := newHarness()
	h.git.staleBasePushes = 1
	h.git.failVerifyFrom["d1"] = 2 // the first build verifies clean; the rebuild after the race does not.
	c := cand("d1", 2)

	res, err := h.run(t.Context(), batchOf(c))
	if err != nil {
		t.Fatal(err)
	}
	if ids(res.Rejected) != "d1" || len(res.Committed) != 0 || len(res.StaleBase) != 0 {
		t.Fatalf("result = %+v", res)
	}
	if len(h.fence.outcomes) != 1 || h.fence.outcomes[0].State != domain.SideEffectFenceRejected ||
		h.fence.outcomes[0].Reason != ReasonRebaseConflict {
		t.Fatalf("outcomes = %+v, want rebase_conflict for a verify failure after a stale-push rebuild", h.fence.outcomes)
	}
}

type stuckPlanner struct{}

func (stuckPlanner) PlanBatches(domain.ID, string, []Candidate, int) []Batch { return nil }
func (stuckPlanner) Bisect(failed Batch) (Batch, Batch)                      { return failed, failed }

func countPrefix(lines []string, prefix string) int {
	n := 0
	for _, line := range lines {
		if strings.HasPrefix(line, prefix) {
			n++
		}
	}
	return n
}

func assertPushesAreProtected(t *testing.T, h *harness) {
	t.Helper()
	for _, line := range h.tr.lines {
		if strings.HasPrefix(line, "fetch ") {
			ref := strings.TrimPrefix(line, "fetch ")
			if IsFleetBranch(ref) || ref != "refs/heads/main" {
				t.Fatalf("fetch ref %q", ref)
			}
		}
		if strings.HasPrefix(line, "push ") {
			ref := strings.TrimPrefix(line, "push ")
			if IsFleetBranch(ref) || ref != "refs/heads/main" {
				t.Fatalf("push ref %q", ref)
			}
		}
	}
}
