package nodeagent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/work"
)

// bundleClient is a ledger that serves the artifacts of its own CAS to the node.
type bundleClient struct {
	*fakeKernelClient
	stored  string
	fetched []domain.Hash
	corrupt bool
}

func (c *bundleClient) NodeArtifact(_ context.Context, hash domain.Hash) ([]byte, error) {
	c.fetched = append(c.fetched, hash)
	content, err := os.ReadFile(filepath.Join(c.stored, string(hash)))
	if c.corrupt {
		content = append(content, '!')
	}
	return content, err
}

// bundleNode is a node with one configured repository, which no run here may use.
type bundleNode struct {
	cas    string
	client *bundleClient
	work   func(plugin.StartRequest) string // returns the final answer
}

func newBundleNode(t *testing.T) *bundleNode {
	t.Helper()
	return &bundleNode{cas: t.TempDir(), client: &bundleClient{fakeKernelClient: &fakeKernelClient{}, stored: t.TempDir()}}
}

func (n *bundleNode) run(t *testing.T, role domain.RunRole, pull kernel.PullLeaseResult) kernel.RunReceipt {
	t.Helper()
	rt := &fakeRuntime{startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
		if answer := n.work(req); answer != "" {
			if err := emit(plugin.Event{Output: answer}); err != nil {
				return err
			}
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
	}}
	host := &fakeHost{
		runtimes: map[string]*fakeRuntime{"cmd": rt}, qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
	}
	pull.Leased = true
	pull.Run = &domain.Run{ID: uniqueRunID(t), DossierID: ptr(domain.ID("dossier")), Role: role, Runtime: "fake", LeaseEpoch: 1}
	n.client.pulls, n.client.receipts = []kernel.PullLeaseResult{pull}, nil
	worktrees := NewGitWorktreeManager(t.TempDir())
	t.Cleanup(func() { worktrees.(*gitWorktreeManager).reclaim("dossier", nil) })
	ag := New(Config{
		NodeID: "node", CASRoot: n.cas, RepoRoots: map[domain.ID]string{"repo": filepath.Join(t.TempDir(), "unused")},
		Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd"}},
	}, n.client, host, worktrees, nil, plugin.NewCommandVerifier(n.cas), fixedClock{baseTime})
	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatal(err)
	}
	if worked, err := ag.RunOnce(t.Context()); !worked || err != nil || len(n.client.receipts) != 1 {
		t.Fatalf("RunOnce = %v, %v, receipts = %+v", worked, err, n.client.receipts)
	}
	return n.client.receipts[0]
}

// putBundle stores files, given as path and content, in a CAS and returns the bundle's hash.
func putBundle(t *testing.T, casRoot string, files map[string]string) domain.Hash {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		writeOutput(t, dir, name, content)
	}
	manifest, _, _, err := plugin.PutBundle(casRoot, dir)
	if err != nil {
		t.Fatal(err)
	}
	return manifest.SHA256
}

func writeOutput(t *testing.T, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Error(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Error(err)
	}
}

func TestWorkerDeliversABundle(t *testing.T) {
	n := newBundleNode(t)
	var workspace string
	n.work = func(req plugin.StartRequest) string {
		workspace = req.CWD
		output := req.Env["TEUET_OUTPUT_DIR"]
		if output != filepath.Join(req.CWD, "output") {
			t.Errorf("TEUET_OUTPUT_DIR = %q in %q", output, req.CWD)
		}
		want := "Write every result of this item as a file below " + output + ". Only that directory is delivered. No commit is needed."
		if !strings.HasPrefix(req.Prompt, want) || !strings.HasSuffix(req.Prompt, "write to bob") {
			t.Errorf("prompt = %q", req.Prompt)
		}
		if entries, err := os.ReadDir(output); err != nil || len(entries) != 0 {
			t.Errorf("output starts with %v, %v", entries, err)
		}
		writeOutput(t, req.CWD, "scratch.txt", "not delivered")
		writeOutput(t, output, "letter.md", "Dear bob")
		writeOutput(t, output, "data/list.csv", "alice,1")
		return ""
	}
	receipt := n.run(t, domain.RunWorker, kernel.PullLeaseResult{Brief: "write to bob"})
	if receipt.Outcome != domain.RunSucceeded || receipt.DeliverySHA256 == nil {
		t.Fatalf("receipt = %+v", receipt)
	}
	if hash, err := domain.BundleHash(receipt.BundleFiles); err != nil || hash != *receipt.DeliverySHA256 {
		t.Fatalf("delivery = %s, bundle hash = %s, %v", *receipt.DeliverySHA256, hash, err)
	}
	if want := []string{"data/list.csv", "letter.md"}; !reflect.DeepEqual(receipt.ChangedPaths, want) {
		t.Fatalf("changed paths = %v, want %v", receipt.ChangedPaths, want)
	}
	types := map[domain.Hash]domain.ArtifactType{}
	for _, art := range receipt.Artifacts {
		types[art.SHA256] = art.Type
	}
	if types[*receipt.DeliverySHA256] != domain.ArtifactBundle {
		t.Fatalf("artifacts = %v", types)
	}
	for _, f := range receipt.BundleFiles {
		if types[f.ArtifactSHA256] != domain.ArtifactOther {
			t.Fatalf("file %s is not an artifact of the receipt: %v", f.Path, types)
		}
	}
	if dir := filepath.Dir(filepath.Dir(workspace)); filepath.Base(dir) != "dossier" {
		t.Fatalf("workspace %s is not below the item's worktrees", workspace)
	}

	// Rework starts from the earlier bundle.
	n.work = func(req plugin.StartRequest) string {
		output := req.Env["TEUET_OUTPUT_DIR"]
		if got, err := os.ReadFile(filepath.Join(output, "letter.md")); err != nil || string(got) != "Dear bob" {
			t.Errorf("earlier letter = %q, %v", got, err)
		}
		writeOutput(t, output, "letter.md", "Dear bob, regards alice")
		return ""
	}
	rework := n.run(t, domain.RunWorker, kernel.PullLeaseResult{ReviewArtifact: *receipt.DeliverySHA256})
	if rework.Outcome != domain.RunSucceeded || rework.DeliverySHA256 == nil ||
		*rework.DeliverySHA256 == *receipt.DeliverySHA256 || len(rework.BundleFiles) != 2 {
		t.Fatalf("rework receipt = %+v", rework)
	}

	n.work = func(req plugin.StartRequest) string {
		if err := os.Symlink("/etc/hostname", filepath.Join(req.Env["TEUET_OUTPUT_DIR"], "link")); err != nil {
			t.Error(err)
		}
		return ""
	}
	refused := n.run(t, domain.RunWorker, kernel.PullLeaseResult{})
	if refused.Outcome != domain.RunFailed || refused.ErrorClass != string(plugin.ErrorFailure) ||
		!strings.Contains(refused.ErrorMessage, `"link" is not a regular file`) || refused.DeliverySHA256 != nil {
		t.Fatalf("refused receipt = %+v", refused)
	}
}

func TestEmptyOutputIsNotADelivery(t *testing.T) {
	n := newBundleNode(t)
	n.work = func(plugin.StartRequest) string { return "alice must decide" }
	earlier := putBundle(t, n.cas, map[string]string{"letter.md": "Dear bob"})
	for name, previous := range map[string]domain.Hash{"empty": "", "unchanged": earlier} {
		t.Run(name, func(t *testing.T) {
			receipt := n.run(t, domain.RunWorker, kernel.PullLeaseResult{ReviewArtifact: previous})
			message := noResultMessage
			if previous != "" {
				message = domain.NoCommitMessage
			}
			if receipt.Outcome != domain.RunFailed || receipt.ErrorClass != string(plugin.ErrorFailure) ||
				receipt.UnchangedDelivery != previous || receipt.ErrorMessage != message+": alice must decide" {
				t.Fatalf("receipt = %+v", receipt)
			}
			if receipt.DeliverySHA256 != nil || receipt.BundleFiles != nil || receipt.ChangedPaths != nil {
				t.Fatalf("a run without a result delivers %+v", receipt)
			}
		})
	}
}

func TestReviewerAndVerifierSeeTheBundle(t *testing.T) {
	n := newBundleNode(t)
	deepDir := "data/" + strings.Repeat(strings.Repeat("a", 72)+"/", 3) + "detail"
	files := map[string]string{"letter.md": "Dear bob", "data/photo": "pixels", deepDir + "/note": "detail"}
	hash := putBundle(t, n.cas, files)
	answer := "data/photo is fine.\nReview-Disposition: approve"
	n.work = func(req plugin.StartRequest) string {
		for name, want := range files {
			path := filepath.Join(req.CWD, name)
			if got, err := os.ReadFile(path); err != nil || string(got) != want {
				t.Errorf("%s = %q, %v", name, got, err)
			}
			if runtime.GOOS == "windows" {
				f, err := os.OpenFile(path, os.O_WRONLY, 0)
				if err == nil {
					_ = f.Close()
				}
				if !errors.Is(err, os.ErrPermission) {
					t.Errorf("open %s for writing = %v, want permission denied", name, err)
				}
			} else if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o400 {
				t.Errorf("%s has mode %v, %v", name, info, err)
			}
		}
		for _, dir := range []string{".", "data", deepDir} {
			path := filepath.Join(req.CWD, dir)
			if runtime.GOOS == "windows" {
				if err := os.Mkdir(filepath.Join(path, "new"), 0o700); !errors.Is(err, os.ErrPermission) {
					t.Errorf("create a directory in %s = %v, want permission denied", dir, err)
				}
				if err := os.WriteFile(filepath.Join(path, "new-file"), nil, 0o600); !errors.Is(err, os.ErrPermission) {
					t.Errorf("create a file in %s = %v, want permission denied", dir, err)
				}
			} else if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o500 {
				t.Errorf("directory %s has mode %v, %v", dir, info, err)
			}
		}
		return answer
	}
	review := kernel.PullLeaseResult{ReviewArtifact: hash, ChangedPaths: []string{"data/photo", "letter.md"}}
	receipt := n.run(t, domain.RunReviewer, review)
	if receipt.Outcome != domain.RunSucceeded || receipt.Review == nil ||
		receipt.Review.ArtifactSHA256 != hash || receipt.Review.Decision != domain.DecisionApprove {
		t.Fatalf("review receipt = %+v", receipt)
	}
	answer = "Looks fine.\nReview-Disposition: approve"
	if receipt := n.run(t, domain.RunReviewer, review); receipt.Outcome != domain.RunFailed || receipt.Review != nil {
		t.Fatalf("a review that cites no file = %+v", receipt)
	}

	brief := `{"delivery_sha256":"` + string(hash) + `","bundle_sha256":"` + string(hash) + `","checks":[` +
		`{"id":"reads","kind":"probe","required":true,"spec":"grep -q bob letter.md"},` +
		`{"id":"misses","kind":"probe","required":true,"spec":"grep -q carol letter.md"}]}`
	receipt = n.run(t, domain.RunVerifier, kernel.PullLeaseResult{Brief: brief})
	if receipt.Outcome != domain.RunSucceeded || len(receipt.Probes) != 2 {
		t.Fatalf("verifier receipt = %+v", receipt)
	}
	for i, want := range []domain.VerificationResult{domain.VerificationPass, domain.VerificationFail} {
		if p := receipt.Probes[i]; p.Result != want || p.DeliverySHA256 != hash {
			t.Errorf("probe %s = %+v, want %s", p.CheckID, p, want)
		}
	}
}

func TestBundleIsFetchedFromTheLedger(t *testing.T) {
	n := newBundleNode(t)
	hash := putBundle(t, n.client.stored, map[string]string{"letter.md": "Dear bob"})
	n.work = func(plugin.StartRequest) string { return "letter.md is fine.\nReview-Disposition: approve" }
	pull := kernel.PullLeaseResult{ReviewArtifact: hash}

	n.client.corrupt = true
	receipt := n.run(t, domain.RunReviewer, pull)
	if receipt.Outcome != domain.RunFailed || receipt.ErrorClass != string(plugin.ErrorEnvironment) ||
		!strings.Contains(receipt.ErrorMessage, "does not match its hash") {
		t.Fatalf("corrupt receipt = %+v", receipt)
	}

	n.client.corrupt, n.client.fetched = false, nil
	for range 2 { // the second run finds everything in the node's CAS
		if receipt := n.run(t, domain.RunReviewer, pull); receipt.Outcome != domain.RunSucceeded || receipt.Review == nil {
			t.Fatalf("receipt = %+v", receipt)
		}
	}
	files, err := plugin.ReadBundle(n.cas, hash)
	if err != nil {
		t.Fatal(err)
	}
	if want := []domain.Hash{hash, files[0].ArtifactSHA256}; !reflect.DeepEqual(n.client.fetched, want) {
		t.Fatalf("fetched %v, want %v", n.client.fetched, want)
	}
}

// TestOutsideReviewNamesEveryHit: the reviewer of files that leave for a place judges every
// address and path in them.
func TestOutsideReviewNamesEveryHit(t *testing.T) {
	n := newBundleNode(t)
	var prompt, answer string
	n.work = func(req plugin.StartRequest) string {
		prompt = req.Prompt
		return answer
	}
	review := func(place string, files map[string]string) kernel.RunReceipt {
		t.Helper()
		prompt = ""
		return n.run(t, domain.RunReviewer, kernel.PullLeaseResult{Brief: "review it", Place: place, ReviewArtifact: putBundle(t, n.cas, files)})
	}
	files := map[string]string{
		"letter.md": "Dear bob\nwrite to alice@example.invalid\n/home/alice/a or `/tmp/b`\nhttps://example.invalid/home/x",
		"my hosts":  "192.0.2.7\nbuild.internal",
	}
	const approve = "\nReview-Disposition: approve"
	hits := []string{
		"letter.md:2 an email address", "letter.md:3 an absolute local path",
		`"my hosts":1 an IP address or internal host name`, `"my hosts":2 an IP address or internal host name`,
	}

	answer = "letter.md:2 is the public address, letter.md:3 an example.\n\"my hosts\":1 and \"my hosts\":2 are examples." + approve
	receipt := review("notes", files)
	if !strings.HasPrefix(prompt, "review it\n") || !strings.Contains(prompt, "leave for notes") ||
		!strings.HasSuffix(prompt, "\n- "+strings.Join(hits, "\n- ")+"\n") {
		t.Fatalf("prompt = %s", prompt)
	}
	if receipt.Review == nil || receipt.Review.Decision != domain.DecisionApprove {
		t.Fatalf("a complete approval = %+v", receipt)
	}

	// letter.md:31 is another line than letter.md:3, and old/letter.md another file.
	answer = "letter.md:2, letter.md:31, old/letter.md:3, \"my hosts\":1 and \"my hosts\":2 are fine." + approve
	if receipt := review("notes", files); receipt.Outcome != domain.RunSucceeded || receipt.Review != nil {
		t.Fatalf("an approval without letter.md:3 = %+v", receipt)
	}
	answer = "Finding: ordinary | data_or_security | 1 | letter.md:2 | bob's address leaves\nReview-Disposition: request_changes"
	if receipt := review("notes", files); receipt.Review == nil || receipt.Review.Decision != domain.DecisionReject {
		t.Fatalf("a rejection = %+v", receipt)
	}

	answer = "letter.md is fine." + approve
	if receipt := review("", files); prompt != "review it" || receipt.Review == nil {
		t.Fatalf("without an outside target: prompt = %s, receipt = %+v", prompt, receipt)
	}

	receipt = review("notes", map[string]string{"list.csv": strings.Repeat("bob@example.invalid\n", 51)})
	if prompt != "" || receipt.Review == nil || receipt.Review.Decision != domain.DecisionReject ||
		!strings.Contains(receipt.Review.Reason, "list.csv:1 an email address; list.csv:2 ") || !strings.HasSuffix(receipt.Review.Reason, " more") {
		t.Fatalf("51 hits: prompt = %q, receipt = %+v, review = %+v", prompt, receipt, receipt.Review)
	}
}

// refusingClient refuses the first receipt as invalid, like L0 does.
type refusingClient struct{ *fakeKernelClient }

func (c refusingClient) RecordReceipt(ctx context.Context, req kernel.RunReceipt) (domain.Run, error) {
	run, err := c.fakeKernelClient.RecordReceipt(ctx, req)
	if err == nil && len(c.receipts) == 1 {
		return domain.Run{}, fmt.Errorf("%w: bob's reason", kernel.ErrInvalid)
	}
	return run, err
}

// TestRefusedReceiptEndsRun: whatever the role, a refused receipt is logged and followed by a
// failed one that ends the run and carries the reason.
func TestRefusedReceiptEndsRun(t *testing.T) {
	for _, role := range []domain.RunRole{domain.RunWorker, domain.RunReviewer, domain.RunVerifier, domain.RunMerge, domain.RunCoordinator} {
		t.Run(string(role), func(t *testing.T) {
			var log strings.Builder
			client := refusingClient{&fakeKernelClient{pulls: []kernel.PullLeaseResult{{Leased: true, Run: &domain.Run{
				ID: "run", DossierID: ptr(domain.ID("dossier")), Role: role, Runtime: "fake", LeaseEpoch: 3,
			}}}}}
			ag := New(Config{NodeID: "node", CASRoot: t.TempDir(), Stderr: &log}, client, &fakeHost{}, nil, nil, nil, fixedClock{baseTime})
			if worked, err := ag.RunOnce(t.Context()); !worked || err != nil || len(client.receipts) != 2 {
				t.Fatalf("RunOnce = %v, %v, receipts = %+v, want the refused and the failed one", worked, err, client.receipts)
			}
			got := client.receipts[1]
			if got.RunID != "run" || got.LeaseEpoch != 3 || got.Outcome != domain.RunFailed || got.ErrorClass != string(plugin.ErrorFailure) {
				t.Errorf("failed receipt = %+v", got)
			}
			for where, text := range map[string]string{"receipt": got.ErrorMessage, "log": log.String()} {
				if !strings.Contains(text, "bob's reason") {
					t.Errorf("%s = %q, want the reason", where, text)
				}
			}
		})
	}
}

func TestRefusedReceiptPreservesSessionUsageScope(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	clock := fixedClock{baseTime}
	ids := &atomicIDs{}
	svc := kernel.New(db, clock, ids, kernel.Config{}, nil, work.New(ids))
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	nodeAct := domain.Principal{ID: "node-alice", Kind: domain.PrincipalNode}

	obj, err := svc.CreateObjective(ctx, alice, "Objective", 1)
	if err != nil {
		t.Fatal(err)
	}
	kr, err := svc.CreateKeyResult(ctx, alice, obj.ID, "Result")
	if err != nil {
		t.Fatal(err)
	}
	d, err := svc.CreateDossier(ctx, alice, domain.DossierDraft{
		KRID:   kr.ID,
		Owner:  alice.ID,
		Intent: domain.IntentDraft{Goal: "Continue session"},
	})
	if err != nil {
		t.Fatal(err)
	}

	insertRun := func(id domain.ID, offset int) domain.Run {
		r := domain.Run{
			ID: id, DossierID: &d.ID, Role: domain.RunWorker, Runtime: "codex",
			NodeID: "node-alice", LeaseEpoch: 1, SessionID: "sess-alice", IntentRev: d.Intent.Rev,
			Cause: domain.RunCauseFirst, RouterStateVer: "r1", PolicyPackVer: "p1",
			QueuedAt: baseTime.Add(time.Duration(offset) * time.Minute),
		}
		if err := db.Update(ctx, func(tx store.Tx) error {
			return tx.InsertRun(ctx, r, domain.AuditRow{
				EventID: ids.NewID(), Kind: domain.EventRunQueued, EntityKind: domain.EntityRun,
				EntityID: r.ID, DossierID: &d.ID, Actor: alice, At: r.QueuedAt,
			})
		}); err != nil {
			t.Fatal(err)
		}
		return r
	}

	run1 := insertRun("run-1", 0)
	if _, err := svc.RecordReceipt(ctx, nodeAct, kernel.RunReceipt{
		RunID: run1.ID, LeaseEpoch: 1, Outcome: domain.RunSucceeded,
		SessionID: "sess-alice", UsageScope: domain.UsageScopeSession,
		Tokens: ptr(int64(1_000_000)),
	}); err != nil {
		t.Fatal(err)
	}

	// Run 2 has cumulative 1.1M tokens and an invalid delivery (missing artifact), so L0 refuses the
	// first receipt and recordReceipt sends the fallback failed receipt. UsageScope and pre-write tokens
	// must survive into the fallback so L0 records only the 100k difference.
	run2 := insertRun("run-2", 1)
	var log strings.Builder
	ag := New(Config{NodeID: "node-alice", CASRoot: t.TempDir(), Stderr: &log}, directLedgerClient{fakeKernelClient: &fakeKernelClient{}, svc: svc, node: nodeAct}, &fakeHost{}, nil, nil, nil, clock).(*agent)
	missing := domain.Hash("deadbeef")
	if err := ag.recordReceipt(ctx, kernel.RunReceipt{
		RunID: run2.ID, LeaseEpoch: 1, Outcome: domain.RunSucceeded,
		SessionID: "sess-alice", UsageScope: domain.UsageScopeSession,
		Tokens: ptr(int64(1_100_000)), TokensBeforeFirstWrite: ptr(int64(42_000)),
		StepUsage:      domain.StepUsage{MedianStepTokens: new(int64(30_000)), WaitingTokens: new(int64(0))},
		DeliverySHA256: &missing,
	}); err != nil {
		t.Fatalf("recordReceipt fallback failed: %v", err)
	}

	var got domain.Run
	if err := db.View(ctx, func(rd store.Reader) error {
		var err error
		got, err = rd.Run(ctx, run2.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got.Outcome == nil || *got.Outcome != domain.RunFailed {
		t.Fatalf("run2 outcome = %v, want failed", got.Outcome)
	}
	if got.Tokens == nil || *got.Tokens != 100_000 {
		t.Fatalf("run2 tokens = %v, want 100000 (delta, not cumulative 1100000)", got.Tokens)
	}
	if got.TokensBeforeFirstWrite == nil || *got.TokensBeforeFirstWrite != 42_000 {
		t.Fatalf("run2 tokens_before_first_write = %v, want 42000", got.TokensBeforeFirstWrite)
	}
	if got.MedianStepTokens == nil || *got.MedianStepTokens != 30_000 || got.WaitingTokens == nil || *got.WaitingTokens != 0 {
		t.Fatalf("run2 step usage = %+v, want median 30000, waiting 0", got.StepUsage)
	}
}
