package nodeagent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

func TestCoordinatorPromptListsFailureClasses(t *testing.T) {
	const values = "intent_unclear wrong_approach capability verification_defect dependency environment quota other"
	if !strings.Contains(coordinatorPrompt, values) {
		t.Fatalf("prompt lacks allowed failure classes: %s", coordinatorPrompt)
	}
}

func TestCoordinatorPromptKeepsFindings(t *testing.T) {
	for _, want := range []string{
		"keep every review finding that still needs to be fixed in the brief, with its file and line",
		"State the findings directly in the brief. Do not send the worker to look them up.",
	} {
		if !strings.Contains(coordinatorPrompt, want) {
			t.Errorf("coordinator prompt missing %q", want)
		}
	}
}

func TestCoordinatorUnknownFailureClassBecomesOther(t *testing.T) {
	client := &fakeKernelClient{}
	a := &agent{client: client}
	var receipt kernel.RunReceipt
	const brief = `{"Triggered":[{"Dossier":{"ID":"alice","Rev":8}}]}`
	const output = `[{"dossier_id":"alice","base_rev":8,"decision":"patch","failure_class":"review_block"}]`
	a.finishCoordinatorRun(t.Context(), domain.Run{}, brief, output, &receipt)
	if len(client.decisions) != 1 || client.decisions[0].Decision.FailureClass != domain.FailureOther || receipt.ErrorMessage != "" {
		t.Fatalf("decisions = %+v, error = %q", client.decisions, receipt.ErrorMessage)
	}
}

func TestCoordinatorRejectsInvalidDecisionFields(t *testing.T) {
	const brief = `{"Triggered":[{"Dossier":{"ID":"alice","Rev":8}}]}`
	for _, tc := range []struct {
		id       string
		rev      int
		decision string
		want     string
	}{
		{"alice", 8, "invented", `decision "invented"`},
		{"bob", 8, "patch", `dossier_id "bob"`},
		{"alice", 7, "patch", "base_rev 7"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			client := &fakeKernelClient{}
			a := &agent{client: client}
			var receipt kernel.RunReceipt
			output := fmt.Sprintf(`[{"dossier_id":%q,"base_rev":%d,"decision":%q}]`, tc.id, tc.rev, tc.decision)
			a.finishCoordinatorRun(t.Context(), domain.Run{}, brief, output, &receipt)
			if len(client.decisions) != 0 || receipt.Outcome != domain.RunFailed || !strings.Contains(receipt.ErrorMessage, tc.want) {
				t.Fatalf("decisions = %+v, outcome = %q, error = %q", client.decisions, receipt.Outcome, receipt.ErrorMessage)
			}
		})
	}
}

func TestCoordinatorPromptIncludesPlainSpaceContextUnder3KB(t *testing.T) {
	// Build a space context page close to 3 KB with angle brackets, quotes, several entries, and Chinese text.
	page := domain.KnownPage{
		Version: 4,
		Entries: []domain.KnownEntry{
			{
				ID: "k1", Text: `Keep <billing> "v1" frozen <a & b> until cut`,
				Source: domain.KnownSourcePerson, Whose: "alice", Date: "2026-12-23",
				SourceMsgID: "msg-1", Quote: `Keep <billing> "v1" frozen`,
			},
			{
				ID: "k2", Text: `发布冻结期间禁止修改数据库结构 <schema> "strict"`,
				Source: domain.KnownSourcePerson, Whose: "bob", Date: "2026-12-23",
			},
			{
				ID: "k3", Text: strings.Repeat(`<"限">`, 180) + strings.Repeat("禁", 350),
				Source: domain.KnownSourcePerson, Whose: "alice", Date: "2026-12-23",
			},
		},
		MaxBytes: domain.KnownMaxBytes,
	}
	rendered := domain.RenderKnown(page)
	if len(rendered) < 2500 || len(rendered) > domain.KnownMaxBytes {
		t.Fatalf("rendered known size = %d, want in [2500, %d]", len(rendered), domain.KnownMaxBytes)
	}
	// Confirm that JSON-escaping this page would have exceeded 3 KB.
	if encoded, _ := json.Marshal(rendered); len(encoded) <= domain.KnownMaxBytes {
		t.Fatalf("expected JSON-encoded known page (%d bytes) to exceed %d bytes", len(encoded), domain.KnownMaxBytes)
	}

	packRaw, err := json.Marshal(coord.ContextPack{ShardKey: "repo:r1", ShardEpoch: 1})
	if err != nil {
		t.Fatal(err)
	}
	packJSON := string(packRaw)
	if strings.Contains(packJSON, "Space context") || strings.Contains(packJSON, rendered) {
		t.Fatalf("pack unexpectedly contains space context: %s", packJSON)
	}

	rt := &fakeRuntime{
		probeResp: plugin.ProbeResponse{OK: true},
		startHandler: func(_ context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
			_ = emit(plugin.Event{Output: "[]"})
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		},
	}
	host := &fakeHost{
		runtimes:   map[string]*fakeRuntime{"cmd": rt},
		qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
	}
	run := domain.Run{
		ID: "run-l2-known", Role: domain.RunCoordinator, ShardKey: "repo:r1",
		Runtime: "fake", PoolID: "pool-1", LeaseEpoch: 1, KnownVersion: 4,
	}
	client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
		Leased: true, Run: &run, Brief: packJSON, SpaceContext: rendered,
	}}}
	ag := New(Config{
		NodeID: "node-1", CASRoot: t.TempDir(),
		Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-1"}},
	}, client, host, &fakeKeystore{}, NewGitWorktreeManager(t.TempDir()), nil, nil, fixedClock{baseTime})

	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatal(err)
	}
	worked, err := ag.RunOnce(t.Context())
	if !worked || err != nil {
		t.Fatalf("RunOnce = (%v, %v)", worked, err)
	}
	if len(rt.startReqs) != 1 {
		t.Fatalf("expected 1 runtime start, got %d", len(rt.startReqs))
	}
	gotPrompt := rt.startReqs[0].Prompt
	if strings.Count(gotPrompt, rendered) != 1 {
		t.Fatalf("expected RenderKnown text verbatim once in L2 prompt, got count=%d", strings.Count(gotPrompt, rendered))
	}
	wantPrompt := coordinatorPrompt + rendered + "\n" + packJSON
	if gotPrompt != wantPrompt {
		t.Fatalf("L2 prompt mismatch:\ngot prefix=%q\nwant prefix=%q", gotPrompt[:min(len(gotPrompt), 200)], wantPrompt[:min(len(wantPrompt), 200)])
	}
}
