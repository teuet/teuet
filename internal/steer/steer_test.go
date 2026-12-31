package steer

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

var owner = domain.Principal{ID: "owner", Kind: domain.PrincipalHuman}
var peer = domain.Principal{ID: "peer", Kind: domain.PrincipalHuman}
var session = domain.Principal{ID: "session", Kind: domain.PrincipalL3}

func mutation(scope domain.SteerScope, base domain.Revision, payload domain.SteerPayload) Request {
	return Request{DossierID: dossierID, Kind: domain.SteerStateMutating, Scope: scope, BaseRev: &base, Payload: payload}
}

func note(value string) Request {
	return Request{DossierID: dossierID, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo, Payload: domain.SteerPayload{Note: &value}}
}

func goal(base domain.Revision, value string) Request {
	return mutation(domain.SteerGoalAcceptance, base, domain.SteerPayload{Intent: &domain.IntentDraft{Goal: value}})
}

func approach(base domain.Revision, value string) Request {
	return mutation(domain.SteerApproach, base, domain.SteerPayload{Approach: &value})
}

func park(base domain.Revision) Request {
	return mutation(domain.SteerPark, base, domain.SteerPayload{Park: &domain.ParkReason{Text: "waiting on design"}})
}

func priority(base domain.Revision, value int) Request {
	return mutation(domain.SteerPriority, base, domain.SteerPayload{Priority: &value})
}

func submit(t *testing.T, f *fixture, actor domain.Principal, req Request, at time.Time, want Outcome) Result {
	t.Helper()
	result, err := f.apply(t.Context(), actor, req, at)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != want {
		t.Fatalf("outcome = %q, want %q", result.Outcome, want)
	}
	return result
}

func TestScopePayloadAndAuthority(t *testing.T) {
	tests := []struct {
		name  string
		actor domain.Principal
		edit  func(*Request)
	}{
		{"info marked mutating", owner, func(r *Request) { *r = note("context"); r.Kind = domain.SteerStateMutating }},
		{"park marked append-only", owner, func(r *Request) { r.Kind = domain.SteerAppendOnly }},
		{"cancel without base", owner, func(r *Request) { *r = mutation(domain.SteerCancel, 1, domain.SteerPayload{}); r.BaseRev = nil }},
		{"zero base", owner, func(r *Request) { r.BaseRev = ptr(domain.Revision(0)) }},
		{"unknown scope", owner, func(r *Request) { r.Scope = "unknown" }},
		{"missing dossier", owner, func(r *Request) { r.DossierID = "" }},
		{"missing park reason", owner, func(r *Request) { r.Payload.Park = nil }},
		{"empty park reason", owner, func(r *Request) { r.Payload.Park.Text = " " }},
		{"reserved park kind", owner, func(r *Request) { r.Payload.Park.Kind = domain.ParkInactivity }},
		{"mixed scopes", owner, func(r *Request) { r.Payload.Priority = ptr(1) }},
		{"negative priority", owner, func(r *Request) { *r = priority(1, -1) }},
		{"cancel with payload", owner, func(r *Request) { r.Scope = domain.SteerCancel }},
		{"reactivate with payload", owner, func(r *Request) { r.Scope = domain.SteerReactivate }},
		{"context cannot invalidate runs", owner, func(r *Request) { *r = note("context"); r.Payload.Invalidates = []domain.ID{"run"} }},
		{"park cannot invalidate runs", owner, func(r *Request) { r.Payload.Invalidates = []domain.ID{"run"} }},
		{"missing note", owner, func(r *Request) { *r = note("context"); r.Payload.Note = nil }},
		{"missing approach", owner, func(r *Request) { r.Scope = domain.SteerApproach; r.Payload = domain.SteerPayload{} }},
		{"missing goal", owner, func(r *Request) { *r = goal(1, " ") }},
		{"empty intent", owner, func(r *Request) { *r = goal(1, "") }},
		{"duplicate checks", owner, func(r *Request) {
			*r = goal(1, "new goal")
			check := domain.Check{ID: "check", Spec: "example", Kind: domain.CheckProbe}
			r.Payload.Intent.Acceptance = []domain.Check{check, check}
		}},
		{"repo targets outside goal_acceptance", owner, func(r *Request) {
			targets := []domain.RepoTarget{{RepoID: "repo-a"}}
			r.Payload.RepoTargets = &targets
		}},
		{"required capabilities outside goal_acceptance", owner, func(r *Request) {
			caps := []string{"bob-rt"}
			r.Payload.RequiredCapabilities = &caps
		}},
		{"empty required capability", owner, func(r *Request) {
			*r = goal(1, "new goal")
			caps := []string{"bob-rt", " "}
			r.Payload.RequiredCapabilities = &caps
		}},
		{"duplicate repo targets", owner, func(r *Request) {
			*r = goal(1, "new goal")
			targets := []domain.RepoTarget{{RepoID: "repo-a"}, {RepoID: "repo-a"}}
			r.Payload.RepoTargets = &targets
		}},
		{"empty repo target ID", owner, func(r *Request) {
			*r = goal(1, "new goal")
			targets := []domain.RepoTarget{{RepoID: " "}}
			r.Payload.RepoTargets = &targets
		}},
		{"empty actor", domain.Principal{Kind: domain.PrincipalHuman}, nil},
		{"run actor", domain.Principal{ID: "run", Kind: domain.PrincipalRun}, nil},
		{"node actor", domain.Principal{ID: "node", Kind: domain.PrincipalNode}, nil},
		{"internal actor", domain.Principal{ID: "l0", Kind: domain.PrincipalKernel}, nil},
		{"L3 relay", session, func(r *Request) { r.OnBehalfOf = &owner.ID }},
		{"unverified message", owner, func(r *Request) { r.SourceMsgID = "message" }},
	}
	f := newFixture(t, domain.DossierOpen)
	before := f.read(t)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := park(1)
			if tc.edit != nil {
				tc.edit(&req)
			}
			if _, err := f.apply(t.Context(), tc.actor, req, testEpoch.Add(time.Minute)); err == nil {
				t.Fatal("invalid steer succeeded")
			}
			if after := f.read(t); !reflect.DeepEqual(after, before) {
				t.Fatalf("rejected steer changed the ledger: %+v", after)
			}
		})
	}
}

func TestCancelRecordsReason(t *testing.T) {
	f := newFixture(t, domain.DossierOpen)
	const reason = "The project ended"
	req := mutation(domain.SteerCancel, 1, domain.SteerPayload{Note: ptr(reason)})
	result, err := f.apply(t.Context(), owner, req, testEpoch.Add(time.Minute))
	if err != nil || result.Outcome != Applied {
		t.Fatalf("cancel result=%+v err=%v", result, err)
	}
	after := f.read(t)
	if after.dossier.State != domain.DossierCancelled || len(after.steers) != 1 ||
		after.steers[0].Payload.Note == nil || *after.steers[0].Payload.Note != reason {
		t.Fatalf("state=%s steers=%+v", after.dossier.State, after.steers)
	}
}

func TestLifecycleScopeGuards(t *testing.T) {
	tests := []struct {
		state domain.DossierState
		req   Request
		want  domain.DossierState
	}{
		{domain.DossierOpen, park(1), domain.DossierParked},
		{domain.DossierRunning, park(1), domain.DossierParked},
		{domain.DossierDelivered, park(1), domain.DossierParked},
		{domain.DossierParked, park(1), ""},
		{domain.DossierParked, mutation(domain.SteerReactivate, 1, domain.SteerPayload{}), domain.DossierOpen},
		{domain.DossierOpen, mutation(domain.SteerReactivate, 1, domain.SteerPayload{}), ""},
		{domain.DossierConfirmed, goal(1, "new goal"), ""},
		{domain.DossierCancelled, approach(1, "new approach"), ""},
	}
	for _, state := range []domain.DossierState{domain.DossierOpen, domain.DossierRunning, domain.DossierDelivered, domain.DossierParked,
		domain.DossierConfirmed, domain.DossierCancelled} {
		want := domain.DossierCancelled
		if state == domain.DossierConfirmed || state == domain.DossierCancelled {
			want = ""
		}
		tests = append(tests, struct {
			state domain.DossierState
			req   Request
			want  domain.DossierState
		}{state, mutation(domain.SteerCancel, 1, domain.SteerPayload{}), want})
	}
	for _, tc := range tests {
		t.Run(string(tc.state)+"/"+string(tc.req.Scope), func(t *testing.T) {
			f := newFixture(t, tc.state)
			before := f.read(t)
			result, err := f.apply(t.Context(), owner, tc.req, testEpoch.Add(time.Minute))
			after := f.read(t)
			if tc.want == "" {
				if !errors.Is(err, store.ErrConflict) || !reflect.DeepEqual(before, after) {
					t.Fatalf("illegal transition result=%+v err=%v dossier=%+v", result, err, after.dossier)
				}
				return
			}
			if err != nil || result.Outcome != Applied || result.CurrentRev != 2 ||
				after.dossier.State != tc.want || after.dossier.Rev != 2 || after.dossier.PolicyPackVer != before.dossier.PolicyPackVer {
				t.Fatalf("transition result=%+v err=%v dossier=%+v", result, err, after.dossier)
			}
			if tc.want == domain.DossierParked {
				if got := after.dossier.ParkReason; got == nil || got.Kind != domain.ParkSteer || got.Text != "waiting on design" {
					t.Fatalf("stored park reason = %+v", got)
				}
			} else if after.dossier.ParkReason != nil {
				t.Fatalf("park reason carried forward: %+v", after.dossier.ParkReason)
			}
		})
	}
}

func TestAppendOnlySteer(t *testing.T) {
	for _, state := range []domain.DossierState{domain.DossierOpen, domain.DossierParked, domain.DossierConfirmed, domain.DossierCancelled} {
		t.Run(string(state), func(t *testing.T) {
			initial := state
			if state == domain.DossierParked {
				initial = domain.DossierOpen
			}
			f := newFixture(t, initial)
			wantRev := domain.Revision(1)
			if state == domain.DossierParked {
				submit(t, f, owner, park(1), testEpoch, Applied)
				wantRev = 2
			}
			at := testEpoch.Add(time.Minute + 200*time.Nanosecond).In(time.FixedZone("fixture", 3600))
			first := submit(t, f, owner, note("owner context"), at, Applied)
			secondReq := note("additional context")
			secondReq.BaseRev = ptr(domain.Revision(1))
			second := submit(t, f, peer, secondReq, at.Add(time.Microsecond), Applied)
			for _, result := range []Result{first, second} {
				if result.CurrentRev != wantRev || result.Steer.BaseRev != nil || result.Steer.AppliedRev != nil ||
					result.Steer.CreatedAt.Location() != time.UTC || result.Steer.CreatedAt.Nanosecond()%1000 != 0 {
					t.Fatalf("unexpected append result: %+v, steer=%+v", result, result.Steer)
				}
			}
			got := f.read(t)
			if got.dossier.State != state || got.dossier.Rev != wantRev || !got.dossier.LastEventAt.Equal(second.Steer.CreatedAt) ||
				len(got.events(domain.EventSteerRejectedStale)) != 0 {
				t.Fatalf("append changed business state or lost activity: %+v", got)
			}
			tail := got.steers[len(got.steers)-2:]
			if *tail[0].Payload.Note != "owner context" || *tail[1].Payload.Note != "additional context" {
				t.Fatalf("append payloads = %+v", tail)
			}
			applied := got.events(domain.EventSteerApplied)
			if len(applied) != int(wantRev)+1 {
				t.Fatalf("applied steer events = %+v", applied)
			}
			for i, result := range []Result{first, second} {
				event := applied[len(applied)-2+i]
				if event.EntityID != result.Steer.ID || !event.Detail.HumanIntervention || event.Detail.ActiveCorrection {
					t.Fatalf("info metrics = %+v", event)
				}
			}
		})
	}
}

func TestSameBaseRaceAndOrthogonalRetry(t *testing.T) {
	f := newFixture(t, domain.DossierOpen)
	reqs := []Request{approach(1, "design first"), priority(1, 3), note("race context")}
	actors := []domain.Principal{owner, session, peer}
	type response struct {
		index  int
		result Result
		err    error
	}
	start := make(chan struct{})
	responses := make(chan response, len(reqs))
	for i, req := range reqs {
		go func() {
			<-start
			res, err := f.apply(t.Context(), actors[i], req, testEpoch.Add(time.Minute))
			responses <- response{i, res, err}
		}()
	}
	close(start)

	var winner, loser *response
	for range reqs {
		res := <-responses
		if res.err != nil {
			t.Fatal(res.err)
		}
		if res.index == 2 {
			if res.result.Outcome != Applied || res.result.Steer.AppliedRev != nil {
				t.Fatalf("racing info steer: %+v", res.result)
			}
			continue
		}
		switch res.result.Outcome {
		case Applied:
			winner = &res
		case Stale:
			loser = &res
		}
	}
	if winner == nil || loser == nil {
		t.Fatalf("race winner=%+v loser=%+v", winner, loser)
	}
	delta := loser.result.Delta
	if loser.result.CurrentRev != 2 || len(delta) != 1 || delta[0].DossierRev == nil || *delta[0].DossierRev != 2 ||
		len(delta[0].Detail.Changes) != 1 {
		t.Fatalf("stale race delta = %+v", loser.result)
	}
	req := reqs[loser.index]
	req.BaseRev = &loser.result.CurrentRev
	submit(t, f, actors[loser.index], req, testEpoch.Add(2*time.Minute), Applied)
	after := f.read(t)
	if after.dossier.Rev != 3 || after.dossier.Approach != "design first" || after.dossier.Priority == nil ||
		*after.dossier.Priority != 3 || len(after.steers) != 3 {
		t.Fatalf("orthogonal retry state = %+v", after)
	}
	stale := submit(t, f, owner, goal(1, "stale"), testEpoch.Add(3*time.Minute), Stale)
	if len(stale.Delta) != 2 || *stale.Delta[0].DossierRev != 2 || *stale.Delta[1].DossierRev != 3 {
		t.Fatalf("range delta = %+v", stale.Delta)
	}
	future := submit(t, f, owner, goal(4, "future"), testEpoch.Add(4*time.Minute), Stale)
	if future.CurrentRev != 3 || future.Delta == nil || len(future.Delta) != 0 {
		t.Fatalf("future base response = %+v", future)
	}
	rejected := f.read(t)
	events := rejected.events(domain.EventSteerRejectedStale)
	if !reflect.DeepEqual(after.dossier, rejected.dossier) || len(events) != 3 || events[1].DossierRev != nil ||
		!reflect.DeepEqual(events[1].Detail.Changes, []domain.FieldChange{diff("rev", 1, 3)}) {
		t.Fatalf("stale rejection state or audit = %+v", rejected)
	}
}

func TestSameScopeChangeNotifiesPreviousAuthor(t *testing.T) {
	f := newFixture(t, domain.DossierOpen)
	first := submit(t, f, owner, goal(1, "first goal"), testEpoch, Applied)
	firstState := f.read(t).dossier
	if firstState.Intent.Rev != 2 || firstState.Intent.Goal != "first goal" || firstState.Intent.SHA256 == "" {
		t.Fatalf("first intent = %+v", firstState.Intent)
	}
	submit(t, f, session, priority(2, 4), testEpoch, Applied)
	stale := submit(t, f, session, goal(2, "supervisor goal"), testEpoch, Stale)
	if len(stale.Delta) != 1 || *stale.Delta[0].DossierRev != 3 {
		t.Fatalf("stale steer had wrong delta: %+v", stale)
	}
	second := submit(t, f, session, goal(3, "supervisor goal"), testEpoch, Applied)
	got := f.read(t)
	notifications := got.events(domain.EventSteerOverrideNotified)
	if got.dossier.Intent.Rev != 3 || got.dossier.Intent.Goal != "supervisor goal" || got.dossier.Intent.SHA256 == firstState.Intent.SHA256 ||
		got.dossier.Owner != owner.ID || len(notifications) != 1 || notifications[0].EntityID != second.Steer.ID ||
		!slices.Equal(notifications[0].Detail.RelatedIDs, []domain.ID{first.Steer.ID, owner.ID}) {
		t.Fatalf("override notification snapshot = %+v", got)
	}
}

func TestTitleReplacesNoPosition(t *testing.T) {
	f := newFixture(t, domain.DossierOpen)
	tier := func(base domain.Revision, tier domain.ModelTier) Request {
		return mutation(domain.SteerGoalAcceptance, base, domain.SteerPayload{MinModelTier: &tier})
	}
	routed := submit(t, f, session, tier(1, domain.TierHigh), testEpoch, Applied)
	title := mutation(domain.SteerGoalAcceptance, 2, domain.SteerPayload{Intent: &domain.IntentDraft{Title: "Annual"}})
	submit(t, f, owner, title, testEpoch, Applied)
	// Naming the routing the item already has does not change it.
	title.BaseRev, title.Payload.MinModelTier, title.Payload.RequiredCapabilities = ptr(domain.Revision(3)), ptr(domain.TierHigh), &[]string{}
	submit(t, f, owner, title, testEpoch, Applied)
	if got := f.read(t).events(domain.EventSteerOverrideNotified); len(got) != 0 {
		t.Fatalf("a title replaced the routing: %+v", got)
	}
	submit(t, f, owner, tier(4, domain.TierLow), testEpoch, Applied)
	if got := f.read(t).events(domain.EventSteerOverrideNotified); len(got) != 1 || got[0].Detail.RelatedIDs[0] != routed.Steer.ID {
		t.Fatalf("routing notices = %+v", got)
	}
}

func TestLateOutboxFailureRollsBackSteerAndDossier(t *testing.T) {
	f := newFixture(t, domain.DossierOpen)
	ctx := t.Context()
	sqlDB := openFixtureDB(t, f.path)
	execTest(t, sqlDB, `CREATE TRIGGER fail_steer_outbox BEFORE INSERT ON outbox
		WHEN (SELECT kind FROM audit_events WHERE event_id=NEW.event_id)='steer.applied'
		BEGIN SELECT RAISE(ABORT, 'injected outbox failure'); END`)
	before := f.read(t)
	_, err := f.apply(ctx, owner, park(1), testEpoch.Add(time.Minute))
	if err == nil || !strings.Contains(err.Error(), "injected outbox failure") {
		t.Fatalf("apply error = %v", err)
	}
	if after := f.read(t); !reflect.DeepEqual(before, after) {
		t.Fatalf("rollback left durable changes: %+v", after)
	}
	execTest(t, sqlDB, "DROP TRIGGER fail_steer_outbox")
	submit(t, f, owner, park(1), testEpoch.Add(time.Minute), Applied)
	reopened := openFixtureDB(t, f.path)
	var audits, outbox, pairs, revisionRows int
	err = reopened.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM audit_events), (SELECT count(*) FROM outbox),
		(SELECT count(*) FROM audit_events JOIN outbox USING (event_id)),
		(SELECT count(*) FROM audit_events JOIN dossiers ON dossier_id=dossiers.id WHERE dossier_rev=dossiers.rev)`).Scan(
		&audits, &outbox, &pairs, &revisionRows)
	if err != nil || audits != 4+2 || outbox != audits || pairs != audits || revisionRows != 1 {
		t.Fatalf("reopened ledger has %d audit, %d outbox, %d pairs and %d current revision rows, err=%v", audits, outbox, pairs, revisionRows, err)
	}
}

func TestDeliveredIntentSteerUsesFinalLifecycleRevision(t *testing.T) {
	f := newFixture(t, domain.DossierDelivered)
	baseLifecycle := f.lifecycle
	req := goal(1, "revised goal")
	req.Payload.Intent.Acceptance = []domain.Check{{ID: "probe", Kind: domain.CheckProbe, Spec: "new probe", Required: true}}
	f.lifecycle = testLifecycleHook{apply: func(ctx context.Context, tx store.Tx, d domain.Dossier, s domain.Steer) (domain.Dossier, error) {
		if d.State != domain.DossierDelivered || d.Intent.Rev != 1 || !reflect.DeepEqual(s.Payload.Intent, req.Payload.Intent) {
			t.Fatalf("lifecycle callback received dossier=%+v steer=%+v", d, s)
		}
		edited, err := baseLifecycle.ApplySteerEffect(ctx, tx, d, s)
		if err != nil {
			return domain.Dossier{}, err
		}
		reworked := edited
		reworked.State = domain.DossierRunning
		reworked.Rev++
		event := domain.AuditRow{
			EventID: "lifecycle-rework", Kind: domain.EventDossierStateChanged, EntityKind: domain.EntityDossier,
			EntityID: d.ID, DossierID: &d.ID, DossierRev: &reworked.Rev, Actor: s.Author, At: s.CreatedAt,
			Detail: domain.EventDetail{Changes: []domain.FieldChange{diff("state", edited.State, reworked.State)}},
		}
		return reworked, tx.UpdateDossier(ctx, edited.Rev, reworked, event)
	}}
	applied := submit(t, f, owner, req, testEpoch.Add(time.Minute), Applied)
	dossier := f.read(t).dossier
	if applied.CurrentRev != 3 || *applied.Steer.AppliedRev != 3 || dossier.Intent.Rev != 2 ||
		dossier.State != domain.DossierRunning || dossier.PolicyPackVer != fixturePolicy {
		t.Fatalf("intent steer result = %+v, dossier = %+v", applied, dossier)
	}
	stale := submit(t, f, owner, goal(1, "stale"), testEpoch.Add(time.Minute), Stale)
	if len(stale.Delta) != 2 || *stale.Delta[0].DossierRev != 2 || *stale.Delta[1].DossierRev != 3 {
		t.Fatalf("intent and rework revisions missing from delta: %+v", stale.Delta)
	}
}

func TestVerifiedRelayedSteer(t *testing.T) {
	f := newFixture(t, domain.DossierRunning)
	f.processor = NewWithVerifier(&testIDs{}, func(_ context.Context, onBehalfOf domain.ID, msgID string, _ time.Time) (bool, error) {
		return onBehalfOf == owner.ID && msgID == "im-msg-42", nil
	})
	behalf := owner.ID
	req := approach(1, "use verified relay")
	req.OnBehalfOf = &behalf
	req.SourceMsgID = "im-msg-bad"
	if _, err := f.apply(t.Context(), session, req, testEpoch.Add(time.Minute)); err == nil {
		t.Fatal("unverified relayed steer was accepted")
	}

	req.SourceMsgID = "im-msg-42"
	res := submit(t, f, session, req, testEpoch.Add(time.Minute), Applied)
	if res.Steer == nil || res.Steer.OnBehalfOf == nil || *res.Steer.OnBehalfOf != owner.ID || res.Steer.SourceMsgID != "im-msg-42" {
		t.Fatalf("relayed steer missing provenance: %+v", res.Steer)
	}
	audit := f.read(t).audit
	foundCorrection := false
	for _, ev := range audit {
		if ev.Kind == domain.EventSteerApplied && ev.EntityID == res.Steer.ID {
			if !ev.Detail.HumanIntervention || !ev.Detail.ActiveCorrection {
				t.Fatalf("relayed steer audit did not mark active correction: %+v", ev.Detail)
			}
			foundCorrection = true
		}
	}
	if !foundCorrection {
		t.Fatalf("missing steer.applied audit row for %s", res.Steer.ID)
	}
}
