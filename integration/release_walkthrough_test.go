package integration

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/testutil"
)

// walkScript plays the agent. The goal of an item and the files it finds decide what it does.
const walkScript = `brief=$(cat)
case $TEUET_RUN_ROLE in
worker)
	case $brief in *"never ends"*) exec sleep 600 ;; esac
	case $brief in *"Write a one-page design for this goal before writing code"*) printf 'Approach: write one file.\nDesign-Review: request\n'; exit 0 ;; esac
	file=${TEUET_OUTPUT_DIR:-.}/$TEUET_DOSSIER_ID.md
	if [ -e "$file" ]; then text=corrected
	else case $brief in *"starts wrong"*) text=wrong ;; *) text=right ;; esac; fi
	echo $text >"$file"
	[ -n "$TEUET_OUTPUT_DIR" ] || { git add . && git commit --quiet -m "Write a file"; }
	;;
reviewer)
	find . -name '*.md' | sed 's,^\./,,; s,$,:1 was read,'
	if grep -rq --include='*.md' wrong .; then
		echo 'Finding: ordinary | goal_unmet | 1 | the only file:1 | the text is wrong'
		echo 'Review-Disposition: request_changes'
	else echo 'Review-Disposition: approve'; fi
	;;
esac
`

// walk is one server process with HTTP and the home alice joined it from. Everything a step does
// goes through the teuet command, or through the fake publisher as the people outside.
type walk struct {
	*cliFixture // the joined home
	server      *cliFixture
	url, kr     string
	env         []string // of the node process
	publisher   string
	outside     string // state of the fake publisher
}

func newWalk(t *testing.T) *walk {
	t.Helper()
	bin, err := buildTeuet()
	check(t, err)
	publisher, err := buildFakePublisher()
	check(t, err)
	dir := testutil.SocketDir(t)
	t.Cleanup(func() { // a reviewer gets the files read-only
		if out, err := exec.Command("chmod", "-R", "u+w", dir).CombinedOutput(); err != nil {
			t.Errorf("chmod: %v\n%s", err, out)
		}
	})
	w := &walk{
		cliFixture: &cliFixture{t: t, bin: bin, home: filepath.Join(dir, "home"), tick: 200 * time.Millisecond},
		server:     &cliFixture{t: t, bin: bin, home: filepath.Join(dir, "server")},
		publisher:  publisher, outside: filepath.Join(dir, "outside"),
	}
	script := filepath.Join(dir, "agent.sh")
	check(t, os.WriteFile(script, []byte(walkScript), 0o600))
	w.env = []string{"TEUET_FAKE_SCRIPT=" + script, "TEUET_FAKE_PUBLISHER_DIR=" + w.outside,
		"PATH=" + filepath.Dir(publisher) + string(os.PathListSeparator) + os.Getenv("PATH")}

	w.server.run("init", "--owner", "alice")
	serve := w.server.startProcess("watch", nil, "serve", "--listen", "127.0.0.1:0", "--interval", "200ms")
	w.server.watcherLog = serve.logPath
	address := regexp.MustCompile(`127\.0\.0\.1:\d+`)
	w.server.poll("the server to listen", func() bool {
		log, err := os.ReadFile(serve.logPath)
		check(t, err)
		w.url = "http://" + address.FindString(string(log))
		return w.url != "http://"
	})
	objective := decodeID(t, w.server.runJSON("objective", "add", "--title", "Walk through a release"))
	w.kr = string(decodeID(t, w.server.runJSON("kr", "add", "--objective", string(objective), "--title", "Every step works")))
	return w
}

// checkout is a repository of alice with one commit on main and on each branch.
func (w *walk) checkout(name string, branches ...string) gitRepo {
	w.t.Helper()
	g := gitRepo{t: w.t, root: filepath.Join(filepath.Dir(w.home), name)}
	check(w.t, os.Mkdir(g.root, 0o700))
	g.run("init", "--quiet", "--initial-branch=main")
	g.commit("base")
	for _, branch := range branches {
		g.run("branch", branch)
	}
	return g
}

func (w *walk) register(args ...string) string {
	w.t.Helper()
	return string(decodeID(w.t, w.server.runJSON(append([]string{"repo", "add"}, args...)...)))
}

func walkRuntime(t *testing.T, vendor string) nodeagent.RuntimeSpec {
	return nodeagent.RuntimeSpec{Name: "fake-" + vendor, Vendor: vendor, Command: fakeBinary(t), PoolID: domain.ID("pool-" + vendor),
		ModelCapabilities: fixtureModels(domain.TierLow, domain.TierMid, domain.TierHigh)}
}

// configure writes node.json as a person does. An external place has the root "".
func (w *walk) configure(roots map[string]string, vendors ...string) {
	w.t.Helper()
	var runtimes []nodeagent.RuntimeSpec
	for _, vendor := range vendors {
		runtimes = append(runtimes, walkRuntime(w.t, vendor))
	}
	raw, err := json.Marshal(map[string]any{"repo_roots": roots, "concurrency": 6, "runtimes": runtimes})
	check(w.t, err)
	w.writeNodeConfig(string(raw))
}

// join joins with an invite and starts the node.
func (w *walk) join(roots map[string]string) string {
	w.t.Helper()
	invite := decodeJSON[struct{ Token string }](w.t, w.server.runJSON("token", "mint", "--invite", "--member", "alice"))
	file := filepath.Join(filepath.Dir(w.home), "invite.token")
	check(w.t, os.WriteFile(file, []byte(invite.Token+"\n"), 0o600))
	runtime, err := json.Marshal(walkRuntime(w.t, "example"))
	check(w.t, err)
	out := w.run("--text", "join", w.url, "--no-service", "--member", "alice", "--node", "node-alice", "--token-file", file, "--runtime", string(runtime))
	w.configure(roots, "example")
	node := w.startProcess("node", w.env, "node", "run", "--heartbeat-interval", "200ms", "--poll-interval", "100ms")
	w.watcherLog = node.logPath
	return string(out)
}

// walkView is what the steps read of the JSON of teuet dossier show.
type walkView struct {
	Dossier struct {
		State    domain.DossierState
		Rev      domain.Revision
		Deadline *domain.Deadline
		Owner    domain.ID
		Priority *int
	}
	Wait         *domain.DossierWait
	Repositories []domain.RepositoryPublication
	Deliveries   int
	Runs         []walkRun
	Artifacts    []domain.Artifact
	Verdicts     []domain.Verdict
	Asks         []domain.Ask
	SideEffects  []domain.SideEffect `json:"side_effects"`
}

type walkRun struct {
	Role         domain.RunRole
	Runtime      string
	ErrorClass   string     `json:"error_class"`
	ErrorMessage string     `json:"error_message"`
	EndedAt      *time.Time `json:"ended_at"`
}

func target(repo, branch string) string {
	raw, _ := json.Marshal(domain.RepoTarget{RepoID: domain.ID(repo), Branch: branch})
	return string(raw)
}

func (w *walk) add(goal string, args ...string) domain.ID {
	w.t.Helper()
	return doEventItem(w.t, w.runJSON(append([]string{"do", "--detach", "--kr", w.kr, "--goal", goal}, args...)...), "created").ID
}

func (w *walk) view(id domain.ID) walkView {
	w.t.Helper()
	return decodeJSON[walkView](w.t, w.runJSON("dossier", "show", string(id)))
}

// reach polls the item until it is as wanted and says where it stopped when it never is.
func (w *walk) reach(id domain.ID, what string, reached func(walkView) bool) walkView {
	w.t.Helper()
	var view walkView
	defer func() {
		if w.t.Failed() {
			w.t.Logf("last view of the item:\n%s", w.run("--text", "show", string(id)))
			for _, run := range view.Runs {
				w.t.Logf("%s run on %s: %s %s", run.Role, run.Runtime, run.ErrorClass, run.ErrorMessage)
			}
		}
	}()
	w.poll(what, func() bool { view = w.view(id); return reached(view) })
	return view
}

func (w *walk) confirmed(id domain.ID) walkView {
	w.t.Helper()
	return w.reach(id, "the item to be confirmed", func(v walkView) bool { return v.Dossier.State == domain.DossierConfirmed })
}

func openChange(v walkView, target string) *domain.SideEffect {
	for i, se := range v.SideEffects {
		if se.State == domain.SideEffectSubmitted && se.Target == target {
			return &v.SideEffects[i]
		}
	}
	return nil
}

// open waits until the item has an open change at the target.
func (w *walk) open(id domain.ID, target string) domain.SideEffect {
	w.t.Helper()
	view := w.reach(id, "an open change at "+target, func(v walkView) bool { return openChange(v, target) != nil })
	return *openChange(view, target)
}

// play does what a person outside does to a change.
func (w *walk) play(change domain.SideEffect, verb ...string) {
	w.t.Helper()
	cmd := exec.CommandContext(w.t.Context(), w.publisher, append(verb, change.Target, string(change.OpID))...)
	cmd.Env = append(os.Environ(), w.env...)
	if out, err := cmd.CombinedOutput(); err != nil {
		w.t.Fatalf("fake %v: %v\n%s", verb, err, out)
	}
}

// published is the commit that an open change holds.
func (w *walk) published(change domain.SideEffect) string {
	w.t.Helper()
	raw, err := os.ReadFile(filepath.Join(w.outside, "changes", change.ResultRef+".json"))
	check(w.t, err)
	return decodeJSON[struct {
		Delivery struct{ Commit struct{ ID string } }
	}](w.t, raw).Delivery.Commit.ID
}

func runsOf(v walkView, role domain.RunRole) (runs []walkRun) {
	for _, run := range v.Runs {
		if run.Role == role {
			runs = append(runs, run)
		}
	}
	return runs
}

const (
	probeCheck = `{"id":"probe","kind":"probe","spec":"true","required":true}`
	projectOf  = "example.invalid/alice/project:"
)

// TestReleaseWalkthrough does what a person with only the release archive and its documents does:
// real processes, HTTP, and nothing but the command line. A step that fails here fails for users.
func TestReleaseWalkthrough(t *testing.T) {
	for _, key := range gitEnvKeys() {
		t.Setenv(key, "")
		check(t, os.Unsetenv(key))
	}
	config := filepath.Join(t.TempDir(), "gitconfig")
	check(t, os.WriteFile(config, []byte("[user]\n\tname = alice\n\temail = alice@example.invalid\n"), 0o600))
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, step := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"files for an outside place", walkFiles},
		{"join and a plain item", walkPlainItem},
		{"items for two branches", walkBranches},
		{"an item over repositories", walkRepositories},
		{"an edit outside", walkOutsideEdit},
		{"a reviewer of another vendor", walkOtherVendor},
		{"options of do", walkOptions},
		{"publisher check", walkPublisherCheck},
	} {
		t.Run(step.name, func(t *testing.T) { t.Parallel(); step.run(t) })
	}
}

func walkPlainItem(t *testing.T) {
	w := newWalk(t)
	g := w.checkout("project")
	repo := w.register("--path", g.root)
	joined := w.join(map[string]string{repo: g.root})
	if !strings.HasPrefix(joined, "this machine joined "+w.url+" as alice\n") || strings.Contains(joined, "fail") {
		t.Fatalf("join printed:\n%s", joined)
	}
	if doctor := string(w.run("--text", "node", "doctor")); strings.Contains(doctor, "fail") {
		t.Fatalf("doctor printed:\n%s", doctor)
	}
	id := w.add("Write a file", "--repo-target", target(repo, ""), "--check", probeCheck)
	w.confirmed(id)
	equal(t, "file on main", g.run("show", "main:"+string(id)+".md"), "right")
}

func walkFiles(t *testing.T) {
	w := newWalk(t)
	const place = "example.invalid/alice/notes"
	repo := w.register("--external", "notes", "--target", "fake="+place)
	w.join(map[string]string{repo: ""})
	id := w.add("Write notes; the first version starts wrong", "--repo-target", target(repo, ""), "--check", `{"id":"read","kind":"human","spec":"alice has read the notes","required":true}`)
	// Alice can resolve the rejected delivery while the coordinator is still collecting wakes.
	view := w.reach(id, "the rejected delivery to wait for L2", func(v walkView) bool {
		return v.Wait != nil && v.Wait.WaitingOn == domain.WaitL2
	})
	correction := cliJSON[steer.Result](w.cliFixture, "steer", "--dossier", string(id), "--scope", "approach",
		"--base-rev", fmt.Sprint(view.Dossier.Rev), "--approach", "Correct the file")
	equal(t, "correction applied", correction.Outcome, steer.Applied)
	change := w.open(id, place)
	w.play(change, "merge", "unchanged")
	view = w.reach(id, "the published files to be compared", func(v walkView) bool { return v.SideEffects[0].State == domain.SideEffectCommitted })
	equal(t, "state before a person approves", view.Dossier.State, domain.DossierDelivered)
	w.run("approve", string(id), "--reason", "alice has read the notes")
	view = w.confirmed(id)
	equal(t, "deliveries", view.Deliveries, 2)
	equal(t, "reviews", len(runsOf(view, domain.RunReviewer)), 2)
	equal(t, "publications", len(view.SideEffects), 1)
	for _, artifact := range view.Artifacts {
		if artifact.Type == domain.ArtifactCommit {
			t.Fatalf("a Git commit appeared: %+v", artifact)
		}
	}
	content, err := os.ReadFile(filepath.Join(w.outside, "content", change.ResultRef, string(id)+".md"))
	check(t, err)
	equal(t, "published file", string(content), "corrected\n")
}

func walkBranches(t *testing.T) {
	w := newWalk(t)
	g := w.checkout("project", "release/1", "release/2")
	repo := w.register("--path", g.root, "--target", "refs/heads/main:fake="+projectOf+"main", "--target", "refs/heads/release/1:fake="+projectOf+"release/1")
	w.join(map[string]string{repo: g.root})
	_, stderr, err := w.invoke("do", "--detach", "--kr", w.kr, "--goal", "Land nowhere", "--repo-target", target(repo, "release/2"))
	if err == nil || !strings.Contains(stderr, "does not list branch refs/heads/release/2") {
		t.Fatalf("a branch without a target: %v, %s", err, stderr)
	}

	branches := []string{"release/1", "release/1", "release/1", ""}
	var ids []domain.ID
	for _, branch := range branches {
		ids = append(ids, w.add("Write a file", "--repo-target", target(repo, branch), "--check", probeCheck))
	}
	var changes []domain.SideEffect // all are open before the first one lands
	for i, branch := range branches {
		if branch == "" {
			branches[i] = "main"
		}
		changes = append(changes, w.open(ids[i], projectOf+branches[i]))
	}
	outside := gitRepo{t: t, root: g.root + "-outside"}
	g.run("worktree", "add", "--quiet", "--detach", outside.root)
	tips := map[string]string{}
	for i, change := range changes {
		if tips[branches[i]] == "" {
			tips[branches[i]] = g.run("rev-parse", branches[i])
		}
		outside.run("checkout", "--quiet", "--detach", tips[branches[i]])
		outside.run("merge", "--quiet", "--no-ff", "-m", "Land a file", w.published(change))
		tips[branches[i]] = outside.run("rev-parse", "HEAD")
		w.play(change, "land", tips[branches[i]])
	}
	files := map[string][]string{}
	for i, id := range ids {
		equal(t, "publications", len(w.confirmed(id).SideEffects), 1)
		files[branches[i]] = append(files[branches[i]], string(id)+".md")
	}
	for branch, want := range files {
		equal(t, branch, g.run("rev-parse", branch), tips[branch])
		want = slices.Sorted(slices.Values(append(want, "fixture.txt")))
		equal(t, "files on "+branch, g.run("ls-tree", "--name-only", branch), strings.Join(want, "\n"))
	}
}

func walkRepositories(t *testing.T) {
	w := newWalk(t)
	roots := map[string]string{}
	args := []string{"--check", probeCheck}
	var places []string
	for _, name := range []string{"alice", "bob"} {
		g := w.checkout(name + "-project")
		places = append(places, "example.invalid/"+name+"/project:main")
		repo := w.register("--path", g.root, "--target", "refs/heads/main:fake="+places[len(places)-1])
		roots[repo] = g.root
		args = append(args, "--repo-target", target(repo, ""))
	}
	w.join(roots)
	id := w.add("Write a file in both", args...)
	states := func(v walkView) string {
		var out []string
		for _, repo := range v.Repositories {
			out = append(out, repo.State)
		}
		return strings.Join(out, ", ")
	}
	for i, want := range []string{"submitted, not_started", "landed, submitted"} {
		view := w.reach(id, want, func(v walkView) bool { return openChange(v, places[i]) != nil })
		equal(t, "repositories", states(view), want)
		w.play(*openChange(view, places[i]), "merge", "squash")
	}
	equal(t, "repositories", states(w.confirmed(id)), "landed, landed")
}

func walkOutsideEdit(t *testing.T) {
	w := newWalk(t)
	g := w.checkout("project")
	repo := w.register("--path", g.root, "--target", "refs/heads/main:fake="+projectOf+"main")
	w.join(map[string]string{repo: g.root})
	outside := gitRepo{t: t, root: g.root + "-outside"}
	g.run("worktree", "add", "--quiet", "--detach", outside.root)

	// edit adds a commit to the open change of a new item and waits for the review of it.
	edit := func(text string, decision domain.Decision) (domain.ID, domain.SideEffect) {
		t.Helper()
		id := w.add("Write a file", "--repo-target", target(repo, ""), "--complexity", "M", "--check", probeCheck)
		change := w.open(id, projectOf+"main")
		equal(t, "verdicts before the edit", len(w.view(id).Verdicts), 1)
		outside.run("checkout", "--quiet", "--detach", w.published(change))
		check(t, os.WriteFile(filepath.Join(outside.root, string(id)+".md"), []byte(text+"\n"), 0o600))
		outside.run("commit", "--quiet", "--all", "-m", "Edit the file")
		w.play(change, "push", outside.run("rev-parse", "HEAD"))
		view := w.reach(id, "the review of the edit", func(v walkView) bool {
			return len(v.Verdicts) == 2 && (v.Verdicts[0].Decision == decision || v.Verdicts[1].Decision == decision)
		})
		equal(t, "reviews", len(runsOf(view, domain.RunReviewer)), 2)
		return id, change
	}
	id, change := edit("edited by bob", domain.DecisionApprove)
	w.play(change, "land", outside.run("rev-parse", "HEAD"))
	equal(t, "reviews", len(runsOf(w.confirmed(id), domain.RunReviewer)), 2)
	equal(t, "file on main", g.run("show", "main:"+string(id)+".md"), "edited by bob")

	// People outside land the edit although it was rejected.
	id, change = edit("wrong", domain.DecisionReject)
	w.play(change, "land", outside.run("rev-parse", "HEAD"))
	view := w.reach(id, "the landing of the rejected edit", func(v walkView) bool { return v.SideEffects[0].State == domain.SideEffectCommitted })
	if view.Dossier.State == domain.DossierConfirmed {
		t.Fatal("the rejected edit was confirmed")
	}
}

func walkOtherVendor(t *testing.T) {
	w := newWalk(t)
	g := w.checkout("project")
	repo := w.register("--path", g.root)
	roots := map[string]string{repo: g.root}
	w.join(roots)
	w.server.run("autonomy", "set", "--other-vendor-wait", "-1")
	id := w.add("Write a file", "--repo-target", target(repo, ""), "--complexity", "M", "--check", probeCheck)
	w.poll("the reason in teuet status", func() bool {
		return strings.Contains(string(w.run("--text", "status")), "waiting for a reviewer of another vendor than example")
	})
	w.configure(roots, "example", "other")
	reviews := runsOf(w.confirmed(id), domain.RunReviewer)
	equal(t, "reviews", len(reviews), 1)
	equal(t, "reviewing runtime", reviews[0].Runtime, "fake-other")
}

func walkOptions(t *testing.T) {
	w := newWalk(t)
	g := w.checkout("project")
	repo := w.register("--path", g.root)
	w.join(map[string]string{repo: g.root})
	flag := regexp.MustCompile(`(?m)^ *--?([a-z0-9][a-z0-9-]*)`)
	used := map[string]bool{}
	add := func(goal string, args ...string) (out []byte, stderr string, err error) {
		t.Helper()
		args = append([]string{"do", "--detach", "--kr", w.kr, "--goal", goal}, args...)
		for _, arg := range args {
			if match := flag.FindStringSubmatch(arg); match != nil {
				used[match[1]] = true
			}
		}
		return w.invoke(args...)
	}
	create := func(goal string, args ...string) domain.ID {
		t.Helper()
		out, stderr, err := add(goal, append(args, "--json")...)
		if err != nil {
			t.Fatalf("%s: %v\n%s", goal, err, stderr)
		}
		return doEventItem(t, out, "created").ID
	}
	base := []string{"--repo-target", target(repo, ""), "--check", probeCheck}

	first := create("Come first", base...)
	all := create("Use the options that stop nothing here", append([]string{
		"--depends-on", string(first), "--title", "Options", "--tag", "go", "--task-type", "feature", "--complexity", "L",
		"--min-model-tier", "high", "--capability", "fake-example", "--tokens-cap", "1000000", "--cost-cap", "5.5", "--wall-cap", "1h",
		"--due", "2099-01-01", "--owner", "alice", "--priority", "2", "--design-first",
	}, base...)...)
	held := create("Use up the tokens", append([]string{"--tokens-cap", "100", "--complexity", "M"}, base...)...)
	report := create("Write a report", "--no-repo")
	text, stderr, err := add("Print text", append([]string{"--text"}, base...)...)
	check(t, err)
	if !strings.Contains(string(text), " created. Inspect with ") {
		t.Fatalf("--text printed %q%s", text, stderr)
	}
	if _, stderr, err := add("Weigh", "--weight", "light"); err == nil || !strings.Contains(stderr, "weight") {
		t.Errorf("--weight was removed, but: %v, %s", err, stderr)
	}
	item := w.confirmed(all).Dossier
	equal(t, "item owner", item.Owner, domain.ID("alice"))
	if item.Priority == nil || *item.Priority != 2 {
		t.Fatalf("item priority = %v, want 2", item.Priority)
	}
	deadline := item.Deadline
	if deadline == nil || deadline.DueOn != "2099-01-01" || deadline.Own == nil || !*deadline.Own {
		t.Fatalf("item due date = %+v, want its own date of 2099-01-01", deadline)
	}
	// The time in the queue counts for the cap, so this item comes when the node is idle.
	hanging := create("A run that never ends", append([]string{"--wall-cap", "8s"}, base...)...)
	help, stderr, err := w.invoke("do", "--help")
	check(t, err)
	var options []string
	for _, match := range flag.FindAllStringSubmatch(string(help)+stderr, -1) {
		switch match[1] {
		case "continue", "on", "runtime", "space":
		default:
			options = append(options, match[1])
		}
	}
	slices.Sort(options)
	if want := slices.Sorted(maps.Keys(used)); !slices.Equal(options, want) {
		t.Errorf("options in the help %q, used here %q: use a new option above", options, want)
	}

	w.reach(report, "the review of the report", func(v walkView) bool { return len(v.Verdicts) == 1 })
	w.confirmed(report)
	w.reach(hanging, "the wall cap to end the run", func(v walkView) bool {
		runs := runsOf(v, domain.RunWorker)
		return len(runs) > 0 && strings.Contains(runs[0].ErrorMessage, "run exceeded its 8s wall budget")
	})
	view := w.reach(held, "the token cap to hold the review", func(v walkView) bool {
		return v.Wait != nil && v.Wait.WaitingOn == domain.WaitBudget
	})
	for _, run := range runsOf(view, domain.RunReviewer) {
		if run.EndedAt != nil {
			t.Errorf("a review ran over the token cap: %+v", run)
		}
	}
	equal(t, "worker runs under the token cap", len(runsOf(view, domain.RunWorker)), 1)
}

func walkPublisherCheck(t *testing.T) {
	bin, err := buildTeuet()
	check(t, err)
	fake, err := buildFakePublisher()
	check(t, err)
	dir := t.TempDir()
	f := &cliFixture{t: t, bin: bin, home: filepath.Join(dir, "home"), tick: 200 * time.Millisecond}
	for _, tc := range []struct {
		name, script, want string
		ok                 bool
	}{
		{"good", `exec "$FAKE"`, "passed       publish creates a change (files)", true},
		{"reads-first", `read -r line; printf '%s\n' "$line" | "$FAKE"`, "failed       the handshake comes before stdin is read", false},
	} {
		command := filepath.Join(dir, tc.name)
		script := fmt.Sprintf("#!/bin/sh\nexport TEUET_FAKE_PUBLISHER_DIR='%s.d' FAKE='%s'\n%s\n", command, fake, tc.script)
		check(t, os.WriteFile(command, []byte(script), 0o700))
		out, stderr, err := f.invoke("--text", "publisher", "check", command, "--target", projectOf+"main", "--publish")
		if (err == nil) != tc.ok || !strings.Contains(string(out), tc.want) {
			t.Errorf("%s: %v\n%s%s", tc.name, err, out, stderr)
		}
	}
}
