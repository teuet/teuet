package kernel

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

var sampleWeek = time.Date(2030, 6, 3, 0, 0, 0, 0, time.UTC)

type sampleFixture struct {
	t     *testing.T
	svc   *service
	db    store.Database
	ids   *sequentialIDs
	clock *manualClock
	node  domain.Principal
	kr    domain.ID
}

func newSampleFixture(t *testing.T) sampleFixture {
	t.Helper()
	svc, db, ids, clock := newShadowFixture(t, sampleWeek)
	svc.(*service).steering = steer.New(ids)
	ctx := t.Context()
	objective := unwrap(svc.CreateObjective(ctx, owner, "Sample review", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, objective.ID, "Preserve input"))(t)
	f := sampleFixture{t, svc.(*service), db, ids, clock, domain.Principal{ID: shadowNodeID, Kind: domain.PrincipalNode}, kr.ID}
	f.write(func(c command) {
		for _, id := range []domain.ID{"repo-1", "repo-2"} {
			repo := domain.Repository{ID: id, Root: "/" + string(id), Rev: 1, RegisteredAt: c.at}
			check(t, c.tx.InsertRepository(c.ctx, repo, c.event(domain.EventRepoRegistered, domain.EntityRepository, repo.ID, nil)))
		}
	})
	f.pool("pool-strong", "alice", 10)
	return f
}

func (f sampleFixture) write(fn func(command)) {
	f.t.Helper()
	check(f.t, f.svc.update(f.t.Context(), l0, func(c command) error {
		fn(c)
		return nil
	}))
}

func (f sampleFixture) pool(id domain.ID, vendor string, units int) {
	f.t.Helper()
	f.repoPool(id, vendor, units, "repo-1")
}

func (f sampleFixture) repoPool(id domain.ID, vendor string, units int, repo domain.ID) {
	f.t.Helper()
	req := ReportProbeRequest{
		PoolID: id, NodeID: f.node.ID, Runtime: "fake", Vendor: vendor, OK: true,
		Models: []string{"mid"}, AllowedRepos: []domain.ID{repo}, RemainingUnits: &units, CapacityUnits: ptr(10),
	}
	if units == 0 {
		req.QuotaWindow.ResetsAt = ptr(f.clock.at.Add(time.Minute))
	}
	unwrap(f.svc.ReportProbe(f.t.Context(), f.node, req))(f.t)
}

func (f sampleFixture) sampleRows() (rows []domain.BlindSample) {
	f.t.Helper()
	check(f.t, f.db.View(f.t.Context(), func(r store.Reader) (err error) {
		rows, err = r.BlindSamples(f.t.Context(), "")
		return err
	}))
	return rows
}

func (f sampleFixture) sweep() { check(f.t, f.svc.Sweep(f.t.Context())) }

func (f sampleFixture) pull() PullLeaseResult {
	f.t.Helper()
	return unwrap(f.svc.PullLease(f.t.Context(), f.node, PullLeaseRequest{NodeID: f.node.ID}))(f.t)
}

func (f sampleFixture) confirmed(id domain.ID, at time.Time, repos ...domain.RepoTarget) domain.Dossier {
	f.t.Helper()
	var d domain.Dossier
	f.write(func(c command) { d = f.insertConfirmed(c, id, at, repos...) })
	return d
}

func (f sampleFixture) insertConfirmed(c command, id domain.ID, at time.Time, repos ...domain.RepoTarget) domain.Dossier {
	f.t.Helper()
	d := domain.Dossier{ID: id, KRID: f.kr, Owner: owner.ID, Rev: 1, State: domain.DossierConfirmed,
		WaitingOn: domain.WaitNone, ConfirmedAt: &at, ConfirmBasis: ptr(domain.ConfirmHuman),
		CreatedAt: at, LastEventAt: at, CreatedBy: owner, RepoTargets: repos,
		Intent: domain.Intent{Rev: 1, SHA256: domain.SHA256Hex([]byte(id)), IntentDraft: domain.IntentDraft{
			Goal: "Preserve alice's input", Acceptance: []domain.Check{{ID: "probe-1", Spec: "go test ./pkg", Kind: domain.CheckProbe, Required: true}},
		}},
	}
	a := artifact(domain.ArtifactCommit, "initial delivery for "+string(id))
	check(f.t, c.tx.InsertArtifact(c.ctx, a, c.event(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(a.SHA256), nil)))
	d.Delivery = &domain.Delivery{ArtifactSHA256: a.SHA256, IntentRev: d.Intent.Rev, DeliveredAt: at}
	ev := c.event(domain.EventDossierCreated, domain.EntityDossier, id, &id)
	ev.At, ev.DossierRev = at, &d.Rev
	check(f.t, c.tx.InsertDossier(c.ctx, d, ev))
	return d
}

// delivery records the historical receipt facts that pin the checkout, identify its author,
// and allow a mechanical rebase to retain approval for identical file transitions.
func (f sampleFixture) delivery(c command, d domain.Dossier, name string, pool domain.ID, rework, patch string, replaced bool, paths ...string) domain.Dossier {
	a := artifact(domain.ArtifactCommit, name)
	check(f.t, c.recordReceiptArtifact(a, &d.ID))
	run := domain.Run{ID: f.ids.NewID(), DossierID: &d.ID, Role: domain.RunWorker, IntentRev: d.Intent.Rev,
		Runtime: "fake", PoolID: pool, QueuedAt: c.at, EndedAt: &c.at, Outcome: ptr(domain.RunSucceeded)}
	if rework != "" {
		run.Provenance = ptr(domain.RunFromRework)
		event := c.event(domain.EventReworkDecided, domain.EntityDossier, d.ID, &d.ID)
		event.Detail.ReasonCode = rework
		event.Detail.ArtifactHashes = []domain.Hash{d.Delivery.ArtifactSHA256}
		check(f.t, c.tx.AppendEvent(c.ctx, event))
	}
	queued := c.event(domain.EventRunQueued, domain.EntityRun, run.ID, &d.ID)
	if rework == "merge_conflict" {
		queued.Detail.Changes = []domain.FieldChange{{Field: "lowest_effort", After: json.RawMessage("true")}}
	}
	if replaced {
		lost := run
		lost.ID, lost.Outcome = f.ids.NewID(), ptr(domain.RunLeaseLost)
		queued.EntityID = lost.ID
		check(f.t, c.tx.InsertRun(c.ctx, lost, queued))
		run.FailoverFrom = &lost.ID
		queued = c.event(domain.EventRunQueued, domain.EntityRun, run.ID, &d.ID)
	}
	check(f.t, c.tx.InsertRun(c.ctx, run, queued))
	done := c.event(domain.EventRunCompleted, domain.EntityRun, run.ID, &d.ID)
	done.Detail.ArtifactHashes = []domain.Hash{a.SHA256}
	patchHash, err := json.Marshal(domain.SHA256Hex([]byte(patch)))
	check(f.t, err)
	if len(paths) == 0 {
		paths = []string{"pkg/example.go"}
	}
	changed, err := json.Marshal(paths)
	check(f.t, err)
	done.Detail.Changes = []domain.FieldChange{
		{Field: dispatch.PatchIdentityField, After: patchHash},
		{Field: dispatch.ChangedPathsField, After: changed},
	}
	check(f.t, c.tx.AppendEvent(c.ctx, done))
	link := domain.ArtifactLink{ID: f.ids.NewID(), DossierID: d.ID, IntentRev: d.Intent.Rev, RunID: &run.ID, ArtifactSHA256: a.SHA256, LinkedAt: c.at}
	check(f.t, c.tx.InsertArtifactLink(c.ctx, link, c.event(domain.EventArtifactLinked, domain.EntityLink, link.ID, &d.ID)))
	d.Delivery = &domain.Delivery{ArtifactSHA256: a.SHA256, IntentRev: d.Intent.Rev, DeliveredAt: c.at}
	d.Rev++
	ev := c.event(domain.EventDossierStateChanged, domain.EntityDossier, d.ID, &d.ID)
	ev.DossierRev, ev.Detail.ReasonCode = &d.Rev, "run_receipt"
	ev.Detail.RelatedIDs, ev.Detail.ArtifactHashes = []domain.ID{run.ID}, []domain.Hash{a.SHA256}
	check(f.t, c.tx.UpdateDossier(c.ctx, d.Rev-1, d, ev))
	return d
}

func (f sampleFixture) review(c command, d domain.Dossier, decision domain.Decision) {
	run := domain.Run{ID: f.ids.NewID(), DossierID: &d.ID, Role: domain.RunReviewer, IntentRev: d.Intent.Rev,
		PoolID: "bob-pool", Runtime: "fake", LeaseEpoch: 1, QueuedAt: c.at, EndedAt: &c.at, Outcome: ptr(domain.RunSucceeded)}
	lease := c.event(domain.EventRunLeased, domain.EntityRun, run.ID, &d.ID)
	lease.Detail.ArtifactHashes = []domain.Hash{d.Delivery.ArtifactSHA256}
	check(f.t, c.tx.InsertRun(c.ctx, run, lease))
	v := domain.Verdict{ID: f.ids.NewID(), DossierID: d.ID, IntentRev: d.Intent.Rev,
		ArtifactSHA256: d.Delivery.ArtifactSHA256, Decision: decision,
		Provenance: domain.VerdictAgent, Principal: domain.Principal{ID: run.ID, Kind: domain.PrincipalRun},
		IdempotencyKey: dispatch.ReviewDispositionKey(run), CreatedAt: c.at}
	ev := c.event(domain.EventVerdictRecorded, domain.EntityVerdict, v.ID, &d.ID)
	ev.Detail.ReasonCode, ev.Detail.RelatedIDs = dispatch.ReviewDispositionCode, []domain.ID{run.ID}
	ev.Detail.ArtifactHashes = []domain.Hash{v.ArtifactSHA256, v.ArtifactSHA256}
	check(f.t, c.tx.InsertVerdict(c.ctx, v, ev))
}

func TestBlindSampleIsReviewed(t *testing.T) {
	for _, tc := range []struct {
		name                                     string
		third, rebased, wrong, thirdRepoExcluded bool
	}{
		{"direct approval with two vendors", false, false, false, false},
		{"wrong after a rebase by another vendor", true, true, true, false},
		{"direct approval with three vendors", true, false, false, false},
		{"third vendor cannot access the repository", false, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newSampleFixture(t)
			target := domain.RepoTarget{RepoID: "repo-1"}
			d := f.confirmed("alice-item", sampleWeek, target)
			f.pool("bob-pool", "bob", 10)
			if tc.rebased {
				f.pool("rebase-pool", "rebase-vendor", 10)
			}
			wantPool := domain.ID("bob-pool")
			if tc.third {
				wantPool = "third-pool"
			}
			f.write(func(c command) {
				d = f.delivery(c, d, "alice delivery", "pool-strong", "", "original patch", false)
				f.review(c, d, domain.DecisionApprove)
				if tc.rebased {
					d = f.delivery(c, d, "rebased delivery", "rebase-pool", "merge_conflict", "original patch", false)
				}
			})
			check(t, f.db.View(ctx, func(r store.Reader) error {
				review := unwrap(dispatch.DeliveryReview(ctx, r, d))(t)
				equal(t, "recorded approval clears the delivery", len(review.Approvers), 1)
				return nil
			}))

			// Keep a multi-repository draw open from an earlier week in the same fleet.
			multi := f.confirmed("bob-item", sampleWeek.AddDate(0, 0, -7), target, domain.RepoTarget{RepoID: "repo-2"})
			f.write(func(c command) {
				f.delivery(c, multi, "multi-repository delivery", "pool-strong", "", "original patch", false)
			})
			f.sweep()
			rows := f.sampleRows()
			equal(t, "previous week draw", len(rows), 1)
			equal(t, "multi-repository item drawn", rows[0].DossierID, multi.ID)
			equal(t, "unsupported sample stays open", rows[0].State, domain.BlindSampleOpen)
			if pull := f.pull(); pull.Leased {
				t.Fatalf("unsupported sample leased: %+v", pull.Run)
			}

			f.clock.at = sampleWeek.AddDate(0, 0, 7)
			f.pool("pool-strong", "alice", 10)
			f.pool("bob-pool", "bob", 10)
			if tc.rebased {
				f.pool("rebase-pool", "rebase-vendor", 10)
			}
			if tc.third {
				f.pool(wantPool, "third", 0)
			}
			if tc.thirdRepoExcluded {
				f.repoPool("third-pool", "third", 10, "repo-2")
			}
			f.sweep()
			rows = f.sampleRows()
			equal(t, "both weekly draws retained", len(rows), 2)
			sample := rows[slices.IndexFunc(rows, func(s domain.BlindSample) bool { return s.DossierID == d.ID })]
			l3 := domain.Principal{ID: owner.ID, Kind: domain.PrincipalL3}
			_, err := f.svc.ReviewBlindSample(ctx, l3, ReviewBlindSampleRequest{SampleID: sample.ID, Result: domain.BlindSampleReviewedClean})
			if !errors.Is(err, ErrForbidden) {
				t.Fatalf("L3 wrote a sample result: %v", err)
			}

			activeSample := func() domain.ID {
				t.Helper()
				var ids []domain.ID
				check(t, f.db.View(ctx, func(r store.Reader) error {
					runs := unwrap(r.ActiveRuns(ctx))(t)
					for _, run := range runs {
						if run.Kind == domain.KindSample {
							ids = append(ids, run.ID)
						}
					}
					return nil
				}))
				if len(ids) == 0 {
					return ""
				}
				equal(t, "one active sample review", len(ids), 1)
				return ids[0]
			}
			queued := activeSample()
			if queued == "" {
				t.Fatal("sample review did not enter the queue")
			}
			if tc.third {
				if pull := f.pull(); pull.Leased {
					t.Fatalf("leased while the preferred vendor waited for quota: %+v", pull.Run)
				}
				f.pool(wantPool, "third", 10)
				f.sweep()
			}
			f.sweep() // repeated sweeps before a lease must leave one review run.
			draft := domain.DossierDraft{KRID: f.kr, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Ordinary queued work"}, RepoTargets: []domain.RepoTarget{target}}
			ordinary := unwrap(f.svc.CreateDossier(ctx, owner, draft))(t)
			f.sweep()
			pull := f.pull()
			if pull.Run == nil || pull.Run.DossierID == nil || *pull.Run.DossierID != ordinary.ID {
				t.Fatalf("ordinary work was not leased first: %+v", pull.Run)
			}
			ordinaryView := unwrap(f.svc.DossierView(ctx, ordinary.ID))(t)
			unwrap(f.svc.ApplySteer(ctx, owner, steer.Request{
				DossierID: ordinary.ID, Kind: domain.SteerStateMutating, Scope: domain.SteerCancel,
				BaseRev: &ordinaryView.Dossier.Rev,
			}))(t)
			before := unwrap(f.svc.DossierView(ctx, d.ID))(t)
			unchanged := func() {
				t.Helper()
				after := unwrap(f.svc.DossierView(ctx, d.ID))(t)
				equal(t, "state", after.Dossier.State, before.Dossier.State)
				equal(t, "rework count", after.Dossier.ReworkCount, before.Dossier.ReworkCount)
				if !reflect.DeepEqual(after.Wait, before.Wait) || !reflect.DeepEqual(after.Verdicts, before.Verdicts) {
					t.Fatalf("sample changed the hold or verdicts: wait %+v, verdicts %+v", after.Wait, after.Verdicts)
				}
				for _, run := range after.Runs {
					if run.Role == domain.RunMerge || run.Provenance != nil && *run.Provenance == domain.RunFromRework && !tc.rebased {
						t.Fatalf("sample scheduled mutation: %+v", run)
					}
				}
			}
			health := func() domain.AuditHealthReading {
				window := domain.TimeRange{From: sampleWeek.AddDate(0, 0, -8), To: f.clock.at.Add(time.Hour)}
				return unwrap(metrics.New(f.db, f.clock, 0).Efficiency(ctx, window))(t).AuditHealth
			}
			base := health()
			lease := func() domain.Run {
				t.Helper()
				pull := f.pull()
				if pull.Run == nil || pull.Run.Kind != domain.KindSample || *pull.Run.DossierID != d.ID {
					t.Fatalf("missing sample review lease: %+v", pull.Run)
				}
				equal(t, "eligible vendor pool", pull.Run.PoolID, wantPool)
				equal(t, "sample reviewer independence", pull.Run.ReviewerIndependence, domain.ReviewerCrossVendor)
				equal(t, "confirmed delivery checkout", pull.DeliverySHA256s[target.RepoID], d.Delivery.ArtifactSHA256)
				equal(t, "confirmed review artifact", pull.ReviewArtifact, d.Delivery.ArtifactSHA256)
				return *pull.Run
			}
			run := lease()
			equal(t, "quota waiting preserves the original run", run.ID, queued)
			if tc.wrong {
				retry := func(ended domain.Run, outcome domain.RunOutcome) domain.Run {
					t.Helper()
					check(t, f.db.View(ctx, func(r store.Reader) error {
						ended = unwrap(r.Run(ctx, ended.ID))(t)
						return nil
					}))
					equal(t, "previous run outcome", *ended.Outcome, outcome)
					f.clock.at = ended.EndedAt.Add(6*time.Hour - time.Second)
					f.pool(wantPool, "third", 10)
					f.sweep()
					equal(t, "sample review waits for the retry boundary", activeSample(), "")
					f.clock.at = ended.EndedAt.Add(6 * time.Hour)
					f.sweep()
					queued := activeSample()
					if queued == "" || queued == ended.ID {
						t.Fatal("expected one new sample review at the retry boundary")
					}
					next := lease()
					equal(t, "retried run leases", next.ID, queued)
					return next
				}
				f.clock.advanceWithSweeps(t, f.svc, *run.LeaseExpiresAt)
				f.sweep()
				run = retry(run, domain.RunLeaseLost)
				unwrap(f.svc.RecordReceipt(ctx, f.node, RunReceipt{RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunFailed}))(t)
				f.sweep()
				run = retry(run, domain.RunFailed)
				withoutDisposition := RunReceipt{RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded}
				unwrap(f.svc.RecordReceipt(ctx, f.node, withoutDisposition))(t)
				assertOpenWithoutRetry := func() {
					t.Helper()
					for _, row := range f.sampleRows() {
						if row.ID == sample.ID {
							equal(t, "sample with no usable disposition stays open", row.State, domain.BlindSampleOpen)
						}
					}
					f.sweep()
					equal(t, "no immediate retry", activeSample(), "")
				}
				assertOpenWithoutRetry()
				run = retry(run, domain.RunSucceeded)

				emptyReason := dispositionReceipt(t, run, d.Delivery.ArtifactSHA256, domain.DecisionReject)
				unwrap(f.svc.RecordReceipt(ctx, f.node, emptyReason))(t)
				assertOpenWithoutRetry()
				run = retry(run, domain.RunSucceeded)
				unchanged()
			}
			req := dispositionReceipt(t, run, d.Delivery.ArtifactSHA256, domain.DecisionApprove)
			const reason = "pkg/example.go:8 drops alice's input. Run go test ./pkg. The current merge target has the fix."
			if tc.wrong {
				req.Review.Decision, req.Review.Reason = domain.DecisionReject, reason
			}
			req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, reason)}
			unwrap(f.svc.RecordReceipt(ctx, f.node, req))(t)
			unchanged()
			var result, manual domain.BlindSample
			for _, row := range f.sampleRows() {
				if row.ID == sample.ID {
					result = row
				} else {
					manual = row
				}
			}
			equal(t, "manual sample stays open", manual.State, domain.BlindSampleOpen)
			equal(t, "only reviewed samples counted", health().WrongShare.Reviewed, 1)
			findings := unwrap(f.svc.DossierView(ctx, d.ID))(t).Findings
			if tc.wrong {
				equal(t, "wrong result", result.State, domain.BlindSampleMissedDrift)
				equal(t, "miss category", *result.MissedCategory, domain.AuditIntentDeviation)
				equal(t, "saved reasoning", result.Notes, reason)
				equal(t, "one finding", len(findings), 1)
				finding := findings[0]
				equal(t, "finding state", finding.State, domain.FindingOpen)
				equal(t, "severity", finding.Severity, domain.SeverityP1)
				equal(t, "category", finding.Category, domain.AuditIntentDeviation)
				equal(t, "finding reasoning", finding.RecommendedAction, reason)
				f.clock.at = f.clock.at.Add(time.Second)
				dismissed := unwrap(f.svc.DecideFinding(ctx, l3, DecideFindingRequest{
					FindingID: finding.ID, Action: domain.FindingDismissed, Reason: "Already fixed on the merge target",
				}))(t)
				equal(t, "finding dismissed", dismissed.State, domain.FindingDismissed)
				unchanged()
				after := health()
				equal(t, "dismissal does not subtract from wrong", after.WrongShare.Wrong, 1)
				equal(t, "dismissed wrong count", after.WrongShare.Dismissed, 1)
				if !reflect.DeepEqual(base.Precision.Ratio, after.Precision.Ratio) ||
					!reflect.DeepEqual(base.CatchRate.Ratio, after.CatchRate.Ratio) ||
					!reflect.DeepEqual(base.FindingsPer100Dossiers.Value, after.FindingsPer100Dossiers.Value) {
					t.Fatalf("sample finding changed audit metrics: before %+v, after %+v", base, after)
				}
			} else {
				equal(t, "clean result", result.State, domain.BlindSampleReviewedClean)
				equal(t, "no finding", len(findings), 0)
				equal(t, "none judged wrong", health().WrongShare.Wrong, 0)
			}
			result = unwrap(f.svc.ReviewBlindSample(ctx, owner, ReviewBlindSampleRequest{
				SampleID: manual.ID, Result: domain.BlindSampleReviewedClean,
			}))(t)
			equal(t, "person can review unsupported delivery", result.State, domain.BlindSampleReviewedClean)
			f.sweep()
			if pull := f.pull(); pull.Run != nil && pull.Run.Kind == domain.KindSample {
				t.Fatal("reviewed sample was requeued")
			}
		})
	}
	t.Run("workers across revisions leave no eligible vendor after a replaced rebase", func(t *testing.T) {
		f := newSampleFixture(t)
		d := f.confirmed("alice-item", sampleWeek, domain.RepoTarget{RepoID: "repo-1"})
		f.clock.at = sampleWeek.AddDate(0, 0, 7)
		f.pool("pool-strong", "alice", 10)
		f.pool("bob-pool", "bob", 10)
		f.write(func(c command) {
			d = f.delivery(c, d, "alice delivery", "pool-strong", "", "original patch", false)
			d.Intent.Rev++
			d = f.delivery(c, d, "bob delivery", "bob-pool", "merge_conflict", "changed patch", true)
		})
		f.sweep()
		if pull := f.pull(); pull.Leased {
			t.Fatalf("leased to a vendor with a succeeded worker run: %+v", pull.Run)
		}
		rows := f.sampleRows()
		equal(t, "one sample drawn", len(rows), 1)
		equal(t, "sample with no eligible vendor stays open", rows[0].State, domain.BlindSampleOpen)

		f.pool("third-pool", "third", 10)
		f.sweep()
		pull := f.pull()
		if pull.Run == nil || pull.Run.Kind != domain.KindSample {
			t.Fatalf("missing sample review lease: %+v", pull.Run)
		}
		equal(t, "eligible vendor pool", pull.Run.PoolID, domain.ID("third-pool"))
	})
}

func (f sampleFixture) finding(c command, d domain.Dossier, run domain.Run, note string) {
	refs := []string{"fixture:" + string(d.ID)}
	hash := domain.EvidenceSetHash(refs)
	v := domain.AuditFinding{
		ID: f.ids.NewID(), DossierID: d.ID, AuditorRunID: run.ID, State: domain.FindingOpen,
		Category: domain.AuditOverBuilding, Severity: domain.SeverityP2, Addressee: d.Owner,
		ShardKey: "dossier:" + string(d.ID), PolicyPackVer: "policy-v2",
		EvidenceRefs: refs, EvidenceHash: hash, DedupeKey: domain.FindingDedupeKey(d.ID, domain.AuditOverBuilding, hash),
		RecommendedAction: note, CreatedAt: c.at,
	}
	check(f.t, c.tx.InsertAuditFinding(c.ctx, v, c.event(domain.EventFindingOpened, domain.EntityFinding, v.ID, &d.ID)))
}

// A recheck that reopens an item decides on it, so only who may decide records one (SPEC §7.1).
func TestRecheckThatReopensNeedsTheOwner(t *testing.T) {
	f := newSampleFixture(t)
	d := f.confirmed("owned-item", sampleWeek, domain.RepoTarget{RepoID: "repo-1"})
	f.write(func(c command) {
		s := domain.BlindSample{ID: "sample", WeekKey: "2030-W01", DossierID: d.ID, State: domain.BlindSampleOpen, SelectedAt: c.at}
		check(t, c.tx.InsertBlindSample(c.ctx, s, c.event(domain.EventBlindSampleSelected, domain.EntityBlindSample, s.ID, &d.ID)))
	})
	req := ReviewBlindSampleRequest{
		SampleID: "sample", Result: domain.BlindSampleMissedDrift, MissedCategory: ptr(domain.AuditIntentDeviation),
		Notes: "Wrong", EvidenceRefs: []string{"x"}, StillOnTarget: true,
	}
	_, err := f.svc.ReviewBlindSample(t.Context(), domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}, req)
	if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "teuet ask request --back") {
		t.Fatalf("stranger recheck: %v", err)
	}
	equal(t, "sample untouched", f.sampleRows()[0].State, domain.BlindSampleOpen)
	unwrap(f.svc.ReviewBlindSample(t.Context(), owner, req))(t)
	equal(t, "reopened", unwrap(f.svc.Dossier(t.Context(), d.ID))(t).State, domain.DossierRunning)
}

func TestBlindSampleBriefHidesHistory(t *testing.T) {
	f := newSampleFixture(t)
	f.pool("bob-pool", "bob", 10)
	d := f.confirmed("alice-item", sampleWeek, domain.RepoTarget{RepoID: "repo-1"})
	const (
		attempt   = "Earlier approach rewritten by alice"
		note      = "Bob's note about the old implementation"
		rejection = "Previous rejection after the first attempt"
		probeText = "Old probe output with a failing fixture"
		finding   = "Prior finding about an unrelated helper"
	)
	auditor := insertEndedRun(t, f.db, f.ids, domain.RunAuditor, d, sampleWeek, nil, nil)
	verifier := insertEndedRun(t, f.db, f.ids, domain.RunVerifier, d, sampleWeek, nil, nil)
	f.write(func(c command) {
		d.Attempts = []domain.Attempt{{AttemptNo: 1, IntentRev: d.Intent.Rev, Approach: attempt}}
		d.Approach = note
		d = f.delivery(c, d, "alice delivery", "pool-strong", "", "original patch", false)
		v := domain.Verdict{ID: f.ids.NewID(), DossierID: d.ID, IntentRev: d.Intent.Rev,
			ArtifactSHA256: d.Delivery.ArtifactSHA256, Decision: domain.DecisionReject,
			Provenance: domain.VerdictHuman, Principal: owner, Reason: rejection, IdempotencyKey: "previous-rejection", CreatedAt: c.at}
		check(t, c.tx.InsertVerdict(c.ctx, v, c.event(domain.EventVerdictRecorded, domain.EntityVerdict, v.ID, &d.ID)))
		log := artifact(domain.ArtifactLog, probeText)
		check(t, c.tx.InsertArtifact(c.ctx, log, c.event(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(log.SHA256), nil)))
		probe := domain.ProbeResult{ID: f.ids.NewID(), DossierID: d.ID, IntentRev: d.Intent.Rev,
			DeliverySHA256: d.Delivery.ArtifactSHA256, CheckID: "probe-1",
			RunID: verifier.ID, EvidenceSHA256: log.SHA256, Result: domain.VerificationFail, RecordedAt: c.at}
		check(t, c.tx.InsertProbeResult(c.ctx, probe, c.event(domain.EventProbeRecorded, domain.EntityProbe, probe.ID, &d.ID)))
		f.finding(c, d, auditor, finding)
	})
	unwrap(f.svc.ApplySteer(t.Context(), owner, steer.Request{
		DossierID: d.ID, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo,
		Payload: domain.SteerPayload{Note: ptr(note)},
	}))(t)
	f.clock.at = sampleWeek.AddDate(0, 0, 7)
	f.pool("bob-pool", "bob", 10)
	f.sweep()
	pull := f.pull()
	if pull.Run == nil || pull.Run.Kind != domain.KindSample {
		t.Fatalf("expected sample review, got %+v", pull.Run)
	}
	for _, hidden := range []string{attempt, note, rejection, probeText, finding, "sample", "blind"} {
		if strings.Contains(strings.ToLower(pull.Brief), strings.ToLower(hidden)) {
			t.Errorf("review brief exposed %q:\n%s", hidden, pull.Brief)
		}
	}
	for _, required := range []string{d.Intent.Goal, "go test ./pkg", "pkg/example.go", "acceptance criterion", "file and line", "current merge target"} {
		if !strings.Contains(pull.Brief, required) {
			t.Errorf("review brief omitted %q:\n%s", required, pull.Brief)
		}
	}
}

func TestBlindSamplePopulation(t *testing.T) {
	t.Parallel()
	draw := func(reverse bool) []domain.ID {
		f := newSampleFixture(t)
		first := f.confirmed("flagged", sampleWeek)
		auditor := insertEndedRun(t, f.db, f.ids, domain.RunAuditor, first, sampleWeek, nil, nil)
		f.write(func(c command) { f.finding(c, first, auditor, "Existing finding") })
		// Reverse insertion order and vary confirmation days while keeping item IDs fixed.
		f.write(func(c command) {
			for i := range 39 {
				id, day := i, i%7
				if reverse {
					id, day = 38-i, 6-day
				}
				f.insertConfirmed(c, domain.ID(fmt.Sprintf("item-%02d", id)), sampleWeek.AddDate(0, 0, day))
			}
			f.insertConfirmed(c, "this-week", sampleWeek.AddDate(0, 0, 7))
		})
		f.sweep()
		equal(t, "current week not drawn", len(f.sampleRows()), 0)
		f.clock.at = sampleWeek.AddDate(0, 0, 7)
		f.sweep()
		var ids []domain.ID
		for _, row := range f.sampleRows() {
			ids = append(ids, row.DossierID)
		}
		equal(t, "five percent of 40", len(ids), 2)
		if slices.Contains(ids, "this-week") {
			t.Fatal("open week entered the draw")
		}
		return ids
	}
	forward, reverse := draw(false), draw(true)
	if !slices.Equal(forward, reverse) {
		t.Fatalf("confirmation order and time changed the draw: %v vs %v", forward, reverse)
	}

	t.Run("only eligible item has a finding", func(t *testing.T) {
		f := newSampleFixture(t)
		d := f.confirmed("flagged-only", sampleWeek.AddDate(0, 0, 6))
		auditor := insertEndedRun(t, f.db, f.ids, domain.RunAuditor, d, sampleWeek, nil, nil)
		f.write(func(c command) { f.finding(c, d, auditor, "Existing finding") })
		f.clock.at = sampleWeek.AddDate(0, 0, 7)
		f.sweep()
		rows := f.sampleRows()
		equal(t, "minimum one even with a finding", len(rows), 1)
		equal(t, "flagged item drawn", rows[0].DossierID, d.ID)
	})

	t.Run("weekly cap", func(t *testing.T) {
		f := newSampleFixture(t)
		var ids []domain.ID
		f.write(func(c command) {
			for i := range 400 {
				d := f.insertConfirmed(c, domain.ID(fmt.Sprintf("item-%03d", i)), sampleWeek)
				ids = append(ids, d.ID)
			}
		})
		f.clock.at = sampleWeek.AddDate(0, 0, 7)
		f.sweep()
		rows := f.sampleRows()
		equal(t, "weekly draw for 400", len(rows), 5)
		f.sweep()
		equal(t, "repeat sweep keeps five", len(f.sampleRows()), 5)

		// Seed a sixth sample as if it had been drawn before the cap existed.
		for _, id := range ids {
			if slices.ContainsFunc(rows, func(s domain.BlindSample) bool { return s.DossierID == id }) {
				continue
			}
			f.write(func(c command) {
				s := domain.BlindSample{ID: f.ids.NewID(), WeekKey: rows[0].WeekKey, DossierID: id, State: domain.BlindSampleOpen, SelectedAt: c.at}
				check(t, c.tx.InsertBlindSample(c.ctx, s, c.event(domain.EventBlindSampleSelected, domain.EntityBlindSample, s.ID, &id)))
			})
			break
		}
		f.sweep()
		equal(t, "earlier draw above the cap retains all six", len(f.sampleRows()), 6)
	})
}
