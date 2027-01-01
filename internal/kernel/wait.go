package kernel

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// waitOutboxBatch bounds outbox rows per page; summaryInterval and summaryMaxLines bound the
// L0-computed supervisor summary; gatherWindow is how long news that only informs waits for more
// (SPEC §4.2, §7.4, §11.2).
const (
	waitOutboxBatch = 500
	gatherWindow    = time.Minute
	summaryInterval = 30 * time.Minute
	summaryMaxLines = 40
)

// WaitInboxRequest asks WaitInbox to block on the caller's own outbox cursor until an immediate
// wake event appears, a 30-minute summary is due, or (optionally) DossierID's state changes (SPEC §7.4).
type WaitInboxRequest struct {
	Owner     domain.ID
	Cursor    int64
	DossierID domain.ID
	Timeout   time.Duration
}

// AwaitDossier marks an item so its result wakes the caller's supervisor in `teuet l3 wait` (SPEC §7.4).
func (s *service) AwaitDossier(ctx context.Context, actor domain.Principal, dossierID domain.ID) (domain.Dossier, error) {
	var out domain.Dossier
	err := s.plannerUpdate(ctx, actor, func(c command) error {
		d, err := c.tx.Dossier(c.ctx, dossierID)
		if err != nil {
			return err
		}
		ev := c.event(domain.EventDossierAwaited, domain.EntityDossier, d.ID, &d.ID)
		ev.Detail.ReasonCode = string(c.actor.ID)
		if err := c.tx.AppendEvent(c.ctx, ev); err != nil {
			return err
		}
		out = d
		return nil
	})
	return out, err
}

type waitCheck struct {
	result        domain.WaitInboxResult
	scanCursor    int64
	pendingCursor int64
	dueAt         time.Time // when what is held back is returned, zero if nothing is
}

// WaitInbox is a read, not a command (K1, K2, K4): it adds no object and makes no decision. It
// long-polls the outbox cursor and returns only for the causes in domain.WakeRules whose Who is
// "l3" (or any event of a goal with L2 off, or any state change of req.DossierID): at once, or
// gatherWindow after the first when all of it only informs. Routine work goes into one summary
// delivered with the next wake or after 30 minutes when there is something to say. What is held
// back returns at once when the owner's last unfinished item closes. On TimedOut, Cursor never
// advances past unreported events.
func (s *service) WaitInbox(ctx context.Context, actor domain.Principal, req WaitInboxRequest) (domain.WaitInboxResult, error) {
	if !authenticated(actor) || !canPlan(actor) {
		return domain.WaitInboxResult{}, ErrForbidden
	}
	if req.Cursor < 0 {
		return domain.WaitInboxResult{}, invalid("wait requires a nonnegative outbox cursor")
	}
	if req.Owner != "" && req.Owner != actor.ID {
		return domain.WaitInboxResult{}, ErrForbidden
	}
	cursor, owner := req.Cursor, actor.ID
	timedOut := func() (domain.WaitInboxResult, error) { // also when the time runs out during a read
		return domain.WaitInboxResult{ContractVersion: domain.ReadContractVersion, AsOf: utc(s.clock.Now()),
			Owner: owner, Cursor: cursor, TimedOut: true}, nil
	}
	for {
		chk, err := read(ctx, s.db, func(r store.Reader) (waitCheck, error) {
			return s.checkWaitInbox(ctx, r, owner, cursor, req.DossierID)
		})
		if err != nil && ctx.Err() != nil {
			return timedOut()
		}
		if err != nil {
			return domain.WaitInboxResult{}, err
		}
		if chk.result.Count > 0 {
			s.explain(ctx, chk.result.Status)
			s.explain(ctx, chk.result.Open)
			return chk.result, nil
		}
		cursor = chk.pendingCursor
		waitCtx, cancel := ctx, func() {}
		if !chk.dueAt.IsZero() {
			remaining := chk.dueAt.Sub(utc(s.clock.Now()))
			if remaining <= 0 {
				continue
			}
			waitCtx, cancel = context.WithTimeout(ctx, remaining)
		}
		err = s.waitOutbox(waitCtx, chk.scanCursor)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return timedOut()
			}
			if waitCtx.Err() != nil {
				continue
			}
			return domain.WaitInboxResult{}, err
		}
	}
}

type waitNoticeRef struct {
	kind      string
	dossierID domain.ID
	steerID   domain.ID
	askID     domain.ID // an answer or an expired request for work
	handle    string
	author    domain.Principal
	text      string
	at        time.Time
}

// waitNotice reads an item-linked notice from one outbox event.
func waitNotice(ev domain.AuditRow) (waitNoticeRef, bool) {
	switch {
	case ev.Kind == domain.EventBatchCulprit && ev.DossierID != nil:
		return waitNoticeRef{kind: "batch failure", dossierID: *ev.DossierID, author: ev.Actor, text: ev.Detail.ReasonCode, at: ev.At}, true
	case ev.EntityKind == domain.EntitySteer && ev.Kind == domain.EventSteerApplied && ev.Detail.ReasonCode == "remark" && ev.DossierID != nil:
		return waitNoticeRef{kind: "remark", dossierID: *ev.DossierID, steerID: ev.EntityID, author: ev.Actor, at: ev.At}, true
	case ev.EntityKind == domain.EntityDossier && ev.Kind == domain.EventDossierTransferred:
		return waitNoticeRef{kind: "transfer", dossierID: ev.EntityID, author: ev.Actor, text: ev.Detail.ReasonCode, at: ev.At}, true
	}
	return waitNoticeRef{}, false
}

// askNotice brings a personal answer or news of the owner's work request to their supervisor.
func askNotice(ctx context.Context, r store.Reader, owner domain.ID, ev domain.AuditRow) (waitNoticeRef, bool, error) {
	if ev.EntityKind != domain.EntityAsk || ev.Kind != domain.EventAskAnswered && ev.Kind != domain.EventAskTimedOut {
		return waitNoticeRef{}, false, nil
	}
	ask, err := r.Ask(ctx, ev.EntityID)
	if errors.Is(err, store.ErrNotFound) {
		return waitNoticeRef{}, false, nil
	} else if err != nil {
		return waitNoticeRef{}, false, err
	}
	if !domain.WorkRequestAsk(ask) {
		if len(ask.DossierIDs) != 0 || ev.Kind != domain.EventAskAnswered || ask.AnswerOption == nil {
			return waitNoticeRef{}, false, nil
		}
		if ask.Addressee != owner {
			opened, err := r.LatestAudit(ctx, store.AuditFilter{EntityID: &ask.ID, Kinds: []domain.EventKind{domain.EventAskOpened}})
			if errors.Is(err, store.ErrNotFound) {
				return waitNoticeRef{}, false, nil
			}
			if err != nil || opened.Actor != l0 || len(opened.Detail.RelatedIDs) != 1 {
				return waitNoticeRef{}, false, err
			}
			original, err := r.Ask(ctx, opened.Detail.RelatedIDs[0])
			if err != nil || original.Addressee != owner {
				return waitNoticeRef{}, false, err
			}
		}
		text := fmt.Sprintf("%s: %s", ask.Question, *ask.AnswerOption)
		if reason, ok := changeString(ev, "reason"); ok {
			text += " — " + reason
		}
		return waitNoticeRef{kind: string(ev.Kind), askID: ask.ID, author: ev.Actor, at: ev.At, text: text}, true, nil
	}
	w, ok, err := workRequestOf(ctx, r, ask.ID)
	if err != nil || !ok || w.Requester != owner {
		return waitNoticeRef{}, false, err
	}
	ref := waitNoticeRef{kind: string(ev.Kind), askID: ask.ID, dossierID: cmp.Or(w.ForDossierID, w.BackDossierID), author: ev.Actor, at: ev.At}
	if ev.Kind == domain.EventAskAnswered {
		ref.text, err = askAnswerSummary(ctx, r, ask.ID)
	} else {
		ref.text = workRequestTimeoutMessage(ctx, r, ask, w)
	}
	return ref, err == nil, err
}

// filed reports whether an item belongs to a real key result rather than the unfiled one.
func filed(d domain.Dossier) bool {
	return d.KRID != "" && d.KRID != domain.UnfiledKR
}

type waitContext struct {
	// The cursor belongs to this supervisor. Only evidence in this batch is news.
	fresh     map[domain.ID]bool
	failed    map[domain.ID]domain.ProbeResult
	probes    map[domain.ID]map[domain.ID]domain.ProbeResult
	owner     domain.ID
	dossiers  []domain.Dossier
	byID      map[domain.ID]domain.Dossier
	open      int // unfinished items of owner
	krOpen    map[domain.ID]int
	krTitles  map[domain.ID]string
	krMine    map[domain.ID]bool
	objTitles map[domain.ID]string
	objMine   map[domain.ID]bool
	byMember  func(domain.Principal) domain.Principal
	awaited   map[domain.ID]bool
	switches  map[domain.ID]domain.AuditRow
	krObj     map[domain.ID]domain.ID
}

func loadWaitContext(ctx context.Context, r store.Reader, owner domain.ID) (waitContext, error) {
	dossiers, err := r.Dossiers(ctx)
	if err != nil {
		return waitContext{}, err
	}
	byMember, err := store.ByMember(ctx, r)
	if err != nil {
		return waitContext{}, err
	}
	wc := waitContext{
		fresh:     map[domain.ID]bool{},
		failed:    map[domain.ID]domain.ProbeResult{},
		probes:    map[domain.ID]map[domain.ID]domain.ProbeResult{},
		owner:     owner,
		dossiers:  dossiers,
		byMember:  byMember,
		byID:      make(map[domain.ID]domain.Dossier, len(dossiers)),
		krOpen:    map[domain.ID]int{},
		krTitles:  map[domain.ID]string{},
		krMine:    map[domain.ID]bool{},
		objTitles: map[domain.ID]string{},
		objMine:   map[domain.ID]bool{},
		awaited:   map[domain.ID]bool{},
		switches:  map[domain.ID]domain.AuditRow{},
		krObj:     map[domain.ID]domain.ID{},
	}
	for _, d := range dossiers {
		wc.byID[d.ID] = d
		if d.Owner == owner && !domain.TerminalState(d.State) {
			wc.open++
		}
		if filed(d) {
			if !domain.TerminalState(d.State) {
				wc.krOpen[d.KRID]++
			}
			if d.Owner == owner {
				wc.krMine[d.KRID] = true
			}
		}
	}
	rows, err := r.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventDossierAwaited, domain.EventL2Switched}})
	if err != nil {
		return waitContext{}, err
	}
	for _, row := range rows {
		switch row.Kind {
		case domain.EventDossierAwaited:
			if domain.ID(row.Detail.ReasonCode) == owner {
				wc.awaited[row.EntityID] = true
			}
		case domain.EventL2Switched:
			wc.switches[row.EntityID] = row
		}
	}
	objs, err := r.Objectives(ctx)
	if err != nil {
		return waitContext{}, err
	}
	for _, obj := range objs {
		wc.objTitles[obj.ID] = obj.Title
		if obj.Owner == owner || byMember(obj.CreatedBy).ID == owner {
			wc.objMine[obj.ID] = true
		}
	}
	krs, err := r.KeyResults(ctx)
	if err != nil {
		return waitContext{}, err
	}
	for _, kr := range krs {
		wc.krObj[kr.ID] = kr.ObjectiveID
		wc.krTitles[kr.ID] = kr.Title
		if kr.Owner == owner || byMember(kr.CreatedBy).ID == owner || wc.objMine[kr.ObjectiveID] {
			wc.krMine[kr.ID] = true
		}
	}
	return wc, nil
}

func (wc waitContext) isCreator(d domain.Dossier) bool {
	return wc.byMember(d.CreatedBy).ID == wc.owner
}

func (wc waitContext) isOwnSupervisor(ev domain.AuditRow) bool {
	return wc.byMember(ev.Actor) == domain.Principal{ID: wc.owner, Kind: domain.PrincipalL3} ||
		ev.Detail.BySupervisor && ev.Actor.ID == wc.owner
}

// ownSupervisorItemAct reports whether ev is the supervisor's own steer, park, journal write, or
// Ask answer, which must not bring the item back as news to the same supervisor.
func (wc waitContext) ownSupervisorItemAct(ev domain.AuditRow) bool {
	if !wc.isOwnSupervisor(ev) {
		return false
	}
	switch ev.Kind {
	case domain.EventSteerApplied, domain.EventDossierSteered, domain.EventDossierTouched,
		domain.EventIntentRevised, domain.EventL3JournalSet, domain.EventAskAnswered:
		return true
	case domain.EventDossierStateChanged:
		after, ok := changeString(ev, "state")
		return !ok || !domain.TerminalState(domain.DossierState(after))
	}
	return false
}

func (wc waitContext) l2OffForOwner(d domain.Dossier) bool {
	off := func(scope domain.ID) bool { return wc.switches[scope].Detail.ReasonCode == l2Off }
	mine := d.Owner == wc.owner || wc.isCreator(d)
	if (mine || wc.awaited[d.ID]) && off(d.ID) {
		return true
	}
	objID := wc.krObj[d.KRID]
	// The unfiled key result belongs to nobody, so only the item itself makes its events the caller's.
	goalMine := wc.krMine[d.KRID] || wc.objMine[objID] || (!filed(d) && mine)
	return goalMine && (off(d.KRID) || off(objID))
}

func (wc waitContext) l2OffGoalEvent(ev domain.AuditRow) bool {
	if len(wc.switches) == 0 {
		return false
	}
	krOff := func(krID domain.ID) bool {
		objID := wc.krObj[krID]
		if !wc.krMine[krID] && !wc.objMine[objID] {
			return false
		}
		return wc.switches[krID].Detail.ReasonCode == l2Off ||
			(objID != "" && wc.switches[objID].Detail.ReasonCode == l2Off)
	}
	switch ev.EntityKind {
	case domain.EntityObjective:
		return wc.objMine[ev.EntityID] && wc.switches[ev.EntityID].Detail.ReasonCode == l2Off
	case domain.EntityKeyResult, domain.EntityLimit:
		return krOff(ev.EntityID)
	case domain.EntityBudget:
		return len(ev.Detail.RelatedIDs) > 0 && krOff(ev.Detail.RelatedIDs[0])
	default:
		return false
	}
}

func (s *service) waitLines(ctx context.Context, r store.Reader, wc waitContext, at time.Time) ([]domain.StatusLine, error) {
	w, err := s.readLiveWork(ctx, r, at, wc.dossiers)
	if err != nil {
		return nil, err
	}
	var nodes []domain.DAGNode
	for _, d := range wc.dossiers {
		if d.FoldedInto == nil && d.Intent.Title == "" {
			nodes = append(nodes, domain.DAGNode{DossierID: d.ID, KRID: d.KRID, Goal: d.Intent.Goal, Handle: d.Handle.Handle})
		}
	}
	w.titles = dagTitles(nodes)
	lines := statusLines(w, wc.owner)
	for i := range lines {
		line := &lines[i]
		line.CheckAlerts = nil
		f := w.facts[line.DossierID]
		if f == nil {
			continue
		}
		if !wc.fresh[f.returnID] {
			line.Return = nil
		}
		if line.Stage == domain.StageVerify && line.Evidence != "" && wc.failed[line.DossierID].ID == "" {
			line.Reason, line.ReasonUnavailable, line.Evidence = "", "", ""
		}
		if p := wc.failed[line.DossierID]; p.ID != "" && line.Reason == "" {
			line.Reason, line.Evidence = string(p.CheckID), p.EvidenceSHA256
		}
	}
	return lines, nil
}

// checkWaitInbox reads outbox pages and matches them in the same ledger snapshot, so no item
// hides behind an outbox cursor that has been consumed.
func (s *service) checkWaitInbox(ctx context.Context, r store.Reader, owner domain.ID, cursor int64, dossierID domain.ID) (waitCheck, error) {
	at := utc(s.clock.Now())
	wc, err := loadWaitContext(ctx, r, owner)
	if err != nil {
		return waitCheck{}, err
	}
	inboxChanged := map[domain.ID]bool{}
	var pressingLoaded bool
	var pressingGroups []domain.InboxGroup
	var pressingIDs map[domain.ID]bool // whether it must return at once
	urgent, ended := false, false      // ended: an item of the owner closed
	scan := cursor
	pendingCursor := cursor // before the first event held back
	var informedAt, firstSummaryAt time.Time
	hold := func(since *time.Time, prev int64, ev domain.AuditRow) {
		if informedAt.IsZero() && firstSummaryAt.IsZero() {
			pendingCursor = prev
		}
		if since.IsZero() {
			*since = utc(ev.At)
		}
	}
	noteInboxCandidate := func(prev int64, ev domain.AuditRow) error {
		if !pressingLoaded {
			groups, err := s.cfg.Inbox.Aggregate(ctx, r, at)
			if err != nil {
				return err
			}
			pressingLoaded = true
			pressingIDs = map[domain.ID]bool{}
			first, err := spaceOwner(ctx, r)
			if err != nil {
				return err
			}
			pressingGroups = pressing(groups, wc.owner, first)
			for _, g := range pressingGroups {
				for _, a := range g.Asks {
					pressingIDs[a.ID] = true
				}
				for _, al := range g.Alerts {
					if al.Kind == domain.AlertTokenWaste && !strings.HasPrefix(al.RootCauseKey, krWasteRoot) {
						continue
					}
					pressingIDs[al.ID] = al.Kind != domain.AlertUpstreamChanged
				}
				for _, f := range g.Findings {
					pressingIDs[f.ID] = f.Severity == domain.SeverityP0
				}
			}
		}
		if atOnce, ok := pressingIDs[ev.EntityID]; ok {
			inboxChanged[ev.EntityID] = true
			urgent = urgent || atOnce
			hold(&informedAt, prev, ev)
		}
		return nil
	}
	wokeDossiers := map[domain.ID]domain.WakeCause{}
	var events []domain.ID // items with news of their own
	wokeKRs := map[domain.ID]bool{}
	wokeGoals := map[domain.ID]domain.AuditRow{}
	var summaryRows []domain.OutboxRow
	var noticeRefs []waitNoticeRef
	dossierChanged := false
	hasMore := false

	for {
		rows, err := r.Outbox(ctx, scan, waitOutboxBatch+1)
		if err != nil {
			return waitCheck{}, err
		}
		batchMore := len(rows) > waitOutboxBatch
		if batchMore {
			rows = rows[:waitOutboxBatch]
		}
		for _, row := range rows {
			prev := scan
			scan = row.Cursor
			ev := row.Event
			if ev.EntityKind == domain.EntityAlert && strings.HasPrefix(ev.Detail.ReasonCode, string(domain.AlertTokenWaste)+":") {
				if ev.Kind == domain.EventAlertOpened && strings.HasPrefix(ev.Detail.ReasonCode, krWasteRoot) && domain.WakeRules[domain.WakeInbox].Who == "l3" {
					if err := noteInboxCandidate(prev, ev); err != nil {
						return waitCheck{}, err
					}
				}
				continue
			}
			if repeatsAlert(ev) {
				continue
			}
			if dossierID != "" && eventDossierID(ev) == dossierID {
				if _, ok := wc.byID[dossierID]; ok {
					if _, changed := changeString(ev, "state"); changed || ev.Kind == domain.EventDossierStateChanged || ev.Kind == domain.EventDossierAutoParked {
						dossierChanged, urgent = true, true
					}
				}
			}
			switch ev.EntityKind {
			case domain.EntityAsk:
				if ev.Kind == domain.EventAskOpened && domain.WakeRules[domain.WakeInbox].Who == "l3" {
					if err := noteInboxCandidate(prev, ev); err != nil {
						return waitCheck{}, err
					}
				}
			case domain.EntityAlert, domain.EntityFinding:
				if domain.WakeRules[domain.WakeInbox].Who == "l3" {
					if err := noteInboxCandidate(prev, ev); err != nil {
						return waitCheck{}, err
					}
				}
				// Alerts take their urgency from the inbox, even with L2 off.
				if ev.EntityKind == domain.EntityAlert && !inboxChanged[ev.EntityID] {
					continue
				}
			}
			if ev.Kind == domain.EventSupervisorTold && ev.EntityID == owner {
				open, err := openWords(ctx, r, owner)
				if err != nil {
					return waitCheck{}, err
				}
				if w := wordNotice(ev); wordIndex(open, w.Handle) >= 0 {
					noticeRefs = append(noticeRefs, waitNoticeRef{kind: w.Kind, handle: w.Handle, author: w.Author, text: w.Text, at: w.At})
					urgent = true
				}
				continue
			}
			if ref, ok := waitNotice(ev); ok && !wc.isOwnSupervisor(ev) && wc.byID[ref.dossierID].Owner == owner && domain.WakeRules[domain.WakeInbox].Who == "l3" {
				noticeRefs = append(noticeRefs, ref)
				urgent = true
				continue
			}
			if ref, ok, err := askNotice(ctx, r, owner, ev); err != nil {
				return waitCheck{}, err
			} else if ok {
				ref.handle = wc.byID[ref.dossierID].Handle.Handle
				noticeRefs = append(noticeRefs, ref)
				urgent = true
				continue
			}
			did := eventDossierID(ev)
			if did == "" {
				if wc.l2OffGoalEvent(ev) {
					wokeGoals[ev.EntityID] = ev
					urgent = true
				}
				continue
			}
			d, ok := wc.byID[did]
			if !ok {
				continue
			}
			if detail, _ := changeString(ev, "detail"); ev.Kind == domain.EventRuleApplied && strings.HasSuffix(detail, bySupervisorOf(owner)) {
				continue // its own upstream change
			}
			if wc.ownSupervisorItemAct(ev) {
				continue
			}
			detached := slices.Contains(d.Tags, domain.TagDetached)
			mine := d.Owner == owner || wc.awaited[d.ID] || ((!filed(d) || detached) && wc.isCreator(d))
			krClosed := filed(d) && wc.krOpen[d.KRID] == 0 && wc.krMine[d.KRID]
			afterState, hasState := changeString(ev, "state")
			closed := hasState && domain.TerminalState(domain.DossierState(afterState))
			ended = ended || closed && d.Owner == owner
			closedKRHere := closed && krClosed
			off := wc.l2OffForOwner(d)
			if !mine && !off {
				if closedKRHere {
					if _, seen := wokeDossiers[d.ID]; !seen {
						wokeDossiers[d.ID] = domain.WakeKRClosed
					}
					wokeKRs[d.KRID] = true
					hold(&informedAt, prev, ev)
				}
				continue
			}
			cause, settled := classifyWaitEvent(ev, d, wc.awaited[d.ID], krClosed)
			var fresh bool
			if mine && !domain.TerminalState(d.State) {
				fresh, err = wc.newFailure(ctx, r, d, ev)
				if err != nil {
					return waitCheck{}, err
				}
				if fresh {
					cause, settled = domain.WakeAcceptanceFailure, false
				}
			}
			if cause == "" && refusal(ev) {
				if n, err := refusals(ctx, r, ev); err != nil {
					return waitCheck{}, err
				} else if n == 2 {
					cause = domain.WakeRefusedTwice
				}
			}
			rule := domain.WakeRules[cause]
			switch {
			case fresh || rule.Who == "l3" && !settled || off:
				if cause == domain.WakeAwaited || cause == domain.WakeKRClosed || cause == domain.WakeItemClosed {
					hold(&informedAt, prev, ev)
				} else {
					urgent = true
				}
				if _, seen := wokeDossiers[d.ID]; !seen {
					wokeDossiers[d.ID] = cause
				}
				if ownNews(ev, cause) && !slices.Contains(events, d.ID) {
					events = append(events, d.ID)
				}
				if closedKRHere || (cause == domain.WakeKRClosed && d.KRID != "") {
					wokeKRs[d.KRID] = true
				}
				if cause == domain.WakeUpstreamChanged && dossierClosed(d) {
					summaryRows = append(summaryRows, row) // the summary names the change
				}
			case rule.Who == "summary" || settled:
				hold(&firstSummaryAt, prev, ev)
				summaryRows = append(summaryRows, row)
			}
		}
		if informedAt.IsZero() && firstSummaryAt.IsZero() {
			pendingCursor = scan
		}
		if !batchMore {
			break
		}
		if urgent {
			hasMore = true
			break
		}
	}

	result := domain.WaitInboxResult{
		ContractVersion: domain.ReadContractVersion, AsOf: at, Owner: owner,
		Cursor: scan, HasMore: hasMore, Events: events,
	}
	due := func(since time.Time, wait time.Duration) bool {
		return !since.IsZero() && !at.Before(since.Add(wait))
	}
	// The cursor moves past the closing that ended the last item, so this returns once.
	summaryDue := ended && wc.open == 0 || due(firstSummaryAt, summaryInterval)
	if !informedAt.IsZero() && !urgent && !summaryDue && !due(informedAt, gatherWindow) {
		dueAt := informedAt.Add(gatherWindow)
		if summaryAt := firstSummaryAt.Add(summaryInterval); !firstSummaryAt.IsZero() && summaryAt.Before(dueAt) {
			dueAt = summaryAt
		}
		return waitCheck{result: result, scanCursor: scan, pendingCursor: pendingCursor, dueAt: dueAt}, nil
	}
	if urgent || !informedAt.IsZero() {
		if err := s.matchWaitInbox(ctx, r, wc, pressingGroups, inboxChanged, noticeRefs, dossierID, dossierChanged, wokeDossiers, wokeKRs, wokeGoals, summaryRows, cursor, &result); err != nil {
			return waitCheck{}, err
		}
		if result.Count > 0 {
			return waitCheck{result: result, scanCursor: result.Cursor, pendingCursor: result.Cursor}, nil
		}
	}
	if len(summaryRows) > 0 {
		if summaryDue {
			lines, err := s.waitLines(ctx, r, wc, at)
			if err != nil {
				return waitCheck{}, err
			}
			summary, cutoff := buildWaitSummary(wc, summaryRows, nil)
			result.Summary, result.Open = summary, waitsForMember(lines, wc.owner)
			result.Count = len(result.Summary)
			if cutoff > cursor && cutoff < result.Cursor {
				result.Cursor = cutoff
				result.HasMore = true
			}
			return waitCheck{result: result, scanCursor: result.Cursor, pendingCursor: result.Cursor}, nil
		}
		return waitCheck{result: result, scanCursor: scan, pendingCursor: pendingCursor, dueAt: firstSummaryAt.Add(summaryInterval)}, nil
	}
	return waitCheck{result: result, scanCursor: scan, pendingCursor: scan}, nil
}

// A receipt also records successful checks and approvals. Match the exact
// evidence in the outbox before waking, even when a worker has already resumed.
func (wc waitContext) newFailure(ctx context.Context, r store.Reader, d domain.Dossier, ev domain.AuditRow) (bool, error) {
	switch ev.Kind {
	case domain.EventDossierReopened:
		wc.fresh[ev.EventID] = true
	case domain.EventVerdictRecorded:
		wc.fresh[ev.EntityID] = true
		if ev.Detail.ReasonCode != dispatch.ReviewDispositionCode {
			break
		}
		v, err := r.Verdict(ctx, ev.EntityID)
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return v.DossierID == d.ID && v.IntentRev == d.Intent.Rev && v.DeniedAt == nil && v.Repair == nil &&
			(v.Decision == domain.DecisionReject || v.Decision == domain.DecisionModify), err
	case domain.EventProbeRecorded:
		if d.Delivery == nil {
			break
		}
		if _, loaded := wc.probes[d.ID]; !loaded {
			probes, err := dispatch.LatestCommandResults(ctx, r, d, nil)
			if err != nil {
				return false, err
			}
			wc.probes[d.ID] = probes
		}
		for _, p := range wc.probes[d.ID] {
			if p.ID == ev.EntityID && p.Result == domain.VerificationFail {
				wc.failed[d.ID] = p
				return true, nil
			}
		}
	}
	return false, nil
}

// ownNews reports whether ev, which woke for its item, stays news once nothing about the item needs
// a decision. A stop, a transfer, a wait and what the inbox shows do not: the status has them for
// as long as they stand.
func ownNews(ev domain.AuditRow, cause domain.WakeCause) bool {
	return cause != domain.WakeItemStopped && cause != domain.WakeL2Transfer &&
		ev.Kind != domain.EventAskOpened && ev.Kind != domain.EventDossierWaitingChanged &&
		ev.EntityKind != domain.EntityAlert && ev.EntityKind != domain.EntityFinding
}

// repeatsAlert reports whether ev only updates an alert that stands already, such as its count or
// its list of items. A new kind or addressee and a rise in urgency are news, and so is each
// upstream change, which one alert collects.
func repeatsAlert(ev domain.AuditRow) bool {
	switch ev.Kind {
	case domain.EventDetectorAlert: // always beside the event that opens or updates the alert
		return true
	case domain.EventInboxAggregated:
		return !strings.HasPrefix(ev.Detail.ReasonCode, string(domain.AlertUpstreamChanged)+":") &&
			!slices.ContainsFunc(ev.Detail.Changes, func(ch domain.FieldChange) bool {
				if ch.Field != "tier" {
					return ch.Field == "kind" || ch.Field == "addressee"
				}
				return string(ch.After) == `"P0"` || string(ch.After) == `"P1"` && string(ch.Before) == `"FYI"`
			})
	}
	return false
}

func eventDossierID(ev domain.AuditRow) domain.ID {
	if ev.DossierID != nil && *ev.DossierID != "" {
		return *ev.DossierID
	}
	if ev.EntityKind == domain.EntityDossier {
		return ev.EntityID
	}
	return ""
}

func changeString(ev domain.AuditRow, field string) (string, bool) {
	for _, ch := range ev.Detail.Changes {
		if ch.Field == field && len(ch.After) > 0 {
			var s string
			if json.Unmarshal(ch.After, &s) == nil {
				return s, true
			}
		}
	}
	return "", false
}

func hasRoutingChange(ev domain.AuditRow) bool {
	return slices.ContainsFunc(ev.Detail.Changes, func(ch domain.FieldChange) bool {
		return ch.Field == "required_capabilities" || ch.Field == "min_model_tier"
	})
}

// refusal reports whether ev sends a delivery back because it was not accepted.
func refusal(ev domain.AuditRow) bool {
	return ev.Kind == domain.EventDossierStateChanged && ev.Detail.ReasonCode == "acceptance_failed" && ev.DossierRev != nil
}

// refusals counts the refused deliveries of the goal revision up to and including ev.
func refusals(ctx context.Context, r store.Reader, ev domain.AuditRow) (int, error) {
	rows, err := r.Audit(ctx, store.AuditFilter{DossierID: ev.DossierID, ThroughRev: ev.DossierRev,
		Kinds: []domain.EventKind{domain.EventDossierStateChanged, domain.EventIntentRevised, domain.EventDossierReopened}})
	n := 0
	for _, row := range rows {
		if row.Kind != domain.EventDossierStateChanged {
			n = 0
		}
		if refusal(row) {
			n++
		}
	}
	return n, err
}

func isL2RouteSteer(ev domain.AuditRow) bool {
	return ev.Kind == domain.EventDossierSteered && ev.Actor.Kind == domain.PrincipalRun && ev.Detail.ReasonCode == string(domain.CoordRoute)
}

// classifyWaitEvent maps one dossier-scoped audit row to its WakeCause in domain.WakeRules and
// reports whether it is a routine settled event for the supervisor summary.
func classifyWaitEvent(ev domain.AuditRow, d domain.Dossier, isAwaited, krClosed bool) (domain.WakeCause, bool) {
	switch ev.Kind {
	case domain.EventL3Escalated, domain.EventL2BudgetExhausted:
		if ev.Detail.ReasonCode == upstreamEscalatedReason {
			return "", false // the coalesced upstream alert wakes the owner (§4.2)
		}
		return domain.WakeL2Transfer, false
	case domain.EventL2Decision:
		switch domain.CoordinatorAction(ev.Detail.ReasonCode) {
		case domain.CoordEscalateIntent:
			if cause, _ := changeString(ev, domain.L2CauseField); cause == string(domain.WakeUpstreamChanged) {
				return "", false
			}
			return domain.WakeL2Transfer, false
		case domain.CoordStop:
			return domain.WakeItemStopped, false
		case domain.CoordRoute:
			return domain.WakeRuntimeChanged, true
		default:
			return domain.WakeL3Request, true
		}
	case domain.EventRuleApplied:
		cause, did, _ := strings.Cut(ev.Detail.ReasonCode, ":")
		settled := did != "" && did != ruleWokeL2 && did != ruleEscalated
		return domain.WakeCause(cause), settled
	case domain.EventL2WakeRequested:
		return domain.WakeCause(ev.Detail.ReasonCode), false
	case domain.EventRunFailover:
		return domain.WakeRuntimeChanged, true
	case domain.EventAskTimedOut:
		return domain.WakeInbox, false
	case domain.EventAskAnswered:
		return domain.WakeHumanWord, false
	}
	after, _ := changeString(ev, "waiting_on")
	waitsOn := domain.WaitingOn(after)
	if after, ok := changeString(ev, "state"); ok {
		st := domain.DossierState(after)
		if st == domain.DossierParked && waitsOn != domain.WaitTime { // parked until a time, it goes on by itself
			return domain.WakeItemStopped, false
		}
		if domain.TerminalState(st) {
			if isAwaited {
				return domain.WakeAwaited, false
			}
			if krClosed {
				return domain.WakeKRClosed, false
			}
			return domain.WakeItemClosed, true
		}
	}
	if waitsOn == domain.WaitL3 || isAwaited && waitsOn == domain.WaitHuman {
		return domain.WakeItemStopped, false
	}
	if ev.Actor.Kind == domain.PrincipalHuman && !ev.Detail.BySupervisor {
		switch ev.Kind {
		case domain.EventSteerApplied, domain.EventDossierSteered, domain.EventAskAnswered, domain.EventVerdictRecorded, domain.EventIntentRevised:
			return domain.WakeHumanWord, false
		}
	}
	if (ev.Kind == domain.EventDossierSteered || ev.Kind == domain.EventIntentRevised) && hasRoutingChange(ev) && !isL2RouteSteer(ev) {
		return domain.WakeRuntimeChanged, true
	}
	return "", false
}

// matchWaitInbox names what woke the owner's side, from the groups that pressing picked. Status then holds the lines of the status that show what matched, Notices the remarks and transfers on
// items the owner holds, and Summary any routine activity accumulated since the previous cursor.
func (s *service) matchWaitInbox(ctx context.Context, r store.Reader, wc waitContext, pressingGroups []domain.InboxGroup, inboxChanged map[domain.ID]bool, noticeRefs []waitNoticeRef, dossierID domain.ID, dossierChanged bool, wokeDossiers map[domain.ID]domain.WakeCause, wokeKRs map[domain.ID]bool, wokeGoals map[domain.ID]domain.AuditRow, summaryRows []domain.OutboxRow, startCursor int64, result *domain.WaitInboxResult) error {
	at := result.AsOf
	woke := map[domain.ID]bool{}
	wake := func(ref domain.ID, dossiers ...domain.ID) {
		woke[ref] = true
		if len(dossiers) == 1 {
			woke[dossiers[0]] = true
		}
	}

	if len(inboxChanged) > 0 {
		for _, g := range pressingGroups {
			for _, a := range g.Asks {
				if inboxChanged[a.ID] {
					result.Asks = append(result.Asks, a)
					wake(a.ID, a.DossierIDs...)
				}
			}
			for _, al := range g.Alerts {
				if inboxChanged[al.ID] {
					result.Alerts = append(result.Alerts, al)
					wake(al.ID, al.DossierIDs...)
				}
			}
			for _, f := range g.Findings {
				if inboxChanged[f.ID] {
					result.Findings = append(result.Findings, f)
					wake(f.ID, f.DossierID)
					woke[g.Findings[0].ID] = true // findings passed on share one line
				}
			}
		}
	}
	if len(noticeRefs) > 0 {
		dossiers := map[domain.ID]*domain.Dossier{}
		steersByDossier := map[domain.ID]map[domain.ID]string{}
		for _, ref := range noticeRefs {
			if ref.askID != "" || ref.dossierID == "" { // news of a question, or words to the supervisor
				result.Notices = append(result.Notices, domain.WaitNotice{
					Kind: ref.kind, DossierID: ref.dossierID, Handle: ref.handle,
					Author: ref.author, Text: ref.text, At: ref.at,
				})
				wake(ref.askID, ref.dossierID)
				continue
			}
			d, seen := dossiers[ref.dossierID]
			if !seen {
				loaded, err := r.Dossier(ctx, ref.dossierID)
				switch {
				case errors.Is(err, store.ErrNotFound):
					dossiers[ref.dossierID] = nil
				case err != nil:
					return err
				default:
					d = &loaded
					dossiers[ref.dossierID] = d
				}
			}
			if d == nil || d.Owner != wc.owner {
				continue
			}
			text := ref.text
			if ref.kind == "remark" {
				notes, loaded := steersByDossier[d.ID]
				if !loaded {
					steers, err := r.Steers(ctx, d.ID)
					if err != nil {
						return err
					}
					notes = make(map[domain.ID]string, len(steers))
					for _, st := range steers {
						if st.Payload.Note != nil {
							notes[st.ID] = *st.Payload.Note
						}
					}
					steersByDossier[d.ID] = notes
				}
				text = notes[ref.steerID]
			}
			result.Notices = append(result.Notices, domain.WaitNotice{
				Kind: ref.kind, DossierID: d.ID, Handle: d.Handle.Handle,
				Author: ref.author, Text: text, At: ref.at,
			})
			wake(d.ID)
		}
	}
	if dossierChanged {
		d, err := r.Dossier(ctx, dossierID)
		switch {
		case errors.Is(err, store.ErrNotFound):
		case err != nil:
			return err
		default:
			result.Dossier = &d
			wake(d.ID)
			result.Count++
		}
	}
	result.Count += len(result.Asks) + len(result.Alerts) + len(result.Findings) + len(result.Notices) + len(wokeGoals)
	for id := range wokeDossiers {
		if !woke[id] { // an item already named by an alert, ask or notice counts once
			result.Count++
		}
		wake(id)
	}
	if result.Count == 0 {
		return nil
	}
	lines, err := s.waitLines(ctx, r, wc, at)
	if err != nil {
		return err
	}
	delete(woke, "")
	inStatus := map[domain.ID]bool{}
	for _, line := range lines {
		if woke[line.DossierID] || woke[line.Ref] || wokeKRs[line.Ref] {
			result.Status = append(result.Status, line)
			inStatus[line.Key()] = true
		}
	}
	result.Open = waitsForMember(lines, wc.owner)
	result.Events = slices.DeleteFunc(result.Events, func(id domain.ID) bool { return !inStatus[id] })
	// Terminal or non-status woke items (awaited closing, KR all closed, human word on closed item)
	// get a concise line in Summary so the wake always explains itself.
	var extra []string
	for krID := range wokeKRs {
		if inStatus[krID] {
			continue
		}
		kr, err := r.KeyResult(ctx, krID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if !kr.Closed { // open without a line, as before its due date: the item's line explains the wake
			continue
		}
		extra = append(extra, fmt.Sprintf("key result closed: %s [%s] — all items closed", cmp.Or(kr.Title, string(krID)), shortWaitID(krID)))
	}
	for id, ev := range wokeGoals {
		title := wc.objTitles[id]
		switch ev.EntityKind {
		case domain.EntityKeyResult, domain.EntityLimit:
			title = wc.krTitles[id]
		case domain.EntityBudget:
			if len(ev.Detail.RelatedIDs) > 0 {
				title = wc.krTitles[ev.Detail.RelatedIDs[0]]
			}
		}
		extra = append(extra, fmt.Sprintf("goal event (%s): %s [%s]", ev.Kind, cmp.Or(title, string(id)), shortWaitID(id)))
	}
	for id, cause := range wokeDossiers {
		if inStatus[id] {
			continue
		}
		if d, ok := wc.byID[id]; ok {
			extra = append(extra, fmt.Sprintf("%s: %s [%s] — %s", cmp.Or(string(cause), "event"), d.DisplayTitle(), shortWaitID(d.ID), d.State))
		}
	}
	slices.Sort(extra)
	if len(summaryRows) > 0 || len(extra) > 0 {
		summary, cutoff := buildWaitSummary(wc, summaryRows, extra)
		if cutoff > startCursor && cutoff < result.Cursor {
			result.Cursor = cutoff
			result.HasMore = true
		}
		result.Summary = summary
	}
	return nil
}

// buildWaitSummary computes at most 40 lines from ledger records (no model): what L2 and the rules
// settled by cause, what changed below closed items, changes of runtime and what closed.
// Detached and unfiled closings are placed ahead of ordinary closings so bulk closings never crowd
// them out; if even detached closings exceed the remaining cap, cutoffCursor is set just before the
// first undelivered detached closing so the caller receives it on the next poll.
func buildWaitSummary(wc waitContext, rows []domain.OutboxRow, extra []string) ([]string, int64) {
	type causeGroup struct {
		count int
		items []string
	}
	settled := map[string]*causeGroup{}
	var settledKeys []string
	addSettled := func(key, item string) {
		g := settled[key]
		if g == nil {
			g = &causeGroup{}
			settled[key] = g
			settledKeys = append(settledKeys, key)
		}
		g.count++
		if len(g.items) < 2 && !slices.Contains(g.items, item) {
			g.items = append(g.items, item)
		}
	}

	var belowClosed, runtimeLines []string
	seenRuntime := map[string]bool{}
	type detachedClosing struct {
		line   string
		cursor int64
	}
	var detachedClosed []detachedClosing
	var closedLines []string
	seenClosed := map[domain.ID]bool{}
	type l2Key struct {
		dossier domain.ID
		run     domain.ID
		action  string
	}
	seenL2 := map[l2Key]bool{}

	for _, row := range rows {
		ev := row.Event
		d, ok := wc.byID[eventDossierID(ev)]
		if !ok {
			continue
		}
		label := fmt.Sprintf("%s [%s]", d.DisplayTitle(), shortWaitID(d.ID))
		switch ev.Kind {
		case domain.EventRuleApplied:
			cause, did, _ := strings.Cut(ev.Detail.ReasonCode, ":")
			detail, _ := changeString(ev, "detail")
			if domain.WakeCause(cause) == domain.WakeUpstreamChanged && dossierClosed(d) && detail != "" {
				if line := fmt.Sprintf("changed below: %s — %s", label, detail); !slices.Contains(belowClosed, line) {
					belowClosed = append(belowClosed, line)
				}
			} else if did != "" && did != ruleWokeL2 && did != ruleEscalated {
				addSettled(cause+" ("+did+")", label)
			}
		case domain.EventL2Decision:
			if ev.Detail.ReasonCode == "stale_base_rev" {
				break
			}
			runID := ev.Actor.ID
			if len(ev.Detail.RelatedIDs) > 0 {
				runID = ev.Detail.RelatedIDs[0]
			}
			key := l2Key{dossier: d.ID, run: runID, action: ev.Detail.ReasonCode}
			if seenL2[key] {
				break
			}
			seenL2[key] = true
			dec := domain.CoordinatorAction(ev.Detail.ReasonCode)
			if dec == domain.CoordRoute {
				line := fmt.Sprintf("runtime: %s — L2 routed (%s)", label, cmp.Or(l2DecisionReason(ev), "route"))
				if !seenRuntime[line] {
					seenRuntime[line] = true
					runtimeLines = append(runtimeLines, line)
				}
			} else if dec != domain.CoordEscalateIntent && dec != domain.CoordStop {
				if cause, ok := changeString(ev, domain.L2CauseField); ok && cause != "" {
					addSettled(cause+" (l2 "+string(dec)+")", label)
				} else {
					addSettled("l2 "+string(dec), label)
				}
			}
		case domain.EventRunFailover:
			line := fmt.Sprintf("runtime: %s — failover (%s)", label, cmp.Or(ev.Detail.ReasonCode, "pool"))
			if !seenRuntime[line] {
				seenRuntime[line] = true
				runtimeLines = append(runtimeLines, line)
			}
		case domain.EventDossierSteered, domain.EventIntentRevised:
			if hasRoutingChange(ev) && !isL2RouteSteer(ev) {
				line := fmt.Sprintf("runtime: %s — routing changed (%s)", label, cmp.Or(ev.Detail.ReasonCode, ev.Actor.String()))
				if !seenRuntime[line] {
					seenRuntime[line] = true
					runtimeLines = append(runtimeLines, line)
				}
			}
		}
		if after, ok := changeString(ev, "state"); ok && domain.TerminalState(domain.DossierState(after)) && !seenClosed[d.ID] {
			seenClosed[d.ID] = true
			result := after
			if d.ConfirmBasis != nil && *d.ConfirmBasis != "" {
				result += " (" + string(*d.ConfirmBasis) + ")"
			}
			line := fmt.Sprintf("closed: %s — %s", label, result)
			if !filed(d) || slices.Contains(d.Tags, domain.TagDetached) {
				detachedClosed = append(detachedClosed, detachedClosing{line: line, cursor: row.Cursor})
			} else {
				closedLines = append(closedLines, line)
			}
		}
	}

	rest := belowClosed
	slices.Sort(settledKeys)
	for _, k := range settledKeys {
		g := settled[k]
		tail := strings.Join(g.items, ", ")
		if g.count > len(g.items) {
			tail += fmt.Sprintf(" (+%d more)", g.count-len(g.items))
		}
		rest = append(rest, fmt.Sprintf("settled (%s): %d — %s", k, g.count, tail))
	}
	rest = append(rest, runtimeLines...)

	// Put detached/unfiled closings first so bulk closings never crowd them out,
	// and cap the cursor before any undelivered detached closing when the 40-line cap is exceeded.
	rest = append(rest, closedLines...)

	total := len(extra) + len(detachedClosed) + len(rest)
	if total <= summaryMaxLines {
		lines := make([]string, 0, total)
		lines = append(lines, extra...)
		for _, dc := range detachedClosed {
			lines = append(lines, dc.line)
		}
		lines = append(lines, rest...)
		return lines, 0
	}
	avail := summaryMaxLines - 1
	extraBudget := min(len(extra), avail-min(len(detachedClosed), (avail+1)/2))
	detachedLimit := avail - extraBudget
	var cutoff int64
	if len(detachedClosed) > detachedLimit {
		cutoff = detachedClosed[detachedLimit].cursor - 1
		detachedClosed = detachedClosed[:detachedLimit]
	}
	lines := make([]string, 0, total)
	lines = append(lines, extra[:extraBudget]...)
	for _, dc := range detachedClosed {
		lines = append(lines, dc.line)
	}
	lines = append(lines, rest...)
	lines = append(lines, extra[extraBudget:]...)
	return capSummaryLines(lines), cutoff
}

func capSummaryLines(lines []string) []string {
	if len(lines) <= summaryMaxLines {
		return lines
	}
	rest := len(lines) - (summaryMaxLines - 1)
	out := make([]string, summaryMaxLines)
	copy(out, lines[:summaryMaxLines-1])
	out[summaryMaxLines-1] = fmt.Sprintf("… and %d more", rest)
	return out
}

func l2DecisionReason(ev domain.AuditRow) string {
	if dec := domain.L2DecisionOf(ev); dec != nil {
		return dec.Reason()
	}
	return ""
}

func shortWaitID(id domain.ID) string {
	s := string(id)
	if len(s) > 8 {
		return s[len(s)-8:]
	}
	return s
}

// waitOutbox blocks until a new outbox row appears after cursor or ctx ends. It reuses the
// store's live wakeup when the ledger supports it (store.OutboxStream, the same primitive behind
// the SSE event stream) and otherwise polls, mirroring internal/api/events.go's fallback for a
// store without one.
func (s *service) waitOutbox(ctx context.Context, cursor int64) error {
	if stream, ok := s.db.(store.OutboxStream); ok {
		return stream.Wait(ctx, cursor)
	}
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
