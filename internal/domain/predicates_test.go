package domain

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestFleetBranchName(t *testing.T) {
	for _, tc := range []struct {
		item, run ID
		want      string
	}{
		{"item-1", "run-2", "fleet/item-1/run-2"},
		{"..item/a.", "run 1", "fleet/item_a/run_1"},
		{"...", "", "fleet/item/item"},
	} {
		if got := FleetBranch(tc.item, tc.run); got != tc.want {
			t.Errorf("FleetBranch(%q, %q) = %q, want %q", tc.item, tc.run, got, tc.want)
		}
	}
}

func TestUTC(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	in := time.Date(2026, 3, 4, 5, 6, 7, 1234567, loc)
	got := UTC(in)
	want := time.Date(2026, 3, 3, 21, 6, 7, 1234000, time.UTC)
	if !got.Equal(want) || got.Location() != time.UTC {
		t.Fatalf("UTC(%v) = %v, want %v", in, got, want)
	}
	if !UTC(got).Equal(got) {
		t.Fatal("UTC is not idempotent")
	}
	if !UTC(time.Time{}).IsZero() {
		t.Fatal("UTC(zero) is not zero")
	}
}

func TestMeasuredAndUnavailable(t *testing.T) {
	asOf := time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)
	measured := Measured(0.0, asOf)
	if measured.Value == nil || *measured.Value != 0 || measured.Unavailable != "" || measured.Basis == nil || *measured.Basis != BasisMeasured {
		t.Fatalf("measured = %+v", measured)
	}
	if measured.Freshness == nil || !measured.Freshness.Equal(asOf) {
		t.Fatalf("measured freshness = %v", measured.Freshness)
	}
	*measured.Value = 1
	if Measured(0.0, asOf).Value == nil || *Measured(0.0, asOf).Value != 0 {
		t.Fatal("Measured aliases the caller's value")
	}

	missing := Unavailable[int]("probe_invalid_units", asOf)
	if missing.Value != nil || missing.Unavailable != "probe_invalid_units" || missing.Basis != nil || missing.Freshness == nil || !missing.Freshness.Equal(asOf) {
		t.Fatalf("unavailable = %+v", missing)
	}
}

func TestMeasuredAt(t *testing.T) {
	measuredAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	within := MeasuredAt(42, measuredAt, measuredAt.Add(30*time.Second), time.Minute)
	if within.Value == nil || *within.Value != 42 || within.Stale || within.Basis == nil || *within.Basis != BasisMeasured {
		t.Fatalf("within bound = %+v", within)
	}
	if within.Freshness == nil || !within.Freshness.Equal(measuredAt) {
		t.Fatalf("within bound freshness = %v, want %v", within.Freshness, measuredAt)
	}

	beyond := MeasuredAt(42, measuredAt, measuredAt.Add(90*time.Second), time.Minute)
	if beyond.Value == nil || *beyond.Value != 42 || !beyond.Stale {
		t.Fatalf("beyond bound = %+v", beyond)
	}

	noBound := MeasuredAt(42, measuredAt, measuredAt.Add(365*24*time.Hour), 0)
	if noBound.Stale {
		t.Fatalf("a non-positive bound must never go stale: %+v", noBound)
	}
}

func TestEmptyEvidence(t *testing.T) {
	evidence := EmptyEvidence()
	if evidence.EventIDs == nil || evidence.ArtifactHashes == nil || len(evidence.EventIDs) != 0 || len(evidence.ArtifactHashes) != 0 {
		t.Fatalf("empty evidence = %+v", evidence)
	}
	evidence.EventIDs = append(evidence.EventIDs, "e")
	if len(EmptyEvidence().EventIDs) != 0 {
		t.Fatal("EmptyEvidence shares its slices")
	}
}

func TestOrderedIDs(t *testing.T) {
	in := []ID{"b", "a", "b", "c", "a"}
	got := OrderedIDs(in)
	want := []ID{"a", "b", "c"}
	if !slices.Equal(got, want) {
		t.Fatalf("OrderedIDs = %v, want %v", got, want)
	}
	if !slices.Equal(in, []ID{"b", "a", "b", "c", "a"}) {
		t.Fatalf("input mutated to %v", in)
	}
	if OrderedIDs(nil) == nil || len(OrderedIDs(nil)) != 0 {
		t.Fatal("nil input did not become an empty slice")
	}
	if OrderedIDs([]ID{}) == nil {
		t.Fatal("empty input became nil")
	}
}

func TestValidOID(t *testing.T) {
	sha1 := strings.Repeat("a", 40)
	sha256 := strings.Repeat("0123456789abcdef", 4)
	if !ValidOID(sha1) || !ValidOID(sha256) {
		t.Fatal("lowercase hex object ids rejected")
	}
	for _, oid := range []string{"", strings.Repeat("a", 39), strings.Repeat("a", 41), strings.Repeat("a", 63), strings.Repeat("A", 40), sha1[:39] + "g", " " + sha1[1:]} {
		if ValidOID(oid) {
			t.Fatalf("accepted %q", oid)
		}
	}
}

func TestTipRefForOID(t *testing.T) {
	const oid = "abc"
	tips := []GitTip{{Ref: "HEAD", OID: oid}, {Ref: "refs/heads/topic", OID: oid}, {Ref: "refs/heads/main", OID: oid}}
	if got := TipRefForOID(tips, oid); got != "refs/heads/topic" {
		t.Fatalf("non-HEAD ref = %q", got)
	}
	if got := TipRefForOID([]GitTip{{Ref: "HEAD", OID: oid}}, oid); got != "HEAD" {
		t.Fatalf("HEAD fallback = %q", got)
	}
	if got := TipRefForOID(tips, "other"); got != "" {
		t.Fatalf("missing oid = %q", got)
	}
	if got := TipRefForOID(nil, oid); got != "" {
		t.Fatalf("nil tips = %q", got)
	}
}

func TestMetaRole(t *testing.T) {
	for _, role := range []RunRole{RunCoordinator, RunAuditor, RunProposer} {
		if !MetaRole(role) {
			t.Fatalf("%s is not meta", role)
		}
	}
	for _, role := range []RunRole{RunWorker, RunReviewer, RunVerifier, RunMerge, ""} {
		if MetaRole(role) {
			t.Fatalf("%q is meta", role)
		}
	}
}

func TestSuspendedBindings(t *testing.T) {
	at := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	later := at.Add(time.Hour)
	in := []RefBinding{
		{Ref: "refs/heads/z", BaseOID: "z", SuspendedAt: &at, SuspendReason: "anchor"},
		{Ref: "refs/heads/a", SuspendedAt: &later},
		{Ref: "refs/heads/live", BaseOID: "live"},
	}
	got := SuspendedBindings(in)
	if len(got) != 2 || got[0].Ref != "refs/heads/a" || got[1].Ref != "refs/heads/z" || got[1].SuspendReason != "anchor" {
		t.Fatalf("suspended = %+v", got)
	}
	shifted := got[1].SuspendedAt.Add(time.Minute)
	got[1].SuspendedAt = &shifted
	if !in[0].SuspendedAt.Equal(at) {
		t.Fatal("SuspendedBindings aliases SuspendedAt")
	}
	if SuspendedBindings(nil) == nil || len(SuspendedBindings(in[2:])) != 0 {
		t.Fatal("no suspended bindings did not return an empty slice")
	}
}

func TestTerminalState(t *testing.T) {
	for _, state := range []DossierState{DossierConfirmed, DossierCancelled} {
		if !TerminalState(state) {
			t.Fatalf("%s is not terminal", state)
		}
	}
	for _, state := range []DossierState{DossierOpen, DossierRunning, DossierDelivered, DossierParked, ""} {
		if TerminalState(state) {
			t.Fatalf("%q is terminal", state)
		}
	}
}

func TestViewJSONKeys(t *testing.T) {
	if ReadContractVersion != 9 {
		t.Fatalf("ReadContractVersion = %d, want 9", ReadContractVersion)
	}
	asOf := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	lost := asOf
	poolID := ID("pool")
	now := NowView{
		ContractVersion: ReadContractVersion,
		AsOf:            asOf,
		Inbox: Measured([]InboxGroup{{
			Addressee:    "human",
			RootCauseKey: "ask:1",
			Tier:         InboxP0,
			Asks: []Ask{{
				ID: "ask", Kind: AskAuthorization, Addressee: "human", Tier: InboxP0,
				Question: "approve?", Options: []string{"yes"}, State: AskOpen, OpenedAt: asOf, Deadline: asOf,
			}},
			Alerts: []Alert{{
				ID: "alert", Kind: AlertFailover, Addressee: "human", Tier: InboxP0,
				Message: "down", State: AlertOpen, OpenedAt: asOf, PoolID: &poolID,
			}},
			Evidence: EmptyEvidence(),
		}}, asOf),
		Waiting: Measured([]DossierWait{{
			DossierID: "d", State: DossierParked, WaitingOn: WaitNone, Since: asOf,
			ParkReason: &ParkReason{Kind: ParkEnvironment, Text: "cap"},
			Evidence:   EmptyEvidence(),
		}}, asOf),
		Repositories: Measured([]RepositoryStatus{{RepoID: "repo", LastSuccess: Measured(asOf, asOf)}}, asOf),
		Nodes: Measured([]NodeStatus{{
			ID: "node", Owner: "human", QuotaSharing: QuotaOwnOnly, RegisteredAt: asOf,
			LostAt: &lost, LastHeartbeat: Measured(asOf, asOf), Healthy: false,
		}}, asOf),
		Pools: Measured([]PoolSnapshot{{
			ID: "pool", NodeID: "node", Runtime: "codex", Circuit: CircuitClosed, UpdatedAt: asOf,
			RemainingUnits:    Measured(0, asOf),
			RemainingFraction: Unavailable[float64]("capacity_unreported", asOf),
		}}, asOf),
		Budget: Measured(0.0, asOf),
	}
	raw, err := json.Marshal(now)
	if err != nil {
		t.Fatal(err)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{
		"contract_version", "as_of", "inbox", "waiting", "active_runs",
		"repositories", "nodes", "pools", "detector_alerts", "node_health", "quota",
		"budget_remaining_usd",
	} {
		if _, ok := keys[key]; !ok {
			t.Errorf("NowView missing %s in %s", key, raw)
		}
	}
	if _, ok := keys["budget"]; ok {
		t.Fatalf("NowView budget key = %s", raw)
	}
	if _, ok := keys["Budget"]; ok {
		t.Fatalf("NowView Budget key = %s", raw)
	}
	text := string(raw)
	for _, want := range []string{
		`"budget_remaining_usd":{"value":0,"freshness":`,
		`"basis":"measured"`,
		`"root_cause_key":"ask:1"`,
		`"kind":"authorization"`,
		`"kind":"failover"`,
		`"pool_id":"pool"`,
		`"park_reason":{"kind":"environment","text":"cap"}`,
		`"dossier_id":"d"`,
		`"repo_id":"repo"`,
		`"last_success":{"value":`,
		`"lost_at":`,
		`"last_heartbeat":{"value":`,
		`"quota_sharing":"own_only"`,
		`"remaining_units":{"value":0`,
		`"remaining_fraction":{"unavailable":"capacity_unreported"`,
		`"event_ids":[]`,
		`"artifact_hashes":[]`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("NowView JSON missing %s\n%s", want, text)
		}
	}

	dossier := DossierView{
		ContractVersion: ReadContractVersion,
		AsOf:            asOf,
		IntentHistory: []IntentRevision{{
			Intent:    Intent{Rev: 2, SHA256: "abc", IntentDraft: IntentDraft{Goal: "ship"}},
			EventID:   "ev",
			ChangedBy: Principal{ID: L0ActorID, Kind: PrincipalKernel},
			ChangedAt: asOf,
		}},
		Cost:     Unavailable[float64]("run_cost_unavailable", asOf),
		Evidence: EmptyEvidence(),
	}
	raw, err = json.Marshal(dossier)
	if err != nil {
		t.Fatal(err)
	}
	keys = map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &keys); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{
		"contract_version", "as_of", "dossier", "intent_history", "attempts", "runs",
		"artifacts", "artifact_links", "probe_results", "verdicts", "side_effects",
		"asks", "findings", "cost", "evidence", "stage_artifacts",
	} {
		if _, ok := keys[key]; !ok {
			t.Errorf("DossierView missing %s in %s", key, raw)
		}
	}
	if !strings.Contains(string(raw), `"intent_history":[{`) || !strings.Contains(string(raw), `"event_id":"ev"`) || !strings.Contains(string(raw), `"changed_by":{"id":"l0","kind":"kernel"}`) {
		t.Fatalf("intent history = %s", raw)
	}
	if L0ActorID != "l0" {
		t.Fatalf("L0ActorID = %q", L0ActorID)
	}

	// Verify Phase 2 view read contracts marshal with expected top-level keys (SPEC §14.1–§14.2).
	for _, tc := range []struct {
		name string
		val  any
		keys []string
	}{
		{
			name: "GoalsView",
			val:  GoalsView{ContractVersion: ReadContractVersion, AsOf: asOf, Evidence: EmptyEvidence()},
			keys: []string{"contract_version", "as_of", "objectives", "dag", "critical_path", "wait_chains", "evidence"},
		},
		{
			name: "EfficiencyView",
			val:  EfficiencyView{ContractVersion: ReadContractVersion, MetricDefVer: 1, AsOf: asOf, Evidence: EmptyEvidence(), ItemElapsed: &ItemElapsed{}},
			keys: []string{"contract_version", "metric_def_ver", "as_of", "window", "primary", "diagnostic", "weight", "predictability", "audit_health", "dossier_costs", "evidence", "item_elapsed"},
		},
		{
			name: "EvolutionView",
			val:  EvolutionView{ContractVersion: ReadContractVersion, AsOf: asOf, Evidence: EmptyEvidence()},
			keys: []string{"contract_version", "as_of", "cold_start_active", "router_trajectory", "policy_versions", "proposals", "global_rules", "anti_patterns", "verifier_scripts", "audit_lenses", "forbidden_zone", "evidence"},
		},
	} {
		b, err := json.Marshal(tc.val)
		if err != nil {
			t.Fatalf("marshal %s: %v", tc.name, err)
		}
		m := map[string]json.RawMessage{}
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatalf("unmarshal %s: %v", tc.name, err)
		}
		for _, k := range tc.keys {
			if _, ok := m[k]; !ok {
				t.Errorf("%s missing key %q in %s", tc.name, k, b)
			}
		}
	}
}

func TestPhase2DomainHelpers(t *testing.T) {
	if !AuditIntentDeviation.Valid() || !AuditOverBuilding.Valid() || !AuditMisprioritization.Valid() || AuditCategory("other").Valid() {
		t.Fatal("AuditCategory.Valid failed")
	}
	if !LayerRouting.Valid() || !LayerPolicy.Valid() || !LayerAudit.Valid() || EvolutionLayer("other").Valid() {
		t.Fatal("EvolutionLayer.Valid failed")
	}
	if !LadderProbe.Valid() || !LadderGlobalRule.Valid() || LadderRung(0).Valid() || LadderRung(5).Valid() {
		t.Fatal("LadderRung.Valid failed")
	}
	h1 := EvidenceSetHash([]string{"b", "a", "a", " "})
	h2 := EvidenceSetHash([]string{"a", "b"})
	if h1 != h2 || len(h1) != 64 {
		t.Fatalf("EvidenceSetHash mismatch: %q vs %q", h1, h2)
	}
	if key := FindingDedupeKey("d1", AuditOverBuilding, h1); key != "d1|over_building|"+string(h1) {
		t.Fatalf("FindingDedupeKey = %q", key)
	}
	for _, target := range []string{"metric_definitions", "budget_caps.daily", "eval_cases:add", "detector_thresholds/idle_wait", "audit_triggers"} {
		if !IsForbiddenZoneTarget(target) {
			t.Errorf("expected forbidden target: %q", target)
		}
	}
	for _, allowed := range []string{"brief_templates", "global_rules", "thresholds.auto_park_days", ""} {
		if IsForbiddenZoneTarget(allowed) {
			t.Errorf("unexpected forbidden target: %q", allowed)
		}
	}
}

func TestRunKind(t *testing.T) {
	item, sample := new(ID("item")), string(TriggerRandomSample)
	for _, tc := range []struct {
		name string
		run  Run
		want RunKind
	}{
		{"worker", Run{Role: RunWorker, DossierID: item}, KindItem},
		{"reviewer", Run{Role: RunReviewer, DossierID: item}, KindItem},
		{"comment review", Run{Role: RunReviewer, DossierID: item, TriggerKind: string(TriggerDelivered)}, KindItem},
		{"verifier", Run{Role: RunVerifier, DossierID: item}, KindItem},
		{"merge", Run{Role: RunMerge, DossierID: item}, KindItem},
		{"shadow", Run{Role: RunWorker, DossierID: item, ShadowProposalID: new(ID("proposal"))}, KindShadow},
		{"item audit", Run{Role: RunAuditor, DossierID: item}, KindAudit},
		{"drawn audit", Run{Role: RunAuditor, DossierID: item, TriggerKind: sample}, KindAudit},
		{"audit without item", Run{Role: RunAuditor}, KindAudit},
		{"blind sample", Run{Role: RunReviewer, DossierID: item, TriggerKind: sample}, KindSample},
		{"rule review", Run{Role: RunReviewer, TriggerKind: RuleReviewKind("rule")}, KindRuleReview},
		{"batch suite", Run{Role: RunVerifier, TriggerKind: BatchSuiteKind(RepoBranch{"repo", "refs/heads/main"})}, KindBatchSuite},
		{"coordinator", Run{Role: RunCoordinator}, KindFleet},
		{"proposer", Run{Role: RunProposer}, KindFleet},
	} {
		if got := tc.run.Classified().Kind; got != tc.want {
			t.Errorf("%s: kind %q, want %q", tc.name, got, tc.want)
		}
	}
}
