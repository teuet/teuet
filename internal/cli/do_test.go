package cli

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
)

func TestDoMatchesWildcardRepos(t *testing.T) {
	nodes := []domain.NodeStatus{{ID: "worker", Healthy: true, Runtimes: []string{"fake"}, Repos: []domain.ID{"*"}}}
	view := domain.NowView{Nodes: domain.Measured(nodes, nodes[0].RegisteredAt)}
	if !doOnline(view, "", "repo-1", "", "", "fake", false) {
		t.Fatal("do missed a worker serving every repository")
	}
	nodes[0].Repos = []domain.ID{"repo-2"}
	if doOnline(view, "", "repo-1", "", "", "fake", false) {
		t.Fatal("do matched a worker serving only another repository")
	}
}

func TestDoProgressNamesWaitOnce(t *testing.T) {
	view := domain.DossierView{
		Dossier: domain.Dossier{State: domain.DossierRunning},
		Wait:    &domain.DossierWait{WaitingOn: domain.WaitNode, Detail: &domain.WaitDetail{}},
	}
	for _, token := range []string{"machine capacity", "waiting for machine capacity", "waiting for waiting for machine capacity"} {
		view.Wait.Detail.Token = token
		if got := doProgress(view); !strings.HasSuffix(got, " · waits for machine capacity") {
			t.Errorf("progress for %q = %q", token, got)
		}
	}
}

func TestDoPriorityFlag(t *testing.T) {
	for _, tc := range []struct{ value, want string }{
		{"", ""},
		{"0", "0"},
		{"-1", "-1"},
		{"0x2", "2"},
	} {
		t.Run(tc.value, func(t *testing.T) {
			p := newOperatorOptions("do")
			_, validate, create := createItemOptions(p)
			args := []string{"--goal", "Add a file"}
			if tc.value != "" {
				args = append(args, "--priority", tc.value)
			}
			if err := p.parse(args); err != nil {
				t.Fatal(err)
			}
			if err := validate(); err != nil {
				t.Fatal(err)
			}
			l0 := new(routes)
			if _, err := create(t.Context(), &operator{l0: l0, actor: testActor}, ""); err != nil {
				t.Fatal(err)
			}
			body, err := json.Marshal(l0.invoked[2].(domain.DossierDraft))
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(body, &fields); err != nil {
				t.Fatal(err)
			}
			if string(fields["priority"]) != tc.want {
				t.Fatalf("unexpected priority in %s", body)
			}
		})
	}
}

// L0 adds the check of a rule, so it must not take the place of the default check.
func TestDoChecksKeepTheDefaultBesideACheckOfARule(t *testing.T) {
	rule := domain.ID("rule-1")
	found := domain.VerifierScript{ID: "found", Spec: "grep -q x", RuleID: &rule}
	team := domain.VerifierScript{ID: "team", Spec: "true"}
	for _, tc := range []struct {
		scripts []domain.VerifierScript
		want    []domain.ID
	}{
		{[]domain.VerifierScript{found}, []domain.ID{"delivery-review"}},
		{[]domain.VerifierScript{team, found}, []domain.ID{"team"}},
	} {
		got := mapList(doChecks(t.Context(), t.TempDir(), "", nil, tc.scripts), func(c domain.Check) domain.ID { return c.ID })
		if !slices.Equal(got, tc.want) {
			t.Errorf("checks = %v, want %v", got, tc.want)
		}
	}
}

// Without a commit no run could start, so do says so before it creates an item or protects a branch.
func TestDoAsksForAFirstCommit(t *testing.T) {
	root, home := t.TempDir(), filepath.Join(t.TempDir(), "home")
	if out, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	t.Chdir(root)
	var stdout, stderr bytes.Buffer
	code := Run(t.Context(), []string{"--home", home, "do", "Add a file"}, nil, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "Make a first commit") {
		t.Fatalf("code %d, stdout %q, stderr %q", code, &stdout, &stderr)
	}
	if hooks, _ := filepath.Glob(filepath.Join(root, ".git", "hooks", "reference-transaction")); len(hooks) != 0 {
		t.Fatal("the branches are protected before the first commit")
	}
}

func TestDoOutsideACheckoutSaysWhereToStart(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TEUET_HOME", "")
	t.Chdir(t.TempDir())
	var stdout, stderr bytes.Buffer
	if code := Run(t.Context(), []string{"do", "Add a file"}, nil, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "inside a Git checkout") {
		t.Fatalf("code %d, stderr %q", code, &stderr)
	}
}

func TestDoOnlineMatchesWindowsCapability(t *testing.T) {
	node := domain.NodeStatus{ID: "builder", Healthy: true, Runtimes: []string{"fake"}, Capabilities: []string{"windows"}}
	view := domain.NowView{Nodes: domain.Measured([]domain.NodeStatus{node}, testTime)}
	if doOnline(view, "", "", "", "", "", false) || !doOnline(view, "", "", "", "", "", true) {
		t.Fatal("only a Windows item should see the Windows worker as ready")
	}
}

func TestDoAndSteerExplainRoutingBlocks(t *testing.T) {
	ctx, home := t.Context(), t.TempDir()
	db, err := store.OpenSQLite(ctx, filepath.Join(home, "ledger.db"))
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(err)
	t.Cleanup(func() { _ = db.Close() })
	svc := kernel.New(db, fixedClock{}, localIDs{}, kernel.Config{}, nil, nil)
	const token = "fixture-human"
	_, err = svc.IssueToken(ctx, testActor, kernel.IssueTokenRequest{Principal: testActor, Owner: testActor.ID, TokenHash: api.TokenHash(token)})
	check(err)
	node, err := svc.RegisterNode(ctx, testActor, kernel.RegisterNodeRequest{
		TokenHash: api.TokenHash("fixture-node"), Runtimes: []string{"alpha"},
	})
	check(err)
	_, err = svc.ReportProbe(ctx, domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}, kernel.ReportProbeRequest{
		PoolID: "alpha-pool", NodeID: node.ID, Runtime: "alpha", Models: []string{"model-a"}, OK: true,
	})
	check(err)
	server, err := api.NewServer(api.Config{Service: svc})
	check(err)
	ts := httptest.NewServer(server.Handler(api.TransportHTTP))
	t.Cleanup(ts.Close)
	file := filepath.Join(home, "human.token")
	check(writePrivateLine(file, token))

	run := func(args ...string) string {
		t.Helper()
		var out, stderr bytes.Buffer
		flags := []string{"--home", home, "--server", ts.URL, "--token-file", file}
		if code := Run(ctx, append(flags, args...), nil, &out, &stderr); code != 0 {
			t.Fatalf("%v exit %d: %s", args, code, stderr.String())
		}
		return out.String()
	}
	assertContains := func(out string, fragments ...string) {
		t.Helper()
		for _, fragment := range fragments {
			if !strings.Contains(out, fragment) {
				t.Fatalf("missing %q in %s", fragment, out)
			}
		}
	}
	out := run("do", "--detach", "--no-repo", "--capability", "alpha/unlisted", "--capability", "not:alpha/model-a", "Write a report")
	assertContains(out, "created", "candidate to review", "not:alpha/model-a", "--capability none")
	assertContains(out, "candidate to write", "no node lists alpha/unlisted", "runtime config", "teuet route")
	now, err := svc.Now(ctx, testActor.ID)
	check(err)
	index := slices.IndexFunc(now.Status, func(line domain.StatusLine) bool { return line.DossierID != "" })
	if index < 0 {
		t.Fatalf("expected a filed item, got %+v", now.Status)
	}
	item := now.Status[index].DossierID
	id := string(item)
	wait := now.Status[index].Reason
	assertContains(wait, "no node lists alpha/unlisted", "not:alpha/model-a")
	assertContains(run("status"), wait)
	assertContains(run("show", id), wait)
	assertContains(run("route", id, "not:alpha"), "applied", "candidate to write", "not:alpha", string(node.ID))
	now, err = svc.Now(ctx, testActor.ID)
	check(err)
	index = slices.IndexFunc(now.Status, func(line domain.StatusLine) bool { return line.DossierID == item })
	if index < 0 {
		t.Fatalf("missing item after steer: %+v", now.Status)
	}
	reason := now.Status[index].Reason
	assertContains(reason, "candidate to write", "not:alpha", string(node.ID))
	assertContains(run("status"), reason)
	assertContains(run("show", id), reason)

	run("steer", id, "--scope", "goal_acceptance", "--capability", "none")
	out = run("steer", id, "--scope", "goal_acceptance", "--capability", "not:alpha/model-a")
	assertContains(out, "applied", "candidate to review", "not:alpha/model-a", "--capability none")
}

func TestCheckFlagRejectsRemovedReads(t *testing.T) {
	opts := newOptions("do")
	checks(opts)
	if err := opts.Parse([]string{"--check", `{"id":"compare","kind":"probe","spec":"cmp a b","required":true,"reads":"a"}`}); err == nil || !strings.Contains(err.Error(), "reads") {
		t.Fatalf("parse error = %v, want removed field rejected", err)
	}
	opts = newOptions("do")
	specs := checks(opts)
	if err := opts.Parse([]string{"--check", `{"id":"compare","kind":"probe","spec":"cmp a b","required":true,"final":true,"before_landing":true}`, "--check", "true"}); err != nil {
		t.Fatal(err)
	}
	if got := *specs; len(got) != 2 || !got[0].Final || !got[0].BeforeLanding || got[1].Final || got[1].BeforeLanding {
		t.Fatalf("checks = %+v, want a final comparison before landing and a plain command", got)
	}
}
