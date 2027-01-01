package kernel

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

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
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDossierStateChanged}})
	if err != nil || dispatch.WasWithdrawn(rows, link.ArtifactSHA256) {
		return d, err
	}
	// The commit a delivery with files already holds is no new delivery without them.
	current, err := dispatch.RepositoryDeliveries(c.ctx, c.tx, d)
	if err != nil || len(current) == 1 && current[0].CommitSHA256 == link.ArtifactSHA256 {
		return d, err
	}
	match, err := c.observedInRepository(link, d.RepoTargets[0].RepoID)
	if err != nil || !match {
		return d, err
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
	d, err = c.deliver(d, link.ArtifactSHA256, "observed_commit", nil, dispatch.Files{}, link.ID, *link.ObservationID)
	if err != nil {
		return domain.Dossier{}, err
	}
	return c.settle(d, "", nil, false)
}

// deliver makes hash the delivery of d. A manifest that no receipt recorded comes as repos.
func (c command) deliver(d domain.Dossier, hash domain.Hash, reason string, repos []domain.RepositoryDelivery, files dispatch.Files, refs ...domain.ID) (domain.Dossier, error) {
	detail := domain.EventDetail{ReasonCode: reason, RelatedIDs: refs, ArtifactHashes: []domain.Hash{hash}}
	if len(repos) > 0 {
		raw, err := json.Marshal(repos)
		if err != nil {
			return domain.Dossier{}, err
		}
		detail.Changes = []domain.FieldChange{{Field: dispatch.RepoDeliveriesField, After: raw}}
	}
	if files.SHA256 != "" {
		raw, err := json.Marshal(files)
		if err != nil {
			return domain.Dossier{}, err
		}
		detail.Changes = append(detail.Changes, domain.FieldChange{Field: dispatch.DeliveryFilesField, After: raw})
	}
	return c.recordDelivery(d, hash, detail)
}

func (c command) recordDelivery(d domain.Dossier, hash domain.Hash, detail domain.EventDetail) (domain.Dossier, error) {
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

	next, err := c.save(d, next, domain.EventDossierStateChanged, detail)
	if err != nil {
		return domain.Dossier{}, err
	}
	return c.continueMessageRework(next)
}

// continueMessageRework returns a delivery to its worker while a rework request, or a
// message sent to a worker before it delivered, is still unread (SPEC §2.7).
func (c command) continueMessageRework(d domain.Dossier) (domain.Dossier, error) {
	if d.State != domain.DossierDelivered {
		return d, nil
	}
	pending, err := c.tx.PendingLiveMessages(c.ctx, d.ID)
	if err != nil {
		return d, err
	}
	detail := domain.EventDetail{ReasonCode: dispatch.UnreadMessageCode}
	for _, note := range pending {
		if note.Payload.Rework || note.TargetRunID != nil {
			detail.RelatedIDs = append(detail.RelatedIDs, note.ID)
		}
	}
	if len(detail.RelatedIDs) == 0 {
		return d, nil
	}
	runs, err := c.tx.Runs(c.ctx, &d.ID)
	if err != nil {
		return d, err
	}
	// A commit can be observed before the receipt of the worker that is still at work.
	if activeWorkerRun(runs, d.Intent.Rev) != nil {
		return d, nil
	}
	if landing, err := c.landing(d); err != nil || landing {
		return d, err
	}
	if err := c.revokeRunsWhere(d.ID, dispatch.UnreadMessageCode, func(run domain.Run) bool { return run.Kind == domain.KindShadow }); err != nil {
		return d, err
	}
	if err := c.withdrawSupersededAsks(d.ID); err != nil {
		return d, err
	}
	next := d
	next.State = domain.DossierRunning
	if d, err = c.save(d, next, domain.EventDossierStateChanged, detail); err != nil {
		return d, err
	}
	answer := "if it changes nothing, deliver the same result."
	if !d.Bundled() {
		answer = "leave the commit in place to deliver the same result, or put the branch back to its base to withdraw it."
	}
	if _, err := c.enqueueRun(&d, dispatch.EnqueueRequest{
		DossierID: d.ID, Role: domain.RunWorker, Cause: domain.RunCauseGoalChanged, Provenance: domain.RunFromSteer,
		BriefOverride: "Your delivery was taken back because a message about this item had not been read. " +
			"Work the message in and deliver again; " + answer,
	}); err != nil {
		return d, err
	}
	return c.tx.Dossier(c.ctx, d.ID)
}

// publishing reports whether a merge run may be moving a target of d at this moment.
func (c command) publishing(d domain.Dossier) (bool, error) {
	effects, err := c.tx.SideEffects(c.ctx, store.SideEffectFilter{DossierID: &d.ID})
	return slices.ContainsFunc(effects, func(se domain.SideEffect) bool {
		return se.Action == domain.ActionMerge && se.State == domain.SideEffectRequested && !merge.IsExternal(se) && se.ResultRef != ""
	}), err
}

// landing reports whether the current delivery may be landing at this moment, or its landing is
// not known yet.
func (c command) landing(d domain.Dossier) (bool, error) {
	effects, err := c.tx.SideEffects(c.ctx, store.SideEffectFilter{DossierID: &d.ID, Scope: store.SideEffectsMergeProbesOrRequested})
	return slices.ContainsFunc(effects, func(se domain.SideEffect) bool {
		return se.Action == domain.ActionMerge && se.IntentRev == d.Intent.Rev &&
			(se.State == domain.SideEffectOutcomeUnknown || landingUnrecorded(se) ||
				se.State == domain.SideEffectRequested && (merge.IsExternal(se) || se.ResultRef != ""))
	}), err
}

// refuseRework protects a delivery while it is landing. Once it landed, the item goes on with
// further commits until it is confirmed.
func (c command) refuseRework(d domain.Dossier) error {
	switch d.State {
	case domain.DossierConfirmed:
		return invalid(fmt.Sprintf("the item is closed, so no run would read this message. "+
			"Use `teuet reopen %s --reason <text> --evidence <file:line>`", d.ID))
	case domain.DossierCancelled:
		return invalid("the item is cancelled; no run would read this message")
	case domain.DossierDelivered, domain.DossierParked:
		if d.Delivery != nil && d.Delivery.IntentRev == d.Intent.Rev {
			if landing, err := c.landing(d); err != nil {
				return err
			} else if landing {
				return invalid("the delivery is landing now; say it again once its landing is recorded")
			}
		}
	}
	return nil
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
			d, err = c.deliver(d, d.Delivery.ArtifactSHA256, "retained_delivery", nil, dispatch.Files{})
			if err != nil {
				return d, err
			}
			return c.settle(d, "", nil, false)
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

func (c command) observedInRepository(link domain.ArtifactLink, repoID domain.ID) (bool, error) {
	observation, err := c.tx.Observation(c.ctx, *link.ObservationID)
	return observation.RepoID == repoID, err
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
		if dispatch.DeliveryWithdrawn(row) {
			break
		}
		if d.Delivery != nil && d.Delivery.IntentRev == d.Intent.Rev &&
			row.Kind == domain.EventDossierStateChanged && row.Detail.ReasonCode != "acceptance_failed" && slices.Contains(row.Detail.ArtifactHashes, d.Delivery.ArtifactSHA256) {
			break
		}
		if link, ok := byID[row.EntityID]; row.Kind == domain.EventArtifactLinked && ok && !dispatch.WasWithdrawn(rows, link.ArtifactSHA256) {
			match, err := c.observedInRepository(link, d.RepoTargets[0].RepoID)
			if err != nil {
				return nil, err
			}
			if !match {
				continue
			}
			if d.Delivery != nil && d.Delivery.IntentRev == d.Intent.Rev && d.Delivery.ArtifactSHA256 == link.ArtifactSHA256 {
				break
			}
			return &link, nil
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
	caps := req.Payload.TokensCap != nil || req.Payload.WallCap != nil
	if caps {
		other := req.Payload
		other.TokensCap, other.WallCap = nil, nil
		if req.Scope != domain.SteerGoalAcceptance || req.Now || !reflect.DeepEqual(other, domain.SteerPayload{}) {
			return steer.Result{}, invalid("Set caps separately with teuet route <item> --tokens-cap or --wall-cap and send the planning change to your supervisor with teuet say --to <member>.")
		}
	}
	token := req.ActionToken
	req.ActionToken = ""
	asked := req
	asked.BaseRev = nil // a retry may have read a newer revision for the same correction
	mark, err := actionMark(token, asked)
	if err != nil {
		return steer.Result{}, err
	}
	req.Mark = mark
	return write(ctx, s, actor, func(c command) (steer.Result, error) {
		if err := c.authorizePlan(caps && actor.Kind == domain.PrincipalHuman && !c.bySupervisor()); err != nil {
			return steer.Result{}, err
		}
		if prior, err := c.priorAction(mark); prior != nil || err != nil {
			if err != nil {
				return steer.Result{}, err
			}
			return c.replaySteer(*prior)
		}
		if err := validateDecisionSteer(c.ctx, c.tx, req); err != nil {
			return steer.Result{}, err
		}
		d, err := c.tx.Dossier(c.ctx, req.DossierID)
		if err != nil {
			return steer.Result{}, err
		}
		// A cap is its owner's alone: in person or through their supervisor.
		if caps {
			if err := c.requireMayChangeItem(d.Owner, ""); err != nil {
				return steer.Result{}, err
			}
		}
		strangerRemark := false
		if req.Scope == domain.SteerInfo && !req.Payload.Decision && req.Payload.Replaces == nil {
			ok, err := c.mayChangeItem(d.Owner, d.ID)
			if err != nil {
				return steer.Result{}, err
			}
			if !ok {
				strangerRemark = true
				req.Live = false
				req.TargetRunID = nil
				req.Payload.Remark = true
				req.Payload.Rework = false
			}
		} else {
			if err := c.requireMayChangeItem(d.Owner, d.ID); err != nil {
				return steer.Result{}, err
			}
		}
		if req.Payload.Rework {
			if err := c.refuseRework(d); err != nil {
				return steer.Result{}, err
			}
		}
		req.BySupervisor = c.bySupervisor()
		effects := steerEffects{command: c, now: req.Now}
		result, err := s.steering.Apply(ctx, c.tx, &effects, actor, req, c.at)
		if err == nil && result.Steer != nil && result.Steer.TargetRunID != nil && req.TargetRunID == nil {
			if err := c.reachWorker(d, &result); err != nil {
				return steer.Result{}, err
			}
		}
		if err == nil && req.Payload.Rework {
			if d.State == domain.DossierDelivered {
				next, err := c.reconcileDelivery(d, nil)
				if err != nil {
					return steer.Result{}, err
				}
				if next.State == domain.DossierRunning {
					result.DeliveryTakenBack, err = c.messageTookBackDelivery(d.ID, result.Steer.ID)
					if err != nil {
						return steer.Result{}, err
					}
				}
				result.CurrentRev = next.Rev
				result.State = next.State
			} else if d.WaitingOn == domain.WaitL2 || d.WaitingOn == domain.WaitL3 {
				note := ""
				if req.Payload.Note != nil {
					note = *req.Payload.Note
				}
				next, err := c.reworkWaiting(d.ID, note)
				if err != nil {
					return steer.Result{}, err
				}
				result.CurrentRev = next.Rev
				result.State = next.State
			}
		}
		if err == nil && strangerRemark && result.Steer != nil {
			hasSup, err := c.hasSupervisor(d.Owner)
			if err != nil {
				return steer.Result{}, err
			}
			if !hasSup {
				note := ""
				if result.Steer.Payload.Note != nil {
					note = *result.Steer.Payload.Note
				}
				msg := fmt.Sprintf("Remark on %s from %s: %s", d.Handle.Handle, actor, note)
				if err := c.notifyMember(d.Owner, domain.EntitySteer, result.Steer.ID, &d.ID, msg); err != nil {
					return steer.Result{}, err
				}
			}
		}
		if err == nil && req.Scope != domain.SteerInfo && (result.Outcome == steer.Applied || result.Steer != nil && result.Steer.AppliedRev != nil) {
			result.EndedRuns, result.ContinuingRuns = effects.ended, effects.continuing
			result.Checks = effects.checks
			result.OldRouting, result.NewRouting = effects.oldRouting, effects.newRouting
			if req.Payload.RequiredCapabilities != nil || req.Payload.MinModelTier != nil || req.Payload.RepoTargets != nil {
				d, err := c.tx.Dossier(ctx, d.ID)
				if err != nil {
					return steer.Result{}, err
				}
				_, result.RoutingWarnings, err = dossierRouting(ctx, c.tx, d, c.at, req.Payload.RequiredCapabilities != nil)
				if err != nil {
					return steer.Result{}, err
				}
			}
			if !req.Now && len(effects.continuing) > 0 {
				result.RunNotice = "Listed continuing runs finish their current round. Use --now to end affected leased runs immediately."
			}
		}
		return result, err
	})
}

func (c command) reachWorker(d domain.Dossier, result *steer.Result) error {
	id := *result.Steer.TargetRunID
	start, err := c.workerStart(id)
	if err == store.ErrNotFound {
		return nil // the node will pick up the message with its first prompt
	}
	if err != nil {
		return err
	}
	if start.Detail.ReasonCode == workerInject {
		result.ContinuingRuns = []domain.ID{id}
		return nil
	}
	run, err := c.tx.Run(c.ctx, id)
	if err != nil {
		return err
	}
	if err := c.revokeRun(run, dispatch.MessageStop, result.Steer.ID); err != nil {
		return err
	}
	queued, err := c.enqueueRun(&d, dispatch.EnqueueRequest{
		DossierID: d.ID, Role: domain.RunWorker, Provenance: domain.RunFromSteer,
		Continue: true, LowestEffort: run.LowestEffort,
	})
	if err != nil {
		return err
	}
	result.EndedRuns = []domain.ID{id}
	if !queued.Queued {
		result.RunNotice = queued.Cause
	}
	return nil
}

func validateDecisionSteer(ctx context.Context, tx store.Reader, req steer.Request) error {
	if (req.Payload.Decision || req.Payload.Replaces != nil) && req.Scope != domain.SteerInfo {
		return invalid("only an info steer can record a decision")
	}
	if req.Payload.Decision && req.Live {
		return invalid("a decision cannot be a live message")
	}
	if req.Payload.Replaces == nil {
		return nil
	}
	if !req.Payload.Decision || !hasText(string(*req.Payload.Replaces)) {
		return invalid("replaces requires a decision and a target decision ID")
	}
	steers, err := tx.AllSteers(ctx)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(steers, func(s domain.Steer) bool {
		return s.ID == *req.Payload.Replaces && s.Scope == domain.SteerInfo && s.Payload.Decision
	}) {
		return nil
	}
	return invalid("replaced decision not found")
}

type steerEffects struct {
	command
	now                    bool
	ended, continuing      []domain.ID
	checks                 *steer.CheckChanges
	oldRouting, newRouting *steer.Routing
	plan                   *correctionPlan
}

type correctionPlan struct {
	next          domain.Dossier
	changes       []domain.FieldChange
	reaffirm      bool
	keepsIntent   bool
	revokeReason  string
	revokeRuns    []domain.Run
	takesDelivery bool
	priorWorker   *domain.Run
}

func (c *steerEffects) Interrupts(_ context.Context, _ store.Tx, d domain.Dossier, e domain.Steer) (bool, error) {
	p, err := c.planSteer(d, e)
	if err != nil || p == nil || p.reaffirm || p.keepsIntent {
		return false, err
	}
	return p.takesDelivery || slices.ContainsFunc(p.revokeRuns, func(r domain.Run) bool { return r.LeaseEpoch > 0 }), nil
}

func (c *steerEffects) planSteer(d domain.Dossier, event domain.Steer) (*correctionPlan, error) {
	if c.plan != nil {
		return c.plan, nil
	}
	plan := &correctionPlan{next: d}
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
			return nil, err
		}
		draft := d.Intent.IntentDraft
		plan.keepsIntent = steer.KeepsIntent(event)
		if in := event.Payload.Intent; in != nil {
			draft.Goal = cmp.Or(in.Goal, draft.Goal)
			draft.Title = cmp.Or(in.Title, draft.Title)
			if in.Acceptance != nil {
				draft.Acceptance = in.Acceptance
			}
		}
		if !plan.keepsIntent {
			// a new goal revision asks for a new design only when the switch is given again
			draft.DesignFirst = event.Payload.Intent != nil && event.Payload.Intent.DesignFirst
			if err := c.addRuleChecks(&draft, d.Intent.Acceptance, d.PolicyPackVer, d.Tags); err != nil {
				return nil, err
			}
		}
		targets := d.RepoTargets
		if event.Payload.RepoTargets != nil {
			var err error
			if targets, err = c.repoTargets(newTargets, d); err != nil {
				return nil, err
			}
		}
		intent, err := makeIntent(draft, d.Intent.Rev+1, targets)
		if err != nil {
			return nil, err
		}
		plan.next.Intent.Title = intent.Title
		plan.changes, err = fieldChange(plan.changes, "title", d.Intent.Title, intent.Title)
		if err != nil {
			return nil, err
		}
		plan.next.MinModelTier = event.Payload.ModelTierAfter(d.MinModelTier)
		plan.changes, err = fieldChange(plan.changes, "min_model_tier", d.MinModelTier, plan.next.MinModelTier)
		if err != nil {
			return nil, err
		}
		if event.Payload.RequiredCapabilities != nil {
			if len(*event.Payload.RequiredCapabilities) == 0 {
				plan.next.RequiredCapabilities = nil
			} else if plan.next.RequiredCapabilities, err = c.validateRouting(*event.Payload.RequiredCapabilities); err != nil {
				return nil, err
			}
		}
		plan.changes, err = fieldChange(plan.changes, "required_capabilities", d.RequiredCapabilities, plan.next.RequiredCapabilities)
		if err != nil {
			return nil, err
		}
		if event.Payload.DependsOn != nil {
			if !slices.Equal(newDeps, d.DependsOn) {
				by := c.command
				by.actor = event.Author
				if event.OnBehalfOf != nil {
					by.actor = domain.Principal{ID: *event.OnBehalfOf, Kind: domain.PrincipalHuman}
				}
				if plan.next.Order, err = by.setting(d.Order, d.KRID, domain.Setting{}); err != nil {
					return nil, err
				}
			}
			plan.next.DependsOn = newDeps
			plan.next.MergeAfter = slices.DeleteFunc(slices.Clone(d.MergeAfter), func(id domain.ID) bool { return !slices.Contains(newDeps, id) })
			if len(newDeps) == 0 {
				plan.next.Order = nil
			}
			if _, err := c.dependencyDepth(d.ID, plan.next.DependsOn); err != nil {
				return nil, err
			}
		}
		plan.next.Budget = event.Payload.BudgetAfter(d.Budget)
		if err := checkDossierBudget(plan.next.Budget); err != nil {
			return nil, err
		}
		if len(plan.changes) == 0 && c.now && steer.KeepsIntent(event) &&
			(event.Payload.RequiredCapabilities != nil || event.Payload.MinModelTier != nil) {
			// The same routing with --now still ends the runs it forbids, and is recorded.
			same, err := json.Marshal(domain.NonNilSlice(d.RequiredCapabilities))
			if err != nil {
				return nil, err
			}
			plan.changes = []domain.FieldChange{{Field: "required_capabilities", Before: same, After: same}}
		}
		c.checks = checkChanges(d.Intent.Acceptance, intent.Acceptance, event.Payload.Intent)
		if len(plan.changes) == 0 && intent.SHA256 == d.Intent.SHA256 && reflect.DeepEqual(plan.next.Budget, d.Budget) &&
			domain.EqualRepoTargets(targets, d.RepoTargets) && slices.Equal(plan.next.DependsOn, d.DependsOn) {
			plan.reaffirm = true
			c.plan = plan
			return plan, nil
		}
		if plan.keepsIntent {
			c.plan = plan
			return plan, nil
		}
		if plan.changes, err = fieldChange(plan.changes, checkChangesField, nil, c.checks); err != nil {
			return nil, err
		}
		plan.next.Intent, plan.next.RepoTargets, plan.next.WaitingOn = intent, targets, domain.WaitNone
		if intent.Goal != d.Intent.Goal {
			plan.next.Approach = ""
		}
		if d.State == domain.DossierDelivered {
			plan.next.State = domain.DossierRunning
		}
		if d.State == domain.DossierDelivered || d.State == domain.DossierParked {
			if plan.takesDelivery, err = c.hasApprovedDelivery(d); err != nil {
				return nil, err
			}
		}
		plan.revokeReason = "intent_revised"
		plan.revokeRuns, err = c.revocableRuns(d.ID, plan.revokeReason, func(r domain.Run) bool {
			return !c.now && r.LeaseEpoch > 0 && r.Role == domain.RunWorker && r.Kind != domain.KindShadow
		})
		if err != nil {
			return nil, err
		}
	case domain.SteerApproach:
		if event.Payload.Approach == nil {
			return nil, invalid("approach steer lacks approach")
		}
		plan.next.Approach = *event.Payload.Approach
		if len(event.Payload.Invalidates) == 0 && plan.next.Approach == d.Approach && d.WaitingOn != domain.WaitL2 {
			plan.reaffirm = true
			c.plan = plan
			return plan, nil
		}
		runs, err := c.tx.Runs(c.ctx, &d.ID)
		if err != nil {
			return nil, err
		}
		var skip func(domain.Run) bool
		if len(event.Payload.Invalidates) > 0 {
			for _, id := range event.Payload.Invalidates {
				if !slices.ContainsFunc(runs, func(run domain.Run) bool { return run.ID == id && run.EndedAt == nil }) {
					return nil, invalid("steer invalidates a run that is not active on this dossier")
				}
			}
			plan.revokeReason = "steer_invalidated"
			skip = func(r domain.Run) bool { return !slices.Contains(event.Payload.Invalidates, r.ID) }
		} else {
			plan.priorWorker = activeWorkerRun(runs, d.Intent.Rev)
			plan.revokeReason = "approach_revised"
			skip = func(r domain.Run) bool { return r.Role != domain.RunWorker }
		}
		if plan.revokeRuns, err = c.revocableRuns(d.ID, plan.revokeReason, skip); err != nil {
			return nil, err
		}
		if d.WaitingOn == domain.WaitL2 {
			plan.next.WaitingOn = domain.WaitNone
			if d.State == domain.DossierDelivered {
				plan.next.State = domain.DossierRunning
				if plan.takesDelivery, err = c.hasApprovedDelivery(d); err != nil {
					return nil, err
				}
			}
		}
	default:
		return nil, nil
	}
	c.plan = plan
	return plan, nil
}

func (c command) hasApprovedDelivery(d domain.Dossier) (bool, error) {
	if d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev {
		return false, nil
	}
	rev, err := dispatch.DeliveryReview(c.ctx, c.tx, d)
	return err == nil && !rev.Failed && len(rev.Approvers) > 0, err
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
			if run.Role == domain.RunWorker && run.Kind != domain.KindShadow && slices.Contains(c.ended, run.ID) {
				if _, err := c.tryEnqueue(saved, domain.RunWorker, nil, domain.RunFromSteer, nil); err != nil {
					return domain.Dossier{}, err
				}
				return c.tx.Dossier(c.ctx, d.ID)
			}
		}
	}
	return saved, nil
}

// checkChangesField names the check changes in the event of a goal revision, for a replay.
const checkChangesField = "check_changes"

// checkChanges returns nil when there is nothing to tell. Kept rule checks count only when the
// correction names checks.
func checkChanges(before, after []domain.Check, named *domain.IntentDraft) *steer.CheckChanges {
	changes := steer.CheckChanges{Added: checksWithout(after, before), Removed: checksWithout(before, after)}
	if named != nil && named.Acceptance != nil {
		changes.Kept = slices.DeleteFunc(checksWithout(after, changes.Added), func(check domain.Check) bool { return check.RuleID == "" })
	}
	if len(changes.Added)+len(changes.Removed)+len(changes.Kept) == 0 {
		return nil
	}
	return &changes
}

func checksWithout(checks, other []domain.Check) []domain.Check {
	return slices.DeleteFunc(slices.Clone(checks), func(check domain.Check) bool { return slices.Contains(other, check) })
}

func (c *steerEffects) apply(d domain.Dossier, event domain.Steer) (domain.Dossier, error) {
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
		plan, err := c.planSteer(d, event)
		if err != nil {
			return domain.Dossier{}, err
		}
		detail.Changes = plan.changes
		if plan.reaffirm {
			return c.reaffirm(d, detail)
		}
		if plan.keepsIntent {
			return c.reroute(d, plan.next, detail)
		}
		if err := c.revokeRunList(plan.revokeRuns, plan.revokeReason); err != nil {
			return domain.Dossier{}, err
		}
		if err := c.withdrawSupersededAsks(d.ID); err != nil {
			return domain.Dossier{}, err
		}
		saved, err := c.save(d, plan.next, domain.EventIntentRevised, detail)
		if err != nil {
			return domain.Dossier{}, err
		}
		if saved.State != domain.DossierParked {
			if err := c.closeHoldAsks(saved.ID, nil); err != nil {
				return domain.Dossier{}, err
			}
		}
		return saved, nil
	case domain.SteerApproach:
		plan, err := c.planSteer(d, event)
		if err != nil {
			return domain.Dossier{}, err
		}
		if plan.reaffirm {
			return c.reaffirm(d, detail)
		}
		if len(event.Payload.Invalidates) > 0 {
			detail.RelatedIDs = append(detail.RelatedIDs, event.Payload.Invalidates...)
		}
		if err := c.revokeRunList(plan.revokeRuns, plan.revokeReason); err != nil {
			return domain.Dossier{}, err
		}
		saved, err := c.save(d, plan.next, domain.EventDossierSteered, detail)
		if err != nil {
			return domain.Dossier{}, err
		}
		if d.WaitingOn == domain.WaitL2 {
			saved, err = c.resolveWakeWithApproach(d, saved)
			if err != nil {
				return domain.Dossier{}, err
			}
		}
		if plan.priorWorker != nil || d.WaitingOn == domain.WaitL2 {
			return c.resumeWorkerWithApproach(saved, domain.RunFromSteer, saved.Approach)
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
	if err != nil {
		return saved, err
	}
	pools, err := c.currentPools()
	if err != nil {
		return domain.Dossier{}, err
	}
	nodes, err := c.registeredNodes()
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
		if binding.Runtime != "" || binding.ModelTier != nil {
			binding.LeaseEpoch = 1
		}
		if dispatch.RunForbidden(saved, binding, nodes, pools) {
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
		req := dispatch.EnqueueRequest{
			DossierID: d.ID, Role: run.Role, Provenance: domain.RunFromSteer, Pools: pools,
			ShadowProposalID: run.ShadowProposalID, ShadowOfRunID: run.ShadowOfRunID, TriggerKind: run.TriggerKind,
			LowestEffort: run.LowestEffort,
		}
		if run.Role != domain.RunWorker || run.Kind != domain.KindItem {
			req.Cause = domain.RunCauseInterrupted
		}
		if _, err := c.enqueueRun(&saved, req); err != nil {
			return domain.Dossier{}, err
		}
	}
	// The same routing again would only offer a refused model once more.
	changed := !slices.Equal(d.RequiredCapabilities, saved.RequiredCapabilities) || !sameOptional(d.MinModelTier, saved.MinModelTier)
	if changed && saved.WaitingOn == domain.WaitL3 {
		asks, err := c.tx.Asks(c.ctx, &d.ID)
		if err != nil {
			return domain.Dossier{}, err
		}
		if slices.ContainsFunc(asks, func(a domain.Ask) bool {
			return (a.State == domain.AskOpen || a.State == domain.AskTimedOut) &&
				a.Is(domain.AboutUnknownModel)
		}) {
			if err := c.closeHoldAsks(saved.ID, nil); err != nil {
				return domain.Dossier{}, err
			}
			saved, err = c.setWaiting(saved, domain.WaitNone, "routing_revised")
			if err != nil {
				return domain.Dossier{}, err
			}
			if _, err := c.tryEnqueue(saved, domain.RunWorker, nil, domain.RunFromSteer, pools); err != nil {
				return domain.Dossier{}, err
			}
			return c.tx.Dossier(c.ctx, d.ID)
		}
	}
	return c.tx.Dossier(c.ctx, d.ID)
}

// activeWorkerRun finds the dossier's active, non-shadow worker run for intentRev, if any.
func activeWorkerRun(runs []domain.Run, intentRev domain.Revision) *domain.Run {
	for i := range runs {
		run := runs[i]
		if run.Role == domain.RunWorker && run.EndedAt == nil && run.IntentRev == intentRev && run.Kind != domain.KindShadow {
			return &runs[i]
		}
	}
	return nil
}

func (c command) resolvePendingWakes(d domain.Dossier, reason string) error {
	triggers, err := c.tx.WakeTriggers(c.ctx, "", false)
	if err != nil {
		return err
	}
	ev := c.event(domain.EventReworkDecided, domain.EntityDossier, d.ID, &d.ID)
	ev.Detail.ReasonCode = reason
	for _, trigger := range triggers {
		if trigger.DossierID == d.ID && trigger.IntentRev == d.Intent.Rev && trigger.ConsumedByRunID != nil {
			ev.Detail.RelatedIDs = append(ev.Detail.RelatedIDs, *trigger.ConsumedByRunID)
		}
	}
	ev.Detail.RelatedIDs = domain.OrderedIDs(ev.Detail.RelatedIDs)
	return c.tx.ResolvePendingWakeTriggers(c.ctx, d.ID, ev)
}

func (c command) resolveWakeWithApproach(before, saved domain.Dossier) (domain.Dossier, error) {
	if err := c.resolvePendingWakes(saved, string(domain.SteerApproach)); err != nil {
		return domain.Dossier{}, err
	}
	failure := domain.FailureOther
	return c.appendAttempt(saved, domain.Attempt{
		Approach: before.Approach, FailureClass: &failure, DecidedBy: c.actor,
		Verification:        domain.Verification{Result: domain.VerificationFail},
		CountsAgainstBudget: failure.ConsumesBudget(), RouterStateVer: dispatch.RouterStateVer,
	}, string(domain.SteerApproach))
}

// reworkWaiting lets an owner or supervisor's `say --rework` settle an L2 wait or
// answer an open escalation or rework-cap Ask as retry (SPEC §2.7).
func (c command) reworkWaiting(id domain.ID, note string) (domain.Dossier, error) {
	d, err := c.tx.Dossier(c.ctx, id)
	if err != nil || (d.State != domain.DossierOpen && d.State != domain.DossierRunning) {
		return d, err
	}
	runs, err := c.tx.Runs(c.ctx, &d.ID)
	if err != nil || activeWorkerRun(runs, d.Intent.Rev) != nil {
		return d, err
	}
	switch d.WaitingOn {
	case domain.WaitL2:
		if err := c.resolvePendingWakes(d, dispatch.UnreadMessageCode); err != nil {
			return d, err
		}
		saved, err := c.setWaiting(d, domain.WaitNone, dispatch.UnreadMessageCode)
		if err != nil || saved.WaitingOn != domain.WaitNone {
			return saved, err
		}
		if err := c.enqueueReworkWorker(saved, ""); err != nil {
			return saved, err
		}
		return c.tx.Dossier(c.ctx, d.ID)
	case domain.WaitL3:
		ask, err := c.reworkHoldAsk(d)
		if err != nil || ask == nil {
			return d, err
		}
		reason := strings.TrimSpace(note)
		grant, err := c.requireAnswerer(*ask, AskAnswer{AskID: ask.ID, Option: "retry", Reason: reason})
		if err != nil {
			return d, err
		}
		c.answer = grant
		option := "retry"
		if _, err := c.closeAsk(*ask, domain.AskAnswered, &option, nil, grant == nil, ""); err != nil {
			return d, err
		}
		if err := c.applyAnswer(*ask, option, reason); err != nil {
			return d, err
		}
		return c.tx.Dossier(c.ctx, d.ID)
	default:
		return d, nil
	}
}

func (c command) reworkHoldAsk(d domain.Dossier) (*domain.Ask, error) {
	asks, err := c.tx.Asks(c.ctx, &d.ID)
	if err != nil {
		return nil, err
	}
	for i := len(asks) - 1; i >= 0; i-- {
		ask := asks[i]
		if ask.State == domain.AskOpen && c.at.Before(ask.Deadline) && !c.at.Before(ask.OpenedAt) &&
			(ask.Rule().Escalated || ask.Is(domain.AboutReworkCap)) &&
			slices.Contains(ask.Options, "retry") {
			return &ask, nil
		}
	}
	return nil, nil
}

// Queue the revised approach immediately; dispatch attaches the predecessor worktree/session.
func (c command) resumeWorkerWithApproach(d domain.Dossier, provenance domain.RunProvenance, brief string) (domain.Dossier, error) {
	pools, err := c.currentPools()
	if err != nil {
		return domain.Dossier{}, err
	}
	req := dispatch.EnqueueRequest{
		DossierID: d.ID, Role: domain.RunWorker, Cause: domain.RunCauseRejected, Provenance: provenance, Pools: pools,
		BriefOverride: brief,
	}
	if _, err := c.enqueueRun(&d, req); err != nil {
		return domain.Dossier{}, err
	}
	return c.tx.Dossier(c.ctx, d.ID)
}

func (c steerEffects) reaffirm(_ domain.Dossier, _ domain.EventDetail) (domain.Dossier, error) {
	reason := "steer would leave the dossier unchanged"
	if c.checks != nil {
		for _, check := range c.checks.Kept {
			reason += fmt.Sprintf("; check still required by a rule: %s (%s: %s)", check.ID, check.Kind, check.Spec)
		}
	}
	return domain.Dossier{}, invalid(reason)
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
	if err := c.withdrawEndedAsks(&saved.ID); err != nil {
		return domain.Dossier{}, err
	}
	return saved, c.reconcileDependents(saved.ID)
}

func (c command) reactivate(d domain.Dossier, detail domain.EventDetail) (domain.Dossier, error) {
	if d.State == domain.DossierDelivered {
		// A delivered dossier has nothing to resume; reactivation only re-runs an inconclusive verifier.
		if inconclusive, err := inconclusiveVerifiers(c.ctx, c.tx, d); err != nil || len(inconclusive) == 0 {
			if err == nil {
				err = invalid("only a parked dossier or one with inconclusive probes can be reactivated")
			}
			return domain.Dossier{}, err
		}
		return c.releaseNodeHold(d, nil)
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
	return c.releaseNodeHold(next, nil)
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
