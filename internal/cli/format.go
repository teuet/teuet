package cli

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"os"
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

func shortOrDash(id domain.ID) string       { return pick(id == "", "-", shortID(id)) }
func nodeDisplayOrDash(id domain.ID) string { return pick(id == "", "-", nodeDisplayID(id)) }
func orDash(s string) string                { return pick(s == "", "-", s) }

func formatShortIDs(ids []domain.ID) string {
	return strings.Join(mapList(ids, shortID), ",")
}

const (
	unclaimedGroupCollapseThreshold = 5
	unclaimedGroupPreviewCount      = 3
)

func nowSection[T any](b *strings.Builder, empty *[]string, title string, r domain.Reading[[]T], showUnavailable bool, write func([]T)) {
	if r.Value == nil {
		if showUnavailable {
			fmt.Fprintf(b, "\n%s: unavailable (%s)\n", title, r.Unavailable)
		}
		return
	}
	if len(*r.Value) == 0 {
		*empty = append(*empty, title)
		return
	}
	if title != "Inbox" {
		fmt.Fprintf(b, "\n%s (%d)\n", title, len(*r.Value))
	}
	write(*r.Value)
}

func writeAlertReading[T any](b *strings.Builder, label string, r domain.Reading[T], format func(T) string, showBasis bool) {
	if r.Value == nil {
		fmt.Fprintf(b, "  %-10s unavailable (%s)\n", label+":", r.Unavailable)
		return
	}
	fmt.Fprintf(b, "  %-10s %s", label+":", format(*r.Value))
	if showBasis && r.Basis != nil {
		fmt.Fprintf(b, " (%s)", *r.Basis)
	}
	if r.Stale {
		b.WriteString(" [stale]")
	}
	b.WriteByte('\n')
}

func formatNowWithOptions(view nowJSON, showAllUnclaimed bool) string {
	var b strings.Builder
	asOf := view.AsOf
	if asOf.IsZero() {
		b.WriteString("Now\n")
	} else {
		fmt.Fprintf(&b, "Now (as of %s)\n", asOf.UTC().Format("2006-01-02 15:04 UTC"))
	}

	if len(view.Deadlines) > 0 {
		fmt.Fprintf(&b, "\nDue dates (%d)\n", len(view.Deadlines))
		for _, entry := range view.Deadlines {
			fmt.Fprintf(&b, "  %s%s\n", entry.Handle, deadlineText(entry.Deadline))
		}
	}
	var empty []string
	nowSection(&b, &empty, "Inbox", view.Inbox, true, func(groups []domain.InboxGroup) {
		count := 0
		for _, g := range groups {
			count += len(g.Asks) + len(g.Conflicts) + len(g.Alerts) + len(g.Findings)
		}
		if count == 0 {
			count = len(groups)
		}
		fmt.Fprintf(&b, "\nInbox (%d)\n", count)
		for _, g := range groups {
			for _, ask := range g.Asks {
				fmt.Fprintf(&b, "  [%s] %s  %s  due %s", ask.Tier, shortID(ask.ID), ask.Kind, relativeTime(ask.Deadline, asOf))
				if len(ask.DossierIDs) > 0 {
					fmt.Fprintf(&b, "  dossiers=%s", formatShortIDs(ask.DossierIDs))
				}
				if ask.Question != "" {
					fmt.Fprintf(&b, "  %q", ask.Question)
				}
				if ask.OwnerReason != "" {
					fmt.Fprintf(&b, "  %s", ask.OwnerReason)
				}
				if len(ask.Options) > 0 {
					fmt.Fprintf(&b, "  [%s]", strings.Join(ask.Options, "/"))
				}
				b.WriteByte('\n')
			}
			for _, c := range g.Conflicts {
				fmt.Fprintf(&b, "  [%s] conflict %s  dossier=%s  effective=%s vs %s\n",
					g.Tier, shortID(c.ID), shortID(c.DossierID), shortID(c.EffectiveSteerID), shortID(c.ChallengingSteerID))
			}
			for _, alert := range g.Alerts {
				fmt.Fprintf(&b, "  [%s] alert %s  %s  cause=%s", alert.Tier, shortID(alert.ID), alert.Kind, alert.RootCauseKey)
				if alert.PoolID != nil {
					fmt.Fprintf(&b, "  pool=%s", nodeDisplayID(*alert.PoolID))
				}
				if len(alert.DossierIDs) > 0 {
					fmt.Fprintf(&b, "  dossiers=%s", formatShortIDs(alert.DossierIDs))
				}
				if alert.Message != "" {
					fmt.Fprintf(&b, "  %q", alert.Message)
				}
				b.WriteByte('\n')
			}
			for _, f := range g.Findings {
				fmt.Fprintf(&b, "  [%s] finding %s  %s  dossier=%s  state=%s",
					f.Severity, shortID(f.ID), f.Category, shortID(f.DossierID), f.State)
				if f.RecommendedAction != "" {
					fmt.Fprintf(&b, "  %q", f.RecommendedAction)
				}
				b.WriteByte('\n')
			}
		}
	})

	for _, ask := range view.SupervisorAsks {
		fmt.Fprintf(&b, "  %s  %q  with the supervisor since %s\n", shortID(ask.ID), ask.Question, ask.SupervisorSince.UTC().Format(time.RFC3339))
	}
	nowSection(&b, &empty, "Waiting", view.Waiting, true, func(rows []waitJSON) {
		var approveReject []string
		for _, w := range rows {
			fmt.Fprintf(&b, "  %s  %s  waiting_on=%s  since %s", shortID(w.DossierID), w.State, w.WaitingOn, relativeTime(w.Since, asOf))
			if w.ParkReason != nil {
				fmt.Fprintf(&b, "  reason=%q (%s)", w.ParkReason.Text, w.ParkReason.Kind)
				if w.ParkReason.ReactivateWhen != nil {
					fmt.Fprintf(&b, "  reactivate %s", relativeTime(*w.ParkReason.ReactivateWhen, asOf))
				}
			} else if reason := routingWaitText(&w.DossierWait); reason != "" {
				fmt.Fprintf(&b, "  reason=%s", reason)
			} else if w.ParkReasonUnavailable != "" {
				fmt.Fprintf(&b, "  park_reason unavailable (%s)", w.ParkReasonUnavailable)
			}
			if w.CancelledDependency() {
				fmt.Fprintf(&b, "  reason=dependency %s is cancelled", shortID(w.Detail.Ref))
			}
			if also := alsoOrdered(&w.DossierWait); also != "" {
				fmt.Fprintf(&b, "  also=%s", also)
			}
			b.WriteByte('\n')
			// A delivered item can also wait for a reviewer, a check or the external system.
			if w.State == domain.DossierDelivered && w.WaitingOn == domain.WaitHuman {
				approveReject = append(approveReject, shortID(w.DossierID))
			}
		}
		if len(approveReject) > 0 {
			fmt.Fprintf(&b, "  awaiting approve/reject: %s\n", strings.Join(approveReject, ", "))
		}
	})

	nowSection(&b, &empty, "Running", view.ActiveRuns, true, func(runs []runJSON) {
		for _, r := range runs {
			dossier := "-"
			if r.DossierID != nil {
				dossier = shortID(*r.DossierID)
			}
			fmt.Fprintf(&b, "  %s  %s  dossier=%s  node=%s  epoch=%d  started %s",
				shortID(r.ID), r.Role, dossier, nodeDisplayOrDash(r.NodeID), r.LeaseEpoch, relativeTime(r.StartedAt, asOf))
			if r.Tokens.Value != nil {
				fmt.Fprintf(&b, "  tokens=%d", *r.Tokens.Value)
			}
			fmt.Fprintf(&b, "  cost=%s", formatReadingFloat(r.Cost, "$%.2f"))
			b.WriteByte('\n')
		}
	})

	nowSection(&b, &empty, "Unclaimed", view.Unclaimed, true, func(items []domain.UnclaimedItem) {
		writeUnclaimedItems(&b, items, asOf, showAllUnclaimed)
	})

	nowSection(&b, &empty, "Repositories", view.Repositories, true, func(repos []domain.RepositoryStatus) {
		for _, r := range repos {
			if r.LastSuccess.Value != nil {
				fmt.Fprintf(&b, "  %s  scanned %s\n", shortID(r.RepoID), relativeTime(*r.LastSuccess.Value, asOf))
			} else {
				fmt.Fprintf(&b, "  %s  unavailable (%s)\n", shortID(r.RepoID), r.LastSuccess.Unavailable)
			}
		}
	})

	nowSection(&b, &empty, "Nodes", view.Nodes, false, func(nodes []domain.NodeStatus) {
		for _, n := range nodes {
			state := nodeState(n)
			if neverStarted(n) {
				state += "; run `teuet node run` (or `teuet node service install`)"
			}
			fmt.Fprintf(&b, "  %s  owner=%s  %s  sharing=%s", nodeDisplayID(n.ID), n.Owner, state, n.QuotaSharing)
			if len(n.Runtimes) > 0 {
				fmt.Fprintf(&b, "  runtimes=%s", strings.Join(n.Runtimes, ","))
			}
			if n.LastHeartbeat.Value != nil {
				fmt.Fprintf(&b, "  heartbeat %s", relativeTime(*n.LastHeartbeat.Value, asOf))
				if n.LastHeartbeat.Stale {
					fmt.Fprint(&b, " [stale]")
				}
			} else if n.LastHeartbeat.Unavailable != "" {
				fmt.Fprintf(&b, "  heartbeat unavailable (%s)", n.LastHeartbeat.Unavailable)
			}
			b.WriteByte('\n')
		}
	})

	nowSection(&b, &empty, "Pools", view.Pools, false, func(pools []domain.PoolSnapshot) {
		locale := cmp.Or(os.Getenv("LC_ALL"), os.Getenv("LC_MESSAGES"), os.Getenv("LANG"))
		chinese := locale == "zh" || strings.HasPrefix(locale, "zh_") || strings.HasPrefix(locale, "zh-")
		for _, p := range pools {
			fmt.Fprintf(&b, "  %s  node=%s  runtime=%s  circuit=%s", nodeDisplayID(p.ID), nodeDisplayID(p.NodeID), p.Runtime, p.Circuit)
			if p.ReservePercent != nil && *p.ReservePercent == 100 {
				fmt.Fprintf(&b, "  %s\n", pick(chinese, "完全预留", "reserved completely"))
				continue
			}
			if p.RemainingUnits.Value != nil {
				fmt.Fprintf(&b, "  units=%d", *p.RemainingUnits.Value)
				if p.RemainingUnits.Stale {
					fmt.Fprint(&b, " [stale]")
				}
			}
			if p.RemainingFraction.Value != nil {
				fmt.Fprintf(&b, "  quota=%.2f", *p.RemainingFraction.Value)
				if p.RemainingFraction.Stale {
					fmt.Fprint(&b, " [stale]")
				}
			} else if p.RemainingFraction.Unavailable != "" {
				fmt.Fprintf(&b, "  quota=unavailable (%s)", p.RemainingFraction.Unavailable)
			}
			if p.ReservePercent != nil {
				if p.ActualRemainingPercent != nil && (p.RemainingFraction.Value != nil || p.RemainingUnits.Value != nil) {
					fmt.Fprintf(&b, pick(chinese, "  剩余 %g%%，", "  %g%% left, "), *p.ActualRemainingPercent)
				} else {
					b.WriteString("  ")
				}
				fmt.Fprintf(&b, pick(chinese, "预留 %g%%", "%g%% reserved"), *p.ReservePercent)
			}
			if p.RetryAt != nil {
				fmt.Fprintf(&b, "  retry %s", relativeTime(*p.RetryAt, asOf))
			}
			b.WriteByte('\n')
		}
	})

	if len(empty) > 0 {
		fmt.Fprintf(&b, "\nEmpty: %s\n", strings.Join(empty, ", "))
	}

	b.WriteString("\nAlerts\n")
	writeAlertReading(&b, "detectors", view.DetectorAlerts, func(v int) string { return fmt.Sprintf("%d", v) }, false)
	writeAlertReading(&b, "nodes", view.NodeHealth, func(v int) string { return fmt.Sprintf("%d", v) }, false)
	writeAlertReading(&b, "quota", view.Quota, func(v float64) string { return fmt.Sprintf("%.2f", v) }, false)
	writeAlertReading(&b, "budget", view.Budget, func(v float64) string { return fmt.Sprintf("$%.2f", v) }, true)
	return b.String()
}

func formatNowUnclaimed(view domain.NowView, showAll bool) string {
	if view.Unclaimed.Value == nil {
		return fmt.Sprintf("Unclaimed: unavailable (%s)\n", view.Unclaimed.Unavailable)
	}
	items := *view.Unclaimed.Value
	if len(items) == 0 {
		return "Unclaimed (0)\n  none\n"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Unclaimed (%d)\n", len(items))
	writeUnclaimedItems(&b, items, view.AsOf, showAll)
	return b.String()
}

type unclaimedGroup struct {
	repoID domain.ID
	ref    string
	items  []domain.UnclaimedItem
}

func groupUnclaimedItems(items []domain.UnclaimedItem) []unclaimedGroup {
	type key struct {
		repoID domain.ID
		ref    string
	}
	byKey := make(map[key][]domain.UnclaimedItem)
	for _, u := range items {
		k := key{u.RepoID, u.Ref}
		byKey[k] = append(byKey[k], u)
	}
	groups := make([]unclaimedGroup, 0, len(byKey))
	for k, groupItems := range byKey {
		slices.SortFunc(groupItems, func(a, b domain.UnclaimedItem) int {
			if a.ObservedAt.IsZero() != b.ObservedAt.IsZero() {
				if a.ObservedAt.IsZero() {
					return 1
				}
				return -1
			}
			return cmp.Or(b.ObservedAt.Compare(a.ObservedAt), b.ExpiresAt.Compare(a.ExpiresAt), cmp.Compare(b.ID, a.ID))
		})
		groups = append(groups, unclaimedGroup{k.repoID, k.ref, groupItems})
	}
	slices.SortFunc(groups, func(a, b unclaimedGroup) int {
		return cmp.Or(cmp.Compare(a.repoID, b.repoID), cmp.Compare(a.ref, b.ref))
	})
	return groups
}

func writeUnclaimedItems(b *strings.Builder, items []domain.UnclaimedItem, asOf time.Time, showAll bool) {
	for _, g := range groupUnclaimedItems(items) {
		if !showAll && len(g.items) > unclaimedGroupCollapseThreshold {
			fmt.Fprintf(b, "  repo=%s  %s (%d items)\n", shortOrDash(g.repoID), orDash(g.ref), len(g.items))
			for _, u := range g.items[:unclaimedGroupPreviewCount] {
				writeUnclaimedLine(b, "    ", u, asOf)
			}
			fmt.Fprintf(b, "    … %d more, `teuet now --unclaimed --all`\n", len(g.items)-unclaimedGroupPreviewCount)
			continue
		}
		for _, u := range g.items {
			writeUnclaimedLine(b, "  ", u, asOf)
		}
	}
}

func writeUnclaimedLine(b *strings.Builder, indent string, u domain.UnclaimedItem, asOf time.Time) {
	shaLabel := u.ShortOID
	if shaLabel == "" {
		shaLabel = "obs=" + shortID(u.ObservationID)
	}
	ageLabel := "age unknown"
	if !u.ObservedAt.IsZero() {
		ageLabel = relativeTime(u.ObservedAt, asOf)
	}
	fmt.Fprintf(b, "%s%s  repo=%s  %s  %s  %s  expires %s\n",
		indent, shortID(u.ID), shortOrDash(u.RepoID), orDash(u.Ref), shaLabel, ageLabel, relativeTime(u.ExpiresAt, asOf))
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

func formatDossier(view domain.DossierView, now time.Time) string {
	d := view.Dossier
	var b strings.Builder
	fmt.Fprintf(&b, "Dossier %s (rev %d)\n", shortID(d.ID), d.Rev)
	if d.Handle.Handle != "" {
		fmt.Fprintf(&b, "  Handle:     %s%s\n", d.Handle.Handle, aliasSuffix(d.Alias))
	}
	if d.WaitingOn != "" && d.WaitingOn != domain.WaitNone {
		fmt.Fprintf(&b, "  State:      %s (waiting_on: %s)\n", d.State, d.WaitingOn)
	} else {
		fmt.Fprintf(&b, "  State:      %s\n", d.State)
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
		fmt.Fprintf(&b, "  Goal:       %s (intent rev %d)\n", d.Intent.Goal, d.Intent.Rev)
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
		fmt.Fprintf(&b, "  Only the merge waits for: %s\n", formatShortIDs(d.MergeAfter))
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
	var caps []string
	if d.Budget.TokensCap != nil {
		caps = append(caps, fmt.Sprintf("tokens=%d", *d.Budget.TokensCap))
	}
	if d.Budget.CostCap != nil {
		caps = append(caps, fmt.Sprintf("cost=$%.2f", *d.Budget.CostCap))
	}
	if d.Budget.WallCap != nil {
		caps = append(caps, fmt.Sprintf("wall=%s", *d.Budget.WallCap))
	}
	if len(caps) > 0 {
		fmt.Fprintf(&b, "  Budget:     %s\n", strings.Join(caps, ", "))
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
	if w.WaitingOn == domain.WaitDeps && w.Detail.Ref != "" && !w.CancelledDependency() {
		return orderText(w.State, w.Detail)
	}
	if limit, ok := strings.CutPrefix(token, kernel.LimitWaitPrefix); ok {
		scope, most, _ := strings.Cut(limit, ":")
		return fmt.Sprintf("limit %s of %s reached", most, nodeDisplayID(domain.ID(scope)))
	}
	if strings.HasPrefix(token, dispatch.RepoWaitPrefix) || strings.HasPrefix(token, dispatch.VendorWaitPrefix) ||
		strings.HasPrefix(token, kernel.CapabilityWaitPrefix) || token == kernel.NoModelWait ||
		token == kernel.ApprovalWait {
		return token
	}
	if detail, ok := strings.CutPrefix(token, string(dispatch.RejectModelTier)+": "); ok {
		return "Model tier unavailable (" + detail + ")"
	}
	return ""
}

func formatDossierView(view dossierJSON, now time.Time) string {
	var b strings.Builder
	asOf := view.AsOf
	if asOf.IsZero() {
		asOf = now
	}
	b.WriteString(formatDossier(view.DossierView, asOf))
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
	dossierSection(&b, "External comments", view.Comments, func(comment domain.JudgedComment) {
		fmt.Fprintf(&b, "    - %q: %q (%s %s) %q\n", comment.Author, comment.Text, cmp.Or(comment.Decision, "pending"), comment.Delivery, comment.Reason)
	})
	if text := outcomeText(view.Outcome); text != "" {
		fmt.Fprintf(&b, "  Outcome:    %s\n", text)
	}
	if view.Deliveries > 0 || view.GoalRevisions > 0 {
		fmt.Fprintf(&b, "  History:    delivered %d times, %d goal revisions\n", view.Deliveries, view.GoalRevisions)
	}
	if reason := routingWaitText(view.Wait); reason != "" {
		fmt.Fprintf(&b, "  Reason:     %s\n", reason)
	}
	if also := alsoOrdered(view.Wait); also != "" {
		fmt.Fprintf(&b, "  Also waits: %s\n", also)
	}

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
			fmt.Fprintf(&b, "    - rev %d (%s) by %s %s: %s\n",
				rev.Intent.Rev, shortHash(rev.Intent.SHA256), rev.ChangedBy.ID, relativeTime(rev.ChangedAt, asOf), rev.Intent.Goal)
		})
	}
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
	dossierSection(&b, "Runs", view.Runs, func(r runJSON) {
		outcome := pick(r.LeaseEpoch == 0, "queued", "active")
		if r.Outcome != nil {
			outcome = string(*r.Outcome)
		}
		fmt.Fprintf(&b, "    - %s  %s  runtime=%s  node=%s  epoch=%d  outcome=%s",
			shortID(r.ID), r.Role, cmp.Or(r.Runtime, "-"), nodeDisplayOrDash(r.NodeID), r.LeaseEpoch, outcome)
		if r.ModelTier != nil && *r.ModelTier != "" {
			fmt.Fprintf(&b, "  tier=%s", *r.ModelTier)
		}
		if r.ReviewerIndependence == domain.ReviewerSessionOnly {
			b.WriteString("  same vendor as the author")
		}
		if r.Cost.Value != nil {
			fmt.Fprintf(&b, "  cost=$%.2f", *r.Cost.Value)
		}
		if r.ErrorClass != "" {
			fmt.Fprintf(&b, "  error_class=%s", r.ErrorClass)
		}
		if r.ErrorMessage != "" {
			fmt.Fprintf(&b, "  error_message=%q", r.ErrorMessage)
		}
		b.WriteByte('\n')
	})
	dossierSection(&b, "Artifacts", view.Artifacts, func(a domain.Artifact) {
		fmt.Fprintf(&b, "    - %s  type=%s  size=%d  scan=%s\n", shortHash(a.SHA256), a.Type, a.Size, a.SecretScan)
	})
	dossierSection(&b, "Probes", view.ProbeResults, func(p domain.ProbeResult) {
		fmt.Fprintf(&b, "    - check=%s  result=%s  delivery=%s  evidence=%s",
			p.CheckID, p.Result, shortHash(p.DeliverySHA256), shortHash(p.EvidenceSHA256))
		if oid := view.ProbeCommits[p.ID]; oid != "" {
			fmt.Fprintf(&b, "  tested=%s", shortHash(domain.Hash(oid)))
		}
		b.WriteByte('\n')
	})
	dossierSection(&b, "Verdicts", view.Verdicts, func(v domain.Verdict) {
		fmt.Fprintf(&b, "    - %s  %s  provenance=%s", shortID(v.ID), v.Decision, v.Provenance)
		if v.Provenance == domain.VerdictL3Delegated {
			fmt.Fprintf(&b, "  by=%s", v.Principal.ID)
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
		b.WriteByte('\n')
	})
	dossierSection(&b, "Conflicts", view.Conflicts, func(c domain.SteerConflict) {
		fmt.Fprintf(&b, "    - %s  effective=%s vs %s\n", shortID(c.ID), shortID(c.EffectiveSteerID), shortID(c.ChallengingSteerID))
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

// outcomeText says how an item without a merge ended, in the words of the item page.
func outcomeText(o *domain.Outcome) string {
	if o == nil {
		return ""
	}
	switch o.Kind {
	case domain.OutcomeReviewed:
		return "done after review, no outside target"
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

func claimSummary(data any, source string, dossier domain.Dossier, defaultedBaseRev bool) opResult {
	return summary(data, "claimed %s -> dossier %s (rev %d, %s%s)",
		source, shortID(dossier.ID), dossier.Rev, dossier.State, pick(defaultedBaseRev, "; base-rev defaulted", ""))
}

func formatSteerResult(res steer.Result, dossierID domain.ID) string {
	target, id := dossierID, ""
	if res.Steer != nil {
		id = shortID(res.Steer.ID) + " "
		target = cmp.Or(res.Steer.DossierID, target)
	}
	dos := shortID(target)
	runs := ""
	if res.RunNotice != "" {
		runs = fmt.Sprintf("Runs ended: %v\nRuns continuing: %v\n%s\n",
			mapList(res.EndedRuns, shortID), mapList(res.ContinuingRuns, shortID), res.RunNotice)
	}
	switch res.Outcome {
	case steer.Applied:
		scope := ""
		if res.Steer != nil {
			scope = fmt.Sprintf("scope=%s, ", res.Steer.Scope)
		}
		return fmt.Sprintf("steer %sapplied to dossier %s (%srev %d)\n", id, dos, scope, res.CurrentRev) + runs
	case steer.Dissent:
		return fmt.Sprintf("steer %srecorded as dissent on dossier %s (rev %d)\n", id, dos, res.CurrentRev)
	case steer.Contested:
		conflict := ""
		if res.Conflict != nil {
			conflict = fmt.Sprintf("conflict %s, ", shortID(res.Conflict.ID))
		}
		return fmt.Sprintf("steer %scontested on dossier %s (%srev %d)\n", id, dos, conflict, res.CurrentRev) + runs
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
			row.Cursor, relativeTime(ev.At, now), ev.Kind, ev.EntityKind, shortID(ev.EntityID), ev.Actor.ID)
	}
	_ = tw.Flush()
	return b.String()
}

func aliasSuffix(alias string) string {
	if alias == "" {
		return ""
	}
	return " (alias " + alias + ")"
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
