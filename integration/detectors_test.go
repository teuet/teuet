package integration

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/store"
)

func TestM2Detectors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		kind    domain.AlertKind
		tier    domain.InboxTier
		root    string
		prepare func(*m2Fleet, domain.Dossier) func()
	}{
		{domain.AlertIdleWait, domain.InboxP1, "idle_wait:l2:", func(f *m2Fleet, d domain.Dossier) func() {
			d.WaitingOn = domain.WaitL2
			f.recordSnapshot(d)
			f.advance(2 * time.Hour)
			return func() {
				d = f.dossier(d.ID)
				d.WaitingOn = domain.WaitNone
				f.recordSnapshot(d)
			}
		}},
		{domain.AlertLoop, domain.InboxP1, "loop:wrong_approach:", func(f *m2Fleet, d domain.Dossier) func() {
			d.Attempts = []domain.Attempt{
				{AttemptNo: 1, FailureClass: new(domain.FailureWrongApproach)},
				{AttemptNo: 2, FailureClass: new(domain.FailureWrongApproach)},
			}
			f.recordSnapshot(d)
			return func() {
				d = f.dossier(d.ID)
				d.Attempts = append(d.Attempts, domain.Attempt{AttemptNo: 3})
				f.recordSnapshot(d)
			}
		}},
		{domain.AlertBudgetWarning, domain.InboxP1, "budget:70:dossier:", func(f *m2Fleet, d domain.Dossier) func() {
			// Only the dossier's token/wall caps are alerted; cost is observed (SPEC §10.1).
			d.Budget.TokensCap = new(int64(10))
			f.recordSnapshot(d)
			f.insertRun(domain.Run{
				DossierID: &d.ID, IntentRev: d.Intent.Rev, Role: domain.RunWorker, Runtime: m1Runtime,
				NodeID: "worker-node", LeaseEpoch: 1, RouterStateVer: "router-v1", PolicyPackVer: d.PolicyPackVer,
				Tokens: new(int64(7)), Outcome: new(domain.RunSucceeded), EndedAt: new(f.clock.Now()),
			})
			return func() { f.cancelFixture(d.ID) }
		}},
		{domain.AlertDeliveredUnconfirmed, domain.InboxP1, "delivered_unconfirmed:", func(f *m2Fleet, d domain.Dossier) func() {
			f.delivered(d, domain.DossierDelivered)
			f.advance(72*time.Hour + time.Microsecond)
			return func() { f.cancelFixture(d.ID) }
		}},
		{domain.AlertZombie, domain.InboxFYI, "zombie:", func(f *m2Fleet, d domain.Dossier) func() {
			f.advance(5 * 24 * time.Hour)
			return func() { f.recordSnapshot(f.dossier(d.ID)) }
		}},
		{domain.AlertCredentialInvalid, domain.InboxP0, "credential_invalid:bad-pool", func(f *m2Fleet, _ domain.Dossier) func() {
			f.registerNode("probe-node", nil)
			pool := domain.PoolSnapshot{
				ID: "bad-pool", NodeID: "probe-node", Runtime: m1Runtime, Models: []string{"mid"},
				Circuit: domain.CircuitClosed, ProbeOK: new(false), LastProbeAt: new(f.clock.Now()), UpdatedAt: f.clock.Now(),
			}
			f.update(func(tx store.Tx) error {
				return tx.UpsertPool(f.ctx(), pool, f.event(domain.EventPoolProbeRecorded, domain.EntityPool, pool.ID, nil))
			})
			return func() { f.reportProbe("probe-node", string(pool.ID), 10, true, "", nil) }
		}},
		{domain.AlertReadyUnrunnable, domain.InboxP1, "ready_unrunnable:declaration_mismatch", func(f *m2Fleet, d domain.Dossier) func() {
			f.advance(15 * time.Minute)
			return func() {
				f.registerNode("new-node", nil)
				f.reportProbe("new-node", "new-pool", 10, true, "", nil)
			}
		}},
		{domain.AlertDispatchStall, domain.InboxP1, "dispatch_stall:worker", func(f *m2Fleet, d domain.Dossier) func() {
			f.registerNode("stall-node", nil)
			f.reportProbe("stall-node", "stall-pool", 10, true, "", nil)
			run := f.insertRun(domain.Run{
				DossierID: &d.ID, IntentRev: d.Intent.Rev, Role: domain.RunWorker, Runtime: m1Runtime,
				PoolID: "stall-pool", RouterStateVer: "router-v1", PolicyPackVer: d.PolicyPackVer,
				Model: new("mid"), ModelTier: new(string(domain.TierMid)), Provenance: new(domain.RunFromScheduled),
			})
			f.advance(15 * time.Minute)
			return func() {
				leased, _ := f.pullRole("stall-node", domain.RunWorker) // the daily audit sample may come first
				equal(f.t, "stalled run leased", leased.ID, run.ID)
			}
		}},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			f := newM2Fleet(t, t.TempDir())
			d := f.create(domain.DossierDraft{Intent: domain.IntentDraft{Goal: "Observe a detector boundary"}})
			clear := tc.prepare(f, d)
			alerts := f.detectorAlerts()
			root := tc.root
			if strings.HasSuffix(root, ":") {
				root += string(d.ID)
			}
			idx := slices.IndexFunc(alerts, func(a domain.Alert) bool {
				return a.Kind == tc.kind && a.RootCauseKey == root
			})
			if idx < 0 {
				t.Fatalf("expected %s / %s in opened alerts: %+v", tc.kind, root, alerts)
			}
			alert := alerts[idx]
			equal(t, "detector tier", alert.Tier, tc.tier)
			if tc.kind == domain.AlertReadyUnrunnable && !strings.Contains(alert.Message, "declaration_mismatch") {
				t.Fatalf("missing hard-filter cause: %s", alert.Message)
			}
			f.sweep()

			clear()
			f.sweep()
			f.view(func(r store.Reader) error {
				resolved := domain.AlertResolved
				alerts, err := r.Alerts(f.ctx(), &resolved)
				if err != nil {
					return err
				}
				equal(t, "resolved alert", slices.ContainsFunc(alerts, func(a domain.Alert) bool {
					return a.ID == alert.ID && a.ResolvedAt != nil
				}), true)
				return nil
			})
			events := pairedEvents(t, f.db)
			equal(t, "detector event", countEvents(events, domain.EventDetectorAlert, alert.ID), 1)
			equal(t, "resolution event", countEvents(events, domain.EventAlertResolved, alert.ID), 1)
		})
	}
}

func (f *m2Fleet) cancelFixture(id domain.ID) {
	f.t.Helper()
	d := f.dossier(id)
	d.State, d.WaitingOn = domain.DossierCancelled, domain.WaitNone
	f.recordSnapshot(d)
}

func (f *m2Fleet) detectorAlerts() []domain.Alert {
	f.t.Helper()
	f.sweep()
	var alerts []domain.Alert
	f.view(func(r store.Reader) (err error) {
		open := domain.AlertOpen
		alerts, err = r.Alerts(f.ctx(), &open)
		return err
	})
	return alerts
}

func TestM2BlindSampling(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ eligible, selected int }{{0, 1}, {29, 2}} {
		t.Run(fmt.Sprint(tc.eligible), func(t *testing.T) {
			f := newM2Fleet(t, t.TempDir())
			flagged := f.delivered(f.create(domain.DossierDraft{Intent: domain.IntentDraft{Goal: "Already audited"}}), domain.DossierConfirmed)
			f.seedFinding(flagged, domain.FindingOpen)
			for i := range tc.eligible {
				f.delivered(f.create(domain.DossierDraft{Intent: domain.IntentDraft{Goal: fmt.Sprintf("Unflagged case %d", i)}}), domain.DossierConfirmed)
			}

			window := m2Window(f.clock.Now())
			f.advance(7 * 24 * time.Hour)
			efficiency := func() domain.EfficiencyView {
				window.To = m2Window(f.clock.Now()).To
				view, err := f.l0.EfficiencyView(f.ctx(), window)
				check(t, err)
				return view
			}
			selectSamples := func() []domain.BlindSample {
				f.sweep()
				var selected []domain.BlindSample
				f.view(func(r store.Reader) (err error) {
					selected, err = r.BlindSamples(f.ctx(), "")
					return err
				})
				return selected
			}
			selected := selectSamples()
			equal(t, "weekly sample size", len(selected), tc.selected)
			for _, sample := range selected {
				equal(t, "selected dossier is confirmed", f.dossier(sample.DossierID).State, domain.DossierConfirmed)
			}
			equal(t, "same-week repeat selects no duplicates", len(selectSamples()), len(selected))
			corrections := func() domain.MetricReading {
				return metricByName(t, efficiency().Primary, metrics.ActiveCorrections)
			}
			checkMetricRatio(t, corrections(), 0, tc.eligible+1, "")
			f.advance(time.Minute)
			sample, err := f.l0.ReviewBlindSample(f.ctx(), owner, kernel.ReviewBlindSampleRequest{
				SampleID: selected[0].ID, Result: domain.BlindSampleMissedDrift,
				MissedCategory: new(domain.AuditOverBuilding), Notes: "Scope expanded in a confirmed item",
				EvidenceRefs: []string{"replay:scope-expansion"},
			})
			check(t, err)
			equal(t, "review result", sample.State, domain.BlindSampleMissedDrift)
			checkMetricRatio(t, corrections(), 0, tc.eligible+1, "")
			health := efficiency().AuditHealth
			checkMetricRatio(t, health.BlindSampleMissRate, 1, 1, sample.DossierID)
			wrong := health.WrongShare
			equal(t, "reviewed", wrong.Reviewed, 1)
			equal(t, "judged wrong", wrong.Wrong, 1)
			equal(t, "wrong item", wrong.NamedDossiers[0], sample.DossierID)
			var clusters []evolution.SignalCluster
			f.view(func(r store.Reader) (err error) {
				clusters, err = evolution.New(f.ids, f.genome).CollectSignals(f.ctx(), r, m2Window(f.clock.Now()), f.clock.Now())
				return err
			})
			equal(t, "miss becomes evolution signal", slices.ContainsFunc(clusters, func(c evolution.SignalCluster) bool {
				return c.Kind == evolution.SignalAuditMiss && c.WeightedCount == 1 && slices.Equal(c.DossierIDs, []domain.ID{sample.DossierID})
			}), true)
			events := pairedEvents(t, f.db)
			equal(t, "sample selected event", countEvents(events, domain.EventBlindSampleSelected, sample.ID), 1)
			equal(t, "sample reviewed event", countEvents(events, domain.EventBlindSampleReviewed, sample.ID), 1)
		})
	}
}
