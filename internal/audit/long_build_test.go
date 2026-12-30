package audit_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func TestLongBuildProgressNoSilentAlert(t *testing.T) {
	now := baseTime.Add(time.Hour)
	for _, tc := range []struct {
		name        string
		event       *time.Time
		stale       bool
		expired     bool
		otherIntent bool
		grantOnly   bool
		silent      bool
		loop        bool
	}{
		{name: "recent output", event: ptr(now.Add(-time.Minute))},
		{name: "delayed grant without output", event: ptr(now.Add(-time.Minute)), grantOnly: true, loop: true},
		{name: "current instant", event: &now},
		{name: "silence threshold", event: ptr(now.Add(-audit.RunSilentAfter)), silent: true, loop: true},
		{name: "future timestamp", event: ptr(now.Add(time.Minute)), silent: true, loop: true},
		{name: "prior event", event: ptr(baseTime.Add(-time.Minute)), silent: true, loop: true},
		{name: "no event", silent: true, loop: true},
		{name: "stale heartbeat epoch", event: &now, stale: true, silent: true, loop: true},
		{name: "expired lease", event: &now, expired: true, loop: true},
		{name: "different intent", event: &now, otherIntent: true, loop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAuditFixture(t)
			run := silentRun(now)
			run.QueuedAt, run.LastEventAt = baseTime, nil
			run.LeaseEpoch = 2
			if tc.expired {
				run.LeaseExpiresAt = &now
			}
			failure := domain.FailureVerificationDefect
			if tc.otherIntent {
				run.IntentRev++
			}
			f.insertDossier(domain.Dossier{
				ID: *run.DossierID, State: domain.DossierRunning,
				Attempts: []domain.Attempt{
					{AttemptNo: 1, IntentRev: 1, FailureClass: &failure},
					{AttemptNo: 2, IntentRev: 1, FailureClass: &failure},
				},
			})

			f.insertRun(run)
			f.update(func(tx store.Tx) error {
				node := domain.Node{
					ID: run.NodeID, Rev: 1, Owner: human.ID, TokenHash: domain.Hash(strings.Repeat("c", 64)),
					Runtimes: []string{run.Runtime}, QuotaSharing: domain.QuotaTeamPool, RegisteredAt: baseTime,
				}
				return tx.InsertNode(t.Context(), node, f.ev(domain.EventNodeRegistered, domain.EntityNode, node.ID, nil, baseTime))
			})
			if tc.event != nil {
				epoch := run.LeaseEpoch
				if tc.stale {
					epoch--
				}
				if err := f.db.Update(t.Context(), func(tx store.Tx) error {
					return tx.RecordNodeHeartbeat(t.Context(), domain.NodeHeartbeat{NodeID: run.NodeID, LastSeenAt: now}, now.Add(time.Minute),
						[]domain.LeaseHeartbeat{{RunID: run.ID, LeaseEpoch: epoch, LastEventAt: *tc.event}}, false)
				}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.event != nil && !tc.stale {
				grantAt := now.Add(-30 * time.Minute)
				if tc.grantOnly {
					grantAt = *tc.event
				}
				f.update(func(tx store.Tx) error {
					return tx.AppendEvent(t.Context(), f.ev(domain.EventRunLeased, domain.EntityRun, run.ID, run.DossierID, grantAt))
				})
			}
			alerts := longBuildAlerts(f, nil, now)
			checkBuildAlert(t, alerts, domain.AlertRunSilent, tc.silent)
			checkBuildAlert(t, alerts, domain.AlertLoop, tc.loop)
		})
	}
}

func TestProviderDelayNoIdleAlert(t *testing.T) {
	now := baseTime.Add(3 * time.Hour)
	for _, tc := range []struct {
		name    string
		pool    domain.ID
		retry   time.Time
		wakeRev domain.Revision
		expired bool
		alert   bool
	}{
		{name: "assigned pool waiting", pool: "pool-1", retry: now.Add(time.Minute)},
		{name: "unrelated pool waiting", pool: "pool-2", retry: now.Add(time.Minute), alert: true},
		{name: "retry window expired", pool: "pool-1", retry: now, alert: true},
		{name: "assigned shard coordinator", pool: "pool-1", retry: now.Add(time.Minute), wakeRev: 1},
		{name: "stale shard intent", pool: "pool-1", retry: now.Add(time.Minute), wakeRev: 2, alert: true},
		{name: "expired shard lease", pool: "pool-1", retry: now.Add(time.Minute), wakeRev: 1, expired: true, alert: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAuditFixture(t)
			run := silentRun(now)
			run.Role, run.PoolID = domain.RunCoordinator, tc.pool
			f.insertDossier(domain.Dossier{ID: *run.DossierID, State: domain.DossierOpen, WaitingOn: domain.WaitL2})
			dossierID := *run.DossierID
			if tc.wakeRev != 0 {
				run.DossierID, run.IntentRev = nil, 0
			}
			if tc.expired {
				run.LeaseExpiresAt = &now
			}
			f.insertRun(run)
			if tc.wakeRev != 0 {
				f.update(func(tx store.Tx) error {
					wake := domain.WakeTrigger{
						ID: "wake-1", ShardKey: "shard-1", DossierID: dossierID, IntentRev: tc.wakeRev,
						Cause: domain.WakeCoordination, CreatedAt: baseTime,
						ConsumedByRunID: &run.ID, ConsumedAt: &run.QueuedAt,
					}
					return tx.InsertWakeTrigger(t.Context(), wake, f.ev(domain.EventL2WakeRequested, domain.EntityWakeTrigger, wake.ID, &dossierID, baseTime))
				})
			}
			pools := []domain.PoolSnapshot{
				{ID: "pool-1", Runtime: run.Runtime, Circuit: domain.CircuitOpen, RetryAt: &tc.retry},
				{ID: "pool-2", Runtime: run.Runtime, Circuit: domain.CircuitClosed},
			}
			var alerts []domain.Alert
			f.update(func(tx store.Tx) error {
				d, err := tx.Dossier(t.Context(), dossierID)
				if err != nil {
					return err
				}
				retries, err := dispatch.CoordinatorRetries(t.Context(), tx, map[domain.ID]domain.Dossier{d.ID: d}, []domain.Run{run}, nil, pools, now)
				if err != nil {
					return err
				}
				facts := domain.WaitFacts{}
				if retry := retries[d.ID]; !retry.IsZero() {
					facts.Scheduled = domain.DossierWait{WaitingOn: domain.WaitL2, Until: &retry}
				}
				res, err := f.eng.RunDetectors(t.Context(), tx, map[domain.ID]domain.DossierWait{d.ID: d.Wait(facts)}, nil, pools, now)
				alerts = res.Opened
				return err
			})
			checkBuildAlert(t, alerts, domain.AlertIdleWait, tc.alert)
			checkBuildAlert(t, alerts, domain.AlertRunSilent, tc.alert && tc.wakeRev == 0)
		})
	}
}

func checkBuildAlert(t *testing.T, alerts []domain.Alert, kind domain.AlertKind, want bool) {
	t.Helper()
	got := slices.ContainsFunc(alerts, func(a domain.Alert) bool { return a.Kind == kind })
	if got != want {
		t.Errorf("%s opened = %t, want %t", kind, got, want)
	}
}

func TestTrulySilentRunStillAlerts(t *testing.T) {
	f := newAuditFixture(t)
	now := baseTime.Add(time.Hour)
	run := silentRun(now)
	run.LastEventAt = ptr(now.Add(-audit.RunSilentAfter))
	f.insertDossier(domain.Dossier{ID: *run.DossierID, State: domain.DossierRunning})
	f.insertRun(run)
	for _, a := range longBuildAlerts(f, nil, now) {
		if a.Kind == domain.AlertRunSilent && strings.Contains(a.Message, string(run.ID)) {
			return
		}
	}
	t.Fatal("expected run_silent at the silence threshold")
}

func longBuildAlerts(f *auditFixture, pools []domain.PoolSnapshot, now time.Time) []domain.Alert {
	f.t.Helper()
	var result audit.DetectorResult
	f.update(func(tx store.Tx) error {
		var err error
		result, err = f.eng.RunDetectors(f.t.Context(), tx, waitsOf(tx), nil, pools, now)
		return err
	})
	return result.Opened
}
