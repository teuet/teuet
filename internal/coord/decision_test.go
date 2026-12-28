package coord

import (
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestDecisionChangesRedactFreeText(t *testing.T) {
	token := "ghp_" + strings.Repeat("a1B2", 9)
	text := "alice saw " + token
	decision := domain.CoordinatorDecision{
		DossierID: "item-1", Decision: domain.CoordNoAction, Brief: text, Hypothesis: text, Evidence: []string{text},
		Findings: []domain.CommentAnswer{{ID: "finding-1", Decision: "dismiss", Reason: text}},
	}
	changes, err := decisionChanges(nil, decision)
	if err != nil {
		t.Fatal(err)
	}
	written := string(changes[1].After)
	if strings.Contains(written, token) || strings.Count(written, "alice saw ") != 4 {
		t.Errorf("recorded decision = %s", written)
	}
	if decision.Findings[0].Reason != text || decision.Evidence[0] != text {
		t.Error("the decision to apply was changed too")
	}
}
