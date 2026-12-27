package kernel

import (
	"slices"
	"strings"
	"testing"
	"time"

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

	t.Run("unstarted dependent wakes on goal, date, hold, and cancel; decision does not widen main", func(t *testing.T) {
		f := newL2Fixture(t)
		dep := unwrap(f.svc.CreateDossier(f.ctx, owner, domain.DossierDraft{
			KRID: f.d.KRID, Owner: owner.ID, DependsOn: []domain.ID{f.d.ID},
			Intent: domain.IntentDraft{Title: "Unstarted Dep", Goal: "Wait for upstream"},
		}))(t)

		dec := "Use v2 wire format"
		unwrap(f.svc.ApplySteer(f.ctx, owner, steer.Request{
			DossierID: f.d.ID, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo,
			Payload: domain.SteerPayload{Note: &dec, Decision: true},
		}))(t)
		equal(t, "decision does not queue trigger", len(pendingTriggers(t, f, dep.ID)), 0)

		rev := f.item().Rev
		unwrap(f.svc.ApplySteer(f.ctx, owner, steer.Request{
			DossierID: f.d.ID, BaseRev: &rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
			Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Title: "Up", Goal: "Changed goal"}},
		}))(t)
		unwrap(f.svc.RetitleDossier(f.ctx, owner, f.d.ID, "", domain.GoalFields{DueOn: ptr("2030-05-01"), Reason: "date"}))(t)
		f.write(t, func(c command) error {
			cur, err := c.tx.Dossier(c.ctx, f.d.ID)
			if err != nil {
				return err
			}
			_, err = c.setWaiting(cur, domain.WaitL3, "asked_l3")
			return err
		})
		f.steer(owner, domain.SteerPark, domain.SteerPayload{Park: &domain.ParkReason{Text: "held"}})
		f.steer(owner, domain.SteerCancel, domain.SteerPayload{})

		trigs := pendingTriggers(t, f, dep.ID)
		equal(t, "coalesced into one wake trigger", len(trigs), 1)
		for _, want := range []string{"new_goal", "new_date", "held", "cancelled"} {
			if !strings.Contains(trigs[0].Detail, want) {
				t.Fatalf("trigger detail = %q, want %q", trigs[0].Detail, want)
			}
		}
	})

	t.Run("unlanded rework, delivery replacement, and post_merge_failure stay in activity only", func(t *testing.T) {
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
		startedDep := unwrap(f.svc.CreateDossier(f.ctx, owner, domain.DossierDraft{
			KRID: f.d.KRID, Owner: owner.ID, RepoTargets: []domain.RepoTarget{{RepoID: repoID}},
			DependsOn: []domain.ID{f.d.ID},
			Intent:    domain.IntentDraft{Title: "Parallel Dep", Goal: "Run in parallel"},
		}))(t)
		unwrap(f.svc.SetDependencies(f.ctx, owner, startedDep.ID, startedDep.Rev, domain.Order{After: []domain.ID{f.d.ID}, AtMerge: true}))(t)
		unstartedDep := unwrap(f.svc.CreateDossier(f.ctx, owner, domain.DossierDraft{
			KRID: f.d.KRID, Owner: owner.ID, DependsOn: []domain.ID{f.d.ID},
			Intent: domain.IntentDraft{Title: "Unstarted Dep", Goal: "Wait for upstream"},
		}))(t)
		// Also test with L2 off on unstartedDep so any alert would be raised immediately.
		check(t, f.svc.SwitchL2(f.ctx, owner, unstartedDep.ID, false, domain.Setting{Reason: "off"}))

		_ = f.lease() // upstream worker
		depWorker := f.lease()
		equal(t, "dep worker leased", *depWorker.DossierID, startedDep.ID)

		// Advance clock so upstream delivers after startedDep received its brief.
		clock := f.svc.(*service).clock.(*manualClock)
		clock.at = clock.at.Add(coord.CoalesceWindow)

		// Unlanded delivery, replacement, rework, and post_merge_failure: nothing landed in dep's base
		// and dep was briefed before that delivery.
		f.write(t, func(c command) error {
			cur, err := c.tx.Dossier(c.ctx, f.d.ID)
			if err != nil {
				return err
			}
			sha1 := domain.Hash(strings.Repeat("b", 64))
			sha2 := domain.Hash(strings.Repeat("c", 64))
			for _, sha := range []domain.Hash{sha1, sha2} {
				art := domain.Artifact{SHA256: sha, Type: domain.ArtifactCommit, SchemaVer: 1, CASRef: "k-" + string(sha[:4]), Size: 1, RetentionClass: "evidence", SecretScan: "clean"}
				if err := c.tx.InsertArtifact(c.ctx, art, c.event(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(sha), nil)); err != nil {
					return err
				}
			}
			delivered := cur
			delivered.State = domain.DossierDelivered
			delivered.Delivery = &domain.Delivery{IntentRev: cur.Intent.Rev, ArtifactSHA256: sha1, DeliveredAt: c.at}
			if _, err := c.save(cur, delivered, domain.EventDossierStateChanged, domain.EventDetail{ReasonCode: "delivered"}); err != nil {
				return err
			}
			cur, _ = c.tx.Dossier(c.ctx, f.d.ID)
			replaced := cur
			replaced.Delivery = &domain.Delivery{IntentRev: cur.Intent.Rev, ArtifactSHA256: sha2, DeliveredAt: c.at}
			if _, err := c.save(cur, replaced, domain.EventDossierStateChanged, domain.EventDetail{ReasonCode: "delivered"}); err != nil {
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

		equal(t, "no wake triggers on started dep", len(pendingTriggers(t, f, startedDep.ID)), 0)
		equal(t, "no wake triggers on unstarted dep", len(pendingTriggers(t, f, unstartedDep.ID)), 0)
		equal(t, "no alerts", len(openUpstreamAlerts(t, f)), 0)
		for _, id := range []domain.ID{startedDep.ID, unstartedDep.ID} {
			reasons := activityReasons(t, f, id)
			for _, want := range []string{"upstream_changed:delivery_replaced", "upstream_changed:rework", "upstream_changed:" + string(domain.WakePostMergeFailure)} {
				if !slices.Contains(reasons, want) {
					t.Fatalf("dep %s activity reasons = %v, want %q", id, reasons, want)
				}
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
		unwrap(f.svc.RetitleDossier(f.ctx, owner, f.d.ID, "", domain.GoalFields{DueOn: ptr("2030-05-01"), Reason: "date"}))(t)
		f.steer(owner, domain.SteerCancel, domain.SteerPayload{})

		trigs := pendingTriggers(t, f, dep.ID)
		equal(t, "coalesced into one trigger", len(trigs), 1)
		for _, want := range []string{"new_goal", "new_date", "cancelled"} {
			if !strings.Contains(trigs[0].Detail, want) {
				t.Fatalf("trigger detail %q missing %q", trigs[0].Detail, want)
			}
		}
	})

	t.Run("dependent briefed after unmerged repo delivery wakes on rework", func(t *testing.T) {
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
		_ = f.lease() // upstream worker

		// Upstream delivers code for review (unmerged).
		sha := domain.Hash(strings.Repeat("d", 64))
		f.write(t, func(c command) error {
			art := domain.Artifact{SHA256: sha, Type: domain.ArtifactCommit, SchemaVer: 1, CASRef: "k-dddd", Size: 1, RetentionClass: "evidence", SecretScan: "clean"}
			if err := c.tx.InsertArtifact(c.ctx, art, c.event(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(sha), nil)); err != nil {
				return err
			}
			cur, _ := c.tx.Dossier(c.ctx, f.d.ID)
			delivered := cur
			delivered.State = domain.DossierDelivered
			delivered.Delivery = &domain.Delivery{IntentRev: cur.Intent.Rev, ArtifactSHA256: sha, DeliveredAt: c.at}
			_, err := c.save(cur, delivered, domain.EventDossierStateChanged, domain.EventDetail{ReasonCode: "delivered"})
			return err
		})

		// Advance clock and lease a merge-only dependent after the upstream delivery while review is pending.
		clock := f.svc.(*service).clock.(*manualClock)
		clock.at = clock.at.Add(coord.CoalesceWindow)
		dep := unwrap(f.svc.CreateDossier(f.ctx, owner, domain.DossierDraft{
			KRID: f.d.KRID, Owner: owner.ID, RepoTargets: []domain.RepoTarget{{RepoID: repoID}},
			DependsOn: []domain.ID{f.d.ID},
			Intent:    domain.IntentDraft{Title: "Merge-Only Dep", Goal: "Briefed after unmerged delivery"},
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
		equal(t, "dep worker leased after upstream delivery", depLeased, true)

		// Owner rejects upstream delivery; applyAcceptance saves rework.
		f.write(t, func(c command) error {
			cur, _ := c.tx.Dossier(c.ctx, f.d.ID)
			rej := domain.Verdict{Provenance: domain.VerdictHuman, Reason: "needs changes"}
			_, err := c.applyAcceptance(cur, acceptanceDecision{failed: true, rejection: &rej})
			return err
		})

		trigs := pendingTriggers(t, f, dep.ID)
		equal(t, "woke coordinator on rework", len(trigs), 1)
		if !strings.Contains(trigs[0].Detail, "rework") {
			t.Fatalf("trigger detail = %q, want rework", trigs[0].Detail)
		}
	})

	t.Run("dependent delivery does not advance its brief time", func(t *testing.T) {
		f := newL2Fixture(t)
		repoID := f.addRepo()
		draft := domain.DossierDraft{
			KRID: f.d.KRID, Owner: owner.ID, RepoTargets: []domain.RepoTarget{{RepoID: repoID}},
			Intent: domain.IntentDraft{Goal: "Upstream change"},
		}
		up := unwrap(f.svc.CreateDossier(f.ctx, owner, draft))(t)
		draft.Intent.Goal = "Prepare independently"
		dep := unwrap(f.svc.CreateDossier(f.ctx, owner, draft))(t)
		unwrap(f.svc.SetDependencies(f.ctx, owner, dep.ID, dep.Rev, domain.Order{
			After: []domain.ID{up.ID}, AtMerge: true,
		}))(t)

		workers := make(map[domain.ID]domain.Run)
		for range 3 {
			run := f.lease()
			equal(t, "worker role", run.Role, domain.RunWorker)
			workers[*run.DossierID] = run
		}
		equal(t, "upstream worker leased", workers[up.ID].ID != "", true)
		equal(t, "dependent worker leased", workers[dep.ID].ID != "", true)

		clock := f.svc.(*service).clock.(*manualClock)
		clock.at = clock.at.Add(time.Second)
		upCommit := artifact(domain.ArtifactCommit, "upstream commit")
		unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, receipt(workers[up.ID], upCommit)))(t)
		clock.at = clock.at.Add(time.Second)
		depCommit := artifact(domain.ArtifactCommit, "independent commit")
		unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, receipt(workers[dep.ID], depCommit)))(t)
		up = unwrap(f.svc.Dossier(f.ctx, up.ID))(t)
		dep = unwrap(f.svc.Dossier(f.ctx, dep.ID))(t)
		equal(t, "upstream awaiting review", up.State, domain.DossierDelivered)
		equal(t, "dependent awaiting review", dep.State, domain.DossierDelivered)

		unwrap(f.svc.RecordVerdict(f.ctx, owner, VerdictRequest{
			DossierID: up.ID, IntentRev: up.Intent.Rev, ArtifactSHA256: upCommit.SHA256,
			Decision: domain.DecisionReject, Provenance: domain.VerdictHuman,
			IdempotencyKey: "reject-upstream", Reason: "Revision needed",
		}))(t)
		equal(t, "upstream in rework", unwrap(f.svc.Dossier(f.ctx, up.ID))(t).State, domain.DossierRunning)
		equal(t, "rework recorded in activity", slices.Contains(activityReasons(t, f, dep.ID), "upstream_changed:rework"), true)
		equal(t, "no coordinator trigger", len(pendingTriggers(t, f, dep.ID)), 0)
		equal(t, "no upstream alert", len(openUpstreamAlerts(t, f)), 0)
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
