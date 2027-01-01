package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil"
)

func statusLedger(t *testing.T, lines ...domain.StatusLine) string {
	t.Helper()
	home := testutil.SocketDir(t)
	view := domain.NowView{ContractVersion: domain.ReadContractVersion, AsOf: testTime, Status: lines}
	startCommandSocket(t, home, &operator{l0: &projection{view: view}, actor: testActor, clock: fixedClock{}})
	return home
}

func TestStatusMachineLimit(t *testing.T) {
	nodes := []domain.NodeStatus{{ID: "alice", RunLimit: "memory (3 runs at once) · worker 4.00 GiB (recent process tree peaks)"}}
	wait := domain.StatusLine{Group: domain.StatusWaiting, Why: "waiting", Detail: &domain.WaitDetail{Token: "limit:node/bob:2", Ref: "alice"}}
	got := formatStatus([]domain.StatusLine{wait}, nil, testTime, false, &nodes)
	if !strings.Contains(got, "alice  memory (3 runs at once) · worker 4.00 GiB (recent process tree peaks)") || !strings.Contains(got, "limit 2 of node/bob reached (set by alice)") {
		t.Fatal(got)
	}
}

func TestStatusShowsExternalPublishWaitWhileWorking(t *testing.T) {
	const reason = "change-1: a newer version is in work; it is published once this change is merged or closed"
	detail := &domain.WaitDetail{Token: reason}
	lines := []domain.StatusLine{
		{Group: domain.StatusRunning, Title: "Active", Why: "running", Stage: domain.StageWork, WaitingOn: domain.WaitExternal, Detail: detail},
		{Group: domain.StatusWaiting, Title: "Queued", Why: "waiting", WaitingOn: domain.WaitExternal, Detail: detail},
	}
	if got := formatStatus(lines, nil, testTime, false, nil); strings.Count(got, reason) != len(lines) {
		t.Fatalf("status omits the external wait detail:\n%s", got)
	}
}

func TestMergeWaitText(t *testing.T) {
	line := domain.StatusLine{
		Group: domain.StatusWaiting, Why: "waiting", Next: "merge",
		DossierID: "d-1", Title: "Export", Since: testTime,
		Detail:   &domain.WaitDetail{Token: "merge_busy:d-2:repo-1", Ref: "d-2"},
		WaitsFor: []domain.StatusBlocker{{DossierID: "d-2", Title: "Import"}},
	}
	home := statusLedger(t, line)
	for surface, text := range map[string]string{
		"status": runRenderCommand(t, home, "status", "--text"),
		"show":   formatDossierView(dossierJSON{Status: &line}, testTime),
		"brief":  formatBrief(domain.L3Brief{Waiting: []domain.StatusLine{line}, AsOf: testTime}),
	} {
		if !strings.Contains(text, `waits for "Import" to finish merging`) || strings.Contains(text, "failed") {
			t.Errorf("%s = %q", surface, text)
		}
	}
	line.WaitsFor, line.Detail = nil, &domain.WaitDetail{Token: "merge_busy::repo-1"}
	if got := statusText(line, testTime); !strings.Contains(got, "waits for the preceding merge to finish") {
		t.Error(got)
	}
}

func TestStatusLines(t *testing.T) {
	ago := func(d time.Duration) time.Time { return testTime.Add(-d) }
	lines := []domain.StatusLine{
		{Group: domain.StatusNeedsYou, DossierID: "id-item-0000alice001", Ref: "id-ask-00000ask00001", Title: "Import", Why: "ask", Next: "answer", Question: "Which way?", More: 1, Since: ago(time.Hour)},
		{Group: domain.StatusNeedsYou, DossierID: "id-item-0000alice002", Title: "Export", Why: "decision", Next: "approve", Stage: domain.StageReview, Reason: "P1: lost row", Since: ago(time.Hour)},
		{Group: domain.StatusSupervisor, DossierID: "id-item-0000bob00001", Title: "Search", Why: "failed", Next: "decide", Stage: domain.StageVerify, Reason: "suite: TestAlice: a_test.go:12: got 1", Since: ago(3 * time.Hour)},
		{Group: domain.StatusSupervisor, DossierID: "id-item-0000bob00002", Title: "Index", Why: "failed", Next: "decide", Stage: domain.StageVerify, Reason: "suite", ReasonUnavailable: "evidence_unavailable", Since: ago(3 * time.Hour)},
		{Group: domain.StatusSupervisor, DossierID: "id-item-0000bob00003", Title: "Theme", Why: "parked", Next: "reactivate", Reason: "Later", Since: ago(48 * time.Hour)},
		{Group: domain.StatusRunning, DossierID: "id-item-0000bob00004", Title: "Login", Why: "running", Stage: domain.StageWork, Next: "verify", Since: ago(time.Minute)},
		{Group: domain.StatusWaiting, DossierID: "id-item-0000bob00005", Title: "Logout", Why: "waiting", WaitingOn: domain.WaitDeps, Next: "start", Since: ago(time.Minute),
			WaitsFor: []domain.StatusBlocker{{Title: "Login", State: domain.DossierRunning}, {Title: "Search", State: domain.DossierRunning}}},
		{Group: domain.StatusQuota, Ref: "pool-alice", Title: "codex", Why: "quota_left", Left: "40%", Next: "reset", Until: new(testTime.Add(2 * time.Hour)), Since: ago(time.Minute),
			Windows: []domain.QuotaReading{
				{Name: "5h", RemainingPercent: new(45.0)},
				{Name: "weekly", RemainingPercent: new(40.0), ResetsAt: new(testTime.Add(2 * time.Hour)), Governing: true},
			}},
	}
	want := `Status (as of 2026-01-02 03:04 UTC)

Running (1)
  Login [bob00004]  work runs  1m ago  next: verify

Waiting (1)
  Logout [bob00005]  waits for "Login" (running), "Search" (running)  1m ago  next: starts by itself

Needs you (2)
  Import [alice001]  asks: Which way? (+1)  1h ago  next: answer it  ` + "`teuet ask answer --ask ask00001 --option OPTION`" + `
  Export [alice002]  waits for a decision, review failed: P1: lost row  1h ago  next: approve or reject  ` + "`teuet approve alice002`" + `

With the supervisor (3)
  Search [bob00001]  verify failed: suite: TestAlice: a_test.go:12: got 1  3h ago  next: decide how it goes on  ` + "`teuet show bob00001`" + `
  Index [bob00002]  verify failed: suite (evidence unavailable)  3h ago  next: decide how it goes on  ` + "`teuet show bob00002`" + `
  Theme [bob00003]  parked: Later  2d ago  next: reactivate it  ` + "`teuet steer --dossier bob00003 --scope reactivate`" + `

Quota (1)
  codex [pool-alice]  40% left  1m ago  next: resets in 2h · 5h 45% reset not reported · weekly 40% (governing) resets 2026-01-02T05:04:05Z
`
	home := statusLedger(t, lines...)
	if got := runRenderCommand(t, home, "status", "--text"); got != want {
		t.Errorf("status =\n%s\nwant\n%s", got, want)
	}

	recent := runRenderCommand(t, home, "status", "--text", "--since", "90m")
	if strings.Contains(recent, "Search [") || strings.Contains(recent, "With the supervisor") || !strings.Contains(recent, "Import") || !strings.Contains(recent, "Login") {
		t.Errorf("status --since 90m =\n%s", recent)
	}
	var data domain.NowView
	if err := json.Unmarshal([]byte(runRenderCommand(t, home, "status", "--json", "--since", ago(time.Minute).Format(time.RFC3339))), &data); err != nil || len(data.Status) != 3 {
		t.Errorf("status --since in JSON = %+v, %v", data.Status, err)
	}

	woke := formatWaitResult(domain.WaitInboxResult{AsOf: testTime, Owner: "alice", Cursor: 7, Count: 1, Status: lines[2:3]})
	if line := strings.Split(want, "\n")[13]; !strings.Contains(woke, line+"\n") {
		t.Errorf("l3 wait = %q, want the line of the status %q", woke, line)
	}
}

// TestShowCarriesTheStatusLine: `teuet show` starts with the item's line and names its evidence;
// `dossier show` is JSON, also with --text.
func TestShowCarriesTheStatusLine(t *testing.T) {
	line := domain.StatusLine{Group: domain.StatusSupervisor, DossierID: "d-1", Title: "Search", Why: "failed", Next: "decide",
		Stage: domain.StageVerify, Reason: "suite: TestAlice", Evidence: "abc", Since: testTime.Add(-time.Hour)}
	k := newFleetKernelStub()
	k.dossierViewValue = domain.DossierView{AsOf: testTime, Dossier: domain.Dossier{ID: "d-1", Rev: 1}}
	k.nowValue = domain.NowView{AsOf: testTime, Status: []domain.StatusLine{line}}
	home := testutil.SocketDir(t)
	startCommandSocket(t, home, &operator{l0: k, actor: testActor, clock: fixedClock{}})
	text := runRenderCommand(t, home, "show", "d-1", "--text")
	if want := statusText(line, testTime) + "\n  Evidence:   /api/v1/artifacts/abc\nDossier d-1 (rev 1)\n"; !strings.HasPrefix(text, want) {
		t.Errorf("show = %q, want it to start with %q", text, want)
	}
	if raw := runRenderCommand(t, home, "dossier", "show", "d-1", "--text"); !json.Valid([]byte(raw)) {
		t.Errorf("dossier show --text is not JSON: %s", raw)
	}
}

// TestShortcutsThatFailedAreShown: the status has one line for both, and only after a failure; the
// item names the cause at its run.
func TestShortcutsThatFailedAreShown(t *testing.T) {
	k := newFleetKernelStub()
	k.nowValue = domain.NowView{AsOf: testTime, Status: []domain.StatusLine{}, Shortcuts: map[domain.Shortcut]domain.ShortcutCount{domain.ShortcutRepair: {Failed: 7, Tried: 7}}}
	k.dossierViewValue = domain.DossierView{AsOf: testTime, Dossier: domain.Dossier{ID: "d-1", Rev: 1}, Runs: []domain.Run{
		{ID: "run-1", Shortcuts: map[domain.Shortcut]string{domain.ShortcutRepair: "thread/resume failed", domain.ShortcutResume: ""}}}}
	home := testutil.SocketDir(t)
	startCommandSocket(t, home, &operator{l0: k, actor: testActor, clock: fixedClock{}})
	if text := runRenderCommand(t, home, "status", "--text"); !strings.Contains(text, "warning: failed in the last 24 hours: 7 of 7 repairs by the reviewer, 0 of 0 continued sessions;") {
		t.Errorf("status = %s", text)
	}
	if text := runRenderCommand(t, home, "show", "d-1", "--text"); !strings.Contains(text, `  repair_failed="thread/resume failed"`) || strings.Contains(text, "resume_failed") {
		t.Errorf("show = %s", text)
	}
	if got := shortcutsText(nil); got != nil {
		t.Errorf("status without failures = %q", got)
	}
}

type oldServer struct{ operatorLedger }

func (oldServer) Now(context.Context, domain.ID) (domain.NowView, error) {
	return domain.NowView{}, nil
}

func TestStatusSaysWhoHasAnAsk(t *testing.T) {
	line := domain.StatusLine{Group: domain.StatusNeedsYou, Ref: "ask-1", Title: "Review the retry logs?", Why: "ask", Next: "answer", Since: testTime}
	held, returned := line, line
	held.SupervisorSince, returned.OwnerReason = &testTime, "The logs were checked."
	for want, l := range map[string]domain.StatusLine{"with the supervisor since 2026-01-02T03:04:05Z": held, returned.OwnerReason: returned} {
		if got := statusText(l, testTime); !strings.Contains(got, want) {
			t.Errorf("line = %q, want %q", got, want)
		}
	}
}

func TestStatusAskCommand(t *testing.T) {
	line := func(ref domain.ID, key string) domain.StatusLine {
		return domain.StatusLine{
			Group: domain.StatusNeedsYou, Ref: ref, Title: "Item", Why: "ask", Next: "answer", Since: testTime,
			Ask: &domain.Ask{ID: ref, RootCauseKey: key},
		}
	}
	for _, tc := range []struct {
		name string
		line domain.StatusLine
		want string
	}{
		{"regular", line("id-ask-00000ask00001", "custom:1"), "`teuet ask answer --ask ask00001 --option OPTION`"},
		{"rework cap", line("id-ask-00000ask00002", domain.AboutReworkCap.Key("d-1")), "`teuet ask answer --ask ask00002 --option OPTION --reason REASON`"},
		{"platform refused", line("id-ask-00000ask00003", domain.AboutPlatformRefusal.Key("d-1")), "`teuet ask answer --ask ask00003 --option OPTION --reason REASON`"},
		{"work request", line("id-ask-00000ask00004", domain.AboutWorkRequest.Key("d-1:bob")), "`teuet ask answer --ask ask00004 --option accept --kr KR` or `teuet ask answer --ask ask00004 --option refuse --reason REASON`"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := statusText(tc.line, testTime); !strings.Contains(got, tc.want) {
				t.Errorf("statusText = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestStatusCloseCommand(t *testing.T) {
	line := domain.StatusLine{Group: domain.StatusNeedsYou, Ref: "id-kr-000000kr000001", Title: "Ship v1", Why: "kr_landed", Next: "close", Since: testTime.Add(-time.Hour)}
	want := "Ship v1 [kr000001]  has no remaining work  1h ago  next: close only when the goal is met and the owner asks, or add work  `teuet kr close kr000001`"
	if got := statusText(line, testTime); got != want {
		t.Errorf("statusText = %q, want %q", got, want)
	}
	woke := formatWaitResult(domain.WaitInboxResult{AsOf: testTime, Owner: "alice", Cursor: 1, Count: 1, Status: []domain.StatusLine{line}})
	if !strings.Contains(woke, "  "+want+"\n") {
		t.Errorf("l3 wait = %q, want %q", woke, want)
	}
	line.Group = domain.StatusSupervisor
	if got, want := statusText(line, testTime), "next: close only when the goal is met and the owner asks, or add work  `teuet kr close kr000001 --reason REASON`"; !strings.HasSuffix(got, want) {
		t.Errorf("statusText for the supervisor = %q, want the condition before the command: %q", got, want)
	}
	line.Group = domain.StatusWaiting
	if got := statusCommand(line); got != "" {
		t.Errorf("statusCommand for waiting line = %q, want empty", got)
	}
}

func TestStatusShowsTheNotesOfAnItem(t *testing.T) {
	line := domain.StatusLine{Group: domain.StatusWaiting, Ref: "id-kr-000000kr000001", Title: "Ship v1", Why: "waiting",
		Notes: []string{"Pool p quota exhausted"}, Since: testTime.Add(-time.Hour)}
	if got := statusText(line, testTime); !strings.Contains(got, "· Pool p quota exhausted") {
		t.Errorf("statusText = %q, want the note", got)
	}
}

func TestStatusRefusesAnOlderServer(t *testing.T) {
	op, err := parseOperator([]string{"status"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = op.run(t.Context(), &operator{l0: oldServer{}}, ""); err == nil || !strings.Contains(err.Error(), "upgrade it") {
		t.Fatalf("status of a server without lines = %v, want a refusal", err)
	}
}

func TestStatusFitsTheScreen(t *testing.T) {
	var lines []domain.StatusLine
	add := func(group domain.StatusGroup, n int) {
		for i := range n {
			lines = append(lines, domain.StatusLine{Group: group, DossierID: domain.ID(fmt.Sprintf("%s-%d", group, i)), Title: "Item", Why: "running", Since: testTime})
		}
	}
	add(domain.StatusNeedsYou, 10)
	add(domain.StatusSupervisor, 10)
	add(domain.StatusRunning, 200)
	add(domain.StatusWaiting, 30)
	add(domain.StatusQuota, 20)
	home := statusLedger(t, lines...)
	text := runRenderCommand(t, home, "status", "--text")
	if n := strings.Count(text, "\n"); n > 60 {
		t.Errorf("status takes %d lines, want at most 60:\n%s", n, text)
	}
	if n := strings.Count(formatStatus(lines, []string{"alice"}, testTime, false, nil), "\n"); n > 60 {
		t.Errorf("status with a warning takes %d lines, want at most 60", n)
	}
	for _, want := range []string{"Needs you (10)", "With the supervisor (10)", "Running (200)", "… 178 more, `teuet status --all`", "Waiting (30)", "… 8 more", "Quota (20)", "… 20 more"} {
		if !strings.Contains(text, want) {
			t.Errorf("status lacks %q:\n%s", want, text)
		}
	}
	if all := runRenderCommand(t, home, "status", "--text", "--all"); strings.Count(all, "Item [") != len(lines) || strings.Contains(all, " more") {
		t.Errorf("status --all shows %d of %d lines", strings.Count(all, "Item ["), len(lines))
	}
}

func TestStatusPriorityAndGoals(t *testing.T) {
	ago := func(d time.Duration) time.Time { return testTime.Add(-d) }
	var lines []domain.StatusLine
	for i := range 25 {
		lines = append(lines, domain.StatusLine{
			Group: domain.StatusNeedsYou, Ref: domain.ID(fmt.Sprintf("id-kr-000000kr%04d", i)),
			Title: fmt.Sprintf("Goal %d", i), Why: "kr_landed", Next: "close", Since: ago(time.Hour),
		})
	}
	for i := range 12 {
		lines = append(lines, domain.StatusLine{
			Group: domain.StatusRunning, DossierID: domain.ID(fmt.Sprintf("id-item-0000run%04d", i)),
			Title: fmt.Sprintf("Run %d", i), Why: "running", Stage: domain.StageWork,
			Role: domain.RunWorker, Round: (i % 3) + 1, Model: "gpt-5",
			Next: "verify", Since: ago(time.Duration(i+1) * time.Minute),
		})
	}
	for i := range 7 {
		line := domain.StatusLine{
			Group: domain.StatusWaiting, DossierID: domain.ID(fmt.Sprintf("id-item-000wait%04d", i)),
			Title: fmt.Sprintf("Wait %d", i), Why: "waiting", WaitingOn: domain.WaitNode,
			Role: domain.RunReviewer, Round: 1, Model: "claude-sonnet-4",
			Next: "start", Since: ago(time.Duration(i+1) * time.Minute),
		}
		if i < 3 {
			line.Stage, line.Role, line.Model, line.Next = domain.StageMerge, domain.RunMerge, "", "merge"
			line.Detail = &domain.WaitDetail{Token: "merge_busy:id-lead:repo-1", Ref: "id-lead", MergeQueuePos: i + 1}
			line.WaitsFor = []domain.StatusBlocker{{DossierID: "id-lead", Title: "Lead"}}
			line.MergeQueuePos = i + 1
		}
		lines = append(lines, line)
	}
	home := statusLedger(t, lines...)
	text := runRenderCommand(t, home, "status", "--text")
	t.Logf("status bytes (12 running, 7 waiting, 25 landed goals): %d", len(text))
	if n := strings.Count(text, "\n"); n > 60 {
		t.Fatalf("status takes %d lines, want <= 60:\n%s", n, text)
	}
	runIdx, waitIdx, needsIdx := strings.Index(text, "Running (12)"), strings.Index(text, "Waiting (7)"), strings.Index(text, "Needs you (25)")
	if runIdx < 0 || waitIdx < 0 || needsIdx < 0 || !(runIdx < waitIdx && waitIdx < needsIdx) {
		t.Errorf("Running and Waiting must appear above Needs you:\n%s", text)
	}
	nodes := []domain.NodeStatus{{ID: "alice", RunLimit: "memory (3 runs at once)"}}
	withNodes := formatStatus(lines, nil, testTime, false, &nodes)
	if strings.Index(withNodes, "alice  memory") < strings.Index(withNodes, "Needs you (25)") {
		t.Errorf("node run-limit lines must appear after status groups:\n%s", withNodes)
	}
	if !strings.Contains(text, "25 goals have no remaining work") {
		t.Errorf("status should collapse landed goals into one line:\n%s", text)
	}
	if strings.Contains(text, "Goal 0 [") {
		t.Errorf("status should not print individual landed goals without --all:\n%s", text)
	}
	if strings.Contains(text, "… ") {
		t.Errorf("status should not cut any running or waiting line:\n%s", text)
	}
	for i := range 12 {
		if !strings.Contains(text, fmt.Sprintf("Run %d [0run%04d]  worker #%d (gpt-5) runs  %dm ago", i, i, (i%3)+1, i+1)) {
			t.Errorf("missing running line %d in:\n%s", i, text)
		}
	}
	for i := range 3 {
		if !strings.Contains(text, fmt.Sprintf(`Wait %d [wait%04d]  merge #1  waits for "Lead" to finish merging (merge queue #%d)  %dm ago`, i, i, i+1, i+1)) {
			t.Errorf("missing merge-queue waiting line %d in:\n%s", i, text)
		}
	}
	if !strings.Contains(text, "Wait 3 [wait0003]  reviewer #1 (claude-sonnet-4)  waits for a node  4m ago") {
		t.Errorf("missing node-waiting line in:\n%s", text)
	}
	if all := runRenderCommand(t, home, "status", "--text", "--all"); !strings.Contains(all, "Goal 0 [") || !strings.Contains(all, "Goal 24 [") {
		t.Errorf("status --all should list all landed goals:\n%s", all)
	}
	var raw nowJSON
	if err := json.Unmarshal([]byte(runRenderCommand(t, home, "status", "--json")), &raw); err != nil {
		t.Fatal(err)
	}
	var sawRunning, sawMergeWait bool
	for _, l := range raw.Status {
		if l.DossierID == "id-item-0000run0001" && l.Role == domain.RunWorker && l.Round == 2 && l.Model == "gpt-5" {
			sawRunning = true
		}
		if l.DossierID == "id-item-000wait0001" && l.Role == domain.RunMerge && l.Round == 1 && l.MergeQueuePos == 2 {
			sawMergeWait = true
		}
	}
	if !sawRunning || !sawMergeWait {
		t.Errorf("status --json missing new fields: sawRunning=%v sawMergeWait=%v", sawRunning, sawMergeWait)
	}
}

func TestShowTimelineAndMultiItem(t *testing.T) {
	goal5KB := "Deliver compact supervisor views\n" + strings.Repeat("Detailed requirement paragraph for the supervisor view.\n", 90)
	if len(goal5KB) < 5000 {
		t.Fatalf("fixture goal too short: %d bytes", len(goal5KB))
	}
	d1 := domain.ID("id-dos--0000item0001")
	d2 := domain.ID("id-dos--0000item0002")
	q1, s1, e1 := testTime.Add(-20*time.Minute), testTime.Add(-19*time.Minute), testTime.Add(-15*time.Minute)
	q2, s2, e2 := testTime.Add(-14*time.Minute), testTime.Add(-14*time.Minute), testTime.Add(-13*time.Minute)
	q3, s3 := testTime.Add(-10*time.Minute), testTime.Add(-9*time.Minute)
	okOut, failOut := domain.RunSucceeded, domain.RunFailed
	m1, m2 := "gpt-5", "claude-sonnet-4"
	durPass, durFail := int64(450), int64(1230)
	art := domain.Hash(strings.Repeat("a", 64))
	ev := domain.Hash(strings.Repeat("b", 64))

	view1 := domain.DossierView{
		ContractVersion: domain.ReadContractVersion,
		AsOf:            testTime,
		Dossier: domain.Dossier{
			ID: d1, Rev: 3, State: domain.DossierRunning, WaitingOn: domain.WaitNode,
			Intent: domain.Intent{Rev: 3, SHA256: art, IntentDraft: domain.IntentDraft{Title: "First item", Goal: goal5KB}},
		},
		Wait: &domain.DossierWait{DossierID: d1, State: domain.DossierRunning, WaitingOn: domain.WaitNode, Detail: &domain.WaitDetail{Token: "waiting for a node"}, Since: q3},
		IntentHistory: []domain.IntentRevision{
			{Intent: domain.Intent{Rev: 1, SHA256: ev, IntentDraft: domain.IntentDraft{Goal: "Rev 1\n" + goal5KB}}, ChangedBy: testActor, ChangedAt: testTime.Add(-3 * time.Hour)},
			{Intent: domain.Intent{Rev: 2, SHA256: ev, IntentDraft: domain.IntentDraft{Goal: "Rev 2\n" + goal5KB}}, ChangedBy: testActor, ChangedAt: testTime.Add(-2 * time.Hour)},
			{Intent: domain.Intent{Rev: 3, SHA256: art, IntentDraft: domain.IntentDraft{Goal: goal5KB}}, ChangedBy: testActor, ChangedAt: testTime.Add(-time.Hour)},
		},
		Runs: []domain.Run{
			{ID: "id-run-00000001", DossierID: &d1, Role: domain.RunWorker, Runtime: "codex", Model: &m1, LeaseEpoch: 1, QueuedAt: q1, LeasedAt: &s1, EndedAt: &e1, Outcome: &okOut, Cause: domain.RunCauseFirst, IntentRev: 3},
			{ID: "id-run-00000002", DossierID: &d1, Role: domain.RunVerifier, Runtime: "builtin", LeaseEpoch: 1, QueuedAt: q2, LeasedAt: &s2, EndedAt: &e2, Outcome: &failOut, IntentRev: 3},
			{ID: "id-run-00000003", DossierID: &d1, Role: domain.RunWorker, Runtime: "claude", Model: &m2, LeaseEpoch: 1, QueuedAt: q3, LeasedAt: &s3, Cause: domain.RunCauseFailedCheck, IntentRev: 3},
		},
		ProbeResults: []domain.ProbeResult{
			{ID: "p-vet", DossierID: d1, IntentRev: 3, DeliverySHA256: art, CheckID: "go-vet", RunID: "id-run-00000002", EvidenceSHA256: ev, Result: domain.VerificationPass, DurationMs: &durPass, RecordedAt: e2},
			{ID: "p-test", DossierID: d1, IntentRev: 3, DeliverySHA256: art, CheckID: "scoped-go-test", RunID: "id-run-00000002", EvidenceSHA256: ev, Result: domain.VerificationFail, DurationMs: &durFail, RecordedAt: e2},
		},
		ProbeFailures: map[domain.ID]string{"p-test": "TestFoo: foo_test.go:42: got 1, want 2"},
	}
	view2 := domain.DossierView{
		ContractVersion: domain.ReadContractVersion,
		AsOf:            testTime,
		Dossier: domain.Dossier{
			ID: d2, Rev: 1, State: domain.DossierOpen, WaitingOn: domain.WaitNone,
			Intent: domain.Intent{Rev: 1, SHA256: ev, IntentDraft: domain.IntentDraft{Title: "Second item", Goal: "Short second goal"}},
		},
	}

	k := &multiShowKernel{views: map[domain.ID]domain.DossierView{d1: view1, d2: view2}}
	home := testutil.SocketDir(t)
	startCommandSocket(t, home, &operator{l0: k, actor: testActor, clock: fixedClock{}})

	shortOut := runRenderCommand(t, home, "show", string(d1), "--text")
	t.Logf("show short bytes (5KB goal, 3 revisions): %d", len(shortOut))
	if len(shortOut) >= 4000 {
		t.Fatalf("short show output is too large (%d bytes):\n%s", len(shortOut), shortOut)
	}
	runsIdx := strings.Index(shortOut, "  Runs (3):\n")
	goalIdx := strings.Index(shortOut, "  Goal:")
	if runsIdx < 0 || goalIdx < 0 || runsIdx > goalIdx {
		t.Fatalf("Runs must appear before Goal:\n%s", shortOut)
	}
	for _, want := range []string{
		"State:      running (waiting_on: node)",
		"Reason:     waiting for a node",
		"worker #1  gpt-5  queued=2026-01-02T02:44:05Z  started=2026-01-02T02:45:05Z  ended=2026-01-02T02:49:05Z  outcome=succeeded  cause=first",
		"verifier #1  builtin  queued=2026-01-02T02:50:05Z  started=2026-01-02T02:50:05Z  ended=2026-01-02T02:51:05Z  outcome=failed",
		"* go-vet  pass  450ms",
		"* scoped-go-test  fail  1.2s  TestFoo: foo_test.go:42: got 1, want 2",
		"worker #2  claude-sonnet-4  queued=2026-01-02T02:54:05Z  started=2026-01-02T02:55:05Z  ended=-  outcome=active  cause=failed_check",
		"`teuet show --all item0001` for full goal",
		"- rev 1 (bbbbbbbbbbbb) by test-owner 3h ago: Rev 1 …",
		"- rev 2 (bbbbbbbbbbbb) by test-owner 2h ago: Rev 2 …",
	} {
		if !strings.Contains(shortOut, want) {
			t.Errorf("short show missing %q:\n%s", want, shortOut)
		}
	}
	if strings.Contains(shortOut, "Detailed requirement paragraph") {
		t.Errorf("short show should not dump full multi-line goal body:\n%s", shortOut)
	}

	fullOut := runRenderCommand(t, home, "show", "--all", string(d1), "--text")
	t.Logf("show --all bytes (5KB goal, 3 revisions): %d", len(fullOut))
	if strings.Count(fullOut, "Detailed requirement paragraph") < 200 {
		t.Errorf("show --all should include full goal and earlier revisions (got %d bytes)", len(fullOut))
	}

	var one dossierJSON
	if err := json.Unmarshal([]byte(runRenderCommand(t, home, "show", string(d1), "--json")), &one); err != nil {
		t.Fatal(err)
	}
	if len(one.Runs) != 3 || one.Runs[0].Round != 1 || one.Runs[0].Cause != domain.RunCauseFirst || one.Runs[2].Round != 2 || one.Runs[2].Cause != domain.RunCauseFailedCheck {
		t.Errorf("show --json runs missing round/cause: %+v", one.Runs)
	}
	if one.ProbeFailures["p-test"] != "TestFoo: foo_test.go:42: got 1, want 2" {
		t.Errorf("show --json missing probe_failures: %+v", one.ProbeFailures)
	}

	multiText := runRenderCommand(t, home, "show", string(d1), string(d2), "--text")
	if !strings.Contains(multiText, "Dossier item0001 (rev 3)") || !strings.Contains(multiText, "Dossier item0002 (rev 1)") {
		t.Errorf("multi-item show missing items:\n%s", multiText)
	}
	if strings.Contains(multiText, "Detailed requirement paragraph") {
		t.Errorf("multi-item show should print short form:\n%s", multiText)
	}
	var many []dossierJSON
	if err := json.Unmarshal([]byte(runRenderCommand(t, home, "show", string(d1), string(d2), "--json")), &many); err != nil || len(many) != 2 {
		t.Errorf("multi-item show --json = %d items, err=%v", len(many), err)
	}
}

type multiShowKernel struct {
	operatorLedger
	views map[domain.ID]domain.DossierView
}

func (m *multiShowKernel) DossierView(_ context.Context, id domain.ID) (domain.DossierView, error) {
	if v, ok := m.views[id]; ok {
		return v, nil
	}
	return domain.DossierView{}, fmt.Errorf("not found: %s", id)
}

func (m *multiShowKernel) DossierStatus(context.Context, domain.ID, domain.ID) (*domain.StatusLine, error) {
	return nil, nil
}

func (m *multiShowKernel) ResolveID(_ context.Context, _ domain.EntityKind, prefix string) (domain.ID, error) {
	return domain.ID(prefix), nil
}

func TestStatusPeople(t *testing.T) {
	home := testutil.SocketDir(t)
	people := []domain.PersonStatus{
		{
			Member:         "alice",
			Running:        []domain.PersonItem{{DossierID: "d-1", Handle: "O1.KR1.W1", Title: "Login", Stage: domain.StageWork, OnCriticalPath: true}},
			WaitsFor:       []domain.ID{"bob"},
			WaitedBy:       []domain.ID{"bob"},
			NextDue:        "2026-01-05",
			OnCriticalPath: true,
			AtRisk:         true,
			RiskReasons:    []string{"dep_later", "dep_overdue"},
		},
		{
			Member:      "bob",
			WaitsFor:    []domain.ID{"alice"},
			WaitedBy:    []domain.ID{"alice"},
			NextDue:     "2026-01-01",
			AtRisk:      true,
			RiskReasons: []string{"overdue"},
		},
		{
			Member: "carol",
		},
	}
	view := domain.NowView{ContractVersion: domain.ReadContractVersion, AsOf: testTime, Status: []domain.StatusLine{}, People: people}
	startCommandSocket(t, home, &operator{l0: &projection{view: view}, actor: testActor, clock: fixedClock{}})

	want := `People (as of 2026-01-02 03:04 UTC)
  alice  runs: Login (work)  waits for: bob  waited by: bob  due: 2026-01-05  critical path  at risk (dependency due later, dependency past due)
  bob  idle  waits for: alice  waited by: alice  due: 2026-01-01  at risk (past due)
  carol  idle
`
	if got := runRenderCommand(t, home, "status", "--people", "--text"); got != want {
		t.Errorf("status --people =\n%s\nwant\n%s", got, want)
	}
	var data domain.NowView
	if err := json.Unmarshal([]byte(runRenderCommand(t, home, "status", "--people", "--json")), &data); err != nil || len(data.People) != 3 {
		t.Errorf("status --people --json = %+v, %v", data.People, err)
	}
}

func TestSupervisorTokensText(t *testing.T) {
	over := domain.ItemTokens{Workers: 1000, WorkersMissing: 1, Reviewers: 50, ReviewersMissing: 2, Supervisor: 400}
	const both = "workers at least 1000, 1 run reported no usage, reviewers at least 50, 2 runs reported no usage, supervisor 400"
	for want, tokens := range map[string]domain.ItemTokens{both: over, "workers 5, supervisor none assigned": {Workers: 5}} {
		if got := formatDossierView(encodeDossier(domain.DossierView{Tokens: tokens}), testTime); !strings.Contains(got, "Tokens:     "+want+"\n") {
			t.Errorf("show lacks %q: %s", want, got)
		}
	}
	var b strings.Builder
	writeTokenReport(&b, domain.TokenReport{SupervisorNotAssigned: new(int64(50))})
	if !strings.Contains(b.String(), "Supervisor tokens not assigned to an item: 50\n") {
		t.Errorf("efficiency: %s", b.String())
	}
}

// Nobody should read "landed" as "confirmed".
func TestLandedText(t *testing.T) {
	line := domain.StatusLine{Group: domain.StatusRunning, Why: "running", Stage: domain.StageReview,
		Role: domain.RunReviewer, Landed: true, Since: testTime}
	if got := runRenderCommand(t, statusLedger(t, line), "status", "--text"); !strings.Contains(got, "landed, not yet confirmed") {
		t.Errorf("status hides the landing:\n%s", got)
	}
	for state, want := range map[domain.DossierState]string{
		domain.DossierDelivered: "abc1234 on main (not yet confirmed)",
		domain.DossierCancelled: "abc1234 on main (stays there, never confirmed)",
		domain.DossierParked:    "abc1234 on main (stays there, never confirmed)",
	} {
		view := encodeDossier(domain.DossierView{Dossier: domain.Dossier{State: state},
			LandedCommits: []domain.LandedCommit{{Branch: "main", Commit: "abc1234"}}})
		if got := formatDossierView(view, testTime); !strings.Contains(got, want) {
			t.Errorf("%s: show lacks %q:\n%s", state, want, got)
		}
	}
}

func TestStatusResourceLineComesAndGoes(t *testing.T) {
	quota := domain.StatusLine{Group: domain.StatusQuota, Ref: "pool", Title: "model", Why: "quota_unknown", Since: testTime,
		PoolRunway: &domain.PoolRunway{Writers: domain.Unavailable[int]("measured quota remainder unavailable", testTime)}}
	blocked := &domain.CapacityShortages{
		Waiting: []domain.ResourceShortage{{Cause: domain.WaitCheckPlace, Items: 2, Longest: "O1.KR1.W1", Since: testTime.Add(-time.Hour)}},
		Fits:    []domain.RunRole{domain.RunWorker, domain.RunReviewer},
	}
	for _, shortage := range []*domain.CapacityShortages{blocked, nil} {
		home := testutil.SocketDir(t)
		view := domain.NowView{ContractVersion: domain.ReadContractVersion, AsOf: testTime, Status: []domain.StatusLine{quota}, Shortages: shortage}
		startCommandSocket(t, home, &operator{l0: &projection{view: view}, actor: testActor, clock: fixedClock{}})
		got := runRenderCommand(t, home, "status", "--text")
		brief := formatBrief(domain.L3Brief{AsOf: testTime, Shortages: shortage, Quota: []domain.StatusLine{quota}})
		for _, text := range []string{got, brief} {
			if strings.Contains(text, "Resources short now") != (shortage != nil) ||
				!strings.Contains(text, "writers until reset unavailable (measured quota remainder unavailable) · 0 running") {
				t.Fatal(text)
			}
			if shortage != nil && !strings.Contains(text, "check place (2 waiting, longest O1.KR1.W1 since 1h ago) · room for worker, reviewer") {
				t.Fatal(text)
			}
		}
	}
}

func TestNamedResourceLineInStatusAndShow(t *testing.T) {
	const report = `{"named_resources":{"node":{"compile":{"total":2,"held":2,"waiting":["run-1"]}}}}`
	var shortages domain.CapacityShortages
	if err := json.Unmarshal([]byte(report), &shortages); err != nil {
		t.Fatal(err)
	}
	var item domain.DossierView
	if err := json.Unmarshal([]byte(report), &item); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{resourceStatus(&shortages, testTime), formatDossierViewMode(encodeDossier(item), testTime, false)} {
		if !strings.Contains(text, "Resources short now · compile on node (2/2 held, waiting run-1)") {
			t.Fatalf("missing named resource shortage in %q", text)
		}
	}
}
