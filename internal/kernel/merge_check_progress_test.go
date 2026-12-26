package kernel

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func TestSlowMergeCheckAcrossLeaseLoss(t *testing.T) {
	for _, scenario := range []string{"retry runs a check", "node does not answer", "target branch", "human answer", "deliberate hold"} {
		t.Run(scenario, func(t *testing.T) {
			f := queuedFaultFixture(t)
			ctx := t.Context()
			d := f.queueItem("checking-item", false)
			setWaiting := func(id domain.ID, wait domain.WaitingOn) {
				f.write(func(c command) {
					current := unwrap(c.tx.Dossier(ctx, id))(t)
					unwrap(c.setWaiting(current, wait, "merge check fixture"))(t)
				})
			}
			setWaiting(f.waiting, domain.WaitL3)
			first := f.pullMerge(d.ID).Run
			start := *first.LeasedAt
			// Expiry requeues the delivery; the replacement gets a fresh lease clock.
			f.clock.at = start.Add(29 * time.Minute)
			f.sweep()
			if scenario == "human answer" {
				unwrap(f.svc.OpenAsk(ctx, owner, AskRequest{
					Kind: domain.AskAuthorization, Addressee: owner.ID, DossierIDs: []domain.ID{d.ID},
					Question: "May this delivery proceed?", Options: []string{"approve", "reject"},
				}))(t)
			}
			if scenario == "deliberate hold" {
				setWaiting(d.ID, domain.WaitL3)
			}
			if scenario == "target branch" {
				blocker := f.queueItem("branch-holder", false)
				setWaiting(d.ID, domain.WaitL3)
				f.pullMerge(blocker.ID)
				setWaiting(d.ID, domain.WaitNone)
			}
			var second *domain.Run
			if scenario == "retry runs a check" {
				second = f.pullMerge(d.ID).Run
				f.clock.at = start.Add(30*time.Minute + time.Second)
				nodeNow := f.clock.at.Add(time.Hour)
				beat := domain.LeaseHeartbeat{RunID: second.ID, LeaseEpoch: second.LeaseEpoch, Checks: []domain.CheckProgress{
					{ID: "probe-1", Since: nodeNow.Add(-42 * time.Second), LastLine: "waiting for the sandbox at /tmp/example-sandbox"},
				}}
				unwrap(f.svc.Heartbeat(ctx, f.node, HeartbeatRequest{NodeID: f.node.ID, NodeNow: nodeNow, Leases: []domain.LeaseHeartbeat{beat}}))(t)
			} else {
				f.clock.at = start.Add(30*time.Minute + time.Second)
			}
			f.sweep()
			check(t, f.db.View(ctx, func(r store.Reader) error {
				alerts := unwrap(r.Alerts(ctx, ptr(domain.AlertOpen)))(t)
				i := slices.IndexFunc(alerts, func(a domain.Alert) bool {
					return a.Kind == domain.AlertMergeCheckSlow && slices.Contains(a.DossierIDs, d.ID)
				})
				if scenario == "human answer" || scenario == "deliberate hold" {
					if i >= 0 {
						t.Fatalf("held check alerted: %+v", alerts[i])
					}
					return nil
				}
				if i < 0 {
					t.Fatalf("no slow check alert for %s", d.ID)
				}
				msg := alerts[i].Message
				want := "Waiting for node " + string(f.node.ID)
				switch scenario {
				case "target branch":
					want = "Waiting for the target branch, in use by item branch-holder."
				}
				if second != nil {
					want = "Check probe-1 has been running for 42s. Last output: waiting for the sandbox at [REDACTED_PATH]"
					run := unwrap(r.Run(ctx, second.ID))(t)
					equal(t, "the detector does not end the replacement lease", run.EndedAt == nil, true)
				}
				if !strings.Contains(msg, start.Format(time.RFC3339)) || !strings.Contains(msg, want) {
					t.Fatalf("message = %q, want first lease time and %q", msg, want)
				}
				return nil
			}))
			if second != nil {
				setWaiting(d.ID, domain.WaitL3)
				f.sweep()
				setWaiting(d.ID, domain.WaitNone)
				f.sweep()
				check(t, f.db.View(ctx, func(r store.Reader) error {
					alerts := unwrap(r.Alerts(ctx, nil))(t)
					count := 0
					for _, a := range alerts {
						if a.Kind == domain.AlertMergeCheckSlow && slices.Contains(a.DossierIDs, d.ID) {
							count++
							equal(t, "the earlier notice settled during the hold", a.State, domain.AlertResolved)
						}
					}
					equal(t, "resuming the same delivery does not wake again", count, 1)
					return nil
				}))
			}
		})
	}
}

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
