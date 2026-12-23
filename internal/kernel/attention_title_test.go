package kernel

import (
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestAttentionItemUsesTitleAndShortSummary(t *testing.T) {
	long := "Portal redesign wave 1 (owner-approved). " + strings.Repeat("Details of the task prompt. ", 100)
	at := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	mk := func(id, title string, state domain.DossierState) domain.Dossier {
		d := domain.Dossier{ID: domain.ID(id), State: state, WaitingOn: domain.WaitHuman}
		d.Intent.Goal, d.Intent.Title = long, title
		return d
	}
	dossiers := []domain.Dossier{mk("d1", "Explicit name", domain.DossierRunning), mk("d2", "", domain.DossierRunning)}
	dossiers[0].WaitingOn = ""
	rec := strings.Repeat("Fix the thing now ", 30) + ". Second sentence."
	findings := []domain.AuditFinding{{ID: "f1", DossierID: "d1", Addressee: "u", State: domain.FindingOpen, Severity: domain.SeverityP0, RecommendedAction: rec}}
	asks := []domain.Ask{{ID: "a1", DossierIDs: []domain.ID{"d2"}, Addressee: "u", State: domain.AskOpen, Question: "Ship it?"}}

	view := buildAttentionView(dossiers, nil, asks, findings, "u", at)
	by := map[domain.ID]domain.AttentionItem{}
	for _, it := range view.Items {
		by[it.DossierID] = it
		if n := len([]rune(it.Title)); n == 0 || n > 80 || strings.Contains(it.Title, "Details of the task") {
			t.Errorf("title = %q", it.Title)
		}
		if n := len([]rune(it.Summary)); n == 0 || n > 170 {
			t.Errorf("summary length %d: %q", n, it.Summary)
		}
	}
	if by["d1"].Title != "Explicit name" || !strings.HasPrefix(by["d1"].Summary, "P0 · ") || strings.Contains(by["d1"].Summary, "Second") {
		t.Errorf("finding item = %+v", by["d1"])
	}
	if by["d2"].Title != "Portal redesign wave 1 (owner-approved)" || by["d2"].Summary != "Ship it?" {
		t.Errorf("ask item = %+v", by["d2"])
	}
	if got := confirmSummary(domain.AttentionItem{Probes: domain.MetricRatio{Numerator: 2, Denominator: 3}, Review: "approve", OpenFindings: 1}); got != "probes 2/3 · review approve · audit 1 open" {
		t.Errorf("confirm summary = %q", got)
	}
}
