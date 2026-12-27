package kernel

import (
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

func TestUpstreamWakeOnlyWhenChangeCanMatter(t *testing.T) {
	pendingTriggers := func(t *testing.T, f *l2Fixture, dossierID domain.ID) []domain.WakeTrigger {
		t.Helper()
		var out []domain.WakeTrigger
		f.write(t, func(c command) error {
			rows, err := c.tx.WakeTriggers(c.ctx, "", true)
			if err != nil {
				return err
			}
			for _, tr := range rows {
				if tr.DossierID == dossierID && tr.Cause == domain.WakeUpstreamChanged {
					out = append(out, tr)
				}
			}
			return nil
		})
		return out
	}

	activityReasons := func(t *testing.T, f *l2Fixture, dossierID domain.ID) []string {
		t.Helper()
		rows := unwrap(f.svc.Audit(f.ctx, store.AuditFilter{
			DossierID: &dossierID, Kinds: []domain.EventKind{domain.EventRuleApplied},
		}))(t)
		var out []string
		for _, row := range rows {
			out = append(out, row.Detail.ReasonCode)
		}
		return out
	}

	openUpstreamAlerts := func(t *testing.T, f *l2Fixture) []domain.Alert {
		t.Helper()
		var out []domain.Alert
		f.write(t, func(c command) error {
			open := domain.AlertOpen
			rows, err := c.tx.Alerts(c.ctx, &open)
			if err != nil {
				return err
			}
			for _, a := range rows {
				if a.Kind == domain.AlertUpstreamChanged {
					out = append(out, a)
				}
			}
			return nil
		})
		return out
	}

	t.Run("unstarted dependent gets activity only, no wake and no alert", func(t *testing.T) {
		f := newL2Fixture(t)
		dep := unwrap(f.svc.CreateDossier(f.ctx, owner, domain.DossierDraft{
			KRID: f.d.KRID, Owner: owner.ID, DependsOn: []domain.ID{f.d.ID},
			Intent: domain.IntentDraft{Title: "Unstarted Dep", Goal: "Wait for upstream"},
		}))(t)
		// Also test with L2 off so any alert would be raised immediately.
		check(t, f.svc.SwitchL2(f.ctx, owner, dep.ID, false, domain.Setting{Reason: "off"}))

		rev := f.item().Rev
		unwrap(f.svc.ApplySteer(f.ctx, owner, steer.Request{
			DossierID: f.d.ID, BaseRev: &rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
			Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Title: "Up", Goal: "Changed goal"}},
		}))(t)
		dec := "Use v2 wire format"
		unwrap(f.svc.ApplySteer(f.ctx, owner, steer.Request{
			DossierID: f.d.ID, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo,
			Payload: domain.SteerPayload{Note: &dec, Decision: true},
		}))(t)
		unwrap(f.svc.RetitleDossier(f.ctx, owner, f.d.ID, "", domain.GoalFields{DueOn: ptr("2030-05-01"), Reason: "date"}))(t)
		f.steer(owner, domain.SteerPark, domain.SteerPayload{Park: &domain.ParkReason{Text: "held"}})
		f.steer(owner, domain.SteerCancel, domain.SteerPayload{})

		equal(t, "no wake triggers", len(pendingTriggers(t, f, dep.ID)), 0)
		equal(t, "no owner alerts", len(openUpstreamAlerts(t, f)), 0)

		reasons := activityReasons(t, f, dep.ID)
		for _, want := range []string{
			"upstream_changed:new_goal",
			"upstream_changed:new_decision",
			"upstream_changed:new_date",
			"upstream_changed:held",
			"upstream_changed:cancelled",
		} {
			if !slices.Contains(reasons, want) {
				t.Fatalf("activity reasons = %v, want %q", reasons, want)
			}
		}
	})

	t.Run("started dependent ignores WaitL3 hold, new_date, and unlanded rework", func(t *testing.T) {
		f := newL2Fixture(t)
		repoID := f.addRepo()
		// Make upstream a repo item so unlanded rework has no commit in dep's base.
		f.write(t, func(c command) error {
			cur, err := c.tx.Dossier(c.ctx, f.d.ID)
			if err != nil {
				return err
			}
			next := cur
			next.RepoTargets = []domain.RepoTarget{{RepoID: repoID}}
			_, err = c.save(cur, next, domain.EventDossierStateChanged, domain.EventDetail{ReasonCode: "repo_target"})
			return err
		})
		dep := unwrap(f.svc.CreateDossier(f.ctx, owner, domain.DossierDraft{
			KRID: f.d.KRID, Owner: owner.ID, RepoTargets: []domain.RepoTarget{{RepoID: repoID}},
			DependsOn: []domain.ID{f.d.ID},
			Intent:    domain.IntentDraft{Title: "Parallel Dep", Goal: "Run in parallel"},
		}))(t)
		unwrap(f.svc.SetDependencies(f.ctx, owner, dep.ID, dep.Rev, domain.Order{After: []domain.ID{f.d.ID}, AtMerge: true}))(t)
		_ = f.lease() // upstream worker
		depWorker := f.lease()
		equal(t, "dep worker leased", *depWorker.DossierID, dep.ID)

		// Unlanded delivery + rework on upstream: nothing landed in dep's base.
		f.write(t, func(c command) error {
			cur, err := c.tx.Dossier(c.ctx, f.d.ID)
			if err != nil {
				return err
			}
			sha := domain.Hash(strings.Repeat("b", 64))
			art := domain.Artifact{SHA256: sha, Type: domain.ArtifactCommit, SchemaVer: 1, CASRef: "k", Size: 1, RetentionClass: "evidence", SecretScan: "clean"}
			if err := c.tx.InsertArtifact(c.ctx, art, c.event(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(sha), nil)); err != nil {
				return err
			}
			delivered := cur
			delivered.State = domain.DossierDelivered
			delivered.Delivery = &domain.Delivery{IntentRev: cur.Intent.Rev, ArtifactSHA256: sha, DeliveredAt: c.at}
			if _, err := c.save(cur, delivered, domain.EventDossierStateChanged, domain.EventDetail{ReasonCode: "delivered"}); err != nil {
				return err
			}
			cur, _ = c.tx.Dossier(c.ctx, f.d.ID)
			rework := cur
			rework.State = domain.DossierRunning
			if _, err := c.save(cur, rework, domain.EventDossierStateChanged, domain.EventDetail{ReasonCode: "rework"}); err != nil {
				return err
			}
			// Waiting on L3 (not parked) records held in activity without waking L2.
			cur, _ = c.tx.Dossier(c.ctx, f.d.ID)
			_, err = c.setWaiting(cur, domain.WaitL3, "asked_l3")
			return err
		})
		unwrap(f.svc.RetitleDossier(f.ctx, owner, f.d.ID, "", domain.GoalFields{DueOn: ptr("2030-06-01"), Reason: "date"}))(t)

		equal(t, "no wake triggers for WaitL3/new_date/unlanded rework", len(pendingTriggers(t, f, dep.ID)), 0)
		equal(t, "no alerts", len(openUpstreamAlerts(t, f)), 0)
		reasons := activityReasons(t, f, dep.ID)
		for _, want := range []string{"upstream_changed:rework", "upstream_changed:new_date", "upstream_changed:held"} {
			if !slices.Contains(reasons, want) {
				t.Fatalf("activity reasons = %v, want %q", reasons, want)
			}
		}
	})

	t.Run("parked upstream wakes started active dependent, not parked or unstarted ones", func(t *testing.T) {
		f := newL2Fixture(t)
		repoID := f.addRepo()
		activeDep := unwrap(f.svc.CreateDossier(f.ctx, owner, domain.DossierDraft{
			KRID: f.d.KRID, Owner: owner.ID, RepoTargets: []domain.RepoTarget{{RepoID: repoID}},
			DependsOn: []domain.ID{f.d.ID},
			Intent:    domain.IntentDraft{Title: "Active Dep", Goal: "Running dependent"},
		}))(t)
		unwrap(f.svc.SetDependencies(f.ctx, owner, activeDep.ID, activeDep.Rev, domain.Order{After: []domain.ID{f.d.ID}, AtMerge: true}))(t)
		parkedDep := unwrap(f.svc.CreateDossier(f.ctx, owner, domain.DossierDraft{
			KRID: f.d.KRID, Owner: owner.ID, RepoTargets: []domain.RepoTarget{{RepoID: repoID}},
			DependsOn: []domain.ID{f.d.ID},
			Intent:    domain.IntentDraft{Title: "Parked Dep", Goal: "Already parked dependent"},
		}))(t)
		unwrap(f.svc.SetDependencies(f.ctx, owner, parkedDep.ID, parkedDep.Rev, domain.Order{After: []domain.ID{f.d.ID}, AtMerge: true}))(t)
		unstartedDep := unwrap(f.svc.CreateDossier(f.ctx, owner, domain.DossierDraft{
			KRID: f.d.KRID, Owner: owner.ID, DependsOn: []domain.ID{f.d.ID},
			Intent: domain.IntentDraft{Title: "Unstarted Dep", Goal: "Not started yet"},
		}))(t)

		_ = f.lease() // upstream worker
		_ = f.lease() // activeDep worker
		_ = f.lease() // parkedDep worker
		parkedRev := unwrap(f.svc.Dossier(f.ctx, parkedDep.ID))(t).Rev
		unwrap(f.svc.ApplySteer(f.ctx, owner, steer.Request{
			DossierID: parkedDep.ID, BaseRev: &parkedRev, Kind: domain.SteerStateMutating, Scope: domain.SteerPark,
			Payload: domain.SteerPayload{Park: &domain.ParkReason{Text: "already paused"}},
		}))(t)

		// Parking upstream must wake the started active dependent, but not the parked or unstarted ones.
		f.steer(owner, domain.SteerPark, domain.SteerPayload{Park: &domain.ParkReason{Text: "paused upstream"}})

		trigs := pendingTriggers(t, f, activeDep.ID)
		equal(t, "active started dependent woken on upstream park", len(trigs), 1)
		if !strings.Contains(trigs[0].Detail, "held") {
			t.Fatalf("trigger detail = %q, want held", trigs[0].Detail)
		}
		equal(t, "parked dependent not woken", len(pendingTriggers(t, f, parkedDep.ID)), 0)
		equal(t, "unstarted dependent not woken", len(pendingTriggers(t, f, unstartedDep.ID)), 0)
		for _, id := range []domain.ID{parkedDep.ID, unstartedDep.ID} {
			if !slices.Contains(activityReasons(t, f, id), "upstream_changed:held") {
				t.Fatalf("dependent %s missing upstream_changed:held activity", id)
			}
		}
	})

	t.Run("started dependent wakes once for multiple qualifying changes of one upstream", func(t *testing.T) {
		f := newL2Fixture(t)
		repoID := f.addRepo()
		dep := unwrap(f.svc.CreateDossier(f.ctx, owner, domain.DossierDraft{
			KRID: f.d.KRID, Owner: owner.ID, RepoTargets: []domain.RepoTarget{{RepoID: repoID}},
			DependsOn: []domain.ID{f.d.ID},
			Intent:    domain.IntentDraft{Title: "Started Dep", Goal: "Build on upstream"},
		}))(t)
		unwrap(f.svc.SetDependencies(f.ctx, owner, dep.ID, dep.Rev, domain.Order{After: []domain.ID{f.d.ID}, AtMerge: true}))(t)
		_ = f.lease() // upstream worker
		depWorker := f.lease()
		equal(t, "dep worker leased", *depWorker.DossierID, dep.ID)

		rev := f.item().Rev
		unwrap(f.svc.ApplySteer(f.ctx, owner, steer.Request{
			DossierID: f.d.ID, BaseRev: &rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
			Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Title: "Up", Goal: "Revised goal"}},
		}))(t)
		dec := "Return 409 on conflict"
		unwrap(f.svc.ApplySteer(f.ctx, owner, steer.Request{
			DossierID: f.d.ID, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo,
			Payload: domain.SteerPayload{Note: &dec, Decision: true},
		}))(t)
		f.steer(owner, domain.SteerCancel, domain.SteerPayload{})

		trigs := pendingTriggers(t, f, dep.ID)
		equal(t, "coalesced into one trigger", len(trigs), 1)
		for _, want := range []string{"new_goal", "new_decision", "cancelled"} {
			if !strings.Contains(trigs[0].Detail, want) {
				t.Fatalf("trigger detail %q missing %q", trigs[0].Detail, want)
			}
		}
	})

	t.Run("dependent built on landed upstream commit wakes on post_merge_failure and delivery replacement", func(t *testing.T) {
		f := newL2Fixture(t)
		repoID := f.addRepo()
		f.write(t, func(c command) error {
			cur, err := c.tx.Dossier(c.ctx, f.d.ID)
			if err != nil {
				return err
			}
			next := cur
			next.RepoTargets = []domain.RepoTarget{{RepoID: repoID}}
			_, err = c.save(cur, next, domain.EventDossierStateChanged, domain.EventDetail{ReasonCode: "repo_target"})
			return err
		})
		uWorker := f.lease()
		sha1 := domain.Hash(strings.Repeat("1", 64))
		sha2 := domain.Hash(strings.Repeat("2", 64))
		f.write(t, func(c command) error {
			for _, sha := range []domain.Hash{sha1, sha2} {
				art := domain.Artifact{SHA256: sha, Type: domain.ArtifactCommit, SchemaVer: 1, CASRef: "k-" + string(sha[:4]), Size: 1, RetentionClass: "evidence", SecretScan: "clean"}
				if err := c.tx.InsertArtifact(c.ctx, art, c.event(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(sha), nil)); err != nil {
					return err
				}
			}
			cur, _ := c.tx.Dossier(c.ctx, f.d.ID)
			delivered := cur
			delivered.State = domain.DossierDelivered
			delivered.Delivery = &domain.Delivery{IntentRev: cur.Intent.Rev, ArtifactSHA256: sha1, DeliveredAt: c.at}
			if _, err := c.save(cur, delivered, domain.EventDossierStateChanged, domain.EventDetail{ReasonCode: "delivered"}); err != nil {
				return err
			}
			// Record a committed merge side effect so upstream's commit is on main.
			opID := domain.SideEffectOpID(cur.ID, cur.Intent.Rev, domain.ActionMerge, "refs/heads/main")
			se := domain.SideEffect{
				OpID: opID, DossierID: cur.ID, RunID: uWorker.ID, LeaseEpoch: 1, IntentRev: cur.Intent.Rev,
				Action: domain.ActionMerge, Target: "refs/heads/main", State: domain.SideEffectCommitted,
				ResultRef: strings.Repeat("a", 40), RequestedAt: c.at, UpdatedAt: c.at, NodeID: f.node.ID,
			}
			return c.tx.InsertSideEffect(c.ctx, se, c.event(domain.EventSideEffectCommitted, domain.EntitySideEffect, domain.ID(opID), &cur.ID))
		})

		// Advance clock and start dependent after upstream's merge landed.
		clock := f.svc.(*service).clock.(*manualClock)
		clock.at = clock.at.Add(coord.CoalesceWindow)
		dep := unwrap(f.svc.CreateDossier(f.ctx, owner, domain.DossierDraft{
			KRID: f.d.KRID, Owner: owner.ID, RepoTargets: []domain.RepoTarget{{RepoID: repoID}},
			DependsOn: []domain.ID{f.d.ID},
			Intent:    domain.IntentDraft{Title: "Built-On Dep", Goal: "Uses landed commit"},
		}))(t)
		unwrap(f.svc.SetDependencies(f.ctx, owner, dep.ID, dep.Rev, domain.Order{After: []domain.ID{f.d.ID}, AtMerge: true}))(t)
		unwrap(f.svc.Heartbeat(f.ctx, f.nodeActor, HeartbeatRequest{NodeID: f.node.ID}))(t)
		check(t, f.svc.Sweep(f.ctx))
		var depLeased bool
		for range 5 {
			pull := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, PullLeaseRequest{NodeID: f.node.ID}))(t)
			if !pull.Leased {
				break
			}
			if pull.Run.DossierID != nil && *pull.Run.DossierID == dep.ID && pull.Run.Role == domain.RunWorker {
				depLeased = true
				break
			}
		}
		equal(t, "dep worker leased after upstream merge", depLeased, true)

		// Replace upstream delivery and send back for rework: dep built on sha1, so both qualify
		// and coalesce into one pending trigger.
		f.write(t, func(c command) error {
			cur, _ := c.tx.Dossier(c.ctx, f.d.ID)
			next := cur
			next.Delivery = &domain.Delivery{IntentRev: cur.Intent.Rev, ArtifactSHA256: sha2, DeliveredAt: c.at}
			if _, err := c.save(cur, next, domain.EventDossierStateChanged, domain.EventDetail{ReasonCode: "delivered"}); err != nil {
				return err
			}
			cur, _ = c.tx.Dossier(c.ctx, f.d.ID)
			rework := cur
			rework.State = domain.DossierRunning
			if _, err := c.save(cur, rework, domain.EventDossierStateChanged, domain.EventDetail{ReasonCode: "rework"}); err != nil {
				return err
			}
			return c.noteUpstream(rework, rework.Delivery, string(domain.WakePostMergeFailure))
		})
		trigs := pendingTriggers(t, f, dep.ID)
		equal(t, "woke once with coalesced delivery changes", len(trigs), 1)
		for _, want := range []string{"delivery_replaced", "rework", string(domain.WakePostMergeFailure)} {
			if !strings.Contains(trigs[0].Detail, want) {
				t.Fatalf("trigger detail = %q, want %q", trigs[0].Detail, want)
			}
		}
	})
}
