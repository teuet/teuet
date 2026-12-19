package domain

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestRedactText(t *testing.T) {
	cases := []struct {
		name     string
		in       string
		wantGone []string
		wantHas  string
	}{
		{"unix path", "file=/home/alice/code/secret.go", []string{"/home/alice"}, "file=[REDACTED_PATH]"},
		{"mac path", "/Users/bob/work/app", []string{"/Users/bob"}, "[REDACTED_PATH]"},
		{"bearer", "Authorization: Bearer tok_supersecret12345", []string{"tok_supersecret12345"}, "[REDACTED_TOKEN]"},
		{"api key", "used sk-1234567890abcdef1234 for run", []string{"sk-1234567890abcdef1234"}, "[REDACTED_SECRET]"},
		{"pg url", "connect postgres://u:p@db.internal:5432/fleet", []string{"db.internal", "u:p"}, "[REDACTED_URL]"},
		{"ip host", "worker at 10.20.30.40:8080 failed", []string{"10.20.30.40"}, "[REDACTED_HOST]"},
		{"email", "contact alice@example.com for access", []string{"alice@example.com"}, "[REDACTED_EMAIL]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, n := RedactText(tc.in)
			if n == 0 {
				t.Fatalf("RedactText(%q) made 0 redactions, got %q", tc.in, out)
			}
			for _, gone := range tc.wantGone {
				if strings.Contains(out, gone) {
					t.Fatalf("RedactText(%q) leaked %q in %q", tc.in, gone, out)
				}
			}
			if !strings.Contains(out, tc.wantHas) {
				t.Fatalf("RedactText(%q) = %q, want substring %q", tc.in, out, tc.wantHas)
			}
		})
	}
	clean, n := RedactText("Implement OAuth token refresh for KR-1")
	if n != 0 || clean != "Implement OAuth token refresh for KR-1" {
		t.Fatalf("clean text mutated: (%q, %d)", clean, n)
	}
}

func TestTeamViewAndSnapshotJSONContract(t *testing.T) {
	asOf := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)

	tok := PrincipalToken{
		ID:        "tok-1",
		Principal: Principal{ID: "alice", Kind: PrincipalHuman},
		Owner:     "alice",
		TokenHash: Hash(strings.Repeat("a", 64)),
		CreatedBy: Principal{ID: "alice", Kind: PrincipalHuman},
		CreatedAt: asOf,
	}
	rawTok, err := json.Marshal(tok)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawTok), strings.Repeat("a", 64)) {
		t.Fatalf("PrincipalToken JSON leaked TokenHash: %s", rawTok)
	}

	tv := TeamView{
		ContractVersion: ReadContractVersion,
		AsOf:            asOf,
		Members:         []TeamMemberStatus{},
		Steers:          TeamPage[TeamSteerRow]{Items: []TeamSteerRow{}},
		RelayedVerdicts: TeamPage[TeamVerdictRow]{Items: []TeamVerdictRow{}},
		Conflicts:       TeamPage[TeamConflictRow]{Items: []TeamConflictRow{}},
		Dissents:        TeamPage[TeamSteerRow]{Items: []TeamSteerRow{}},
		Evidence:        EmptyEvidence(),
	}
	rawTV, err := json.Marshal(tv)
	if err != nil {
		t.Fatal(err)
	}
	var tvObj map[string]any
	if err := json.Unmarshal(rawTV, &tvObj); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"contract_version", "as_of", "members", "steers", "relayed_verdicts", "conflicts", "dissents", "evidence"} {
		if _, ok := tvObj[key]; !ok {
			t.Fatalf("TeamView JSON missing key %q: %s", key, rawTV)
		}
	}

	snap := ExternalSnapshot{
		SnapshotVersion:  SnapshotVersion,
		ContractVersion:  ReadContractVersion,
		MetricDefVer:     1,
		GeneratedAt:      asOf,
		ConfirmedByBasis: map[ConfirmBasis]int{},
		Objectives:       []SnapshotObjective{},
		Dossiers:         []SnapshotDossierSummary{},
		Primary:          []MetricReading{},
		Diagnostic:       []MetricReading{},
		Weight:           []MetricReading{},
		NodeHealth:       Unavailable[int]("no_node_heartbeats", asOf),
		Quota:            Unavailable[float64]("no_credential_pools", asOf),
		Budget:           Unavailable[float64]("rolling_cap_unconfigured", asOf),
	}
	rawSnap, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	var snapObj map[string]any
	if err := json.Unmarshal(rawSnap, &snapObj); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"snapshot_version", "contract_version", "metric_def_ver", "generated_at", "redactions_made", "objectives", "dossiers", "primary", "diagnostic", "weight", "audit_health"} {
		if _, ok := snapObj[key]; !ok {
			t.Fatalf("ExternalSnapshot JSON missing key %q: %s", key, rawSnap)
		}
	}
}
