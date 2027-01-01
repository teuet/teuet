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
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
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
			if err := initialize(ctx, home, domain.ID(cmp.Or(os.Getenv("USER"), "local")), store.OpenSQLite); err != nil && !errors.Is(err, errWriterActive) {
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

// doOnline reports whether a healthy worker takes the items of owner (anyone when empty) in the
// repository, matches its Windows requirement and, when an item names a model, has its runtime.
func doOnline(view domain.NowView, owner, repo, skip domain.ID, machine, runtime string, windows bool) bool {
	return view.Nodes.Value != nil && slices.ContainsFunc(*view.Nodes.Value, func(n domain.NodeStatus) bool {
		return n.ID != skip && n.Healthy && len(n.Runtimes) != 0 &&
			windows == slices.Contains(n.Capabilities, domain.WindowsCapability) &&
			(owner == "" || dispatch.AcceptsOwner(n.Owner, n.QuotaSharing, n.AcceptFrom, owner)) &&
			(repo == "" || dispatch.AllowsRepo(n.Repos, repo)) &&
			(runtime == "" || slices.Contains(n.Runtimes, runtime)) &&
			(machine == "" || machine == string(n.ID) || machine == nodeDisplayID(n.ID))
	})
}

func serveDoNode(ctx, interruptCtx context.Context, home, root string, owner, repo domain.ID, client commandClient, machine, runtime string, joinedNode domain.ID, windows bool) error {
	nodeID := cmp.Or(joinedNode, doNodeID)
	for {
		view, err := client.Now(ctx)
		if err == nil && !doOnline(view, owner, repo, nodeID, machine, runtime, windows) && (machine == "" || machine == string(nodeID)) {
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

// registerDoNode makes a runtime of this machine known before an item names a model of it, unless
// an online worker serves it. The workers of one home share node.json, so a running one takes the
// runtime over.
func registerDoNode(ctx context.Context, home, root string, owner, repo domain.ID, client commandClient, machine, runtime string, local domain.ID, windows bool) error {
	view, err := client.Now(ctx)
	if err != nil || doOnline(view, owner, repo, "", machine, runtime, windows) {
		return err
	}
	settings, err := readNodeConfig(home)
	if err != nil {
		return err
	}
	installed, _ := detectRuntimes()
	if !hasRuntime(settings.Runtimes, runtime) && !hasRuntime(installed, runtime) &&
		(len(settings.Runtimes)+len(installed) == 0 || doOnline(view, owner, repo, "", machine, "", windows)) {
		return nil // L0 refuses the name with the runtimes that exist
	}
	var nodes []domain.NodeStatus
	if view.Nodes.Value != nil {
		nodes = *view.Nodes.Value
	}
	for _, n := range nodes {
		if !n.Healthy || len(n.Runtimes) == 0 || machine != "" && machine != string(n.ID) {
			continue
		}
		lock, err := lockNodeWorker(home, n.ID, true)
		if errors.Is(err, errWriterActive) {
			return configureDoNode(ctx, home, root, repo, view, n.ID, runtime)
		}
		if err != nil {
			return err
		}
		lock.Close()
	}
	if machine != "" && machine != string(local) {
		return nil
	}
	lock, err := lockNodeWorker(home, local, true)
	if errors.Is(err, errWriterActive) {
		return nil
	}
	if err != nil {
		return err
	}
	defer lock.Close()
	return configureDoNode(ctx, home, root, repo, view, local, runtime)
}

func hasRuntime(specs []nodeagent.RuntimeSpec, name string) bool {
	return slices.ContainsFunc(specs, func(spec nodeagent.RuntimeSpec) bool { return spec.Name == name })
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
		if err := configureDoNode(ctx, home, root, repo, view, doNodeID, ""); err != nil {
			return err
		}
	}
	if err := runNodeAgent(ctx, home, cfg, io.Discard, defaultNodeRunDeps()); err != nil && ctx.Err() == nil {
		return fmt.Errorf("this machine could not do the work: %w", err)
	}
	return nil
}

// configureDoNode writes node.json, with runtime added when it is installed and missing, and
// declares it for node.
func configureDoNode(ctx context.Context, home, root string, repo domain.ID, view domain.NowView, node domain.ID, runtimeName string) error {
	settings, _, err := loadNodeConfig(home, true)
	if err != nil {
		return err
	}
	candidates, _ := detectRuntimes()
	if len(settings.Runtimes) != 0 {
		candidates = slices.DeleteFunc(candidates, func(spec nodeagent.RuntimeSpec) bool {
			return spec.Name != runtimeName || hasRuntime(settings.Runtimes, runtimeName)
		})
	}
	discovered, err := nodeagent.DiscoverRuntimes(ctx, plugin.NewHost(), candidates)
	if err != nil {
		return err
	}
	for _, found := range discovered {
		if found.Qualified {
			settings.Runtimes = append(settings.Runtimes, found.Spec)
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
	var declared *domain.NodeStatus
	if view.Nodes.Value != nil {
		if i := slices.IndexFunc(*view.Nodes.Value, func(n domain.NodeStatus) bool { return n.ID == node }); i >= 0 {
			declared = &(*view.Nodes.Value)[i]
		}
	}
	// Adding a runtime keeps the checkout a running worker already serves.
	if repo != "" && (runtimeName == "" || declared == nil || !dispatch.AllowsRepo(declared.Repos, repo)) {
		if settings.RepoRoots == nil {
			settings.RepoRoots = make(map[domain.ID]string)
		}
		settings.RepoRoots[repo] = root
	}
	if err := saveJoinSettings(home, settings); err != nil {
		return err
	}
	if declared == nil {
		reg := nodeRegistration{
			ID: node, Repos: slices.Sorted(maps.Keys(settings.RepoRoots)),
			Capabilities: registrationCapabilities(nil, runtime.GOOS), QuotaSharing: domain.QuotaOwnOnly,
		}
		for _, spec := range settings.Runtimes {
			reg.Runtimes = append(reg.Runtimes, spec.Name)
		}
		return runNodeRegisterClient(ctx, home, nodeRegisterConfig{registration: reg}, io.Discard, false)
	}
	if !hasRuntime(settings.Runtimes, runtimeName) {
		return nil
	}
	_, target, err := resolveNodeRunTarget(home, nodeRunConfig{NodeID: node})
	if err != nil {
		return err
	}
	client, err := api.NewClient(target.ClientConfig)
	if err != nil {
		return err
	}
	repos := slices.Clone(declared.Repos)
	if repo != "" && !dispatch.AllowsRepo(repos, repo) {
		repos = append(repos, repo)
	}
	_, err = client.SyncNodeDeclaration(ctx, kernel.SyncNodeDeclarationRequest{
		NodeID: node, Runtimes: append(slices.Clone(declared.Runtimes), runtimeName), Repos: domain.NonNilSlice(repos),
	})
	return err
}

func projectSpaceName(home string) string {
	name := filepath.Base(home)
	if filepath.Base(filepath.Dir(home)) == "projects" && len(name) > 17 {
		name = name[:len(name)-17]
	}
	return strings.TrimPrefix(name, ".")
}

func showOffline(ctx context.Context, home string, parsed parsedOp, stdout io.Writer, jsonOut bool) error {
	path := filepath.Join(home, ledgerName)
	if err := checkPrivateFile(path, os.O_RDONLY); err != nil {
		return err
	}
	db, err := store.OpenSQLiteReadOnly(ctx, path)
	if err != nil {
		return err
	}
	defer db.Close()
	clock, ids := wallClock{}, localIDs{}
	cfg := buildKernelConfig(nil, 0)
	s := &operator{l0: kernel.New(db, clock, ids, cfg, nil, nil), clock: clock}
	res, err := parsed.run(ctx, s, "")
	if err != nil {
		return err
	}
	return writeOperationOutput(stdout, res, jsonOut)
}
