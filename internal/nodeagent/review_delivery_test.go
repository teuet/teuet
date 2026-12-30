package nodeagent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

func TestReviewerProducesBoundVerdict(t *testing.T) {
	for _, tc := range []struct {
		name, output string
		decision     domain.Decision
	}{
		{"approval", "Reviewed example.go:1.\nReview-Disposition: approve", domain.DecisionApprove},
		{"changes", "Finding: ordinary | fails | 2 | example.go:1 | bob's input is dropped\nReview-Disposition: request_changes", domain.DecisionReject},
		{"disposition in a bullet", "Reviewed example.go:1.\n- Review-Disposition: request_changes\nReview-Disposition: approve", domain.DecisionApprove},
		{"malformed", "Reviewed example.go:1.\nReview-Disposition: approved", ""},
		{"prose only", "Reviewed example.go:1 and approve.", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if receipt := assertReviewerReceipt(t, tc.output, tc.decision, true); len(receipt.Artifacts) == 0 {
				t.Fatal("missing review transcript")
			}
		})
	}
}

func TestRepeatedReviewDispositionCounts(t *testing.T) {
	const approval = "Reviewed example.go:1.\nReview-Disposition: approve"
	assertReviewerReceipt(t, approval+"\n"+approval+"\n \n", domain.DecisionApprove, true)

	const rejection = "\nReview-Disposition: request_changes"
	const finding = "Finding: ordinary | fails | 2 | example.go:1 | bob's input is dropped"
	output := "example.go:2 changes alice's input." + rejection + "\n" + finding + rejection + "\n" + finding + rejection
	receipt := assertReviewerReceipt(t, output, domain.DecisionReject, true)
	if got := receipt.Review.Reason; got != finding {
		t.Fatalf("reason = %q, want %q", got, finding)
	}
}

func TestConflictingReviewDispositionsGiveNone(t *testing.T) {
	const approval = "Reviewed example.go:1.\nReview-Disposition: approve"
	for _, ending := range []string{"Review-Disposition: request_changes", "End of review."} {
		t.Run(ending, func(t *testing.T) {
			assertReviewerReceipt(t, approval+"\n"+approval+"\n"+ending, "", true)
		})
	}
}

func TestReviewerRequiresCheckout(t *testing.T) {
	assertReviewerReceipt(t, "Reviewed example.go:1.\nReview-Disposition: approve", "", false)
}

func TestReviewerReceiptCarriesBoundedReason(t *testing.T) {
	const finding = "example.go:1 drops bob's input.\n"
	const reject = "\nReview-Disposition: request_changes"
	const keyFinding = "example.go:2 logs alice's private key:\n"
	key := "-----BEGIN PRIVATE KEY-----\n" + strings.Repeat("synthetic-test-key-data\n", 200) + "-----END PRIVATE KEY-----"
	full := finding + strings.Repeat("界", 4000-len(finding))
	single := "example.go:1 " + strings.Repeat("界", 4000-len("example.go:1 "))
	for _, tc := range []struct {
		name, output, want string
		decision           domain.Decision
	}{
		{"short", finding + "Review-Disposition: request_changes", strings.TrimSpace(finding), domain.DecisionReject},
		{"absolute citations", "$CHECKOUT/example.go:1 drops bob's input. See /home/alice/other.go:2" + reject, "example.go:1 drops bob's input. See [REDACTED_PATH]", domain.DecisionReject},
		{"bounded", full + "\nexample.go:2 truncates data.\nReview-Disposition: request_changes", plugin.CutMiddle(full+"\nexample.go:2 truncates data.", reviewReasonLimit), domain.DecisionReject},
		{"partial line", finding + strings.Repeat("x", 4000) + "\nReview-Disposition: request_changes", plugin.CutMiddle(finding+strings.Repeat("x", 4000), reviewReasonLimit), domain.DecisionReject},
		{"quoted password", `example.go:1 logs password="synthetic-alice-password".` + reject, "example.go:1 logs [REDACTED_CREDENTIAL].", domain.DecisionReject},
		{"private key crosses limit", finding + keyFinding + key + "\nexample.go:3 repeats the log." + reject, finding + keyFinding + "[REDACTED_KEY]\nexample.go:3 repeats the log.", domain.DecisionReject},
		{"overlong single line", single + "extra" + reject, plugin.CutMiddle(single+"extra", reviewReasonLimit), domain.DecisionReject},
		{"approval", "Reviewed example.go:1.\nReview-Disposition: approve", "", domain.DecisionApprove},
	} {
		t.Run(tc.name, func(t *testing.T) {
			receipt := assertReviewerReceipt(t, tc.output, tc.decision, true, string(domain.TriggerRandomSample))
			if got := receipt.Review.Reason; got != tc.want {
				t.Fatalf("reason = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestReviewerStructuredAndLongReview(t *testing.T) {
	structured := `{"disposition":"request_changes","findings":[{"location":"example.go:1","reach":"ordinary","effect":"fails","fix_lines":3,"scenario":"alice drops bob's payload"}],"conclusion":"Guard empty input in example.go:1."}`
	t.Run("structured output is the sole source and ignores markers in prose", func(t *testing.T) {
		got := ParseReview("Reviewed example.go:1.\nReview-Disposition: approve", json.RawMessage(structured))
		if got == nil || got.Decision != domain.DecisionReject || len(got.Findings) != 1 ||
			got.Findings[0].Effect != domain.EffectFails || got.Findings[0].Scenario != "alice drops bob's payload" ||
			got.Conclusion != "Guard empty input in example.go:1." {
			t.Fatalf("ParseReview = %+v", got)
		}
	})

	t.Run("very long review cuts from the middle and preserves conclusion", func(t *testing.T) {
		const opening = "example.go:1 opens alice's review."
		const conclusion = "Conclusion: bob must add the empty-input guard."
		middle := strings.Repeat("detail line about example.go:1\n", 250)
		receipt := assertReviewerReceipt(t, opening+"\n"+middle+conclusion+"\nReview-Disposition: request_changes", domain.DecisionReject, true, string(domain.TriggerRandomSample))
		got := receipt.Review.Reason
		if len([]rune(got)) > reviewReasonLimit || !strings.Contains(got, opening) ||
			!strings.Contains(got, "... [truncated] ...") || !strings.Contains(got, conclusion) {
			t.Fatalf("middle-truncated reason = %q", got)
		}
		longStructured, _ := json.Marshal(map[string]any{
			"disposition": "request_changes",
			"findings":    []map[string]any{{"location": "example.go:1", "reach": "ordinary", "effect": "fails", "fix_lines": 1, "scenario": "alice fails"}},
			"conclusion":  opening + "\n" + middle + conclusion,
		})
		sReview := ParseReview("", longStructured)
		if sReview == nil || !strings.Contains(sReview.Conclusion, opening) || !strings.Contains(sReview.Conclusion, conclusion) {
			t.Fatalf("structured long review = %+v", sReview)
		}
	})

	t.Run("structured findings stay complete in the transcript beside ordinary text when reason is cut", func(t *testing.T) {
		repo := testRepository(t)
		casRoot := t.TempDir()
		wm := NewGitWorktreeManager(t.TempDir())
		workerWT, err := wm.Prepare(t.Context(), repo, "dossier", "worker", false, "")
		if err != nil {
			t.Fatalf("prepare worker worktree: %v", err)
		}
		if err := os.WriteFile(filepath.Join(workerWT.Path, "example.go"), []byte("package example\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		testGit(t, workerWT.Path, "add", "example.go")
		testGit(t, workerWT.Path, "commit", "-m", "the delivery")
		deliveryOID := testGit(t, workerWT.Path, "rev-parse", "HEAD")
		if err := wm.(*gitWorktreeManager).publishWorker(t.Context(), repo, workerWT); err != nil {
			t.Fatalf("publish worker commit: %v", err)
		}
		delivered, err := plugin.PutCommit(casRoot, deliveryOID)
		if err != nil {
			t.Fatalf("put delivery commit artifact: %v", err)
		}

		const prose = "Reviewed example.go:1 for alice and bob."
		findings := []domain.ReviewFinding{
			{Location: "example.go:10", Reach: "ordinary", Effect: "fails", FixLines: ptr(1), Scenario: "alice first scenario " + strings.Repeat("a", 2500)},
			{Location: "example.go:20", Reach: "unusual", Effect: "fails", FixLines: ptr(1), Scenario: "bob middle scenario"},
			{Location: "example.go:30", Reach: "ordinary", Effect: "fails", FixLines: ptr(1), Scenario: "alice final scenario " + strings.Repeat("b", 3000)},
		}
		payload, err := json.Marshal(map[string]any{
			"disposition": "request_changes",
			"findings":    findings,
			"conclusion":  "Fix all three findings in example.go.",
		})
		if err != nil {
			t.Fatal(err)
		}

		rt := &fakeRuntime{
			hs: plugin.Handshake{
				Kind: plugin.KindRuntime, ContractVersion: plugin.ContractVersion,
				Capabilities: []string{plugin.CapabilityStructuredOutput},
			},
			probeResp: plugin.ProbeResponse{OK: true},
			startHandler: func(_ context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
				if err := emit(plugin.Event{Output: prose, StructuredOutput: payload}); err != nil {
					return err
				}
				return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			},
		}
		host := &fakeHost{
			runtimes:   map[string]*fakeRuntime{"cmd": rt},
			qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
		}
		run := domain.Run{ID: "rev-structured", DossierID: ptr(domain.ID("dossier")), Role: domain.RunReviewer, Runtime: "fake", LeaseEpoch: 1}
		pull := kernel.PullLeaseResult{
			Leased: true, Run: &run, Brief: "review the delivery", RepoIDs: []domain.ID{"repo"},
			DeliverySHA256s: map[domain.ID]domain.Hash{"repo": delivered.SHA256},
			ChangedPaths:    []string{"example.go"},
		}
		if err := json.Unmarshal([]byte(`{"ReviewArtifact":"`+string(delivered.SHA256)+`"}`), &pull); err != nil {
			t.Fatal(err)
		}
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{pull}}
		ag := New(Config{
			NodeID: "node", CASRoot: casRoot,
			RepoRoots: map[domain.ID]string{"repo": repo},
			Runtimes:  []RuntimeSpec{{Name: "fake", Command: "cmd"}},
		}, client, host, wm, nil, nil, fixedClock{baseTime})
		if err := ag.Qualify(t.Context()); err != nil {
			t.Fatalf("Qualify: %v", err)
		}
		if worked, err := ag.RunOnce(t.Context()); !worked || err != nil {
			t.Fatalf("RunOnce = (%v, %v)", worked, err)
		}
		if len(client.receipts) != 1 || client.receipts[0].Review == nil {
			t.Fatalf("receipts = %+v", client.receipts)
		}
		receipt := client.receipts[0]
		if !strings.Contains(receipt.Review.Reason, "... [truncated] ...") || strings.Contains(receipt.Review.Reason, "bob middle scenario") {
			t.Fatalf("expected middle finding to be cut from reason, got %q", receipt.Review.Reason)
		}
		_, transcript := logArtifact(t, casRoot, receipt)
		body := string(transcript)
		if !strings.Contains(body, prose) {
			t.Fatalf("transcript missing ordinary text %q: %q", prose, body)
		}
		for _, f := range findings {
			if !strings.Contains(body, f.Location) || !strings.Contains(body, f.Scenario) {
				t.Fatalf("transcript missing finding %v: %q", f, body)
			}
		}
	})
}

func TestReviewerProducesCommentDecisions(t *testing.T) {
	receipt := assertReviewerReceipt(t, "Reviewed example.go:1.\nComment-Assessment: Both comments concern naming.\n"+
		"Comment-Decision: alice | adopt | Clearer name.\nComment-Decision: bob | resolved | See example.go:1.\n"+
		"Correction: Name the exported type.\nReview-Disposition: request_changes", domain.DecisionReject, true, string(domain.TriggerDelivered))
	answer := receipt.Review
	if answer.Assessment != "Both comments concern naming." || answer.Correction != "Name the exported type." ||
		len(answer.CommentAnswers) != 2 || answer.CommentAnswers[0].Decision != "adopt" || answer.CommentAnswers[1].ID != "bob" {
		t.Fatalf("comment review receipt = %+v", answer)
	}
}

func TestReviewerProducesCommentDecisionsWithoutFileCitation(t *testing.T) {
	for _, want := range []domain.CommentAnswer{
		{ID: "alice", Decision: "decline", Reason: "Outside the goal:Improve the explanation."},
		{ID: "alice", Decision: "resolved", Reason: "The result is recorded under check:suite"},
		{ID: "alice", Decision: "ask", Reason: "The comments conflict."},
	} {
		t.Run(want.Decision, func(t *testing.T) {
			output := "Comment-Assessment: The comment concerns the explanation.\n" +
				"Comment-Decision: " + want.ID + " | " + want.Decision + " | " + want.Reason + "\nReview-Disposition: approve"
			receipt := assertReviewerReceipt(t, output, domain.DecisionApprove, true, string(domain.TriggerDelivered))
			if answers := receipt.Review.CommentAnswers; len(answers) != 1 || answers[0] != want {
				t.Fatalf("comment answers = %+v, want %+v", answers, want)
			}
		})
	}
}

func assertReviewerReceipt(t *testing.T, output string, decision domain.Decision, mapped bool, trigger ...string) kernel.RunReceipt {
	t.Helper()
	repo := testRepository(t)
	casRoot := t.TempDir()
	wm := NewGitWorktreeManager(t.TempDir())

	// A worker delivers a commit that is never merged into main: the reviewer's base ref
	// (main) and the delivery commit stay distinct, the same shape a real review lease sees.
	workerWT, err := wm.Prepare(t.Context(), repo, "dossier", "worker", false, "")
	if err != nil {
		t.Fatalf("prepare worker worktree: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workerWT.Path, "example.go"), []byte("package example\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	testGit(t, workerWT.Path, "add", "example.go")
	testGit(t, workerWT.Path, "commit", "-m", "the delivery")
	deliveryOID := testGit(t, workerWT.Path, "rev-parse", "HEAD")
	baseOID := testGit(t, repo, "rev-parse", "HEAD")
	if deliveryOID == baseOID {
		t.Fatal("setup: delivery commit must diverge from the base")
	}
	if err := wm.(*gitWorktreeManager).publishWorker(t.Context(), repo, workerWT); err != nil {
		t.Fatalf("publish worker commit: %v", err)
	}
	delivered, err := plugin.PutCommit(casRoot, deliveryOID)
	if err != nil {
		t.Fatalf("put delivery commit artifact: %v", err)
	}

	var gotHEAD string
	var started bool
	rt := &fakeRuntime{
		probeResp: plugin.ProbeResponse{OK: true},
		startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
			started = true
			if mapped {
				gotHEAD = testGit(t, req.CWD, "rev-parse", "HEAD")
			}
			if err := emit(plugin.Event{Output: strings.ReplaceAll(output, "$CHECKOUT", req.CWD)}); err != nil {
				return err
			}
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		},
	}
	host := &fakeHost{
		runtimes:   map[string]*fakeRuntime{"cmd": rt},
		qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
	}
	run := domain.Run{ID: "rev-1", DossierID: ptr(domain.ID("dossier")), Role: domain.RunReviewer, Runtime: "fake", LeaseEpoch: 1}
	if len(trigger) > 0 {
		run.TriggerKind = trigger[0]
	}
	pull := kernel.PullLeaseResult{
		Leased: true, Run: &run, Brief: "review the delivery", RepoIDs: []domain.ID{"repo"},
		DeliverySHA256s: map[domain.ID]domain.Hash{"repo": delivered.SHA256},
		ChangedPaths:    []string{"example.go"},
	}
	if err := json.Unmarshal([]byte(`{"ReviewArtifact":"`+string(delivered.SHA256)+`"}`), &pull); err != nil {
		t.Fatal(err)
	}
	client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{pull}}
	cfg := Config{
		NodeID: "node", CASRoot: casRoot,
		Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd"}},
	}
	if mapped {
		cfg.RepoRoots = map[domain.ID]string{"repo": repo}
	} else {
		run.WorktreePath = workerWT.Path
	}
	ag := New(cfg, client, host, wm, nil, nil, fixedClock{baseTime})

	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatalf("Qualify: %v", err)
	}
	worked, err := ag.RunOnce(t.Context())
	if !worked || err != nil {
		t.Fatalf("RunOnce = (%v, %v)", worked, err)
	}
	if !mapped {
		if started || len(client.receipts) != 1 || client.receipts[0].Outcome != domain.RunFailed ||
			client.receipts[0].ErrorClass != string(plugin.ErrorEnvironment) {
			t.Fatalf("unmapped reviewer started = %t, receipts = %+v, want environment failure before start", started, client.receipts)
		}
		return client.receipts[0]
	}
	if gotHEAD != deliveryOID {
		t.Fatalf("reviewer worktree HEAD = %q, want the delivery commit %q (base was %q)", gotHEAD, deliveryOID, baseOID)
	}
	if len(client.receipts) != 1 || client.receipts[0].Outcome != domain.RunSucceeded {
		t.Fatalf("receipts = %+v", client.receipts)
	}
	receipt := client.receipts[0]
	if decision == "" && receipt.Review != nil || decision != "" &&
		(receipt.Review == nil || receipt.Review.Decision != decision || receipt.Review.ArtifactSHA256 != delivered.SHA256) {
		t.Fatalf("unexpected bound decision: %+v", receipt.Review)
	}
	return receipt
}

func reviewCheckoutFixture(t *testing.T, pull *kernel.PullLeaseResult) (repo, casRoot, oid string) {
	t.Helper()
	repo = testRepository(t)
	casRoot, oid = reviewCheckoutOf(t, repo, pull)
	return repo, casRoot, oid
}

// reviewCheckoutOf makes the head of repo the delivery under review.
func reviewCheckoutOf(t *testing.T, repo string, pull *kernel.PullLeaseResult) (casRoot, oid string) {
	t.Helper()
	casRoot = t.TempDir()
	oid = testGit(t, repo, "rev-parse", "HEAD")
	art, err := plugin.PutCommit(casRoot, oid)
	if err != nil {
		t.Fatal(err)
	}
	pull.RepoIDs = []domain.ID{"repo-1"}
	pull.DeliverySHA256s = map[domain.ID]domain.Hash{"repo-1": art.SHA256}
	if err := json.Unmarshal([]byte(`{"ReviewArtifact":"`+string(art.SHA256)+`"}`), pull); err != nil {
		t.Fatal(err)
	}
	return casRoot, oid
}

// TestReviewWithoutChangedFileCitationFails covers requirement 2: a review result counts
// only with evidence. A reviewer receipt that names no file:line location in a file the
// delivery changed must not be recorded as a successful review result; it fails so the
// review is retried (dossier id-BLHZTHEIH3VLZMVIAUEE6OS37D).
func TestReviewWithoutChangedFileCitationFails(t *testing.T) {
	rt := &fakeRuntime{
		probeResp: plugin.ProbeResponse{OK: true},
		startHandler: func(_ context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
			if err := emit(plugin.Event{Output: "This change looks fine overall. No concerns found."}); err != nil {
				return err
			}
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		},
	}
	host := &fakeHost{
		runtimes:   map[string]*fakeRuntime{"cmd": rt},
		qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
	}
	run := domain.Run{ID: "rev-1", DossierID: ptr(domain.ID("d-1")), Role: domain.RunReviewer, Runtime: "fake", LeaseEpoch: 1}
	client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
		Leased: true, Run: &run, Brief: "review the delivery",
		ChangedPaths: []string{"internal/foo/bar.go"},
	}}}
	repo, casRoot, _ := reviewCheckoutFixture(t, &client.pulls[0])
	ag := New(Config{
		NodeID: "node", CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo-1": repo},
		Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd"}},
	}, client, host, NewGitWorktreeManager(t.TempDir()), nil, nil, fixedClock{baseTime})

	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatalf("Qualify: %v", err)
	}
	worked, err := ag.RunOnce(t.Context())
	if !worked || err != nil {
		t.Fatalf("RunOnce = (%v, %v)", worked, err)
	}
	if len(client.receipts) != 1 {
		t.Fatalf("receipts = %+v", client.receipts)
	}
	receipt := client.receipts[0]
	if receipt.Outcome != domain.RunFailed || receipt.ErrorClass != string(plugin.ErrorFailure) {
		t.Fatalf("receipt = %+v, want RunFailed/%q for a review with no changed-file citation", receipt, plugin.ErrorFailure)
	}
}

// TestReviewSayingNoDeliveryIsEnvironmentFailure covers requirement 3: a reviewer's own
// report that it never saw the delivery is this node's environment failing to hand it a real
// checkout, not a review result. It must be classified as an environment failure, which the
// kernel retries without consuming the dossier's one review round, never recorded as a
// succeeded (vacuous) review (dossier id-BLHZTHEIH3VLZMVIAUEE6OS37D).
func TestReviewSayingNoDeliveryIsEnvironmentFailure(t *testing.T) {
	rt := &fakeRuntime{
		probeResp: plugin.ProbeResponse{OK: true},
		startHandler: func(_ context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
			if err := emit(plugin.Event{Output: "The supplied checkout is clean at the base commit: no delivery diff to inspect."}); err != nil {
				return err
			}
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		},
	}
	host := &fakeHost{
		runtimes:   map[string]*fakeRuntime{"cmd": rt},
		qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
	}
	run := domain.Run{ID: "rev-1", DossierID: ptr(domain.ID("d-1")), Role: domain.RunReviewer, Runtime: "fake", LeaseEpoch: 1}
	client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
		Leased: true, Run: &run, Brief: "review the delivery",
		ChangedPaths: []string{"internal/foo/bar.go"},
	}}}
	repo, casRoot, _ := reviewCheckoutFixture(t, &client.pulls[0])
	ag := New(Config{
		NodeID: "node", CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo-1": repo},
		Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd"}},
	}, client, host, NewGitWorktreeManager(t.TempDir()), nil, nil, fixedClock{baseTime})

	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatalf("Qualify: %v", err)
	}
	worked, err := ag.RunOnce(t.Context())
	if !worked || err != nil {
		t.Fatalf("RunOnce = (%v, %v)", worked, err)
	}
	if len(client.receipts) != 1 {
		t.Fatalf("receipts = %+v", client.receipts)
	}
	receipt := client.receipts[0]
	if receipt.Outcome != domain.RunFailed || receipt.ErrorClass != string(plugin.ErrorEnvironment) {
		t.Fatalf("receipt = %+v, want RunFailed/%q for a reviewer reporting no delivery", receipt, plugin.ErrorEnvironment)
	}
}

// TestReviewCitesChangedPathWithoutLine: a clean review that names a changed file it read but
// has no defect line to cite is still evidence; a look-alike name or no changed path is not.
func TestReviewCitesChangedPathWithoutLine(t *testing.T) {
	changed := []string{"README.md", "docs/SETUP.md"}
	for _, tc := range []struct {
		out  string
		want bool
	}{
		{"No P0/P1 defects in `README.md`, `docs/SETUP.md`.", true},
		{"Checked docs/SETUP.md end to end; nothing to fix.", true},
		{"see docs/SETUP.md:42 for the runtime example", true},
		{"This change looks fine overall.", false},
		{"Looked at OLDREADME.md and docs/SETUP.mdx only.", false},
	} {
		if got := reviewCitesChangedFile(tc.out, changed); got != tc.want {
			t.Errorf("reviewCitesChangedFile(%q) = %v, want %v", tc.out, got, tc.want)
		}
	}
}

func TestReviewCitationAcceptsLineAnchors(t *testing.T) {
	changed := []string{"data/table.json", "data/my file.json", "item.go"}
	for _, tc := range []struct {
		name string
		out  string
		want bool
	}{
		{
			name: "absolute link with range",
			out:  "Verified [link](file:///work/checkout/data/table.json#L1-L433) looks good.",
			want: true,
		},
		{
			name: "relative path with anchor",
			out:  "Checked data/table.json#L12.",
			want: true,
		},
		{
			name: "encoded space in file link",
			out:  "Reviewed [file](file:///work/checkout/data/my%20file.json#L5-L20).",
			want: true,
		},
		{
			name: "existing colon form",
			out:  "No issues in item.go:42.",
			want: true,
		},
		{
			name: "anchor on unchanged file",
			out:  "Only checked [other](file:///work/checkout/docs/other.md#L10-L20).",
			want: false,
		},
		{
			name: "changed name is suffix of longer file name",
			out:  "Checked [other](file:///work/checkout/data/bigitem.go#L1-L5) and other_item.go#L3.",
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := reviewCitesChangedFile(tc.out, changed); got != tc.want {
				t.Errorf("reviewCitesChangedFile(%q) = %v, want %v", tc.out, got, tc.want)
			}
		})
	}
}

func TestReviewerSeesMergeTarget(t *testing.T) {
	repo := testRepository(t)
	casRoot := t.TempDir()
	wm := NewGitWorktreeManager(t.TempDir())

	// Worker delivers a commit based on the initial main.
	workerWT, err := wm.Prepare(t.Context(), repo, "dossier", "worker", false, "refs/heads/main")
	if err != nil {
		t.Fatalf("prepare worker worktree: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workerWT.Path, "alice.txt"), []byte("alice delivery\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	testGit(t, workerWT.Path, "add", "alice.txt")
	testGit(t, workerWT.Path, "commit", "-m", "alice delivery")
	deliveryOID := testGit(t, workerWT.Path, "rev-parse", "HEAD")
	if err := wm.(*gitWorktreeManager).publishWorker(t.Context(), repo, workerWT); err != nil {
		t.Fatalf("publish worker commit: %v", err)
	}
	delivered, err := plugin.PutCommit(casRoot, deliveryOID)
	if err != nil {
		t.Fatalf("put delivery commit artifact: %v", err)
	}

	// main moves on after the delivery, and the source repository switches away from main so
	// cloneWorkspace + remote remove origin would drop refs/heads/main without explicit ref setup.
	if err := os.WriteFile(filepath.Join(repo, "alice.txt"), []byte("bob updated main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	testGit(t, repo, "add", "alice.txt")
	testGit(t, repo, "-c", "core.hooksPath=/dev/null", "commit", "-m", "bob moves main")
	movedMainOID := testGit(t, repo, "rev-parse", "refs/heads/main")
	testGit(t, repo, "-c", "core.hooksPath=/dev/null", "checkout", "-b", "other")
	refsBefore := testGit(t, repo, "for-each-ref", "--format=%(refname) %(objectname)")

	var gotHEAD, gotMainOID, gotShow, gotRemotes string
	var headDetached bool
	rt := &fakeRuntime{
		probeResp: plugin.ProbeResponse{OK: true},
		startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
			gotHEAD = testGit(t, req.CWD, "rev-parse", "--verify", "HEAD")
			if out, err := exec.CommandContext(t.Context(), "git", "-C", req.CWD, "symbolic-ref", "--quiet", "HEAD").CombinedOutput(); err != nil {
				headDetached = true
			} else {
				t.Errorf("reviewer HEAD is symbolic (%s), want detached at delivery", strings.TrimSpace(string(out)))
			}
			gotMainOID = testGit(t, req.CWD, "rev-parse", "--verify", "refs/heads/main")
			gotShow = testGit(t, req.CWD, "show", "refs/heads/main:alice.txt")
			gotRemotes = testGit(t, req.CWD, "remote")
			if err := emit(plugin.Event{Output: "Reviewed alice.txt:1.\nReview-Disposition: approve"}); err != nil {
				return err
			}
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		},
	}
	host := &fakeHost{
		runtimes:   map[string]*fakeRuntime{"cmd": rt},
		qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
	}
	run := domain.Run{ID: "rev-1", DossierID: ptr(domain.ID("dossier")), Role: domain.RunReviewer, Runtime: "fake", LeaseEpoch: 1}
	pull := kernel.PullLeaseResult{
		Leased: true, Run: &run, Brief: "review the delivery",
		RepoIDs:         []domain.ID{"repo"},
		BaseRefs:        map[domain.ID]string{"repo": "refs/heads/main"},
		DeliverySHA256s: map[domain.ID]domain.Hash{"repo": delivered.SHA256},
		ChangedPaths:    []string{"alice.txt"},
	}
	if err := json.Unmarshal([]byte(`{"ReviewArtifact":"`+string(delivered.SHA256)+`"}`), &pull); err != nil {
		t.Fatal(err)
	}
	client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{pull}}
	ag := New(Config{
		NodeID: "node", CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo": repo},
		Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd"}},
	}, client, host, wm, nil, nil, fixedClock{baseTime})

	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatalf("Qualify: %v", err)
	}
	if worked, err := ag.RunOnce(t.Context()); !worked || err != nil {
		t.Fatalf("RunOnce = (%v, %v)", worked, err)
	}
	if len(client.receipts) != 1 || client.receipts[0].Outcome != domain.RunSucceeded {
		t.Fatalf("receipts = %+v", client.receipts)
	}
	if !headDetached || gotHEAD != deliveryOID {
		t.Fatalf("reviewer HEAD = %q (detached=%t), want detached at delivery %q", gotHEAD, headDetached, deliveryOID)
	}
	if gotMainOID != movedMainOID {
		t.Fatalf("reviewer refs/heads/main = %q, want %q", gotMainOID, movedMainOID)
	}
	if gotShow != "bob updated main" {
		t.Fatalf("git show refs/heads/main:alice.txt = %q, want %q", gotShow, "bob updated main")
	}
	if gotRemotes != "" {
		t.Fatalf("reviewer clone remotes = %q, want none", gotRemotes)
	}
	if refsAfter := testGit(t, repo, "for-each-ref", "--format=%(refname) %(objectname)"); refsAfter != refsBefore {
		t.Fatalf("source repository refs changed:\nbefore:\n%s\nafter:\n%s", refsBefore, refsAfter)
	}

	t.Run("missing target ref fails as environment failure", func(t *testing.T) {
		runMissing := domain.Run{ID: "rev-missing", DossierID: ptr(domain.ID("dossier")), Role: domain.RunReviewer, Runtime: "fake", LeaseEpoch: 1}
		pullMissing := kernel.PullLeaseResult{
			Leased: true, Run: &runMissing, Brief: "review the delivery",
			RepoIDs:         []domain.ID{"repo"},
			BaseRefs:        map[domain.ID]string{"repo": "refs/heads/missing"},
			DeliverySHA256s: map[domain.ID]domain.Hash{"repo": delivered.SHA256},
			ChangedPaths:    []string{"alice.txt"},
		}
		if err := json.Unmarshal([]byte(`{"ReviewArtifact":"`+string(delivered.SHA256)+`"}`), &pullMissing); err != nil {
			t.Fatal(err)
		}
		clientMissing := &fakeKernelClient{pulls: []kernel.PullLeaseResult{pullMissing}}
		agMissing := New(Config{
			NodeID: "node", CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo": repo},
			Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd"}},
		}, clientMissing, host, wm, nil, nil, fixedClock{baseTime})
		if err := agMissing.Qualify(t.Context()); err != nil {
			t.Fatalf("Qualify: %v", err)
		}
		if worked, err := agMissing.RunOnce(t.Context()); !worked || err != nil {
			t.Fatalf("RunOnce = (%v, %v)", worked, err)
		}
		if len(clientMissing.receipts) != 1 || clientMissing.receipts[0].Outcome != domain.RunFailed ||
			clientMissing.receipts[0].ErrorClass != string(plugin.ErrorEnvironment) {
			t.Fatalf("missing target receipt = %+v, want RunFailed/environment", clientMissing.receipts)
		}
	})
}

func TestParseReviewReadsFindingAnswers(t *testing.T) {
	const line = "Finding-Answer: claim-1 | does_not_hold | example.go:1 keeps it"
	want := []domain.CommentAnswer{{ID: "claim-1", Decision: "does_not_hold", Reason: "example.go:1 keeps it"}}
	structured, err := json.Marshal(map[string]any{"disposition": "approve", "findings": []any{}, "conclusion": "Read example.go:1.\n" + line})
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]*kernel.ReviewDisposition{
		"text":       ParseReview("Read example.go:1.\n"+line+"\nReview-Disposition: approve", nil),
		"structured": ParseReview("", structured),
	} {
		if got == nil || !slices.Equal(got.FindingAnswers, want) {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// The review of a rule has no item, no checkout and no delivery to cite.
func TestRuleReviewRunsWithItsBriefOnly(t *testing.T) {
	rt := &fakeRuntime{
		probeResp: plugin.ProbeResponse{OK: true},
		startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
			if files, err := os.ReadDir(req.CWD); err != nil || len(files) != 0 {
				t.Errorf("workspace = (%v, %v), want it empty", files, err)
			}
			if err := emit(plugin.Event{Output: "It rejects for taste.\nReview-Disposition: request_changes"}); err != nil {
				return err
			}
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		},
	}
	host := &fakeHost{runtimes: map[string]*fakeRuntime{"cmd": rt}, qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}}}
	run := domain.Run{ID: "rule-review", Role: domain.RunReviewer, TriggerKind: domain.RuleReviewKind("rule-1"), Runtime: "fake", LeaseEpoch: 1}
	client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{Leased: true, Run: &run, Brief: "Judge the rule."}}}
	cfg := Config{NodeID: "node", CASRoot: t.TempDir(), Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd"}}}
	ag := New(cfg, client, host, NewGitWorktreeManager(t.TempDir()), nil, nil, fixedClock{baseTime})
	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatal(err)
	}
	if worked, err := ag.RunOnce(t.Context()); !worked || err != nil {
		t.Fatalf("RunOnce = (%v, %v)", worked, err)
	}
	if len(client.receipts) != 1 || client.receipts[0].Review == nil || client.receipts[0].Review.Decision != domain.DecisionReject {
		t.Fatalf("receipts = %+v, want one answer", client.receipts)
	}
}

// TestReviewStatesItsFacts: a review that leaves out facts is asked for them once, in its own session.
func TestReviewStatesItsFacts(t *testing.T) {
	const (
		approve  = "\nReview-Disposition: approve"
		request  = "\nReview-Disposition: request_changes"
		ordinary = "Finding: ordinary | fails | 3 | example.go:1 | alice saves a note and gets an error"
		unusual  = "- Finding: unusual | fails | 3 | example.go:1 | bob restarts while a note is saved"
		graded   = "Finding: P1 | example.go:1 | alice saves a note and gets an error"
		empty    = `{"disposition":"request_changes","findings":[],"conclusion":"example.go:1 is wrong"}`
		quoted   = `{"disposition":"approve","findings":[{"location":"example.go:1","reach":"ordinary","effect":"fails","fix_lines":"3","scenario":"alice gets an error"}],"conclusion":"example.go:1"}`
		complete = `{"disposition":"approve","findings":[{"location":"example.go:1","reach":"ordinary","effect":"fails","fix_lines":3,"scenario":"alice gets an error"}],"conclusion":"example.go:1"}`
	)
	for _, tc := range []struct {
		name       string
		first      string
		second     string // the answer to the question for facts, when one is expected
		structured bool
		lost       string          // why the session cannot be continued for the question
		want       domain.Decision // empty: the review has no conclusion
	}{
		{name: "changes requested for an unusual finding", first: unusual + request, want: domain.DecisionApprove},
		{name: "approved with an ordinary failure", first: ordinary + approve, want: domain.DecisionReject},
		{name: "approved without findings", first: "Read example.go:1." + approve, want: domain.DecisionApprove},
		{name: "fields", first: complete, structured: true, want: domain.DecisionReject},
		{name: "a grade, then facts", first: graded + request, second: ordinary + request, want: domain.DecisionReject},
		{name: "no finding, then facts without a file", first: "example.go:1 is wrong." + request, second: "Finding: ordinary | goal_unmet | 0 | the goal | a part is left out" + request, want: domain.DecisionReject},
		{name: "empty fields, then facts", first: empty, second: complete, structured: true, want: domain.DecisionReject},
		{name: "a number in quotes, then facts", first: quoted, second: complete, structured: true, want: domain.DecisionReject},
		{name: "never answered", first: graded + request, second: graded + request},
		{name: "never answered and no file named", first: "It is wrong." + request, second: "It is wrong." + request},
		{name: "answered without a disposition", first: graded + request, second: "I have nothing to add."},
		{name: "the session is lost", first: graded + request, second: ordinary + request, lost: "unknown session"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := &fakeRuntime{probeResp: plugin.ProbeResponse{OK: true}}
			if tc.structured {
				rt.hs = plugin.Handshake{Kind: plugin.KindRuntime, ContractVersion: plugin.ContractVersion, Capabilities: []string{plugin.CapabilityStructuredOutput}}
			}
			rt.startHandler = func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
				if (len(req.OutputSchema) > 0) != tc.structured {
					t.Errorf("output schema = %s", req.OutputSchema)
				}
				answer := tc.first
				if req.SessionID != "" && tc.lost != "" {
					return errors.New(tc.lost)
				}
				if req.SessionID != "" {
					answer = tc.second
				} else if err := emit(plugin.Event{SessionID: "alice-session"}); err != nil {
					return err
				}
				ev := plugin.Event{Output: answer}
				if tc.structured {
					ev.StructuredOutput = json.RawMessage(answer)
				}
				if err := emit(ev); err != nil {
					return err
				}
				return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			}
			host := &fakeHost{runtimes: map[string]*fakeRuntime{"cmd": rt}, qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}}}
			run := domain.Run{ID: "rev-1", DossierID: ptr(domain.ID("d-1")), Role: domain.RunReviewer, Runtime: "fake", LeaseEpoch: 1}
			client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{Leased: true, Run: &run, Brief: "review the delivery", ChangedPaths: []string{"example.go"}}}}
			repo, casRoot, _ := reviewCheckoutFixture(t, &client.pulls[0])
			ag := New(Config{
				NodeID: "node", CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo-1": repo},
				Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd"}},
			}, client, host, NewGitWorktreeManager(t.TempDir()), nil, nil, fixedClock{baseTime})
			if err := ag.Qualify(t.Context()); err != nil {
				t.Fatal(err)
			}
			if worked, err := ag.RunOnce(t.Context()); !worked || err != nil {
				t.Fatalf("RunOnce = (%v, %v)", worked, err)
			}
			asked := 0
			if tc.second != "" {
				asked = 1
			}
			if len(rt.startReqs) != 1 || len(rt.resumeReqs) != asked {
				t.Fatalf("starts = %d, resumes = %d, want 1 and %d", len(rt.startReqs), len(rt.resumeReqs), asked)
			}
			if asked == 1 && (rt.resumeReqs[0].Prompt != reviewFactsFollowUp || rt.resumeReqs[0].SessionID != "alice-session") {
				t.Fatalf("question = %+v", rt.resumeReqs[0])
			}
			receipt := client.receipts[0]
			if cause, tried := receipt.Shortcuts[domain.ShortcutResume]; tried != (asked == 1) || cause != tc.lost {
				t.Errorf("resume tried %v, cause %q, want %v and %q", tried, cause, asked == 1, tc.lost)
			}
			if tc.want == "" {
				if receipt.Review != nil || receipt.Outcome != domain.RunFailed || receipt.ErrorClass != string(plugin.ErrorEnvironment) {
					t.Fatalf("receipt = %+v, want no conclusion", receipt)
				}
				return
			}
			if receipt.Outcome != domain.RunSucceeded || receipt.Review == nil || receipt.Review.Decision != tc.want {
				t.Fatalf("receipt = %+v, review = %+v", receipt, receipt.Review)
			}
		})
	}
}

// TestReviewNamesChangedFile: a complete review that names no changed file is asked once in the
// same session before failing, while one that cannot see the delivery is still an environment error.
func TestReviewNamesChangedFile(t *testing.T) {
	const (
		approve          = "\nReview-Disposition: approve"
		structuredNoFile = `{"disposition":"approve","findings":[],"conclusion":"Looks good."}`
		structuredNamed  = `{"disposition":"approve","findings":[],"conclusion":"Read example.go; looks good."}`
	)
	for _, tc := range []struct {
		name       string
		first      string
		second     string
		structured bool
		want       domain.Decision
		wantClass  plugin.ErrorClass
	}{
		{name: "named at once", first: "Read example.go." + approve, want: domain.DecisionApprove},
		{name: "named at once, structured", first: structuredNamed, structured: true, want: domain.DecisionApprove},
		{name: "named after the question", first: structuredNoFile, second: structuredNamed, structured: true, want: domain.DecisionApprove},
		{name: "named after the question, plain text", first: "Looks good." + approve, second: "Read example.go.", want: domain.DecisionApprove},
		{name: "named absolute path after the question", first: "Looks good." + approve, second: "Read <checkout>/example.go.", want: domain.DecisionApprove},
		{name: "never named", first: structuredNoFile, second: structuredNoFile, structured: true, wantClass: plugin.ErrorFailure},
		{name: "cannot see the delivery", first: "I cannot see the delivery." + approve, wantClass: plugin.ErrorEnvironment},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := &fakeRuntime{probeResp: plugin.ProbeResponse{OK: true}}
			if tc.structured {
				rt.hs = plugin.Handshake{Kind: plugin.KindRuntime, ContractVersion: plugin.ContractVersion, Capabilities: []string{plugin.CapabilityStructuredOutput}}
			}
			rt.startHandler = func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
				answer := tc.first
				if req.SessionID != "" {
					answer = strings.ReplaceAll(tc.second, "<checkout>", req.CWD)
				} else if err := emit(plugin.Event{SessionID: "alice-session"}); err != nil {
					return err
				}
				ev := plugin.Event{Output: answer}
				if tc.structured {
					ev.StructuredOutput = json.RawMessage(answer)
				}
				if err := emit(ev); err != nil {
					return err
				}
				return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			}
			host := &fakeHost{runtimes: map[string]*fakeRuntime{"cmd": rt}, qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}}}
			run := domain.Run{ID: "rev-1", DossierID: ptr(domain.ID("d-1")), Role: domain.RunReviewer, Runtime: "fake", LeaseEpoch: 1}
			client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{Leased: true, Run: &run, Brief: "review the delivery", ChangedPaths: []string{"example.go"}}}}
			repo, casRoot, _ := reviewCheckoutFixture(t, &client.pulls[0])
			ag := New(Config{
				NodeID: "node", CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo-1": repo},
				Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd"}},
			}, client, host, NewGitWorktreeManager(t.TempDir()), nil, nil, fixedClock{baseTime})
			if err := ag.Qualify(t.Context()); err != nil {
				t.Fatal(err)
			}
			if worked, err := ag.RunOnce(t.Context()); !worked || err != nil {
				t.Fatalf("RunOnce = (%v, %v)", worked, err)
			}
			asked := 0
			if tc.second != "" {
				asked = 1
			}
			if len(rt.startReqs) != 1 || len(rt.resumeReqs) != asked {
				t.Fatalf("starts = %d, resumes = %d, want 1 and %d", len(rt.startReqs), len(rt.resumeReqs), asked)
			}
			if asked == 1 && (rt.resumeReqs[0].Prompt != reviewCitationFollowUp || rt.resumeReqs[0].SessionID != "alice-session") {
				t.Fatalf("question = %+v", rt.resumeReqs[0])
			}
			if len(client.receipts) != 1 {
				t.Fatalf("receipts = %d, want 1", len(client.receipts))
			}
			receipt := client.receipts[0]
			if tc.wantClass != "" {
				if receipt.Review != nil || receipt.Outcome != domain.RunFailed || receipt.ErrorClass != string(tc.wantClass) {
					t.Fatalf("receipt = %+v, want RunFailed/%q", receipt, tc.wantClass)
				}
				return
			}
			if receipt.Outcome != domain.RunSucceeded || receipt.Review == nil || receipt.Review.Decision != tc.want {
				t.Fatalf("receipt = %+v, review = %+v", receipt, receipt.Review)
			}
		})
	}
}

// TestSecondReviewSeesWhatChanged: the prompt names the commit, or holds the files, reviewed before.
func TestSecondReviewSeesWhatChanged(t *testing.T) {
	pull := kernel.PullLeaseResult{}
	repo, casRoot, oid := reviewCheckoutFixture(t, &pull)
	testGit(t, repo, "commit", "--allow-empty", "-m", "bob's repair")
	repaired, err := plugin.PutCommit(casRoot, testGit(t, repo, "rev-parse", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	missing, err := plugin.PutCommit(casRoot, strings.Repeat("a", 40))
	if err != nil {
		t.Fatal(err)
	}
	earlier := pull.DeliverySHA256s["repo-1"]
	ag := New(Config{NodeID: "node", CASRoot: casRoot}, &fakeKernelClient{}, &fakeHost{}, NewGitWorktreeManager(t.TempDir()), nil, nil, fixedClock{baseTime})
	pull.ReviewArtifact, pull.DeliverySHA256s = repaired.SHA256, map[domain.ID]domain.Hash{"repo-1": repaired.SHA256}
	for i, tc := range []struct {
		reviewed domain.Hash
		want     string
	}{
		{"", ""},
		{earlier, "the repository: git diff " + oid + " " + testGit(t, repo, "rev-parse", "HEAD") + "\n"},
		{repaired.SHA256, "the repository: nothing\n"},
		{missing.SHA256, "is not on this machine\n"},
	} {
		pull.ReviewedSHA256s = map[domain.ID]domain.Hash{"repo-1": tc.reviewed}
		reviews, err := ag.(*agent).reviewCheckouts(t.Context(), pull, map[domain.ID]string{"repo-1": repo})
		if err != nil {
			t.Fatal(err)
		}
		_, note, err := ag.(*agent).prepareReview(t.Context(), domain.Run{ID: domain.ID(strings.Repeat("r", i+1))}, reviews)
		if err != nil || !strings.HasSuffix(note, tc.want) || (note == "") != (tc.want == "") {
			t.Errorf("note = (%q, %v), want %q", note, err, tc.want)
		}
	}

	n := newBundleNode(t)
	var prompt string
	n.work = func(req plugin.StartRequest) string {
		prompt = req.Prompt
		_, place, _ := strings.Cut(prompt, "read-only in ")
		old, err := os.ReadFile(filepath.Join(strings.TrimSuffix(place, ".\n"), "note.md"))
		if err != nil || string(old) != "alice" {
			t.Errorf("earlier file = (%q, %v)", old, err)
		}
		return "note.md:1 is right.\nReview-Disposition: approve"
	}
	n.run(t, domain.RunReviewer, kernel.PullLeaseResult{
		Brief: "review it", ReviewArtifact: putBundle(t, n.cas, map[string]string{"note.md": "bob"}),
		ReviewedSHA256s: map[domain.ID]domain.Hash{"": putBundle(t, n.cas, map[string]string{"note.md": "alice"})},
	})
	if !strings.Contains(prompt, "What changed since the earlier review") {
		t.Fatalf("prompt = %s", prompt)
	}
}

// TestReviewWithoutItsSessionStartsNew: a session that is lost, or whose directory is, gives way to a
// new one with the brief alone, and a lost one is counted.
func TestReviewWithoutItsSessionStartsNew(t *testing.T) {
	for _, tc := range []struct {
		name string
		kept bool // the directory of the earlier review
	}{{"session lost", true}, {"directory lost", false}} {
		t.Run(tc.name, func(t *testing.T) {
			rt := &fakeRuntime{probeResp: plugin.ProbeResponse{OK: true}}
			rt.startHandler = func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
				if req.SessionID != "" {
					return emit(plugin.Event{Error: &plugin.RuntimeError{Class: plugin.ErrorEnvironment, Message: "no such session"}})
				}
				if left, err := os.ReadDir(req.CWD); err != nil || slices.ContainsFunc(left, func(f os.DirEntry) bool { return f.Name() == "left-behind.txt" }) {
					t.Errorf("directory = %v, %v; want it clean", left, err)
				}
				return emit(plugin.Event{Output: "example.go:1 is right.\nReview-Disposition: approve"})
			}
			host := &fakeHost{runtimes: map[string]*fakeRuntime{"cmd": rt}, qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}}}
			run := domain.Run{ID: "rev-2", DossierID: ptr(domain.ID("d-1")), Role: domain.RunReviewer, Runtime: "fake", LeaseEpoch: 1,
				SessionID: "alice-session", ResumeNodeID: "node", ResumeRunID: "rev-1"}
			client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{Leased: true, Run: &run, Brief: "review the delivery", ChangedPaths: []string{"example.go"}}}}
			repo, casRoot, oid := reviewCheckoutFixture(t, &client.pulls[0])
			wm, dir := NewGitWorktreeManager(t.TempDir()), ""
			if tc.kept {
				earlier, err := wm.Prepare(t.Context(), repo, "d-1", "rev-1", true, oid)
				if err != nil {
					t.Fatal(err)
				}
				dir = earlier.Path
				if err := os.WriteFile(filepath.Join(dir, "left-behind.txt"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			ag := New(Config{
				NodeID: "node", CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo-1": repo},
				Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd"}},
			}, client, host, wm, nil, nil, fixedClock{baseTime})
			if err := ag.Qualify(t.Context()); err != nil {
				t.Fatal(err)
			}
			if worked, err := ag.RunOnce(t.Context()); !worked || err != nil {
				t.Fatalf("RunOnce = (%v, %v)", worked, err)
			}
			if len(rt.resumeReqs) > 0 != tc.kept || len(rt.startReqs) != 1 || tc.kept && (rt.resumeReqs[0].CWD != dir || rt.startReqs[0].CWD != dir) {
				t.Fatalf("resumes = %+v, starts = %+v, want directory %q", rt.resumeReqs, rt.startReqs, dir)
			}
			if prompt := rt.startReqs[0].Prompt; !strings.HasPrefix(prompt, "review the delivery") || strings.Contains(prompt, "Transfer note") {
				t.Fatalf("prompt = %s", prompt)
			}
			if cause, tried := client.receipts[0].Shortcuts[domain.ShortcutResume]; tried != tc.kept || tried && cause != "no such session" {
				t.Fatalf("resume tried %v, cause %q", tried, cause)
			}
		})
	}
}

// TestReviewerRepairsInItsSession: the node asks the reviewer for the repair after its review, and a
// repair that fails leaves the review as it is and nothing in the repository.
func TestReviewerRepairsInItsSession(t *testing.T) {
	commit := func(message string) func(*testing.T, string) {
		return func(t *testing.T, dir string) {
			for name, text := range map[string]string{"example.go": "package example\n\n// alice\n", "example_test.go": "package example\n"} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			testGit(t, dir, "add", ".")
			testGit(t, dir, "commit", "-m", message)
		}
	}
	const later = "Said after the goal was written, newest first. Where these words differ from the goal, they stand:\n- greet carol too\nThe rest of the goal stands as written.\n"
	for _, tc := range []struct {
		name             string
		lines            string
		forbidden, asked bool
		work             func(*testing.T, string)
		fails            bool // the reviewer is lost during the repair
		repaired         bool
		cause            string
		lost             string // why the session cannot be continued for the repair
	}{
		{name: "one commit", lines: "50", asked: true, work: commit("keep alice's note"), repaired: true},
		{name: "too many lines", lines: "51"},
		{name: "not allowed by L0", lines: "2", forbidden: true},
		{name: "nothing committed", lines: "2", asked: true, work: func(*testing.T, string) {}, cause: "the reviewer left no single commit on top of the delivery"},
		{name: "two commits", lines: "2", asked: true, work: func(t *testing.T, dir string) {
			commit("one")(t, dir)
			testGit(t, dir, "commit", "--allow-empty", "-m", "two")
		}, cause: "the reviewer left no single commit on top of the delivery"},
		{name: "another base", lines: "2", asked: true, work: func(t *testing.T, dir string) {
			testGit(t, dir, "reset", "--hard", "HEAD^")
			commit("elsewhere")(t, dir)
		}, cause: "the reviewer left no single commit on top of the delivery"},
		{name: "lost after the commit", lines: "2", asked: true, work: commit("half"), fails: true, cause: "no quota left"},
		{name: "the session is lost", lines: "2", asked: true, cause: "thread/resume failed", lost: "thread/resume failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := &fakeRuntime{probeResp: plugin.ProbeResponse{OK: true}}
			rt.startHandler = func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
				if req.SessionID == "" {
					if err := emit(plugin.Event{SessionID: "alice-session"}); err != nil {
						return err
					}
					return emit(plugin.Event{Output: "Finding: ordinary | fails | " + tc.lines + " | example.go:1 | alice gets an error\nReview-Disposition: request_changes"})
				}
				if !strings.Contains(req.Prompt, "at most 50 changed lines") || !strings.Contains(req.Prompt, "binary file outside tests") || !strings.Contains(req.Prompt, "alice gets an error") || !strings.HasSuffix(req.Prompt, "\n"+later) {
					t.Errorf("prompt = %s", req.Prompt)
				}
				if tc.lost != "" {
					return emit(plugin.Event{Error: &plugin.RuntimeError{Class: plugin.ErrorEnvironment, Message: tc.lost}})
				}
				tc.work(t, req.CWD)
				if tc.fails {
					if err := emit(plugin.Event{Progress: "committed"}); err != nil {
						return err
					}
					return emit(plugin.Event{Error: &plugin.RuntimeError{Class: plugin.ErrorQuota, Message: "no quota left"}})
				}
				return emit(plugin.Event{Output: "done"})
			}
			host := &fakeHost{runtimes: map[string]*fakeRuntime{"cmd": rt}, qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}}}
			run := domain.Run{ID: "rev-1", DossierID: ptr(domain.ID("d-1")), Role: domain.RunReviewer, Runtime: "fake", Model: ptr("bob-model"), LeaseEpoch: 1}
			client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
				Leased: true, Run: &run, Brief: "review the delivery\n" + later + "Repo targets:\n", ChangedPaths: []string{"example.go"}, MayRepair: !tc.forbidden,
			}}}
			repo := testRepository(t)
			testGit(t, repo, "commit", "--allow-empty", "-m", "alice's first")
			// An edit of the author in both a file the reviewer changes and one it leaves alone.
			for name, text := range map[string]string{"example.go": "package example\n\n// bob\n", "note.md": "alice\n"} {
				if err := os.WriteFile(filepath.Join(repo, name), []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			testGit(t, repo, "add", ".")
			testGit(t, repo, "commit", "--author=alice <alice@example.invalid>", "--date=2030-01-15T12:00:00+02:00",
				"-m", "note: greet alice", "-m", "She asked for it.\n---\nTwice.", "-m", "Co-Authored-By: carol-model <carol@example.invalid>")
			casRoot, oid := reviewCheckoutOf(t, repo, &client.pulls[0])
			ag := New(Config{
				NodeID: "node", CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo-1": repo},
				Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd"}},
			}, client, host, NewGitWorktreeManager(t.TempDir()), nil, nil, fixedClock{baseTime})
			if err := ag.Qualify(t.Context()); err != nil {
				t.Fatal(err)
			}
			if worked, err := ag.RunOnce(t.Context()); !worked || err != nil {
				t.Fatalf("RunOnce = (%v, %v)", worked, err)
			}
			receipt := client.receipts[0]
			if len(rt.resumeReqs) > 0 != tc.asked || receipt.Outcome != domain.RunSucceeded || receipt.Review == nil || receipt.Review.Decision != domain.DecisionReject {
				t.Fatalf("asked %d times, receipt = %+v, review = %+v", len(rt.resumeReqs), receipt, receipt.Review)
			}
			if cause, tried := receipt.Shortcuts[domain.ShortcutRepair]; tried != tc.asked || cause != tc.cause {
				t.Errorf("repair tried %v, cause %q, want %v and %q", tried, cause, tc.asked, tc.cause)
			}
			if cause, tried := receipt.Shortcuts[domain.ShortcutResume]; tried != tc.asked || cause != tc.lost {
				t.Errorf("resume tried %v, cause %q, want %v and %q", tried, cause, tc.asked, tc.lost)
			}
			branch := testGit(t, repo, "for-each-ref", "--format=%(objectname)", "refs/heads/fleet/d-1/rev-1")
			if !tc.repaired {
				if branch != "" || receipt.DeliverySHA256 != nil || receipt.Review.Repair != nil {
					t.Fatalf("half a repair is left: branch %q, delivery %v", branch, receipt.DeliverySHA256)
				}
				return
			}
			// A commit of its own on top of the delivery, which may have landed already.
			if parent := testGit(t, repo, "rev-parse", branch+"^"); parent != oid {
				t.Errorf("the repair stands on %s, want the delivery %s", parent, oid)
			}
			if body := testGit(t, repo, "log", "-1", "--format=%B", branch); !strings.HasSuffix(body, "\nCo-Authored-By: bob-model <teuet@example.invalid>") {
				t.Errorf("message = %s", body)
			}
			if got := testGit(t, repo, "show", branch+":example.go"); !strings.Contains(got, "// alice") {
				t.Errorf("the repair is not in the commit: %s", got)
			}
			if want, err := plugin.PutCommit(casRoot, branch); err != nil || receipt.DeliverySHA256 == nil || *receipt.DeliverySHA256 != want.SHA256 {
				t.Errorf("delivery = %v, want %s (%v)", receipt.DeliverySHA256, want.SHA256, err)
			}
			// Only the lines of the reviewer, not those of the author in the same commit.
			wantFiles := []domain.FileStat{{Path: "example.go", Added: 1, Deleted: 1}, {Path: "example_test.go", Added: 1}}
			if files := receipt.Review.Repair; !reflect.DeepEqual(files, wantFiles) {
				t.Errorf("files = %+v, want %+v", files, wantFiles)
			}
		})
	}
}
