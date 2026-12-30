package cli

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/testutil"
)

// TestNodeServiceRendersSystemdUnit covers `teuet node service install` on Linux
// (SPEC §8.3, requirement 2): the rendered systemd --user unit runs `teuet node run`
// with the resolved home and teuet binary's own path, records the current PATH so
// agent CLIs and go are found, and restarts on failure. It never touches the real
// system: only the text renderSystemdUnit produces is checked.
func TestNodeServiceRendersSystemdUnit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix service fixture")
	}
	spec, err := buildServiceSpec(nodeServiceConfig{}, "/opt/teuet/teuet", "/usr/bin:/opt/bin", "/home/alice/.teuet")
	if err != nil {
		t.Fatalf("buildServiceSpec: %v", err)
	}
	unit := renderSystemdUnit(spec)

	if nodeagent.DefaultDrainTimeout <= nodeagent.DefaultRunWall {
		t.Fatalf("DefaultDrainTimeout (%v) must exceed DefaultRunWall (%v)", nodeagent.DefaultDrainTimeout, nodeagent.DefaultRunWall)
	}
	if serviceStopTimeout <= nodeagent.DefaultDrainTimeout {
		t.Fatalf("serviceStopTimeout (%v) must exceed DefaultDrainTimeout (%v)", serviceStopTimeout, nodeagent.DefaultDrainTimeout)
	}
	wantStop := fmt.Sprintf("TimeoutStopSec=%d\n", int(serviceStopTimeout.Seconds()))

	for _, want := range []string{
		"[Unit]",
		"[Service]",
		"[Install]",
		"ExecStart=/opt/teuet/teuet --home /home/alice/.teuet node run",
		`Environment="PATH=/usr/bin:/opt/bin"`,
		"Restart=on-failure",
		"KillMode=mixed\n",
		wantStop,
		"WantedBy=default.target",
	} {
		if !containsLine(unit, want) {
			t.Errorf("rendered systemd unit missing %q; got:\n%s", want, unit)
		}
	}

	// The hosted-L3 service is a second unit that reads the same node.json.
	host, err := buildServiceSpec(nodeServiceConfig{HostL3: true}, "/opt/teuet/teuet", "/usr/bin", "/home/alice/.teuet")
	if err != nil {
		t.Fatalf("buildServiceSpec host-l3: %v", err)
	}
	if unit := renderSystemdUnit(host); !strings.HasPrefix(host.Name, "teuet-node-l3-") || !containsLine(unit, "ExecStart=/opt/teuet/teuet --home /home/alice/.teuet node run --host-l3\n") || !containsLine(unit, "KillMode=process\n") {
		t.Errorf("hosted-L3 unit %s:\n%s", host.Name, unit)
	}
}

// TestNodeServiceRendersLaunchdPlist covers `teuet node service install` on macOS
// (SPEC §8.3, requirement 3): the rendered LaunchAgent plist runs the same argv as one
// ProgramArguments entry per element, records PATH, and is kept alive. It never touches
// the real system: only the text renderLaunchdPlist produces is checked.
func TestNodeServiceRendersLaunchdPlist(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix service fixture")
	}
	spec, err := buildServiceSpec(nodeServiceConfig{}, "/usr/local/bin/teuet", "/usr/bin:/opt/bin", "/Users/alice/.teuet")
	if err != nil {
		t.Fatalf("buildServiceSpec: %v", err)
	}
	plist := renderLaunchdPlist(spec)

	for _, want := range []string{
		`<?xml version="1.0" encoding="UTF-8"?>`,
		"<key>Label</key>",
		"<string>" + launchdLabel(spec.Name) + "</string>",
		"<key>ProgramArguments</key>",
		"<string>/usr/local/bin/teuet</string>",
		"<string>--home</string>",
		"<string>/Users/alice/.teuet</string>",
		"<string>node</string>",
		"<string>run</string>",
		"<key>PATH</key>",
		"<string>/usr/bin:/opt/bin</string>",
		"<key>RunAtLoad</key>",
		"<key>KeepAlive</key>",
		fmt.Sprintf("<key>ExitTimeOut</key>\n\t<integer>%d</integer>\n", int(serviceStopTimeout.Seconds())),
	} {
		if !containsLine(plist, want) {
			t.Errorf("rendered launchd plist missing %q; got:\n%s", want, plist)
		}
	}

	hostSpec, err := buildServiceSpec(nodeServiceConfig{HostL3: true}, "/usr/local/bin/teuet", "/usr/bin", "/Users/alice/.teuet")
	if err != nil {
		t.Fatalf("buildServiceSpec host-l3: %v", err)
	}
	host := renderLaunchdPlist(hostSpec)
	for _, want := range []string{"<string>" + launchdLabel(hostSpec.Name) + "</string>", "<string>--home</string>", "<string>/Users/alice/.teuet</string>", "<string>--host-l3</string>", "<key>AbandonProcessGroup</key>\n\t<true/>"} {
		if !containsLine(host, want) {
			t.Errorf("hosted-L3 plist missing %q; got:\n%s", want, host)
		}
	}
}

func TestNodeServiceReinstallRestarts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix service fixture")
	}
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)

	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "systemctl.log")
	t.Setenv("TEUET_TEST_SYSTEMCTL_LOG", logPath)
	fakeSystemctl := filepath.Join(binDir, "systemctl")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$TEUET_TEST_SYSTEMCTL_LOG\"\n"
	if err := os.WriteFile(fakeSystemctl, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake systemctl: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	spec, err := buildServiceSpec(nodeServiceConfig{}, "/opt/teuet/teuet", "/usr/bin", filepath.Join(tempHome, "alice-teuet"))
	if err != nil {
		t.Fatalf("buildServiceSpec: %v", err)
	}
	if hint := nodeRestartHint(spec.Args[2], spec.Args[0], false); hint != "restart the node to run it" {
		t.Fatalf("without a service got %q", hint)
	}

	for i := range 2 {
		var out bytes.Buffer
		if err := runSystemdService("install", spec, &out); err != nil {
			t.Fatalf("install #%d: %v", i+1, err)
		}
		if !strings.Contains(out.String(), "installed and started teuet-node") {
			t.Fatalf("install #%d output = %q", i+1, out.String())
		}
	}

	if runtime.GOOS == "linux" {
		// The binary can already be current while the service still runs the old process.
		var out bytes.Buffer
		if err := runNodeUpgrade(t.Context(), spec.Args[2], nodeUpgradeConfig{To: Version}, &out); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "systemctl --user restart "+spec.Name+".service") {
			t.Fatalf("installed service hint = %q", out.String())
		}
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read systemctl log: %v", err)
	}
	got := strings.TrimSpace(string(raw))
	want := strings.Join([]string{
		"--user daemon-reload",
		"--user enable " + spec.Name + ".service",
		"--user restart " + spec.Name + ".service",
		"--user daemon-reload",
		"--user enable " + spec.Name + ".service",
		"--user restart " + spec.Name + ".service",
	}, "\n")
	if got != want {
		t.Fatalf("systemctl calls:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

func TestNodeServiceUninstallEndsOnlyHostedSession(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("uses a fake systemctl")
	}
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not on PATH")
	}
	socket := testutil.SocketDir(t)
	t.Setenv("TMUX_TMPDIR", socket)
	// A service has neither TMUX nor necessarily a UTF-8 locale.
	t.Setenv("TMUX", "")
	os.Unsetenv("TMUX")
	t.Setenv("LC_ALL", "C")
	t.Cleanup(func() { _ = exec.Command("tmux", "kill-server").Run() })

	home := filepath.Join(t.TempDir(), "zoë's profile")
	bin := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(home, stateName)
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	tmux := func(args ...string) {
		t.Helper()
		if out, err := exec.CommandContext(t.Context(), "tmux", args...).CombinedOutput(); err != nil {
			t.Fatalf("tmux %v: %v: %s", args, err, out)
		}
	}
	for _, session := range []struct {
		member string
		mark   string
		pane   []string
	}{
		{"alice2", filepath.Join(state+"-other", "l3-session-123"), []string{"sleep", "60"}},
		{"alice", filepath.Join(state, "l3-session-123"), []string{"sleep", "60"}},
		{"bob", "", []string{"sleep", "60"}},
		{"carol", "", []string{"env", "TEUET_HOST_L3_MEMBER=carol",
			"TEUET_L3_SESSION=" + filepath.Join(state, "l3-session-456"),
			"sh", "-c", "tmux wait-for -U legacy-ready; read -r unused"}},
	} {
		if session.member == "carol" {
			tmux("wait-for", "-L", "legacy-ready")
		}
		name := "teuet-l3-" + session.member
		args := append([]string{"-f", "/dev/null", "new-session", "-d", "-s", name}, session.pane...)
		if session.mark != "" {
			args = append(args, ";", "set-option", "-t", "="+name+":", "@teuet_l3", session.mark)
		}
		tmux(args...)
	}
	tmux("wait-for", "-L", "legacy-ready")
	alive := func(member string) bool {
		return exec.Command("tmux", "has-session", "-t", "=teuet-l3-"+member).Run() == nil
	}
	var out bytes.Buffer
	if err := runNodeService(home, nodeServiceConfig{Action: "uninstall"}, &out); err != nil || !alive("alice") {
		t.Fatalf("worker uninstall affected hosted session: %v", err)
	}
	cfg := nodeServiceConfig{Action: "uninstall", HostL3: true}
	out.Reset()
	if err := runNodeService(home, cfg, &out); err != nil {
		t.Fatal(err)
	}
	if alice, alice2, bob, carol := alive("alice"), alive("alice2"), alive("bob"), alive("carol"); alice || !alice2 || !bob || carol || !strings.Contains(out.String(), "ended hosted L3 session") {
		t.Fatalf("hosted uninstall left the wrong sessions or output: alive alice=%t alice2=%t bob=%t carol=%t, output=%q", alice, alice2, bob, carol, out.String())
	}
	out.Reset()
	if err := runNodeService(home, cfg, &out); err != nil || strings.Contains(out.String(), "ended hosted L3 session") {
		t.Fatalf("repeated uninstall: %v, %q", err, out.String())
	}
}

func TestNodeServiceSeparatesProfiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix service fixture")
	}
	bob, err := buildServiceSpec(nodeServiceConfig{}, "/bin/teuet", "/bin", "/tmp/bob/.teuet")
	if err != nil {
		t.Fatal(err)
	}
	alice, err := buildServiceSpec(nodeServiceConfig{}, "/bin/teuet", "/bin", "/tmp/alice/.teuet")
	if err != nil {
		t.Fatal(err)
	}
	if bob.Name == alice.Name || launchdLabel(bob.Name) == launchdLabel(alice.Name) {
		t.Fatalf("profiles share the same service name: %s", bob.Name)
	}
}

func TestNodeServiceKeepsHome(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix service fixture")
	}
	absHome := filepath.Join(t.TempDir(), "alice-home")
	for _, tc := range []struct {
		name   string
		hostL3 bool
		suffix string
	}{
		{name: "worker", hostL3: false, suffix: ""},
		{name: "host-l3", hostL3: true, suffix: " --host-l3"},
	} {
		t.Run("abs_"+tc.name, func(t *testing.T) {
			spec, err := buildServiceSpec(nodeServiceConfig{HostL3: tc.hostL3}, "/opt/teuet/teuet", "/usr/bin", absHome)
			if err != nil {
				t.Fatalf("buildServiceSpec: %v", err)
			}
			unit := renderSystemdUnit(spec)
			wantExec := "ExecStart=/opt/teuet/teuet --home " + absHome + " node run" + tc.suffix
			if !containsLine(unit, wantExec) {
				t.Errorf("unit missing %q; got:\n%s", wantExec, unit)
			}
			plist := renderLaunchdPlist(spec)
			wantArgs := "\t\t<string>/opt/teuet/teuet</string>\n\t\t<string>--home</string>\n\t\t<string>" + absHome + "</string>\n\t\t<string>node</string>\n\t\t<string>run</string>\n"
			if !containsLine(plist, wantArgs) {
				t.Errorf("plist missing %q; got:\n%s", wantArgs, plist)
			}
		})
	}

	base := t.TempDir()
	t.Chdir(base)
	relHome := "bob-profile"
	wantAbs, err := filepath.Abs(relHome)
	if err != nil {
		t.Fatalf("filepath.Abs: %v", err)
	}
	for _, hostL3 := range []bool{false, true} {
		spec, err := buildServiceSpec(nodeServiceConfig{HostL3: hostL3}, "/opt/teuet/teuet", "/usr/bin", relHome)
		if err != nil {
			t.Fatalf("buildServiceSpec relative: %v", err)
		}
		unit, plist := renderSystemdUnit(spec), renderLaunchdPlist(spec)
		if want := "ExecStart=/opt/teuet/teuet --home " + wantAbs + " node run"; !containsLine(unit, want) {
			t.Errorf("relative home unit missing %q; got:\n%s", want, unit)
		}
		if want := "\t\t<string>--home</string>\n\t\t<string>" + wantAbs + "</string>\n"; !containsLine(plist, want) {
			t.Errorf("relative home plist missing %q; got:\n%s", want, plist)
		}
	}
}

func containsLine(text, substr string) bool {
	return strings.Contains(text, substr)
}

func TestParseNodeServiceArgs(t *testing.T) {
	cfg, err := parseNodeServiceArgs([]string{"install"})
	if err != nil {
		t.Fatalf("parseNodeServiceArgs: %v", err)
	}
	if cfg.Action != "install" || cfg.HostL3 {
		t.Fatalf("cfg = %+v, want install with no host-l3", cfg)
	}

	cfg, err = parseNodeServiceArgs([]string{"status", "--host-l3"})
	if err != nil {
		t.Fatalf("parseNodeServiceArgs with --host-l3: %v", err)
	}
	if cfg.Action != "status" || !cfg.HostL3 {
		t.Fatalf("cfg = %+v, want status with host-l3", cfg)
	}

	if _, err := parseNodeServiceArgs([]string{"bogus"}); err == nil {
		t.Fatal("parseNodeServiceArgs accepted an unknown action")
	}
	if _, err := parseNodeServiceArgs(nil); err == nil {
		t.Fatal("parseNodeServiceArgs accepted no action")
	}
	if _, err := parseNodeServiceArgs([]string{"install", "--host-l3", `{"member":"alice"}`}); err == nil {
		t.Fatal("parseNodeServiceArgs accepted a hosted session outside node.json")
	}
}

func TestSystemdStatusDistinguishesInactiveFromManagerFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("systemctl fixture requires a Unix shell")
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	t.Setenv("HOME", t.TempDir())
	systemctl := filepath.Join(bin, "systemctl")
	spec := serviceSpec{Name: "teuet-node-test"}
	for _, tc := range []struct {
		name, command, want string
		fail                bool
	}{
		{"inactive", "echo inactive; exit 3", "inactive", false},
		{"missing unit", "echo unknown; exit 4", "unknown", false},
		{"unreachable manager", "echo 'Failed to connect to bus' >&2; exit 1", "Failed to connect to bus", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(systemctl, []byte("#!/bin/sh\n"+tc.command+"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			err := runSystemdService("status", spec, &out)
			if tc.fail {
				if err == nil || !strings.Contains(err.Error(), tc.want) || out.Len() != 0 {
					t.Fatalf("status output=%q, error=%v", &out, err)
				}
			} else if err != nil || !strings.Contains(out.String(), spec.Name+": "+tc.want+"\n") {
				t.Fatalf("status output=%q, error=%v", &out, err)
			}
		})
	}
}
