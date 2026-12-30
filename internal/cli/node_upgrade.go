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
	"time"

	"github.com/teuet/teuet/internal/dispatch"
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
	HostL3     bool
	ReleaseURL string
	NodeID     domain.ID
	Target     targetOptions
}

func parseNodeUpgradeArgs(args []string) (nodeUpgradeConfig, error) {
	p := newOptions("node upgrade")
	to := p.String("to", "", "release version to upgrade to, e.g. v0.12.0 (required unless --rollback)")
	rollback := p.Bool("rollback", false, "restore the binary node upgrade last replaced, instead of upgrading")
	hostL3 := p.Bool("host-l3", false, "after an upgrade, replace the running host of this home's supervisor by this version; the session and its lease go on")
	releaseURL := p.releaseURL()
	nodeID := p.String("node", "", "registered node ID, passed through to the candidate's own node doctor check")
	if err := p.parse(args); err != nil {
		return nodeUpgradeConfig{}, err
	}
	if *rollback && strings.TrimSpace(*to) != "" {
		return nodeUpgradeConfig{}, errors.New("--to and --rollback cannot be used together")
	}
	if *hostL3 && (*rollback || strings.TrimSpace(*to) != "") {
		return nodeUpgradeConfig{}, errors.New("--host-l3 replaces the running host after an upgrade; it takes neither --to nor --rollback")
	}
	if !*rollback && !*hostL3 && strings.TrimSpace(*to) == "" {
		return nodeUpgradeConfig{}, errors.New("--to VERSION is required (or pass --rollback)")
	}
	return nodeUpgradeConfig{To: strings.TrimSpace(*to), Rollback: *rollback, HostL3: *hostL3, ReleaseURL: *releaseURL, NodeID: domain.ID(strings.TrimSpace(*nodeID))}, nil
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

// nodeRestartHint names how to run the installed binary. After a rollback it may
// be too old to continue the lease of a hosted supervisor, so that service restarts.
func nodeRestartHint(home, exe string, rollback bool) string {
	var commands []string
	for _, host := range []bool{false, true} {
		spec, err := buildServiceSpec(nodeServiceConfig{HostL3: host}, exe, os.Getenv("PATH"), home)
		if err != nil {
			break
		}
		if cmd := serviceRestartCommand(spec); cmd != "" {
			if host && !rollback {
				cmd = quoteJoinHome(exe) + " --home " + quoteJoinHome(spec.Args[2]) + " node upgrade --host-l3"
			}
			commands = append(commands, cmd)
		}
	}
	if len(commands) != 0 {
		return "restart with " + strings.Join(commands, " and ")
	}
	return "restart the node to run it"
}

// replaceNodeHost lets a host that cannot upgrade itself, as before v0.11.0, go on
// under the same lease in this version. The old host serves until this version has
// renewed the lease from the session file. It is killed because a stop signal would
// end the session and release the lease. Its service manager starts the new host,
// which continues the lease in the same way.
func replaceNodeHost(ctx context.Context, home string, cfg nodeUpgradeConfig, stdout io.Writer) error {
	run, target, err := resolveNodeRunTarget(home, nodeRunConfig{NodeID: cfg.NodeID, Target: cfg.Target, Hosting: true})
	if err != nil {
		return err
	}
	member := run.HostL3.Member
	lock, err := acquireFileLock(nodeHostLockPath(home, member))
	if err == nil {
		lock.Close()
		return fmt.Errorf("no host runs for the supervisor of %s; start it with `teuet node run --host-l3`", member)
	}
	if !errors.Is(err, errWriterActive) {
		return err
	}
	old, err := nodeHostPID(home, member)
	if err != nil {
		return fmt.Errorf("find the running host: %w", err)
	}
	client, err := defaultNodeRunDeps().newClient(target.ClientConfig)
	if err != nil {
		return err
	}
	checkCtx, cancel := context.WithTimeout(ctx, dispatch.LeaseTTL/4)
	defer cancel()
	if err := nodeagent.CheckHostSuccession(checkCtx, nodeagent.Config{
		NodeConfig: run.NodeConfig, NodeID: run.NodeID, StateDir: filepath.Join(home, stateName),
	}, client); err != nil {
		return fmt.Errorf("the running host stays: %w", err)
	}
	process, err := os.FindProcess(old)
	if err != nil {
		return err
	}
	if err := process.Kill(); err != nil {
		return fmt.Errorf("replace host PID %d: %w", old, err)
	}
	waitCtx, stop := context.WithTimeout(ctx, dispatch.LeaseTTL/4)
	defer stop()
	for {
		if pid, err := nodeHostPID(home, member); err == nil && pid != old {
			fmt.Fprintf(stdout, "host PID %d of the supervisor of %s was replaced by PID %d; the session goes on under its lease\n", old, member, pid)
			return nil
		}
		select {
		case <-waitCtx.Done():
			return fmt.Errorf("host PID %d ended and no service started another; run `teuet node run --host-l3` now to continue the session under its lease", old)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func runNodeUpgrade(ctx context.Context, home string, cfg nodeUpgradeConfig, stdout io.Writer) error {
	if cfg.HostL3 {
		return replaceNodeHost(ctx, home, cfg, stdout)
	}
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve this node's own binary: %w", err)
	}
	u := nodeUpgrader(exe, cfg.ReleaseURL, home, cfg.NodeID, cfg.Target)
	if cfg.Rollback {
		if err := nodeagent.Rollback(u.Target); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "rolled back %s to its previous binary; %s\n", exe, nodeRestartHint(home, exe, true))
		return nil
	}

	current := cmp.Or(Version, "dev")
	upgraded, err := u.Upgrade(ctx, current, cfg.To)
	if err != nil {
		return err
	}
	if upgraded {
		fmt.Fprintf(stdout, "upgraded %s from %s to %s; %s\n", exe, current, cfg.To, nodeRestartHint(home, exe, false))
	} else {
		fmt.Fprintf(stdout, "no upgrade: already at target version; %s\n", nodeRestartHint(home, exe, false))
	}
	return nil
}

const (
	hostUpgradeProbeEnv = "TEUET_HOST_UPGRADE_PROBE"
	hostHandoverEnv     = "TEUET_HOST_HANDOVER"
	hostUpgradeReady    = "host startup checked"
)

func hostUpgradeIdentity(spec *nodeagent.HostL3Spec) string {
	return string(spec.Member) + "/" + spec.Runtime
}

// Use the replacement's normal CLI, configuration and authenticated heartbeat
// before the old host hands over its lease. The probe never owns the host lock or pane.
func checkHostProcess(ctx context.Context, path string, spec *nodeagent.HostL3Spec) error {
	cmd := exec.CommandContext(ctx, path, os.Args[1:]...)
	cmd.Env = append(os.Environ(), hostUpgradeProbeEnv+"="+hostUpgradeIdentity(spec))
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("check candidate host: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if strings.TrimSpace(string(out)) != hostUpgradeReady {
		return errors.New("candidate did not confirm host startup")
	}
	return nil
}
