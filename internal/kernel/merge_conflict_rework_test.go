package kernel

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/store"
)

// A delivery whose merge is rejected as a content conflict goes back to a worker with the
// new base and its paths. Repeated conflicts alone do not open a loop alert.
func TestMergeConflictSchedulesRebaseRework(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	var briefs []string
	var cause domain.RunCause
	plain := *ff.dispatch
	ff.dispatch.enqueueFn = func(ctx context.Context, tx store.Tx, req dispatch.EnqueueRequest) (dispatch.EnqueueResult, error) {
		briefs, cause = append(briefs, req.BriefOverride), req.Cause
		return plain.Enqueue(ctx, tx, req)
	}
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-strong", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"strong"}, OK: true,
	}))(t)
	draft := ff.repoDraft()
	draft.RepoTargets[0].PathsHint = []string{"internal/kernel/board.go"}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	tip := func(n int) string { return strings.Repeat(string(rune('a'+n)), 40) }
	base := tip(0)
	const reportedPath = "internal/kernel/wait.go"

	// conflict records a rebase conflict for a fresh merge run of the delivered dossier.
	conflict := func(round int) {
		t.Helper()
		base = tip(min(round, 4)) // the sixth conflict comes on the tip of the fifth
		d = ff.dossier(d.ID)
		d.State, d.WaitingOn = domain.DossierDelivered, domain.WaitL2
		put(&ff.db.tx.dossiers, d.ID, d)
		nonce := string(ff.ids.NewID())
		run := domain.Run{
			ID: ff.ids.NewID(), DossierID: &d.ID, Role: domain.RunMerge, Runtime: "merge", NodeID: ff.node.ID,
			LeaseEpoch: 1, LeaseNonceHash: dispatch.LeaseNonceHash(nonce), RouterStateVer: dispatch.RouterStateVer,
			PolicyPackVer: d.PolicyPackVer, IntentRev: d.Intent.Rev, QueuedAt: ff.clock.at,
		}
		put(&ff.db.tx.runs, run.ID, run)
		opID := domain.SHA256Hex([]byte{byte(round)})
		put(&ff.db.tx.sideEffects, opID, domain.SideEffect{
			OpID: opID, DossierID: d.ID, RunID: run.ID, LeaseEpoch: 1, IntentRev: d.Intent.Rev,
			Action: domain.ActionMerge, Target: "refs/heads/main", State: domain.SideEffectRequested,
			RequestedAt: ff.clock.at, UpdatedAt: ff.clock.at, LeaseNonceHash: run.LeaseNonceHash, NodeID: ff.node.ID,
		})
		var paths []string
		if round >= 2 {
			paths = []string{reportedPath}
		}
		unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, RecordSideEffectRequest{
			OpID: opID, RunID: run.ID, LeaseEpoch: 1, LeaseNonce: nonce,
			State: domain.SideEffectFenceRejected, ResultRef: base, Reason: merge.ReasonRebaseConflict,
			ConflictPaths: paths,
		}))(t)
		d = ff.dossier(d.ID)
	}
	reworkRuns := func() (n int) {
		for _, run := range ff.db.tx.runs {
			if run.Role == domain.RunWorker && run.Provenance != nil && *run.Provenance == domain.RunFromRework {
				n++
			}
		}
		return n
	}
	conflict(0)
	equal(t, "conflict reworks scheduled", reworkRuns(), 1)
	equal(t, "dossier back with a worker", d.State, domain.DossierRunning)
	equal(t, "worker not waiting", d.WaitingOn, domain.WaitNone)
	brief := briefs[len(briefs)-1]
	for _, want := range []string{"cherry-pick", "onto " + base, `Git reported no conflicting file; the item declared "internal/kernel/board.go"`, "keeping both sides' intent"} {
		if !strings.Contains(brief, want) {
			t.Fatalf("brief %q lacks %q", brief, want)
		}
	}

	conflict(1)
	equal(t, "second conflict goes back to worker", reworkRuns(), 2)
	equal(t, "second conflict returns to running", d.State, domain.DossierRunning)
	equal(t, "second conflict does not stop", d.WaitingOn, domain.WaitNone)
	equal(t, "no wake on second conflict", len(unwrap(ff.db.tx.WakeTriggers(ctx, "", true))(t)), 0)
	equal(t, "no question on second conflict", len(unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)), 0)
	check(t, ff.svc.Sweep(ctx))
	for _, alert := range unwrap(ff.db.tx.Alerts(ctx, nil))(t) {
		if alert.Kind == domain.AlertLoop {
			t.Fatalf("replay conflicts opened a loop alert: %s", alert.Message)
		}
	}

	old := artifact(domain.ArtifactCommit, "earlier delivery")
	current := artifact(domain.ArtifactCommit, "current delivery")
	put(&ff.db.tx.artifacts, current.SHA256, current)
	p := domain.ProbeResult{ID: "old-probe", DossierID: d.ID, IntentRev: d.Intent.Rev,
		DeliverySHA256: old.SHA256, CheckID: "earlier-failed-check", RunID: "old-verifier",
		Result: domain.VerificationFail, RecordedAt: ff.clock.at.Add(-time.Hour)}
	check(t, ff.db.tx.InsertProbeResult(ctx, p,
		processorEvent(ff.ids, domain.EventProbeRecorded, domain.EntityProbe, p.ID, &d.ID, p.RecordedAt)))
	d.Delivery = &domain.Delivery{ArtifactSHA256: current.SHA256, IntentRev: d.Intent.Rev, DeliveredAt: ff.clock.at}
	put(&ff.db.tx.dossiers, d.ID, d)
	cursor := waitCursor(t, ff.fixture)
	for round := 2; round < 5; round++ {
		conflict(round)
		equal(t, "conflict goes back to worker", reworkRuns(), round+1)
		equal(t, "worker not waiting", d.WaitingOn, domain.WaitNone)
		if brief := briefs[len(briefs)-1]; !strings.Contains(brief, reportedPath) {
			t.Fatalf("brief %q does not name %q", brief, reportedPath)
		}
	}
	equal(t, "five conflicts on five tips open no question", len(unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)), 0)
	conflict(5)
	equal(t, "the same tip again queues no worker", reworkRuns(), 5)
	equal(t, "held on L3", d.WaitingOn, domain.WaitL3)
	equal(t, "a conflict is no attempt", len(d.Attempts), 0)
	equal(t, "conflicts leave the stored rework count unchanged", d.ReworkCount, 0)
	asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
	equal(t, "one question", len(asks), 1)
	equal(t, "question about the conflict", asks[0].Is(domain.AboutMergeConflict), true)
	equal(t, "supervisor hears of it first", asks[0].Rule().SupervisorFirst, true)
	equal(t, "earlier delivery's check cannot be rerun", slices.Contains(asks[0].Options, domain.RerunCheckOption), false)
	news := unwrap(ff.svc.WaitInbox(ctx, owner, WaitInboxRequest{Cursor: cursor}))(t)
	i := slices.IndexFunc(news.Status, func(line domain.StatusLine) bool { return line.Ref == asks[0].ID })
	if i < 0 {
		t.Fatalf("news is missing the conflict question: %+v", news)
	}
	line := news.Status[i]
	if strings.Contains(line.Reason, string(p.CheckID)) || strings.Contains(line.Question, string(p.CheckID)) {
		t.Errorf("news shows the earlier delivery's check: %+v", line)
	}
	for _, question := range []string{asks[0].Question, line.Question} {
		if !strings.Contains(question, "conflicts with refs/heads/main") || !strings.Contains(question, reportedPath) ||
			!strings.Contains(question, "same commit "+base) || strings.Contains(question, "rework budget") {
			t.Errorf("question does not describe the repeated conflict: %s", question)
		}
	}
	l3 := domain.Principal{ID: owner.ID, Kind: domain.PrincipalL3}
	unwrap(ff.svc.IssueToken(ctx, owner, IssueTokenRequest{
		Principal: l3, Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("alice-l3-token")),
	}))(t)
	unwrap(ff.svc.AnswerAsk(ctx, l3, AskAnswer{AskID: asks[0].ID, Option: "retry", Reason: "Keep both edits."}))(t)
	equal(t, "retry queues a worker", reworkRuns(), 6)
	equal(t, "the retry is a conflict round", cause, domain.RunCauseConflict)
	unwrap(write(ctx, ff.svc.(*service), l0, func(c command) (struct{}, error) {
		retries, err := c.l3ReworkRetries(d.ID)
		equal(t, "retries that count", retries, 0)
		return struct{}{}, err
	}))(t)
	retry := ff.dossier(d.ID)
	if strings.Contains(retry.Approach, "Rebase-only rework") {
		t.Errorf("retry approach keeps the previous conflict: %s", retry.Approach)
	}
	for _, want := range []string{"Rebase onto the latest refs/heads/main first", reportedPath, "Keep both edits."} {
		if !strings.Contains(retry.Approach, want) {
			t.Errorf("retry approach lacks %q: %s", want, retry.Approach)
		}
	}
}

// Only a clean end without a commit with that line on its own reports that both sides cannot be kept.
func TestConflictStands(t *testing.T) {
	none := domain.NoCommitMessage + ": "
	for message, want := range map[string]bool{
		none + "Both rename the flag.\n" + conflictStandsLine:                                     true,
		none + "Both rename the flag.\n" + conflictStandsLine + "\nCompared tip a with earlier b": true,
		none + conflictStandsLine: true,
		none + conflictStandsLine + "\nThe other repository needs no change.": true,
		none + "No reason for " + conflictStandsLine:                          false,
		"runtime failed: Both rename the flag.\n" + conflictStandsLine:        false,
	} {
		if _, got := conflictStands(message); got != want {
			t.Errorf("conflictStands(%q) = %v, want %v", message, got, want)
		}
	}
}
