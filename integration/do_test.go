package integration

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

type doFixture struct {
	bin, home string
	env       []string
}

func newDoFixture(t *testing.T) doFixture {
	t.Helper()
	bin, err := buildTeuet()
	check(t, err)
	home := cliTempDir(t)
	commands := filepath.Join(home, "bin")
	check(t, os.Mkdir(commands, 0o700))
	check(t, os.Symlink(fakeBinary(t), filepath.Join(commands, "teuet-runtime-codex")))
	check(t, os.Symlink("/bin/true", filepath.Join(commands, "codex")))
	script := filepath.Join(home, "deliver.sh")
	check(t, os.WriteFile(script, []byte(`case "$TEUET_RUN_ROLE" in
worker)
    if [ -n "$TEUET_FAKE_DO_GATE" ]; then
        gate="$TEUET_FAKE_DO_GATE/$TEUET_DOSSIER_ID"
        if [ ! -f "$gate.started" ]; then
            printf '%s\n' retained > progress.txt
            touch "$gate.started"
        fi
        printf '%s\n' "$$" > "$gate.worker"
        while [ ! -f "$gate.release" ]; do sleep 0.05; done
        test "$(cat progress.txt)" = retained || exit 1
        rm progress.txt
    fi
    if [ -f go.mod ]; then
        file=answer.go
        printf '%s\n' 'package sample' 'func answer() int { return 6 * 7 }' > "$file"
    else
        file="delivery-$TEUET_DOSSIER_ID.txt"
        printf '%s\n' delivered > "$file"
    fi
    git add -- "$file"
    git -c user.name=alice -c user.email=alice@example.invalid commit -m "Write delivery"
    ;;
reviewer)
    if [ -f go.mod ]; then
        printf '%s\n' 'Reviewed answer.go:2.' 'Review-Disposition: approve'
    else
        printf 'Reviewed delivery-%s.txt:1.\nReview-Disposition: approve\n' "$TEUET_DOSSIER_ID"
    fi
    ;;
esac
`), 0o700))
	for _, tool := range []string{"git", "go"} {
		if p, err := exec.LookPath(tool); err == nil {
			check(t, os.Symlink(p, filepath.Join(commands, tool)))
		}
	}
	path := strings.Join([]string{commands, "/usr/bin", "/bin"}, string(os.PathListSeparator))
	return doFixture{bin, home, append(os.Environ(), "HOME="+home, "USER=alice",
		"PATH="+path, "TEUET_FAKE_SCRIPT="+script,
		"TEUET_FAKE_REMAINING_UNITS=100", "TEUET_FAKE_CAPACITY_UNITS=100")}
}

func (f doFixture) command(ctx context.Context, repo gitRepo, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, f.bin, append([]string{"--json"}, args...)...)
	cmd.Dir, cmd.Env = repo.root, f.env
	return cmd
}

func doEventItem(t *testing.T, out []byte, eventName string) domain.Dossier {
	t.Helper()
	for line := range bytes.SplitSeq(bytes.TrimSpace(out), []byte("\n")) {
		var event struct {
			Event string          `json:"event"`
			Data  json.RawMessage `json:"data"`
		}
		if len(line) == 0 || line[0] != '{' {
			continue // combined subprocess log may include diagnostics
		}
		if err := json.Unmarshal(line, &event); err != nil {
			t.Fatalf("unexpected event output %q: %v", line, err)
		}
		if event.Event == eventName {
			var item domain.Dossier
			check(t, json.Unmarshal(event.Data, &item))
			return item
		}
	}
	t.Fatalf("no %s event in %s", eventName, tail(out, 2000))
	return domain.Dossier{}
}

func TestDoFreshCheckout(t *testing.T) {
	t.Parallel()
	g := newGitRepo(t)
	g.commit("base")
	f := newDoFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
	defer cancel()
	for _, dirty := range []bool{false, true} {
		base := g.run("rev-parse", "HEAD")
		index := g.run("write-tree")
		local := filepath.Join(g.root, "local.txt")
		if dirty {
			check(t, os.WriteFile(local, []byte("local change\n"), 0o600))
			g.run("add", "local.txt")
			index = g.run("write-tree")
		}
		cmd := f.command(ctx, g, "do", "Write the delivery file")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("teuet do: %v\n%s\n%s", err, stderr.String(), tail(out, 6500))
		}
		notice, result := bytes.Index(out, []byte("No check command is configured")), bytes.LastIndex(out, []byte("no check ran"))
		if notice < 0 || notice > bytes.Index(out, []byte(`"event":"created"`)) ||
			result < bytes.LastIndex(bytes.TrimSpace(out), []byte("\n")) || !bytes.Contains(out, []byte("(same vendor)")) {
			t.Fatalf("missing review-only or same-vendor reporting: %s", out)
		}
		created := doEventItem(t, out, "created")
		closed := doEventItem(t, out, "result")
		equal(t, "standing key result", created.KRID, domain.UnfiledKR)
		equal(t, "same item", created.ID, closed.ID)
		equal(t, "closed", closed.State, domain.DossierConfirmed)
		if head := g.run("rev-parse", "HEAD"); head == base {
			t.Fatalf("checkout branch did not advance from %s", base)
		}
		if dirty {
			got, err := os.ReadFile(local)
			check(t, err)
			equal(t, "uncommitted file", string(got), "local change\n")
			equal(t, "index untouched", g.run("write-tree"), index)
			if !bytes.Contains(out, []byte("git read-tree -m -u")) {
				t.Fatalf("missing checkout instructions: %s", tail(out, 2000))
			}
		} else {
			equal(t, "clean checkout", g.run("status", "--porcelain"), "")
		}
		view, err := f.command(ctx, g, "dossier", "show", string(closed.ID)).CombinedOutput()
		if err != nil {
			t.Fatalf("inspect stopped project space: %v\n%s", err, view)
		}
	}
}

func TestDoConcurrentCheckout(t *testing.T) {
	t.Parallel()
	g := newGitRepo(t)
	g.commit("base")
	f := newDoFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
	defer cancel()
	type running struct {
		command  *exec.Cmd
		out, err bytes.Buffer
	}
	var runs [5]running
	for i := range runs {
		r := &runs[i]
		r.command = f.command(ctx, g, "do", "Write one delivery")
		r.command.Stdout, r.command.Stderr = &r.out, &r.err
		check(t, r.command.Start())
	}
	ids := map[domain.ID]bool{}
	for i := range runs {
		r := &runs[i]
		if err := r.command.Wait(); err != nil {
			t.Fatalf("teuet do %d: %v\n%s\n%s", i, err, &r.err, tail(r.out.Bytes(), 3500))
		}
		item := doEventItem(t, r.out.Bytes(), "result")
		equal(t, "closed", item.State, domain.DossierConfirmed)
		ids[item.ID] = true
	}
	equal(t, "separate items", len(ids), len(runs))
	equal(t, "clean checkout", strings.TrimSpace(g.run("status", "--porcelain")), "")
	sockets, err := filepath.Glob(filepath.Join(f.home, ".teuet", "projects", "*", "watch.sock"))
	check(t, err)
	equal(t, "no watcher left", len(sockets), 0)
}

func TestDoSpaceAssignmentAndDetach(t *testing.T) {
	t.Parallel()
	first, second := newGitRepo(t), newGitRepo(t)
	first.commit("base")
	second.commit("base")
	secondRoot := filepath.Join(filepath.Dir(second.root), "bob")
	check(t, os.Rename(second.root, secondRoot))
	second.root = secondRoot
	f := newDoFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
	defer cancel()
	run := func(g gitRepo, args ...string) []byte {
		t.Helper()
		cmd := f.command(ctx, g, args...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		raw, err := cmd.Output()
		if err != nil {
			t.Fatalf("teuet %v: %v\n%s\n%s", args, err, raw, &stderr)
		}
		return raw
	}
	for _, g := range []gitRepo{first, second} {
		out := run(g, "do", "--detach", "Write the delivery")
		item := doEventItem(t, out, "created")
		equal(t, "detached work remains open", item.State, domain.DossierOpen)
		if !slices.Contains(item.Tags, domain.TagDetached) {
			t.Fatalf("detached item tags = %v, want %q", item.Tags, domain.TagDetached)
		}
		if !bytes.Contains(out, []byte("starts when a machine can take it")) {
			t.Fatalf("missing queue message in %s", out)
		}
	}
	raw := run(second, "do", "--space", "checkout", "--detach", "Use the first space")
	doEventItem(t, raw, "created")
	for _, args := range [][]string{{"do", "--detach", "Ambiguous"}, {"do", "--detach", "--space", "unknown", "Unknown space"}} {
		if raw, err := f.command(ctx, second, args...).CombinedOutput(); err == nil || !bytes.Contains(raw, []byte("project space")) {
			t.Fatalf("teuet %v = %v, %s", args, err, raw)
		}
	}
	spaces := run(first, "home")
	for _, path := range []string{first.root, second.root} {
		if !bytes.Contains(spaces, []byte(path)) {
			t.Fatalf("missing repository %s in %s", path, spaces)
		}
	}
}

// Cancel only once WaitInbox has read the ledger and would block for more news.
type pollLedger struct {
	store.Store
	cancel context.CancelFunc
}

func (p pollLedger) Wait(context.Context, int64) error {
	p.cancel()
	return context.Canceled
}

func TestDoDetachedLastItemWakesSupervisorOnce(t *testing.T) {
	t.Parallel()
	ledger := newLedger(t)
	ledger.create(domain.DossierDraft{Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Keep other work open"}})
	const token = "fixture-do-token"
	issueTeamToken(t, ledger.l0, owner, owner.ID, token, domain.TokenScope{})
	server := teamServer(t, api.Config{Service: ledger.l0, Clock: ledger.time})
	f := newDoFixture(t)
	tokenPath := filepath.Join(f.home, "operator.token")
	check(t, os.WriteFile(tokenPath, []byte(token+"\n"), 0o600))
	out := f.run(t, newGitRepo(t), "--server", server.URL, "--token-file", tokenPath,
		"do", "--detach", "--kr", string(ledger.kr), "--no-repo", "Finish the goal")
	item := doEventItem(t, out, "created")
	equal(t, "detached", slices.Contains(item.Tags, domain.TagDetached), true)
	equal(t, "key result", item.KRID, ledger.kr)

	rows, err := ledger.l0.Outbox(t.Context(), 0, 10000)
	check(t, err)
	cursor := rows[len(rows)-1].Cursor
	closed := ledger.deliver(item, "delivery")
	equal(t, "confirmed", closed.State, domain.DossierConfirmed)
	poll := func(after int64) domain.WaitInboxResult {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		svc := service(pollLedger{ledger.db, cancel}, ledger.time, newIDs(t))
		res, err := svc.WaitInbox(ctx, owner, kernel.WaitInboxRequest{Cursor: after})
		check(t, err)
		return res
	}
	equal(t, "still gathering", poll(cursor).TimedOut, true)
	ledger.time.at = ledger.time.at.Add(time.Minute)
	res := poll(cursor)
	if res.TimedOut || len(res.Status) != 1 || res.Status[0].Ref != ledger.kr || res.Status[0].Why != "kr_landed" {
		t.Fatalf("expected one key result notification after a minute, got %+v", res)
	}
	ledger.time.at = ledger.time.at.Add(30 * time.Minute)
	equal(t, "no repeat", poll(res.Cursor).TimedOut, true)
}

func TestDoRemoteDetach(t *testing.T) {
	t.Parallel()
	g := newGitRepo(t)
	g.commit("base")
	fleet := newM2Fleet(t, t.TempDir())
	repo := fleet.registerRepo(g)
	const token = "fixture-do-token"
	issueTeamToken(t, fleet.l0, owner, owner.ID, token, domain.TokenScope{})
	server, err := api.NewServer(api.Config{Service: fleet.l0, Clock: fleet.clock})
	check(t, err)
	remote := httptest.NewServer(server.Handler(api.TransportHTTP))
	defer remote.Close()
	f := newDoFixture(t)
	tokenPath := filepath.Join(f.home, "operator.token")
	check(t, os.WriteFile(tokenPath, []byte(token+"\n"), 0o600))
	ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
	defer cancel()
	cmd := f.command(ctx, g, "--server", remote.URL, "--token-file", tokenPath, "do", "--detach", "Write a delivery remotely")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("remote teuet do: %v\n%s\n%s", err, out, &stderr)
	}
	item := doEventItem(t, out, "created")
	stored, err := fleet.l0.Dossier(ctx, item.ID)
	check(t, err)
	equal(t, "remote item is open", stored.State, domain.DossierOpen)
	equal(t, "remote repository selected", stored.RepoTargets[0].RepoID, repo.ID)
	equal(t, "remote item is unfiled", stored.KRID, domain.UnfiledKR)
	_, err = os.Stat(filepath.Join(f.home, ".teuet"))
	if !os.IsNotExist(err) {
		t.Fatalf("remote detach initialized local state: %v", err)
	}
}

func TestDoScopedGoCheck(t *testing.T) {
	t.Parallel()
	g := newGitRepo(t)
	for name, content := range map[string]string{
		"go.mod":         "module example.invalid/sample\n\ngo 1.24\n",
		"answer.go":      "package sample\nfunc answer() int { return 42 }\n",
		"answer_test.go": "package sample\nimport \"testing\"\nfunc TestAnswer(t *testing.T) { if answer() != 42 { t.Fail() } }\n",
	} {
		check(t, os.WriteFile(filepath.Join(g.root, name), []byte(content), 0o600))
	}
	g.run("add", ".")
	g.run("commit", "-m", "Initial module")
	f := newDoFixture(t)
	cache, err := exec.Command("go", "env", "GOCACHE").Output()
	check(t, err)
	f.env = append(f.env, "GOCACHE="+strings.TrimSpace(string(cache)))
	ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
	defer cancel()
	cmd := f.command(ctx, g, "do", "Update the answer")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("scoped verification: %v\n%s\n%s", err, &stderr, tail(out, 4500))
	}
	item := doEventItem(t, out, "result")
	equal(t, "scoped item closed", item.State, domain.DossierConfirmed)
	raw, err := f.command(ctx, g, "dossier", "show", string(item.ID)).Output()
	check(t, err)
	var view struct {
		ProbeResults []domain.ProbeResult `json:"probe_results"`
		Verdicts     []domain.Verdict     `json:"verdicts"`
	}
	check(t, json.Unmarshal(raw, &view))
	var scoped, reviewed bool
	for _, probe := range view.ProbeResults {
		scoped = scoped || probe.CheckID == domain.ScopedCheckID && probe.Result == domain.VerificationPass
	}
	for _, verdict := range view.Verdicts {
		reviewed = reviewed || verdict.Provenance == domain.VerdictAgent && verdict.Decision == domain.DecisionApprove
	}
	equal(t, "default Go probe passed", scoped, true)
	equal(t, "small delivery reviewed", reviewed, true)
	got, err := os.ReadFile(filepath.Join(g.root, "answer.go"))
	check(t, err)
	if !bytes.Contains(got, []byte("6 * 7")) {
		t.Fatalf("delivery did not land: %s", got)
	}
}

func (f doFixture) run(t *testing.T, g gitRepo, args ...string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
	defer cancel()
	cmd := f.command(ctx, g, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("teuet %v: %v\n%s\n%s", args, err, tail(raw, 5000), &stderr)
	}
	return raw
}

type doProcess struct {
	cmd *exec.Cmd
	log string
}

func (f doFixture) start(t *testing.T, g gitRepo, args ...string) doProcess {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
	log, err := os.CreateTemp(f.home, "do-log-")
	check(t, err)
	cmd := f.command(ctx, g, args...)
	cmd.Stdout = log
	cmd.Stderr = log
	// A killed command leaves the temporary files of its runs behind.
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = testcmd.WaitTimeout
	t.Cleanup(cancel)
	check(t, cmd.Start())
	check(t, log.Close())
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			cancel()
			_ = cmd.Wait()
		}
	})
	return doProcess{cmd, log.Name()}
}

func (p doProcess) output() []byte {
	raw, _ := os.ReadFile(p.log)
	return raw
}

func (p doProcess) wait(t *testing.T, code int) []byte {
	t.Helper()
	err := p.cmd.Wait()
	raw := p.output()
	if p.cmd.ProcessState.ExitCode() != code {
		t.Fatalf("teuet exited with %v, expected %d\n%s", err, code, tail(raw, 6000))
	}
	return raw
}

func (p doProcess) created(t *testing.T) domain.Dossier {
	t.Helper()
	var raw []byte
	(&cliFixture{t: t, watcherLog: p.log}).poll("the created item", func() bool {
		raw = p.output()
		return bytes.Contains(raw, []byte(`"event":"created"`)) && bytes.HasSuffix(raw, []byte("\n"))
	})
	for line := range bytes.SplitSeq(raw, []byte("\n")) {
		if bytes.Contains(line, []byte(`"event":"created"`)) {
			return doEventItem(t, line, "created")
		}
	}
	t.Fatal("missing created event")
	return domain.Dossier{}
}

func (f doFixture) gated(t *testing.T) (doFixture, string) {
	t.Helper()
	gate := t.TempDir()
	f.env = append(slices.Clone(f.env), "TEUET_FAKE_DO_GATE="+gate)
	return f, gate
}

func doGate(t *testing.T, gate string, id domain.ID, action string) {
	t.Helper()
	path := filepath.Join(gate, string(id)+"."+action)
	if action == "release" {
		check(t, os.WriteFile(path, nil, 0o600))
		return
	}
	(&cliFixture{t: t}).poll("worker entering its worktree", func() bool {
		_, err := os.Stat(path)
		return err == nil
	})
}

type doView struct {
	domain.DossierView
	Runs []struct {
		domain.Run
		Tokens domain.Reading[int64]   `json:"tokens"`
		Cost   domain.Reading[float64] `json:"cost"`
	} `json:"runs"`
}

func (f doFixture) view(t *testing.T, g gitRepo, id domain.ID) doView {
	t.Helper()
	return decodeJSON[doView](t, f.run(t, g, "dossier", "show", string(id)))
}

func (v doView) placedWorkers() []domain.Run {
	var workers []domain.Run
	for _, run := range v.Runs {
		if run.Role == domain.RunWorker && run.LeasedAt != nil {
			workers = append(workers, run.Run)
		}
	}
	return workers
}

func (f doFixture) checkWorkerModel(t *testing.T, g gitRepo, item domain.ID, node domain.ID) {
	t.Helper()
	workers := f.view(t, g, item).placedWorkers()
	if len(workers) == 0 {
		t.Fatalf("item %s has no leased worker", item)
	}
	for _, run := range workers {
		model := ""
		if run.Model != nil {
			model = *run.Model
		}
		if run.NodeID != node || run.Runtime != "codex" || model != "fake-mid" {
			t.Fatalf("worker %s ran on %s %s/%q, want %s codex/fake-mid", run.ID, run.NodeID, run.Runtime, model, node)
		}
	}
}

func TestDoPlacedWorkers(t *testing.T) {
	t.Parallel()
	view := decodeJSON[doView](t, []byte(`{"runs":[
		{"id":"cancelled","role":"worker","outcome":"cancelled"},
		{"id":"first","role":"worker","leased_at":"2025-01-01T00:00:00Z"},
		{"id":"second","role":"worker","leased_at":"2025-01-01T00:01:00Z"},
		{"id":"review","role":"reviewer","leased_at":"2025-01-01T00:02:00Z"}
	]}`))
	workers := view.placedWorkers()
	if len(workers) != 2 || workers[0].ID != "first" || workers[1].ID != "second" {
		t.Fatalf("placed workers = %+v, want first and second", workers)
	}
}

func (f doFixture) watcher(t *testing.T) *cliFixture {
	t.Helper()
	homes, err := filepath.Glob(filepath.Join(f.home, ".teuet", "projects", "*", "ledger.sqlite"))
	check(t, err)
	equal(t, "one project space", len(homes), 1)
	p := &cliFixture{t: t, home: filepath.Dir(homes[0]), bin: f.bin}
	p.start("50ms")
	return p
}

func (f doFixture) keyResult(t *testing.T, g gitRepo) domain.ID {
	t.Helper()
	o := decodeID(t, f.run(t, g, "objective", "add", "--title", "Finish the delivery"))
	return decodeID(t, f.run(t, g, "kr", "add", "--objective", string(o), "--title", "Write the change"))
}

func TestDoInterruptAndTerminalClose(t *testing.T) {
	t.Parallel()
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGHUP} {
		t.Run(sig.String(), func(t *testing.T) {
			t.Parallel()
			g := newGitRepo(t)
			g.commit("base")
			f := newDoFixture(t)
			f, gate := f.gated(t)
			if sig == syscall.SIGHUP {
				ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
				defer cancel()
				r, w, err := os.Pipe()
				check(t, err)
				defer r.Close()
				cmd := f.command(ctx, g, "do", "Write a delivery")
				cmd.Stdout, cmd.Stderr = w, w
				check(t, cmd.Start())
				defer func() { cancel(); _ = cmd.Wait() }()
				check(t, w.Close())
				lines := bufio.NewScanner(r)
				for lines.Scan() && !bytes.Contains(lines.Bytes(), []byte(`"event":"created"`)) {
				}
				check(t, lines.Err())
				item := doEventItem(t, lines.Bytes(), "created")
				doGate(t, gate, item.ID, "worker")
				check(t, cmd.Process.Signal(sig))
				check(t, r.Close())
				doGate(t, gate, item.ID, "release")
				check(t, cmd.Wait())
				equal(t, "closed with terminal and pipe gone", f.view(t, g, item.ID).Dossier.State, domain.DossierConfirmed)
				return
			}
			p := f.start(t, g, "do", "Write a delivery")
			item := p.created(t)
			doGate(t, gate, item.ID, "worker")
			check(t, p.cmd.Process.Signal(sig))

			p.wait(t, 1)
			before := f.view(t, g, item.ID)
			equal(t, "interrupted item stays in progress", before.Dossier.State, domain.DossierRunning)
			if before.Dossier.Delivery != nil {
				t.Fatal("interruption recorded a delivery")
			}
			var stopped domain.Run
			for _, run := range before.Runs {
				if run.Role == domain.RunWorker && run.Outcome != nil {
					stopped = run.Run
				}
			}
			if stopped.SessionID == "" || stopped.WorktreePath == "" || stopped.Outcome == nil || *stopped.Outcome != domain.RunCancelled {
				t.Fatalf("missing interrupted receipt: %+v", stopped)
			}
			raw, err := os.ReadFile(filepath.Join(stopped.WorktreePath, "progress.txt"))
			check(t, err)
			equal(t, "unfinished change kept", string(raw), "retained\n")

			watcher := f.watcher(t)
			client, err := api.NewClient(api.ClientConfig{UnixSocket: filepath.Join(watcher.home, "watch.sock")})
			check(t, err)
			kr := f.keyResult(t, g)
			check(t, os.Remove(filepath.Join(gate, string(item.ID)+".worker")))
			resumed := f.start(t, g, "do", "--continue")
			doGate(t, gate, item.ID, "worker")
			active, err := client.DossierView(t.Context(), item.ID)
			check(t, err)
			var held domain.Run
			for _, run := range active.Runs {
				if run.Role == domain.RunWorker && run.Outcome == nil && run.LeaseEpoch > 0 {
					held = run
				}
			}
			if held.ID == "" {
				t.Fatal("resumed worker has no active lease")
			}
			equal(t, "active session", held.SessionID, stopped.SessionID)
			if len(active.ArtifactLinks) == 0 {
				t.Fatal("resumed item has no recorded evidence")
			}
			for _, destination := range []domain.ID{kr, domain.UnfiledKR} {
				arg := string(destination)
				if destination == domain.UnfiledKR {
					arg = "none"
				}
				f.run(t, g, "dossier", "move", string(item.ID), "--kr", arg)
				moved, err := client.DossierView(t.Context(), item.ID)
				check(t, err)
				equal(t, "moved running item", moved.Dossier.KRID, destination)
				// Scheduled audits can update their runs while the worker is held at the gate.
				label := fmt.Sprintf("move to %s, held worker %s", destination, held.ID)
				i := slices.IndexFunc(moved.Runs, func(run domain.Run) bool { return run.ID == held.ID })
				if i < 0 {
					t.Fatalf("%s: run is missing", label)
				}
				run := moved.Runs[i]
				equal(t, label+" role", run.Role, held.Role)
				equal(t, label+" lease epoch", run.LeaseEpoch, held.LeaseEpoch)
				equal(t, label+" session", run.SessionID, held.SessionID)
				equal(t, label+" worktree", run.WorktreePath, held.WorktreePath)
				if run.Outcome != nil {
					t.Fatalf("%s: outcome changed from pending to %s", label, *run.Outcome)
				}
				if !reflect.DeepEqual(active.ArtifactLinks, moved.ArtifactLinks) ||
					!reflect.DeepEqual(active.Artifacts, moved.Artifacts) {
					t.Fatal("move altered recorded evidence")
				}
			}
			check(t, resumed.cmd.Process.Signal(sig))
			resumed.wait(t, 1)
			doGate(t, gate, item.ID, "release")
			equal(t, "resumed item closed", doEventItem(t, f.run(t, g, "do", "--continue"), "result").ID, item.ID)
			after := f.view(t, g, item.ID)
			for _, run := range after.Runs {
				if run.Role == domain.RunWorker && run.Outcome != nil && *run.Outcome == domain.RunSucceeded {
					equal(t, "completed session", run.SessionID, stopped.SessionID)
					equal(t, "completed in retained worktree", run.WorktreePath, stopped.WorktreePath)
					return
				}
			}
			t.Fatal("no completed worker")
		})
	}
}

func TestDoTakeover(t *testing.T) {
	t.Parallel()
	g := newGitRepo(t)
	g.commit("base")
	f, gate := newDoFixture(t).gated(t)
	blocked := doEventItem(t, f.run(t, g, "do", "--detach", "--capability", "unavailable", "Hold the second item"), "created")
	first := f.start(t, g, "do", "Write the first delivery")
	a := first.created(t)
	doGate(t, gate, a.ID, "worker")
	second := f.start(t, g, "do", "--depends-on", string(blocked.ID), "Write the second delivery")
	b := second.created(t)
	doGate(t, gate, a.ID, "release")
	equal(t, "first item closed", doEventItem(t, first.wait(t, 0), "result").ID, a.ID)
	homes, err := filepath.Glob(filepath.Join(f.home, ".teuet", "projects", "*", "watch.sock"))
	check(t, err)
	if len(homes) == 0 {
		dirs, err := filepath.Glob(filepath.Join(f.home, ".teuet", "projects", "*", "ledger.sqlite"))
		check(t, err)
		equal(t, "one space after takeover", len(dirs), 1)
		homes = []string{filepath.Join(filepath.Dir(dirs[0]), "watch.sock")}
	}
	client, err := api.NewClient(api.ClientConfig{UnixSocket: homes[0]})
	check(t, err)
	(&cliFixture{t: t, watcherLog: second.log}).poll("second command serving the ledger", func() bool {
		_, err := client.Me(t.Context())
		return err == nil
	})
	equal(t, "second stays open after first exits", f.view(t, g, b.ID).Dossier.State, domain.DossierOpen)
	f.run(t, g, "order", string(b.ID), "--after", "none")
	doGate(t, gate, b.ID, "release")
	equal(t, "second item closed", doEventItem(t, second.wait(t, 0), "result").ID, b.ID)
}

func TestDoOptionsAndWorktree(t *testing.T) {
	t.Parallel()
	g := newGitRepo(t)
	g.commit("base")
	f := newDoFixture(t)
	base := doEventItem(t, f.run(t, g, "do", "--detach", "Establish the project space"), "created")
	f.watcher(t).run("node", "register", "--id", "builder", "--repo", string(base.RepoTargets[0].RepoID), "--runtime", "codex")
	kr := f.keyResult(t, g)
	linked := gitRepo{t: t, root: filepath.Join(t.TempDir(), "bob")}
	g.run("worktree", "add", "--detach", linked.root, "HEAD")
	repoTarget := fmt.Sprintf(`{"repo_id":%q,"paths_hint":["delivery.txt"]}`, base.RepoTargets[0].RepoID)
	args := []string{"--goal", "Write a filed delivery", "--title", "Write delivery", "--kr", string(kr),
		"--depends-on", string(base.ID), "--repo-target", repoTarget, "--check", "test -f delivery.txt",
		"--check", `{"id":"read","kind":"human","spec":"alice reads the file","required":true}`,
		"--complexity", "M", "--task-type", "implementation", "--tag", "sample", "--capability", "codex",
		"--min-model-tier", "mid", "--owner", "alice", "--due", "2030-01-03", "--tokens-cap", "2000",
		"--wall-cap", "15m", "--cost-cap", "1", "--priority", "4"}
	started := doEventItem(t, f.run(t, linked, append([]string{"do", "--detach"}, args...)...), "created")
	equal(t, "do files into the selected key result", started.KRID, kr)
	equal(t, "both worktrees use the same repository and space", started.RepoTargets[0].RepoID, base.RepoTargets[0].RepoID)
	b := f.view(t, linked, started.ID).Dossier
	checks := b.Intent.Acceptance
	if len(checks) != 3 || checks[2].Kind != domain.CheckReview || !checks[2].Required || !b.RepoTargets[0].PreserveDirtyCheckout {
		t.Fatalf("missing do defaults: %+v, %+v", checks, b.RepoTargets)
	}
	equal(t, "title", b.Intent.Title, "Write delivery")
	equal(t, "owner", b.Owner, domain.ID("alice"))
	equal(t, "task type", b.TaskType, "implementation")
	if b.ComplexityTier == nil || *b.ComplexityTier != domain.ComplexityM ||
		b.MinModelTier == nil || *b.MinModelTier != domain.TierMid ||
		b.Priority == nil || *b.Priority != 4 ||
		b.Deadline == nil || b.Deadline.DueOn != "2030-01-03" ||
		!reflect.DeepEqual(b.DependsOn, []domain.ID{base.ID}) ||
		!reflect.DeepEqual(b.Tags, []string{"sample", domain.TagDetached}) ||
		!reflect.DeepEqual(b.RequiredCapabilities, []string{"codex"}) ||
		b.Budget.TokensCap == nil || *b.Budget.TokensCap != 2000 ||
		b.Budget.WallCap == nil || *b.Budget.WallCap != 15*time.Minute ||
		b.Budget.CostCap == nil || *b.Budget.CostCap != 1 {
		t.Fatalf("unexpected item options: %+v", b)
	}
	for runtime, entry := range map[string]string{"codex": "prefer:codex", "codex/gpt-99": "codex/gpt-99"} {
		item := doEventItem(t, f.run(t, g, "do", "--detach", "--runtime", runtime, "Run on "+runtime), "created")
		equal(t, "routing of --runtime "+runtime, strings.Join(item.RequiredCapabilities, ","), entry)
	}
}

func TestDoWaitsForOtherVendor(t *testing.T) {
	t.Parallel()
	g := newGitRepo(t)
	g.commit("base")
	f := newDoFixture(t)
	f.run(t, g, "do", "Land with one vendor")
	f.watcher(t)
	f.run(t, g, "autonomy", "set", "--other-vendor-wait", "-1")
	raw := f.start(t, g, "do", "Wait at review").wait(t, 1)
	setting := bytes.Index(raw, []byte("autonomy set --other-vendor-wait -1"))
	if setting < 0 || setting > bytes.Index(raw, []byte(`"event":"created"`)) ||
		!bytes.Contains(raw, []byte("waiting for another vendor")) {
		t.Fatalf("missing review wait policy or result: %s", raw)
	}
	item := doEventItem(t, raw, "result")
	equal(t, "remains at review", item.State, domain.DossierDelivered)
}

func doOnlineInstance(t *testing.T, p *cliFixture, client *api.Client, id domain.ID, previous string) string {
	t.Helper()
	var instance string
	p.poll("background service heartbeat", func() bool {
		view, err := client.Now(t.Context())
		if err != nil || view.Nodes.Value == nil {
			return false
		}
		for _, node := range *view.Nodes.Value {
			if node.ID == id && node.Healthy {
				instance = node.Instance
				return instance != "" && instance != previous
			}
		}
		return false
	})
	return instance
}

func TestDoLocalBackgroundService(t *testing.T) {
	t.Parallel()
	g := newGitRepo(t)
	g.commit("base")
	f := newDoFixture(t)
	raw := f.run(t, g, "do", "--detach", "Queue a delivery before a machine is online")
	item := doEventItem(t, raw, "created")
	if !bytes.Contains(raw, []byte("starts when a machine can take it")) {
		t.Fatalf("missing offline message: %s", raw)
	}
	p := f.watcher(t)
	const nodeID = "this-machine"
	repo := item.RepoTargets[0].RepoID
	p.run("node", "register", "--id", nodeID, "--repo", string(repo), "--runtime", "codex")
	node := p.startNode(nodeID, "codex", "alice-pool", fixtureModels(domain.TierMid), f.env, repo, g)
	p.watcherLog = node.logPath
	client, err := api.NewClient(api.ClientConfig{UnixSocket: filepath.Join(p.home, "watch.sock")})
	check(t, err)
	instance := doOnlineInstance(t, p, client, nodeID, "")
	p.poll("detached item to close by itself", func() bool {
		d, err := client.DossierView(t.Context(), item.ID)
		return err == nil && d.Dossier.State == domain.DossierConfirmed
	})
	followed := doEventItem(t, f.run(t, g, "do", "Follow the background service"), "result")
	view := f.view(t, g, followed.ID)
	for _, run := range view.Runs {
		if run.Role == domain.RunWorker || run.LeasedAt != nil { // closing cancels an audit nobody took yet
			equal(t, "work belongs to the background service", run.NodeID, domain.ID(nodeID))
		}
	}
	equal(t, "same background instance", doOnlineInstance(t, p, client, nodeID, ""), instance)
}

func TestDoJoinedBackgroundServiceAndRemoteFollow(t *testing.T) {
	t.Parallel()
	g := newGitRepo(t)
	g.commit("base")
	server := newArtifactServer(t)
	fleet := newM2FleetWithConfig(t, t.TempDir(), kernel.Config{CAS: server.objects})
	repo := fleet.registerRepo(g)
	const invite, token = "fixture-do-invite", "fixture-do-operator"
	const nodeID domain.ID = "bob"
	inviteToken := issueTeamToken(t, fleet.l0, owner, "alice", invite, domain.TokenScope{InviteOnly: true})
	issueTeamToken(t, fleet.l0, owner, owner.ID, token, domain.TokenScope{})
	server.serve(t, fleet.l0, fleet.clock)
	client := teamClient(t, server.Server, token)
	f := newDoFixture(t)
	runtime := fakeRuntimeJSON(t, "codex", "bob-pool", fixtureModels(domain.TierMid))
	joinRaw := f.run(t, g, "join", server.URL, "--no-service", "--bind-l3", "--token-file", writeJoinInput(t, invite),
		"--member", "alice", "--node", string(nodeID), "--runtime", runtime, "--repo", string(repo.ID)+"="+g.root)
	profiles, err := filepath.Glob(filepath.Join(f.home, ".teuet", "projects", "*", "remote.json"))
	check(t, err)
	equal(t, "one joined project space", len(profiles), 1)
	joinedHome := filepath.Dir(profiles[0])

	gated, gate := f.gated(t)
	p := gated.start(t, g, "do", "Interrupt joined foreground work")
	item := p.created(t)
	(&cliFixture{t: t, watcherLog: p.log}).poll("the joined worker entering its worktree", func() bool {
		fleet.sweep()
		_, err := os.Stat(filepath.Join(gate, string(item.ID)+".worker"))
		return err == nil
	})
	check(t, p.cmd.Process.Signal(syscall.SIGINT))
	p.wait(t, 1)
	before, err := client.DossierView(t.Context(), item.ID)
	check(t, err)
	var stopped domain.Run
	for _, run := range before.Runs {
		if run.Role == domain.RunWorker && run.Outcome != nil {
			stopped = run
		}
	}
	if stopped.SessionID == "" || stopped.Outcome == nil {
		t.Fatalf("missing joined interruption receipt: %+v", stopped)
	}
	resumed := f.start(t, g, "do", "--continue")
	poll := &cliFixture{t: t, home: joinedHome, bin: f.bin, watcherLog: resumed.log}
	poll.poll("joined item to close after immediate resume", func() bool {
		fleet.sweep()
		d, err := client.DossierView(t.Context(), item.ID)
		return err == nil && d.Dossier.State == domain.DossierConfirmed
	})
	resumed.wait(t, 0)
	after, err := client.DossierView(t.Context(), item.ID)
	check(t, err)
	for _, run := range after.Runs {
		if run.Role == domain.RunWorker {
			equal(t, "joined worker retains its session", run.SessionID, stopped.SessionID)
		}
	}

	view, err := client.Now(t.Context())
	check(t, err)
	var previous string
	if view.Nodes.Value != nil {
		for _, node := range *view.Nodes.Value {
			if node.ID == nodeID {
				equal(t, "stopped foreground worker is offline", node.Healthy, false)
				previous = node.Instance
			}
		}
	}
	if previous == "" {
		t.Fatalf("missing stopped foreground worker instance for %s", nodeID)
	}
	background := poll.startProcess("joined-service", f.env, "node", "run", "--heartbeat-interval", "100ms", "--poll-interval", "50ms")
	poll.watcherLog = background.logPath
	instance := doOnlineInstance(t, poll, client, nodeID, previous)
	joined := decodeJSON[kernel.JoinResult](t, joinRaw)
	credentials := assertJoinedCredentials(t, fleet, poll, joinRaw, joined, inviteToken)
	remote := newDoFixture(t)
	tokenPath := writeJoinInput(t, credentials[domain.PrincipalHuman])
	for _, follower := range []doProcess{
		f.start(t, g, "do", "Follow the joined background service"),
		remote.start(t, g, "--server", server.URL, "--token-file", tokenPath, "do", "Follow work from another machine"),
	} {
		item := follower.created(t)
		poll.poll("background service to close followed work", func() bool {
			fleet.sweep()
			d, err := client.DossierView(t.Context(), item.ID)
			return err == nil && d.Dossier.State == domain.DossierConfirmed
		})
		follower.wait(t, 0)
		view, err := client.DossierView(t.Context(), item.ID)
		check(t, err)
		for _, run := range view.Runs {
			if run.Role == domain.RunWorker || run.LeasedAt != nil { // closing cancels an audit nobody took yet
				equal(t, "runs stay on the background machine", run.NodeID, nodeID)
			}
		}
		equal(t, "joined background instance stays in charge", doOnlineInstance(t, poll, client, nodeID, ""), instance)
	}
	if _, err := os.Stat(filepath.Join(remote.home, ".teuet", "node-state")); !os.IsNotExist(err) {
		t.Fatalf("remote follower started a worker: %v", err)
	}
}

// The first command on a machine may name a model: its installed runtime is known in time.
func TestDoNamesModelOnFreshCheckout(t *testing.T) {
	t.Parallel()
	g := newGitRepo(t)
	g.commit("base")
	f := newDoFixture(t)
	if out := f.start(t, g, "do", "--runtime", "bogus/gpt-99", "Name an unknown runtime").wait(t, 1); !bytes.Contains(out, []byte(`unknown runtime \"bogus\" (available runtimes: codex)`)) &&
		!bytes.Contains(out, []byte(`unknown runtime "bogus" (available runtimes: codex)`)) {
		t.Fatalf("unknown runtime answer: %s", out)
	}
	item := doEventItem(t, f.run(t, g, "do", "--runtime", "codex/fake-mid", "Write the delivery file"), "result")
	equal(t, "closed", item.State, domain.DossierConfirmed)
	f.checkWorkerModel(t, g, item.ID, "this-machine")
}

// A worker that serves the repository without the named runtime does not hide the installed one.
func TestDoNamesModelBesideWorkerWithoutItsRuntime(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		worker, serves domain.ID
		sameHome       bool
	}{
		"worker of this home":       {"builder", "builder", true},
		"service of this machine":   {"this-machine", "this-machine", true},
		"worker of another machine": {"builder", "this-machine", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newGitRepo(t)
			g.commit("base")
			f := newDoFixture(t)
			repo := doEventItem(t, f.run(t, g, "do", "--detach", "--capability", "unavailable", "Establish the project space"), "created").RepoTargets[0].RepoID
			p := f.watcher(t)
			p.run("node", "register", "--id", string(tc.worker), "--repo", string(repo), "--runtime", "agy")
			config := api.ClientConfig{UnixSocket: filepath.Join(p.home, "watch.sock")}
			if tc.sameHome {
				client, err := api.NewClient(config)
				check(t, err)
				p.watcherLog = p.startNode(string(tc.worker), "agy", "alice-pool", fixtureModels(domain.TierMid), f.env, repo, g).logPath
				doOnlineInstance(t, p, client, tc.worker, "")
			} else {
				token, err := os.ReadFile(filepath.Join(p.home, "nodes", string(tc.worker)+".token"))
				check(t, err)
				config.Token = strings.TrimSpace(string(token))
				client, err := api.NewClient(config)
				check(t, err)
				_, err = client.Heartbeat(t.Context(), kernel.HeartbeatRequest{NodeID: tc.worker, Runtimes: []string{"agy"}, Instance: "alice"})
				check(t, err)
			}
			if out := f.start(t, g, "do", "--runtime", "bogus/gpt-99", "Name an unknown runtime").wait(t, 1); !bytes.Contains(out, []byte("(available runtimes: agy)")) {
				t.Fatalf("unknown runtime answer: %s", out)
			}
			item := doEventItem(t, f.run(t, g, "do", "--runtime", "codex/fake-mid", "Write the delivery file"), "result")
			equal(t, "closed", item.State, domain.DossierConfirmed)
			f.checkWorkerModel(t, g, item.ID, tc.serves)
		})
	}
}

func TestDoNamesModelOfRuntimeInstalledAfterJoining(t *testing.T) {
	t.Parallel()
	g := newGitRepo(t)
	g.commit("base")
	server := newArtifactServer(t)
	fleet := newM2FleetWithConfig(t, t.TempDir(), kernel.Config{CAS: server.objects})
	repo := fleet.registerRepo(g)
	const invite = "fixture-do-invite"
	issueTeamToken(t, fleet.l0, owner, "alice", invite, domain.TokenScope{InviteOnly: true})
	server.serve(t, fleet.l0, fleet.clock)
	f := newDoFixture(t)
	f.run(t, g, "join", server.URL, "--no-service", "--bind-l3", "--token-file", writeJoinInput(t, invite), "--member", "alice", "--node", "bob",
		"--runtime", fakeRuntimeJSON(t, "codex", "bob-pool", fixtureModels(domain.TierMid)), "--repo", string(repo.ID)+"="+g.root)
	commands := filepath.Join(f.home, "bin")
	check(t, os.Symlink(fakeBinary(t), filepath.Join(commands, "teuet-runtime-agy")))
	check(t, os.Symlink("/bin/true", filepath.Join(commands, "agy")))
	// A machine of another member that serves only that member does not count.
	fleet.registerRuntime("other-machine", "agy", repo.ID)
	fleet.heartbeat("other-machine", nil)
	p := f.start(t, g, "do", "--runtime", "agy/fake-mid", "Write the delivery file")
	item := p.created(t)
	var worker domain.Run
	(&cliFixture{t: t, watcherLog: p.log}).poll("a worker run", func() bool {
		fleet.sweep()
		view, err := fleet.l0.DossierView(t.Context(), item.ID)
		check(t, err)
		for _, run := range view.Runs {
			if run.Role == domain.RunWorker && run.LeasedAt != nil {
				worker = run
			}
		}
		return worker.ID != ""
	})
	if worker.NodeID != "bob" || worker.Runtime != "agy" || worker.Model == nil || *worker.Model != "fake-mid" {
		t.Fatalf("worker ran on %s %s/%v, want bob agy/fake-mid", worker.NodeID, worker.Runtime, worker.Model)
	}
}

func TestDoRefusesUnknownRuntimeWithNothingInstalled(t *testing.T) {
	t.Parallel()
	g := newGitRepo(t)
	g.commit("base")
	f := newDoFixture(t)
	check(t, os.Remove(filepath.Join(f.home, "bin", "codex")))
	f.env = append(f.env, "PATH="+filepath.Join(f.home, "bin")+":/usr/bin:/bin")
	refused := func(names string) {
		t.Helper()
		if out := f.start(t, g, "do", "--runtime", "bogus/gpt-99", "Name an unknown runtime").wait(t, 1); !bytes.Contains(out, []byte(`unknown runtime "bogus" (`+names+`)`)) {
			t.Fatalf("unknown runtime answer: %s", out)
		}
	}
	refused("no runtime is registered yet")
	repo := doEventItem(t, f.run(t, g, "do", "--detach", "--capability", "unavailable", "Establish the project space"), "created").RepoTargets[0].RepoID
	f.watcher(t).run("node", "register", "--id", "builder", "--repo", string(repo), "--runtime", "agy")
	refused("available runtimes: agy")
}

func TestDoAndStatusExplainWindowsOnlyRepository(t *testing.T) {
	t.Parallel()
	g := newGitRepo(t)
	g.commit("base")
	f := newDoFixture(t)
	first := doEventItem(t, f.run(t, g, "do", "--detach", "--capability", "windows", "Set up the repository"), "created")
	p := f.watcher(t)
	p.run("node", "register", "--id", "builder", "--repo", string(first.RepoTargets[0].RepoID), "--capability", "windows")
	out := f.run(t, g, "do", "--detach", "Update the repository")
	item := doEventItem(t, out, "created")
	command := "teuet route " + string(item.ID) + " -- windows"
	reason := "Only Windows nodes have this repository"
	for surface, output := range map[string][]byte{"do": out, "status": p.run("status", "--text")} {
		if bytes.Count(output, []byte(reason)) != 1 || !bytes.Contains(output, []byte(command)) {
			t.Errorf("%s should explain the wait and show the steer command once: %s", surface, output)
		}
	}
	p.run(strings.Fields(strings.TrimPrefix(command, "teuet "))...)
	if status := p.run("status", "--text"); bytes.Contains(status, []byte(reason)) {
		t.Errorf("status still asks for the capability after the route change: %s", status)
	}
}
