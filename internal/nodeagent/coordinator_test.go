package nodeagent

import (
	"fmt"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

func TestCoordinatorPromptListsFailureClasses(t *testing.T) {
	const values = "intent_unclear wrong_approach capability verification_defect dependency environment quota other"
	if !strings.Contains(coordinatorPrompt, values) {
		t.Fatalf("prompt lacks allowed failure classes: %s", coordinatorPrompt)
	}
}

func TestCoordinatorPromptKeepsFindings(t *testing.T) {
	for _, want := range []string{
		"keep every review finding that still needs to be fixed in the brief, with its file and line",
		"State the findings directly in the brief. Do not send the worker to look them up.",
	} {
		if !strings.Contains(coordinatorPrompt, want) {
			t.Errorf("coordinator prompt missing %q", want)
		}
	}
}

func TestCoordinatorUnknownFailureClassBecomesOther(t *testing.T) {
	client := &fakeKernelClient{}
	a := &agent{client: client}
	var receipt kernel.RunReceipt
	const brief = `{"Triggered":[{"Dossier":{"ID":"alice","Rev":8}}]}`
	const output = `[{"dossier_id":"alice","base_rev":8,"decision":"patch","failure_class":"review_block"}]`
	a.finishCoordinatorRun(t.Context(), domain.Run{}, brief, output, &receipt)
	if len(client.decisions) != 1 || client.decisions[0].Decision.FailureClass != domain.FailureOther || receipt.ErrorMessage != "" {
		t.Fatalf("decisions = %+v, error = %q", client.decisions, receipt.ErrorMessage)
	}
}

func TestCoordinatorRejectsInvalidDecisionFields(t *testing.T) {
	const brief = `{"Triggered":[{"Dossier":{"ID":"alice","Rev":8}}]}`
	for _, tc := range []struct {
		id       string
		rev      int
		decision string
		want     string
	}{
		{"alice", 8, "invented", `decision "invented"`},
		{"bob", 8, "patch", `dossier_id "bob"`},
		{"alice", 7, "patch", "base_rev 7"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			client := &fakeKernelClient{}
			a := &agent{client: client}
			var receipt kernel.RunReceipt
			output := fmt.Sprintf(`[{"dossier_id":%q,"base_rev":%d,"decision":%q}]`, tc.id, tc.rev, tc.decision)
			a.finishCoordinatorRun(t.Context(), domain.Run{}, brief, output, &receipt)
			if len(client.decisions) != 0 || receipt.Outcome != domain.RunFailed || !strings.Contains(receipt.ErrorMessage, tc.want) {
				t.Fatalf("decisions = %+v, outcome = %q, error = %q", client.decisions, receipt.Outcome, receipt.ErrorMessage)
			}
		})
	}
}
