package kernel

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func TestSlowMergeCheckIgnoresPreReviewVerifier(t *testing.T) {
	f := queuedFaultFixture(t)
	ctx := t.Context()
	d := f.confirmed("reviewed-later", f.clock.at, domain.RepoTarget{RepoID: "repo-1"})
	verifierStart := f.clock.at
	f.write(func(c command) {
		current := unwrap(c.tx.Dossier(ctx, f.waiting))(t)
		unwrap(c.setWaiting(current, domain.WaitL3, "merge check fixture"))(t)
		d.State, d.ConfirmedAt, d.ConfirmBasis = domain.DossierDelivered, nil, nil
		d = f.delivery(c, d, string(d.ID), "pool-strong", "", "patch", false)
		ended := verifierStart.Add(time.Minute)
		v := domain.Run{ID: f.ids.NewID(), DossierID: &d.ID, IntentRev: d.Intent.Rev,
			Role: domain.RunVerifier, LeaseEpoch: 1, QueuedAt: verifierStart, LeasedAt: &verifierStart, EndedAt: &ended, Outcome: ptr(domain.RunSucceeded)}
		ev := c.event(domain.EventRunLeased, domain.EntityRun, v.ID, &d.ID)
		ev.Detail.ArtifactHashes = []domain.Hash{d.Delivery.ArtifactSHA256}
		check(t, c.tx.InsertRun(ctx, v, ev))
		p := domain.ProbeResult{ID: f.ids.NewID(), DossierID: d.ID, IntentRev: d.Intent.Rev, RunID: v.ID,
			DeliverySHA256: d.Delivery.ArtifactSHA256, CheckID: "probe-1", EvidenceSHA256: d.Delivery.ArtifactSHA256,
			Result: domain.VerificationPass, RecordedAt: ended}
		check(t, c.tx.InsertProbeResult(ctx, p, c.event(domain.EventProbeRecorded, domain.EntityProbe, p.ID, &d.ID)))
	})

	// Review finishes 35 minutes later and queues the merge run.
	f.clock.at = verifierStart.Add(35 * time.Minute)
	f.write(func(c command) {
		f.review(c, d, domain.DecisionApprove)
		queued := domain.Run{ID: f.ids.NewID(), DossierID: &d.ID, IntentRev: d.Intent.Rev, Role: domain.RunMerge, QueuedAt: c.at}
		check(t, c.tx.InsertRun(ctx, queued, c.event(domain.EventRunQueued, domain.EntityRun, queued.ID, &d.ID)))
	})
	f.sweep()

	openSlow := func() []domain.Alert {
		var out []domain.Alert
		check(t, f.db.View(ctx, func(r store.Reader) error {
			for _, a := range unwrap(r.Alerts(ctx, ptr(domain.AlertOpen)))(t) {
				if a.Kind == domain.AlertMergeCheckSlow && slices.Contains(a.DossierIDs, d.ID) {
					out = append(out, a)
				}
			}
			return nil
		}))
		return out
	}
	if got := openSlow(); len(got) != 0 {
		t.Fatalf("queued merge alerted immediately from pre-review verifier: %+v", got)
	}

	mergeRun := f.pullMerge(d.ID).Run
	mergeStart := *mergeRun.LeasedAt
	f.clock.at = mergeStart.Add(time.Second)
	f.sweep()
	if got := openSlow(); len(got) != 0 {
		t.Fatalf("fresh merge lease alerted from pre-review verifier: %+v", got)
	}

	f.clock.at = mergeStart.Add(30*time.Minute + time.Second)
	f.sweep()
	got := openSlow()
	if len(got) != 1 || !strings.Contains(got[0].Message, mergeStart.Format(time.RFC3339)) {
		t.Fatalf("slow merge alert = %+v, want one naming merge start %s", got, mergeStart.Format(time.RFC3339))
	}
}
