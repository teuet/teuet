package cli

import (
	"strings"
	"testing"
)

// TestNodeServiceRendersSystemdUnit covers `teuet node service install` on Linux
// (SPEC §8.3, requirement 2): the rendered systemd --user unit runs `teuet node run`
// with the resolved teuet binary's own path, records the current PATH so agent CLIs
// and go are found, and restarts on failure. It never touches the real system: only
// the text renderSystemdUnit produces is checked.
func TestNodeServiceRendersSystemdUnit(t *testing.T) {
	spec, err := buildServiceSpec(nodeServiceConfig{}, "/opt/teuet/teuet", "/usr/bin:/opt/bin", "/home/alice/.teuet/service-logs")
	if err != nil {
		t.Fatalf("buildServiceSpec: %v", err)
	}
	unit := renderSystemdUnit(spec)

	for _, want := range []string{
		"[Unit]",
		"[Service]",
		"[Install]",
		"ExecStart=/opt/teuet/teuet node run",
		`Environment="PATH=/usr/bin:/opt/bin"`,
		"Restart=on-failure",
		"WantedBy=default.target",
	} {
		if !containsLine(unit, want) {
			t.Errorf("rendered systemd unit missing %q; got:\n%s", want, unit)
		}
	}
}

// TestNodeServiceRendersSystemdUnitHostL3 covers the separate hosted-L3 service (SPEC
// §8.3): --host-l3 renders a unit with its own name and an ExecStart that passes the
// JSON through to `node run --host-l3`, so it is a second, independently deployable
// unit rather than a flavor of the worker unit.
func TestNodeServiceRendersSystemdUnitHostL3(t *testing.T) {
	cfg := nodeServiceConfig{HostL3: `{"member":"alice","runtime":"claude"}`}
	spec, err := buildServiceSpec(cfg, "/opt/teuet/teuet", "/usr/bin", "/home/alice/.teuet/service-logs")
	if err != nil {
		t.Fatalf("buildServiceSpec: %v", err)
	}
	if spec.Name != "teuet-node-l3-alice" {
		t.Fatalf("spec.Name = %q, want teuet-node-l3-alice", spec.Name)
	}
	unit := renderSystemdUnit(spec)
	if !containsLine(unit, `ExecStart=/opt/teuet/teuet node run --host-l3 "{\"member\":\"alice\",\"runtime\":\"claude\"}"`) {
		t.Errorf("rendered systemd unit missing quoted --host-l3 ExecStart; got:\n%s", unit)
	}
}

// TestNodeServiceRendersLaunchdPlist covers `teuet node service install` on macOS
// (SPEC §8.3, requirement 3): the rendered LaunchAgent plist runs the same argv as one
// ProgramArguments entry per element, records PATH, and is kept alive. It never touches
// the real system: only the text renderLaunchdPlist produces is checked.
func TestNodeServiceRendersLaunchdPlist(t *testing.T) {
	spec, err := buildServiceSpec(nodeServiceConfig{}, "/usr/local/bin/teuet", "/usr/bin:/opt/bin", "/Users/alice/.teuet/service-logs")
	if err != nil {
		t.Fatalf("buildServiceSpec: %v", err)
	}
	plist := renderLaunchdPlist(spec)

	for _, want := range []string{
		`<?xml version="1.0" encoding="UTF-8"?>`,
		"<key>Label</key>",
		"<string>space.teuet.teuet-node</string>",
		"<key>ProgramArguments</key>",
		"<string>/usr/local/bin/teuet</string>",
		"<string>node</string>",
		"<string>run</string>",
		"<key>PATH</key>",
		"<string>/usr/bin:/opt/bin</string>",
		"<key>RunAtLoad</key>",
		"<key>KeepAlive</key>",
	} {
		if !containsLine(plist, want) {
			t.Errorf("rendered launchd plist missing %q; got:\n%s", want, plist)
		}
	}
}

// TestNodeServiceRendersLaunchdPlistHostL3 mirrors
// TestNodeServiceRendersSystemdUnitHostL3 for the launchd plist: the hosted-L3 service
// gets its own label and ProgramArguments entries for --host-l3 and its JSON argument,
// each XML-escaped rather than shell-quoted.
func TestNodeServiceRendersLaunchdPlistHostL3(t *testing.T) {
	cfg := nodeServiceConfig{HostL3: `{"member":"bob","runtime":"claude"}`}
	spec, err := buildServiceSpec(cfg, "/usr/local/bin/teuet", "/usr/bin", "/Users/bob/.teuet/service-logs")
	if err != nil {
		t.Fatalf("buildServiceSpec: %v", err)
	}
	plist := renderLaunchdPlist(spec)
	for _, want := range []string{
		"<string>space.teuet.teuet-node-l3-bob</string>",
		"<string>--host-l3</string>",
		// xmlEscape only escapes &, <, >, so the JSON's double quotes survive verbatim
		// as one ProgramArguments entry rather than being shell-quoted.
		`<string>{"member":"bob","runtime":"claude"}</string>`,
	} {
		if !containsLine(plist, want) {
			t.Errorf("rendered launchd plist missing %q; got:\n%s", want, plist)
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
	if cfg.Action != "install" || cfg.HostL3 != "" {
		t.Fatalf("cfg = %+v, want install with no host-l3", cfg)
	}

	cfg, err = parseNodeServiceArgs([]string{"status", "--host-l3", `{"member":"alice"}`})
	if err != nil {
		t.Fatalf("parseNodeServiceArgs with --host-l3: %v", err)
	}
	if cfg.Action != "status" || cfg.HostL3 != `{"member":"alice"}` {
		t.Fatalf("cfg = %+v, want status with host-l3", cfg)
	}

	if _, err := parseNodeServiceArgs([]string{"bogus"}); err == nil {
		t.Fatal("parseNodeServiceArgs accepted an unknown action")
	}
	if _, err := parseNodeServiceArgs(nil); err == nil {
		t.Fatal("parseNodeServiceArgs accepted no action")
	}
	if _, err := parseNodeServiceArgs([]string{"install", "--host-l3", `{}`}); err == nil {
		t.Fatal("parseNodeServiceArgs accepted --host-l3 with no member")
	}
}

func TestParseHostL3SpecContextPolicy(t *testing.T) {
	for _, policy := range []string{"compact", "rotate", "off", "unknown"} {
		t.Run(policy, func(t *testing.T) {
			_, err := parseHostL3Spec(`{"member":"alice","context_policy":"` + policy + `"}`)
			if (err != nil) != (policy == "unknown") {
				t.Fatalf("parse context policy %q: %v", policy, err)
			}
		})
	}
}
