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
	for _, text := range []string{
		"Implement OAuth token refresh for KR-1", "commit 0a87a5c528e1862884952f9be8f0b0ddbe1dcfe3", "GET /api/v1/home/x",
		"docs/home/x", "`docs/home/x`", "看docs/home/x", "./tmp/x", "../var/x", "my-app/etc/x", "src/__tests__/home/x", "example.com/home/x",
	} {
		if clean, n := RedactText(text); n != 0 || clean != text {
			t.Errorf("clean text mutated: (%q, %d)", clean, n)
		}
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
	for _, key := range []string{"contract_version", "as_of", "members", "steers", "relayed_verdicts", "evidence"} {
		if _, ok := tvObj[key]; !ok {
			t.Fatalf("TeamView JSON missing key %q: %s", key, rawTV)
		}
	}
}
