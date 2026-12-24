package kernel

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
)

// workFacts is one ledger snapshot of the work, shared by every view that says where it stands.
type workFacts struct {
	asOf     time.Time
	dossiers []domain.Dossier
	byID     map[domain.ID]domain.Dossier
	runs     []domain.Run
	asks     []domain.Ask // with their routing
	effects  []domain.SideEffect
	rows     []domain.AuditRow
	goals    domain.GoalsView
	facts    map[domain.ID]*dossierFacts
	released map[domain.ID]bool
	waits    []domain.DossierWait
	groups   []domain.InboxGroup
	members  []domain.TeamMember
}

func (s *service) readWork(ctx context.Context, r store.Reader, asOf time.Time, kinds ...domain.EventKind) (w workFacts, err error) {
	w.asOf = asOf
	if w.dossiers, err = r.Dossiers(ctx); err != nil {
		return w, err
	}
	w.byID = indexDossiers(w.dossiers)
	if w.runs, err = r.Runs(ctx, nil); err != nil {
		return w, err
	}
	if w.asks, err = r.Asks(ctx, nil); err != nil {
		return w, err
	}
	if err = routeAsks(ctx, r, w.asks, asOf); err != nil {
		return w, err
	}
	if w.rows, err = r.Audit(ctx, store.AuditFilter{Kinds: append(kinds,
		domain.EventDossierCreated, domain.EventDossierStateChanged, domain.EventDossierWaitingChanged,
		domain.EventDossierAutoParked, domain.EventDossierSteered, domain.EventDependencyChanged, domain.EventDossierFirstSet,
		domain.EventIntentRevised, domain.EventRunCompleted, domain.EventAskOpened,
		domain.EventHostedTokenUsage,
	)}); err != nil {
		return w, err
	}
	if w.goals, err = loadGoals(ctx, r, w.dossiers, nil, asOf); err != nil {
		return w, err
	}
	if w.effects, err = r.SideEffects(ctx, nil); err != nil {
		return w, err
	}
	if w.facts, err = collectFacts(ctx, r, w.dossiers, w.runs); err != nil {
		return w, err
	}
	holds, err := s.runHolds(ctx, r, w.runs, w.facts, asOf)
	if err != nil {
		return w, err
	}
	w.released, err = releasedDependencies(ctx, r, w.dossiers)
	if err != nil {
		return w, err
	}
	w.waits = dossierWaits(w.dossiers, w.rows, w.asks, w.effects, holds, w.released)
	if err = markCapabilityWaits(ctx, r, w.waits, w.byID); err != nil {
		return w, err
	}
	if w.members, err = r.TeamMembers(ctx); err != nil {
		return w, err
	}
	w.groups, err = s.inboxGroups(ctx, ownerInboxReader{r, w.asks}, asOf)
	return w, err
}

// statusLines gives every live item one line, and one to each pressing inbox entry that has no
// item of its own. An item's line carries the first entry that asks about it. Groups come in
// their order, the longest standing line first. explain completes the reasons of failed checks.
func statusLines(w workFacts) []domain.StatusLine {
	titles := dagTitles(w.goals.DAG)
	title := func(d domain.Dossier) string { return cmp.Or(titles[d.ID], d.DisplayTitle()) }
	waits := make(map[domain.ID]domain.DossierWait, len(w.waits))
	for _, wait := range w.waits {
		waits[wait.DossierID] = wait
	}
	messages := runMessages(w.rows)
	tokens := domain.TokensByItem(w.dossiers, w.runs, w.rows)
	var lines []*domain.StatusLine
	items := map[domain.ID]*domain.StatusLine{}
	add := func(d domain.Dossier) *domain.StatusLine {
		line := &domain.StatusLine{DossierID: d.ID, Handle: d.Handle.Handle, Title: title(d), Since: d.LastEventAt}
		if t := tokens[d.ID]; t.Over {
			line.Tokens = &t
		}
		items[d.ID] = line
		lines = append(lines, line)
		return line
	}
	for _, d := range w.dossiers {
		if !isRemainingDossier(d) {
			continue
		}
		line := add(d)
		f := cmp.Or(w.facts[d.ID], &dossierFacts{})
		place(line, d, waits[d.ID], f, messages)
		for _, id := range blockers(*line, d) {
			dep, known := w.byID[id]
			if !known {
				line.WaitsFor = append(line.WaitsFor, domain.StatusBlocker{DossierID: id, Title: string(id)})
			} else if dep.State != domain.DossierConfirmed && !w.released[dep.ID] {
				line.WaitsFor = append(line.WaitsFor, domain.StatusBlocker{DossierID: id, Handle: dep.Handle.Handle, Title: title(dep), State: dep.State})
			}
		}
	}

	entry := func(ref domain.ID, why, next, text string, since time.Time, dossiers ...domain.ID) *domain.StatusLine {
		var line *domain.StatusLine
		if len(dossiers) == 1 {
			if line = items[dossiers[0]]; line == nil {
				if d, ok := w.byID[dossiers[0]]; ok {
					line = add(d)
				}
			}
		}
		text = reasonText(text)
		if line == nil {
			line = &domain.StatusLine{Title: text}
			lines = append(lines, line)
			text = ""
		} else if line.Ref != "" {
			line.More++
			return line
		}
		line.Group, line.Ref, line.Why, line.Next, line.Question, line.Since = domain.StatusNeedsYou, ref, why, next, text, since
		return line
	}
	ask := func(a domain.Ask) {
		if line := entry(a.ID, "ask", "answer", a.Question, a.OpenedAt, a.DossierIDs...); line.Ref == a.ID {
			line.SupervisorSince, line.OwnerReason = a.SupervisorSince, a.OwnerReason
		}
	}
	for _, g := range w.groups {
		if !pressing(g) {
			continue
		}
		for _, a := range g.Asks {
			ask(a)
		}
		for _, a := range g.Alerts {
			if strings.HasPrefix(a.RootCauseKey, metrics.SupervisorTokensRoot) {
				continue // the item's line carries it as a note
			}
			entry(a.ID, "alert", "look", cmp.Or(a.Message, string(a.Kind)), a.OpenedAt, a.DossierIDs...)
		}
		if n := len(g.Findings); n > 0 && g.Findings[0].PassedOn() {
			since := slices.MinFunc(g.Findings, func(a, b domain.AuditFinding) int { return a.CreatedAt.Compare(b.CreatedAt) }).CreatedAt
			entry(g.Findings[0].ID, "finding", "decide", fmt.Sprintf("Audit findings on closed items that need a decision: %d", n), since, g.DossierIDs...)
			continue
		}
		for _, f := range g.Findings {
			entry(f.ID, "finding", "acknowledge", cmp.Or(f.RecommendedAction, string(f.Category)), f.CreatedAt, f.DossierID)
		}
	}
	for _, a := range w.asks {
		if a.SupervisorSince != nil { // the owner's inbox leaves it out, the supervisor needs it here
			ask(a)
		}
	}
	slices.SortFunc(lines, func(a, b *domain.StatusLine) int {
		return cmp.Or(cmp.Compare(slices.Index(domain.StatusGroups, a.Group), slices.Index(domain.StatusGroups, b.Group)),
			a.Since.Compare(b.Since), cmp.Compare(a.DossierID, b.DossierID), cmp.Compare(a.Ref, b.Ref))
	})
	out := make([]domain.StatusLine, len(lines))
	for i, line := range lines {
		out[i] = *line
	}
	return out
}

// pressing reports whether an inbox group is for its addressee now: every Ask, and
// alerts and findings of tier P0 or P1 (SPEC §7.4).
func pressing(g domain.InboxGroup) bool {
	return len(g.Asks) > 0 || g.Tier == domain.InboxP0 || g.Tier == domain.InboxP1
}

// place decides the group of a live item from its own state, before the inbox speaks.
func place(line *domain.StatusLine, d domain.Dossier, wait domain.DossierWait, f *dossierFacts, messages map[domain.ID]string) {
	line.WaitingOn, line.Detail = cmp.Or(wait.WaitingOn, d.WaitingOn), wait.Detail
	if !wait.Since.IsZero() {
		line.Since = wait.Since
	}
	steps := pipeline(d.State, d.WaitingOn, f)
	failed := slices.IndexFunc(steps, func(s domain.PipelineStep) bool { return s.Status == domain.PipelineFailed })
	stopped := failed >= 0 && explainStep(line, d, steps[failed], f, messages)
	active := activeRuns(f.runs)
	queued := slices.ContainsFunc(f.runs, func(r domain.Run) bool { return r.EndedAt == nil && r.LeaseEpoch == 0 })

	switch on := line.WaitingOn; {
	case on == domain.WaitHuman && d.State == domain.DossierDelivered:
		line.Group, line.Why, line.Next = domain.StatusNeedsYou, "decision", "approve"
	case on == domain.WaitHuman || on == domain.WaitL3:
		line.Group, line.Why, line.Next = domain.StatusNeedsYou, "decision", "decide"
	case d.State == domain.DossierParked:
		line.Group, line.Why, line.Next = domain.StatusStopped, "parked", "reactivate"
		if d.ParkReason != nil {
			line.Reason, line.ReasonUnavailable, line.Evidence = reasonText(d.ParkReason.Text), "", ""
			line.Until = d.ParkReason.ReactivateWhen
		}
		if on != domain.WaitNone && on != "" {
			line.Group, line.Next = domain.StatusWaiting, "resume"
		}
	case len(active) > 0:
		run := slices.MinFunc(active, func(a, b domain.Run) int {
			return cmp.Or(a.WorkStart().Compare(b.WorkStart()), cmp.Compare(a.ID, b.ID))
		})
		// What failed before is the reason for this run, not for a stop.
		line.Reason, line.ReasonUnavailable, line.Evidence = "", "", ""
		line.Group, line.Why, line.Stage, line.Since = domain.StatusRunning, "running", runStage(run.Role), run.WorkStart()
		at := slices.IndexFunc(steps, func(s domain.PipelineStep) bool { return s.Stage == line.Stage })
		line.Next = nextStage(steps[at+1:])
	case wait.CancelledDependency():
		line.Group, line.Why, line.Next = domain.StatusStopped, "waiting", "decide"
	case stopped && !queued && (on == "" || on == domain.WaitNone || on == domain.WaitL2):
		line.Group, line.Why, line.Next = domain.StatusStopped, "failed", "decide"
		if on == domain.WaitL2 {
			line.Next = "coordinate"
		} else if line.Stage == domain.StageVerify && headline(d.State, steps, on, nil, nil).FailureDisposition != "" {
			line.Group, line.Next = domain.StatusWaiting, "retry"
		}
	default:
		line.Group, line.Why, line.Next = domain.StatusWaiting, "waiting", "start"
		if stopped {
			line.Why, line.Next = "failed", "retry"
		} else if d.State == domain.DossierDelivered {
			line.Next = nextStage(steps)
		}
	}
}

// nextStage names the first of steps that is still to be done.
func nextStage(steps []domain.PipelineStep) string {
	for _, s := range steps {
		if s.Status != domain.PipelinePassed && s.Status != domain.PipelineSkipped {
			return string(s.Stage)
		}
	}
	return ""
}

// blockers lists the items that hold back a waiting one.
func blockers(line domain.StatusLine, d domain.Dossier) []domain.ID {
	switch {
	case line.Why != "waiting":
		return nil
	case line.WaitingOn == domain.WaitDeps:
		return d.Holding()
	case line.Detail != nil && line.Detail.Ref != "" && !strings.HasPrefix(line.Detail.Token, LimitWaitPrefix):
		return []domain.ID{line.Detail.Ref}
	}
	return nil
}

// explainStep says why a failed step stopped the item. It reports false for a failure that an
// earlier goal revision left behind.
func explainStep(line *domain.StatusLine, d domain.Dossier, step domain.PipelineStep, f *dossierFacts, messages map[domain.ID]string) bool {
	var text string
	if step.Stage == domain.StageReview && step.ReviewDecision != "" {
		vs := verdictsBy(f, false)
		v := vs[len(vs)-1]
		if v.IntentRev != d.Intent.Rev {
			return false
		}
		text = findingTitle(v.Reason)
	} else {
		if i := slices.IndexFunc(f.runs, func(r domain.Run) bool { return r.ID == step.RunID }); i >= 0 && f.runs[i].IntentRev != d.Intent.Rev {
			return false
		}
		text = conclusion(messages[step.RunID])
	}
	switch step.Stage {
	case domain.StageVerify:
		var failed []domain.ProbeResult
		for _, p := range f.probes {
			if p.RunID == step.RunID && p.Result != domain.VerificationPass {
				failed = append(failed, p)
			}
		}
		if len(failed) > 0 {
			first := slices.MinFunc(failed, func(a, b domain.ProbeResult) int { return cmp.Compare(a.CheckID, b.CheckID) })
			text, line.Evidence = string(first.CheckID), first.EvidenceSHA256
			if len(failed) > 1 {
				text += fmt.Sprintf(" (+%d)", len(failed)-1)
			}
		}
	case domain.StageMerge:
		for _, e := range f.effects {
			if e.RunID == step.RunID {
				text = cmp.Or(text, e.Reason)
			}
		}
	}
	line.Stage, line.Reason = step.Stage, reasonText(text)
	if line.Reason == "" {
		line.ReasonUnavailable = "stop_reason_not_recorded"
	}
	return true
}

// runMessages maps each finished run to the error message of its receipt.
func runMessages(rows []domain.AuditRow) map[domain.ID]string {
	out := map[domain.ID]string{}
	for _, row := range rows {
		if row.Kind != domain.EventRunCompleted {
			continue
		}
		for _, change := range row.Detail.Changes {
			var message string
			if change.Field == domain.ReceiptErrorMessageField && json.Unmarshal(change.After, &message) == nil {
				out[row.EntityID] = message
			}
		}
	}
	return out
}

// shortcutCounts counts the shortcuts of the runs that ended since from, or nothing when none failed.
func shortcutCounts(rows []domain.AuditRow, from time.Time) map[domain.Shortcut]domain.ShortcutCount {
	out, failed := map[domain.Shortcut]domain.ShortcutCount{}, false
	for _, row := range rows {
		if row.Kind != domain.EventRunCompleted || row.At.Before(from) {
			continue
		}
		for _, change := range row.Detail.Changes {
			var shortcuts map[domain.Shortcut]string
			if change.Field != domain.ReceiptShortcutsField || json.Unmarshal(change.After, &shortcuts) != nil {
				continue
			}
			for s, cause := range shortcuts {
				n := out[s]
				n.Tried++
				if cause != "" {
					n.Failed++
					failed = true
				}
				out[s] = n
			}
		}
	}
	if !failed {
		return nil
	}
	return out
}

var (
	terminalCodes  = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)
	paragraphBreak = regexp.MustCompile(`\n\s*\n`)
)

// reasonText makes text from evidence safe to show: redacted, one line, at most ReasonMax runes.
func reasonText(text string) string {
	text = redact(terminalCodes.ReplaceAllString(text, ""))
	words := strings.FieldsFunc(text, func(r rune) bool { return unicode.IsSpace(r) || !unicode.IsPrint(r) })
	return domain.Clip(strings.Join(words, " "), domain.ReasonMax)
}

// findingTitle is the first line of the reason of a rejection.
func findingTitle(reason string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(reason), "\n")
	return strings.ReplaceAll(strings.TrimLeft(line, "#*-> \t"), "**", "")
}

// conclusion is what a stopped run said last: its close-out when it wrote one, else its last paragraph.
func conclusion(message string) string {
	if c := domain.ParseApproachCloseout(message); c != nil && cmp.Or(c.Decision, c.Changed) != "" {
		return cmp.Or(c.Decision, c.Changed)
	}
	parts := paragraphBreak.Split(strings.TrimSpace(message), -1)
	return parts[len(parts)-1]
}

// explain adds to each failed check what its evidence says. It reads the artifact store, so it
// runs after the ledger snapshot is closed. Evidence never changes, so a text is read once.
func (s *service) explain(ctx context.Context, lines []domain.StatusLine) {
	for i := range lines {
		line := &lines[i]
		if line.Evidence == "" {
			continue
		}
		text, known := s.failures.Load(line.Evidence)
		if !known {
			_, body, err := s.artifactBody(ctx, line.Evidence)
			if err != nil {
				line.ReasonUnavailable = "evidence_unavailable"
				continue
			}
			text = reasonText(failureText(body))
			s.failures.Store(line.Evidence, text)
		}
		line.Reason = domain.Clip(line.Reason+": "+text.(string), domain.ReasonMax)
	}
}

type checkOutput struct {
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	Error    string `json:"error"`
}

// failureText reads the evidence of a failed check: the failed Go tests with the first lines of
// the first one's error, else why the check was judged a failure, else the first lines it printed.
func failureText(evidence []byte) string {
	var e struct {
		checkOutput
		Mutation   *struct{ Reason string }
		FailOnBase *struct {
			Delivery *checkOutput
			Reason   string
		} `json:"fail_on_base"`
	}
	if json.Unmarshal(evidence, &e) != nil {
		return firstLines(strings.Split(string(evidence), "\n"))
	}
	out, judged := e.checkOutput, ""
	if e.Mutation != nil {
		judged = e.Mutation.Reason
	}
	if e.FailOnBase != nil {
		judged = e.FailOnBase.Reason
		if e.FailOnBase.Delivery != nil {
			out = *e.FailOnBase.Delivery
		}
	}
	return cmp.Or(testFailures(out.Stdout+"\n"+out.Stderr), judged, out.Error,
		firstLines(strings.Split(out.Stderr+"\n"+out.Stdout, "\n")), fmt.Sprintf("exit code %d", out.ExitCode))
}

const namedTests = 5

func testFailures(output string) string {
	byPackage := plugin.FailingTests(output)
	var names []string
	for _, pkg := range slices.Sorted(maps.Keys(byPackage)) {
		names = append(names, byPackage[pkg]...)
	}
	if len(names) == 0 {
		return ""
	}
	text := strings.Join(names[:min(len(names), namedTests)], ", ")
	if len(names) > namedTests {
		text += fmt.Sprintf(" (+%d)", len(names)-namedTests)
	}
	// `go test` indents the error below the result line, and above it with -v.
	lines := strings.Split(output, "\n")
	at := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "--- FAIL: ") })
	from, to := at, at+1
	for from > 0 && strings.HasPrefix(lines[from-1], "    ") {
		from--
	}
	for to < len(lines) && (strings.HasPrefix(lines[to], "    ") || strings.HasPrefix(lines[to], "panic: ")) {
		to++
	}
	if detail := firstLines(append(slices.Clone(lines[at+1:to]), lines[from:at]...)); detail != "" {
		text += ": " + detail
	}
	return text
}

// firstLines joins the first three lines that say more than how a test run is structured.
func firstLines(lines []string) string {
	var kept []string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || len(kept) == 3 || strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "=== ") ||
			strings.HasPrefix(line, "ok ") || strings.HasPrefix(line, "ok\t") || strings.HasPrefix(line, "FAIL") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, " ")
}

// quotaLines says how much each pool has left.
func quotaLines(pools []domain.PoolSnapshot) []domain.StatusLine {
	lines := make([]domain.StatusLine, 0, len(pools))
	for _, p := range pools {
		line := domain.StatusLine{Group: domain.StatusQuota, Ref: p.ID, Title: p.Runtime, Since: p.UpdatedAt, Until: p.ResetsAt}
		switch fraction, units := p.RemainingFraction, p.RemainingUnits; {
		case p.Unavailable != "":
			line.Why, line.ReasonUnavailable, line.Until = "quota_unknown", p.Unavailable, nil
		case p.Circuit != "" && p.Circuit != domain.CircuitClosed:
			line.Why, line.Next, line.Until = "quota_paused", "retry", p.RetryAt
		case p.ReservePercent != nil && *p.ReservePercent == 100:
			line.Why = "quota_reserved"
		case fraction.Value != nil:
			line.Why, line.Left, line.Stale = "quota_left", fmt.Sprintf("%.0f%%", 100**fraction.Value), fraction.Stale
		case units.Value != nil:
			line.Why, line.Left, line.Stale = "quota_units", fmt.Sprint(*units.Value), units.Stale
		default:
			line.Why, line.ReasonUnavailable = "quota_unknown", cmp.Or(fraction.Unavailable, "missing")
		}
		if line.Until != nil && line.Next == "" {
			line.Next = "reset"
		}
		lines = append(lines, line)
	}
	slices.SortFunc(lines, func(a, b domain.StatusLine) int {
		return cmp.Or(cmp.Compare(a.Title, b.Title), cmp.Compare(a.Ref, b.Ref))
	})
	return lines
}

// peopleLines summarizes each member's running items, cross-member waits, earliest due date,
// critical path presence, and schedule risk from the shared ledger (SPEC §14.1, K4).
func peopleLines(w workFacts) []domain.PersonStatus {
	nodes := make(map[domain.ID]domain.DAGNode, len(w.goals.DAG))
	for _, n := range w.goals.DAG {
		nodes[n.DossierID] = n
	}
	titles := dagTitles(w.goals.DAG)
	title := func(d domain.Dossier) string { return cmp.Or(titles[d.ID], d.DisplayTitle()) }
	unreleased := func(id domain.ID) (domain.Dossier, bool) {
		dep, ok := w.byID[id]
		return dep, ok && dep.State != domain.DossierConfirmed && !w.released[dep.ID]
	}
	type acc struct {
		running              []domain.PersonItem
		waitsFor, waitedBy   map[domain.ID]bool
		nextDue              string
		critical, overdue    bool
		depLater, depOverdue bool
	}
	byMember := map[domain.ID]*acc{}
	ensure := func(id domain.ID) *acc {
		if id == "" {
			return nil
		}
		if a := byMember[id]; a != nil {
			return a
		}
		a := &acc{waitsFor: map[domain.ID]bool{}, waitedBy: map[domain.ID]bool{}}
		byMember[id] = a
		return a
	}
	for _, m := range w.members {
		ensure(m.ID)
	}
	addWait := func(waiter, target domain.ID) {
		if waiter != "" && target != "" && waiter != target {
			ensure(waiter).waitsFor[target] = true
			ensure(target).waitedBy[waiter] = true
		}
	}
	var walkDeps func(id domain.ID, seen map[domain.ID]bool, fn func(domain.Dossier))
	walkDeps = func(id domain.ID, seen map[domain.ID]bool, fn func(domain.Dossier)) {
		for _, depID := range w.byID[id].DependsOn {
			if seen[depID] {
				continue
			}
			if dep, ok := unreleased(depID); ok {
				seen[depID] = true
				fn(dep)
				walkDeps(depID, seen, fn)
			}
		}
	}
	for _, d := range w.dossiers {
		if !isRemainingDossier(d) {
			continue
		}
		a := ensure(d.Owner)
		if a == nil {
			continue
		}
		node := nodes[d.ID]
		a.critical = a.critical || node.OnCriticalPath
		if f := w.facts[d.ID]; f != nil {
			if active := activeRuns(f.runs); len(active) > 0 {
				run := slices.MinFunc(active, func(x, y domain.Run) int {
					return cmp.Or(x.WorkStart().Compare(y.WorkStart()), cmp.Compare(x.ID, y.ID))
				})
				a.running = append(a.running, domain.PersonItem{
					DossierID: d.ID, Handle: d.Handle.Handle, Title: title(d),
					Stage: runStage(run.Role), OnCriticalPath: node.OnCriticalPath,
				})
			}
		}
		for _, depID := range d.Holding() {
			if dep, ok := unreleased(depID); ok {
				addWait(d.Owner, dep.Owner)
			}
		}
		if dl := node.Deadline; dl != nil && dl.DueOn != "" {
			if a.nextDue == "" || dl.DueOn < a.nextDue {
				a.nextDue = dl.DueOn
			}
			a.overdue = a.overdue || dl.Overdue
		}
		walkDeps(d.ID, map[domain.ID]bool{d.ID: true}, func(dep domain.Dossier) {
			ddl := nodes[dep.ID].Deadline
			if ddl == nil || ddl.DueOn == "" {
				return
			}
			a.depOverdue = a.depOverdue || ddl.Overdue
			if dl := node.Deadline; dl != nil && dl.DueOn != "" && ddl.DueOn > dl.DueOn {
				a.depLater = true
			}
		})
	}
	var askRequester map[domain.ID]domain.ID
	for _, ask := range w.asks {
		if ask.State != domain.AskOpen || ask.Addressee == "" {
			continue
		}
		if domain.WorkRequestAsk(ask) {
			if askRequester == nil {
				askRequester = map[domain.ID]domain.ID{}
				for _, row := range w.rows {
					if row.Kind != domain.EventAskOpened {
						continue
					}
					if wr, ok, err := workRequestFromAudit(row); err == nil && ok && wr.Requester != "" {
						askRequester[row.EntityID] = wr.Requester
					}
				}
			}
			if req := askRequester[ask.ID]; req != "" {
				addWait(req, ask.Addressee)
			}
		}
		for _, id := range ask.DossierIDs {
			if d, ok := w.byID[id]; ok && isRemainingDossier(d) {
				addWait(d.Owner, ask.Addressee)
			}
		}
	}
	out := make([]domain.PersonStatus, 0, len(byMember))
	for _, id := range slices.Sorted(maps.Keys(byMember)) {
		a := byMember[id]
		slices.SortFunc(a.running, func(x, y domain.PersonItem) int {
			return cmp.Or(naturalCompare(x.Handle, y.Handle), cmp.Compare(x.Title, y.Title), cmp.Compare(x.DossierID, y.DossierID))
		})
		var risks []string
		for _, r := range []struct {
			on   bool
			code string
		}{{a.overdue, "overdue"}, {a.depLater, "dep_later"}, {a.depOverdue, "dep_overdue"}} {
			if r.on {
				risks = append(risks, r.code)
			}
		}
		out = append(out, domain.PersonStatus{
			Member: id, Running: a.running, WaitsFor: slices.Sorted(maps.Keys(a.waitsFor)),
			WaitedBy: slices.Sorted(maps.Keys(a.waitedBy)), NextDue: a.nextDue,
			OnCriticalPath: a.critical, AtRisk: len(risks) > 0, RiskReasons: risks,
		})
	}
	return out
}
