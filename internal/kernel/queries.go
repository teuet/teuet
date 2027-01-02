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
	"sync"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/store"
)

func (s *service) Dossier(ctx context.Context, id domain.ID) (domain.Dossier, error) {
	return read(ctx, s.db, func(r store.Reader) (domain.Dossier, error) {
		d, err := r.Dossier(ctx, id)
		if err != nil {
			return d, err
		}
		return (deadlineReader{ctx, r, utc(s.clock.Now()), make(map[domain.ID]*time.Location)}).dossier(d)
	})
}

func (s *service) Ask(ctx context.Context, id domain.ID) (domain.Ask, error) {
	return read(ctx, s.db, func(r store.Reader) (domain.Ask, error) {
		return readAsk(ctx, r, id, utc(s.clock.Now()))
	})
}

func readAsk(ctx context.Context, r store.Reader, id domain.ID, at time.Time) (domain.Ask, error) {
	a, err := r.Ask(ctx, id)
	if err != nil {
		return domain.Ask{}, err
	}
	asks := []domain.Ask{a}
	if err = routeAsks(ctx, r, asks, at); err != nil {
		return domain.Ask{}, err
	}
	err = attachWorkSummaries(ctx, r, asks)
	return asks[0], err
}

func (s *service) Repositories(ctx context.Context) ([]domain.Repository, error) {
	return read(ctx, s.db, func(r store.Reader) ([]domain.Repository, error) { return r.Repositories(ctx) })
}

func (s *service) Digests(ctx context.Context, kind string) ([]domain.Digest, error) {
	if kind != "" && kind != "daily" && kind != "p1_batch" && kind != domain.DigestRelayedDaily {
		return nil, invalid("unknown digest kind")
	}
	return read(ctx, s.db, func(r store.Reader) ([]domain.Digest, error) {
		rows, err := r.Digests(ctx, kind)
		return domain.NonNilSlice(rows), err
	})
}

func (s *service) Audit(ctx context.Context, filter store.AuditFilter) ([]domain.AuditRow, error) {
	return read(ctx, s.cfg.ReadDB, func(r store.Reader) ([]domain.AuditRow, error) {
		rows, err := r.Audit(ctx, filter)
		for i := range rows {
			err = errors.Join(err, hideWords(&rows[i]))
		}
		return rows, err
	})
}

// NotifierStatus reports the secondary push channel's configuration and recent health exactly as
// recorded: s.cfg.Notifier is L0's own wiring (never a secret in the ledger, SPEC §1.3 K5), and
// consecutive failures replay the same inbox.push_requested/pushed/push_failed audit trail
// flushNotifications already writes, so there is no separate notifier-health row to keep in sync.
func (s *service) NotifierStatus(ctx context.Context) (domain.NotifierStatus, error) {
	rows, err := read(ctx, s.cfg.ReadDB, func(r store.Reader) ([]domain.AuditRow, error) {
		return r.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{
			domain.EventInboxPushRequested, domain.EventInboxPushed, domain.EventInboxPushFailed,
		}})
	})
	if err != nil {
		return domain.NotifierStatus{}, err
	}
	return domain.NotifierStatus{
		Configured:          s.cfg.Notifier != nil,
		ConsecutiveFailures: consecutiveP0PushFailures(rows),
	}, nil
}

// consecutiveP0PushFailures counts, from the most recent P0 push request backward, how many were
// acknowledged as failed before the first success or still-pending acknowledgement.
func consecutiveP0PushFailures(rows []domain.AuditRow) int {
	accepted := make(map[domain.ID]bool, len(rows))
	acknowledged := make(map[domain.ID]bool, len(rows))
	var requested []domain.ID
	for _, row := range rows {
		switch row.Kind {
		case domain.EventInboxPushRequested:
			if row.Detail.ReasonCode == string(domain.InboxP0) {
				requested = append(requested, row.EventID)
			}
		case domain.EventInboxPushed, domain.EventInboxPushFailed:
			for _, id := range row.Detail.RelatedIDs {
				acknowledged[id] = true
				accepted[id] = row.Kind == domain.EventInboxPushed
			}
		}
	}
	failures := 0
	for i := len(requested) - 1; i >= 0; i-- {
		id := requested[i]
		if !acknowledged[id] {
			continue
		}
		if accepted[id] {
			break
		}
		failures++
	}
	return failures
}

func (s *service) Decisions(ctx context.Context, keyResultID *domain.ID) ([]domain.RecordedDecision, error) {
	return read(ctx, s.cfg.ReadDB, func(r store.Reader) ([]domain.RecordedDecision, error) {
		dossiers, err := r.Dossiers(ctx)
		if err != nil {
			return nil, err
		}
		krByDossier := make(map[domain.ID]domain.ID, len(dossiers))
		for _, d := range dossiers {
			krByDossier[d.ID] = d.KRID
		}
		steers, err := r.AllSteers(ctx)
		if err != nil {
			return nil, err
		}
		out := []domain.RecordedDecision{}
		for _, st := range domain.ValidDecisions(steers) {
			if krID := krByDossier[st.DossierID]; keyResultID == nil || *keyResultID == "" || krID == *keyResultID {
				out = append(out, domain.RecordedDecision{ID: st.ID, DossierID: st.DossierID, KRID: krID, Author: st.Author, Text: redact(strings.TrimSpace(*st.Payload.Note)), Replaces: st.Payload.Replaces, CreatedAt: st.CreatedAt})
			}
		}
		return out, nil
	})
}

func (s *service) Outbox(ctx context.Context, after int64, limit int) ([]domain.OutboxRow, error) {
	if after < 0 || limit <= 0 {
		return nil, invalid("outbox needs a nonnegative cursor and positive limit")
	}
	return read(ctx, s.db, func(r store.Reader) ([]domain.OutboxRow, error) {
		rows, err := r.Outbox(ctx, after, limit)
		for i := range rows {
			err = errors.Join(err, hideWords(&rows[i].Event))
		}
		return rows, err
	})
}

// notesAfterDelivery returns the messages the delivery did not take into account: those
// after it and those no run has read. It uses ledger order so a note and delivery with the same timestamp
// are still ordered. Publication can update the artifact without worker input.
func notesAfterDelivery(d domain.Dossier, rows []domain.AuditRow, steers []domain.Steer) []domain.Steer {
	if d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev {
		return nil
	}
	late := make(map[domain.ID]bool)
	for _, event := range slices.Backward(rows) {
		if dispatch.DeliveryWithdrawn(event) || dispatch.DeliveryEvent(event) && event.Detail.ReasonCode != dispatch.ExternalCommitCode ||
			event.Kind == domain.EventDossierStateChanged && (event.Detail.ReasonCode == dispatch.DeliveryRestatedCode || event.Detail.ReasonCode == "message_read") {
			break
		}
		if event.Kind == domain.EventSteerApplied {
			late[event.EntityID] = true
		}
	}
	var notes []domain.Steer
	for _, note := range steers {
		if (late[note.ID] || note.Live && note.DeliveredAt == nil) && note.Scope == domain.SteerInfo && note.Payload.Note != nil && !note.Payload.Decision {
			notes = append(notes, note)
		}
	}
	return notes
}

func (s *service) DossierView(ctx context.Context, id domain.ID) (domain.DossierView, error) {
	item, err := s.ItemView(ctx, domain.Principal{}, id)
	return item.DossierView, err
}

func (s *service) ItemView(ctx context.Context, actor domain.Principal, id domain.ID) (ItemView, error) {
	var item ItemView
	if !hasText(string(id)) {
		return ItemView{}, invalid("dossier view requires a dossier ID")
	}
	view, err := read(ctx, s.cfg.ReadDB, func(r store.Reader) (domain.DossierView, error) {
		asOf := utc(s.clock.Now())
		resolved, err := dossierReference(ctx, r, id)
		if err != nil {
			return domain.DossierView{}, err
		}
		d, err := r.Dossier(ctx, resolved)
		if err != nil {
			return domain.DossierView{}, err
		}
		d, err = (deadlineReader{ctx, r, asOf, make(map[domain.ID]*time.Location)}).dossier(d)
		if err != nil {
			return domain.DossierView{}, err
		}
		runs, err := r.Runs(ctx, &d.ID)
		if err != nil {
			return domain.DossierView{}, err
		}
		links, err := r.ArtifactLinks(ctx, d.ID)
		if err != nil {
			return domain.DossierView{}, err
		}
		probes, err := r.ProbeResults(ctx, d.ID)
		if err != nil {
			return domain.DossierView{}, err
		}
		verdicts, err := r.Verdicts(ctx, d.ID)
		if err != nil {
			return domain.DossierView{}, err
		}
		markUnseenRepairs(verdicts)
		asks, err := r.Asks(ctx, &d.ID)
		if err != nil {
			return domain.DossierView{}, err
		}
		asks = append([]domain.Ask{}, asks...)
		if err := routeAsks(ctx, r, asks, asOf); err != nil {
			return domain.DossierView{}, err
		}
		if err := attachWorkSummaries(ctx, r, asks); err != nil {
			return domain.DossierView{}, err
		}
		for i := range asks {
			asks[i].DossierIDs = append([]domain.ID{}, asks[i].DossierIDs...)
			asks[i].Options = append([]string{}, asks[i].Options...)
		}
		steers, err := r.Steers(ctx, d.ID)
		if err != nil {
			return domain.DossierView{}, err
		}
		liveMessages := []domain.Steer{}
		var steerTexts []domain.SteerText
		for _, s := range steers {
			if text := steerText(s.Payload); text != "" {
				steerTexts = append(steerTexts, domain.SteerText{ID: s.ID, Author: s.Author, At: s.CreatedAt, Text: redact(text)})
			}
			if s.Live {
				liveMessages = append(liveMessages, s)
			}
		}
		sideEffects, err := r.SideEffects(ctx, store.SideEffectFilter{DossierID: &d.ID})
		if err != nil {
			return domain.DossierView{}, err
		}
		rows, err := r.Audit(ctx, store.AuditFilter{DossierID: &d.ID})
		if err != nil {
			return domain.DossierView{}, err
		}
		wasteChanges, err := metrics.TokenWasteChanges(rows)
		if err != nil {
			return domain.DossierView{}, err
		}
		wasteChanges = slices.DeleteFunc(wasteChanges, func(change domain.TokenWasteChange) bool { return change.ChangeItem != d.ID })
		current, err := currentProbes(ctx, r, d, probes, rows)
		if err != nil {
			return domain.DossierView{}, err
		}

		hashSet := make(map[domain.Hash]bool)
		var hashes []domain.Hash
		addHash := func(h domain.Hash) {
			if h == "" || hashSet[h] {
				return
			}
			hashSet[h] = true
			hashes = append(hashes, h)
		}
		for _, link := range links {
			addHash(link.ArtifactSHA256)
		}
		var files domain.Hash
		if d.Delivery != nil {
			addHash(d.Delivery.ArtifactSHA256)
			files = dispatch.FilesFromHistory(rows, d.Delivery.ArtifactSHA256).SHA256
			addHash(files)
		}
		for _, p := range probes {
			addHash(p.DeliverySHA256)
			addHash(p.EvidenceSHA256)
		}
		slices.Sort(hashes)

		artifacts := make([]domain.Artifact, 0, len(hashes))
		for _, h := range hashes {
			a, err := r.Artifact(ctx, h)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return domain.DossierView{}, err
			}
			artifacts = append(artifacts, a)
		}

		history, err := buildIntentHistory(d, rows)
		if err != nil {
			return domain.DossierView{}, err
		}

		tally := domain.TallyDeliveries(rows)
		moves := []domain.DossierMove{}
		for _, row := range rows {
			if row.Detail.ReasonCode == dispatch.ExternalCommitCode && dispatch.DeliveryEvent(row) {
				tally.Deliveries++
			}
			if row.Kind != domain.EventDossierMoved {
				continue
			}
			move := domain.DossierMove{EventID: row.EventID, At: row.At, By: row.Actor}
			for _, ch := range row.Detail.Changes {
				if ch.Field == "handle" {
					if err := json.Unmarshal(ch.Before, &move.FromHandle); err != nil {
						return domain.DossierView{}, err
					}
					if err := json.Unmarshal(ch.After, &move.ToHandle); err != nil {
						return domain.DossierView{}, err
					}
				}
			}
			moves = append(moves, move)
		}

		evidence := domain.EmptyEvidence()
		completions := make(map[domain.ID]domain.EventDetail)
		outside := make(map[domain.ID]bool) // runs on content changed outside, which has no author
		for i, row := range rows {
			if row.Kind == domain.EventRunLeased {
				outside[row.EntityID] = dispatch.DeliveredOutside(rows[:i])
			}
			evidence.EventIDs = append(evidence.EventIDs, row.EventID)
			if row.Kind == domain.EventRunCompleted {
				completions[row.EntityID] = row.Detail
			}
		}
		for i := range runs {
			completion := completions[runs[i].ID]
			runs[i].ErrorClass = completion.ReasonCode
			if outside[runs[i].ID] && runs[i].ReviewerIndependence == domain.ReviewerSessionOnly {
				runs[i].ReviewerIndependence = ""
			}
			for _, change := range completion.Changes {
				var err error
				switch change.Field {
				case domain.ReceiptErrorMessageField:
					err = json.Unmarshal(change.After, &runs[i].ErrorMessage)
				case domain.ReceiptShortcutsField:
					err = json.Unmarshal(change.After, &runs[i].Shortcuts)
				}
				if err != nil {
					return domain.DossierView{}, err
				}
			}
		}
		evidence.ArtifactHashes = append([]domain.Hash{}, hashes...)

		findings, err := r.AuditFindings(ctx, &d.ID)
		if err != nil {
			return domain.DossierView{}, err
		}
		findings = domain.NonNilSlice(findings)
		normalizeFindingEvidence(findings)
		group := []domain.Dossier{d}
		for _, dep := range d.DependsOn {
			if depDossier, err := r.Dossier(ctx, dep); err == nil {
				group = append(group, depDossier)
			} else if !errors.Is(err, store.ErrNotFound) {
				return domain.DossierView{}, err
			}
		}
		groupEffects := []domain.SideEffect{}
		for _, gd := range group {
			effects, err := r.SideEffects(ctx, store.SideEffectFilter{DossierID: &gd.ID})
			if err != nil {
				return domain.DossierView{}, err
			}
			groupEffects = append(groupEffects, effects...)
		}
		decisions := []domain.EffectDecision{}
		for _, row := range rows {
			if row.EntityKind == domain.EntitySideEffect && row.Detail.Decision != nil {
				decisions = append(decisions, domain.EffectDecision{OpID: domain.Hash(row.EntityID), EventID: row.EventID, At: row.At, Decision: *row.Detail.Decision})
			}
		}
		holds, _, err := s.runHolds(ctx, r, []domain.Dossier{d}, runs, nil, asOf)
		if err != nil {
			return domain.DossierView{}, err
		}
		open, err := openDependencies(ctx, r, group, indexDossiers(group))
		if err != nil {
			return domain.DossierView{}, err
		}
		kr, err := r.KeyResult(ctx, d.KRID)
		if err != nil {
			return domain.DossierView{}, err
		}
		var wait *domain.DossierWait
		waits := dossierWaits([]domain.Dossier{d}, rows, asks, []domain.KeyResult{kr}, groupEffects, holds, open, runs, asOf)
		blocks, routingWarnings, err := dossierRouting(ctx, r, d, asOf, false)
		if err != nil {
			return domain.DossierView{}, err
		}
		if len(blocks) > 0 {
			base := domain.DossierWait{DossierID: d.ID, State: d.State, Since: d.LastEventAt, Evidence: domain.EmptyEvidence()}
			if len(waits) > 0 {
				base = waits[0]
			}
			current, err := routingWait(ctx, r, d, runs, blocks, base)
			if err != nil {
				return domain.DossierView{}, err
			}
			if current.Detail != nil {
				waits = []domain.DossierWait{current}
			}
		}
		if len(waits) > 0 {
			if err := markCapabilityWaits(ctx, r, waits, map[domain.ID]domain.Dossier{d.ID: d}); err != nil {
				return domain.DossierView{}, err
			}
			wait = &waits[0]
		}
		if wait != nil {
			if err := markNoAsker(ctx, r, wait, sideEffects); err != nil {
				return domain.DossierView{}, err
			}
		}
		usage, err := r.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventHostedTokenUsage}, TokenItem: d.ID})
		if err != nil {
			return domain.DossierView{}, err
		}
		folded, foldedRuns, err := foldedAttempts(ctx, r, d.ID)
		if err != nil {
			return domain.DossierView{}, err
		}
		attempts := append(folded, slices.Clone(d.Attempts)...)
		change, err := deriveDossierChange(d, artifacts, links, rows)
		if err != nil {
			return domain.DossierView{}, err
		}
		stageArtifacts := groupStageArtifacts(runs, links, artifacts)
		publications, err := repositoryPublications(ctx, r, d, sideEffects)
		if err != nil {
			return domain.DossierView{}, err
		}
		var comments []domain.JudgedComment
		historyComments := readComments(rows, "")
		for _, id := range historyComments.Order {
			comments = append(comments, historyComments.Entries[id].JudgedComment)
		}
		review, err := dispatch.DeliveryReview(ctx, r, d)
		if err != nil {
			return domain.DossierView{}, err
		}
		seen := review.Seen != nil
		commits := probeCommits(rows)
		var named map[domain.ID]map[string]domain.NamedResourceStatus
		if active := activeRuns(runs); len(active) > 0 {
			named, err = namedResourceStatuses(ctx, r, asOf, active, true)
			if err != nil {
				return domain.DossierView{}, err
			}
		}

		pools, err := r.Pools(ctx, nil)
		if err != nil {
			return domain.DossierView{}, err
		}
		prices := metrics.ModelPrices(pools)
		cost := prices.DossierCost(runs, asOf)
		projectCosts := func(runs []domain.Run) []domain.Run {
			out := reportedRuns(runs)
			for i, run := range out {
				amount := prices.RunAmount(run)
				out[i].Cost, out[i].CostBasis, out[i].CostUnavailable, out[i].CostNote = amount.Value, amount.Basis, amount.Unavailable, amount.Note
			}
			return out
		}

		viewEffects := slices.Clone(sideEffects)
		for i := range viewEffects {
			if viewEffects[i].Reason == domain.SideEffectAlreadyPresent {
				viewEffects[i].ResultRef = ""
			}
		}

		var designHashes []domain.Hash
		artTypes := make(map[domain.Hash]domain.ArtifactType, len(artifacts))
		for _, a := range artifacts {
			artTypes[a.SHA256] = a.Type
		}
		for _, link := range links {
			if artTypes[link.ArtifactSHA256] == domain.ArtifactDesign {
				designHashes = append(designHashes, link.ArtifactSHA256)
			}
		}
		var delivery domain.Hash
		if d.Delivery != nil && d.Delivery.IntentRev == d.Intent.Rev {
			delivery = d.Delivery.ArtifactSHA256
		}
		pf := &dossierFacts{
			runs:         runs,
			probes:       probes,
			verdicts:     verdicts,
			findings:     findings,
			effects:      sideEffects,
			delivery:     delivery,
			confirmedAt:  d.ConfirmedAt,
			seen:         seen,
			reviewReason: review.SmallReason,
		}
		pf.splitRound(d, rows, designHashes)
		present := presentRoundView(pf)
		if !present.DeliveryCurrent {
			current = nil
		}

		view := domain.DossierView{
			NamedResources:     named,
			TokenWasteChanges:  wasteChanges,
			Comments:           comments,
			ContractVersion:    domain.ReadContractVersion,
			AsOf:               asOf,
			Dossier:            d,
			NoTarget:           len(d.RepoTargets) == 0,
			Repositories:       publications,
			DeliveryFiles:      files,
			Operation:          operationStatus(d, sideEffects, asks),
			SeenByL3:           seen,
			ReviewRetainedFrom: review.RetainedFrom,
			LandedCommits:      landedCommits(d, sideEffects, rows),
			Outcome:            itemOutcome(d, sideEffects, seen),
			MergeName:          d.MergeName(),
			Wait:               wait,
			RoutingWarnings:    routingWarnings,
			IntentHistory:      history,
			Moves:              moves,
			Attempts:           domain.NonNilSlice(attempts),
			Deliveries:         tally.Deliveries,
			GoalRevisions:      tally.GoalRevisions,
			ReopenedCount:      tally.Reopened,
			Return:             pf.openReturn(),
			Present:            present,
			Runs:               projectCosts(runs),
			FoldedRuns:         projectCosts(foldedRuns),
			Tokens:             domain.TokensByItem(runs, usage)[d.ID],
			Artifacts:          artifacts,
			ArtifactLinks:      domain.NonNilSlice(links),
			ProbeResults:       domain.NonNilSlice(probes),
			CurrentProbes:      domain.NonNilSlice(current),
			ProbeCommits:       commits,
			Verdicts:           domain.NonNilSlice(verdicts),
			Risk:               domain.DeriveRisk(d, domain.HasIrreversibleEffect(sideEffects)),
			SideEffects:        domain.NonNilSlice(viewEffects),
			Decisions:          decisions,
			Asks:               asks,
			LiveMessages:       liveMessages,
			SteerTexts:         steerTexts,
			Actions:            domain.ItemActions(rows),
			Findings:           findings,
			Cost:               cost,
			Change:             change,
			Evidence:           evidence,
			StageArtifacts:     stageArtifacts,

			NotesAfterDelivery: notesAfterDelivery(d, rows, steers),
		}
		if actor.Kind == domain.PrincipalHuman {
			if err := item.setActions(ctx, r, actor, view); err != nil {
				return domain.DossierView{}, err
			}
		}
		return view, nil
	})
	if err != nil {
		return ItemView{}, err
	}
	for _, p := range view.ProbeResults {
		if p.Result == domain.VerificationPass && p.CheckID != domain.ScopedCheckID || p.EvidenceSHA256 == "" {
			continue
		}
		if text, ok := s.failureLine(ctx, p.EvidenceSHA256); ok && text != "" {
			if view.ProbeFailures == nil {
				view.ProbeFailures = map[domain.ID]string{}
			}
			view.ProbeFailures[p.ID] = text
		}
	}
	item.DossierView = view
	return item, nil
}

func (s *service) Recall(ctx context.Context, words []string, limit int) (string, error) {
	if limit <= 0 {
		return "", invalid("recall limit must be a positive number of bytes")
	}
	return read(ctx, s.cfg.ReadDB, func(r store.Reader) (string, error) {
		return dispatch.Recall(ctx, r, words, limit)
	})
}

// markUnseenRepairs marks the repairs of reviewers after which no reviewer approved the item.
func markUnseenRepairs(verdicts []domain.Verdict) {
	for i, v := range verdicts {
		if v.Repair == nil {
			continue
		}
		repair := *v.Repair
		repair.Unseen = !slices.ContainsFunc(verdicts, func(later domain.Verdict) bool {
			return later.Provenance == domain.VerdictAgent && later.Decision == domain.DecisionApprove && later.DeniedAt == nil &&
				later.CreatedAt.After(v.CreatedAt)
		})
		verdicts[i].Repair = &repair
	}
}

func normalizeFindingEvidence(findings []domain.AuditFinding) {
	for i := range findings {
		findings[i].EvidenceRefs = append([]string{}, findings[i].EvidenceRefs...)
	}
}

// ChangedOutside is the Changed line of a delivery whose content came from the external system.
const ChangedOutside = "Changed on the external system"

func deriveDossierChange(
	d domain.Dossier,
	artifacts []domain.Artifact,
	links []domain.ArtifactLink,
	rows []domain.AuditRow,
) (*domain.ChangeSummary, error) {
	if dispatch.DeliveredOutside(rows) {
		// The summary, files and patch on record describe the worker's delivery, not this one.
		return &domain.ChangeSummary{Closeout: &domain.ApproachCloseout{Changed: ChangedOutside}}, nil
	}
	closeout := dispatch.Conclude(slices.DeleteFunc(slices.Clone(d.Attempts), func(a domain.Attempt) bool {
		return a.IntentRev != d.Intent.Rev
	}), rows)

	var stats []domain.FileStat
	var patchWithheld string
	var deliveryRunID domain.ID
	if d.Delivery != nil {
		for _, row := range slices.Backward(rows) {
			if row.Kind != domain.EventRunCompleted || !slices.Contains(row.Detail.ArtifactHashes, d.Delivery.ArtifactSHA256) {
				continue
			}
			deliveryRunID = row.EntityID
			for _, ch := range row.Detail.Changes {
				switch ch.Field {
				case dispatch.FileStatsField:
					if err := json.Unmarshal(ch.After, &stats); err != nil {
						return nil, err
					}
				case patchWithheldField:
					if err := json.Unmarshal(ch.After, &patchWithheld); err != nil {
						return nil, err
					}
				}
			}
			break
		}
	}

	artByHash := make(map[domain.Hash]domain.Artifact, len(artifacts))
	for _, a := range artifacts {
		artByHash[a.SHA256] = a
	}
	var patchRef domain.Hash
	if deliveryRunID != "" {
		for _, link := range slices.Backward(links) {
			if link.RunID != nil && *link.RunID == deliveryRunID && artByHash[link.ArtifactSHA256].Type == domain.ArtifactPatch {
				patchRef = link.ArtifactSHA256
				break
			}
		}
	}
	if patchRef == "" && patchWithheld == "" && d.Delivery != nil {
		for _, link := range slices.Backward(links) {
			if link.IntentRev == d.Delivery.IntentRev && artByHash[link.ArtifactSHA256].Type == domain.ArtifactPatch {
				patchRef = link.ArtifactSHA256
				break
			}
		}
	}

	return domain.DeriveChangeSummary(closeout, stats, patchRef, patchWithheld), nil
}

func buildIntentHistory(d domain.Dossier, rows []domain.AuditRow) ([]domain.IntentRevision, error) {
	history := []domain.IntentRevision{{
		Intent:    d.Intent,
		ChangedBy: d.CreatedBy,
		ChangedAt: d.CreatedAt,
	}}
	var foundCreation bool
	for _, row := range rows {
		if row.Kind == domain.EventDossierCreated && !foundCreation {
			history[0].EventID, history[0].ChangedBy, history[0].ChangedAt = row.EventID, row.Actor, row.At
			foundCreation = true
		}
		if row.Kind != domain.EventIntentRevised && row.Kind != domain.EventDossierReopened {
			continue
		}
		for _, ch := range row.Detail.Changes {
			if ch.Field != "intent" {
				continue
			}
			var before, after domain.Intent
			if err := json.Unmarshal(ch.Before, &before); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(ch.After, &after); err != nil {
				return nil, err
			}
			if len(history) == 1 {
				history[0].Intent = before
			}
			prev := before.SHA256
			history = append(history, domain.IntentRevision{
				Intent:     after,
				PrevSHA256: &prev,
				EventID:    row.EventID,
				ChangedBy:  row.Actor,
				ChangedAt:  row.At,
			})
			break
		}
	}
	return history, nil
}

func (s *service) Now(ctx context.Context, member domain.ID) (domain.NowView, error) {
	return s.nowView(ctx, member, false)
}

func (s *service) NowAll(ctx context.Context, member domain.ID) (domain.NowView, error) {
	return s.nowView(ctx, member, true)
}

func (s *service) nowView(ctx context.Context, member domain.ID, all bool) (domain.NowView, error) {
	view, err := read(ctx, s.cfg.ReadDB, func(r store.Reader) (domain.NowView, error) {
		asOf := utc(s.clock.Now())
		w, err := s.readStatusWork(ctx, r, asOf)
		if err != nil {
			return domain.NowView{}, err
		}
		completed, err := r.Audit(ctx, store.AuditFilter{Window: domain.TimeRange{From: asOf.Add(-recentRuns)}, Kinds: []domain.EventKind{domain.EventRunCompleted}})
		if err != nil {
			return domain.NowView{}, err
		}
		repos, err := r.Repositories(ctx)
		if err != nil {
			return domain.NowView{}, err
		}
		active := describeRuns(activeRuns(w.runs), w.goals.DAG)
		status := make([]domain.RepositoryStatus, 0, len(repos))
		for _, repo := range repos {
			status = append(status, repo.ScanStatus(asOf, s.cfg.ScanInterval))
		}

		view := domain.NowView{
			ContractVersion: domain.ReadContractVersion,
			AsOf:            asOf,
			Status:          statusLines(w, member),
			People:          peopleLines(w),
			Shortcuts:       shortcutCounts(completed),
			Deadlines:       dueEntries(w.goals),
			Waiting:         domain.Measured(w.waits, asOf),
			ActiveRuns:      domain.Measured(active, asOf),
			Repositories:    domain.Measured(status, asOf),
		}
		if !all { // another member's items show only where they wait for this one
			view.Status = slices.DeleteFunc(view.Status, func(l domain.StatusLine) bool {
				return l.DossierID != "" && w.byID[l.DossierID].Owner != member && !l.WaitsForMember(member)
			})
		}
		open := domain.AlertOpen
		alerts, err := r.Alerts(ctx, &open)
		if err != nil {
			return domain.NowView{}, err
		}
		view.DetectorAlerts = domain.Measured(audit.CountDetectorAlerts(alerts), asOf)
		groups := append([]domain.InboxGroup{}, inboxOf(w.groups, member, w.spaceOwner)...)
		for i := range groups {
			groups[i].Findings = slices.Clone(groups[i].Findings)
			normalizeFindingEvidence(groups[i].Findings)
			for _, id := range groups[i].DossierIDs {
				if d, ok := w.byID[id]; ok && d.Handle.Handle != "" {
					groups[i].DossierHandles = append(groups[i].DossierHandles, d.Handle.Handle)
				}
			}
		}
		view.Inbox = domain.Measured(groups, asOf)

		if err := s.loadCapacity(ctx, r, &view, w.runs, asOf, all); err != nil {
			return view, err
		}
		view.Shortages, err = s.resourceShortages(ctx, r, w)
		if err != nil {
			return view, err
		}
		named, err := namedResourceStatuses(ctx, r, asOf, activeRuns(w.runs), false)
		if err != nil {
			return view, err
		}
		if len(named) > 0 {
			if view.Shortages == nil {
				view.Shortages = &domain.CapacityShortages{}
			}
			view.Shortages.NamedResources = named
		}
		if pools := view.Pools.Value; pools != nil && len(*pools) > 0 {
			quota, err := quotaRunwayLines(ctx, r, *pools, w.runs, asOf)
			if err != nil {
				return view, err
			}
			view.Status = append(view.Status, quota...)
			profiles, err := r.PoolProfiles(ctx, *pools)
			if err != nil {
				return view, err
			}
			view.PoolProfiles = poolProfileHeadlines(profiles, asOf)
		}
		view.Coverage = coverageGaps(view)
		if view.Warnings, err = unregisteredSharedRepoWarnings(ctx, r, nil); err != nil {
			return view, err
		}
		supervisors, err := supervisorWarnings(ctx, r, asOf)
		if err != nil {
			return view, err
		}
		view.Warnings = append(view.Warnings, supervisors...)
		return view, nil
	})
	s.explain(ctx, view.Status)
	return view, err
}

func (s *service) loadCapacity(ctx context.Context, r store.Reader, view *domain.NowView, runs []domain.Run, asOf time.Time, all bool) error {

	retired, err := dispatch.RetiredNodes(ctx, r)
	if err != nil {
		return err
	}
	nodeStatuses, nodeHealth, err := s.readNodeHealth(ctx, r, asOf, retired, all)
	if err != nil {
		return err
	}

	view.NodeHealth = nodeHealth
	view.TargetVersion = s.targetVersion()

	pools, err := s.poolReadings(ctx, r, asOf)
	if err != nil {
		return err
	}
	activePools := dispatch.ActivePools(pools, retired)
	dispatch.AttachRuntimeRoles(nodeStatuses, activePools)
	view.Nodes = domain.Measured(nodeStatuses, asOf)
	view.Quota = buildQuotaReading(activePools, asOf)
	if !all {
		pools = activePools
	}
	view.Pools = domain.Measured(pools, asOf)

	budget, capped, err := s.buildFleetBudgetReading(ctx, r, runs, asOf)
	if err != nil {
		return err
	}
	view.Budget = budget
	view.BudgetCapped = capped
	return nil
}

func (s *service) poolReadings(ctx context.Context, r store.Reader, asOf time.Time) ([]domain.PoolSnapshot, error) {
	pools, err := r.Pools(ctx, nil)
	if err != nil {
		return nil, err
	}
	pools = s.cfg.Broker.Snapshot(pools, asOf)
	pools = append([]domain.PoolSnapshot{}, pools...)
	for i := range pools {
		p := &pools[i]
		p.Models = append([]string{}, p.Models...)
		p.ModelCapabilities = domain.CloneModelCapabilities(p.ModelCapabilities)
		p.AllowedRepos = append([]domain.ID{}, p.AllowedRepos...)
		completePoolReading(&p.RemainingUnits, asOf, "remaining pool units unavailable")
		completePoolReading(&p.RemainingFraction, asOf, "remaining pool quota fraction unavailable")
	}
	return pools, nil
}

func completePoolReading[T any](reading *domain.Reading[T], asOf time.Time, reason string) {
	if reading.Freshness == nil {
		reading.Freshness = &asOf
	}
	if reading.Value == nil && reading.Unavailable == "" {
		reading.Unavailable = reason
	}
}

func buildNodeHealth(nodes []domain.Node, hbs []domain.NodeHeartbeat, asOf time.Time, retired map[domain.ID]*time.Time, all bool, target string) ([]domain.NodeStatus, domain.Reading[int]) {
	hbByNode := make(map[domain.ID]domain.NodeHeartbeat, len(hbs))
	for _, hb := range hbs {
		hbByNode[hb.NodeID] = hb
	}
	statuses := make([]domain.NodeStatus, 0, len(nodes))
	onlineCount := 0
	anyHeartbeat := false
	for _, n := range nodes {
		retiredAt := retired[n.ID]
		if retiredAt != nil && !all {
			continue
		}
		hb, hasHB := hbByNode[n.ID]
		if hb.Version == "dev" {
			hb.Version = ""
		}
		lastHB := domain.Unavailable[time.Time]("no_heartbeat_recorded", asOf)
		healthy := false
		if hasHB {
			anyHeartbeat = anyHeartbeat || retiredAt == nil
			// A heartbeat older than the lease TTL (SPEC Appendix A: heartbeat 30s / lease TTL 120s)
			// is a stale observation, not a current one, even though it is still "measured" (SPEC §1.3 K7).
			lastHB = domain.MeasuredAt(hb.LastSeenAt, hb.LastSeenAt, asOf, dispatch.LeaseTTL)
			notLost := n.LostAt == nil || hb.LastSeenAt.After(*n.LostAt)
			if retiredAt == nil && notLost && dispatch.WorkerOnline(hb, asOf) {
				healthy = true
			}
		}
		supervisorOnly := retiredAt == nil && !healthy && dispatch.HostHeartbeatFresh(hb, asOf)
		lostAt := n.LostAt
		if supervisorOnly {
			lostAt = nil
		}
		if healthy || supervisorOnly {
			onlineCount++
		}
		var limit string
		if healthy && hb.Capacity != nil {
			limit = hb.Capacity.Reason
			if hb.Capacity.Memory != "" {
				limit += " · " + hb.Capacity.Memory
			}
		}
		statuses = append(statuses, domain.NodeStatus{RunLimit: limit,
			ID:             n.ID,
			Owner:          n.Owner,
			AcceptFrom:     append([]domain.ID{}, n.AcceptFrom...),
			Repos:          append([]domain.ID{}, n.Repos...),
			Runtimes:       append([]string{}, n.Runtimes...),
			Capabilities:   append([]string{}, n.Capabilities...),
			QuotaSharing:   n.QuotaSharing,
			RegisteredAt:   n.RegisteredAt,
			LostAt:         lostAt,
			RetiredAt:      retiredAt,
			LastHeartbeat:  lastHB,
			Healthy:        healthy,
			SupervisorOnly: supervisorOnly,
			Instance:       hb.Instance,
			Build:          hb.Build,
			Version:        hb.Version,
			UpgradePolicy:  hb.UpgradePolicy,
			UpgradeCommand: domain.NodeUpgradeCommand(hb.Version, target),
		})
	}
	if !anyHeartbeat {
		return statuses, domain.Unavailable[int]("no_node_heartbeats", asOf)
	}
	return statuses, domain.Measured(onlineCount, asOf)
}

func buildQuotaReading(pools []domain.PoolSnapshot, asOf time.Time) domain.Reading[float64] {
	if len(pools) == 0 {
		return domain.Unavailable[float64]("no_credential_pools", asOf)
	}
	var minimum domain.Reading[float64]
	stale := false
	basis := domain.BasisMeasured
	for _, p := range pools {
		if p.Circuit != domain.CircuitClosed {
			continue
		}
		reading := p.RemainingFraction
		if reading.Value == nil {
			return domain.Unavailable[float64]("no_pool_quota_reading", asOf)
		}
		stale = stale || reading.Stale
		if minimum.Value == nil || *reading.Value < *minimum.Value {
			minimum = reading
		}
		if reading.Basis == nil || *reading.Basis != domain.BasisMeasured {
			basis = domain.BasisEstimated
		}
	}
	if minimum.Value == nil {
		return domain.Unavailable[float64]("no_closed_pools", asOf)
	}
	// Fresh aggregates stay clocked at the read. A stale aggregate keeps the
	// measurement time so the last probe is still the value's basis.
	freshness := &asOf
	if stale && minimum.Freshness != nil {
		freshness = new(*minimum.Freshness)
	}
	return domain.Reading[float64]{Value: new(*minimum.Value), Freshness: freshness, Basis: &basis, Stale: stale}
}

// buildFleetBudgetReading reports remaining spend and whether a cap is configured at all
// (SPEC §5.2 item 6): false capped means the reading is unavailable with reason "no cap", never
// a sentinel amount.
func (s *service) buildFleetBudgetReading(ctx context.Context, r store.Reader, runs []domain.Run, asOf time.Time) (domain.Reading[float64], bool, error) {
	policy, err := r.BudgetPolicy(ctx, "team")
	if err == nil && policy.DailyCapUSD > 0 {
		facts := dispatch.NewBudgetFacts(nil, runs, asOf, "")
		// Remaining USD of the team rolling 24h reference cap; the field is dollars,
		// not a fraction, and is observed only (SPEC §10.1).
		remaining := max(0.0, policy.DailyCapUSD-facts.TeamSpend())
		basis := facts.TeamBasis()
		return domain.Reading[float64]{Value: &remaining, Freshness: &asOf, Basis: &basis}, true, nil
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return domain.Reading[float64]{}, false, err
	}
	return domain.Unavailable[float64]("no cap", asOf), false, nil
}

// openDependencies maps the items to the dependencies that hold them. A finished one can hold too, as
// long as it has not merged, so the result also has what holds that one, and so on.
func openDependencies(ctx context.Context, r store.Reader, items []domain.Dossier, byID map[domain.ID]domain.Dossier) (map[domain.ID]map[domain.ID]domain.DossierState, error) {
	open := make(map[domain.ID]map[domain.ID]domain.DossierState)
	for len(items) > 0 {
		var missing []domain.ID
		for _, d := range items {
			for _, id := range d.DependsOn {
				if _, ok := byID[id]; !ok {
					missing = append(missing, id)
				}
			}
		}
		if len(missing) > 0 {
			deps, err := r.DossiersByID(ctx, missing)
			if err != nil {
				return nil, err
			}
			for _, d := range deps {
				byID[d.ID] = d
			}
		}
		more, err := dispatch.OpenDependencies(ctx, r, items, byID)
		if err != nil {
			return nil, err
		}
		maps.Copy(open, more)
		items = nil
		for _, held := range more {
			for id := range held {
				if _, known := open[id]; !known && len(byID[id].DependsOn) > 0 {
					open[id] = nil
					items = append(items, byID[id])
				}
			}
		}
	}
	return open, nil
}

// heldPredicates maps each dossier to the predicate of its current fence-rejected Hold, if any
// (SPEC §9.10): the side effect record is the single source, so a later granted or committed check
// on the same operation overwrites it and lifts the hold.
func heldPredicates(sideEffects []domain.SideEffect) map[domain.ID]string {
	held := make(map[domain.ID]string, len(sideEffects))
	for _, se := range sideEffects {
		if se.State == domain.SideEffectFenceRejected && se.HeldPredicate != "" {
			held[se.DossierID] = se.HeldPredicate
		}
	}
	return held
}

// LimitWaitPrefix precedes the scope and the number of the limit that holds an item's worker.
const LimitWaitPrefix = "limit:"

// WindowsWaitPrefix identifies a repository wait that needs an item capability change.
const WindowsWaitPrefix = "Only Windows nodes have this repository"

func windowsHolds(ctx context.Context, r store.Reader, dossiers []domain.Dossier, runs []domain.Run, retired func() (map[domain.ID]*time.Time, error)) (map[domain.ID]domain.DossierWait, error) {
	queued := map[domain.ID]bool{}
	for _, run := range runs {
		if run.DossierID != nil && run.EndedAt == nil && run.LeaseEpoch == 0 && run.Role.UsesWindowsCapability() {
			queued[*run.DossierID] = true
		}
	}
	holds := map[domain.ID]domain.DossierWait{}
	var nodes []domain.Node
	for _, d := range dossiers {
		if len(d.RepoTargets) == 0 || slices.Contains(d.RequiredCapabilities, domain.WindowsCapability) ||
			d.State != domain.DossierOpen && d.WaitingOn != domain.WaitNode && !queued[d.ID] {
			continue
		}
		if nodes == nil {
			retiredNodes, err := retired()
			if err != nil {
				return nil, err
			}
			nodes, err = dispatch.RegisteredNodes(ctx, r, retiredNodes)
			if err != nil {
				return nil, err
			}
		}
		for _, target := range d.RepoTargets {
			var windows, other bool
			for _, n := range nodes {
				if dispatch.AllowsRepo(n.Repos, target.RepoID) &&
					dispatch.AcceptsOwner(n.Owner, n.QuotaSharing, n.AcceptFrom, d.Owner) {
					if slices.Contains(n.Capabilities, domain.WindowsCapability) {
						windows = true
					} else {
						other = true
					}
				}
			}
			if !windows || other {
				continue
			}
			command := "teuet route " + string(d.ID) + " --"
			for _, cap := range d.RequiredCapabilities {
				command += " " + domain.ShellQuote(cap)
			}
			command += " windows"
			reason := fmt.Sprintf("%s (%s) for the owner of this item, so add --capability windows with `%s`.", WindowsWaitPrefix, target.RepoID, command)
			holds[d.ID] = domain.DossierWait{WaitingOn: domain.WaitNode, Detail: &domain.WaitDetail{Token: reason}}
			break
		}
	}
	return holds, nil
}

// runHolds returns item holds and the scheduler's waits by run. It uses the whole queue
// even for one item, since earlier choices consume room.
func (s *service) runHolds(ctx context.Context, r store.Reader, dossiers []domain.Dossier, runs []domain.Run, facts map[domain.ID]*dossierFacts, now time.Time) (holds, runWaits map[domain.ID]domain.DossierWait, err error) {
	retired := sync.OnceValues(func() (map[domain.ID]*time.Time, error) { return dispatch.RetiredNodes(ctx, r) })
	out, err := windowsHolds(ctx, r, dossiers, runs, retired)
	if err != nil {
		return nil, nil, err
	}
	verifiers := make(map[domain.ID][]domain.Run)
	for _, run := range runs {
		if (run.Role == domain.RunVerifier || run.Role == domain.RunMerge) && run.DossierID != nil {
			verifiers[*run.DossierID] = append(verifiers[*run.DossierID], run)
		}
	}
	for _, d := range dossiers {
		if out[d.ID].Detail != nil {
			continue
		}
		switch {
		case d.State == domain.DossierDelivered && d.Delivery != nil:
			for _, role := range []domain.RunRole{domain.RunMerge, domain.RunVerifier} {
				if role == domain.RunMerge && !slices.ContainsFunc(d.Intent.Acceptance, func(c domain.Check) bool { return c.BeforeLanding }) {
					continue
				}
				wait, err := checkRetryWait(ctx, r, d, verifiers[d.ID], role, now)
				if err != nil {
					return nil, nil, err
				}
				if wait.Until != nil {
					out[d.ID] = wait
					break
				}
			}
		case dispatch.WorkerStateReady(d) && len(d.Attempts) > 0:
			retryAt, err := dispatch.SessionlessRetryAt(ctx, r, d)
			if err != nil {
				return nil, nil, err
			}
			if now.Before(retryAt) {
				out[d.ID] = domain.DossierWait{WaitingOn: domain.WaitTime, Until: &retryAt,
					Detail: &domain.WaitDetail{Token: "waiting to retry the worker"}}
			}
		}
	}
	hasQueue := slices.ContainsFunc(runs, func(run domain.Run) bool { return run.LeaseEpoch == 0 && run.EndedAt == nil })
	hasL2 := slices.ContainsFunc(dossiers, func(d domain.Dossier) bool { return d.WaitingOn == domain.WaitL2 })
	if !hasQueue && !hasL2 {
		return out, nil, nil
	}
	retiredByID, err := retired()
	if err != nil {
		return nil, nil, err
	}
	pools, err := s.poolReadings(ctx, r, now)
	if err != nil {
		return nil, nil, err
	}
	pools = dispatch.ActivePools(pools, retiredByID)
	if hasL2 {
		nodes, err := dispatch.RegisteredNodes(ctx, r, retiredByID)
		if err != nil {
			return nil, nil, err
		}
		active, err := r.ActiveRuns(ctx)
		if err != nil {
			return nil, nil, err
		}
		retries, err := dispatch.CoordinatorRetries(ctx, r, indexDossiers(dossiers), active, nodes, pools, now)
		if err != nil {
			return nil, nil, err
		}
		for id, at := range retries {
			out[id] = domain.DossierWait{WaitingOn: domain.WaitL2, Until: &at}
		}
	}
	if !hasQueue {
		return out, nil, nil
	}
	waits, err := s.cfg.Dispatch.Waits(ctx, r, dispatch.PullRequest{Now: now, Retired: retiredByID, Pools: pools})
	if err != nil {
		return nil, nil, err
	}
	for _, run := range runs {
		wait := waits[run.ID]
		if wait.Detail == nil && wait.Until == nil || run.DossierID == nil || run.Kind.In(domain.KindShadow, domain.KindSample) {
			continue
		}
		id := *run.DossierID
		if cause := wait.ResourceCause(); cause != "" {
			wait.Since = run.QueuedAt
			if usage := run.Resources; usage != nil && usage.Since != nil && (usage.Cause == cause || usage.Cause == wait.LeaseCause) {
				wait.Since = time.UnixMicro(*usage.Since).UTC()
			}
		}
		if vendor, ok := strings.CutPrefix(wait.Detail.Token, dispatch.VendorWaitPrefix); ok && facts[id] != nil {
			if run.Role == domain.RunReviewer {
				facts[id].reviewNot = vendor
			} else {
				facts[id].auditNot = vendor
			}
		}
		if out[id].WaitingOn == domain.WaitL2 {
			continue
		}
		current := out[id].Detail
		if run.Role != domain.RunAuditor &&
			(current == nil || dispatch.WorkerCapacityHold(wait.Detail) ||
				run.Role == domain.RunReviewer && !dispatch.WorkerCapacityHold(current)) {
			out[id] = wait
		}
	}
	return out, waits, nil
}

// dossierWaits lists the live items that wait, with what the ledger recorded about it. holds says
// why a queued run cannot start now, which shows on an item that waits for nobody.
func dossierWaits(dossiers []domain.Dossier, rows []domain.AuditRow, asks []domain.Ask, krs []domain.KeyResult, sideEffects []domain.SideEffect, holds map[domain.ID]domain.DossierWait, open map[domain.ID]map[domain.ID]domain.DossierState, runs []domain.Run, asOf time.Time) []domain.DossierWait {
	// A late receipt can change the reason after the wait was recorded.
	var budget dispatch.BudgetFacts
	if slices.ContainsFunc(dossiers, func(d domain.Dossier) bool { return d.WaitingOn == domain.WaitBudget }) {
		budget = dispatch.NewBudgetFacts(dossiers, runs, asOf, "")
	}
	byDossier := make(map[domain.ID][]domain.AuditRow)
	for _, ev := range rows {
		if ev.DossierID != nil && ev.DossierRev != nil {
			byDossier[*ev.DossierID] = append(byDossier[*ev.DossierID], ev)
		}
	}
	heldByDossier := heldPredicates(sideEffects)
	byItem := make(map[domain.ID][]domain.Run)
	for _, run := range runs {
		if run.DossierID != nil && run.EndedAt == nil && run.Kind == domain.KindItem && run.Role != domain.RunAuditor {
			byItem[*run.DossierID] = append(byItem[*run.DossierID], run)
		}
	}
	waits := []domain.DossierWait{}
	for _, d := range dossiers {
		if domain.TerminalState(d.State) {
			continue
		}
		facts := domain.WaitFacts{
			Asks: asks, Open: open[d.ID], Ordered: map[domain.ID]time.Time{}, Held: heldByDossier[d.ID], Submitted: submittedRef(d, sideEffects), Since: d.CreatedAt,
			Paused: slices.ContainsFunc(krs, func(kr domain.KeyResult) bool { return kr.ID == d.KRID && kr.Paused }),
		}
		facts.Scheduled = holds[d.ID]
		if d.WaitingOn == domain.WaitBudget {
			facts.Budget = budget.Dossier(d).CapReached(d.Budget)
		}
		if detail := facts.Scheduled.Detail; detail != nil {
			switch {
			case strings.HasPrefix(detail.Token, WindowsWaitPrefix), dispatch.WorkerCapacityHold(detail), detail.MergeBusy():
				facts.ScheduledOver = domain.WaitNode
			case d.State == domain.DossierDelivered && strings.HasPrefix(detail.Token, dispatch.VendorWaitPrefix):
				facts.ScheduledOver = domain.WaitHuman
			}
		}
		for _, run := range byItem[d.ID] {
			if run.IntentRev != d.Intent.Rev {
				continue
			}
			if d.State == domain.DossierDelivered && (run.Role == domain.RunVerifier || run.Role == domain.RunReviewer) {
				facts.Role = run.Role
			}
			if run.LeaseEpoch > 0 {
				facts.Active = true
			} else if facts.QueuedAt.IsZero() || run.QueuedAt.Before(facts.QueuedAt) {
				facts.QueuedAt = run.QueuedAt
			}
		}
		var causes []domain.AuditRow // what can have begun the wait
		for _, ev := range byDossier[d.ID] {
			waited, ordered := domain.WaitRecorded(ev), orderedDependencies(ev)
			if waited {
				facts.Reason = ev.Detail.ReasonCode
			}
			if waited || ev.Kind == domain.EventDossierCreated || slices.ContainsFunc(ev.Detail.Changes, func(change domain.FieldChange) bool { return change.Field == "state" }) {
				facts.Since = ev.At
				causes = append(causes, ev)
			} else if len(ordered) > 0 {
				causes = append(causes, ev)
			}
			for _, id := range ordered {
				facts.Ordered[id] = ev.At
			}
		}
		if facts.Reason == environmentProbeInconclusive && facts.Scheduled.WaitingOn == domain.WaitNode && facts.Scheduled.Until != nil {
			facts.ScheduledOver = domain.WaitNode
		}
		wait := d.Wait(facts)
		evidence := domain.EmptyEvidence()
		for _, ev := range slices.Backward(causes) {
			if !ev.At.After(wait.Since) {
				evidence.EventIDs = []domain.ID{ev.EventID}
				evidence.ArtifactHashes = append(evidence.ArtifactHashes, ev.Detail.ArtifactHashes...)
				break
			}
		}
		wait.Evidence = evidence
		if wait.WaitingOn == domain.WaitNone && wait.Detail == nil && d.State != domain.DossierParked {
			continue
		}
		if d.State == domain.DossierParked && d.ParkReason != nil {
			wait.ParkReason = new(*d.ParkReason)
		}
		if d.Delivery != nil && !slices.Contains(evidence.ArtifactHashes, d.Delivery.ArtifactSHA256) {
			wait.Evidence.ArtifactHashes = append(evidence.ArtifactHashes, d.Delivery.ArtifactSHA256)
		}
		waits = append(waits, wait)
	}
	return waits
}

// orderedDependencies lists the dependencies that ev added to its item.
func orderedDependencies(ev domain.AuditRow) []domain.ID {
	for _, change := range ev.Detail.Changes {
		var before, after []domain.ID
		if change.Field == "depends_on" && json.Unmarshal(change.Before, &before) == nil && json.Unmarshal(change.After, &after) == nil {
			return slices.DeleteFunc(after, func(id domain.ID) bool { return slices.Contains(before, id) })
		}
	}
	return nil
}

// effCacheKey identifies one requested window, immune to the caller's time.Time location
// (two equal instants parsed from the same ISO string by different callers compare unequal
// as time.Time but equal as UnixNano).
type effCacheKey struct {
	from, to int64
}

// effCacheEntry pairs a computed EfficiencyView with the ledger cursor (see
// store.Reader.LatestCursor) and the kernel clock time it was computed at.
type effCacheEntry struct {
	cursor     int64
	computedAt time.Time
	view       domain.EfficiencyView
}

// effRecomputeInterval bounds how often a window's aggregate can be recomputed, even on a
// ledger that mutates continuously (live-budget requirement 5): the 0bd208a cache, keyed only
// on the outbox cursor, never hit on a busy ledger because the cursor moved on every event. A
// request inside this interval after the last computation gets that computation's result,
// marked Stale when the ledger has since moved past it.
const effRecomputeInterval = 60 * time.Second

// alignWindow truncates both bounds to the minute, matching Insights' live window so callers
// such as the team headline share the same cache entry for every request inside that minute
// (live-budget requirement 5).
func alignWindow(window domain.TimeRange) domain.TimeRange {
	if !window.From.IsZero() {
		window.From = window.From.Truncate(time.Minute)
	}
	if !window.To.IsZero() {
		window.To = window.To.Truncate(time.Minute)
	}
	return window
}

func effCacheKeyOf(window domain.TimeRange) effCacheKey {
	var key effCacheKey
	if !window.From.IsZero() {
		key.from = window.From.UnixNano()
	}
	if !window.To.IsZero() {
		key.to = window.To.UnixNano()
	}
	return key
}

func (s *service) lookupEfficiency(key effCacheKey, cursor int64, now time.Time) (domain.EfficiencyView, bool) {
	s.effCacheMu.Lock()
	entry, ok := s.effCache[key]
	s.effCacheMu.Unlock()
	if ok {
		if entry.cursor == cursor {
			return entry.view, true
		}
		if now.Sub(entry.computedAt) < effRecomputeInterval {
			stale := entry.view
			stale.Stale = true
			return stale, true
		}
	}
	return domain.EfficiencyView{}, false
}

// cachedEfficiencyView returns the memoized EfficiencyView for window when the ledger has not
// mutated since it was computed, or when it has but less than effRecomputeInterval has passed
// since that computation (SPEC §1.3 K4: L0 still computes it, just not on every request, and at
// most once per effRecomputeInterval even on a busy ledger -- live-budget requirement 5). The
// window's own aggregates only change on the ledger events that produced them, so the outbox's
// latest cursor — unchanged since the last computation — is sufficient to know nothing relevant
// moved; it is a single indexed read, never a rescan of the window's history. The kernel clock
// (s.clock), not wall time, decides whether the interval has elapsed, so the throttle stays
// deterministic under test (K2).
func (s *service) cachedEfficiencyView(ctx context.Context, window domain.TimeRange) (domain.EfficiencyView, error) {
	key := effCacheKeyOf(window)
	cursor, err := s.LatestCursor(ctx)
	if err != nil {
		return domain.EfficiencyView{}, err
	}
	now := s.clock.Now()
	if view, ok := s.lookupEfficiency(key, cursor, now); ok {
		return view, nil
	}
	view, err := s.cfg.Metrics.EfficiencyAt(ctx, window, efficiencyProfiles)
	if err != nil {
		return domain.EfficiencyView{}, err
	}
	capDossierCosts(&view)
	s.effCacheMu.Lock()
	if s.effCache == nil {
		s.effCache = make(map[effCacheKey]effCacheEntry)
	}
	for k, e := range s.effCache {
		if now.Sub(e.computedAt) > effRecomputeInterval {
			delete(s.effCache, k)
		}
	}
	s.effCache[key] = effCacheEntry{cursor: cursor, computedAt: now, view: view}
	s.effCacheMu.Unlock()
	return view, nil
}

func efficiencyProfiles(view *domain.EfficiencyView, dossiers []domain.Dossier, runs []domain.Run, passes map[domain.ID]bool, pools []domain.PoolSnapshot, prices metrics.Prices) {
	var settled []domain.Run
	for _, run := range runs {
		if modelNameOf(run.Model) != "" && run.EndedAt != nil && metrics.InWindow(*run.EndedAt, view.Window) {
			settled = append(settled, run)
		}
	}
	samples := scorecardSamples(settled, indexDossiers(dossiers), passes, prices)
	view.Profiles, view.ProfilesTotal = modelProfiles(samples, profileDeclaredCosts(pools), view.AsOf)
}

func indexDossiers(dossiers []domain.Dossier) map[domain.ID]domain.Dossier {
	byID := make(map[domain.ID]domain.Dossier, len(dossiers))
	for _, dossier := range dossiers {
		byID[dossier.ID] = dossier
	}
	return byID
}

func (s *service) LatestCursor(ctx context.Context) (int64, error) {
	return read(ctx, s.cfg.ReadDB, func(r store.Reader) (int64, error) { return r.LatestCursor(ctx) })
}

func (s *service) EfficiencyView(ctx context.Context, window domain.TimeRange) (domain.EfficiencyView, error) {
	if !window.From.IsZero() && !window.To.IsZero() && window.From.After(window.To) {
		return domain.EfficiencyView{}, invalid("metrics window starts after it ends")
	}
	view, err := s.cachedEfficiencyView(ctx, window)
	if err != nil {
		return domain.EfficiencyView{}, err
	}
	return trimEfficiencyEvidence(view), nil
}

// trimEfficiencyEvidence bounds the view's own Evidence and every metric's Evidence to a count
// and digest, never the id lists cachedEfficiencyView computed them from (live-budget requirement
// 1): the ids are available from ViewEvidence(ctx, "efficiency"[:name], window). Operates on a
// clone of each metric slice so the cache cachedEfficiencyView shares across readers is never
// mutated by a summarized copy.
func trimEfficiencyEvidence(view domain.EfficiencyView) domain.EfficiencyView {
	trim := func(rows []domain.MetricReading) []domain.MetricReading {
		out := slices.Clone(rows)
		for i := range out {
			out[i].Evidence = domain.SummarizeEvidence(out[i].Evidence)
		}
		return out
	}
	view.Primary = trim(view.Primary)
	view.Diagnostic = trim(view.Diagnostic)
	view.Weight = trim(view.Weight)
	view.Evidence = domain.SummarizeEvidence(view.Evidence)
	return view
}

// ViewEvidence answers the full event ids and artifact hashes a first-screen view's or metric's
// summarized Evidence stands for (live-budget requirement 1, K4 unchanged: L0 still computes both
// from the same ledger state, this just narrows which read asks for which part):
//   - "goals" repeats GoalsView's own bounded audit scan and returns its unsummarized Evidence.
//   - "efficiency" returns the Efficiency view's own merged Evidence; "efficiency:<name>" returns
//     one Primary/Diagnostic/Weight metric's Evidence by its Name. window scopes the efficiency
//     computation exactly like EfficiencyView's own window parameter.
func (s *service) ViewEvidence(ctx context.Context, scope string, window domain.TimeRange) (domain.Evidence, error) {
	switch {
	case scope == "goals":
		return s.goalsEvidence(ctx)
	case scope == "efficiency" || strings.HasPrefix(scope, "efficiency:"):
		view, err := s.cachedEfficiencyView(ctx, window)
		if err != nil {
			return domain.Evidence{}, err
		}
		if scope == "efficiency" {
			return view.Evidence, nil
		}
		name := strings.TrimPrefix(scope, "efficiency:")
		for _, group := range [][]domain.MetricReading{view.Primary, view.Diagnostic, view.Weight} {
			for _, row := range group {
				if row.Name == name {
					return row.Evidence, nil
				}
			}
		}
		return domain.Evidence{}, invalid("unknown efficiency metric: " + name)
	default:
		return domain.Evidence{}, invalid("unknown evidence scope: " + scope)
	}
}

// goalsEvidence repeats the same bounded audit scan GoalsView() makes, before trimGoalsView
// summarizes it away, so a caller that needs the actual ids behind GoalsView's Evidence can ask
// for just them instead of re-fetching the whole (already-summarized) view.
func (s *service) goalsEvidence(ctx context.Context) (domain.Evidence, error) {
	return read(ctx, s.cfg.ReadDB, func(r store.Reader) (domain.Evidence, error) {
		rows, err := r.Audit(ctx, store.AuditFilter{Summary: true, Kinds: []domain.EventKind{
			domain.EventOKREntered, domain.EventOKRPrioritySet,
			domain.EventOKREdited, domain.EventOKRClosed, domain.EventOKRReopened, domain.EventOKRMoved, domain.EventDossierMoved,
			domain.EventDossierCreated, domain.EventDependencyChanged,
			domain.EventDossierStateChanged, domain.EventDossierWaitingChanged,
		}})
		if err != nil {
			return domain.Evidence{}, err
		}
		evidence := domain.EmptyEvidence()
		for _, row := range rows {
			evidence.EventIDs = append(evidence.EventIDs, row.EventID)
		}
		return evidence, nil
	})
}

// dossierCostCap bounds how many per-dossier cost rows the Efficiency read contract keeps on the
// wire (SPEC §13.1): the summary tiles and metric tables are the first screen, so once the
// window's attributable dossiers exceed this, only the costliest are kept and DossierCostsTotal
// says so (K7). A dropped dossier's own cost stays available from its own detail view.
const dossierCostCap = 200

// capDossierCosts keeps the costliest rows first and bounds the list, independent of how many
// dossiers the window actually attributes cost to.
func capDossierCosts(view *domain.EfficiencyView) {
	view.DossierCostsTotal = domain.ListCount{Total: len(view.DossierCosts)}
	if len(view.DossierCosts) <= dossierCostCap {
		return
	}
	rows := slices.Clone(view.DossierCosts)
	slices.SortFunc(rows, func(a, b domain.DossierCostRow) int {
		av, bv := costValue(a.CostUSD), costValue(b.CostUSD)
		if av != bv {
			if av > bv {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.DossierID, b.DossierID)
	})
	view.DossierCostsTotal.HasMore = true
	view.DossierCosts = rows[:dossierCostCap]
}

func costValue(r domain.Reading[float64]) float64 {
	if r.Value == nil {
		return -1
	}
	return *r.Value
}

// activeRuns keeps runs that have a lease and have yet to end.
func activeRuns(runs []domain.Run) []domain.Run {
	active := []domain.Run{}
	for _, run := range runs {
		if run.EndedAt == nil && run.LeaseEpoch > 0 {
			active = append(active, run)
		}
	}
	return active
}

// describeRuns names each run's item by handle and Board title and its pipeline stage (K4); a run without a
// dossier carries none of them.
func describeRuns(runs []domain.Run, dag []domain.DAGNode) []domain.ActiveRun {
	titles := dagTitles(dag)
	handles := make(map[domain.ID]string, len(dag))
	for _, n := range dag {
		handles[n.DossierID] = n.Handle
	}
	out := make([]domain.ActiveRun, 0, len(runs))
	for _, run := range runs {
		row := domain.ActiveRun{Run: run, Stage: runStage(run.Role)}
		if run.DossierID != nil {
			row.Handle, row.Title = handles[*run.DossierID], titles[*run.DossierID]
		}
		out = append(out, row)
	}
	return out
}

// CapabilityWaitPrefix precedes the required capabilities that no live node offers.
const CapabilityWaitPrefix = "no node offers the capability "

// NoModelWait is the wait while no pool of a live node names a model.
const NoModelWait = "no node offers a model"

// markCapabilityWaits names the missing capabilities or models on each item that found no node. The
// recorded reason can predate the nodes of today, so it is only the hint to look.
func markCapabilityWaits(ctx context.Context, r store.Reader, waits []domain.DossierWait, byDossier map[domain.ID]domain.Dossier) error {
	var offered map[string]bool
	var noModel bool
	for i, w := range waits {
		if w.WaitingOn != domain.WaitNode || w.Detail == nil ||
			w.Detail.Token != string(dispatch.RejectCapabilities) && w.Detail.Token != string(dispatch.RejectNoPool) &&
				!strings.HasPrefix(w.Detail.Token, string(dispatch.RejectModelTier)) {
			continue
		}
		if offered == nil {
			var err error
			if offered, err = offeredCapabilities(ctx, r); err != nil {
				return err
			}
			if noModel, err = poolsWithoutModels(ctx, r); err != nil {
				return err
			}
		}
		entries, err := domain.RoutingEntries(byDossier[w.DossierID].RequiredCapabilities)
		if err != nil {
			return err
		}
		var missing []string
		for _, e := range entries {
			if e.Plain() && !offered[e.Runtime] {
				missing = append(missing, e.Runtime)
			}
		}
		if len(missing) > 0 {
			waits[i].Detail = &domain.WaitDetail{Token: CapabilityWaitPrefix + strings.Join(missing, ", ")}
		} else if noModel {
			waits[i].Detail = &domain.WaitDetail{Token: NoModelWait}
		}
	}
	return nil
}

// poolsWithoutModels reports that live nodes have pools and none of them names a model.
func poolsWithoutModels(ctx context.Context, r store.Reader) (bool, error) {
	nodes, pools, err := dispatch.RegisteredFleet(ctx, r, nil)
	if err != nil {
		return false, err
	}
	live := make(map[domain.ID]bool, len(nodes))
	for _, node := range nodes {
		live[node.ID] = node.LostAt == nil
	}
	found := false
	for _, p := range pools {
		if p.Unavailable != "" || !live[p.NodeID] {
			continue
		}
		if len(p.Models) > 0 {
			return false, nil
		}
		found = true
	}
	return found, nil
}

// offeredCapabilities holds what satisfies a plain routing entry (SPEC §4.3): a capability of a
// live node, or the name of a runtime of the fleet.
func offeredCapabilities(ctx context.Context, r store.Reader) (map[string]bool, error) {
	nodes, pools, err := dispatch.RegisteredFleet(ctx, r, nil)
	if err != nil {
		return nil, err
	}
	offered := make(map[string]bool)
	for _, n := range nodes {
		names := n.Runtimes
		if n.LostAt == nil {
			names = slices.Concat(names, n.Capabilities)
		}
		for _, name := range names {
			offered[name] = true
		}
	}
	for _, p := range pools {
		offered[p.Runtime] = true
	}
	return offered, nil
}
