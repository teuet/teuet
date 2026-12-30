package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/nodeagent"
)

func TestSetupAnswers(t *testing.T) {
	runtimes := []nodeagent.RuntimeSpec{{Name: "claude", Reserve: new(35.0)}, {Name: "codex"}}
	for _, tc := range []struct {
		name, input string
		host        bool
		reserve     *float64
	}{
		{"Enter uses the shown defaults", "\n\n", true, nil},
		{"terminal answers", "no\n42.5%\n", false, new(42.5)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var prompts bytes.Buffer
			host, reserve, err := setupAnswers(setupOptions{input: strings.NewReader(tc.input), prompts: &prompts}, true, runtimes)
			if err != nil || host != tc.host || (reserve == nil) != (tc.reserve == nil) ||
				reserve != nil && *reserve != *tc.reserve {
				t.Fatalf("host=%v reserve=%v err=%v", host, reserve, err)
			}
			want := hostQuestion + " [yes] " + reserveQuestion + " [claude 35%, codex 20%] "
			if prompts.String() != want {
				t.Fatalf("prompts = %q, want %q", &prompts, want)
			}
		})
	}
}

func setupTestHome(t *testing.T, seeStatus func() domain.HostedL3Lease, settings string) string {
	t.Helper()
	nodes := []domain.NodeStatus{{ID: "local", Healthy: true}}
	pools := []domain.PoolSnapshot{{NodeID: "local", Runtime: "claude", Models: []string{"model"}, ProbeOK: new(true)}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/l3/status":
			_ = json.NewEncoder(w).Encode(seeStatus())
		case "/api/v1/views/now":
			_ = json.NewEncoder(w).Encode(domain.NowView{ContractVersion: domain.ReadContractVersion,
				Nodes: domain.Reading[[]domain.NodeStatus]{Value: &nodes}, Pools: domain.Reading[[]domain.PoolSnapshot]{Value: &pools}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	home := t.TempDir()
	if err := publishJoin(home, remoteProfile{MemberID: "alice", NodeID: "local", Server: server.URL, TokenDir: pendingJoin}); err != nil {
		t.Fatal(err)
	}
	if err := writePrivateLine(joinedTokenPath(home, pendingJoin, domain.PrincipalHuman), "fixture-token"); err != nil {
		t.Fatal(err)
	}
	writeSetupFixture(t, filepath.Join(home, nodeagent.NodeConfigName), settings)
	return home
}

func writeSetupFixture(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o700); err != nil {
		t.Fatal(err)
	}
}

func invokeSetup(t *testing.T, home string, input io.Reader, args ...string) string {
	t.Helper()
	var out, stderr bytes.Buffer
	args = append([]string{"--home", home, "setup"}, args...)
	if code := Run(t.Context(), args, input, &out, &stderr); code != 0 || stderr.Len() > 0 {
		t.Fatalf("setup exit=%d, stderr=%q", code, &stderr)
	}
	return out.String()
}

func decodeSetup(t *testing.T, raw string) (report setupReport) {
	t.Helper()
	if err := json.Unmarshal([]byte(raw), &report); err != nil {
		t.Fatal(err)
	}
	return report
}

func TestSetupKeepsHandMadeSettingsAndReportsOtherHost(t *testing.T) {
	const config = `{"runtimes":[{"name":"claude","command":"teuet-runtime-claude","reserve":37}], "host_l3":{"runtime":"codex","member":"alice","context_policy":"off"}}`
	home := setupTestHome(t, func() domain.HostedL3Lease {
		return domain.HostedL3Lease{Mode: domain.L3Hosted, NodeID: "other", Runtime: "codex", ExpiresAt: time.Now().Add(time.Hour)}
	}, config)
	in, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	defer writer.Close()
	// Leave the pipe open. Setup can return only if it skips reading it.
	report := decodeSetup(t, invokeSetup(t, home, in, "--json"))
	if !report.MachineUsuallyOn || len(report.Reserves) != 1 || report.Reserves[0].Percent != 37 ||
		report.SupervisorNode != "other" || report.SupervisorCLI != "codex" || !strings.Contains(report.FirstCommand, "say --to") {
		t.Fatalf("setup facts = %+v", report)
	}
	if len(report.WorkerCLIs) != 1 || report.WorkerCLIs[0] != "claude" {
		t.Fatalf("worker CLIs = %v", report.WorkerCLIs)
	}
	if text := invokeSetup(t, home, in, "--text"); text != report.text() || strings.Count(text, "\n") > 15 {
		t.Fatalf("text differs from JSON facts:\n%s", text)
	}
	raw, err := os.ReadFile(filepath.Join(home, nodeagent.NodeConfigName))
	if err != nil || string(raw) != config {
		t.Fatalf("hand-made settings changed: %s, %v", raw, err)
	}
}

func TestSetupOptionsAndNoHostCLI(t *testing.T) {
	putFakeExecutables(t, "tmux")
	home := setupTestHome(t, func() domain.HostedL3Lease { return domain.HostedL3Lease{} },
		`{"runtimes":[{"name":"grok","command":"teuet-runtime-grok"}]}`)
	report := decodeSetup(t, invokeSetup(t, home, nil, "--json"))
	if !report.MachineUsuallyOn || report.Reserves[0].Percent != 20 ||
		!strings.Contains(report.FirstCommand, "l3 brief") || report.SupervisorNode != "" {
		t.Fatalf("default setup = %+v", report)
	}
	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		if !strings.Contains(report.SupervisorReason, "No signed-in CLI") {
			t.Fatalf("reason = %q", report.SupervisorReason)
		}
	}
	report = decodeSetup(t, invokeSetup(t, home, nil, "--host-l3=no", "--reserve", "40", "--json"))
	if report.MachineUsuallyOn || report.Reserves[0].Percent != 40 {
		t.Fatalf("explicit setup = %+v", report)
	}
	path := filepath.Join(home, nodeagent.NodeConfigName)
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	report = decodeSetup(t, invokeSetup(t, home, nil, "--json"))
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) || report.MachineUsuallyOn || report.Reserves[0].Percent != 40 {
		t.Fatalf("second setup rewrote settings or changed defaults: %+v (%v)", report, err)
	}
}

func TestSetupStartsHostedServiceAndShowsVendorPrompt(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("uses a fake systemd user service")
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	t.Setenv("HOME", t.TempDir())
	started := filepath.Join(bin, "started")
	home := setupTestHome(t, func() domain.HostedL3Lease {
		if _, err := os.Stat(started); err != nil {
			return domain.HostedL3Lease{Mode: domain.L3Manual, Runtime: "claude", ExpiresAt: time.Now().Add(-time.Hour)}
		}
		return domain.HostedL3Lease{Mode: domain.L3Hosted, NodeID: "local", Runtime: "codex", ExpiresAt: time.Now().Add(time.Hour)}
	}, `{"runtimes":[{"name":"codex","command":"teuet-runtime-codex"}]}`)
	writeSetupFixture(t, filepath.Join(bin, "codex"), "#!/bin/sh\nexit 0\n")
	writeSetupFixture(t, filepath.Join(bin, "systemctl"), "#!/bin/sh\n[ \"$2\" != is-active ] || exit 1\n[ \"$2\" != restart ] || : > "+quoteJoinHome(started)+"\n")
	writeSetupFixture(t, filepath.Join(bin, "tmux"), "#!/bin/sh\ncase \"$1\" in\n-u) printf '$1\\tteuet-l3-alice\\t123\\t%s\\n' "+
		quoteJoinHome(filepath.Join(home, stateName, "l3-session-123"))+" ;;\ncapture-pane) printf 'Do you trust this directory?\\n' ;;\n*) exit 1 ;;\nesac\n")
	settings, err := readNodeConfig(home)
	if err != nil {
		t.Fatal(err)
	}
	discover := joinDiscover(func(spec nodeagent.RuntimeSpec) nodeagent.DiscoveredRuntime {
		return nodeagent.DiscoveredRuntime{Spec: spec, Qualified: true}
	})
	profile, err := readRemote(home)
	if err != nil {
		t.Fatal(err)
	}
	report, err := configureSetup(t.Context(), home, profile, settings, setupOptions{}, false, nil, discover)
	if err != nil || report.SupervisorNode != "local" || report.SupervisorCLI != "codex" ||
		!strings.Contains(report.FirstCommand, "tmux attach") || !strings.Contains(report.FirstStep, "answer the vendor prompt") {
		t.Fatalf("hosted setup = %+v (%v)", report, err)
	}
	if err := os.Remove(started); err != nil {
		t.Fatal(err)
	}
	settings, err = readNodeConfig(home)
	if err != nil || settings.HostL3 == nil {
		t.Fatalf("configured host: %+v (%v)", settings.HostL3, err)
	}
	report, err = configureSetup(t.Context(), home, profile, settings, setupOptions{}, false, nil, discover)
	if err != nil || report.SupervisorNode != "local" || report.SupervisorCLI != "codex" {
		t.Fatalf("configured host after manual expiry = %+v (%v)", report, err)
	}
}

func TestJoinAndSetupShareOptions(t *testing.T) {
	server, invite := joinTestServer(t)
	home := t.TempDir()
	args := []string{"--home", home, "join", server, "--token-file", invite(), "--member", "alice", "--node", "local",
		"--no-service", "--runtime", "claude=teuet-runtime-claude", "--host-l3", "no", "--reserve", "31", "--json"}
	discover := joinDiscover(func(spec nodeagent.RuntimeSpec) nodeagent.DiscoveredRuntime {
		return nodeagent.DiscoveredRuntime{Spec: spec, Qualified: true}
	})
	var stdout, stderr bytes.Buffer
	if code := runCLI(t.Context(), args, &stdout, &stderr, dialCommand, watchDeps{}, discover); code != 0 {
		t.Fatalf("join exit=%d stderr=%s", code, &stderr)
	}
	var join joinOutput
	if err := json.Unmarshal(stdout.Bytes(), &join); err != nil {
		t.Fatal(err)
	}
	setup := decodeSetup(t, invokeSetup(t, home, nil, "--json"))
	if join.Setup.text() != setup.text() || setup.MachineUsuallyOn || len(setup.Reserves) != 1 || setup.Reserves[0].Percent != 31 {
		t.Fatalf("join and setup differ from the requested settings:\njoin\n%s\nsetup\n%s", join.Setup.text(), setup.text())
	}
}

func TestSetupHostsAfterAnExpiredManualSession(t *testing.T) {
	const reason = "The server selected a supervisor you open yourself."
	for _, live := range []bool{true, false} {
		lease := domain.HostedL3Lease{Mode: domain.L3Manual, ExpiresAt: time.Now().Add(-time.Hour)}
		if live {
			lease.ExpiresAt = time.Now().Add(time.Hour)
		}
		if got := setupHostingReason(remoteProfile{MemberID: "alice"}, lease, nil, false); (got == reason) != live {
			t.Fatalf("live=%t: %q", live, got)
		}
	}
}
