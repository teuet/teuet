package genome

import (
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// TestDefaultWorkerBriefCarriesMethodDirective checks what the default policy tells workers
// about acceptance, commit evidence, and node tooling.
func TestDefaultWorkerBriefCarriesMethodDirective(t *testing.T) {
	tmpl := defaultPolicyPackPayload().BriefTemplates[domain.RunWorker]
	lower := strings.ToLower(tmpl)

	for _, want := range []string{
		"acceptance check",
		"commit sha",
		"repair in this session what your change broke",
		"regression test",
		"leave failures already on the base alone",
		"the node's checks after delivery alone count",
		"symbol-navigation",
		"code-graph",
	} {
		if !strings.Contains(lower, want) {
			t.Fatalf("worker brief template missing %q; got %q", want, tmpl)
		}
	}
}

// TestDefaultPolicyPackHasReviewFindingQualityLens pins the one seeded review lens encoding
// the finding-quality standard for the independent reviewer (SPEC's lens model already exists;
// this adds data, not a new concept).
func TestDefaultPolicyPackHasReviewFindingQualityLens(t *testing.T) {
	payload := defaultPolicyPackPayload()
	var found *domain.Lens
	for i := range payload.ReviewLenses {
		if payload.ReviewLenses[i].Kind == "review" {
			found = &payload.ReviewLenses[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("expected a seeded review lens, got %#v", payload.ReviewLenses)
	}
	if !found.Active {
		t.Fatalf("seeded review lens must be active: %#v", found)
	}
	if found.ID == "" || found.Name == "" {
		t.Fatalf("seeded review lens requires non-empty id and name: %#v", found)
	}
	lower := strings.ToLower(found.Prompt)
	for _, want := range []string{"trigger", "mechanism", "observable effect", "smallest test", "candidate", "sha"} {
		if !strings.Contains(lower, want) {
			t.Fatalf("review lens prompt missing %q; got %q", want, found.Prompt)
		}
	}
}

func TestWorkerBriefRunsChangedPackageTestsBeforeDelivery(t *testing.T) {
	tmpl := defaultPolicyPackPayload().BriefTemplates[domain.RunWorker]
	lower := strings.ToLower(tmpl)
	for _, want := range []string{
		"while working, run by name only the tests you wrote or changed",
		"before delivery, run the tests you wrote or changed and the tests of each package you changed, then deliver",
		"after delivery, the node runs the tests of dependent packages and every other listed check command once",
		"do not repeat a passing check on the same content",
		"gomaxprocs",
		"goflags=-p",
		"do not override",
	} {
		if !strings.Contains(lower, want) {
			t.Fatalf("worker brief template missing %q; got %q", want, tmpl)
		}
	}
	if strings.Contains(lower, "run the listed commands") || strings.Contains(lower, "scoped go tests") {
		t.Fatalf("worker brief still assigns node checks to the writer: %q", tmpl)
	}
}
