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
	unit := renderSystemdUnit(buildServiceSpec(nodeServiceConfig{}, "/opt/teuet/teuet", "/usr/bin:/opt/bin", "/home/alice/.teuet/service-logs"))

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

	// The hosted-L3 service is a second unit that reads the same node.json.
	host := buildServiceSpec(nodeServiceConfig{HostL3: true}, "/opt/teuet/teuet", "/usr/bin", "/home/alice/.teuet/service-logs")
	if unit := renderSystemdUnit(host); host.Name != "teuet-node-l3" || !containsLine(unit, "ExecStart=/opt/teuet/teuet node run --host-l3\n") {
		t.Errorf("hosted-L3 unit %s:\n%s", host.Name, unit)
	}
}

// TestNodeServiceRendersLaunchdPlist covers `teuet node service install` on macOS
// (SPEC §8.3, requirement 3): the rendered LaunchAgent plist runs the same argv as one
// ProgramArguments entry per element, records PATH, and is kept alive. It never touches
// the real system: only the text renderLaunchdPlist produces is checked.
func TestNodeServiceRendersLaunchdPlist(t *testing.T) {
	plist := renderLaunchdPlist(buildServiceSpec(nodeServiceConfig{}, "/usr/local/bin/teuet", "/usr/bin:/opt/bin", "/Users/alice/.teuet/service-logs"))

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

	host := renderLaunchdPlist(buildServiceSpec(nodeServiceConfig{HostL3: true}, "/usr/local/bin/teuet", "/usr/bin", "/Users/alice/.teuet/service-logs"))
	for _, want := range []string{"<string>space.teuet.teuet-node-l3</string>", "<string>--host-l3</string>"} {
		if !containsLine(host, want) {
			t.Errorf("hosted-L3 plist missing %q; got:\n%s", want, host)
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
