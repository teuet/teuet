package domain

import (
	"cmp"
	"slices"
	"strings"
	"time"
)

// Reasons of a wait that no Ask, dependency or recorded event names.
const (
	// AcceptanceReview is the wait of a delivered item that nothing more specific holds.
	AcceptanceReview       = "acceptance_review"
	ReviewWaitingForChecks = "review is waiting for required checks"
	HumanDecisionWait      = "human_decision"
	HeldStackWait          = "held_stack"
	HeldRoundWait          = "held_merge_round"
	// ApprovalWait is the reason of a delivered item that no required check can confirm (SPEC §3.2 T4).
	ApprovalWait = "no required check: a person has to approve or reject the delivery"
)

// MergeBusyPrefix marks a queued merge whose repository already has an active merge.
const MergeBusyPrefix = "merge_busy:"

// MergeBusy reports whether another item holds the repository's merge slot.
func (d *WaitDetail) MergeBusy() bool {
	return d != nil && strings.HasPrefix(d.Token, MergeBusyPrefix)
}

// HeldStack reports whether a live stack is using the branch's held verification slot.
func (d *WaitDetail) HeldStack() bool {
	return d != nil && d.Token == HeldStackWait
}

// HeldRound reports whether an ordinary merge is waiting for a held round.
func (d *WaitDetail) HeldRound() bool {
	return d != nil && d.Token == HeldRoundWait
}

// WaitFacts is what Wait has to know besides the item. A reader without a fact leaves it empty:
// the recorded answer in Dossier.WaitingOn then stands for it.
type WaitFacts struct {
	Asks      []Ask
	Open      map[ID]DossierState // dependencies that hold their dependents; no state: not in this ledger
	Paused    bool                // the key result
	Budget    string              // the cap that is reached
	Owed      bool                // only a person can move the delivery
	Submitted string              // the external change people outside decide
	Ordered   map[ID]time.Time    // when a dependency was added later than the item
	Held      string              // the unmet condition of a policy Hold (SPEC §9.10)
	Reason    string              // recorded with the wait
	Since     time.Time
}

// Hold says what keeps a run of role from starting on d, whatever node or quota is free.
func (d Dossier) Hold(role RunRole, f WaitFacts) DossierWait {
	if a := BlockingAsk(f.Asks, d.ID); a != nil {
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

// Wait is the one answer to who or what d waits for, why, and since when (SPEC §2.1).
// d.WaitingOn is the recorded answer: a hold that a run or a decision set stands until it is
// cleared, unless a fact here comes first.
func (d Dossier) Wait(f WaitFacts) DossierWait {
	w := DossierWait{DossierID: d.ID, State: d.State, WaitingOn: WaitNone, Since: f.Since, Evidence: EmptyEvidence()}
	if TerminalState(d.State) {
		return w
	}
	hold := d.Hold(RunWorker, f)
	parkOn, park := d.parkWait()
	open := openDependency(d.Holding(), f.Open)
	recorded := cmp.Or(d.WaitingOn, WaitNone)
	if recorded == WaitDeps && f.Open != nil && open == nil {
		recorded = WaitNone
	}
	kept := recorded == WaitQuota || recorded == WaitL3 // an outside wait stands second to these
	delivered := d.State == DossierDelivered
	judged := delivered && !recorded.Fleet()
	submitted := reasonDetail(f.Submitted)
	switch {
	case d.State == DossierParked && park == nil:
	case hold.WaitingOn != WaitNone && hold.WaitingOn != WaitExternal:
		w.WaitingOn, w.Detail, w.Ask = hold.WaitingOn, hold.Detail, hold.Ask
	case f.Budget != "" || recorded == WaitBudget:
		w.WaitingOn, w.Detail = WaitBudget, reasonDetail(cmp.Or(f.Budget, f.Reason))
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
		w.WaitingOn, w.Detail = recorded, reasonDetail(f.Reason)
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
	if w.Ask != nil {
		w.For = w.Ask.Addressee
	} else if w.WaitingOn == WaitHuman || w.WaitingOn == WaitL3 {
		w.For = d.Owner
	}
	if w.Detail == nil && w.WaitingOn != WaitNone {
		w.DetailUnavailable = "wait_reason_not_recorded"
	}
	return w
}

// Fleet reports whether w is a hold that a run or a decision records and clears.
func (w WaitingOn) Fleet() bool {
	return w == WaitNode || w == WaitQuota || w == WaitL2 || w == WaitL3
}

func reasonDetail(reason string) *WaitDetail {
	if reason == "" {
		return nil
	}
	return &WaitDetail{Token: reason}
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
