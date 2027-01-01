package genome

import (
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestFormerDirectiveReadsAsPresentDefault(t *testing.T) {
	const own = "Alice wants short sentences."
	for role, former := range formerDirectives {
		present := defaultPolicyPackPayload().BriefTemplates[role]
		stored := map[string]string{present: present, own: own}
		for _, text := range former {
			stored[text] = present
		}
		if role == domain.RunWorker {
			// Pin the previous default independently of the list of recognized directives.
			const previous = workerMethod +
				"When the change is finished, run the listed commands once, including the scoped Go tests when listed. " +
				"Repair in this session what your change broke, with a focused regression test where possible. Leave failures already on the base alone. " +
				"In your answer, name any check left to the node because a prerequisite is unavailable or it would exceed your remaining time. " +
				"Do not repeat a passing check on the same content. The node's checks after delivery alone count. " +
				previousWorkerRunLimits + formerWorkerTooling
			stored[previous] = present
		}
		for text, want := range stored {
			pack := defaultPolicyPackPayload()
			pack.BriefTemplates[role] = text
			raw, err := marshalJSON(pack)
			if err != nil {
				t.Fatal(err)
			}
			_, got, err := decodePolicyPack(domain.GenomeVersion{Label: "policy_pack-v1", PayloadJSON: raw}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got.BriefTemplates[role] != want {
				t.Errorf("%s: stored %q reads as %q, want %q", role, text, got.BriefTemplates[role], want)
			}
		}
	}
}

func TestIntentGuidanceAsksForHumanCheckOnlyOnRequest(t *testing.T) {
	const rule = "a probe for all that a command can check, and kind human only when the owner asked to judge the item"
	present := defaultPolicyPackPayload().BriefTemplates[domain.RunCoordinator]
	if !strings.Contains(present, rule) {
		t.Fatalf("default guidance does not limit human checks: %q", present)
	}
	for stored, want := range map[string]string{
		strings.Replace(present, rule, "a probe, or kind human for docs or visuals", 1): present,
		"Alice wants a human check for pictures.":                                       "Alice wants a human check for pictures.",
	} {
		pack := defaultPolicyPackPayload()
		pack.BriefTemplates[domain.RunCoordinator] = stored
		raw, err := marshalJSON(pack)
		if err != nil {
			t.Fatal(err)
		}
		_, got, err := decodePolicyPack(domain.GenomeVersion{Label: "policy_pack-v1", PayloadJSON: raw}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got.BriefTemplates[domain.RunCoordinator] != want {
			t.Errorf("stored %q reads as %q, want %q", stored, got.BriefTemplates[domain.RunCoordinator], want)
		}
	}
}

func TestReviewerDirectiveKeepsReportOutOfBlockingFindings(t *testing.T) {
	present := defaultPolicyPackPayload().BriefTemplates[domain.RunReviewer]
	for _, want := range []string{
		"A finding is about the delivered content",
		"a file or result that the goal asks for as its outcome is content",
		"What concerns only the worker's report, or a wish about how the work is done or how long it is, has the effect other",
		"it is recorded and never blocks",
	} {
		if n := strings.Count(present, want); n != 1 {
			t.Errorf("reviewer directive holds %q %d times, want once: %q", want, n, present)
		}
	}
	const previous = "Report only problems that this change introduces or parts of the goal that it leaves undone. " +
		"Do not demand more rigour than the rest of the repository shows. When nothing is worth fixing, approve without findings. " +
		"Run no tests that a check has already run on this commit, only a single one to prove a finding."
	if !slices.Contains(formerDirectives[domain.RunReviewer], previous) {
		t.Error("the previous reviewer default does not read as the present one")
	}
}
