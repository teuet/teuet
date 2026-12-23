package kernel

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/broker"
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
		a, err := r.Ask(ctx, id)
		if err != nil {
			return domain.Ask{}, err
		}
		asks := []domain.Ask{a}
		err = routeAsks(ctx, r, asks, utc(s.clock.Now()))
		return asks[0], err
	})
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
	return read(ctx, s.viewDB(), func(r store.Reader) ([]domain.AuditRow, error) { return r.Audit(ctx, filter) })
}

// NotifierStatus reports the secondary push channel's configuration and recent health exactly as
// recorded: s.cfg.Notifier is L0's own wiring (never a secret in the ledger, SPEC §1.3 K5), and
// consecutive failures replay the same inbox.push_requested/pushed/push_failed audit trail
// flushNotifications already writes, so there is no separate notifier-health row to keep in sync.
func (s *service) NotifierStatus(ctx context.Context) (domain.NotifierStatus, error) {
	rows, err := read(ctx, s.viewDB(), func(r store.Reader) ([]domain.AuditRow, error) {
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

func (s *service) Outbox(ctx context.Context, after int64, limit int) ([]domain.OutboxRow, error) {
	if after < 0 || limit <= 0 {
		return nil, invalid("outbox needs a nonnegative cursor and positive limit")
	}
	return read(ctx, s.db, func(r store.Reader) ([]domain.OutboxRow, error) { return r.Outbox(ctx, after, limit) })
}

func (s *service) DossierView(ctx context.Context, id domain.ID) (domain.DossierView, error) {
	if !hasText(string(id)) {
		return domain.DossierView{}, invalid("dossier view requires a dossier ID")
	}
	return read(ctx, s.viewDB(), func(r store.Reader) (domain.DossierView, error) {
		asOf := utc(s.clock.Now())
		d, err := r.Dossier(ctx, id)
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
		asks, err := r.Asks(ctx, &d.ID)
		if err != nil {
			return domain.DossierView{}, err
		}
		asks = append([]domain.Ask{}, asks...)
		if err := routeAsks(ctx, r, asks, asOf); err != nil {
			return domain.DossierView{}, err
		}
		for i := range asks {
			asks[i].DossierIDs = append([]domain.ID{}, asks[i].DossierIDs...)
			asks[i].Options = append([]string{}, asks[i].Options...)
		}
		conflicts, err := r.Conflicts(ctx, &d.ID)
		if err != nil {
			return domain.DossierView{}, err
		}
		steers, err := r.Steers(ctx, d.ID)
		if err != nil {
			return domain.DossierView{}, err
		}
		liveMessages := []domain.Steer{}
		for _, s := range steers {
			if s.Live {
				liveMessages = append(liveMessages, s)
			}
		}
		sideEffects, err := r.SideEffects(ctx, &d.ID)
		if err != nil {
			return domain.DossierView{}, err
		}
		rows, err := r.Audit(ctx, store.AuditFilter{DossierID: &d.ID})
		if err != nil {
			return domain.DossierView{}, err
		}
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
		if d.Delivery != nil {
			addHash(d.Delivery.ArtifactSHA256)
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
				if change.Field == domain.ReceiptErrorMessageField {
					if err := json.Unmarshal(change.After, &runs[i].ErrorMessage); err != nil {
						return domain.DossierView{}, err
					}
					break
				}
			}
		}
		evidence.ArtifactHashes = append([]domain.Hash{}, hashes...)

		findings := []domain.AuditFinding{}
		if s.cfg.Audit != nil {
			rows, err := r.AuditFindings(ctx, &d.ID)
			if err != nil {
				return domain.DossierView{}, err
			}
			findings = append(findings, rows...)
			normalizeFindingEvidence(findings)
		}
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
			effects, err := r.SideEffects(ctx, &gd.ID)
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
		claims, err := r.PathClaims(ctx, nil)
		if err != nil {
			return domain.DossierView{}, err
		}
		// runHolds needs every item's runs to tell whether a claim it finds is held by
		// another active leased merge run (SPEC §4.9).
		allRuns, err := r.Runs(ctx, nil)
		if err != nil {
			return domain.DossierView{}, err
		}
		holds, err := runHolds(ctx, r, map[domain.ID]domain.Dossier{d.ID: d}, allRuns, claims, asOf)
		if err != nil {
			return domain.DossierView{}, err
		}
		var wait *domain.DossierWait
		if waits := dossierWaits(group, rows, asks, groupEffects, holds); len(waits) > 0 && waits[0].DossierID == d.ID {
			if err := markVendorWaits(ctx, r, waits[:1], map[domain.ID]domain.Dossier{d.ID: d}, allRuns, asOf); err != nil {
				return domain.DossierView{}, err
			}
			if err := markCapabilityWaits(ctx, r, waits[:1], map[domain.ID]domain.Dossier{d.ID: d}); err != nil {
				return domain.DossierView{}, err
			}
			wait = &waits[0]
		}
		if wait != nil {
			if err := markCapacityWait(ctx, r, wait, d, runs, asOf); err != nil {
				return domain.DossierView{}, err
			}
		}
		if wait != nil {
			if err := markNoAsker(ctx, r, wait, sideEffects); err != nil {
				return domain.DossierView{}, err
			}
		}
		folded, foldedRuns, err := foldedAttempts(ctx, r, d.ID)
		if err != nil {
			return domain.DossierView{}, err
		}
		attempts := append(folded, slices.Clone(d.Attempts)...)
		change, err := deriveDossierChange(d, attempts, artifacts, links, rows)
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
		return domain.DossierView{
			Comments:        comments,
			ContractVersion: domain.ReadContractVersion,
			AsOf:            asOf,
			Dossier:         d,
			NoTarget:        len(d.RepoTargets) == 0,
			Repositories:    publications,
			Operation:       operationStatus(d, sideEffects, asks),
			Outcome:         itemOutcome(d, sideEffects),
			MergeName:       d.MergeName(),
			Wait:            wait,
			IntentHistory:   history,
			Moves:           moves,
			Attempts:        domain.NonNilSlice(attempts),
			Deliveries:      tally.Deliveries,
			GoalRevisions:   tally.GoalRevisions,
			Runs:            domain.NonNilSlice(runs),
			FoldedRuns:      foldedRuns,
			Artifacts:       artifacts,
			ArtifactLinks:   domain.NonNilSlice(links),
			ProbeResults:    domain.NonNilSlice(probes),
			CurrentProbes:   domain.NonNilSlice(current),
			ProbeCommits:    probeCommits(rows),
			Verdicts:        domain.NonNilSlice(verdicts),
			Risk:            domain.DeriveRisk(d, hasIrreversibleEffect(sideEffects)),
			SideEffects:     domain.NonNilSlice(sideEffects),
			Decisions:       decisions,
			Asks:            asks,
			Conflicts:       domain.NonNilSlice(conflicts),
			LiveMessages:    liveMessages,
			Findings:        findings,
			Cost:            dossierCostReading(runs, asOf),
			Change:          change,
			Evidence:        evidence,
			StageArtifacts:  stageArtifacts,
		}, nil
	})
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
	attempts []domain.Attempt,
	artifacts []domain.Artifact,
	links []domain.ArtifactLink,
	rows []domain.AuditRow,
) (*domain.ChangeSummary, error) {
	if dispatch.DeliveredOutside(rows) {
		// The summary, files and patch on record describe the worker's delivery, not this one.
		return &domain.ChangeSummary{Closeout: &domain.ApproachCloseout{Changed: ChangedOutside}}, nil
	}
	var closeout *domain.ApproachCloseout
	for _, a := range slices.Backward(attempts) {
		if a.IntentRev != d.Intent.Rev {
			continue
		}
		if trimmed := a.Approach; trimmed != "" && trimmed != domain.AttemptApproachNotReported {
			closeout = domain.ParseApproachCloseout(trimmed)
			break
		}
	}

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
		if row.Kind != domain.EventIntentRevised {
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

func dossierCostReading(runs []domain.Run, asOf time.Time) domain.Reading[float64] {
	for _, run := range runs {
		if run.ShadowProposalID == nil && run.EndedAt != nil && run.Cost == nil {
			return domain.Unavailable[float64]("run_cost_unavailable", asOf)
		}
	}
	total, basis := accountedCost(runs)
	return domain.Reading[float64]{Value: &total, Freshness: &asOf, Basis: &basis}
}

type localInboxReader struct{ store.Reader }

func (r localInboxReader) Alerts(ctx context.Context, state *domain.AlertState) ([]domain.Alert, error) {
	alerts, err := r.Reader.Alerts(ctx, state)
	return slices.DeleteFunc(alerts, func(a domain.Alert) bool { return a.Kind != domain.AlertOverdue }), err
}

func (localInboxReader) AuditFindings(context.Context, *domain.ID) ([]domain.AuditFinding, error) {
	return nil, nil
}

func (s *service) Now(ctx context.Context) (domain.NowView, error) {
	return s.nowView(ctx, false)
}

func (s *service) NowAll(ctx context.Context) (domain.NowView, error) {
	return s.nowView(ctx, true)
}

func (s *service) nowView(ctx context.Context, all bool) (domain.NowView, error) {
	return read(ctx, s.viewDB(), func(r store.Reader) (domain.NowView, error) {
		asOf := utc(s.clock.Now())
		dossiers, err := r.Dossiers(ctx)
		if err != nil {
			return domain.NowView{}, err
		}
		runs, err := r.Runs(ctx, nil)
		if err != nil {
			return domain.NowView{}, err
		}
		open := domain.UnclaimedOpen
		items, err := r.Unclaimed(ctx, &open)
		if err != nil {
			return domain.NowView{}, err
		}
		observations, err := r.Observations(ctx, nil)
		if err != nil {
			return domain.NowView{}, err
		}
		repos, err := r.Repositories(ctx)
		if err != nil {
			return domain.NowView{}, err
		}
		asks, err := r.Asks(ctx, nil)
		if err != nil {
			return domain.NowView{}, err
		}
		rows, err := r.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{
			domain.EventDossierCreated, domain.EventDossierStateChanged, domain.EventDossierWaitingChanged,
			domain.EventDossierAutoParked, domain.EventDossierSteered, domain.EventDependencyChanged, domain.EventDossierFirstSet, domain.EventIntentRevised,
			domain.EventObservationRecorded, domain.EventUnclaimedDetected, domain.EventRunCompleted,
		}})
		if err != nil {
			return domain.NowView{}, err
		}

		goals, err := loadGoals(ctx, r, dossiers, nil, asOf)
		if err != nil {
			return domain.NowView{}, err
		}
		active := describeRuns(activeRuns(runs), goals.DAG)
		sideEffects, err := r.SideEffects(ctx, nil)
		if err != nil {
			return domain.NowView{}, err
		}
		unclaimed := unclaimedItems(items, observations, repos, rows, metrics.DeliveredCommits(sideEffects, rows), asOf)
		status := make([]domain.RepositoryStatus, 0, len(repos))
		for _, repo := range repos {
			status = append(status, repo.ScanStatus(asOf, s.cfg.ScanInterval))
		}
		claims, err := r.PathClaims(ctx, nil)
		if err != nil {
			return domain.NowView{}, err
		}
		byDossier := indexDossiers(dossiers)
		holds, err := runHolds(ctx, r, byDossier, runs, claims, asOf)
		if err != nil {
			return domain.NowView{}, err
		}

		waits := dossierWaits(dossiers, rows, asks, sideEffects, holds)
		if err := markVendorWaits(ctx, r, waits, byDossier, runs, asOf); err != nil {
			return domain.NowView{}, err
		}
		if err := markCapabilityWaits(ctx, r, waits, byDossier); err != nil {
			return domain.NowView{}, err
		}

		view := domain.NowView{
			ContractVersion: domain.ReadContractVersion,
			AsOf:            asOf,
			Deadlines:       dueEntries(goals),
			Waiting:         domain.Measured(waits, asOf),
			ActiveRuns:      domain.Measured(active, asOf),
			Unclaimed:       domain.Measured(unclaimed, asOf),
			Repositories:    domain.Measured(status, asOf),
			DetectorAlerts:  domain.Unavailable[int]("phase_2_detector_catalog", asOf),
		}

		inboxReader := r
		if s.cfg.Audit != nil {
			open := domain.AlertOpen
			alerts, err := r.Alerts(ctx, &open)
			if err != nil {
				return domain.NowView{}, err
			}
			view.DetectorAlerts = domain.Measured(audit.CountDetectorAlerts(alerts), asOf)
		} else if !s.fleetMode() {
			inboxReader = localInboxReader{r}
		}
		if err := routeAsks(ctx, r, asks, asOf); err != nil {
			return domain.NowView{}, err
		}
		for _, a := range asks {
			if a.SupervisorSince != nil {
				view.SupervisorAsks = append(view.SupervisorAsks, a)
			}
		}
		groups, err := s.inboxRouter().Aggregate(ctx, ownerInboxReader{inboxReader, asks}, asOf)
		if err != nil {
			return domain.NowView{}, err
		}
		groups = append([]domain.InboxGroup{}, groups...)
		for i := range groups {
			groups[i].Findings = slices.Clone(groups[i].Findings)
			normalizeFindingEvidence(groups[i].Findings)
			for _, id := range groups[i].DossierIDs {
				if d, ok := byDossier[id]; ok && d.Handle.Handle != "" {
					groups[i].DossierHandles = append(groups[i].DossierHandles, d.Handle.Handle)
				}
			}
		}
		view.Inbox = domain.Measured(groups, asOf)

		if err := s.loadCapacity(ctx, r, &view, runs, asOf, all); err != nil {
			return view, err
		}
		if pools := view.Pools.Value; pools != nil && len(*pools) > 0 {
			view.PoolProfiles = poolProfileHeadlines(*pools, runs, byDossier, asOf)
		}
		view.Coverage = coverageGaps(view)
		return view, nil
	})
}

func (s *service) loadCapacity(ctx context.Context, r store.Reader, view *domain.NowView, runs []domain.Run, asOf time.Time, all bool) error {
	if !s.fleetMode() {
		budget := domain.Unavailable[float64]("no cap", asOf)
		capped := false
		if executor := s.cfg.LocalExecutor; validExecutor(executor) {
			used, basis := accountedCost(runs)
			budget = domain.Measured(max(0, executor.CostCap-used), asOf)
			budget.Basis = &basis
			capped = true
		}
		view.Nodes = domain.Unavailable[[]domain.NodeStatus]("node heartbeat feed is not available yet", asOf)
		view.Pools = domain.Unavailable[[]domain.PoolSnapshot]("provider pool feed is not available yet", asOf)
		view.NodeHealth = domain.Unavailable[int]("node heartbeat feed is not available yet", asOf)
		view.Quota = domain.Unavailable[float64]("provider quota feed is not available yet", asOf)
		view.Budget = budget
		view.BudgetCapped = capped
		return nil
	}

	retired, err := retiredNodes(ctx, r)
	if err != nil {
		return err
	}
	nodeStatuses, nodeHealth, err := readNodeHealth(ctx, r, asOf, retired, all)
	if err != nil {
		return err
	}
	s.attachRunLimits(nodeStatuses)
	view.Nodes = domain.Measured(nodeStatuses, asOf)
	view.NodeHealth = nodeHealth
	view.TargetVersion = s.targetVersion()

	pools, err := r.Pools(ctx, nil)
	if err != nil {
		return err
	}
	if s.cfg.Broker != nil {
		pools = s.cfg.Broker.Snapshot(pools, asOf)
	}
	pools = append([]domain.PoolSnapshot{}, pools...)
	for i := range pools {
		p := &pools[i]
		p.Models = append([]string{}, p.Models...)
		p.ModelCapabilities = domain.CloneModelCapabilities(p.ModelCapabilities)
		p.AllowedRepos = append([]domain.ID{}, p.AllowedRepos...)
		completePoolReading(&p.RemainingUnits, asOf, "remaining pool units unavailable")
		completePoolReading(&p.RemainingFraction, asOf, "remaining pool quota fraction unavailable")
	}
	activePools := activeNodePools(pools, retired)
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

func completePoolReading[T any](reading *domain.Reading[T], asOf time.Time, reason string) {
	if reading.Freshness == nil {
		reading.Freshness = &asOf
	}
	if reading.Value == nil && reading.Unavailable == "" {
		reading.Unavailable = reason
	}
}

func buildNodeHealth(nodes []domain.Node, hbs []domain.NodeHeartbeat, asOf time.Time, retired map[domain.ID]*time.Time, all bool) ([]domain.NodeStatus, domain.Reading[int]) {
	hbByNode := make(map[domain.ID]domain.NodeHeartbeat, len(hbs))
	for _, hb := range hbs {
		hbByNode[hb.NodeID] = hb
	}
	statuses := make([]domain.NodeStatus, 0, len(nodes))
	healthyCount := 0
	anyHeartbeat := false
	for _, n := range nodes {
		retiredAt := retired[n.ID]
		if retiredAt != nil && !all {
			continue
		}
		hb, hasHB := hbByNode[n.ID]
		lastHB := domain.Unavailable[time.Time]("no_heartbeat_recorded", asOf)
		healthy := false
		if hasHB {
			anyHeartbeat = anyHeartbeat || retiredAt == nil
			// A heartbeat older than the lease TTL (SPEC Appendix A: heartbeat 30s / lease TTL 120s)
			// is a stale observation, not a current one, even though it is still "measured" (SPEC §1.3 K7).
			lastHB = domain.MeasuredAt(hb.LastSeenAt, hb.LastSeenAt, asOf, dispatch.LeaseTTL)
			notLost := n.LostAt == nil || hb.LastSeenAt.After(*n.LostAt)
			if retiredAt == nil && notLost && asOf.Sub(hb.LastSeenAt) < dispatch.LeaseTTL {
				healthy = true
				healthyCount++
			}
		}
		statuses = append(statuses, domain.NodeStatus{
			ID:            n.ID,
			Owner:         n.Owner,
			AcceptFrom:    append([]domain.ID{}, n.AcceptFrom...),
			Repos:         append([]domain.ID{}, n.Repos...),
			Runtimes:      append([]string{}, n.Runtimes...),
			Capabilities:  append([]string{}, n.Capabilities...),
			QuotaSharing:  n.QuotaSharing,
			RegisteredAt:  n.RegisteredAt,
			LostAt:        n.LostAt,
			RetiredAt:     retiredAt,
			LastHeartbeat: lastHB,
			Healthy:       healthy,
			Instance:      hb.Instance,
			Build:         hb.Build,
			Version:       hb.Version,
			UpgradePolicy: hb.UpgradePolicy,
		})
	}
	if !anyHeartbeat {
		return statuses, domain.Unavailable[int]("no_node_heartbeats", asOf)
	}
	return statuses, domain.Measured(healthyCount, asOf)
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
	if executor := s.cfg.LocalExecutor; validExecutor(executor) {
		used, basis := accountedCost(runs)
		budget := domain.Measured(max(0, executor.CostCap-used), asOf)
		budget.Basis = &basis
		return budget, true, nil
	}
	return domain.Unavailable[float64]("no cap", asOf), false, nil
}

func unclaimedItems(items []domain.UnclaimedWork, observations []domain.Observation, repos []domain.Repository, rows []domain.AuditRow, delivered func(domain.Observation) bool, asOf time.Time) []domain.UnclaimedItem {
	obsByID := make(map[domain.ID]domain.Observation, len(observations))
	for _, obs := range observations {
		obsByID[obs.ID] = obs
	}
	repoTips := make(map[domain.ID][]domain.GitTip, len(repos))
	for _, repo := range repos {
		repoTips[repo.ID] = repo.RefTips
	}
	unclaimedEvents := make(map[domain.ID][]domain.ID)
	obsEvents := make(map[domain.ID][]domain.ID)
	for _, ev := range rows {
		switch ev.EntityKind {
		case domain.EntityUnclaimed:
			if ev.Kind == domain.EventUnclaimedDetected {
				unclaimedEvents[ev.EntityID] = append(unclaimedEvents[ev.EntityID], ev.EventID)
			}
		case domain.EntityObservation:
			if ev.Kind == domain.EventObservationRecorded {
				obsEvents[ev.EntityID] = append(obsEvents[ev.EntityID], ev.EventID)
			}
		}
	}

	out := []domain.UnclaimedItem{}
	for _, item := range items {
		if !asOf.Before(item.ExpiresAt) || delivered(obsByID[item.ObservationID]) {
			continue
		}
		evidence := domain.EmptyEvidence()
		evidence.EventIDs = append(evidence.EventIDs, obsEvents[item.ObservationID]...)
		evidence.EventIDs = append(evidence.EventIDs, unclaimedEvents[item.ID]...)
		evidence.EventIDs = domain.OrderedIDs(evidence.EventIDs)
		entry := domain.UnclaimedItem{
			ID:            item.ID,
			ObservationID: item.ObservationID,
			State:         item.State,
			ExpiresAt:     item.ExpiresAt,
			Evidence:      evidence,
		}
		if obs, ok := obsByID[item.ObservationID]; ok {
			ref := obs.Ref
			if ref == "" && obs.GitOID != "" {
				ref = domain.TipRefForOID(repoTips[obs.RepoID], obs.GitOID)
			}
			entry.RepoID = obs.RepoID
			entry.Ref = ref
			entry.GitOID = obs.GitOID
			entry.ShortOID = domain.ShortGitOID(obs.GitOID)
			entry.ArtifactSHA256 = obs.ArtifactSHA256
			entry.ObservedAt = obs.ObservedAt
			if obs.ArtifactSHA256 != "" {
				entry.Evidence.ArtifactHashes = []domain.Hash{obs.ArtifactSHA256}
			}
		}
		out = append(out, entry)
	}
	return out
}

// acceptanceReview is the wait of a delivered item that nothing more specific holds.
const acceptanceReview = "acceptance_review"

// ApprovalWait is the reason of a delivered item that no required check can confirm (SPEC §3.2 T4).
const ApprovalWait = "no required check: a person has to approve or reject the delivery"

// openDependency names a dependency that holds d in its state, a cancelled one first.
func openDependency(d domain.Dossier, states map[domain.ID]domain.DossierState) *domain.WaitDetail {
	var open *domain.WaitDetail
	for _, id := range d.Holding() {
		switch st, ok := states[id]; {
		case st == domain.DossierCancelled:
			return &domain.WaitDetail{Ref: id, Token: string(st)}
		case ok && st != domain.DossierConfirmed && open == nil:
			open = &domain.WaitDetail{Ref: id, Token: string(st)}
		}
	}
	return open
}

// waitDetail uses only facts already loaded by the query.
func waitDetail(d domain.Dossier, asks []domain.Ask, states map[domain.ID]domain.DossierState, reason, held string, legacyTimedPark bool) (domain.WaitingOn, *domain.WaitDetail) {
	kind := d.WaitingOn
	if held != "" {
		return kind, &domain.WaitDetail{Token: "held: predicate " + held + " unmet", HeldPredicate: held}
	}
	if d.State == domain.DossierDelivered && kind == domain.WaitNone {
		return kind, &domain.WaitDetail{Token: acceptanceReview}
	}
	if kind == domain.WaitHuman || legacyTimedPark {
		if a := blockingAsk(asks, d.ID); a != nil {
			return domain.WaitHuman, &domain.WaitDetail{Ref: a.ID, Token: string(a.Kind)}
		}
		if kind == domain.WaitHuman && (d.State == domain.DossierDelivered || (d.State == domain.DossierParked && d.Delivery != nil)) {
			if !slices.ContainsFunc(d.Intent.Acceptance, func(check domain.Check) bool { return check.Required }) {
				return kind, &domain.WaitDetail{Token: ApprovalWait}
			}
			return kind, &domain.WaitDetail{Token: "human_decision"}
		}
	}
	if kind == domain.WaitDeps || legacyTimedPark {
		if open := openDependency(d, states); open != nil {
			return domain.WaitDeps, open
		}
	}
	if kind != domain.WaitHuman && kind != domain.WaitDeps && !legacyTimedPark && reason != "" {
		return kind, &domain.WaitDetail{Token: reason}
	}
	return kind, nil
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

// runHolds names, for each item with a queued run that is held although the item is ready, what
// holds it: another merge in the same repository (SPEC §4.9) or a limit (§7.3). It reuses the
// functions Pull applies, so the explanation cannot drift (§1.3 K7).
func runHolds(ctx context.Context, r store.Reader, byDossier map[domain.ID]domain.Dossier, runs []domain.Run, claims []domain.PathClaim, now time.Time) (map[domain.ID]*domain.WaitDetail, error) {
	out := make(map[domain.ID]*domain.WaitDetail)
	reached, err := dispatch.ReachedLimits(ctx, r, runs)
	if err != nil {
		return nil, err
	}
	var nodes []domain.Node
	var pools []domain.PoolSnapshot
	if len(reached) > 0 {
		if nodes, err = r.Nodes(ctx); err != nil {
			return nil, err
		}
		if pools, err = r.Pools(ctx, nil); err != nil {
			return nil, err
		}
	}
	for _, run := range runs {
		if run.DossierID == nil || run.EndedAt != nil || run.LeaseEpoch != 0 {
			continue
		}
		d, ok := byDossier[*run.DossierID]
		if !ok || out[d.ID] != nil || d.WaitingOn == domain.WaitDeps {
			continue
		}
		if run.Role == domain.RunMerge {
			if hold := dispatch.ActiveRepoMerge(d, run.ID, claims, runs); hold != nil {
				out[d.ID] = &domain.WaitDetail{
					Ref:   hold.DossierID,
					Token: "merge_busy:" + string(hold.DossierID) + ":" + string(hold.RepoID),
				}
			}
		} else if d.WaitingOn == domain.WaitNone && run.ShadowProposalID == nil {
			limit, err := dispatch.LimitHold(ctx, r, reached, d, run, nodes, pools, now)
			if err != nil {
				return nil, err
			}
			if limit != nil {
				out[d.ID] = &domain.WaitDetail{Token: LimitWaitPrefix + string(limit.Scope) + ":" + strconv.Itoa(limit.Max)}
			}
		}
	}
	return out, nil
}

func dossierWaits(dossiers []domain.Dossier, rows []domain.AuditRow, asks []domain.Ask, sideEffects []domain.SideEffect, conflicts map[domain.ID]*domain.WaitDetail) []domain.DossierWait {
	states := make(map[domain.ID]domain.DossierState, len(dossiers))
	for _, d := range dossiers {
		states[d.ID] = d.State
	}
	byDossier := make(map[domain.ID][]domain.AuditRow)
	for _, ev := range rows {
		if ev.DossierID != nil && ev.DossierRev != nil {
			byDossier[*ev.DossierID] = append(byDossier[*ev.DossierID], ev)
		}
	}
	heldByDossier := heldPredicates(sideEffects)
	waits := []domain.DossierWait{}
	for _, d := range dossiers {
		held := heldByDossier[d.ID]
		conflict := conflicts[d.ID]
		if domain.TerminalState(d.State) || (held == "" && conflict == nil && d.WaitingOn == domain.WaitNone &&
			d.State != domain.DossierParked && d.State != domain.DossierDelivered) {
			continue
		}
		wait := domain.DossierWait{
			DossierID: d.ID, State: d.State, WaitingOn: d.WaitingOn, Since: d.CreatedAt, Evidence: domain.EmptyEvidence(),
		}
		if d.State == domain.DossierParked && d.ParkReason != nil {
			reason := *d.ParkReason
			if reason.ReactivateWhen != nil {
				at := *reason.ReactivateWhen
				reason.ReactivateWhen = &at
			}
			wait.ParkReason = &reason
		}
		reason := ""
		for _, ev := range byDossier[d.ID] {
			if slices.ContainsFunc(ev.Detail.Changes, func(change domain.FieldChange) bool { return change.Field == "waiting_on" }) {
				reason = ev.Detail.ReasonCode
			}
			if ev.Kind == domain.EventDossierCreated || slices.ContainsFunc(ev.Detail.Changes, func(change domain.FieldChange) bool {
				return change.Field == "waiting_on" || change.Field == "state"
			}) {
				wait.Since = ev.At
				wait.Evidence.EventIDs = []domain.ID{ev.EventID}
				wait.Evidence.ArtifactHashes = append([]domain.Hash{}, ev.Detail.ArtifactHashes...)
			}
		}
		outsideWait, outside := parkWait(d)
		if outside == nil {
			for _, id := range d.DependsOn {
				if _, known := states[id]; !known {
					outsideWait = domain.WaitExternal
					outside = &domain.WaitDetail{Ref: id, Token: "outside dependency"}
					break
				}
			}
		}
		if change := submittedChange(sideEffects, d.ID); change != nil && outside == nil && d.State == domain.DossierDelivered {
			outsideWait, outside = domain.WaitExternal, &domain.WaitDetail{Token: cmp.Or(change.ResultRef, string(change.OpID))}
		}
		// Timed parks written before the outside wait values could store none.
		legacyTimedPark := outsideWait == domain.WaitTime && d.WaitingOn == domain.WaitNone
		switch {
		case conflict != nil:
			wait.Detail = conflict
		case d.State != domain.DossierParked || d.WaitingOn != domain.WaitNone || held != "" || legacyTimedPark:
			wait.WaitingOn, wait.Detail = waitDetail(d, asks, states, reason, held, legacyTimedPark)
			if wait.Detail == nil {
				wait.DetailUnavailable = "wait_reason_not_recorded"
			}
		}
		if outside != nil {
			switch {
			case held != "" && (d.WaitingOn == outsideWait || d.WaitingOn == domain.WaitNone):
				wait.WaitingOn, wait.SecondaryDetail = domain.WaitHuman, outside
			case conflict == nil && (wait.WaitingOn == outsideWait || (wait.Detail == nil && (wait.WaitingOn == domain.WaitDeps ||
				(wait.WaitingOn == domain.WaitNone && d.State == domain.DossierParked)))):
				// Older rows can still have deps for a missing dependency or none for a timed park.
				wait.WaitingOn, wait.Detail, wait.DetailUnavailable = outsideWait, outside, ""
			default:
				wait.SecondaryDetail = outside
			}
		}
		if wait.SecondaryDetail == nil && wait.WaitingOn != domain.WaitDeps {
			wait.SecondaryDetail = openDependency(d, states)
		}
		if d.Delivery != nil && !slices.Contains(wait.Evidence.ArtifactHashes, d.Delivery.ArtifactSHA256) {
			wait.Evidence.ArtifactHashes = append(wait.Evidence.ArtifactHashes, d.Delivery.ArtifactSHA256)
		}
		waits = append(waits, wait)
	}
	return waits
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

// alignWindow truncates both bounds to the minute, so a caller whose "now" carries seconds or
// milliseconds (Insights' to=<now>, the team headline's at) asks for the same window -- and hits
// the same cache entry -- for every request inside that minute (live-budget requirement 5).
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
	window = alignWindow(window)
	key := effCacheKeyOf(window)
	cursor, err := s.latestCursor(ctx)
	if err != nil {
		return domain.EfficiencyView{}, err
	}
	now := s.clock.Now()
	s.effCacheMu.Lock()
	entry, ok := s.effCache[key]
	s.effCacheMu.Unlock()
	if ok {
		if entry.cursor == cursor {
			return entry.view, nil
		}
		if now.Sub(entry.computedAt) < effRecomputeInterval {
			stale := entry.view
			stale.Stale = true
			return stale, nil
		}
	}
	reporter := s.cfg.Metrics
	if reporter == nil || s.cfg.ReadDB != nil {
		reporter = metrics.New(s.viewDB(), s.clock, s.cfg.ScanInterval)
	}
	view, err := reporter.Efficiency(ctx, window)
	if err != nil {
		return domain.EfficiencyView{}, err
	}
	capDossierCosts(&view)
	if err := s.loadEfficiencyProfiles(ctx, &view); err != nil {
		return domain.EfficiencyView{}, err
	}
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

func (s *service) loadEfficiencyProfiles(ctx context.Context, view *domain.EfficiencyView) error {
	return s.viewDB().View(ctx, func(r store.Reader) error {
		runs, err := r.Runs(ctx, nil)
		if err != nil {
			return err
		}
		settled := make([]domain.Run, 0)
		for _, run := range runs {
			if modelNameOf(run.Model) != "" && run.EndedAt != nil && metrics.InWindow(*run.EndedAt, view.Window) {
				settled = append(settled, run)
			}
		}
		view.Profiles = []domain.ModelProfile{}
		if len(settled) == 0 {
			return nil
		}
		dossiers, err := r.Dossiers(ctx)
		if err != nil {
			return err
		}
		passes, err := metrics.WorkerFirstPass(ctx, r, runs, view.Window.To)
		if err != nil {
			return err
		}
		pools, err := r.Pools(ctx, nil)
		if err != nil {
			return err
		}
		samples := scorecardSamples(settled, indexDossiers(dossiers), passes)
		view.Profiles, view.ProfilesTotal = modelProfiles(samples, profileDeclaredCosts(pools), view.AsOf)
		return nil
	})
}

func indexDossiers(dossiers []domain.Dossier) map[domain.ID]domain.Dossier {
	byID := make(map[domain.ID]domain.Dossier, len(dossiers))
	for _, dossier := range dossiers {
		byID[dossier.ID] = dossier
	}
	return byID
}

func (s *service) latestCursor(ctx context.Context) (int64, error) {
	return read(ctx, s.viewDB(), func(r store.Reader) (int64, error) { return r.LatestCursor(ctx) })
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
	return read(ctx, s.viewDB(), func(r store.Reader) (domain.Evidence, error) {
		rows, err := r.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{
			domain.EventOKREntered, domain.EventOKRPrioritySet, domain.EventOKREmergencySet, domain.EventAliasSet,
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

// activeRuns keeps the runs that are executing now. Never-leased runs are queued, not running;
// the dispatch_stall alert reports them.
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

// queuedStage is an item's queued review or audit.
type queuedStage struct {
	dossier domain.ID
	role    domain.RunRole
}

// vendorWaits names the author's vendor for each queued review or audit of the given items that
// waits for another one.
func vendorWaits(ctx context.Context, r store.Reader, byDossier map[domain.ID]domain.Dossier, runs []domain.Run, now time.Time) (map[queuedStage]string, error) {
	var nodes []domain.Node
	var pools []domain.PoolSnapshot
	held := map[queuedStage]string{}
	for _, run := range runs {
		if run.Role != domain.RunReviewer && run.Role != domain.RunAuditor || run.SampleReview() ||
			run.LeaseEpoch != 0 || run.EndedAt != nil || run.ShadowProposalID != nil {
			continue
		}
		d, ok := byDossier[ptrID(run.DossierID)]
		if !ok || domain.TerminalState(d.State) || d.Intent.Rev != run.IntentRev {
			continue
		}
		if nodes == nil {
			var err error
			if nodes, err = r.Nodes(ctx); err != nil {
				return nil, err
			}
			if pools, err = r.Pools(ctx, nil); err != nil {
				return nil, err
			}
		}
		reason, err := dispatch.VendorWait(ctx, r, d, run, nodes, pools, runs, now)
		if err != nil {
			return nil, err
		}
		if reason != "" {
			held[queuedStage{d.ID, run.Role}] = strings.TrimPrefix(reason, dispatch.VendorWaitPrefix)
		}
	}
	return held, nil
}

// markVendorWaits names the vendor a queued review waits for on each delivered item that has no
// more specific wait. An audit does not hold its item, so its wait is not the item's.
func markVendorWaits(ctx context.Context, r store.Reader, waits []domain.DossierWait, byDossier map[domain.ID]domain.Dossier, runs []domain.Run, now time.Time) error {
	held, err := vendorWaits(ctx, r, byDossier, runs, now)
	if err != nil {
		return err
	}
	for i, w := range waits {
		vendor := held[queuedStage{w.DossierID, domain.RunReviewer}]
		if vendor != "" && w.Detail != nil && w.Detail.Token == acceptanceReview {
			waits[i].WaitingOn, waits[i].Detail = domain.WaitNode, &domain.WaitDetail{Token: dispatch.VendorWaitPrefix + vendor}
		}
	}
	return nil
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
	pools, err := r.Pools(ctx, nil)
	if err != nil {
		return false, err
	}
	found := false
	for _, p := range pools {
		node, err := r.Node(ctx, p.NodeID)
		if err != nil {
			return false, err
		}
		if p.Unavailable != "" || node.LostAt != nil {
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
	nodes, err := r.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	pools, err := r.Pools(ctx, nil)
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

// markCapacityWait words a wait on a queued run that waits for provider capacity as such a wait with its until-time, instead of an unexplained wait.
func markCapacityWait(ctx context.Context, r store.Reader, wait *domain.DossierWait, d domain.Dossier, runs []domain.Run, now time.Time) error {
	if wait.Detail != nil && wait.WaitingOn != domain.WaitQuota {
		return nil
	}
	pools, err := r.Pools(ctx, nil)
	if err != nil {
		return err
	}
	nodes, err := r.Nodes(ctx)
	if err != nil {
		return err
	}
	for _, run := range runs {
		if run.LeaseEpoch != 0 || run.EndedAt != nil {
			continue
		}
		until, err := dispatch.CapacityWait(ctx, r, &d, run, nodes, pools, now)
		if err != nil {
			return err
		}
		if !until.IsZero() {
			wait.Detail, wait.DetailUnavailable = &domain.WaitDetail{Token: broker.CapacityWaitText(until)}, ""
			return nil
		}
	}
	return nil
}
