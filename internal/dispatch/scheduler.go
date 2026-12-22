package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/broker"
	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
)

var kernelPrincipal = domain.Principal{ID: domain.L0ActorID, Kind: domain.PrincipalKernel}

type scheduler struct {
	ids    domain.IDGenerator
	genome genome.Router
}

func normalizeIDPtr(id *domain.ID) *domain.ID {
	if id == nil || *id == "" {
		return nil
	}
	v := *id
	return &v
}

func sameShadowScope(a, b *domain.ID) bool {
	na, nb := normalizeIDPtr(a), normalizeIDPtr(b)
	if na == nil && nb == nil {
		return true
	}
	if na == nil || nb == nil {
		return false
	}
	return *na == *nb
}

func isSystemScopedRole(role domain.RunRole) bool {
	// RunVerifier joins this set only for the batch-suite run (SPEC §4, requirement
	// 3): the full suite on main's head once per batch of merges, not tied to any one
	// dossier's delivery -- an existing verifier run kind, not a new one.
	return role == domain.RunProposer || role == domain.RunAuditor || role == domain.RunVerifier
}

func roleEligibleForState(role domain.RunRole, state domain.DossierState) bool {
	switch role {
	case domain.RunWorker:
		return state == domain.DossierOpen || state == domain.DossierRunning
	case domain.RunReviewer:
		return state == domain.DossierRunning || state == domain.DossierDelivered
	case domain.RunVerifier, domain.RunMerge:
		return state == domain.DossierDelivered
	case domain.RunCoordinator, domain.RunAuditor, domain.RunProposer:
		return state == domain.DossierOpen || state == domain.DossierRunning || state == domain.DossierDelivered
	default:
		return false
	}
}

// hasOpenAsk reports whether an open, blocking ask holds the dossier on WaitHuman. An
// informational ask (domain.AskBlocksWork) loops a human in without needing an answer, so it
// does not keep work from being enqueued or leased -- the same exemption kernel.waitingForAsk
// applies.
func hasOpenAsk(asks []domain.Ask, role domain.RunRole, d domain.Dossier) bool {
	for _, a := range asks {
		if a.State == domain.AskOpen && domain.AskBlocksRun(a, role, d) {
			return true
		}
	}
	return false
}

func hasUnconfirmedDeps(ctx context.Context, r store.Reader, deps []domain.ID) (bool, error) {
	for _, depID := range deps {
		dep, err := r.Dossier(ctx, depID)
		if errors.Is(err, store.ErrNotFound) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if dep.State != domain.DossierConfirmed {
			return true, nil
		}
	}
	return false, nil
}

func hasDeliveryArtifact(ctx context.Context, r store.Reader, d domain.Dossier) (bool, error) {
	if d.Delivery != nil && d.Delivery.IntentRev == d.Intent.Rev {
		return true, nil
	}
	links, err := r.ArtifactLinks(ctx, d.ID)
	if err != nil {
		return false, err
	}
	for _, link := range links {
		if link.IntentRev != d.Intent.Rev {
			continue
		}
		art, err := r.Artifact(ctx, link.ArtifactSHA256)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return false, err
		}
		if art.Type == domain.ArtifactCommit || art.Type == domain.ArtifactDeployReceipt {
			return true, nil
		}
	}
	return false, nil
}

func workerRuntimeForRole(runs []domain.Run, intentRev domain.Revision, role domain.RunRole) string {
	rt := domain.LatestWorkerRuntime(runs, &intentRev)
	if rt == "" && role == domain.RunAuditor {
		return domain.LatestWorkerRuntime(runs, nil)
	}
	return rt
}

type enqueueOptions struct {
	ignoreRunID    domain.ID
	avoidPoolID    domain.ID
	avoidNodeID    domain.ID
	failoverOnDiff *domain.ID
	// skipSessionlessBackoff bypasses the sessionless-failure backoff gate below for
	// requeueAfterLeaseLoss's own reroute-or-hold decision, which already bounds itself
	// (a pool it just flagged, or nowhere left to run): the gate is for the dossier's
	// regular, unconditional worker-dispatch path instead (SPEC §4.5-§4.6, §8.4).
	skipSessionlessBackoff bool
}

func (s *scheduler) Enqueue(ctx context.Context, tx store.Tx, req EnqueueRequest) (EnqueueResult, error) {
	return s.enqueueInternal(ctx, tx, req, enqueueOptions{})
}

func (s *scheduler) selectScoredArms(
	ctx context.Context,
	r store.Reader,
	dossier *domain.Dossier,
	role domain.RunRole,
	attemptNo int,
	avoidRuntime string,
	survivors []armCandidate,
	pref armPreferences,
	now time.Time,
) ([]armCandidate, error) {
	if s.genome == nil || isDeterministicRole(role) {
		return rankArms(survivors, pref, true), nil
	}
	candidates := make([]genome.ArmCandidate, 0, len(survivors))
	for _, c := range survivors {
		candidates = append(candidates, c.scoringInput())
	}
	var dossierVal domain.Dossier
	if dossier != nil {
		dossierVal = *dossier
	}
	scored, err := s.genome.ScoreArms(ctx, r, genome.ScoreRequest{
		Dossier: dossierVal, Role: role, AttemptNo: attemptNo, WorkerRuntime: avoidRuntime,
		Candidates: candidates, Now: now,
	})
	if err != nil {
		return nil, err
	}
	scores := make(map[genome.ArmCandidate]*genome.ScoredArm, len(scored))
	static := true
	for i := range scored {
		scores[scored[i].Candidate] = &scored[i]
		static = static && scored[i].StaticUsed
	}
	for i := range survivors {
		survivors[i].score = scores[candidates[i]]
	}
	return rankArms(survivors, pref, static || genome.CapabilityFailuresOnIntent(dossierVal, role) > 0), nil
}

func (s *scheduler) enqueueInternal(ctx context.Context, tx store.Tx, req EnqueueRequest, opts enqueueOptions) (EnqueueResult, error) {
	now := domain.UTC(req.Now)
	role := req.Role
	if role == "" {
		role = domain.RunWorker
	}
	if !validRunRole(role) {
		return EnqueueResult{}, fmt.Errorf("dispatch: unknown run role %q", role)
	}

	shadowProposalID := normalizeIDPtr(req.ShadowProposalID)
	shadowOfRunID := normalizeIDPtr(req.ShadowOfRunID)
	isShadow := shadowProposalID != nil

	ignoreRunID := opts.ignoreRunID
	if ignoreRunID == "" && req.FailoverFrom != nil {
		ignoreRunID = *req.FailoverFrom
	}

	var dossierPtr *domain.Dossier
	var dossierVal domain.Dossier
	var dossierRuns []domain.Run
	attemptNo := 1

	if req.DossierID == "" && isSystemScopedRole(role) && !isShadow {
		allRuns, err := tx.Runs(ctx, nil)
		if err != nil {
			return EnqueueResult{}, err
		}
		priorCount := 0
		for _, existing := range allRuns {
			if existing.DossierID != nil || existing.Role != role {
				continue
			}
			priorCount++
			if existing.EndedAt == nil && existing.ID != ignoreRunID {
				return EnqueueResult{
					Queued:     false,
					WaitReason: domain.WaitNone,
					Cause:      "active run already exists",
				}, nil
			}
		}
		attemptNo = priorCount + 1
	} else {
		d, err := tx.Dossier(ctx, req.DossierID)
		if err != nil {
			return EnqueueResult{}, err
		}
		if d.State == domain.DossierParked || d.State == domain.DossierCancelled ||
			(!isShadow && !roleEligibleForState(role, d.State)) {
			return EnqueueResult{
				Queued:     false,
				WaitReason: domain.WaitNone,
				Cause:      "dossier state is not runnable for role",
			}, nil
		}

		if role != domain.RunAuditor && !isShadow {
			asks, err := tx.Asks(ctx, &d.ID)
			if err != nil {
				return EnqueueResult{}, err
			}
			if hasOpenAsk(asks, role, d) {
				return EnqueueResult{
					Queued:     false,
					WaitReason: domain.WaitHuman,
					Cause:      "open ask",
				}, nil
			}
		}

		blockedDeps, err := hasUnconfirmedDeps(ctx, tx, d.DependsOn)
		if err != nil {
			return EnqueueResult{}, err
		}
		if blockedDeps {
			return EnqueueResult{
				Queued:     false,
				WaitReason: domain.WaitDeps,
				Cause:      "unconfirmed dependency",
			}, nil
		}

		kr, err := tx.KeyResult(ctx, d.KRID)
		if err != nil {
			return EnqueueResult{}, err
		}
		if kr.Paused {
			return EnqueueResult{
				Queued:     false,
				WaitReason: domain.WaitL3,
				Cause:      "key result paused",
			}, nil
		}

		dossierRuns, err = tx.Runs(ctx, &d.ID)
		if err != nil {
			return EnqueueResult{}, err
		}
		for _, existing := range dossierRuns {
			if existing.EndedAt == nil && existing.Role == role && existing.IntentRev == d.Intent.Rev &&
				existing.ID != ignoreRunID && sameShadowScope(existing.ShadowProposalID, shadowProposalID) {
				return EnqueueResult{
					Queued:     false,
					WaitReason: domain.WaitNone,
					Cause:      "active run already exists",
				}, nil
			}
		}
		if role == domain.RunWorker && !opts.skipSessionlessBackoff {
			hold, err := sessionlessRetryHold(ctx, tx, d, now)
			if err != nil {
				return EnqueueResult{}, err
			}
			if hold {
				return EnqueueResult{
					Queued:     false,
					WaitReason: domain.WaitNone,
					Cause:      "sessionless worker failure backoff",
				}, nil
			}
		}
		dossierVal = d
		dossierPtr = &dossierVal
		attemptNo = len(d.Attempts) + 1
	}

	avoidRuntime := strings.TrimSpace(req.AvoidRuntime)
	if role == domain.RunReviewer && dossierPtr != nil {
		if UnsupportedReview(*dossierPtr, role) {
			return EnqueueResult{Cause: MultiRepoReviewUnsupported}, nil
		}
		if dossierPtr.Weight == domain.WeightLight {
			return EnqueueResult{
				Queued:     false,
				WaitReason: domain.WaitNone,
				Cause:      "light dossier schedules no reviewer",
			}, nil
		}
		delivered, err := hasDeliveryArtifact(ctx, tx, *dossierPtr)
		if err != nil {
			return EnqueueResult{}, err
		}
		if !delivered {
			return EnqueueResult{
				Queued:     false,
				WaitReason: domain.WaitNone,
				Cause:      "delivery artifact required before review",
			}, nil
		}
		if !isShadow {
			review, err := DeliveryReview(ctx, tx, *dossierPtr)
			if err != nil {
				return EnqueueResult{}, err
			}
			if review.Cleared || review.Failed {
				return EnqueueResult{Cause: "review already resolved for this delivery"}, nil
			}
		}
		if avoidRuntime == "" {
			avoidRuntime = workerRuntimeForRole(dossierRuns, dossierPtr.Intent.Rev, role)
		}
	} else if role == domain.RunAuditor && dossierPtr != nil && avoidRuntime == "" {
		avoidRuntime = workerRuntimeForRole(dossierRuns, dossierPtr.Intent.Rev, role)
	}

	if role == domain.RunMerge && dossierPtr != nil && req.ShadowProposalID == nil {
		review, err := DeliveryReview(ctx, tx, *dossierPtr)
		if err != nil {
			return EnqueueResult{}, err
		}
		if dossierPtr.Delivery == nil || !review.Cleared {
			return EnqueueResult{Cause: "delivery review has not cleared publication"}, nil
		}
	}

	reqTier := genome.RequestedTier(dossierVal, role, req.LowestEffort)
	budget, err := loadBudgetFacts(ctx, tx, dossierVal, now)
	if err != nil {
		return EnqueueResult{}, err
	}

	nodes, err := tx.Nodes(ctx)
	if err != nil {
		return EnqueueResult{}, err
	}
	pools := req.Pools
	if pools == nil {
		pools, err = tx.Pools(ctx, nil)
		if err != nil {
			return EnqueueResult{}, err
		}
	}

	// The quota circuit counts leased runs exactly as Pull does: without them a pool whose
	// remaining units are already taken would pass here and be rejected at lease time.
	active, err := tx.ActiveRuns(ctx)
	if err != nil {
		return EnqueueResult{}, err
	}
	inFlight := countInFlight(active)
	filtered := filterArms(nodes, pools, dossierPtr, role, reqTier, budget.capReached(dossierVal, role, isShadow), inFlight, now, req.LowestEffort, nil)
	if len(filtered.survivors) == 0 {
		return EnqueueResult{
			Queued:     false,
			WaitReason: filtered.waitReason,
			Cause:      filtered.cause,
		}, nil
	}

	pref := armPreferences{
		preferDiffRuntime: avoidRuntime,
		avoidPoolID:       opts.avoidPoolID,
		avoidNodeID:       opts.avoidNodeID,
		preferNodeID:      req.ResumeNodeID,
		inFlightByPool:    inFlight,
	}
	if req.FailoverFrom != nil && pref.avoidPoolID == "" {
		if prev, err := tx.Run(ctx, *req.FailoverFrom); err == nil {
			pref.avoidPoolID = prev.PoolID
			pref.avoidNodeID = prev.NodeID
		}
	}

	ranked, err := s.selectScoredArms(
		ctx, tx, dossierPtr, role, attemptNo, avoidRuntime, filtered.survivors, pref, now,
	)
	if err != nil {
		return EnqueueResult{}, err
	}
	selected := ranked[0]
	tier := selected.tierOr(reqTier)
	routerVer := selected.routerVersion()

	prov := req.Provenance
	if prov == "" {
		prov = domain.RunFromScheduled
	}

	policyVer := ""
	if isShadow {
		policyVer = "proposal:" + string(*shadowProposalID)
	} else if dossierPtr != nil && dossierPtr.PolicyPackVer != "" {
		policyVer = dossierPtr.PolicyPackVer
	} else if s.genome != nil {
		var tags []string
		if dossierPtr != nil {
			tags = dossierPtr.Tags
		}
		if bc, bcErr := s.genome.BriefContext(ctx, tx, "", role, tags); bcErr == nil && bc.PolicyPackVer != "" {
			policyVer = bc.PolicyPackVer
		} else if bcErr != nil && !errors.Is(bcErr, store.ErrNotFound) {
			return EnqueueResult{}, bcErr
		}
	}
	if policyVer == "" {
		policyVer = PolicyPackVer
	}

	var modelTier *string
	var effort string
	if !isDeterministicRole(role) && tier != "" {
		t := string(tier)
		modelTier = &t
		effort = selected.effort
	}
	var independence domain.ReviewerIndependence
	if role == domain.RunReviewer || role == domain.RunAuditor {
		if avoidRuntime != "" && selected.pool.Runtime != avoidRuntime {
			independence = domain.ReviewerCrossVendor
		} else {
			independence = domain.ReviewerSessionOnly
		}
	}

	failoverFrom := req.FailoverFrom
	if failoverFrom == nil && opts.failoverOnDiff != nil &&
		(opts.avoidPoolID != "" && selected.pool.ID != opts.avoidPoolID) {
		failoverFrom = opts.failoverOnDiff
	}

	triggerKind := strings.TrimSpace(req.TriggerKind)
	if isShadow && triggerKind == "" {
		triggerKind = "shadow"
	}

	var dossierIDPtr *domain.ID
	var intentRev domain.Revision
	if dossierPtr != nil {
		id := dossierPtr.ID
		dossierIDPtr = &id
		intentRev = dossierPtr.Intent.Rev
	}

	run := domain.Run{
		ID:                   s.ids.NewID(),
		DossierID:            dossierIDPtr,
		Role:                 role,
		Runtime:              selected.pool.Runtime,
		Model:                selected.model,
		ModelTier:            modelTier,
		Effort:               effort,
		LowestEffort:         req.LowestEffort,
		NodeID:               "",
		LeaseEpoch:           0,
		LeaseExpiresAt:       nil,
		SessionID:            req.ResumeSessionID,
		PoolID:               selected.pool.ID,
		ReviewerIndependence: independence,
		RouterStateVer:       routerVer,
		PolicyPackVer:        policyVer,
		IntentRev:            intentRev,
		ReservedCost:         budget.reservation(dossierVal, role, tier),
		StartedAt:            now,
		FailoverFrom:         failoverFrom,
		Provenance:           &prov,
		ShadowProposalID:     shadowProposalID,
		ShadowOfRunID:        shadowOfRunID,
		TriggerKind:          triggerKind,
		ResumeNodeID:         req.ResumeNodeID,
		ResumeRunID:          req.ResumeRunID,
		ResumeBriefDelta:     req.ResumeBriefDelta,
	}

	eventKind := domain.EventRunQueued
	detail := domain.EventDetail{RelatedIDs: []domain.ID{selected.pool.ID}, Changes: selected.routingExposure()}
	if req.TriggerFingerprint != "" {
		raw, err := json.Marshal(req.TriggerFingerprint)
		if err != nil {
			return EnqueueResult{}, err
		}
		detail.Changes = append(detail.Changes, domain.FieldChange{Field: "trigger_fingerprint", After: raw})
	}
	if req.BriefOverride != "" {
		raw, err := json.Marshal(req.BriefOverride)
		if err != nil {
			return EnqueueResult{}, err
		}
		detail.Changes = append(detail.Changes, domain.FieldChange{Field: "brief", After: raw})
	}
	if req.LowestEffort {
		// The runs table has no column for it, so the queued event is its durable record:
		// Pull and the lease brief read it back (queuedBrief) for a run loaded from the store.
		detail.Changes = append(detail.Changes, domain.FieldChange{Field: lowestEffortField, After: json.RawMessage("true")})
	}
	if run.FailoverFrom != nil {
		eventKind = domain.EventRunFailover
		detail.RelatedIDs = append(detail.RelatedIDs, *run.FailoverFrom)
		detail.ReasonCode = "failover"
	}
	ev := domain.AuditRow{
		EventID:    s.ids.NewID(),
		Kind:       eventKind,
		EntityKind: domain.EntityRun,
		EntityID:   run.ID,
		DossierID:  dossierIDPtr,
		Actor:      kernelPrincipal,
		At:         now,
		Detail:     detail,
	}
	if err := tx.InsertRun(ctx, run, ev); err != nil {
		return EnqueueResult{}, err
	}
	return EnqueueResult{
		Queued:     true,
		Run:        &run,
		WaitReason: domain.WaitNone,
	}, nil
}

func (s *scheduler) Pull(ctx context.Context, tx store.Tx, req PullRequest) (PullResult, error) {
	now := domain.UTC(req.Now)
	node, err := tx.Node(ctx, req.NodeID)
	if err != nil {
		return PullResult{}, err
	}
	if node.LostAt != nil {
		return PullResult{Leased: false}, nil
	}

	allPools := req.Pools
	if allPools == nil {
		allPools, err = tx.Pools(ctx, nil)
		if err != nil {
			return PullResult{}, err
		}
	}
	nodePools := make([]domain.PoolSnapshot, 0, len(allPools))
	for _, p := range allPools {
		if p.NodeID == req.NodeID {
			nodePools = append(nodePools, p)
		}
	}
	if len(nodePools) == 0 {
		return PullResult{Leased: false}, nil
	}

	// allRuns is every run still live team-wide (not ended): the in-flight pool counts and
	// the candidate queue below only ever care about runs that have not ended, and a
	// dossier's own ended history (attempt numbering, budget, path-claim exclusions) is
	// fetched separately, by dossier id, through loadDossierRuns -- so Pull never scans the
	// ledger's full terminal history on every call (SPEC §4.3's "reads only live state").
	allRuns, err := tx.ActiveRuns(ctx)
	if err != nil {
		return PullResult{}, err
	}
	inFlightByPool := countInFlight(allRuns)
	var queued []domain.Run
	for _, r := range allRuns {
		if t := req.Target; t != nil && (r.Role != t.Role || r.ShadowProposalID != nil ||
			r.DossierID == nil || *r.DossierID != t.DossierID || r.IntentRev != t.IntentRev) {
			continue
		}
		if isQueued(r) {
			queued = append(queued, r)
		}
	}
	if len(queued) == 0 {
		return PullResult{Leased: false}, nil
	}

	objectives, err := tx.Objectives(ctx)
	if err != nil {
		return PullResult{}, err
	}
	objPriority := make(map[domain.ID]int, len(objectives))
	for _, o := range objectives {
		objPriority[o.ID] = o.Priority
		if o.Emergency {
			objPriority[o.ID] = -1 // P0 outranks every ranked Objective (priorities are nonnegative)
		}
	}

	krs, err := tx.KeyResults(ctx)
	if err != nil {
		return PullResult{}, err
	}
	krByID := make(map[domain.ID]domain.KeyResult, len(krs))
	for _, kr := range krs {
		krByID[kr.ID] = kr
	}

	// Only non-terminal dossiers can ever own a queued or leased run (a confirmed or
	// cancelled dossier's runs are already ended), so this is the live set too (SPEC §4.3).
	dossiers, err := tx.ActiveDossiers(ctx)
	if err != nil {
		return PullResult{}, err
	}
	dossierByID := make(map[domain.ID]domain.Dossier, len(dossiers))
	for _, d := range dossiers {
		dossierByID[d.ID] = d
	}

	allClaims, err := tx.PathClaims(ctx, nil)
	if err != nil {
		return PullResult{}, err
	}

	// loadDossierRuns is the targeted, by-dossier-id lookup for the history Pull truly
	// needs per dossier (attempt numbering inputs, budget facts, merge retry/path-claim
	// history): a dossier accumulates a handful of attempts, never the ledger's full
	// terminal history, so this stays cheap and is cached per dossier within this call.
	dossierRunsCache := make(map[domain.ID][]domain.Run)
	loadDossierRuns := func(id domain.ID) ([]domain.Run, error) {
		if runs, ok := dossierRunsCache[id]; ok {
			return runs, nil
		}
		runs, err := tx.Runs(ctx, &id)
		if err != nil {
			return nil, err
		}
		dossierRunsCache[id] = runs
		return runs, nil
	}

	runPriority := func(r domain.Run) int {
		if r.DossierID != nil {
			if d, ok := dossierByID[*r.DossierID]; ok {
				if kr, ok := krByID[d.KRID]; ok {
					if prio, ok := objPriority[kr.ObjectiveID]; ok {
						return prio
					}
				}
			}
		}
		if strings.HasPrefix(r.ShardKey, "KR:") {
			krPart := strings.TrimPrefix(r.ShardKey, "KR:")
			if base, _, ok := strings.Cut(krPart, "#"); ok {
				krPart = base
			}
			if kr, ok := krByID[domain.ID(krPart)]; ok {
				if prio, ok := objPriority[kr.ObjectiveID]; ok {
					return prio
				}
			}
		} else if strings.HasPrefix(r.ShardKey, "O:") {
			oPart := strings.TrimPrefix(r.ShardKey, "O:")
			if prio, ok := objPriority[domain.ID(oPart)]; ok {
				return prio
			}
		}
		return math.MaxInt
	}

	itemPriority := func(r domain.Run) (int, bool) {
		if r.DossierID == nil {
			return 0, false
		}
		d, ok := dossierByID[*r.DossierID]
		if !ok || d.Priority == nil {
			return 0, false
		}
		return *d.Priority, true
	}

	hasEarlierLeasedWorker := make(map[domain.ID]bool)
	for _, r := range queued {
		if r.ShadowProposalID != nil || r.Role != domain.RunWorker || r.DossierID == nil {
			continue
		}
		if _, seen := hasEarlierLeasedWorker[*r.DossierID]; seen {
			continue
		}
		runs, err := loadDossierRuns(*r.DossierID)
		if err != nil {
			return PullResult{}, err
		}
		started := false
		for _, prev := range runs {
			if prev.Role == domain.RunWorker && prev.ShadowProposalID == nil && prev.LeaseEpoch > 0 {
				started = true
				break
			}
		}
		hasEarlierLeasedWorker[*r.DossierID] = started
	}

	// Rank puts merge, verifier, reviewer, item-scoped auditor, and continuing worker runs (for an
	// item with an earlier leased non-shadow worker run) at 0, an item's first worker run at 1, and
	// everything else (including audits and proposals without an item, and every shadow run) at 2.
	pullRank := func(r domain.Run) int {
		if r.ShadowProposalID != nil {
			return 2
		}
		switch r.Role {
		case domain.RunMerge, domain.RunVerifier, domain.RunReviewer:
			return 0
		case domain.RunAuditor:
			if r.DossierID != nil {
				return 0
			}
			return 2
		case domain.RunWorker:
			if r.DossierID != nil && hasEarlierLeasedWorker[*r.DossierID] {
				return 0
			}
			if r.DossierID != nil {
				return 1
			}
			return 2
		default:
			return 2
		}
	}

	// Dispatch order: emergency Objectives first, then Objective priority ascending, then coordinator runs ahead
	// of dossier work (and other runs without a dossier behind it), then item priority ascending (items without
	// a priority after items that have one), then started-work rank ascending, then run StartedAt ascending,
	// then dossier ID ascending, then run ID ascending (SPEC §4.3, §7.3).
	slices.SortFunc(queued, func(a, b domain.Run) int {
		pa, pb := runPriority(a), runPriority(b)
		if pa != pb {
			if pa < pb {
				return -1
			}
			return 1
		}
		ca, cb := a.Role == domain.RunCoordinator, b.Role == domain.RunCoordinator
		if ca != cb {
			if ca {
				return -1
			}
			return 1
		}
		ipa, hasA := itemPriority(a)
		ipb, hasB := itemPriority(b)
		if hasA != hasB {
			if hasA {
				return -1
			}
			return 1
		}
		if hasA && ipa != ipb {
			if ipa < ipb {
				return -1
			}
			return 1
		}
		ra, rb := pullRank(a), pullRank(b)
		if ra != rb {
			if ra < rb {
				return -1
			}
			return 1
		}
		if !a.StartedAt.Equal(b.StartedAt) {
			if a.StartedAt.Before(b.StartedAt) {
				return -1
			}
			return 1
		}
		var da, db string
		if a.DossierID != nil {
			da = string(*a.DossierID)
		}
		if b.DossierID != nil {
			db = string(*b.DossierID)
		}
		if da != db {
			if da == "" {
				return 1
			}
			if db == "" {
				return -1
			}
			return strings.Compare(da, db)
		}
		return strings.Compare(string(a.ID), string(b.ID))
	})

	var fleetNodes []domain.Node
	for _, run := range queued {
		// Node-side scheduling filters (SPEC §4, requirements 4 and 6): a merge-priority
		// slot asking OnlyRoles=[merge] never claims a model run in its place, and a node
		// already at its local verifier/probe cap excludes verifier so it is never leased
		// more of it than it can run.
		if len(req.OnlyRoles) > 0 && !slices.Contains(req.OnlyRoles, run.Role) {
			continue
		}
		if slices.Contains(req.ExcludeRoles, run.Role) {
			continue
		}
		var dossierPtr *domain.Dossier
		var workerRuntime string
		var changed []string // delivered paths a merge run claims instead of the hint
		var publicationComplete bool
		if run.DossierID != nil {
			d, ok := dossierByID[*run.DossierID]
			if !ok && run.ShadowProposalID != nil {
				// A shadow run deliberately targets its dossier regardless of terminal
				// state (SPEC §6.3: a replay can shadow an already-confirmed dossier), so
				// it is not in the live set above; fetch it directly, by id, instead.
				var derr error
				d, derr = tx.Dossier(ctx, *run.DossierID)
				if errors.Is(derr, store.ErrNotFound) {
					continue
				}
				if derr != nil {
					return PullResult{}, derr
				}
				ok = true
			}
			if !ok {
				continue
			}
			if UnsupportedReview(d, run.Role) || d.Intent.Rev != run.IntentRev ||
				(run.ShadowProposalID == nil && !roleEligibleForState(run.Role, d.State)) {
				continue
			}
			// Check the live delivery before even the stranded-verifier repair can write.
			if t := req.Target; t != nil && (d.Delivery == nil || d.Delivery.IntentRev != t.IntentRev ||
				d.Delivery.ArtifactSHA256 != t.ArtifactSHA256) {
				continue
			}
			if run.Role == domain.RunMerge && d.Delivery == nil {
				continue
			}
			if d.Delivery != nil && (run.Role == domain.RunMerge || run.Role == domain.RunVerifier) {
				reviewed, published, err := DeliveryProgress(ctx, tx, d)
				if err != nil {
					return PullResult{}, err
				}
				if !reviewed && run.ShadowProposalID == nil {
					// Safety net: a queued verifier or merge stranded on
					// an unreviewed delivery -- most often a rework the kernel's own queueing
					// missed -- must not wait on a reviewer run that nothing ever queues. Queue
					// it now, in this same transaction (K3). Enqueue's own active-run check
					// (reused, not duplicated here) makes this a no-op once a reviewer is already
					// queued or in flight for this delivery.
					if _, err := s.Enqueue(ctx, tx, EnqueueRequest{
						DossierID:  d.ID,
						Role:       domain.RunReviewer,
						Pools:      allPools,
						Now:        now,
						Provenance: domain.RunFromScheduled,
					}); err != nil {
						return PullResult{}, err
					}
				}
				if run.Role == domain.RunMerge && !reviewed {
					// Merge waits for both the review and the pre-merge verifier (dossier goal:
					// run the reviewer and the pre-merge verifier concurrently, merge waits for
					// both). The verifier below is no longer gated on review -- it is leased as
					// soon as it is queued, in parallel with the reviewer above -- only the
					// merge itself still waits here.
					continue
				}
				if run.Role == domain.RunVerifier && !published && !VerifierBeforeMerge(d) {
					continue
				}
				publicationComplete = published
				if run.Role == domain.RunMerge {
					dossierRuns, err := loadDossierRuns(d.ID)
					if err != nil {
						return PullResult{}, err
					}
					stop, err := MergeRetryStopReason(ctx, tx, d, dossierRuns)
					if err != nil {
						return PullResult{}, err
					}
					if stop != "" {
						continue
					}
					ready, err := MutationAllowsMerge(ctx, tx, d)
					if err != nil {
						return PullResult{}, err
					}
					if !ready {
						continue
					}
				}
			}
			if run.ShadowProposalID != nil {
				p, err := tx.Proposal(ctx, *run.ShadowProposalID)
				if err != nil {
					return PullResult{}, err
				}
				if p.State != domain.ProposalShadowing || !now.Before(p.ExpiresAt) ||
					d.State == domain.DossierParked || d.State == domain.DossierCancelled {
					continue
				}
			}
			if kr, ok := krByID[d.KRID]; ok && kr.Paused {
				continue
			}
			blockedDeps, err := hasUnconfirmedDeps(ctx, tx, d.DependsOn)
			if err != nil {
				return PullResult{}, err
			}
			if blockedDeps {
				continue
			}
			if run.Role != domain.RunAuditor && run.ShadowProposalID == nil {
				asks, err := tx.Asks(ctx, &d.ID)
				if err != nil {
					return PullResult{}, err
				}
				if hasOpenAsk(asks, run.Role, d) {
					continue
				}
			}
			if run.Role == domain.RunMerge && len(d.RepoTargets) == 1 {
				if changed, err = DeliveredPaths(ctx, tx, d); err != nil {
					return PullResult{}, err
				}
			}
			// Path claims only order merge runs against other merge runs (SPEC §4.9): a
			// worker's predicted claim is a guess made against an isolated worktree, and
			// reviewer/verifier claims never touch main, so none of those ever block a merge
			// lease — only an overlapping, still-running merge's exact delivered paths do.
			// activeMergeRunIDs (inside hasActivePathConflict) only needs runs that are still
			// live team-wide (allRuns); predictedPaths' exclusion of this dossier's own past
			// merge claims needs that dossier's full history, so the two are unioned here.
			if run.ShadowProposalID == nil && run.Role == domain.RunMerge {
				dossierRuns, err := loadDossierRuns(d.ID)
				if err != nil {
					return PullResult{}, err
				}
				conflictRuns := append(slices.Clone(allRuns), dossierRuns...)
				if hasActivePathConflict(d, run.ID, allClaims, changed, conflictRuns) {
					continue
				}
			}
			if run.Role == domain.RunReviewer || run.Role == domain.RunAuditor {
				dossierRuns, err := loadDossierRuns(d.ID)
				if err != nil {
					return PullResult{}, err
				}
				workerRuntime = workerRuntimeForRole(dossierRuns, d.Intent.Rev, run.Role)
			}
			dCopy := d
			dossierPtr = &dCopy
		}

		var dossier domain.Dossier
		if dossierPtr != nil {
			dossier = *dossierPtr
		}
		isShadow := run.ShadowProposalID != nil
		if err := restoreLowestEffort(ctx, tx, &run); err != nil {
			return PullResult{}, err
		}
		tier := leaseTier(dossierPtr, run)
		priced := dossierPtr != nil || domain.MetaRole(run.Role)
		var budget BudgetFacts
		if priced {
			if dossierPtr != nil {
				// Budget's dossier usage (tokens, wall) is this one dossier's own run
				// history, a targeted by-id lookup rather than the whole ledger (SPEC §4.3);
				// the team-wide rolling spend NewBudgetFacts also computes is not read here —
				// capReached below only ever consults the per-dossier usage.
				dossierRuns, err := loadDossierRuns(dossierPtr.ID)
				if err != nil {
					return PullResult{}, err
				}
				budget = NewBudgetFacts([]domain.Dossier{dossier}, dossierRuns, now, run.ID)
			}
			if budget.capReached(dossier, run.Role, isShadow) != "" {
				continue
			}
		}
		if fleetNodes == nil {
			fleetNodes, err = tx.Nodes(ctx)
			if err != nil {
				return PullResult{}, err
			}
		}
		exclude, err := triggeredExclusions(ctx, tx, run)
		if err != nil {
			return PullResult{}, err
		}
		filtered := filterArms(fleetNodes, allPools, dossierPtr, run.Role,
			tier, "", inFlightByPool, now, run.LowestEffort, exclude)
		filtered.survivors = slices.DeleteFunc(filtered.survivors, func(c armCandidate) bool {
			return c.node.ID != node.ID
		})
		if len(filtered.survivors) == 0 {
			continue
		}
		pref := armPreferences{preferDiffRuntime: workerRuntime, inFlightByPool: inFlightByPool}
		selected, preserved := preserveQueuedArm(filtered.survivors, run)
		if !preserved {
			if waitingForQuotaReset(fleetNodes, allPools, dossierPtr, run, tier, inFlightByPool, now, exclude) {
				continue
			}
			attemptNo := len(dossier.Attempts) + 1
			if dossierPtr == nil {
				for _, prior := range allRuns {
					if prior.DossierID == nil && prior.Role == run.Role &&
						(prior.StartedAt.Before(run.StartedAt) || (prior.StartedAt.Equal(run.StartedAt) && prior.ID < run.ID)) {
						attemptNo++
					}
				}
			}
			ranked, err := s.selectScoredArms(ctx, tx, dossierPtr, run.Role, attemptNo, workerRuntime,
				filtered.survivors, pref, now)
			if err != nil {
				return PullResult{}, err
			}
			if len(ranked) == 0 {
				continue
			}
			selected = ranked[0]
		}

		expires := now.Add(LeaseTTL)
		leased := run
		if priced {
			leased.ReservedCost = budget.reservation(dossier, run.Role, selected.tierOr(tier))
		}
		if !preserved {
			leased.RouterStateVer = selected.routerVersion()
		}
		leased.NodeID = req.NodeID
		leased.LeaseEpoch = 1
		nonce := string(s.ids.NewID())
		leased.LeaseNonceHash = LeaseNonceHash(nonce)
		leased.LeaseExpiresAt = &expires
		// Baseline run_silent's clock at grant, not nil, so a run that never streams a
		// single adapter event is still caught once it has run silent that long (SPEC
		// §5.1, §8.3); a later heartbeat only ever moves this forward.
		leased.LastEventAt = &now
		leased.PoolID = selected.pool.ID
		leased.Runtime = selected.pool.Runtime
		if isDeterministicRole(leased.Role) {
			leased.Model = nil
			leased.ModelTier = nil
			leased.Effort = ""
		} else {
			leased.Model = selected.model
			t := string(selected.tier)
			leased.ModelTier = &t
			leased.Effort = selected.effort
		}
		// A session belongs to the runtime that made it; the runtime can still have changed
		// since the run was queued, so decide here (SPEC §8.7). The node, predecessor run and
		// delta stay, so the node reuses the worktree and starts a new session.
		if leased.SessionID != "" && leased.ResumeRunID != "" {
			pred, err := tx.Run(ctx, leased.ResumeRunID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return PullResult{}, err
			}
			if err != nil || pred.Runtime != leased.Runtime {
				leased.SessionID = ""
			}
		}
		if leased.Role == domain.RunReviewer || leased.Role == domain.RunAuditor {
			if workerRuntime != "" && selected.pool.Runtime != workerRuntime {
				leased.ReviewerIndependence = domain.ReviewerCrossVendor
			} else {
				leased.ReviewerIndependence = domain.ReviewerSessionOnly
			}
		}

		leaseEv := domain.AuditRow{
			EventID:    s.ids.NewID(),
			Kind:       domain.EventRunLeased,
			EntityKind: domain.EntityRun,
			EntityID:   leased.ID,
			DossierID:  leased.DossierID,
			Actor:      domain.Principal{ID: req.NodeID, Kind: domain.PrincipalNode},
			At:         now,
			Detail:     domain.EventDetail{RelatedIDs: []domain.ID{selected.pool.ID}},
		}
		if !preserved {
			leaseEv.Detail.Changes = selected.routingExposure()
		}
		if run.PoolID != "" && run.PoolID != leased.PoolID {
			if i := slices.IndexFunc(allPools, func(p domain.PoolSnapshot) bool { return p.ID == run.PoolID }); i >= 0 &&
				!poolCircuitEligible(allPools[i], inFlightByPool[run.PoolID], now) {
				leaseEv.Detail.ReasonCode = string(RejectQuota)
				leaseEv.Detail.RelatedIDs = append(leaseEv.Detail.RelatedIDs, run.PoolID)
			}
		}
		if dossierPtr != nil && dossierPtr.Delivery != nil &&
			(leased.Role == domain.RunReviewer || leased.Role == domain.RunMerge || leased.Role == domain.RunVerifier) {
			leaseEv.Detail.ArtifactHashes = []domain.Hash{dossierPtr.Delivery.ArtifactSHA256}
		}
		var publishedTargets map[domain.ID]string
		if leased.Role == domain.RunVerifier && publicationComplete && len(dossierPtr.RepoTargets) > 0 {
			matches, err := DeliveryRuns(ctx, tx, *dossierPtr)
			if err != nil {
				return PullResult{}, err
			}
			publishedTargets, err = PublishedTargets(ctx, tx, *dossierPtr, matches)
			if err != nil {
				return PullResult{}, err
			}
			if VerifierBeforeMerge(*dossierPtr) {
				if oid := PublishedMarker(*dossierPtr, publishedTargets); oid != "" {
					encoded, _ := json.Marshal(oid)
					leaseEv.Detail.Changes = append(leaseEv.Detail.Changes, domain.FieldChange{Field: verifierPublishedOID, After: encoded})
				}
			}
		}
		if err := tx.UpdateRun(ctx, 0, leased, leaseEv); err != nil {
			return PullResult{}, err
		}

		var claims []domain.PathClaim
		if dossierPtr != nil && leased.ShadowProposalID == nil && (leased.Role == domain.RunWorker || leased.Role == domain.RunMerge) {
			dossierRuns, err := loadDossierRuns(dossierPtr.ID)
			if err != nil {
				return PullResult{}, err
			}
			mergeRunIDs := MergeRunIDs(dossierRuns)
			for _, target := range dossierPtr.RepoTargets {
				claim := domain.PathClaim{
					ID:        s.ids.NewID(),
					RepoID:    target.RepoID,
					DossierID: dossierPtr.ID,
					RunID:     leased.ID,
					Paths:     predictedPaths(dossierPtr.ID, target, allClaims, changed, mergeRunIDs),
					ClaimedAt: now,
				}
				claimEv := domain.AuditRow{
					EventID:    s.ids.NewID(),
					Kind:       domain.EventPathClaimed,
					EntityKind: domain.EntityPathClaim,
					EntityID:   claim.ID,
					DossierID:  &dossierPtr.ID,
					Actor:      kernelPrincipal,
					At:         now,
					Detail:     domain.EventDetail{RelatedIDs: []domain.ID{leased.ID, target.RepoID}},
				}
				if err := tx.InsertPathClaim(ctx, claim, claimEv); err != nil {
					return PullResult{}, err
				}
				claims = append(claims, claim)
			}
		}

		repoIDs, baseRefs, deliverySHA256s, err := leaseTargets(ctx, tx, dossierPtr, leased)
		if err != nil {
			return PullResult{}, err
		}
		var reviewChangedPaths []string
		if dossierPtr != nil && leased.Role == domain.RunReviewer {
			if reviewChangedPaths, err = DeliveredPaths(ctx, tx, *dossierPtr); err != nil {
				return PullResult{}, err
			}
		}
		brief, err := s.renderLeaseBrief(ctx, tx, dossierPtr, leased, baseRefs, publishedTargets, reviewChangedPaths)
		if err != nil {
			return PullResult{}, err
		}
		if dossierPtr != nil && leased.Role == domain.RunWorker {
			brief, err = foldPendingLiveMessages(ctx, tx, dossierPtr.ID, brief, now)
			if err != nil {
				return PullResult{}, err
			}
		}
		var reviewArtifact domain.Hash
		if leased.Role == domain.RunReviewer && dossierPtr != nil && dossierPtr.Delivery != nil {
			reviewArtifact = dossierPtr.Delivery.ArtifactSHA256
		}
		var wallCap *time.Duration
		if dossierPtr != nil {
			wallCap = dossierPtr.Budget.WallCap
		}
		return PullResult{
			Leased:          true,
			Run:             &leased,
			LeaseNonce:      nonce,
			Brief:           brief,
			PathClaims:      claims,
			RepoIDs:         repoIDs,
			BaseRefs:        baseRefs,
			DeliverySHA256s: deliverySHA256s,
			ReviewArtifact:  reviewArtifact,
			ChangedPaths:    reviewChangedPaths,
			WallCap:         wallCap,
		}, nil
	}

	return PullResult{Leased: false}, nil
}

func (s *scheduler) releaseRunPathClaims(ctx context.Context, tx store.Tx, runID domain.ID, reason string, now time.Time) error {
	claims, err := tx.PathClaims(ctx, nil)
	if err != nil {
		return err
	}
	slices.SortFunc(claims, func(a, b domain.PathClaim) int {
		return strings.Compare(string(a.ID), string(b.ID))
	})
	for _, c := range claims {
		if c.RunID != runID || c.ReleasedAt != nil {
			continue
		}
		relAt := now
		if relAt.Before(c.ClaimedAt) {
			relAt = c.ClaimedAt
		}
		ev := domain.AuditRow{
			EventID:    s.ids.NewID(),
			Kind:       domain.EventPathReleased,
			EntityKind: domain.EntityPathClaim,
			EntityID:   c.ID,
			DossierID:  &c.DossierID,
			Actor:      kernelPrincipal,
			At:         relAt,
			Detail:     domain.EventDetail{RelatedIDs: []domain.ID{runID}, ReasonCode: reason},
		}
		if err := tx.ReleasePathClaim(ctx, c.ID, relAt, ev); err != nil {
			return err
		}
	}
	return nil
}

func (s *scheduler) HeartbeatExpiry(ctx context.Context, tx store.Tx, pools []domain.PoolSnapshot, now time.Time) ([]ExpiryResult, error) {
	now = domain.UTC(now)
	runs, err := tx.Runs(ctx, nil)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(runs, func(a, b domain.Run) int {
		return strings.Compare(string(a.ID), string(b.ID))
	})

	var results []ExpiryResult
	attemptOffset := make(map[domain.ID]int)
	var unknownRuns map[domain.ID]bool

	for _, run := range runs {
		// In-process runs have no lease expiry.
		if run.EndedAt != nil || run.LeaseEpoch <= 0 || run.LeaseExpiresAt == nil {
			continue
		}
		if now.Before(*run.LeaseExpiresAt) {
			continue
		}

		oldEpoch := run.LeaseEpoch
		ended := now
		if ended.Before(run.StartedAt) {
			ended = run.StartedAt
		}
		if unknownRuns == nil {
			effects, err := tx.SideEffects(ctx, nil)
			if err != nil {
				return nil, err
			}
			unknownRuns = make(map[domain.ID]bool)
			for _, effect := range effects {
				if effect.State == domain.SideEffectOutcomeUnknown {
					unknownRuns[effect.RunID] = true
				}
			}
		}
		outcome := domain.RunLeaseLost
		if unknownRuns[run.ID] {
			outcome = domain.RunOutcomeUnknown
		}

		lost := run
		lost.LeaseEpoch = oldEpoch + 1
		lost.EndedAt = &ended
		lost.Outcome = &outcome

		ev := domain.AuditRow{
			EventID:    s.ids.NewID(),
			Kind:       domain.EventRunLeaseLost,
			EntityKind: domain.EntityRun,
			EntityID:   lost.ID,
			DossierID:  lost.DossierID,
			Actor:      kernelPrincipal,
			At:         now,
			Detail:     domain.EventDetail{ReasonCode: "lease_expired"},
		}
		if err := tx.UpdateRun(ctx, oldEpoch, lost, ev); err != nil {
			return nil, err
		}
		if err := s.releaseRunPathClaims(ctx, tx, lost.ID, "lease_expired", now); err != nil {
			return nil, err
		}

		fc := domain.FailureEnvironment
		hypothesis := "lease expired without heartbeat"
		if isSessionlessWorkerFailure(lost) {
			hypothesis = sessionlessWorkerFailureHypothesis
		}
		attempt := domain.Attempt{
			AttemptNo:           1,
			IntentRev:           lost.IntentRev,
			RunIDs:              []domain.ID{lost.ID},
			ArtifactHashes:      []domain.Hash{},
			Verification:        domain.Verification{Result: domain.VerificationFail, EvidenceRefs: []string{string(ev.EventID)}},
			FailureClass:        &fc,
			RootCauseRef:        string(ev.EventID),
			LearnedHypothesis:   hypothesis,
			CountsAgainstBudget: fc.ConsumesBudget(),
			RouterStateVer:      lost.RouterStateVer,
			PolicyPackVer:       lost.PolicyPackVer,
			DecidedBy:           kernelPrincipal,
		}
		if attempt.RouterStateVer == "" {
			attempt.RouterStateVer = RouterStateVer
		}
		if attempt.PolicyPackVer == "" {
			attempt.PolicyPackVer = PolicyPackVer
		}

		var requeued *domain.Run
		var openPoolID *domain.ID
		var leaseLossStop string
		if lost.DossierID != nil && lost.ShadowProposalID == nil && lost.Role != domain.RunAuditor {
			d, err := tx.Dossier(ctx, *lost.DossierID)
			if err != nil {
				return nil, err
			}
			attemptOffset[d.ID]++
			attempt.AttemptNo = len(d.Attempts) + attemptOffset[d.ID]
			attempt.Approach = d.Approach
			if outcome == domain.RunLeaseLost && d.Intent.Rev == lost.IntentRev &&
				!domain.TerminalState(d.State) && d.State != domain.DossierParked {
				requeued, openPoolID, leaseLossStop, err = s.requeueAfterLeaseLoss(ctx, tx, d, lost, pools, now)
				if err != nil {
					return nil, err
				}
			}
		}

		results = append(results, ExpiryResult{
			LostRun:       lost,
			Attempt:       attempt,
			RequeuedRun:   requeued,
			OpenPoolID:    openPoolID,
			LeaseLossStop: leaseLossStop,
		})
	}

	return results, nil
}

// requeueAfterLeaseLoss re-queues a run whose lease expired without the node
// completing it. Because lease_lost re-dispatches without consuming rework budget
// (SPEC §8.4), nothing else bounds a dossier stuck repeatedly losing its lease on
// the same broken arm (SPEC §4.5's "3 consecutive environment failures" circuit
// breaker never trips here: HeartbeatExpiry builds its own attempt and historically
// bypassed it entirely). Once consecutive lease_lost attempts hit the threshold,
// mark that pool unavailable (domain.PoolUnavailableRepeatedLeaseLoss): a soft
// per-enqueue preference is not enough, because any node that still owns the pool
// would simply re-grant it on its own next Pull, so routing needs a hard,
// persistent exclusion any node's Pull sees too. (This is not a credential/quota
// incident, so it does not open the pool's Circuit — SPEC §8.5 reserves that for a
// reported quota/auth failure.) With the pool excluded, routing re-queues to a
// different eligible arm on its own; with none left, it holds, with a reason,
// instead of leasing the same doomed arm again. OpenPoolID (reusing the name the
// receipt-error path returns for the analogous quota case) tells the kernel caller
// which pool to persist as unavailable.
func (s *scheduler) requeueAfterLeaseLoss(
	ctx context.Context, tx store.Tx, d domain.Dossier, lost domain.Run, pools []domain.PoolSnapshot, now time.Time,
) (requeued *domain.Run, openPoolID *domain.ID, stop string, err error) {
	// A worker whose lease was lost, or that failed, before any session or token usage was
	// ever recorded never made it off the ground. Below, rerouting around a bad pool once
	// the 3-strike breaker trips is sound, but it lets a sessionless dossier cycle across
	// however many pools/nodes are eligible without ever parking (a 2026-12-16 incident:
	// ~270 runs over 9 hours, about every 2 minutes, while the fleet's
	// other arms sat idle). Cap the TOTAL streak independent of which pool got blamed each
	// time, parking through the same environment backoff/alert path once it is clearly not
	// a one-off (SPEC §4.5-§4.6, §8.4). enqueueInternal's own backoff gate (below the
	// threshold here) slows the retries that lead up to this cap.
	if isSessionlessWorkerFailure(lost) {
		if n := consecutiveSessionlessFailures(d.Attempts) + 1; n >= sessionlessFailureParkThreshold {
			return nil, nil, fmt.Sprintf("%d consecutive sessionless worker failures", n), nil
		}
	}

	consecutive := 1 // this attempt
	for i := len(d.Attempts) - 1; i >= 0; i-- {
		if a := d.Attempts[i]; a.FailureClass != nil && *a.FailureClass == domain.FailureEnvironment {
			consecutive++
		} else {
			break
		}
	}
	// A worker lost to a wall or lease-expiry timeout, not a dead node, is worth resuming:
	// copy its session and node forward as a hint (SPEC §8.7). Reviewer, verifier,
	// and merge runs are short and read-mostly, so only the worker carries one.
	var hint EnqueueRequest
	if lost.Role == domain.RunWorker && lost.SessionID != "" && lost.NodeID != "" {
		hint = EnqueueRequest{
			ResumeSessionID: lost.SessionID, ResumeNodeID: lost.NodeID, ResumeRunID: lost.ID,
			ResumeBriefDelta: fmt.Sprintf("Intent rev %d\nYour lease expired before you finished; resume where you left off.", d.Intent.Rev),
		}
	}
	// This reroute decision already bounds itself (a flagged pool, or nowhere left to
	// run): it must not also be held by the sessionless backoff gate below, which would
	// make enqueueInternal's Queued=false look like "no alternate arm" and park here
	// through the wrong reason text instead of leaving that to the dedicated check above.
	opts := enqueueOptions{skipSessionlessBackoff: true}
	if consecutive < environmentFailureCircuitThreshold || lost.PoolID == "" {
		req := hint
		req.DossierID, req.Role, req.Provenance, req.Pools, req.Now = d.ID, lost.Role, domain.RunFromScheduled, pools, now
		enq, err := s.enqueueInternal(ctx, tx, req, opts)
		if err != nil {
			return nil, nil, "", err
		}
		if enq.Queued {
			return enq.Run, nil, "", nil
		}
		return nil, nil, "", nil
	}

	pid := lost.PoolID
	flagged := slices.Clone(pools)
	for i := range flagged {
		if flagged[i].ID == pid {
			flagged[i].Unavailable = domain.PoolUnavailableRepeatedLeaseLoss
		}
	}
	stopReason := fmt.Sprintf("%d consecutive lease losses", consecutive)
	req := hint
	req.DossierID, req.Role, req.Provenance, req.Pools, req.Now = d.ID, lost.Role, domain.RunFromScheduled, flagged, now
	enq, err := s.enqueueInternal(ctx, tx, req, opts)
	if err != nil {
		return nil, nil, "", err
	}
	if enq.Queued {
		return enq.Run, &pid, "", nil
	}
	return nil, &pid, stopReason, nil
}

// isQueued reports a live run no node has leased yet.
func isQueued(r domain.Run) bool {
	return r.EndedAt == nil && r.LeaseEpoch == 0 && r.NodeID == ""
}

// countInFlight counts leased, live runs per pool: the quota circuit input (SPEC §4.3
// filter 4) every eligibility check shares, so enqueue never accepts a pool a lease rejects.
func countInFlight(runs []domain.Run) map[domain.ID]int {
	out := make(map[domain.ID]int)
	for _, r := range runs {
		if r.EndedAt == nil && r.LeaseEpoch > 0 && r.PoolID != "" {
			out[r.PoolID]++
		}
	}
	return out
}

// restoreLowestEffort puts back the rebase-only flag a run read from the store has lost
// (it lives on the queued event, not a runs column); without it a re-filter would ask for
// the role's normal tier and route a rebase rework as a full-tier worker.
func restoreLowestEffort(ctx context.Context, tx store.Reader, run *domain.Run) error {
	if run.Role != domain.RunWorker || run.LowestEffort || run.Provenance == nil || *run.Provenance != domain.RunFromRework {
		return nil
	}
	_, lowest, err := queuedBrief(ctx, tx, *run)
	run.LowestEffort = lowest
	return err
}

// leaseTier is the tier a queued run is re-filtered at when leased: the dossier's requested
// tier, or the run's own recorded tier for an unpriced system-scoped run.
func leaseTier(dossier *domain.Dossier, run domain.Run) domain.ModelTier {
	if dossier == nil && !domain.MetaRole(run.Role) && run.ModelTier != nil && *run.ModelTier != "" {
		return domain.ModelTier(*run.ModelTier)
	}
	var d domain.Dossier
	if dossier != nil {
		d = *dossier
	}
	return genome.RequestedTier(d, run.Role, run.LowestEffort)
}

// Reap reasons recorded on a queued run the reaper ends.
const (
	ReapNoEligiblePool  = "no_eligible_pool"
	ReapDossierTerminal = "dossier_terminal"
	poolReopenedReason  = "pool_reopened"
)

// waitingForQuotaReset reports whether a queued model run should stay with its pinned pool
// because that pool is closed for quota and its known reset time is within QuotaWaitWindow
// and not yet past QuotaWaitOverdueGrace (SPEC §8.5). Closures for any other reason
// (unavailable, lost node, auth, policy/capability/tier change) return false.
func waitingForQuotaReset(
	nodes []domain.Node,
	pools []domain.PoolSnapshot,
	dossier *domain.Dossier,
	run domain.Run,
	tier domain.ModelTier,
	inFlight map[domain.ID]int,
	now time.Time,
	exclude []string,
) bool {
	if isDeterministicRole(run.Role) || run.PoolID == "" {
		return false
	}
	idx := slices.IndexFunc(pools, func(p domain.PoolSnapshot) bool { return p.ID == run.PoolID })
	if idx < 0 {
		return false
	}
	pool := pools[idx]
	if pool.Unavailable != "" || pool.ResetsAt == nil {
		return false
	}
	if (!broker.CircuitBlocked(pool, now) && pool.Circuit != domain.CircuitOpen) ||
		poolCircuitEligible(pool, inFlight[pool.ID], now) {
		return false
	}
	reset := domain.UTC(*pool.ResetsAt)
	if reset.After(now.Add(QuotaWaitWindow)) || !now.Before(reset.Add(QuotaWaitOverdueGrace)) {
		return false
	}
	probePools := slices.Clone(pools)
	probePools[idx].Circuit = domain.CircuitClosed
	probePools[idx].ProbeOK = nil
	probePools[idx].RetryAt = nil
	probePools[idx].RemainingUnits = domain.Reading[int]{}
	probePools[idx].RemainingFraction = domain.Reading[float64]{}
	unblocked := filterArms(nodes, probePools, dossier, run.Role, tier, "", nil, now, run.LowestEffort, exclude)
	_, ok := preserveQueuedArm(unblocked.survivors, run)
	return ok
}

// Unleasable is a queued run no Pull can ever lease, and why; the kernel ends it.
type Unleasable struct {
	Run    domain.Run
	Reason string
}

// ReapUnleasableQueuedRuns re-checks every queued run against lease-time eligibility over the
// whole fleet (SPEC §4.3). A run whose pinned arm no longer survives is re-routed in place to
// the top-ranked surviving arm. A run that can never lease is returned for the kernel to end:
// its dossier is terminal (Pull only reads live dossiers), or a static filter (data policy,
// node declaration, capabilities, tier or tag suitability) leaves no arm anywhere. Quota and
// node outages recover on their own, so they leave the run queued. Coordinator runs belong to
// the coord shard lifecycle, and shadow runs target terminal dossiers on purpose; both are skipped.
func (s *scheduler) ReapUnleasableQueuedRuns(ctx context.Context, tx store.Tx, pools []domain.PoolSnapshot, now time.Time) ([]Unleasable, error) {
	now = domain.UTC(now)
	active, err := tx.ActiveRuns(ctx)
	if err != nil {
		return nil, err
	}
	nodes, err := tx.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	if pools == nil {
		if pools, err = tx.Pools(ctx, nil); err != nil {
			return nil, err
		}
	}
	inFlight := countInFlight(active)
	var out []Unleasable
	for _, run := range active {
		if !isQueued(run) || run.ShadowProposalID != nil || run.Role == domain.RunCoordinator {
			continue
		}
		var dossier *domain.Dossier
		var dossierRuns []domain.Run
		if run.DossierID != nil {
			d, err := tx.Dossier(ctx, *run.DossierID)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if domain.TerminalState(d.State) {
				out = append(out, Unleasable{Run: run, Reason: ReapDossierTerminal})
				continue
			}
			if UnsupportedReview(d, run.Role) {
				out = append(out, Unleasable{Run: run, Reason: MultiRepoReviewUnsupported})
				continue
			}
			if dossierRuns, err = tx.Runs(ctx, &d.ID); err != nil {
				return nil, err
			}
			dossier = &d
		}
		if isDeterministicRole(run.Role) {
			continue // not pinned to a model
		}
		if err := restoreLowestEffort(ctx, tx, &run); err != nil {
			return nil, err
		}
		tier := leaseTier(dossier, run)
		filtered := filterArms(nodes, pools, dossier, run.Role, tier, "", inFlight, now, run.LowestEffort, nil)
		if _, ok := preserveQueuedArm(filtered.survivors, run); ok {
			continue
		}
		if waitingForQuotaReset(nodes, pools, dossier, run, tier, inFlight, now, nil) {
			continue
		}
		if len(filtered.survivors) == 0 {
			if filtered.rejection != RejectNoPool && filtered.rejection != RejectQuota {
				out = append(out, Unleasable{Run: run, Reason: ReapNoEligiblePool})
			}
			continue
		}
		var workerRuntime string
		attemptNo := 1
		if dossier != nil {
			attemptNo = len(dossier.Attempts) + 1
			if run.Role == domain.RunReviewer || run.Role == domain.RunAuditor {
				workerRuntime = workerRuntimeForRole(dossierRuns, dossier.Intent.Rev, run.Role)
			}
		}
		ranked, err := s.selectScoredArms(ctx, tx, dossier, run.Role, attemptNo, workerRuntime, filtered.survivors,
			armPreferences{preferDiffRuntime: workerRuntime, inFlightByPool: inFlight}, now)
		if err != nil {
			return nil, err
		}
		if len(ranked) == 0 {
			continue
		}
		if err := s.rerouteQueuedRun(ctx, tx, run, ranked[0], tier, ReapNoEligiblePool, now); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// RechooseMovedRuns re-evaluates queued model runs that were moved away from poolID since
// it last closed and were never leased, updating only runs whose chosen arm changes (SPEC §8.5).
func (s *scheduler) RechooseMovedRuns(ctx context.Context, tx store.Tx, poolID domain.ID, pools []domain.PoolSnapshot, now time.Time) error {
	now = domain.UTC(now)
	active, err := tx.ActiveRuns(ctx)
	if err != nil {
		return err
	}
	var queued []domain.Run
	for _, run := range active {
		if isQueued(run) && run.ShadowProposalID == nil && run.Role != domain.RunCoordinator && !isDeterministicRole(run.Role) {
			queued = append(queued, run)
		}
	}
	if len(queued) == 0 {
		return nil
	}
	rows, err := tx.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{
		domain.EventPoolCircuitOpened, domain.EventRunFailover,
	}})
	if err != nil {
		return err
	}
	openIdx := -1
	for i := len(rows) - 1; i >= 0; i-- {
		if rows[i].Kind == domain.EventPoolCircuitOpened && rows[i].EntityKind == domain.EntityPool && rows[i].EntityID == poolID {
			openIdx = i
			break
		}
	}
	if openIdx < 0 {
		return nil
	}
	openAt := rows[openIdx].At
	moved := make(map[domain.ID]bool)
	for _, row := range rows[openIdx+1:] {
		if row.Kind == domain.EventRunFailover && row.Detail.ReasonCode == ReapNoEligiblePool &&
			len(row.Detail.RelatedIDs) >= 2 && row.Detail.RelatedIDs[1] == poolID {
			moved[row.EntityID] = true
		}
	}
	for _, run := range queued {
		if moved[run.ID] || run.FailoverFrom == nil || run.StartedAt.Before(openAt) {
			continue
		}
		prev, err := tx.Run(ctx, *run.FailoverFrom)
		if err == nil && prev.PoolID == poolID {
			moved[run.ID] = true
		} else if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	if len(moved) == 0 {
		return nil
	}
	nodes, err := tx.Nodes(ctx)
	if err != nil {
		return err
	}
	if pools == nil {
		if pools, err = tx.Pools(ctx, nil); err != nil {
			return err
		}
	}
	inFlight := countInFlight(active)
	for _, run := range queued {
		if !moved[run.ID] {
			continue
		}
		var dossier *domain.Dossier
		var dossierRuns []domain.Run
		if run.DossierID != nil {
			d, err := tx.Dossier(ctx, *run.DossierID)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if domain.TerminalState(d.State) || UnsupportedReview(d, run.Role) {
				continue
			}
			if dossierRuns, err = tx.Runs(ctx, &d.ID); err != nil {
				return err
			}
			dossier = &d
		}
		if err := restoreLowestEffort(ctx, tx, &run); err != nil {
			return err
		}
		tier := leaseTier(dossier, run)
		filtered := filterArms(nodes, pools, dossier, run.Role, tier, "", inFlight, now, run.LowestEffort, nil)
		if len(filtered.survivors) == 0 {
			continue
		}
		var workerRuntime string
		attemptNo := 1
		if dossier != nil {
			attemptNo = len(dossier.Attempts) + 1
			if run.Role == domain.RunReviewer || run.Role == domain.RunAuditor {
				workerRuntime = workerRuntimeForRole(dossierRuns, dossier.Intent.Rev, run.Role)
			}
		}
		ranked, err := s.selectScoredArms(ctx, tx, dossier, run.Role, attemptNo, workerRuntime, filtered.survivors,
			armPreferences{preferDiffRuntime: workerRuntime, inFlightByPool: inFlight}, now)
		if err != nil {
			return err
		}
		if len(ranked) == 0 {
			continue
		}
		if _, same := preserveQueuedArm(ranked[:1], run); same {
			continue
		}
		if err := s.rerouteQueuedRun(ctx, tx, run, ranked[0], tier, poolReopenedReason, now); err != nil {
			return err
		}
	}
	return nil
}

// rerouteQueuedRun moves a queued run onto arm in place; the run stays queued.
func (s *scheduler) rerouteQueuedRun(ctx context.Context, tx store.Tx, run domain.Run, arm armCandidate, tier domain.ModelTier, reason string, now time.Time) error {
	oldPool := run.PoolID
	t := string(arm.tierOr(tier))
	run.PoolID, run.Runtime, run.Model, run.ModelTier, run.Effort = arm.pool.ID, arm.pool.Runtime, arm.model, &t, arm.effort
	run.RouterStateVer = arm.routerVersion()
	ev := domain.AuditRow{
		EventID:    s.ids.NewID(),
		Kind:       domain.EventRunFailover,
		EntityKind: domain.EntityRun,
		EntityID:   run.ID,
		DossierID:  run.DossierID,
		Actor:      kernelPrincipal,
		At:         now,
		Detail: domain.EventDetail{
			RelatedIDs: []domain.ID{arm.pool.ID, oldPool},
			ReasonCode: reason,
			Changes:    arm.routingExposure(),
		},
	}
	return tx.UpdateRun(ctx, 0, run, ev)
}

const (
	MergeScopeRejected = "merge_scope_rejected"
	MergeRetryLimit    = "merge_retry_limit"
	MergeBaseOIDField  = "merge_base_oid"
)

// environmentFailureCircuitThreshold is how many consecutive environment-class
// attempts a dossier may accumulate before the kernel parks it with a backoff
// rather than leasing another retry (SPEC §4.6).
const environmentFailureCircuitThreshold = 3

// sessionlessWorkerFailureHypothesis marks an attempt built from a worker run that ended
// (failed at launch, or lease_lost) without the node ever reporting a session or any token
// usage: never real progress on a broken arm, just noise from a node or launch that never
// came up. consecutiveSessionlessFailures recognizes the marker to count the streak
// (SPEC §4.5-§4.6, §8.4).
const sessionlessWorkerFailureHypothesis = "sessionless worker failure: no session or token usage recorded"

// sessionlessFailureParkThreshold is how many consecutive sessionless worker failures a
// dossier may accumulate before it is parked with an environment reason instead of leasing
// yet another doomed worker (SPEC §4.5-§4.6, §8.4).
const sessionlessFailureParkThreshold = 5

// sessionlessBackoffBase and sessionlessBackoffCap bound the delay enqueueInternal holds a
// worker dossier for between consecutive sessionless failures: doubling each time so a
// broken arm is not re-leased every sweep, capped so a repaired one is retried at least this
// often (SPEC §4.5-§4.6, §8.4).
const (
	sessionlessBackoffBase = 2 * time.Minute
	sessionlessBackoffCap  = 30 * time.Minute
)

// isSessionlessWorkerFailure reports whether run is a worker run that ended without the
// node ever reporting a session or any token usage (SPEC §4.5-§4.6, §8.4): a launch
// failure or a lease lost before the adapter ever started, as opposed to a worker that
// made real progress (a session, spend) before its lease was lost.
func isSessionlessWorkerFailure(run domain.Run) bool {
	return run.Role == domain.RunWorker && run.SessionID == "" && run.Tokens == nil
}

// consecutiveSessionlessFailures counts the dossier's most recent attempts that are
// sessionless worker failures, walking back from the newest attempt until one breaks the
// streak (SPEC §4.5-§4.6, §8.4).
func consecutiveSessionlessFailures(attempts []domain.Attempt) int {
	n := 0
	for i := len(attempts) - 1; i >= 0; i-- {
		a := attempts[i]
		if a.FailureClass == nil || *a.FailureClass != domain.FailureEnvironment ||
			a.LearnedHypothesis != sessionlessWorkerFailureHypothesis {
			break
		}
		n++
	}
	return n
}

// sessionlessRetryHold reports whether a worker enqueue for dossier d must still wait out
// the exponential backoff after its most recent streak of consecutive sessionless
// failures, keyed off when the streak's last run actually ended (SPEC §4.5-§4.6, §8.4).
func sessionlessRetryHold(ctx context.Context, tx store.Reader, d domain.Dossier, now time.Time) (bool, error) {
	n := consecutiveSessionlessFailures(d.Attempts)
	if n == 0 {
		return false, nil
	}
	last := d.Attempts[len(d.Attempts)-1]
	if len(last.RunIDs) == 0 {
		return false, nil
	}
	run, err := tx.Run(ctx, last.RunIDs[len(last.RunIDs)-1])
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if run.EndedAt == nil {
		return false, nil
	}
	return now.Before(run.EndedAt.Add(sessionlessBackoff(n))), nil
}

// sessionlessBackoff is the delay enqueueInternal holds a worker dossier for after n
// consecutive sessionless failures before granting it another lease. Up through the
// existing 3-strike breaker's own reroute window nothing new is added — those retries
// already pay for trying a fresh arm — then the wait doubles each additional failure,
// capped, instead of cycling through every remaining pool at full speed (SPEC §4.5-§4.6,
// §8.4).
func sessionlessBackoff(n int) time.Duration {
	if n < environmentFailureCircuitThreshold {
		return 0
	}
	d := sessionlessBackoffBase
	for i := environmentFailureCircuitThreshold; i < n; i++ {
		d *= 2
		if d >= sessionlessBackoffCap {
			return sessionlessBackoffCap
		}
	}
	return d
}

// ScopeRejectedText reports a broker validateScope failure carried in a receipt.
// The scope is a fixed configuration (repository and action are required); it is
// not an expired credential and not a quota miss.
func ScopeRejectedText(text string) bool {
	return strings.Contains(text, "credential scope rejected")
}

// SpeculativeMergeBackoffBase and SpeculativeMergeBackoffCap bound the delay the kernel
// holds a fresh merge run for after a speculative_merge_rejected fence rejection: doubling
// each consecutive rejection and capped, the same convention sessionlessBackoff and
// HostL3Backoff use (dossier goal, requirement 1).
const (
	SpeculativeMergeBackoffBase = 30 * time.Second
	SpeculativeMergeBackoffCap  = 15 * time.Minute
)

// SpeculativeMergeRunsPerHourLimit bounds how many speculative_merge_rejected merge runs in
// a row a dossier's current intent rev may accumulate before the kernel stops trusting the
// node's own race-vs-conflict guess -- merge.ReasonSpeculativeRejected is only ever a
// first-attempt guess the runner cannot tell apart from a real conflict (SPEC §4.9) -- and
// treats the streak itself as proof the delivery does not apply onto the current tip: a real
// conflict, not a race a fresh fetch would clear (dossier goal, requirement 2). Each requeue
// up to that point is already throttled by SpeculativeMergeBackoff, so bounding the streak
// also bounds how many of these a dossier can produce in any trailing hour (dossier goal,
// requirement 3).
const SpeculativeMergeRunsPerHourLimit = 8

// SpeculativeMergeBackoff is the delay the kernel holds a requeue for after n consecutive
// speculative_merge_rejected rejections on the dossier's current intent rev (dossier goal,
// requirement 1).
func SpeculativeMergeBackoff(n int) time.Duration {
	if n <= 0 {
		return 0
	}
	d := SpeculativeMergeBackoffBase
	for i := 1; i < n; i++ {
		d *= 2
		if d >= SpeculativeMergeBackoffCap {
			return SpeculativeMergeBackoffCap
		}
	}
	return d
}

// SpeculativeMergeRejectionStreak walks the dossier's merge-run fence-rejection events for
// its current intent rev, back from the newest, counting the unbroken run of
// merge.ReasonSpeculativeRejected rejections at the end: a committed merge, a proven
// merge.ReasonRebaseConflict, or any other reason ends the streak, the convention
// consecutiveSessionlessFailures uses for worker failures. lastAt is when the newest
// rejection in the streak was recorded ("" streak reports a zero time), so
// SpeculativeMergeRequeueBackoff can derive both the backoff hold and the per-hour guard
// from one pass with no new ledger state (dossier goal, requirements 1-3).
func SpeculativeMergeRejectionStreak(ctx context.Context, tx store.Reader, d domain.Dossier, runs []domain.Run) (streak int, lastAt time.Time, err error) {
	mergeRuns := make(map[domain.ID]bool)
	for _, run := range runs {
		if run.Role == domain.RunMerge && run.DossierID != nil && *run.DossierID == d.ID &&
			run.IntentRev == d.Intent.Rev && run.ShadowProposalID == nil {
			mergeRuns[run.ID] = true
		}
	}
	if len(mergeRuns) == 0 {
		return 0, time.Time{}, nil
	}
	rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{
		domain.EventSideEffectFenceRejected, domain.EventSideEffectCommitted,
	}})
	if err != nil {
		return 0, time.Time{}, err
	}
	for i := len(rows) - 1; i >= 0; i-- {
		row := rows[i]
		if len(row.Detail.RelatedIDs) == 0 || !mergeRuns[row.Detail.RelatedIDs[0]] {
			continue
		}
		if row.Kind == domain.EventSideEffectCommitted || row.Detail.ReasonCode != merge.ReasonSpeculativeRejected {
			break
		}
		streak++
		if lastAt.IsZero() {
			lastAt = row.At
		}
	}
	return streak, lastAt, nil
}

// SpeculativeMergeRequeueBackoff reports whether a merge run speculatively rejected on
// dossier d's current intent rev must still wait before the kernel requeues a fresh one, and
// whether the streak has grown long enough that it is time to stop requeuing altogether and
// treat it as a genuine conflict with the tip instead (dossier goal, requirements 1-3).
// conflict always implies !hold: once the streak is long enough to be a conflict, there is
// nothing left to wait out.
func SpeculativeMergeRequeueBackoff(ctx context.Context, tx store.Reader, d domain.Dossier, runs []domain.Run, now time.Time) (hold bool, conflict bool, err error) {
	streak, lastAt, err := SpeculativeMergeRejectionStreak(ctx, tx, d, runs)
	if err != nil || streak == 0 {
		return false, false, err
	}
	if streak >= SpeculativeMergeRunsPerHourLimit {
		return false, true, nil
	}
	return now.Before(lastAt.Add(SpeculativeMergeBackoff(streak))), false, nil
}

// MergeRetryStopReason checks failed merge runs for the current intent. The first
// stale-base rejection of each base per target is free when the fence recorded it.
func MergeRetryStopReason(ctx context.Context, tx store.Reader, d domain.Dossier, runs []domain.Run) (string, error) {
	failed := make(map[domain.ID]domain.AuditRow)
	for _, run := range runs {
		if run.Role == domain.RunMerge && run.DossierID != nil && *run.DossierID == d.ID &&
			run.IntentRev == d.Intent.Rev && run.ShadowProposalID == nil &&
			run.Outcome != nil && *run.Outcome == domain.RunFailed {
			failed[run.ID] = domain.AuditRow{}
		}
	}
	if len(failed) == 0 {
		return "", nil
	}

	rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{
		domain.EventRunCompleted, domain.EventSideEffectFenceRejected,
	}})
	if err != nil {
		return "", err
	}
	seenBases := make(map[[2]string]bool)
	failures := 0
	for _, row := range rows {
		switch row.Kind {
		case domain.EventRunCompleted:
			fence, ok := failed[row.EntityID]
			if !ok {
				continue
			}
			// Checks after completion cannot change the evidence for a finished run.
			delete(failed, row.EntityID)
			message := auditString(row, domain.ReceiptErrorMessageField)
			if ScopeRejectedText(message) {
				return MergeScopeRejected, nil
			}
			switch fence.Detail.ReasonCode {
			case domain.SideEffectAuthorizationRequired:
				if message == domain.SideEffectAuthorizationRequired {
					continue
				}
			case merge.ReasonStaleBase:
				base := auditString(fence, MergeBaseOIDField)
				key := [2]string{string(fence.EntityID), base}
				if domain.ValidOID(base) && !seenBases[key] {
					seenBases[key] = true
					continue
				}
			case merge.ReasonSpeculativeRejected:
				// The target moved out from under this candidate before it ever applied; the
				// kernel requeues the merge instead of reworking it (side_effects.go), and
				// every such rejection is free here, unlike stale_base's one-per-base carve-
				// out above, so a dossier caught behind a busy target is never pushed into a
				// human hold for retrying the same thing the runner already auto-rebases onto
				// (dossier goal: a speculative rejection must never count toward the limit).
				continue
			}
			failures++
		case domain.EventSideEffectFenceRejected:
			if len(row.Detail.RelatedIDs) == 0 {
				continue
			}
			id := row.Detail.RelatedIDs[0]
			if _, ok := failed[id]; ok {
				failed[id] = row
			}
		}
	}
	if failures+len(failed) >= ReworkEscalationThreshold {
		return MergeRetryLimit, nil
	}
	return "", nil
}

// MergeBaseOID returns the pre-publish target tip recorded on the dossier's first committed
// merge side effect, the base a fail_on_base verifier must compare against instead of
// guessing the delivery's first parent or current main (SPEC §3.4, K7). A dossier can commit
// more than one merge when an earlier delivery already landed and a reject or goal_acceptance
// steer sent it back for fix-forward rework: the base that still proves the whole changeset
// adds the behaviour is the tip before the dossier's *first* publish, not the most recent one
// (which, after that first merge, is on or past the delivery and would make the probe
// trivially pass "on base"). Rows read in commit order (store.Reader.Audit), so the first
// valid base found is the earliest. It is "" when no committed merge has recorded one yet.
func MergeBaseOID(ctx context.Context, tx store.Reader, dossierID domain.ID) (string, error) {
	rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: &dossierID, Kinds: []domain.EventKind{domain.EventSideEffectCommitted}})
	if err != nil {
		return "", err
	}
	for _, row := range rows {
		if base := auditString(row, MergeBaseOIDField); domain.ValidOID(base) {
			return base, nil
		}
	}
	return "", nil
}

func auditString(row domain.AuditRow, field string) string {
	for _, change := range row.Detail.Changes {
		if change.Field == field {
			var value string
			if json.Unmarshal(change.After, &value) == nil {
				return value
			}
		}
	}
	return ""
}

func (s *scheduler) ClassifyKernelFailure(ctx context.Context, tx store.Tx, req KernelFailureRequest) (KernelFailureResult, error) {
	now := domain.UTC(req.Now)
	var fc domain.FailureClass
	switch plugin.ErrorClass(strings.ToLower(strings.TrimSpace(req.ErrorClass))) {
	case plugin.ErrorEnvironment:
		fc = domain.FailureEnvironment
	case plugin.ErrorQuota, plugin.ErrorAuth:
		fc = domain.FailureQuota
	default:
		return KernelFailureResult{}, fmt.Errorf("dispatch: error class %q is not kernel-classified", req.ErrorClass)
	}

	// A scope rejection is configuration, whichever class the caller wrote on the
	// receipt. Classifying it as quota opened the pool circuit and retried forever.
	hypothesis := strings.TrimSpace(req.Reason)
	scopeRejected := ScopeRejectedText(hypothesis)
	if scopeRejected {
		fc = domain.FailureEnvironment
	}
	if hypothesis == "" {
		hypothesis = string(fc) + " failure"
	}

	if err := s.releaseRunPathClaims(ctx, tx, req.Run.ID, string(fc), now); err != nil {
		return KernelFailureResult{}, err
	}

	evidence := slices.Clone(req.Evidence)
	if evidence == nil {
		evidence = []string{}
	}
	rootCause := string(req.Run.ID)
	if len(evidence) > 0 {
		rootCause = evidence[0]
	}
	intentRev := req.Run.IntentRev
	if intentRev == 0 {
		intentRev = req.Dossier.Intent.Rev
	}
	routerVer := req.Run.RouterStateVer
	if routerVer == "" {
		routerVer = RouterStateVer
	}
	policyVer := req.Run.PolicyPackVer
	if policyVer == "" {
		policyVer = req.Dossier.PolicyPackVer
	}
	if policyVer == "" {
		policyVer = PolicyPackVer
	}

	hashes := []domain.Hash{}
	if req.Run.Role == domain.RunMerge && fc == domain.FailureEnvironment {
		if delivery := req.Dossier.Delivery; delivery != nil && delivery.IntentRev == req.Dossier.Intent.Rev && delivery.ArtifactSHA256 != "" {
			hashes = []domain.Hash{delivery.ArtifactSHA256}
		}
	}
	attempt := domain.Attempt{
		AttemptNo:           len(req.Dossier.Attempts) + 1,
		IntentRev:           intentRev,
		Approach:            req.Dossier.Approach,
		RunIDs:              []domain.ID{req.Run.ID},
		ArtifactHashes:      hashes,
		Verification:        domain.Verification{Result: domain.VerificationFail, EvidenceRefs: evidence},
		FailureClass:        &fc,
		RootCauseRef:        rootCause,
		LearnedHypothesis:   hypothesis,
		CountsAgainstBudget: fc.ConsumesBudget(),
		RouterStateVer:      routerVer,
		PolicyPackVer:       policyVer,
		DecidedBy:           kernelPrincipal,
	}

	res := KernelFailureResult{Attempt: attempt}

	var pools []domain.PoolSnapshot
	if req.Pools != nil {
		pools = slices.Clone(req.Pools)
	} else {
		var err error
		pools, err = tx.Pools(ctx, nil)
		if err != nil {
			return KernelFailureResult{}, err
		}
	}

	if fc == domain.FailureQuota && !scopeRejected && req.Run.PoolID != "" {
		pid := req.Run.PoolID
		res.OpenPoolID = &pid
		// Ensure the pool that just hit quota is treated as open during failover selection
		// even if the caller has not persisted the circuit transition yet.
		for i := range pools {
			if pools[i].ID == pid {
				pools[i].Circuit = domain.CircuitOpen
				if pools[i].RetryAt != nil && !now.Before(*pools[i].RetryAt) {
					pools[i].RetryAt = nil
				}
			}
		}
	}

	if scopeRejected {
		res.MergeRetryStop = MergeScopeRejected
	} else if req.Run.Role == domain.RunMerge {
		runs, err := tx.Runs(ctx, &req.Dossier.ID)
		if err != nil {
			return KernelFailureResult{}, err
		}
		res.MergeRetryStop, err = MergeRetryStopReason(ctx, tx, req.Dossier, runs)
		if err != nil {
			return KernelFailureResult{}, err
		}
	}
	// Environment failures never consume rework budget, so nothing else bounds a
	// persistently broken environment (a bad credential, an unreachable host): the
	// dossier would re-lease forever. Break the loop after enough consecutive
	// environment failures; the kernel parks with a backoff reactivation (SPEC §4.6).
	if fc == domain.FailureEnvironment {
		consecutive := 1 // this attempt
		for i := len(req.Dossier.Attempts) - 1; i >= 0; i-- {
			if a := req.Dossier.Attempts[i]; a.FailureClass != nil && *a.FailureClass == domain.FailureEnvironment {
				consecutive++
			} else {
				break
			}
		}
		if consecutive >= environmentFailureCircuitThreshold {
			res.EnvironmentStop = fmt.Sprintf("%d consecutive environment failures", consecutive)
		}
	}
	if req.Dossier.ID != "" && res.MergeRetryStop == "" && res.EnvironmentStop == "" {
		failoverFrom := req.Run.ID
		prov := domain.RunFromScheduled
		if req.Run.Provenance != nil && *req.Run.Provenance != "" {
			prov = *req.Run.Provenance
		}
		var reqFailover *domain.ID
		opts := enqueueOptions{
			ignoreRunID: req.Run.ID,
			avoidPoolID: req.Run.PoolID,
			avoidNodeID: req.Run.NodeID,
		}
		if fc == domain.FailureQuota {
			reqFailover = &failoverFrom
		} else {
			opts.failoverOnDiff = &failoverFrom
		}
		next := EnqueueRequest{
			DossierID:    req.Dossier.ID,
			Role:         req.Run.Role,
			FailoverFrom: reqFailover,
			Provenance:   prov,
			Pools:        pools,
			Now:          now,
		}
		if req.Silent && req.Run.NodeID != "" {
			// The hung session would hang again: carry the node and predecessor for the
			// worktree, but no session and no brief delta.
			next.ResumeNodeID, next.ResumeRunID = req.Run.NodeID, req.Run.ID
		}
		enq, err := s.enqueueInternal(ctx, tx, next, opts)
		if err != nil {
			return KernelFailureResult{}, err
		}
		if enq.Queued {
			res.RequeuedRun = enq.Run
		}
	}

	return res, nil
}

// leaseTargets resolves the typed repo metadata a node needs from L0 at grant time: the
// dossier's explicit repo IDs (sorted) and, for roles that branch a worktree, each
// repo's protected ref so a worker worktree is based on the actual merge target rather
// than the primary checkout's HEAD (SPEC §4.9; ProtectedRef resolves bindings and the
// default branch). Shadow runs are read-only and verifier/merge consume JSON inputs.
// leaseTargets resolves a lease's repo IDs and base refs, and, for a reviewer lease, the
// commit artifact its worktree must be checked out at instead of (SPEC §4.3; dossier
// id-BLHZTHEIH3VLZMVIAUEE6OS37D): a reviewer whose worktree stays on its base ref never
// sees the delivery it was leased to review, and a review drawn from that checkout is not
// a review result.
func leaseTargets(ctx context.Context, tx store.Reader, d *domain.Dossier, run domain.Run) ([]domain.ID, map[domain.ID]string, map[domain.ID]domain.Hash, error) {
	if d == nil {
		return nil, nil, nil, nil
	}
	var ids []domain.ID
	for _, t := range d.RepoTargets {
		ids = append(ids, t.RepoID)
	}
	slices.Sort(ids)
	if run.ShadowProposalID != nil || run.Role == domain.RunVerifier || run.Role == domain.RunMerge {
		return ids, nil, nil, nil
	}
	bases := ids
	if len(bases) == 0 {
		repos, err := tx.Repositories(ctx)
		if err != nil {
			return nil, nil, nil, err
		}
		for _, repo := range repos {
			bases = append(bases, repo.ID)
		}
	}
	refs := map[domain.ID]string{}
	for _, id := range bases {
		repo, err := tx.Repository(ctx, id)
		if err != nil {
			continue
		}
		if ref, err := ProtectedRef(repo, d.ID); err == nil {
			refs[id] = ref
		}
	}
	var deliveries map[domain.ID]domain.Hash
	if run.Role == domain.RunReviewer && d.Delivery != nil && d.Delivery.IntentRev == d.Intent.Rev {
		var err error
		if deliveries, err = reviewerDeliveryCommits(ctx, tx, *d, bases); err != nil {
			return nil, nil, nil, err
		}
	}
	return ids, refs, deliveries, nil
}

// reviewerDeliveryCommits resolves, per repository target, the commit artifact hash a
// reviewer's worktree must be checked out at: the single delivery artifact itself when the
// dossier has at most one repo target (mirroring renderLeaseBrief's RunVerifier case), or
// the per-repository manifest a multi-repo delivery recorded otherwise. Returns an empty map
// rather than guessing when neither names a commit for a target, so the caller (and then the
// node) treats a reviewer lease with no resolvable delivery commit as an environment failure
// rather than falling back to the base ref.
func reviewerDeliveryCommits(ctx context.Context, tx store.Reader, d domain.Dossier, bases []domain.ID) (map[domain.ID]domain.Hash, error) {
	out := map[domain.ID]domain.Hash{}
	if len(bases) == 1 {
		artifact, err := tx.Artifact(ctx, d.Delivery.ArtifactSHA256)
		if err != nil {
			return nil, err
		}
		if artifact.Type == domain.ArtifactCommit {
			out[bases[0]] = d.Delivery.ArtifactSHA256
		}
		return out, nil
	}
	repos, err := repositoryDeliveries(ctx, tx, d)
	if err != nil {
		return nil, err
	}
	for _, repo := range repos {
		out[repo.RepoID] = repo.CommitSHA256
	}
	return out, nil
}

// leanReadingNote is a fixed section every worker brief carries so a worker session does not
// burn its budget reading whole reference files or the full test suite before it has to:
// docs/SPEC.md alone is roughly 98KB, and most worker sessions need only a few of its sections.
const leanReadingNote = "Stay lean: read docs/SPEC.md and docs/DESIGN.md by grepping for the " +
	"sections you need, never load either whole. Run the named tests first with -run, then the " +
	"full suite once. Pipe long command output through tail.\n"

// renderLeaseBrief produces the reproducible fast-path input (SPEC §4.1, §4.5).
// The verifier and merge runner consume their inputs as JSON.
// baseRefs is the typed copy of the "Merge target" lines (see leaseTargets).
// foldPendingLiveMessages prepends a dossier's still-undelivered `teuet say` notes to a
// worker's brief and marks them delivered in the same transaction as the lease that
// carries them (SPEC §2.7): the fallback for a live message that
// never reached a running adapter, because none was active, the runtime declared no
// CapabilityInject, or the run ended first. Order is send order, oldest first.
func foldPendingLiveMessages(ctx context.Context, tx store.Tx, dossierID domain.ID, brief string, now time.Time) (string, error) {
	pending, err := tx.PendingLiveMessages(ctx, dossierID)
	if err != nil {
		return "", err
	}
	if len(pending) == 0 {
		return brief, nil
	}
	var lines []string
	ids := make([]domain.ID, 0, len(pending))
	for _, msg := range pending {
		if msg.Payload.Note != nil {
			lines = append(lines, *msg.Payload.Note)
		}
		ids = append(ids, msg.ID)
	}
	if err := tx.MarkLiveMessagesDelivered(ctx, ids, now); err != nil {
		return "", err
	}
	if len(lines) == 0 {
		return brief, nil
	}
	return strings.Join(lines, "\n") + "\n\n" + brief, nil
}

func (s *scheduler) renderLeaseBrief(ctx context.Context, tx store.Reader, d *domain.Dossier, run domain.Run, baseRefs map[domain.ID]string, published map[domain.ID]string, reviewChangedPaths []string) (string, error) {
	var payload any
	switch run.Role {
	case domain.RunVerifier:
		var verifier struct {
			DeliverySHA256 domain.Hash               `json:"delivery_sha256,omitempty"`
			CommitSHA256   domain.Hash               `json:"commit_sha256,omitempty"`
			RepoID         domain.ID                 `json:"repo_id,omitempty"`
			Checks         []domain.Check            `json:"checks,omitempty"`
			Published      map[domain.ID]string      `json:"published,omitempty"`
			Deliveries     map[domain.ID]domain.Hash `json:"deliveries,omitempty"`
			BaseRef        string                    `json:"base_ref,omitempty"`
			// MainHead tells the node to run a repeated post-merge check on the head of main.
			MainHead bool `json:"main_head,omitempty"`
		}
		if d != nil {
			mutationOnWorker := VerifierBeforeMerge(*d)
			beforeMerge := mutationOnWorker && len(published) == 0
			if d.Delivery != nil && d.Delivery.IntentRev == d.Intent.Rev {
				verifier.DeliverySHA256 = d.Delivery.ArtifactSHA256
				verifier.Published = published
				if len(d.RepoTargets) == 1 {
					verifier.RepoID = d.RepoTargets[0].RepoID
					artifact, err := tx.Artifact(ctx, verifier.DeliverySHA256)
					if err != nil {
						return "", err
					}
					if artifact.Type == domain.ArtifactCommit {
						verifier.CommitSHA256 = verifier.DeliverySHA256
					}
				} else if beforeMerge {
					// Several repositories: the verifier checks out each worker commit.
					repos, err := repositoryDeliveries(ctx, tx, *d)
					if err != nil {
						return "", err
					}
					verifier.Deliveries = map[domain.ID]domain.Hash{}
					for _, repo := range repos {
						verifier.Deliveries[repo.RepoID] = repo.CommitSHA256
					}
				}
			}
			for _, check := range d.Intent.Acceptance {
				if mutationOnWorker && !beforeMerge && check.Kind == domain.CheckMutation {
					continue
				}
				if check.Kind.IsCommand() || check.Kind == "" {
					verifier.Checks = append(verifier.Checks, check)
				}
			}
			if beforeMerge && verifier.CommitSHA256 != "" {
				// An earlier delivery on this same dossier may already have a committed merge
				// (a reject or goal_acceptance steer sent it back for fix-forward rework): the
				// protected ref now sits on or past that first merge, so a fail_on_base probe
				// run against it would find its named checks already passing there and never
				// prove the fix-forward's own change (SPEC §3.4, K7). Prefer the first merge's
				// recorded base when one exists; only a dossier with no committed merge yet
				// falls back to the protected ref (there is nothing else to compare against).
				base, err := MergeBaseOID(ctx, tx, d.ID)
				if err != nil {
					return "", err
				}
				if base == "" {
					repo, err := tx.Repository(ctx, verifier.RepoID)
					if err != nil {
						return "", err
					}
					base, err = ProtectedRef(repo, d.ID)
					if err != nil {
						return "", err
					}
				}
				verifier.BaseRef = base
			} else if !beforeMerge && verifier.CommitSHA256 != "" {
				// Post-merge: the protected ref has already moved to (or past) the delivery, so
				// it no longer names the pre-publish tip. Send the merge side effect's recorded
				// base instead of guessing the delivery's first parent, which for a multi-commit
				// delivery replayed onto the target is still one of the delivery's own commits
				// (SPEC §3.4, K7). Left empty when no base was recorded: the verifier plugin
				// reports fail_on_base inconclusive rather than guess one.
				//
				// A repetition of a failed post-merge check runs on main's head instead and
				// needs no base (SPEC §4.5).
				var err error
				if verifier.MainHead, err = repeatsPostMergeCheck(ctx, tx, *d); err != nil {
					return "", err
				}
				if !verifier.MainHead {
					if verifier.BaseRef, err = MergeBaseOID(ctx, tx, d.ID); err != nil {
						return "", err
					}
				}
			}
			if len(verifier.Checks) == 0 && !mutationOnWorker {
				verifier.Checks = d.Intent.Acceptance
			}
		} else {
			// Batch-suite run (SPEC §4, requirement 3): no dossier, no delivery to check
			// out -- it runs the team's own verifier scripts against the node's checkout
			// of main instead. sweepBatchSuite never enqueues one when there are none.
			_, policy, err := genome.ReadPolicyPack(ctx, tx, "")
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return "", err
			}
			for _, script := range policy.VerifierScripts {
				verifier.Checks = append(verifier.Checks, domain.Check{ID: script.ID, Kind: domain.CheckProbe, Required: true, Spec: script.Spec})
			}
		}
		payload = verifier
	case domain.RunMerge:
		batch, err := mergeLeaseBrief(ctx, tx, d)
		if err != nil {
			return "", err
		}
		payload = batch
	}
	if payload != nil {
		raw, err := json.Marshal(payload)
		return string(raw), err
	}

	var queued string
	var lowest bool
	if run.Role == domain.RunAuditor || run.Role == domain.RunProposer || run.Role == domain.RunCoordinator ||
		run.Role == domain.RunWorker && run.ShadowProposalID == nil {
		var err error
		if queued, lowest, err = queuedBrief(ctx, tx, run); err != nil {
			return "", err
		}
	}
	// A rebase-only rework (lowest effort, with the rebase steps as its queued brief) gets
	// those steps plus the targets and acceptance checks they name, not the full worker
	// brief: goal, prior attempts and role instructions would invite a fresh attempt.
	rebaseOnly := run.Role == domain.RunWorker && run.ShadowProposalID == nil && lowest && queued != ""
	if queued != "" && (run.Role == domain.RunAuditor || run.Role == domain.RunProposer || run.Role == domain.RunCoordinator) {
		if run.Role == domain.RunAuditor {
			return gateQueuedAuditBrief(ctx, tx, queued)
		}
		if run.Role == domain.RunCoordinator {
			return withIntentGuidance(ctx, tx, queued)
		}
		return queued, nil
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Policy: %s | Router: %s | Role: %s\n", run.PolicyPackVer, run.RouterStateVer, run.Role)
	if d == nil {
		fmt.Fprintf(&b, "Run: %s | Shard: %s\n", run.ID, run.ShardKey)
		return b.String(), nil
	}
	fmt.Fprintf(&b, "Dossier: %s (intent rev %d, weight %s)\n", d.ID, d.Intent.Rev, d.Weight)
	if !rebaseOnly {
		fmt.Fprintf(&b, "Goal: %s\n", d.Intent.Goal)
	}
	if strings.TrimSpace(d.Approach) != "" && !rebaseOnly {
		fmt.Fprintf(&b, "Approach: %s\n", d.Approach)
	}
	var notes []string
	if tx != nil && !rebaseOnly {
		var err error
		if notes, err = infoNotes(ctx, tx, d.ID); err != nil {
			return "", err
		}
	}
	if len(notes) > 0 {
		b.WriteString("Info notes (newest first):\n")
		for _, note := range notes {
			fmt.Fprintf(&b, "- %s\n", note)
		}
	}
	if len(d.RepoTargets) > 0 {
		b.WriteString("Repo targets:\n")
		targets := slices.Clone(d.RepoTargets)
		slices.SortFunc(targets, func(x, y domain.RepoTarget) int {
			return strings.Compare(string(x.RepoID), string(y.RepoID))
		})
		for _, t := range targets {
			hints := normalizePaths(t.PathsHint)
			if len(hints) == 0 {
				fmt.Fprintf(&b, "- %s: (whole repository)\n", t.RepoID)
			} else {
				fmt.Fprintf(&b, "- %s: %s\n", t.RepoID, strings.Join(hints, ", "))
			}
		}
	}
	shadow := run.ShadowProposalID != nil
	for _, id := range slices.Sorted(maps.Keys(baseRefs)) {
		fmt.Fprintf(&b, "Merge target %s: %s\n", id, baseRefs[id])
	}
	if run.Role == domain.RunReviewer {
		b.WriteString("Your worktree is checked out at the exact delivery commit, not the merge target above.\n")
		if len(reviewChangedPaths) > 0 {
			b.WriteString("Changed files in this delivery:\n")
			for _, p := range reviewChangedPaths {
				fmt.Fprintf(&b, "- %s\n", p)
			}
		}
		b.WriteString("Your review counts as evidence only if it cites file:line locations in the files this delivery changed. " +
			"If your worktree does not contain this delivery's changes, say so explicitly and stop instead of reviewing the base.\n" +
			"Keep your review prose and findings. End with exactly one standalone final line: " +
			"Review-Disposition: approve or Review-Disposition: request_changes (choose one).\n")
	}
	var shadowChecks []domain.Check
	if shadow {
		shadowChecks = slices.Clone(d.Intent.Acceptance)
	}

	if len(d.Intent.Acceptance) > 0 {
		b.WriteString("Acceptance checks:\n")
		for _, chk := range d.Intent.Acceptance {
			reqLabel := "optional"
			if chk.Required {
				reqLabel = "required"
			}
			fmt.Fprintf(&b, "- [%s] %s (%s): %s\n", reqLabel, chk.ID, chk.Kind, chk.Spec)
		}
	}
	if len(d.Attempts) > 0 && !rebaseOnly {
		b.WriteString("Prior attempts (hypotheses, not rules):\n")
		for _, a := range d.Attempts {
			fc := "none"
			if a.FailureClass != nil {
				fc = string(*a.FailureClass)
			}
			fmt.Fprintf(&b, "- #%d (intent rev %d, class=%s, verification=%s): %s\n",
				a.AttemptNo, a.IntentRev, fc, a.Verification.Result, a.LearnedHypothesis)
		}
	}
	if s.genome != nil && !rebaseOnly {
		bc, err := s.genome.BriefContext(ctx, tx, run.PolicyPackVer, run.Role, d.Tags)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return "", err
		}
		if bc.Template != "" {
			fmt.Fprintf(&b, "Role instructions:\n%s\n", bc.Template)
		}
		for _, ap := range bc.AntiPatterns {
			fmt.Fprintf(&b, "Avoid: %s\n", ap.Text)
		}
		for _, rule := range bc.GlobalRules {
			fmt.Fprintf(&b, "Rule: %s\n", rule.Text)
		}
		if run.Role == domain.RunAuditor {
			lenses, err := genome.LiveAuditLenses(ctx, tx, genome.AuditLensContents(bc.Lenses))
			if err != nil {
				return "", err
			}
			for _, lens := range lenses {
				fmt.Fprintf(&b, "Lens %s: %s\n", lens.Name, lens.Prompt)
			}
		} else {
			for _, lens := range bc.Lenses {
				fmt.Fprintf(&b, "Lens %s: %s\n", lens.Name, lens.Prompt)
			}
		}
		if len(bc.VerifierScripts) > 0 {
			b.WriteString("Verifier scripts:\n")
			for _, script := range bc.VerifierScripts {
				fmt.Fprintf(&b, "- %s: %s\n", script.Name, script.Spec)
				if shadow {
					shadowChecks = append(shadowChecks, domain.Check{
						ID: script.ID, Kind: domain.CheckProbe, Spec: script.Spec, Required: true,
					})
				}
			}
		}
	}

	if run.Role == domain.RunWorker && !shadow {
		if queued != "" {
			fmt.Fprintf(&b, "Rework: %s\n", queued)
		}
		if !rebaseOnly {
			b.WriteString(leanReadingNote)
			switch strings.ToLower(strings.TrimSpace(d.TaskType)) {
			case "requirement":
				b.WriteString("This item's deliverable is a requirement note: write it and attach it as a `plan` artifact, then commit it where the repository keeps such notes.\n")
			case "design":
				b.WriteString("This item's deliverable is a design note: write it and attach it as a `design` artifact, then commit it where the repository keeps such notes.\n")
			}
			b.WriteString("If you judge that a requirement or design note is needed before coding, write it and attach it as a `plan` or `design` artifact; otherwise go straight to the work.\n")
		}
		b.WriteString("Commit your work to the current branch of the given worktree. Verify the commit with git log -1 before finishing.\n")
		// Ask for a short structured close-out anchored on the exact "Approach:" heading so all
		// four runtime adapters (plugins/runtime/internal/approach.go) keep extracting it into
		// the receipt and L0 can parse its four one-sentence fields into DossierView.Change.
		b.WriteString("Finish with a section headed \"Approach:\" containing four one-sentence lines:\n")
		b.WriteString("Changed: <user-visible effect>\n")
		b.WriteString("Decision: <key choice and alternative rejected, if any>\n")
		b.WriteString("Evidence: <named tests or probes that prove it>\n")
		b.WriteString("Risk: <remaining risk, or \"none\">\n")
	}

	if shadow {
		raw, err := json.Marshal(struct {
			Prompt string         `json:"prompt"`
			Checks []domain.Check `json:"checks,omitempty"`
		}{Prompt: b.String(), Checks: shadowChecks})
		return string(raw), err
	}

	return b.String(), nil
}

// infoNotesCap bounds how many info-scope steer notes ride along in a lease brief: enough for a
// worker or reviewer to see recent context, not so many that a chatty thread bloats every brief
// the dossier ever renders again.
const infoNotesCap = 5

// infoNotes returns the dossier's info-scope steer notes, newest first and capped, so a lease
// brief carries context a plain append-only note recorded (SPEC §2.7) instead of silently
// dropping it (renderLeaseBrief otherwise never reads info steers at all).
func infoNotes(ctx context.Context, tx store.Reader, id domain.ID) ([]string, error) {
	steers, err := tx.Steers(ctx, id)
	if err != nil {
		return nil, err
	}
	var notes []string
	for i := len(steers) - 1; i >= 0 && len(notes) < infoNotesCap; i-- {
		s := steers[i]
		if s.Scope != domain.SteerInfo || s.Payload.Note == nil {
			continue
		}
		if note := strings.TrimSpace(*s.Payload.Note); note != "" {
			notes = append(notes, note)
		}
	}
	return notes, nil
}

// lowestEffortField marks, on a run's queued event, that it was enqueued with
// EnqueueRequest.LowestEffort (a mechanical merge-conflict rebase rework).
const lowestEffortField = "lowest_effort"

// queuedBrief returns the brief the enqueuing decision attached to the run, if any, and
// whether that decision asked for the lowest effort. Both live only on the queued event,
// so this is what keeps a rebase-only rework rebase-only once the run is read back from
// the store (domain.Run.LowestEffort is not a runs column).
func queuedBrief(ctx context.Context, tx store.Reader, run domain.Run) (brief string, lowest bool, err error) {
	rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: run.DossierID, Kinds: []domain.EventKind{domain.EventRunQueued, domain.EventRunFailover}})
	if err != nil {
		return "", false, err
	}
	for _, row := range rows {
		if row.EntityID != run.ID {
			continue
		}
		lowest = lowest || queuedLowestEffort(row)
		for _, change := range row.Detail.Changes {
			switch {
			case change.Field == "brief" && brief == "":
				if err := json.Unmarshal(change.After, &brief); err != nil {
					return "", false, err
				}
			}
		}
	}
	return brief, lowest || run.LowestEffort, nil
}

func queuedLowestEffort(row domain.AuditRow) bool {
	return (row.Kind == domain.EventRunQueued || row.Kind == domain.EventRunFailover) &&
		slices.ContainsFunc(row.Detail.Changes, func(c domain.FieldChange) bool { return c.Field == lowestEffortField })
}

// triggeredExclusions is the union of the not: entries of the items whose triggers built
// a coordinator run's pack, so the run avoids runtimes those items exclude (SPEC §4.3).
// Every consumed trigger counts, even if its item has since started waiting on a human.
func triggeredExclusions(ctx context.Context, r store.Reader, run domain.Run) ([]string, error) {
	if run.Role != domain.RunCoordinator {
		return nil, nil
	}
	triggers, err := r.WakeTriggers(ctx, run.ShardKey, false)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, t := range triggers {
		if t.ConsumedByRunID == nil || *t.ConsumedByRunID != run.ID {
			continue
		}
		d, err := r.Dossier(ctx, t.DossierID)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, e := range routingEntries(d.RequiredCapabilities) {
			if e.Not {
				out = append(out, e.String())
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// A queued coordinator pack is stored before its lease; the active policy's intent guidance is added at lease time.
func withIntentGuidance(ctx context.Context, r store.Reader, brief string) (string, error) {
	var pack coord.ContextPack
	if err := json.Unmarshal([]byte(brief), &pack); err != nil {
		return "", err
	}
	_, policy, err := genome.ReadPolicyPack(ctx, r, "")
	if errors.Is(err, store.ErrNotFound) {
		return brief, nil
	}
	if err != nil {
		return "", err
	}
	pack.IntentGuidance, _ = domain.RedactText(policy.BriefTemplates[domain.RunCoordinator])
	out, err := json.Marshal(pack)
	return string(out), err
}

// A queued or failed-over auditor may carry a brief from before lens gating.
func gateQueuedAuditBrief(ctx context.Context, r store.Reader, brief string) (string, error) {
	var pack map[string]json.RawMessage
	if err := json.Unmarshal([]byte(brief), &pack); err != nil {
		return "", err
	}
	raw, ok := pack["audit_lenses"]
	if !ok {
		return brief, nil
	}
	var lenses []genome.AuditLensBrief
	if err := json.Unmarshal(raw, &lenses); err != nil {
		return "", err
	}
	live, err := genome.LiveAuditLenses(ctx, r, lenses)
	if err != nil || len(live) == len(lenses) {
		return brief, err
	}
	pack["audit_lenses"], err = json.Marshal(live)
	if err != nil {
		return "", err
	}
	out, err := json.Marshal(pack)
	return string(out), err
}

type leaseMergeBatch struct {
	merge.Batch
	DeliverySHA256 domain.Hash `json:"delivery_sha256,omitempty"`
}

func mergeLeaseBrief(ctx context.Context, tx store.Reader, d *domain.Dossier) (any, error) {
	if d == nil {
		return leaseMergeBatch{Batch: merge.Batch{TargetRef: "refs/heads/main"}}, nil
	}
	worker, err := succeededWorkerID(ctx, tx, d)
	if err != nil {
		return nil, err
	}
	build := func(repoID domain.ID, delivery domain.Hash) (leaseMergeBatch, error) {
		ref := "refs/heads/main"
		if repoID != "" {
			repo, err := tx.Repository(ctx, repoID)
			if err != nil {
				return leaseMergeBatch{}, err
			}
			ref, err = ProtectedRef(repo, d.ID)
			if err != nil {
				return leaseMergeBatch{}, err
			}
		}
		candidate := merge.Candidate{
			DossierID: d.ID, IntentRev: d.Intent.Rev, RunID: worker,
			Branch: fleetWorkerBranch(d.ID, worker), TargetRef: ref,
		}
		target, err := PublicationTarget(ctx, tx, *d, repoID, ref)
		if err != nil {
			return leaseMergeBatch{}, err
		}
		if target != ref {
			candidate.OperationTarget = target
		}
		return leaseMergeBatch{
			Batch:          merge.Batch{RepoID: repoID, TargetRef: ref, Candidates: []merge.Candidate{candidate}},
			DeliverySHA256: delivery,
		}, nil
	}
	if len(d.RepoTargets) <= 1 {
		var repoID domain.ID
		if len(d.RepoTargets) == 1 {
			repoID = d.RepoTargets[0].RepoID
		}
		var artifact domain.Hash
		if d.Delivery != nil && d.Delivery.IntentRev == d.Intent.Rev {
			artifact = d.Delivery.ArtifactSHA256
		}
		return build(repoID, artifact)
	}
	repos, err := repositoryDeliveries(ctx, tx, *d)
	if err != nil {
		return nil, err
	}
	payload := struct{ Batches []leaseMergeBatch }{}
	for _, repo := range repos {
		batch, err := build(repo.RepoID, repo.CommitSHA256)
		if err != nil {
			return nil, err
		}
		payload.Batches = append(payload.Batches, batch)
	}
	return payload, nil
}

func succeededWorkerID(ctx context.Context, tx store.Reader, d *domain.Dossier) (domain.ID, error) {
	runs, err := tx.Runs(ctx, &d.ID)
	if err != nil {
		return "", err
	}
	var best domain.Run
	for _, run := range runs {
		if run.Role != domain.RunWorker || run.ShadowProposalID != nil || run.Outcome == nil || *run.Outcome != domain.RunSucceeded || run.IntentRev != d.Intent.Rev {
			continue
		}
		if best.ID == "" || run.StartedAt.After(best.StartedAt) || (run.StartedAt.Equal(best.StartedAt) && run.ID > best.ID) {
			best = run
		}
	}
	return best.ID, nil
}

// fleetWorkerBranch matches the node worktree branch fleet/<dossier>/<run>.
func fleetWorkerBranch(dossierID, runID domain.ID) string {
	if runID == "" {
		return ""
	}
	return "fleet/" + domain.FleetPathSegment(string(dossierID)) + "/" + domain.FleetPathSegment(string(runID))
}
