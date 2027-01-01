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

	// A manual import leaves all three weekly places available to the proposer.
	f.update(func(tx store.Tx) error {
		raw, err := verifierArchive(tx, t, domain.VerifierScript{ID: "manual", Name: "Manual", Spec: "true"})
		if err != nil {
			return err
		}
		_, err = f.eng.CreateProposal(t.Context(), tx, human, evolution.ProposalDraft{PolicyPackArchive: raw}, now)
		return err
	})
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
		}, now.Add(4*time.Minute)); !errors.Is(err, evolution.ErrProposalThrottled) || !strings.Contains(err.Error(), "limit of 3 proposals in seven days") {
			return fmt.Errorf("4th weekly proposal err = %v, want ErrProposalThrottled", err)
		}
		trigs, err := f.eng.CheckProposerTriggers(t.Context(), tx, now.Add(5*time.Minute))
		if err != nil || len(trigs) != 0 {
			return fmt.Errorf("expected 0 triggers when weekly cap hit, got %+v err=%v", trigs, err)
		}
		raw, err := verifierArchive(tx, t)
		if err != nil {
			return err
		}
		p, err := f.eng.CreateProposal(t.Context(), tx, human, evolution.ProposalDraft{PolicyPackArchive: raw}, now.Add(5*time.Minute))
		if err != nil || p.State != domain.ProposalPromoted {
			return fmt.Errorf("manual import after reaching the weekly cap: %+v, %v", p, err)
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

	instruction := fmt.Sprintf("Propose the one smallest change, as a proposal with more than %d changes to compare is refused.", genome.MaxComparingChanges)
	if !strings.Contains(brief, instruction) {
		t.Errorf("brief missing %q", instruction)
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

func TestProposalComparisonLimit(t *testing.T) {
	f := newEvoFixture(t)
	now := baseTime.Add(time.Hour)
	f.insertDossier(domain.Dossier{ID: "d-1", State: domain.DossierRunning, Tags: []string{"missing_tests"}})
	f.insertDossier(domain.Dossier{ID: "d-2", State: domain.DossierRunning})
	f.seedSignalCluster("d-1", "d-2", now)

	draft := evolution.ProposalDraft{
		Track: domain.TrackPolicyPack, Layer: domain.LayerPolicy, LadderRung: domain.LadderAntiPattern,
		Title: "Cover missing tests", SkipJustification: "A probe cannot judge coverage.",
		NamedFailures: []domain.ID{"d-1", "d-2"}, ProposerRunID: &proposer.ID,
		Diff: domain.PolicyDiff{AddAntiPatterns: []domain.AntiPattern{
			{ID: "ap-1", Text: "Skipping error cases", Tags: []string{"missing_tests"}},
			{ID: "ap-2", Text: "Skipping boundary cases", Tags: []string{"missing_tests"}},
			{ID: "ap-3", Text: "Skipping retries", Tags: []string{"missing_tests"}},
		}},
	}
	ctx := t.Context()
	f.update(func(tx store.Tx) error {
		run := domain.Run{ID: proposer.ID, Role: domain.RunProposer, Runtime: "fake", NodeID: "n1", LeaseEpoch: 1, QueuedAt: now}
		if err := tx.InsertRun(ctx, run, f.ev(domain.EventRunStarted, domain.EntityRun, run.ID, nil, now)); err != nil {
			return err
		}
		p, err := f.eng.CreateProposal(ctx, tx, proposer, draft, now)
		want := fmt.Sprintf("3 changes to compare, limit %d", genome.MaxComparingChanges)
		if !errors.Is(err, genome.ErrComparingCapExceeded) || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "propose the one smallest change") {
			t.Errorf("three changes returned state %q, error %v", p.State, err)
		}
		rows, err := tx.Proposals(ctx, nil)
		if err != nil {
			return err
		}
		if len(rows) != 0 {
			t.Errorf("stored %d proposals after refusal", len(rows))
		}
		draft.Diff.AddAntiPatterns = draft.Diff.AddAntiPatterns[:1]
		p, err = f.eng.CreateProposal(ctx, tx, proposer, draft, now)
		if err != nil {
			return err
		}
		if p.State != domain.ProposalPromoted {
			t.Errorf("single change returned state %q, want promoted", p.State)
		}
		return nil
	})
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
		if err != nil || failProp.State != domain.ProposalDraft || failProp.ReplayReport == nil || failProp.ReplayReport.Passed {
			return fmt.Errorf("expected replay failure to record evidence without rejecting, got %+v err=%v", failProp, err)
		}

		// Matching probe passes offline replay as optional evidence (keeps draft state).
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
		if err != nil || passProp.State != domain.ProposalDraft || passProp.ReplayReport == nil || !passProp.ReplayReport.Passed {
			return fmt.Errorf("expected replay pass keeping draft, got %+v err=%v", passProp, err)
		}
		return nil
	})

	// 3. Record optional shadow evidence and verify ExpireProposals after 14d expires draft proposals.
	f.update(func(tx store.Tx) error {
		baseRun := domain.Run{ID: "r-base", DossierID: ptr(domain.ID("d-1")), Role: domain.RunWorker, Runtime: "fake", NodeID: "n1", LeaseEpoch: 1, IntentRev: 1, QueuedAt: now, EndedAt: ptr(now.Add(time.Minute)), Outcome: ptr(domain.RunSucceeded)}
		if err := tx.InsertRun(t.Context(), baseRun, f.ev(domain.EventRunStarted, domain.EntityRun, baseRun.ID, baseRun.DossierID, now)); err != nil {
			return err
		}
		shdRun := domain.Run{ID: "r-shd-open", DossierID: ptr(domain.ID("d-1")), Role: domain.RunWorker, Runtime: "fake", LeaseEpoch: 0, IntentRev: 1, ShadowProposalID: ptr(passProp.ID), ShadowOfRunID: ptr(baseRun.ID), QueuedAt: now.Add(4 * time.Minute)}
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
		if err != nil || len(expired) != 2 || expired[0].State != domain.ProposalExpired {
			return fmt.Errorf("ExpireProposals = (%+v, %v)", expired, err)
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
	if prop.State != domain.ProposalDraft || prop.ReplayReport == nil || !prop.ReplayReport.Passed {
		t.Fatalf("expected the narrow router-weight diff to pass replay via the structural-change path, got %+v", prop)
	}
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
