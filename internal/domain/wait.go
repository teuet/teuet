package domain

import (
	"cmp"
	"slices"
	"strings"
	"time"
)

// Reasons of a wait that no Ask, dependency or recorded event names.
const (
	IdleWaitLimit = 60 * time.Minute
	// AcceptanceReview is the wait of a delivered item that nothing more specific holds.
	AcceptanceReview  = "acceptance_review"
	HumanDecisionWait = "human_decision"
	// ApprovalWait is the reason of a delivered item that no required check can confirm (SPEC §3.2 T4).
	ApprovalWait = "no required check: a person has to approve or reject the delivery"
)

// MergeBusyPrefix marks a queued merge whose repository already has an active merge.
const MergeBusyPrefix = "merge_busy:"

// MergeBusy reports whether another item holds the repository's merge slot.
func (d *WaitDetail) MergeBusy() bool {
	return d != nil && strings.HasPrefix(d.Token, MergeBusyPrefix)
}

// WaitFacts is what Wait has to know besides the item. A reader without a fact leaves it empty:
// the recorded answer in Dossier.WaitingOn then stands for it.
type WaitFacts struct {
	Asks          []Ask
	Role          RunRole             // the current item run, if the view has one
	Open          map[ID]DossierState // dependencies that hold their dependents; no state: not in this ledger
	Paused        bool                // the key result
	Budget        string              // the cap that is reached
	Owed          bool                // only a person can move the delivery
	Submitted     string              // the external change people outside decide
	Ordered       map[ID]time.Time    // when a dependency was added later than the item
	Held          string              // the unmet condition of a policy Hold (SPEC §9.10)
	Reason        string              // recorded with the wait
	Since         time.Time
	Scheduled     DossierWait // the scheduler's current constraint
	QueuedAt      time.Time
	Active        bool
	ScheduledOver WaitingOn // an additional recorded wait the scheduler can refine
}

// Hold says what keeps a run of role from starting on d, whatever node or quota is free.
func (d Dossier) Hold(role RunRole, f WaitFacts) DossierWait {
	if a := d.BlockingAsk(role, f.Asks); a != nil {
		token := string(a.Kind)
		if a.Is(AboutWorkRequest) {
			token = "waiting for " + string(a.Addressee) + " to answer"
		}
		return DossierWait{WaitingOn: WaitHuman, Detail: &WaitDetail{Ref: a.ID, Token: token}, Ask: a}
	}
	dep := openDependency(d.After(role), f.Open)
	switch {
	case dep != nil && f.Open[dep.Ref] != "":
		return DossierWait{WaitingOn: WaitDeps, Detail: dep}
	case f.Paused:
		return DossierWait{WaitingOn: WaitL3, Detail: &WaitDetail{Token: "key result paused"}}
	case dep != nil:
		return DossierWait{WaitingOn: WaitExternal, Detail: dep}
	}
	return DossierWait{WaitingOn: WaitNone}
}

// Wait is the one answer to who or what d waits for, why, since when, and until when (SPEC §2.1).
// d.WaitingOn is the recorded answer: a hold that a run or a decision set stands until it is
// cleared, unless a fact here comes first.
func (d Dossier) Wait(f WaitFacts) DossierWait {
	w := DossierWait{DossierID: d.ID, State: d.State, WaitingOn: WaitNone, Since: cmp.Or(f.Since, d.LastEventAt, d.CreatedAt), Evidence: EmptyEvidence()}
	if TerminalState(d.State) {
		return w
	}
	role := cmp.Or(f.Role, RunWorker)
	hold := d.Hold(role, f)
	parkOn, park := d.parkWait()
	open := openDependency(d.Holding(), f.Open)
	recorded := cmp.Or(d.WaitingOn, WaitNone)
	if role != RunWorker && recorded == WaitHuman && hold.Ask == nil && d.BlockingAsk(RunWorker, f.Asks) != nil {
		recorded = WaitNone // the current run can proceed while the question holds other roles
	}
	if recorded == WaitDeps && f.Open != nil && open == nil {
		recorded = WaitNone
	}
	kept := recorded == WaitQuota || recorded == WaitL3 // an outside wait stands second to these
	delivered := d.State == DossierDelivered
	judged := delivered && !recorded.Fleet()
	submitted := ReasonDetail(f.Submitted)
	switch {
	case d.State == DossierParked && park == nil:
	case hold.WaitingOn != WaitNone && hold.WaitingOn != WaitExternal:
		w.WaitingOn, w.Detail, w.Ask = hold.WaitingOn, hold.Detail, hold.Ask
	case f.Budget != "" || recorded == WaitBudget:
		w.WaitingOn, w.Detail = WaitBudget, ReasonDetail(cmp.Or(f.Budget, f.Reason))
	case f.Owed || recorded == WaitHuman:
		w.WaitingOn = WaitHuman
		if delivered || park != nil && d.Delivery != nil {
			w.Detail = &WaitDetail{Token: HumanDecisionWait}
			if !slices.ContainsFunc(d.Intent.Acceptance, func(check Check) bool { return check.Required }) {
				w.Detail.Token = ApprovalWait
			}
		}
	case park != nil && !kept:
		w.WaitingOn, w.Detail = parkOn, park
	case !recorded.Fleet() && submitted != nil:
		w.WaitingOn, w.Detail = WaitExternal, submitted
	case judged && open != nil && f.Open[open.Ref] != "":
		w.WaitingOn, w.Detail = WaitDeps, open
	case hold.WaitingOn == WaitExternal && !kept:
		w.WaitingOn, w.Detail = hold.WaitingOn, hold.Detail
	case recorded != WaitNone:
		w.WaitingOn, w.Detail = recorded, ReasonDetail(f.Reason)
	case delivered:
		w.Detail = &WaitDetail{Token: AcceptanceReview}
	}
	// The recorded time is that of the first cause. One that came later has its own.
	if w.Ask != nil && w.Ask.OpenedAt.After(w.Since) {
		w.Since = w.Ask.OpenedAt
	} else if w.Detail != nil && f.Ordered[w.Detail.Ref].After(w.Since) {
		w.Since = f.Ordered[w.Detail.Ref]
	}
	outside := cmp.Or(park, d.missing(f), submitted)
	first := outside != nil && w.Detail != nil && *w.Detail == *outside
	if f.Held != "" {
		if first || outside != nil && w.WaitingOn == WaitNone {
			w.WaitingOn, first = WaitHuman, false
		}
		w.Detail = &WaitDetail{Token: f.Held, HeldPredicate: f.Held}
	}
	if !first {
		w.SecondaryDetail = outside
	}
	if w.SecondaryDetail == nil && w.WaitingOn != WaitDeps && open != nil && f.Open[open.Ref] != "" {
		w.SecondaryDetail = open
	}
	if scheduled := f.Scheduled; scheduled.Detail != nil && f.Held == "" &&
		(w.WaitingOn == WaitNone || w.WaitingOn == WaitQuota || w.WaitingOn == f.ScheduledOver &&
			(w.WaitingOn != WaitHuman || w.Ask == nil && w.Detail != nil && w.Detail.Token == HumanDecisionWait)) {
		w.WaitingOn, w.Detail, w.For, w.Ask = scheduled.WaitingOn, scheduled.Detail, "", nil
		w.Since = cmp.Or(scheduled.Since, w.Since)
	}
	if w.Detail == nil && w.WaitingOn != WaitNone {
		w.Detail = &WaitDetail{Token: string(w.WaitingOn)}
		w.DetailUnavailable = "wait_reason_not_recorded"
	}
	if w.WaitingOn == WaitNone && !f.QueuedAt.IsZero() &&
		(w.Detail == nil || w.Detail.Token == AcceptanceReview) {
		w.Detail = &WaitDetail{Token: "waiting for a queued round to be leased"}
		if !delivered {
			w.Since = f.QueuedAt
		}
	}
	if w.Detail == nil && !f.Active && (d.State == DossierOpen || d.State == DossierRunning) {
		w.Detail = &WaitDetail{Token: "waiting for the scheduler to start the next round"}
	}
	if w.Ask == nil && (w.WaitingOn == WaitL3 || d.State == DossierParked) {
		for i := range f.Asks {
			a := &f.Asks[i]
			if a.Rule().Hold && a.State == AskOpen && slices.Contains(a.DossierIDs, d.ID) {
				w.Ask = a
				break
			}
		}
	}
	if w.Ask != nil {
		w.For = w.Ask.Addressee
		if w.WaitingOn == WaitL3 && w.Ask.OwnerReason != "" {
			w.WaitingOn = WaitHuman
		}
	} else if w.WaitingOn == WaitHuman || w.WaitingOn == WaitL3 || w.WaitingOn == WaitNone && f.Held != "" ||
		d.State == DossierParked && park == nil {
		w.For = d.Owner
	}
	w.setDeadline(d, f)
	return w
}

// setDeadline uses the last progress for idle limits and keeps scheduled times exact.
func (w *DossierWait) setDeadline(d Dossier, f WaitFacts) {
	limit := IdleWaitLimit
	switch {
	case w.Ask != nil:
		w.Until = &w.Ask.Deadline
		return
	case w.WaitingOn == WaitHuman || w.WaitingOn == WaitNone && f.Held != "" || w.WaitingOn == WaitExternal && f.Submitted != "" &&
		w.Detail != nil && w.Detail.Token == f.Submitted:
		w.UntilUnavailable = "person_has_no_deadline"
		return
	case w.WaitingOn == WaitDeps && w.Detail != nil &&
		f.Open[w.Detail.Ref] != DossierCancelled && f.Open[w.Detail.Ref] != DossierParked:
		w.UntilUnavailable = "dependency_has_no_deadline"
		return
	case f.Scheduled.BehindLiveRun && w.Detail == f.Scheduled.Detail:
		w.UntilUnavailable = "waiting_for_live_runs"
		return
	case w.WaitingOn == WaitTime && d.ParkReason != nil && d.ParkReason.ReactivateWhen != nil:
		w.Until = d.ParkReason.ReactivateWhen
		return
	case d.State == DossierParked && w.WaitingOn == WaitNone:
		w.UntilUnavailable = "person_has_no_deadline"
		return
	case w.Detail == nil:
		return
	case f.Active && w.WaitingOn != WaitL2 && w.WaitingOn != WaitL3:
		return
	case w.WaitingOn == WaitL2:
		limit = 2 * time.Hour
	case w.WaitingOn == WaitL3:
		limit = 8 * time.Hour
	}
	start := w.Since
	if d.LastEventAt.After(start) {
		start = d.LastEventAt
	}
	if f.QueuedAt.After(start) && w.WaitingOn == WaitNone {
		start = f.QueuedAt
	}
	if !start.IsZero() {
		w.Until = new(start.Add(limit))
	}
	if scheduled := f.Scheduled; scheduled.Until != nil && !scheduled.Until.Before(start) &&
		(w.Detail == scheduled.Detail || w.WaitingOn == WaitL2 && scheduled.WaitingOn == WaitL2) {
		w.Until = scheduled.Until
	} else if w.WaitingOn == WaitQuota && w.Detail != nil {
		_, date, _ := strings.Cut(w.Detail.Token, " until ")
		if reset, err := time.Parse(time.RFC3339, date); err == nil && !reset.Before(start) {
			w.Until = &reset
		}
	}
}

// Overdue is true once the wait's deadline has arrived.
func (w DossierWait) Overdue(at time.Time) bool {
	return w.Until != nil && !at.Before(*w.Until)
}

// SharedWait identifies a constraint that can hold more than one item.
func (w DossierWait) SharedWait(d Dossier) string {
	if w.Detail == nil {
		return ""
	}
	switch {
	case w.WaitingOn == WaitL3 && w.Detail.Token == "key result paused":
		return "key_result:" + string(d.KRID)
	case w.WaitingOn == WaitQuota && w.Detail.Ref != "":
		return "quota:" + string(w.Detail.Ref)
	case w.WaitingOn == WaitNode && (w.Detail.Token == NoPoolReason || w.Detail.Token == "no machine online"):
		return "node:" + cmp.Or(string(w.Detail.Ref), w.Detail.Token)
	}
	return w.Detail.Shared
}

// Fleet reports whether w is a hold that a run or a decision records and clears.
func (w WaitingOn) Fleet() bool {
	return w == WaitNode || w == WaitQuota || w == WaitL2 || w == WaitL3
}

// NoPoolReason is the recorded reason of an item that found no pool before a run was queued.
const NoPoolReason = "no eligible node or pool"

// ReasonDetail restores the detail of a recorded reason, with the resource it names.
func ReasonDetail(reason string) *WaitDetail {
	switch reason {
	case "":
		return nil
	case NoPoolReason:
		return &WaitDetail{Token: reason, Resource: WaitPool}
	}
	detail := &WaitDetail{Token: reason}
	if rest, ok := strings.CutPrefix(reason, "waiting for quota of "); ok {
		pool, _, _ := strings.Cut(rest, " (")
		detail.Ref = ID(pool)
	}
	return detail
}

// StoppedNode identifies a lost machine behind a node wait.
func (w DossierWait) StoppedNode(d Dossier, nodes []Node) ID {
	if w.WaitingOn != WaitNode {
		return ""
	}
	if len(nodes) == 1 && nodes[0].LostAt != nil && w.SharedWait(d) != "" {
		return nodes[0].ID
	}
	entries, _ := RoutingEntries(d.RequiredCapabilities)
	for _, entry := range entries {
		for _, node := range nodes {
			if node.ID == entry.Machine && node.LostAt != nil {
				return node.ID
			}
		}
	}
	return ""
}

// parkWait is what a parked item waits for, or nothing when a person has to resume it.
func (d Dossier) parkWait() (WaitingOn, *WaitDetail) {
	switch r := d.ParkReason; {
	case d.State != DossierParked || r == nil:
	case r.ReactivateWhen != nil:
		return WaitTime, &WaitDetail{Token: r.Text + " until " + r.ReactivateWhen.UTC().Format(time.RFC3339Nano)}
	case r.Kind == ParkExternal:
		return WaitExternal, &WaitDetail{Token: r.Text}
	}
	return WaitNone, nil
}

// missing names a dependency that this ledger does not know.
func (d Dossier) missing(f WaitFacts) *WaitDetail {
	return openDependency(slices.DeleteFunc(slices.Clone(d.DependsOn), func(id ID) bool { return f.Open[id] != "" }), f.Open)
}

// openDependency names the one of ids that holds: a cancelled one first, one outside the ledger last.
func openDependency(ids []ID, open map[ID]DossierState) *WaitDetail {
	var found *WaitDetail
	for _, id := range ids {
		state, holds := open[id]
		switch {
		case !holds:
		case state == DossierCancelled:
			return &WaitDetail{Ref: id, Token: string(state)}
		case found == nil || open[found.Ref] == "" && state != "":
			found = &WaitDetail{Ref: id, Token: cmp.Or(string(state), "outside dependency")}
		}
	}
	return found
}

// WaitRecorded reports whether ev set the recorded wait of its item, and so holds its reason.
func WaitRecorded(ev AuditRow) bool {
	return slices.ContainsFunc(ev.Detail.Changes, func(c FieldChange) bool { return c.Field == "waiting_on" })
}
