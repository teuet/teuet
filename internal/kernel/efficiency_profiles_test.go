package kernel

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestEfficiencyViewExposesProfiles(t *testing.T) {
	f := newFixture(t)
	now := f.clock.at
	start := now.Add(-14 * time.Minute)
	put(&f.db.tx.dossiers, "build", domain.Dossier{ID: "build", TaskType: "build", ConfirmedAt: &now})
	put(&f.db.tx.dossiers, "review", domain.Dossier{ID: "review", TaskType: "review", ConfirmedAt: &now})
	for i := range 21 {
		model := fmt.Sprintf("model-%02d", i)
		run := scorecardRun(domain.ID(model), "build", "claude", model, "medium", domain.RunSucceeded, start)
		run.Role = domain.RunReviewer
		put(&f.db.tx.runs, run.ID, run)
	}
	reworked := scorecardRun("reworked", "review", "claude", "model-20", "medium", domain.RunFailed, start)
	provenance := domain.RunFromRework
	reworked.Provenance, reworked.Role = &provenance, domain.RunReviewer
	put(&f.db.tx.runs, reworked.ID, reworked)
	old := scorecardRun("old", "build", "claude", "older-model", "medium", domain.RunSucceeded, start.Add(-24*time.Hour))
	put(&f.db.tx.runs, old.ID, old)

	view := unwrap(f.svc.EfficiencyView(t.Context(), domain.TimeRange{From: now.Add(-time.Hour), To: now}))(t)
	if len(view.Profiles) != 20 || view.ProfilesTotal.Total != 21 || !view.ProfilesTotal.HasMore {
		t.Fatalf("profiles = %d of %+v, want 20 of 21", len(view.Profiles), view.ProfilesTotal)
	}
	p := view.Profiles[0]
	if p.Runtime != "claude" || p.Model != "model-20" || p.Effort != "medium" || p.Runs != 2 || len(p.ByWorkType) != 3 {
		t.Fatalf("highest-run profile = %+v", p)
	}
	all, build, review := p.ByWorkType[0], p.ByWorkType[1], p.ByWorkType[2]
	if all.WorkType != "all" || build.WorkType != "build" || review.WorkType != "review" {
		t.Fatalf("work types = %q, %q, %q", all.WorkType, build.WorkType, review.WorkType)
	}
	for _, check := range []struct {
		reading domain.Reading[float64]
		want    float64
	}{
		{all.SuccessRate, 0.5}, {all.ReworkRate, 0.5}, {all.MedianDispatchToConfirmed, 840}, {all.Cost, 1.5},
		{build.SuccessRate, 1}, {build.ReworkRate, 0}, {build.MedianDispatchToConfirmed, 840}, {build.Cost, 1.5},
		{review.SuccessRate, 0}, {review.ReworkRate, 1}, {review.MedianDispatchToConfirmed, 840}, {review.Cost, 1.5},
	} {
		if check.reading.Value == nil || *check.reading.Value != check.want {
			t.Errorf("reading = %+v, want %v", check.reading, check.want)
		}
	}
	if size := gzipSize(t, view); size > goalsPayloadBudgetGzipBytes {
		t.Errorf("efficiency gzip payload = %d, want at most %d bytes", size, goalsPayloadBudgetGzipBytes)
	}
}

func (tx *testTx) Proposals(context.Context, *domain.ProposalState) ([]domain.Proposal, error) {
	return tx.proposals, nil
}

func TestNowViewProjectsLatestPoolProfile(t *testing.T) {
	f := newFleetFixture(t)
	now := f.clock.at
	pool := domain.PoolSnapshot{ID: "pool-1", NodeID: f.node.ID, Runtime: "fake", UpdatedAt: now}
	put(&f.db.tx.pools, pool.ID, pool)
	put(&f.db.tx.dossiers, "build", domain.Dossier{ID: "build", TaskType: "build", ConfirmedAt: &now})
	older := scorecardRun("older", "build", "fake", "older-model", "low", domain.RunFailed, now.Add(-20*time.Minute))
	measured := scorecardRun("measured", "build", "fake", "model", "medium", domain.RunSucceeded, now.Add(-14*time.Minute))
	for _, run := range []domain.Run{older, measured} {
		run.PoolID, run.NodeID = pool.ID, f.node.ID
		put(&f.db.tx.runs, run.ID, run)
	}
	queued := scorecardRun("queued", "build", "fake", "new-model", "high", domain.RunSucceeded, now)
	queued.PoolID, queued.EndedAt, queued.Outcome = pool.ID, nil, nil
	put(&f.db.tx.runs, queued.ID, queued)

	view := unwrap(f.svc.Now(t.Context(), owner.ID))(t)
	got := view.PoolProfiles[pool.ID]
	if got.Model != "model" || got.Effort != "medium" || got.SuccessRate.Value == nil || *got.SuccessRate.Value != 1 ||
		got.MedianDispatchToConfirmed.Value == nil || *got.MedianDispatchToConfirmed.Value != 840 {
		t.Fatalf("pool headline = %+v, want model@medium, 100%% success, 840s median", got)
	}

	queued.NodeID, queued.LeaseEpoch = f.node.ID, 1
	put(&f.db.tx.runs, queued.ID, queued)
	view = unwrap(f.svc.Now(t.Context(), owner.ID))(t)
	if _, ok := view.PoolProfiles[pool.ID]; ok {
		t.Errorf("latest routed profile has no history, got headline %+v", view.PoolProfiles[pool.ID])
	}
}

func addProfileRun(f *fixture, d domain.Dossier, model string, offset time.Duration) domain.Run {
	put(&f.db.tx.dossiers, d.ID, d)
	run := scorecardRun(d.ID+"-"+domain.ID(model), d.ID, "fake", model, "medium", domain.RunSucceeded, f.clock.at.Add(offset))
	run.IntentRev = d.Intent.Rev
	put(&f.db.tx.runs, run.ID, run)
	return run
}

func recordProfileDelivery(f *fixture, run domain.Run, hash domain.Hash, confirm bool) {
	delivery := &domain.Delivery{IntentRev: run.IntentRev, ArtifactSHA256: hash, DeliveredAt: *run.EndedAt}
	changes := unwrap(fieldChange(nil, "delivery", nil, delivery))(f.t)
	f.db.tx.events = append(f.db.tx.events, domain.AuditRow{
		Kind: domain.EventDossierStateChanged, DossierID: run.DossierID, At: *run.EndedAt,
		Detail: domain.EventDetail{ReasonCode: "run_receipt", RelatedIDs: []domain.ID{run.ID}, ArtifactHashes: []domain.Hash{hash}, Changes: changes},
	})
	if confirm {
		at := f.clock.at.Add(-time.Minute)
		f.db.tx.events = append(f.db.tx.events, domain.AuditRow{
			Kind: domain.EventDossierStateChanged, DossierID: run.DossierID, At: at,
			Detail: domain.EventDetail{ReasonCode: "acceptance_satisfied", ArtifactHashes: []domain.Hash{hash}},
		})
		d := f.db.tx.dossiers[*run.DossierID]
		d.State, d.ConfirmedAt, d.Delivery = domain.DossierConfirmed, &at, delivery
		put(&f.db.tx.dossiers, d.ID, d)
		f.db.tx.verdicts = append(f.db.tx.verdicts, domain.Verdict{
			ID: "approval-" + run.ID, DossierID: d.ID, IntentRev: run.IntentRev, ArtifactSHA256: hash, Decision: domain.DecisionApprove, CreatedAt: at,
		})
	}
}

func (f *fixture) completeProfileRun(run domain.Run, model string, deliver bool) {
	run.Model = &model
	put(&f.db.tx.runs, run.ID, run)
	req := RunReceipt{RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded}
	if deliver {
		req = bundleReceipt(f.t, run, model)
	}
	unwrap(f.svc.RecordReceipt(f.t.Context(), actorFor(run), req))(f.t)
}

func TestFirstPassRateCountsRevisions(t *testing.T) {
	for _, tc := range []struct {
		name      string
		wantAlice *float64
		wantBob   *float64
	}{
		{"receipt without delivery", nil, ptr(1.0)},
		{"replaced delivery", ptr(0.0), nil},
		{"open revision", nil, nil},
		{"rejection", ptr(0.0), nil},
		{"check passed on retry", ptr(1.0), nil},
		{"rework run", ptr(0.0), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			if tc.name == "receipt without delivery" || tc.name == "replaced delivery" {
				d := f.create()
				alice := f.start(d, domain.RunWorker)
				bob := f.start(f.dossier(d.ID), domain.RunWorker)
				f.completeProfileRun(alice, "alice", tc.name == "replaced delivery")
				f.completeProfileRun(bob, "bob", true)
				req := verdict(f.review(f.dossier(d.ID)), "approve", domain.DecisionApprove)
				unwrap(f.svc.RecordVerdict(t.Context(), owner, req))(t)
				f.clock.at = f.clock.at.Add(time.Minute)
			} else {
				size := domain.ComplexityS
				d := domain.Dossier{ID: "build", ComplexityTier: &size, Intent: domain.Intent{Rev: 2}}
				alice := addProfileRun(f, d, "alice", -10*time.Minute)
				bob := addProfileRun(f, d, "bob", -5*time.Minute)
				switch tc.name {
				case "open revision":
					recordProfileDelivery(f, alice, domain.Hash(alice.ID), false)
				default:
					if tc.name == "rework run" {
						bob.Provenance = ptr(domain.RunFromRework)
						put(&f.db.tx.runs, bob.ID, bob)
					}
					hash := domain.Hash(alice.ID)
					recordProfileDelivery(f, alice, hash, tc.name != "rejection")
					// Earlier intent evidence for the same artifact never affects the new revision.
					f.db.tx.probes = append(f.db.tx.probes, domain.ProbeResult{
						DossierID: d.ID, IntentRev: 1, DeliverySHA256: hash, Result: domain.VerificationFail, RecordedAt: *alice.EndedAt,
					})
					if tc.name == "rejection" {
						f.db.tx.verdicts = append(f.db.tx.verdicts, domain.Verdict{
							ID: "rejection", DossierID: d.ID, IntentRev: 2, ArtifactSHA256: hash, Decision: domain.DecisionReject, CreatedAt: *alice.EndedAt,
						})
					}
					if tc.name == "check passed on retry" {
						f.db.tx.probes[0].IntentRev = 2
					}
				}
			}
			view := unwrap(f.svc.EfficiencyView(t.Context(), domain.TimeRange{}))(t)
			if len(view.Profiles) != 2 {
				t.Fatalf("profiles = %+v, want alice and bob", view.Profiles)
			}
			for i, want := range []*float64{tc.wantAlice, tc.wantBob} {
				p := view.Profiles[i]
				got := p.ByWorkType[0].SuccessRate
				if !sameOptional(got.Value, want) || (want == nil && got.Unavailable == "") {
					t.Errorf("%s first-pass rate = %+v, want %v", p.Model, got, want)
				}
			}
		})
	}
}

func TestFirstPassRateKeepsFailureAfterGoalEdit(t *testing.T) {
	for _, unchanged := range []bool{false, true} {
		t.Run(fmt.Sprintf("unchanged=%v", unchanged), func(t *testing.T) {
			f := newFixture(t)
			d := domain.Dossier{ID: "build", Intent: domain.Intent{Rev: 1}}
			alice := addProfileRun(f, d, "alice", -11*time.Minute)
			hash := domain.Hash(alice.ID)
			recordProfileDelivery(f, alice, hash, false)
			failedAt := f.clock.at.Add(-8 * time.Minute)
			f.db.tx.events = append(f.db.tx.events,
				domain.AuditRow{Kind: domain.EventDossierStateChanged, DossierID: &d.ID, At: failedAt,
					Detail: domain.EventDetail{ReasonCode: "acceptance_failed", ArtifactHashes: []domain.Hash{hash}}},
				domain.AuditRow{Kind: domain.EventIntentRevised, DossierID: &d.ID, At: failedAt.Add(time.Minute)},
			)
			d.Intent.Rev++
			bob := addProfileRun(f, d, "bob", -5*time.Minute)
			bobHash, bobWant := domain.Hash(bob.ID), ptr(1.0)
			if unchanged {
				bobHash, bobWant = hash, nil
			}
			recordProfileDelivery(f, bob, bobHash, true)
			assertRates := func(view domain.EfficiencyView, want map[string]*float64) {
				t.Helper()
				for _, row := range view.ModelUse {
					if !sameOptional(row.FirstPassRate.Value, want[row.Model]) {
						t.Errorf("%s model use first-pass = %+v, want %v", row.Model, row.FirstPassRate, want[row.Model])
					}
				}
				for _, profile := range view.Profiles {
					rate := profile.ByWorkType[0].SuccessRate
					if !sameOptional(rate.Value, want[profile.Model]) {
						t.Errorf("%s profile first-pass = %+v, want %v", profile.Model, rate, want[profile.Model])
					}
				}
				equal(t, "model use rows", len(view.ModelUse), len(want))
				equal(t, "profiles", len(view.Profiles), len(want))
			}
			assertRates(unwrap(f.svc.EfficiencyView(t.Context(), domain.TimeRange{To: failedAt.Add(-time.Minute)}))(t), map[string]*float64{"alice": nil})
			assertRates(unwrap(f.svc.EfficiencyView(t.Context(), domain.TimeRange{To: failedAt.Add(time.Minute)}))(t), map[string]*float64{"alice": ptr(0.0)})
			assertRates(unwrap(f.svc.EfficiencyView(t.Context(), domain.TimeRange{}))(t), map[string]*float64{"alice": ptr(0.0), "bob": bobWant})
		})
	}
}

func TestProfilesSplitByComplexity(t *testing.T) {
	f := newFixture(t)
	sizes := []domain.ComplexityTier{domain.ComplexityS, domain.ComplexityM, domain.ComplexityL}
	for _, size := range sizes {
		d := domain.Dossier{ID: domain.ID(size), TaskType: "build", ComplexityTier: &size, Intent: domain.Intent{Rev: 1}}
		run := addProfileRun(f, d, "alice", -5*time.Minute)
		recordProfileDelivery(f, run, domain.Hash(run.ID), true)
	}
	view := unwrap(f.svc.EfficiencyView(t.Context(), domain.TimeRange{}))(t)
	if len(view.Profiles) != 1 || len(view.Profiles[0].ByWorkType) != len(sizes) {
		t.Fatalf("profiles = %+v, want one profile with three rows", view.Profiles)
	}
	for i, row := range view.Profiles[0].ByWorkType {
		if !row.Worker || row.Complexity != sizes[i] || row.WorkType != "build" || row.Runs != 1 ||
			!sameOptional(row.SuccessRate.Value, ptr(1.0)) {
			t.Errorf("row %d = %+v, want one confirmed %s revision", i, row, sizes[i])
		}
	}
}

func TestProfileCostShareUsesDeclaredCost(t *testing.T) {
	f := newFixture(t)
	pool := domain.PoolSnapshot{ID: "pool", Runtime: "fake", ModelCapabilities: []domain.ModelCapability{
		{Name: "alice", Cost: ptr(9.0), Efforts: []domain.EffortProfile{{Name: "medium", Cost: ptr(1.0)}}},
		{Name: "bob", Cost: ptr(6.0), Efforts: []domain.EffortProfile{{Name: "medium"}}},
	}}
	put(&f.db.tx.pools, pool.ID, pool)
	for _, model := range []string{"alice", "bob", "unpriced"} {
		addProfileRun(f, domain.Dossier{ID: "build"}, model, -5*time.Minute)
	}
	addProfileRun(f, domain.Dossier{ID: "docs"}, "alice", -5*time.Minute)
	view := unwrap(f.svc.EfficiencyView(t.Context(), domain.TimeRange{}))(t)
	if len(view.Profiles) != 3 {
		t.Fatalf("profiles = %+v, want 3", view.Profiles)
	}
	for i, want := range []*float64{ptr(.25), ptr(.75), nil} {
		p := view.Profiles[i]
		if got := p.DeclaredCostShare; !sameOptional(got.Value, want) || (want == nil && got.Unavailable == "") {
			t.Errorf("%s declared cost share = %+v, want %v", p.Model, got, want)
		}
	}
}

// A run whose effort the pool declares no cost for has the cost of its model.
func TestProfileCostShareFallsBackToModelCost(t *testing.T) {
	f := newFixture(t)
	pool := domain.PoolSnapshot{ID: "pool", Runtime: "fake", ModelCapabilities: []domain.ModelCapability{
		{Name: "alice", Cost: ptr(3.0), Efforts: []domain.EffortProfile{{Name: "high", Cost: ptr(8.0)}}},
		{Name: "bob", Efforts: []domain.EffortProfile{{Name: "medium", Cost: ptr(1.0)}}},
	}}
	put(&f.db.tx.pools, pool.ID, pool)
	for _, model := range []string{"alice", "bob"} {
		addProfileRun(f, domain.Dossier{ID: "build"}, model, -5*time.Minute)
	}
	view := unwrap(f.svc.EfficiencyView(t.Context(), domain.TimeRange{}))(t)
	if len(view.Profiles) != 2 {
		t.Fatalf("profiles = %+v, want 2", view.Profiles)
	}
	for i, want := range []float64{.75, .25} {
		if got := view.Profiles[i].DeclaredCostShare; !sameOptional(got.Value, &want) {
			t.Errorf("%s declared cost share = %+v, want %v", view.Profiles[i].Model, got, want)
		}
	}
}

func TestAttentionSuggestsCheaperProfile(t *testing.T) {
	const m = 1_000_000
	type batch struct {
		model, policy  string
		items          int
		worker, review int64 // tokens of each worker run and of the review after it
		reworks        int
		spoil          func(review *domain.Run)
	}
	// Every review runs on bob, which costs four times as much as alice.
	bob := batch{model: "bob", policy: "policy-v9", items: 20, worker: 2 * m, review: m}
	alice := batch{model: "alice", policy: "policy-v9", items: 20, worker: 2 * m, review: m}
	with := func(b batch, change func(*batch)) batch { change(&b); return b }
	for _, tc := range []struct {
		name    string
		batches []batch
		want    []string // parts of the reminder; none means no reminder
	}{
		{"cheaper items", []batch{alice, bob},
			[]string{"fake/alice@medium for complexity S (median cost $6, 20 items)", "over fake/bob@medium (median cost $12, 20 items)", "estimated", "policy-v9"}},
		{"rework that still costs less", []batch{with(alice, func(b *batch) { b.reworks, b.review = 1, m/2 }), bob},
			[]string{"fake/alice@medium for complexity S (median cost $8, 20 items)"}},
		{"rework and review eat the lower price", []batch{with(alice, func(b *batch) { b.reworks = 2 }), bob},
			[]string{"fake/bob@medium for complexity S (median cost $12, 20 items)", "over fake/alice@medium (median cost $18, 20 items)"}},
		{"too few items", []batch{with(alice, func(b *batch) { b.items = 19 }), bob}, nil},
		{"other policy versions", []batch{with(alice, func(b *batch) { b.policy = "policy-v10" }), bob}, nil},
		{"newest common version decides", []batch{alice, bob,
			with(alice, func(b *batch) { b.policy, b.reworks, b.items = "policy-v10", 2, 21 }), with(bob, func(b *batch) { b.policy = "policy-v10" })},
			[]string{"fake/bob@medium", "(median cost $18, 21 items)", "policy-v10"}},
		{"runs of one item under two versions", []batch{with(alice, func(b *batch) {
			b.spoil = func(r *domain.Run) { r.PolicyPackVer = "policy-v10" }
		}), bob}, nil},
		{"unavailable tokens", []batch{with(alice, func(b *batch) { b.spoil = func(r *domain.Run) { r.Tokens, r.Input = nil, nil } }), bob}, nil},
		{"unavailable cost", []batch{with(alice, func(b *batch) { b.spoil = func(r *domain.Run) { r.Model = ptr("unpriced") } }), bob}, nil},
		{"a review that never started costs nothing", []batch{with(alice, func(b *batch) {
			b.spoil = func(r *domain.Run) { r.Tokens, r.Input, r.LeasedAt = nil, nil, nil }
		}), bob}, []string{"fake/alice@medium for complexity S (median cost $2, 20 items)"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			put(&f.db.tx.pools, "pool", domain.PoolSnapshot{ID: "pool", Runtime: "fake", ModelCapabilities: []domain.ModelCapability{
				{Name: "alice", Cost: ptr(1.0), Price: &domain.ModelPrice{Input: 1}, Efforts: []domain.EffortProfile{{Name: "medium"}}},
				{Name: "bob", Cost: ptr(4.0), Price: &domain.ModelPrice{Input: 4}, Efforts: []domain.EffortProfile{{Name: "medium"}}},
			}})
			size := domain.ComplexityS
			for n, b := range tc.batches {
				for i := range b.items {
					d := domain.Dossier{ID: domain.ID(fmt.Sprintf("item-%d-%d", n, i)), ComplexityTier: &size,
						Intent: domain.Intent{Rev: 1}, CreatedAt: f.clock.at.Add(time.Duration(n-10) * time.Hour)}
					first := addProfileRun(f, d, b.model, -10*time.Minute)
					for round := range b.reworks + 1 {
						worker := first
						worker.Cost, worker.CostBasis = nil, nil
						worker.ID = domain.ID(fmt.Sprintf("%s-%d", first.ID, round))
						worker.Tokens, worker.LeasedAt, worker.PolicyPackVer = ptr(b.worker), &worker.QueuedAt, b.policy
						review := worker
						review.ID, review.Role = worker.ID+"-review", domain.RunReviewer
						worker.Input = worker.Tokens
						review.Model, review.Tokens = ptr("bob"), ptr(b.review)
						review.Input = review.Tokens
						if b.spoil != nil {
							b.spoil(&review)
						}
						put(&f.db.tx.runs, worker.ID, worker)
						put(&f.db.tx.runs, review.ID, review)
						recordProfileDelivery(f, worker, domain.Hash(worker.ID), round == b.reworks)
					}
					delete(f.db.tx.runs, first.ID)
				}
			}
			a := domain.Principal{Kind: domain.PrincipalHuman, ID: "alice"}
			got := unwrap(f.svc.AttentionView(t.Context(), a, a.ID))(t).Reminders
			if len(got) != min(len(tc.want), 1) {
				t.Fatalf("reminders = %v, want parts %q", got, tc.want)
			}
			for _, part := range tc.want {
				if !strings.Contains(got[0], part) {
					t.Errorf("reminder = %q, want %q", got[0], part)
				}
			}
		})
	}
}
