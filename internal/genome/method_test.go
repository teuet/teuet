package genome

import (
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// TestDefaultWorkerBriefCarriesMethodDirective pins the slow-genome worker method directive
// (self-verify before claiming delivery, pin and report the exact commit SHA, repair a failed
// check with the smallest root-cause fix + regression test, never bypass a required check) plus a node-side mention of symbol-navigation/code-graph tooling, all as
// seeded policy_pack brief-template data (no new object, no new kernel code path).
func TestDefaultWorkerBriefCarriesMethodDirective(t *testing.T) {
	tmpl := defaultPolicyPackPayload().BriefTemplates[domain.RunWorker]
	lower := strings.ToLower(tmpl)

	for _, want := range []string{
		"self-verify",
		"acceptance check",
		"commit sha",
		"root-cause fix",
		"regression test",
		"never bypass",
		"required check",
	} {
		if !strings.Contains(lower, want) {
			t.Fatalf("worker brief template missing %q; got %q", want, tmpl)
		}
	}
	for _, want := range []string{"symbol-navigation", "code-graph"} {
		if !strings.Contains(lower, want) {
			t.Fatalf("worker brief template missing node-tooling mention %q; got %q", want, tmpl)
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

// TestWorkerBriefLeavesWholePackagesToTheChecks pins the worker's test scope: by name, only the
// tests of its own change, whole packages left to the required checks, and the node's CPU cap
// stated so workers do not override it.
func TestWorkerBriefLeavesWholePackagesToTheChecks(t *testing.T) {
	tmpl := defaultPolicyPackPayload().BriefTemplates[domain.RunWorker]
	lower := strings.ToLower(tmpl)
	for _, want := range []string{
		"narrow tests",
		"by name only the tests you wrote or changed",
		"leave whole packages and their dependents, even as a check's command, to the required checks",
		"gomaxprocs",
		"goflags=-p",
		"do not override",
	} {
		if !strings.Contains(lower, want) {
			t.Fatalf("worker brief template missing %q; got %q", want, tmpl)
		}
	}
}
