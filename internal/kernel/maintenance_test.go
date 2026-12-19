package kernel

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/work"
)

func askRequest(d domain.Dossier) AskRequest {
	return AskRequest{
		Kind: domain.AskFieldAcceptance, Addressee: owner.ID, DossierIDs: []domain.ID{d.ID},
		Question: "Does the fixture meet the criteria?", Options: []string{"yes", "no"},
	}
}

func TestAskDeadlinesAndTimeoutBehavior(t *testing.T) {
	for _, tc := range []struct {
		kind      domain.AskKind
		duration  time.Duration
		timeout   domain.AskTimeout
		wantState domain.DossierState
		wantWait  domain.WaitingOn
	}{
		{domain.AskAuthorization, 24 * time.Hour, domain.TimeoutPark, domain.DossierParked, domain.WaitNone},
		{domain.AskIrreversibleRisk, 24 * time.Hour, domain.TimeoutKeepWaiting, domain.DossierRunning, domain.WaitHuman},
		{domain.AskProductTradeoff, 48 * time.Hour, domain.TimeoutKeepWaiting, domain.DossierRunning, domain.WaitHuman},
		{domain.AskFieldAcceptance, 72 * time.Hour, domain.TimeoutPark, domain.DossierParked, domain.WaitNone},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			f := newFixture(t)
			ctx := t.Context()
			d := f.create()
			run := f.start(d, domain.RunWorker)
			d = f.dossier(d.ID)
			req := askRequest(d)
			req.Kind, req.TimeoutDefault = tc.kind, tc.timeout
			ask := unwrap(f.svc.OpenAsk(ctx, owner, req))(t)
			equal(t, "default deadline", ask.Deadline.Sub(ask.OpenedAt), tc.duration)
			equal(t, "opening Ask leaves state", f.dossier(d.ID).State, domain.DossierRunning)
			equal(t, "waiting for addressee", f.dossier(d.ID).WaitingOn, domain.WaitHuman)
			f.clock.at = ask.Deadline.Add(-time.Microsecond)
			check(t, f.svc.Sweep(ctx))
			equal(t, "not yet timed out", unwrap(f.svc.Ask(ctx, ask.ID))(t).State, domain.AskOpen)
			f.clock.at = ask.Deadline
			_, err := f.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: ask.ID, Option: "yes"})
			equal(t, "deadline closes eligibility for answers", errors.Is(err, store.ErrConflict), true)
			check(t, f.svc.Sweep(ctx))
			closed := unwrap(f.svc.Ask(ctx, ask.ID))(t)
			equal(t, "Ask timed out", closed.State, domain.AskTimedOut)
			equal(t, "timeout never selects a verdict", closed.AnswerVerdict == nil, true)
			equal(t, "timeout never selects an option", closed.AnswerOption == nil, true)
			got := f.dossier(d.ID)
			equal(t, "timeout state", got.State, tc.wantState)
			equal(t, "timeout wait", got.WaitingOn, tc.wantWait)
			if tc.timeout == domain.TimeoutPark {
				equal(t, "park reason", got.ParkReason.Kind, domain.ParkAskTimeout)
				equal(t, "run fenced", f.db.tx.runs[run.ID].LeaseEpoch, run.LeaseEpoch+1)
			}
			before := len(f.db.tx.events)
			check(t, f.svc.Sweep(ctx))
			equal(t, "timeout sweep is repeatable", len(f.db.tx.events), before)
		})
	}
}

func TestAskRootCauseGroupingAuthorityAndWithdrawal(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	a, b := f.create(), f.create()
	first := askRequest(a)
	first.RootCauseKey = "deployment-check"
	open := unwrap(f.svc.OpenAsk(ctx, owner, first))(t)
	earlier := open.Deadline.Add(-time.Hour)
	second := first
	second.DossierIDs, second.Tier, second.Deadline = []domain.ID{b.ID, b.ID}, domain.InboxP0, &earlier
	joined := unwrap(f.svc.OpenAsk(ctx, owner, second))(t)
	equal(t, "same root merges matching question", joined.ID, open.ID)
	equal(t, "earliest deadline", joined.Deadline, earlier)
	equal(t, "highest urgency", joined.Tier, domain.InboxP0)
	if !slices.Equal(joined.DossierIDs, []domain.ID{a.ID, b.ID}) {
		t.Fatalf("group membership = %v", joined.DossierIDs)
	}
	equal(t, "new member waits", f.dossier(b.ID).WaitingOn, domain.WaitHuman)
	third := first
	third.Addressee = "other-owner"
	other := unwrap(f.svc.OpenAsk(ctx, owner, third))(t)
	if other.ID == open.ID {
		t.Fatal("different addressees merged")
	}
	otherHuman := domain.Principal{ID: third.Addressee, Kind: domain.PrincipalHuman}
	_, err := f.svc.AnswerAsk(ctx, otherHuman, AskAnswer{AskID: open.ID, Option: "yes"})
	equal(t, "only the addressee answers", errors.Is(err, ErrForbidden), true)
	_, err = f.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: open.ID, Option: "unexpected"})
	equal(t, "answers use listed options", errors.Is(err, ErrInvalid), true)
	arg := AskAnswer{AskID: open.ID, Option: "yes"}
	answer := unwrap(f.svc.AnswerAsk(ctx, owner, arg))(t)
	equal(t, "answered state", answer.State, domain.AskAnswered)
	equal(t, "selected answer", *answer.AnswerOption, "yes")
	before := len(f.db.tx.events)
	unwrap(f.svc.AnswerAsk(ctx, owner, arg))(t)
	equal(t, "identical answer replay", len(f.db.tx.events), before)
	equal(t, "remaining open Ask retains wait", f.dossier(a.ID).WaitingOn, domain.WaitHuman)
	equal(t, "other member wait cleared", f.dossier(b.ID).WaitingOn, domain.WaitNone)
	closed := unwrap(f.svc.WithdrawAsk(ctx, owner, other.ID))(t)
	equal(t, "opener can withdraw", closed.State, domain.AskWithdrawn)
	equal(t, "withdrawal clears wait", f.dossier(a.ID).WaitingOn, domain.WaitNone)
	first.TimeoutDefault = domain.TimeoutTakeFallback
	_, err = f.svc.OpenAsk(ctx, owner, first)
	equal(t, "unsupported timeout rejected", errors.Is(err, ErrInvalid), true)
}

// TestCancelWithdrawsAskOutlivedByItsDossiers covers G4: a cancel steer withdraws
// any open or timed-out Ask whose dossiers are now all terminal, so an Ask such as
// the "L2 unavailable … Retry the dossier?" escalation does not linger forever in
// the inbox for a dossier nobody is retrying anymore. An Ask spanning several
// dossiers (merged by root cause) stays open until every one of them is terminal.
func TestCancelWithdrawsAskOutlivedByItsDossiers(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	t.Run("single dossier", func(t *testing.T) {
		d := f.create()
		req := askRequest(d)
		req.RootCauseKey = "l2_unavailable:" + string(d.ID)
		ask := unwrap(f.svc.OpenAsk(ctx, owner, req))(t)
		equal(t, "ask opens", ask.State, domain.AskOpen)
		d = f.dossier(d.ID)

		f.steer(d, domain.SteerCancel, domain.SteerPayload{})

		equal(t, "dossier cancelled", f.dossier(d.ID).State, domain.DossierCancelled)
		closed := unwrap(f.svc.Ask(ctx, ask.ID))(t)
		equal(t, "ask withdrawn once its only dossier is cancelled", closed.State, domain.AskWithdrawn)
	})

	t.Run("multi-dossier ask waits for every member", func(t *testing.T) {
		a, b := f.create(), f.create()
		first := askRequest(a)
		first.RootCauseKey = "l2_unavailable:shared"
		open := unwrap(f.svc.OpenAsk(ctx, owner, first))(t)
		second := first
		second.DossierIDs = []domain.ID{b.ID}
		joined := unwrap(f.svc.OpenAsk(ctx, owner, second))(t)
		equal(t, "merged into one ask", joined.ID, open.ID)
		a, b = f.dossier(a.ID), f.dossier(b.ID)

		f.steer(a, domain.SteerCancel, domain.SteerPayload{})
		equal(t, "still open: b is not terminal yet", unwrap(f.svc.Ask(ctx, open.ID))(t).State, domain.AskOpen)

		b = f.dossier(b.ID)
		f.steer(b, domain.SteerCancel, domain.SteerPayload{})
		equal(t, "withdrawn once every dossier is terminal", unwrap(f.svc.Ask(ctx, open.ID))(t).State, domain.AskWithdrawn)
	})
}

func TestVerdictAnswersAskAtomicallyAndCountsOneHumanAction(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	d := f.deliver(f.create())
	ask := unwrap(f.svc.OpenAsk(ctx, owner, askRequest(d)))(t)
	v := verdict(d, "ask-verdict", domain.DecisionReject)
	v.AskID = &ask.ID
	f.db.failOn = domain.EventAskAnswered
	_, err := f.svc.RecordVerdict(ctx, owner, v)
	if err == nil {
		t.Fatal("compound verdict did not propagate Ask write failure")
	}
	equal(t, "no verdict after rollback", len(f.db.tx.verdicts), 0)
	equal(t, "Ask remains open", unwrap(f.svc.Ask(ctx, ask.ID))(t).State, domain.AskOpen)
	equal(t, "no T5 after rollback", f.dossier(d.ID).State, domain.DossierDelivered)
	f.db.failOn = ""
	vote := unwrap(f.svc.RecordVerdict(ctx, owner, v))(t)
	equal(t, "verified solicitation", vote.Unsolicited, false)
	equal(t, "answered through verdict", *unwrap(f.svc.Ask(ctx, ask.ID))(t).AnswerVerdict, vote.ID)
	var interventions int
	for _, ev := range f.db.tx.events {
		if ev.Kind == domain.EventAskAnswered || ev.Kind == domain.EventVerdictRecorded {
			equal(t, "solicited action is not a correction", ev.Detail.ActiveCorrection, false)
			if ev.Detail.HumanIntervention {
				interventions++
			}
		}
	}
	equal(t, "compound action counted once", interventions, 1)
	equal(t, "human rejection triggers T5", f.dossier(d.ID).State, domain.DossierRunning)
	v.AskID = nil
	_, err = f.svc.RecordVerdict(ctx, owner, v)
	equal(t, "retry cannot change solicitation", errors.Is(err, store.ErrConflict), true)
}

func TestSweepExemptionsAutomaticReactivationAndNow(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	d := f.create()
	run := f.start(d, domain.RunWorker)
	activeUpstream := f.create()
	parked := f.create()
	reactivate := utc(f.clock.at).Add(9 * 24 * time.Hour)
	f.steer(parked, domain.SteerPark, domain.SteerPayload{Park: &domain.ParkReason{Text: "Revisit later", ReactivateWhen: &reactivate}})
	parked = f.dossier(parked.ID)
	waiting := f.create(activeUpstream.ID, parked.ID)
	noActive := f.create(parked.ID, "missing")
	asked := f.create()
	req := askRequest(asked)
	req.Deadline = ptr(utc(f.clock.at).Add(10 * 24 * time.Hour))
	ask := unwrap(f.svc.OpenAsk(ctx, owner, req))(t)

	start := utc(f.clock.at)
	oid := "abcdef1234567890abcdef1234567890abcdef12"
	hash := domain.Hash("1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef")
	suspendedAt := start.Add(-time.Minute)
	f.db.tx.repositories = []domain.Repository{
		{ID: "registered"},
		{
			ID:         "scanned",
			LastScanAt: &start,
			Bindings: []domain.RefBinding{
				{Ref: "refs/heads/active", DossierID: d.ID, IntentRev: 1, BoundAt: start},
				{Ref: "refs/heads/broken", BaseOID: oid, DossierID: d.ID, IntentRev: 1, BoundAt: start, SuspendedAt: &suspendedAt, SuspendReason: "binding_anchor_unreachable"},
			},
		},
	}
	f.db.tx.observations = []domain.Observation{
		{ID: "obs-claimable", RepoID: "scanned", Ref: "refs/heads/feature", GitOID: oid, ArtifactSHA256: hash, ObservedAt: start},
	}
	f.db.tx.unclaimed = []domain.UnclaimedWork{
		{ID: "claimable", ObservationID: "obs-claimable", State: domain.UnclaimedOpen, ExpiresAt: start.Add(time.Hour)},
		{ID: "due", ObservationID: "obs-due", State: domain.UnclaimedOpen, ExpiresAt: start},
	}
	f.db.tx.events = append(f.db.tx.events,
		domain.AuditRow{EventID: "ev-obs", Kind: domain.EventObservationRecorded, EntityKind: domain.EntityObservation, EntityID: "obs-claimable", At: start},
		domain.AuditRow{EventID: "ev-unclaimed", Kind: domain.EventUnclaimedDetected, EntityKind: domain.EntityUnclaimed, EntityID: "claimable", At: start},
	)
	f.db.tx.conflicts = []domain.SteerConflict{{ID: "conflict", DossierID: waiting.ID, Owner: owner.ID, OpenedAt: start}}
	view := unwrap(f.svc.Now(ctx))(t)
	equal(t, "contract", view.ContractVersion, domain.ReadContractVersion)
	equal(t, "snapshot time", view.AsOf, start)
	equal(t, "active run", (*view.ActiveRuns.Value)[0].ID, run.ID)
	equal(t, "claimable item only", len(*view.Unclaimed.Value), 1)
	claimable := (*view.Unclaimed.Value)[0]
	equal(t, "claimable repo", claimable.RepoID, domain.ID("scanned"))
	equal(t, "claimable ref", claimable.Ref, "refs/heads/feature")
	equal(t, "claimable git oid", claimable.GitOID, oid)
	equal(t, "claimable short oid", claimable.ShortOID, domain.ShortGitOID(oid))
	equal(t, "claimable artifact hash", claimable.ArtifactSHA256, hash)
	equal(t, "claimable observed at", claimable.ObservedAt, start)
	if !slices.Equal(claimable.Evidence.EventIDs, []domain.ID{"ev-obs", "ev-unclaimed"}) ||
		!slices.Equal(claimable.Evidence.ArtifactHashes, []domain.Hash{hash}) {
		t.Fatalf("claimable evidence = %+v", claimable.Evidence)
	}
	equal(t, "one Ask and one contest group", len(*view.Inbox.Value), 2)
	waitIndex := slices.IndexFunc(*view.Waiting.Value, func(item domain.DossierWait) bool { return item.DossierID == waiting.ID })
	if waitIndex < 0 || len((*view.Waiting.Value)[waitIndex].Evidence.EventIDs) == 0 {
		t.Fatal("dependency wait or evidence absent from Now")
	}
	equal(t, "dependency wait", (*view.Waiting.Value)[waitIndex].WaitingOn, domain.WaitDeps)
	equal(t, "non-parked wait has no park reason", (*view.Waiting.Value)[waitIndex].ParkReason == nil, true)
	parkIndex := slices.IndexFunc(*view.Waiting.Value, func(item domain.DossierWait) bool { return item.DossierID == parked.ID })
	if parkIndex < 0 || (*view.Waiting.Value)[parkIndex].ParkReason == nil {
		t.Fatalf("parked wait row missing park reason: %+v", *view.Waiting.Value)
	}
	parkRow := (*view.Waiting.Value)[parkIndex]
	equal(t, "park reason kind", parkRow.ParkReason.Kind, domain.ParkSteer)
	equal(t, "park reason text", parkRow.ParkReason.Text, "Revisit later")
	if parkRow.ParkReason.ReactivateWhen == nil || !parkRow.ParkReason.ReactivateWhen.Equal(reactivate) {
		t.Fatalf("park reactivation = %v, want %v", parkRow.ParkReason.ReactivateWhen, reactivate)
	}
	equal(t, "unscanned repo", (*view.Repositories.Value)[0].LastSuccess.Unavailable != "", true)
	equal(t, "unscanned repo has no suspended bindings", len((*view.Repositories.Value)[0].SuspendedBindings), 0)
	equal(t, "scan freshness", *(*view.Repositories.Value)[1].LastSuccess.Freshness, start)
	suspended := (*view.Repositories.Value)[1].SuspendedBindings
	if len(suspended) != 1 || suspended[0].Ref != "refs/heads/broken" ||
		suspended[0].SuspendReason != "binding_anchor_unreachable" ||
		suspended[0].SuspendedAt == nil || !suspended[0].SuspendedAt.Equal(suspendedAt) {
		t.Fatalf("Now repository suspended bindings = %+v", suspended)
	}
	equal(t, "budget accounts for active reservation", *view.Budget.Value, 19)
	equal(t, "budget labels reservation estimated", *view.Budget.Basis, domain.BasisEstimated)
	if view.Quota.Value != nil || view.Quota.Unavailable == "" || view.NodeHealth.Unavailable == "" || view.DetectorAlerts.Unavailable == "" {
		t.Fatal("missing feed was represented as a measurement")
	}

	f.clock.at = start.Add(7 * 24 * time.Hour)
	f.steer(activeUpstream, domain.SteerPriority, domain.SteerPayload{Priority: ptr(1)})
	check(t, f.svc.Sweep(ctx))
	for _, tc := range []struct {
		id    domain.ID
		state domain.DossierState
	}{{d.ID, domain.DossierParked}, {waiting.ID, domain.DossierOpen}, {noActive.ID, domain.DossierParked}, {asked.ID, domain.DossierOpen}} {
		got := f.dossier(tc.id)
		equal(t, "state for "+string(tc.id), got.State, tc.state)
		if tc.state == domain.DossierParked {
			equal(t, "inactivity reason", got.ParkReason.Kind, domain.ParkInactivity)
		}
	}
	equal(t, "active lease revoked", f.db.tx.runs[run.ID].LeaseEpoch, run.LeaseEpoch+1)
	equal(t, "pending Ask remains open", unwrap(f.svc.Ask(ctx, ask.ID))(t).State, domain.AskOpen)
	f.steer(f.dossier(activeUpstream.ID), domain.SteerCancel, domain.SteerPayload{})
	check(t, f.svc.Sweep(ctx))
	equal(t, "dependent loses exemption", f.dossier(waiting.ID).State, domain.DossierParked)
	f.clock.at = reactivate
	check(t, f.svc.Sweep(ctx))
	equal(t, "scheduled reactivation", f.dossier(parked.ID).State, domain.DossierOpen)
}

func TestNowReturnsMeasuredEmptyAndUnavailableBudget(t *testing.T) {
	ctx := t.Context()
	clock := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	svc := New(&testStore{}, clock, &sequentialIDs{}, Config{}, nil, nil)
	v := unwrap(svc.Now(ctx))(t)
	if v.Inbox.Value == nil || *v.Inbox.Value == nil || *v.Inbox.Basis != domain.BasisMeasured ||
		v.ActiveRuns.Value == nil || *v.ActiveRuns.Value == nil || *v.ActiveRuns.Basis != domain.BasisMeasured {
		t.Fatal("empty collections should be measured empty lists")
	}
	equal(t, "no configured budget", v.Budget.Value == nil && v.Budget.Unavailable != "", true)
}

func TestObservedClaimReconcilesAfterDependencyConfirmation(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	dep := f.create()
	svc := f.svc.(*service)
	commit := artifact(domain.ArtifactCommit, "commit envelope")
	svc.intake = testIntake{claim: func(ctx context.Context, tx store.Tx, lifecycle work.Lifecycle, actor domain.Principal, req work.ClaimRequest, at time.Time) (work.ClaimResult, error) {
		d, err := lifecycle.CreateObservedDossier(ctx, tx, actor, *req.NewDossier, at)
		if err != nil {
			return work.ClaimResult{}, err
		}
		c := command{s: svc, ctx: ctx, tx: tx, actor: actor, at: at}
		if err := tx.InsertArtifact(ctx, commit, c.event(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(commit.SHA256), nil)); err != nil {
			return work.ClaimResult{}, err
		}
		link := domain.ArtifactLink{ID: svc.ids.NewID(), DossierID: d.ID, ArtifactSHA256: commit.SHA256,
			IntentRev: d.Intent.Rev, ObservationID: ptr(domain.ID("observation")), LinkedAt: at}
		if err := tx.InsertArtifactLink(ctx, link, c.event(domain.EventArtifactLinked, domain.EntityLink, link.ID, &d.ID)); err != nil {
			return work.ClaimResult{}, err
		}
		return work.ClaimResult{Dossier: d}, lifecycle.TryDeliverObserved(ctx, tx, actor, link, at)
	}}
	draft := f.draft(dep.ID)
	got := unwrap(f.svc.Claim(ctx, owner, work.ClaimRequest{ItemID: "work", NewDossier: &draft}))(t).Dossier
	equal(t, "claim creates light work", got.Weight, domain.WeightLight)
	equal(t, "blocked claim remains open", got.State, domain.DossierOpen)
	equal(t, "blocked claim wait", got.WaitingOn, domain.WaitDeps)
	dep = f.deliver(dep)
	unwrap(f.svc.RecordVerdict(ctx, owner, verdict(dep, "approve-dependency", domain.DecisionApprove)))(t)
	d := f.dossier(got.ID)
	equal(t, "linked observation takes T3", d.State, domain.DossierDelivered)
	equal(t, "observed delivery hash", d.Delivery.ArtifactSHA256, commit.SHA256)
	equal(t, "observed delivery did not create a run", len(f.db.tx.runs), 1)
	rows := unwrap(f.svc.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDossierStateChanged}}))(t)
	if len(rows) != 2 || string(rows[0].Detail.Changes[0].After) != `"running"` {
		t.Fatalf("observed path did not record T2 and T3: %+v", rows)
	}
}

func TestNowActiveRunsExcludeNeverLeased(t *testing.T) {
	f := newFixture(t)
	leased := f.start(f.create(), domain.RunWorker)
	queued := domain.Run{ID: "queued-coordinator", Role: domain.RunCoordinator, StartedAt: utc(f.clock.at)}
	f.db.tx.runs[queued.ID] = queued
	view := unwrap(f.svc.Now(t.Context()))(t)
	runs := *view.ActiveRuns.Value
	equal(t, "only leased run is active", len(runs), 1)
	equal(t, "leased run shown", runs[0].ID, leased.ID)
}

// newRoutingFixture is a fleet fixture on the real scheduler whose node-1 reports pool-a with
// the given model capabilities.
func newRoutingFixture(t *testing.T, caps ...domain.ModelCapability) *fleetFixture {
	ff := newFleetFixture(t)
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
	unwrap(ff.svc.SetRollingCap(t.Context(), owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: 100}))(t)
	ff.probeModels(caps...)
	return ff
}

func (ff *fleetFixture) probeModels(caps ...domain.ModelCapability) {
	ff.t.Helper()
	var names []string
	for _, c := range caps {
		names = append(names, c.Name)
	}
	unwrap(ff.svc.ReportProbe(ff.t.Context(), ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", Models: names, ModelCapabilities: caps, OK: true,
	}))(ff.t)
}

// queueRun inserts a queued run pinned to pool-a's model, as a pre-fix enqueue could leave it.
func (ff *fleetFixture) queueRun(d domain.Dossier, role domain.RunRole, model string) domain.Run {
	ff.t.Helper()
	run := domain.Run{
		ID: ff.ids.NewID(), DossierID: &d.ID, Role: role, Runtime: "fake", Model: &model, PoolID: "pool-a",
		RouterStateVer: dispatch.RouterStateVer, PolicyPackVer: d.PolicyPackVer, IntentRev: d.Intent.Rev, StartedAt: ff.clock.at,
	}
	check(ff.t, ff.db.Update(ff.t.Context(), func(tx store.Tx) error {
		return tx.InsertRun(ff.t.Context(), run,
			processorEvent(ff.ids, domain.EventRunQueued, domain.EntityRun, run.ID, run.DossierID, run.StartedAt))
	}))
	return run
}

func (ff *fleetFixture) setState(d domain.Dossier, state domain.DossierState) {
	row := ff.db.tx.dossiers[d.ID]
	row.State = state
	ff.db.tx.dossiers[d.ID] = row
}

// runReason returns the run's current row and the reason code of its latest event of kind.
func (ff *fleetFixture) runReason(id domain.ID, kind domain.EventKind) (domain.Run, string) {
	ff.t.Helper()
	ctx := ff.t.Context()
	reason := ""
	for _, ev := range unwrap(ff.db.tx.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{kind}}))(ff.t) {
		if ev.EntityID == id {
			reason = ev.Detail.ReasonCode
		}
	}
	return unwrap(ff.db.tx.Run(ctx, id))(ff.t), reason
}

func assertCancelled(t *testing.T, ff *fleetFixture, id domain.ID, want string) {
	t.Helper()
	run, reason := ff.runReason(id, domain.EventRunRevoked)
	if run.EndedAt == nil || run.Outcome == nil || *run.Outcome != domain.RunCancelled || reason != want {
		t.Fatalf("run %s: outcome=%v reason=%q, want cancelled with %q", id, run.Outcome, reason, want)
	}
}

// TestUnleasableQueuedRunReroutesOrCancels: a queued run whose pinned model stops suiting the
// work is re-routed in place to the next eligible model; once no arm in the fleet suits it,
// it is cancelled with no_eligible_pool instead of staying queued behind a dispatch_stall.
func TestUnleasableQueuedRunReroutesOrCancels(t *testing.T) {
	mid := domain.TierMid
	ff := newRoutingFixture(t, domain.ModelCapability{Name: "fake-model", Tier: mid})
	ctx := t.Context()
	draft := ff.draft()
	draft.Tags = []string{"code"}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	check(t, ff.svc.Sweep(ctx))
	runs := unwrap(ff.db.tx.Runs(ctx, &d.ID))(t)
	if len(runs) != 1 || modelNameOf(runs[0].Model) != "fake-model" {
		t.Fatalf("want one worker queued on fake-model, got %+v", runs)
	}
	queued := runs[0]

	rebase := domain.ModelCapability{Name: "fake-model", Tier: mid, Tags: []string{"rebase"}}
	ff.probeModels(rebase, domain.ModelCapability{Name: "fake-alt", Tier: mid})
	check(t, ff.svc.Sweep(ctx))
	run, reason := ff.runReason(queued.ID, domain.EventRunFailover)
	if run.EndedAt != nil || run.LeaseEpoch != 0 || modelNameOf(run.Model) != "fake-alt" || reason != "no_eligible_pool" {
		t.Fatalf("want the queued run re-routed to fake-alt, got model=%q ended=%v reason=%q", modelNameOf(run.Model), run.EndedAt, reason)
	}

	ff.probeModels(rebase)
	check(t, ff.svc.Sweep(ctx))
	assertCancelled(t, ff, queued.ID, "no_eligible_pool")
	for _, r := range unwrap(ff.db.tx.Runs(ctx, &d.ID))(t) {
		if r.EndedAt == nil {
			t.Fatalf("an unleasable run was queued again: %+v", r)
		}
	}
}

// TestMetaRunOnTerminalDossierCancelled: Pull never leases a run whose dossier is confirmed or
// cancelled, so a queued auditor or reviewer left on one is cancelled with dossier_terminal.
func TestMetaRunOnTerminalDossierCancelled(t *testing.T) {
	ff := newRoutingFixture(t, domain.ModelCapability{Name: "fake-model", Tier: domain.TierMid})
	for _, tc := range []struct {
		role  domain.RunRole
		state domain.DossierState
	}{{domain.RunAuditor, domain.DossierConfirmed}, {domain.RunReviewer, domain.DossierCancelled}} {
		d := ff.create()
		run := ff.queueRun(d, tc.role, "fake-model")
		ff.setState(d, tc.state)
		check(t, ff.svc.Sweep(t.Context()))
		assertCancelled(t, ff, run.ID, "dossier_terminal")
	}
}

// TestStartupRepairClearsStuckRuns: runs left stuck before the fix shipped are repaired by the
// first sweep a freshly started kernel runs as leader.
func TestStartupRepairClearsStuckRuns(t *testing.T) {
	ff := newFleetFixture(t) // the pre-fix scheduler never repairs anything
	ff.probeModels(domain.ModelCapability{Name: "fake-model", Tier: domain.TierMid, Tags: []string{"rebase"}})
	draft := ff.draft()
	draft.Tags = []string{"code"}
	open := unwrap(ff.svc.CreateDossier(t.Context(), owner, draft))(t)
	pinned := ff.queueRun(open, domain.RunWorker, "fake-model")
	done := ff.create()
	audit := ff.queueRun(done, domain.RunAuditor, "fake-model")
	ff.setState(done, domain.DossierConfirmed)
	check(t, ff.svc.Sweep(t.Context()))
	if run, _ := ff.runReason(pinned.ID, domain.EventRunRevoked); run.EndedAt != nil {
		t.Fatal("precondition: the stuck run must survive a sweep without the repair")
	}

	cfg := ff.svc.(*service).cfg
	cfg.Dispatch = dispatch.New(ff.ids)
	restarted := New(ff.db, ff.clock, ff.ids, cfg, testSteer{ids: ff.ids}, nil)
	check(t, restarted.Sweep(t.Context()))
	assertCancelled(t, ff, pinned.ID, "no_eligible_pool")
	assertCancelled(t, ff, audit.ID, "dossier_terminal")
}
