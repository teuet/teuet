package cli

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/steer"
)

func pick(cond bool, yes, no string) string {
	if cond {
		return yes
	}
	return no
}

func relativeTime(t, now time.Time) string {
	if t.IsZero() {
		return "unknown"
	}
	if now.IsZero() {
		return t.UTC().Format("2006-01-02 15:04 UTC")
	}
	d := now.Sub(t)
	future := d < 0
	if future {
		d = -d
	}
	if d < time.Second {
		return pick(future, "now", "just now")
	}
	qty := fmt.Sprintf("%dd", int(d/(24*time.Hour)))
	switch {
	case d < time.Minute:
		qty = fmt.Sprintf("%ds", int(d/time.Second))
	case d < time.Hour:
		qty = fmt.Sprintf("%dm", int(d/time.Minute))
	case d < 24*time.Hour:
		qty = fmt.Sprintf("%dh", int(d/time.Hour))
	}
	return pick(future, "in "+qty, qty+" ago")
}

func nodeDisplayOrDash(id domain.ID) string { return pick(id == "", "-", nodeDisplayID(id)) }
func orDash(s string) string                { return pick(s == "", "-", s) }

func formatShortIDs(ids []domain.ID) string {
	return strings.Join(mapList(ids, shortID), ",")
}

// Without --all the status fits in 60 lines: running and waiting items claim room first so less
// important groups never cut them to a bare number, and landed goals collapse to one line.
const (
	statusScreenMax  = 60
	statusQuotaLines = 8
	shortGoalMax     = 160
	revGoalMax       = 100
)

var statusHeadings = map[domain.StatusGroup]string{
	domain.StatusNeedsYou: "Needs you", domain.StatusStopped: "Stopped", domain.StatusRunning: "Running",
	domain.StatusWaiting: "Waiting", domain.StatusQuota: "Quota",
}

func formatStatus(lines []domain.StatusLine, warnings []string, asOf time.Time, all bool, nodes *[]domain.NodeStatus) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Status (as of %s)\n", asOf.UTC().Format("2006-01-02 15:04 UTC"))
	headerLines := 1 + len(warnings)
	for _, w := range warnings {
		fmt.Fprintf(&b, "warning: %s\n", w)
	}
	var limitLines []string
	if nodes != nil {
		for _, n := range *nodes {
			if n.RunLimit != "" {
				limitLines = append(limitLines, fmt.Sprintf("  %s  %s\n", nodeDisplayID(n.ID), n.RunLimit))
			}
		}
	}
	statusOrder := []domain.StatusGroup{domain.StatusRunning, domain.StatusWaiting, domain.StatusNeedsYou, domain.StatusStopped, domain.StatusQuota}
	display := map[domain.StatusGroup][]string{}
	counts := map[domain.StatusGroup]int{}
	landedCount := 0
	nonEmpty := 0
	for _, group := range statusOrder {
		rows := slices.DeleteFunc(slices.Clone(lines), func(l domain.StatusLine) bool { return l.Group != group })
		if len(rows) == 0 {
			continue
		}
		nonEmpty++
		counts[group] = len(rows)
		for _, line := range rows {
			if group == domain.StatusNeedsYou && !all && line.Why == "kr_landed" {
				landedCount++
				continue
			}
			display[group] = append(display[group], statusText(line, asOf))
		}
		if group == domain.StatusNeedsYou && !all && landedCount > 0 {
			word := "goals have"
			if landedCount == 1 {
				word = "goal has"
			}
			display[group] = append(display[group], fmt.Sprintf("%d %s no remaining work  `teuet status --all`", landedCount, word))
		}
	}
	shown := map[domain.StatusGroup]int{}
	limitShown := len(limitLines)
	if all {
		for g, rows := range display {
			shown[g] = len(rows)
		}
	} else {
		// Each non-empty group takes a blank line, a heading, and at most one truncation line.
		budget := max(0, statusScreenMax-headerLines-nonEmpty*3)
		rLen, wLen := len(display[domain.StatusRunning]), len(display[domain.StatusWaiting])
		if rLen+wLen <= budget {
			shown[domain.StatusRunning], shown[domain.StatusWaiting] = rLen, wLen
			budget -= rLen + wLen
		} else {
			half := budget / 2
			wShow := min(wLen, half)
			rShow := min(rLen, budget-wShow)
			wShow = min(wLen, budget-rShow)
			shown[domain.StatusRunning], shown[domain.StatusWaiting] = rShow, wShow
			budget -= rShow + wShow
		}
		for _, g := range []domain.StatusGroup{domain.StatusNeedsYou, domain.StatusStopped} {
			n := min(len(display[g]), budget)
			shown[g] = n
			budget -= n
		}
		shown[domain.StatusQuota] = min(len(display[domain.StatusQuota]), min(budget, statusQuotaLines))
		budget -= shown[domain.StatusQuota]
		limitShown = min(len(limitLines), budget)
	}
	for _, group := range statusOrder {
		rows := display[group]
		if len(rows) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n%s (%d)\n", statusHeadings[group], counts[group])
		for _, text := range rows[:shown[group]] {
			fmt.Fprintf(&b, "  %s\n", text)
		}
		if rest := len(rows) - shown[group]; rest > 0 {
			if group == domain.StatusNeedsYou && !all && landedCount > 1 {
				rest += landedCount - 1
			}
			fmt.Fprintf(&b, "  … %d more, `teuet status --all`\n", rest)
		}
	}
	for _, line := range limitLines[:limitShown] {
		b.WriteString(line)
	}
	if len(lines) == 0 {
		b.WriteString("Nothing to show\n")
	}
	return b.String()
}

// shortcutsText is one warning about the shortcuts of the last 24 hours, or none when none failed.
func shortcutsText(counts map[domain.Shortcut]domain.ShortcutCount) []string {
	if len(counts) == 0 {
		return nil
	}
	repair, resume := counts[domain.ShortcutRepair], counts[domain.ShortcutResume]
	return []string{fmt.Sprintf("failed in the last 24 hours: %d of %d repairs by the reviewer, %d of %d continued sessions; `teuet show <item>` has the causes",
		repair.Failed, repair.Tried, resume.Failed, resume.Tried)}
}

var riskWords = map[string]string{
	"overdue": "past due", "dep_later": "dependency due later", "dep_overdue": "dependency past due",
}

func formatPeople(people []domain.PersonStatus, asOf time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "People (as of %s)\n", asOf.UTC().Format("2006-01-02 15:04 UTC"))
	if len(people) == 0 {
		b.WriteString("No members\n")
		return b.String()
	}
	for _, p := range people {
		parts := []string{string(p.Member)}
		if len(p.Running) > 0 {
			parts = append(parts, "runs: "+strings.Join(mapList(p.Running, func(it domain.PersonItem) string {
				if it.Stage != "" {
					return fmt.Sprintf("%s (%s)", it.Title, it.Stage)
				}
				return it.Title
			}), ", "))
		} else {
			parts = append(parts, "idle")
		}
		if len(p.WaitsFor) > 0 {
			parts = append(parts, "waits for: "+strings.Join(mapList(p.WaitsFor, func(id domain.ID) string { return string(id) }), ", "))
		}
		if len(p.WaitedBy) > 0 {
			parts = append(parts, "waited by: "+strings.Join(mapList(p.WaitedBy, func(id domain.ID) string { return string(id) }), ", "))
		}
		if p.NextDue != "" {
			parts = append(parts, "due: "+p.NextDue)
		}
		if p.OnCriticalPath {
			parts = append(parts, "critical path")
		}
		if p.AtRisk {
			reasons := mapList(p.RiskReasons, func(code string) string { return cmp.Or(riskWords[code], code) })
			parts = append(parts, "at risk ("+strings.Join(reasons, ", ")+")")
		}
		fmt.Fprintf(&b, "  %s\n", strings.Join(parts, "  "))
	}
	return b.String()
}

var statusWhys = map[string]string{
	"ask": "asks", "kr_landed": "has no remaining work", "alert": "alert", "finding": "audit finding", "decision": "waits for a decision",
	"parked": "parked", "question_settled": "something happened; its question is settled", "quota_reserved": "reserved completely", "quota_paused": "paused", "quota_unknown": "unknown",
}

var statusNexts = map[string]string{
	"answer": "answer it", "answer_alert": "answer changed or accepted", "approve": "approve or reject", "decide": "decide how it goes on", "look": "look into it",
	"acknowledge": "acknowledge or dismiss it", "close": "close it or add work", "coordinate": "the coordinator decides", "reactivate": "reactivate it",
	"resume": "resumes", "start": "starts by itself", "retry": "tries again", "reset": "resets",
}

func runLabel(role domain.RunRole, round int, model string) string {
	if role == "" {
		return ""
	}
	label := string(role)
	if round > 0 {
		label += fmt.Sprintf(" #%d", round)
	}
	if model != "" {
		label += " (" + model + ")"
	}
	return label
}

// statusText is one line of the status: title, short ID, why it stands there, for how long, what
// comes next, and the command where the reader can act.
func statusText(l domain.StatusLine, asOf time.Time) string {
	why := statusWhys[l.Why]
	switch l.Why {
	case "failed":
		why = string(l.Stage) + " failed"
	case "running":
		if label := runLabel(l.Role, l.Round, l.Model); label != "" {
			why = label + " runs"
		} else {
			why = string(l.Stage) + " runs"
		}
		if l.WaitingOn == domain.WaitExternal || l.Detail != nil && l.Detail.Token == domain.ReviewWaitingForChecks {
			if reason := routingWaitText(&domain.DossierWait{Detail: l.Detail}); reason != "" {
				why += ", " + reason
			}
		}
	case "waiting":
		why = "waits for " + cmp.Or(waitingOnWords[l.WaitingOn], string(l.WaitingOn))
		if l.Detail.HeldStack() {
			why = heldStackWaitText(l.Detail)
		} else if l.Detail.HeldRound() {
			why = heldRoundWaitText(l.Detail)
		} else if l.Detail.MergeBusy() {
			title := shortID(l.Detail.Ref)
			if len(l.WaitsFor) > 0 {
				title = cmp.Or(l.WaitsFor[0].Title, title)
			}
			why = "waits for the preceding merge to finish"
			if title != "" {
				why = fmt.Sprintf("waits for %q to finish merging", title)
			}
		} else if len(l.WaitsFor) > 0 {
			why = "waits for " + strings.Join(mapList(l.WaitsFor, func(b domain.StatusBlocker) string {
				return fmt.Sprintf("%q (%s)", b.Title, cmp.Or(string(b.State), "not in this ledger"))
			}), ", ")
		} else if reason := routingWaitText(&domain.DossierWait{Detail: l.Detail}); reason != "" {
			why = reason
		}
		if l.MergeQueuePos > 0 {
			why += fmt.Sprintf(" (merge queue #%d)", l.MergeQueuePos)
		}
		if label := runLabel(l.Role, l.Round, l.Model); label != "" {
			why = label + "  " + why
		}
	case "decision":
		if l.Stage != "" {
			why += ", " + string(l.Stage) + " failed"
		}
	case "quota_left":
		why = l.Left + " left"
	case "quota_units":
		why = l.Left + " units left"
	}
	if l.Group == domain.StatusWaiting && l.Member != "" {
		why += " by " + string(l.Member)
	}
	if l.Question != "" {
		why += ": " + l.Question
	}
	if l.More > 0 {
		why += fmt.Sprintf(" (+%d)", l.More)
	}
	if l.SupervisorSince != nil {
		why += ", with the supervisor since " + l.SupervisorSince.UTC().Format(time.RFC3339)
	} else if l.OwnerReason != "" {
		why += ", " + l.OwnerReason
	}
	if l.Reason != "" && l.Reason != why {
		why += ": " + l.Reason
	}
	if l.ReasonUnavailable != "" {
		why += " (" + strings.ReplaceAll(l.ReasonUnavailable, "_", " ") + ")"
	}
	if l.Stale {
		why += " [stale]"
	}
	if l.Tokens != nil {
		why += fmt.Sprintf(" [supervisor over %d%% of the workers' tokens: %s]", domain.SupervisorTokenPercent, l.Tokens)
	}
	id := shortID(cmp.Or(l.DossierID, l.Ref))
	if l.Group == domain.StatusQuota {
		id = nodeDisplayID(l.Ref)
	}
	text := fmt.Sprintf("%s [%s]  %s  %s", l.Title, id, why, relativeTime(l.Since, asOf))
	if next := cmp.Or(statusNexts[l.Next], l.Next); next != "" {
		text += "  next: " + next
		if l.Until != nil {
			text += " " + relativeTime(*l.Until, asOf)
		}
	}
	if command := statusCommand(l); command != "" {
		text += "  `" + command + "`"
	}
	return text
}

var waitingOnWords = map[domain.WaitingOn]string{
	"": "a node", domain.WaitNone: "its turn", domain.WaitDeps: "other items", domain.WaitNode: "a node",
	domain.WaitQuota: "quota", domain.WaitL2: "the coordinator", domain.WaitExternal: "an outside system", domain.WaitTime: "its time",
}

func statusCommand(l domain.StatusLine) string {
	item, ref := shortID(l.DossierID), shortID(l.Ref)
	switch {
	case l.Group == domain.StatusWaiting: // for somebody else
		return ""
	case l.Next == "answer_alert":
		return "teuet ask answer --alert " + ref + " --option OPTION --reason SENTENCE"
	case l.Next == "answer":
		return "teuet ask answer --ask " + ref + " --option OPTION"
	case l.Next == "acknowledge":
		return "teuet finding ack " + ref
	case l.Next == "close" && ref != "":
		return "teuet kr close " + ref
	case item == "":
		return ""
	case l.Next == "approve":
		return "teuet approve " + item
	case l.Next == "reactivate":
		return "teuet steer --dossier " + item + " --scope reactivate"
	case l.Next == "decide" || l.Next == "look":
		return "teuet show " + item
	}
	return ""
}

func dossierSection[T any](b *strings.Builder, title string, items []T, write func(T)) {
	if len(items) == 0 {
		return
	}
	fmt.Fprintf(b, "  %s (%d):\n", title, len(items))
	for _, item := range items {
		write(item)
	}
}

func formatDossierHeader(view domain.DossierView) string {
	d := view.Dossier
	var b strings.Builder
	fmt.Fprintf(&b, "Dossier %s (rev %d)\n", shortID(d.ID), d.Rev)
	if d.Handle.Handle != "" {
		fmt.Fprintf(&b, "  Handle:     %s\n", d.Handle.Handle)
	}
	waiting := d.WaitingOn
	if view.Wait != nil {
		waiting = view.Wait.WaitingOn
	}
	if waiting != "" && waiting != domain.WaitNone {
		fmt.Fprintf(&b, "  State:      %s (waiting_on: %s)\n", d.State, waiting)
	} else {
		fmt.Fprintf(&b, "  State:      %s\n", d.State)
	}
	return b.String()
}

func oneLineGoal(goal string, limit int) (string, bool) {
	trimmed := strings.TrimSpace(goal)
	first, rest, hasNL := strings.Cut(trimmed, "\n")
	first = strings.TrimSpace(first)
	clipped := hasNL && strings.TrimSpace(rest) != ""
	if len([]rune(first)) > limit {
		first = domain.Clip(first, limit)
		clipped = true
	}
	return first, clipped
}

func formatDossierBody(view domain.DossierView, now time.Time, all bool) string {
	d := view.Dossier
	var b strings.Builder
	if len(view.NotesAfterDelivery) > 0 {
		b.WriteString("  Messages this delivery did not take into account\n")
		for _, note := range view.NotesAfterDelivery {
			fmt.Fprintf(&b, "    %s — %s\n", note.Author, *note.Payload.Note)
		}
	}
	if view.ReopenedCount > 0 {
		fmt.Fprintf(&b, "  Reopened:   %d\n", view.ReopenedCount)
	}
	if d.Deadline != nil {
		fmt.Fprintf(&b, "  %s\n", strings.TrimSpace(deadlineText(d.Deadline)))
	}
	var meta []string
	if d.KRID != "" {
		meta = append(meta, "KR: "+shortID(d.KRID))
	}
	if d.Owner != "" {
		meta = append(meta, "Owner: "+string(d.Owner))
	}
	if d.ComplexityTier != nil {
		meta = append(meta, "Complexity: "+string(*d.ComplexityTier))
	}
	if d.Priority != nil {
		meta = append(meta, fmt.Sprintf("Priority: %d", *d.Priority))
	}
	if d.MinModelTier != nil {
		meta = append(meta, "MinTier: "+string(*d.MinModelTier))
	}
	if len(d.RequiredCapabilities) > 0 {
		meta = append(meta, "Routing: "+domain.RoutingWords(d.RequiredCapabilities))
	}
	if d.TaskType != "" {
		meta = append(meta, "TaskType: "+d.TaskType)
	}
	if len(d.Tags) > 0 {
		meta = append(meta, "Tags: "+strings.Join(d.Tags, ","))
	}
	if d.PolicyPackVer != "" {
		meta = append(meta, "Policy: "+d.PolicyPackVer)
	}
	if len(meta) > 0 {
		fmt.Fprintf(&b, "  %s\n", strings.Join(meta, "  "))
	}
	if d.Intent.Goal != "" || d.Intent.Rev > 0 {
		goal := d.Intent.Goal
		if !all {
			if short, clipped := oneLineGoal(goal, shortGoalMax); clipped {
				goal = fmt.Sprintf("%s … (`teuet show --all %s` for full goal)", short, shortID(d.ID))
			} else {
				goal = short
			}
		}
		fmt.Fprintf(&b, "  Goal:       %s (intent rev %d)\n", goal, d.Intent.Rev)
	}
	if len(d.Intent.Acceptance) > 0 {
		b.WriteString("  Checks:\n")
		for _, c := range d.Intent.Acceptance {
			fmt.Fprintf(&b, "    - %s [%s, %s]: %s\n", c.ID, c.Kind, pick(c.Required, "required", "optional"), c.Spec)
		}
	}
	if d.Approach != "" {
		fmt.Fprintf(&b, "  Approach:   %s\n", d.Approach)
	}
	if len(d.DependsOn) > 0 {
		fmt.Fprintf(&b, "  Depends on: %s\n", formatShortIDs(d.DependsOn))
	}
	if len(d.MergeAfter) > 0 {
		fmt.Fprintf(&b, "  Merge after: %s\n", formatShortIDs(d.MergeAfter))
	}
	if len(d.RepoTargets) > 0 {
		targets := mapList(d.RepoTargets, func(t domain.RepoTarget) string {
			text := shortID(t.RepoID)
			if t.Branch != "" {
				text += " on " + strings.TrimPrefix(t.Branch, "refs/heads/")
			}
			if len(t.PathsHint) > 0 {
				text += " (" + strings.Join(t.PathsHint, ", ") + ")"
			}
			return text
		})
		fmt.Fprintf(&b, "  Targets:    %s\n", strings.Join(targets, "; "))
	} else {
		fmt.Fprintf(&b, "  Targets:    %s\n", noTargetText)
	}
	if caps := capsText(d.Budget); caps != "" {
		fmt.Fprintf(&b, "  Budget:     %s\n", caps)
	}
	if d.Delivery != nil {
		fmt.Fprintf(&b, "  Delivery:   %s (intent rev %d, %s)",
			shortHash(d.Delivery.ArtifactSHA256), d.Delivery.IntentRev, relativeTime(d.Delivery.DeliveredAt, now))
		if c := view.Change; c != nil && c.Closeout != nil && c.Closeout.Changed == kernel.ChangedOutside {
			b.WriteString("  " + kernel.ChangedOutside)
		}
		b.WriteByte('\n')
	}
	if d.ParkReason != nil {
		fmt.Fprintf(&b, "  Parked:     %s (%s)", d.ParkReason.Text, d.ParkReason.Kind)
		if d.ParkReason.ReactivateWhen != nil {
			fmt.Fprintf(&b, ", reactivate %s", relativeTime(*d.ParkReason.ReactivateWhen, now))
		}
		b.WriteByte('\n')
	}
	if d.ConfirmedAt != nil {
		fmt.Fprintf(&b, "  Confirmed:  %s", relativeTime(*d.ConfirmedAt, now))
		if d.ConfirmBasis != nil {
			fmt.Fprintf(&b, " (basis: %s)", *d.ConfirmBasis)
		}
		b.WriteByte('\n')
	}
	var times []string
	if !d.LastEventAt.IsZero() {
		times = append(times, "updated "+relativeTime(d.LastEventAt, now))
	}
	if !d.CreatedAt.IsZero() {
		times = append(times, "created "+relativeTime(d.CreatedAt, now))
	}
	if len(times) > 0 {
		fmt.Fprintf(&b, "  Activity:   %s\n", strings.Join(times, ", "))
	}
	return b.String()
}

func orderText(state domain.DossierState, on *domain.WaitDetail) string {
	return fmt.Sprintf("%s after %s (%s)", pick(state == domain.DossierDelivered, "merge", "start"), shortID(on.Ref), on.Token)
}

// alsoOrdered words the order that holds an item beside its main wait.
func alsoOrdered(w *domain.DossierWait) string {
	if w == nil || w.WaitingOn == domain.WaitDeps || w.SecondaryDetail == nil || w.SecondaryDetail.Ref == "" {
		return ""
	}
	return orderText(w.State, w.SecondaryDetail)
}

func routingWaitText(w *domain.DossierWait) string {
	if w == nil || w.Detail == nil {
		return ""
	}
	token := w.Detail.Token
	if w.Detail.HeldRound() {
		return heldRoundWaitText(w.Detail)
	}
	if w.Detail.HeldStack() {
		return heldStackWaitText(w.Detail) + " since " + w.Since.UTC().Format(time.RFC3339)
	}
	if w.WaitingOn == domain.WaitDeps && w.Detail.Ref != "" && !w.CancelledDependency() {
		return orderText(w.State, w.Detail)
	}
	if strings.Contains(token, ": a newer version is ") {
		return token
	}
	if limit, ok := strings.CutPrefix(token, kernel.LimitWaitPrefix); ok {
		scope, most, _ := strings.Cut(limit, ":")
		text := fmt.Sprintf("limit %s of %s reached", most, nodeDisplayID(domain.ID(scope)))
		if w.Detail.Ref != "" {
			text += " (set by " + string(w.Detail.Ref) + ")"
		}
		return text
	}
	if strings.HasPrefix(token, "waiting for ") || token == "no machine online" || strings.HasPrefix(token, dispatch.RepoWaitPrefix) || strings.HasPrefix(token, dispatch.VendorWaitPrefix) ||
		strings.HasPrefix(token, kernel.CapabilityWaitPrefix) || strings.HasPrefix(token, kernel.WindowsWaitPrefix) || token == kernel.NoModelWait ||
		strings.HasPrefix(token, dispatch.RoutingBlockPrefix) ||
		token == domain.ApprovalWait || token == domain.ReviewWaitingForChecks || strings.Contains(token, " does not know the model ") || strings.Contains(token, " reads quota for ") {
		return token
	}
	if detail, ok := strings.CutPrefix(token, string(dispatch.RejectModelTier)+": "); ok {
		return "Model tier unavailable (" + detail + ")"
	}
	return ""
}

func heldRoundWaitText(detail *domain.WaitDetail) string {
	text := "waits for merge checks " + shortID(detail.RunID) + " led by " + shortID(detail.Ref)
	if detail.Reason != "" {
		text += " because " + detail.Reason
	}
	if detail.Until != nil {
		text += " until " + detail.Until.UTC().Format(time.RFC3339) + " at the latest"
	}
	return text
}

func heldStackWaitText(detail *domain.WaitDetail) string {
	if detail.Reason != "" {
		return "waits for " + detail.Reason + " in merge stack " + shortID(detail.RunID)
	}
	text := "waits for the merge stack led by " + shortID(detail.Ref) + " to finish"
	if detail.RunID != "" {
		text += " (" + shortID(detail.RunID) + ")"
	}
	return text
}

func formatRunTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}

func formatRunTimePtr(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return formatRunTime(*t)
}

func formatProbeTime(p domain.ProbeResult) string {
	if p.DurationMs != nil {
		ms := *p.DurationMs
		if ms < 1000 {
			return fmt.Sprintf("%dms", ms)
		}
		d := time.Duration(ms) * time.Millisecond
		if d < time.Minute {
			return fmt.Sprintf("%.1fs", d.Seconds())
		}
		return d.Round(time.Second).String()
	}
	return formatRunTime(p.RecordedAt)
}

func runModelDisplay(r runJSON) string {
	if r.Model != nil && *r.Model != "" {
		return *r.Model
	}
	return cmp.Or(r.Runtime, "-")
}

func formatDossierView(view dossierJSON, now time.Time) string {
	return formatDossierViewMode(view, now, false)
}

func formatDossierViewMode(view dossierJSON, now time.Time, all bool) string {
	var b strings.Builder
	asOf := view.AsOf
	if asOf.IsZero() {
		asOf = now
	}
	var status string
	if view.Status != nil {
		status = statusText(*view.Status, asOf)
		fmt.Fprintln(&b, status)
		if view.Status.Evidence != "" {
			fmt.Fprintf(&b, "  Evidence:   /api/v1/artifacts/%s\n", view.Status.Evidence)
		}
	}
	b.WriteString(formatDossierHeader(view.DossierView))
	if reason := routingWaitText(view.Wait); reason != "" &&
		(view.Status == nil || view.Status.Reason != reason && !(view.Wait.Detail.HeldRound() && view.Status.Detail.HeldRound())) &&
		(reason != domain.ReviewWaitingForChecks || !strings.Contains(status, reason)) {
		fmt.Fprintf(&b, "  Reason:     %s\n", reason)
	}
	if also := alsoOrdered(view.Wait); also != "" {
		fmt.Fprintf(&b, "  Also waits: %s\n", also)
	}

	runs := slices.Clone(view.Runs)
	slices.SortFunc(runs, func(a, b runJSON) int {
		return cmp.Or(a.QueuedAt.Compare(b.QueuedAt), cmp.Compare(a.ID, b.ID))
	})
	probesByRun := map[domain.ID][]domain.ProbeResult{}
	for _, p := range view.ProbeResults {
		if p.RunID != "" {
			probesByRun[p.RunID] = append(probesByRun[p.RunID], p)
		}
	}
	for id := range probesByRun {
		slices.SortFunc(probesByRun[id], func(a, b domain.ProbeResult) int {
			return cmp.Or(cmp.Compare(a.CheckID, b.CheckID), a.RecordedAt.Compare(b.RecordedAt), cmp.Compare(a.ID, b.ID))
		})
	}
	shownProbes := map[domain.ID]bool{}
	dossierSection(&b, "Runs", runs, func(r runJSON) {
		outcome := pick(r.LeaseEpoch == 0, "queued", "active")
		if r.Outcome != nil {
			outcome = string(*r.Outcome)
		}
		role := string(r.Role)
		if r.Round > 0 {
			role += fmt.Sprintf(" #%d", r.Round)
		}
		fmt.Fprintf(&b, "    - %s  %s  queued=%s  started=%s  ended=%s  outcome=%s",
			role, runModelDisplay(r), formatRunTime(r.QueuedAt), formatRunTimePtr(r.LeasedAt), formatRunTimePtr(r.EndedAt), outcome)
		if r.Cause != "" {
			fmt.Fprintf(&b, "  cause=%s", r.Cause)
		}
		fmt.Fprintf(&b, "  [%s]", shortID(r.ID))
		if r.NodeID != "" {
			fmt.Fprintf(&b, "  node=%s", nodeDisplayOrDash(r.NodeID))
		}
		if r.ModelTier != nil && *r.ModelTier != "" {
			fmt.Fprintf(&b, "  tier=%s", *r.ModelTier)
		} else if r.Model != nil && *r.Model != "" {
			b.WriteString("  tier=unavailable (unlisted model)")
		}
		if r.ReviewerIndependence == domain.ReviewerSessionOnly {
			b.WriteString("  same vendor as the author")
		}
		if r.Cost.Value != nil {
			fmt.Fprintf(&b, "  cost=$%.2f", *r.Cost.Value)
		} else if r.Model != nil && *r.Model != "" && (r.ModelTier == nil || *r.ModelTier == "") && r.Cost.Unavailable != "" {
			fmt.Fprintf(&b, "  cost=unavailable (%s)", r.Cost.Unavailable)
		}
		if r.ErrorClass != "" {
			fmt.Fprintf(&b, "  error_class=%s", r.ErrorClass)
		}
		if r.ErrorMessage != "" {
			fmt.Fprintf(&b, "  error_message=%q", r.ErrorMessage)
		}
		for _, s := range domain.Shortcuts {
			if cause := r.Shortcuts[s]; cause != "" {
				fmt.Fprintf(&b, "  %s_failed=%q", s, cause)
			}
		}
		b.WriteByte('\n')
		for _, p := range probesByRun[r.ID] {
			shownProbes[p.ID] = true
			fmt.Fprintf(&b, "      * %s  %s  %s", p.CheckID, p.Result, formatProbeTime(p))
			if p.Result != domain.VerificationPass {
				if line := view.ProbeFailures[p.ID]; line != "" {
					fmt.Fprintf(&b, "  %s", line)
				}
			}
			b.WriteByte('\n')
		}
	})

	b.WriteString(formatDossierBody(view.DossierView, asOf, all))
	if view.Dossier.Place() != "" {
		fmt.Fprintf(&b, "  Outside target: %s\n", view.Dossier.Place())
	}
	dossierSection(&b, "Repositories", view.Repositories, func(repo domain.RepositoryPublication) {
		fmt.Fprintf(&b, "    - %s  %s", cmp.Or(repo.Name, shortID(repo.RepoID)), strings.ReplaceAll(repo.State, "_", " "))
		if repo.Ref != "" {
			fmt.Fprintf(&b, "  %s", repo.Ref)
		}
		if repo.Reason != "" {
			fmt.Fprintf(&b, "  reason=%q", repo.Reason)
		}
		b.WriteByte('\n')
	})
	dossierSection(&b, "Merge stacks", view.HeldMergeBatches, func(batch domain.HeldMergeSummary) {
		fmt.Fprintf(&b, "    - %s  %s", batch.RunID, domain.JoinIDs(batch.Members))
		if batch.Tree != "" {
			fmt.Fprintf(&b, "  checked tree %s", batch.Tree)
		}
		if batch.ReuseReason != "" {
			if batch.LandedTree != "" {
				fmt.Fprintf(&b, "  landed tree %s", batch.LandedTree)
			}
			fmt.Fprintf(&b, "  reused checks across %s (%s)", strings.Join(batch.SkippedCommits, ", "), batch.ReuseReason)
		}
		if len(batch.Failed) > 0 {
			fmt.Fprintf(&b, "  failed %s", domain.JoinIDs(batch.Failed))
		}
		if len(batch.FailedChecks) > 0 {
			fmt.Fprintf(&b, "  stopped at checks %s", domain.JoinIDs(batch.FailedChecks))
		}
		if batch.Rejection != "" {
			fmt.Fprintf(&b, "  %s", batch.Rejection)
		}
		if len(batch.BrokenOnBase) > 0 {
			fmt.Fprintf(&b, "  packages already broken on the target branch (%s)", strings.Join(batch.BrokenOnBase, ", "))
		}
		if batch.MovedTo != "" {
			fmt.Fprintf(&b, "  branch %s moved from %s to %s", batch.TargetRef, batch.BaseOID, batch.MovedTo)
		}
		if len(batch.Conflicts) > 0 {
			fmt.Fprintf(&b, "  conflicts %s", domain.JoinIDs(batch.Conflicts))
		}
		b.WriteByte('\n')
	})
	dossierSection(&b, "External comments", view.Comments, func(comment domain.JudgedComment) {
		fmt.Fprintf(&b, "    - %q: %q (%s %s) %q\n", comment.Author, comment.Text, cmp.Or(comment.Decision, "pending"), comment.Delivery, comment.Reason)
	})
	if view.SeenByL3 {
		fmt.Fprintf(&b, "  Review:     %s\n", seenText)
	} else if view.ReviewRetainedFrom != "" {
		fmt.Fprintf(&b, "  Review:     retained approval from %s (same patch)\n", shortHash(view.ReviewRetainedFrom))
	}
	if text := outcomeText(view.Outcome); text != "" {
		fmt.Fprintf(&b, "  Outcome:    %s\n", text)
	}
	if view.Deliveries > 0 || view.GoalRevisions > 0 {
		fmt.Fprintf(&b, "  History:    delivered %d times, %d goal revisions\n", view.Deliveries, view.GoalRevisions)
	}

	fmt.Fprintf(&b, "  Tokens:     %s\n", view.Tokens)
	if view.Cost.Value != nil {
		fmt.Fprintf(&b, "  Cost:       $%.2f", *view.Cost.Value)
		if view.Cost.Basis != nil {
			fmt.Fprintf(&b, " (%s)", *view.Cost.Basis)
		}
		b.WriteByte('\n')
	} else if view.Cost.Unavailable != "" {
		fmt.Fprintf(&b, "  Cost:       unavailable (%s)\n", view.Cost.Unavailable)
	}

	if len(view.IntentHistory) > 1 {
		dossierSection(&b, "Intent history", view.IntentHistory, func(rev domain.IntentRevision) {
			goal := rev.Intent.Goal
			if !all {
				if short, clipped := oneLineGoal(goal, revGoalMax); clipped {
					goal = short + " …"
				} else {
					goal = short
				}
			}
			fmt.Fprintf(&b, "    - rev %d (%s) by %s %s: %s\n",
				rev.Intent.Rev, shortHash(rev.Intent.SHA256), rev.ChangedBy, relativeTime(rev.ChangedAt, asOf), goal)
		})
	}
	dossierSection(&b, "Last actions", view.Actions, func(a domain.ItemAction) {
		fmt.Fprintf(&b, "    - %s by %s %s", a.Did, a.By, relativeTime(a.At, asOf))
		if a.Cause != "" {
			fmt.Fprintf(&b, "  cause=%s", a.Cause)
		}
		if a.Reason != "" {
			fmt.Fprintf(&b, "  reason=%q", a.Reason)
		}
		b.WriteByte('\n')
	})
	dossierSection(&b, "Attempts", view.Attempts, func(a domain.Attempt) {
		fmt.Fprintf(&b, "    - #%d  intent=%d  result=%s", a.AttemptNo, a.IntentRev, a.Verification.Result)
		if a.FailureClass != nil {
			fmt.Fprintf(&b, "  class=%s", *a.FailureClass)
		}
		fmt.Fprintf(&b, "  budget=%s", pick(a.CountsAgainstBudget, "yes", "no"))
		if a.LearnedHypothesis != "" {
			fmt.Fprintf(&b, "  hypothesis=%q", a.LearnedHypothesis)
		}
		b.WriteByte('\n')
	})
	dossierSection(&b, "Artifacts", view.Artifacts, func(a domain.Artifact) {
		fmt.Fprintf(&b, "    - %s  type=%s  size=%d  scan=%s\n", shortHash(a.SHA256), a.Type, a.Size, a.SecretScan)
	})
	probes := view.ProbeResults
	if !all {
		probes = slices.DeleteFunc(slices.Clone(probes), func(p domain.ProbeResult) bool { return shownProbes[p.ID] })
	}
	dossierSection(&b, "Probes", probes, func(p domain.ProbeResult) {
		fmt.Fprintf(&b, "    - check=%s  result=%s  delivery=%s  evidence=%s",
			p.CheckID, p.Result, shortHash(p.DeliverySHA256), shortHash(p.EvidenceSHA256))
		if oid := view.ProbeCommits[p.ID]; oid != "" {
			fmt.Fprintf(&b, "  tested=%s", shortHash(domain.Hash(oid)))
			if m, ok := view.ProbeMerges[p.ID]; ok {
				fmt.Fprintf(&b, "  merge=%s", shortHash(domain.Hash(m.Commit)))
				if oid != m.BranchHead {
					fmt.Fprintf(&b, "  branch head %s no longer contains the merge", shortHash(domain.Hash(m.BranchHead)))
				}
			}
		}
		if p.Result != domain.VerificationPass {
			if line := view.ProbeFailures[p.ID]; line != "" {
				fmt.Fprintf(&b, "  %s", line)
			}
		}
		b.WriteByte('\n')
	})
	dossierSection(&b, "Verdicts", view.Verdicts, func(v domain.Verdict) {
		fmt.Fprintf(&b, "    - %s  %s  provenance=%s", shortID(v.ID), v.Decision, v.Provenance)
		if v.Provenance == domain.VerdictL3Delegated {
			fmt.Fprintf(&b, "  by=%s", v.Principal)
			if v.GrantRef != "" {
				fmt.Fprintf(&b, "  grant=%s", shortID(domain.ID(v.GrantRef)))
			}
		}
		if v.Severity != nil {
			fmt.Fprintf(&b, "  severity=%s", *v.Severity)
		}
		if v.Reason != "" {
			fmt.Fprintf(&b, "  %q", v.Reason)
		}
		b.WriteByte('\n')
		for _, f := range v.Findings {
			fmt.Fprintf(&b, "      %s  %s\n", pick(f.Blocks, "blocked", "noted"), f.Text())
		}
		if v.Repair != nil {
			fmt.Fprintf(&b, "      repaired  delivery=%s  %s\n", shortHash(v.Repair.DeliverySHA256), v.Repair.Text())
		}
	})
	dossierSection(&b, "Side effects", view.SideEffects, func(se domain.SideEffect) {
		fmt.Fprintf(&b, "    - %s  %s  target=%s  state=%s", shortHash(se.OpID), se.Action, se.Target, se.State)
		if se.ResultRef != "" {
			fmt.Fprintf(&b, "  ref=%s", se.ResultRef)
		}
		if se.Reason != "" {
			fmt.Fprintf(&b, "  reason=%q", se.Reason)
		}
		b.WriteByte('\n')
	})
	dossierSection(&b, "Asks", view.Asks, func(a domain.Ask) {
		fmt.Fprintf(&b, "    - [%s] %s  %s  state=%s  %q", a.Tier, shortID(a.ID), a.Kind, a.State, a.Question)
		if a.SupervisorSince != nil {
			fmt.Fprintf(&b, "  with the supervisor since %s", a.SupervisorSince.UTC().Format(time.RFC3339))
		} else if a.OwnerReason != "" {
			fmt.Fprintf(&b, "  %s", a.OwnerReason)
		}
		if a.AnswerSummary != "" {
			fmt.Fprintf(&b, "  %s", a.AnswerSummary)
		}
		b.WriteByte('\n')
	})
	dossierSection(&b, "Findings", view.Findings, func(f domain.AuditFinding) {
		fmt.Fprintf(&b, "    - [%s] %s  %s  state=%s", f.Severity, shortID(f.ID), f.Category, f.State)
		if f.HeldFromDigest {
			b.WriteString("  (held)")
		}
		if f.DismissalSource != "" {
			fmt.Fprintf(&b, "  dismissal=%s", f.DismissalSource)
		}
		if f.RecommendedAction != "" {
			fmt.Fprintf(&b, "  %q", f.RecommendedAction)
		}
		b.WriteByte('\n')
	})
	return b.String()
}

func formatMetrics(view metricView) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Metrics (def v%d, %s to %s UTC)\n\n",
		view.MetricDefVer, view.From.UTC().Format("2006-01-02"), view.To.UTC().Format("2006-01-02"))

	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "METRIC\tVALUE / STATUS\tSAMPLES\tBASIS")
	for _, m := range view.Measurements {
		basis := "-"
		if m.Reading.Basis != nil {
			basis = string(*m.Reading.Basis)
		}
		status := "unavailable"
		switch {
		case m.Reading.Unavailable != "":
			status = fmt.Sprintf("unavailable (%s)", m.Reading.Unavailable)
		case m.Reading.Value != nil:
			v := *m.Reading.Value
			if m.Fraction != "" {
				status = fmt.Sprintf("%.2f (%s)", v, m.Fraction)
			} else if math.Trunc(v) == v {
				status = fmt.Sprintf("%.0f", v)
			} else {
				status = fmt.Sprintf("%.2f", v)
			}
		case m.Fraction != "":
			status = m.Fraction + " (small sample)"
			if len(m.NamedDossiers) > 0 {
				status += " [" + formatShortIDs(m.NamedDossiers) + "]"
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%d\t%s\n", m.Name, status, m.SampleSize, basis)
	}
	_ = tw.Flush()

	if len(view.ConfirmedByBasis) > 0 {
		parts := mapList(slices.Sorted(maps.Keys(view.ConfirmedByBasis)), func(k domain.ConfirmBasis) string {
			return fmt.Sprintf("%s=%d", k, view.ConfirmedByBasis[k])
		})
		fmt.Fprintf(&b, "\nConfirmed by basis: %s\n", strings.Join(parts, ", "))
	} else {
		b.WriteByte('\n')
	}

	switch {
	case view.RepoFreshness.Value == nil:
		fmt.Fprintf(&b, "Repositories: unavailable (%s)\n", view.RepoFreshness.Unavailable)
	case len(*view.RepoFreshness.Value) == 0:
		b.WriteString("Repositories: none\n")
	default:
		parts := mapList(*view.RepoFreshness.Value, func(r domain.RepositoryStatus) string {
			if r.LastSuccess.Value != nil {
				return fmt.Sprintf("%s (scanned %s)", shortID(r.RepoID), relativeTime(*r.LastSuccess.Value, view.AsOf))
			}
			return fmt.Sprintf("%s (unavailable: %s)", shortID(r.RepoID), r.LastSuccess.Unavailable)
		})
		fmt.Fprintf(&b, "Repositories: %s\n", strings.Join(parts, ", "))
	}

	if view.BaselineExcluded > 0 {
		if view.BaselineExclusionReason != "" {
			fmt.Fprintf(&b, "Baseline excluded: %d (%s)\n", view.BaselineExcluded, view.BaselineExclusionReason)
		} else {
			fmt.Fprintf(&b, "Baseline excluded: %d\n", view.BaselineExcluded)
		}
	}
	if view.SessionScope.Value != nil {
		fmt.Fprintf(&b, "Session scope: %d\n", *view.SessionScope.Value)
	} else if view.SessionScope.Unavailable != "" {
		fmt.Fprintf(&b, "Session scope: unavailable (%s)\n", view.SessionScope.Unavailable)
	}
	if view.DefectSource != "" {
		fmt.Fprintf(&b, "Defect source: %s\n", view.DefectSource)
	}
	return b.String()
}

// noTargetText tells that an item has no repository (DossierView.NoTarget).
const noTargetText = "No outside target: the item ends with its review and checks."

// seenText stands where a review would, for a report whose supervisor's approval replaced it.
const seenText = "seen by the L3, no separate review"

// outcomeText says how an item without a merge ended, in the words of the item page.
func outcomeText(o *domain.Outcome) string {
	if o == nil {
		return ""
	}
	switch o.Kind {
	case domain.OutcomeReviewed:
		return "done after review, no outside target"
	case domain.OutcomeSeen:
		return "done, " + seenText
	case domain.OutcomeOperated:
		return "done"
	case domain.OutcomePublished:
		return "published" + pick(o.Version != "", " · "+o.Version, "")
	}
	return ""
}

func summary(data any, format string, args ...any) opResult {
	return opResult{data: data, text: fmt.Sprintf(format, args...) + "\n"}
}

func formatSteerResult(res steer.Result, dossierID domain.ID) string {
	target, id := dossierID, ""
	if res.Steer != nil {
		id = shortID(res.Steer.ID) + " "
		target = cmp.Or(res.Steer.DossierID, target)
	}
	dos := shortID(target)
	effects := ""
	if res.Checks != nil {
		list := func(what string, checks []domain.Check) {
			for _, check := range checks {
				effects += fmt.Sprintf("Check %s: %s (%s: %s)\n", what, check.ID, check.Kind, check.Spec)
			}
		}
		list("added", res.Checks.Added)
		list("removed", res.Checks.Removed)
		list("still required by a rule", res.Checks.Kept)
	}
	if res.NewRouting != nil || len(res.EndedRuns)+len(res.ContinuingRuns) > 0 {
		effects += fmt.Sprintf("Runs ended: %v\nRuns continuing: %v\n", mapList(res.EndedRuns, shortID), mapList(res.ContinuingRuns, shortID))
	}
	if res.RunNotice != "" {
		effects += res.RunNotice + "\n"
	}
	for _, warning := range res.RoutingWarnings {
		effects += warning + "\n"
	}
	switch res.Outcome {
	case steer.Applied:
		scope := ""
		if res.Steer != nil {
			scope = fmt.Sprintf("scope=%s, ", res.Steer.Scope)
		}
		return fmt.Sprintf("steer %sapplied to dossier %s (%srev %d)\n", id, dos, scope, res.CurrentRev) + effects
	case steer.Stale:
		delta := ""
		if len(res.Delta) > 0 {
			events := mapList(res.Delta, func(ev domain.AuditRow) string { return shortID(ev.EventID) })
			delta = ", delta events [" + strings.Join(events, ", ") + "]"
		}
		return fmt.Sprintf("steer rejected (stale) on dossier %s: current rev %d%s\n", dos, res.CurrentRev, delta)
	case steer.RateLimited:
		return fmt.Sprintf("steer rate-limited on dossier %s (current rev %d): %s\n", dos, res.CurrentRev, res.RateLimitMessage())
	default:
		return fmt.Sprintf("steer %s on dossier %s (rev %d)\n", res.Outcome, dos, res.CurrentRev)
	}
}

func formatEvents(rows []domain.OutboxRow, after int64, now time.Time) string {
	if len(rows) == 0 {
		return fmt.Sprintf("no events after cursor %d\n", after)
	}
	var b strings.Builder
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	for _, row := range rows {
		ev := row.Event
		fmt.Fprintf(tw, "#%d\t%s\t%s\t%s:%s\tby %s\n",
			row.Cursor, relativeTime(ev.At, now), ev.Kind, ev.EntityKind, shortID(ev.EntityID), ev.Actor)
	}
	_ = tw.Flush()
	return b.String()
}

func deadlineText(d *domain.Deadline) string {
	if d == nil {
		return ""
	}
	text := "  due " + d.DueOn
	if d.Own != nil && !*d.Own {
		text += " (inherited)"
	}
	switch {
	case d.Overdue:
		text += " [overdue]"
	case d.DueSoon:
		text += " [due soon]"
	}
	return text
}

func goalValue(name, value string) string {
	if value == "" {
		return ""
	}
	return fmt.Sprintf("  %s=%q", name, value)
}

func capsText(b domain.Budget) string {
	var caps []string
	if b.TokensCap != nil {
		caps = append(caps, fmt.Sprintf("tokens=%d", *b.TokensCap))
	}
	if b.CostCap != nil {
		caps = append(caps, fmt.Sprintf("cost=$%.2f", *b.CostCap))
	}
	if b.WallCap != nil {
		caps = append(caps, fmt.Sprintf("wall=%s", *b.WallCap))
	}
	return strings.Join(caps, ", ")
}
