package evolution_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
)

type seqIDs struct{ n int }

func (s *seqIDs) NewID() domain.ID {
	s.n++
	return domain.ID(fmt.Sprintf("evid-%04d", s.n))
}

var (
	baseTime = time.Date(2026, 2, 10, 12, 0, 0, 0, time.UTC)
	l0Actor  = domain.Principal{ID: domain.L0ActorID, Kind: domain.PrincipalKernel}
	human    = domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	l3Actor  = domain.Principal{ID: "l3-1", Kind: domain.PrincipalL3}
	proposer = domain.Principal{ID: "run-proposer", Kind: domain.PrincipalRun}
	artHash  = domain.Hash(strings.Repeat("b", 64))
)

type evoFixture struct {
	t   *testing.T
	db  store.Database
	ids *seqIDs
	gm  genome.Manager
	eng evolution.Engine
}

func newEvoFixture(t *testing.T) *evoFixture {
	t.Helper()
	db, err := store.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ids := &seqIDs{}
	gm := genome.New(ids)
	f := &evoFixture{t: t, db: db, ids: ids, gm: gm, eng: evolution.New(ids, gm)}
	f.update(func(tx store.Tx) error {
		if err := gm.EnsureSeeded(t.Context(), tx, baseTime); err != nil {
			return err
		}
		obj := domain.Objective{ID: "obj-1", Title: "Evolution", Priority: 1, CreatedBy: human, CreatedAt: baseTime}
		if err := tx.InsertObjective(t.Context(), obj, f.ev(domain.EventOKREntered, domain.EntityObjective, obj.ID, nil, baseTime)); err != nil {
			return err
		}
		for _, krID := range []domain.ID{"kr-1", "kr-2"} {
			kr := domain.KeyResult{ID: krID, ObjectiveID: obj.ID, Title: string(krID), CreatedBy: human, CreatedAt: baseTime}
			if err := tx.InsertKeyResult(t.Context(), kr, f.ev(domain.EventOKREntered, domain.EntityKeyResult, kr.ID, nil, baseTime)); err != nil {
				return err
			}
		}
		art := domain.Artifact{
			SHA256: artHash, Type: domain.ArtifactPatch, SchemaVer: 1,
			CASRef: "cas://patch", Size: 10, RetentionClass: "standard", SecretScan: domain.ScanClean,
		}
		return tx.InsertArtifact(t.Context(), art, f.ev(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(art.SHA256), nil, baseTime))
	})
	return f
}

func (f *evoFixture) ev(kind domain.EventKind, ek domain.EntityKind, eid domain.ID, dos *domain.ID, at time.Time) domain.AuditRow {
	return domain.AuditRow{
		EventID: f.ids.NewID(), Kind: kind, EntityKind: ek, EntityID: eid, DossierID: dos, Actor: l0Actor, At: at,
	}
}

func (f *evoFixture) update(fn func(store.Tx) error) {
	f.t.Helper()
	if err := f.db.Update(f.t.Context(), fn); err != nil {
		f.t.Fatalf("store update: %v", err)
	}
}

func (f *evoFixture) insertDossier(d domain.Dossier) {
	f.t.Helper()
	if d.KRID == "" {
		d.KRID = "kr-1"
	}
	if d.Owner == "" {
		d.Owner = human.ID
	}
	if d.CreatedBy.ID == "" {
		d.CreatedBy = human
	}
	if d.Rev == 0 {
		d.Rev = 1
	}
	if d.WaitingOn == "" {
		d.WaitingOn = domain.WaitNone
	}
	if d.Intent.Rev == 0 {
		d.Intent = domain.Intent{
			Rev: 1, SHA256: domain.Hash(strings.Repeat("a", 64)),
			IntentDraft: domain.IntentDraft{Goal: "Goal " + string(d.ID)},
		}
	}
	if (d.State == domain.DossierDelivered || d.State == domain.DossierConfirmed) && d.Delivery == nil {
		d.Delivery = &domain.Delivery{ArtifactSHA256: artHash, IntentRev: d.Intent.Rev, DeliveredAt: baseTime}
	}
	if d.State == domain.DossierConfirmed && d.ConfirmBasis == nil {
		d.ConfirmBasis = ptr(domain.ConfirmHuman)
	}
	if d.CreatedAt.IsZero() {
		d.CreatedAt = baseTime
	}
	if d.LastEventAt.IsZero() {
		d.LastEventAt = baseTime
	}
	f.update(func(tx store.Tx) error {
		id := d.ID
		ev := f.ev(domain.EventDossierCreated, domain.EntityDossier, d.ID, &id, d.CreatedAt)
		rev := d.Rev
		ev.DossierRev = &rev
		return tx.InsertDossier(f.t.Context(), d, ev)
	})
}

func (f *evoFixture) seedSignalCluster(d1, d2 domain.ID, at time.Time) {
	f.t.Helper()
	f.update(func(tx store.Tx) error {
		for i, dosID := range []domain.ID{d1, d2, d1} {
			ev := f.ev(domain.EventDefectReported, domain.EntityDossier, dosID, &dosID, at.Add(-time.Duration(i+1)*time.Minute))
			ev.Detail.ReasonCode = "missing_tests"
			if err := tx.AppendEvent(f.t.Context(), ev); err != nil {
				return err
			}
		}
		return nil
	})
}

func ptr[T any](v T) *T { return &v }

func TestCollectSignalsWeightingAndProposerTriggers(t *testing.T) {
	f := newEvoFixture(t)
	now := baseTime.Add(48 * time.Hour)
	f.insertDossier(domain.Dossier{ID: "d-1", State: domain.DossierDelivered})
	f.insertDossier(domain.Dossier{ID: "d-2", State: domain.DossierDelivered})

	// Insert relayed verdicts:
	// - 2 unchecked (0.5 each = 1.0)
	// - 2 spot-checked (1.0 each = 2.0)
	// - 1 denied (0.0)
	// Total weight = 3.0 across 2 dossiers -> triggers proposer!
	f.update(func(tx store.Tx) error {
		verdicts := []domain.Verdict{
			{ID: "v-1", ArtifactSHA256: artHash, DossierID: "d-1", IntentRev: 1, Decision: domain.DecisionReject, Reason: "missing tests", Provenance: domain.VerdictHumanRelayed, Principal: l3Actor, OnBehalfOf: ptr(human.ID), SourceMsgID: "m1", Quote: "add tests", IdempotencyKey: "k1", CreatedAt: now.Add(-4 * time.Hour)},
			{ID: "v-2", ArtifactSHA256: artHash, DossierID: "d-1", IntentRev: 1, Decision: domain.DecisionReject, Reason: "missing tests", Provenance: domain.VerdictHumanRelayed, Principal: l3Actor, OnBehalfOf: ptr(human.ID), SourceMsgID: "m2", Quote: "add tests", IdempotencyKey: "k2", CreatedAt: now.Add(-3 * time.Hour)},
			{ID: "v-3", ArtifactSHA256: artHash, DossierID: "d-2", IntentRev: 1, Decision: domain.DecisionReject, Reason: "missing tests", Provenance: domain.VerdictHumanRelayed, Principal: l3Actor, OnBehalfOf: ptr(human.ID), SourceMsgID: "m3", Quote: "add tests", SpotChecked: true, IdempotencyKey: "k3", CreatedAt: now.Add(-2 * time.Hour)},
			{ID: "v-4", ArtifactSHA256: artHash, DossierID: "d-2", IntentRev: 1, Decision: domain.DecisionReject, Reason: "missing tests", Provenance: domain.VerdictHumanRelayed, Principal: l3Actor, OnBehalfOf: ptr(human.ID), SourceMsgID: "m4", Quote: "add tests", SpotChecked: true, IdempotencyKey: "k4", CreatedAt: now.Add(-time.Hour)},
			{ID: "v-denied", ArtifactSHA256: artHash, DossierID: "d-2", IntentRev: 1, Decision: domain.DecisionReject, Reason: "missing tests", Provenance: domain.VerdictHumanRelayed, Principal: l3Actor, OnBehalfOf: ptr(human.ID), SourceMsgID: "m5", Quote: "nope", DeniedAt: ptr(now.Add(-30 * time.Minute)), IdempotencyKey: "k5", CreatedAt: now.Add(-45 * time.Minute)},
		}
		for _, v := range verdicts {
			dID := v.DossierID
			if err := tx.InsertVerdict(t.Context(), v, f.ev(domain.EventVerdictRecorded, domain.EntityVerdict, v.ID, &dID, v.CreatedAt)); err != nil {
				return err
			}
		}
		return nil
	})

	var triggers []evolution.ProposerTrigger
	if err := f.db.View(t.Context(), func(r store.Reader) error {
		clusters, err := f.eng.CollectSignals(t.Context(), r, domain.TimeRange{From: now.Add(-24 * time.Hour), To: now}, now)
		if err != nil {
			return err
		}
		if len(clusters) != 1 || clusters[0].WeightedCount != 3.0 || len(clusters[0].DossierIDs) != 2 {
			return fmt.Errorf("unexpected signal clusters: %+v", clusters)
		}
		beforeDenial := now.Add(-40 * time.Minute)
		clusters, err = f.eng.CollectSignals(t.Context(), r, domain.TimeRange{From: now.Add(-24 * time.Hour), To: beforeDenial}, beforeDenial)
		if err != nil || len(clusters) != 1 || clusters[0].WeightedCount != 3.5 {
			return fmt.Errorf("before denial, clusters = %+v, err = %v", clusters, err)
		}
		triggers, err = f.eng.CheckProposerTriggers(t.Context(), r, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(triggers) != 1 || triggers[0].Cluster.WeightedCount != 3.0 {
		t.Fatalf("triggers = %+v, want 1 with weight 3.0", triggers)
	}

	// G2: the proposer brief carries the signal cluster itself (the dossiers and
	// pattern that triggered it) and tells the agent not to go looking elsewhere
	// for context (SPEC §1.4: Proposer is "bounded to the signal cluster").
	brief := triggers[0].Brief
	for _, want := range []string{"d-1", "d-2", "weighted_count=3.00", "do not explore the repository"} {
		if !strings.Contains(brief, want) {
			t.Fatalf("proposer brief missing %q:\n%s", want, brief)
		}
	}

	// Weekly cap (3 proposals within 7 days) throttles CheckProposerTriggers and CreateProposal.
	for i := 1; i <= 3; i++ {
		f.update(func(tx store.Tx) error {
			_, err := f.eng.CreateProposal(t.Context(), tx, proposer, evolution.ProposalDraft{
				Track: domain.TrackPolicyPack, Layer: domain.LayerPolicy, LadderRung: domain.LadderProbe,
				Title: fmt.Sprintf("Probe %d", i), NamedFailures: []domain.ID{"d-1", "d-2"},
				Diff: domain.PolicyDiff{
					AddVerifierScripts: []domain.VerifierScript{{ID: domain.ID(fmt.Sprintf("v-%d", i)), Name: "check", Tags: []string{"go"}, Spec: "go test ./..."}},
				},
			}, now.Add(time.Duration(i)*time.Minute))
			return err
		})
	}
	f.update(func(tx store.Tx) error {
		if _, err := f.eng.CreateProposal(t.Context(), tx, proposer, evolution.ProposalDraft{
			Track: domain.TrackPolicyPack, Layer: domain.LayerPolicy, LadderRung: domain.LadderProbe,
			Title: "Probe 4 throttled", NamedFailures: []domain.ID{"d-1", "d-2"},
			Diff: domain.PolicyDiff{
				AddVerifierScripts: []domain.VerifierScript{{ID: "v-4", Name: "check", Tags: []string{"go"}, Spec: "go test ./..."}},
			},
		}, now.Add(4*time.Minute)); !errors.Is(err, evolution.ErrProposalThrottled) {
			return fmt.Errorf("4th weekly proposal err = %v, want ErrProposalThrottled", err)
		}
		trigs, err := f.eng.CheckProposerTriggers(t.Context(), tx, now.Add(5*time.Minute))
		if err != nil || len(trigs) != 0 {
			return fmt.Errorf("expected 0 triggers when weekly cap hit, got %+v err=%v", trigs, err)
		}
		return nil
	})
}

// The proposer brief must carry the exact draft schema so the model cannot drift into writing
// a unified-diff string for diff (SPEC §6.9–§6.10): every worked example embedded in the brief
// is produced by json.Marshal of a real ProposalDraft and must decode back into one whose diff
// is non-empty and matches its declared layer.
func TestProposerBriefExampleDraftDecodes(t *testing.T) {
	f := newEvoFixture(t)
	now := baseTime.Add(48 * time.Hour)
	f.insertDossier(domain.Dossier{ID: "d-1", State: domain.DossierDelivered})
	f.insertDossier(domain.Dossier{ID: "d-2", State: domain.DossierDelivered})
	f.seedSignalCluster("d-1", "d-2", now)

	var brief string
	if err := f.db.View(t.Context(), func(r store.Reader) error {
		triggers, err := f.eng.CheckProposerTriggers(t.Context(), r, now)
		if err != nil {
			return err
		}
		if len(triggers) == 0 {
			return errors.New("expected at least one proposer trigger")
		}
		brief = triggers[0].Brief
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	examples := extractJSONObjects(brief)
	if len(examples) < 2 {
		t.Fatalf("expected >=2 example drafts embedded in the brief, found %d:\n%s", len(examples), brief)
	}
	for _, raw := range examples {
		var draft evolution.ProposalDraft
		if err := json.Unmarshal(raw, &draft); err != nil {
			t.Fatalf("example draft does not decode as evolution.ProposalDraft: %v\nexample:\n%s", err, raw)
		}
		if reflect.DeepEqual(draft.Diff, domain.PolicyDiff{}) {
			t.Fatalf("example draft has an empty diff:\n%s", raw)
		}
		if err := evolution.ProposalLayerError(draft.Layer, draft.Diff, domain.PolicyPackPayload{}); err != nil {
			t.Fatalf("example draft diff does not match its declared layer %q: %v\n%s", draft.Layer, err, raw)
		}
	}
}

// extractJSONObjects finds every top-level balanced {...} object in s, in order.
func extractJSONObjects(s string) [][]byte {
	var out [][]byte
	depth, start := 0, -1
	inString, escaped := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{':
			if depth == 0 {
				start = i
			}
			depth++
		case '}':
			depth--
			if depth == 0 && start >= 0 {
				out = append(out, []byte(s[start:i+1]))
				start = -1
			}
		}
	}
	return out
}

func TestTriggerMatchesProposal(t *testing.T) {
	recurring := evolution.ProposerTrigger{Cluster: evolution.SignalCluster{DossierIDs: []domain.ID{"d1", "d2", "d3"}}}
	stale := evolution.ProposerTrigger{DeletesRuleID: new(domain.ID("stale"))}
	for _, tc := range []struct {
		trigger  evolution.ProposerTrigger
		proposal domain.Proposal
		match    bool
	}{
		{recurring, domain.Proposal{NamedFailures: []domain.ID{"d1", "d3"}}, true},
		{recurring, domain.Proposal{NamedFailures: []domain.ID{"d1", "other"}}, false},
		{recurring, domain.Proposal{}, false},
		{recurring, domain.Proposal{DeletesRuleID: stale.DeletesRuleID, NamedFailures: []domain.ID{"d1", "d3"}}, false},
		{stale, domain.Proposal{DeletesRuleID: stale.DeletesRuleID}, true},
		{stale, domain.Proposal{DeletesRuleID: new(domain.ID("other"))}, false},
		{stale, domain.Proposal{NamedFailures: []domain.ID{"d1", "d3"}}, false},
	} {
		if got := tc.trigger.MatchesProposal(tc.proposal); got != tc.match {
			t.Errorf("trigger %+v matches proposal %+v = %v, want %v", tc.trigger, tc.proposal, got, tc.match)
		}
	}
}

func TestProposalFunnelReplayShadowAndExpiry(t *testing.T) {
	f := newEvoFixture(t)
	now := baseTime.Add(time.Hour)
	f.insertDossier(domain.Dossier{ID: "d-1", State: domain.DossierRunning})
	f.insertDossier(domain.Dossier{ID: "d-2", State: domain.DossierRunning})
	f.seedSignalCluster("d-1", "d-2", now)

	// 1. Forbidden-zone target rejected for non-human proposer; 50-confirmed gate blocks global rule.
	f.update(func(tx store.Tx) error {
		if _, err := f.eng.CreateProposal(t.Context(), tx, proposer, evolution.ProposalDraft{
			Track: domain.TrackPolicyPack, Layer: domain.LayerPolicy, LadderRung: domain.LadderProbe,
			Title: "Sneak forbidden threshold", NamedFailures: []domain.ID{"d-1", "d-2"},
			Diff: domain.PolicyDiff{TargetFields: []string{"meta_overhead_cap"}},
		}, now); !errors.Is(err, genome.ErrForbiddenZone) {
			return fmt.Errorf("forbidden proposal err = %v, want ErrForbiddenZone", err)
		}
		if _, err := f.eng.CreateProposal(t.Context(), tx, proposer, evolution.ProposalDraft{
			Track: domain.TrackPolicyPack, Layer: domain.LayerPolicy, LadderRung: domain.LadderGlobalRule,
			SkipJustification: "needs global rule", Title: "Global rule too early", NamedFailures: []domain.ID{"d-1", "d-2"},
			Diff: domain.PolicyDiff{AddGlobalRules: []domain.GlobalRule{{ID: "r-1", Text: "Always check errors"}}},
		}, now); !errors.Is(err, evolution.ErrProposalThrottled) {
			return fmt.Errorf("global rule before 50 confirmed err = %v, want ErrProposalThrottled", err)
		}
		return nil
	})

	// Seed eval cases for replay: positive cases tagged "missing_tests" + 1 negative control.
	f.update(func(tx store.Tx) error {
		for _, ec := range []domain.EvalCase{
			{ID: "ec-1", DossierID: "d-1", Source: domain.EvalSourceCorrection, Category: domain.EvalCategoryExecutionDefect, ExpectedFinding: true, Description: "missing tests 1", PatternTags: []string{"missing_tests"}, RecordedAt: baseTime, CuratedBy: human, CreatedAt: baseTime},
			{ID: "ec-2", DossierID: "d-2", Source: domain.EvalSourceCorrection, Category: domain.EvalCategoryExecutionDefect, ExpectedFinding: true, Description: "missing tests 2", PatternTags: []string{"missing_tests"}, RecordedAt: baseTime, CuratedBy: human, CreatedAt: baseTime},
			{ID: "ec-neg", DossierID: "d-1", Source: domain.EvalSourceBlindSample, Category: domain.EvalCategoryOverBuilding, ExpectedFinding: false, Description: "clean", PatternTags: []string{"clean_case"}, RecordedAt: baseTime, CuratedBy: human, CreatedAt: baseTime},
		} {
			dID := ec.DossierID
			if err := tx.InsertEvalCase(t.Context(), ec, f.ev(domain.EventEvalCaseRecorded, domain.EntityEvalCase, ec.ID, &dID, baseTime)); err != nil {
				return err
			}
		}
		return nil
	})

	// 2. Offline replay failure rejects proposal (candidate matches zero positive cases).
	var failProp, passProp domain.Proposal
	f.update(func(tx store.Tx) error {
		var err error
		failProp, err = f.eng.CreateProposal(t.Context(), tx, proposer, evolution.ProposalDraft{
			Track: domain.TrackPolicyPack, Layer: domain.LayerPolicy, LadderRung: domain.LadderProbe,
			Title: "Unrelated probe", NamedFailures: []domain.ID{"d-1", "d-2"},
			Diff: domain.PolicyDiff{
				AddVerifierScripts: []domain.VerifierScript{{ID: "vs-miss", Name: "unrelated", Tags: []string{"unrelated_tag"}, Spec: "true"}},
			},
		}, now)
		if err != nil {
			return err
		}
		failProp, err = f.eng.RunOfflineReplay(t.Context(), tx, failProp.ID, now.Add(time.Minute))
		if err != nil || failProp.State != domain.ProposalRejected || failProp.ReplayReport == nil || failProp.ReplayReport.Passed {
			return fmt.Errorf("expected replay failure -> rejected, got %+v err=%v", failProp, err)
		}

		// Matching probe passes offline replay -> enters ProposalShadowing.
		passProp, err = f.eng.CreateProposal(t.Context(), tx, proposer, evolution.ProposalDraft{
			Track: domain.TrackPolicyPack, Layer: domain.LayerPolicy, LadderRung: domain.LadderProbe,
			Title: "Test probe", NamedFailures: []domain.ID{"d-1", "d-2"},
			Diff: domain.PolicyDiff{
				AddVerifierScripts: []domain.VerifierScript{{ID: "vs-hit", Name: "tests", Tags: []string{"missing_tests"}, Spec: "go test ./..."}},
			},
		}, now.Add(2*time.Minute))
		if err != nil {
			return err
		}
		passProp, err = f.eng.RunOfflineReplay(t.Context(), tx, passProp.ID, now.Add(3*time.Minute))
		if err != nil || passProp.State != domain.ProposalShadowing || passProp.ReplayReport == nil || !passProp.ReplayReport.Passed {
			return fmt.Errorf("expected replay pass -> shadowing, got %+v err=%v", passProp, err)
		}
		return nil
	})

	// 3. Insert an active shadow run on passProp, then verify ExpireProposals after 14d cancels the shadow run (no defer state).
	f.update(func(tx store.Tx) error {
		baseRun := domain.Run{ID: "r-base", DossierID: ptr(domain.ID("d-1")), Role: domain.RunWorker, Runtime: "fake", NodeID: "n1", LeaseEpoch: 1, IntentRev: 1, StartedAt: now, EndedAt: ptr(now.Add(time.Minute)), Outcome: ptr(domain.RunSucceeded)}
		if err := tx.InsertRun(t.Context(), baseRun, f.ev(domain.EventRunStarted, domain.EntityRun, baseRun.ID, baseRun.DossierID, now)); err != nil {
			return err
		}
		shdRun := domain.Run{ID: "r-shd-open", DossierID: ptr(domain.ID("d-1")), Role: domain.RunWorker, Runtime: "fake", LeaseEpoch: 0, IntentRev: 1, ShadowProposalID: ptr(passProp.ID), ShadowOfRunID: ptr(baseRun.ID), StartedAt: now.Add(4 * time.Minute)}
		if err := tx.InsertRun(t.Context(), shdRun, f.ev(domain.EventRunQueued, domain.EntityRun, shdRun.ID, shdRun.DossierID, now.Add(4*time.Minute))); err != nil {
			return err
		}
		// Record one non-improving shadow observation -> ShadowReport.Passed == false.
		_, updated, err := f.eng.RecordShadowObservation(t.Context(), tx, evolution.ShadowObservationDraft{
			ProposalID: passProp.ID, DossierID: "d-1", BaselineRunID: "r-base", ShadowRunID: "r-shd-open",
			BaselineFirstPass: true, ShadowFirstPass: false, BaselineCost: ptr(1.0), ShadowCost: ptr(1.5),
			BaselineBlockingP0P1: 0, ShadowBlockingP0P1: 1,
		}, now.Add(5*time.Minute))
		if err != nil || updated.ShadowReport == nil || updated.ShadowReport.Passed {
			return fmt.Errorf("expected non-improving shadow report Passed=false, got %+v err=%v", updated, err)
		}
		expired, err := f.eng.ExpireProposals(t.Context(), tx, now.Add(evolution.ProposalExpiry+time.Hour))
		if err != nil || len(expired) != 1 || expired[0].State != domain.ProposalExpired {
			return fmt.Errorf("ExpireProposals = (%+v, %v)", expired, err)
		}
		gotRun, err := tx.Run(t.Context(), "r-shd-open")
		if err != nil || gotRun.Outcome == nil || *gotRun.Outcome != domain.RunCancelled {
			return fmt.Errorf("expired proposal must cancel queued shadow run, got %+v err=%v", gotRun, err)
		}
		return nil
	})
}

// TestRouterOverflowProposalNarrowDiff covers SPEC §6.7: recurring step-cap overflow on the
// same arm clusters into a routing-layer proposer trigger, and a proposal carrying only the
// narrow RouterWeightAdjustments diff for that arm passes offline replay (which cannot observe
// a router-weight change directly through BriefContext, matching how threshold-only diffs
// already replay).
func TestRouterOverflowProposalNarrowDiff(t *testing.T) {
	f := newEvoFixture(t)
	f.insertDossier(domain.Dossier{ID: "d-1", State: domain.DossierRunning})
	f.insertDossier(domain.Dossier{ID: "d-2", State: domain.DossierRunning})

	// Past the 2-week shadow cold start, the very first observation for a new arm can
	// already exceed the step cap (target vs. the 0.5 default prior).
	live := baseTime.Add(genome.ShadowColdStartWindow + 24*time.Hour)
	f.update(func(tx store.Tx) error {
		_, autonomy, err := genome.ReadAutonomyPolicy(t.Context(), tx, "")
		if err != nil {
			return err
		}
		on := true
		autonomy.LearnedRouting = &on
		_, err = f.gm.PromotePolicyPack(t.Context(), tx, human, genome.PromotePolicyRequest{
			Layer: domain.LayerPolicy, LadderRung: domain.LadderProbe, Diff: domain.PolicyDiff{Autonomy: &autonomy},
		}, live)
		return err
	})
	for i, dossierID := range []domain.ID{"d-1", "d-2", "d-1"} {
		f.update(func(tx store.Tx) error {
			_, applied, err := f.gm.UpdateRouterState(t.Context(), tx, genome.RouterUpdateInput{
				Run:         domain.Run{ID: domain.ID(fmt.Sprintf("run-%d", i)), Role: domain.RunWorker, Runtime: "claude", Model: ptr("sonnet")},
				Dossier:     domain.Dossier{ID: dossierID},
				FirstPassOK: true,
				Now:         live.Add(time.Duration(i) * 24 * time.Hour),
			})
			if err != nil || !applied {
				return fmt.Errorf("UpdateRouterState %d: applied=%v err=%v", i, applied, err)
			}
			return nil
		})
	}

	now := live.Add(3 * 24 * time.Hour)
	var triggers []evolution.ProposerTrigger
	if err := f.db.View(t.Context(), func(r store.Reader) error {
		var err error
		triggers, err = f.eng.CheckProposerTriggers(t.Context(), r, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var overflow *evolution.ProposerTrigger
	for i, trig := range triggers {
		if trig.Cluster.Kind == evolution.SignalRouterOverflow {
			overflow = &triggers[i]
		}
	}
	if overflow == nil {
		t.Fatalf("expected a router_overflow trigger among %+v", triggers)
	}
	if overflow.SuggestedRung != domain.LadderRouting || overflow.Cluster.WeightedCount != 3 ||
		len(overflow.Cluster.DossierIDs) != 2 {
		t.Fatalf("router_overflow trigger = %+v, want rung=routing weighted_count=3 across 2 dossiers", overflow)
	}
	bucket := "tier=-|task=-|tags=-|role=worker"
	wantPattern := "router_overflow:arm:" + bucket + "|claude|sonnet"
	if overflow.Cluster.PatternKey != wantPattern {
		t.Fatalf("pattern key = %q, want %q", overflow.Cluster.PatternKey, wantPattern)
	}

	f.update(func(tx store.Tx) error {
		return tx.InsertEvalCase(t.Context(), domain.EvalCase{
			ID: "ec-overflow", DossierID: "d-1", Source: domain.EvalSourceCorrection,
			Category: domain.EvalCategoryExecutionDefect, ExpectedFinding: true,
			Description: "fast-track weight stayed clamped below the learned target", RecordedAt: baseTime, CuratedBy: human, CreatedAt: baseTime,
		}, f.ev(domain.EventEvalCaseRecorded, domain.EntityEvalCase, "ec-overflow", ptr(domain.ID("d-1")), baseTime))
	})

	var prop domain.Proposal
	f.update(func(tx store.Tx) error {
		var err error
		prop, err = f.eng.CreateProposal(t.Context(), tx, proposer, evolution.ProposalDraft{
			Track: domain.TrackPolicyPack, Layer: domain.LayerRouting, LadderRung: domain.LadderRouting,
			SkipJustification: "router overflow evidence", Title: "Correct claude|sonnet step-cap overflow",
			NamedFailures: []domain.ID{"d-1", "d-2"},
			Diff: domain.PolicyDiff{RouterWeightAdjustments: []domain.RouterWeightAdjustment{
				{Bucket: bucket, Runtime: "claude", Model: "sonnet", Weight: 0.85},
			}},
		}, now)
		return err
	})
	if prop.State != domain.ProposalDraft || prop.Layer != domain.LayerRouting {
		t.Fatalf("CreateProposal = %+v", prop)
	}

	f.update(func(tx store.Tx) error {
		var err error
		prop, err = f.eng.RunOfflineReplay(t.Context(), tx, prop.ID, now.Add(time.Minute))
		return err
	})
	if prop.State != domain.ProposalShadowing || prop.ReplayReport == nil || !prop.ReplayReport.Passed {
		t.Fatalf("expected the narrow router-weight diff to pass replay via the structural-change path, got %+v", prop)
	}
}

// readyShadowProposal drives a proposal through replay and a passing paired shadow observation,
// leaving it in the shadowing state so StartExperiment can promote it to an online canary.
func (f *evoFixture) readyShadowProposal(layer domain.EvolutionLayer, title string, at time.Time) domain.Proposal {
	f.t.Helper()
	var prop domain.Proposal
	f.update(func(tx store.Tx) error {
		var err error
		ecID := f.ids.NewID()
		dID := domain.ID("d-seed-1")
		tag := "tag-" + string(ecID)
		if err := tx.InsertEvalCase(f.t.Context(), domain.EvalCase{
			ID: ecID, DossierID: dID, Source: domain.EvalSourceCorrection, Category: domain.EvalCategoryExecutionDefect,
			ExpectedFinding: true, Description: title, PatternTags: []string{tag}, RecordedAt: baseTime, CuratedBy: human, CreatedAt: baseTime,
		}, f.ev(domain.EventEvalCaseRecorded, domain.EntityEvalCase, ecID, &dID, baseTime)); err != nil {
			return err
		}
		diff := domain.PolicyDiff{
			AddVerifierScripts: []domain.VerifierScript{{ID: f.ids.NewID(), Name: title, Tags: []string{tag}, Spec: "true"}},
		}
		if layer == domain.LayerAudit {
			diff = domain.PolicyDiff{UpsertLenses: []domain.Lens{{
				ID: f.ids.NewID(), Kind: "audit", Name: title, Prompt: title, Tags: []string{tag}, Active: true,
			}}}
		}
		prop, err = f.eng.CreateProposal(f.t.Context(), tx, human, evolution.ProposalDraft{
			Track: domain.TrackPolicyPack, Layer: layer, LadderRung: domain.LadderProbe,
			Title: title, NamedFailures: []domain.ID{"d-seed-1", "d-seed-2"}, Diff: diff,
		}, at)
		if err != nil {
			return err
		}
		prop, err = f.eng.RunOfflineReplay(f.t.Context(), tx, prop.ID, at.Add(time.Minute))
		if err != nil {
			return err
		}
		baseRun := domain.Run{ID: f.ids.NewID(), DossierID: ptr(dID), Role: domain.RunWorker, Runtime: "fake", NodeID: "n1", LeaseEpoch: 1, IntentRev: 1, StartedAt: at, EndedAt: ptr(at.Add(time.Second)), Outcome: ptr(domain.RunSucceeded)}
		shdRun := domain.Run{ID: f.ids.NewID(), DossierID: ptr(dID), Role: domain.RunWorker, Runtime: "fake", NodeID: "n1", LeaseEpoch: 1, IntentRev: 1, ShadowProposalID: ptr(prop.ID), ShadowOfRunID: ptr(baseRun.ID), StartedAt: at, EndedAt: ptr(at.Add(time.Second)), Outcome: ptr(domain.RunSucceeded)}
		if err := tx.InsertRun(f.t.Context(), baseRun, f.ev(domain.EventRunStarted, domain.EntityRun, baseRun.ID, baseRun.DossierID, at)); err != nil {
			return err
		}
		if err := tx.InsertRun(f.t.Context(), shdRun, f.ev(domain.EventRunStarted, domain.EntityRun, shdRun.ID, shdRun.DossierID, at)); err != nil {
			return err
		}
		_, prop, err = f.eng.RecordShadowObservation(f.t.Context(), tx, evolution.ShadowObservationDraft{
			ProposalID: prop.ID, DossierID: dID, BaselineRunID: baseRun.ID, ShadowRunID: shdRun.ID,
			BaselineFirstPass: false, ShadowFirstPass: true, BaselineCost: ptr(2.0), ShadowCost: ptr(1.0),
			InstructionPinDeviation: domain.Measured(false, at),
			BaselineBlockingP0P1:    1, ShadowBlockingP0P1: 0,
		}, at.Add(2*time.Minute))
		return err
	})
	return prop
}

func TestCanaryIsolationITTStopLossAndWindowExpiry(t *testing.T) {
	f := newEvoFixture(t)
	now := baseTime.Add(time.Hour)
	f.insertDossier(domain.Dossier{ID: "d-seed-1", State: domain.DossierRunning})
	f.insertDossier(domain.Dossier{ID: "d-seed-2", State: domain.DossierRunning})
	f.seedSignalCluster("d-seed-1", "d-seed-2", now)

	pPolicy := f.readyShadowProposal(domain.LayerPolicy, "Policy canary", now)
	pAudit := f.readyShadowProposal(domain.LayerAudit, "Audit canary", now.Add(5*time.Minute))

	// 1. CanaryShare > 0.5 rejected; valid policy canary starts; concurrent audit canary rejected (no execution+audit co-evolution).
	var exp domain.Experiment
	f.update(func(tx store.Tx) error {
		if _, err := f.eng.StartExperiment(t.Context(), tx, human, evolution.StartExperimentRequest{
			ProposalID: pPolicy.ID, CanaryShare: 0.6, MinMeaningfulEffect: 0.05, StopLossLine: 0.2, ObservationWindow: 24 * time.Hour,
		}, now.Add(10*time.Minute)); err == nil {
			return errors.New("expected error for CanaryShare > 0.5")
		}
		var err error
		exp, err = f.eng.StartExperiment(t.Context(), tx, human, evolution.StartExperimentRequest{
			ProposalID: pPolicy.ID, CanaryShare: 0.5, MinMeaningfulEffect: 0.05, StopLossLine: 0.15, ObservationWindow: 24 * time.Hour,
		}, now.Add(10*time.Minute))
		if err != nil {
			return err
		}
		if _, err := f.eng.StartExperiment(t.Context(), tx, human, evolution.StartExperimentRequest{
			ProposalID: pAudit.ID, CanaryShare: 0.1, MinMeaningfulEffect: 0.05, StopLossLine: 0.15, ObservationWindow: 24 * time.Hour,
		}, now.Add(11*time.Minute)); !errors.Is(err, evolution.ErrExperimentConflict) {
			return fmt.Errorf("co-evolving policy+audit err = %v, want ErrExperimentConflict", err)
		}
		return nil
	})

	// 2. Enroll treatment and control dossiers and trip stop-loss via escaped defects on treatment dossiers.
	treatmentCount := 0
	for i := 0; i < 30 && treatmentCount < 6; i++ {
		krID := domain.ID(fmt.Sprintf("kr-exp-%02d", i))
		dID := domain.ID(fmt.Sprintf("d-exp-%02d", i))
		f.update(func(tx store.Tx) error {
			kr := domain.KeyResult{ID: krID, ObjectiveID: "obj-1", Title: string(krID), CreatedBy: human, CreatedAt: now}
			return tx.InsertKeyResult(t.Context(), kr, f.ev(domain.EventOKREntered, domain.EntityKeyResult, krID, nil, now))
		})
		d := domain.Dossier{
			ID: dID, KRID: krID, State: domain.DossierConfirmed, ConfirmedAt: ptr(now.Add(20 * time.Minute)),
			CreatedAt: now.Add(15 * time.Minute), LastEventAt: now.Add(20 * time.Minute),
		}
		f.insertDossier(d)
		f.update(func(tx store.Tx) error {
			_, assign, err := f.eng.AssignDossier(t.Context(), tx, d, now.Add(15*time.Minute))
			if err != nil || assign == nil {
				return fmt.Errorf("AssignDossier(%s): %+v %v", dID, assign, err)
			}
			evAssign := f.ev(domain.EventExperimentStarted, domain.EntityExperiment, assign.ExperimentID, &dID, now.Add(15*time.Minute))
			if err := tx.InsertExperimentAssignment(t.Context(), *assign, evAssign); err != nil {
				return err
			}
			if assign.Arm == domain.ArmTreatment {
				treatmentCount++
				ev := f.ev(domain.EventDefectReported, domain.EntityDossier, dID, &dID, now.Add(25*time.Minute))
				ev.Detail.ReasonCode = "regression"
				if err := tx.AppendEvent(t.Context(), ev); err != nil {
					return err
				}
				if treatmentCount == 1 {
					cutoff := now.Add(30 * time.Minute)
					for i, denial := range []time.Time{cutoff, cutoff.Add(time.Microsecond)} {
						id := domain.ID(fmt.Sprintf("canary-verdict-%d", i))
						v := domain.Verdict{
							ID: id, DossierID: dID, ArtifactSHA256: artHash, IntentRev: 1,
							Decision: domain.DecisionReject, Provenance: domain.VerdictHumanRelayed,
							Principal: l3Actor, OnBehalfOf: &human.ID, SourceMsgID: string(id), Quote: "check behavior",
							IdempotencyKey: string(id), Unsolicited: true, CreatedAt: cutoff, DeniedAt: &denial,
						}
						ev := f.ev(domain.EventVerdictRecorded, domain.EntityVerdict, id, &dID, cutoff)
						ev.Detail.ActiveCorrection = true
						if err := tx.InsertVerdict(t.Context(), v, ev); err != nil {
							return err
						}
					}
				}
			}
			return nil
		})
	}
	if treatmentCount < 5 {
		t.Fatalf("enrolled only %d treatment dossiers, need >=5 to trip stop-loss", treatmentCount)
	}

	// EvaluateExperiments trips stop-loss -> ExperimentStopped and ProposalRejected.
	f.update(func(tx store.Tx) error {
		reports, err := f.eng.EvaluateExperiments(t.Context(), tx, now.Add(30*time.Minute))
		if err != nil || len(reports) != 1 || !reports[0].StopLossTripped || reports[0].Passed {
			return fmt.Errorf("expected stop-loss trip, got reports=%+v err=%v", reports, err)
		}
		if reports[0].Treatment.ActiveCorrections != 1 {
			return fmt.Errorf("expected exactly one relayed correction at the cutoff, got %+v", reports[0].Treatment)
		}
		gotExp, err := tx.Experiment(t.Context(), exp.ID)
		if err != nil || gotExp.State != domain.ExperimentStopped {
			return fmt.Errorf("experiment state = %s, want stopped (err=%v)", gotExp.State, err)
		}
		gotProp, err := tx.Proposal(t.Context(), pPolicy.ID)
		if err != nil || gotProp.State != domain.ProposalRejected {
			return fmt.Errorf("proposal state = %s, want rejected (err=%v)", gotProp.State, err)
		}
		return nil
	})

	// 3. Now start pAudit canary and let observation window expire with insufficient evidence -> ExperimentFailed + ProposalRejected.
	f.update(func(tx store.Tx) error {
		exp2, err := f.eng.StartExperiment(t.Context(), tx, human, evolution.StartExperimentRequest{
			ProposalID: pAudit.ID, CanaryShare: 0.2, MinMeaningfulEffect: 0.05, StopLossLine: 0.25, ObservationWindow: 24 * time.Hour,
		}, now.Add(time.Hour))
		if err != nil {
			return err
		}
		reports, err := f.eng.EvaluateExperiments(t.Context(), tx, now.Add(26*time.Hour))
		if err != nil || len(reports) != 1 || reports[0].Passed {
			return fmt.Errorf("expected window-expiry fail, got reports=%+v err=%v", reports, err)
		}
		gotExp, err := tx.Experiment(t.Context(), exp2.ID)
		if err != nil || gotExp.State != domain.ExperimentFailed {
			return fmt.Errorf("expired experiment state = %s, want failed (err=%v)", gotExp.State, err)
		}
		gotProp, err := tx.Proposal(t.Context(), pAudit.ID)
		if err != nil || gotProp.State != domain.ProposalRejected {
			return fmt.Errorf("expired proposal state = %s, want rejected (err=%v)", gotProp.State, err)
		}
		return nil
	})
}

// A candidate can accumulate plenty of confirmed enrollments that would clear sample
// sufficiency and the non-inferiority tests, yet every one of those dossiers ran under a
// deviated pin so the candidate was never actually in force. That is not a measured tie; it
// is uninformative, and it must not promote (SPEC §6.6).
func TestCanaryUninformativeWhenCandidateNeverInForce(t *testing.T) {
	testCanaryExposure(t, true, false)
}

func TestCanaryPassesWithoutInstructionDigests(t *testing.T) {
	testCanaryExposure(t, false, false)
}

func TestCanaryBlocksWhenPoolDigestChanges(t *testing.T) {
	testCanaryExposure(t, false, true)
}

func testCanaryExposure(t *testing.T, policyDeviation, instructionDrift bool) {
	t.Helper()
	f := newEvoFixture(t)
	now := baseTime.Add(time.Hour)
	f.insertDossier(domain.Dossier{ID: "d-seed-1", State: domain.DossierRunning})
	f.insertDossier(domain.Dossier{ID: "d-seed-2", State: domain.DossierRunning})
	f.seedSignalCluster("d-seed-1", "d-seed-2", now)

	prop := f.readyShadowProposal(domain.LayerPolicy, "Canary exposure", now)
	var exp domain.Experiment
	f.update(func(tx store.Tx) error {
		var err error
		exp, err = f.eng.StartExperiment(t.Context(), tx, human, evolution.StartExperimentRequest{
			ProposalID: prop.ID, CanaryShare: 0.5, MinMeaningfulEffect: 0.05, StopLossLine: 0.2, ObservationWindow: 24 * time.Hour,
		}, now.Add(10*time.Minute))
		return err
	})

	// Each dossier has its own assignment cluster. Control receives defects and corrections.
	enrolled := map[domain.ExperimentArm]int{}
	for i := 0; i < 80 && (enrolled[domain.ArmControl] < 12 || enrolled[domain.ArmTreatment] < 12); i++ {
		krID := domain.ID(fmt.Sprintf("kr-dev-%02d", i))
		dID := domain.ID(fmt.Sprintf("d-dev-%02d", i))
		assignedAt := now.Add(15 * time.Minute)
		confirmedAt := now.Add(20 * time.Minute)
		f.update(func(tx store.Tx) error {
			kr := domain.KeyResult{ID: krID, ObjectiveID: "obj-1", Title: string(krID), CreatedBy: human, CreatedAt: now}
			return tx.InsertKeyResult(t.Context(), kr, f.ev(domain.EventOKREntered, domain.EntityKeyResult, krID, nil, now))
		})
		d := domain.Dossier{
			ID: dID, KRID: krID, State: domain.DossierConfirmed, ConfirmedAt: ptr(confirmedAt),
			CreatedAt: assignedAt, LastEventAt: confirmedAt,
		}
		f.insertDossier(d)
		f.update(func(tx store.Tx) error {
			_, assign, err := f.eng.AssignDossier(t.Context(), tx, d, assignedAt)
			if err != nil || assign == nil {
				return fmt.Errorf("AssignDossier(%s): %+v %v", dID, assign, err)
			}
			if err := tx.InsertExperimentAssignment(t.Context(), *assign,
				f.ev(domain.EventExperimentStarted, domain.EntityExperiment, assign.ExperimentID, &dID, assignedAt)); err != nil {
				return err
			}
			enrolled[assign.Arm]++
			pin, cost := assign.AssignedPolicyVer, 2.0
			if assign.Arm == domain.ArmControl {
				ev := f.ev(domain.EventDefectReported, domain.EntityDossier, dID, &dID, confirmedAt)
				ev.Detail.ActiveCorrection = true
				if err := tx.AppendEvent(t.Context(), ev); err != nil {
					return err
				}
			} else {
				cost = 1.0
				if policyDeviation {
					pin = "policy-vDEVIATED"
				}
			}
			pool, digest, started := domain.ID("alice"), "", assignedAt
			if instructionDrift {
				digest = string(assign.Arm)
				if assign.Arm == domain.ArmTreatment {
					switch enrolled[assign.Arm] {
					case 1:
						// This run is inserted first but starts later.
						digest, started = "changed", assignedAt.Add(time.Minute)
					case 2:
						pool, digest = "bob", "other pool"
					case 3:
						digest = ""
					}
				}
			}
			run := domain.Run{
				ID: f.ids.NewID(), DossierID: ptr(dID), Role: domain.RunWorker, Runtime: "fake", NodeID: "n1",
				PoolID: pool, LeaseEpoch: 1, IntentRev: 1, PolicyPackVer: pin, InstructionSurfaceDigest: digest, StartedAt: started,
				EndedAt: ptr(confirmedAt), Cost: ptr(cost), CostBasis: ptr(domain.BasisMeasured), Outcome: ptr(domain.RunSucceeded),
			}
			return tx.InsertRun(t.Context(), run, f.ev(domain.EventRunStarted, domain.EntityRun, run.ID, &dID, assignedAt))
		})
	}
	if enrolled[domain.ArmControl] < 12 || enrolled[domain.ArmTreatment] < 12 {
		t.Fatalf("fixture did not reach sample sufficiency in both arms: %v", enrolled)
	}

	f.update(func(tx store.Tx) error {
		reports, err := f.eng.EvaluateExperiments(t.Context(), tx, now.Add(26*time.Hour))
		if err != nil || len(reports) != 1 {
			return fmt.Errorf("evaluate: reports=%+v err=%v", reports, err)
		}
		r := reports[0]
		if !policyDeviation {
			drift, unavailable := 0, enrolled[domain.ArmTreatment]
			if instructionDrift {
				drift, unavailable = 1, 1
			}
			if r.Passed == instructionDrift || r.InsufficientSample != instructionDrift ||
				r.Control.InstructionDeviationCount != 0 || r.Treatment.InstructionDeviationCount != drift ||
				r.Treatment.InstructionUnavailableCount != unavailable {
				return fmt.Errorf("unexpected canary report: %+v", r)
			}
			return nil
		}
		if r.Summary != "uninformative" {
			return fmt.Errorf("summary = %q, want uninformative (report=%+v)", r.Summary, r)
		}
		if r.Passed {
			return fmt.Errorf("uninformative experiment must not pass: %+v", r)
		}
		if r.InsufficientSample {
			return fmt.Errorf("sample should be sufficient so the gate is the only blocker: %+v", r)
		}
		if r.Treatment.ActivatedCount != 0 {
			return fmt.Errorf("treatment activation = %d, want 0 (all runs deviated)", r.Treatment.ActivatedCount)
		}
		if r.Control.ActivatedCount != r.Control.EnrolledCount || r.Control.ActivatedCount == 0 {
			return fmt.Errorf("control should be fully activated, got %d of %d", r.Control.ActivatedCount, r.Control.EnrolledCount)
		}
		gotExp, err := tx.Experiment(t.Context(), exp.ID)
		if err != nil || gotExp.State != domain.ExperimentFailed {
			return fmt.Errorf("experiment state = %s, want failed (err=%v)", gotExp.State, err)
		}
		gotProp, err := tx.Proposal(t.Context(), prop.ID)
		if err != nil || gotProp.State != domain.ProposalRejected || gotProp.PromotedGenomeVer != nil {
			return fmt.Errorf("proposal state = %s promoted=%v, want rejected and never promoted (err=%v)", gotProp.State, gotProp.PromotedGenomeVer, err)
		}
		return nil
	})
}

func TestTrackStatusRecordingOnly(t *testing.T) {
	f := newEvoFixture(t)
	until := baseTime.Add(genome.ShadowColdStartWindow)
	var view domain.EvolutionView
	if err := f.db.View(t.Context(), func(r store.Reader) error {
		active, err := f.gm.Active(t.Context(), r, domain.TrackRouterState)
		if err != nil {
			return err
		}
		view, err = evolution.WithTrackStatus(t.Context(), r, domain.EvolutionView{
			ColdStartActive: true, ColdStartUntil: &until, ActiveRouter: &active,
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	got := view.TrackStatus[domain.TrackRouterState]
	if !strings.Contains(strings.ToLower(got), "recording only") || !strings.Contains(got, "teuet autonomy set --learned-routing on") {
		t.Fatalf("router track status = %q, want recording only and switch-on command", got)
	}
	if strings.Contains(strings.ToLower(got), "until") {
		t.Fatalf("router track status must not say until: %q", got)
	}
}

func TestCollectSignalsSteerOverrideByAppliedRev(t *testing.T) {
	f := newEvoFixture(t)
	sameTime := baseTime.Add(time.Hour)
	rev1, rev2, rev3 := domain.Revision(1), domain.Revision(2), domain.Revision(3)

	f.insertDossier(domain.Dossier{ID: "d-rising", Rev: 1, State: domain.DossierOpen, CreatedAt: baseTime, LastEventAt: sameTime})
	f.insertDossier(domain.Dossier{ID: "d-reverse", Rev: 1, State: domain.DossierOpen, CreatedAt: baseTime, LastEventAt: sameTime})
	f.update(func(tx store.Tx) error {
		steers := []domain.Steer{
			// Rising AppliedRev at identical CreatedAt: must count as ai_overturn.
			{ID: "s-l3-1", DossierID: "d-rising", Author: l3Actor, Kind: domain.SteerStateMutating, Scope: domain.SteerApproach, BaseRev: &rev1, Disposition: domain.SteerApplied, AppliedRev: &rev2, CreatedAt: sameTime},
			{ID: "s-hu-1", DossierID: "d-rising", Author: human, Kind: domain.SteerStateMutating, Scope: domain.SteerApproach, BaseRev: &rev2, Disposition: domain.SteerApplied, AppliedRev: &rev3, CreatedAt: sameTime},
			// Reverse AppliedRev at identical CreatedAt: must NOT count.
			{ID: "s-hu-2", DossierID: "d-reverse", Author: human, Kind: domain.SteerStateMutating, Scope: domain.SteerApproach, BaseRev: &rev1, Disposition: domain.SteerApplied, AppliedRev: &rev2, CreatedAt: sameTime},
			{ID: "s-l3-2", DossierID: "d-reverse", Author: l3Actor, Kind: domain.SteerStateMutating, Scope: domain.SteerApproach, BaseRev: &rev2, Disposition: domain.SteerApplied, AppliedRev: &rev3, CreatedAt: sameTime},
		}
		for _, s := range steers {
			dID := s.DossierID
			if err := tx.InsertSteer(t.Context(), s, f.ev(domain.EventSteerApplied, domain.EntitySteer, s.ID, &dID, s.CreatedAt)); err != nil {
				return err
			}
		}
		return nil
	})

	var clusters []evolution.SignalCluster
	if err := f.db.View(t.Context(), func(r store.Reader) error {
		var err error
		clusters, err = f.eng.CollectSignals(t.Context(), r, domain.TimeRange{From: baseTime, To: sameTime.Add(time.Hour)}, sameTime.Add(time.Hour))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var found *evolution.SignalCluster
	for i := range clusters {
		if clusters[i].Kind == evolution.SignalAIOverturn && clusters[i].PatternKey == "ai_overturn:steer:approach" {
			found = &clusters[i]
			break
		}
	}
	if found == nil || found.WeightedCount != 1.0 || !reflect.DeepEqual(found.DossierIDs, []domain.ID{"d-rising"}) {
		t.Fatalf("ai_overturn steer cluster = %+v, want weight 1.0 on [d-rising] only", found)
	}
}
