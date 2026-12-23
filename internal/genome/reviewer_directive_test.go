package genome

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestSeededReviewerDirectiveReadsAsPresentDefault(t *testing.T) {
	for stored, want := range map[string]string{
		seededReviewerDirective:        defaultReviewerDirective,
		defaultReviewerDirective:       defaultReviewerDirective,
		"Alice wants short sentences.": "Alice wants short sentences.",
	} {
		pack := defaultPolicyPackPayload()
		pack.BriefTemplates[domain.RunReviewer] = stored
		raw, err := marshalJSON(pack)
		if err != nil {
			t.Fatal(err)
		}
		_, got, err := decodePolicyPack(domain.GenomeVersion{Label: "policy_pack-v1", PayloadJSON: raw}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got.BriefTemplates[domain.RunReviewer] != want {
			t.Errorf("stored %q reads as %q, want %q", stored, got.BriefTemplates[domain.RunReviewer], want)
		}
	}
}
