package kernel

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/store"
)

// ExternalChange is one open external change a node has to ask its publisher about (SPEC §12.4).
type ExternalChange struct {
	Answers        *[]domain.CommentAnswer `json:",omitempty"`
	OpID           domain.Hash
	RunID          domain.ID
	RepoID         domain.ID
	PublishTo      string
	LocalRef       string
	DeliverySHA256 domain.Hash // the content the change holds as far as L0 knows
	Manifest       string      `json:",omitempty"` // of a delivery with a manifest, all its entries as JSON
	DeliveryFiles  domain.Hash `json:",omitempty"` // the bundle that goes with those commits
	ExternalRef    string      `json:",omitempty"`
	Withdraw       bool        `json:",omitempty"`
	AskNow         bool        `json:",omitempty"` // a person says it landed, so the publisher is asked at once
}

// externalWanted reports whether the item still wants the external change of se to land.
func externalWanted(d domain.Dossier, se domain.SideEffect) bool {
	return externalKept(d) && se.IntentRev == d.Intent.Rev
}

func externalKept(d domain.Dossier) bool {
	return !domain.TerminalState(d.State) && d.State != domain.DossierParked
}

// landingUnrecorded reports whether L0 does not know the commit a merge put on its branch: the
// outcome was lost, or a person said it landed without naming the commit.
func landingUnrecorded(se domain.SideEffect) bool {
	return se.Action == domain.ActionMerge && !merge.IsExternal(se) &&
		(se.State == domain.SideEffectOutcomeUnknown || se.State == domain.SideEffectCommitted && se.ResultRef == "")
}

// externalChanges lists the open external changes nodeID answers for.
func externalChanges(ctx context.Context, r store.Reader, nodeID domain.ID) ([]ExternalChange, error) {
	repos, err := r.Repositories(ctx)
	if err != nil || len(repos) == 0 {
		return nil, err
	}
	effects, err := r.SideEffects(ctx, store.SideEffectFilter{Scope: store.SideEffectsMergeProbes})
	if err != nil {
		return nil, err
	}
	var out []ExternalChange
	for _, se := range effects {
		if !merge.ExternalOpen(se) {
			if landingUnrecorded(se) {
				if repo, _, ok := mergeSideEffectRepo(ctx, r, repos, se); ok && nodeServesRepo(ctx, r, nodeID, repo.ID) {
					run, err := r.Run(ctx, se.RunID)
					if err != nil && !errors.Is(err, store.ErrNotFound) {
						return nil, err
					}
					publishTo, err := dispatch.RecordedPublishTo(ctx, r, se)
					if err != nil {
						return nil, err
					}
					if run.NodeID == nodeID && publishTo == "" {
						out = append(out, ExternalChange{OpID: se.OpID, RunID: se.RunID, RepoID: repo.ID})
						continue
					}
				}
			}
			if se.State == domain.SideEffectOutcomeUnknown && domain.ValidOID(se.ResultRef) {
				if repo, entry, ok := sharedGitRepo(ctx, r, repos, se); ok && nodeServesRepo(ctx, r, nodeID, repo.ID) {
					out = append(out, ExternalChange{
						OpID: se.OpID, RunID: se.RunID, RepoID: repo.ID, PublishTo: entry.PublishTo,
						LocalRef: entry.Branch, ExternalRef: se.ResultRef, AskNow: true,
					})
				}
			}
			continue
		}
		repo, entry, ok := publishingRepo(repos, se)
		if !ok {
			continue
		}
		d, err := r.Dossier(ctx, se.DossierID)
		if err != nil {
			return nil, err
		}
		wanted := externalKept(d)
		answers, err := externalAnswerer(ctx, r, se.RunID, repo.ID, nodeID)
		if err != nil {
			return nil, err
		}
		// A refused update that is still wanted is published again by a merge run, which reports itself.
		if !answers || externalWanted(d, se) && se.State == domain.SideEffectFenceRejected {
			continue
		}
		change := ExternalChange{
			OpID: se.OpID, RunID: se.RunID, RepoID: repo.ID, PublishTo: entry.PublishTo, LocalRef: entry.Branch,
			ExternalRef: se.ResultRef, Withdraw: !wanted,
			AskNow: se.State == domain.SideEffectSubmitted && se.Reason == merge.ReasonSaidCommitted,
		}
		rows, err := r.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventRunLeased, domain.EventDossierStateChanged}})
		if err != nil {
			return nil, err
		}
		change.DeliverySHA256 = publishedDelivery(rows, se.RunID)
		published := d
		published.Delivery = &domain.Delivery{ArtifactSHA256: change.DeliverySHA256}
		own, manifest, err := publishedEntry(ctx, r, published, se)
		if err != nil {
			return nil, err
		}
		files, err := dispatch.DeliveredFiles(ctx, r, published)
		if err != nil {
			return nil, err
		}
		change.DeliveryFiles = files.SHA256
		if len(manifest) > 0 {
			raw, _ := json.Marshal(manifest)
			change.DeliverySHA256, change.Manifest = own.CommitSHA256, string(raw)
		}
		history, err := commentHistory(ctx, r, d.ID, se.OpID)
		if err != nil {
			return nil, err
		}
		if _, answers := history.reported(); len(answers) > 0 {
			change.Answers = &answers
		}
		out = append(out, change)
	}
	return out, nil
}

// publishedDelivery returns the delivery that a merge run published: the one its lease names, or
// what the external system made of it. rows are the leases and state changes of the item.
func publishedDelivery(rows []domain.AuditRow, runID domain.ID) (delivery domain.Hash) {
	for _, row := range rows {
		outside := row.Detail.ReasonCode == dispatch.ExternalCommitCode && row.Detail.RelatedIDs[0] == runID
		if (row.EntityID == runID || outside) && len(row.Detail.ArtifactHashes) == 1 {
			delivery = row.Detail.ArtifactHashes[0]
		}
	}
	return delivery
}

// publishedEntry returns the entry of d's delivery that se publishes, and the whole manifest when
// the delivery has one. Without a manifest the delivery is the entry.
func publishedEntry(ctx context.Context, r store.Reader, d domain.Dossier, se domain.SideEffect) (domain.RepositoryDelivery, []domain.RepositoryDelivery, error) {
	manifest, err := dispatch.RepositoryDeliveries(ctx, r, d)
	if err != nil || len(manifest) == 0 {
		return domain.RepositoryDelivery{CommitSHA256: d.Delivery.ArtifactSHA256}, nil, err
	}
	d.Intent.Rev = se.IntentRev // a change of an earlier goal is about the same repository
	for _, entry := range manifest {
		repo, err := r.Repository(ctx, entry.RepoID)
		if err != nil {
			return domain.RepositoryDelivery{}, nil, err
		}
		if dispatch.PublishesRepository(d, repo, se) {
			return entry, manifest, nil
		}
	}
	return domain.RepositoryDelivery{}, manifest, nil
}

// publishingRepo finds the repository and the entry the change of se was published under.
func publishingRepo(repos []domain.Repository, se domain.SideEffect) (domain.Repository, domain.PublicationTarget, bool) {
	for _, repo := range repos {
		if entry, ok := repo.ExternalTarget(se.Target); ok {
			return repo, entry, true
		}
	}
	return domain.Repository{}, domain.PublicationTarget{}, false
}

// markNoAsker says in the wait for a submitted change that no node can ask its publisher.
func markNoAsker(ctx context.Context, r store.Reader, wait *domain.DossierWait, effects []domain.SideEffect) error {
	change := submittedChange(effects, wait.DossierID)
	if change == nil || wait.WaitingOn != domain.WaitExternal || wait.Detail == nil {
		return nil
	}
	repos, err := r.Repositories(ctx)
	if err != nil {
		return err
	}
	nodes, err := r.Nodes(ctx)
	if err != nil {
		return err
	}
	retired, err := retiredNodes(ctx, r)
	if err != nil {
		return err
	}
	repo, _, _ := publishingRepo(repos, *change)
	for _, node := range nodes {
		if node.LostAt != nil || retired[node.ID] != nil {
			continue
		}
		if answers, err := externalAnswerer(ctx, r, change.RunID, repo.ID, node.ID); answers || err != nil {
			return err
		}
	}
	wait.Detail.Token += ": no node can ask the publisher"
	return nil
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

const previousPublicationField = "previous_publication"

// previousPublication reads the open change a grant tried to replace across a goal revision.
func (c command) previousPublication(se domain.SideEffect) (*domain.SideEffect, error) {
	id := domain.ID(se.OpID)
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{EntityID: &id, Kinds: []domain.EventKind{domain.EventSideEffectRequested}})
	if err != nil {
		return nil, err
	}
	for _, row := range slices.Backward(rows) {
		if !slices.Contains(row.Detail.RelatedIDs, se.RunID) {
			continue
		}
		for _, change := range row.Detail.Changes {
			if change.Field == previousPublicationField {
				var before domain.SideEffect
				err := json.Unmarshal(change.After, &before)
				return &before, err
			}
		}
	}
	return nil, nil
}

// reportExternal records what the answering node learned about an open external change. An
// answer that changes nothing writes nothing.
func (c command) reportExternal(se domain.SideEffect, req ResolveSideEffectRequest) (domain.SideEffect, error) {
	changes, err := externalChanges(c.ctx, c.tx, c.actor.ID)
	if err != nil {
		return domain.SideEffect{}, err
	}
	i := slices.IndexFunc(changes, func(change ExternalChange) bool { return change.OpID == se.OpID })
	checkReport := req.State == domain.SideEffectSubmitted && len(req.FailedChecks) > 0 && req.ObservedArtifact == nil
	if checkReport && i < 0 {
		repos, err := c.tx.Repositories(c.ctx)
		if err != nil {
			return se, err
		}
		if repo, _, ok := publishingRepo(repos, se); ok {
			if answers, err := externalAnswerer(c.ctx, c.tx, se.RunID, repo.ID, c.actor.ID); answers || err != nil {
				return se, err
			}
		}
	}
	switch {
	case i < 0:
		return domain.SideEffect{}, ErrForbidden
	case req.RunID != se.RunID:
		if checkReport {
			return se, nil
		}
		return domain.SideEffect{}, ErrStaleEpoch
	}
	change := changes[i]
	d, err := c.tx.Dossier(c.ctx, se.DossierID)
	if err != nil {
		return domain.SideEffect{}, err
	}
	if se.State == domain.SideEffectOutcomeUnknown && req.State == domain.SideEffectCommitted && req.ObservedArtifact != nil {
		before, err := c.previousPublication(se)
		if err != nil {
			return se, err
		}
		if before != nil {
			// Without a publish receipt, other content may be a landing of the earlier goal.
			se.RunID, se.IntentRev = before.RunID, before.IntentRev
		}
	}
	acted := false
	if checkReport && se.State == domain.SideEffectSubmitted {
		if req.ResultRef != "" && req.ResultRef != se.ResultRef {
			return se, nil
		}
		acted, err = c.reportPublicationChecks(d, se, change.PublishTo, req.FailedChecks)
		if err != nil {
			return se, err
		}
	}
	if req.Comments != nil {
		history, err := c.recordComments(d, se, *req.Comments)
		if err != nil {
			return se, err
		}
		if !acted && !change.Withdraw && req.State == domain.SideEffectSubmitted && se.State == req.State && req.ObservedArtifact == nil &&
			(req.ResultRef == "" || req.ResultRef == se.ResultRef) {
			return se, c.queueCommentReview(d, se, history)
		}
	}
	if acted {
		return se, nil
	}
	if req.State == domain.SideEffectCommitted || req.State == domain.SideEffectFenceRejected {
		if err := c.revokeRunsWhere(d.ID, "external_change_ended", func(run domain.Run) bool {
			return !run.CommentReview() && (req.State == domain.SideEffectCommitted || run.IntentRev == se.IntentRev)
		}); err != nil {
			return se, err
		}
		if err := c.withdrawEffectAsks(se, domain.AboutExternalComments); err != nil {
			return se, err
		}
	}
	landedUnwanted := change.Withdraw && (req.State == domain.SideEffectCommitted || strings.HasPrefix(req.Reason, merge.ReasonContentMismatch))
	cause, local := nodeCause(req.Reason)
	if change.Withdraw && local {
		if err := c.tellExternal(d, se, "confirm", cause); err != nil {
			return domain.SideEffect{}, err
		}
	} else if change.Withdraw && (req.State == domain.SideEffectOutcomeUnknown || req.Reason == merge.ReasonWithdrawUnsupported) {
		if err := c.tellExternal(d, se, "close", fmt.Sprintf("Close the external change %s on %s yourself. The item no longer wants it, and teuet could not withdraw it.",
			cmp.Or(req.ResultRef, se.ResultRef, string(se.OpID)), se.Target)); err != nil {
			return domain.SideEffect{}, err
		}
	}
	delivered := false
	if req.ObservedArtifact != nil {
		var taken bool
		taken, delivered, err = c.deliverExternal(d, se, req)
		if err == nil && !taken && landedUnwanted {
			err = c.tellLanded(d, se, req.ResultRef)
		}
		if err != nil || !taken {
			return se, err
		}
		if delivered && req.ObservedArtifact.Type == domain.ArtifactBundle {
			// The node compares the place once more, now with these files as the delivery.
			req.State, req.ResultRef = domain.SideEffectSubmitted, ""
		}
	}
	submitted, unknown := req.State == domain.SideEffectSubmitted, req.State == domain.SideEffectOutcomeUnknown
	if (submitted || unknown) && (se.State == req.State || submitted && se.State == domain.SideEffectFenceRejected) &&
		(req.ResultRef == "" || req.ResultRef == se.ResultRef) {
		before, wasLocal := nodeCause(se.Reason)
		if !unknown || !local && !wasLocal || cause == before {
			return se, nil
		}
		// The question named a cause that is gone; the new one is asked below.
		if err := c.withdrawEffectAsks(se, domain.AboutUnknownOutcome); err != nil {
			return se, err
		}
	}
	if submitted {
		req.Reason = ""
	} else if change.Withdraw && strings.HasPrefix(req.Reason, merge.ReasonExternalClosed) {
		req.Reason = merge.ReasonExternalWithdrawn
	}
	next, err := c.saveSideEffectOutcome(se, req.State, req.ResultRef, req.Reason, nil)
	if err != nil || unknown {
		return next, err
	}
	settled := domain.AskTopic("") // everything about the operation
	if submitted {
		settled = domain.AboutUnknownOutcome
	}
	if err := c.withdrawEffectAsks(se, settled); err != nil {
		return next, err
	}
	if landedUnwanted {
		if err := c.tellLanded(d, se, next.ResultRef); err != nil {
			return next, err
		}
	}
	if d, err = c.tx.Dossier(c.ctx, d.ID); err == nil {
		d, err = c.refreshWait(d)
	}
	if err == nil {
		if delivered {
			// The new content was settled before this report changed the publication state.
			_, err = c.reconcileDelivery(d, nil)
		} else {
			_, err = c.settle(d, "", nil, false)
		}
	}
	return next, err
}

// nodeCause returns the cause on the asking node that reason names, and its repair, as the ledger
// keeps them.
func nodeCause(reason string) (string, bool) {
	cause, local := strings.CutPrefix(reason, merge.ReasonNodeCannotConfirm+": ")
	if !local {
		return "", false
	}
	cause, _ = domain.RedactText(cause)
	return cause, true
}

// deliverExternal makes the content an external change holds the delivery of the item, so that it
// is reviewed. It is checked like the receipt of a worker. Only the change of the current delivery
// can deliver. taken is false when the item cannot take a delivery now; the node reports the
// content again.
func (c command) deliverExternal(d domain.Dossier, se domain.SideEffect, req ResolveSideEffectRequest) (taken, delivered bool, err error) {
	content := *req.ObservedArtifact
	evidence, err := validateReceipt(domain.Run{Role: domain.RunWorker}, RunReceipt{
		Outcome: domain.RunSucceeded, DeliverySHA256: &content.SHA256, BundleFiles: req.BundleFiles, RepoDeliveries: req.RepoDeliveries,
		Artifacts: append([]domain.Artifact{content}, req.ObservedFiles...),
	})
	if err != nil {
		return false, false, err
	}
	matches, err := dispatch.DeliveryRuns(c.ctx, c.tx, d)
	if err != nil {
		return false, false, err
	}
	if domain.TerminalState(d.State) || se.IntentRev != d.Intent.Rev || !matches[se.RunID] || d.Delivery == nil || d.Delivery.ArtifactSHA256 == content.SHA256 {
		return true, false, nil
	}
	own, _, err := publishedEntry(c.ctx, c.tx, d, se)
	if err != nil {
		return false, false, err
	}
	// Content changed outside is about commits: the files of the delivery stay with it.
	if evidence.files, err = dispatch.DeliveredFiles(c.ctx, c.tx, d); err != nil {
		return false, false, err
	}
	fixed, err := c.fixedEntries(d, func(id domain.ID) bool { return id != own.RepoID })
	if err == nil {
		err = validateRepositoryDelivery(d, req.RepoDeliveries, evidence, fixed)
	}
	if err != nil {
		return false, false, err
	}
	if d.State != domain.DossierRunning && d.State != domain.DossierDelivered {
		return false, false, nil
	}
	links, err := c.tx.ArtifactLinks(c.ctx, d.ID)
	if err != nil {
		return false, false, err
	}
	for _, hash := range evidence.hashes {
		if c.s.cfg.CAS != nil {
			if err := c.s.cfg.CAS.Verify(c.ctx, evidence.artifacts[hash]); err != nil {
				return false, false, err
			}
		}
		if err := c.recordReceiptArtifact(evidence.artifacts[hash], &d.ID); err != nil {
			return false, false, err
		}
		if slices.ContainsFunc(links, func(link domain.ArtifactLink) bool {
			return link.RunID != nil && *link.RunID == se.RunID && link.ArtifactSHA256 == hash
		}) {
			continue
		}
		if err := c.linkRunArtifact(d.ID, se.RunID, se.IntentRev, hash, domain.ID(se.OpID)); err != nil {
			return false, false, err
		}
	}
	if err := c.revokeRunsExcept(d.ID, dispatch.ExternalCommitCode, se.RunID); err != nil {
		return false, false, err
	}
	if d, err = c.returnToDelivered(d, "external_change", nil); err != nil {
		return false, false, err
	}
	d, err = c.deliver(d, content.SHA256, dispatch.ExternalCommitCode, req.RepoDeliveries, evidence.files, se.RunID, domain.ID(se.OpID))
	if err == nil {
		_, err = c.settle(d, "", nil, false)
	}
	return err == nil, err == nil, err
}

// fixedEntries maps each repository of the current manifest that keep names to its commit.
func (c command) fixedEntries(d domain.Dossier, keep func(domain.ID) bool) (map[domain.ID]domain.Hash, error) {
	manifest, err := dispatch.RepositoryDeliveries(c.ctx, c.tx, d)
	fixed := make(map[domain.ID]domain.Hash)
	for _, entry := range manifest {
		if keep(entry.RepoID) {
			fixed[entry.RepoID] = entry.CommitSHA256
		}
	}
	return fixed, err
}

// askExternalDeadline asks the owner once per operation whether to go on waiting for people outside.
func (c command) askExternalDeadline(d domain.Dossier, se domain.SideEffect, question string) error {
	key := domain.AboutExternalChange.Key(string(se.OpID) + ":deadline")
	asks, err := c.tx.Asks(c.ctx, &d.ID)
	if err != nil || slices.ContainsFunc(asks, func(ask domain.Ask) bool {
		return ask.RootCauseKey == key && ask.State != domain.AskWithdrawn
	}) {
		return err
	}
	return c.openHoldAsk(d, key, question, "acknowledge", "park", "cancel")
}

// tellExternal tells the owner one thing about the external change of se.
func (c command) tellExternal(d domain.Dossier, se domain.SideEffect, what, message string) error {
	return c.tell(noticeExternal+":"+string(se.OpID)+":"+what, d.Owner, message, d.ID)
}

func (c command) tellLanded(d domain.Dossier, se domain.SideEffect, landed string) error {
	return c.tellExternal(d, se, "landed", fmt.Sprintf("The external change %s landed on %s as %s although the item no longer wanted it.",
		se.ResultRef, se.Target, landed))
}

// withdrawEffectAsks withdraws the unanswered Asks about topic that name se; without a topic, all
// of them, and what was told about its external change.
func (c command) withdrawEffectAsks(se domain.SideEffect, topic domain.AskTopic) error {
	asks, err := c.tx.Asks(c.ctx, &se.DossierID)
	if err != nil {
		return err
	}
	for _, ask := range asks {
		if (ask.State == domain.AskOpen || ask.State == domain.AskTimedOut) &&
			(topic == "" || ask.Is(topic)) && strings.Contains(ask.RootCauseKey, string(se.OpID)) {
			if _, err := c.closeAsk(ask, domain.AskWithdrawn, nil, nil, false, ""); err != nil {
				return err
			}
		}
	}
	if topic != "" {
		return nil
	}
	return c.endNotices(func(about, rest string, _ domain.Alert) bool {
		return about == noticeExternal && strings.HasPrefix(rest, string(se.OpID)+":")
	})
}

// externalHoldsMerge reports whether publishing the current delivery has to wait: for people,
// for a new delivery, or for an unknown outcome to be resolved.
func externalHoldsMerge(effects []domain.SideEffect, matches map[domain.ID]bool) bool {
	return slices.ContainsFunc(effects, func(se domain.SideEffect) bool {
		return se.State == domain.SideEffectOutcomeUnknown ||
			matches[se.RunID] && (se.State == domain.SideEffectSubmitted || merge.NeedsNewDelivery(se))
	})
}

// repositoryPublications derives the state of each repository of an item over several from the
// recorded operations of its current goal.
func repositoryPublications(ctx context.Context, r store.Reader, d domain.Dossier, effects []domain.SideEffect) ([]domain.RepositoryPublication, error) {
	landed, err := dispatch.Landed(ctx, r, d)
	if err != nil || len(d.RepoTargets) <= 1 {
		return nil, err
	}
	repos, err := r.Repositories(ctx)
	if err != nil {
		return nil, err
	}
	var out []domain.RepositoryPublication
	for _, target := range d.RepoTargets {
		repo := domain.Repository{ID: target.RepoID, Root: string(target.RepoID)}
		if i := slices.IndexFunc(repos, func(known domain.Repository) bool { return known.ID == repo.ID }); i >= 0 {
			repo = repos[i]
		}
		status := domain.RepositoryPublication{RepoID: repo.ID, Name: path.Base(repo.Root), State: "not_started"}
		var last domain.SideEffect
		for _, se := range effects {
			if dispatch.PublishesRepository(d, repo, se) && !se.RequestedAt.Before(last.RequestedAt) {
				last = se
			}
		}
		se, done := landed[repo.ID]
		if done {
			last = se
		}
		switch {
		case done && last.Reason == domain.SideEffectAlreadyPresent:
			status.State, status.Reason = "landed", last.Reason
		case done:
			status.State, status.Ref = "landed", last.ResultRef
		case last.State == domain.SideEffectOutcomeUnknown:
			status.State, status.Ref = string(last.State), last.ResultRef
		case merge.ExternalOpen(last):
			status.State, status.Ref = string(domain.SideEffectSubmitted), last.ResultRef
		case merge.ExternalClosed(last) || last.Reason == merge.ReasonRebaseConflict:
			status.State, status.Ref, status.Reason = "closed", last.ResultRef, last.Reason
		}
		out = append(out, status)
	}
	return out, nil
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

// submittedRef names the submitted change of an item, or is empty.
func submittedRef(d domain.Dossier, effects []domain.SideEffect) string {
	change := submittedChange(effects, d.ID)
	if change == nil {
		return ""
	}
	ref := cmp.Or(change.ResultRef, string(change.OpID))
	if change.IntentRev != d.Intent.Rev {
		if d.State == domain.DossierDelivered && d.Delivery != nil && d.Delivery.IntentRev == d.Intent.Rev {
			return ref + ": a newer version is ready to publish here"
		}
		return ref + ": a newer version is in work"
	}
	if d.State == domain.DossierDelivered {
		return ref
	}
	return ""
}

// externalFinding briefs the worker after the external system closed the change or was found to
// hold files that cannot be reviewed.
func externalFinding(se domain.SideEffect, delivered string) string {
	code, reason, _ := strings.Cut(se.Reason, ": ")
	if code == merge.ReasonContentMismatch {
		return fmt.Sprintf("%s holds other files than the reviewed delivery %s, as its version %q. "+
			"They cannot be reviewed as they are: %q. "+
			"Correct the delivery and keep its intent; the same files are not accepted again.", se.Target, delivered, se.ResultRef, reason)
	}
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
		if slices.ContainsFunc(targets[:i], func(other domain.PublicationTarget) bool { return other.Branch == t.Branch }) {
			return domain.Repository{}, invalid("branch " + t.Branch + " is listed twice")
		}
		switch {
		case repo.External() && (t.Branch != "" || t.PublishTo == "" || strings.HasPrefix(t.PublishTo, domain.SharedGitPrefix)):
			return domain.Repository{}, invalid("the target of an external place is <publisher>=<external target>")
		case !repo.External() && (!branchPattern.MatchString(t.Branch) || domain.IsFleetBranch(t.Branch)):
			return domain.Repository{}, invalid(fmt.Sprintf("target branch %q must be a full ref such as refs/heads/main", t.Branch))
		case strings.HasPrefix(t.PublishTo, domain.SharedGitPrefix):
			if err := validateSharedGitTarget(t); err != nil {
				return domain.Repository{}, err
			}
		case t.PublishTo != "" && (!publishToPattern.MatchString(t.PublishTo) || strings.Contains(t.PublishTo, "refs/heads/")):
			return domain.Repository{}, invalid("a target publishes to <publisher>=<external target>, git=<URL>#<branch>, or local, and an external target may not contain refs/heads/")
		case t.External() != "" && slices.ContainsFunc(slices.Concat(taken, targets[:i]), func(other domain.PublicationTarget) bool {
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
		branch, selected := dispatch.ItemBranch(repo, d)
		uses := selected || slices.ContainsFunc(d.RepoTargets, func(t domain.RepoTarget) bool { return t.RepoID == repo.ID })
		if domain.TerminalState(d.State) || !uses {
			continue
		}
		_, before := repo.Target(branch)
		if _, after := next.Target(branch); before == nil && after != nil {
			return domain.Repository{}, fmt.Errorf("open item %s uses branch %s: %w: %w", d.ID, branch, after, store.ErrConflict)
		}
		landed, err := dispatch.Landed(c.ctx, c.tx, d)
		if err != nil {
			return domain.Repository{}, err
		}
		// What landed is known by its target, and must not be published again elsewhere.
		if se, ok := landed[repo.ID]; ok && !dispatch.PublishesRepository(d, next, se) {
			return domain.Repository{}, fmt.Errorf("open item %s landed on %s: %w", d.ID, se.Target, store.ErrConflict)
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
	effects, err := c.tx.SideEffects(c.ctx, store.SideEffectFilter{Scope: store.SideEffectsMergeProbesOrRequested})
	return slices.DeleteFunc(effects, func(se domain.SideEffect) bool {
		_, external := repo.ExternalTarget(se.Target)
		return !external || !merge.ExternalOpen(se) && se.State != domain.SideEffectRequested
	}), err
}

// checkBind refuses a binding of item id to an unlisted branch, and one that moves the item away
// from the branch its open external change was made for.
func (c command) checkBind(before, after domain.Repository, ref string, id domain.ID) error {
	if _, err := after.Target(ref); err != nil && !domain.IsFleetBranch(ref) {
		return invalid(err.Error())
	}
	d, err := c.tx.Dossier(c.ctx, id)
	if err != nil {
		return err
	}
	was, _ := dispatch.ItemBranch(before, d)
	if is, _ := dispatch.ItemBranch(after, d); is == was {
		return nil
	}
	open, err := c.openChanges(before)
	if err != nil {
		return err
	}
	for _, se := range open {
		if se.DossierID == id {
			return fmt.Errorf("external change %s of item %s for branch %s is still open: %w", cmp.Or(se.ResultRef, string(se.OpID)), id, was, store.ErrConflict)
		}
	}
	return nil
}

func validateSharedGitTarget(t domain.PublicationTarget) error {
	rawURL, branch, ok := t.SharedGit()
	if !ok {
		return invalid(`a shared Git target must be "git=<URL>#<branch>"`)
	}
	ref := branch
	if !strings.HasPrefix(ref, "refs/") {
		ref = "refs/heads/" + ref
	}
	if !branchPattern.MatchString(ref) || domain.IsFleetBranch(ref) {
		return invalid(fmt.Sprintf("shared Git branch %q is invalid", branch))
	}
	if strings.HasPrefix(rawURL, "-") || strings.ContainsAny(rawURL, " \t\r\n") {
		return invalid("shared Git URL must not start with '-' or contain whitespace")
	}
	// Only secrets are refused here: an ordinary path or https address is fine.
	if len(domain.SecretHits("shared Git URL", []byte(rawURL))) > 0 {
		return invalid("shared Git URL must not contain credentials or tokens")
	}
	if strings.Contains(rawURL, "://") {
		u, err := url.Parse(rawURL)
		if err != nil || u.Scheme == "" {
			return invalid("shared Git URL is malformed")
		}
		if u.RawQuery != "" {
			return invalid("shared Git URL must not contain query parameters or tokens")
		}
		if u.User != nil {
			if _, hasPass := u.User.Password(); hasPass {
				return invalid("shared Git URL must not contain a password or token")
			}
			if strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https") {
				return invalid("HTTP(S) shared Git URL must not contain a username or token")
			}
		}
	} else if at := strings.Index(rawURL, "@"); at >= 0 {
		beforeAt := rawURL[:at]
		if !strings.Contains(beforeAt, "/") && strings.Contains(beforeAt, ":") {
			return invalid("shared Git URL must not contain a password or token")
		}
	}
	return nil
}

func mergeSideEffectRepo(ctx context.Context, r store.Reader, repos []domain.Repository, se domain.SideEffect) (domain.Repository, string, bool) {
	d, err := r.Dossier(ctx, se.DossierID)
	if err != nil || merge.IsExternal(se) {
		return domain.Repository{}, "", false
	}
	return effectBranch(repos, d.RepoTargets, se)
}

func sharedGitRepo(ctx context.Context, r store.Reader, repos []domain.Repository, se domain.SideEffect) (domain.Repository, domain.PublicationTarget, bool) {
	if se.Action != domain.ActionMerge || merge.IsExternal(se) {
		return domain.Repository{}, domain.PublicationTarget{}, false
	}
	repo, ref, ok := mergeSideEffectRepo(ctx, r, repos, se)
	if !ok {
		return domain.Repository{}, domain.PublicationTarget{}, false
	}
	publishTo, err := dispatch.RecordedPublishTo(ctx, r, se)
	if err != nil {
		return domain.Repository{}, domain.PublicationTarget{}, false
	}
	if _, _, shared := domain.ParseSharedGit(publishTo); !shared {
		return domain.Repository{}, domain.PublicationTarget{}, false
	}
	return repo, domain.PublicationTarget{Branch: ref, PublishTo: publishTo}, true
}

func nodeServesRepo(ctx context.Context, r store.Reader, nodeID, repoID domain.ID) bool {
	node, err := r.Node(ctx, nodeID)
	if err != nil {
		return false
	}
	retired, err := retiredNodes(ctx, r)
	if err != nil || retired[nodeID] != nil {
		return false
	}
	return slices.Contains(node.Repos, repoID)
}

// unregisteredSharedRepoWarnings returns one warning per non-external repository that has no
// registered target while served by at least two active nodes (different machines or members).
func unregisteredSharedRepoWarnings(ctx context.Context, r store.Reader, filter []domain.ID) ([]string, error) {
	repos, err := r.Repositories(ctx)
	if err != nil {
		return nil, err
	}
	nodes, err := r.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	retired, err := retiredNodes(ctx, r)
	if err != nil {
		return nil, err
	}
	counts := map[domain.ID]int{}
	for _, node := range nodes {
		if retired[node.ID] != nil {
			continue
		}
		for _, id := range node.Repos {
			counts[id]++
		}
	}
	var warnings []string
	for _, repo := range repos {
		if repo.External() || len(repo.Targets) > 0 || counts[repo.ID] < 2 {
			continue
		}
		if len(filter) > 0 && !slices.Contains(filter, repo.ID) {
			continue
		}
		warnings = append(warnings, fmt.Sprintf(
			`repository %s (%s) is served by %d nodes with no shared target, so each will merge for itself. Register a working branch with teuet repo add --path %s --target "integration:git=<URL>#integration" (or --target "integration:local" for local merges). Name integration in each Git item with --repo-target.`,
			repo.ID, path.Base(repo.Root), counts[repo.ID], strconv.Quote(repo.Root)))
	}
	return warnings, nil
}
