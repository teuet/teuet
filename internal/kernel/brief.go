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
	"unicode/utf8"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
)

// briefLimit is goalsKRDossierCap's cap on a Key Result's own DossierIDs list in the public
// Goals read contract (SPEC §14.1-§14.2); buildBrief below takes its own, smaller limit
// instead of this one; see l3BriefTopLimit.
const briefLimit = 20

// l3BriefTopLimit is the per-list cap buildBrief applies for `L3Brief`, its only caller (SPEC
// §8.3, requirement 2): count plus top 5, not a fuller list, so the brief
// stays within its own, much smaller rendered-size cap (l3BriefRenderedCap) — distinct from
// briefLimit, which a different, unrelated read (GoalsView, via goalsKRDossierCap) still uses
// at its original size.
const l3BriefTopLimit = 5

// l3BriefRenderedCap is the maximum size, in bytes of its JSON rendering, `L3Brief` enforces
// on its own output (SPEC §8.3, requirement 2): the adapter's first prompt
// points a fresh session at this file, so it must stay small next to the model's context
// window, unlike the 20-row brief-building helpers' shared cap other callers still rely on.
const l3BriefRenderedCap = 10 * 1024

// l3BriefJournalBodyCap bounds the latest journal artifact's body, in bytes, as folded into the
// brief (SPEC §8.3, requirement 1-2): the full, untruncated journal stays available from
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

func (s *service) L3Brief(ctx context.Context, actor domain.Principal, owner domain.ID) (domain.L3Brief, error) {
	if !authenticated(actor) || !canPlan(actor) {
		return domain.L3Brief{}, ErrForbidden
	}
	at := utc(s.clock.Now())
	unread := false
	brief, err := read(ctx, s.viewDB(), func(r store.Reader) (domain.L3Brief, error) {
		own, err := resolveL3Owner(ctx, r, actor, "", at)
		if err != nil {
			return domain.L3Brief{}, err
		}
		owner := cmp.Or(owner, own)
		brief, err := buildBrief(ctx, r, owner, at, l3BriefTopLimit)
		if err != nil {
			return domain.L3Brief{}, err
		}
		enforceL3BriefRenderedCap(&brief)
		last, err := lastRulesRead(ctx, r, owner)
		unread = owner == own && brief.ActivePolicyVer != last
		return brief, err
	})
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

// enforceL3BriefRenderedCap is `L3Brief`'s backstop (SPEC §8.3, requirement 2): drop
// intent_guidance first, then reduce or drop recent_known_changes (marking
// known_changes_truncated). The words said to the supervisor, the rules, the journal and the space-context page itself are never cut.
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
}

// briefObjective projects one objective into the brief: Key Results carry their dossier
// counts, never their dossier id lists (SPEC §8.3, requirement 2).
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

// buildBrief assembles the L3 brief's kernel facts, capping every list at limit (count plus
// top `limit`, never a fuller list) so its only caller, L3Brief, stays within its own
// rendered-size cap (SPEC §8.3, requirement 2).
func buildBrief(ctx context.Context, r store.Reader, owner domain.ID, at time.Time, limit int) (domain.L3Brief, error) {
	brief := domain.L3Brief{ContractVersion: domain.ReadContractVersion, AsOf: at, Owner: owner}
	var err error
	if brief.Cursor, err = r.LatestOutboxCursor(ctx); err != nil {
		return brief, err
	}
	dossiers, err := r.Dossiers(ctx)
	if err != nil {
		return brief, err
	}
	byID := make(map[domain.ID]domain.Dossier)
	for _, d := range dossiers {
		byID[d.ID] = d
	}
	goals, err := loadGoals(ctx, r, dossiers, nil, at)
	if err != nil {
		return brief, err
	}
	brief.Totals.Objectives = cappedCount(len(goals.Objectives), limit)
	brief.Objectives = []domain.BriefObjective{}
	for _, o := range cappedList(goals.Objectives, limit) {
		brief.Objectives = append(brief.Objectives, briefObjective(o, limit))
	}

	asks, err := r.Asks(ctx, nil)
	if err != nil {
		return brief, err
	}
	asks = slices.DeleteFunc(asks, func(a domain.Ask) bool { return a.Addressee != owner || a.State != domain.AskOpen })
	slices.SortFunc(asks, func(a, b domain.Ask) int { return a.Deadline.Compare(b.Deadline) })
	brief.Totals.OpenAsks = cappedCount(len(asks), limit)
	brief.OpenAsks = cappedList(asks, limit)
	for i := range brief.OpenAsks {
		ask := &brief.OpenAsks[i]
		ask.Question, ask.RootCauseKey = briefText(ask.Question), briefText(ask.RootCauseKey)
		ask.DossierIDs = cappedList(ask.DossierIDs, limit)
		ask.Options = slices.Clone(cappedList(ask.Options, limit))
		for j := range ask.Options {
			ask.Options[j] = briefText(ask.Options[j])
		}
	}

	findings, err := r.AuditFindings(ctx, nil)
	if err != nil {
		return brief, err
	}
	findings = slices.DeleteFunc(findings, func(f domain.AuditFinding) bool {
		return f.Addressee != owner || !f.ForSupervisor()
	})
	brief.Totals.OpenFindings = cappedCount(len(findings), limit)
	brief.OpenFindings = []domain.BriefFinding{}
	for _, f := range cappedList(findings, limit) {
		brief.OpenFindings = append(brief.OpenFindings, domain.BriefFinding{
			ID: f.ID, Severity: f.Severity, Category: f.Category, Action: briefText(f.RecommendedAction),
		})
	}

	verdicts, err := r.AllVerdicts(ctx)
	if err != nil {
		return brief, err
	}
	slices.SortFunc(verdicts, func(a, b domain.Verdict) int { return recentFirst(a.CreatedAt, a.ID, b.CreatedAt, b.ID) })
	grants, err := delegatedGrants(ctx, r, verdicts)
	if err != nil {
		return brief, err
	}
	brief.RecentRelayed = []domain.TeamVerdictRow{}
	relayed := 0
	for _, v := range verdicts {
		if !relayedVerdict(v.Provenance) || v.CreatedAt.Before(at.Add(-domain.RelayedDenyWindow)) {
			continue
		}
		row := teamVerdict(v, byID[v.DossierID], at, grants)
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

	rows, err := r.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{
		domain.EventDossierCreated, domain.EventDossierStateChanged, domain.EventDossierWaitingChanged,
		domain.EventL3Escalated, domain.EventAskOpened,
		domain.EventFindingOpened, domain.EventVerdictRecorded, domain.EventVerdictDenied,
	}})
	if err != nil {
		return brief, err
	}
	escalations := slices.DeleteFunc(dossierWaits(dossiers, rows, nil, nil, nil, nil), func(w domain.DossierWait) bool {
		return byID[w.DossierID].Owner != owner || (w.WaitingOn != domain.WaitL3 && !w.CancelledDependency())
	})
	brief.Totals.Escalations = cappedCount(len(escalations), limit)
	brief.Escalations = cappedList(escalations, limit)
	ids := make(map[domain.ID]bool)
	for _, w := range brief.Escalations {
		ids[w.DossierID] = true
	}
	for _, a := range brief.OpenAsks {
		ids[a.ID] = true
	}
	for _, f := range brief.OpenFindings {
		ids[f.ID] = true
	}
	for _, v := range brief.RecentRelayed {
		ids[v.ID] = true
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
		brief.Journal = &domain.L3JournalBrief{
			Version: journal.Version, Ready: journal.Ready, Author: journal.CreatedBy.ID,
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
		for _, j := range knownRows {
			if len(brief.RecentKnownChanges) >= limit {
				break
			}
			authorOwner, err := resolveL3Owner(ctx, r, j.CreatedBy, "", at)
			if err != nil {
				authorOwner = j.CreatedBy.ID
			}
			if authorOwner == owner {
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
