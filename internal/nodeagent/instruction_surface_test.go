package nodeagent

import (
	"context"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

// TestReceiptRecordsInstructionSurfaceDigest verifies the node carries a fake adapter's
// reported instruction-surface digest (plugin.Handshake) onto both the pool's probe report
// and the completed run's receipt, next to the pool's and run's other reported facts (SPEC
// §8.1, §9.1, §12.2; dossier id-CL3YPEOZX3ADR7KV5NA67HHPIN).
func TestReceiptRecordsInstructionSurfaceDigest(t *testing.T) {
	const wantDigest = "sha256:deadbeef"
	rt := &fakeRuntime{
		hs:        plugin.Handshake{InstructionSurfaceDigest: wantDigest, Capabilities: []string{plugin.CapabilityEffortInModel}},
		probeResp: plugin.ProbeResponse{OK: true},
		startHandler: func(_ context.Context, _ plugin.StartRequest, onEvent func(plugin.Event) error) error {
			return onEvent(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		},
	}
	host := &fakeHost{
		runtimes:   map[string]*fakeRuntime{"cmd": rt},
		qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
	}
	client := &fakeKernelClient{
		pulls: []kernel.PullLeaseResult{{
			Leased: true,
			Run: &domain.Run{
				ID: "run-1", DossierID: ptr(domain.ID("d-1")), Role: domain.RunWorker,
				Runtime: "alice-runtime", PoolID: "pool-1", LeaseEpoch: 1,
			},
			PathClaims: []domain.PathClaim{{RepoID: "repo-1"}},
		}},
	}
	ks := &fakeKeystore{}
	wt := &fakeWorktrees{result: Worktree{Path: "/wt/d-1/run-1", CommonGitDir: "/repo/.git", Branch: "fleet/d-1/run-1"}}
	ag := New(Config{
		NodeID:    "node-1",
		Runtimes:  []RuntimeSpec{{Name: "alice-runtime", Command: "cmd", PoolID: "pool-1"}},
		RepoRoots: map[domain.ID]string{"repo-1": "/repo"},
	}, client, host, ks, wt, nil, nil, fixedClock{baseTime})

	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(client.probes) != 1 || client.probes[0].InstructionSurfaceDigest != wantDigest || !client.probes[0].EffortInModel {
		t.Fatalf("pool probe report = %+v, want digest %q and EffortInModel=true", client.probes, wantDigest)
	}

	worked, err := ag.RunOnce(t.Context())
	if !worked || err != nil {
		t.Fatalf("RunOnce = (%v, %v)", worked, err)
	}
	if len(client.receipts) != 1 || client.receipts[0].InstructionSurfaceDigest != wantDigest {
		t.Fatalf("run receipt = %+v, want instruction surface digest %q", client.receipts, wantDigest)
	}
}

// TestDoctorWarnsOnPersonalSurfaceForTeamPool verifies the decision behind the `teuet node
// doctor` warning: a non-empty instruction surface digest on a team_pool node warns (the
// node owner's personal config would leak into teammates' runs), the same digest on
// own_only does not, and an empty digest never warns either way (SPEC §9.3, §12.2; dossier
// id-CL3YPEOZX3ADR7KV5NA67HHPIN).
func TestDoctorWarnsOnPersonalSurfaceForTeamPool(t *testing.T) {
	if got := InstructionSurfaceWarning(domain.QuotaTeamPool, "sha256:deadbeef"); got == "" {
		t.Fatal("team_pool node with a non-empty instruction surface should warn")
	}
	if got := InstructionSurfaceWarning(domain.QuotaOwnOnly, "sha256:deadbeef"); got != "" {
		t.Fatalf("own_only node should not warn, got %q", got)
	}
	if got := InstructionSurfaceWarning(domain.QuotaTeamPool, ""); got != "" {
		t.Fatalf("empty instruction surface should not warn, got %q", got)
	}
}
