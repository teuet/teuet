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

func recordProfileDelivery(f *fixture, run domain.Run, confirm bool) domain.Hash {
	hash := domain.Hash(run.ID)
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
			DossierID: d.ID, IntentRev: run.IntentRev, ArtifactSHA256: hash, Decision: domain.DecisionApprove, CreatedAt: at,
		})
	}
	return hash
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
		{"failed check", ptr(0.0), nil},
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
					recordProfileDelivery(f, alice, false)
				default:
					if tc.name == "rework run" {
						bob.Provenance = ptr(domain.RunFromRework)
						put(&f.db.tx.runs, bob.ID, bob)
					}
					hash := recordProfileDelivery(f, alice, true)
					// Earlier intent evidence for the same artifact never affects the new revision.
					f.db.tx.probes = append(f.db.tx.probes, domain.ProbeResult{
						DossierID: d.ID, IntentRev: 1, DeliverySHA256: hash, Result: domain.VerificationFail, RecordedAt: *alice.EndedAt,
					})
					if tc.name == "rejection" {
						f.db.tx.verdicts = append(f.db.tx.verdicts, domain.Verdict{
							DossierID: d.ID, IntentRev: 2, ArtifactSHA256: hash, Decision: domain.DecisionReject, CreatedAt: *alice.EndedAt,
						})
					}
					if tc.name == "failed check" {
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

func TestProfilesSplitByComplexity(t *testing.T) {
	f := newFixture(t)
	sizes := []domain.ComplexityTier{domain.ComplexityS, domain.ComplexityM, domain.ComplexityL}
	for _, size := range sizes {
		d := domain.Dossier{ID: domain.ID(size), TaskType: "build", ComplexityTier: &size, Intent: domain.Intent{Rev: 1}}
		run := addProfileRun(f, d, "alice", -5*time.Minute)
		recordProfileDelivery(f, run, true)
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

func TestAttentionSuggestsCheaperProfile(t *testing.T) {
	f := newFixture(t)
	pool := domain.PoolSnapshot{ID: "pool", Runtime: "fake", ModelCapabilities: []domain.ModelCapability{
		{Name: "alice", Cost: ptr(1.0), Efforts: []domain.EffortProfile{{Name: "medium"}}},
		{Name: "bob", Cost: ptr(4.0), Efforts: []domain.EffortProfile{{Name: "medium"}}},
	}}
	put(&f.db.tx.pools, pool.ID, pool)
	a := domain.Principal{Kind: domain.PrincipalHuman, ID: "alice"}
	reminders := func() []string { return unwrap(f.svc.AttentionView(t.Context(), a, a.ID))(t).Reminders }
	size := domain.ComplexityS
	for i := range 40 {
		d := domain.Dossier{ID: domain.ID(fmt.Sprintf("bob-%d", i)), ComplexityTier: &size, Intent: domain.Intent{Rev: 1}}
		if i < 20 {
			addProfileRun(f, d, "alice", -10*time.Minute)
		}
		recordProfileDelivery(f, addProfileRun(f, d, "bob", -5*time.Minute), true)
	}
	if got := reminders(); len(got) != 0 {
		t.Fatalf("receipt-only successes triggered a reminder: %v", got)
	}
	for i := range 20 {
		d := domain.Dossier{ID: domain.ID(fmt.Sprintf("alice-%d", i)), ComplexityTier: &size, Intent: domain.Intent{Rev: 1}}
		recordProfileDelivery(f, addProfileRun(f, d, "alice", -5*time.Minute), true)
		if i == 18 && len(reminders()) != 0 {
			t.Fatal("reminder appeared with only 19 counted revisions")
		}
	}
	got := reminders()
	if len(got) != 1 || !strings.Contains(got[0], "fake/alice@medium for complexity S (100.0% first pass, declared cost 1)") ||
		!strings.Contains(got[0], "fake/bob@medium (100.0% first pass, declared cost 4)") {
		t.Fatalf("reminders = %v, want one comparison of alice and bob", got)
	}
}

func TestModelShareReminder(t *testing.T) {
	f := newFixture(t)
	pool := domain.PoolSnapshot{ID: "pool", Runtime: "fake", ModelCapabilities: []domain.ModelCapability{
		{Name: "alice", Cost: ptr(1.0), Efforts: []domain.EffortProfile{{Name: "medium"}}},
		{Name: "bob", Cost: ptr(4.0), Efforts: []domain.EffortProfile{{Name: "medium"}}},
	}}
	put(&f.db.tx.pools, pool.ID, pool)
	a := domain.Principal{Kind: domain.PrincipalHuman, ID: "alice"}
	reminders := func() []string { return unwrap(f.svc.AttentionView(t.Context(), a, a.ID))(t).Reminders }

	// Split revisions across complexity S and M (10 each = 20 total, <20 per tier) so the
	// per-tier reminder does not fire and only the 7-day >50% runtime token-share rule applies.
	tierFor := func(i int) *domain.ComplexityTier {
		tier := domain.ComplexityS
		if i%2 == 1 {
			tier = domain.ComplexityM
		}
		return &tier
	}
	setTokens := func(runID domain.ID, tok int64) {
		r := f.db.tx.runs[runID]
		r.Tokens = &tok
		f.db.tx.runs[runID] = r
	}

	// Give bob 20 confirmed revisions with 60k tokens each (1.2M tokens in last 7 days).
	for i := range 20 {
		d := domain.Dossier{ID: domain.ID(fmt.Sprintf("bob-share-%d", i)), ComplexityTier: tierFor(i), Intent: domain.Intent{Rev: 1}}
		run := addProfileRun(f, d, "bob", -24*time.Hour)
		setTokens(run.ID, 60_000)
		recordProfileDelivery(f, run, true)
	}

	// Give alice 19 confirmed revisions with 10k tokens each (below 20-revision minimum): no reminder.
	for i := range 19 {
		d := domain.Dossier{ID: domain.ID(fmt.Sprintf("alice-share-%d", i)), ComplexityTier: tierFor(i), Intent: domain.Intent{Rev: 1}}
		run := addProfileRun(f, d, "alice", -24*time.Hour)
		setTokens(run.ID, 10_000)
		recordProfileDelivery(f, run, true)
	}
	if got := reminders(); len(got) != 0 {
		t.Fatalf("reminder appeared with only 19 counted revisions on alice: %v", got)
	}

	// 20th revision for alice: now both have >=20 revisions, bob has 1.2M / 1.4M (~85.7% > 50%)
	// of fake runtime tokens in the last 7 days, and alice has equal first-pass rate at lower cost.
	d20 := domain.Dossier{ID: "alice-share-19", ComplexityTier: tierFor(19), Intent: domain.Intent{Rev: 1}}
	r20 := addProfileRun(f, d20, "alice", -24*time.Hour)
	setTokens(r20.ID, 10_000)
	recordProfileDelivery(f, r20, true)

	got := reminders()
	if len(got) != 1 ||
		!strings.Contains(got[0], "fake/alice@medium (100.0% first pass, declared cost 1)") ||
		!strings.Contains(got[0], "fake/bob@medium") ||
		!strings.Contains(got[0], "fake tokens in 7d") {
		t.Fatalf("reminders = %v, want one 7d token-share reminder comparing alice over bob", got)
	}

	// If bob's 7d share drops to 50% or below (add 1.2M tokens to alice), the reminder clears.
	setTokens(r20.ID, 1_210_000)
	if got := reminders(); len(got) != 0 {
		t.Fatalf("reminder remained when bob dropped below 50%% of 7d runtime tokens: %v", got)
	}
}
