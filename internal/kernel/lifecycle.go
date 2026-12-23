package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

func (s *service) CreateObservedDossier(ctx context.Context, tx store.Tx, actor domain.Principal, draft domain.DossierDraft, at time.Time) (domain.Dossier, error) {
	c := command{s: s, ctx: ctx, tx: tx, actor: actor, at: utc(at)}
	return c.createDossier(draft)
}

func (s *service) TryDeliverObserved(ctx context.Context, tx store.Tx, actor domain.Principal, link domain.ArtifactLink, at time.Time) error {
	c := command{s: s, ctx: ctx, tx: tx, actor: actor, at: utc(at)}
	if link.ObservationID == nil || link.RunID != nil {
		return invalid("observed delivery requires an observation link")
	}
	d, err := tx.Dossier(ctx, link.DossierID)
	if err != nil {
		return err
	}
	if link.IntentRev != d.Intent.Rev || domain.TerminalState(d.State) {
		return store.ErrConflict
	}
	d, err = c.deliverObserved(d, link)
	if err != nil {
		return err
	}
	return c.touch(d)
}

func (c command) deliverObserved(d domain.Dossier, link domain.ArtifactLink) (domain.Dossier, error) {
	if d.Bundled() || len(d.RepoTargets) != 1 {
		return d, nil
	}
	if d.Delivery != nil && d.Delivery.IntentRev == d.Intent.Rev && d.Delivery.ArtifactSHA256 == link.ArtifactSHA256 {
		return d, nil
	}
	ready, err := c.readyForDelivery(d)
	if err != nil {
		return domain.Dossier{}, err
	}
	if !ready {
		return c.refreshWait(d)
	}
	artifact, err := c.tx.Artifact(c.ctx, link.ArtifactSHA256)
	if err != nil {
		return domain.Dossier{}, err
	}
	if artifact.Type != domain.ArtifactCommit || validateArtifact(artifact) != nil {
		return domain.Dossier{}, invalid("observed delivery requires a scan-accepted commit")
	}
	if d.State == domain.DossierOpen {
		d, err = c.setState(d, domain.DossierRunning, "observed_work")
		if err != nil {
			return domain.Dossier{}, err
		}
	}
	d, err = c.deliver(d, link.ArtifactSHA256, "observed_commit", nil, link.ID, *link.ObservationID)
	if err != nil {
		return domain.Dossier{}, err
	}
	return c.reconcileDelivery(d, nil)
}

// deliver makes hash the delivery of d. A manifest that no receipt recorded comes as repos.
func (c command) deliver(d domain.Dossier, hash domain.Hash, reason string, repos []domain.RepositoryDelivery, refs ...domain.ID) (domain.Dossier, error) {
	if d.State != domain.DossierRunning && d.State != domain.DossierDelivered {
		return domain.Dossier{}, invalid("delivery requires running or delivered work")
	}
	if d.State == domain.DossierDelivered && d.Delivery != nil &&
		d.Delivery.IntentRev == d.Intent.Rev && d.Delivery.ArtifactSHA256 == hash {
		return d, nil
	}
	next := d
	next.State = domain.DossierDelivered
	next.Delivery = &domain.Delivery{ArtifactSHA256: hash, IntentRev: d.Intent.Rev, DeliveredAt: c.at}
	detail := domain.EventDetail{ReasonCode: reason, RelatedIDs: refs, ArtifactHashes: []domain.Hash{hash}}
	if len(repos) > 0 {
		raw, err := json.Marshal(repos)
		if err != nil {
			return domain.Dossier{}, err
		}
		detail.Changes = []domain.FieldChange{{Field: dispatch.RepoDeliveriesField, After: raw}}
	}
	next, err := c.save(d, next, domain.EventDossierStateChanged, detail)
	if err != nil {
		return domain.Dossier{}, err
	}
	return c.evaluateAcceptance(next, "")
}

func (c command) refreshWait(d domain.Dossier) (domain.Dossier, error) {
	return c.save(d, d, domain.EventDossierWaitingChanged, domain.EventDetail{})
}

func (c command) reconcile(d domain.Dossier, reactivated bool) (domain.Dossier, error) {
	ready, err := c.readyForDelivery(d)
	if err != nil {
		return domain.Dossier{}, err
	}
	if !ready {
		return c.refreshWait(d)
	}
	link, err := c.pendingObservation(d)
	if err != nil {
		return domain.Dossier{}, err
	}
	if link != nil {
		return c.deliverObserved(d, *link)
	}
	if reactivated && d.Delivery != nil && d.Delivery.IntentRev == d.Intent.Rev {
		decision, err := c.acceptance(d)
		if err != nil {
			return domain.Dossier{}, err
		}
		if !decision.failed {
			d, err = c.setState(d, domain.DossierRunning, "retained_delivery")
			if err != nil {
				return domain.Dossier{}, err
			}
			return c.deliver(d, d.Delivery.ArtifactSHA256, "retained_delivery", nil)
		}
		if decision.rejection != nil {
			// reactivate() already left d.State outside Delivered (it reset to Open before
			// calling reconcile), so evaluateAcceptance's own carry-the-reason step below never
			// runs: it only fires from a Delivered dossier. Without this, a reject recorded
			// while the dossier was parked would lose its reason text and hand the next worker
			// a bare "acceptance_failed" code instead of the reason for rejection.
			note := rejectReworkNote(*decision.rejection, d)
			if d.Approach != note {
				next := d
				next.Approach = note
				d, err = c.save(d, next, domain.EventDossierStateChanged, domain.EventDetail{
					ReasonCode: "acceptance_failed", RelatedIDs: []domain.ID{decision.rejection.ID},
					ArtifactHashes: []domain.Hash{d.Delivery.ArtifactSHA256},
				})
				if err != nil {
					return domain.Dossier{}, err
				}
			}
		}
	}
	d, err = c.refreshWait(d)
	if err != nil {
		return domain.Dossier{}, err
	}
	return c.evaluateAcceptance(d, "")
}

// Select a pending observation by link-event order. In particular, a dependency
// change or a sweep must not redeliver the same commit after T5.
func (c command) pendingObservation(d domain.Dossier) (*domain.ArtifactLink, error) {
	if d.Bundled() || len(d.RepoTargets) != 1 {
		return nil, nil // deliverObserved takes a commit for one repository only
	}
	links, err := c.tx.ArtifactLinks(c.ctx, d.ID)
	if err != nil {
		return nil, err
	}
	byID := make(map[domain.ID]domain.ArtifactLink)
	for _, link := range links {
		if link.ObservationID != nil && link.IntentRev == d.Intent.Rev {
			byID[link.ID] = link
		}
	}
	if len(byID) == 0 {
		return nil, nil
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{
		DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventArtifactLinked, domain.EventDossierStateChanged},
	})
	if err != nil {
		return nil, err
	}
	for i := len(rows) - 1; i >= 0; i-- {
		row := rows[i]
		if d.Delivery != nil && d.Delivery.IntentRev == d.Intent.Rev &&
			row.Kind == domain.EventDossierStateChanged && row.Detail.ReasonCode != "acceptance_failed" && slices.Contains(row.Detail.ArtifactHashes, d.Delivery.ArtifactSHA256) {
			break
		}
		if link, ok := byID[row.EntityID]; row.Kind == domain.EventArtifactLinked && ok {
			if d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev || d.Delivery.ArtifactSHA256 != link.ArtifactSHA256 {
				return &link, nil
			}
		}
	}
	return nil, nil
}

func (s *service) ApplySteer(ctx context.Context, actor domain.Principal, req steer.Request) (steer.Result, error) {
	if !canPlan(actor) {
		return steer.Result{}, ErrForbidden
	}
	if (req.OnBehalfOf != nil || req.SourceMsgID != "") &&
		(actor.Kind != domain.PrincipalL3 || req.OnBehalfOf == nil || !memberID(*req.OnBehalfOf) || !hasText(req.SourceMsgID)) {
		return steer.Result{}, ErrForbidden
	}
	token := req.ActionToken
	req.ActionToken = ""
	mark, err := actionMark(token, req)
	if err != nil {
		return steer.Result{}, err
	}
	req.Mark = mark
	return plannerWrite(ctx, s, actor, func(c command) (steer.Result, error) {
		if s.steering == nil {
			return steer.Result{}, invalid("steering is unavailable")
		}
		if prior, err := c.priorAction(mark); prior != nil || err != nil {
			if err != nil {
				return steer.Result{}, err
			}
			return c.replaySteer(*prior)
		}
		effects := steerEffects{command: c, resolution: req.ResolvesConflictID, now: req.Now}
		result, err := s.steering.Apply(ctx, c.tx, &effects, actor, req, c.at)
		if err == nil && result.Outcome == steer.RateLimited {
			err = c.askForConsolidatedIntent(req)
		}
		if err == nil && req.Scope != domain.SteerInfo && (result.Outcome == steer.Applied || result.Steer != nil && result.Steer.AppliedRev != nil) {
			result.EndedRuns, result.ContinuingRuns = effects.ended, effects.continuing
			result.OldRouting, result.NewRouting = effects.oldRouting, effects.newRouting
			result.RunNotice = "Listed continuing runs finish their current round. Use --now to end affected leased runs immediately."
		}
		return result, err
	})
}

func (c command) askForConsolidatedIntent(req steer.Request) error {
	d, err := c.tx.Dossier(c.ctx, req.DossierID)
	if err != nil {
		return err
	}
	addressee := c.actor.ID
	if req.OnBehalfOf != nil {
		addressee = *req.OnBehalfOf
	} else if c.actor.Kind == domain.PrincipalL3 {
		addressee, err = c.l3TokenOwner(d.Owner)
		if err != nil {
			return err
		}
	}
	key := domain.ConsolidateIntentAskPrefix + string(d.ID) + ":" + string(c.actor.ID)
	asks, err := c.tx.Asks(c.ctx, &d.ID)
	if err != nil {
		return err
	}
	for _, ask := range asks {
		if ask.RootCauseKey == key && ask.Addressee == addressee &&
			(ask.State == domain.AskOpen || ask.OpenedAt.After(c.at.Add(-steer.CorrectionWindow))) {
			return nil
		}
	}
	c.actor = l0
	_, err = c.openAsk(domain.Ask{
		Kind: domain.AskProductTradeoff, Addressee: addressee, DossierIDs: []domain.ID{d.ID},
		RootCauseKey: key, Question: "Consolidate the corrections into one intent revision and submit it after the steer rate limit clears.",
		Options: []string{"acknowledge"}, Deadline: c.at.Add(askDuration(domain.AskProductTradeoff)),
		TimeoutDefault: domain.TimeoutKeepWaiting, Tier: domain.InboxP1, State: domain.AskOpen, OpenedAt: c.at,
	})
	return err
}

type steerEffects struct {
	command
	resolution             *domain.ID
	now                    bool
	ended, continuing      []domain.ID
	oldRouting, newRouting *steer.Routing
}

func (c *steerEffects) ApplySteerEffect(_ context.Context, _ store.Tx, d domain.Dossier, event domain.Steer) (domain.Dossier, error) {
	if event.Scope == domain.SteerInfo {
		return c.apply(d, event)
	}
	before, err := c.tx.Runs(c.ctx, &d.ID)
	if err != nil {
		return domain.Dossier{}, err
	}
	saved, err := c.apply(d, event)
	if err != nil {
		return saved, err
	}
	if event.Scope == domain.SteerGoalAcceptance {
		old, next := steer.RoutingOf(d), steer.RoutingOf(saved)
		c.oldRouting, c.newRouting = &old, &next
	}
	for _, run := range before {
		if run.EndedAt != nil {
			continue
		}
		after, err := c.tx.Run(c.ctx, run.ID)
		if err != nil {
			return domain.Dossier{}, err
		}
		if after.EndedAt != nil {
			c.ended = append(c.ended, run.ID)
		} else if run.LeaseEpoch > 0 {
			c.continuing = append(c.continuing, run.ID)
		}
	}
	if saved.Intent.Rev != d.Intent.Rev && dispatch.WorkerStateReady(saved) && len(c.ended) > 0 && len(c.continuing) == 0 {
		for _, run := range before {
			if run.Role == domain.RunWorker && run.ShadowProposalID == nil && slices.Contains(c.ended, run.ID) {
				if _, err := c.tryEnqueue(saved, domain.RunWorker, nil, domain.RunFromSteer, nil); err != nil {
					return domain.Dossier{}, err
				}
				return c.tx.Dossier(c.ctx, d.ID)
			}
		}
	}
	return saved, nil
}

func (c steerEffects) apply(d domain.Dossier, event domain.Steer) (domain.Dossier, error) {
	if event.Scope == domain.SteerInfo {
		if err := c.touch(d); err != nil {
			return domain.Dossier{}, err
		}
		d.LastEventAt = later(d.LastEventAt, c.at)
		return d, nil
	}
	if domain.TerminalState(d.State) {
		return domain.Dossier{}, invalid("terminal dossier")
	}
	if event.BaseRev == nil || *event.BaseRev != d.Rev {
		return domain.Dossier{}, store.ErrConflict
	}
	detail := domain.EventDetail{RelatedIDs: []domain.ID{event.ID}, ReasonCode: string(event.Scope)}
	next := d
	switch event.Scope {
	case domain.SteerGoalAcceptance:
		var newTargets []domain.RepoTarget
		if event.Payload.RepoTargets != nil {
			newTargets = *event.Payload.RepoTargets
		}
		var newDeps []domain.ID
		if event.Payload.DependsOn != nil {
			newDeps = *event.Payload.DependsOn
		}
		if err := c.validateReferences(newTargets, newDeps); err != nil {
			return domain.Dossier{}, err
		}
		// Start with the current intent when the payload omits it.
		draft := d.Intent.IntentDraft
		if event.Payload.Intent != nil {
			draft = *event.Payload.Intent
			if draft.Title == "" {
				draft.Title = d.Intent.Title // a goal steer keeps the title the filer chose
			}
		}
		// A goal_acceptance steer may also replace the dossier's repository targets and path
		// claims in the same revision, so a scope correction never needs a new dossier (SPEC §2.1, §2.7).
		targets := d.RepoTargets
		if event.Payload.RepoTargets != nil {
			var err error
			if targets, err = c.repoTargets(newTargets, d); err != nil {
				return domain.Dossier{}, err
			}
		}
		intent, err := makeIntent(draft, d.Intent.Rev+1, targets)
		if err != nil {
			return domain.Dossier{}, err
		}
		next.MinModelTier = event.Payload.ModelTierAfter(d.MinModelTier)
		detail.Changes, err = fieldChange(detail.Changes, "min_model_tier", d.MinModelTier, next.MinModelTier)
		if err != nil {
			return domain.Dossier{}, err
		}
		if event.Payload.RequiredCapabilities != nil {
			if len(*event.Payload.RequiredCapabilities) == 0 {
				next.RequiredCapabilities = nil
			} else {
				next.RequiredCapabilities, err = orderedRouting(*event.Payload.RequiredCapabilities)
				if err != nil {
					return domain.Dossier{}, err
				}
			}
		}
		detail.Changes, err = fieldChange(detail.Changes, "required_capabilities", d.RequiredCapabilities, next.RequiredCapabilities)
		if err != nil {
			return domain.Dossier{}, err
		}
		if event.Payload.DependsOn != nil {
			if !slices.Equal(newDeps, d.DependsOn) {
				by := c.command
				by.actor = event.Author
				if event.OnBehalfOf != nil {
					by.actor = domain.Principal{ID: *event.OnBehalfOf, Kind: domain.PrincipalHuman}
				}
				if next.Order, err = by.setting(d.Order, d.KRID, domain.Setting{}); err != nil {
					return domain.Dossier{}, err
				}
			}
			next.DependsOn = newDeps
			next.MergeAfter = slices.DeleteFunc(slices.Clone(d.MergeAfter), func(id domain.ID) bool { return !slices.Contains(newDeps, id) })
			if len(newDeps) == 0 {
				next.Order = nil
			}
			if _, err := c.dependencyDepth(d.ID, next.DependsOn); err != nil {
				return domain.Dossier{}, err
			}
		}
		if len(detail.Changes) == 0 && intent.SHA256 == d.Intent.SHA256 &&
			domain.EqualRepoTargets(targets, d.RepoTargets) && slices.Equal(next.DependsOn, d.DependsOn) {
			return c.reaffirm(d, detail)
		}
		if steer.RoutingOnly(event) {
			return c.reroute(d, next, detail)
		}
		next.Intent = intent
		if intent.Goal != d.Intent.Goal {
			next.Approach = ""
		}
		next.RepoTargets = targets
		next.WaitingOn = domain.WaitNone
		// A goal_acceptance steer on a delivery that already merged, which does not add any
		// required check beyond what that merged commit already proved, cannot be proven by
		// reworking either: hold on WaitL3 with a finding instead of looping (SPEC §4.5). The new Intent still saves (the goal text may have changed usefully even
		// though its checks did not); only the state and wait differ from an ordinary rework.
		noNewTest := false
		if d.State == domain.DossierDelivered {
			merged, err := c.mergedDelivery(d)
			if err != nil {
				return domain.Dossier{}, err
			}
			if merged && fixForwardHasNoNewTest(d.Intent.Acceptance, intent.Acceptance) {
				noNewTest = true
			} else {
				next.State = domain.DossierRunning
			}
		}
		if err := c.revokeRunsWhere(d.ID, "intent_revised", func(run domain.Run) bool {
			return !c.now && run.LeaseEpoch > 0 && run.Role == domain.RunWorker && run.ShadowProposalID == nil
		}); err != nil {
			return domain.Dossier{}, err
		}
		if err := c.withdrawMergeAsks(d.ID); err != nil {
			return domain.Dossier{}, err
		}
		saved, err := c.save(d, next, domain.EventIntentRevised, detail)
		if err != nil {
			return domain.Dossier{}, err
		}
		if saved.State != domain.DossierParked {
			if err := c.closeHoldAsks(saved.ID, nil); err != nil {
				return domain.Dossier{}, err
			}
		}
		if noNewTest {
			return c.openFixForwardFinding(saved)
		}
		return saved, nil
	case domain.SteerApproach:
		if event.Payload.Approach == nil {
			return domain.Dossier{}, invalid("approach steer lacks approach")
		}
		next.Approach = *event.Payload.Approach
		switch {
		case len(event.Payload.Invalidates) > 0:
			stale := event.Payload.Invalidates
			runs, err := c.tx.Runs(c.ctx, &d.ID)
			if err != nil {
				return domain.Dossier{}, err
			}
			for _, id := range stale {
				if !slices.ContainsFunc(runs, func(run domain.Run) bool { return run.ID == id && run.EndedAt == nil }) {
					return domain.Dossier{}, invalid("steer invalidates a run that is not active on this dossier")
				}
			}
			if err := c.revokeRunsWhere(d.ID, "steer_invalidated", func(run domain.Run) bool { return !slices.Contains(stale, run.ID) }); err != nil {
				return domain.Dossier{}, err
			}
			detail.RelatedIDs = append(detail.RelatedIDs, stale...)
		case next.Approach == d.Approach && d.WaitingOn != domain.WaitL2:
			return c.reaffirm(d, detail)
		}
		var prior *domain.Run
		if len(event.Payload.Invalidates) == 0 {
			// No caller names the runs an approach correction makes stale (Invalidates is never
			// set from the CLI or portal), so without this the active worker run would keep
			// executing on the stale approach text until it ends on its own. Revoke it so the
			// correction reaches the very next lease brief, the same way a goal_acceptance steer
			// can revoke work on an intent revision.
			runs, err := c.tx.Runs(c.ctx, &d.ID)
			if err != nil {
				return domain.Dossier{}, err
			}
			prior = activeWorkerRun(runs, d.Intent.Rev)
			if err := c.revokeRunsWhere(d.ID, "approach_revised", func(run domain.Run) bool { return run.Role != domain.RunWorker }); err != nil {
				return domain.Dossier{}, err
			}
		}
		if d.WaitingOn == domain.WaitL2 {
			next.WaitingOn = domain.WaitNone
			if d.State == domain.DossierDelivered {
				next.State = domain.DossierRunning
			}
		}
		saved, err := c.save(d, next, domain.EventDossierSteered, detail)
		if err != nil {
			return domain.Dossier{}, err
		}
		if d.WaitingOn == domain.WaitL2 {
			saved, err = c.resolveWakeWithApproach(d, saved)
			if err != nil {
				return domain.Dossier{}, err
			}
		}
		if prior != nil || d.WaitingOn == domain.WaitL2 {
			return c.resumeWorkerWithApproach(saved, prior, domain.RunFromSteer)
		}
		return saved, nil
	case domain.SteerPriority:
		if event.Payload.Priority == nil || *event.Payload.Priority < 0 {
			return domain.Dossier{}, invalid("priority steer requires a nonnegative priority")
		}
		next.Priority = event.Payload.Priority
		if sameOptional(next.Priority, d.Priority) {
			return c.reaffirm(d, detail)
		}
	case domain.SteerPark:
		if event.Payload.Park == nil {
			return domain.Dossier{}, invalid("park reason required")
		}
		reason := *event.Payload.Park
		if reason.Kind != domain.ParkExternal {
			reason.Kind = domain.ParkSteer
		}
		return c.park(d, reason, detail)
	case domain.SteerReactivate:
		return c.reactivate(d, detail)
	case domain.SteerCancel:
		return c.cancel(d, detail)
	default:
		return domain.Dossier{}, invalid("unknown steer effect")
	}
	return c.save(d, next, domain.EventDossierSteered, detail)
}

func (c steerEffects) reroute(d, next domain.Dossier, detail domain.EventDetail) (domain.Dossier, error) {
	saved, err := c.save(d, next, domain.EventDossierSteered, detail)
	if err != nil || c.s.cfg.Dispatch == nil {
		return saved, err
	}
	pools, err := c.currentPools()
	if err != nil {
		return domain.Dossier{}, err
	}
	runs, err := c.tx.Runs(c.ctx, &d.ID)
	if err != nil {
		return domain.Dossier{}, err
	}
	forbidden := map[domain.ID]bool{}
	var replaced []domain.Run
	for _, run := range runs {
		if run.EndedAt != nil || run.LeaseEpoch > 0 && !c.now {
			continue
		}
		binding := run
		if run.LeaseEpoch == 0 && run.SessionID != "" && run.ResumeRunID != "" {
			binding, err = c.tx.Run(c.ctx, run.ResumeRunID)
			if err != nil {
				return domain.Dossier{}, err
			}
		}
		if binding.Runtime != "" || binding.ModelTier != nil {
			binding.LeaseEpoch = 1
		}
		if dispatch.RunForbidden(saved, binding, pools) {
			forbidden[run.ID] = true
			replaced = append(replaced, run)
		}
	}
	if err := c.revokeRunsWhere(d.ID, "routing_revised", func(run domain.Run) bool { return !forbidden[run.ID] }); err != nil {
		return domain.Dossier{}, err
	}
	for _, run := range replaced {
		if run.CommentReview() {
			batch, err := dispatch.ReviewComments(c.ctx, c.tx, run)
			if err != nil {
				return domain.Dossier{}, err
			}
			if err := c.enqueueCommentReview(saved, batch, &run.ID); err != nil {
				return domain.Dossier{}, err
			}
			continue
		}
		if _, err := c.enqueueRun(&saved, dispatch.EnqueueRequest{
			DossierID: d.ID, Role: run.Role, Provenance: domain.RunFromSteer, Pools: pools,
			ShadowProposalID: run.ShadowProposalID, ShadowOfRunID: run.ShadowOfRunID, TriggerKind: run.TriggerKind,
			LowestEffort: run.LowestEffort, ResumeNodeID: run.ResumeNodeID,
			ResumeRunID: run.ResumeRunID, ResumeBriefDelta: run.ResumeBriefDelta,
		}); err != nil {
			return domain.Dossier{}, err
		}
	}
	return c.tx.Dossier(c.ctx, d.ID)
}

// resumeRevisedWorker uses the last leased worker and the intent audit when the
// next worker is queued, including after a lease expires or capacity returns.
func (c command) resumeRevisedWorker(d domain.Dossier, req *dispatch.EnqueueRequest) error {
	if d.Intent.Rev <= 1 {
		return nil
	}
	runs, err := c.tx.Runs(c.ctx, &d.ID)
	if err != nil {
		return err
	}
	var prior domain.Run
	for _, run := range runs {
		if run.Role != domain.RunWorker || run.ShadowProposalID != nil || run.NodeID == "" {
			continue
		}
		if run.IntentRev >= d.Intent.Rev || run.EndedAt == nil {
			return nil
		}
		if run.IntentRev > prior.IntentRev || run.IntentRev == prior.IntentRev && !run.StartedAt.Before(prior.StartedAt) {
			prior = run
		}
	}
	if prior.ID == "" {
		return nil
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventIntentRevised}})
	if err != nil {
		return err
	}
	history, err := buildIntentHistory(d, rows)
	if err != nil {
		return err
	}
	for i, entry := range history {
		if entry.Intent.Rev == prior.IntentRev {
			req.ResumeSessionID, req.ResumeNodeID, req.ResumeRunID = prior.SessionID, prior.NodeID, prior.ID
			req.ResumeBriefDelta = fmt.Sprintf("Intent rev %d → %d\nPrevious goal: %s\nCurrent goal: %s\nPrevious checks: %v\nCurrent checks: %v",
				prior.IntentRev, d.Intent.Rev, entry.Intent.Goal, d.Intent.Goal, entry.Intent.Acceptance, d.Intent.Acceptance)
			if entry.Intent.Title != d.Intent.Title {
				req.ResumeBriefDelta += fmt.Sprintf("\nTitle: %q → %q", entry.Intent.Title, d.Intent.Title)
			}
			for _, row := range rows[i:] {
				for _, change := range row.Detail.Changes {
					switch change.Field {
					case "repo_targets", "depends_on", "required_capabilities", "min_model_tier":
						req.ResumeBriefDelta += fmt.Sprintf("\n%s: %s → %s", change.Field, change.Before, change.After)
					}
				}
			}
			break
		}
	}
	return nil
}

// activeWorkerRun finds the dossier's active, non-shadow worker run for intentRev, if any:
// the predecessor an approach steer resumes from (SPEC §8.7).
func activeWorkerRun(runs []domain.Run, intentRev domain.Revision) *domain.Run {
	for i := range runs {
		run := runs[i]
		if run.Role == domain.RunWorker && run.EndedAt == nil && run.IntentRev == intentRev && run.ShadowProposalID == nil {
			return &runs[i]
		}
	}
	return nil
}

func (c command) resolveWakeWithApproach(before, saved domain.Dossier) (domain.Dossier, error) {
	triggers, err := c.tx.WakeTriggers(c.ctx, "", false)
	if err != nil {
		return domain.Dossier{}, err
	}
	ev := c.event(domain.EventReworkDecided, domain.EntityDossier, saved.ID, &saved.ID)
	ev.Detail.ReasonCode = string(domain.SteerApproach)
	for _, trigger := range triggers {
		if trigger.DossierID == saved.ID && trigger.IntentRev == saved.Intent.Rev && trigger.ConsumedByRunID != nil {
			ev.Detail.RelatedIDs = append(ev.Detail.RelatedIDs, *trigger.ConsumedByRunID)
		}
	}
	ev.Detail.RelatedIDs = domain.OrderedIDs(ev.Detail.RelatedIDs)
	if err := c.tx.ResolvePendingWakeTriggers(c.ctx, saved.ID, ev); err != nil {
		return domain.Dossier{}, err
	}
	failure := domain.FailureOther
	return c.appendAttempt(saved, domain.Attempt{
		Approach: before.Approach, FailureClass: &failure, DecidedBy: c.actor,
		Verification:        domain.Verification{Result: domain.VerificationFail},
		CountsAgainstBudget: failure.ConsumesBudget(), RouterStateVer: dispatch.RouterStateVer,
	}, string(domain.SteerApproach))
}

// Queue the revised approach immediately, resuming the prior worker's session when available.
func (c command) resumeWorkerWithApproach(d domain.Dossier, prior *domain.Run, provenance domain.RunProvenance) (domain.Dossier, error) {
	if c.s.cfg.Dispatch == nil {
		return d, nil
	}
	pools, err := c.currentPools()
	if err != nil {
		return domain.Dossier{}, err
	}
	req := dispatch.EnqueueRequest{
		DossierID: d.ID, Role: domain.RunWorker, Provenance: provenance, Pools: pools,
		BriefOverride: d.Approach,
	}
	if prior != nil && prior.IntentRev != d.Intent.Rev {
		// The session knows an earlier goal, so it needs the change of the goal as well.
		if err := c.resumeRevisedWorker(d, &req); err != nil {
			return domain.Dossier{}, err
		}
		req.ResumeBriefDelta += "\n" + d.Approach
	} else if prior != nil && prior.SessionID != "" && prior.NodeID != "" {
		req.ResumeSessionID, req.ResumeNodeID, req.ResumeRunID = prior.SessionID, prior.NodeID, prior.ID
		req.ResumeBriefDelta = fmt.Sprintf("Intent rev %d\n%s", d.Intent.Rev, d.Approach)
	}
	if _, err := c.enqueueRun(&d, req); err != nil {
		return domain.Dossier{}, err
	}
	return c.tx.Dossier(c.ctx, d.ID)
}

// An authorized owner can close a contest by reaffirming the effective position.
// The steer processor has checked the open contest before invoking the effect.
func (c steerEffects) reaffirm(d domain.Dossier, detail domain.EventDetail) (domain.Dossier, error) {
	if c.resolution == nil {
		return domain.Dossier{}, invalid("steer would leave the dossier unchanged")
	}
	detail.RelatedIDs = append(detail.RelatedIDs, *c.resolution)
	detail.Changes = []domain.FieldChange{{
		Field: "steer_conflict", Before: []byte(`"open"`), After: []byte(`"resolved"`),
	}}
	return c.save(d, d, domain.EventDossierSteered, detail)
}

func (c command) park(d domain.Dossier, reason domain.ParkReason, detail domain.EventDetail) (domain.Dossier, error) {
	if !transitionAllowed(d.State, domain.DossierParked) || !hasText(reason.Text) {
		return domain.Dossier{}, invalid("parking requires an eligible dossier and a reason")
	}
	if reason.ReactivateWhen != nil {
		at := utc(*reason.ReactivateWhen)
		reason.ReactivateWhen = &at
	}
	if err := c.revokeRuns(d.ID, string(reason.Kind)); err != nil {
		return domain.Dossier{}, err
	}
	next := d
	next.State, next.ParkReason = domain.DossierParked, &reason
	kind := domain.EventDossierStateChanged
	if reason.Kind == domain.ParkInactivity {
		kind = domain.EventDossierAutoParked
	}
	return c.save(d, next, kind, detail)
}

// cancel ends the item and withdraws the Asks that only applied while it was live.
func (c command) cancel(d domain.Dossier, detail domain.EventDetail) (domain.Dossier, error) {
	if err := c.revokeRuns(d.ID, "cancelled"); err != nil {
		return domain.Dossier{}, err
	}
	next := d
	next.State, next.ParkReason = domain.DossierCancelled, nil
	saved, err := c.save(d, next, domain.EventDossierStateChanged, detail)
	if err != nil {
		return domain.Dossier{}, err
	}
	return saved, c.withdrawEndedAsks(&saved.ID)
}

func (c command) reactivate(d domain.Dossier, detail domain.EventDetail) (domain.Dossier, error) {
	if d.State == domain.DossierDelivered {
		// A delivered dossier has nothing to resume; reactivation only re-runs an inconclusive verifier.
		if inconclusive, err := c.inconclusiveVerifiers(d); err != nil || len(inconclusive) == 0 {
			if err == nil {
				err = invalid("only a parked dossier or one with inconclusive probes can be reactivated")
			}
			return domain.Dossier{}, err
		}
		return c.releaseNodeHold(d, true)
	}
	if d.State != domain.DossierParked {
		return domain.Dossier{}, invalid("only a parked dossier can be reactivated")
	}
	next := d
	next.State, next.ParkReason, next.WaitingOn = domain.DossierOpen, nil, domain.WaitNone
	next, err := c.save(d, next, domain.EventDossierStateChanged, detail)
	if err != nil {
		return domain.Dossier{}, err
	}
	next, err = c.reconcile(next, true)
	if err != nil {
		return domain.Dossier{}, err
	}
	return c.releaseNodeHold(next, true)
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
