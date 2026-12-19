package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/nodeagent"
)

// node_upgrade.go implements `teuet node upgrade [--to VER] [--rollback]` (KR O6.KR5,
// requirement 3): the manual counterpart to the automatic check a node with
// `--upgrade-policy auto` runs on its own clock. It drives the same
// nodeagent.Upgrader mechanics either way (fetch, verify checksum, run `node doctor`
// against the candidate, confirm it comes up, then swap) so there is one obvious code path
// for "how a node upgrades," not a separate manual implementation.

// defaultReleaseURL matches the base install.sh downloads from: release assets live at
// "<url>/<version>/teuet-<version>-<os>-<arch>.tar.gz" plus "<url>/<version>/SHA256SUMS".
const defaultReleaseURL = "https://github.com/teuet/teuet/releases/download"

// nodeIdentityArgs builds this node's own identifying flags (--node, --server,
// --token-file), passed through to a self-upgrade candidate's `node doctor` check so it
// validates the same server/token the running node uses, not bare defaults. Shared by both
// `node upgrade`'s manual flags and `node run --upgrade-policy auto`'s own config.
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
	// Args carries this node's identifying flags (--node, --server, --token-file) through to
	// the candidate binary's own `node doctor` check, so doctor validates the same
	// server/token the running node uses, not a bare default.
	Args []string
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
		Args:       nodeIdentityArgs(*nodeID, *server, *tokenFile),
	}, nil
}

// nodeUpgradeDeps lets node_upgrade_test.go replace the launch/health step without starting
// a real process; the zero value (defaultNodeUpgradeDeps) is what `teuet node upgrade` uses.
type nodeUpgradeDeps struct {
	executable func() (string, error)
	launch     nodeagent.LaunchFunc
}

func defaultNodeUpgradeDeps() nodeUpgradeDeps {
	return nodeUpgradeDeps{executable: os.Executable, launch: selfCheckLaunch}
}

// selfCheckLaunch is the manual command's health check (SPEC requirement 3): this
// invocation has no running `node run` instance of its own to overlap with (one may be
// running elsewhere, managed by `node service`, and is left untouched either way — the SPEC
// §5.1 node_duplicate detector tolerates exactly this upgrade overlap), so "healthy" here
// means the candidate binary actually runs, not that it is leasing. `teuet version` is
// side-effect free, unlike `node doctor` (already run separately, before this), and unlike
// `node run` (which would start a second, long-lived worker).
func selfCheckLaunch(ctx context.Context, binaryPath string, _ []string) (nodeagent.Instance, error) {
	out, err := exec.CommandContext(ctx, binaryPath, "version").CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("candidate binary failed to run: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return selfCheckInstance{}, nil
}

type selfCheckInstance struct{}

func (selfCheckInstance) Healthy(context.Context, time.Duration) bool { return true }
func (selfCheckInstance) Stop(context.Context, bool) error            { return nil }

// runNodeUpgrade fetches, verifies, and swaps this node's own binary in place (requirement
// 1, 3), or restores the previous one under --rollback. Policy is always auto here: running
// this command at all is the operator's explicit instruction, overriding whatever posture
// (notify, or a pin) a continuously-running node would otherwise hold itself to.
func runNodeUpgrade(ctx context.Context, cfg nodeUpgradeConfig, deps nodeUpgradeDeps, stdout io.Writer) error {
	exe, err := deps.executable()
	if err != nil {
		return fmt.Errorf("resolve this node's own binary: %w", err)
	}
	target := nodeagent.UpgradeTarget{BinaryPath: exe, AdapterDir: filepath.Dir(exe)}
	if cfg.Rollback {
		if err := nodeagent.Rollback(target); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "rolled back %s to its previous binary\n", exe)
		return nil
	}

	var rollbackReason string
	u := &nodeagent.Upgrader{
		Target:     target,
		Fetcher:    nodeagent.ReleaseFetcher{ReleaseURL: cfg.ReleaseURL},
		Policy:     nodeagent.UpgradePolicy{Mode: nodeagent.UpgradeModeAuto},
		Launch:     deps.launch,
		Args:       cfg.Args,
		OnRollback: func(reason string) { rollbackReason = reason },
	}
	res, err := u.Upgrade(ctx, Version, cfg.To)
	if err != nil {
		return err
	}
	switch {
	case res.Upgraded:
		fmt.Fprintf(stdout, "upgraded %s from %s to %s; restart the node to run it\n", exe, res.FromVersion, res.ToVersion)
	case res.RolledBack:
		return fmt.Errorf("upgrade to %s rolled back, keeping %s: %s", cfg.To, res.FromVersion, rollbackReason)
	case res.Skipped:
		fmt.Fprintf(stdout, "no upgrade: %s\n", res.SkipReason)
	}
	return nil
}
