package kernel

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func (c command) sweepDetectors() error {
	w, err := c.currentWaits()
	if err != nil {
		return err
	}
	if err := c.detectWaitAlerts(w); err != nil {
		return err
	}
	return c.escalateOverdueWaits(w)
}

func TestOverdueDeliveredNodeWaitAsksOnce(t *testing.T) {
	f := newFixture(t)
	f.online()
	ctx := t.Context()
	svc := f.svc.(*service)
	svc.cfg.Audit = audit.New(f.ids)
	draft := f.draft()
	draft.Intent.Acceptance = []domain.Check{{ID: "check", Kind: domain.CheckProbe, Spec: "true", Required: true}}
	d := f.deliver(unwrap(svc.CreateDossier(ctx, owner, draft))(t))
	check(t, svc.update(ctx, l0, func(c command) error {
		_, err := c.setWaiting(d, domain.WaitNode, "waiting for a node to verify the delivery")
		return err
	}))
	advance := func(by time.Duration) []domain.Ask {
		f.clock.at = f.clock.at.Add(by)
		check(t, svc.update(ctx, l0, func(c command) error { return c.sweepDetectors() }))
		return unwrap(svc.DossierView(ctx, d.ID))(t).Asks
	}

	equal(t, "before the limit", len(advance(time.Hour-time.Second)), 0)
	asks := advance(time.Second)
	equal(t, "at the limit", len(asks), 1)
	ask := asks[0]
	if !ask.Is(domain.AboutEscalation) || !strings.Contains(ask.Question, "waiting for a node to verify the delivery") ||
		!strings.Contains(ask.Question, "Last event") {
		t.Fatalf("unexpected escalation: %+v", ask)
	}
	equal(t, "next sweep", len(advance(time.Minute)), 1)
	check(t, f.backingStore().View(ctx, func(r store.Reader) error {
		alerts := unwrap(r.Alerts(ctx, new(domain.AlertOpen)))(t)
		for _, alert := range alerts {
			if alert.Kind == domain.AlertIdleWait {
				t.Fatalf("question also raised idle_wait: %+v", alert)
			}
		}
		return nil
	}))
	unwrap(svc.AnswerAsk(ctx, owner, AskAnswer{AskID: ask.ID, Option: "retry"}))(t)
	if f.dossier(d.ID).WaitingOn == domain.WaitL3 {
		t.Fatal("retry left the item on the escalation hold")
	}
	equal(t, "retry starts a fresh wait", len(advance(time.Second)), 1)
}

func TestQueuedCheckOnIdleOrOfflineNodeAsks(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		online       bool
	}{
		{"idle", "given limit (1 runs at once)", true},
		{"external pressure", "memory pressure (11.00% full stalls over one minute)", true},
		{"offline", "no machine online", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := time.Date(2030, 2, 1, 0, 0, 0, 0, time.UTC)
			svc, db, kr, node, actor := newSteerReachFixture(t, at)
			clock := svc.(*service).clock.(*manualClock)
			ctx := t.Context()
			d := unwrap(svc.CreateDossier(ctx, owner, domain.DossierDraft{
				KRID: kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Check the delivery",
					Acceptance: []domain.Check{{ID: "smoke", Kind: domain.CheckProbe, Required: true, Spec: "true"}}},
			}))(t)
			d = DeliverForTest(t, db, svc, d, at)
			beat := func() {
				unwrap(svc.Heartbeat(ctx, actor, HeartbeatRequest{NodeID: node.ID, Capacity: &domain.NodeCapacity{
					Reason: "automatic" + domain.CheckCapacitySeparator + tc.reason,
				}}))(t)
			}
			unwrap(svc.Heartbeat(ctx, actor, HeartbeatRequest{NodeID: node.ID, Capacity: &domain.NodeCapacity{More: 1}}))(t)
			review := unwrap(svc.PullLease(ctx, actor, acceptancePull(node.ID, d, domain.RunReviewer)))(t)
			unwrap(svc.RecordReceipt(ctx, actor, approveReceipt(*review.Run, domain.Artifact{SHA256: d.Delivery.ArtifactSHA256})))(t)
			beat()
			check(t, svc.Sweep(ctx))
			hasStall := func() bool {
				t.Helper()
				check(t, svc.(*service).update(ctx, l0, command.sweepDetectors))
				return unwrap(read(ctx, db, func(r store.Reader) (bool, error) {
					alerts, err := r.Alerts(ctx, new(domain.AlertOpen))
					return slices.ContainsFunc(alerts, func(a domain.Alert) bool {
						return a.Kind == domain.AlertDispatchStall && slices.Contains(a.DossierIDs, d.ID)
					}), err
				}))(t)
			}
			clock.at = at.Add(audit.DispatchStallAfter - time.Second)
			if tc.online {
				beat()
			}
			equal(t, "stall before 15 minutes", hasStall(), false)
			clock.at = at.Add(audit.DispatchStallAfter)
			if tc.online {
				beat()
			}
			equal(t, "stall at 15 minutes", hasStall(), true)
			clock.at = at.Add(domain.IdleWaitLimit + dispatch.LeaseTTL)
			if tc.online {
				beat()
			}
			view := unwrap(svc.DossierView(ctx, d.ID))(t)
			if view.Wait.Until == nil || !view.Wait.Overdue(clock.at) || !strings.Contains(view.Wait.Detail.Token, tc.reason) {
				t.Fatalf("expected an overdue wait for %q, got %+v", tc.reason, view.Wait)
			}
			check(t, svc.Sweep(ctx))
			view = unwrap(svc.DossierView(ctx, d.ID))(t)
			if len(view.Asks) != 1 || !view.Asks[0].Is(domain.AboutEscalation) || !strings.Contains(view.Asks[0].Question, tc.reason) {
				t.Fatalf("expected one escalation about %q, got %+v", tc.reason, view.Asks)
			}
		})
	}
}

func TestStoppedNodeAndActiveDependencyShareNoItemAlerts(t *testing.T) {
	f := newFixture(t)
	f.online()
	ctx := t.Context()
	svc := f.svc.(*service)
	svc.cfg.Audit = audit.New(f.ids)
	upstream := f.create()
	dependent := f.create(upstream.ID)
	check(t, svc.update(ctx, l0, func(c command) error {
		node, err := c.tx.Node(ctx, "node")
		if err != nil {
			return err
		}
		node.LostAt = &c.at
		node.Rev++
		return c.tx.UpdateNode(ctx, node.Rev-1, node, c.event(domain.EventNodeLost, domain.EntityNode, node.ID, nil))
	}))
	for range 9 {
		f.create()
	}
	check(t, svc.update(ctx, l0, func(c command) error { return c.sweepEnqueue() }))
	f.clock.at = f.clock.at.Add(time.Hour)
	waits := unwrap(write(ctx, svc, l0, func(c command) (workFacts, error) { return c.currentWaits() }))(t)
	overdue := 0
	for _, wait := range waits.waits {
		if wait.Overdue(f.clock.at) {
			overdue++
		}
	}
	equal(t, "all ten node waits are overdue", overdue, 10)
	check(t, svc.update(ctx, l0, func(c command) error { return c.sweepDetectors() }))
	check(t, f.backingStore().View(ctx, func(r store.Reader) error {
		asks := unwrap(r.Asks(ctx, nil))(t)
		alerts := unwrap(r.Alerts(ctx, new(domain.AlertOpen)))(t)
		equal(t, "no per-item question", len(asks), 0)
		equal(t, "one message about the stopped node", len(alerts), 1)
		equal(t, "node lost alert", alerts[0].Kind, domain.AlertNodeLost)
		return nil
	}))
	view := unwrap(svc.DossierView(ctx, dependent.ID))(t)
	equal(t, "dependent waits on the active item", view.Wait.WaitingOn, domain.WaitDeps)
	equal(t, "active dependency has no deadline", view.Wait.UntilUnavailable, "dependency_has_no_deadline")
}

func TestUnfinishedItemsHaveARoundOrAnExplainedWait(t *testing.T) {
	f := newFixture(t)
	f.online()
	ctx := t.Context()
	rng := rand.New(rand.NewPCG(1, 19))
	ids := []domain.ID{f.create().ID}
	for step := range 72 {
		id := ids[rng.IntN(len(ids))]
		view := unwrap(f.svc.DossierView(ctx, id))(t)
		d := view.Dossier
		f.clock.at = f.clock.at.Add(3 * time.Minute)
		switch rng.IntN(8) {
		case 0:
			ids = append(ids, f.create().ID)
		case 1:
			if !domain.TerminalState(d.State) && d.State != domain.DossierParked {
				f.steer(d, domain.SteerPark, domain.SteerPayload{Park: &domain.ParkReason{Text: "wait for the next slot", ReactivateWhen: new(f.clock.at.Add(15 * time.Minute))}})
			}
		case 2:
			if d.State == domain.DossierParked {
				f.steer(d, domain.SteerReactivate, domain.SteerPayload{})
			}
		case 3:
			check(t, f.svc.Sweep(ctx))
		case 4:
			if d.State == domain.DossierOpen && d.BlockingAsk(domain.RunWorker, view.Asks) == nil {
				unwrap(f.svc.OpenAsk(ctx, owner, askRequest(d)))(t)
			}
		case 5:
			if a := d.BlockingAsk(domain.RunWorker, view.Asks); a != nil && a.State == domain.AskOpen {
				unwrap(f.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: a.ID, Option: a.Options[0]}))(t)
			}
		case 6:
			if (d.State == domain.DossierOpen || d.State == domain.DossierRunning) && d.BlockingAsk(domain.RunWorker, view.Asks) == nil {
				f.deliver(d)
			}
		case 7:
			if !domain.TerminalState(d.State) {
				f.steer(d, domain.SteerCancel, domain.SteerPayload{})
			}
		}
		for _, id := range ids {
			item := unwrap(f.svc.DossierView(ctx, id))(t)
			if domain.TerminalState(item.Dossier.State) || slices.ContainsFunc(item.Runs, func(run domain.Run) bool {
				return run.EndedAt == nil && run.IntentRev == item.Dossier.Intent.Rev && run.Kind == domain.KindItem
			}) {
				continue
			}
			wait := item.Wait
			if wait == nil || wait.WaitingOn == "" || wait.Detail == nil && wait.ParkReason == nil || wait.Since.IsZero() ||
				wait.Until == nil && wait.UntilUnavailable != "person_has_no_deadline" && wait.UntilUnavailable != "dependency_has_no_deadline" {
				t.Fatalf("step %d, item %s (%s) has no round or actionable wait: %+v", step, id, item.Dossier.State, wait)
			}
		}
	}
}

func TestQueuedWorkerGetsADeadline(t *testing.T) {
	f := newFleetFixture(t)
	ctx := t.Context()
	svc := f.svc.(*service)
	svc.cfg.Audit = audit.New(f.ids)
	d := f.create()
	check(t, svc.Sweep(ctx))
	view := unwrap(svc.DossierView(ctx, d.ID))(t)
	if len(view.Runs) != 1 || view.Runs[0].LeaseEpoch != 0 || view.Wait == nil || view.Wait.Until == nil {
		t.Fatalf("expected one queued run with a wait deadline, got runs %+v, wait %+v", view.Runs, view.Wait)
	}
	deadline := view.Runs[0].QueuedAt.Add(time.Hour)
	equal(t, "item wait deadline", view.Wait.Until.Equal(deadline), true)
	status := unwrap(svc.Now(ctx, owner.ID))(t).Status
	i := slices.IndexFunc(status, func(line domain.StatusLine) bool { return line.DossierID == d.ID })
	if i < 0 || status[i].Until == nil || !status[i].Until.Equal(deadline) {
		t.Fatalf("status does not show the queue deadline: %+v", status)
	}
	f.clock.at = deadline
	check(t, svc.Sweep(ctx))
	view = unwrap(svc.DossierView(ctx, d.ID))(t)
	if len(view.Asks) != 1 || !view.Asks[0].Is(domain.AboutEscalation) {
		t.Fatalf("waiting on a lease produced questions %+v", view.Asks)
	}
}

func TestItemsBehindOneQuotaGetOneQuestionAtReset(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	svc := f.svc.(*service)
	reset := f.clock.at.UTC().Truncate(time.Second).Add(90 * time.Minute)
	var items []domain.ID
	for range 3 {
		d := f.create()
		items = append(items, d.ID)
		check(t, svc.update(ctx, l0, func(c command) error {
			_, err := c.setWaiting(d, domain.WaitQuota, "waiting for quota of pool (fake) until "+reset.Format(time.RFC3339))
			return err
		}))
	}
	f.clock.at = reset.Add(-time.Second)
	check(t, svc.update(ctx, l0, func(c command) error { return c.sweepDetectors() }))
	for _, id := range items {
		view := unwrap(svc.DossierView(ctx, id))(t)
		if view.Wait == nil || view.Wait.Until == nil || !view.Wait.Until.Equal(reset) {
			t.Fatalf("item %s quota wait = %+v, want deadline %s", id, view.Wait, reset)
		}
		equal(t, "no question until quota reset", len(view.Asks), 0)
	}
	f.clock.at = reset
	for range 2 {
		check(t, svc.update(ctx, l0, func(c command) error { return c.sweepDetectors() }))
	}
	var question domain.ID
	check(t, f.backingStore().View(ctx, func(r store.Reader) error {
		asks := unwrap(r.Asks(ctx, nil))(t)
		equal(t, "one shared quota question", len(asks), 1)
		question = asks[0].ID
		equal(t, "quota root cause", asks[0].RootCauseKey, domain.AboutEscalation.Key("quota:pool"))
		alerts := unwrap(r.Alerts(ctx, new(domain.AlertOpen)))(t)
		equal(t, "no separate alerts", len(alerts), 0)
		return nil
	}))
	unwrap(svc.AnswerAsk(ctx, owner, AskAnswer{AskID: question, Option: "retry"}))(t)
	check(t, svc.update(ctx, l0, func(c command) error { return c.sweepDetectors() }))
	check(t, f.backingStore().View(ctx, func(r store.Reader) error {
		asks := unwrap(r.Asks(ctx, nil))(t)
		equal(t, "the same quota wait does not page another item after the answer", len(asks), 1)
		return nil
	}))
}

func TestPausedKeyResultGetsOneQuestionAtL3Limit(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	svc := f.svc.(*service)
	check(t, svc.update(ctx, l0, func(c command) error {
		kr := f.kr
		kr.Paused = true
		return c.tx.SetKeyResult(ctx, kr, c.event(domain.EventOKREdited, domain.EntityKeyResult, kr.ID, nil))
	}))
	d := f.create()
	f.create()
	f.clock.at = f.clock.at.Add(8*time.Hour - time.Second)
	check(t, svc.update(ctx, l0, func(c command) error { return c.sweepDetectors() }))
	equal(t, "no early question", len(unwrap(svc.DossierView(ctx, d.ID))(t).Asks), 0)
	f.clock.at = f.clock.at.Add(time.Second)
	check(t, svc.update(ctx, l0, func(c command) error { return c.sweepDetectors() }))
	check(t, f.backingStore().View(ctx, func(r store.Reader) error {
		asks := unwrap(r.Asks(ctx, nil))(t)
		equal(t, "one shared question", len(asks), 1)
		equal(t, "paused key result root cause", asks[0].RootCauseKey, domain.AboutEscalation.Key("key_result:"+string(f.kr.ID)))
		return nil
	}))
}
