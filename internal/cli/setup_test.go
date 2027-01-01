package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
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
	if settings != "" {
		writeSetupFixture(t, filepath.Join(home, nodeagent.NodeConfigName), settings)
	}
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

// followSetup configures the home and follows the start of its supervisor without waiting between reads.
func followSetup(t *testing.T, home string, profile remoteProfile, settings nodeagent.NodeConfig, discover runtimeDiscovery) (setupReport, []string, error) {
	t.Helper()
	report, start, err := configureSetup(t.Context(), home, profile, settings, setupOptions{}, false, nil, discover)
	start.poll = time.Millisecond
	var lines []string
	report.finishSupervisor(t.Context(), home, profile, start, joinTrialLimit, func(line string) { lines = append(lines, line) })
	return report, lines, err
}

func checkSupervisorFirstStep(t *testing.T, report setupReport, window, command string) {
	t.Helper()
	if report.FirstCommand != command || !strings.Contains(report.FirstStep, window) ||
		!strings.Contains(report.FirstStep, "Tell me how far this project is and who is working on what, then suggest one thing I could take on.") ||
		!strings.Contains(report.FirstStep, "I want to ... Turn it into a goal with measurable results, then start.") ||
		strings.Contains(report.text(), "say --to") || (command != "" && strings.Count(report.text(), command) != 1) {
		t.Fatalf("first step = %q, first command = %q", report.FirstStep, report.FirstCommand)
	}
}

func TestSetupKeepsHandMadeSettingsAndReportsOtherHost(t *testing.T) {
	const config = `{"runtimes":[{"name":"claude","command":"teuet-runtime-claude","reserve":37}], "host_l3":{"runtime":"codex","member":"alice","resume_args":[],"context_policy":"off"}}`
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
		report.SupervisorNode != "other" || report.SupervisorCLI != "codex" {
		t.Fatalf("setup facts = %+v", report)
	}
	checkSupervisorFirstStep(t, report, "Open your supervisor's window on that machine", "")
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
	var reads atomic.Int32
	started := filepath.Join(bin, "started")
	home := setupTestHome(t, func() domain.HostedL3Lease {
		if _, err := os.Stat(started); err != nil {
			return domain.HostedL3Lease{Mode: domain.L3Manual, Runtime: "claude", ExpiresAt: time.Now().Add(-time.Hour)}
		}
		// An ordinary first start answers after more reads than fit in five seconds.
		if reads.Add(1) <= 25 {
			return domain.HostedL3Lease{}
		}
		return domain.HostedL3Lease{Mode: domain.L3Hosted, NodeID: "local", Runtime: "codex", ExpiresAt: time.Now().Add(time.Hour)}
	}, "")
	writeSetupFixture(t, filepath.Join(bin, "codex"), "#!/bin/sh\nexit 0\n")
	writeSetupFixture(t, filepath.Join(bin, "systemctl"), "#!/bin/sh\n[ \"$2\" != is-active ] || exit 1\n[ \"$2\" != restart ] || : > "+quoteJoinHome(started)+"\n")
	tmux := "#!/bin/sh\ncase \"$1\" in\n-u) printf '$1\\tteuet-l3-alice\\t123\\t%s\\n' " +
		quoteJoinHome(filepath.Join(home, stateName, "l3-session-123")) + " ;;\ncapture-pane) printf 'Do you trust this directory?\\n' ;;\n*) exit 1 ;;\nesac\n"
	writeSetupFixture(t, filepath.Join(bin, "tmux"), tmux)
	settings, _, err := loadNodeConfig(home, true)
	if err != nil {
		t.Fatal(err)
	}
	settings.Runtimes = []nodeagent.RuntimeSpec{{Name: "codex", Command: "teuet-runtime-codex"}}
	discover := joinDiscover(func(spec nodeagent.RuntimeSpec) nodeagent.DiscoveredRuntime {
		return nodeagent.DiscoveredRuntime{Spec: spec, Qualified: true}
	})
	profile, err := readRemote(home)
	if err != nil {
		t.Fatal(err)
	}
	report, progress, err := followSetup(t, home, profile, settings, discover)
	if err != nil || report.SupervisorNode != "local" || report.SupervisorCLI != "codex" ||
		!strings.Contains(report.FirstCommand, "tmux attach") || !strings.Contains(report.FirstStep, "answer the vendor prompt") {
		t.Fatalf("hosted setup = %+v (%v)", report, err)
	}
	if len(progress) == 0 || !strings.Contains(progress[0], "Starting your supervisor (codex)") {
		t.Fatalf("progress = %q", progress)
	}
	attach := report.FirstCommand
	writeSetupFixture(t, filepath.Join(bin, "tmux"), strings.Replace(tmux, "Do you trust this directory?", "Ready", 1))
	if err := os.Remove(started); err != nil {
		t.Fatal(err)
	}
	settings, err = readNodeConfig(home)
	if err != nil || settings.HostL3 == nil || settings.UpgradePolicy.Mode != nodeagent.UpgradeModeAuto {
		t.Fatalf("configured host: %+v, policy: %+v (%v)", settings.HostL3, settings.UpgradePolicy, err)
	}
	report, _, err = followSetup(t, home, profile, settings, discover)
	if err != nil || report.SupervisorNode != "local" || report.SupervisorCLI != "codex" {
		t.Fatalf("configured host after manual expiry = %+v (%v)", report, err)
	}
	checkSupervisorFirstStep(t, report, "Open your supervisor's window", attach)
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

func TestSetupNamesTheRepairOfAMissingPrerequisite(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("hosting needs systemd or launchd; the package manager is a fake")
	}
	discover := joinDiscover(func(spec nodeagent.RuntimeSpec) nodeagent.DiscoveredRuntime {
		return nodeagent.DiscoveredRuntime{Spec: spec, Qualified: true}
	})
	for _, tc := range []struct {
		name, runtime, reason, command string
		path                           []string
	}{
		{"tmux", "codex", "tmux is missing", "sudo apt-get install -y tmux && teuet --home %s setup", []string{"codex", "apt-get", "git"}},
		{"signed out", "grok", "No signed-in CLI", "codex login && teuet --home %s join", []string{"codex", "tmux"}},
		{"no CLI", "grok", "No signed-in CLI", "curl -fsSL https://claude.ai/install.sh | bash && claude auth login && teuet --home %s join", []string{"tmux"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			putFakeExecutables(t, tc.path...)
			home := setupTestHome(t, func() domain.HostedL3Lease { return domain.HostedL3Lease{} },
				`{"runtimes":[{"name":"`+tc.runtime+`","command":"teuet-runtime-`+tc.runtime+`"}]}`)
			settings, err := readNodeConfig(home)
			if err != nil {
				t.Fatal(err)
			}
			profile, err := readRemote(home)
			if err != nil {
				t.Fatal(err)
			}
			report, _, err := followSetup(t, home, profile, settings, discover)
			want := strings.ReplaceAll(tc.command, "%s", quoteJoinHome(home))
			if err != nil || !strings.Contains(report.SupervisorReason, tc.reason) || report.SupervisorCommand != want ||
				!strings.Contains(report.text(), "`"+want+"`") || strings.Contains(report.text(), "unconfirmed") {
				t.Fatalf("report = %s (%v)", report.text(), err)
			}
		})
	}
}

func TestSupervisorIsUnconfirmedOnlyWhenUnread(t *testing.T) {
	var broken bool
	home := setupTestHome(t, func() domain.HostedL3Lease { return domain.HostedL3Lease{} }, `{}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if broken {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		_ = json.NewEncoder(w).Encode(domain.HostedL3Lease{Problem: "the session ended soon after it was started"})
	}))
	defer server.Close()
	viewer, err := api.NewClient(api.ClientConfig{BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	profile := remoteProfile{MemberID: "alice", NodeID: "local"}
	start := supervisorStart{viewer: viewer, spec: &nodeagent.HostL3Spec{Member: "alice", Runtime: "codex"}, poll: time.Millisecond}
	follow := func(ctx context.Context) setupReport {
		report := setupReport{MachineUsuallyOn: true}
		report.finishSupervisor(ctx, home, profile, start, time.Minute, func(string) {})
		return report
	}
	r := follow(t.Context())
	if r.SupervisorStatus != "not up yet" || !strings.Contains(r.SupervisorReason, "ended soon") ||
		!strings.HasSuffix(r.SupervisorCommand, "node service status --host-l3") {
		t.Fatalf("failed start = %+v", r)
	}
	checkSupervisorFirstStep(t, r, "When it is up, open your supervisor's window", "")
	broken = true
	start.spec, start.readErr = nil, errors.New("unread")
	if r := follow(t.Context()); r.SupervisorStatus != "unconfirmed" {
		t.Fatalf("unread status = %+v", r)
	}
}

func TestServeTeamSwitchAndReportOrder(t *testing.T) {
	discover := joinDiscover(func(spec nodeagent.RuntimeSpec) nodeagent.DiscoveredRuntime {
		return nodeagent.DiscoveredRuntime{Spec: spec, Qualified: true}
	})
	server, invite := joinTestServer(t)
	join := func(home, format string, more ...string) string {
		t.Helper()
		args := append([]string{"--home", home, "join", server, "--token-file", invite(), "--member", "alice", "--no-service",
			"--runtime", "claude=teuet-runtime-claude", "--host-l3", "no", format}, more...)
		var stdout, stderr bytes.Buffer
		if code := runCLI(t.Context(), args, &stdout, &stderr, dialCommand, watchDeps{}, discover); code != 0 {
			t.Fatalf("join exit=%d stderr=%s", code, &stderr)
		}
		return stdout.String()
	}
	inOrder := func(text string, parts ...string) {
		t.Helper()
		rest := text
		for _, part := range parts {
			_, after, ok := strings.Cut(rest, part)
			if !ok {
				t.Fatalf("%q is missing or out of order in:\n%s", part, text)
			}
			rest = after
		}
	}
	home := t.TempDir()
	inOrder(join(home, "--text"), "You joined the shared space of the team at "+server+" as alice", "Your own supervisor: ", "Tell it your goal",
		"This machine runs your items", "Option, off: run items of teammates with your quota", "setup --serve-team yes`")

	// The switch works on the registered machine and touches nothing else.
	config := filepath.Join(home, nodeagent.NodeConfigName)
	before, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	inOrder(invokeSetup(t, home, nil, "--serve-team", "yes", "--text"), "Option, on: ", "setup --serve-team no`")
	if report := decodeSetup(t, invokeSetup(t, home, nil, "--json")); report.ServeTeam == nil || !*report.ServeTeam {
		t.Fatalf("switched on = %+v", report)
	}
	inOrder(invokeSetup(t, home, nil, "--serve-team=no", "--text"), "Option, off: ")
	if report := decodeSetup(t, invokeSetup(t, home, nil, "--json")); report.ServeTeam == nil || *report.ServeTeam {
		t.Fatalf("switched off = %+v", report)
	}
	if after, err := os.ReadFile(config); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("the switch changed node.json: %s (%v)", after, err)
	}

	// An explicit supervisor credential must never fall back to the saved human token.
	profile, err := readRemote(home)
	if err != nil {
		t.Fatal(err)
	}
	token := joinedTokenPath(home, profile.TokenDir, domain.PrincipalL3)
	for _, extra := range [][]string{nil, {"--host-l3", "no"}} {
		args := []string{"--home", home, "--server", server, "--token-file", token, "setup", "--serve-team", "yes"}
		var out, stderr bytes.Buffer
		code := Run(t.Context(), append(args, extra...), nil, &out, &stderr)
		report := decodeSetup(t, invokeSetup(t, home, nil, "--json"))
		if code == 0 || !strings.Contains(stderr.String(), "forbidden") || report.ServeTeam == nil || *report.ServeTeam {
			t.Fatalf("supervisor setup %v exited %d, stderr=%q, sharing=%v", extra, code, &stderr, report.ServeTeam != nil && *report.ServeTeam)
		}
	}

	server, invite = joinTestServer(t)
	inOrder(join(t.TempDir(), "--json", "--serve-team", "yes"), `"setup"`, `"server"`, `"member"`, `"supervisor_status"`, `"first_command"`,
		`"worker_clis"`, `"serve_team": true`, `"serve_team_command"`, `"host_question"`)
	if _, err := parseJoinArgs([]string{"--serve-team", "yes", "--accept-from", "bob"}, runtime.GOOS); err == nil {
		t.Fatal("two ways to say whose items a machine takes were accepted")
	}
}

func TestSetupAgyScriptedCLIs(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("uses a fake systemd user service")
	}
	makeBin := func(t *testing.T, home string, started string, clis ...string) {
		t.Helper()
		bin := t.TempDir()
		t.Setenv("PATH", bin)
		t.Setenv("HOME", t.TempDir())
		for _, name := range clis {
			writeSetupFixture(t, filepath.Join(bin, name), "#!/bin/sh\nexit 0\n")
		}
		writeSetupFixture(t, filepath.Join(bin, "systemctl"), "#!/bin/sh\n[ \"$2\" != is-active ] || exit 1\n[ \"$2\" != restart ] || : > "+quoteJoinHome(started)+"\n")
		writeSetupFixture(t, filepath.Join(bin, "tmux"), "#!/bin/sh\ncase \"$1\" in\n-u) printf '$1\\tteuet-l3-alice\\t123\\t%s\\n' "+
			quoteJoinHome(filepath.Join(home, stateName, "l3-session-123"))+" ;;\ncapture-pane) printf 'ready\\n' ;;\n*) exit 1 ;;\nesac\n")
	}

	t.Run("only agy", func(t *testing.T) {
		started := filepath.Join(t.TempDir(), "started")
		home := setupTestHome(t, func() domain.HostedL3Lease {
			if _, err := os.Stat(started); err != nil {
				return domain.HostedL3Lease{}
			}
			return domain.HostedL3Lease{Mode: domain.L3Hosted, NodeID: "local", Runtime: "agy", ExpiresAt: time.Now().Add(time.Hour)}
		}, `{"runtimes":[{"name":"agy","command":"teuet-runtime-agy"}]}`)
		makeBin(t, home, started, "agy", "teuet-runtime-agy")
		settings, err := readNodeConfig(home)
		if err != nil {
			t.Fatal(err)
		}
		profile, err := readRemote(home)
		if err != nil {
			t.Fatal(err)
		}
		discover := joinDiscover(func(spec nodeagent.RuntimeSpec) nodeagent.DiscoveredRuntime {
			return nodeagent.DiscoveredRuntime{Spec: spec, Qualified: true}
		})
		report, _, err := followSetup(t, home, profile, settings, discover)
		if err != nil || report.SupervisorCLI != "agy" || report.SupervisorNode != "local" ||
			!strings.Contains(report.SupervisorNote, "host_l3.context_window") ||
			!strings.Contains(report.text(), "host_l3.context_window") {
			t.Fatalf("only agy setup = %+v\n%s (%v)", report, report.text(), err)
		}
		saved, err := readNodeConfig(home)
		if err != nil || saved.HostL3 == nil || saved.HostL3.Runtime != "agy" || saved.HostL3.ResumeArgs != nil || saved.HostL3.ContextWindow != 0 {
			t.Fatalf("saved host_l3 = %+v (%v)", saved.HostL3, err)
		}
		doc := doctorSupervisorCheck(t.Context(), home, nodeRunConfig{NodeConfig: saved}, nil)
		if !doc.OK || doc.Warning || !strings.Contains(doc.Detail, "agy") || !strings.Contains(doc.Detail, "host_l3.context_window") {
			t.Fatalf("doctor supervisor = %+v", doc)
		}
	})

	t.Run("agy and codex prefers codex", func(t *testing.T) {
		started := filepath.Join(t.TempDir(), "started")
		home := setupTestHome(t, func() domain.HostedL3Lease {
			if _, err := os.Stat(started); err != nil {
				return domain.HostedL3Lease{}
			}
			return domain.HostedL3Lease{Mode: domain.L3Hosted, NodeID: "local", Runtime: "codex", ExpiresAt: time.Now().Add(time.Hour)}
		}, `{"runtimes":[{"name":"agy","command":"teuet-runtime-agy"},{"name":"codex","command":"teuet-runtime-codex"}]}`)
		makeBin(t, home, started, "agy", "codex", "teuet-runtime-agy", "teuet-runtime-codex")
		settings, err := readNodeConfig(home)
		if err != nil {
			t.Fatal(err)
		}
		profile, err := readRemote(home)
		if err != nil {
			t.Fatal(err)
		}
		discover := joinDiscover(func(spec nodeagent.RuntimeSpec) nodeagent.DiscoveredRuntime {
			return nodeagent.DiscoveredRuntime{Spec: spec, Qualified: true}
		})
		report, _, err := followSetup(t, home, profile, settings, discover)
		if err != nil || report.SupervisorCLI != "codex" || report.SupervisorNote != "" {
			t.Fatalf("agy+codex setup = %+v (%v)", report, err)
		}
		saved, err := readNodeConfig(home)
		if err != nil || saved.HostL3 == nil || saved.HostL3.Runtime != "codex" {
			t.Fatalf("saved host_l3 = %+v (%v)", saved.HostL3, err)
		}
		doc := doctorSupervisorCheck(t.Context(), home, nodeRunConfig{NodeConfig: saved}, nil)
		if !doc.OK || doc.Warning || doc.Detail != "codex" {
			t.Fatalf("doctor supervisor = %+v", doc)
		}
	})

	t.Run("existing choice is preserved", func(t *testing.T) {
		const rawCfg = `{"runtimes":[{"name":"claude","command":"teuet-runtime-claude"},{"name":"agy","command":"teuet-runtime-agy"}], "host_l3":{"member":"alice","runtime":"agy","extra_args":["--custom"],"context_window":1048576}}`
		started := filepath.Join(t.TempDir(), "started")
		home := setupTestHome(t, func() domain.HostedL3Lease {
			return domain.HostedL3Lease{Mode: domain.L3Hosted, NodeID: "local", Runtime: "agy", ExpiresAt: time.Now().Add(time.Hour)}
		}, rawCfg)
		makeBin(t, home, started, "claude", "agy", "teuet-runtime-claude", "teuet-runtime-agy")
		settings, err := readNodeConfig(home)
		if err != nil {
			t.Fatal(err)
		}
		profile, err := readRemote(home)
		if err != nil {
			t.Fatal(err)
		}
		discover := joinDiscover(func(spec nodeagent.RuntimeSpec) nodeagent.DiscoveredRuntime {
			return nodeagent.DiscoveredRuntime{Spec: spec, Qualified: true}
		})
		report, _, err := followSetup(t, home, profile, settings, discover)
		if err != nil || report.SupervisorCLI != "agy" || report.SupervisorNote != "" {
			t.Fatalf("existing choice setup = %+v (%v)", report, err)
		}
		saved, err := readNodeConfig(home)
		if err != nil || saved.HostL3 == nil || saved.HostL3.Runtime != "agy" ||
			len(saved.HostL3.ExtraArgs) != 1 || saved.HostL3.ExtraArgs[0] != "--custom" || saved.HostL3.ContextWindow != 1048576 {
			t.Fatalf("existing host_l3 changed: %+v (%v)", saved.HostL3, err)
		}
		doc := doctorSupervisorCheck(t.Context(), home, nodeRunConfig{NodeConfig: saved}, nil)
		if !doc.OK || doc.Warning || doc.Detail != "agy" {
			t.Fatalf("doctor supervisor = %+v", doc)
		}
	})

	t.Run("agy not signed in", func(t *testing.T) {
		started := filepath.Join(t.TempDir(), "started")
		home := setupTestHome(t, func() domain.HostedL3Lease { return domain.HostedL3Lease{} },
			`{"runtimes":[{"name":"agy","command":"teuet-runtime-agy"}]}`)
		makeBin(t, home, started, "agy", "teuet-runtime-agy")
		settings, err := readNodeConfig(home)
		if err != nil {
			t.Fatal(err)
		}
		profile, err := readRemote(home)
		if err != nil {
			t.Fatal(err)
		}
		failedAgy := nodeagent.DiscoveredRuntime{
			Spec:        settings.Runtimes[0],
			Qualified:   false,
			ProbeResult: plugin.ProbeSuiteResult{RuntimeError: &plugin.RuntimeError{Class: plugin.ErrorAuth, LoginCommand: "agy login"}},
			Error:       "auth required",
		}
		discover := joinDiscover(func(spec nodeagent.RuntimeSpec) nodeagent.DiscoveredRuntime { return failedAgy })
		report, _, err := followSetup(t, home, profile, settings, discover)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"claude: not installed", "codex: not installed", "agy: not signed in"} {
			if !strings.Contains(report.SupervisorReason, want) {
				t.Fatalf("reason = %q, want %q", report.SupervisorReason, want)
			}
		}
		wantCmd := "agy login && " + homeCommand(home) + " join"
		if report.SupervisorCommand != wantCmd {
			t.Fatalf("command = %q, want %q", report.SupervisorCommand, wantCmd)
		}
		saved, err := readNodeConfig(home)
		if err != nil || saved.HostL3 != nil {
			t.Fatalf("unsigned agy should not set host_l3: %+v (%v)", saved.HostL3, err)
		}
		doc := doctorSupervisorCheck(t.Context(), home, nodeRunConfig{NodeConfig: saved}, []nodeagent.DiscoveredRuntime{failedAgy})
		if !doc.OK || !doc.Warning || !strings.Contains(doc.Detail, "agy: not signed in") ||
			!strings.Contains(doc.Detail, "claude: not installed") || !strings.Contains(doc.Detail, "codex: not installed") ||
			doc.Hint != wantCmd {
			t.Fatalf("doctor supervisor = %+v", doc)
		}
	})
}
