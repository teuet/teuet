package nodeagent

import (
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

func TestNodeTakesThePermissionBeforeTheRuntime(t *testing.T) {
	const place = "example.invalid/notes"
	for _, tc := range []struct {
		name   string
		role   domain.RunRole
		result kernel.CheckSideEffectResult
		starts bool
		checks int
	}{
		{"allowed", domain.RunWorker, kernel.CheckSideEffectResult{Allowed: true}, true, 1},
		{"already done", domain.RunWorker, kernel.CheckSideEffectResult{
			Reason: "already_committed", SideEffect: domain.SideEffect{State: domain.SideEffectCommitted}}, true, 1},
		{"refused", domain.RunWorker, kernel.CheckSideEffectResult{Reason: "authorization_required"}, false, 1},
		{"unknown", domain.RunWorker, kernel.CheckSideEffectResult{
			Reason: "outcome_unknown", SideEffect: domain.SideEffect{State: domain.SideEffectOutcomeUnknown}}, false, 1},
		{"reviewer", domain.RunReviewer, kernel.CheckSideEffectResult{}, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newBundleNode(t)
			n.client.checkResult = tc.result
			started := false
			n.work = func(req plugin.StartRequest) string {
				started = true
				n.client.mu.Lock()
				defer n.client.mu.Unlock()
				if len(n.client.checkRequests) != tc.checks {
					t.Errorf("the runtime started after %d permission checks, want %d", len(n.client.checkRequests), tc.checks)
				}
				if tc.role == domain.RunWorker {
					writeOutput(t, req.Env["TEUET_OUTPUT_DIR"], "sent.txt", "sent to bob")
				}
				return "letter.md is fine.\nReview-Disposition: approve"
			}
			pull := kernel.PullLeaseResult{Place: place, RepoIDs: []domain.ID{"place"}, LeaseNonce: "nonce", ChangedPaths: []string{"letter.md"}}
			if tc.role == domain.RunReviewer {
				pull.Place, pull.RepoIDs = "", nil
				pull.ReviewArtifact = putBundle(t, n.cas, map[string]string{"letter.md": "Dear bob"})
			}
			receipt := n.run(t, tc.role, pull)
			if started != tc.starts || len(n.client.checkRequests) != tc.checks {
				t.Fatalf("started = %v after %d checks, want %v after %d", started, len(n.client.checkRequests), tc.starts, tc.checks)
			}
			if tc.checks > 0 {
				req := n.client.checkRequests[0]
				want := domain.SideEffectOpID("dossier", req.IntentRev, domain.ActionDeploy, place)
				if req.OpID != want || req.RunID != receipt.RunID || req.LeaseEpoch != 1 || req.LeaseNonce != "nonce" || req.Target != place {
					t.Fatalf("permission request = %+v", req)
				}
			}
			if tc.starts != (receipt.Outcome == domain.RunSucceeded) || !tc.starts && !strings.Contains(receipt.ErrorMessage, "the runtime was not started") {
				t.Fatalf("receipt = %+v", receipt)
			}
		})
	}
}
