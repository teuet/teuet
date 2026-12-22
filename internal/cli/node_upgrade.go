package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/teuet/teuet/internal/nodeagent"
)

// defaultReleaseURL matches the base install.sh downloads from: release assets live at
// "<url>/<version>/teuet-<version>-<os>-<arch>.tar.gz" plus "<url>/<version>/SHA256SUMS".
const defaultReleaseURL = "https://github.com/teuet/teuet/releases/download"

// nodeIdentityArgs renders explicit overrides. Doctor loads omitted values from the node home.
func nodeIdentityArgs(nodeID, server, tokenFile string) []string {
	var args []string
	if v := strings.TrimSpace(nodeID); v != "" {
		args = append(args, "--node", v)
	}
	if v := strings.TrimSpace(server); v != "" {
		args = append(args, "--server", v)
	}
	if v := strings.TrimSpace(tokenFile); v != "" {
		args = append(args, "--token-file", v)
	}
	return args
}

type nodeUpgradeConfig struct {
	To         string
	Rollback   bool
	ReleaseURL string
	NodeID     string
	Target     targetOptions
}

func parseNodeUpgradeArgs(args []string) (nodeUpgradeConfig, error) {
	p := newOptions("node upgrade")
	to := p.String("to", "", "release version to upgrade to, e.g. v0.9.0 (required unless --rollback)")
	rollback := p.Bool("rollback", false, "restore the binary node upgrade last replaced, instead of upgrading")
	releaseURL := p.String("release-url", defaultReleaseURL, "release artifacts base URL (test hook; same shape install.sh downloads from)")
	p.hide("release-url")
	nodeID := p.String("node", "", "registered node ID, passed through to the candidate's own node doctor check")
	server := p.String("server", "", "remote team server URL, passed through to the candidate's own node doctor check")
	tokenFile := p.String("token-file", "", "path to 0600 node token file, passed through to the candidate's own node doctor check")
	if err := p.parse(args); err != nil {
		return nodeUpgradeConfig{}, err
	}
	if *rollback && strings.TrimSpace(*to) != "" {
		return nodeUpgradeConfig{}, errors.New("--to and --rollback cannot be used together")
	}
	if !*rollback && strings.TrimSpace(*to) == "" {
		return nodeUpgradeConfig{}, errors.New("--to VERSION is required (or pass --rollback)")
	}
	return nodeUpgradeConfig{
		To: strings.TrimSpace(*to), Rollback: *rollback,
		ReleaseURL: strings.TrimSpace(*releaseURL),
		NodeID:     strings.TrimSpace(*nodeID), Target: targetOptions{strings.TrimSpace(*server), strings.TrimSpace(*tokenFile)},
	}, nil
}

func nodeUpgrader(exe, releaseURL, home string, identity []string) *nodeagent.Upgrader {
	return &nodeagent.Upgrader{
		Target:  nodeagent.UpgradeTarget{BinaryPath: exe, AdapterDir: filepath.Dir(exe)},
		Fetcher: nodeagent.ReleaseFetcher{ReleaseURL: releaseURL},
		Args:    append([]string{"--home", home, "node", "doctor"}, identity...),
	}
}

func runNodeUpgrade(ctx context.Context, home string, cfg nodeUpgradeConfig, stdout io.Writer) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve this node's own binary: %w", err)
	}
	u := nodeUpgrader(exe, cfg.ReleaseURL, home, nodeIdentityArgs(cfg.NodeID, cfg.Target.server, cfg.Target.tokenFile))
	if cfg.Rollback {
		if err := nodeagent.Rollback(u.Target); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "rolled back %s to its previous binary\n", exe)
		return nil
	}

	current := cmp.Or(Version, "dev")
	upgraded, err := u.Upgrade(ctx, current, cfg.To)
	if err != nil {
		return err
	}
	if upgraded {
		fmt.Fprintf(stdout, "upgraded %s from %s to %s; restart the node to run it\n", exe, current, cfg.To)
	} else {
		fmt.Fprintln(stdout, "no upgrade: already at target version")
	}
	return nil
}
