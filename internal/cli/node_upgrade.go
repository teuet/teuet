package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/nodeagent"
)

// defaultReleaseURL matches the base install.sh downloads from: release assets live at
// "<url>/<version>/teuet-<version>-<os>-<arch>.tar.gz" plus "<url>/<version>/SHA256SUMS".
const defaultReleaseURL = "https://github.com/teuet/teuet/releases/download"

// releaseURL adds the hidden flag that points a node at another release server.
func (p *options) releaseURL() *string {
	p.hide("release-url")
	return p.String("release-url", defaultReleaseURL, "release artifacts base URL (test hook; same shape install.sh downloads from)")
}

type nodeUpgradeConfig struct {
	To         string
	Rollback   bool
	ReleaseURL string
	NodeID     domain.ID
	Target     targetOptions
}

func parseNodeUpgradeArgs(args []string) (nodeUpgradeConfig, error) {
	p := newOptions("node upgrade")
	to := p.String("to", "", "release version to upgrade to, e.g. v0.18.0 (required unless --rollback)")
	rollback := p.Bool("rollback", false, "restore the binary node upgrade last replaced, instead of upgrading")
	releaseURL := p.releaseURL()
	nodeID := p.String("node", "", "registered node ID, passed through to the candidate's own node doctor check")
	if err := p.parse(args); err != nil {
		return nodeUpgradeConfig{}, err
	}
	if *rollback && strings.TrimSpace(*to) != "" {
		return nodeUpgradeConfig{}, errors.New("--to and --rollback cannot be used together")
	}
	if !*rollback && strings.TrimSpace(*to) == "" {
		return nodeUpgradeConfig{}, errors.New("--to VERSION is required (or pass --rollback)")
	}
	return nodeUpgradeConfig{To: strings.TrimSpace(*to), Rollback: *rollback, ReleaseURL: *releaseURL, NodeID: domain.ID(strings.TrimSpace(*nodeID))}, nil
}

// nodeUpgrader checks a candidate with the identity of this process. Doctor reads empty values
// from the node home, as node run does.
func nodeUpgrader(exe, releaseURL, home string, nodeID domain.ID, target targetOptions) *nodeagent.Upgrader {
	return &nodeagent.Upgrader{
		Target:  nodeagent.UpgradeTarget{BinaryPath: exe, AdapterDir: filepath.Dir(exe)},
		Fetcher: nodeagent.ReleaseFetcher{ReleaseURL: releaseURL},
		Args: []string{"--home", home, "--server", target.server, "--token-file", target.tokenFile,
			"node", "doctor", "--node", string(nodeID)},
	}
}

func nodeRestartHint(home, exe string) string {
	var commands []string
	for _, host := range []bool{false, true} {
		spec, err := buildServiceSpec(nodeServiceConfig{HostL3: host}, exe, os.Getenv("PATH"), home)
		if err != nil {
			break
		}
		if cmd := serviceRestartCommand(spec); cmd != "" {
			commands = append(commands, cmd)
		}
	}
	if len(commands) != 0 {
		return "restart with " + strings.Join(commands, " and ")
	}
	return "restart the node to run it"
}

func runNodeUpgrade(ctx context.Context, home string, cfg nodeUpgradeConfig, stdout io.Writer) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve this node's own binary: %w", err)
	}
	u := nodeUpgrader(exe, cfg.ReleaseURL, home, cfg.NodeID, cfg.Target)
	if cfg.Rollback {
		if err := nodeagent.Rollback(u.Target); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "rolled back %s to its previous binary; %s\n", exe, nodeRestartHint(home, exe))
		return nil
	}

	current := cmp.Or(Version, "dev")
	upgraded, err := u.Upgrade(ctx, current, cfg.To)
	if err != nil {
		return err
	}
	if upgraded {
		fmt.Fprintf(stdout, "upgraded %s from %s to %s; %s\n", exe, current, cfg.To, nodeRestartHint(home, exe))
	} else {
		fmt.Fprintf(stdout, "no upgrade: already at target version; %s\n", nodeRestartHint(home, exe))
	}
	return nil
}

const hostHandoverEnv = "TEUET_HOST_HANDOVER"

// Keep the hosted supervisor's startup handshake across releases.
func nodeUpgradeProbe(cfg nodeRunConfig) (key, identity, ready string) {
	if cfg.Hosting {
		return "TEUET_HOST_UPGRADE_PROBE", string(cfg.HostL3.Member) + "/" + cfg.HostL3.Runtime, "host startup checked"
	}
	return "TEUET_NODE_UPGRADE_PROBE", string(cfg.NodeID), "worker startup checked"
}

// The candidate checks its normal CLI, configuration and authenticated heartbeat
// before acquiring locks, taking work or tending a hosted session.
func checkNodeProcess(ctx context.Context, path string, cfg nodeRunConfig) error {
	cmd := exec.CommandContext(ctx, path, os.Args[1:]...)
	key, identity, ready := nodeUpgradeProbe(cfg)
	cmd.Env = append(os.Environ(), key+"="+identity)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("check candidate node: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if strings.TrimSpace(string(out)) != ready {
		return errors.New("candidate did not confirm node startup")
	}
	return nil
}
