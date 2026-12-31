package metrics_test

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
)

func TestModelUse(t *testing.T) {
	window := domain.TimeRange{From: now.Add(-7 * day), To: now}
	t1 := now.Add(-3 * day)
	t2 := now.Add(-2 * day)
	t3 := now.Add(-1 * day)
	old := now.Add(-14 * day)

	measured := domain.BasisMeasured
	succeeded := domain.RunSucceeded
	failed := domain.RunFailed
	cancelled := domain.RunCancelled

	d1 := domain.ID("d-alice-1")
	d2 := domain.ID("d-bob-2")
	dOpen := domain.ID("d-open-3")

	mkRun := func(id domain.ID, dossier *domain.ID, runtime, model, effort string, role domain.RunRole,
		outcome domain.RunOutcome, at time.Time, tokens *int64, cost *float64,
	) domain.Run {
		m := model
		var modelPtr *string
		if model != "" {
			modelPtr = &m
		}
		var basis *domain.Basis
		if cost != nil {
			basis = &measured
		}
		ended := at.Add(time.Minute)
		return domain.Run{
			ID:        id,
			DossierID: dossier,
			Runtime:   runtime,
			Model:     modelPtr,
			Effort:    effort,
			Role:      role,
			IntentRev: 1,
			Tokens:    tokens,
			Cost:      cost,
			CostBasis: basis,
			QueuedAt:  at,
			EndedAt:   &ended,
			Outcome:   &outcome,
		}
	}

	i64 := func(v int64) *int64 { return &v }
	f64 := func(v float64) *float64 { return &v }

	// Confirmed items d1 and d2; dOpen is open.
	dossiers := []domain.Dossier{
		confirmed(d1, t3, domain.ConfirmHuman),
		confirmed(d2, t3, domain.ConfirmProbe),
		{ID: dOpen, State: domain.DossierOpen, CreatedAt: t1},
	}

	// Build runs:
	// 1. claude / opus@high / worker:
	//    - r1: failed on d1 (50k tokens, $1.00)
	//    - r2: cancelled on d1 (30k tokens, $0.60)
	//    - r3: succeeded on d1 (20k tokens, $0.40) -> first delivery of d1, confirmed first-pass
	//    - r4: succeeded on d2 (60k tokens, $1.20) -> first delivery of d2, rejected then reworked (not first-pass)
	//    - r5: succeeded on dOpen (no usage report: Tokens == nil) -> 4/5 = 80% reported!
	//    Total runs = 5, reported = 4 (80% -> measured), tokens = 160k.
	//    Confirmed items = 2 (d1, d2), confirmed runs = 4 (all reported), confirmed tokens = 160k -> 80k/item, cost = $3.20 -> $1.60/item.
	//    First-pass rate = 1/2 = 0.5.
	// 2. claude / sonnet@medium / reviewer:
	//    - r6: succeeded on d1 (40k tokens, $0.40)
	//    Total claude tokens = 160k + 40k = 200k => opus share = 0.80, sonnet reviewer share = 0.20.
	// 3. codex / gpt-5@low / worker:
	//    - 5 runs, only 3 with usage => Tokens and RuntimeTokenShare cover 3 of 5 runs.
	//    - 3 runs on the confirmed items d1 and d2, only the one on d2 with usage => the averages divide by 1 item.
	// 4. Verifier and merge runs (must be excluded).
	// 5. Run outside window (must be excluded from window runs).
	runs := []domain.Run{
		mkRun("r1", &d1, "claude", "opus", "high", domain.RunWorker, failed, t1, i64(50_000), f64(1.0)),
		mkRun("r2", &d1, "claude", "opus", "high", domain.RunWorker, cancelled, t1.Add(time.Hour), i64(30_000), f64(0.6)),
		mkRun("r3", &d1, "claude", "opus", "high", domain.RunWorker, succeeded, t2, i64(20_000), f64(0.4)),
		mkRun("r4", &d2, "claude", "opus", "high", domain.RunWorker, succeeded, t2, i64(60_000), f64(1.2)),
		mkRun("r5", &dOpen, "claude", "opus", "high", domain.RunWorker, succeeded, t2, nil, nil),
		mkRun("r6", &d1, "claude", "sonnet", "medium", domain.RunReviewer, succeeded, t2, i64(40_000), f64(0.4)),
		mkRun("r7", &d2, "codex", "gpt-5", "low", domain.RunWorker, succeeded, t2, i64(10_000), f64(0.1)),
		mkRun("r8", &dOpen, "codex", "gpt-5", "low", domain.RunWorker, succeeded, t2, i64(10_000), f64(0.1)),
		mkRun("r9", &dOpen, "codex", "gpt-5", "low", domain.RunWorker, succeeded, t2, i64(10_000), f64(0.1)),
		mkRun("r10", &d2, "codex", "gpt-5", "low", domain.RunWorker, failed, t2, nil, nil),
		mkRun("r11", &d1, "codex", "gpt-5", "low", domain.RunWorker, failed, t2, nil, nil),
		mkRun("rv", &d1, "local", "", "", domain.RunVerifier, succeeded, t2, i64(999_999), f64(9.9)),
		mkRun("rm", &d1, "local", "", "", domain.RunMerge, succeeded, t2, i64(999_999), f64(9.9)),
		mkRun("rold", &dOpen, "claude", "opus", "high", domain.RunWorker, succeeded, old, i64(500_000), f64(5.0)),
	}

	// Build audit rows for WorkerFirstPass: d1 passed on first delivery (r3), d2 failed acceptance then passed.
	deliveryJSON := func(hash domain.Hash) json.RawMessage {
		raw, _ := json.Marshal(domain.Delivery{IntentRev: 1, ArtifactSHA256: hash})
		return raw
	}
	audit := []domain.AuditRow{
		{
			EventID: "e1", Kind: domain.EventDossierStateChanged, DossierID: &d1, At: t2.Add(time.Minute),
			Detail: domain.EventDetail{
				ReasonCode: "run_receipt", RelatedIDs: []domain.ID{"r3"}, ArtifactHashes: []domain.Hash{"hash-d1"},
				Changes: []domain.FieldChange{{Field: "delivery", After: deliveryJSON("hash-d1")}},
			},
		},
		{
			EventID: "e2", Kind: domain.EventDossierStateChanged, DossierID: &d1, At: t3,
			Detail: domain.EventDetail{ReasonCode: "acceptance_satisfied", ArtifactHashes: []domain.Hash{"hash-d1"}},
		},
		{
			EventID: "e3", Kind: domain.EventDossierStateChanged, DossierID: &d2, At: t2.Add(time.Minute),
			Detail: domain.EventDetail{
				ReasonCode: "run_receipt", RelatedIDs: []domain.ID{"r4"}, ArtifactHashes: []domain.Hash{"hash-d2"},
				Changes: []domain.FieldChange{{Field: "delivery", After: deliveryJSON("hash-d2")}},
			},
		},
		{
			EventID: "e4", Kind: domain.EventDossierStateChanged, DossierID: &d2, At: t2.Add(2 * time.Minute),
			Detail: domain.EventDetail{ReasonCode: "acceptance_failed"},
		},
		{
			EventID: "e5", Kind: domain.EventDossierStateChanged, DossierID: &d2, At: t3,
			Detail: domain.EventDetail{ReasonCode: "acceptance_satisfied", ArtifactHashes: []domain.Hash{"hash-d2"}},
		},
	}

	db := &snapshot{reader: &reader{dossiers: dossiers, runs: runs, events: audit}}
	view, err := metrics.New(db, &fixedClock{at: now}, 0).Efficiency(t.Context(), window)
	if err != nil {
		t.Fatalf("Efficiency: %v", err)
	}

	if len(view.ModelUse) != 3 {
		t.Fatalf("ModelUse rows = %d, want 3 (verifier/merge excluded): %+v", len(view.ModelUse), view.ModelUse)
	}

	// Row 0: largest tokens = claude / opus@high / worker (160,000)
	r0 := view.ModelUse[0]
	if r0.Runtime != "claude" || r0.Model != "opus" || r0.Effort != "high" || r0.Role != domain.RunWorker {
		t.Fatalf("row 0 identity = %+v, want claude/opus@high worker", r0)
	}
	if r0.Runs != 5 {
		t.Errorf("row 0 runs = %d, want 5 (including unreported run r5 and failed/cancelled runs)", r0.Runs)
	}
	assertNear(t, "row 0 tokens", r0.Tokens, 160_000)
	assertNear(t, "row 0 runtime share", r0.RuntimeTokenShare, 0.8)
	assertNear(t, "row 0 first pass", r0.FirstPassRate, 0.5)
	assertNear(t, "row 0 tokens/confirmed", r0.TokensPerConfirmed, 80_000)
	assertNear(t, "row 0 cost/confirmed", r0.CostPerConfirmed, 1.6)

	// Row 1: second largest tokens = claude / sonnet@medium / reviewer (40,000)
	r1 := view.ModelUse[1]
	if r1.Runtime != "claude" || r1.Model != "sonnet" || r1.Effort != "medium" || r1.Role != domain.RunReviewer {
		t.Fatalf("row 1 identity = %+v, want claude/sonnet@medium reviewer", r1)
	}
	if r1.Runs != 1 {
		t.Errorf("row 1 runs = %d, want 1", r1.Runs)
	}
	assertNear(t, "row 1 tokens", r1.Tokens, 40_000)
	assertNear(t, "row 1 runtime share", r1.RuntimeTokenShare, 0.2)
	if r1.FirstPassRate.Value != nil || r1.FirstPassRate.Unavailable == "" {
		t.Errorf("reviewer first-pass rate = %+v, want unavailable with reason", r1.FirstPassRate)
	}
	assertNear(t, "row 1 tokens/confirmed", r1.TokensPerConfirmed, 40_000)
	assertNear(t, "row 1 cost/confirmed", r1.CostPerConfirmed, 0.4)

	// Row 2: codex / gpt-5@low / worker: partial figures with their coverage.
	r2 := view.ModelUse[2]
	if r2.Runtime != "codex" || r2.Model != "gpt-5" || r2.Effort != "low" || r2.Role != domain.RunWorker {
		t.Fatalf("row 2 identity = %+v, want codex/gpt-5@low worker", r2)
	}
	if r2.Runs != 5 {
		t.Errorf("row 2 runs = %d, want 5", r2.Runs)
	}
	for _, c := range []struct {
		label   string
		reading domain.Reading[float64]
		want    float64
		cover   domain.Coverage
	}{
		{"tokens", r2.Tokens, 30_000, domain.Coverage{Counted: 3, Of: 5}},
		{"runtime share", r2.RuntimeTokenShare, 1, domain.Coverage{Counted: 3, Of: 5}},
		{"tokens/confirmed", r2.TokensPerConfirmed, 10_000, domain.Coverage{Counted: 1, Of: 3}},
		{"cost/confirmed", r2.CostPerConfirmed, 0.1, domain.Coverage{Counted: 1, Of: 3}},
	} {
		assertNear(t, "row 2 "+c.label, c.reading, c.want)
		if c.reading.Coverage == nil || *c.reading.Coverage != c.cover {
			t.Errorf("row 2 %s coverage = %+v, want %+v", c.label, c.reading.Coverage, c.cover)
		}
	}
	if r0.Tokens.Coverage == nil || r1.Tokens.Coverage != nil || r1.CostPerConfirmed.Coverage != nil {
		t.Errorf("coverage = %+v and %+v, want 4 of 5 on row 0 and none on the complete row 1", r0.Tokens.Coverage, r1.Tokens.Coverage)
	}
}

func assertNear(t *testing.T, label string, r domain.Reading[float64], want float64) {
	t.Helper()
	if r.Value == nil {
		t.Errorf("%s = unavailable (%s), want %v", label, r.Unavailable, want)
		return
	}
	if math.Abs(*r.Value-want) > 1e-6 {
		t.Errorf("%s = %v, want %v", label, *r.Value, want)
	}
}
