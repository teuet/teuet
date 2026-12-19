package nodeagent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

type m2KernelClient struct {
	fakeKernelClient
	submit func(any) error
}

func (c *m2KernelClient) SubmitAuditFindings(_ context.Context, req kernel.SubmitAuditFindingsRequest) ([]domain.AuditFinding, error) {
	return nil, c.submit(req)
}

func (c *m2KernelClient) SubmitProposal(_ context.Context, req kernel.SubmitProposalRequest) (domain.Proposal, error) {
	return domain.Proposal{}, c.submit(req)
}

func (c *m2KernelClient) RecordShadowResult(_ context.Context, req kernel.RecordShadowResultRequest) (domain.ShadowObservation, error) {
	return domain.ShadowObservation{}, c.submit(req)
}

func (c *m2KernelClient) RepositoryIDs(context.Context) ([]domain.ID, error) {
	return nil, nil
}

func TestRunOnceAuditAndEvolutionResults(t *testing.T) {
	required := domain.Check{ID: "candidate", Kind: domain.CheckProbe, Spec: "printf 'key: value'\ntrue", Required: true}
	optional := domain.Check{ID: "optional", Kind: domain.CheckProbe, Spec: "false"}
	legacy := domain.Check{ID: "legacy", Kind: domain.CheckProbe, Spec: "false: reason", Required: true}
	const prompt = "Verifier scripts:\n- prompt-only: false"
	shadow := func(firstPass bool) kernel.RecordShadowResultRequest {
		return kernel.RecordShadowResultRequest{RunID: "run", LeaseEpoch: 2, Result: evolution.ShadowObservationDraft{
			ShadowFirstPass: firstPass, ShadowCost: ptr(0.0),
		}}
	}
	wrongPair := fmt.Errorf("%w: shadow result baseline run ID does not match leased run", kernel.ErrInvalid)
	for _, tc := range []struct {
		name, output, brief, wantPrompt, wantFailure string
		role                                         domain.RunRole
		wantRequest                                  any
		submitErrors                                 []error
		wantChecks                                   []domain.Check
		noVerifier                                   bool
		starts                                       int // runtime starts; 0 means 1
	}{
		{name: "empty audit", role: domain.RunAuditor, output: `{"findings":null}`},
		{name: "invalid proposer output", role: domain.RunProposer, output: `{}`, wantFailure: "decode proposer output:", starts: 2},
		// G2: a signal cluster that does not justify a change is a valid proposer outcome
		// (SPEC §6.3's "draft or null when no change is justified"); the run still succeeds
		// and submits nothing, rather than being misclassified as a failure.
		{name: "proposer output with no draft", role: domain.RunProposer, output: `{"proposal":null}`},
		{
			name: "proposal retry", role: domain.RunProposer,
			output: "```json\n" + `{"draft":{"title":"new probe","proposer_run_id":"untrusted"}}` + "\n```",
			wantRequest: kernel.SubmitProposalRequest{
				RunID: ptr(domain.ID("run")), LeaseEpoch: 2, Draft: evolution.ProposalDraft{Title: "new probe"},
			},
			submitErrors: []error{io.EOF, nil},
		},
		{
			name: "structured shadow checks", role: domain.RunWorker, wantPrompt: prompt,
			brief:       `{"prompt":"Verifier scripts:\n- prompt-only: false","checks":[{"ID":"optional","Spec":"false"},{"ID":"candidate","Kind":"probe","Spec":"printf 'key: value'\ntrue","Required":true},{"ID":"human","Kind":"human","Spec":"review"}]}`,
			wantRequest: shadow(true), wantChecks: []domain.Check{optional, required}, submitErrors: []error{nil},
		},
		{
			name: "legacy shadow and permanent result rejection", role: domain.RunWorker,
			brief:       "Acceptance checks:\n- [required] legacy (probe): false: reason\nVerifier scripts:\n- candidate: printf 'key: value'",
			wantRequest: shadow(false), wantChecks: []domain.Check{legacy, {ID: "candidate", Kind: domain.CheckProbe, Spec: "printf 'key: value'", Required: true}},
			submitErrors: []error{wrongPair}, wantFailure: "record shadow result:",
		},
		{
			name: "shadow with no verifier", role: domain.RunWorker, noVerifier: true,
			brief: `{"check":{"ID":"optional","Spec":"false"}}`, wantRequest: shadow(true), submitErrors: []error{nil},
		},
		{
			name: "shadow with no executable checks", role: domain.RunWorker,
			brief: `{"prompt":"Observe the work"}`, wantPrompt: "Observe the work", wantRequest: shadow(true), submitErrors: []error{nil},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := domain.Run{ID: "run", LeaseEpoch: 2, IntentRev: 4, Role: tc.role, Runtime: "fake", SessionID: "old"}
			if tc.role == domain.RunWorker {
				run.DossierID, run.ShadowProposalID, run.ShadowOfRunID = ptr(domain.ID("dossier")), ptr(domain.ID("proposal")), ptr(domain.ID("baseline"))
			}
			client := &m2KernelClient{}
			client.pulls = []kernel.PullLeaseResult{{Leased: true, Run: &run, Brief: tc.brief}}
			calls := 0
			client.submit = func(req any) error {
				if len(client.receipts) != 0 || !reflect.DeepEqual(req, tc.wantRequest) || calls >= len(tc.submitErrors) {
					t.Fatalf("unexpected result submission %d before receipt: %+v, want %+v", calls+1, req, tc.wantRequest)
				}
				err := tc.submitErrors[calls]
				calls++
				return err
			}
			runtime := &fakeRuntime{startHandler: func(_ context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
				if err := emit(plugin.Event{Usage: &plugin.Usage{Cost: ptr(0.0), Basis: ptr(domain.BasisMeasured)}}); err != nil {
					return err
				}
				return emit(plugin.Event{Output: tc.output})
			}}
			verifier := &fakeVerifier{results: map[domain.ID]plugin.VerifyResult{"candidate": {Result: domain.VerificationPass}}}
			ag := &agent{client: client, runtimes: map[string]plugin.Runtime{"fake": runtime}, activeLeases: make(map[domain.ID]int64)}
			if !tc.noVerifier {
				ag.verifier = verifier
			}
			worked, err := ag.RunOnce(t.Context())
			if err != nil || !worked || calls != len(tc.submitErrors) || len(client.receipts) != 1 {
				t.Fatalf("RunOnce = (%v, %v), submissions = %d, receipts = %+v", worked, err, calls, client.receipts)
			}
			receipt := client.receipts[0]
			if tc.wantFailure == "" && receipt.Outcome != domain.RunSucceeded || tc.wantFailure != "" &&
				(receipt.Outcome != domain.RunFailed || receipt.ErrorClass != string(plugin.ErrorFailure) || !strings.HasPrefix(receipt.ErrorMessage, tc.wantFailure)) {
				t.Fatalf("receipt = %+v, want failure %q", receipt, tc.wantFailure)
			}
			if len(receipt.Artifacts) != 0 || receipt.DeliverySHA256 != nil || len(receipt.ChangedPaths) != 0 {
				t.Fatalf("receipt carried live evidence: %+v", receipt)
			}
			if len(runtime.startReqs) != max(tc.starts, 1) || tc.wantPrompt != "" && runtime.startReqs[0].Prompt != tc.wantPrompt {
				t.Fatalf("runtime starts = %+v, want prompt %q", runtime.startReqs, tc.wantPrompt)
			}
			if len(verifier.reqs) != len(tc.wantChecks) {
				t.Fatalf("verifier requests = %+v, want checks %+v", verifier.reqs, tc.wantChecks)
			}
			for i, req := range verifier.reqs {
				if req.Check != tc.wantChecks[i] || req.RunID != run.ID || req.LeaseEpoch != run.LeaseEpoch || req.DossierID != *run.DossierID || req.IntentRev != run.IntentRev {
					t.Fatalf("verifier request = %+v, want check %+v on lease %s", req, tc.wantChecks[i], run.ID)
				}
			}
		})
	}
}

// TestMetaRoleRunsGetNoRepoWorkspace covers G2's root cause: coordinator, auditor,
// and proposer runs must never see a repository checkout, so none can explore it
// looking for context their (bounded) brief omitted. A worker run, by contrast,
// still gets the prepared worktree.
func TestMetaRoleRunsGetNoRepoWorkspace(t *testing.T) {
	for _, role := range []domain.RunRole{domain.RunCoordinator, domain.RunAuditor, domain.RunProposer, domain.RunWorker} {
		t.Run(string(role), func(t *testing.T) {
			run := domain.Run{ID: "run", LeaseEpoch: 1, Role: role, Runtime: "fake"}
			if role == domain.RunWorker {
				run.DossierID = ptr(domain.ID("dossier"))
			}
			client := &fakeKernelClient{}
			client.pulls = []kernel.PullLeaseResult{{Leased: true, Run: &run, Brief: `{"triggered":[]}`, RepoIDs: []domain.ID{"repo-1"}}}
			runtime := &fakeRuntime{startHandler: func(_ context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
				return emit(plugin.Event{Output: `{"findings":null}`})
			}}
			wt := &fakeWorktrees{result: Worktree{Path: "/repo-1/checkout"}}
			ag := &agent{
				client: client, runtimes: map[string]plugin.Runtime{"fake": runtime}, activeLeases: make(map[domain.ID]int64),
				worktrees: wt, cfg: Config{RepoRoots: map[domain.ID]string{"repo-1": "/repo-1"}},
			}
			if worked, err := ag.RunOnce(t.Context()); err != nil || !worked {
				t.Fatalf("RunOnce = (%v, %v)", worked, err)
			}
			if len(runtime.startReqs) == 0 {
				t.Fatalf("runtime starts = %+v", runtime.startReqs)
			}
			cwd := runtime.startReqs[0].CWD
			if domain.MetaRole(role) {
				if len(wt.prepared) != 0 {
					t.Fatalf("%s run prepared a repo worktree: %+v", role, wt.prepared)
				}
				if cwd == "" || strings.HasPrefix(cwd, "/repo-1") {
					t.Fatalf("%s run CWD = %q, want an isolated non-repo dir", role, cwd)
				}
			} else {
				if len(wt.prepared) != 1 {
					t.Fatalf("worker run did not prepare a worktree: %+v", wt.prepared)
				}
				if cwd != wt.result.Path {
					t.Fatalf("worker run CWD = %q, want %q", cwd, wt.result.Path)
				}
			}
		})
	}
}

// TestDecodeLastJSON pins how meta-run output is decoded (live: auditor runs failed with
// "output did not contain valid JSON"): the last top-level JSON value of the expected
// shape wins, wherever fences and prose put it; output with none is errOutputFormat.
func TestDecodeLastJSON(t *testing.T) {
	const finding = `{"category":"over_building","severity":"P2","evidence_refs":["e1"],"recommended_action":"trim","scope":"s"}`
	const other = `{"category":"intent_deviation","severity":"P1","evidence_refs":["e2"],"recommended_action":"fix","scope":"s"}`
	want := func(category domain.AuditCategory) []audit.FindingDraft {
		if category == "over_building" {
			return []audit.FindingDraft{{DossierID: "d", Category: category, Severity: "P2", EvidenceRefs: []string{"e1"}, RecommendedAction: "trim", Scope: "s"}}
		}
		return []audit.FindingDraft{{DossierID: "d", Category: category, Severity: "P1", EvidenceRefs: []string{"e2"}, RecommendedAction: "fix", Scope: "s"}}
	}
	for _, tc := range []struct {
		name, output string
		want         []audit.FindingDraft
	}{
		{
			name:   "fenced JSON after a fenced example",
			output: "The shape is:\n```json\n{\"findings\":[]}\n```\nMy answer:\n```json\n{\"findings\":[" + finding + "]}\n```",
			want:   want("over_building"),
		},
		{
			name:   "leading and trailing prose with bracketed text",
			output: "I checked steps [1] and [2] of the intent.\n{\"findings\":[" + finding + "]}\nSee note [3] above.",
			want:   want("over_building"),
		},
		{
			name:   "two objects, the last is the answer",
			output: `{"type":"progress","text":"auditing"}` + "\n" + `{"findings":[` + other + `]}`,
			want:   want("intent_deviation"),
		},
		{
			name:   "two valid answers, the last wins",
			output: `{"findings":[` + finding + `]}` + "\nRevised:\n" + `{"findings":[` + other + `]}`,
			want:   want("intent_deviation"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseAuditFindings(tc.output, ptr(domain.ID("d")))
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("parseAuditFindings = (%+v, %v), want %+v", got, err, tc.want)
			}
		})
	}
	for _, output := range []string{
		"I found no drift in this dossier.",
		"{\"findings\": [" + finding + ",",     // truncated: no fragment of it is accepted
		"```json\n{\"findings\": [oops]}\n```", // invalid JSON
		`{"type":"progress"}`,                  // valid JSON of the wrong shape
	} {
		if got, err := parseAuditFindings(output, nil); !errors.Is(err, errOutputFormat) {
			t.Fatalf("parseAuditFindings(%q) = (%+v, %v), want errOutputFormat", output, got, err)
		}
	}
	// Proposer and coordinator share the decode path.
	draft, err := parseProposalDraft("Draft:\n```json\n" + `{"proposal":{"title":"t"}}` + "\n```\nDone.")
	if err != nil || draft == nil || draft.Title != "t" {
		t.Fatalf("parseProposalDraft = (%+v, %v)", draft, err)
	}
	brief := `{"Triggered":[{"Dossier":{"id":"d1","rev":3}}]}`
	_, decisions, err := parseCoordinatorDecisions(brief, `[{"dossier_id":"x"},{"dossier_id":"y"}]`+"\nFinal:\n"+`[{"dossier_id":"d1","base_rev":3,"decision":"stop"}]`)
	if err != nil || len(decisions) != 1 || decisions[0].DossierID != "d1" {
		t.Fatalf("parseCoordinatorDecisions = (%+v, %v)", decisions, err)
	}
	if _, _, err := parseCoordinatorDecisions(brief, "No decision."); !errors.Is(err, errOutputFormat) {
		t.Fatalf("parseCoordinatorDecisions(prose) = %v, want errOutputFormat", err)
	}
}

// TestMetaRunOutputFormatFollowUp: a meta run whose output does not decode is asked once,
// in the same run, for only the JSON -- resuming its own session when the adapter
// reported one, else starting fresh with the brief -- and fails only if that also does
// not decode.
func TestMetaRunOutputFormatFollowUp(t *testing.T) {
	const finding = `{"findings":[{"category":"over_building","severity":"P2","evidence_refs":["e1"],"recommended_action":"trim","scope":"s"}]}`
	const brief = `{"instructions":"audit"}`
	for _, tc := range []struct {
		name        string
		session     string
		outputs     []string
		wantFailure string
	}{
		{name: "resumes the session", session: "sess-1", outputs: []string{"No drift found, see above.", finding}},
		{name: "fresh start without a session", outputs: []string{"No drift found, see above.", finding}},
		{name: "still invalid fails once", session: "sess-1", outputs: []string{"No drift.", "Still no JSON."},
			wantFailure: "decode auditor output: output did not contain valid JSON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := domain.Run{ID: "run", LeaseEpoch: 2, Role: domain.RunAuditor, Runtime: "fake", DossierID: ptr(domain.ID("d"))}
			client := &m2KernelClient{}
			client.pulls = []kernel.PullLeaseResult{{Leased: true, Run: &run, Brief: brief}}
			var submitted []kernel.SubmitAuditFindingsRequest
			client.submit = func(req any) error {
				submitted = append(submitted, req.(kernel.SubmitAuditFindingsRequest))
				return nil
			}
			calls := 0
			runtime := &fakeRuntime{startHandler: func(_ context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
				out := tc.outputs[min(calls, len(tc.outputs)-1)]
				calls++
				if tc.session != "" {
					if err := emit(plugin.Event{SessionID: tc.session}); err != nil {
						return err
					}
				}
				if err := emit(plugin.Event{Usage: &plugin.Usage{Tokens: ptr(int64(10)), Cost: ptr(0.5), Basis: ptr(domain.BasisMeasured)}}); err != nil {
					return err
				}
				return emit(plugin.Event{Output: out})
			}}
			ag := &agent{client: client, runtimes: map[string]plugin.Runtime{"fake": runtime}, activeLeases: make(map[domain.ID]int64)}
			if worked, err := ag.RunOnce(t.Context()); err != nil || !worked || len(client.receipts) != 1 {
				t.Fatalf("RunOnce = (%v, %v), receipts = %+v", worked, err, client.receipts)
			}
			if calls != 2 {
				t.Fatalf("runtime invocations = %d, want 2 (one follow-up)", calls)
			}
			if tc.session != "" {
				if len(runtime.startReqs) != 1 || len(runtime.resumeReqs) != 1 ||
					runtime.resumeReqs[0].SessionID != tc.session || runtime.resumeReqs[0].Prompt != outputFormatFollowUp {
					t.Fatalf("starts = %+v, resumes = %+v", runtime.startReqs, runtime.resumeReqs)
				}
			} else if len(runtime.startReqs) != 2 || len(runtime.resumeReqs) != 0 ||
				runtime.startReqs[1].Prompt != brief+"\n\n"+outputFormatFollowUp {
				t.Fatalf("starts = %+v, resumes = %+v", runtime.startReqs, runtime.resumeReqs)
			}
			receipt := client.receipts[0]
			if receipt.Cost == nil || *receipt.Cost != 1.0 || receipt.Tokens == nil || *receipt.Tokens != 20 {
				t.Fatalf("receipt usage = cost %v tokens %v, want both invocations summed", receipt.Cost, receipt.Tokens)
			}
			if tc.wantFailure != "" {
				if receipt.Outcome != domain.RunFailed || receipt.ErrorClass != string(plugin.ErrorFailure) ||
					!strings.HasPrefix(receipt.ErrorMessage, tc.wantFailure) || len(submitted) != 0 {
					t.Fatalf("receipt = %+v, submitted = %+v, want failure %q", receipt, submitted, tc.wantFailure)
				}
				return
			}
			if receipt.Outcome != domain.RunSucceeded || len(submitted) != 1 || len(submitted[0].Findings) != 1 ||
				submitted[0].Findings[0].DossierID != "d" {
				t.Fatalf("receipt = %+v, submitted = %+v", receipt, submitted)
			}
		})
	}
}
