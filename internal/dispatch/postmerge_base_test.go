package dispatch

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// verifierBaseRef extracts base_ref from a rendered verifier lease brief.
func verifierBaseRef(t *testing.T, brief string) string {
	t.Helper()
	var payload struct {
		BaseRef string `json:"base_ref"`
	}
	if err := json.Unmarshal([]byte(brief), &payload); err != nil {
		t.Fatalf("verifier brief is not JSON: %v\n%s", err, brief)
	}
	return payload.BaseRef
}

// TestRenderLeaseBriefPostMergeVerifierOmitsBase: after the merge the protected ref
// already contains the delivery, so the verifier brief names no base.
func TestRenderLeaseBriefPostMergeVerifierOmitsBase(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	tx, d, _, _, run := queueDeliveredRun(t, now, domain.RunVerifier)

	brief, err := (&scheduler{}).renderLeaseBrief(context.Background(), tx, &d, run, nil,
		map[domain.ID]string{"repo-1": "refs/heads/release"}, nil)
	if err != nil {
		t.Fatalf("renderLeaseBrief: %v", err)
	}
	if got := verifierBaseRef(t, brief); got != "" {
		t.Fatalf("base_ref = %q, want empty (brief: %s)", got, brief)
	}
}
