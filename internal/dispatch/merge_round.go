package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/store"
)

const heldRoundLimit = 30 * time.Minute
const checkRoundTargetField = "check_round_target"

type checkRoundLease struct {
	heldMergeTarget
	Protected bool `json:",omitempty"`
}

type mergeRound struct {
	run     domain.Run
	members []domain.ID
	checks  []merge.Candidate
	until   time.Time // while protected, the hard deadline; afterwards, the drain cutoff
	live    bool
	held    bool
	protect bool
}

func (round mergeRound) handsOffTo(run domain.Run) bool {
	return round.live && round.run.EndedAt != nil && *round.run.DossierID == *run.DossierID
}

// mergeRounds reads lease evidence back to the earliest round that could have made
// one of the queued merges wait. A renewed lease never moves the hard deadline.
func mergeRounds(ctx context.Context, tx store.Reader, now, earliest time.Time) (map[heldMergeTarget]mergeRound, error) {
	from := minTime(now, earliest).Add(-heldRoundLimit)
	rows, err := tx.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventRunLeased},
		Window: domain.TimeRange{From: from}})
	if err != nil {
		return nil, err
	}
	rounds := make(map[heldMergeTarget]mergeRound)
	for _, row := range slices.Backward(rows) {
		target, candidates, err := heldRoundTarget(row)
		if err != nil {
			return nil, err
		}
		ordinary, protect := false, true
		for _, change := range row.Detail.Changes {
			if change.Field == checkRoundTargetField {
				var lease checkRoundLease
				if err := json.Unmarshal(change.After, &lease); err != nil {
					return nil, err
				}
				target, ordinary, protect = lease.heldMergeTarget, true, lease.Protected
			}
		}
		if target.TargetRef == "" || row.DossierID == nil || row.At.After(now) || rounds[target].run.ID != "" {
			continue
		}
		run, err := tx.Run(ctx, row.EntityID)
		if err != nil {
			return nil, err
		}
		round := mergeRound{run: run, held: !ordinary, protect: protect}
		if len(candidates) == 0 && len(row.Detail.ArtifactHashes) == 1 {
			item, err := tx.Dossier(ctx, *row.DossierID)
			if err != nil {
				return nil, err
			}
			if item.Intent.Rev == run.IntentRev && item.Delivery != nil && item.Delivery.ArtifactSHA256 == row.Detail.ArtifactHashes[0] {
				round.checks = []merge.Candidate{{DossierID: item.ID, LeaseRunID: run.ID,
					DeliverySHA256: item.Delivery.ArtifactSHA256, Checks: roundChecks(item)}}
			}
		} else {
			round.checks = candidates
		}
		end := row.At.Add(heldRoundLimit)
		leaseEnd := end
		if run.LeaseExpiresAt != nil {
			leaseEnd = minTime(leaseEnd, *run.LeaseExpiresAt)
		}
		if run.EndedAt == nil {
			if now.Before(leaseEnd) {
				hb, err := tx.NodeHeartbeat(ctx, run.NodeID)
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					return nil, err
				}
				if err == nil && !hb.LastSeenAt.Before(row.At) {
					leaseEnd = minTime(leaseEnd, hb.LastSeenAt.Add(LeaseTTL))
				}
			}
			live := now.Before(leaseEnd)
			if !live {
				end = leaseEnd
			}
			round.live, round.until = live, end
			if live {
				for _, candidate := range candidates {
					round.members = append(round.members, candidate.DossierID)
				}
			}
			rounds[target] = round
			continue
		}
		finished := *run.EndedAt
		if protect && len(candidates) == 0 && run.Outcome != nil && *run.Outcome == domain.RunSucceeded {
			publishing, at, err := singleRoundPublication(ctx, tx, run, target, now, ordinary)
			if err != nil {
				return nil, err
			}
			if publishing && now.Before(end) {
				round.until, round.live = end, true
				rounds[target] = round
				continue
			}
			if publishing {
				finished = end
			} else if !at.IsZero() {
				finished = at
			}
		}
		if run.Outcome != nil && *run.Outcome == domain.RunLeaseLost {
			finished = minTime(finished, leaseEnd)
		}
		if protect {
			rounds[target] = mergeRound{run: run, protect: true, until: minTime(end, finished)}
		}
	}
	return rounds, nil
}

// MergeStackWaits reports what members of a live stack are checking.
func MergeStackWaits(ctx context.Context, tx store.Reader, now time.Time) (map[domain.ID]domain.DossierWait, error) {
	rounds, err := mergeRounds(ctx, tx, now, now)
	if err != nil {
		return nil, err
	}
	waits := make(map[domain.ID]domain.DossierWait)
	for _, round := range rounds {
		for _, member := range round.members {
			lead := *round.run.DossierID
			if member == lead {
				lead = ""
			}
			waits[member] = domain.DossierWait{WaitingOn: domain.WaitNone, Since: *round.run.LeasedAt,
				Detail: &domain.WaitDetail{Token: domain.HeldStackWait, Ref: lead, RunID: round.run.ID,
					Until: &round.until, Reason: "checks on the combined tree"}}
		}
	}
	return waits, nil
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// A single verifier hands its checked tree to the ordinary merge path. Keep its
// turn through publication while the current delivery can use the proof.
func singleRoundPublication(ctx context.Context, tx store.Reader, check domain.Run, target heldMergeTarget, now time.Time, ordinary bool) (bool, time.Time, error) {
	id := *check.DossierID
	d, err := tx.Dossier(ctx, id)
	if err != nil || d.Intent.Rev != check.IntentRev || d.Delivery == nil {
		return false, time.Time{}, err
	}
	history, err := tx.Runs(ctx, &id)
	if err != nil {
		return false, time.Time{}, err
	}
	var next domain.Run
	for _, run := range history {
		if run.Role != domain.RunMerge || run.Kind != domain.KindItem || run.IntentRev != check.IntentRev ||
			run.QueuedAt.Before(*check.EndedAt) {
			continue
		}
		// The merge that triggered the hold may share the receipt's clock time.
		if run.EndedAt != nil && !run.EndedAt.After(*check.EndedAt) {
			continue
		}
		if next.ID == "" || run.QueuedAt.Before(next.QueuedAt) {
			next = run
		}
	}
	if next.ID == "" {
		return false, time.Time{}, nil
	}
	if next.EndedAt != nil {
		return false, *next.EndedAt, nil
	}
	if next.LeaseExpiresAt != nil && !now.Before(*next.LeaseExpiresAt) {
		return false, *next.LeaseExpiresAt, nil
	}
	repo, err := tx.Repository(ctx, target.RepoID)
	if err != nil {
		return false, time.Time{}, err
	}
	ref, _ := ItemBranch(repo, d)
	if ref != target.TargetRef {
		return false, time.Time{}, nil
	}
	if ordinary {
		passed, err := RequiredCommandChecksPass(ctx, tx, d, map[domain.ID]bool{check.ID: true}, false)
		return passed, time.Time{}, err
	}
	effects, err := tx.SideEffects(ctx, &id)
	if err != nil {
		return false, time.Time{}, err
	}
	for _, effect := range effects {
		if effect.Action != domain.ActionMerge || effect.IntentRev != check.IntentRev || effect.UpdatedAt.Before(*check.EndedAt) {
			continue
		}
		if effect.RunID == next.ID && effect.State == domain.SideEffectCommitted {
			return false, effect.UpdatedAt, nil
		}
		if effect.Reason == DefectHoldProvedCode || effect.RunID == next.ID && effect.State == domain.SideEffectRequested {
			passed, err := RequiredCommandChecksPass(ctx, tx, d, map[domain.ID]bool{check.ID: true}, false)
			return passed, time.Time{}, err
		}
	}
	return false, time.Time{}, nil
}

func mergeBranches(ctx context.Context, tx store.Reader, d domain.Dossier) ([]heldMergeTarget, error) {
	landed, err := Landed(ctx, tx, d)
	if err != nil {
		return nil, err
	}
	var branches []heldMergeTarget
	for _, target := range d.RepoTargets {
		if _, done := landed[target.RepoID]; done {
			continue
		}
		repo, err := tx.Repository(ctx, target.RepoID)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		ref, _ := ItemBranch(repo, d)
		if ReplayBranch(repo, ref) {
			branches = append(branches, heldMergeTarget{RepoID: repo.ID, TargetRef: ref})
		}
	}
	return branches, nil
}

// repairFaults recognizes explicit repairs and rework of reopened items.
func repairFaults(ctx context.Context, tx store.Reader, id domain.ID) (map[domain.ID]bool, error) {
	rows, err := tx.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventDefectReported, domain.EventDossierReopened}})
	if err != nil {
		return nil, err
	}
	faults := make(map[domain.ID]bool)
	for _, row := range rows {
		if row.DossierID != nil && (domain.DefectRepair(row) == id || row.Kind == domain.EventDossierReopened && *row.DossierID == id) {
			faults[*row.DossierID] = true
		}
	}
	return faults, nil
}

func (round mergeRound) repairedBy(ctx context.Context, tx store.Reader, id domain.ID) (bool, error) {
	faults, err := repairFaults(ctx, tx, id)
	if err != nil || len(faults) == 0 {
		return false, err
	}
	members := round.members
	if len(members) == 0 {
		members = []domain.ID{*round.run.DossierID}
	}
	rows, err := tx.Audit(ctx, store.AuditFilter{DossierIDs: members,
		Kinds: []domain.EventKind{domain.EventSideEffectRequested, domain.EventSideEffectFenceRejected}})
	if err != nil {
		return false, err
	}
	seen := make(map[domain.ID]bool)
	for _, row := range slices.Backward(rows) {
		decision := row.Detail.Decision
		if row.DossierID == nil || seen[*row.DossierID] || row.At.After(*round.run.LeasedAt) || decision == nil ||
			!strings.Contains(decision.Disposition.HeldPredicate, domain.DefectMergeHold) {
			continue
		}
		seen[*row.DossierID] = true
		if faults[decision.Facts.EscapedDefectItem] {
			return true, nil
		}
		if decision.Facts.EscapedDefectItem == "" {
			// Older decisions name the fault only in the human-readable predicate.
			for fault := range faults {
				item, err := tx.Dossier(ctx, fault)
				if err != nil {
					return false, err
				}
				if item.Handle.Handle != "" && strings.Contains(decision.Disposition.HeldPredicate, "because item "+item.Handle.Handle+" ") {
					return true, nil
				}
			}
		}
	}
	return false, nil
}

func roundChecks(item domain.Dossier) []domain.Check {
	return slices.DeleteFunc(slices.Clone(item.Intent.Acceptance), func(check domain.Check) bool {
		return !check.Kind.IsCommand() && check.Kind != ""
	})
}

// ordinaryRoundWait is shared with the stall detector so an intentional wait
// is not charged as dispatch delay. A comparable round is sent to the node to
// judge against the actual replay, unless that node already found a relation.
func ordinaryRoundWait(ctx context.Context, tx store.Reader, run domain.Run, item domain.Dossier, branches []heldMergeTarget, rounds map[heldMergeTarget]mergeRound) (domain.DossierWait, []merge.Candidate, error) {
	var checking []merge.Candidate
	for _, branch := range branches {
		round := rounds[branch]
		if !round.live || *round.run.DossierID == *run.DossierID {
			continue
		}
		if run.Role == domain.RunVerifier && !round.held {
			_, pending, err := MergeVerification(ctx, tx, item)
			if err != nil {
				return domain.DossierWait{}, nil, err
			}
			ready := pending
			if !ready && len(round.members) > 1 && firstCheckCanStack(item) {
				review, err := DeliveryReview(ctx, tx, item)
				if err != nil {
					return domain.DossierWait{}, nil, err
				}
				ready = review.Cleared
			}
			if ready {
				token := domain.HeldStackWait
				if len(round.members) == 0 {
					token = domain.HeldRoundWait
				}
				return domain.DossierWait{WaitingOn: domain.WaitNone, Since: run.QueuedAt,
					Detail: &domain.WaitDetail{Token: token, Ref: *round.run.DossierID, RunID: round.run.ID, Until: &round.until}}, nil, nil
			}
			continue
		}
		if !round.protect {
			continue
		}
		repair, err := round.repairedBy(ctx, tx, *run.DossierID)
		if err != nil {
			return domain.DossierWait{}, nil, err
		}
		if repair {
			continue
		}
		reason := "check inputs may change"
		comparable := !round.held && len(item.RepoTargets) == 1 && len(round.checks) > 0 && !slices.ContainsFunc(round.checks, func(c merge.Candidate) bool {
			return slices.ContainsFunc(c.Checks, func(check domain.Check) bool { return !check.CanCompareReach() })
		})
		if comparable {
			effects, err := tx.SideEffects(ctx, run.DossierID)
			if err != nil {
				return domain.DossierWait{}, nil, err
			}
			deferred := ""
			prefix := merge.CheckRoundWaitPrefix + string(round.run.ID) + " "
			for _, effect := range effects {
				if effect.IntentRev == run.IntentRev && effect.State == domain.SideEffectFenceRejected &&
					!effect.UpdatedAt.Before(item.Delivery.DeliveredAt) {
					if why, ok := strings.CutPrefix(effect.Reason, prefix); ok {
						deferred = why
						break
					}
				}
			}
			if deferred == "" {
				checking = round.checks
				continue
			}
			reason = deferred
		}
		return domain.DossierWait{WaitingOn: domain.WaitNone, Since: run.QueuedAt,
			Detail: &domain.WaitDetail{Token: domain.HeldRoundWait, Ref: *round.run.DossierID, RunID: round.run.ID, Until: &round.until, Reason: reason}}, nil, nil
	}
	return domain.DossierWait{}, checking, nil
}

// MergeRoundWaits reads the waits that can exempt queued runs from the stall detector.
func MergeRoundWaits(ctx context.Context, tx store.Reader, runs []domain.Run, items map[domain.ID]domain.Dossier, now time.Time) (map[domain.ID]bool, error) {
	rounds, err := mergeRounds(ctx, tx, now, now)
	if err != nil || len(rounds) == 0 {
		return nil, err
	}
	waiting := make(map[domain.ID]bool)
	for _, run := range runs {
		item := items[*run.DossierID]
		if item.State != domain.DossierDelivered || item.Delivery == nil || item.Intent.Rev != run.IntentRev {
			continue
		}
		if run.Role == domain.RunVerifier && len(item.RepoTargets) != 1 {
			continue
		}
		branches, err := mergeBranches(ctx, tx, item)
		if err != nil {
			return nil, err
		}
		wait, _, err := ordinaryRoundWait(ctx, tx, run, item, branches, rounds)
		if err != nil {
			return nil, err
		}
		waiting[run.ID] = wait.Detail != nil
	}
	return waiting, nil
}

type mergeRoundQueue struct {
	rounds   map[heldMergeTarget]mergeRound
	ordinary map[domain.ID][]heldMergeTarget
	merging  map[heldMergeTarget]bool
}

func (round mergeRound) drains(run domain.Run) bool {
	return round.protect && !round.live && round.run.DossierID != nil && *round.run.DossierID != *run.DossierID &&
		!run.QueuedAt.After(round.until)
}

// Targeted verifier pulls must yield to the same drain as the fleet queue.
func (q mergeRoundQueue) draining(branch heldMergeTarget, runs []domain.Run) bool {
	round := q.rounds[branch]
	if round.live || round.until.IsZero() {
		return false
	}
	return slices.ContainsFunc(runs, func(run domain.Run) bool {
		return slices.Contains(q.ordinary[run.ID], branch) && round.drains(run)
	})
}

func planMergeRounds(ctx context.Context, tx store.Reader, queued, runs []domain.Run, items map[domain.ID]domain.Dossier,
	owners map[domain.ID]domain.ID, now time.Time) (mergeRoundQueue, error) {
	plan := mergeRoundQueue{ordinary: make(map[domain.ID][]heldMergeTarget), merging: make(map[heldMergeTarget]bool)}
	var earliest time.Time
	contenders := make(map[heldMergeTarget]bool)
	for _, run := range runs {
		if run.Role != domain.RunMerge || run.Kind != domain.KindItem || run.DossierID == nil {
			continue
		}
		item := items[*run.DossierID]
		if item.State != domain.DossierDelivered || item.Delivery == nil || item.Intent.Rev != run.IntentRev {
			continue
		}
		if !isQueued(run) && !slices.ContainsFunc(item.RepoTargets, func(t domain.RepoTarget) bool { return owners[t.RepoID] == item.ID }) {
			continue
		}
		branches, err := mergeBranches(ctx, tx, item)
		if err != nil {
			return plan, err
		}
		if isQueued(run) && len(branches) > 0 {
			plan.ordinary[run.ID] = branches
			if earliest.IsZero() || run.QueuedAt.Before(earliest) {
				earliest = run.QueuedAt
			}
		}
		for _, branch := range branches {
			if isQueued(run) {
				contenders[branch] = true
			} else {
				plan.merging[branch] = true
			}
		}
	}
	if earliest.IsZero() {
		if !slices.ContainsFunc(queued, func(run domain.Run) bool { return run.Role == domain.RunVerifier && run.Kind == domain.KindItem }) {
			return plan, nil
		}
		var err error
		plan.rounds, err = mergeRounds(ctx, tx, now, now)
		return plan, err
	}
	checkRuns := make(map[domain.ID]bool)
	competing := make(map[heldMergeTarget]time.Time)
	for _, run := range queued {
		if run.Role != domain.RunVerifier || run.Kind != domain.KindItem || run.DossierID == nil {
			continue
		}
		item := items[*run.DossierID]
		if item.State != domain.DossierDelivered || item.Delivery == nil || item.Intent.Rev != run.IntentRev || len(item.RepoTargets) != 1 {
			continue
		}
		branches, err := mergeBranches(ctx, tx, item)
		if err != nil {
			return plan, err
		}
		if len(branches) != 1 || !contenders[branches[0]] {
			continue
		}
		review, err := DeliveryReview(ctx, tx, item)
		if err != nil {
			return plan, err
		}
		published, err := DeliveryPublished(ctx, tx, item, review)
		if err != nil {
			return plan, err
		}
		target, err := heldCheckTarget(ctx, tx, run, item, review, published)
		if err != nil {
			return plan, err
		}
		if target.TargetRef != "" {
			competing[target] = time.Time{}
			checkRuns[run.ID] = true
			continue
		}
		_, pending, err := MergeVerification(ctx, tx, item)
		if err != nil {
			return plan, err
		}
		if !published && (pending || review.Cleared && firstCheckCanStack(item)) {
			branch := branches[0]
			checkRuns[run.ID] = true
			if cutoff, present := competing[branch]; !present || !cutoff.IsZero() && run.QueuedAt.Before(cutoff) {
				competing[branch] = run.QueuedAt
			}
		}
	}
	if len(competing) == 0 {
		earliest = now // only the current wait matters when there is no next round
	}
	var err error
	plan.rounds, err = mergeRounds(ctx, tx, now, earliest)
	if err != nil || len(competing) == 0 {
		return plan, err
	}

	// Give the merges already queued when verification was requested
	// a turn to publish or join it. Later arrivals cannot postpone that round.
	type entry struct {
		run  domain.Run
		rank int
	}
	var positions []int
	var turns []entry
	for i, run := range queued {
		if checkRuns[run.ID] {
			positions, turns = append(positions, i), append(turns, entry{run, 1})
			continue
		}
		rank := 3
		for _, branch := range plan.ordinary[run.ID] {
			cutoff, ok := competing[branch]
			if !ok {
				continue
			}
			rank = min(rank, 2)
			round := plan.rounds[branch]
			classifying := !round.live && !run.QueuedAt.After(cutoff) && len(items[*run.DossierID].RepoTargets) == 1
			if round.handsOffTo(run) || round.drains(run) || classifying {
				rank = 0
				break
			}
		}
		if rank != 3 {
			positions, turns = append(positions, i), append(turns, entry{run, rank})
		}
	}
	slices.SortStableFunc(turns, func(a, b entry) int { return a.rank - b.rank })
	for i, pos := range positions {
		queued[pos] = turns[i].run
	}
	return plan, nil
}
