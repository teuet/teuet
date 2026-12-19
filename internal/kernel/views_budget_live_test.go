package kernel

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// seedLongGoalDossier inserts one open dossier directly into the fake ledger (the same shortcut
// efficiency_bounded_work_test.go and goals_payload_budget_test.go use) with a goal of about 2 KB
// of non-repeating hex, so gzip cannot dedupe it away the way it would a short, mostly-identical
// string across hundreds of rows (live-check finding, SPEC §14.1–§14.2).
func seedLongGoalDossier(f *fixture, i int, at time.Time) domain.Dossier {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Live-size work item %05d: ", i)
	for j := 0; sb.Len() < 2000; j++ {
		h := sha256.Sum256([]byte(fmt.Sprintf("%d-%d", i, j)))
		sb.WriteString(hex.EncodeToString(h[:]))
	}
	id := domain.ID(fmt.Sprintf("live-goal-%05d", i))
	d := domain.Dossier{
		ID: id, KRID: f.kr.ID, Owner: owner.ID, Rev: 1,
		Intent:    domain.Intent{IntentDraft: domain.IntentDraft{Goal: sb.String()[:2000]}},
		State:     domain.DossierOpen,
		CreatedAt: at, LastEventAt: at,
		Handle: domain.Handle{Ordinal: i + 1, Handle: fmt.Sprintf("%s.W%d", f.kr.Handle.Handle, i+1)},
	}
	put(&f.db.tx.dossiers, id, d)
	return d
}

// TestViewEvidenceIsCountNotList covers live-budget requirement 1: a first-screen view's Evidence
// never carries the full event/artifact id list, only a count and a digest. GoalsView's own bounded
// audit scan (EventDossierCreated among its kinds) guarantees at least one real id exists to omit,
// so this fails on main (which still ships the full EventIDs slice) and passes once the view
// summarizes it.
func TestViewEvidenceIsCountNotList(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	d := f.create()
	f.steer(d, domain.SteerInfo, domain.SteerPayload{Note: ptr("a note")})

	goals := unwrap(f.svc.GoalsView(ctx))(t)
	if n := len(goals.Evidence.EventIDs) + len(goals.Evidence.ArtifactHashes); n != 0 {
		t.Fatalf("goals view evidence carries %d raw ids, want a count and digest only", n)
	}
	if goals.Evidence.EventCount == 0 {
		t.Fatal("goals view evidence lost its count along with the id list")
	}

	eff := unwrap(f.svc.EfficiencyView(ctx, domain.TimeRange{}))(t)
	if n := len(eff.Evidence.EventIDs) + len(eff.Evidence.ArtifactHashes); n != 0 {
		t.Fatalf("efficiency view evidence carries %d raw ids, want a count and digest only", n)
	}
	for _, group := range [][]domain.MetricReading{eff.Primary, eff.Diagnostic, eff.Weight} {
		for _, m := range group {
			if n := len(m.Evidence.EventIDs) + len(m.Evidence.ArtifactHashes); n != 0 {
				t.Fatalf("metric %q evidence carries %d raw ids, want a count and digest only", m.Name, n)
			}
		}
	}

	team := unwrap(f.svc.TeamView(ctx, TeamFilter{}))(t)
	if n := len(team.Evidence.EventIDs) + len(team.Evidence.ArtifactHashes); n != 0 {
		t.Fatalf("team view evidence carries %d raw ids, want a count and digest only", n)
	}
}

// TestGoalsDagAndTeamSteersOmitGoalText covers live-budget requirement 2: a Goals DAG node and a
// Team steer row never carry the dossier's full goal text, only its title (and, for the DAG node,
// its handle); the full text stays on the dossier's own detail view.
func TestGoalsDagAndTeamSteersOmitGoalText(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	// The goal's first clause ("Short title") becomes the derived Title and is expected on the
	// wire; marker is the long tail after it, which only the dossier's own detail view should ever
	// carry.
	const marker = "UNIQUE_GOAL_TEXT_MARKER_7f3c9a"
	d := unwrap(f.svc.CreateDossier(ctx, owner, domain.DossierDraft{
		KRID: f.kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Short title. " + strings.Repeat(marker+" ", 20)},
	}))(t)

	goals := unwrap(f.svc.GoalsView(ctx))(t)
	// Marshal the DAG alone: KRProgress.Next still names one dossier's own goal text (a single
	// per-KR pointer, not the hundreds-of-nodes payload requirement 2 bounds), so checking the
	// whole view would catch that unrelated field instead of the DAG node this test targets.
	raw := unwrap(json.Marshal(goals.DAG))(t)
	if strings.Contains(string(raw), marker) {
		t.Fatal("goals view DAG carried the dossier's full goal text on the wire")
	}
	var node *domain.DAGNode
	for i := range goals.DAG {
		if goals.DAG[i].DossierID == d.ID {
			node = &goals.DAG[i]
		}
	}
	if node == nil {
		t.Fatal("seeded dossier missing from the DAG")
	}
	if node.Title == "" {
		t.Fatal("DAG node title must be set once its goal text is withheld from the wire")
	}

	addSteer(f, d.ID, 1, false, f.clock.at)
	team := unwrap(f.svc.TeamView(ctx, TeamFilter{}))(t)
	rawTeam := unwrap(json.Marshal(team))(t)
	if strings.Contains(string(rawTeam), marker) {
		t.Fatal("team view steer rows carried the dossier's full goal text on the wire")
	}
	if len(team.Steers.Items) == 0 {
		t.Fatal("expected at least one steer row")
	}
	if team.Steers.Items[0].DossierTitle == "" {
		t.Fatal("team steer row title must be set once its goal text is withheld")
	}
}

// TestTeamViewBoundedQueriesLiveShape covers live-budget requirement 3: resolving a page of
// L3-delegated relayed verdicts must cost one bulk grants read, never one Grant() lookup per row
// (the per-row N+1 that made /views/team's server time scale with the number of delegated
// verdicts, not with the page it renders).
func TestTeamViewBoundedQueriesLiveShape(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	const n = 80 // more than teamPageSize, so the page is full and the count is independent of it
	for i := range n {
		d := f.create()
		grantID := domain.ID(fmt.Sprintf("grant-%03d", i))
		put(&f.db.tx.grants, grantID, domain.AuthorizationGrant{ID: grantID, HumanID: owner.ID, GranteeID: teamL3.ID, CreatedAt: f.clock.at})
		f.db.tx.verdicts = append(f.db.tx.verdicts, domain.Verdict{
			ID: domain.ID(fmt.Sprintf("verdict-%03d", i)), DossierID: d.ID, ArtifactSHA256: "sha",
			Decision: domain.DecisionApprove, Provenance: domain.VerdictL3Delegated,
			Principal: teamL3, GrantRef: string(grantID), CreatedAt: f.clock.at.Add(time.Duration(i) * time.Second),
		})
	}

	f.db.tx.grantCalls, f.db.tx.grantsCalls = 0, 0
	view := unwrap(f.svc.TeamView(ctx, TeamFilter{}))(t)
	if len(view.RelayedVerdicts.Items) == 0 {
		t.Fatal("expected relayed verdicts on the page")
	}
	if f.db.tx.grantCalls != 0 {
		t.Fatalf("Grant() per-row calls = %d, want 0: resolving %d delegated verdicts must not cost one store read per row", f.db.tx.grantCalls, n)
	}
	const wantGrantsCalls = 1 // one bulk read for the displayed relayed-verdicts page
	if f.db.tx.grantsCalls != wantGrantsCalls {
		t.Fatalf("Grants() bulk calls = %d, want exactly %d, independent of the %d delegated verdicts seeded", f.db.tx.grantsCalls, wantGrantsCalls, n)
	}
}

// TestViewsGzipBudgetLiveShape covers live-budget requirement 4: on a live-shaped ledger (goal
// texts of about 2 KB, hundreds of dossiers never dropped because none are terminal, and a full
// page of steer rows), every first-screen view still answers within the owner's 150 KB gzip
// budget. Fails on main because DAGNode.Goal and TeamSteerRow.DossierGoal still ship the full text.
func TestViewsGzipBudgetLiveShape(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	const liveDossierCount = 350
	base := f.clock.at.Add(-time.Hour)
	var dossiers []domain.Dossier
	for i := range liveDossierCount {
		dossiers = append(dossiers, seedLongGoalDossier(f, i, base.Add(time.Duration(i)*time.Second)))
	}
	for i := range teamPageSize {
		addSteer(f, dossiers[i].ID, i, false, base.Add(time.Duration(i)*time.Minute))
	}

	goals := unwrap(f.svc.GoalsView(ctx))(t)
	if size := gzipSize(t, goals); size > goalsPayloadBudgetGzipBytes {
		t.Fatalf("goals view gzip payload = %d bytes, want <= %d (%d live dossiers, none terminal)", size, goalsPayloadBudgetGzipBytes, liveDossierCount)
	}

	eff := unwrap(f.svc.EfficiencyView(ctx, domain.TimeRange{}))(t)
	if size := gzipSize(t, eff); size > goalsPayloadBudgetGzipBytes {
		t.Fatalf("efficiency view gzip payload = %d bytes, want <= %d", size, goalsPayloadBudgetGzipBytes)
	}

	team := unwrap(f.svc.TeamView(ctx, TeamFilter{}))(t)
	if size := gzipSize(t, team); size > goalsPayloadBudgetGzipBytes {
		t.Fatalf("team view gzip payload = %d bytes, want <= %d (%d steer rows)", size, goalsPayloadBudgetGzipBytes, teamPageSize)
	}
}
