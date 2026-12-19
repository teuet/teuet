package cli

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// TestParseNodeRunHostL3Flag covers requirement 1's CLI surface: `teuet node run --host-l3
// '<json>'` parses member, runtime, model, effort, extra CLI args, and working dir, and
// requires a member.
func TestParseNodeRunHostL3Flag(t *testing.T) {
	cfg, err := parseNodeRunArgs([]string{
		"--once",
		"--host-l3", `{"member":"alice","runtime":"claude","model":"opus","effort":"high","extra_args":["--remote-control"],"dir":"/home/alice/work"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HostL3 == nil {
		t.Fatal("--host-l3 did not populate nodeRunConfig.HostL3")
	}
	spec := *cfg.HostL3
	if spec.Member != domain.ID("alice") || spec.Runtime != "claude" || spec.Model != "opus" ||
		spec.Effort != "high" || spec.Dir != "/home/alice/work" {
		t.Fatalf("parsed spec = %+v, want member alice/runtime claude/model opus/effort high/dir /home/alice/work", spec)
	}
	if len(spec.ExtraArgs) != 1 || spec.ExtraArgs[0] != "--remote-control" {
		t.Fatalf("spec.ExtraArgs = %v, want [--remote-control]", spec.ExtraArgs)
	}
}

// TestParseNodeRunArgsWithoutHostL3 covers the default: no --host-l3 flag hosts nothing.
func TestParseNodeRunArgsWithoutHostL3(t *testing.T) {
	cfg, err := parseNodeRunArgs([]string{"--once"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HostL3 != nil {
		t.Fatalf("HostL3 = %+v, want nil without --host-l3", cfg.HostL3)
	}
}

// TestParseNodeRunHostL3RequiresMember covers the required-field validation.
func TestParseNodeRunHostL3RequiresMember(t *testing.T) {
	if _, err := parseNodeRunArgs([]string{"--once", "--host-l3", `{"runtime":"claude"}`}); err == nil {
		t.Fatal("--host-l3 without a member should be rejected")
	}
	if _, err := parseNodeRunArgs([]string{"--once", "--host-l3", `not json`}); err == nil {
		t.Fatal("invalid --host-l3 JSON should be rejected")
	}
}

// TestNodeRunAcceptsZeroConcurrencyWithHostL3 verifies that `--concurrency 0` is accepted
// when `--host-l3` is set (for an L3-only host node) and still rejected without it or when
// negative.
func TestNodeRunAcceptsZeroConcurrencyWithHostL3(t *testing.T) {
	cfg, err := parseNodeRunArgs([]string{
		"--concurrency", "0",
		"--host-l3", `{"member":"alice","runtime":"hapi","extra_args":["claude"]}`,
	})
	if err != nil {
		t.Fatalf("parseNodeRunArgs(--concurrency 0 --host-l3 ...): %v", err)
	}
	if cfg.Concurrency != 0 {
		t.Fatalf("cfg.Concurrency = %d, want 0", cfg.Concurrency)
	}
	if cfg.HostL3 == nil || cfg.HostL3.Member != domain.ID("alice") {
		t.Fatalf("cfg.HostL3 = %+v, want member alice", cfg.HostL3)
	}
	if _, err := parseNodeRunArgs([]string{"--concurrency", "0"}); err == nil {
		t.Fatal("--concurrency 0 without --host-l3 should be rejected")
	}
	if _, err := parseNodeRunArgs([]string{"--concurrency", "-1", "--host-l3", `{"member":"alice","runtime":"hapi"}`}); err == nil {
		t.Fatal("--concurrency -1 with --host-l3 should be rejected")
	}
}
