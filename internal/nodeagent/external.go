package nodeagent

import (
	"cmp"
	"context"
	"errors"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

const (
	externalAskSeconds   = 300 // between two questions when the publisher names no time
	externalFailureLimit = 5   // failed calls in a row before the outcome counts as unknown
)

type externalWatch struct {
	next     time.Time
	failures int
}

// publisherFor finds teuet-publisher-<name> on the node's own path for "<name>=<target>" and
// starts the request a query needs.
func publisherFor(publishTo, root string, opID domain.Hash) (*plugin.CommandPublisher, plugin.PublisherRequest, error) {
	name, target, _ := strings.Cut(publishTo, "=")
	path, err := exec.LookPath("teuet-publisher-" + name)
	return plugin.NewCommandPublisher(path), plugin.PublisherRequest{OpID: string(opID), Target: target, Repository: root}, err
}

// publishExternal hands the reviewed delivery to the publisher under the fence of a merge run
// and records the reply. It never waits for people (SPEC §4.10).
func (a *agent) publishExternal(ctx context.Context, run domain.Run, batch mergeBatchInput, root string) kernel.RunReceipt {
	delivery := batch.Candidates[0].CommitOID
	req := merge.FenceRequest(run.ID, run.LeaseEpoch, batch.Candidates[0])
	publisher, call, lookErr := publisherFor(batch.PublishTo, root, req.OpID)
	message, messageErr := merge.RunGit(ctx, root, "log", "-1", "--format=%B", delivery)
	base, baseErr := gitLine(ctx, root, "merge-base", batch.TargetRef, delivery)
	if err := errors.Join(lookErr, messageErr, baseErr); err != nil {
		return environmentFailure("prepare publication: %v", err)
	}
	receipt := kernel.RunReceipt{Outcome: domain.RunSucceeded}
	if merge.ForbiddenCommitMessage(message) {
		failReceipt(&receipt, plugin.ErrorFailure, merge.ReasonForbiddenCommitMessage)
		return receipt
	}
	fence := NewFence(a.client)
	check, err := fence.Check(ctx, req)
	if err != nil {
		return environmentFailure("check publication: %v", err)
	}
	answer := kernel.ResolveSideEffectRequest{State: check.State, Reason: check.Reason}
	if check.Allowed {
		reply, err := publisher.Publish(ctx, plugin.PublisherRequest{OpID: call.OpID, Target: call.Target, Delivery: &plugin.PublisherDelivery{
			SHA256: string(batch.DeliverySHA256),
			Commit: &plugin.PublisherCommit{Repository: root, ID: delivery, Base: base},
		}})
		var refused *plugin.PublisherError
		if err != nil && !errors.As(err, &refused) {
			// The change may exist: ask once, and never publish blindly again.
			if reply, err = publisher.Query(ctx, call); err != nil {
				reply, refused = plugin.PublisherReply{State: plugin.PublisherUnknown, Reason: "no readable answer to publish"}, nil
			}
		}
		if refused != nil {
			answer = kernel.ResolveSideEffectRequest{State: domain.SideEffectFenceRejected, Reason: merge.ReasonPublishRefused}
		} else if answer, err = a.externalOutcome(ctx, root, kernel.ExternalChange{
			LocalRef: batch.TargetRef, OpID: req.OpID, DeliverySHA256: batch.DeliverySHA256,
		}, reply); err != nil || answer.ObservedArtifact != nil {
			// It was not compared, or holds other content, which only a report can carry. As
			// submitted it stays on the list this node asks about.
			answer = kernel.ResolveSideEffectRequest{State: domain.SideEffectSubmitted, ResultRef: reply.ExternalRef}
		}
		if err := fence.RecordOutcome(ctx, req.OpID, run.ID, run.LeaseEpoch, answer.State, answer.ResultRef, answer.Reason); err != nil {
			return environmentFailure("record publication: %v", err)
		}
		if refused != nil {
			return environmentFailure("%v", refused)
		}
	}
	switch answer.State {
	case domain.SideEffectOutcomeUnknown:
		receipt.Outcome = domain.RunOutcomeUnknown
	case domain.SideEffectFenceRejected:
		failReceipt(&receipt, plugin.ErrorFailure, "%s", answer.Reason)
	}
	return receipt
}

// askExternal asks about every listed change that is due. The waits live in memory only; a
// restarted node asks at once.
func (a *agent) askExternal(ctx context.Context) error {
	a.mu.Lock()
	changes := a.external
	a.mu.Unlock()
	watches := make(map[kernel.ExternalChange]externalWatch, len(changes))
	for _, change := range changes {
		watch := a.externalWatches[change]
		if !a.now().Before(watch.next) {
			answer, seconds, err := a.askPublisher(ctx, change)
			watch.failures++
			if err == nil {
				watch.failures = 0
			} else if answer = (kernel.ResolveSideEffectRequest{}); watch.failures >= externalFailureLimit {
				answer = kernel.ResolveSideEffectRequest{State: domain.SideEffectOutcomeUnknown, Reason: "external_unreachable"}
			}
			watch.next = a.now().Add(time.Duration(cmp.Or(seconds, externalAskSeconds)) * time.Second)
			if answer.State != "" {
				answer.OpID, answer.RunID = change.OpID, change.RunID
				if _, err := a.client.ResolveSideEffect(ctx, answer); err != nil {
					watch.next = time.Time{}
				}
			}
		}
		watches[change] = watch
	}
	a.externalWatches = watches
	return nil
}

// askPublisher withdraws an unwanted change and reads its state. It also returns the seconds
// the publisher wants to be left alone.
func (a *agent) askPublisher(ctx context.Context, change kernel.ExternalChange) (answer kernel.ResolveSideEffectRequest, seconds int, err error) {
	root := a.cfg.RepoRoots[change.RepoID]
	publisher, call, err := publisherFor(change.PublishTo, root, change.OpID)
	if err != nil {
		return answer, 0, err
	}
	call.ExternalRef = change.ExternalRef
	if change.Withdraw && change.ExternalRef != "" {
		_, err = publisher.Withdraw(ctx, call)
	}
	unsupported := errors.Is(err, plugin.ErrPublisherUnsupported)
	var reply plugin.PublisherReply
	if err == nil || unsupported {
		reply, err = publisher.Query(ctx, call)
	}
	var refused *plugin.PublisherError
	if errors.As(err, &refused) {
		return answer, refused.RetryAfterSeconds, err
	}
	if err == nil {
		answer, err = a.externalOutcome(ctx, root, change, reply)
	}
	if unsupported && answer.State == domain.SideEffectSubmitted {
		answer.Reason = merge.ReasonWithdrawUnsupported
	}
	return answer, reply.RetryAfterSeconds, err
}

// externalOutcome turns a publisher reply into the outcome L0 records. An observed commit is
// compared with the delivery, and other content comes back as an artifact to review. A landed
// commit counts as committed only once the local branch contains it.
func (a *agent) externalOutcome(ctx context.Context, root string, change kernel.ExternalChange, reply plugin.PublisherReply) (kernel.ResolveSideEffectRequest, error) {
	out := kernel.ResolveSideEffectRequest{State: domain.SideEffectOutcomeUnknown, ResultRef: reply.ExternalRef, Reason: reply.Reason}
	if reply.ObservedCommit != "" && (reply.State == plugin.PublisherSubmitted || reply.State == plugin.PublisherCommitted) {
		delivery, err := plugin.ReadCommit(a.cfg.CASRoot, change.DeliverySHA256)
		if err != nil {
			return out, err
		}
		same, err := sameContent(ctx, root, reply.ObservedCommit, delivery)
		if err != nil {
			return out, err
		}
		if !same {
			content, err := plugin.PutCommit(a.cfg.CASRoot, reply.ObservedCommit)
			if err != nil {
				return out, err
			}
			out.ObservedArtifact = &content
		}
	}
	switch reply.State {
	case plugin.PublisherSubmitted:
		out.State, out.Reason = domain.SideEffectSubmitted, ""
	case plugin.PublisherRejected:
		out.State, out.Reason = domain.SideEffectFenceRejected, merge.ReasonExternalClosed+": "+reply.Reason
	case plugin.PublisherCommitted:
		out.State, out.ResultRef, out.Reason = domain.SideEffectCommitted, reply.ObservedCommit, "external content compared"
		return out, containLanded(ctx, root, change.LocalRef, reply.ObservedCommit, change.OpID)
	}
	return out, nil
}

// containLanded fast-forwards the local branch to landed unless it already contains it.
func containLanded(ctx context.Context, root, ref, landed string, opID domain.Hash) error {
	tip, err := gitLine(ctx, root, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return err
	}
	if _, err := merge.RunGit(ctx, root, "merge-base", "--is-ancestor", landed, tip); err == nil {
		return nil
	}
	return merge.UpdateProtectedRef(ctx, root, ref, tip, landed, opID, nil, func() error { return nil })
}

// sameContent reports whether landed carries exactly the reviewed delivery, replayed onto what
// landed before it by the same replay as a local merge (SPEC §4.10).
func sameContent(ctx context.Context, root, landed, delivery string) (bool, error) {
	if landed == delivery {
		return true, nil
	}
	// What the delivery adds is counted from the first parent: a merge commit contains the
	// delivery itself, so its own merge base would show an empty change.
	parent, err := firstParent(ctx, root, landed, "1")
	if err != nil || parent == "" {
		return false, err
	}
	tree, treeErr := gitLine(ctx, root, "rev-parse", landed+"^{tree}")
	// A delivery that contains what landed before it needs no replay, which would drop the
	// conflicts its merge commits solved.
	if _, err := merge.RunGit(ctx, root, "merge-base", "--is-ancestor", parent, delivery); err == nil && treeErr == nil {
		if want, err := gitLine(ctx, root, "rev-parse", delivery+"^{tree}"); err != nil || want == tree {
			return err == nil, err
		}
	}
	want, replayErr := replayedTrees(ctx, root, parent, delivery)
	if err := errors.Join(replayErr, treeErr); err != nil {
		return false, err
	}
	// One commit, a squash or a merge: the tree of the replay, and the same changed lines.
	// Without the second condition a part that landed before would go unnoticed, because
	// replaying it again changes nothing.
	if len(want) > 0 && want[len(want)-1] == tree {
		base, baseErr := gitLine(ctx, root, "merge-base", parent, delivery)
		reviewed, reviewedErr := changedLines(ctx, root, base, delivery)
		got, gotErr := changedLines(ctx, root, parent, landed)
		if err := errors.Join(baseErr, reviewedErr, gotErr); err != nil || got == reviewed {
			return err == nil, err
		}
	}
	// A rebase of n > 1 commits: every step has the tree of the replayed step.
	n, err := gitLine(ctx, root, "rev-list", "--count", "--no-merges", parent+".."+delivery)
	if err != nil || n == "0" || n == "1" {
		return false, err
	}
	start, err := firstParent(ctx, root, landed, n)
	if err != nil || start == "" {
		return false, err
	}
	got, err := linearTrees(ctx, root, start, landed)
	if err != nil || strconv.Itoa(len(got)) != n {
		return false, err
	}
	want, err = replayedTrees(ctx, root, start, delivery)
	return slices.Equal(got, want), err
}

// changedLines is the difference from a to b without positions and object IDs.
func changedLines(ctx context.Context, root, a, b string) (string, error) {
	diff, err := merge.RunGit(ctx, root, "diff-tree", "-p", "-U0", "--no-renames", a, b)
	var out strings.Builder
	for line := range strings.Lines(diff) {
		if !strings.HasPrefix(line, "@@") && !strings.HasPrefix(line, "index ") {
			out.WriteString(line)
		}
	}
	return out.String(), err
}

// firstParent is the commit n first-parent steps before oid, or "" when history is shorter.
func firstParent(ctx context.Context, root, oid, n string) (string, error) {
	return gitLine(ctx, root, "rev-list", "--first-parent", "--skip="+n, "--max-count=1", oid)
}

// replayedTrees replays delivery onto start and returns the tree of every step, or none when
// the replay conflicts.
func replayedTrees(ctx context.Context, root, start, delivery string) ([]string, error) {
	head, err := replay(ctx, root, start, delivery)
	if errors.Is(err, merge.ErrApplyFailed) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return linearTrees(ctx, root, start, head)
}

// linearTrees lists the trees of start..end, oldest first, or none when a merge is among them.
func linearTrees(ctx context.Context, root, start, end string) ([]string, error) {
	out, err := merge.RunGit(ctx, root, "log", "--reverse", "--topo-order", "--format=%T %P", start+".."+end)
	if err != nil {
		return nil, err
	}
	var trees []string
	for line := range strings.Lines(out) {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, nil
		}
		trees = append(trees, fields[0])
	}
	return trees, nil
}

func gitLine(ctx context.Context, root string, args ...string) (string, error) {
	out, err := merge.RunGit(ctx, root, args...)
	return strings.TrimSpace(out), err
}
