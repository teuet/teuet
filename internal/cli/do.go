package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/observer"
)

func doCLI(ctx context.Context, args []string, base string, flags targetOptions, session string, mode outputMode, stdout, stderr io.Writer, dial commandDialer, deps watchDeps) int {
	p := newOperatorOptions("do")
	p.maxPositional = int(^uint(0) >> 1)
	p.positionalUsage = `"work" ... | --continue [item]`
	draft, validate, create := createItemOptions(p)
	detach := p.Bool("detach", false, "create work for a background service and return")
	resume := p.Bool("continue", false, "follow an existing item")
	runtime := p.String("runtime", "", "preferred runtime, or runtime/model to run exactly that model")
	space := p.String("space", "", "project space")
	machine := p.String("on", "", "machine to run the work")
	if err := p.parse(args); err != nil {
		return optionResult(err, stdout, stderr)
	}
	goals := p.positionals
	if *draft.goal != "" && len(goals) == 0 {
		goals = []string{*draft.goal}
	}
	if *resume && (*detach || len(goals) > 1 || *draft.goal != "") || !*resume && (len(goals) == 0 || *draft.goal != "" && len(p.positionals) > 0) {
		return printError(stderr, errors.New("pass one or more goals, or use --continue with an optional item"), 2)
	}
	if !*resume {
		for _, goal := range goals {
			*draft.goal = goal
			if err := validate(); err != nil {
				return printError(stderr, err, 2)
			}
		}
	}
	jsonOut, err := wantJSON(cmp.Or(mode, p.outputMode(), outputText), p.outputMode(), stdout)
	if err != nil {
		return printError(stderr, err, 2)
	}
	var output sync.Mutex
	emit := func(event string, data any, format string, values ...any) {
		output.Lock()
		defer output.Unlock()
		if jsonOut {
			_ = json.NewEncoder(stdout).Encode(struct {
				Event   string `json:"event"`
				Data    any    `json:"data"`
				Message string `json:"message"`
			}{event, data, fmt.Sprintf(format, values...)})
		} else {
			fmt.Fprintf(stdout, format+"\n", values...)
		}
	}
	cwd, err := os.Getwd()
	if err != nil {
		return printError(stderr, err, 1)
	}
	root, gitErr := observer.NewGit("").Discover(ctx, cwd)
	if root != "" && !*resume && !*draft.noRepo && len(*draft.targets) == 0 {
		if _, err := merge.RunGit(ctx, root, "rev-parse", "--verify", "--quiet", "HEAD"); err != nil {
			return printError(stderr, errors.New("this repository has no commit to start from. Make a first commit, then run teuet do again"), 1)
		}
	}
	home, err := doHome(ctx, base, *space, flags.server, root)
	if err != nil {
		return printError(stderr, err, 1)
	}
	kind := domain.PrincipalHuman
	if session != "" {
		kind = domain.PrincipalL3
	}
	target, err := resolveTarget(home, flags, kind)
	if err == nil && session != "" {
		target.L3Session, err = readTokenFile(session)
	}
	if err != nil {
		return printError(stderr, err, 1)
	}
	if target.BaseURL != "" {
		if err := target.check(home); err != nil {
			return printError(stderr, err, 1)
		}
	} else if gitErr != nil && base == "" {
		return printError(stderr, fmt.Errorf("start teuet do inside a Git checkout, or name the ledger with --home (%w)", gitErr), 1)
	}
	inspect := "teuet --home " + doShellArg(home)
	if flags.server != "" {
		inspect += " --server " + doShellArg(flags.server)
	}
	if flags.tokenFile != "" {
		inspect += " --token-file " + doShellArg(flags.tokenFile)
	}
	name := projectSpaceName(home)
	location := cmp.Or(target.BaseURL, filepath.Join(home, ledgerName))
	emit("space", map[string]string{"name": name, "ledger": location}, "Project space %s (%s)", name, location)
	serveCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	client, err := dial(target.ClientConfig)
	if err != nil {
		return printError(stderr, err, 1)
	}
	if target.BaseURL == "" {
		done := make(chan struct{})
		fail := make(chan error, 1)
		go func() {
			defer close(done)
			fail <- serveDo(serveCtx, home, deps)
		}()
		defer func() { stop(); <-done }()
		for {
			if _, err = client.Me(ctx); err == nil {
				break
			}
			select {
			case err = <-fail:
				return printError(stderr, err, 1)
			case <-ctx.Done():
				return printError(stderr, ctx.Err(), 1)
			case <-time.After(doPoll):
			}
		}
	}
	me, err := client.Me(ctx)
	if err != nil {
		return printError(stderr, err, 1)
	}
	s := &operator{l0: remoteLedger{client}, actor: me.Auth.Principal, clock: wallClock{}}
	var repo domain.ID
	if root != "" && (flags.server == "" || target.profile.Server != "") && !*draft.noRepo && len(*draft.targets) == 0 {
		repo, err = doRepository(ctx, home, target, root)
		if err != nil {
			return printError(stderr, err, 1)
		}
		*draft.targets = []domain.RepoTarget{{RepoID: repo}}
	}
	for i := range *draft.targets {
		(*draft.targets)[i].PreserveDirtyCheckout = true
	}
	dirtyBase := ""
	if root != "" {
		if status, _ := merge.RunGit(ctx, root, "status", "--porcelain"); status != "" {
			emit("dirty_checkout", root, "Uncommitted changes in this checkout are left out of the work.")
			branch, _ := merge.RunGit(ctx, root, "symbolic-ref", "--quiet", "HEAD")
			if strings.TrimSpace(branch) == "refs/heads/main" {
				base, _ := merge.RunGit(ctx, root, "rev-parse", "HEAD")
				dirtyBase = strings.TrimSpace(base)
			}
		}
	}
	if *runtime != "" {
		entry := *runtime
		if !strings.Contains(entry, "/") {
			entry = "prefer:" + entry // a runtime alone is a preference, a named model is not
		}
		*draft.capabilities = append(*draft.capabilities, entry)
	}
	localNode := cmp.Or(target.profile.NodeID, doNodeID)
	if *machine != "" && *machine != string(localNode) && *machine != "this machine" {
		view, err := client.NowAll(ctx)
		if err != nil {
			return printError(stderr, err, 1)
		}
		if view.Nodes.Value == nil {
			return printError(stderr, errors.New("no registered machines"), 1)
		}
		nodes := *view.Nodes.Value
		i := slices.IndexFunc(nodes, func(node domain.NodeStatus) bool {
			return *machine == string(node.ID) || *machine == nodeDisplayID(node.ID)
		})
		if i < 0 {
			return printError(stderr, fmt.Errorf("unknown machine %q", *machine), 1)
		}
		*machine = string(nodes[i].ID)
	} else if *machine != "" {
		*machine = string(localNode)
	}
	if *machine != "" {
		*draft.capabilities = append(*draft.capabilities, "machine:"+*machine)
	}
	_, policy, _ := activePolicy(ctx, s)
	waitForVendor := policy.Autonomy.OtherVendorWaitMinutes < 0
	var ids []domain.ID
	named, _ := domain.NamedWorkerModel(*draft.capabilities)
	windows := slices.Contains(*draft.capabilities, domain.WindowsCapability)
	if *resume {
		if len(goals) == 0 {
			goals = []string{""}
		}
		id, err := doResume(ctx, s, home, goals[0])
		if err != nil {
			return printError(stderr, err, 1)
		}
		item, err := s.l0.Dossier(ctx, id)
		if err != nil {
			return printError(stderr, err, 1)
		}
		named, _ = domain.NamedWorkerModel(item.RequiredCapabilities)
		windows = slices.Contains(item.RequiredCapabilities, domain.WindowsCapability)
		ids = append(ids, id)
	} else {
		if waitForVendor {
			emit("review_policy", policy.Autonomy.OtherVendorWaitMinutes, "Review waits without end for another vendor when none is available (teuet autonomy set --other-vendor-wait -1).")
		}
		if len(*draft.acceptance) == 0 {
			*draft.acceptance = doChecks(ctx, root, repo, *draft.tags, policy.VerifierScripts)
			if (*draft.acceptance)[0].Kind == domain.CheckReview && len(genome.RuleChecks(policy, *draft.tags)) == 0 {
				emit("no_check", nil, "No check command is configured. Review will decide acceptance.")
			}
		}
		if !slices.ContainsFunc(*draft.acceptance, func(check domain.Check) bool { return check.Kind == domain.CheckReview && check.Required }) {
			*draft.acceptance = append(*draft.acceptance, doReviewCheck())
		}
		if *detach && !slices.Contains(*draft.tags, domain.TagDetached) {
			*draft.tags = append(*draft.tags, domain.TagDetached)
		}
		if named != "" && !*detach && (target.BaseURL == "" || target.profile.NodeID != "") {
			if err := registerDoNode(ctx, home, root, target.profile.MemberID, repo, client, *machine, named, localNode, windows); err != nil {
				return printError(stderr, err, 1)
			}
		}
		for _, goal := range goals {
			*draft.goal = goal
			res, err := create(ctx, s, cwd)
			if err != nil {
				return printError(stderr, err, 1)
			}
			item := res.data.(domain.Dossier)
			ids = append(ids, item.ID)
			if repo == "" && len(item.RepoTargets) == 1 {
				repo = item.RepoTargets[0].RepoID
			}
			emit("created", item, "%s created. Inspect with %s show %s", item.Handle.Handle, inspect, item.ID)
			if view, err := s.l0.DossierView(ctx, item.ID); err == nil {
				for _, warning := range view.RoutingWarnings {
					emit("routing_warning", warning, "%s", warning)
				}
			}
			if target.BaseURL == "" || target.profile.NodeID != "" && !*detach {
				if err := writePrivateLine(filepath.Join(home, "last-do"), string(item.ID)); err != nil {
					return printError(stderr, err, 1)
				}
			}
		}
	}
	if *detach {
		view, _ := client.Now(ctx)
		warned := false
		for _, line := range view.Status {
			if slices.Contains(ids, line.DossierID) && line.Detail != nil && strings.HasPrefix(line.Detail.Token, kernel.WindowsWaitPrefix) {
				emit("waiting", line.DossierID, "%s · %s", line.Handle, line.Detail.Token)
				warned = true
			}
		}
		if !warned && !doOnline(view, target.profile.MemberID, repo, "", *machine, named, windows) {
			emit("waiting", ids, "Created, starts when a machine can take it. Use %s do --continue %s to follow and serve it.", inspect, ids[len(ids)-1])
		}
		return 0
	}
	nodeErr := make(chan error, 1)
	if target.BaseURL == "" || target.profile.NodeID != "" {
		workerCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			nodeErr <- serveDoNode(workerCtx, ctx, home, root, target.profile.MemberID, repo, client, *machine, named, target.profile.NodeID, windows)
		}()
		defer func() { cancel(); <-done }()
	}
	return followDo(ctx, client, ids, nodeErr, home, inspect, dirtyBase, waitForVendor, emit, stderr)
}

const doPoll = 200 * time.Millisecond

func doShellArg(arg string) string {
	return "'" + strings.ReplaceAll(arg, "'", "'\"'\"'") + "'"
}

func doResume(ctx context.Context, s *operator, home, raw string) (domain.ID, error) {
	if raw == "" {
		data, err := os.ReadFile(filepath.Join(home, "last-do"))
		if err != nil {
			return "", errors.New("specify the item to continue")
		}
		raw = strings.TrimSpace(string(data))
	}
	return resolveID(ctx, s, domain.EntityDossier, domain.ID(raw))
}

func doChecks(ctx context.Context, root string, repo domain.ID, tags []string, scripts []domain.VerifierScript) []domain.Check {
	var checks []domain.Check
	for _, script := range scripts {
		if script.RuleID != nil {
			continue // L0 adds the checks of rules to every item
		}
		if len(script.Tags) == 0 || slices.ContainsFunc(script.Tags, func(tag string) bool { return slices.Contains(tags, tag) }) {
			checks = append(checks, domain.Check{ID: script.ID, Kind: domain.CheckProbe, Required: true, Spec: script.Spec})
		}
	}
	if len(checks) > 0 {
		return checks
	}
	if repo != "" {
		if _, err := merge.RunGit(ctx, root, "cat-file", "-e", "HEAD:go.mod"); err == nil {
			return []domain.Check{{ID: domain.ScopedCheckID, Kind: domain.CheckProbe, Required: true, Spec: domain.ScopedCheckSpec}}
		}
	}
	return []domain.Check{doReviewCheck()}
}

func doReviewCheck() domain.Check {
	return domain.Check{ID: "delivery-review", Kind: domain.CheckReview, Required: true, Spec: "Review the delivery"}
}

func followDo(ctx context.Context, client commandClient, ids []domain.ID, nodeErr <-chan error, home, inspect, dirtyBase string, waitForVendor bool, emit func(string, any, string, ...any), stderr io.Writer) int {
	last := map[domain.ID]string{}
	streams := map[domain.ID]bool{}
	streamCtx, stopStreams := context.WithCancel(ctx)
	var followers sync.WaitGroup
	defer func() { stopStreams(); followers.Wait() }()
	stateDir := filepath.Join(home, stateName)
	failed := false
	for len(ids) > 0 {
		active, _ := nodeagent.ListActiveRuns(stateDir)
		for _, run := range active {
			if streams[run.RunID] || !slices.Contains(ids, run.DossierID) {
				continue
			}
			streams[run.RunID] = true
			followers.Go(func() {
				_ = nodeagent.FollowRunStream(streamCtx, stateDir, run.RunID, doStreamWriter(func(line string) {
					emit("output", map[string]any{"item": run.DossierID, "run": run.RunID, "text": line}, "%s", line)
				}), doPoll)
			})
		}
		for _, id := range slices.Clone(ids) {
			view, err := client.DossierView(ctx, id)
			if err != nil {
				continue
			}
			item := view.Dossier
			report := doProgress(view)
			if last[id] != report {
				last[id] = report
				emit("progress", map[string]any{"item": id, "state": item.State}, "%s", report)
			}
			stoppedAtReview := waitForVendor && view.Wait != nil && view.Wait.Detail != nil &&
				(strings.HasPrefix(view.Wait.Detail.Token, dispatch.VendorWaitPrefix) ||
					strings.HasPrefix(view.Wait.Detail.Token, dispatch.VendorBlockPrefix))
			if item.State != domain.DossierConfirmed && item.State != domain.DossierCancelled && item.State != domain.DossierParked && !stoppedAtReview {
				continue
			}
			note := ""
			if len(view.ProbeResults) == 0 {
				note = " (no check ran)"
			}
			result := string(item.State)
			if stoppedAtReview {
				result = "waiting for another vendor"
			}
			if view.Outcome != nil {
				version := cmp.Or(view.Outcome.Version, doLandedCommit(view))
				result = string(view.Outcome.Kind) + " " + version
				if dirtyBase != "" && view.Outcome.Kind == domain.OutcomeMerged && domain.ValidOID(version) {
					cmd := "git read-tree -m -u " + dirtyBase + " HEAD"
					emit("checkout_update", cmd, "Checkout left as it was. To apply the landed tree after reviewing local changes, run %s", cmd)
				}
			}
			if len(ids) == 1 {
				stopStreams()
				followers.Wait()
			}
			emit("result", item, "%s %s%s. Inspect with %s show %s", item.Handle.Handle, strings.TrimSpace(result), note, inspect, id)
			failed = failed || item.State != domain.DossierConfirmed
			ids = slices.DeleteFunc(ids, func(other domain.ID) bool { return other == id })
		}
		if len(ids) == 0 {
			break
		}
		select {
		case err := <-nodeErr:
			if err != nil && ctx.Err() == nil {
				return printError(stderr, err, 1)
			}
		case <-ctx.Done():
			return printError(stderr, fmt.Errorf("follow stopped. Resume with %s do --continue %s", inspect, ids[0]), 1)
		case <-time.After(doPoll):
		}
	}
	if failed {
		return 1
	}
	return 0
}

type doStreamWriter func(string)

func (write doStreamWriter) Write(data []byte) (int, error) {
	write(strings.TrimRight(string(data), "\n"))
	return len(data), nil
}

func doProgress(view domain.DossierView) string {
	item := view.Dossier
	var out strings.Builder
	fmt.Fprintf(&out, "%s %s", item.Handle.Handle, item.State)
	if view.Wait != nil && view.Wait.WaitingOn != domain.WaitNone {
		if view.Wait.Detail != nil && strings.HasPrefix(view.Wait.Detail.Token, dispatch.RoutingBlockPrefix) {
			return out.String() + " · " + view.Wait.Detail.Token
		}
		reason := waitingOnWords[view.Wait.WaitingOn]
		if view.Wait.Detail != nil {
			reason = cmp.Or(routingWaitText(view.Wait), view.Wait.Detail.Token, reason)
		}
		if strings.HasPrefix(reason, kernel.WindowsWaitPrefix) {
			return out.String() + " · " + reason
		}
		reason = strings.NewReplacer("no eligible node or pool", "a machine that can take this work",
			"lease lost", "another place took over this work", "node", "machine", "pool", "runtime").Replace(reason)
		if strings.HasPrefix(reason, dispatch.VendorWaitPrefix) {
			fmt.Fprintf(&out, " · %s", reason)
		} else {
			for strings.HasPrefix(reason, "waiting for ") {
				reason = strings.TrimPrefix(reason, "waiting for ")
			}
			fmt.Fprintf(&out, " · waits for %s", reason)
		}
	}
	if n := len(view.Runs); n > 0 {
		run := view.Runs[n-1]
		fmt.Fprintf(&out, " · %s", run.Role)
		if run.Role == domain.RunReviewer && run.ReviewerIndependence == domain.ReviewerSessionOnly {
			out.WriteString(" (same vendor)")
		}
		if run.Runtime != "" {
			fmt.Fprintf(&out, " by %s", run.Runtime)
		}
		if run.NodeID != "" {
			fmt.Fprintf(&out, " on %s", pick(run.NodeID == doNodeID, "this machine", string(run.NodeID)))
		}
		if run.Outcome != nil {
			fmt.Fprintf(&out, " %s", pick(*run.Outcome == domain.RunLeaseLost, "another place took over this work", string(*run.Outcome)))
		}
	}
	if n := len(view.Verdicts); n > 0 {
		verdict := view.Verdicts[n-1]
		fmt.Fprintf(&out, " · review %s", verdict.Decision)
		for _, run := range view.Runs {
			if verdict.Principal.Kind == domain.PrincipalRun && run.ID == verdict.Principal.ID && run.ReviewerIndependence == domain.ReviewerSessionOnly {
				out.WriteString(" (same vendor)")
				break
			}
		}
		if verdict.Reason != "" {
			fmt.Fprintf(&out, " · %s", verdict.Reason)
		}
	}
	for _, check := range view.CurrentProbes {
		fmt.Fprintf(&out, " · %s %s", check.CheckID, check.Result)
	}
	if commit := doLandedCommit(view); commit != "" {
		fmt.Fprintf(&out, " · %s", commit)
	}
	return out.String()
}

func doLandedCommit(view domain.DossierView) string {
	for i := len(view.SideEffects) - 1; i >= 0; i-- {
		e := view.SideEffects[i]
		if e.Action == domain.ActionMerge && e.State == domain.SideEffectCommitted && e.IntentRev == view.Dossier.Intent.Rev && domain.ValidOID(e.ResultRef) {
			return e.ResultRef
		}
	}
	return ""
}

func doRepository(ctx context.Context, home string, target clientTarget, root string) (domain.ID, error) {
	if common, err := observer.CommonDir(ctx, root); err == nil && filepath.Base(common) == ".git" {
		root = filepath.Dir(common)
	}
	if target.BaseURL == "" {
		res, err := commandResponse(ctx, home, request{Args: []string{"repo", "add", "--path", root}, Directory: root})
		if err != nil {
			return "", err
		}
		if res.Error != "" {
			return "", errors.New(res.Error)
		}
		repo, err := strictJSON[domain.Repository](strings.NewReader(string(res.Result)))
		return repo.ID, err
	}
	cfg, err := readNodeConfig(home)
	if err != nil {
		return "", err
	}
	common, _ := observer.CommonDir(ctx, root)
	for id, path := range cfg.RepoRoots {
		if dir, _ := observer.CommonDir(ctx, path); dir == common && dir != "" {
			return id, nil
		}
	}
	target, err = resolveTarget(home, targetOptions{}, domain.PrincipalNode)
	if err != nil || target.BaseURL == "" {
		return "", errors.New("name the registered repository with --repo-target, or ask a project space owner to run teuet repo add on the server")
	}
	client, err := api.NewClient(target.ClientConfig)
	if err != nil {
		return "", err
	}
	ids, err := client.MatchRepository(ctx, observer.OriginKey(observer.Origin(ctx, root)))
	if err != nil || len(ids) != 1 {
		return "", errors.New("name the registered repository with --repo-target, or ask a project space owner to run teuet repo add on the server")
	}
	return ids[0], nil
}
