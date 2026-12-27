package store

import (
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestReviewTimingUsesMeasuredRoundsAndSameChecks(t *testing.T) {
	onBothStores(t, func(t *testing.T, open func() *ledgerDB) {
		db, ctx := open(), t.Context()
		d := makeDossier("d")
		check := domain.Check{ID: "suite", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true}
		d.Intent.Acceptance = []domain.Check{check}
		insertDossiers(t, db, d)
		end := testTime.Add(time.Minute)
		must(t, db.Update(ctx, func(tx Tx) error {
			run := domain.Run{ID: "review", DossierID: &d.ID, Role: domain.RunReviewer, Runtime: "example", NodeID: "node",
				IntentRev: 1, LeaseEpoch: 1, QueuedAt: testTime.Add(-time.Hour), LeasedAt: &testTime, EndedAt: &end,
				Outcome: new(domain.RunSucceeded)}
			must(t, tx.InsertRun(ctx, run, event("review-event", domain.EventRunQueued, domain.EntityRun, run.ID)))
			run.ID, run.TriggerKind = "sample", string(domain.TriggerRandomSample)
			must(t, tx.InsertRun(ctx, run, event("sample-event", domain.EventRunQueued, domain.EntityRun, run.ID)))
			run.ID, run.Role, run.TriggerKind = "verifier", domain.RunVerifier, ""
			must(t, tx.InsertRun(ctx, run, event("verifier-event", domain.EventRunQueued, domain.EntityRun, run.ID)))
			hash := domain.SHA256Hex([]byte("evidence"))
			art := domain.Artifact{SHA256: hash, Type: domain.ArtifactAcceptanceReceipt, SchemaVer: 1,
				CASRef: "cas:sha256:" + string(hash), Size: 8, RetentionClass: "evidence", SecretScan: domain.ScanClean}
			must(t, tx.InsertArtifact(ctx, art, event("artifact", domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(hash))))
			probe := domain.ProbeResult{ID: "probe", DossierID: d.ID, IntentRev: 1, CheckID: check.ID, RunID: run.ID,
				DeliverySHA256: hash, EvidenceSHA256: hash, Result: domain.VerificationFail, RecordedAt: end, DurationMs: new(int64(1234))}
			must(t, tx.InsertProbeResult(ctx, probe, event("probe-event", domain.EventProbeRecorded, domain.EntityProbe, probe.ID)))
			run.ID = "legacy-verifier"
			must(t, tx.InsertRun(ctx, run, event("legacy-verifier-event", domain.EventRunQueued, domain.EntityRun, run.ID)))
			probe.ID, probe.RunID, probe.DurationMs = "legacy-probe", run.ID, nil
			must(t, tx.InsertProbeResult(ctx, probe, event("legacy-event", domain.EventProbeRecorded, domain.EntityProbe, probe.ID)))
			return nil
		}))
		must(t, db.View(ctx, func(r Reader) error {
			before := end.Add(time.Second)
			reviews, err := r.ReviewDurations(ctx, testTime, before)
			must(t, err)
			if !slices.Equal(reviews, []float64{60_000}) {
				t.Fatalf("review durations = %v", reviews)
			}
			checks, err := r.CheckDurations(ctx, check, testTime, before)
			must(t, err)
			if !slices.Equal(checks, []float64{1234}) {
				t.Fatalf("check durations = %v", checks)
			}
			checks, err = r.CheckDurations(ctx, check, testTime, end)
			must(t, err)
			equal(t, len(checks), 0)
			check.Spec = "go vet ./..."
			checks, err = r.CheckDurations(ctx, check, testTime, before)
			must(t, err)
			equal(t, len(checks), 0)
			return nil
		}))
	})
}
