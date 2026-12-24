package genome

import (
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
