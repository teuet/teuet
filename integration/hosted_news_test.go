package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/testutil/testcmd"
	"github.com/teuet/teuet/internal/webui"
)

type hostedBriefFailure struct {
	kernel.Service
	fail      atomic.Bool
	heartbeat chan struct{}
}

func (s *hostedBriefFailure) Heartbeat(ctx context.Context, actor domain.Principal, req kernel.HeartbeatRequest) (kernel.HeartbeatResult, error) {
	result, err := s.Service.Heartbeat(ctx, actor, req)
	if err == nil && req.NodeID == "dave-node" && !req.Hosting {
		select {
		case s.heartbeat <- struct{}{}:
		default:
		}
	}
	return result, err
}

func (s *hostedBriefFailure) L3Brief(ctx context.Context, actor domain.Principal, member domain.ID) (domain.L3Brief, error) {
	if s.fail.Load() && member == "dave" {
		return domain.L3Brief{}, kernel.ErrForbidden
	}
	return s.Service.L3Brief(ctx, actor, member)
}

// TestHostedNewsRuntime keeps the pane open with an environment visible to ps
// on both Linux and macOS.
func TestHostedNewsRuntime(t *testing.T) {
	i := slices.Index(os.Args, "--")
	if i < 0 || len(os.Args) != i+3 {
		return
	}
	check(t, os.WriteFile(os.Args[i+1], nil, 0o600))
	time.Sleep(time.Hour)
}

// TestHostWithItsOwnHomeWaitsForItsMember joins twice, as docs/L3.md says: the environment
// selects one home, and only `--home` of the hosting process names the home of the hosted member.
func TestHostWithItsOwnHomeWaitsForItsMember(t *testing.T) {
	t.Parallel()
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not on PATH")
	}
	f := newM2FleetWithConfig(t, t.TempDir(), kernel.Config{})
	service := &hostedBriefFailure{Service: f.l0, heartbeat: make(chan struct{}, 1)}
	service.fail.Store(true)
	server := teamServer(t, api.Config{Service: service, Clock: f.clock, Outbox: f.db, WebUI: webui.Handler()})
	t.Cleanup(server.CloseClientConnections) // a wait of the killed host may still be open
	bin, err := buildTeuet()
	check(t, err)
	join := func(member domain.ID) *cliFixture {
		raw := "invite-" + string(member)
		issueTeamToken(t, f.l0, owner, member, raw, domain.TokenScope{InviteOnly: true})
		p := &cliFixture{t: t, bin: bin, home: filepath.Join(testutil.SocketDir(t), "home")}
		p.run("join", server.URL, "--no-service", "--token-file", writeJoinInput(t, raw), "--member", string(member),
			"--node", string(member)+"-node", "--runtime", fakeRuntimeJSON(t, m1Runtime, string(member)+"-pool", fixtureModels(domain.TierLow)))
		return p
	}
	other, host := join("carol"), join("dave")
	person := domain.Principal{ID: "dave", Kind: domain.PrincipalHuman}
	create := func(member domain.Principal, title string) domain.Dossier {
		t.Helper()
		d, err := f.l0.CreateDossier(t.Context(), member, domain.DossierDraft{
			Owner: member.ID, Intent: domain.IntentDraft{Goal: title},
		})
		check(t, err)
		return d
	}
	d := create(person, "Publish the release")
	late := create(person, "Finish the release checklist")
	audited := create(person, "Review the release scope")
	conflict := create(person, "Merge the release notes")
	carol := domain.Principal{ID: "carol", Kind: domain.PrincipalHuman}
	otherItem := create(carol, "Review the transfer")
	path := t.TempDir()
	check(t, os.Symlink(bin, filepath.Join(path, "teuet")))
	launched := filepath.Join(path, "launched")
	runtime, err := os.Executable()
	check(t, err)
	config := fmt.Sprintf(`{"host_l3":{"member":"dave","runtime":%s,"extra_args":["-test.run=^TestHostedNewsRuntime$","--",%s]}}`,
		strconv.Quote(runtime), strconv.Quote(launched))
	check(t, os.WriteFile(filepath.Join(host.home, "node.json"), []byte(config), 0o600))

	tmuxEnv := []string{"TMUX=", "TMUX_TMPDIR=" + testutil.SocketDir(t)}
	t.Cleanup(func() {
		cmd := exec.Command(tmux, "kill-server")
		cmd.Env = append(os.Environ(), tmuxEnv...)
		_ = cmd.Run()
	})
	env := append(tmuxEnv, "TEUET_HOME="+other.home, "PATH="+path+string(os.PathListSeparator)+os.Getenv("PATH"))
	node := host.startProcess("host", env, "node", "run", "--host-l3", "--heartbeat-interval", "100ms")
	host.watcherLog = node.logPath

	state := func(name string) string {
		data, err := os.ReadFile(filepath.Join(host.home, "node-state", name))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return string(data)
	}
	select {
	case <-service.heartbeat:
	case <-time.After(testcmd.WaitTimeout):
		t.Fatal("host did not send its first heartbeat after registration")
	}
	host.poll("the hosted runtime to launch", func() bool {
		_, err := os.Stat(launched)
		return err == nil
	})
	missing := decodeJSON[struct {
		Reason string `json:"brief_unavailable"`
	}](t, []byte(state("l3-brief-dave.json")))
	if !strings.Contains(missing.Reason, kernel.ErrForbidden.Error()) {
		t.Fatalf("unexpected reason in the fallback brief: %q", missing.Reason)
	}
	problem := "the session has no brief: " + missing.Reason
	for _, status := range []struct {
		args []string
		want string
	}{
		{[]string{"l3", "status", "--text"}, "problem: " + problem},
		{[]string{"status", "--text"}, "warning: supervisor of dave on node dave-node: " + problem},
	} {
		if out := string(host.run(status.args...)); !strings.Contains(out, status.want+"\n") {
			t.Errorf("teuet %v = %q, want a line with %q", status.args, out, status.want)
		}
	}
	if t.Failed() {
		return
	}
	service.fail.Store(false)
	host.poll("the brief of the hosted member", func() bool { return strings.Contains(state("l3-brief-dave.json"), `"owner": "dave"`) })
	host.poll("the brief failure to clear from both status commands", func() bool {
		return !strings.Contains(string(host.run("l3", "status", "--text")), "\nproblem: ") &&
			!strings.Contains(string(host.run("status", "--text")), "warning: supervisor of dave on node dave-node:")
	})
	other.run("say", "--to", "carol", "Not for the host")
	other.run("say", "--to", "dave", "Hold the release")
	host.poll("the word to the hosted member", func() bool { return strings.Contains(state("l3-news-dave.json"), "Hold the release") })
	if news := state("l3-news-dave.json"); strings.Contains(news, "Not for the host") {
		t.Fatalf("the host watches another inbox: %s", news)
	}

	otherCursor := decodeJSON[domain.L3Brief](t, other.run("l3", "brief", "--json")).Cursor
	alert := func(item domain.Dossier, message string) {
		t.Helper()
		f.update(func(tx store.Tx) error {
			_, _, err := audit.ObserveAlert(t.Context(), tx, f.ids, owner, domain.Alert{
				Kind: domain.AlertOverdue, RootCauseKey: "release-overdue:" + string(item.ID), Addressee: item.Owner,
				Tier: domain.InboxP1, Message: message, DossierIDs: []domain.ID{item.ID},
			}, f.clock.Now())
			return err
		})
	}
	alert(otherItem, "Transfer is overdue")
	alert(late, "Checklist is overdue")
	alert(d, "Release is overdue")
	ask, err := f.l0.OpenAsk(t.Context(), owner, kernel.AskRequest{
		Addressee: person.ID, Kind: domain.AskAuthorization, DossierIDs: []domain.ID{d.ID},
		Question: "Authorize the release?", Options: []string{"approve", "deny"},
	})
	check(t, err)
	transfer, err := f.l0.OpenAsk(t.Context(), owner, kernel.AskRequest{
		Addressee: carol.ID, Kind: domain.AskAuthorization, DossierIDs: []domain.ID{otherItem.ID},
		Question: "Authorize the transfer?", Options: []string{"approve", "deny"},
	})
	check(t, err)
	finding := f.submitFinding(audited, domain.SeverityP0)
	f.reportAttentionMergeConflict(conflict)

	type waitCase struct {
		item                        domain.Dossier
		why, next, nextText, reason string
	}
	daveWaits := []waitCase{
		{d, "ask", "answer", "answer it", ask.Question},
		{audited, "finding", "acknowledge", "acknowledge or dismiss it", finding.RecommendedAction},
		{conflict, "ask", "answer", "answer it", "release-notes.txt"},
	}
	carolWaits := []waitCase{{otherItem, "ask", "answer", "answer it", transfer.Question}}
	lineFor := func(lines []domain.StatusLine, id domain.ID) *domain.StatusLine {
		i := slices.IndexFunc(lines, func(l domain.StatusLine) bool { return l.DossierID == id })
		if i < 0 {
			return nil
		}
		return &lines[i]
	}
	status := func(p *cliFixture, options ...string) []domain.StatusLine {
		t.Helper()
		return decodeJSON[struct {
			Status []domain.StatusLine
		}](t, p.run(append(options, "status", "--json")...)).Status
	}
	checkLines := func(label string, got, want []domain.StatusLine, waits, excluded []waitCase) {
		t.Helper()
		for _, tc := range waits {
			if actual, expected := lineFor(got, tc.item.ID), lineFor(want, tc.item.ID); expected == nil || !reflect.DeepEqual(actual, expected) {
				t.Errorf("%s for %s = %+v, status has %+v", label, tc.item.ID, actual, expected)
			}
		}
		for _, tc := range excluded {
			if line := lineFor(got, tc.item.ID); line != nil {
				t.Errorf("%s includes another member's item: %+v", label, line)
			}
		}
	}
	daveStatus, carolStatus := status(host), status(other)
	sides := []struct {
		cli             *cliFixture
		person          domain.Principal
		lines           []domain.StatusLine
		waits, excluded []waitCase
	}{
		{host, person, daveStatus, daveWaits, carolWaits},
		{other, carol, carolStatus, carolWaits, daveWaits},
	}
	for _, side := range sides {
		member := side.person.ID
		rendered := strings.Split(string(side.cli.run("status", "--text")), "\n")
		for _, tc := range side.waits {
			line := lineFor(side.lines, tc.item.ID)
			if line == nil || !line.WaitsForMember(member) || line.Why != tc.why || line.Next != tc.next ||
				!strings.Contains(line.Question, tc.reason) {
				t.Fatalf("%s status for %s = %+v", member, tc.item.ID, line)
			}
			if !slices.ContainsFunc(rendered, func(row string) bool {
				return strings.Contains(row, line.Title) && strings.Contains(row, tc.reason) &&
					strings.Contains(row, "next: "+tc.nextText)
			}) {
				t.Errorf("%s CLI did not render %s with %q and %q", member, line.Title, tc.reason, tc.nextText)
			}
		}
		for _, tc := range side.excluded {
			if line := lineFor(side.lines, tc.item.ID); line == nil || line.WaitsForMember(member) {
				t.Fatalf("%s status includes another member's wait: %+v", member, line)
			}
		}
		profileBytes, err := os.ReadFile(filepath.Join(side.cli.home, "remote.json"))
		check(t, err)
		profile := decodeJSON[struct {
			TokenDir string `json:"token_dir"`
		}](t, profileBytes)
		l3Token := filepath.Join(side.cli.home, profile.TokenDir, "l3.token")
		if got := status(side.cli, "--token-file", l3Token); !reflect.DeepEqual(got, side.lines) {
			t.Errorf("%s supervisor and person see different status lines", member)
		}
		brief := decodeJSON[domain.L3Brief](t, side.cli.run("l3", "brief", "--json"))
		checkLines(string(member)+" brief", brief.Waiting, side.lines, side.waits, side.excluded)
	}
	line := lineFor(daveStatus, d.ID)
	if line.Ref != ask.ID || !slices.Equal(line.Notes, []string{"Release is overdue"}) {
		t.Fatalf("status did not show the question with a note of the alert: %+v", line)
	}
	// An alert offers nothing to choose: its item waits for nobody and says what it was told.
	if line := lineFor(daveStatus, late.ID); line == nil || line.WaitsForMember(person.ID) || !slices.Equal(line.Notes, []string{"Checklist is overdue"}) {
		t.Fatalf("status of the overdue item = %+v", line)
	}
	if line := lineFor(daveStatus, conflict.ID); line.SupervisorSince == nil {
		t.Fatalf("conflict did not go to Dave's supervisor: %+v", line)
	}

	var news domain.WaitInboxResult
	host.poll("the three waits in the hosted wake", func() bool {
		return json.Unmarshal([]byte(state("l3-news-dave.json")), &news) == nil &&
			!slices.ContainsFunc(daveWaits, func(tc waitCase) bool {
				return lineFor(news.Status, tc.item.ID) == nil || lineFor(news.Open, tc.item.ID) == nil
			})
	})
	checkLines("Dave hosted wake", news.Status, daveStatus, daveWaits, carolWaits)
	checkLines("Dave hosted open", news.Open, daveStatus, daveWaits, carolWaits)
	carolWake := decodeJSON[domain.WaitInboxResult](t, other.run("l3", "wait", "--after", strconv.FormatInt(otherCursor, 10), "--json"))
	checkLines("Carol wake", carolWake.Status, carolStatus, carolWaits, daveWaits)
	checkLines("Carol open", carolWake.Open, carolStatus, carolWaits, daveWaits)

	t.Run("browser", func(t *testing.T) {
		bin := cdp.RequireChromium(t)
		for _, side := range sides {
			t.Run(string(side.person.ID), func(t *testing.T) {
				page := cdp.Start(t, t.Context(), bin)
				page.AllowBootstrap401(true)
				token := "fixture-browser-token-" + string(side.person.ID)
				_, err := f.l0.IssueToken(t.Context(), side.person, kernel.IssueTokenRequest{
					Principal: side.person, Owner: side.person.ID, TokenHash: api.TokenHash(token),
				})
				check(t, err)
				page.Navigate(t, server.URL+"/#/work")
				page.WaitSelector(t, "#login-token-input")
				page.SetInput(t, "#login-token-input", token)
				page.Click(t, "#modal-root form button[type=submit]")
				for _, view := range []struct{ route, rows string }{
					{"work", ".w-row[data-group=needs_you], .w-row[data-group=supervisor]"},
					{"activity/decisions", "[data-attention-item], .decisions-l3-row"},
				} {
					showBrowserView(t, page, view.route)
					for _, tc := range side.waits {
						line := lineFor(side.lines, tc.item.ID)
						match := fmt.Sprintf("el => [%q,%q,%q].every(text => el.textContent.includes(text))",
							line.Title, tc.reason, tc.nextText)
						page.Wait(t, fmt.Sprintf(`[...document.querySelectorAll(%q)].some(%s)`, view.rows, match))
					}
					for _, tc := range side.excluded {
						if page.Eval(t, fmt.Sprintf(`[...document.querySelectorAll(%q)].some(el => el.textContent.includes(%q))`,
							view.rows, tc.reason)) != false {
							t.Errorf("%s shows another member's wait for %s", view.route, tc.item.ID)
						}
					}
				}
			})
		}
	})

	// The host takes this answer for an empty journal.
	if _, stderr, err := host.invoke("l3", "journal", "show"); err == nil || !strings.Contains(stderr, "(current version is 0)") {
		t.Fatalf("missing journal: %v, %q", err, stderr)
	}
}

// Let L0 record a second conflict on the same tip and open the question.
func (f *m2Fleet) reportAttentionMergeConflict(d domain.Dossier) {
	f.t.Helper()
	const nonce = "merge-attention-fixture"
	run := f.insertRun(domain.Run{
		DossierID: &d.ID, IntentRev: d.Intent.Rev, Role: domain.RunMerge, Runtime: m1Runtime,
		NodeID: "merge-node", LeaseEpoch: 1, LeaseNonceHash: dispatch.LeaseNonceHash(nonce),
		RouterStateVer: "router-v1", PolicyPackVer: d.PolicyPackVer,
	})
	target, tip := "refs/heads/main", strings.Repeat("c", 40)
	op := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, target)
	f.update(func(tx store.Tx) error {
		ev := f.event(domain.EventRuleApplied, domain.EntityDossier, d.ID, &d.ID)
		ev.Detail.ReasonCode = "merge_conflict:replayed"
		ev.Detail.RelatedIDs = []domain.ID{f.ids.NewID(), domain.ID(tip)}
		if err := tx.AppendEvent(f.ctx(), ev); err != nil {
			return err
		}
		return tx.InsertSideEffect(f.ctx(), domain.SideEffect{
			OpID: op, DossierID: d.ID, RunID: run.ID, IntentRev: d.Intent.Rev, Action: domain.ActionMerge, Target: target,
			State: domain.SideEffectRequested, RequestedAt: f.clock.Now(), UpdatedAt: f.clock.Now(),
			NodeID: run.NodeID, LeaseEpoch: run.LeaseEpoch, LeaseNonceHash: run.LeaseNonceHash,
		}, f.event(domain.EventSideEffectRequested, domain.EntitySideEffect, domain.ID(op), &d.ID))
	})
	_, err := f.l0.RecordSideEffect(f.ctx(), nodePrincipal(run.NodeID), kernel.RecordSideEffectRequest{
		OpID: op, RunID: run.ID, LeaseEpoch: run.LeaseEpoch, LeaseNonce: nonce,
		State: domain.SideEffectFenceRejected, ResultRef: tip, Reason: merge.ReasonRebaseConflict, ConflictPaths: []string{"release-notes.txt"},
	})
	check(f.t, err)
}
