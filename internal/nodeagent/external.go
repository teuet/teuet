package nodeagent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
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
	change   kernel.ExternalChange
	next     time.Time
	failures int
	reported int64 // the last heartbeat started before other content was reported; its list may be out of date
}

// localFailure is a failure on this node, not of the outside place: its cause in plain words and
// the command that repairs it. It names no path, because the ledger shows none.
type localFailure struct {
	error
	cause string
}

func (f localFailure) Unwrap() error { return f.error }

// publisherFor finds teuet-publisher-<name> on the node's own path for "<name>=<target>" and
// starts the request a query needs. A place without a branch ref takes files: a query writes what
// it holds into observe, an empty directory.
func publisherFor(publishTo, ref, root, observe string, opID domain.Hash) (*plugin.CommandPublisher, plugin.PublisherRequest, error) {
	name, target, _ := strings.Cut(publishTo, "=")
	path, err := exec.LookPath("teuet-publisher-" + name)
	call := plugin.PublisherRequest{OpID: string(opID), Target: target}
	if ref == "" {
		call.ObservePath = observe
	} else {
		call.Repository = root
	}
	return plugin.NewCommandPublisher(path), call, err
}

var errForbiddenMessage = errors.New(merge.ReasonForbiddenCommitMessage)

// publisherDelivery is the reviewed delivery in the form its target takes. The files of a bundle
// are unpacked into dir, read-only.
func (a *agent) publisherDelivery(ctx context.Context, batch merge.Delivery, root, dir string) (*plugin.PublisherDelivery, error) {
	out := &plugin.PublisherDelivery{SHA256: string(batch.DeliverySHA256)}
	if batch.TargetRef == "" {
		out.Files = &plugin.PublisherFiles{Path: dir}
		if _, err := a.unpackBundle(ctx, batch.DeliverySHA256, dir); err != nil {
			return nil, err
		}
		return out, makeReadOnly(dir)
	}
	commit := batch.Candidate.CommitOID
	message, messageErr := merge.RunGit(ctx, root, "log", "-1", "--format=%B", commit)
	base, baseErr := gitLine(ctx, root, "merge-base", batch.TargetRef, commit)
	if err := errors.Join(messageErr, baseErr); err != nil {
		return nil, err
	}
	if merge.ForbiddenCommitMessage(message) {
		return nil, errForbiddenMessage
	}
	out.Commit = &plugin.PublisherCommit{Repository: root, ID: commit, Base: base}
	return out, nil
}

// publishExternal hands the reviewed delivery to the publisher under the fence of a merge run
// and records the reply. It never waits for people (SPEC §12.4).
func (a *agent) publishExternal(ctx context.Context, run domain.Run, batch merge.Delivery, root string) kernel.RunReceipt {
	scratch, err := os.MkdirTemp(merge.TempDir(ctx), "teuet-publish-*")
	if err != nil {
		return environmentFailure("prepare publication: %v", err)
	}
	observe := filepath.Join(scratch, "observed")
	req := merge.FenceRequest(run.ID, run.LeaseEpoch, batch.Candidate)
	publisher, call, lookErr := publisherFor(batch.PublishTo, batch.TargetRef, root, observe, req.OpID)
	delivery, err := a.publisherDelivery(ctx, batch, root, filepath.Join(scratch, "delivery"))
	receipt := kernel.RunReceipt{Outcome: domain.RunSucceeded}
	if errors.Is(err, errForbiddenMessage) {
		failReceipt(&receipt, plugin.ErrorFailure, "%v", err)
		return receipt
	}
	if err := errors.Join(lookErr, err, os.Mkdir(observe, 0o700)); err != nil {
		return environmentFailure("prepare publication: %v", err)
	}
	fence := &clientFence{client: a.client}
	check, err := fence.check(ctx, req, &call.Answers)
	if err != nil {
		return environmentFailure("check publication: %v", err)
	}
	answer := kernel.ResolveSideEffectRequest{State: check.State, Reason: check.Reason}
	if check.Allowed {
		if err := ctx.Err(); err != nil {
			return environmentFailure("begin publication: %v", err)
		}
		ctx = context.WithoutCancel(ctx)
		call.OpID = string(check.OpID)
		var reply plugin.PublisherReply
		var publishedRef string
		endedBeforePublish := false
		if check.OpID != req.OpID {
			// The earlier goal's change may have ended before this node got to update it.
			reply, err = publisher.Query(ctx, call)
			endedBeforePublish = err == nil && (reply.State == plugin.PublisherCommitted || reply.State == plugin.PublisherRejected)
		}
		if !endedBeforePublish {
			reply, err = publisher.Publish(ctx, plugin.PublisherRequest{OpID: call.OpID, Target: call.Target, Delivery: delivery, Answers: call.Answers})
			publishedRef = reply.ExternalRef
		}
		if !endedBeforePublish && delivery.Files != nil && reply.State == plugin.PublisherCommitted {
			if check.OpID == req.OpID {
				reply.State = plugin.PublisherSubmitted // only a query shows what the place holds; it follows
			} else if reply, err = publisher.Query(ctx, call); err != nil {
				// A failed query gives no evidence about which delivery landed.
				reply, err = plugin.PublisherReply{State: plugin.PublisherUnknown, Reason: "no readable answer to query"}, nil
			}
		}
		var refused *plugin.PublisherError
		if err != nil && !errors.As(err, &refused) {
			// The change may exist: ask once, and never publish blindly again.
			if reply, err = publisher.Query(ctx, call); err != nil {
				reply, refused = plugin.PublisherReply{State: plugin.PublisherUnknown, Reason: "no readable answer to publish"}, nil
			}
		}
		compareEarlier := endedBeforePublish
		if endedBeforePublish {
			answer = kernel.ResolveSideEffectRequest{State: domain.SideEffectSubmitted, ResultRef: reply.ExternalRef}
		} else if refused != nil {
			answer = kernel.ResolveSideEffectRequest{State: domain.SideEffectFenceRejected, Reason: merge.ReasonPublishRefused}
		} else if answer, err = a.externalOutcome(ctx, call, kernel.ExternalChange{
			RepoID: batch.RepoID, LocalRef: batch.TargetRef, OpID: check.OpID, DeliverySHA256: batch.DeliverySHA256,
		}, reply); err != nil || answer.ObservedArtifact != nil {
			// It was not compared, or holds other content, which only a report can carry. As
			// submitted it stays on the list this node asks about.
			compareEarlier = reply.State == plugin.PublisherCommitted
			answer = kernel.ResolveSideEffectRequest{State: domain.SideEffectSubmitted, ResultRef: reply.ExternalRef}
		}
		if err := fence.record(ctx, kernel.RecordSideEffectRequest{OpID: check.OpID, ExternalRef: publishedRef, CompareEarlier: compareEarlier, RunID: run.ID, LeaseEpoch: run.LeaseEpoch,
			LeaseNonce: leaseNonce(ctx), State: answer.State, ResultRef: answer.ResultRef, Reason: answer.Reason,
			Comments: reply.Comments}); err != nil {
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
// restarted node asks at once. Other content that was reported became the delivery, so the change
// is not compared again before a heartbeat that began after the report has listed it.
func (a *agent) askExternal(ctx context.Context) error {
	a.mu.Lock()
	changes, from := a.external, a.externalFrom
	a.mu.Unlock()
	watches := make(map[domain.Hash]externalWatch, len(changes))
	for _, change := range changes {
		watch := a.externalWatches[change.OpID]
		if !reflect.DeepEqual(watch.change, change) {
			watch = externalWatch{change: change, reported: watch.reported}
		}
		if from > watch.reported && !a.now().Before(watch.next) {
			answer, seconds, err := a.askPublisher(ctx, change)
			if ctx.Err() != nil {
				return nil // the node stops, which is no failure
			}
			watch.failures++
			var local localFailure
			if err != nil {
				msg, _ := domain.RedactText(err.Error())
				fmt.Fprintf(a.stderr(), "teuet node run: change %s of repository %s not confirmed: %s\n", cmp.Or(change.ExternalRef, string(change.OpID)), change.RepoID, msg)
			}
			if err == nil {
				watch.failures = 0
			} else if errors.As(err, &local) {
				watch.failures = 0
				answer = kernel.ResolveSideEffectRequest{State: domain.SideEffectOutcomeUnknown,
					Reason: fmt.Sprintf("%s: Node %s cannot confirm the change: %s", merge.ReasonNodeCannotConfirm, a.cfg.NodeID, local.cause)}
			} else if _, _, shared := domain.ParseSharedGit(change.PublishTo); !shared && change.PublishTo != "" && watch.failures >= externalFailureLimit {
				answer = kernel.ResolveSideEffectRequest{State: domain.SideEffectOutcomeUnknown, Reason: "external_unreachable"}
			} else {
				answer = kernel.ResolveSideEffectRequest{}
			}
			watch.next = a.now().Add(time.Duration(cmp.Or(seconds, externalAskSeconds)) * time.Second)
			if answer.State != "" {
				answer.OpID, answer.RunID = change.OpID, change.RunID
				if err := a.reportExternal(ctx, answer); err != nil {
					watch.next = time.Time{}
				}
				if answer.ObservedArtifact != nil { // also after an error: L0 may have recorded it
					a.mu.Lock()
					watch.reported = a.heartbeats
					a.mu.Unlock()
				}
			}
		}
		watches[change.OpID] = watch
	}
	a.externalWatches = watches
	return nil
}

// reportExternal sends answer to L0, after the content it carries.
func (a *agent) reportExternal(ctx context.Context, answer kernel.ResolveSideEffectRequest) error {
	if a.cfg.CASPresigner != nil && answer.ObservedArtifact != nil {
		content := kernel.RunReceipt{Artifacts: append([]domain.Artifact{*answer.ObservedArtifact}, answer.ObservedFiles...)}
		defer a.store.forget(content.Artifacts)
		if err := a.uploadReceiptArtifacts(ctx, &content); err != nil {
			return err
		}
	}
	_, err := a.client.ResolveSideEffect(ctx, answer)
	return err
}

// askPublisher withdraws an unwanted change and reads its state. A withdrawal that names the end
// of the change needs no query, except that only a query fills the directory of landed files. It also returns the seconds
// the publisher wants to be left alone.
func (a *agent) askPublisher(ctx context.Context, change kernel.ExternalChange) (answer kernel.ResolveSideEffectRequest, seconds int, err error) {
	if change.PublishTo == "" {
		// A lease can expire while its Git transaction is still running here.
		a.mu.Lock()
		_, active := a.activeRuntimes[change.RunID]
		a.mu.Unlock()
		if active {
			return answer, 0, nil
		}
		root := a.repoRoots()[change.RepoID]
		if root == "" {
			return answer, 0, fmt.Errorf("repository %q is not configured on node %s", change.RepoID, a.cfg.NodeID)
		}
		oid, err := merge.ObserveLocal(ctx, root, change.LocalRef, change.OpID, change.ExternalRef, change.RunID)
		if err != nil {
			return answer, 0, err
		}
		if oid == "" {
			return kernel.ResolveSideEffectRequest{State: domain.SideEffectFenceRejected, Reason: "commit absent from local branch"}, 0, nil
		}
		return kernel.ResolveSideEffectRequest{State: domain.SideEffectCommitted, ResultRef: oid, Reason: "commit observed on local branch"}, 0, nil
	}
	if url, branch, ok := domain.ParseSharedGit(change.PublishTo); ok {
		root := a.repoRoots()[change.RepoID]
		if root == "" {
			return answer, 0, fmt.Errorf("repository %q is not configured on node %s", change.RepoID, a.cfg.NodeID)
		}
		contains, known, tipOID, err := merge.SharedBranchContains(ctx, root, url, branch, change.LocalRef, change.ExternalRef)
		if err != nil || !known {
			return answer, 0, err
		}
		if contains {
			return kernel.ResolveSideEffectRequest{
				State:     domain.SideEffectCommitted,
				ResultRef: change.ExternalRef,
				Reason:    "commit observed on shared branch",
			}, 0, nil
		}
		return kernel.ResolveSideEffectRequest{
			State:     domain.SideEffectFenceRejected,
			ResultRef: tipOID,
			Reason:    "commit absent from shared branch",
		}, 0, nil
	}
	observe, err := os.MkdirTemp("", "teuet-observed-*")
	if err != nil {
		return answer, 0, localFailure{err, "it cannot create a temporary directory. Free space on its disk or set " + nodeTempDirEnv + ", then restart the node."}
	}
	defer removeTree(observe)
	root := a.repoRoots()[change.RepoID]
	publisher, call, err := publisherFor(change.PublishTo, change.LocalRef, root, observe, change.OpID)
	if err != nil {
		name, _, _ := strings.Cut(change.PublishTo, "=")
		return answer, 0, localFailure{err, fmt.Sprintf("it does not find the command teuet-publisher-%s. Install it on the PATH of the node, then restart the node.", name)}
	}
	if change.LocalRef != "" {
		if root == "" {
			return answer, 0, localFailure{fmt.Errorf("repository %q is not served", change.RepoID), noCheckout}
		}
		// The checkout may vanish before the independent hook check has removed it.
		info, statErr := os.Stat(root)
		if os.IsNotExist(statErr) || statErr == nil && !info.IsDir() {
			return answer, 0, localFailure{fmt.Errorf("repository %q checkout is missing", change.RepoID), noCheckout}
		}
	}
	call.ExternalRef = change.ExternalRef
	if change.Answers != nil {
		call.Answers = *change.Answers
	}
	var reply plugin.PublisherReply
	if change.Withdraw && change.ExternalRef != "" {
		reply, err = publisher.Withdraw(ctx, call)
	}
	unsupported := errors.Is(err, plugin.ErrPublisherUnsupported)
	ended := reply.State == plugin.PublisherRejected || reply.State == plugin.PublisherCommitted && call.ObservePath == ""
	if err == nil && !ended || unsupported {
		reply, err = publisher.Query(ctx, call)
	}
	var refused *plugin.PublisherError
	if errors.As(err, &refused) {
		return answer, refused.RetryAfterSeconds, err
	}
	if err == nil {
		answer, err = a.externalOutcome(ctx, call, change, reply)
		if err != nil && !errors.As(err, new(localFailure)) {
			cause := "it cannot compare the files found outside with the delivery. The log of the node names the error."
			if change.LocalRef != "" {
				cause = "it cannot compare the commit found outside with the delivery. Run `git fetch` in the checkout; the log of the node names the error."
			}
			err = localFailure{err, cause}
		}
	}
	if unsupported && answer.State == domain.SideEffectSubmitted {
		answer.Reason = merge.ReasonWithdrawUnsupported
	}
	return answer, reply.RetryAfterSeconds, err
}

// externalOutcome turns a publisher reply into the outcome L0 records. An observed commit, or the
// directory a query filled, is compared with the delivery, and other content comes back stored,
// to be reviewed. A landed commit counts as committed only once the local branch contains it.
func (a *agent) externalOutcome(ctx context.Context, call plugin.PublisherRequest, change kernel.ExternalChange, reply plugin.PublisherReply) (kernel.ResolveSideEffectRequest, error) {
	root := call.Repository
	if strings.HasPrefix(reply.Reason, merge.ReasonNodeCannotConfirm) {
		reply.Reason = "publisher: " + reply.Reason // text from outside never passes for a cause this node found
	}
	out := kernel.ResolveSideEffectRequest{Comments: reply.Comments, State: domain.SideEffectOutcomeUnknown, ResultRef: reply.ExternalRef, Reason: reply.Reason}
	if reply.ObservedCommit != "" && (reply.State == plugin.PublisherSubmitted || reply.State == plugin.PublisherCommitted) {
		delivery, err := a.readCommit(ctx, change.DeliverySHA256)
		if err != nil {
			return out, err
		}
		same, err := sameContent(ctx, root, reply.ObservedCommit, delivery)
		if err != nil {
			return out, err
		}
		if !same {
			content, err := a.putCommit(reply.ObservedCommit)
			if err != nil {
				return out, err
			}
			out.ObservedArtifact = &content
			if err := a.observedManifest(change, &out); err != nil {
				return out, err
			}
		}
	}
	switch reply.State {
	case plugin.PublisherSubmitted:
		out.State, out.Reason = domain.SideEffectSubmitted, ""
		out.FailedChecks = reply.FailedChecks
	case plugin.PublisherRejected:
		out.State, out.Reason = domain.SideEffectFenceRejected, merge.ReasonExternalClosed+": "+reply.Reason
	case plugin.PublisherCommitted:
		if call.ObservePath != "" {
			out.State, out.ResultRef, out.Reason = domain.SideEffectCommitted, reply.ResultRef, "external content compared"
			err := a.observeBundle(call.ObservePath, change.DeliverySHA256, &out)
			return out, err
		}
		out.State, out.ResultRef, out.Reason = domain.SideEffectCommitted, reply.ObservedCommit, "external content compared"
		err := containLanded(ctx, root, change.LocalRef, reply.ObservedCommit, change.OpID)

		return out, err
	}
	return out, nil
}

// observedManifest replaces the observed commit in out by the manifest of an item over several
// repositories, in which only the entry of the changed repository differs.
func (a *agent) observedManifest(change kernel.ExternalChange, out *kernel.ResolveSideEffectRequest) error {
	if change.Manifest == "" {
		return nil
	}
	if err := json.Unmarshal([]byte(change.Manifest), &out.RepoDeliveries); err != nil {
		return err
	}
	for i, entry := range out.RepoDeliveries {
		if entry.RepoID == change.RepoID {
			out.RepoDeliveries[i].CommitSHA256 = out.ObservedArtifact.SHA256
		}
	}
	manifest, err := a.putDelivery(out.RepoDeliveries, change.DeliveryFiles)
	out.ObservedFiles, out.ObservedArtifact = []domain.Artifact{*out.ObservedArtifact}, &manifest
	return err
}

const noCheckout = "it serves no checkout of the repository. Run `teuet repo add` in the checkout, then restart the node."

// containLanded fast-forwards the local branch to landed unless it already contains it. The
// repairs it names pass by teuet's own hook, which guards the branch.
func containLanded(ctx context.Context, root, ref, landed string, opID domain.Hash) error {
	branch := strings.TrimPrefix(ref, "refs/heads/")
	const git = "git -c core.hooksPath=/dev/null"
	tip, err := gitLine(ctx, root, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return localFailure{err, fmt.Sprintf("the checkout has no branch %s. Run there: `%s branch %s %s`", branch, git, domain.ShellQuote(branch), landed)}
	}
	if _, err := merge.RunGit(ctx, root, "merge-base", "--is-ancestor", landed, tip); err == nil {
		return nil
	}
	err = merge.UpdateBranch(ctx, root, ref, tip, landed, opID)
	if err == nil {
		return nil
	}
	cause := fmt.Sprintf("it cannot move the branch %s. Run in the checkout, on that branch: `%s merge --ff-only %s`", branch, git, landed)
	if _, ahead := merge.RunGit(ctx, root, "merge-base", "--is-ancestor", tip, landed); ahead != nil {
		cause = fmt.Sprintf("the branch %s has commits that did not land. Run in the checkout: `%s rebase %s %s`", branch, git, landed, domain.ShellQuote(branch))
	} else if errors.Is(err, merge.ErrDirtyCheckout) {
		cause = fmt.Sprintf("the checkout of the branch %s has uncommitted changes. Run there: `git stash --include-untracked`", branch)
	}
	return localFailure{err, cause}
}

// sameContent reports whether landed carries exactly the reviewed delivery, replayed onto what
// landed before it by the same replay as a local merge, or merged with it when that replay
// conflicts (SPEC §12.4).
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
	if errors.Is(replayErr, merge.ErrTextConflict) {
		// The replay drops merge commits, and with them the conflicts a person resolved there.
		want, replayErr = mergedTree(ctx, root, parent, delivery)
	}
	if errors.Is(replayErr, merge.ErrApplyFailed) {
		replayErr = nil
	}
	if err := errors.Join(replayErr, treeErr); err != nil {
		return false, err
	}
	// One commit, a squash or a merge: the tree made above, and the same changed lines.
	// Without the second condition a part that landed before would go unnoticed, because
	// applying it again changes nothing.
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
	if errors.Is(err, merge.ErrApplyFailed) {
		return false, nil
	}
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

// replayedTrees replays delivery onto start and returns the tree of every step.
func replayedTrees(ctx context.Context, root, start, delivery string) ([]string, error) {
	head, err := replay(ctx, root, start, delivery)
	if err != nil {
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
