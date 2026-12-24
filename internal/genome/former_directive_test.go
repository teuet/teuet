package genome

import (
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
