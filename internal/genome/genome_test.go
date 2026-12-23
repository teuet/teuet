package genome

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

var (
	humanActor  = domain.Principal{ID: "human-1", Kind: domain.PrincipalHuman}
	l3Actor     = domain.Principal{ID: "l3-1", Kind: domain.PrincipalL3}
	runActor    = domain.Principal{ID: "run-proposer-1", Kind: domain.PrincipalRun}
	nodeActor   = domain.Principal{ID: "node-1", Kind: domain.PrincipalNode}
	kernelActor = domain.Principal{ID: domain.L0ActorID, Kind: domain.PrincipalKernel}
)

func baseTime() time.Time {
	return time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
}

func ptrTier(t domain.ComplexityTier) *domain.ComplexityTier { return &t }
func ptrModelTier(t domain.ModelTier) *domain.ModelTier      { return &t }
func ptrID(id domain.ID) *domain.ID                          { return &id }
func ptrInt64(v int64) *int64                                { return &v }
func ptrString(s string) *string                             { return &s }
func ptrOutcome(o domain.RunOutcome) *domain.RunOutcome      { return &o }
func ptrTime(t time.Time) *time.Time                         { return &t }

func TestEnsureSeededAndActive(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ledger.db")
	db := openGenomeLedger(t, path)
	mgr := New(&seqIDs{prefix: "ev"})
	t0 := baseTime()

	requireNoError(t, db.Update(ctx, func(tx store.Tx) error {
		if _, err := mgr.Active(ctx, tx, domain.TrackRouterState); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("Active before seed = %v, want ErrNotFound", err)
		}
		if _, err := mgr.Active(ctx, tx, "unknown"); err == nil {
			t.Fatal("Active with invalid track succeeded, want error")
		}

		if err := mgr.EnsureSeeded(ctx, tx, t0); err != nil {
			t.Fatalf("EnsureSeeded: %v", err)
		}
		routerV1, err := mgr.Active(ctx, tx, domain.TrackRouterState)
		if err != nil {
			t.Fatalf("Active router_state: %v", err)
		}
		policyV1, err := mgr.Active(ctx, tx, domain.TrackPolicyPack)
		if err != nil {
			t.Fatalf("Active policy_pack: %v", err)
		}
		if routerV1.Label != "router-v1" || routerV1.Version != 1 || routerV1.ParentVer != nil || !routerV1.Active {
			t.Fatalf("unexpected routerV1: %+v", routerV1)
		}
		if policyV1.Label != "policy-v1" || policyV1.Version != 1 || policyV1.ParentVer != nil || !policyV1.Active {
			t.Fatalf("unexpected policyV1: %+v", policyV1)
		}
		if len(routerV1.SHA256) != 64 || len(policyV1.SHA256) != 64 {
			t.Fatalf("invalid sha256 lengths: router=%d policy=%d", len(routerV1.SHA256), len(policyV1.SHA256))
		}

		var rp domain.RouterStatePayload
		if err := json.Unmarshal([]byte(routerV1.PayloadJSON), &rp); err != nil {
			t.Fatalf("unmarshal routerV1 payload: %v", err)
		}
		if rp.ExplorationShare != DefaultExplorationShare || rp.HalfLifeDays != 14 ||
			rp.MinRunsForAutoRouting != MinRunsForAutoRouting || rp.StepCapPerHour != RouterStepCapPerHour {
			t.Fatalf("unexpected router seed defaults: %+v", rp)
		}

		var pp domain.PolicyPackPayload
		if err := json.Unmarshal([]byte(policyV1.PayloadJSON), &pp); err != nil {
			t.Fatalf("unmarshal policyV1 payload: %v", err)
		}
		if pp.Thresholds.PromotionCooldownDays != 7 || pp.Thresholds.RuleExpiryDays != 30 || pp.Thresholds.AutoParkDays != 7 {
			t.Fatalf("unexpected policy seed thresholds: %+v", pp.Thresholds)
		}
		if pp.BriefTemplates[domain.RunWorker] == "" || pp.BriefTemplates[domain.RunAuditor] == "" {
			t.Fatalf("missing default brief templates: %+v", pp.BriefTemplates)
		}

		return nil
	}))
	requireNoError(t, db.Close())
	db = openGenomeLedger(t, path)
	// Seeding a reopened ledger preserves its initial audit and outbox pair for each track.
	requireNoError(t, db.Update(ctx, func(tx store.Tx) error {
		return mgr.EnsureSeeded(ctx, tx, t0.Add(time.Hour))
	}))
	requireNoError(t, db.View(ctx, func(r store.Reader) error {
		audit, err := r.Audit(ctx, store.AuditFilter{})
		requireNoError(t, err)
		outbox, err := r.Outbox(ctx, 0, 10)
		requireNoError(t, err)
		if len(audit) != 2 || len(outbox) != 2 {
			t.Fatalf("audit/outbox counts = %d/%d, want 2/2", len(audit), len(outbox))
		}
		for i, row := range audit {
			if row.At != t0 || row.EventID != outbox[i].Event.EventID {
				t.Fatalf("seed history differs after reopen: audit=%+v outbox=%+v", row, outbox[i])
			}
		}
		return nil
	}))
}

func TestIsColdStart(t *testing.T) {
	withGenomeTx(t, func(ctx context.Context, tx store.Tx) {
		mgr := New(&seqIDs{prefix: "ev"})
		t0 := baseTime()

		active, until, err := mgr.IsColdStart(ctx, tx, t0)
		if err != nil {
			t.Fatalf("IsColdStart unseeded: %v", err)
		}
		if !active || until != nil {
			t.Fatalf("unseeded IsColdStart = (%v, %v), want (true, nil)", active, until)
		}

		if err := mgr.EnsureSeeded(ctx, tx, t0); err != nil {
			t.Fatalf("EnsureSeeded: %v", err)
		}
		wantUntil := t0.Add(ShadowColdStartWindow)

		cases := []struct {
			name       string
			now        time.Time
			wantActive bool
			wantUntil  *time.Time
		}{
			{"at seed", t0, true, &wantUntil},
			{"just before 14d", t0.Add(ShadowColdStartWindow - time.Second), true, &wantUntil},
			{"at exact 14d", t0.Add(ShadowColdStartWindow), false, nil},
			{"after 14d", t0.Add(20 * 24 * time.Hour), false, nil},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				gotActive, gotUntil, err := mgr.IsColdStart(ctx, tx, tc.now)
				if err != nil {
					t.Fatalf("IsColdStart: %v", err)
				}
				if gotActive != tc.wantActive {
					t.Fatalf("active = %v, want %v", gotActive, tc.wantActive)
				}
				if (gotUntil == nil) != (tc.wantUntil == nil) || (gotUntil != nil && !gotUntil.Equal(*tc.wantUntil)) {
					t.Fatalf("until = %v, want %v", gotUntil, tc.wantUntil)
				}
			})
		}
	})
}

type scoringRouter struct {
	store.Reader
	version domain.GenomeVersion
	policy  *domain.GenomeVersion
}

func (r scoringRouter) ActiveGenome(_ context.Context, track domain.GenomeTrack) (domain.GenomeVersion, error) {
	if track == domain.TrackPolicyPack && r.policy != nil {
		return *r.policy, nil
	}
	if track != r.version.Track {
		return domain.GenomeVersion{}, store.ErrNotFound
	}
	return r.version, nil
}

func routerForScoring(t *testing.T, label string, payload domain.RouterStatePayload) scoringRouter {
	t.Helper()
	raw, err := marshalJSON(payload)
	requireNoError(t, err)
	policy := defaultPolicyPackPayload()
	on := true
	policy.Autonomy.LearnedRouting = &on
	policyRaw, err := marshalJSON(policy)
	requireNoError(t, err)
	return scoringRouter{
		version: domain.GenomeVersion{Track: domain.TrackRouterState, Label: label, PayloadJSON: raw},
		policy:  &domain.GenomeVersion{Track: domain.TrackPolicyPack, Label: "policy-v1", PayloadJSON: policyRaw},
	}
}

func setLearnedRouting(t *testing.T, ctx context.Context, mgr Manager, tx store.Tx, enabled bool, at time.Time) {
	t.Helper()
	_, autonomy, err := ReadAutonomyPolicy(ctx, tx, "")
	requireNoError(t, err)
	autonomy.LearnedRouting = &enabled
	_, err = mgr.PromotePolicyPack(ctx, tx, humanActor, PromotePolicyRequest{
		Layer: domain.LayerPolicy, LadderRung: domain.LadderProbe, Diff: domain.PolicyDiff{Autonomy: &autonomy},
	}, at)
	requireNoError(t, err)
}

func TestScoreArmsStaticWarmupAndCrossVendor(t *testing.T) {
	ctx := t.Context()
	r := routerForScoring(t, "router-v1", defaultRouterStatePayload())
	mgr := New(nil)
	t0 := baseTime()

	// Empty candidates.
	empty, err := mgr.ScoreArms(ctx, r, ScoreRequest{Now: t0})
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty ScoreArms = (%v, %v), want empty nil", empty, err)
	}

	candidates := []ArmCandidate{
		{NodeID: "n1", PoolID: "p-low", Runtime: "codex", Model: "gpt-mini", Tier: domain.TierLow},
		{NodeID: "n1", PoolID: "p-mid", Runtime: "codex", Model: "gpt-mid", Tier: domain.TierMid},
		{NodeID: "n1", PoolID: "p-high", Runtime: "claude", Model: "claude-high", Tier: domain.TierHigh},
		{NodeID: "n1", PoolID: "p-strong", Runtime: "claude", Model: "claude-opus", Tier: domain.TierStrong},
	}
	dossier := domain.Dossier{
		ID:             "dos-1",
		Intent:         domain.Intent{Rev: 1},
		ComplexityTier: ptrTier(domain.ComplexityM),
		TaskType:       "feature",
		Tags:           []string{"go", "sqlite"},
	}

	// Below 30 runs every arm of a worker scores the same: dispatch ranks by tier and cost.
	scored, err := mgr.ScoreArms(ctx, r, ScoreRequest{Dossier: dossier, Role: domain.RunWorker, RunID: "run-1", Candidates: candidates, Now: t0})
	if err != nil {
		t.Fatalf("ScoreArms static: %v", err)
	}
	for _, arm := range scored {
		if !arm.StaticUsed || arm.Explored || arm.Score != 1 {
			t.Fatalf("expected static fallback, got %+v", arm)
		}
	}

	// A learned pair weight orders the runtimes that may review.
	learned := defaultRouterStatePayload()
	learned.ReviewerWeights = []domain.ReviewerWeight{{WorkerRuntime: "codex", ReviewerRuntime: "claude", Weight: 0.7}}
	scored, err = mgr.ScoreArms(ctx, routerForScoring(t, "router-v1", learned), ScoreRequest{
		Dossier: dossier, Role: domain.RunReviewer, RunID: "run-2", WorkerRuntime: "codex", Candidates: candidates, Now: t0,
	})
	if err != nil {
		t.Fatalf("ScoreArms reviewer: %v", err)
	}
	for _, arm := range scored {
		if want := map[string]float64{"codex": 1, "claude": 0.7}[arm.Candidate.Runtime]; arm.Score != want {
			t.Fatalf("reviewer score of %s = %v, want %v", arm.Candidate.Runtime, arm.Score, want)
		}
	}
}

// bestArm is the arm dispatch prefers when nothing but the score differs.
func bestArm(scored []ScoredArm) ScoredArm {
	return slices.MinFunc(scored, func(a, b ScoredArm) int {
		if a.Explored != b.Explored {
			if a.Explored {
				return -1
			}
			return 1
		}
		return cmp.Compare(b.Score, a.Score)
	})
}

func TestScoreArmsThompsonDeterminismExplorationAndDecay(t *testing.T) {
	ctx := t.Context()
	mgr := New(nil)
	t0 := baseTime()

	dossier := domain.Dossier{
		ID:             "dos-bandit",
		Intent:         domain.Intent{Rev: 2},
		ComplexityTier: ptrTier(domain.ComplexityM),
		TaskType:       "bugfix",
		Tags:           []string{"Go", "sql"},
	}
	bucket := contextBucket(dossier, domain.RunWorker)
	candidates := []ArmCandidate{
		{NodeID: "n1", PoolID: "p-strong", Runtime: "claude", Model: "sonnet", Tier: domain.TierMid},
		{NodeID: "n2", PoolID: "p-weak", Runtime: "codex", Model: "gpt-mid", Tier: domain.TierMid},
	}

	seedRouter := func(t *testing.T, expShare float64, arms []domain.RouterArmState) scoringRouter {
		t.Helper()
		p := defaultRouterStatePayload()
		p.ExplorationShare = expShare
		p.Arms = arms
		return routerForScoring(t, "router-v2", p)
	}

	// 1. Determinism regardless of candidate input order + strong arm dominance.
	r := seedRouter(t, 0.05, []domain.RouterArmState{
		{Runtime: "claude", Model: "sonnet", Bucket: bucket, Alpha: 50, Beta: 2, Runs: 25, Weight: 0.90, LastUpdatedAt: t0},
		{Runtime: "codex", Model: "gpt-mid", Bucket: bucket, Alpha: 2, Beta: 50, Runs: 25, Weight: 0.10, LastUpdatedAt: t0},
	})
	revOrder := []ArmCandidate{candidates[1], candidates[0]}
	a, err := mgr.ScoreArms(ctx, r, ScoreRequest{Dossier: dossier, Role: domain.RunWorker, RunID: "run-1", Candidates: candidates, Now: t0})
	if err != nil {
		t.Fatalf("ScoreArms a: %v", err)
	}
	b, err := mgr.ScoreArms(ctx, r, ScoreRequest{Dossier: dossier, Role: domain.RunWorker, RunID: "run-1", Candidates: revOrder, Now: t0})
	if err != nil {
		t.Fatalf("ScoreArms b: %v", err)
	}
	if len(a) != 2 || a[0].StaticUsed || a[0].Candidate != b[0].Candidate || a[0].Score != b[0].Score || a[1].Score != b[1].Score {
		t.Fatalf("ScoreArms not deterministic across input permutations:\n a=%+v\n b=%+v", a, b)
	}

	// 2. Exploration rate obeys bounds [5%, 10%], even if payload has out-of-bounds value.
	expCases := []struct {
		name   string
		share  float64
		minPct float64
		maxPct float64
	}{
		{"default 5%", 0.05, 0.025, 0.08},
		{"upper 10%", 0.10, 0.07, 0.13},
		{"clamped low 0%", 0.00, 0.025, 0.08},
		{"clamped high 50%", 0.50, 0.07, 0.13},
	}
	for _, tc := range expCases {
		t.Run(tc.name, func(t *testing.T) {
			r := seedRouter(t, tc.share, []domain.RouterArmState{
				{Runtime: "claude", Model: "sonnet", Bucket: bucket, Alpha: 50, Beta: 2, Runs: 20, Weight: 0.9, LastUpdatedAt: t0},
				{Runtime: "codex", Model: "gpt-mid", Bucket: bucket, Alpha: 2, Beta: 50, Runs: 20, Weight: 0.1, LastUpdatedAt: t0},
			})
			explored := 0
			strongWins := 0
			const trials = 1000
			for i := range trials {
				runID := domain.ID(fmt.Sprintf("dos-trial-%04d", i))
				res, err := mgr.ScoreArms(ctx, r, ScoreRequest{Dossier: dossier, Role: domain.RunWorker, RunID: runID, Candidates: candidates, Now: t0})
				if err != nil {
					t.Fatalf("ScoreArms trial %d: %v", i, err)
				}
				if best := bestArm(res); best.Explored {
					explored++
				} else if best.Candidate.Runtime == "claude" {
					strongWins++
				}
			}
			rate := float64(explored) / float64(trials)
			if rate < tc.minPct || rate > tc.maxPct {
				t.Fatalf("exploration rate = %.3f, want in [%.3f, %.3f]", rate, tc.minPct, tc.maxPct)
			}
			nonExplored := trials - explored
			if float64(strongWins)/float64(nonExplored) < 0.99 {
				t.Fatalf("strong arm won %d/%d non-explored trials, want >=99%%", strongWins, nonExplored)
			}
		})
	}

	// 3. 14-day half-life decay formula & effect.
	arm := domain.RouterArmState{Alpha: 21, Beta: 11, Runs: 30, LastUpdatedAt: t0}
	a14, b14 := decayedBeta(arm, t0.Add(CapabilityHalfLife), CapabilityHalfLife)
	if math.Abs(a14-11.0) > 1e-9 || math.Abs(b14-6.0) > 1e-9 {
		t.Fatalf("14d decayed Beta = (%.6f, %.6f), want (11, 6)", a14, b14)
	}
	// Very old arm loses dominance to a fresh strong arm.
	r = seedRouter(t, 0.05, []domain.RouterArmState{
		{Runtime: "claude", Model: "sonnet", Bucket: bucket, Alpha: 50, Beta: 2, Runs: 25, Weight: 0, LastUpdatedAt: t0.Add(-200 * 24 * time.Hour)},
		{Runtime: "codex", Model: "gpt-mid", Bucket: bucket, Alpha: 40, Beta: 2, Runs: 25, Weight: 0, LastUpdatedAt: t0},
	})
	freshWins := 0
	for i := range 200 {
		runID := domain.ID(fmt.Sprintf("dos-decay-%03d", i))
		res, err := mgr.ScoreArms(ctx, r, ScoreRequest{Dossier: dossier, Role: domain.RunWorker, RunID: runID, Candidates: candidates, Now: t0})
		if err != nil {
			t.Fatalf("ScoreArms decay: %v", err)
		}
		if best := bestArm(res); !best.Explored && best.Candidate.Runtime == "codex" {
			freshWins++
		}
	}
	if freshWins < 150 {
		t.Fatalf("fresh arm won %d/200 trials against 200d-stale arm, want >=150", freshWins)
	}
}

// The draw belongs to the run: every node that asks for it sees the same exploration, even if
// the router learned something in between.
func TestExplorationIsFixedForARun(t *testing.T) {
	dossier := domain.Dossier{ID: "dos-1", Intent: domain.Intent{Rev: 1}}
	bucket := contextBucket(dossier, domain.RunWorker)
	candidates := []ArmCandidate{{NodeID: "alice", Runtime: "codex", Tier: domain.TierMid}, {NodeID: "bob", Runtime: "claude", Tier: domain.TierMid}}
	explored := func(run domain.ID, router string, alpha float64) string {
		payload := defaultRouterStatePayload()
		payload.Arms = []domain.RouterArmState{{Runtime: "codex", Bucket: bucket, Alpha: alpha, Beta: 2, Runs: 40, LastUpdatedAt: baseTime()}}
		scored, err := New(nil).ScoreArms(t.Context(), routerForScoring(t, router, payload), ScoreRequest{
			Dossier: dossier, Role: domain.RunWorker, RunID: run, Candidates: candidates, Now: baseTime(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if best := bestArm(scored); best.Explored {
			return best.Candidate.Runtime
		}
		return ""
	}
	picks := map[string]int{}
	for i := range 300 {
		run := domain.ID(fmt.Sprintf("run-%03d", i))
		pick := explored(run, "router-v1", 5)
		if again := explored(run, "router-v2", 50); again != pick {
			t.Fatalf("%s explores %q, then %q", run, pick, again)
		}
		picks[pick]++
	}
	if picks["codex"] == 0 || picks["claude"] == 0 || picks[""] < 250 {
		t.Fatalf("exploration picks = %v", picks)
	}
}

func TestUpdateRouterStateColdStartAndStepCap(t *testing.T) {
	withGenomeTx(t, func(ctx context.Context, tx store.Tx) {
		mgr := New(&seqIDs{prefix: "ev"})
		t0 := baseTime()
		if err := mgr.EnsureSeeded(ctx, tx, t0); err != nil {
			t.Fatalf("EnsureSeeded: %v", err)
		}
		setLearnedRouting(t, ctx, mgr, tx, true, t0)

		dossier := genomeDossier("dos-upd", seedKeyResult(t, tx, t0), t0)
		dossier.ComplexityTier = ptrTier(domain.ComplexityS)
		dossier.TaskType = "fix"
		dossier.Tags = []string{"go"}
		insertGenomeDossier(t, tx, dossier)
		run := domain.Run{
			ID:      "run-1",
			Role:    domain.RunWorker,
			Runtime: "claude",
			Model:   ptrString("sonnet"),
		}

		// Many observations during the shadow window leave one live version.
		for i := range MinRunsForAutoRouting {
			run.ID = domain.ID(fmt.Sprintf("shadow-run-%d", i))
			gv, applied, err := mgr.UpdateRouterState(ctx, tx, RouterUpdateInput{
				Run: run, Dossier: dossier, FirstPassOK: true, NormalizedCost: 0.2, Now: t0.Add(time.Duration(i) * time.Minute),
			})
			requireNoError(t, err)
			if applied || gv.Version != 1 {
				t.Fatalf("cold start applied observation %d: %+v", i, gv)
			}
		}
		versions, err := tx.GenomeVersions(ctx, domain.TrackRouterState)
		requireNoError(t, err)
		if len(versions) != 1 || !versions[0].Active {
			t.Fatalf("cold start wrote extra versions: %+v", versions)
		}
		until := t0.Add(ShadowColdStartWindow)
		_, err = mgr.CheckRouterRegression(ctx, tx, until.Add(-time.Microsecond))
		requireNoError(t, err)
		active, err := mgr.Active(ctx, tx, domain.TrackRouterState)
		requireNoError(t, err)
		if active.Version != 1 {
			t.Fatalf("shadow published before the cutoff: %+v", active)
		}
		for range 2 {
			_, err = mgr.CheckRouterRegression(ctx, tx, until)
			requireNoError(t, err)
		}
		active, err = mgr.Active(ctx, tx, domain.TrackRouterState)
		requireNoError(t, err)
		payload, err := decodeRouterPayload(active)
		requireNoError(t, err)
		if active.Version != 2 || active.ParentVer == nil || *active.ParentVer != 1 ||
			len(payload.Arms) != 1 || payload.Arms[0].Runs != MinRunsForAutoRouting {
			t.Fatalf("expected one publication with all observations: %+v, %+v", active, payload.Arms)
		}

		// Past cold start the next observation applies online to the published state.
		tLive := t0.Add(15 * 24 * time.Hour)
		gvLive, appliedLive, err := mgr.UpdateRouterState(ctx, tx, RouterUpdateInput{
			Run: run, Dossier: dossier, FirstPassOK: true, NormalizedCost: 0.0, Now: tLive,
		})
		if err != nil {
			t.Fatalf("UpdateRouterState post-cold-start: %v", err)
		}
		if !appliedLive || !gvLive.Active || gvLive.ParentVer == nil || *gvLive.ParentVer != 2 {
			t.Fatalf("post-cold-start = (ver=%d, active=%v, applied=%v, parent=%v), want active with parent=2",
				gvLive.Version, gvLive.Active, appliedLive, gvLive.ParentVer)
		}

		var startPayload domain.RouterStatePayload
		if err := json.Unmarshal([]byte(gvLive.PayloadJSON), &startPayload); err != nil {
			t.Fatalf("decode live payload: %v", err)
		}
		if startPayload.Arms[0].Runs != MinRunsForAutoRouting+1 {
			t.Fatalf("live runs = %d, want %d", startPayload.Arms[0].Runs, MinRunsForAutoRouting+1)
		}
		startWeight := startPayload.Arms[0].Weight

		// Rapid updates: 60 updates 1 minute apart over 1 hour MUST stay within <=10% relative change.
		curTime := tLive
		var lastGV domain.GenomeVersion
		for i := 1; i <= 60; i++ {
			curTime = tLive.Add(time.Duration(i) * time.Minute)
			var applied bool
			lastGV, applied, err = mgr.UpdateRouterState(ctx, tx, RouterUpdateInput{
				Run:            domain.Run{ID: domain.ID(fmt.Sprintf("run-r-%d", i)), Role: domain.RunWorker, Runtime: "claude", Model: ptrString("sonnet")},
				Dossier:        dossier,
				FirstPassOK:    true,
				NormalizedCost: 0.0,
				Now:            curTime,
			})
			if err != nil || !applied {
				t.Fatalf("rapid update %d: applied=%v err=%v", i, applied, err)
			}
		}
		var endPayload domain.RouterStatePayload
		if err := json.Unmarshal([]byte(lastGV.PayloadJSON), &endPayload); err != nil {
			t.Fatalf("decode end payload: %v", err)
		}
		endWeight := endPayload.Arms[0].Weight
		relChange := (endWeight - startWeight) / startWeight
		if relChange > RouterStepCapPerHour+1e-9 || relChange <= 0 {
			t.Fatalf("1h cumulative relative weight change = %.6f (start=%.6f end=%.6f), want in (0, %.2f]",
				relChange, startWeight, endWeight, RouterStepCapPerHour)
		}

		// Single update 24h later STILL respects <=10% per-update cap.
		gvLater, _, err := mgr.UpdateRouterState(ctx, tx, RouterUpdateInput{
			Run:            domain.Run{ID: "run-24h", Role: domain.RunWorker, Runtime: "claude", Model: ptrString("sonnet")},
			Dossier:        dossier,
			FirstPassOK:    false,
			NormalizedCost: 0.0,
			Now:            curTime.Add(24 * time.Hour),
		})
		if err != nil {
			t.Fatalf("UpdateRouterState +24h: %v", err)
		}
		var laterPayload domain.RouterStatePayload
		_ = json.Unmarshal([]byte(gvLater.PayloadJSON), &laterPayload)
		dropRel := math.Abs(laterPayload.Arms[0].Weight-endWeight) / endWeight
		if dropRel > RouterStepCapPerHour+1e-9 {
			t.Fatalf("24h single-update relative drop = %.6f, want <= %.2f", dropRel, RouterStepCapPerHour)
		}
	})
}

// TestUpdateRouterStateOverflowEvidenceAndNarrowPromotion covers SPEC §6.7: a step-cap-clamped
// weight update surfaces requested-vs-applied evidence on the router.updated event, and a
// human-approved narrow RouterWeightAdjustment promotion sets exactly that arm's weight
// without disturbing any other router_state field.
func TestUpdateRouterStateOverflowEvidenceAndNarrowPromotion(t *testing.T) {
	withGenomeTx(t, func(ctx context.Context, tx store.Tx) {
		mgr := New(&seqIDs{prefix: "ov"})
		t0 := baseTime()
		requireNoError(t, mgr.EnsureSeeded(ctx, tx, t0))
		setLearnedRouting(t, ctx, mgr, tx, true, t0)

		dossier := genomeDossier("dos-overflow", seedKeyResult(t, tx, t0), t0)
		insertGenomeDossier(t, tx, dossier)
		bucket := contextBucket(dossier, domain.RunWorker)

		for i := range MinRunsForAutoRouting {
			_, applied, err := mgr.UpdateRouterState(ctx, tx, RouterUpdateInput{
				Run:     domain.Run{ID: domain.ID(fmt.Sprintf("shadow-run-%d", i)), Role: domain.RunWorker, Runtime: "claude", Model: ptrString("sonnet")},
				Dossier: dossier, FirstPassOK: true, Now: t0.Add(time.Duration(i) * time.Minute),
			})
			requireNoError(t, err)
			if applied {
				t.Fatalf("observation %d applied during cold start", i)
			}
		}
		until := t0.Add(ShadowColdStartWindow)
		for range 2 {
			_, err := mgr.CheckRouterRegression(ctx, tx, until)
			requireNoError(t, err)
		}

		// The first live update after a long gap asks for a large jump; the step cap
		// clamps it, and the clamp is recorded as requested-vs-applied overflow evidence.
		tLive := t0.Add(15 * 24 * time.Hour)
		gvLive, applied, err := mgr.UpdateRouterState(ctx, tx, RouterUpdateInput{
			Run:     domain.Run{ID: "run-live", Role: domain.RunWorker, Runtime: "claude", Model: ptrString("sonnet")},
			Dossier: dossier, FirstPassOK: true, Now: tLive,
		})
		requireNoError(t, err)
		if !applied {
			t.Fatalf("live update was not applied")
		}
		var livePayload domain.RouterStatePayload
		requireNoError(t, json.Unmarshal([]byte(gvLive.PayloadJSON), &livePayload))
		appliedWeight := livePayload.Arms[0].Weight

		events, err := tx.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventRouterUpdated}})
		requireNoError(t, err)
		var overflow RouterOverflowEvidence
		found := false
		for _, ev := range events {
			if ovs, ok := DecodeRouterOverflows(ev); ok {
				overflow, found = ovs[0], true
			}
		}
		if !found {
			t.Fatalf("expected router_overflow evidence on a router.updated event after the long gap")
		}
		if overflow.Requested <= overflow.Applied {
			t.Fatalf("overflow requested=%.4f should exceed applied=%.4f", overflow.Requested, overflow.Applied)
		}
		if math.Abs(overflow.Applied-appliedWeight) > 1e-9 {
			t.Fatalf("overflow applied=%.4f does not match published weight=%.4f", overflow.Applied, appliedWeight)
		}
		wantKey := fmt.Sprintf("arm:%s|claude|sonnet", bucket)
		if overflow.PatternKey != wantKey {
			t.Fatalf("overflow pattern key = %q, want %q", overflow.PatternKey, wantKey)
		}

		// A human-approved narrow adjustment sets exactly this arm's weight to the
		// requested value and leaves every other router_state field untouched.
		req := PromotePolicyRequest{
			Layer: domain.LayerRouting, LadderRung: domain.LadderRouting, SkipJustification: "router overflow correction",
			Diff: domain.PolicyDiff{RouterWeightAdjustments: []domain.RouterWeightAdjustment{
				{Bucket: bucket, Runtime: "claude", Model: "sonnet", Weight: overflow.Requested},
			}},
		}
		_, err = mgr.PromotePolicyPack(ctx, tx, humanActor, req, tLive.Add(time.Hour))
		requireNoError(t, err)

		promotedGV, err := mgr.Active(ctx, tx, domain.TrackRouterState)
		requireNoError(t, err)
		var promoted domain.RouterStatePayload
		requireNoError(t, json.Unmarshal([]byte(promotedGV.PayloadJSON), &promoted))
		if len(promoted.Arms) != 1 || math.Abs(promoted.Arms[0].Weight-overflow.Requested) > 1e-9 {
			t.Fatalf("promoted arm = %+v, want weight %.4f", promoted.Arms, overflow.Requested)
		}
		if promoted.ExplorationShare != livePayload.ExplorationShare || promoted.HalfLifeDays != livePayload.HalfLifeDays ||
			promoted.MinRunsForAutoRouting != livePayload.MinRunsForAutoRouting || promoted.StepCapPerHour != livePayload.StepCapPerHour {
			t.Fatalf("narrow adjustment must not disturb unrelated router_state fields: %+v", promoted)
		}
		if promoted.Arms[0].Runs != livePayload.Arms[0].Runs || promoted.Arms[0].Alpha != livePayload.Arms[0].Alpha {
			t.Fatalf("narrow adjustment must preserve the arm's learned posterior: %+v", promoted.Arms[0])
		}
	})
}

func TestCheckRouterRegression(t *testing.T) {
	t0 := baseTime()
	now := t0.Add(20 * 24 * time.Hour)
	cases := []struct {
		name                         string
		activeRuns                   int
		baseFailures, activeFailures int
		irrelevantRuns, defects      bool
		systemScope, wantRollback    bool
	}{
		{name: "fewer than 10 live runs in window", activeRuns: 9, baseFailures: 1, activeFailures: 9, irrelevantRuns: true},
		{name: "exact 2x boundary", activeRuns: 10, baseFailures: 1, activeFailures: 2},
		{name: "first-pass failure", activeRuns: 10, baseFailures: 1, activeFailures: 3, wantRollback: true},
		{name: "escaped defects", activeRuns: 10, defects: true, wantRollback: true},
		{name: "system-scoped runs route alert to team", activeRuns: 10, activeFailures: 5, systemScope: true, wantRollback: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withGenomeTx(t, func(ctx context.Context, tx store.Tx) {
				mgr := New(&seqIDs{prefix: "ev"})
				requireNoError(t, mgr.EnsureSeeded(ctx, tx, t0))
				setLearnedRouting(t, ctx, mgr, tx, true, t0)
				v1, err := mgr.Active(ctx, tx, domain.TrackRouterState)
				requireNoError(t, err)
				v2, applied, err := mgr.UpdateRouterState(ctx, tx, RouterUpdateInput{
					Run:         domain.Run{ID: "run-seed", Role: domain.RunWorker, Runtime: "claude", Model: ptrString("sonnet")},
					Dossier:     domain.Dossier{Intent: domain.Intent{Rev: 1}},
					FirstPassOK: true, Now: t0.Add(15 * 24 * time.Hour),
				})
				if err != nil || !applied {
					t.Fatalf("create v2: applied=%v err=%v", applied, err)
				}

				owner := humanActor.ID
				var krID domain.ID
				var deliveryHash domain.Hash
				if !tc.systemScope {
					krID = seedKeyResult(t, tx, t0)
					deliveryHash = seedConfirmedDossierEvidence(t, tx, t0)
				} else {
					owner = "team"
				}
				addRuns := func(prefix, version string, count, failures int, endedAt time.Time, shadow *domain.ID) []domain.ID {
					var dossiers []domain.ID
					for i := range count {
						r := domain.Run{
							ID: domain.ID(fmt.Sprintf("run-%s-%02d", prefix, i)), Role: domain.RunCoordinator, Runtime: "claude",
							NodeID: nodeActor.ID, LeaseEpoch: 1, RouterStateVer: version, PolicyPackVer: "policy-v1",
							StartedAt: endedAt.Add(-time.Minute), EndedAt: &endedAt,
							Outcome: ptrOutcome(domain.RunSucceeded),
						}
						if !tc.systemScope {
							dossierID := domain.ID(fmt.Sprintf("dos-%s-%02d", prefix, i))
							d := genomeDossier(dossierID, krID, t0)
							basis := domain.ConfirmHuman
							d.State, d.LastEventAt = domain.DossierConfirmed, endedAt
							d.Delivery = &domain.Delivery{ArtifactSHA256: deliveryHash, IntentRev: d.Intent.Rev, DeliveredAt: endedAt}
							d.ConfirmedAt, d.ConfirmBasis = &endedAt, &basis
							insertGenomeDossier(t, tx, d)
							dossiers = append(dossiers, dossierID)
							r.Role, r.DossierID, r.IntentRev = domain.RunWorker, &dossierID, 1
						}
						if i < failures {
							r.Outcome = ptrOutcome(domain.RunFailed)
						}
						if shadow != nil {
							r.ShadowProposalID = shadow
							r.TriggerKind = "shadow"
						}
						requireNoError(t, tx.InsertRun(ctx, r, fixtureEvent(domain.EventRunCompleted, domain.EntityRun, r.ID, endedAt)))
					}
					return dossiers
				}

				baseline := addRuns("base", v1.Label, 10, tc.baseFailures, now.Add(-10*24*time.Hour), nil)
				current := addRuns("cur", v2.Label, tc.activeRuns, tc.activeFailures, now.Add(-time.Hour), nil)
				if tc.irrelevantRuns {
					addRuns("old", v2.Label, 5, 5, now.Add(-8*24*time.Hour), nil)
					proposal := domain.Proposal{
						ID: "prop-shadow", Track: domain.TrackPolicyPack, Layer: domain.LayerPolicy, LadderRung: domain.LadderProbe,
						Title: "Shadow policy", CreatedBy: humanActor, State: domain.ProposalShadowing,
						CreatedAt: t0, UpdatedAt: t0, ExpiresAt: now.Add(time.Hour),
					}
					requireNoError(t, tx.InsertProposal(ctx, proposal, fixtureEvent(domain.EventProposalCreated, domain.EntityProposal, proposal.ID, t0)))
					addRuns("shd", v2.Label, 5, 5, now.Add(-time.Hour), &proposal.ID)
				}
				if tc.defects {
					report := func(id domain.ID, at time.Time) {
						e := fixtureEvent(domain.EventDefectReported, domain.EntityDossier, id, at)
						e.DossierID = &id
						requireNoError(t, tx.AppendEvent(ctx, e))
					}
					report(baseline[0], now.Add(-9*24*time.Hour))
					for _, id := range current[:3] {
						report(id, now.Add(-30*time.Minute))
					}
				}

				rb, err := mgr.CheckRouterRegression(ctx, tx, now)
				requireNoError(t, err)
				if !tc.wantRollback {
					if rb != nil {
						t.Fatalf("unexpected rollback: %+v", rb)
					}
					return
				}
				if rb == nil || rb.Version != 3 || rb.RolledBackFrom == nil || *rb.RolledBackFrom != 2 || rb.PayloadJSON != v1.PayloadJSON {
					t.Fatalf("unexpected rollback version: %+v", rb)
				}
				open := domain.AlertOpen
				alerts, err := tx.Alerts(ctx, &open)
				requireNoError(t, err)
				if len(alerts) != 1 || alerts[0].Kind != domain.AlertFailover || alerts[0].Addressee != owner || !slices.Equal(alerts[0].DossierIDs, current) {
					t.Fatalf("unexpected alerts after auto-rollback: %+v", alerts)
				}
				rbAgain, err := mgr.CheckRouterRegression(ctx, tx, now.Add(time.Minute))
				if err != nil || rbAgain != nil {
					t.Fatalf("second CheckRouterRegression = (%+v, %v), want (nil, nil)", rbAgain, err)
				}
			})
		})
	}
}

func TestValidateForbiddenZone(t *testing.T) {
	mgr := New(&seqIDs{prefix: "ev"})
	nonHumans := []domain.Principal{l3Actor, runActor, nodeActor, kernelActor}

	for _, target := range domain.ForbiddenZoneTargets {
		for _, field := range []string{target, strings.ToUpper(target), target + ".subkey", target + ":1", target + "/x"} {
			diff := domain.PolicyDiff{TargetFields: []string{field}}
			for _, actor := range nonHumans {
				err := mgr.ValidateForbiddenZone(actor, diff)
				if !errors.Is(err, ErrForbiddenZone) {
					t.Fatalf("actor=%s field=%q err=%v, want ErrForbiddenZone", actor.Kind, field, err)
				}
			}
			if err := mgr.ValidateForbiddenZone(humanActor, diff); err != nil {
				t.Fatalf("human actor rejected for %q: %v", field, err)
			}
		}
	}

	if err := mgr.ValidateForbiddenZone(runActor, domain.PolicyDiff{TargetFields: []string{"anti_patterns", "brief_templates.worker"}}); err != nil {
		t.Fatalf("non-forbidden target rejected: %v", err)
	}
}

func TestValidatePolicyDiffLadderAndRuleCap(t *testing.T) {
	mgr := New(&seqIDs{prefix: "ev"})
	cur := defaultPolicyPackPayload()
	for i := 1; i <= MaxGlobalRules; i++ {
		cur.GlobalRules = append(cur.GlobalRules, domain.GlobalRule{
			ID:      domain.ID(fmt.Sprintf("rule-%02d", i)),
			Text:    fmt.Sprintf("Existing rule %d", i),
			AddedAt: baseTime(),
		})
	}

	cases := []struct {
		name    string
		actor   domain.Principal
		req     PromotePolicyRequest
		wantErr error
		anyErr  bool
		wantLen int
	}{
		{
			name:  "rung 1 verifier needs no skip justification",
			actor: humanActor,
			req: PromotePolicyRequest{
				Layer:      domain.LayerPolicy,
				LadderRung: domain.LadderProbe,
				Diff: domain.PolicyDiff{
					AddVerifierScripts: []domain.VerifierScript{{ID: "vs-1", Name: "go-vet", Tags: []string{"Go"}, Spec: "go vet ./..."}},
				},
			},
			wantLen: MaxGlobalRules,
		},
		{
			name:  "rung 3 without skip justification rejected",
			actor: humanActor,
			req: PromotePolicyRequest{
				Layer:      domain.LayerPolicy,
				LadderRung: domain.LadderAntiPattern,
				Diff: domain.PolicyDiff{
					AddAntiPatterns: []domain.AntiPattern{{ID: "ap-1", Tags: []string{"go"}, Text: "Avoid global mutable state"}},
				},
			},
			anyErr: true,
		},
		{
			name:  "rung 3 anti-pattern without tags rejected",
			actor: humanActor,
			req: PromotePolicyRequest{
				Layer:             domain.LayerPolicy,
				LadderRung:        domain.LadderAntiPattern,
				SkipJustification: "cannot detect statically",
				Diff: domain.PolicyDiff{
					AddAntiPatterns: []domain.AntiPattern{{ID: "ap-1", Text: "No tags"}},
				},
			},
			anyErr: true,
		},
		{
			name:  "global rule disguised as rung 1 rejected",
			actor: humanActor,
			req: PromotePolicyRequest{
				Layer:      domain.LayerPolicy,
				LadderRung: domain.LadderProbe,
				Diff: domain.PolicyDiff{
					AddGlobalRules: []domain.GlobalRule{{ID: "rule-16", Text: "Sneaky rule"}},
				},
			},
			anyErr: true,
		},
		{
			name:  "16th global rule without replace_rule_id rejected",
			actor: humanActor,
			req: PromotePolicyRequest{
				Layer:             domain.LayerPolicy,
				LadderRung:        domain.LadderGlobalRule,
				SkipJustification: "cross-cutting across all repos",
				Diff: domain.PolicyDiff{
					AddGlobalRules: []domain.GlobalRule{{ID: "rule-16", Text: "Sixteenth rule"}},
				},
			},
			wantErr: ErrRuleCapExceeded,
		},
		{
			name:  "16th global rule with nonexistent replace_rule_id rejected",
			actor: humanActor,
			req: PromotePolicyRequest{
				Layer:             domain.LayerPolicy,
				LadderRung:        domain.LadderGlobalRule,
				SkipJustification: "cross-cutting across all repos",
				ReplaceRuleID:     ptrID("rule-missing"),
				Diff: domain.PolicyDiff{
					AddGlobalRules: []domain.GlobalRule{{ID: "rule-16", Text: "Sixteenth rule"}},
				},
			},
			wantErr: ErrRuleCapExceeded,
		},
		{
			name:  "16th global rule with valid replace_rule_id succeeds (one-in-one-out)",
			actor: humanActor,
			req: PromotePolicyRequest{
				Layer:             domain.LayerPolicy,
				LadderRung:        domain.LadderGlobalRule,
				SkipJustification: "replaces stale rule",
				ReplaceRuleID:     ptrID("rule-01"),
				Diff: domain.PolicyDiff{
					AddGlobalRules: []domain.GlobalRule{{ID: "rule-16", Text: "Better rule"}},
				},
			},
			wantLen: MaxGlobalRules,
		},
		{
			name:  "automated forbidden zone target rejected",
			actor: runActor,
			req: PromotePolicyRequest{
				Layer:      domain.LayerPolicy,
				LadderRung: domain.LadderProbe,
				Diff:       domain.PolicyDiff{TargetFields: []string{"budget_caps"}},
			},
			wantErr: ErrForbiddenZone,
		},
		{
			name:  "out-of-range l2 context cap rejected",
			actor: humanActor,
			req: PromotePolicyRequest{
				Layer:      domain.LayerPolicy,
				LadderRung: domain.LadderProbe,
				Diff:       domain.PolicyDiff{Thresholds: &domain.PolicyThresholds{L2ContextCapTokens: 5000}},
			},
			anyErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			next, err := mgr.ValidatePolicyDiff(cur, tc.actor, tc.req)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if tc.anyErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(next.GlobalRules) != tc.wantLen {
				t.Fatalf("global rules len = %d, want %d", len(next.GlobalRules), tc.wantLen)
			}
		})
	}
}

func TestPromoteCooldownRollbackBriefContextAndStaleRules(t *testing.T) {
	withGenomeTx(t, func(ctx context.Context, tx store.Tx) {
		mgr := New(&seqIDs{prefix: "ev"})
		t0 := baseTime()
		if err := mgr.EnsureSeeded(ctx, tx, t0); err != nil {
			t.Fatalf("EnsureSeeded: %v", err)
		}

		// Non-human forbidden zone attempt emits EventForbiddenZoneBlocked.
		_, err := mgr.PromotePolicyPack(ctx, tx, runActor, PromotePolicyRequest{
			Layer:      domain.LayerPolicy,
			LadderRung: domain.LadderProbe,
			Diff:       domain.PolicyDiff{TargetFields: []string{"detector_thresholds"}},
		}, t0.Add(time.Hour))
		if !errors.Is(err, ErrForbiddenZone) {
			t.Fatalf("expected ErrForbiddenZone, got %v", err)
		}
		blocked, err := tx.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventForbiddenZoneBlocked}})
		requireNoError(t, err)
		if len(blocked) != 1 || blocked[0].Actor != runActor {
			t.Fatalf("expected one forbidden zone rejection for %s, got %+v", runActor.ID, blocked)
		}

		// L3 without verbatim proof cannot promote.
		_, err = mgr.PromotePolicyPack(ctx, tx, l3Actor, PromotePolicyRequest{
			Layer:      domain.LayerPolicy,
			LadderRung: domain.LadderProbe,
			Diff:       domain.PolicyDiff{AddVerifierScripts: []domain.VerifierScript{{ID: "vs-1", Name: "v", Spec: "ok"}}},
		}, t0.Add(time.Hour))
		if err == nil {
			t.Fatal("L3 promotion without source_msg_id/quote succeeded, want error")
		}

		// Human promotion in policy layer succeeds -> policy-v2.
		tPromote := t0.Add(2 * time.Hour)
		propID := domain.ID("prop-1")
		v2, err := mgr.PromotePolicyPack(ctx, tx, humanActor, PromotePolicyRequest{
			ProposalID:        &propID,
			Layer:             domain.LayerPolicy,
			LadderRung:        domain.LadderGlobalRule,
			SkipJustification: "verified via replay+shadow+canary",
			Diff: domain.PolicyDiff{
				AddVerifierScripts: []domain.VerifierScript{
					{ID: "vs-all", Name: "lint", Spec: "lint ./..."},
					{ID: "vs-go", Name: "go-test", Tags: []string{"go"}, Spec: "go test ./..."},
				},
				AddAntiPatterns: []domain.AntiPattern{
					{ID: "ap-go", Tags: []string{"go"}, Text: "Never ignore errors"},
					{ID: "ap-py", Tags: []string{"python"}, Text: "Avoid bare except"},
				},
				AddGlobalRules: []domain.GlobalRule{
					{ID: "gr-stale", Text: "Old rule", AddedAt: tPromote},
					{ID: "gr-fresh", Text: "Active rule", AddedAt: tPromote, LastMatchedAt: ptrTime(tPromote.Add(20 * 24 * time.Hour))},
				},
				UpsertLenses: []domain.Lens{
					{ID: "lens-rev", Name: "sec-review", Kind: "review", Prompt: "Check auth", Active: true},
					{ID: "lens-aud", Name: "scope-audit", Kind: "audit", Category: domain.AuditOverBuilding, Prompt: "Check scope", Active: true},
					{ID: "lens-off", Name: "inactive", Kind: "audit", Prompt: "Off", Active: false},
				},
			},
		}, tPromote)
		if err != nil {
			t.Fatalf("PromotePolicyPack v2: %v", err)
		}
		if v2.Label != "policy-v2" || v2.Version != 2 || v2.ParentVer == nil || *v2.ParentVer != 1 {
			t.Fatalf("unexpected v2: %+v", v2)
		}

		// BriefContext resolves pinned policy-v2 with tag-matched anti-patterns, active lenses, global rules, and scripts.
		bcWorker, err := mgr.BriefContext(ctx, tx, "policy-v2", domain.RunWorker, []string{"GO"})
		if err != nil {
			t.Fatalf("BriefContext worker: %v", err)
		}
		if bcWorker.PolicyPackVer != "policy-v2" || len(bcWorker.AntiPatterns) != 1 || bcWorker.AntiPatterns[0].ID != "ap-go" {
			t.Fatalf("unexpected worker anti-patterns: %+v", bcWorker.AntiPatterns)
		}
		if len(bcWorker.GlobalRules) != 2 || len(bcWorker.Lenses) != 0 || len(bcWorker.VerifierScripts) != 2 {
			t.Fatalf("unexpected worker brief context: rules=%d lenses=%d scripts=%d",
				len(bcWorker.GlobalRules), len(bcWorker.Lenses), len(bcWorker.VerifierScripts))
		}
		bcAud, err := mgr.BriefContext(ctx, tx, "", domain.RunAuditor, nil)
		if err != nil {
			t.Fatalf("BriefContext auditor: %v", err)
		}
		if len(bcAud.Lenses) != 1 || bcAud.Lenses[0].ID != "lens-aud" || len(bcAud.VerifierScripts) != 1 {
			t.Fatalf("unexpected auditor brief context: %+v", bcAud)
		}
		// Historical pinned policy-v1 still resolves cleanly with zero anti-patterns/rules.
		bcV1, err := mgr.BriefContext(ctx, tx, "policy-v1", domain.RunWorker, []string{"go"})
		if err != nil || len(bcV1.GlobalRules) != 0 || len(bcV1.AntiPatterns) != 0 {
			t.Fatalf("pinned policy-v1 mismatch: bc=%+v err=%v", bcV1, err)
		}

		// Second promotion in policy layer within 7d fails with ErrCooldownActive.
		cd, err := mgr.LayerCooldown(ctx, tx, domain.LayerPolicy, tPromote.Add(3*24*time.Hour))
		if err != nil || cd == nil || cd.PromotedVer != 2 || !cd.Until.Equal(tPromote.Add(PromotionCooldown)) {
			t.Fatalf("unexpected LayerCooldown: cd=%+v err=%v", cd, err)
		}
		_, err = mgr.PromotePolicyPack(ctx, tx, humanActor, PromotePolicyRequest{
			Layer:      domain.LayerPolicy,
			LadderRung: domain.LadderProbe,
			Diff:       domain.PolicyDiff{AddVerifierScripts: []domain.VerifierScript{{ID: "vs-2", Name: "v2", Spec: "ok"}}},
		}, tPromote.Add(3*24*time.Hour))
		if !errors.Is(err, ErrCooldownActive) {
			t.Fatalf("second promotion during cooldown = %v, want ErrCooldownActive", err)
		}

		// Promotion in audit layer (different layer!) succeeds via relayed L3 with verbatim proof.
		v3, err := mgr.PromotePolicyPack(ctx, tx, l3Actor, PromotePolicyRequest{
			Layer:       domain.LayerAudit,
			LadderRung:  domain.LadderProbe,
			SourceMsgID: "msg-42",
			Quote:       "Approved, ship audit lens",
			Diff: domain.PolicyDiff{
				UpsertLenses: []domain.Lens{{ID: "lens-aud-2", Name: "intent-audit", Kind: "audit", Prompt: "Check intent", Active: true}},
			},
		}, tPromote.Add(3*24*time.Hour))
		if err != nil || v3.Version != 3 {
			t.Fatalf("audit layer promotion while policy in cooldown: v3=%+v err=%v", v3, err)
		}
		// Policy layer MUST STILL be in cooldown even after audit layer created v3.
		if cdStill, _ := mgr.LayerCooldown(ctx, tx, domain.LayerPolicy, tPromote.Add(4*24*time.Hour)); cdStill == nil {
			t.Fatal("policy cooldown cleared prematurely by unrelated audit promotion")
		}

		// StaleRules at tPromote + 30d flags gr-stale (30d unmatched) but not gr-fresh (matched 10d ago).
		stale, err := mgr.StaleRules(ctx, tx, tPromote.Add(RuleExpiryAfter))
		if err != nil {
			t.Fatalf("StaleRules: %v", err)
		}
		if len(stale) != 1 || stale[0].ID != "gr-stale" || !stale[0].DeletionCandidate {
			t.Fatalf("unexpected StaleRules: %+v", stale)
		}

		// Manual rollback works even during active cooldown and preserves monotonic lineage.
		if _, err := mgr.Rollback(ctx, tx, l3Actor, RollbackRequest{Track: domain.TrackPolicyPack}, tPromote.Add(4*24*time.Hour)); err == nil {
			t.Fatal("non-human Rollback succeeded, want error")
		}
		v1, _ := tx.GenomeVersion(ctx, domain.TrackPolicyPack, 1)
		rb, err := mgr.Rollback(ctx, tx, humanActor, RollbackRequest{
			Track:     domain.TrackPolicyPack,
			ToVersion: ptrInt64(1),
			Reason:    "regression observed",
		}, tPromote.Add(4*24*time.Hour))
		if err != nil {
			t.Fatalf("Rollback: %v", err)
		}
		if rb.Version != 4 || rb.Label != "policy-v4" || rb.RolledBackFrom == nil || *rb.RolledBackFrom != 3 ||
			rb.ParentVer == nil || *rb.ParentVer != 3 || rb.PayloadJSON != v1.PayloadJSON {
			t.Fatalf("unexpected rollback version: %+v", rb)
		}

		// After 7 days, policy layer cooldown expires and promotion succeeds again.
		if cdExp, _ := mgr.LayerCooldown(ctx, tx, domain.LayerPolicy, tPromote.Add(PromotionCooldown)); cdExp != nil {
			t.Fatalf("expected expired cooldown at +7d, got %+v", cdExp)
		}
		v5, err := mgr.PromotePolicyPack(ctx, tx, humanActor, PromotePolicyRequest{
			Layer:      domain.LayerPolicy,
			LadderRung: domain.LadderProbe,
			Diff:       domain.PolicyDiff{AddVerifierScripts: []domain.VerifierScript{{ID: "vs-5", Name: "post-cd", Spec: "ok"}}},
		}, tPromote.Add(PromotionCooldown))
		if err != nil || v5.Version != 5 {
			t.Fatalf("post-cooldown promotion failed: v5=%+v err=%v", v5, err)
		}

		// Without an explicit target, rollback restores the previous active payload.
		previous, err := mgr.Rollback(ctx, tx, humanActor, RollbackRequest{Track: domain.TrackPolicyPack}, tPromote.Add(8*24*time.Hour))
		requireNoError(t, err)
		if previous.Version != 6 || previous.PayloadJSON != rb.PayloadJSON {
			t.Fatalf("default rollback did not restore policy-v4: %+v", previous)
		}
	})
}

func TestAutonomyPolicyForbiddenZone(t *testing.T) {
	mgr := New(&seqIDs{prefix: "ev"})
	cur := defaultPolicyPackPayload()
	cur.Autonomy.Envelope.IrreversibilityTolerance = domain.Reversible // so raising it widens
	req := func(mut func(*domain.AutonomyPolicy)) PromotePolicyRequest {
		a := cloneAutonomy(cur.Autonomy)
		mut(&a)
		return PromotePolicyRequest{Layer: domain.LayerPolicy, LadderRung: domain.LadderProbe, Diff: domain.PolicyDiff{Autonomy: &a}}
	}
	budget := func(a *domain.AutonomyPolicy) {
		a.Envelope.IrreversibleActionBudget = domain.IrreversibleBudget{MaxActions: 3, WindowSeconds: 3600}
	}
	tolerance := func(a *domain.AutonomyPolicy) { a.Envelope.IrreversibilityTolerance = domain.StagedReversible }
	uncertainty := func(a *domain.AutonomyPolicy) {
		a.Envelope.AcceptableUncertainties = append(a.Envelope.AcceptableUncertainties, domain.UncertaintyDirectionScope)
	}
	taxonomy := func(a *domain.AutonomyPolicy) { a.Taxonomy[domain.UncertaintyDirectionIntent] = true }
	vendorWait := func(a *domain.AutonomyPolicy) { a.OtherVendorWaitMinutes = -1 }
	learnedRouting := func(a *domain.AutonomyPolicy) { on := true; a.LearnedRouting = &on }
	params := func(a *domain.AutonomyPolicy) { a.Params.MaxRecoveryAttempts++ }

	for name, mut := range map[string]func(*domain.AutonomyPolicy){
		"raise budget": budget, "raise tolerance": tolerance, "widen uncertainties": uncertainty, "edit taxonomy": taxonomy, "vendor wait": vendorWait, "learned routing": learnedRouting,
	} {
		for _, actor := range []domain.Principal{l3Actor, runActor, nodeActor, kernelActor} {
			if _, err := mgr.ValidatePolicyDiff(cur, actor, req(mut)); !errors.Is(err, ErrForbiddenZone) {
				t.Fatalf("%s by %s: err = %v, want ErrForbiddenZone", name, actor.Kind, err)
			}
		}
		next, err := mgr.ValidatePolicyDiff(cur, humanActor, req(mut))
		if err != nil {
			t.Fatalf("%s by human: %v", name, err)
		}
		if reflect.DeepEqual(next.Autonomy, cur.Autonomy) {
			t.Fatalf("%s by human not applied", name)
		}
	}

	if _, err := mgr.ValidatePolicyDiff(cur, humanActor, req(func(a *domain.AutonomyPolicy) { a.OtherVendorWaitMinutes = -2 })); err == nil {
		t.Fatal("a vendor wait below -1 was accepted")
	}

	// Automated actors may tune parameters inside the envelope.
	next, err := mgr.ValidatePolicyDiff(cur, runActor, req(params))
	if err != nil || next.Autonomy.Params.MaxRecoveryAttempts != cur.Autonomy.Params.MaxRecoveryAttempts+1 {
		t.Fatalf("automated param tune: %v %+v", err, next.Autonomy.Params)
	}
	// Narrowing is not widening; a human widens first so there is room to narrow.
	wide, _ := mgr.ValidatePolicyDiff(cur, humanActor, req(budget))
	narrow := cloneAutonomy(wide.Autonomy)
	narrow.Envelope.IrreversibleActionBudget.MaxActions = 1
	if _, err := mgr.ValidatePolicyDiff(wide, runActor, PromotePolicyRequest{Layer: domain.LayerPolicy, LadderRung: domain.LadderProbe, Diff: domain.PolicyDiff{Autonomy: &narrow}}); err != nil {
		t.Fatalf("automated narrowing rejected: %v", err)
	}
}

// TestWorkerBriefForbidsBackgroundSubagents: a worker that delegated to a background sub-agent
// sat idle for 20+ minutes waiting on it (12-19); the default worker brief says to do the work
// in the session itself.
func TestWorkerBriefForbidsBackgroundSubagents(t *testing.T) {
	if !strings.Contains(defaultWorkerMethodDirective, "do not hand it to background sub-agents") {
		t.Fatal("default worker brief does not forbid background sub-agents")
	}
}

func TestReviewerVendorWeightAndExplore(t *testing.T) {
	t0 := baseTime()

	t.Run("explore skips second runtime of same declared vendor", func(t *testing.T) {
		payload := defaultRouterStatePayload()
		payload.ExplorationShare = MaxExplorationShare
		payload.Arms = []domain.RouterArmState{{
			Runtime: "claude", Model: "m1", Bucket: contextBucket(domain.Dossier{}, domain.RunReviewer),
			Alpha: 10, Beta: 2, Runs: MinRunsForAutoRouting, Weight: 0.8, LastUpdatedAt: t0,
		}}
		r := routerForScoring(t, "router-v1", payload)
		candidates := []ArmCandidate{
			{NodeID: "alice", PoolID: "pool-claude", Runtime: "claude", Vendor: "example", Model: "m1", Tier: domain.TierMid},
			{NodeID: "alice", PoolID: "pool-claude-alt", Runtime: "claude-alt", Vendor: "example", Model: "m1", Tier: domain.TierMid},
			{NodeID: "bob", PoolID: "pool-codex", Runtime: "codex", Vendor: "", Model: "m1", Tier: domain.TierMid},
		}
		explored := 0
		for i := range 200 {
			scored, err := New(nil).ScoreArms(t.Context(), r, ScoreRequest{
				Role: domain.RunReviewer, RunID: domain.ID(fmt.Sprintf("explore-%d", i)),
				WorkerRuntime: "claude", WorkerVendor: "example", Candidates: candidates, Now: t0,
			})
			requireNoError(t, err)
			for _, s := range scored {
				if s.Explored {
					explored++
					if s.Candidate.Runtime != "codex" {
						t.Fatalf("explored %s (vendor %q), want codex", s.Candidate.Runtime, s.Candidate.Vendor)
					}
				}
			}
		}
		if explored == 0 {
			t.Fatal("expected at least one exploration draw")
		}
	})

	t.Run("retired author pool vendor still drives same-vendor reviewer weight", func(t *testing.T) {
		withGenomeTx(t, func(ctx context.Context, tx store.Tx) {
			mgr := New(&seqIDs{prefix: "rv"})
			requireNoError(t, mgr.EnsureSeeded(ctx, tx, t0))
			setLearnedRouting(t, ctx, mgr, tx, true, t0)

			node := domain.Node{
				ID: "alice", Rev: 1, Owner: "alice", TokenHash: domain.SHA256Hex([]byte("alice-token")),
				Runtimes: []string{"claude", "claude-alt"}, QuotaSharing: domain.QuotaOwnOnly, RegisteredAt: t0,
			}
			requireNoError(t, tx.InsertNode(ctx, node, domain.AuditRow{
				EventID: "ev-node-alice", Kind: domain.EventNodeRegistered, EntityKind: domain.EntityNode,
				EntityID: node.ID, Actor: kernelPrincipal, At: t0,
			}))
			for _, p := range []domain.PoolSnapshot{
				{ID: "pool-claude", NodeID: "alice", Runtime: "claude", Vendor: "example", Models: []string{"m1"},
					Circuit: domain.CircuitClosed, UpdatedAt: t0, Unavailable: "pool_retired"},
				{ID: "pool-claude-alt", NodeID: "alice", Runtime: "claude-alt", Vendor: "example", Models: []string{"m1"},
					Circuit: domain.CircuitClosed, UpdatedAt: t0},
			} {
				requireNoError(t, tx.UpsertPool(ctx, p, domain.AuditRow{
					EventID: "ev-pool-" + p.ID, Kind: domain.EventPoolProbeRecorded, EntityKind: domain.EntityPool,
					EntityID: p.ID, Actor: kernelPrincipal, At: t0,
				}))
			}

			dossier := genomeDossier("dos-vendor", seedKeyResult(t, tx, t0), t0)
			deliverySHA := domain.SHA256Hex([]byte("vendor-delivery"))
			requireNoError(t, tx.InsertArtifact(ctx, domain.Artifact{
				SHA256: deliverySHA, Type: domain.ArtifactCommit, SchemaVer: 1, CASRef: "cas://vendor", Size: 1,
				RetentionClass: "standard", SecretScan: domain.ScanClean,
			}, domain.AuditRow{
				EventID: "ev-art-vendor", Kind: domain.EventArtifactLinked, EntityKind: domain.EntityArtifact,
				EntityID: domain.ID(deliverySHA), Actor: kernelPrincipal, At: t0,
			}))
			dossier.State = domain.DossierDelivered
			dossier.Delivery = &domain.Delivery{ArtifactSHA256: deliverySHA, IntentRev: dossier.Intent.Rev, DeliveredAt: t0}
			insertGenomeDossier(t, tx, dossier)
			outcome := domain.RunSucceeded
			worker := domain.Run{
				ID: "run-worker", DossierID: &dossier.ID, Role: domain.RunWorker, IntentRev: dossier.Intent.Rev,
				NodeID: "alice", PoolID: "pool-claude", Runtime: "claude", LeaseEpoch: 1,
				RouterStateVer: "router-v1", PolicyPackVer: "policy-v1",
				StartedAt: t0, EndedAt: &t0, Outcome: &outcome,
			}
			requireNoError(t, tx.InsertRun(ctx, worker, domain.AuditRow{
				EventID: "ev-worker", Kind: domain.EventRunQueued, EntityKind: domain.EntityRun,
				EntityID: worker.ID, DossierID: &dossier.ID, Actor: kernelPrincipal, At: t0,
			}))
			requireNoError(t, tx.InsertArtifactLink(ctx, domain.ArtifactLink{
				ID: "link-vendor", ArtifactSHA256: deliverySHA, DossierID: dossier.ID,
				IntentRev: dossier.Intent.Rev, RunID: &worker.ID, LinkedAt: t0,
			}, domain.AuditRow{
				EventID: "ev-link-vendor", Kind: domain.EventArtifactLinked, EntityKind: domain.EntityLink,
				EntityID: "link-vendor", DossierID: &dossier.ID, Actor: kernelPrincipal, At: t0,
			}))
			failed := domain.RunFailed
			laterFailedAt := t0.Add(time.Minute)
			laterFailed := domain.Run{
				ID: "run-worker-failed", DossierID: &dossier.ID, Role: domain.RunWorker, IntentRev: dossier.Intent.Rev,
				NodeID: "alice", PoolID: "pool-codex", Runtime: "codex", LeaseEpoch: 1,
				RouterStateVer: "router-v1", PolicyPackVer: "policy-v1",
				StartedAt: laterFailedAt, EndedAt: &laterFailedAt, Outcome: &failed,
			}
			requireNoError(t, tx.InsertRun(ctx, laterFailed, domain.AuditRow{
				EventID: "ev-worker-failed", Kind: domain.EventRunQueued, EntityKind: domain.EntityRun,
				EntityID: laterFailed.ID, DossierID: &dossier.ID, Actor: kernelPrincipal, At: laterFailedAt,
			}))

			tLive := t0.Add(ShadowColdStartWindow + time.Hour)
			review := domain.Run{
				ID: "run-review", DossierID: &dossier.ID, Role: domain.RunReviewer, IntentRev: dossier.Intent.Rev,
				NodeID: "alice", PoolID: "pool-claude-alt", Runtime: "claude-alt", Model: ptrString("m1"),
			}
			gv, applied, err := mgr.UpdateRouterState(ctx, tx, RouterUpdateInput{
				Run: review, Dossier: dossier, FirstPassOK: false, NormalizedCost: 0, Now: tLive,
			})
			requireNoError(t, err)
			if !applied {
				t.Fatal("expected post-cold-start update to apply")
			}
			payload, err := decodeRouterPayload(gv)
			requireNoError(t, err)
			if len(payload.ReviewerWeights) != 1 {
				t.Fatalf("reviewer weights = %+v, want 1 entry", payload.ReviewerWeights)
			}
			// Reward 0 with sameVendor=true: initWeight=0.5, target=0.5 -> weight stays 0.5.
			// If misclassified as cross-vendor, initWeight=1.0, target=0.75 -> weight would be 0.9.
			if got := payload.ReviewerWeights[0].Weight; got != defaultSameVendorWeight {
				t.Fatalf("same-vendor reviewer weight = %v, want %v", got, defaultSameVendorWeight)
			}
		})
	})
}

func TestLearnedRoutingSetting(t *testing.T) {
	withGenomeTx(t, func(ctx context.Context, tx store.Tx) {
		mgr := New(&seqIDs{prefix: "lr"})
		t0 := baseTime()
		requireNoError(t, mgr.EnsureSeeded(ctx, tx, t0))

		dossier := genomeDossier("dos-lr", seedKeyResult(t, tx, t0), t0)
		dossier.ComplexityTier = ptrTier(domain.ComplexityS)
		dossier.TaskType = "fix"
		insertGenomeDossier(t, tx, dossier)
		candidates := []ArmCandidate{
			{NodeID: "n1", PoolID: "p1", Runtime: "claude", Model: "sonnet", Tier: domain.TierMid},
			{NodeID: "n2", PoolID: "p2", Runtime: "codex", Model: "gpt-mid", Tier: domain.TierMid},
		}

		// After the cold start with the setting absent: observations are recorded,
		// no learned version is published, and scoring stays static.
		tLive := t0.Add(ShadowColdStartWindow + time.Hour)
		for i := range MinRunsForAutoRouting {
			gv, applied, err := mgr.UpdateRouterState(ctx, tx, RouterUpdateInput{
				Run:     domain.Run{ID: domain.ID(fmt.Sprintf("obs-off-%d", i)), Role: domain.RunWorker, Runtime: "claude", Model: ptrString("sonnet")},
				Dossier: dossier, FirstPassOK: true, Now: tLive.Add(time.Duration(i) * time.Minute),
			})
			requireNoError(t, err)
			if applied || gv.Version != 1 {
				t.Fatalf("absent setting applied obs %d: applied=%v ver=%d", i, applied, gv.Version)
			}
		}
		_, err := mgr.CheckRouterRegression(ctx, tx, tLive.Add(time.Hour))
		requireNoError(t, err)
		active, err := mgr.Active(ctx, tx, domain.TrackRouterState)
		requireNoError(t, err)
		if active.Version != 1 {
			t.Fatalf("absent setting published version %d", active.Version)
		}
		scored, err := mgr.ScoreArms(ctx, tx, ScoreRequest{Dossier: dossier, Role: domain.RunWorker, RunID: "run-off", Candidates: candidates, Now: tLive})
		requireNoError(t, err)
		if !scored[0].StaticUsed {
			t.Fatalf("absent setting used learned order: %+v", scored)
		}

		// Switch on: accumulated observations publish and scoring uses the learned order.
		tOn := tLive.Add(2 * time.Hour)
		setLearnedRouting(t, ctx, mgr, tx, true, tOn)
		_, err = mgr.CheckRouterRegression(ctx, tx, tOn)
		requireNoError(t, err)
		published, err := mgr.Active(ctx, tx, domain.TrackRouterState)
		requireNoError(t, err)
		if published.Version != 2 {
			t.Fatalf("enabling setting published version %d, want 2", published.Version)
		}
		scored, err = mgr.ScoreArms(ctx, tx, ScoreRequest{Dossier: dossier, Role: domain.RunWorker, RunID: "run-on", Candidates: candidates, Now: tOn})
		requireNoError(t, err)
		if scored[0].StaticUsed {
			t.Fatalf("enabled setting stayed static: %+v", scored)
		}

		// Switch off again with a published learned version: static order is used,
		// the published version is kept, and new observations record without publishing.
		tOff := tOn.Add(time.Hour)
		setLearnedRouting(t, ctx, mgr, tx, false, tOff)
		kept, err := mgr.Active(ctx, tx, domain.TrackRouterState)
		requireNoError(t, err)
		if kept.Version != published.Version || kept.SHA256 != published.SHA256 {
			t.Fatalf("switching off lost published version: got %+v, want %+v", kept, published)
		}
		scored, err = mgr.ScoreArms(ctx, tx, ScoreRequest{Dossier: dossier, Role: domain.RunWorker, RunID: "run-off-again", Candidates: candidates, Now: tOff})
		requireNoError(t, err)
		if !scored[0].StaticUsed {
			t.Fatalf("switched off again still used learned order: %+v", scored)
		}
		gv, applied, err := mgr.UpdateRouterState(ctx, tx, RouterUpdateInput{
			Run:     domain.Run{ID: "obs-off-after", Role: domain.RunWorker, Runtime: "codex", Model: ptrString("gpt-mid")},
			Dossier: dossier, FirstPassOK: true, Now: tOff.Add(time.Minute),
		})
		requireNoError(t, err)
		if applied || gv.Version != published.Version {
			t.Fatalf("switched off again published: applied=%v ver=%d", applied, gv.Version)
		}
		_, err = mgr.CheckRouterRegression(ctx, tx, tOff.Add(2*time.Minute))
		requireNoError(t, err)
		kept, err = mgr.Active(ctx, tx, domain.TrackRouterState)
		requireNoError(t, err)
		if kept.Version != published.Version {
			t.Fatalf("CheckRouterRegression while off changed version to %d", kept.Version)
		}

		// Switching back on resumes from the preserved version and folds observations recorded while off.
		tResume := tOff.Add(time.Hour)
		setLearnedRouting(t, ctx, mgr, tx, true, tResume)
		_, err = mgr.CheckRouterRegression(ctx, tx, tResume)
		requireNoError(t, err)
		resumed, err := mgr.Active(ctx, tx, domain.TrackRouterState)
		requireNoError(t, err)
		if resumed.Version != 3 || resumed.ParentVer == nil || *resumed.ParentVer != published.Version {
			t.Fatalf("re-enabling did not fold off-period observation onto v2: %+v", resumed)
		}
	})
}

func TestLearnedRoutingOffBlocksRollbackAndIgnoresStaticRuns(t *testing.T) {
	withGenomeTx(t, func(ctx context.Context, tx store.Tx) {
		mgr := New(&seqIDs{prefix: "lr-rb"})
		t0 := baseTime()
		requireNoError(t, mgr.EnsureSeeded(ctx, tx, t0))
		setLearnedRouting(t, ctx, mgr, tx, true, t0)

		v1, err := mgr.Active(ctx, tx, domain.TrackRouterState)
		requireNoError(t, err)
		v2, applied, err := mgr.UpdateRouterState(ctx, tx, RouterUpdateInput{
			Run:         domain.Run{ID: "run-v2-seed", Role: domain.RunWorker, Runtime: "claude", Model: ptrString("sonnet")},
			Dossier:     domain.Dossier{Intent: domain.Intent{Rev: 1}},
			FirstPassOK: true, Now: t0.Add(ShadowColdStartWindow + 24*time.Hour),
		})
		if err != nil || !applied || v2.Version != 2 {
			t.Fatalf("create v2: applied=%v ver=%d err=%v", applied, v2.Version, err)
		}

		addRuns := func(prefix, ver string, count, failures int, startedAt time.Time) {
			for i := range count {
				endedAt := startedAt.Add(time.Minute)
				outcome := domain.RunSucceeded
				if i < failures {
					outcome = domain.RunFailed
				}
				r := domain.Run{
					ID: domain.ID(fmt.Sprintf("run-%s-%02d", prefix, i)), Role: domain.RunCoordinator, Runtime: "claude",
					NodeID: nodeActor.ID, LeaseEpoch: 1, RouterStateVer: ver, PolicyPackVer: "policy-v1",
					StartedAt: startedAt, EndedAt: &endedAt, Outcome: &outcome,
				}
				requireNoError(t, tx.InsertRun(ctx, r, fixtureEvent(domain.EventRunCompleted, domain.EntityRun, r.ID, endedAt)))
			}
		}

		// Baseline runs on router-v1 (10% failure rate).
		addRuns("base", v1.Label, 10, 1, t0.Add(10*24*time.Hour))

		// Switch learned routing off; 10 failed static-order runs still carry router-v2's label.
		tOff := t0.Add(ShadowColdStartWindow + 48*time.Hour)
		setLearnedRouting(t, ctx, mgr, tx, false, tOff)
		addRuns("off", v2.Label, 10, 10, tOff.Add(10*time.Minute))

		// While off, CheckRouterRegression must publish nothing and open no rollback alert.
		restored, err := mgr.CheckRouterRegression(ctx, tx, tOff.Add(20*time.Minute))
		requireNoError(t, err)
		if restored != nil {
			t.Fatalf("CheckRouterRegression rolled back while off: %+v", restored)
		}
		active, err := mgr.Active(ctx, tx, domain.TrackRouterState)
		requireNoError(t, err)
		if active.Version != v2.Version {
			t.Fatalf("active router changed while off: got v%d, want v%d", active.Version, v2.Version)
		}
		open := domain.AlertOpen
		alerts, err := tx.Alerts(ctx, &open)
		requireNoError(t, err)
		if len(alerts) != 0 {
			t.Fatalf("opened %d alerts while off, want 0", len(alerts))
		}

		// Switch back on: off-period static-order runs must still not trigger a rollback.
		tOn := tOff.Add(time.Hour)
		setLearnedRouting(t, ctx, mgr, tx, true, tOn)
		restored, err = mgr.CheckRouterRegression(ctx, tx, tOn.Add(5*time.Minute))
		requireNoError(t, err)
		if restored != nil {
			t.Fatalf("CheckRouterRegression rolled back from off-period runs: %+v", restored)
		}

		// Enough bad runs leased after switching back on do trigger a rollback.
		addRuns("on-bad", v2.Label, 10, 5, tOn.Add(10*time.Minute))
		restored, err = mgr.CheckRouterRegression(ctx, tx, tOn.Add(20*time.Minute))
		requireNoError(t, err)
		if restored == nil || restored.Version != 3 || restored.RolledBackFrom == nil || *restored.RolledBackFrom != v2.Version {
			t.Fatalf("post-reenable regression did not roll back: %+v", restored)
		}
		alerts, err = tx.Alerts(ctx, &open)
		requireNoError(t, err)
		if len(alerts) != 1 || alerts[0].Kind != domain.AlertFailover {
			t.Fatalf("post-reenable rollback alerts = %+v, want 1 failover alert", alerts)
		}
	})
}
