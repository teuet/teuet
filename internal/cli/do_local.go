package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
)

func doHome(ctx context.Context, base, space, server, root string) (string, error) {
	if space != "" {
		if base != "" {
			return "", errors.New("use either --home or --space")
		}
		dir, err := homePath("")
		if err != nil {
			return "", err
		}
		return assignProjectSpace(ctx, dir, root, space)
	}
	if server != "" || base != "" {
		return homePath(base)
	}
	for {
		dir, _, err := selectHome(ctx, "", "", "do")
		if !errors.Is(err, errWriterActive) {
			return dir, err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(doPoll):
		}
	}
}

func serveDo(ctx context.Context, home string, deps watchDeps) error {
	if err := ensurePrivateDir(home); err != nil {
		return err
	}
	cfg := watchConfig{interval: time.Second, sseLimit: api.DefaultSSELimit}
	for {
		if _, err := readOwner(home); errors.Is(err, os.ErrNotExist) {
			if err := initialize(ctx, home, domain.ID(cmp.Or(os.Getenv("USER"), "local")), deps.sqlite); err != nil && !errors.Is(err, errWriterActive) {
				return err
			}
		}
		if _, err := readOwner(home); err == nil {
			err = watch(ctx, home, cfg, io.Discard, deps)
			if !errors.Is(err, errWriterActive) {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(doPoll):
		}
	}
}

const doNodeID domain.ID = "this-machine"

func doOnline(view domain.NowView, repo domain.ID, skip domain.ID, machine string) bool {
	return view.Nodes.Value != nil && slices.ContainsFunc(*view.Nodes.Value, func(n domain.NodeStatus) bool {
		return n.ID != skip && n.Healthy && len(n.Runtimes) != 0 &&
			(repo == "" || slices.Contains(n.Repos, repo)) &&
			(machine == "" || machine == string(n.ID) || machine == nodeDisplayID(n.ID))
	})
}

func serveDoNode(ctx, interruptCtx context.Context, home, root string, repo domain.ID, client commandClient, machine string, joinedNode domain.ID) error {
	nodeID := cmp.Or(joinedNode, doNodeID)
	for {
		view, err := client.Now(ctx)
		if err == nil && !doOnline(view, repo, nodeID, machine) && (machine == "" || machine == string(nodeID)) {
			lock, err := lockNodeWorker(home, nodeID, true)
			if err == nil {
				err = runDoNode(ctx, interruptCtx, home, root, repo, view, joinedNode)
				lock.Close()
				// The prior worker can release its lock before stopping its watcher.
				var network net.Error
				if !errors.As(err, &network) && !errors.Is(err, io.EOF) {
					return err
				}
			} else if !errors.Is(err, errWriterActive) {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(doPoll):
		}
	}
}

func runDoNode(ctx, interruptCtx context.Context, home, root string, repo domain.ID, view domain.NowView, joinedNode domain.ID) error {
	cfg, err := parseNodeRunArgs([]string{"--node", string(cmp.Or(joinedNode, doNodeID)), "--heartbeat-interval", "1s", "--poll-interval", doPoll.String()})
	if err != nil {
		return err
	}
	runCtx, interrupt := context.WithCancelCause(context.WithoutCancel(ctx))
	defer interrupt(nil)
	stop := context.AfterFunc(interruptCtx, func() { interrupt(nodeagent.ErrInterrupted) })
	defer stop()
	cfg.foreground = runCtx
	if joinedNode == "" {
		if err := configureDoNode(ctx, home, root, repo, view); err != nil {
			return err
		}
	}
	if err := runNodeAgent(ctx, home, cfg, io.Discard, defaultNodeRunDeps()); err != nil && ctx.Err() == nil {
		return fmt.Errorf("this machine could not do the work: %w", err)
	}
	return nil
}

func configureDoNode(ctx context.Context, home, root string, repo domain.ID, view domain.NowView) error {
	settings, err := readNodeConfig(home)
	if err != nil {
		return err
	}
	if len(settings.Runtimes) == 0 {
		candidates, _ := detectRuntimes()
		discovered, err := nodeagent.DiscoverRuntimes(ctx, plugin.NewHost(), candidates)
		if err != nil {
			return err
		}
		for _, runtime := range discovered {
			if runtime.Qualified {
				settings.Runtimes = append(settings.Runtimes, runtime.Spec)
			}
		}
	}
	if len(settings.Runtimes) == 0 {
		return errors.New("no runtime is installed on this machine. Start a background service or install a runtime, then use teuet do --continue")
	}
	for i := range settings.Runtimes {
		if settings.Runtimes[i].PoolID == "" {
			settings.Runtimes[i].PoolID = localIDs{}.NewID()
		}
	}
	if repo != "" {
		if settings.RepoRoots == nil {
			settings.RepoRoots = make(map[domain.ID]string)
		}
		settings.RepoRoots[repo] = root
	}
	if err := saveJoinSettings(home, settings); err != nil {
		return err
	}
	registered := view.Nodes.Value != nil && slices.ContainsFunc(*view.Nodes.Value, func(n domain.NodeStatus) bool { return n.ID == doNodeID })
	if !registered {
		reg := nodeRegistration{ID: doNodeID, Repos: slices.Sorted(maps.Keys(settings.RepoRoots)), QuotaSharing: domain.QuotaOwnOnly}
		for _, runtime := range settings.Runtimes {
			reg.Runtimes = append(reg.Runtimes, runtime.Name)
		}
		if err := runNodeRegisterClient(ctx, home, nodeRegisterConfig{registration: reg}, io.Discard, false); err != nil {
			return err
		}
	}

	return nil
}

func projectSpaceName(home string) string {
	name := filepath.Base(home)
	if filepath.Base(filepath.Dir(home)) == "projects" && len(name) > 17 {
		name = name[:len(name)-17]
	}
	return strings.TrimPrefix(name, ".")
}

func showOffline(ctx context.Context, home string, parsed parsedOp, stdout io.Writer, jsonOut bool, deps watchDeps) error {
	path := filepath.Join(home, ledgerName)
	if err := checkPrivateFile(path, os.O_RDONLY); err != nil {
		return err
	}
	db, err := deps.sqliteReadOnly(ctx, path)
	if err != nil {
		return err
	}
	defer db.Close()
	clock, ids := wallClock{}, localIDs{}
	cfg := buildKernelConfig(db, clock, ids, nil, 0)
	s := &operator{l0: kernel.New(db, clock, ids, cfg, nil, nil), clock: clock}
	res, err := parsed.run(ctx, s, "")
	if err != nil {
		return err
	}
	return writeOperationOutput(stdout, res, jsonOut)
}
