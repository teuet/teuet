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

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// workFacts is one ledger snapshot of the work, shared by every view that says where it stands.
type workFacts struct {
	asOf        time.Time
	dossiers    []domain.Dossier
	byID        map[domain.ID]domain.Dossier
	ids         []domain.ID // of items
	runs        []domain.Run
	asks        []domain.Ask // with their routing
	effects     []domain.SideEffect
	rows        []domain.AuditRow
	requesters  map[domain.ID]domain.ID // of the open requests for work, by Ask
	goals       domain.GoalsView
	krs         []domain.KeyResult
	landed      map[domain.ID]time.Time // latest landing by KR for status
	facts       map[domain.ID]*dossierFacts
	open        map[domain.ID]map[domain.ID]domain.DossierState // dependencies that hold their dependents
	waits       []domain.DossierWait
	runWaits    map[domain.ID]domain.DossierWait
	groups      []domain.InboxGroup
	members     []domain.TeamMember
	spaceOwner  domain.ID // whose the decisions are that name no person
	supervisors supervisors
	delegated   map[domain.ID]bool // deliveries that a grant lets the owner's supervisor approve
	titles      map[domain.ID]string
	mergeRuns   []domain.Run
	mergeItems  map[domain.ID]domain.Dossier
}

// readWaitFacts reads the inputs to waits without their history.
func readWaitFacts(ctx context.Context, r store.Reader, asks []domain.Ask, at time.Time, cached []domain.Dossier) (w workFacts, err error) {
	w.asOf, w.asks = at, asks
	if cached == nil {
		if w.dossiers, err = r.ActiveDossiers(ctx); err != nil {
			return w, err
		}
		cached = w.dossiers
	} else {
		for _, d := range cached {
			if !domain.TerminalState(d.State) {
				w.dossiers = append(w.dossiers, d)
			}
		}
	}
	w.byID = indexDossiers(cached)
	w.ids = dossierIDs(w.dossiers)
	if w.supervisors, err = readSupervisors(ctx, r, w.asOf); err != nil {
		return w, err
	}
	if err = w.supervisors.route(ctx, r, w.asks); err != nil {
		return w, err
	}
	if w.krs, err = r.KeyResults(ctx); err != nil {
		return w, err
	}
	if w.effects, err = r.SideEffects(ctx, store.SideEffectFilter{DossierIDs: w.ids}); err != nil {
		return w, err
	}
	w.open, err = openDependencies(ctx, r, w.dossiers, w.byID)
	return w, err
}

// recentRuns is how far back the budget, the quota runways and the shortcuts look at the runs of any item.
const recentRuns = 24 * time.Hour

// Status needs the active graph and the finished items named by a dependency,
// inbox entry or active run. Only the latest landing matters for each KR.
func (s *service) readLiveWork(ctx context.Context, r store.Reader, at time.Time, cached []domain.Dossier) (w workFacts, err error) {
	asks, err := r.PendingAsks(ctx)
	if err != nil {
		return w, err
	}
	if w, err = readWaitFacts(ctx, r, asks, at, cached); err != nil {
		return w, err
	}
	if w.runs, err = r.RunsOf(ctx, w.ids, w.asOf.Add(-recentRuns)); err != nil {
		return w, err
	}
	if w.requesters, err = workRequesters(ctx, r, w.asks); err != nil {
		return w, err
	}
	if err = w.readHistory(ctx, r); err != nil {
		return w, err
	}
	if err = s.loadStatusWaits(ctx, r, &w); err != nil {
		return w, err
	}
	if w.members, err = r.TeamMembers(ctx); err != nil {
		return w, err
	}
	if w.spaceOwner, err = spaceOwner(ctx, r); err != nil {
		return w, err
	}
	deadlines := deadlineReader{ctx, r, at, map[domain.ID]*time.Location{}}
	for i, kr := range w.krs {
		if w.krs[i].Deadline, err = deadlines.date(kr.DueOn, goalPerson(kr, w.members), kr.Closed); err != nil {
			return w, err
		}
	}
	w.groups, err = s.cfg.Inbox.Aggregate(ctx, routedAsks{r, w.asks}, at)
	if cached != nil || err != nil {
		w.dossiers = cached
		return w, err
	}
	if w.landed, err = r.KRLandings(ctx); err != nil {
		return w, err
	}
	var refs []domain.ID
	for _, g := range w.groups {
		refs = append(refs, g.DossierIDs...)
	}
	for _, run := range activeRuns(w.runs) {
		if run.DossierID != nil {
			refs = append(refs, *run.DossierID)
		}
	}
	for _, id := range refs {
		if err = loadStatusDossier(ctx, r, w.byID, id); err != nil {
			return w, err
		}
	}
	w.titles, err = itemStatusTitles(ctx, r, w.byID)
	return w, err
}

func (s *service) readStatusWork(ctx context.Context, r store.Reader, at time.Time) (w workFacts, err error) {
	if w, err = s.readLiveWork(ctx, r, at, nil); err != nil {
		return w, err
	}
	items := slices.Collect(maps.Values(w.byID))
	for i, d := range items {
		if title := w.titles[d.ID]; title != "" {
			items[i].Intent.Title = title
		}
	}
	w.goals, err = projectGoals(ctx, r, at, slices.Clone(w.krs), items, nil, w.open)
	return w, err
}

// readHistory reads the events of the items once, for their waits and for their pipelines.
func (w *workFacts) readHistory(ctx context.Context, r store.Reader) error {
	var rows []domain.AuditRow
	if len(w.ids) > 0 {
		kinds := slices.Concat(statusAuditKinds, pipelineAuditKinds)
		var err error
		if rows, err = r.Audit(ctx, store.AuditFilter{DossierIDs: w.ids, Kinds: kinds}); err != nil {
			return err
		}
	}
	for _, row := range rows {
		if slices.Contains(statusAuditKinds, row.Kind) {
			w.rows = append(w.rows, row)
		}
	}
	return w.collectFacts(ctx, r, rows)
}

var statusAuditKinds = []domain.EventKind{
	domain.EventDossierCreated, domain.EventDossierStateChanged, domain.EventDossierWaitingChanged,
	domain.EventDossierAutoParked, domain.EventDossierSteered, domain.EventDependencyChanged, domain.EventDossierFirstSet,
	domain.EventIntentRevised, domain.EventDossierReopened, domain.EventL2Decision, domain.EventAttemptRecorded,
	domain.EventRunCompleted,
}

func (s *service) loadStatusWaits(ctx context.Context, r store.Reader, w *workFacts) (err error) {
	asOf := w.asOf
	holds, runWaits, err := s.runHolds(ctx, r, w.dossiers, w.runs, w.facts, asOf)
	if err != nil {
		return err
	}
	w.runWaits = runWaits
	w.waits = dossierWaits(w.dossiers, w.rows, w.asks, w.krs, w.effects, holds, w.open, w.runs, asOf)
	if w.waits, err = overlayRoutingWaits(ctx, r, w.dossiers, w.waits, w.runs, asOf); err != nil {
		return err
	}
	if err = markCapabilityWaits(ctx, r, w.waits, w.byID); err != nil {
		return err
	}
	for _, wait := range w.waits {
		if f := w.facts[wait.DossierID]; f != nil {
			f.wait = &wait
			if wait.Detail.MergeBusy() {
				f.mergeWait = &wait
			}
		}
	}
	w.delegated = map[domain.ID]bool{}
	grants := grantReader{ctx, r}
	for _, wait := range w.waits {
		d := w.byID[wait.DossierID]
		if wait.WaitingOn != domain.WaitHuman || d.State != domain.DossierDelivered || !w.supervisors.assigned[d.Owner] {
			continue
		}
		supervisor := domain.Principal{ID: d.Owner, Kind: domain.PrincipalL3}
		grant, err := grants.accepting(supervisor, d, asOf)
		if err != nil {
			return err
		}
		w.delegated[d.ID] = grant != ""
	}
	return nil
}

// statusLines is the one place that decides what waits for a member and what for their supervisor,
// and why (SPEC §14.1); waitsForMember picks those lines out. Every live item has one line, and so has
// each pressing inbox entry of the member without an item of its own. An item's line carries the
// first decision about it: what only the person can settle, then questions and findings. Only what
// offers a choice now is a decision.
// Groups come in their order, the longest standing line first. explain completes the reasons of
// failed checks.
func statusLines(w workFacts, member domain.ID) []domain.StatusLine {
	return projectStatus(w, member, "")
}

func projectStatus(w workFacts, member, item domain.ID) []domain.StatusLine {
	title := func(d domain.Dossier) string { return cmp.Or(w.titles[d.ID], d.DisplayTitle()) }
	waits := make(map[domain.ID]domain.DossierWait, len(w.waits))
	for _, wait := range w.waits {
		waits[wait.DossierID] = wait
	}
	receipts := runStopReasons(w.rows)
	var lines []*domain.StatusLine
	items := map[domain.ID]*domain.StatusLine{}
	add := func(d domain.Dossier) *domain.StatusLine {
		line := &domain.StatusLine{DossierID: d.ID, Handle: d.Handle.Handle, Title: title(d), Since: d.LastEventAt}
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
		place(line, d, waits[d.ID], f, receipts, w.delegated[d.ID])
		if line.Group == domain.StatusNeedsYou || line.Group == domain.StatusSupervisor {
			line.Member = cmp.Or(waits[d.ID].For, d.Owner)
			if audit.Unowned(line.Member) {
				line.Member = w.spaceOwner
			}
		}
		for _, id := range blockers(*line, d) {
			dep, known := w.byID[id]
			if !known {
				line.WaitsFor = append(line.WaitsFor, domain.StatusBlocker{DossierID: id, Title: string(id)})
			} else if line.Detail.MergeBusy() || w.open[d.ID][id] != "" {
				line.WaitsFor = append(line.WaitsFor, domain.StatusBlocker{DossierID: id, Handle: dep.Handle.Handle, Title: title(dep), State: dep.State})
			}
		}
	}

	entry := func(group domain.StatusGroup, ref domain.ID, why, next, text string, since time.Time, dossiers ...domain.ID) *domain.StatusLine {
		if item != "" && (len(dossiers) != 1 || dossiers[0] != item) {
			return nil
		}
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
		} else if line.Ref != "" || group == domain.StatusSupervisor && line.Group == domain.StatusNeedsYou && line.WaitsForMember(member) {
			line.More++ // what only the person can settle stays in sight
			return nil
		}
		line.Group, line.Ref, line.Why, line.Next, line.Question, line.Since, line.Member = group, ref, why, next, text, since, member
		return line
	}
	// A slow or queued check is visible without turning its item into a decision.
	for _, g := range w.groups {
		if g.Addressee != member && !audit.Unowned(g.Addressee) {
			continue
		}
		for _, a := range g.Alerts {
			if a.Tier != domain.InboxFYI || a.Kind != domain.AlertMergeCheckSlow && a.Kind != domain.AlertDispatchStall {
				continue
			}
			for _, id := range a.DossierIDs {
				if line := items[id]; line != nil {
					line.CheckAlerts = append(line.CheckAlerts, reasonText(a.Message))
				}
			}
		}
	}
	groups := pressing(w.groups, member, w.spaceOwner)
	for _, group := range []domain.StatusGroup{domain.StatusNeedsYou, domain.StatusSupervisor} {
		person := group == domain.StatusNeedsYou
		for _, g := range groups {
			for _, a := range g.Asks {
				if a.NeedsPerson() != person {
					continue
				}
				if line := entry(group, a.ID, "ask", "answer", a.Question, a.OpenedAt, a.DossierIDs...); line != nil {
					line.Ask, line.SupervisorSince, line.OwnerReason = &a, a.SupervisorSince, a.OwnerReason
				}
			}
		}
		for _, g := range groups {
			for _, a := range g.Alerts {
				// The token waste alert is the one alert with an answer to choose.
				if a.Kind != domain.AlertTokenWaste || a.NeedsPerson() != person || item != "" {
					continue
				}
				message := redact(a.Message)
				if a.Answer != nil {
					message += fmt.Sprintf(" — earlier answer (%s by %s): %q", a.Answer.Option, a.Answer.By, a.Answer.Reason)
				}
				lines = append(lines, &domain.StatusLine{Group: group, Ref: a.ID,
					Why: "alert", Title: "Token waste", Question: message, Next: "answer_alert", Since: a.OpenedAt, Member: member})
			}
			if person {
				continue // findings go to the supervisor first
			}
			if n := len(g.Findings); n > 0 && g.Findings[0].PassedOn() {
				since := slices.MinFunc(g.Findings, func(a, b domain.AuditFinding) int { return a.CreatedAt.Compare(b.CreatedAt) }).CreatedAt
				line := entry(group, g.Findings[0].ID, "finding", "decide", fmt.Sprintf("Audit findings on closed items that need a decision: %d", n), since, g.DossierIDs...)
				if line != nil {
					line.Root = string(g.Addressee) + ":" + g.RootCauseKey
				}
				continue
			}
			for _, f := range g.Findings {
				entry(group, f.ID, "finding", "acknowledge", cmp.Or(f.RecommendedAction, string(f.Category)), f.CreatedAt, f.DossierID)
			}
		}
	}
	// Any other alert offers nothing to choose, so it is no decision: it is a note on the line of its
	// item, and one without such a line waits in its own.
	for _, g := range groups {
		for _, a := range g.Alerts {
			if a.Kind == domain.AlertTokenWaste || dispatch.RoutingRuleBlock(a.Message) { // the item's line carries the block
				continue
			}
			summary, _, _ := strings.Cut(cmp.Or(a.Message, string(a.Kind)), "\n\n")
			if len(a.DossierIDs) == 1 {
				if line := items[a.DossierIDs[0]]; line != nil {
					if text := reasonText(summary); !slices.Contains(line.CheckAlerts, text) {
						line.Notes = append(line.Notes, text)
					}
					continue
				}
			}
			if line := entry(domain.StatusWaiting, a.ID, "alert", "", summary, a.OpenedAt, a.DossierIDs...); line != nil {
				line.Member = ""
			}
		}
	}
	if item == "" {
		lines = append(lines, krLandedLines(w, member)...)
	}
	lines = slices.DeleteFunc(lines, func(l *domain.StatusLine) bool {
		if l.Group == domain.StatusSupervisor && l.WaitsForMember(member) && !w.supervisors.active(member, l.Since) {
			l.Group = domain.StatusNeedsYou // nobody else is there to settle it
		}
		if (l.Group != domain.StatusNeedsYou && l.Group != domain.StatusSupervisor) || l.WaitsForMember(member) {
			return false
		}
		l.Group = domain.StatusWaiting // for the other member
		return l.DossierID == ""
	})
	mergeRuns, mergeItems := w.runs, w.byID
	if w.mergeRuns != nil {
		mergeRuns, mergeItems = w.mergeRuns, w.mergeItems
	}
	fillMergeQueuePos(lines, mergeRuns, mergeItems)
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

// inboxOf keeps the groups that are member's or name nobody. A decision that names no person is
// the space owner's; a notice stays everybody's. A group left with nothing is dropped.
func inboxOf(groups []domain.InboxGroup, member, spaceOwner domain.ID) []domain.InboxGroup {
	groups = slices.DeleteFunc(slices.Clone(groups), func(g domain.InboxGroup) bool {
		return !audit.Unowned(g.Addressee) && g.Addressee != member
	})
	for i := range groups {
		if g := &groups[i]; audit.Unowned(g.Addressee) && spaceOwner != "" && member != spaceOwner {
			g.Asks, g.Findings = nil, nil
			g.Alerts = slices.DeleteFunc(slices.Clone(g.Alerts), func(a domain.Alert) bool { return a.Kind == domain.AlertTokenWaste })
		}
	}
	return slices.DeleteFunc(groups, func(g domain.InboxGroup) bool { return len(g.Asks)+len(g.Alerts)+len(g.Findings) == 0 })
}

// pressing picks the inbox groups that are for member now: every Ask, and alerts and findings of
// tier P0 or P1 (SPEC §7.4). A group that names nobody is for everybody, its decisions excepted.
func pressing(groups []domain.InboxGroup, member, spaceOwner domain.ID) []domain.InboxGroup {
	return slices.DeleteFunc(inboxOf(groups, member, spaceOwner), func(g domain.InboxGroup) bool {
		return len(g.Asks) == 0 && g.Tier != domain.InboxP0 && g.Tier != domain.InboxP1
	})
}

func waitsForMember(lines []domain.StatusLine, member domain.ID) []domain.StatusLine {
	return slices.DeleteFunc(lines, func(l domain.StatusLine) bool { return !l.WaitsForMember(member) })
}

// place decides the group of a live item from its own state, before the inbox speaks. A person's
// approval is theirs unless a grant delegated it to their supervisor, who settles every other stop.
func place(line *domain.StatusLine, d domain.Dossier, wait domain.DossierWait, f *dossierFacts, receipts map[domain.ID]runStopReason, delegated bool) {
	line.WaitingOn, line.Detail = cmp.Or(wait.WaitingOn, d.WaitingOn), wait.Detail
	if wait.Ask != nil && wait.Ask.SupervisorSince != nil {
		detail := domain.WaitDetail{}
		if line.Detail != nil {
			detail = *line.Detail
		}
		if detail.Ref == "" {
			detail.Ref = wait.Ask.ID
			line.Detail = &detail
		}
	}
	line.Until, line.UntilUnavailable = wait.Until, wait.UntilUnavailable
	if line.Detail != nil && line.Detail.MergeQueuePos > 0 {
		line.MergeQueuePos = line.Detail.MergeQueuePos
	}
	if !wait.Since.IsZero() {
		line.Since = wait.Since
	}
	line.Landed = len(landedCommits(d, f.effects, f.reopens)) > 0
	line.Return = f.openReturn()
	cur := f.present()
	rounds := domain.RunRounds(f.runs)
	attachQueued := func() {
		if q, ok := queuedRunForStatus(cur.runs, line.Stage); ok {
			line.Role, line.Round, line.Model = q.Role, rounds[q.ID], q.ModelName()
			if line.Model == "" && line.Detail != nil {
				line.Model = line.Detail.Model
			}
			if line.Detail.MergeBusy() && !q.QueuedAt.IsZero() {
				line.Since = q.QueuedAt
			}
		}
	}
	if line.Detail.MergeBusy() {
		line.Group, line.Why, line.Stage, line.Next = domain.StatusWaiting, "waiting", domain.StageMerge, string(domain.StageMerge)
		attachQueued()
		return
	}
	steps := pipeline(d.State, d.WaitingOn, f)
	failed := slices.IndexFunc(steps, func(s domain.PipelineStep) bool {
		return s.Stage != domain.StageFeedback && s.Status == domain.PipelineFailed
	})
	stopped := failed >= 0 && explainStep(line, d, steps[failed], cur, receipts)
	activeRun, hasActive := primaryActiveRun(cur.runs)
	queued := anyQueued(cur.runs)

	switch on := line.WaitingOn; {
	case wait.Detail != nil && dispatch.RoutingRuleBlock(wait.Detail.Token):
		line.Group, line.Why, line.Next = domain.StatusSupervisor, "waiting", ""
		line.Reason, line.ReasonUnavailable, line.Evidence = wait.Detail.Token, "", ""
	case on == domain.WaitHuman && d.State == domain.DossierDelivered:
		line.Group, line.Why, line.Next = domain.StatusNeedsYou, "decision", "approve"
		if delegated {
			line.Group = domain.StatusSupervisor
		}
	case on == domain.WaitHuman || on == domain.WaitL3:
		line.Group, line.Why, line.Next = domain.StatusSupervisor, "decision", "decide"
		if wait.Ask != nil && wait.Ask.NeedsPerson() || wait.Ask == nil && on == domain.WaitHuman {
			line.Group = domain.StatusNeedsYou
		}
	case d.State == domain.DossierParked:
		line.Group, line.Why, line.Next = domain.StatusSupervisor, "parked", "reactivate"
		if d.ParkReason != nil {
			line.Reason, line.ReasonUnavailable, line.Evidence = reasonText(d.ParkReason.Text), "", ""
		}
		if on != domain.WaitNone && on != "" {
			line.Group, line.Next = domain.StatusWaiting, "resume"
			attachQueued()
		}
	case hasActive:
		// What failed before is the reason for this run, not for a stop.
		line.Reason, line.ReasonUnavailable, line.Evidence = "", "", ""
		line.Group, line.Why, line.Stage, line.Since = domain.StatusRunning, "running", runStage(activeRun.Role), activeRun.WorkStart()
		line.Role, line.Round, line.Model = activeRun.Role, rounds[activeRun.ID], activeRun.ModelName()
		at := slices.IndexFunc(steps, func(s domain.PipelineStep) bool { return s.Stage == line.Stage })
		line.Next = nextStage(steps[at+1:])
	case wait.CancelledDependency():
		line.Group, line.Why, line.Next = domain.StatusSupervisor, "waiting", "decide"
	case stopped && !queued && (on == "" || on == domain.WaitNone || on == domain.WaitL2):
		line.Group, line.Why, line.Next = domain.StatusSupervisor, "failed", "decide"
		if on == domain.WaitL2 {
			line.Group, line.Next = domain.StatusWaiting, "coordinate" // L2 is at it
		} else if line.Stage == domain.StageVerify && headline(d.State, steps, on, nil, nil, f).FailureDisposition != "" {
			line.Group, line.Next = domain.StatusWaiting, "retry"
			attachQueued()
		}
	default:
		line.Group, line.Why, line.Next = domain.StatusWaiting, "waiting", "start"
		if wait.Detail != nil && strings.HasPrefix(wait.Detail.Token, WindowsWaitPrefix) {
			line.Next = ""
		} else if stopped {
			line.Why, line.Next = "failed", "retry"
		} else if d.State == domain.DossierDelivered {
			line.Next = nextStage(steps)
		}
		attachQueued()
	}
}

func queuedRunForStatus(runs []domain.Run, stage domain.PipelineStage) (domain.Run, bool) {
	var best, match domain.Run
	for _, r := range runs {
		if r.EndedAt != nil || r.LeaseEpoch != 0 || r.Kind == domain.KindShadow {
			continue
		}
		if best.ID == "" || cmp.Or(r.QueuedAt.Compare(best.QueuedAt), cmp.Compare(r.ID, best.ID)) < 0 {
			best = r
		}
		if stage != "" && runStage(r.Role) == stage {
			if match.ID == "" || cmp.Or(r.QueuedAt.Compare(match.QueuedAt), cmp.Compare(r.ID, match.ID)) < 0 {
				match = r
			}
		}
	}
	if match.ID != "" {
		return match, true
	}
	return best, best.ID != ""
}

func queuedMerge(r domain.Run) bool {
	return r.EndedAt == nil && r.LeaseEpoch == 0 && r.Kind != domain.KindShadow && r.Role == domain.RunMerge && r.DossierID != nil
}

// fillMergeQueuePos fills MergeQueuePos for waiting merge runs that did not already receive one
// from the scheduler's wait pass (for example when a node is free or in unit tests).
func fillMergeQueuePos(lines []*domain.StatusLine, runs []domain.Run, byID map[domain.ID]domain.Dossier) {
	var queued []domain.Run
	for _, r := range runs {
		if queuedMerge(r) {
			queued = append(queued, r)
		}
	}
	if len(queued) == 0 {
		return
	}
	slices.SortFunc(queued, func(a, b domain.Run) int {
		return cmp.Or(a.QueuedAt.Compare(b.QueuedAt), cmp.Compare(a.ID, b.ID))
	})
	repoCount := map[domain.ID]int{}
	posByDossier := map[domain.ID]int{}
	for _, r := range queued {
		d := byID[*r.DossierID]
		pos := 0
		for _, target := range d.RepoTargets {
			repoCount[target.RepoID]++
			pos = max(pos, repoCount[target.RepoID])
		}
		if pos == 0 {
			repoCount[""]++
			pos = repoCount[""]
		}
		if posByDossier[*r.DossierID] == 0 {
			posByDossier[*r.DossierID] = pos
		}
	}
	for _, l := range lines {
		if l.Group == domain.StatusWaiting && l.MergeQueuePos == 0 && l.DossierID != "" {
			if pos := posByDossier[l.DossierID]; pos > 0 {
				l.MergeQueuePos = pos
			}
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
func explainStep(line *domain.StatusLine, d domain.Dossier, step domain.PipelineStep, f *dossierFacts, receipts map[domain.ID]runStopReason) bool {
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
		text = conclusion(receipts[step.RunID].message)
	}
	switch step.Stage {
	case domain.StageVerify:
		var failed []domain.ProbeResult
		older := false
		for _, p := range f.probes {
			if p.RunID == step.RunID && p.Result != domain.VerificationPass {
				if d.Delivery == nil || p.DeliverySHA256 != d.Delivery.ArtifactSHA256 || p.IntentRev != d.Intent.Rev {
					older = true
					continue
				}
				failed = append(failed, p)
			}
		}
		if len(failed) == 0 && older {
			return false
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
	line.Stage, line.Reason = step.Stage, cmp.Or(reasonText(text), reasonText(receipts[step.RunID].code))
	if line.Reason == "" {
		line.ReasonUnavailable = "stop_reason_not_recorded"
	}
	return true
}

type runStopReason struct {
	message string
	code    string
}

// runStopReasons maps each finished run to the reason recorded with its receipt.
func runStopReasons(rows []domain.AuditRow) map[domain.ID]runStopReason {
	out := map[domain.ID]runStopReason{}
	for _, row := range rows {
		if row.Kind != domain.EventRunCompleted {
			continue
		}
		reason := runStopReason{code: row.Detail.ReasonCode}
		for _, change := range row.Detail.Changes {
			var message string
			if change.Field == domain.ReceiptErrorMessageField && json.Unmarshal(change.After, &message) == nil {
				reason.message = message
			}
		}
		out[row.EntityID] = reason
	}
	return out
}

// shortcutCounts counts the shortcuts of the runs that completed in rows, or nothing when none failed.
func shortcutCounts(rows []domain.AuditRow) map[domain.Shortcut]domain.ShortcutCount {
	out, failed := map[domain.Shortcut]domain.ShortcutCount{}, false
	for _, row := range rows {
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

// failureLine extracts the first telling line from a failed check's evidence artifact, cached by hash.
func (s *service) failureLine(ctx context.Context, hash domain.Hash) (string, bool) {
	if hash == "" {
		return "", false
	}
	if text, known := s.failures.Load(hash); known {
		return text.(string), true
	}
	_, body, err := s.artifactBody(ctx, hash)
	if err != nil {
		return "", false
	}
	text := failureText(body)
	s.failures.Store(hash, text)
	return text, true
}

// explain adds to each failed check what its evidence says. It reads the artifact store, so it
// runs after the ledger snapshot is closed. Evidence never changes, so a text is read once.
func (s *service) explain(ctx context.Context, lines []domain.StatusLine) {
	for i := range lines {
		line := &lines[i]
		if line.Evidence == "" {
			continue
		}
		text, ok := s.failureLine(ctx, line.Evidence)
		if !ok {
			line.ReasonUnavailable = "evidence_unavailable"
			continue
		}
		line.Reason = domain.Clip(line.Reason+": "+text, domain.ReasonMax)
	}
}

// quotaLines says how much each pool has left.
func quotaLines(pools []domain.PoolSnapshot) []domain.StatusLine {
	lines := make([]domain.StatusLine, 0, len(pools))
	for _, p := range pools {
		line := domain.StatusLine{Group: domain.StatusQuota, Ref: p.ID, Title: p.Runtime, Since: p.UpdatedAt, Until: p.ResetsAt, Windows: p.Windows}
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
	title := func(d domain.Dossier) string { return cmp.Or(w.titles[d.ID], d.DisplayTitle()) }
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
			if dep := w.byID[depID]; w.open[id][depID] != "" {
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
			if run, ok := primaryActiveRun(f.present().runs); ok {
				a.running = append(a.running, domain.PersonItem{
					DossierID: d.ID, Handle: d.Handle.Handle, Title: title(d),
					Stage: runStage(run.Role), OnCriticalPath: node.OnCriticalPath,
				})
			}
		}
		for _, depID := range d.Holding() {
			if dep := w.byID[depID]; w.open[d.ID][depID] != "" {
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
	for _, ask := range w.asks {
		if ask.State != domain.AskOpen || ask.Addressee == "" {
			continue
		}
		if domain.WorkRequestAsk(ask) {
			if req := w.requesters[ask.ID]; req != "" {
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
