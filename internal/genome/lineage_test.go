package genome

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

type lineageIDs func() domain.ID

func (ids lineageIDs) NewID() domain.ID { return ids() }

func TestRouterTuningPromotionIsAtomic(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var seq int
	mgr := New(lineageIDs(func() domain.ID {
		seq++
		return domain.ID(fmt.Sprintf("event-%d", seq))
	}))
	at := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	actor := domain.Principal{ID: "owner", Kind: domain.PrincipalHuman}
	observation := RouterUpdateInput{
		Run: domain.Run{Role: domain.RunWorker, Runtime: "claude"}, FirstPassOK: true, Now: at,
	}
	var shadow domain.GenomeVersion
	if err := db.Update(ctx, func(tx store.Tx) error {
		if _, _, err := ReadPolicyPack(ctx, tx, ""); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("unseeded policy read: %v", err)
		}
		if err := mgr.EnsureSeeded(ctx, tx, at); err != nil {
			return err
		}
		seed, err := mgr.Active(ctx, tx, domain.TrackRouterState)
		if err != nil {
			return err
		}
		// Older ledgers contain full inactive versions for each shadow observation.
		payload, err := decodeRouterPayload(seed)
		if err != nil {
			return err
		}
		(routerObservation{Bucket: contextBucket(domain.Dossier{}, domain.RunWorker), Runtime: "claude", Reward: 1}).apply(&payload, at, at)
		raw, err := marshalJSON(payload)
		if err != nil {
			return err
		}
		shadow, err = mgr.(*manager).appendVersion(ctx, tx, []domain.GenomeVersion{seed}, domain.GenomeVersion{
			Track: domain.TrackRouterState, ParentVer: &seed.Version, CreatedAt: at, CreatedBy: kernelPrincipal,
			DiffJSON: "{}", PayloadJSON: raw,
		}, domain.AuditRow{Kind: domain.EventRouterUpdated, Detail: domain.EventDetail{ReasonCode: "cold_start_shadow"}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	at = at.Add(ShadowColdStartWindow)
	autonomy := defaultAutonomy()
	on := true
	autonomy.LearnedRouting = &on
	req := PromotePolicyRequest{
		Layer: domain.LayerRouting, LadderRung: domain.LadderRouting, SkipJustification: "routing settings",
		Diff: domain.PolicyDiff{
			Autonomy: &autonomy,
			Thresholds: &domain.PolicyThresholds{
				MinRunsForAutoRouting: 1, CapabilityHalfLifeDays: 7, RouterStepCap: 0.04,
			},
		},
	}
	faultWrites := 0
	fault := New(lineageIDs(func() domain.ID {
		faultWrites++
		if faultWrites == 2 {
			return "event-1" // The policy write collides after the router write succeeds.
		}
		return "router-before-failure"
	}))
	if err := db.Update(ctx, func(tx store.Tx) error {
		_, err := fault.PromotePolicyPack(ctx, tx, actor, req, at)
		return err
	}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("promotion with duplicate policy event: %v", err)
	}
	if err := db.View(ctx, func(r store.Reader) error {
		for _, track := range []domain.GenomeTrack{domain.TrackRouterState, domain.TrackPolicyPack} {
			active, err := mgr.Active(ctx, r, track)
			if err != nil || active.Version != 1 {
				t.Fatalf("active %s after failed promotion = %s, %v", track, active.Label, err)
			}
		}
		outbox, err := r.Outbox(ctx, 0, 10)
		if err != nil || len(outbox) != 3 {
			t.Fatalf("outbox after failed promotion: %v, %v", outbox, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Update(ctx, func(tx store.Tx) error {
		policy, err := mgr.PromotePolicyPack(ctx, tx, actor, req, at)
		if err != nil {
			return err
		}
		router, err := mgr.Active(ctx, tx, domain.TrackRouterState)
		if err != nil {
			return err
		}
		if router.Version != 3 || router.ParentVer == nil || *router.ParentVer != 1 || policy.Version != 2 {
			t.Fatalf("post-promotion lineage: router=%+v policy=%+v", router, policy)
		}
		if router.CreatedBy != actor || policy.CreatedBy != actor {
			t.Fatalf("promotion actors: router=%v policy=%v", router.CreatedBy, policy.CreatedBy)
		}
		observation.Now = at
		live, _, err := mgr.UpdateRouterState(ctx, tx, observation)
		if err != nil {
			return err
		}
		state, err := decodeRouterPayload(live)
		if err != nil {
			return err
		}
		if state.MinRunsForAutoRouting != 1 || state.HalfLifeDays != 7 || len(state.Arms) != 1 || state.Arms[0].Weight != 0.52 {
			t.Fatalf("router state after approved tuning and one observation: %+v", state)
		}
		scored, err := mgr.ScoreArms(ctx, tx, ScoreRequest{
			Role: domain.RunWorker, Candidates: []ArmCandidate{{Runtime: "claude", Tier: domain.TierMid}}, Now: at,
		})
		if err != nil || len(scored) != 1 || scored[0].StaticUsed || scored[0].RouterVer != live.Label {
			t.Fatalf("score after warming with approved threshold: %v, %v", scored, err)
		}
		restored, err := mgr.Rollback(ctx, tx, actor, RollbackRequest{Track: domain.TrackRouterState, ToVersion: &shadow.Version}, at)
		if err != nil {
			return err
		}
		if restored.Version != 5 || restored.ParentVer == nil || *restored.ParentVer != live.Version ||
			restored.PayloadJSON != shadow.PayloadJSON || restored.SHA256 != shadow.SHA256 {
			t.Fatalf("explicit rollback did not restore the historical payload: %+v", restored)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.View(ctx, func(r store.Reader) error {
		outbox, err := r.Outbox(ctx, 3, 10)
		if err != nil {
			return err
		}
		want := []domain.EventKind{domain.EventRouterUpdated, domain.EventPolicyPromoted, domain.EventRouterUpdated, domain.EventRouterRolledBack}
		if len(outbox) != len(want) {
			t.Fatalf("promotion through rollback events: %v", outbox)
		}
		for i, row := range outbox {
			wantActor := actor
			if i == 2 {
				wantActor = kernelPrincipal
			}
			if row.Event.Kind != want[i] || row.Event.Actor != wantActor {
				t.Fatalf("outbox event %d: %+v", i, row.Event)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

type policyReadFixture struct {
	store.Reader
	active, base domain.GenomeVersion
}

func (f policyReadFixture) ActiveGenome(context.Context, domain.GenomeTrack) (domain.GenomeVersion, error) {
	return f.active, nil
}

func (f policyReadFixture) GenomeVersion(_ context.Context, _ domain.GenomeTrack, v int64) (domain.GenomeVersion, error) {
	if v == f.base.Version {
		return f.base, nil
	}
	return domain.GenomeVersion{}, store.ErrNotFound
}

func TestReadPolicyUsesRecordedBase(t *testing.T) {
	ctx := t.Context()
	r := policyReadFixture{
		active: domain.GenomeVersion{Version: 2, Label: "policy-v2", PayloadJSON: `{"thresholds":true}`},
		base:   domain.GenomeVersion{Version: 1, Label: "policy-v1", PayloadJSON: `{"thresholds":{"auto_park_days":9,"l2_wakes_per_shard_hour":6}}`},
	}
	if _, _, err := ReadPolicyPack(ctx, r, ""); err == nil || errors.Is(err, store.ErrNotFound) {
		t.Fatalf("active corrupt policy: %v", err)
	}
	gv, pinned, err := ReadPolicyPack(ctx, r, "policy-v1")
	if err != nil || gv.Label != r.base.Label || pinned.Thresholds.AutoParkDays != 9 {
		t.Fatalf("pinned policy = %+v / %+v, %v", gv, pinned, err)
	}
	candidate, err := ProposalPolicy(ctx, r, domain.Proposal{
		BaseGenomeVer: 1, LadderRung: domain.LadderProbe,
		Diff: domain.PolicyDiff{Thresholds: &domain.PolicyThresholds{RuleExpiryDays: 15}},
	})
	if err != nil || candidate.Thresholds.AutoParkDays != 9 || candidate.Thresholds.RuleExpiryDays != 15 {
		t.Fatalf("candidate policy = %+v, %v", candidate, err)
	}
}
