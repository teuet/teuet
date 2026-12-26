package cli

// node_service.go implements `teuet node service install|uninstall|status` (SPEC §8.3):
// a per-user background service that keeps `teuet node run` alive without a terminal
// attached — a systemd --user unit on Linux (including WSL once systemd is enabled
// there), a launchd LaunchAgent on macOS, and a scheduled task on native
// Windows. On Unix, `--host-l3` installs a second service (its own
// unit/plist name) that runs `teuet node run --host-l3` instead, so a machine can
// deploy its worker and its one hosted L3 session independently of each other.
//
// Install, uninstall and status call the service manager. The tests use a fake
// systemctl and check the rendered unit and plist without touching the system.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/nodeagent"
)

// nodeServiceLogDirName holds service log files under the teuet home directory.
const nodeServiceLogDirName = "service-logs"

// serviceStopTimeout is how long the service manager waits before it kills a stopping node.
// The margin lets a node that reached its drain limit cancel and report the remaining runs.
const serviceStopTimeout = nodeagent.DefaultDrainTimeout + 5*time.Minute

type nodeServiceConfig struct {
	Action string // "install", "uninstall", or "status"
	HostL3 bool   // manage the hosted-L3 service instead of the worker service
}

func parseNodeServiceArgs(args []string) (nodeServiceConfig, error) {
	p := newOptions("node service")
	p.maxPositional = 1
	p.positionalUsage = "install|uninstall|status"
	hostL3 := p.Bool("host-l3", false, "manage the separate service that hosts the L3 session of host_l3 in node.json")
	if err := p.parse(args); err != nil {
		return nodeServiceConfig{}, err
	}
	if len(p.positionals) != 1 {
		return nodeServiceConfig{}, errors.New("usage: teuet node service install|uninstall|status [--host-l3]")
	}
	action := p.positionals[0]
	if action != "install" && action != "uninstall" && action != "status" {
		return nodeServiceConfig{}, fmt.Errorf("unknown node service action %q; want install, uninstall, or status", action)
	}
	return nodeServiceConfig{Action: action, HostL3: *hostL3}, nil
}

// serviceSpec is everything install/uninstall/status need to name, render, and point at
// a service, independent of which OS service manager renders it. buildServiceSpec gives
// the worker and hosted-L3 services distinct names (and so distinct unit/plist files),
// which is what lets one be installed, started, or removed without touching the other.
type serviceSpec struct {
	HostL3      bool
	Name        string
	Description string
	Args        []string // full argv; Args[0] is the resolved teuet binary's own path
	Path        string   // the PATH value the unit/plist records, so adapters and go resolve
	LogPath     string   // where stdout/stderr are appended
}

func buildServiceSpec(cfg nodeServiceConfig, teuetPath, path, home string) (serviceSpec, error) {
	absHome, err := homePath(home)
	if err != nil {
		return serviceSpec{}, err
	}
	spec := serviceSpec{
		HostL3: cfg.HostL3, Name: "teuet-node", Description: "teuet pull-only worker node",
		Args: []string{teuetPath, "--home", absHome, "node", "run"}, Path: path,
	}
	if cfg.HostL3 {
		// A machine hosts one session, so the name does not depend on a member that can change.
		spec.Name, spec.Description = "teuet-node-l3", "teuet hosted L3 session"
		spec.Args = append(spec.Args, "--host-l3")
	}
	if canonical, err := filepath.EvalSymlinks(absHome); err == nil {
		absHome = canonical
	}
	hash := sha256.Sum256([]byte(absHome))
	spec.Name += fmt.Sprintf("-%x", hash[:12])
	spec.LogPath = filepath.Join(absHome, nodeServiceLogDirName, spec.Name+".log")
	return spec, nil
}

// quoteSystemdArg quotes an ExecStart argument the way systemd's own command-line
// splitter expects (whitespace-delimited with optional double-quoted spans); an argument
// with no whitespace or quoting metacharacter is left bare for readability.
func quoteSystemdArg(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\"'\\$") {
		return s
	}
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		if r == '"' || r == '\\' {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	b.WriteByte('"')
	return b.String()
}

// ExecStart arguments use systemd quoting, while hosted tmux commands use POSIX shell quoting.
func systemdExecStart(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = quoteSystemdArg(a)
	}
	return strings.Join(quoted, " ")
}

// renderSystemdUnit renders a systemd --user unit for spec (SPEC §8.3). It restarts on
// failure and records spec.Path as the unit's own PATH so the agent CLIs and go that
// `node run` shells out to are found exactly as they were at `node service install` time.
// KillMode=mixed sends the stop signal to the node only: the default also signals the agent
// CLIs, which would end the runs the node is waiting for.
func renderSystemdUnit(spec serviceSpec) string {
	killMode := pick(spec.HostL3, "process", "mixed")
	return fmt.Sprintf(`[Unit]
Description=%s
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
Environment="PATH=%s"
ExecStart=%s
Restart=on-failure
RestartSec=5
KillMode=%s
TimeoutStopSec=%d
StandardOutput=append:%s
StandardError=append:%s

[Install]
WantedBy=default.target
`, spec.Description, spec.Path, systemdExecStart(spec.Args), killMode, int(serviceStopTimeout.Seconds()), spec.LogPath, spec.LogPath)
}

func xmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// launchdLabel is the LaunchAgent label for a service named name: reverse-DNS by
// convention, used both as the plist's own Label and its filename.
func launchdLabel(name string) string {
	return "space.teuet." + name
}

// renderLaunchdPlist renders a launchd LaunchAgent plist for spec (SPEC §8.3): one
// ProgramArguments entry per argv element (so no shell quoting is needed, unlike
// systemd's single-line ExecStart), spec.Path recorded the same way as the systemd unit,
// and KeepAlive/RunAtLoad so it starts at login and is restarted if it exits.
func renderLaunchdPlist(spec serviceSpec) string {
	var args strings.Builder
	for _, a := range spec.Args {
		fmt.Fprintf(&args, "\t\t<string>%s</string>\n", xmlEscape(a))
	}
	var abandonGroup string
	if spec.HostL3 {
		abandonGroup = "\t<key>AbandonProcessGroup</key>\n\t<true/>\n"
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>%s</string>
	<key>ProgramArguments</key>
	<array>
%s	</array>
	<key>EnvironmentVariables</key>
	<dict>
		<key>PATH</key>
		<string>%s</string>
	</dict>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
%s	<key>ExitTimeOut</key>
	<integer>%d</integer>
	<key>StandardOutPath</key>
	<string>%s</string>
	<key>StandardErrorPath</key>
	<string>%s</string>
</dict>
</plist>
`, xmlEscape(launchdLabel(spec.Name)), args.String(), xmlEscape(spec.Path), abandonGroup, int(serviceStopTimeout.Seconds()), xmlEscape(spec.LogPath), xmlEscape(spec.LogPath))
}

func nodeServiceUnitPath(name string) (string, error) {
	dir, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, ".config", "systemd", "user", name+".service"), nil
}

func nodeServicePlistPath(name string) (string, error) {
	dir, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "Library", "LaunchAgents", launchdLabel(name)+".plist"), nil
}

// hasSystemdUser reports whether this machine can run a systemd --user unit: systemctl
// on PATH is sufficient to tell native Linux and a systemd-enabled WSL guest (SPEC §8.3)
// apart from a WSL guest that has not turned systemd on.
func hasSystemdUser() error {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return errors.New("systemctl was not found on PATH; enable systemd first " +
			"(on WSL: add `systemd=true` under `[boot]` in /etc/wsl.conf, then `wsl --shutdown` and reopen it)")
	}
	return nil
}

// runNodeService implements `teuet node service install|uninstall|status` (SPEC §8.3,
// requirements 1-4): one resolved serviceSpec per call, dispatched to the platform service manager.
func runNodeService(home string, cfg nodeServiceConfig, stdout io.Writer) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	spec, err := buildServiceSpec(cfg, exe, os.Getenv("PATH"), home)
	if err != nil {
		return err
	}
	err = runPlatformService(cfg, spec, stdout)
	if err != nil || !cfg.HostL3 || cfg.Action != "uninstall" {
		return err
	}
	ended, err := nodeagent.EndHostedL3(context.Background(), filepath.Join(spec.Args[2], stateName))
	if ended {
		fmt.Fprintln(stdout, "ended hosted L3 session")
	}
	return err
}

func runSystemdService(action string, spec serviceSpec, stdout io.Writer) error {
	path, err := nodeServiceUnitPath(spec.Name)
	if err != nil {
		return err
	}
	unit := spec.Name + ".service"
	switch action {
	case "ensure", "install":
		definition := []byte(renderSystemdUnit(spec))
		if current, _ := os.ReadFile(path); action == "ensure" && bytes.Equal(current, definition) &&
			exec.Command("systemctl", "--user", "is-enabled", "--quiet", unit).Run() == nil &&
			exec.Command("systemctl", "--user", "is-active", "--quiet", unit).Run() == nil {
			return nil
		}
		if err := hasSystemdUser(); err != nil {
			return err
		}
		if err := ensurePrivateDir(filepath.Dir(spec.LogPath)); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		if err := writeAtomicFile(path, definition, false); err != nil {
			return err
		}
		if out, err := exec.Command("systemctl", "--user", "daemon-reload").CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl --user daemon-reload: %w: %s", err, out)
		}
		if out, err := exec.Command("systemctl", "--user", "enable", unit).CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl --user enable %s: %w: %s", unit, err, out)
		}
		// restart starts a stopped unit and picks up a rewritten unit on an active one
		// (unlike enable --now, which leaves an already-active unit running the old process).
		if out, err := exec.Command("systemctl", "--user", "restart", unit).CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl --user restart %s: %w: %s", unit, err, out)
		}
		fmt.Fprintf(stdout, "installed and started %s (%s)\n", spec.Name, path)
		return nil
	case "uninstall":
		// disable --now on a unit that was never installed just fails harmlessly; what
		// matters for idempotency is that the unit file itself ends up absent either way.
		if out, err := exec.Command("systemctl", "--user", "disable", "--now", unit).CombinedOutput(); err != nil &&
			spec.HostL3 && exec.Command("systemctl", "--user", "is-active", "--quiet", unit).Run() == nil {
			return fmt.Errorf("stop %s: %w: %s", unit, err, out)
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
		fmt.Fprintf(stdout, "uninstalled %s\n", spec.Name)
		return nil
	default: // status
		cmd := exec.Command("systemctl", "--user", "is-active", unit)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		state := strings.TrimSpace(string(out))
		if state == "" {
			if diagnostic := strings.TrimSpace(stderr.String()); diagnostic != "" && err != nil {
				return fmt.Errorf("systemctl --user is-active %s: %w: %s", unit, err, diagnostic)
			}
			if err != nil {
				return fmt.Errorf("systemctl --user is-active %s: %w", unit, err)
			}
			return fmt.Errorf("systemctl --user is-active %s returned no state", unit)
		}
		fmt.Fprintf(stdout, "%s: %s\nlog: journalctl --user -u %s -f\n", spec.Name, state, unit)
		return nil
	}
}

func runLaunchdService(action string, spec serviceSpec, stdout io.Writer) error {
	path, err := nodeServicePlistPath(spec.Name)
	if err != nil {
		return err
	}
	label := launchdLabel(spec.Name)
	switch action {
	case "ensure", "install":
		definition := []byte(renderLaunchdPlist(spec))
		if current, _ := os.ReadFile(path); action == "ensure" && bytes.Equal(current, definition) &&
			exec.Command("launchctl", "print", "gui/"+strconv.Itoa(os.Getuid())+"/"+label).Run() == nil {
			return nil
		}
		if err := ensurePrivateDir(filepath.Dir(spec.LogPath)); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		if err := writeAtomicFile(path, definition, false); err != nil {
			return err
		}
		// unload before load makes this idempotent: loading an already-loaded plist
		// otherwise fails, so a stale load is cleared first and any error from it
		// (not loaded yet) is expected and ignored.
		_ = exec.Command("launchctl", "unload", path).Run()
		if out, err := exec.Command("launchctl", "load", "-w", path).CombinedOutput(); err != nil {
			return fmt.Errorf("launchctl load -w %s: %w: %s", path, err, out)
		}
		fmt.Fprintf(stdout, "installed and started %s (%s)\n", spec.Name, path)
		return nil
	case "uninstall":
		if out, err := exec.Command("launchctl", "unload", path).CombinedOutput(); err != nil &&
			spec.HostL3 && exec.Command("launchctl", "print", "gui/"+strconv.Itoa(os.Getuid())+"/"+label).Run() == nil {
			return fmt.Errorf("stop %s: %w: %s", label, err, out)
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		fmt.Fprintf(stdout, "uninstalled %s\n", spec.Name)
		return nil
	default: // status
		err := exec.Command("launchctl", "print", "gui/"+strconv.Itoa(os.Getuid())+"/"+label).Run()
		state := pick(err == nil, "active", "inactive")
		fmt.Fprintf(stdout, "%s: %s\nlog: tail -f %s\n", spec.Name, state, spec.LogPath)
		return nil
	}
}
