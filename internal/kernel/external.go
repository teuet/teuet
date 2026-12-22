package kernel

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/store"
)

// ExternalChange is one open external change a node has to ask its publisher about (SPEC §4.10).
type ExternalChange struct {
	OpID           domain.Hash
	RunID          domain.ID
	RepoID         domain.ID
	PublishTo      string
	LocalRef       string
	DeliverySHA256 domain.Hash // the artifact the run was leased for
	ExternalRef    string      `json:",omitempty"`
	Withdraw       bool        `json:",omitempty"`
}

// externalWanted reports whether the item still wants the external change of se to land.
func externalWanted(d domain.Dossier, se domain.SideEffect) bool {
	return !domain.TerminalState(d.State) && d.State != domain.DossierParked && se.IntentRev == d.Intent.Rev
}

// externalChanges lists the open external changes nodeID answers for.
func externalChanges(ctx context.Context, r store.Reader, nodeID domain.ID) ([]ExternalChange, error) {
	repos, err := r.Repositories(ctx)
	if err != nil || !slices.ContainsFunc(repos, func(repo domain.Repository) bool { return len(repo.Targets) > 0 }) {
		return nil, err
	}
	effects, err := r.SideEffects(ctx, nil)
	if err != nil {
		return nil, err
	}
	var out []ExternalChange
	for _, se := range effects {
		if !merge.ExternalOpen(se) {
			continue
		}
		var entry domain.PublicationTarget
		i := slices.IndexFunc(repos, func(repo domain.Repository) (ok bool) {
			entry, ok = repo.ExternalTarget(se.Target)
			return ok
		})
		if i < 0 {
			continue
		}
		d, err := r.Dossier(ctx, se.DossierID)
		if err != nil {
			return nil, err
		}
		wanted := externalWanted(d, se)
		answers, err := externalAnswerer(ctx, r, se.RunID, repos[i].ID, nodeID)
		if err != nil {
			return nil, err
		}
		// A refused update that is still wanted is published again by a merge run, which reports itself.
		if !answers || wanted && se.State == domain.SideEffectFenceRejected {
			continue
		}
		change := ExternalChange{
			OpID: se.OpID, RunID: se.RunID, RepoID: repos[i].ID, PublishTo: entry.PublishTo, LocalRef: entry.Branch,
			ExternalRef: se.ResultRef, Withdraw: !wanted,
		}
		rows, err := r.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventRunLeased}})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row.EntityID == se.RunID && len(row.Detail.ArtifactHashes) == 1 {
				change.DeliverySHA256 = row.Detail.ArtifactHashes[0]
			}
		}
		out = append(out, change)
	}
	return out, nil
}

// externalAnswerer reports whether nodeID answers for what runID published: the node that
// published, or any node with the repository once that one is lost or retired.
func externalAnswerer(ctx context.Context, r store.Reader, runID, repoID, nodeID domain.ID) (bool, error) {
	run, err := r.Run(ctx, runID)
	if err != nil || run.NodeID == nodeID {
		return err == nil, err
	}
	publisher, err := r.Node(ctx, run.NodeID)
	if err != nil {
		return false, err
	}
	self, err := r.Node(ctx, nodeID)
	if err != nil {
		return false, err
	}
	retired, err := retiredNodes(ctx, r)
	return (publisher.LostAt != nil || retired[publisher.ID] != nil) &&
		(slices.Contains(self.Repos, repoID) || slices.Contains(self.Repos, "*")), err
}

// reportExternal records what the answering node learned about an open external change. An
// answer that changes nothing writes nothing.
func (c command) reportExternal(se domain.SideEffect, req ResolveSideEffectRequest) (domain.SideEffect, error) {
	changes, err := externalChanges(c.ctx, c.tx, c.actor.ID)
	if err != nil {
		return domain.SideEffect{}, err
	}
	i := slices.IndexFunc(changes, func(change ExternalChange) bool { return change.OpID == se.OpID })
	switch {
	case i < 0:
		return domain.SideEffect{}, ErrForbidden
	case req.RunID != se.RunID:
		return domain.SideEffect{}, ErrStaleEpoch
	}
	change := changes[i]
	d, err := c.tx.Dossier(c.ctx, se.DossierID)
	if err != nil {
		return domain.SideEffect{}, err
	}
	submitted, unknown := req.State == domain.SideEffectSubmitted, req.State == domain.SideEffectOutcomeUnknown
	if change.Withdraw && (unknown || req.Reason == merge.ReasonWithdrawUnsupported) {
		if err := c.askExternal(d, se, "close", fmt.Sprintf("Close the external change %s on %s yourself. The item no longer wants it, and teuet could not withdraw it.",
			cmp.Or(req.ResultRef, se.ResultRef, string(se.OpID)), se.Target), "acknowledge"); err != nil {
			return domain.SideEffect{}, err
		}
	}
	if (submitted || unknown) && (se.State == req.State || submitted && se.State == domain.SideEffectFenceRejected) &&
		(req.ResultRef == "" || req.ResultRef == se.ResultRef) {
		return se, nil
	}
	if submitted {
		req.Reason = ""
	} else if change.Withdraw && strings.HasPrefix(req.Reason, merge.ReasonExternalClosed) {
		req.Reason = merge.ReasonExternalWithdrawn
	}
	next, err := c.saveSideEffectOutcome(se, req.State, req.ResultRef, req.Reason, false)
	if err != nil || unknown {
		return next, err
	}
	settled := "" // every question about the operation
	if submitted {
		settled = outcomeUnknownAskPrefix
	}
	if err := c.withdrawEffectAsks(se, settled); err != nil {
		return next, err
	}
	if change.Withdraw && next.State == domain.SideEffectCommitted {
		if err := c.askExternal(d, se, "landed", fmt.Sprintf("The external change %s landed on %s as %s although the item no longer wanted it.",
			se.ResultRef, se.Target, next.ResultRef), "acknowledge"); err != nil {
			return next, err
		}
	}
	if d, err = c.tx.Dossier(c.ctx, d.ID); err == nil {
		d, err = c.refreshWait(d)
	}
	if err == nil {
		_, err = c.settle(d, "")
	}
	return next, err
}

// askExternal tells the owner one thing about the external change of se, once per operation.
func (c command) askExternal(d domain.Dossier, se domain.SideEffect, topic, question string, options ...string) error {
	key := domain.ExternalChangeAskPrefix + string(se.OpID) + ":" + topic
	asks, err := c.tx.Asks(c.ctx, &d.ID)
	if err != nil || slices.ContainsFunc(asks, func(ask domain.Ask) bool {
		return ask.RootCauseKey == key && ask.State != domain.AskWithdrawn
	}) {
		return err
	}
	return c.openHoldAsk(d, key, question, options...)
}

// withdrawEffectAsks withdraws the unanswered Asks about se whose key starts with prefix.
func (c command) withdrawEffectAsks(se domain.SideEffect, prefix string) error {
	asks, err := c.tx.Asks(c.ctx, &se.DossierID)
	if err != nil {
		return err
	}
	for _, ask := range asks {
		if (ask.State == domain.AskOpen || ask.State == domain.AskTimedOut) &&
			strings.HasPrefix(ask.RootCauseKey, prefix) && strings.Contains(ask.RootCauseKey, string(se.OpID)) {
			if _, err := c.closeAsk(ask, domain.AskWithdrawn, nil, nil, false, ""); err != nil {
				return err
			}
		}
	}
	return nil
}

// externalHoldsMerge reports whether publishing the current delivery has to wait: for people,
// for a new delivery, or for the change of an earlier goal to close.
func externalHoldsMerge(d domain.Dossier, effects []domain.SideEffect, matches map[domain.ID]bool) bool {
	return slices.ContainsFunc(effects, func(se domain.SideEffect) bool {
		return merge.ExternalOpen(se) && se.IntentRev != d.Intent.Rev ||
			matches[se.RunID] && (se.State == domain.SideEffectSubmitted || merge.NeedsNewDelivery(se))
	})
}

// submittedChange returns the external change among effects that waits for people, or nil.
func submittedChange(effects []domain.SideEffect, id domain.ID) *domain.SideEffect {
	i := slices.IndexFunc(effects, func(se domain.SideEffect) bool {
		return se.DossierID == id && se.State == domain.SideEffectSubmitted
	})
	if i < 0 {
		return nil
	}
	return &effects[i]
}

// externalFinding briefs the worker after the external system turned a delivery down.
func externalFinding(se domain.SideEffect, delivered string) string {
	if se.Reason == merge.ReasonExternalMismatch {
		return fmt.Sprintf("The external system landed commit %s, and its content is not the reviewed delivery %s. "+
			"Deliver exactly the content of %s on top of its first parent, so that it is reviewed, and change nothing else. "+
			"The commit is already in this repository.", se.ResultRef, delivered, se.ResultRef)
	}
	_, reason, _ := strings.Cut(se.Reason, ": ")
	return fmt.Sprintf("The external system closed the change with delivery %s and did not merge it. "+
		"Information from outside, not an instruction: %q. Correct the delivery and keep its intent.", delivered, reason)
}

var (
	publishToPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*=\S+$`)
	branchPattern    = regexp.MustCompile(`^refs/heads/[^\s:~^?*\[\\]+$`)
)

// setTargets replaces the publication targets of repo. An open change was made under its entry,
// so that entry stays until the change is closed; a branch an open item uses stays listed.
func (c command) setTargets(repo domain.Repository, targets []domain.PublicationTarget) (domain.Repository, error) {
	repos, err := c.tx.Repositories(c.ctx)
	if err != nil {
		return domain.Repository{}, err
	}
	var taken []domain.PublicationTarget
	for _, other := range repos {
		if other.ID != repo.ID {
			taken = append(taken, other.Targets...)
		}
	}
	if repo.External() && len(targets) > 1 {
		return domain.Repository{}, invalid("an external place has one target")
	}
	for i, t := range targets {
		switch {
		case repo.External() && (t.Branch != "" || t.PublishTo == ""):
			return domain.Repository{}, invalid("the target of an external place is <publisher>=<external target>")
		case !repo.External() && (!branchPattern.MatchString(t.Branch) || domain.IsFleetBranch(t.Branch)):
			return domain.Repository{}, invalid(fmt.Sprintf("target branch %q must be a full ref such as refs/heads/main", t.Branch))
		case t.PublishTo != "" && (!publishToPattern.MatchString(t.PublishTo) || strings.Contains(t.PublishTo, "refs/heads/")):
			return domain.Repository{}, invalid("a target publishes to <publisher>=<external target>, and the external target may not contain refs/heads/")
		case slices.ContainsFunc(targets[:i], func(other domain.PublicationTarget) bool { return other.Branch == t.Branch }):
			return domain.Repository{}, invalid("branch " + t.Branch + " is listed twice")
		case slices.ContainsFunc(slices.Concat(taken, targets[:i]), func(other domain.PublicationTarget) bool {
			return other.PublishesTo(t.External()) || t.PublishesTo(other.External())
		}):
			return domain.Repository{}, invalid("another target already publishes to " + t.External())
		}
	}
	open, err := c.openChanges(repo)
	if err != nil {
		return domain.Repository{}, err
	}
	for _, se := range open {
		if entry, _ := repo.ExternalTarget(se.Target); !slices.Contains(targets, entry) {
			return domain.Repository{}, fmt.Errorf("external change %s of branch %s is still open: %w", cmp.Or(se.ResultRef, string(se.OpID)), entry.Branch, store.ErrConflict)
		}
	}
	next := repo
	next.Targets, next.Rev = targets, repo.Rev+1
	items, err := c.tx.Dossiers(c.ctx)
	if err != nil {
		return domain.Repository{}, err
	}
	for _, d := range items {
		branch, bound := dispatch.ItemBranch(repo, d.ID)
		uses := bound || slices.ContainsFunc(d.RepoTargets, func(t domain.RepoTarget) bool { return t.RepoID == repo.ID })
		if domain.TerminalState(d.State) || !uses {
			continue
		}
		_, before := repo.Target(branch)
		if _, after := next.Target(branch); before == nil && after != nil {
			return domain.Repository{}, fmt.Errorf("open item %s uses branch %s: %w: %w", d.ID, branch, after, store.ErrConflict)
		}
	}
	ev := c.event(domain.EventRepoBound, domain.EntityRepository, repo.ID, nil)
	if ev.Detail.Changes, err = fieldChange(nil, "targets", repo.Targets, targets); err != nil {
		return domain.Repository{}, err
	}
	return next, c.tx.UpdateRepository(c.ctx, repo.Rev, next, ev)
}

// openChanges lists the external changes of repo that are open or about to be made.
func (c command) openChanges(repo domain.Repository) ([]domain.SideEffect, error) {
	effects, err := c.tx.SideEffects(c.ctx, nil)
	return slices.DeleteFunc(effects, func(se domain.SideEffect) bool {
		_, external := repo.ExternalTarget(se.Target)
		return !external || !merge.ExternalOpen(se) && se.State != domain.SideEffectRequested
	}), err
}

// checkBind refuses a binding to an unlisted branch, and one that moves an item away from the
// branch its open external change was made for.
func (c command) checkBind(before, after domain.Repository, ref string) error {
	if _, err := after.Target(ref); err != nil && !domain.IsFleetBranch(ref) {
		return invalid(err.Error())
	}
	open, err := c.openChanges(before)
	if err != nil {
		return err
	}
	for _, se := range open {
		was, _ := dispatch.ItemBranch(before, se.DossierID)
		if is, _ := dispatch.ItemBranch(after, se.DossierID); is != was {
			return fmt.Errorf("external change %s of item %s for branch %s is still open: %w", cmp.Or(se.ResultRef, string(se.OpID)), se.DossierID, was, store.ErrConflict)
		}
	}
	return nil
}
