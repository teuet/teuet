package nodeagent

import (
	"context"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

func TestSuccessorHandsInUndeliveredCommit(t *testing.T) {
	for _, state := range []string{"first delivery", "repair", "amend", "replay", "repeated loss"} {
		t.Run(state, func(t *testing.T) { checkLostWriter(t, state, 0) })
	}
}

func TestUnfinishedWorkStillRunsWriter(t *testing.T) {
	for _, state := range []string{"no commit", "unchanged repair", "empty commit", "staged", "unstaged", "untracked", "rebase"} {
		t.Run(state, func(t *testing.T) { checkLostWriter(t, state, 1) })
	}
}

func checkLostWriter(t *testing.T, state string, wantCalls int) {
	t.Helper()
	casRoot, trees := t.TempDir(), t.TempDir()
	x := newExternalDrill(t, "", casRoot)
	x.node.cfg.CASRoot = casRoot
	x.node.worktrees = NewGitWorktreeManager(trees)
	x.node.verifier = plugin.NewCommandVerifier(casRoot)
	d := x.create("Document the command", domain.Check{ID: "guide", Kind: domain.CheckProbe, Required: true, Spec: "git grep Instructions"})
	run := func(role domain.RunRole) (kernel.PullLeaseResult, kernel.RunReceipt) {
		lease := x.pull(role)
		return lease, x.node.executeRun(x.ctx, *lease.Run, lease)
	}
	rt := x.node.runtimes["fake"].(*fakeRuntime)
	commit := func(dir, content string) {
		writeFile(t, dir, "docs/guide.md", content)
		testGit(t, dir, "add", "docs/guide.md")
		testGit(t, dir, "commit", "-m", content)
	}
	rt.startHandler = func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
		commit(req.CWD, "Draft")
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
	}
	repair := state == "repair" || state == "amend" || state == "replay" || state == "unchanged repair"
	if repair {
		first, receipt := run(domain.RunWorker)
		x.finish(first.Run, receipt)
		for range 2 {
			check, result := run(domain.RunVerifier)
			x.equal("failed check", result.Probes[0].Result, domain.VerificationFail)
			x.finish(check.Run, result)
		}
		if state == "replay" {
			testGit(t, x.root, "merge", "--ff-only", x.commit(x.main(), "other.txt=Instructions"))
		}
	}
	rt.startHandler = func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
		switch state {
		case "no commit", "unchanged repair":
		case "replay":
			testGit(t, req.CWD, "rebase", x.main())
		case "empty commit":
			testGit(t, req.CWD, "commit", "--allow-empty", "-m", "Empty")
		case "amend":
			writeFile(t, req.CWD, "docs/guide.md", "Instructions")
			testGit(t, req.CWD, "commit", "-a", "--amend", "-m", "Instructions")
		default:
			commit(req.CWD, "Instructions")
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
	}
	lost, receipt := run(domain.RunWorker)
	if repair {
		x.equal("repair cause", lost.Run.Cause, domain.RunCauseFailedCheck)
	}
	dir := receipt.WorktreePath
	tip := testGit(t, dir, "rev-parse", "HEAD")
	switch state {
	case "staged", "unstaged":
		writeFile(t, dir, "docs/guide.md", "more work")
		if state == "staged" {
			testGit(t, dir, "add", "docs/guide.md")
		}
	case "untracked":
		writeFile(t, dir, "notes", "more work")
	case "rebase":
		if _, err := merge.RunGit(x.ctx, dir, "rebase", "--exec", "false", "HEAD~1"); err == nil {
			t.Fatal("expected interrupted rebase")
		}
	}
	// The node dies before sending the receipt. The replacement has only the files on disk.
	for {
		x.node = x.restart("node-1", casRoot)
		x.node.worktrees = NewGitWorktreeManager(trees)
		x.node.verifier = plugin.NewCommandVerifier(casRoot)
		x.pass(x.node, dispatch.LeaseTTL+time.Second)
		rt = x.node.runtimes["fake"].(*fakeRuntime)
		rt.startHandler = func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
			commit(req.CWD, "Instructions revised")
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		}
		next, result := run(domain.RunWorker)
		x.equal("predecessor", next.Run.ResumeRunID, lost.Run.ID)
		x.equal("model calls", len(rt.startReqs)+len(rt.resumeReqs), wantCalls)
		if wantCalls != 0 {
			return
		}
		x.equal("outcome", result.Outcome, domain.RunSucceeded)
		x.equal("tokens", *result.Tokens, int64(0))
		x.equal("patch identity", result.PatchIdentity, receipt.PatchIdentity)
		if receipt.DeliverySHA256 == nil || result.DeliverySHA256 == nil {
			t.Fatal("missing delivery")
		}
		x.equal("delivery", *result.DeliverySHA256, *receipt.DeliverySHA256)
		x.equal("published tip", testGit(t, x.root, "rev-parse", domain.FleetBranch(d.ID, next.Run.ID)), tip)
		if state == "repeated loss" {
			state, lost = "first delivery", next
			continue
		}
		x.finish(next.Run, result)
		break
	}
	check, verified := run(domain.RunVerifier)
	x.equal("checked delivery", verified.Probes[0].DeliverySHA256, *receipt.DeliverySHA256)
	x.equal("check", verified.Probes[0].Result, domain.VerificationPass)
	x.finish(check.Run, verified)
	x.equal("review", x.pull(domain.RunReviewer).ReviewArtifact, *receipt.DeliverySHA256)
}
