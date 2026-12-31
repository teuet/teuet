package kernel

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// dossierFacts is what one dossier's pipeline is derived from: its runs and the records each stage leaves behind.
type dossierFacts struct {
	runs          []domain.Run
	attempts      map[domain.RunRole]int
	probes        []domain.ProbeResult
	currentProbes []domain.ProbeResult // non-nil when verification is bound to a landed delivery
	verdicts      []domain.Verdict
	effects       []domain.SideEffect
	findings      []domain.AuditFinding
	confirmedAt   *time.Time
	changedAt     time.Time // domain.BoardCell.ChangedAt, zero when unknown
	noMerge       bool      // an item without a merge run has no merge stage
	mergeName     string    // domain.Dossier.MergeName
	wait          *domain.DossierWait
	mergeWait     *domain.DossierWait
	outcome       *domain.Outcome
	probed        bool // the intent declares probe checks, so a verify stage applies
	requirement   noteFacts
	design        noteFacts
	reviewNot     string              // the author's vendor while the queued review waits for another one
	delivery      domain.Hash         // the delivery on the current intent, if any
	reviewReason  string              // why that delivery, if small, skips or needs review (dispatch.ReasonSmallDelivery*)
	seen          bool                // a supervisor's approval replaced the review of that delivery
	auditNot      string              // the same for the queued audit
	defects       []domain.AuditRow   // defect reports (EventDefectReported)
	reopens       []domain.AuditRow   // reopenings (EventDossierReopened)
	roundReturn   *domain.RoundReturn // boundary of the present round, even after approval
	returnID      domain.ID           // the reopening event or verdict that started it
	cur           *dossierFacts       // present-round view when roundReturn != nil
}

func (f *dossierFacts) present() *dossierFacts {
	if f == nil {
		return &dossierFacts{}
	}
	if f.cur != nil {
		return f.cur
	}
	return f
}

func reopenReason(row domain.AuditRow) string {
	for _, ch := range row.Detail.Changes {
		var reason string
		if ch.Field == "reason" && json.Unmarshal(ch.After, &reason) == nil && strings.TrimSpace(reason) != "" {
			return reason
		}
	}
	return row.Detail.ReasonCode
}

// splitRound keeps earlier evidence out of the pipeline even when the reason is settled.
func (f *dossierFacts) splitRound(d domain.Dossier, rows []domain.AuditRow, designHashes []domain.Hash) {
	if d.State == domain.DossierCancelled {
		return
	}
	var best *domain.RoundReturn
	var opener *domain.Verdict
	for _, row := range rows {
		if row.Kind != domain.EventDossierReopened {
			continue
		}
		if best == nil || !row.At.Before(best.At) {
			f.returnID = row.EventID
			best = &domain.RoundReturn{
				Kind:   "reopened",
				Reason: reasonText(reopenReason(row)),
				At:     row.At,
				By:     row.Actor,
			}
		}
	}
	for _, v := range f.verdicts {
		if v.DeniedAt != nil || (v.Decision != domain.DecisionReject && v.Decision != domain.DecisionModify) {
			continue
		}
		if v.ArtifactSHA256 != "" && slices.Contains(designHashes, v.ArtifactSHA256) {
			continue
		}
		// A rejection on the current un-reworked delivery is part of the present round, not an earlier one.
		if (d.State == domain.DossierDelivered || d.State == domain.DossierConfirmed) && d.Delivery != nil &&
			d.Delivery.IntentRev == v.IntentRev && d.Delivery.ArtifactSHA256 == v.ArtifactSHA256 {
			continue
		}
		// A rejection that stopped the item (e.g. waiting on L2 with no worker run queued after it)
		// belongs to the present round as a stop reason, not a sent-back rework round.
		if d.WaitingOn == domain.WaitL2 && !slices.ContainsFunc(f.runs, func(r domain.Run) bool {
			return r.Role == domain.RunWorker && r.IntentRev == d.Intent.Rev && !r.QueuedAt.Before(v.CreatedAt)
		}) {
			continue
		}
		if best == nil || v.CreatedAt.After(best.At) {
			f.returnID = v.ID
			opener = &v
			best = &domain.RoundReturn{
				Kind:   "sent_back",
				Reason: reasonText(cmp.Or(findingTitle(v.Reason), v.Reason)),
				At:     v.CreatedAt,
				By:     v.Principal,
			}
		}
	}
	f.roundReturn = best
	f.cur = presentRoundFacts(d, f, opener)
}

// openReturn reports only an outstanding reason. Approval settles the previous
// round even when the delivery still owes checks or has yet to land.
func (f *dossierFacts) openReturn() *domain.RoundReturn {
	if f == nil || f.roundReturn == nil || f.confirmedAt != nil {
		return nil
	}
	cur := f.present()
	if cur.delivery == "" {
		return f.roundReturn
	}
	if cur.seen || cur.reviewReason == dispatch.ReasonSmallDeliverySkipsReviewer {
		return nil
	}
	for _, v := range cur.verdicts {
		if v.DeniedAt != nil || v.CreatedAt.Before(f.roundReturn.At) {
			continue
		}
		if v.Decision == domain.DecisionApprove && v.ArtifactSHA256 == cur.delivery || v.Repairs(cur.delivery) {
			return nil
		}
	}
	return f.roundReturn
}

// presentRoundFacts narrows f to evidence from the present round when f.roundReturn is set.
func presentRoundFacts(d domain.Dossier, f *dossierFacts, opener *domain.Verdict) *dossierFacts {
	if f == nil || f.roundReturn == nil {
		return nil
	}
	since := f.roundReturn.At
	cur := *f
	cur.cur = nil
	// A reviewer can open the round and deliver its repair in the same act.
	// Its run started earlier, but its files and verdict belong to the repair.
	repaired := opener != nil && opener.IntentRev == d.Intent.Rev && opener.Repairs(f.delivery)
	cur.runs = slices.DeleteFunc(slices.Clone(f.runs), func(r domain.Run) bool {
		if r.IntentRev != d.Intent.Rev {
			return true
		}
		if repaired && r.ID == opener.Principal.ID {
			return false
		}
		return r.EndedAt != nil && r.QueuedAt.Before(since)
	})
	deliveryCurrent := d.Delivery != nil && d.Delivery.IntentRev == d.Intent.Rev &&
		(repaired || f.roundReturn.Kind == "reopened" && !d.Delivery.DeliveredAt.Before(since) || d.Delivery.DeliveredAt.After(since))
	if !deliveryCurrent {
		cur.delivery = ""
		cur.currentProbes = nil
		cur.reviewReason = ""
		cur.seen = false
	}
	cur.probes = slices.DeleteFunc(slices.Clone(f.probes), func(p domain.ProbeResult) bool {
		return !deliveryCurrent || p.IntentRev != d.Intent.Rev || p.DeliverySHA256 != cur.delivery || p.RecordedAt.Before(since)
	})
	cur.verdicts = slices.DeleteFunc(slices.Clone(f.verdicts), func(v domain.Verdict) bool {
		return v.IntentRev != d.Intent.Rev || !v.CreatedAt.After(since) && !(repaired && v.ID == opener.ID)
	})
	cur.findings = slices.DeleteFunc(slices.Clone(f.findings), func(af domain.AuditFinding) bool {
		return !af.CreatedAt.After(since)
	})
	cur.effects = slices.DeleteFunc(slices.Clone(f.effects), func(e domain.SideEffect) bool {
		return e.IntentRev != d.Intent.Rev || e.UpdatedAt.Before(since)
	})
	return &cur
}

// presentRoundView projects the present-round membership of a dossier's records from the same
// presentRoundFacts logic the pipeline uses, so DossierView readers never recompute round splits (K4).
func presentRoundView(f *dossierFacts) *domain.PresentRound {
	cur := f.present()
	p := &domain.PresentRound{
		DeliveryCurrent: cur.delivery != "",
	}
	for _, r := range cur.runs {
		p.RunIDs = append(p.RunIDs, r.ID)
	}
	for _, v := range cur.verdicts {
		p.VerdictIDs = append(p.VerdictIDs, v.ID)
		if v.Repairs(cur.delivery) {
			p.RepairRunID = v.Principal.ID
		}
	}
	for _, af := range cur.findings {
		p.FindingIDs = append(p.FindingIDs, af.ID)
	}
	for _, e := range cur.effects {
		p.EffectOpIDs = append(p.EffectOpIDs, e.OpID)
	}
	return p
}

// primaryActiveRun picks the one active run that names the current running stage for CLI, tree,
// item page, and team views alike: earliest WorkStart, breaking ties by run ID (K2).
func primaryActiveRun(runs []domain.Run) (domain.Run, bool) {
	active := activeRuns(runs)
	if len(active) == 0 {
		return domain.Run{}, false
	}
	return slices.MinFunc(active, func(a, b domain.Run) int {
		return cmp.Or(a.WorkStart().Compare(b.WorkStart()), cmp.Compare(a.ID, b.ID))
	}), true
}

// landedCommits lists commits on the target branches from the current unconfirmed round.
func landedCommits(d domain.Dossier, effects []domain.SideEffect, rows []domain.AuditRow) []domain.LandedCommit {
	if d.State == domain.DossierConfirmed || d.Bundled() {
		return nil
	}
	var firstRev domain.Revision
	for _, row := range slices.Backward(rows) {
		if firstRev = dispatch.ReopenedIntentRevision(row); firstRev != 0 {
			break
		}
	}
	var out []domain.LandedCommit
	for _, e := range slices.SortedStableFunc(slices.Values(effects), func(a, b domain.SideEffect) int { return a.UpdatedAt.Compare(b.UpdatedAt) }) {
		if e.Action != domain.ActionMerge || e.State != domain.SideEffectCommitted || e.ResultRef == "" || e.Reason == domain.SideEffectAlreadyPresent || e.IntentRev < firstRev {
			continue
		}
		branch, _, _ := strings.Cut(e.Target, "@")
		out = append(out, domain.LandedCommit{Branch: strings.Replace(branch, "refs/heads/", "", 1), Commit: e.ResultRef})
	}
	return out
}

// itemOutcome names how a confirmed item ended, or is nil before that. seen is dossierFacts.seen.
func itemOutcome(d domain.Dossier, effects []domain.SideEffect, seen bool) *domain.Outcome {
	switch {
	case d.State != domain.DossierConfirmed:
		return nil
	case len(d.RepoTargets) == 0 && seen:
		return &domain.Outcome{Kind: domain.OutcomeSeen}
	case len(d.RepoTargets) == 0:
		return &domain.Outcome{Kind: domain.OutcomeReviewed}
	case d.Operation() != "":
		return &domain.Outcome{Kind: domain.OutcomeOperated}
	case !d.Bundled():
		return &domain.Outcome{Kind: domain.OutcomeMerged}
	}
	var last domain.SideEffect
	for _, e := range effects {
		if e.Action == domain.ActionMerge && e.State == domain.SideEffectCommitted && e.IntentRev == d.Intent.Rev && !e.UpdatedAt.Before(last.UpdatedAt) {
			last = e
		}
	}
	return &domain.Outcome{Kind: domain.OutcomePublished, Version: last.ResultRef}
}

// noteFacts is the evidence behind one Requirement or Design step: the plan/design artifact
// hashes linked to it, oldest first, and when the note belongs to an upstream dependency rather
// than the item's own run, that item's handle and live status. A zero value means it did not happen.
type noteFacts struct {
	hashes   []domain.Hash
	endedAt  *time.Time
	from     string
	status   domain.PipelineStatus
	by       string
	decision domain.Decision
	reason   string
}

func (n noteFacts) empty() bool { return len(n.hashes) == 0 && n.from == "" && n.by == "" }

// Finished items have no live waits. First locate the present round, then
// fetch the stage runs within it, keeping their original attempt counts.
func (w *workFacts) finishedPipelines(ctx context.Context, r store.Reader) error {
	finished := workFacts{byID: w.byID}
	for _, d := range w.dossiers {
		if domain.TerminalState(d.State) && d.FoldedInto == nil {
			finished.dossiers = append(finished.dossiers, d)
			finished.ids = append(finished.ids, d.ID)
		}
	}
	if len(finished.ids) == 0 {
		return nil
	}
	rows, err := r.PipelineEvents(ctx, finished.ids)
	if err != nil {
		return err
	}
	finished.effects, err = r.SideEffects(ctx, store.SideEffectFilter{DossierIDs: finished.ids})
	if err != nil {
		return err
	}
	if err := finished.collectFacts(ctx, r, rows); err != nil {
		return err
	}
	var scopes []store.PipelineScope
	for _, d := range finished.dossiers {
		f := finished.facts[d.ID]
		w.facts[d.ID] = f
		f.present().runs = nil
		scope := store.PipelineScope{ID: d.ID}
		if ret := f.roundReturn; ret != nil {
			scope.Rev, scope.Since = d.Intent.Rev, ret.At.UnixMicro()
		}
		scopes = append(scopes, scope)
	}
	runs, err := r.PipelineRuns(ctx, scopes)
	if err != nil {
		return err
	}
	for _, run := range runs {
		f := w.facts[*run.DossierID].present()
		f.runs = append(f.runs, run.Run)
		if f.attempts == nil {
			f.attempts = make(map[domain.RunRole]int)
		}
		f.attempts[run.Role] = run.Attempts
	}
	return nil
}

// collectFacts reads the records behind the pipelines of the selected items.
func (w *workFacts) collectFacts(ctx context.Context, r store.Reader, rows []domain.AuditRow) error {
	noted := w.ids // and the requirements and designs that these follow
	for _, d := range w.dossiers {
		for _, id := range d.DependsOn {
			if slices.Contains([]string{"requirement", "design"}, taskType(w.byID[id])) {
				noted = append(slices.Clip(noted), id)
			}
		}
	}
	notes, err := r.NotesOf(ctx, noted)
	if err != nil {
		return err
	}
	links := make(map[domain.ID][]store.Note, len(w.dossiers))
	for _, note := range notes {
		links[note.DossierID] = append(links[note.DossierID], note)
	}

	facts := make(map[domain.ID]*dossierFacts, len(w.dossiers))
	for _, d := range w.dossiers {
		f := &dossierFacts{confirmedAt: d.ConfirmedAt, noMerge: !d.HasMerge(), mergeName: d.MergeName()}
		for _, c := range d.Intent.Acceptance {
			f.probed = f.probed || c.Kind.IsCommand()
		}
		f.requirement = noteStep(d, w.byID, links, domain.ArtifactPlan, "requirement")
		f.design = noteStep(d, w.byID, links, domain.ArtifactDesign, "design")
		facts[d.ID] = f
	}
	probes, err := r.ProbeResultsOf(ctx, w.ids)
	if err != nil {
		return err
	}
	for _, probe := range probes {
		if f := facts[probe.DossierID]; f != nil {
			f.probes = append(f.probes, probe)
		}
	}
	verdicts, err := r.VerdictsOf(ctx, w.ids)
	if err != nil {
		return err
	}
	for _, verdict := range verdicts {
		if f := facts[verdict.DossierID]; f != nil {
			f.verdicts = append(f.verdicts, verdict)
		}
	}
	// A worker-chosen design refers to the first worker. For a stopped
	// L2 decision the latest worker tells us whether work resumed.
	if w.runs == nil {
		var workers []store.PipelineScope
		for _, d := range w.dossiers {
			if domain.TerminalState(d.State) && (d.WaitingOn == domain.WaitL2 || slices.ContainsFunc(links[d.ID], func(n store.Note) bool { return n.Type == domain.ArtifactDesign })) {
				workers = append(workers, store.PipelineScope{ID: d.ID, Rev: d.Intent.Rev, WorkersOnly: true})
			}
		}
		if len(workers) > 0 {
			runs, err := r.PipelineRuns(ctx, workers)
			if err != nil {
				return err
			}
			for _, run := range runs {
				w.runs = append(w.runs, run.Run)
			}
		}
	}
	for _, run := range w.runs {
		if f := facts[ptrID(run.DossierID)]; f != nil && run.Kind != domain.KindShadow {
			f.runs = append(f.runs, run)
		}
	}
	for _, e := range w.effects {
		if f := facts[e.DossierID]; f != nil && (e.Action == domain.ActionMerge || e.Action == domain.ActionPush) {
			f.effects = append(f.effects, e)
		}
	}
	for _, d := range w.dossiers {
		enrichDesignStep(d, facts[d.ID], links[d.ID])
	}
	findings, err := r.AuditFindingsOf(ctx, w.ids)
	if err != nil {
		return err
	}
	for _, af := range findings {
		if f := facts[af.DossierID]; f != nil {
			f.findings = append(f.findings, af)
		}
	}
	w.facts = facts
	return w.collectPipelineHistory(ctx, r, rows)
}

var pipelineAuditKinds = []domain.EventKind{
	domain.EventDefectReported, domain.EventDossierTouched, domain.EventVerdictRecorded,
	domain.EventAskOpened, domain.EventAskAnswered, domain.EventAskWithdrawn,
}

// noteChanges dates the last change of each item that a reader cares about. How an item ended is
// its last one, unless a question about it came later.
func (w *workFacts) noteChanges(rows []domain.AuditRow) {
	note := func(id domain.ID, at time.Time) {
		if f := w.facts[id]; f != nil {
			f.changedAt = later(f.changedAt, at)
		}
	}
	for _, row := range rows {
		switch row.Kind {
		case domain.EventAskOpened, domain.EventAskAnswered, domain.EventAskWithdrawn:
			if row.Detail.ReasonCode == askJoinedCode { // an open question took in another item, whose wait changed
				continue
			}
			for _, id := range row.Detail.RelatedIDs {
				note(id, row.At)
			}
			note(ptrID(row.DossierID), row.At)
		default:
			if id := ptrID(row.DossierID); changesItem(w.byID[id], row) {
				note(id, row.At)
			}
		}
	}
	for _, d := range w.dossiers {
		if d.ConfirmedAt != nil {
			note(d.ID, *d.ConfirmedAt)
		}
		if domain.TerminalState(d.State) {
			continue
		}
		f := w.facts[d.ID]
		for _, run := range f.runs {
			if run.LeasedAt != nil && run.Role != domain.RunCoordinator && run.Role != domain.RunProposer {
				note(d.ID, *run.LeasedAt)
				if run.Role == domain.RunVerifier && run.EndedAt != nil {
					note(d.ID, *run.EndedAt)
				}
			}
		}
		for _, e := range f.effects {
			if e.Action == domain.ActionMerge && e.State == domain.SideEffectCommitted {
				note(d.ID, e.UpdatedAt)
			}
		}
	}
}

// changesItem reports whether row brought d to its state or, while d is unfinished, judged, blocked or unblocked it.
func changesItem(d domain.Dossier, row domain.AuditRow) bool {
	if state, _ := changeString(row, "state"); state != "" && state == string(d.State) {
		return true
	}
	if domain.TerminalState(d.State) {
		return false
	}
	return row.Kind == domain.EventDossierCreated || row.Kind == domain.EventVerdictRecorded ||
		slices.ContainsFunc(row.Detail.Changes, func(ch domain.FieldChange) bool {
			return ch.Field == "waiting_on" && blocked(ch.Before) != blocked(ch.After)
		})
}

// blocked reports whether a recorded waiting_on stops the item. A wait for a node or for quota is a run in the queue.
func blocked(raw json.RawMessage) bool {
	var on domain.WaitingOn
	return json.Unmarshal(raw, &on) == nil &&
		!slices.Contains([]domain.WaitingOn{"", domain.WaitNone, domain.WaitNode, domain.WaitQuota}, on)
}

func (w *workFacts) collectPipelineHistory(ctx context.Context, r store.Reader, rows []domain.AuditRow) error {
	w.noteChanges(rows)
	facts := w.facts
	history := make(map[domain.ID][]domain.AuditRow)
	for _, d := range w.dossiers {
		if d.Delivery != nil && d.Delivery.IntentRev == d.Intent.Rev {
			facts[d.ID].delivery = d.Delivery.ArtifactSHA256
		}
	}
	approvals := make(map[domain.ID][]domain.AuditRow) // those that replaced a review
	for _, row := range rows {
		if row.DossierID == nil {
			continue
		}
		id := *row.DossierID
		switch row.Kind {
		case domain.EventVerdictRecorded:
			if row.Detail.ReasonCode == dispatch.SeenByL3Code {
				approvals[id] = append(approvals[id], row)
			}
		case domain.EventDefectReported:
			if f := facts[id]; f != nil {
				f.defects = append(f.defects, row)
			}
		case domain.EventDossierReopened:
			if f := facts[id]; f != nil {
				f.reopens = append(f.reopens, row)
			}
		case domain.EventDossierTouched:
			// The latest note counts: a skip can turn into a review of the same delivery.
			if f := facts[id]; f != nil && f.delivery != "" && strings.HasPrefix(row.Detail.ReasonCode, "small_delivery_") &&
				slices.Contains(row.Detail.ArtifactHashes, f.delivery) {
				f.reviewReason = row.Detail.ReasonCode
			}
		case domain.EventProbeRecorded:
			history[id] = append(history[id], row)
		}
	}
	for _, d := range w.dossiers {
		f := facts[d.ID]
		f.splitRound(d, f.reopens, f.design.hashes)
		f.seen = dispatch.SeenByL3(d, approvals[d.ID], f.present().verdicts) != nil
		if f.cur != nil {
			f.cur.seen = f.seen && f.cur.delivery != ""
		}
		f.outcome = itemOutcome(d, f.effects, f.seen)
		if d.State == domain.DossierConfirmed && f.present().delivery != "" {
			receipts, err := currentProbes(ctx, r, d, f.probes, domain.NonNilSlice(history[d.ID]))
			if err != nil {
				return err
			}
			f.present().currentProbes = domain.NonNilSlice(receipts)
		}
	}
	return nil
}

func taskType(d domain.Dossier) string { return strings.ToLower(strings.TrimSpace(d.TaskType)) }

// noteStep derives the evidence behind one Requirement or Design step for dossier d: its own
// linked notes of artifact type want, else, when it directly depends on an item whose task_type
// is task, that item's own notes or (absent those) its live status while it runs.
func noteStep(d domain.Dossier, byID map[domain.ID]domain.Dossier, links map[domain.ID][]store.Note,
	want domain.ArtifactType, task string,
) noteFacts {
	if hashes, latest := notedHashes(links[d.ID], want); len(hashes) > 0 {
		return noteFacts{hashes: hashes, endedAt: latest}
	}
	for _, depID := range domain.OrderedIDs(d.DependsOn) {
		dep, ok := byID[depID]
		if !ok || taskType(dep) != task {
			continue
		}
		if hashes, latest := notedHashes(links[dep.ID], want); len(hashes) > 0 {
			return noteFacts{hashes: hashes, endedAt: latest, from: dep.Handle.Handle}
		}
		if status, ok := upstreamLiveStatus(dep.State); ok {
			return noteFacts{from: dep.Handle.Handle, status: status}
		}
	}
	return noteFacts{}
}

// notedHashes returns one dossier's own linked artifact hashes of type want, oldest first, with
// the latest link time (zero when there are none).
func notedHashes(notes []store.Note, want domain.ArtifactType) ([]domain.Hash, *time.Time) {
	matches := slices.DeleteFunc(slices.Clone(notes), func(n store.Note) bool { return n.Type != want })
	if len(matches) == 0 {
		return nil, nil
	}
	slices.SortFunc(matches, func(a, b store.Note) int {
		return cmp.Or(a.LinkedAt.Compare(b.LinkedAt), cmp.Compare(a.ID, b.ID))
	})
	hashes := make([]domain.Hash, len(matches))
	for i, l := range matches {
		hashes[i] = l.ArtifactSHA256
	}
	latest := matches[len(matches)-1].LinkedAt
	return hashes, &latest
}

// upstreamLiveStatus reports the Requirement/Design status to show for a dependency that has not
// yet produced its note: ok is false once nothing has happened (never started) or nothing more
// will (confirmed with no note, or cancelled), so the step is left absent rather than guessed at.
func upstreamLiveStatus(state domain.DossierState) (domain.PipelineStatus, bool) {
	switch state {
	case domain.DossierRunning, domain.DossierDelivered:
		return domain.PipelineRunning, true
	case domain.DossierParked:
		return domain.PipelineWaitingHuman, true
	default:
		return "", false
	}
}

func ptrID(p *domain.ID) domain.ID {
	if p == nil {
		return ""
	}
	return *p
}

// pipeline derives one dossier's stages from its state and facts (K2: pure, no clock). The six fixed stages
// always appear, except the merge of an item without a merge run; a stage that left no record is pending while the dossier can still reach it and skipped once
// it is confirmed or cancelled. Requirement, Design, and Feedback are emitted only when they happened: a
// Requirement/Design step appears before Work when a plan/design note exists (its own or an upstream
// dependency's), and a Feedback step appears after Confirm when a defect was reported against this item.
func pipeline(state domain.DossierState, wait domain.WaitingOn, f *dossierFacts) []domain.PipelineStep {
	f = f.present()
	done := state == domain.DossierConfirmed || state == domain.DossierCancelled
	steps := []domain.PipelineStep{}
	if s, ok := noteStepOut(domain.StageRequirement, f.requirement); ok {
		steps = append(steps, s)
	}
	if s, ok := noteStepOut(domain.StageDesign, f.design); ok {
		steps = append(steps, s)
	}
	steps = append(steps, workStep(state, f), verifyStep(f), reviewStep(f), auditStep(f))
	if !f.noMerge {
		steps = append(steps, mergeStep(f))
	}
	steps = append(steps, confirmStep(state, wait, f))
	for i := range steps {
		st := &steps[i]
		if done {
			switch st.Status {
			case domain.PipelinePending:
				st.Status = domain.PipelineSkipped
			case domain.PipelineRunning:
				st.Status, st.SkipReason = domain.PipelineSkipped, "run_interrupted"
			case domain.PipelineWaitingHuman:
				st.Status = domain.PipelineSkipped
				if st.Stage == domain.StageAudit {
					st.Status = domain.PipelineFlagged
				}
			}
		}
		if st.Status == domain.PipelineSkipped && st.SkipReason == "" {
			switch state {
			case domain.DossierConfirmed:
				st.SkipReason = "landed_before_stage"
				if f.outcome != nil && f.outcome.Kind != domain.OutcomeMerged {
					st.SkipReason = "done_before_stage"
				}
			case domain.DossierCancelled:
				st.SkipReason = "item_cancelled"
			}
		}
	}
	if s, ok := feedbackStep(f); ok {
		steps = append(steps, s)
	}
	return steps
}

// enrichDesignStep derives Design stage status, review outcome, and decider for an item
// that used --design-first or a worker-chosen design run on its current intent revision.
func enrichDesignStep(d domain.Dossier, f *dossierFacts, notes []store.Note) {
	var firstWorker *domain.Run
	for i := range f.runs {
		rn := &f.runs[i]
		if rn.Role == domain.RunWorker && rn.IntentRev == d.Intent.Rev && rn.Kind != domain.KindShadow {
			if firstWorker == nil || rn.QueuedAt.Before(firstWorker.QueuedAt) || (rn.QueuedAt.Equal(firstWorker.QueuedAt) && rn.ID < firstWorker.ID) {
				firstWorker = rn
			}
		}
	}
	var first *store.Note
	for i := range notes {
		l := &notes[i]
		if l.IntentRev == d.Intent.Rev && l.RunID != nil && l.Type == domain.ArtifactDesign {
			if !d.Intent.DesignFirst && (firstWorker == nil || *l.RunID != firstWorker.ID) {
				continue
			}
			if first == nil || l.LinkedAt.Before(first.LinkedAt) || (l.LinkedAt.Equal(first.LinkedAt) && l.ID < first.ID) {
				first = l
			}
		}
	}
	if !d.Intent.DesignFirst && first == nil {
		return
	}
	if d.Intent.DesignFirst {
		f.design.by = "supervisor"
	} else {
		f.design.by = "worker"
	}
	if first == nil {
		f.design.status = domain.PipelinePending
		for _, r := range f.runs {
			if r.Role == domain.RunWorker && r.IntentRev == d.Intent.Rev && r.EndedAt == nil {
				f.design.status = domain.PipelineRunning
				break
			}
		}
		return
	}
	var latest *domain.Verdict
	for i := range f.verdicts {
		v := &f.verdicts[i]
		if v.IntentRev == d.Intent.Rev && v.ArtifactSHA256 == first.ArtifactSHA256 &&
			v.Provenance == domain.VerdictAgent && v.DeniedAt == nil {
			if latest == nil || v.CreatedAt.After(latest.CreatedAt) {
				latest = v
			}
		}
	}
	if latest != nil {
		f.design.decision = latest.Decision
		f.design.reason = latest.Reason
		switch latest.Decision {
		case domain.DecisionApprove:
			f.design.status = domain.PipelinePassed
		case domain.DecisionReject:
			f.design.status = domain.PipelineFlagged
		case domain.DecisionModify:
			f.design.status = domain.PipelineFailed
		}
		return
	}
	if d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev {
		f.design.status = domain.PipelineRunning
	} else {
		f.design.status = domain.PipelinePassed
	}
}

// noteStepOut renders noteFacts as a PipelineStep: passed with its hashes when a note exists, else
// the upstream dependency's live status while it works toward one. ok is false when nothing happened.
func noteStepOut(stage domain.PipelineStage, n noteFacts) (domain.PipelineStep, bool) {
	if n.empty() {
		return domain.PipelineStep{}, false
	}
	st := domain.PipelineStep{
		Stage: stage, From: n.from, Attempts: 1,
		DesignBy: n.by, ReviewDecision: n.decision, ReviewReason: n.reason,
	}
	if len(n.hashes) > 0 {
		st.Artifacts, st.EndedAt, st.Attempts = n.hashes, n.endedAt, len(n.hashes)
		st.Status = domain.PipelinePassed
	}
	if n.status != "" {
		st.Status = n.status
	}
	return st, true
}

// feedbackStep reports a Feedback step when a defect was reported against this dossier. A confirmed
// dossier is never reopened (SPEC §3.2), so every defect.reported event already postdates landing.
func feedbackStep(f *dossierFacts) (domain.PipelineStep, bool) {
	if len(f.defects) == 0 {
		return domain.PipelineStep{}, false
	}
	rows := slices.Clone(f.defects)
	slices.SortFunc(rows, func(a, b domain.AuditRow) int { return cmp.Or(a.At.Compare(b.At), cmp.Compare(a.EventID, b.EventID)) })
	last := rows[len(rows)-1].At
	return domain.PipelineStep{Stage: domain.StageFeedback, Status: domain.PipelineFailed, Attempts: len(rows), EndedAt: &last}, true
}

func (f *dossierFacts) count(role domain.RunRole, runs []domain.Run) int {
	return max(len(runs), f.attempts[role])
}

func roleRuns(f *dossierFacts, role domain.RunRole) []domain.Run {
	var out []domain.Run
	for _, r := range f.runs {
		if r.Role == role {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b domain.Run) int { return cmp.Or(a.QueuedAt.Compare(b.QueuedAt), cmp.Compare(a.ID, b.ID)) })
	return out
}

func anyActive(runs []domain.Run) bool {
	return len(activeRuns(runs)) > 0
}

func anyQueued(runs []domain.Run) bool {
	return slices.ContainsFunc(runs, func(r domain.Run) bool {
		return r.EndedAt == nil && r.LeaseEpoch == 0 && r.Kind != domain.KindShadow
	})
}

// step builds a stage from its latest run (may be nil); attempts counts runs, retries included.
func step(stage domain.PipelineStage, status domain.PipelineStatus, attempts int, run *domain.Run) domain.PipelineStep {
	s := domain.PipelineStep{Stage: stage, Status: status, Attempts: attempts}
	if run != nil {
		s.RunID, s.EndedAt = run.ID, run.EndedAt
		if run.EndedAt != nil {
			if d, ok := run.WorkingTime(*run.EndedAt); ok {
				seconds := d.Seconds()
				s.WorkingSeconds = &seconds
			}
			if !run.QueuedAt.IsZero() {
				waiting := run.WaitingTime(*run.EndedAt).Seconds()
				s.WaitingSeconds = &waiting
			}
		} else if run.LeasedAt != nil && !run.QueuedAt.IsZero() {
			waiting := run.WaitingTime(*run.LeasedAt).Seconds()
			s.WaitingSeconds = &waiting
		}
		if status == domain.PipelineSkipped && runCancelled(run) {
			s.SkipReason = "run_cancelled"
		}
		s.Worker = &domain.BoardWorker{NodeID: run.NodeID, Runtime: run.Runtime, Model: run.Model, ModelTier: run.ModelTier, Effort: run.Effort, Role: run.Role}
	}
	return s
}

func lastRun(runs []domain.Run) *domain.Run {
	if len(runs) == 0 {
		return nil
	}
	return &runs[len(runs)-1]
}

// runFailed reports whether the latest ended run did not complete its job. A cancelled run is not a failure:
// it was superseded (for example by the owner confirming before the audit finished), so it renders as skipped.
func runFailed(run *domain.Run) bool {
	return run != nil && run.Outcome != nil && *run.Outcome != domain.RunSucceeded && !runCancelled(run)
}

func runCancelled(run *domain.Run) bool {
	return run != nil && run.Outcome != nil && *run.Outcome == domain.RunCancelled
}

func workStep(state domain.DossierState, f *dossierFacts) domain.PipelineStep {
	runs := roleRuns(f, domain.RunWorker)
	last := lastRun(runs)
	status := domain.PipelinePending
	queued := false
	switch {
	case state == domain.DossierDelivered || state == domain.DossierConfirmed:
		status = domain.PipelinePassed
	case anyActive(runs):
		status = domain.PipelineRunning
	case anyQueued(runs):
		status = domain.PipelinePending
		queued = true
	case runFailed(last):
		status = domain.PipelineFailed
	case runCancelled(last):
		status = domain.PipelineSkipped
	case last != nil && last.EndedAt != nil:
		status = domain.PipelinePassed
	}
	st := step(domain.StageWork, status, f.count(domain.RunWorker, runs), last)
	st.Queued = queued
	return st
}

func verifyStep(f *dossierFacts) domain.PipelineStep {
	runs := roleRuns(f, domain.RunVerifier)
	// A round is one verifier run's probe results; its verdict is pass only when every probe passed.
	type round struct {
		at   time.Time
		pass bool
	}
	rounds := map[domain.ID]*round{}
	for _, p := range f.probes {
		rd := rounds[p.RunID]
		if rd == nil {
			rd = &round{pass: true}
			rounds[p.RunID] = rd
		}
		rd.pass = rd.pass && p.Result == domain.VerificationPass
		rd.at = later(rd.at, p.RecordedAt)
	}
	for _, r := range runs {
		if rounds[r.ID] == nil {
			rounds[r.ID] = &round{}
		}
	}
	ids := make([]domain.ID, 0, len(rounds))
	for id := range rounds {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b domain.ID) int { return cmp.Or(rounds[a].at.Compare(rounds[b].at), cmp.Compare(a, b)) })
	attempts := len(ids) + f.count(domain.RunVerifier, runs) - len(runs)
	st := domain.PipelineStep{Stage: domain.StageVerify, Status: domain.PipelinePending, Attempts: attempts}
	if len(ids) > 0 && f.currentProbes == nil {
		latest := ids[len(ids)-1]
		st.RunID = latest
		if i := slices.IndexFunc(runs, func(r domain.Run) bool { return r.ID == latest }); i >= 0 {
			st = step(domain.StageVerify, domain.PipelinePending, attempts, &runs[i])
		}
		if rd := rounds[latest]; !rd.at.IsZero() {
			st.EndedAt = &rd.at
			st.Status = domain.PipelineFailed
			if rd.pass {
				st.Status = domain.PipelinePassed
			}
		}
	}
	if len(f.currentProbes) > 0 {
		latest := slices.MaxFunc(f.currentProbes, compareProbeRecency)
		st = step(domain.StageVerify, domain.PipelinePassed, attempts, nil)
		st.RunID, st.EndedAt = latest.RunID, &latest.RecordedAt
		if i := slices.IndexFunc(runs, func(r domain.Run) bool { return r.ID == latest.RunID }); i >= 0 {
			st = step(domain.StageVerify, domain.PipelinePassed, attempts, &runs[i])
		}
		for _, p := range f.currentProbes {
			if p.Result != domain.VerificationPass {
				st.Status = domain.PipelineFailed
			}
		}
		return st
	}
	switch {
	case anyActive(runs):
		st.Status = domain.PipelineRunning
	case attempts == 0 && !f.probed:
		st.Status, st.SkipReason = domain.PipelineSkipped, "no_command_checks"
	case st.Status == domain.PipelinePending && runFailed(lastRun(runs)):
		st.Status = domain.PipelineFailed
	case st.Status == domain.PipelinePending && runCancelled(lastRun(runs)):
		st.Status, st.SkipReason = domain.PipelineSkipped, "run_cancelled"
	case st.Status == domain.PipelinePending && lastRun(runs) != nil && lastRun(runs).EndedAt != nil:
		st.Status = domain.PipelinePassed
	}
	st.Queued = st.Status == domain.PipelinePending && anyQueued(runs)
	return st
}

// verdictsBy returns the verdicts by a person (human) or by reviewer agents, oldest first.
func verdictsBy(f *dossierFacts, human bool) []domain.Verdict {
	var out []domain.Verdict
	for _, v := range f.verdicts {
		if (v.Provenance != domain.VerdictAgent) == human {
			out = append(out, v)
		}
	}
	slices.SortFunc(out, func(a, b domain.Verdict) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	return out
}

func reviewStep(f *dossierFacts) domain.PipelineStep {
	runs := roleRuns(f, domain.RunReviewer)
	vs := verdictsBy(f, false)
	st := step(domain.StageReview, domain.PipelinePending, max(f.count(domain.RunReviewer, runs), len(vs)), lastRun(runs))
	last := lastRun(runs)
	queued := last != nil && last.EndedAt == nil && f.confirmedAt == nil
	// A rejection speaks for the delivery it judged only, an approval also for one that retains it.
	vs = slices.DeleteFunc(vs, func(v domain.Verdict) bool {
		return f.delivery != "" && v.ArtifactSHA256 != f.delivery && v.Decision != domain.DecisionApprove && !v.Repairs(f.delivery)
	})
	if f.reviewReason != dispatch.ReasonSmallDeliverySkipsReviewer {
		st.ReviewReason = f.reviewReason
	}
	switch {
	case anyActive(runs):
		st.Status = domain.PipelineRunning
	case f.seen:
		st.Status, st.SkipReason = domain.PipelineSkipped, dispatch.SeenByL3Code
	case f.reviewNot != "": // earlier verdicts do not speak for the review that waits
		st.OtherVendorThan = f.reviewNot
	case f.reviewReason == dispatch.ReasonSmallDeliverySkipsReviewer:
		st.Status, st.SkipReason = domain.PipelineSkipped, f.reviewReason
	case queued: // nor for the review that is queued
	case len(vs) > 0:
		v := vs[len(vs)-1]
		st.ReviewDecision = v.Decision
		st.EndedAt = &v.CreatedAt
		st.Status = domain.PipelineFailed
		if v.Decision == domain.DecisionApprove || v.Repairs(f.delivery) {
			st.Status = domain.PipelinePassed
		}
	case runFailed(lastRun(runs)):
		st.Status = domain.PipelineFailed
	case runCancelled(lastRun(runs)):
		st.Status, st.SkipReason = domain.PipelineSkipped, "run_cancelled"
	case st.EndedAt != nil:
		st.Status = domain.PipelinePassed
	}
	st.Queued = st.Status == domain.PipelinePending && anyQueued(runs)
	return st
}

func auditStep(f *dossierFacts) domain.PipelineStep {
	runs := roleRuns(f, domain.RunAuditor)
	ids := map[domain.ID]bool{}
	open := false
	tally := map[domain.FindingState]int{}
	for _, r := range runs {
		ids[r.ID] = true
	}
	for _, af := range f.findings {
		ids[af.AuditorRunID] = true
		open = open || af.ForSupervisor()
		tally[af.State]++
	}
	attempts := len(ids) + f.count(domain.RunAuditor, runs) - len(runs)
	st := step(domain.StageAudit, domain.PipelinePending, attempts, lastRun(runs))
	if len(f.findings) > 0 {
		st.Findings = tally
	}
	switch {
	case anyActive(runs):
		st.Status = domain.PipelineRunning
	case open: // a finding waits for the supervisor to decide it
		st.Status = domain.PipelineWaitingHuman
	case f.auditNot != "":
		st.OtherVendorThan = f.auditNot
	case len(f.findings) > 0: // the audit ran and raised findings; that is not a failed run
		st.Status = domain.PipelineFlagged
	case runFailed(lastRun(runs)):
		st.Status = domain.PipelineFailed
	case runCancelled(lastRun(runs)):
		st.Status, st.SkipReason = domain.PipelineSkipped, "run_cancelled"
	case attempts > 0:
		st.Status = domain.PipelinePassed
	}
	st.Queued = st.Status == domain.PipelinePending && anyQueued(runs)
	return st
}

func mergeStep(f *dossierFacts) domain.PipelineStep {
	runs := roleRuns(f, domain.RunMerge)
	run := lastRun(runs)
	if run != nil && run.LeaseEpoch == 0 && run.EndedAt == nil && len(runs) > 1 {
		previous := &runs[len(runs)-2]
		if previous.IntentRev == run.IntentRev && runFailed(previous) {
			run = previous
		}
	}
	st := step(domain.StageMerge, domain.PipelinePending, max(f.count(domain.RunMerge, runs), len(f.effects)), run)
	st.Name = f.mergeName
	if len(f.effects) > 0 {
		e := slices.MaxFunc(f.effects, func(a, b domain.SideEffect) int {
			return cmp.Or(a.UpdatedAt.Compare(b.UpdatedAt), cmp.Compare(a.OpID, b.OpID))
		})
		st.RunID = e.RunID
		switch e.State {
		case domain.SideEffectCommitted:
			st.Status, st.EndedAt = domain.PipelinePassed, &e.UpdatedAt
		case domain.SideEffectRequested, domain.SideEffectSubmitted:
			st.Status = domain.PipelineRunning
		default: // fence_rejected, outcome_unknown
			st.Status, st.EndedAt = domain.PipelineFailed, &e.UpdatedAt
		}
	} else {
		switch {
		case anyActive(runs):
			st.Status = domain.PipelineRunning
		case runFailed(run):
			st.Status = domain.PipelineFailed
		case runCancelled(run):
			st.Status, st.SkipReason = domain.PipelineSkipped, "run_cancelled"
		case st.EndedAt != nil:
			st.Status = domain.PipelinePassed
		}
	}
	st.Queued = st.Status == domain.PipelinePending && anyQueued(runs)
	return st
}

func confirmStep(state domain.DossierState, wait domain.WaitingOn, f *dossierFacts) domain.PipelineStep {
	vs := verdictsBy(f, true)
	st := domain.PipelineStep{Stage: domain.StageConfirm, Status: domain.PipelinePending, Attempts: len(vs)}
	switch {
	case state == domain.DossierConfirmed:
		st.Status, st.Attempts = domain.PipelinePassed, max(len(vs), 1)
		// A probe can confirm without a human verdict, or after one.
		st.EndedAt = f.confirmedAt
	case state == domain.DossierDelivered && wait == domain.WaitHuman:
		st.Status = domain.PipelineWaitingHuman
	}
	return st
}

// needsHuman is true when a person's decision is what moves a live item next.
func needsHuman(state domain.DossierState, wait domain.WaitingOn) bool {
	return wait == domain.WaitHuman && state != domain.DossierConfirmed && state != domain.DossierCancelled && state != domain.DossierParked
}

// headline picks the stage that holds the item now: one waiting on a person, else one running, else a failed one,
// else a pending one; a finished item rests on its last stage. Since is when the stage before it ended.
// Of a delivered item's pending stages, a review or audit held back for another vendor comes before the first
// (a check may be queued beside it), but an audit never speaks for a review that is only queued.
// A confirmed item rests on Confirm, including when there is later feedback or a historical failure.
func headline(state domain.DossierState, steps []domain.PipelineStep, wait domain.WaitingOn, blockedBy []domain.ID, handles map[domain.ID]string, f *dossierFacts) domain.CellHeadline {
	var ret *domain.RoundReturn
	var curRuns []domain.Run
	if f != nil {
		ret = f.openReturn()
		curRuns = f.present().runs
	}
	candidates := []domain.PipelineStatus{domain.PipelineWaitingHuman, domain.PipelineRunning, domain.PipelineFailed, domain.PipelinePending}
	if state == domain.DossierConfirmed {
		candidates = nil
	}
	at := len(steps) - 1
	if state == domain.DossierConfirmed {
		at = slices.IndexFunc(steps, func(s domain.PipelineStep) bool { return s.Stage == domain.StageConfirm })
	}
	for _, status := range candidates {
		if status == domain.PipelineRunning {
			if run, ok := primaryActiveRun(curRuns); ok {
				stage := runStage(run.Role)
				if i := slices.IndexFunc(steps, func(s domain.PipelineStep) bool { return s.Stage == stage && s.Status == domain.PipelineRunning }); i >= 0 {
					at = i
					break
				}
			}
		}
		if i := slices.IndexFunc(steps, func(s domain.PipelineStep) bool { return s.Stage != domain.StageFeedback && s.Status == status }); i >= 0 {
			at = i
			break
		}
	}
	if state == domain.DossierDelivered && steps[at].Status == domain.PipelinePending {
		i := slices.IndexFunc(steps, func(s domain.PipelineStep) bool {
			return s.OtherVendorThan != "" || s.Stage == domain.StageReview && s.Status == domain.PipelinePending
		})
		if i >= 0 && steps[i].OtherVendorThan != "" {
			at = i
		}
	}
	h := domain.CellHeadline{Stage: steps[at].Stage, Name: steps[at].Name, Status: steps[at].Status, WaitingOn: wait, BlockedBy: []string{}, Return: ret}
	if h.Status == domain.PipelineFailed {
		switch {
		case wait == domain.WaitNode:
			h.FailureDisposition = "waitingNode"
		case h.Stage == domain.StageVerify && (wait == "" || wait == domain.WaitNone):
			h.FailureDisposition = "reverifying"
		}
	}
	h.Working = h.Status == domain.PipelineRunning
	switch {
	case state == domain.DossierConfirmed:
		h.Kind = "landed"
	case state == domain.DossierCancelled:
		h.Kind = "cancelled"
	case state == domain.DossierParked:
		h.Kind = "parked"
	case needsHuman(state, wait):
		h.Kind = "needs"
	case state == domain.DossierOpen:
		h.Working = false
		switch {
		case wait == domain.WaitQuota:
			h.Kind = "waitingQuota"
		case len(blockedBy) > 0:
			h.Kind = "waitingOn"
		case wait == domain.WaitNode:
			h.Kind = "waitingNode"
		default:
			h.Kind = "waiting"
		}
	case h.Status == domain.PipelineRunning:
		h.Kind = "running"
	case h.Status == domain.PipelineFailed:
		h.Kind = cmp.Or(h.FailureDisposition, "failed")
	case steps[at].OtherVendorThan != "":
		h.Kind = "waitingVendor"
	case wait == domain.WaitQuota:
		h.Kind = "waitingQuota"
	case len(blockedBy) > 0:
		h.Kind = "waitingOn"
	case wait == domain.WaitNode:
		h.Kind = "waitingNode"
	default:
		h.Kind = "waiting"
	}
	for _, s := range steps[:at] {
		if s.EndedAt != nil {
			h.Since = later(h.Since, *s.EndedAt)
		}
	}
	if h.Since.IsZero() && steps[at].EndedAt != nil {
		h.Since = *steps[at].EndedAt
	}
	for _, id := range blockedBy {
		h.BlockedBy = append(h.BlockedBy, handles[id])
	}
	return h
}

// cellRuns says whether the tree counts an item as running: live, with nobody and nothing to wait for.
func cellRuns(c domain.BoardCell) bool {
	switch c.State {
	case domain.DossierCancelled, domain.DossierConfirmed, domain.DossierParked, domain.DossierOpen:
		return false
	}
	return !c.NeedsHuman && c.Headline.MergeWait == nil && !strings.HasPrefix(c.Headline.Kind, "waiting")
}

// firstRows is how many items a Key Result shows before a reader asks for the rest.
const firstRows = 8

// markFirst marks the items a Key Result shows first: every running one, then the next in order
// up to firstRows. Cancelled items stand outside the list.
func markFirst(cells []domain.BoardCell, running int) {
	free := firstRows - running
	for i := range cells {
		c := &cells[i]
		switch {
		case c.State == domain.DossierCancelled:
		case cellRuns(*c):
			c.First = true
		case free > 0:
			c.First = true
			free--
		}
	}
}

// treeProgress counts a KR's items into the one progress definition; cancelled items sit outside Scope.
func treeProgress(cells []domain.BoardCell, asOf time.Time) domain.TreeProgress {
	var p domain.TreeProgress
	for _, c := range cells {
		if c.ChangedAt != nil && asOf.Sub(*c.ChangedAt) < 24*time.Hour {
			p.Changed++
		}
		switch {
		case c.State == domain.DossierCancelled:
			p.Cancelled++
			continue
		case c.State == domain.DossierConfirmed:
			p.Landed++
		case c.State == domain.DossierParked:
			p.Parked++
		case c.NeedsHuman:
			p.NeedsHuman++
		case cellRuns(c):
			p.Running++
		default:
			p.Waiting++
		}
		// A landed item is never stuck (SPEC §5.2 item 2): once it is confirmed or parked, a failed
		// headline is history, not an open problem, so only an item still live counts toward Failed.
		if c.Headline.Status == domain.PipelineFailed && c.Headline.FailureDisposition == "" && !c.NeedsHuman && c.State != domain.DossierConfirmed && c.State != domain.DossierParked {
			p.Failed++
		}
		p.Scope++
	}
	p.Ratio = progressRatio(p, asOf)
	return p
}

func addProgress(a, b domain.TreeProgress) domain.TreeProgress {
	return domain.TreeProgress{
		Scope: a.Scope + b.Scope, Landed: a.Landed + b.Landed, Running: a.Running + b.Running, NeedsHuman: a.NeedsHuman + b.NeedsHuman,
		Waiting: a.Waiting + b.Waiting, Parked: a.Parked + b.Parked, Cancelled: a.Cancelled + b.Cancelled, Failed: a.Failed + b.Failed,
		Changed: a.Changed + b.Changed,
	}
}

func progressRatio(p domain.TreeProgress, asOf time.Time) domain.Reading[float64] {
	if p.Scope == 0 {
		return domain.Unavailable[float64]("no_scope", asOf)
	}
	return domain.Measured(float64(p.Landed)/float64(p.Scope), asOf)
}

// dagTitles titles every dossier of the DAG as the Board does: distinct within its KR.
func dagTitles(dag []domain.DAGNode) map[domain.ID]string {
	byKR := map[domain.ID][]domain.DAGNode{}
	for _, n := range dag {
		byKR[n.KRID] = append(byKR[n.KRID], n)
	}
	out := make(map[domain.ID]string, len(dag))
	for _, nodes := range byKR {
		for i, title := range cellTitles(nodes) {
			out[nodes[i].DossierID] = title
		}
	}
	return out
}

// cellTitles gives each node a title: the explicit one when its filer set it, else the title derived from its goal.
// Derived titles that collide get the text where their goals diverge appended, falling back to the handle, so a KR
// never shows two equal derived titles.
func cellTitles(nodes []domain.DAGNode) []string {
	goals := make([][]rune, len(nodes))
	titles := make([]string, len(nodes))
	bases := make([]string, len(nodes))
	count := map[string]int{}
	for i, n := range nodes {
		goals[i] = []rune(domain.NormalizeGoal(n.Goal))
		if n.Title != "" {
			titles[i] = n.Title
			continue
		}
		bases[i] = domain.DerivedTitle(n.Goal)
		titles[i] = bases[i]
		count[titles[i]]++
	}
	for i, n := range nodes {
		if n.Title != "" || count[titles[i]] < 2 {
			continue
		}
		split := 0
		for j := range nodes {
			if j != i && nodes[j].Title == "" && titles[j] == titles[i] {
				split = max(split, commonPrefix(goals[i], goals[j]))
			}
		}
		tail := strings.TrimSpace(string(goals[i][split:]))
		if tail == "" {
			tail = n.Handle[strings.LastIndex(n.Handle, ".")+1:]
		}
		tail = " … " + domain.Clip(tail, 24)
		titles[i] = domain.Clip(bases[i], domain.TitleMax-len([]rune(tail))) + tail
	}
	return titles
}

func commonPrefix(a, b []rune) int {
	i := 0
	for i < len(a) && i < len(b) && a[i] == b[i] {
		i++
	}
	return i
}
