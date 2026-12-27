package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func statusLedger(t *testing.T, lines ...domain.StatusLine) string {
	t.Helper()
	home := t.TempDir()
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

func TestHeldStackWaitText(t *testing.T) {
	const reason = "waits for the merge stack led by lead-001 to finish"
	since := testTime.Add(-16 * time.Minute)
	detail := &domain.WaitDetail{Token: domain.HeldStackWait, Ref: "id-dossier-lead-001"}
	line := domain.StatusLine{Group: domain.StatusWaiting, Why: "waiting", Detail: detail, Since: since}
	home := statusLedger(t, line)
	if got := runRenderCommand(t, home, "status", "--text"); !strings.Contains(got, reason+"  16m ago") {
		t.Errorf("status omits the stack wait and its age:\n%s", got)
	}
	view := domain.DossierView{Wait: &domain.DossierWait{Detail: detail, Since: since}}
	if got := formatDossierView(encodeDossier(view), testTime); !strings.Contains(got, reason+" since "+since.UTC().Format(time.RFC3339)) {
		t.Errorf("show omits the stack wait and its start:\n%s", got)
	}
}

func TestHeldRoundWaitText(t *testing.T) {
	deadline := testTime.Add(10 * time.Minute)
	detail := &domain.WaitDetail{Token: domain.HeldRoundWait, Ref: "id-dossier-lead-001", RunID: "id-run-test-002", Until: &deadline, Reason: "check inputs may change"}
	line := domain.StatusLine{Group: domain.StatusWaiting, Why: "waiting", Detail: detail, Since: testTime}
	view := encodeDossier(domain.DossierView{Wait: &domain.DossierWait{Detail: detail, Since: testTime}})
	view.Status = &line
	reason := "waits for merge checks " + shortID(detail.RunID) + " led by " + shortID(detail.Ref) +
		" because check inputs may change until " + deadline.UTC().Format(time.RFC3339) + " at the latest"
	home := statusLedger(t, line)
	for surface, text := range map[string]string{
		"status": runRenderCommand(t, home, "status", "--text"),
		"show":   formatDossierView(view, testTime),
	} {
		if strings.Count(text, reason) != 1 {
			t.Errorf("%s should identify the round and deadline once:\n%s", surface, text)
		}
	}
}

func TestStatusLines(t *testing.T) {
	ago := func(d time.Duration) time.Time { return testTime.Add(-d) }
	lines := []domain.StatusLine{
		{Group: domain.StatusNeedsYou, DossierID: "id-item-0000alice001", Ref: "id-ask-00000ask00001", Title: "Import", Why: "ask", Next: "answer", Question: "Which way?", More: 1, Since: ago(time.Hour)},
		{Group: domain.StatusNeedsYou, DossierID: "id-item-0000alice002", Title: "Export", Why: "decision", Next: "approve", Stage: domain.StageReview, Reason: "P1: lost row", Since: ago(time.Hour)},
		{Group: domain.StatusStopped, DossierID: "id-item-0000bob00001", Title: "Search", Why: "failed", Next: "decide", Stage: domain.StageVerify, Reason: "suite: TestAlice: a_test.go:12: got 1", Since: ago(3 * time.Hour)},
		{Group: domain.StatusStopped, DossierID: "id-item-0000bob00002", Title: "Index", Why: "failed", Next: "decide", Stage: domain.StageVerify, Reason: "suite", ReasonUnavailable: "evidence_unavailable", Since: ago(3 * time.Hour)},
		{Group: domain.StatusStopped, DossierID: "id-item-0000bob00003", Title: "Theme", Why: "parked", Next: "reactivate", Reason: "Later", Since: ago(48 * time.Hour)},
		{Group: domain.StatusRunning, DossierID: "id-item-0000bob00004", Title: "Login", Why: "running", Stage: domain.StageWork, Next: "verify", Since: ago(time.Minute)},
		{Group: domain.StatusWaiting, DossierID: "id-item-0000bob00005", Title: "Logout", Why: "waiting", WaitingOn: domain.WaitDeps, Next: "start", Since: ago(time.Minute),
			WaitsFor: []domain.StatusBlocker{{Title: "Login", State: domain.DossierRunning}, {Title: "Search", State: domain.DossierRunning}}},
		{Group: domain.StatusQuota, Ref: "pool-alice", Title: "codex", Why: "quota_left", Left: "40%", Next: "reset", Until: new(testTime.Add(2 * time.Hour)), Since: ago(time.Minute)},
	}
	want := `Status (as of 2026-01-02 03:04 UTC)

Needs you (2)
  Import [alice001]  asks: Which way? (+1)  1h ago  next: answer it  ` + "`teuet ask answer --ask ask00001 --option OPTION`" + `
  Export [alice002]  waits for a decision, review failed: P1: lost row  1h ago  next: approve or reject  ` + "`teuet approve alice002`" + `

Stopped (3)
  Search [bob00001]  verify failed: suite: TestAlice: a_test.go:12: got 1  3h ago  next: decide how it goes on  ` + "`teuet show bob00001`" + `
  Index [bob00002]  verify failed: suite (evidence unavailable)  3h ago  next: decide how it goes on  ` + "`teuet show bob00002`" + `
  Theme [bob00003]  parked: Later  2d ago  next: reactivate it  ` + "`teuet steer --dossier bob00003 --scope reactivate`" + `

Running (1)
  Login [bob00004]  work runs  1m ago  next: verify

Waiting (1)
  Logout [bob00005]  waits for "Login" (running), "Search" (running)  1m ago  next: starts by itself

Quota (1)
  codex [pool-alice]  40% left  1m ago  next: resets in 2h
`
	home := statusLedger(t, lines...)
	if got := runRenderCommand(t, home, "status", "--text"); got != want {
		t.Errorf("status =\n%s\nwant\n%s", got, want)
	}

	recent := runRenderCommand(t, home, "status", "--text", "--since", "90m")
	if strings.Contains(recent, "Search [") || strings.Contains(recent, "Stopped") || !strings.Contains(recent, "Import") || !strings.Contains(recent, "Login") {
		t.Errorf("status --since 90m =\n%s", recent)
	}
	var data domain.NowView
	if err := json.Unmarshal([]byte(runRenderCommand(t, home, "status", "--json", "--since", ago(time.Minute).Format(time.RFC3339))), &data); err != nil || len(data.Status) != 3 {
		t.Errorf("status --since in JSON = %+v, %v", data.Status, err)
	}

	woke := formatWaitResult(domain.WaitInboxResult{AsOf: testTime, Owner: "alice", Cursor: 7, Count: 1, Status: lines[2:3]})
	if line := strings.Split(want, "\n")[7]; !strings.Contains(woke, line+"\n") {
		t.Errorf("l3 wait = %q, want the line of the status %q", woke, line)
	}
}

// TestShowCarriesTheStatusLine: `teuet show` starts with the item's line and names its evidence;
// `dossier show` is JSON, also with --text.
func TestShowCarriesTheStatusLine(t *testing.T) {
	line := domain.StatusLine{Group: domain.StatusStopped, DossierID: "d-1", Title: "Search", Why: "failed", Next: "decide",
		Stage: domain.StageVerify, Reason: "suite: TestAlice", Evidence: "abc", Since: testTime.Add(-time.Hour)}
	k := newFleetKernelStub()
	k.dossierViewValue = domain.DossierView{AsOf: testTime, Dossier: domain.Dossier{ID: "d-1", Rev: 1}}
	k.nowValue = domain.NowView{AsOf: testTime, Status: []domain.StatusLine{line}}
	home := t.TempDir()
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
	home := t.TempDir()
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

func TestStatusCloseCommand(t *testing.T) {
	line := domain.StatusLine{Group: domain.StatusNeedsYou, Ref: "id-kr-000000kr000001", Title: "Ship v1", Why: "kr_landed", Next: "close", Since: testTime.Add(-time.Hour)}
	want := "Ship v1 [kr000001]  has no remaining work  1h ago  next: close it or add work  `teuet kr close kr000001`"
	if got := statusText(line, testTime); got != want {
		t.Errorf("statusText = %q, want %q", got, want)
	}
	woke := formatWaitResult(domain.WaitInboxResult{AsOf: testTime, Owner: "alice", Cursor: 1, Count: 1, Status: []domain.StatusLine{line}})
	if !strings.Contains(woke, "  "+want+"\n") {
		t.Errorf("l3 wait = %q, want %q", woke, want)
	}
	line.Group = domain.StatusWaiting
	if got := statusCommand(line); got != "" {
		t.Errorf("statusCommand for waiting line = %q, want empty", got)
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
	add(domain.StatusStopped, 10)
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
	for _, want := range []string{"Needs you (10)", "Stopped (10)", "Running (200)", "… 184 more, `teuet status --all`", "Waiting (30)", "… 30 more", "… 12 more"} {
		if !strings.Contains(text, want) {
			t.Errorf("status lacks %q:\n%s", want, text)
		}
	}
	if all := runRenderCommand(t, home, "status", "--text", "--all"); strings.Count(all, "Item [") != len(lines) || strings.Contains(all, " more") {
		t.Errorf("status --all shows %d of %d lines", strings.Count(all, "Item ["), len(lines))
	}
}

func TestStatusPeople(t *testing.T) {
	home := t.TempDir()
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
	over := domain.ItemTokens{Workers: 1000, WorkersMissing: 1, Supervisor: 400, Over: true}
	const both = "workers 1000 (1 rounds without a number), supervisor 400 (40%)"
	line := domain.StatusLine{Group: domain.StatusRunning, Title: "Login", Why: "running", Stage: domain.StageWork, Since: testTime}
	if got := statusText(line, testTime); strings.Contains(got, "supervisor") {
		t.Errorf("line without a note: %s", got)
	}
	line.Tokens = &over
	if got := statusText(line, testTime); !strings.Contains(got, "[supervisor over 30% of the workers' tokens: "+both+"]") {
		t.Errorf("line: %s", got)
	}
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
