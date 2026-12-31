package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/testutil"
)

type instructionRuntime struct {
	stubPluginRT
	env map[string]string
}

func (r *instructionRuntime) Handshake() plugin.Handshake {
	hs := r.stubPluginRT.Handshake()
	hs.InstructionSurfaceDigest = "digest"
	hs.InstructionSurfaceFiles = []string{"AGENTS.md"}
	return hs
}

func (r *instructionRuntime) Start(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
	r.env = req.Env
	return r.stubPluginRT.Start(ctx, req, emit)
}

func TestNodeRunIsolatesUserConfig(t *testing.T) {
	cfg := nodeRunConfig{NodeID: "node-test", Once: true}
	home := testutil.SocketDir(t)
	writeNodeConfig(t, home, `{"isolate_user_config":true,"runtimes":[{"name":"fake","command":"sh","pool_id":"pool-1","models":["m1"]}]}`)
	k := newFleetKernelStub()
	startTestWatcher(t, home, &operator{l0: k, git: &scanGit{tip: "tip"}, actor: testActor, clock: fixedClock{}}, nil)
	if status := Run(t.Context(), []string{"--home", home, "node", "register", "--id", "node-test", "--runtime", "fake"}, nil, io.Discard, io.Discard); status != 0 {
		t.Fatalf("register node failed: %d", status)
	}
	k.pullResult = kernel.PullLeaseResult{Leased: true, Run: &domain.Run{
		ID: "run-test", DossierID: ptr(domain.ID("d-1")), Role: domain.RunWorker,
		Runtime: "fake", PoolID: "pool-1", LeaseEpoch: 1,
	}}
	rt := &instructionRuntime{stubPluginRT: stubPluginRT{events: []plugin.Event{
		{SessionID: "session-test"}, {Exit: &plugin.ExitEvent{Code: 0}},
	}}}
	deps := defaultNodeRunDeps()
	deps.newHost = func() plugin.Host { return stubPluginHost{rt: rt} }
	if err := runNodeAgent(t.Context(), home, cfg, io.Discard, deps); err != nil {
		t.Fatal(err)
	}
	if got := rt.env["TEUET_ISOLATE_USER_CONFIG"]; got != "1" {
		t.Fatalf("adapter isolation env = %q, want 1", got)
	}
}

func TestDoctorWarnsSharedPoolWithoutIsolation(t *testing.T) {
	for _, tc := range []struct {
		name, sharing string
		isolate, warn bool
	}{
		{"shared", "team_pool", false, true},
		{"isolated", "team_pool", true, false},
		{"personal", "own_only", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checks := slices.DeleteFunc(doctorForNode(t, tc.isolate, fmt.Sprintf(`"quota_sharing":%q`, tc.sharing)),
				func(check doctorCheck) bool { return !strings.HasPrefix(check.Name, "personal config") })
			var out bytes.Buffer
			if err := writeDoctorOutput(&out, checks, false); err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"warn", "AGENTS.md", "isolate_user_config"} {
				if strings.Contains(out.String(), want) != tc.warn {
					t.Errorf("isolation check contains %q, want %t: %s", want, tc.warn, &out)
				}
			}
		})
	}
}

func TestDoctorReportsSavedSupervisor(t *testing.T) {
	putFakeExecutables(t, "agy", "claude", "teuet-runtime-agy", "teuet-runtime-claude")
	for _, worker := range []string{"agy", "claude"} {
		t.Run(worker, func(t *testing.T) {
			config := fmt.Sprintf(`{
				"runtimes":[{"name":%q,"command":"teuet-runtime-%s","pool_id":"pool-1","models":["m1"]}],
				"host_l3":{"member":"alice","runtime":"agy"}
			}`, worker, worker)
			check := findDoctorCheck(t, doctorForConfig(t, config, `"healthy":true`), "supervisor")
			if !check.OK || check.Warning || check.Hint != "" || !strings.HasPrefix(check.Detail, "agy; ") ||
				!strings.Contains(check.Detail, "host_l3.context_window") {
				t.Fatalf("supervisor check = %+v", check)
			}
		})
	}
}

func doctorForNode(t *testing.T, isolate bool, fields string) []doctorCheck {
	t.Helper()
	config := fmt.Sprintf(`{"isolate_user_config":%t,"concurrency":1,"runtimes":[{"name":"fake","command":"sh","pool_id":"pool-1","models":["m1"]}]}`, isolate)
	return doctorForConfig(t, config, fields)
}

// doctorForConfig runs doctor against a server whose Fleet view holds node-test with these fields.
func doctorForConfig(t *testing.T, config, fields string) []doctorCheck {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			testCompatibleHealth(w, r)
		case "/node/repositories":
			fmt.Fprint(w, `{"result":[]}`)
		case "/deadman/notifier-status":
			fmt.Fprint(w, `{"result":{"configured":true}}`)
		case "/api/v1/views/now":
			fmt.Fprintf(w, `{"contract_version":%d,"nodes":{"value":[{"id":"node-test",%s}]}}`, domain.ReadContractVersion, fields)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	home := t.TempDir()
	token := filepath.Join(home, "token")
	if err := writePrivateLine(token, "test-token"); err != nil {
		t.Fatal(err)
	}
	writeNodeConfig(t, home, config)
	cfg := nodeDoctorConfig{nodeRunConfig: nodeRunConfig{NodeID: "node-test", Target: targetOptions{server.URL, token}}, viewerTokenFile: token}
	deps := defaultNodeRunDeps()
	deps.newHost = func() plugin.Host { return stubPluginHost{rt: &instructionRuntime{}} }
	checks, err := runNodeDoctor(t.Context(), home, cfg, deps)
	if err != nil {
		t.Fatal(err)
	}
	return checks
}

// TestDoctorRepeatsTheRunningAgentsLimit covers what doctor cannot compute: the active runs and
// the readings of the pools belong to the agent.
func TestDoctorRepeatsTheRunningAgentsLimit(t *testing.T) {
	for _, tc := range []struct{ name, node, want string }{
		{"one active run", `"healthy":true,"run_limit":"given limit (1 runs at once) · worker 4.00 GiB (recent process tree peaks)"`, "limited by given limit (1 runs at once) · worker 4.00 GiB (recent process tree peaks)"},
		{"pool at its reserve", `"healthy":true,"run_limit":"pool (at reserve or unavailable; 0 more runs at once)"`, "limited by pool (at reserve or unavailable; 0 more runs at once)"},
		{"checks under pressure", `"healthy":true,"run_limit":"automatic (up to 32 runs at once) · checks: CPU pressure (1 runs at once)"`, "limited by automatic (up to 32 runs at once) · checks: CPU pressure (1 runs at once)"},
		{"no running agent", `"healthy":false`, "limit unknown: no running agent reports it"},
		{"agent reports no limit", `"healthy":true`, "limit unknown: no running agent reports it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check := findDoctorCheck(t, doctorForNode(t, true, tc.node), "runs at once")
			if !check.OK || check.Detail != tc.want {
				t.Fatalf("check = %+v, want %q", check, tc.want)
			}
		})
	}
	if got := checkRunLimit(nil).Detail; !strings.HasPrefix(got, "limit unknown: cannot read") {
		t.Fatalf("without a readable status: %q", got)
	}
}
