package kernel

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/teuet/teuet/docs"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
)

// briefLimit is goalsKRDossierCap's cap on a Key Result's own DossierIDs list in the public
// Goals read contract (SPEC §14.1-§14.2); buildBrief below takes its own, smaller limit
// instead of this one; see l3BriefTopLimit.
const briefLimit = 20

// l3BriefTopLimit is the per-list cap buildBrief applies for `L3Brief`, its only caller (SPEC
// §7.8, requirement 2): count plus top 5, not a fuller list, so the brief
// stays within its own, much smaller rendered-size cap (l3BriefRenderedCap) — distinct from
// briefLimit, which a different, unrelated read (GoalsView, via goalsKRDossierCap) still uses
// at its original size.
const l3BriefTopLimit = 5

// l3BriefRenderedCap is the maximum size, in bytes of its JSON rendering, `L3Brief` enforces
// on its own output (SPEC §7.8, requirement 2): the adapter's first prompt
// points a fresh session at this file, so it must stay small next to the model's context
// window, unlike the 20-row brief-building helpers' shared cap other callers still rely on.
const l3BriefRenderedCap = 10 * 1024

// l3BriefJournalBodyCap bounds the latest journal artifact's body, in bytes, as folded into the
// brief (SPEC §7.8, requirement 1-2): the full, untruncated journal stays available from
// `teuet l3 journal show`; only the brief's own copy is capped so one long journal can never
// alone blow the brief past l3BriefRenderedCap. Bytes, not runes: a CJK rune is three bytes.
const l3BriefJournalBodyCap = 4000

func cappedList[T any](values []T, limit int) []T {
	return domain.NonNilSlice(values[:min(len(values), limit)])
}

// cappedCount reports how many rows exist before a cap and whether the cap dropped any.
func cappedCount(total, limit int) domain.ListCount {
	return domain.ListCount{Total: total, HasMore: total > limit}
}

// briefText renders free text as one redacted line, capped at 400 runes.
func briefText(text string) string {
	line := strings.Join(strings.Fields(redact(text)), " ")
	runes := []rune(line)
	return string(runes[:min(len(runes), 400)])
}

// knownChangeFieldCap bounds the excerpt and reason carried in one space-context change line
// (Activity, push, and L3 brief) so long entries cannot blow the brief past l3BriefRenderedCap.
// Full text stays available in `teuet known history`.
const knownChangeFieldCap = 160

// clipKnownText collapses whitespace and bounds s to maxBytes on a UTF-8 rune boundary,
// appending "..." when shortened.
func clipKnownText(s string, maxBytes int) string {
	line := strings.Join(strings.Fields(redact(s)), " ")
	if len(line) <= maxBytes {
		return line
	}
	if maxBytes <= 3 {
		clipped, _ := capBytes(line, maxBytes)
		return clipped
	}
	clipped, _ := capBytes(line, maxBytes-3)
	return clipped + "..."
}

// capBytes returns the longest prefix of s within limit bytes that ends on a rune boundary,
// and whether it cut anything.
func capBytes(s string, limit int) (string, bool) {
	if len(s) <= limit {
		return s, false
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}

// rejectReworkNote carries the reject reason into the next brief.
func rejectReworkNote(v domain.Verdict, d domain.Dossier) string {
	reason := strings.TrimSpace(v.Reason)
	if v.Provenance == domain.VerdictAgent {
		note := "Reviewer requested changes:\n" + reason
		if v.Repair != nil {
			note += "\nThe reviewer's own repair, delivery " + string(v.Repair.DeliverySHA256) + ", failed a required check. Correct or replace it."
		}
		return note
	}
	if reason == "" {
		reason = "no reason text recorded"
	}
	return fmt.Sprintf(
		"Human reject verdict (decision=%s): %s. Your previous delivery %s %s; this rework must change behaviour as described.",
		v.Decision, reason, d.Delivery.ArtifactSHA256, deliveryPlace(d),
	)
}

// deliveryPlace says where a worker finds the previous delivery.
func deliveryPlace(d domain.Dossier) string {
	if place := d.Operation(); place != "" {
		return "is the evidence of the operation on " + place + ", which must not be repeated"
	}
	if d.HasMerge() && d.Bundled() {
		return "is a bundle for " + d.Place()
	}
	if d.Bundled() {
		return "is a bundle that reached no outside target"
	}
	return "is already on main"
}

// requireMayRead guards what is private to a member, their brief and journal: members and their
// supervisors read their own, and the space owner in person reads any (SPEC §7.8).
func requireMayRead(ctx context.Context, r store.Reader, actor domain.Principal, member domain.ID) error {
	if member == actor.ID {
		return nil
	}
	// A supervisor session on a person's credential is not the person.
	if _, session := ctx.Value(l3Session{}).(l3Session); actor.Kind == domain.PrincipalHuman && !session {
		owner, err := spaceOwner(ctx, r)
		if err != nil || actor.ID == owner {
			return err
		}
	}
	return forbidden(fmt.Sprintf("only %s, their supervisor or the space owner in person may read this; leave out the owner to read your own", member))
}

func (s *service) L3Brief(ctx context.Context, actor domain.Principal, owner domain.ID) (domain.L3Brief, error) {
	if !authenticated(actor) || !canPlan(actor) {
		return domain.L3Brief{}, ErrForbidden
	}
	at := utc(s.clock.Now())
	unread := false
	brief, err := read(ctx, s.cfg.ReadDB, func(r store.Reader) (domain.L3Brief, error) {
		owner := cmp.Or(owner, actor.ID)
		if err := requireMayRead(ctx, r, actor, owner); err != nil {
			return domain.L3Brief{}, err
		}
		brief, err := s.buildBrief(ctx, r, owner, at, l3BriefTopLimit)
		if err != nil {
			return domain.L3Brief{}, err
		}
		if owner != actor.ID { // the space owner reads as said only what they said in person
			for i := range brief.Words {
				if w := &brief.Words[i]; w.Author != actor {
					w.Text = redact(w.Text)
				}
			}
		}
		last, err := lastRulesRead(ctx, r, owner)
		unread = owner == actor.ID && brief.ActivePolicyVer != last
		return brief, err
	})
	s.explain(ctx, brief.Waiting)
	enforceL3BriefRenderedCap(&brief)
	if err != nil || !unread {
		return brief, err
	}
	// Remember the version of the rules this supervisor now has, for RepeatRule.
	return brief, s.update(ctx, l0, func(c command) error {
		ev := c.event(domain.EventL3BriefGenerated, domain.EntityMember, brief.Owner, nil)
		ev.Detail.ReasonCode = brief.ActivePolicyVer
		return c.tx.AppendEvent(ctx, ev)
	})
}

// enforceL3BriefRenderedCap is `L3Brief`'s backstop (SPEC §7.8, requirement 2): drop
// intent_guidance first, then reduce or drop recent_known_changes (marking
// known_changes_truncated), then the last lines of what waits. The words said to the supervisor, the rules, the journal and the space-context page itself are never cut.
func enforceL3BriefRenderedCap(brief *domain.L3Brief) {
	over := func() bool {
		data, err := json.Marshal(brief)
		return err == nil && len(data) > l3BriefRenderedCap
	}
	if !over() {
		return
	}
	brief.IntentGuidance = ""
	for len(brief.RecentKnownChanges) > 0 && over() {
		brief.RecentKnownChanges = brief.RecentKnownChanges[:len(brief.RecentKnownChanges)-1]
		brief.KnownChangesTruncated = true
	}
	for len(brief.Quota) > 0 && over() {
		brief.Quota = brief.Quota[:len(brief.Quota)-1]
	}
	for len(brief.Waiting) > 1 && over() {
		brief.Waiting = brief.Waiting[:len(brief.Waiting)-1]
		brief.Totals.Waiting.HasMore = true
	}
}

// briefObjective projects one objective into the brief: Key Results carry their dossier
// counts, never their dossier id lists (SPEC §7.8, requirement 2).
func briefObjective(o domain.ObjectiveProgress, limit int) domain.BriefObjective {
	out := domain.BriefObjective{
		ID: o.Objective.ID, Title: briefText(o.Objective.Title), Status: o.Status,
		KeyResults: []domain.BriefKeyResult{},
	}
	for _, kr := range cappedList(o.KeyResults, limit) {
		out.KeyResults = append(out.KeyResults, domain.BriefKeyResult{
			ID: kr.KeyResult.ID, Title: briefText(kr.KeyResult.Title),
			TotalDossiers: kr.TotalDossiers, OpenCount: kr.OpenCount, RunningCount: kr.RunningCount,
			DeliveredCount: kr.DeliveredCount, ConfirmedCount: kr.ConfirmedCount, ParkedCount: kr.ParkedCount,
			CancelledCount: kr.CancelledCount, Remaining: kr.Remaining, Checks: kr.Checks,
		})
	}
	return out
}

// deniableVerdicts returns the relayed verdicts that a person can still deny, newest first.
func deniableVerdicts(ctx context.Context, r store.Reader, at time.Time) ([]domain.Verdict, error) {
	const page = 100
	var out []domain.Verdict
	for {
		verdicts, err := r.RecentRelayedVerdicts(ctx, nil, page, len(out))
		if err != nil {
			return nil, err
		}
		end := slices.IndexFunc(verdicts, func(v domain.Verdict) bool { return v.CreatedAt.Before(at.Add(-domain.RelayedDenyWindow)) })
		if end >= 0 {
			return append(out, verdicts[:end]...), nil
		}
		out = append(out, verdicts...)
		if len(verdicts) < page {
			return out, nil
		}
	}
}

// buildBrief assembles the L3 brief's kernel facts, capping every list at limit (count plus
// top `limit`, never a fuller list) so its only caller, L3Brief, stays within its own
// rendered-size cap (SPEC §7.8, requirement 2).
func (s *service) buildBrief(ctx context.Context, r store.Reader, owner domain.ID, at time.Time, limit int) (domain.L3Brief, error) {
	brief := domain.L3Brief{
		ContractVersion: domain.ReadContractVersion,
		AsOf:            at,
		Owner:           owner,
		Guidance:        docs.L3Guidance,
	}
	var err error
	if brief.Cursor, err = r.LatestOutboxCursor(ctx); err != nil {
		return brief, err
	}
	w, err := s.readLiveWork(ctx, r, at, nil)
	if err != nil {
		return brief, err
	}
	brief.Shortages, err = s.resourceShortages(ctx, r, w)
	if err != nil {
		return brief, err
	}
	pools, err := s.poolReadings(ctx, r, at)
	if err != nil {
		return brief, err
	}
	if len(pools) > 0 {
		retired, err := dispatch.RetiredNodes(ctx, r)
		if err != nil {
			return brief, err
		}
		quota, err := quotaRunwayLines(ctx, r, dispatch.ActivePools(pools, retired), w.runs, at)
		if err != nil {
			return brief, err
		}
		brief.Quota = cappedList(quota, limit)
	}
	objectives, err := r.Objectives(ctx)
	if err != nil {
		return brief, err
	}
	goals := buildGoalsView(objectives, w.krs, w.dossiers, nil, at, w.open)
	closed, err := r.ClosedProgress(ctx)
	if err != nil {
		return brief, err
	}
	for i := range goals.Objectives {
		o := &goals.Objectives[i]
		for j := range o.KeyResults {
			kr := &o.KeyResults[j]
			c := closed[kr.KeyResult.ID]
			kr.ConfirmedCount, kr.CancelledCount, kr.Checks = c.ConfirmedCount, c.CancelledCount, c.Checks
			kr.TotalDossiers += c.ConfirmedCount + c.CancelledCount
		}
		o.Status = objectiveStatus(o.Objective, o.KeyResults)
	}
	brief.Totals.Objectives = cappedCount(len(goals.Objectives), limit)
	brief.Objectives = []domain.BriefObjective{}
	for _, o := range cappedList(goals.Objectives, limit) {
		brief.Objectives = append(brief.Objectives, briefObjective(o, limit))
	}

	waiting := slices.DeleteFunc(statusLines(w, owner), func(line domain.StatusLine) bool {
		mergeWait := line.Group == domain.StatusWaiting && line.Detail.MergeBusy() && w.byID[line.DossierID].Owner == owner
		return !line.WaitsForMember(owner) && !mergeWait
	})
	brief.Totals.Waiting = cappedCount(len(waiting), limit)
	brief.Waiting = cappedList(waiting, limit)
	for i := range brief.Waiting {
		if line := &brief.Waiting[i]; line.Ask != nil {
			ask := *line.Ask
			ask.Question, ask.RootCauseKey = briefText(ask.Question), briefText(ask.RootCauseKey)
			ask.DossierIDs = cappedList(ask.DossierIDs, limit)
			ask.Options = slices.Clone(cappedList(ask.Options, limit))
			for j := range ask.Options {
				ask.Options[j] = briefText(ask.Options[j])
			}
			line.Ask = &ask
		}
	}

	verdicts, err := deniableVerdicts(ctx, r, at)
	if err != nil {
		return brief, err
	}
	grants, err := delegatedGrants(ctx, r, verdicts)
	if err != nil {
		return brief, err
	}
	brief.RecentRelayed = []domain.TeamVerdictRow{}
	relayed := 0
	for _, v := range verdicts {
		if err := loadStatusDossier(ctx, r, w.byID, v.DossierID); err != nil {
			return brief, err
		}
		row := teamVerdict(v, w.byID[v.DossierID], at, grants)
		if row.OnBehalfOf == nil || *row.OnBehalfOf != owner {
			continue
		}
		row.Quote, row.DossierGoal = "", briefText(row.DossierGoal)
		relayed++
		if relayed <= limit {
			brief.RecentRelayed = append(brief.RecentRelayed, row)
		}
	}
	brief.Totals.RecentRelayed = cappedCount(relayed, limit)
	router, policy, err := activeGenomes(ctx, r)
	if err != nil {
		return brief, err
	}
	if router != nil {
		brief.ActiveRouterVer = briefText(router.Label)
	}
	if policy != nil {
		brief.ActivePolicyVer = briefText(policy.Label)
		_, pack, err := genome.ReadPolicyPack(ctx, r, policy.Label)
		if err != nil {
			return brief, err
		}
		brief.IntentGuidance = redact(pack.BriefTemplates[domain.RunCoordinator])
		bc, err := genome.ResolveBrief(ctx, r, policy.Label, domain.ReaderSupervisor, nil, "")
		if err != nil {
			return brief, err
		}
		rules, err := withRepeats(ctx, r, ruleSummaries(domain.PolicyPackPayload{GlobalRules: bc.GlobalRules}))
		if err != nil {
			return brief, err
		}
		for _, row := range rules {
			brief.Rules = append(brief.Rules, domain.BriefRule{
				ID: row.Rule.ID, Text: redact(row.Rule.Text), From: row.Rule.Person(), RuleRepeats: row.RuleRepeats,
			})
		}
	}

	ids := make(map[domain.ID]bool)
	for _, line := range brief.Waiting {
		ids[line.DossierID], ids[line.Ref] = true, true
	}
	delete(ids, "")
	for _, v := range brief.RecentRelayed {
		ids[v.ID] = true
	}
	var rows []domain.AuditRow
	if len(ids) > 0 {
		rows, err = r.Audit(ctx, store.AuditFilter{EntityIDs: slices.Sorted(maps.Keys(ids)), Kinds: []domain.EventKind{
			domain.EventDossierCreated, domain.EventDossierStateChanged, domain.EventDossierWaitingChanged,
			domain.EventL3Escalated, domain.EventAskOpened,
			domain.EventFindingOpened, domain.EventVerdictRecorded, domain.EventVerdictDenied,
		}})
		if err != nil {
			return brief, err
		}
	}
	evidence := teamEvidence(rows, ids)
	brief.Evidence.EventIDs = cappedList(evidence.EventIDs[max(0, len(evidence.EventIDs)-limit):], limit)
	brief.Evidence.ArtifactHashes = cappedList(evidence.ArtifactHashes, limit)

	if brief.Words, err = openWords(ctx, r, owner); err != nil {
		return brief, err
	}
	journal, err := r.LatestL3Journal(ctx, owner)
	switch {
	case errors.Is(err, store.ErrNotFound):
		// No journal has ever been set for this member (requirement 1): the brief shows none,
		// which a hard rotation's staleness check (requirement 3) can read the same as an
		// always-stale one.
	case err != nil:
		return brief, err
	default:
		body, truncated := capBytes(journal.Content, l3BriefJournalBodyCap)
		if truncated {
			notice := fmt.Sprintf("\n[Journal cut here to fit the brief. Full text: `teuet l3 journal show --owner %s`]", owner)
			body, _ = capBytes(journal.Content, l3BriefJournalBodyCap-len(notice))
			body += notice
		}
		brief.Journal = &domain.L3JournalBrief{
			Version: journal.Version, Ready: journal.Ready, Author: domain.ID(journal.CreatedBy.String()),
			At: journal.CreatedAt, Body: body, Truncated: truncated,
		}
	}
	known, err := loadKnownPage(ctx, r)
	if err != nil {
		return brief, err
	}
	if len(known.Entries) > 0 {
		brief.Known = &known
	}
	if knownRows, err := r.RecentL3Journals(ctx, domain.KnownMemberID, limit*4); err != nil {
		return brief, err
	} else if len(knownRows) > 0 {
		byMember, err := store.ByMember(ctx, r)
		if err != nil {
			return brief, err
		}
		for _, j := range knownRows {
			if len(brief.RecentKnownChanges) >= limit {
				break
			}
			if byMember(j.CreatedBy).ID == owner {
				continue
			}
			snap, err := domain.DecodeKnownSnapshot(j.Content)
			if err != nil {
				continue
			}
			brief.RecentKnownChanges = append(brief.RecentKnownChanges, domain.KnownChange{
				Version: j.Version,
				At:      j.CreatedAt,
				Author:  j.CreatedBy,
				What:    clipKnownText(snap.Summary, knownChangeFieldCap),
				Reason:  clipKnownText(snap.Reason, knownChangeFieldCap),
			})
		}
	}
	return brief, nil
}
