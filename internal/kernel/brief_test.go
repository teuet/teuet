package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/teuet/teuet/docs"
	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/store"
)

// A dossier that returns to a worker only because its merge failed against a moved main --
// no human reject, no failing acceptance check -- is a mechanical rebase, not a fresh attempt:
// the brief must say so up front, and the enqueued run must ask for the lowest effort its
// runtime declares (dossier goal: cut worker token burn on mechanical merge-conflict rework).
func TestMergeConflictReworkBriefIsRebaseOnlyAtLowEffort(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	var reqs []dispatch.EnqueueRequest
	plain := *ff.dispatch
	ff.dispatch.enqueueFn = func(ctx context.Context, tx store.Tx, req dispatch.EnqueueRequest) (dispatch.EnqueueResult, error) {
		reqs = append(reqs, req)
		return plain.Enqueue(ctx, tx, req)
	}

	draft := ff.repoDraft()
	draft.RepoTargets[0].PathsHint = []string{"internal/kernel/board.go"}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)

	// The dossier already carries a delivery that a merge run is now trying, and failing, to land.
	d.State, d.WaitingOn = domain.DossierDelivered, domain.WaitL2
	put(&ff.db.tx.dossiers, d.ID, d)

	base := strings.Repeat("c", 40)
	nonce := string(ff.ids.NewID())
	run := domain.Run{
		ID: ff.ids.NewID(), DossierID: &d.ID, Role: domain.RunMerge, Runtime: "merge", NodeID: ff.node.ID,
		LeaseEpoch: 1, LeaseNonceHash: dispatch.LeaseNonceHash(nonce), RouterStateVer: dispatch.RouterStateVer,
		PolicyPackVer: d.PolicyPackVer, IntentRev: d.Intent.Rev, QueuedAt: ff.clock.at,
	}
	put(&ff.db.tx.runs, run.ID, run)
	opID := domain.Hash(strings.Repeat("a", 64))
	put(&ff.db.tx.sideEffects, opID, domain.SideEffect{
		OpID: opID, DossierID: d.ID, RunID: run.ID, LeaseEpoch: 1, IntentRev: d.Intent.Rev,
		Action: domain.ActionMerge, Target: "refs/heads/main", State: domain.SideEffectRequested,
		RequestedAt: ff.clock.at, UpdatedAt: ff.clock.at, LeaseNonceHash: run.LeaseNonceHash, NodeID: ff.node.ID,
	})

	// A merge run on this delivery hits a rebase conflict it could not resolve: no human
	// rejected anything and no acceptance check failed, so the only reason the dossier is
	// back with a worker is that main moved underneath it.
	unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, RecordSideEffectRequest{
		OpID: opID, RunID: run.ID, LeaseEpoch: 1, LeaseNonce: nonce,
		State: domain.SideEffectFenceRejected, ResultRef: base, Reason: merge.ReasonRebaseConflict,
	}))(t)

	d = ff.dossier(d.ID)
	equal(t, "dossier back with a worker", d.State, domain.DossierRunning)

	var reworkReq *dispatch.EnqueueRequest
	for i := range reqs {
		if reqs[i].Role == domain.RunWorker && reqs[i].Provenance == domain.RunFromRework {
			reworkReq = &reqs[i]
		}
	}
	if reworkReq == nil {
		t.Fatal("no merge-conflict rework worker run was enqueued")
	}
	if !reworkReq.LowestEffort {
		t.Fatal("merge-conflict rework must ask for the lowest effort the runtime declares")
	}
	const want = "Rebase-only rework, not a new attempt."
	if !strings.Contains(reworkReq.BriefOverride, want) {
		t.Fatalf("rework brief %q lacks rebase-only instruction %q", reworkReq.BriefOverride, want)
	}
	// The brief must be short and self-contained so a small model can follow it without
	// re-deriving the change: rebase, resolve keeping both sides' intent, test, commit.
	for _, step := range []string{"Rebase or cherry-pick", "keeping both sides' intent", "Run by name only the tests that cover the lines you resolved", "Commit the result"} {
		if !strings.Contains(reworkReq.BriefOverride, step) {
			t.Fatalf("rework brief %q missing self-contained step %q", reworkReq.BriefOverride, step)
		}
	}
}

func TestCombinedFailureOutputReachesRework(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	objects := unwrap(cas.NewLocal(cas.LocalConfig{Root: t.TempDir()}))(t)
	ff.svc.(*service).cfg.CAS = objects
	artifact := casArtifact(t, objects, domain.ArtifactAcceptanceReceipt, `{"stdout":"last diagnostic line"}`)
	var brief string
	plain := *ff.dispatch
	ff.dispatch.enqueueFn = func(ctx context.Context, tx store.Tx, req dispatch.EnqueueRequest) (dispatch.EnqueueResult, error) {
		if req.Role == domain.RunWorker && req.Provenance == domain.RunFromRework {
			brief = req.BriefOverride
		}
		return plain.Enqueue(ctx, tx, req)
	}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, ff.repoDraft()))(t)
	d.State, d.WaitingOn = domain.DossierDelivered, domain.WaitL2
	put(&ff.db.tx.dossiers, d.ID, d)
	nonce := string(ff.ids.NewID())
	run := domain.Run{ID: ff.ids.NewID(), DossierID: &d.ID, Role: domain.RunMerge, Runtime: "merge", NodeID: ff.node.ID,
		LeaseEpoch: 1, LeaseNonceHash: dispatch.LeaseNonceHash(nonce), RouterStateVer: dispatch.RouterStateVer,
		PolicyPackVer: d.PolicyPackVer, IntentRev: d.Intent.Rev, QueuedAt: ff.clock.at}
	put(&ff.db.tx.runs, run.ID, run)
	op := domain.Hash(strings.Repeat("a", 64))
	put(&ff.db.tx.sideEffects, op, domain.SideEffect{OpID: op, DossierID: d.ID, RunID: run.ID, LeaseEpoch: 1,
		IntentRev: d.Intent.Rev, Action: domain.ActionMerge, Target: "refs/heads/main", State: domain.SideEffectRequested,
		RequestedAt: ff.clock.at, UpdatedAt: ff.clock.at, LeaseNonceHash: run.LeaseNonceHash, NodeID: ff.node.ID})
	tip := strings.Repeat("c", 40)
	reason := "combined_failure tip=" + tip + " suite: exit code 3 after 2s (" + artifact.CASRef + ")"
	req := RecordSideEffectRequest{OpID: op, RunID: run.ID, LeaseEpoch: 1, LeaseNonce: nonce,
		State: domain.SideEffectFenceRejected, ResultRef: tip, Reason: reason, CheckArtifacts: []domain.Artifact{artifact}}
	for range 2 {
		se := unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, req))(t)
		equal(t, "rejection keeps receipt reference", se.Reason, reason)
	}
	for _, want := range []string{"suite: exit code 3 after 2s", artifact.CASRef, "last diagnostic line"} {
		if !strings.Contains(brief, want) {
			t.Fatalf("rework brief lacks %q: %q", want, brief)
		}
	}
	view := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
	equal(t, "receipt linked once", len(view.ArtifactLinks), 1)
	equal(t, "rejection receipt linked to merge run", view.ArtifactLinks[0].ArtifactSHA256, artifact.SHA256)
	equal(t, "linked run", *view.ArtifactLinks[0].RunID, run.ID)
}

// TestL3BriefJSONIncludesJournal covers SPEC §7.8's requirement 1: the JSON brief a hosted L3
// receives as its brief file carries the latest journal, so a rotated session reads its journal
// from the same file it reads its brief from.
func TestL3BriefJSONIncludesJournal(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	unwrap(f.svc.L3JournalSet(ctx, owner, L3JournalRequest{Owner: owner.ID, ExpectedVersion: ptr(0), Content: "status: alice's rotation notes", Ready: true}))(t)

	data, err := json.Marshal(unwrap(f.svc.L3Brief(ctx, owner, owner.ID))(t))
	if err != nil {
		t.Fatalf("marshal brief: %v", err)
	}
	var wire struct {
		Guidance string `json:"guidance"`
		Journal  *struct {
			Version int    `json:"version"`
			Ready   bool   `json:"ready"`
			Author  string `json:"author"`
			At      string `json:"at"`
			Body    string `json:"body"`
		} `json:"journal"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		t.Fatalf("unmarshal brief: %v", err)
	}
	if wire.Guidance != docs.L3Guidance {
		t.Fatalf("JSON brief guidance differs from docs/L3.md")
	}
	if wire.Journal == nil {
		t.Fatalf("JSON brief has no journal section: %s", data)
	}
	equal(t, "journal version", wire.Journal.Version, 1)
	equal(t, "journal ready", wire.Journal.Ready, true)
	equal(t, "journal author", wire.Journal.Author, string(owner.ID))
	equal(t, "journal body", wire.Journal.Body, "status: alice's rotation notes")
	if wire.Journal.At == "" {
		t.Fatal("journal at is empty")
	}
}

// TestL3BriefJSONWithin10KBLiveShape covers SPEC §7.8's requirement 2: on a ledger shaped like
// the live one (many objectives and Key Results, many dossiers under one Key Result, a long
// open-finding list, and a journal), the JSON brief stays within 10 KB and still carries the
// journal. Key Results carry counts, not dossier id lists; findings carry count plus top five.
func TestL3BriefJSONWithin10KBLiveShape(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	for i := 0; i < l3BriefTopLimit+2; i++ {
		o := unwrap(f.svc.CreateObjective(ctx, owner, fmt.Sprintf("Objective %d: ship the rotation ritual", i), 1))(t)
		for j := 0; j < 3; j++ {
			unwrap(f.svc.CreateKeyResult(ctx, owner, o.ID, fmt.Sprintf("Key result %d.%d: brief stays small", i, j)))(t)
		}
	}
	dossiers := make([]domain.Dossier, 40)
	for i := range dossiers {
		dossiers[i] = f.create()
	}
	for i := 0; i < 30; i++ {
		id := domain.ID(fmt.Sprintf("f-%02d", i))
		f.db.tx.findings = append(f.db.tx.findings, domain.AuditFinding{
			ID: id, DossierID: dossiers[i].ID, Category: domain.AuditOverBuilding, Severity: domain.SeverityP0,
			EvidenceRefs: []string{strings.Repeat("evidence/ref/", 20)}, EvidenceHash: domain.SHA256Hex([]byte(id)),
			DedupeKey: string(id), RecommendedAction: strings.Repeat("Trim the scope of this dossier. ", 10),
			Scope: "scope", ShardKey: "shard", PolicyPackVer: "p", State: domain.FindingOpen, Addressee: owner.ID,
			CreatedAt: f.clock.Now(),
		})
	}
	unwrap(f.svc.L3JournalSet(ctx, owner, L3JournalRequest{Owner: owner.ID, ExpectedVersion: ptr(0), Content: strings.Repeat("状态、待办、决策和教训。", 300), Ready: true}))(t)

	brief := unwrap(f.svc.L3Brief(ctx, owner, owner.ID))(t)
	data, err := json.Marshal(brief)
	if err != nil {
		t.Fatalf("marshal brief: %v", err)
	}
	if len(data) > l3BriefRenderedCap {
		t.Fatalf("JSON brief = %d bytes, want at most %d", len(data), l3BriefRenderedCap)
	}
	var wire struct {
		Journal *struct {
			Body string `json:"body"`
		} `json:"journal"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		t.Fatalf("unmarshal brief: %v", err)
	}
	if wire.Journal == nil || wire.Journal.Body == "" {
		t.Fatal("capped brief dropped the journal; the journal must survive the size cap")
	}
	if strings.Contains(string(data), `"dossier_ids"`) {
		t.Fatal("brief carries dossier_ids lists; Key Results must carry counts only")
	}
	if n := len(brief.Waiting); n == 0 || n > l3BriefTopLimit || !brief.Totals.Waiting.HasMore {
		t.Errorf("brief lists %d findings, want the first of them up to %d and that there are more", n, l3BriefTopLimit)
	}
	equal(t, "open findings total", brief.Totals.Waiting.Total, 30)
	equal(t, "objectives total (fixture holds one more)", brief.Totals.Objectives.Total, l3BriefTopLimit+3)
}
