package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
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

func TestNodeRunIsolateUserConfigFlag(t *testing.T) {
	cfg, err := parseNodeRunArgs([]string{"--node", "node-test", "--runtime",
		`{"name":"fake","command":"sh","pool_id":"pool-1","models":["m1"]}`,
		"--once", "--isolate-user-config"})
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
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
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/node/repositories":
					fmt.Fprint(w, `{"result":[]}`)
				case "/api/v1/views/now":
					fmt.Fprintf(w, `{"contract_version":%d,"nodes":{"value":[{"id":"node-test","quota_sharing":%q}]}}`, domain.ReadContractVersion, tc.sharing)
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
			args := []string{"--node", "node-test", "--server", server.URL, "--token-file", token, "--viewer-token-file", token, "--runtime", "fake=sh"}
			if tc.isolate {
				args = append(args, "--isolate-user-config")
			}
			cfg, _, err := parseNodeDoctorArgs(args)
			if err != nil {
				t.Fatal(err)
			}
			deps := defaultNodeRunDeps()
			deps.newHost = func() plugin.Host { return stubPluginHost{rt: &instructionRuntime{}} }
			checks, err := runNodeDoctor(t.Context(), home, cfg, deps)
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if err := writeDoctorOutput(&out, checks, false); err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"warn", "AGENTS.md", "--isolate-user-config"} {
				if strings.Contains(out.String(), want) != tc.warn {
					t.Errorf("doctor output contains %q, want %t: %s", want, tc.warn, &out)
				}
			}
		})
	}
}
