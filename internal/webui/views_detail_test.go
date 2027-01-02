package webui_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

const strictCSP = "default-src 'self'; style-src 'self'; script-src 'self'"

// detailFixture fakes L0 for the item detail panel: one board with four items, their dossier views, and the write
// routes, recording every write with its arrival time. A page that mounts the real lib modules is served beside it.
type detailFixture struct {
	mu            sync.Mutex
	kind          string // principal kind served by /auth/me
	member        string
	mode          string        // write answer: ok | refuse | hang
	hold          chan struct{} // while non-nil, dossier views wait for it to close
	holdWrite     chan struct{} // while non-nil, write responses wait for it to close
	posts         []detailPost
	gets          map[string]int
	auditOverride []map[string]any
	asksOverride  []any
	rev           int
	deliverySHA   string
	steerText     string
	lateNote      string
	retainedFrom  string
}

type detailPost struct {
	Path string
	Body map[string]any
}

func (f *detailFixture) postsNow() []detailPost {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]detailPost(nil), f.posts...)
}

func (f *detailFixture) set(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func (f *detailFixture) count(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gets[path]
}

const (
	hashA    = "ab12cd34ef56ab12cd34ef56ab12cd34ef56ab12cd34ef56ab12cd34ef56ab12" // 64 hex: must never reach the panel text
	longID   = "id-ZRPSISP5X5ZB3YFXMFSHJGIZC5"
	findingA = "id-FINDINGAAAAAAAAAAAAAAAAAA"
)

func step(stage, status string, attempts int) map[string]any {
	s := map[string]any{"stage": stage, "status": status, "attempts": attempts}
	if stage == "work" {
		s["worker"] = map[string]any{"node_id": "id-NODEXXXXXXXXXXXXXXXX4PMQ", "runtime": "claude", "model": "sonnet", "role": "worker"}
	}
	return s
}

func cellOf(id, handle, title, state, stage, status string, human bool, pipeline ...map[string]any) map[string]any {
	kind := "waiting"
	switch {
	case state == "confirmed":
		kind = "landed"
	case state == "cancelled":
		kind = "cancelled"
	case state == "parked":
		kind = "parked"
	case human:
		kind = "needs"
	case status == "running":
		kind = "running"
	case status == "failed":
		kind = "failed"
	}
	return map[string]any{"dossier_id": id, "handle": handle, "label": handle, "title": title, "goal": title + " in full.", "state": state, "waiting_on": "none", "needs_human": human,
		"pipeline": pipeline, "headline": map[string]any{"stage": stage, "status": status, "kind": kind, "working": status == "running", "since": time.Now().Add(-11 * time.Minute).UTC().Format(time.RFC3339), "waiting_on": "none", "blocked_by": []string{}}}
}

// historyRows builds n synthetic audit rows for a dossier, oldest first (store cursor order —
// goal item 2: "listing the dossier's audit events in order"); the last row carries one small
// field change so the before→after rendering has something to show.
func historyRows(dossierID string, n int) []map[string]any {
	base := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	rows := make([]map[string]any, n)
	for i := 0; i < n; i++ {
		rows[i] = map[string]any{
			"event_id": fmt.Sprintf("hev-%d", i), "kind": "dossier_delivered", "entity_kind": "dossier",
			"entity_id": dossierID, "dossier_id": dossierID, "actor": map[string]any{"id": "alice", "kind": "human"},
			"at": base.Add(time.Duration(i) * time.Hour).Format(time.RFC3339), "detail": map[string]any{},
		}
	}
	rows[n-1]["detail"] = map[string]any{"changes": []map[string]any{{"field": "state", "before": "running", "after": "delivered"}}}
	return rows
}

func (f *detailFixture) board() map[string]any {
	delivered := []map[string]any{step("work", "passed", 2), step("verify", "passed", 1), step("review", "skipped", 0), step("audit", "flagged", 1), step("merge", "passed", 1), step("confirm", "waiting_human", 0)}
	landed := []map[string]any{step("work", "passed", 1), step("verify", "passed", 1), step("review", "passed", 1), step("audit", "passed", 1), step("merge", "passed", 1), step("confirm", "passed", 1)}
	auditedClean := []map[string]any{step("work", "passed", 1), step("verify", "passed", 1), step("review", "passed", 1), step("audit", "passed", 1), step("merge", "passed", 1), step("confirm", "waiting_human", 0)}
	// running (goal item 3, honest-stages test): Build passed with its one worker run, every later stage not
	// reached yet.
	running := []map[string]any{step("work", "passed", 1), step("verify", "pending", 0), step("review", "pending", 0), step("audit", "pending", 0), step("merge", "pending", 0), step("confirm", "pending", 0)}
	// auditFailed: the auditor's own run crashed (not "ran clean raising nothing" — a different stage, a
	// different bug, same theme: a stage must state what actually happened).
	auditFailed := []map[string]any{step("work", "passed", 1), step("verify", "passed", 1), step("review", "passed", 1), step("audit", "failed", 1), step("merge", "pending", 0), step("confirm", "pending", 0)}
	// confirmNoVerdict: the dossier is confirmed (landed) but recorded no human verdict at all.
	confirmNoVerdict := []map[string]any{step("work", "passed", 1), step("verify", "passed", 1), step("review", "passed", 1), step("audit", "passed", 1), step("merge", "passed", 1), step("confirm", "passed", 1)}
	// retry: two worker runs on this dossier (goal item 4: the ×2 badge, the "N runs" summary and the stage
	// duration must all read the same pipeline-step-computed count and run).
	retry := []map[string]any{step("work", "passed", 2), step("verify", "pending", 0), step("review", "pending", 0), step("audit", "pending", 0), step("merge", "pending", 0), step("confirm", "pending", 0)}
	rows := []any{
		cellOf("d-w8", "O4.KR2.W8", "Board: everything expanded by default", "delivered", "confirm", "waiting_human", true, delivered...),
		cellOf("d-w9", "O4.KR2.W9", "Landed item with a human verdict", "confirmed", "confirm", "passed", false, landed...),
		cellOf("d-w10", "O4.KR2.W10", "Irreversible item", "delivered", "confirm", "waiting_human", true, delivered...),
		cellOf("d-w11", "O4.KR2.W11", "Second reversible item", "delivered", "confirm", "waiting_human", true, delivered...),
		cellOf("d-w12", "O4.KR2.W12", "Item with many verify artifacts", "delivered", "confirm", "waiting_human", true, delivered...),
		cellOf("d-w54", "O3.KR4.W54", "Audit ran clean but showed nothing", "delivered", "confirm", "waiting_human", true, auditedClean...),
		cellOf("d-running", "O3.KR9.W60", "Running item, stages ahead not reached yet", "running", "work", "passed", false, running...),
		cellOf("d-auditfail", "O3.KR9.W61", "Audit run crashed", "running", "audit", "failed", false, auditFailed...),
		cellOf("d-confirmnoverdict", "O3.KR9.W62", "Confirmed with no verdict on record", "confirmed", "confirm", "passed", false, confirmNoVerdict...),
		cellOf("d-retry", "O3.KR9.W63", "Worker retried once", "running", "work", "passed", false, retry...),
		cellOf("d-mergefix", "O3.KR9.W64", "Merge retried after a fence rejection", "delivered", "confirm", "waiting_human", true,
			step("work", "passed", 1), step("verify", "passed", 1), step("review", "passed", 1), step("audit", "passed", 1), step("merge", "passed", 1), step("confirm", "waiting_human", 0)),
		cellOf("d-receipt", "O3.KR9.W65", "Verify artifact names its check", "delivered", "confirm", "waiting_human", true,
			step("work", "passed", 1), step("verify", "passed", 1), step("review", "passed", 1), step("audit", "passed", 1), step("merge", "passed", 1), step("confirm", "waiting_human", 0)),
		cellOf("d-bob", "O4.KR2.W13", "Bob's delivered item", "delivered", "confirm", "waiting_human", true, delivered...),
		cellOf("d-workreq", "O4.KR2.W14", "Work request from Bob", "running", "work", "passed", true, running...),
	}
	for _, r := range rows {
		cell := r.(map[string]any)
		if cell["needs_human"] == true {
			who := "alice"
			if cell["dossier_id"] == "d-bob" {
				who = "bob"
			}
			cell["headline"].(map[string]any)["waiting_for"] = who
		}
	}
	return map[string]any{"contract_version": 1, "lanes": []any{map[string]any{
		"objective": map[string]any{"id": "o4", "title": "O4"},
		"key_results": []any{
			map[string]any{
				"progress": map[string]any{"owner": "alice", "key_result": map[string]any{"id": "kr-alice", "handle": "O4.KR2", "title": "KR2", "owner": "alice"}},
				"rows":     rows,
			},
			map[string]any{
				"progress": map[string]any{"owner": "bob", "key_result": map[string]any{"id": "kr-bob", "handle": "O4.KR3", "title": "Bob's KR", "owner": "bob"}},
				"rows":     []any{},
			},
		},
	}}}
}

// stageArtifact builds one domain.Artifact (as the webui's JSON contract renders it) for the
// stage-artifacts fixtures below.
func stageArtifact(sha, typ string, size int64) map[string]any {
	return map[string]any{"sha256": sha, "type": typ, "size": size, "secret_scan": "clean"}
}

const longCheckID = "check-with-a-very-long-name-that-cannot-fit-the-row-of-a-narrow-panel"

// viewArtifacts is the item with many verify artifacts (goal item 1): a verify run with 8 CAS artifacts, past the
// collapse-at-5 threshold, one of them a commit that opens as the commit of the item and one a
// non-text type that must offer a download instead of opening in the viewer.
func (f *detailFixture) viewArtifacts(id string) map[string]any {
	artifacts := []any{}
	links := []any{}
	stageArts := []any{}
	for i := 0; i < 6; i++ {
		sha := fmt.Sprintf("art-%d", i)
		artifacts = append(artifacts, stageArtifact(sha, "log", int64(100+i)))
		links = append(links, map[string]any{"artifact_sha256": sha, "dossier_id": id, "intent_rev": 1, "run_id": "run-verify-1", "linked_at": "2026-12-15T07:10:00Z"})
	}
	artifacts = append(artifacts, stageArtifact("art-6", "commit", 42), stageArtifact("art-7", "review", 9))
	for _, sha := range []string{"art-6", "art-7"} {
		links = append(links, map[string]any{"artifact_sha256": sha, "dossier_id": id, "intent_rev": 1, "run_id": "run-verify-1", "linked_at": "2026-12-15T07:10:00Z"})
	}
	// A second run holds a receipt of a check with a long name whose content was redacted, and a log without a scan result.
	receipt, unscanned := stageArtifact("art-8", "acceptance_receipt", 2048), stageArtifact("art-9", "log", 1536)
	receipt["secret_scan"], unscanned["secret_scan"] = "redacted", ""
	second := []any{receipt, unscanned}
	stageArts = append(stageArts,
		map[string]any{"stage": "verify", "run_id": "run-verify-1", "role": "verifier", "attempt": 1, "at": "2026-12-15T07:05:00Z", "artifacts": artifacts},
		map[string]any{"stage": "verify", "run_id": "run-verify-2", "role": "verifier", "attempt": 2, "at": "2026-12-15T08:05:00Z", "artifacts": second})
	artifacts = append(slices.Clone(artifacts), second...)
	return map[string]any{"contract_version": 1, "as_of": time.Now().UTC().Format(time.RFC3339),
		"dossier": map[string]any{"id": id, "handle": "x", "state": "delivered", "waiting_on": "human", "rev": 1,
			"intent": map[string]any{"goal": "Carry many verify artifacts.", "acceptance": []any{}}},
		"risk":           map[string]any{"class": "code_config", "why": "recorded by L0", "requires": "probe"},
		"intent_history": []any{map[string]any{"event_id": "ev1"}}, "attempts": []any{}, "moves": []any{},
		"runs":            []any{map[string]any{"id": "run-verify-1", "role": "verifier", "model": "sonnet", "node_id": "id-NODEXXXXXXXXXXXXXXXX4PMQ", "outcome": "succeeded", "queued_at": "2026-12-15T07:00:00Z", "ended_at": "2026-12-15T07:05:00Z"}},
		"artifacts":       artifacts,
		"artifact_links":  links,
		"stage_artifacts": stageArts,
		"probe_results":   []any{map[string]any{"id": "probe-long", "check_id": longCheckID, "result": "pass", "evidence_sha256": "art-8"}}, "verdicts": []any{}, "asks": []any{}, "conflicts": []any{}, "side_effects": []any{},
		"decisions": []any{}, "findings": []any{}, "cost": map[string]any{"value": 0.1},
		"evidence": map[string]any{"event_ids": []string{"ev1"}, "artifact_hashes": []string{}}}
}

// viewAuditClean is the audit-ran-clean item (goal item 3): the auditor ran and succeeded but raised no
// findings. The bug it reproduces: the audit stage body showed nothing at all.
func (f *detailFixture) viewAuditClean(id string) map[string]any {
	report := stageArtifact("art-audit-report", "log", 321)
	return map[string]any{"contract_version": 1, "as_of": time.Now().UTC().Format(time.RFC3339),
		"dossier": map[string]any{"id": id, "handle": "x", "state": "delivered", "waiting_on": "human", "rev": 1,
			"intent": map[string]any{"goal": "Audit a clean change.", "acceptance": []any{}}},
		"risk":           map[string]any{"class": "code_config", "why": "recorded by L0", "requires": "probe"},
		"intent_history": []any{map[string]any{"event_id": "ev1"}}, "attempts": []any{}, "moves": []any{},
		"runs":            []any{map[string]any{"id": "run-audit-1", "role": "auditor", "model": "opus", "node_id": "id-NODEXXXXXXXXXXXXXXXX4PMQ", "outcome": "succeeded", "queued_at": "2026-12-15T09:00:00Z", "ended_at": "2026-12-15T09:12:00Z"}},
		"artifacts":       []any{report},
		"artifact_links":  []any{map[string]any{"artifact_sha256": "art-audit-report", "dossier_id": id, "intent_rev": 1, "run_id": "run-audit-1", "linked_at": "2026-12-15T09:12:00Z"}},
		"stage_artifacts": []any{map[string]any{"stage": "audit", "run_id": "run-audit-1", "artifacts": []any{report}}},
		"probe_results":   []any{}, "verdicts": []any{}, "asks": []any{}, "conflicts": []any{}, "side_effects": []any{},
		"decisions": []any{}, "findings": []any{}, "cost": map[string]any{"value": 0.2},
		"evidence": map[string]any{"event_ids": []string{"ev1"}, "artifact_hashes": []string{"art-audit-report"}}}
}

// viewRunning is a running item (goal item 3): one worker run, Build passed, every later stage pending — the
// pipeline must say so ("not reached"), never invent a result for a stage that has not run yet. Exactly one
// worker run and no delivery also exercises the "1 run" singular (goal item 5), not "1 runs".
func (f *detailFixture) viewRunning(id string) map[string]any {
	return map[string]any{"contract_version": 1, "as_of": time.Now().UTC().Format(time.RFC3339),
		"dossier": map[string]any{"id": id, "handle": "x", "state": "running", "waiting_on": "none", "rev": 1,
			"intent": map[string]any{"goal": "Run the full pipeline.", "acceptance": []any{}}},
		"risk":           map[string]any{"class": "code_config", "why": "recorded by L0", "requires": "probe"},
		"intent_history": []any{map[string]any{"event_id": "ev1"}}, "attempts": []any{}, "moves": []any{},
		"runs":      []any{map[string]any{"id": "run-w60", "role": "worker", "model": "sonnet", "node_id": "id-NODEXXXXXXXXXXXXXXXX4PMQ", "outcome": "succeeded", "queued_at": "2026-12-15T07:00:00Z", "ended_at": "2026-12-15T07:05:00Z"}},
		"artifacts": []any{}, "artifact_links": []any{}, "probe_results": []any{}, "verdicts": []any{}, "asks": []any{}, "conflicts": []any{}, "side_effects": []any{},
		"decisions": []any{}, "findings": []any{}, "cost": map[string]any{"value": 0.05},
		"evidence": map[string]any{"event_ids": []string{"ev1"}, "artifact_hashes": []string{}}}
}

// viewAuditFailed: the auditor's own run crashed. The AUDIT stage must say so, never "no findings" (goal item
// 3 — a different stage than viewAuditClean, the same theme: state what actually happened).
func (f *detailFixture) viewAuditFailed(id string) map[string]any {
	return map[string]any{"contract_version": 1, "as_of": time.Now().UTC().Format(time.RFC3339),
		"dossier": map[string]any{"id": id, "handle": "x", "state": "running", "waiting_on": "none", "rev": 1,
			"intent": map[string]any{"goal": "Audit a change.", "acceptance": []any{}}},
		"risk":           map[string]any{"class": "code_config", "why": "recorded by L0", "requires": "probe"},
		"intent_history": []any{map[string]any{"event_id": "ev1"}}, "attempts": []any{}, "moves": []any{},
		"runs":      []any{map[string]any{"id": "run-audit-fail", "role": "auditor", "model": "opus", "node_id": "id-NODEXXXXXXXXXXXXXXXX4PMQ", "outcome": "failed", "error_message": "panic: nil pointer dereference", "queued_at": "2026-12-15T09:00:00Z", "ended_at": "2026-12-15T09:02:00Z"}},
		"artifacts": []any{}, "artifact_links": []any{}, "probe_results": []any{}, "verdicts": []any{}, "asks": []any{}, "conflicts": []any{}, "side_effects": []any{},
		"decisions": []any{}, "findings": []any{}, "cost": map[string]any{"value": 0.05},
		"evidence": map[string]any{"event_ids": []string{"ev1"}, "artifact_hashes": []string{}}}
}

// viewConfirmNoVerdict: a dossier the kernel confirmed (landed) with no human verdict ever recorded. CONFIRM
// must not read as "landed" above a body that flatly says nothing was recorded (goal item 3).
func (f *detailFixture) viewConfirmNoVerdict(id string) map[string]any {
	return map[string]any{"contract_version": 1, "as_of": time.Now().UTC().Format(time.RFC3339),
		"dossier": map[string]any{"id": id, "handle": "x", "state": "confirmed", "waiting_on": "none", "rev": 1,
			"intent":   map[string]any{"goal": "Land without a recorded verdict.", "acceptance": []any{}},
			"delivery": map[string]any{"artifact_sha256": hashA, "intent_rev": 1, "delivered_at": "2026-12-15T08:00:00Z"}},
		"risk":           map[string]any{"class": "code_config", "why": "recorded by L0", "requires": "probe"},
		"intent_history": []any{map[string]any{"event_id": "ev1"}}, "attempts": []any{}, "moves": []any{},
		"runs":      []any{map[string]any{"id": "run-cnv", "role": "worker", "model": "sonnet", "node_id": "id-NODEXXXXXXXXXXXXXXXX4PMQ", "outcome": "succeeded", "queued_at": "2026-12-15T07:00:00Z", "ended_at": "2026-12-15T07:05:00Z"}},
		"artifacts": []any{map[string]any{"sha256": hashA, "type": "diff", "size": 12}}, "artifact_links": []any{}, "probe_results": []any{}, "verdicts": []any{}, "asks": []any{}, "conflicts": []any{}, "side_effects": []any{},
		"decisions": []any{}, "findings": []any{}, "cost": map[string]any{"value": 0.05},
		"evidence": map[string]any{"event_ids": []string{"ev1"}, "artifact_hashes": []string{}}}
}

// viewRetry: two worker runs (one failed, one that then succeeded) on the same dossier (goal item 4): the ×2
// retry badge and the Build stage's "N runs" summary must read the same L0-computed count.
func (f *detailFixture) viewRetry(id string) map[string]any {
	return map[string]any{"contract_version": 1, "as_of": time.Now().UTC().Format(time.RFC3339),
		"dossier": map[string]any{"id": id, "handle": "x", "state": "running", "waiting_on": "none", "rev": 2,
			"intent": map[string]any{"goal": "Retry once after a rework.", "acceptance": []any{}}},
		"risk":           map[string]any{"class": "code_config", "why": "recorded by L0", "requires": "probe"},
		"intent_history": []any{map[string]any{"event_id": "ev1"}},
		"attempts":       []any{map[string]any{"attempt_no": 1, "artifact_hashes": []string{}}, map[string]any{"attempt_no": 2, "artifact_hashes": []string{}}}, "moves": []any{},
		"runs": []any{
			map[string]any{"id": "run-r1", "role": "worker", "model": "sonnet", "node_id": "id-NODEXXXXXXXXXXXXXXXX4PMQ", "outcome": "failed", "queued_at": "2026-12-15T06:00:00Z", "ended_at": "2026-12-15T06:20:00Z"},
			map[string]any{"id": "run-r2", "role": "worker", "model": "sonnet", "node_id": "id-NODEXXXXXXXXXXXXXXXX4PMQ", "outcome": "succeeded", "queued_at": "2026-12-15T07:00:00Z", "ended_at": "2026-12-15T07:03:00Z"},
		},
		"artifacts": []any{}, "artifact_links": []any{}, "probe_results": []any{}, "verdicts": []any{}, "asks": []any{}, "conflicts": []any{}, "side_effects": []any{},
		"decisions": []any{}, "findings": []any{}, "cost": map[string]any{"value": 0.08},
		"evidence": map[string]any{"event_ids": []string{"ev1"}, "artifact_hashes": []string{}}}
}

// viewMergeFix: the merge was first rejected by the fence, then retried and committed. The array order
// deliberately puts the committed side effect before the rejected one, so a summary that naively takes
// `list[length-1]` would name the rejected attempt — the exact L3-reported bug this proves fixed.
const mergeFailureSHA = "e38c4a0f9d16b725e38c4a0f9d16b725e38c4a0f9d16b725e38c4a0f9d16b725"

func (f *detailFixture) viewMergeFix(id string) map[string]any {
	committed := map[string]any{"op_id": "op-1", "action": "merge", "target": "refs/heads/main", "state": "committed", "updated_at": "2026-12-15T08:00:00Z"}
	if f.mode == "already_present" {
		committed["reason"] = domain.SideEffectAlreadyPresent
	} else {
		committed["result_ref"] = "4e17df5aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	}
	return map[string]any{"contract_version": 1, "as_of": time.Now().UTC().Format(time.RFC3339),
		"dossier": map[string]any{"id": id, "handle": "x", "state": "delivered", "waiting_on": "human", "rev": 1,
			"intent":   map[string]any{"goal": "Retry a merge after a fence rejection.", "acceptance": []any{}},
			"delivery": map[string]any{"artifact_sha256": hashA, "intent_rev": 1, "delivered_at": "2026-12-15T08:00:00Z"}},
		"risk":           map[string]any{"class": "code_config", "why": "recorded by L0", "requires": "probe"},
		"intent_history": []any{map[string]any{"event_id": "ev1"}}, "attempts": []any{}, "moves": []any{},
		"runs": []any{}, "artifacts": []any{stageArtifact(mergeFailureSHA, "acceptance_receipt", 100)}, "artifact_links": []any{},
		"probe_results": []any{}, "verdicts": []any{}, "asks": []any{}, "conflicts": []any{},
		"side_effects": []any{
			committed,
			map[string]any{"op_id": "op-2", "action": "merge", "target": "refs/heads/main", "state": "fence_rejected", "reason": "Combined merge check failed suite: exit code 3 after 2s (cas:sha256:" + mergeFailureSHA + ")", "updated_at": "2026-12-15T07:30:00Z"},
		},
		"decisions": []any{map[string]any{"event_id": "ev3", "decision": map[string]any{"disposition": map[string]any{"kind": "Proceed", "reason": "within the envelope"}}}},
		"findings":  []any{}, "cost": map[string]any{"value": 0.1},
		"evidence": map[string]any{"event_ids": []string{"ev1"}, "artifact_hashes": []string{}}}
}

// viewReceiptCheck: a verify-stage acceptance_receipt artifact whose evidence the probe results tie to check
// "t1" (L3 note: the receipt must name which check it is for, not just its type and size).
func (f *detailFixture) viewReceiptCheck(id string) map[string]any {
	report := stageArtifact("art-receipt-t1", "acceptance_receipt", 708)
	return map[string]any{"contract_version": 1, "as_of": time.Now().UTC().Format(time.RFC3339),
		"dossier": map[string]any{"id": id, "handle": "x", "state": "delivered", "waiting_on": "human", "rev": 1,
			"intent": map[string]any{"goal": "Name the receipt's own check.", "acceptance": []any{map[string]any{"id": "t1", "kind": "probe", "spec": "go test ./internal/webui -run TestFoo", "required": true}}}},
		"risk":           map[string]any{"class": "code_config", "why": "recorded by L0", "requires": "probe"},
		"intent_history": []any{map[string]any{"event_id": "ev1"}}, "attempts": []any{}, "moves": []any{},
		"runs":            []any{map[string]any{"id": "run-verify-t1", "role": "verifier", "model": "sonnet", "node_id": "id-NODEXXXXXXXXXXXXXXXX4PMQ", "outcome": "succeeded", "queued_at": "2026-12-15T07:00:00Z", "ended_at": "2026-12-15T07:05:00Z"}},
		"artifacts":       []any{report},
		"artifact_links":  []any{map[string]any{"artifact_sha256": "art-receipt-t1", "dossier_id": id, "intent_rev": 1, "run_id": "run-verify-t1", "linked_at": "2026-12-15T07:05:00Z"}},
		"stage_artifacts": []any{map[string]any{"stage": "verify", "run_id": "run-verify-t1", "artifacts": []any{report}}},
		"probe_results":   []any{map[string]any{"id": "pr-t1", "check_id": "t1", "result": "pass", "delivery_sha256": hashA, "intent_rev": 1, "evidence_sha256": "art-receipt-t1", "recorded_at": "2026-12-15T07:05:00Z"}},
		"verdicts":        []any{}, "asks": []any{}, "conflicts": []any{}, "side_effects": []any{},
		"decisions": []any{}, "findings": []any{}, "cost": map[string]any{"value": 0.1},
		"evidence": map[string]any{"event_ids": []string{"ev1"}, "artifact_hashes": []string{"art-receipt-t1"}}}
}

var deliveryActions = []string{"approve", "reject", "park", "priority", "info", "cancel", "acknowledge", "dismiss"}

func (f *detailFixture) view(id string) map[string]any {
	view := f.item(id)
	switch id {
	case "d-bob":
		view["allowed_actions"] = []string{"info"}
		if f.member == "bob" {
			view["allowed_actions"] = deliveryActions
			view["answerable_asks"] = []string{"ask-bob-item"}
		} else {
			view["answerable_asks"] = []string{"ask-alice-item"}
		}
	case "d-workreq":
		view["allowed_actions"] = []string{"info"}
		if f.member == "alice" {
			view["answerable_asks"] = []string{"ask-wr-item"}
		}
	case "d-w8":
		view["allowed_actions"] = deliveryActions
		var ids []string
		for _, ask := range view["asks"].([]any) {
			ids = append(ids, ask.(map[string]any)["id"].(string))
		}
		view["answerable_asks"] = ids
	case "d-w9", "d-confirmnoverdict":
		view["allowed_actions"] = []string{"info"}
	default:
		view["allowed_actions"] = deliveryActions
	}
	return view
}

func (f *detailFixture) item(id string) map[string]any {
	switch id {
	case "d-w12":
		return f.viewArtifacts(id)
	case "d-w54":
		return f.viewAuditClean(id)
	case "d-running":
		return f.viewRunning(id)
	case "d-auditfail":
		return f.viewAuditFailed(id)
	case "d-confirmnoverdict":
		return f.viewConfirmNoVerdict(id)
	case "d-retry":
		return f.viewRetry(id)
	case "d-mergefix":
		return f.viewMergeFix(id)
	case "d-receipt":
		return f.viewReceiptCheck(id)
	case "d-bob":
		return map[string]any{"contract_version": 1, "as_of": time.Now().UTC().Format(time.RFC3339),
			"wait": domain.DossierWait{WaitingOn: domain.WaitHuman, For: "bob"},
			"dossier": map[string]any{"id": id, "handle": "O4.KR2.W13", "owner": "bob", "state": "delivered", "waiting_on": "human", "rev": 2,
				"intent":   map[string]any{"goal": "Bob owns this item.", "acceptance": []any{}},
				"delivery": map[string]any{"artifact_sha256": hashA, "intent_rev": 1, "delivered_at": "2026-12-15T08:00:00Z"}},
			"risk":           map[string]any{"class": "code_config", "why": "recorded by L0", "requires": "probe"},
			"intent_history": []any{map[string]any{"event_id": "ev1"}}, "attempts": []any{}, "moves": []any{},
			"runs": []any{}, "artifacts": []any{}, "artifact_links": []any{}, "probe_results": []any{}, "verdicts": []any{},
			"asks": []any{
				map[string]any{"id": "ask-bob-item", "kind": "product_tradeoff", "addressee": "bob", "state": "open", "question": "Should Bob ship this?", "options": []string{"ship", "wait"}, "supervisor_since": "2026-12-15T08:00:00Z"},
				map[string]any{"id": "ask-alice-item", "kind": "product_tradeoff", "addressee": "alice", "state": "open", "question": "Rerun the flaky check?", "options": []string{"rerun_check"}},
			},
			"conflicts": []any{}, "side_effects": []any{}, "decisions": []any{}, "findings": []any{},
			"cost": map[string]any{"value": 0.1}, "evidence": map[string]any{"event_ids": []string{"ev1"}, "artifact_hashes": []string{}}}
	case "d-workreq":
		return map[string]any{"contract_version": 1, "as_of": time.Now().UTC().Format(time.RFC3339),
			"wait": domain.DossierWait{WaitingOn: domain.WaitHuman, For: "alice"},
			"dossier": map[string]any{"id": id, "handle": "O4.KR2.W14", "owner": "bob", "state": "running", "waiting_on": "human", "rev": 1,
				"intent": map[string]any{"goal": "Bob requested work from Alice.", "acceptance": []any{}}},
			"risk":           map[string]any{"class": "code_config", "why": "recorded by L0", "requires": "probe"},
			"intent_history": []any{map[string]any{"event_id": "ev1"}}, "attempts": []any{}, "moves": []any{},
			"runs": []any{}, "artifacts": []any{}, "artifact_links": []any{}, "probe_results": []any{}, "verdicts": []any{},
			"asks": []any{
				map[string]any{"id": "ask-wr-item", "kind": "product_tradeoff", "addressee": "alice", "state": "open",
					"root_cause_key": domain.AboutWorkRequest.Key("d-workreq:alice"),
					"question":       "bob asks alice for work: Add audit index", "options": []string{"accept", "refuse"}},
			},
			"conflicts": []any{}, "side_effects": []any{}, "decisions": []any{}, "findings": []any{},
			"cost": map[string]any{"value": 0.1}, "evidence": map[string]any{"event_ids": []string{"ev1"}, "artifact_hashes": []string{}}}
	}
	state, risk := "delivered", "code_config"
	if id == "d-w9" {
		state = "confirmed"
	}
	if id == "d-w10" {
		risk = "irreversible"
	}
	checks := []any{}
	probes := []any{}
	for i := 0; i < 6; i++ {
		cid := fmt.Sprintf("chk-%d", i)
		checks = append(checks, map[string]any{"id": cid, "kind": "probe", "spec": fmt.Sprintf("go test ./internal/webui -run Case%d", i), "required": true})
		probes = append(probes, map[string]any{"id": "pr-" + cid, "check_id": cid, "result": "pass", "delivery_sha256": hashA, "intent_rev": 1, "evidence_sha256": hashA, "recorded_at": "2026-12-15T08:00:00Z"})
	}
	verdicts := []any{}
	if id == "d-w9" {
		verdicts = append(verdicts, map[string]any{"id": "v1", "decision": "approve", "provenance": "human", "principal": map[string]any{"id": "alice", "kind": "human"}, "reason": "looks right", "created_at": "2026-12-15T08:30:00Z"})
	}
	view := map[string]any{"contract_version": 1, "as_of": time.Now().UTC().Format(time.RFC3339),
		"dossier": map[string]any{"id": id, "handle": "x", "owner": "alice", "state": state, "waiting_on": "human", "rev": 3,
			"intent":   map[string]any{"goal": "Render everything expanded. The full goal text lives here.", "acceptance": checks},
			"delivery": map[string]any{"artifact_sha256": hashA, "intent_rev": 1, "delivered_at": "2026-12-15T08:00:00Z"}},
		"risk":           map[string]any{"class": risk, "why": "recorded by L0", "requires": "probe"},
		"intent_history": []any{map[string]any{"event_id": "ev1"}, map[string]any{"event_id": "ev2"}},
		"attempts":       []any{map[string]any{"attempt_no": 1, "artifact_hashes": []string{hashA}}},
		"runs":           []any{map[string]any{"id": "run-1", "role": "worker", "model": "sonnet", "node_id": "id-NODEXXXXXXXXXXXXXXXX4PMQ", "outcome": "succeeded", "queued_at": "2026-12-15T07:00:00Z", "ended_at": "2026-12-15T07:14:00Z"}},
		"artifacts":      []any{map[string]any{"sha256": hashA, "type": "diff", "size": 12}},
		"artifact_links": []any{}, "probe_results": probes, "current_probes": probes, "verdicts": verdicts, "asks": []any{}, "conflicts": []any{},
		"side_effects": []any{map[string]any{"op_id": hashA, "action": "merge", "target": "main", "state": "committed", "result_ref": "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678"}},
		"decisions":    []any{map[string]any{"event_id": "ev3", "decision": map[string]any{"disposition": map[string]any{"kind": "Proceed", "reason": "within the envelope"}}}},
		"findings":     []any{map[string]any{"id": findingA, "state": "open", "severity": "P1", "category": "policy", "recommended_action": "Return the item to its owner."}},
		"cost":         map[string]any{"value": 0.84}, "evidence": map[string]any{"event_ids": []string{"ev1"}, "artifact_hashes": []string{hashA}}}
	f.mu.Lock()
	defer f.mu.Unlock()
	if id == "d-w9" && f.retainedFrom != "" {
		view["review_retained_from"] = f.retainedFrom
	}
	if id == "d-w8" && f.lateNote != "" {
		view["notes_after_delivery"] = []any{map[string]any{
			"author": map[string]any{"id": "bob", "kind": "human"}, "payload": map[string]any{"note": f.lateNote},
		}}
	}
	if id == "d-w8" {
		if f.rev > 0 {
			view["dossier"].(map[string]any)["rev"] = f.rev
		}
		if f.deliverySHA != "" {
			view["dossier"].(map[string]any)["delivery"].(map[string]any)["artifact_sha256"] = f.deliverySHA
		}
		if f.asksOverride != nil {
			view["asks"] = f.asksOverride
		}
		if f.steerText != "" {
			view["steer_texts"] = []any{map[string]any{"id": "s1", "text": f.steerText}}
		}
		view["wait"] = domain.DossierWait{
			WaitingOn: domain.WaitHuman, For: "alice", Detail: &domain.WaitDetail{Token: domain.HumanDecisionWait},
			Since: time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC),
			Until: new(time.Date(2026, 12, 15, 16, 0, 0, 0, time.UTC)),
		}
	}
	return view
}

const detailHarnessHTML = `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<link rel="stylesheet" href="/styles.css"><link rel="stylesheet" href="/css/shell.css"><link rel="stylesheet" href="/css/detail.css"></head>
<body><div class="app-shell"><header class="topbar"><a class="brand" href="#/work">teuet</a>
<nav class="nav-tabs"><a class="nav-tab" href="#/work">Work</a><a class="nav-tab" href="#/activity">Activity</a><a class="nav-tab" href="#/fleet">Fleet</a><a class="nav-tab" href="#/insights">Insights</a></nav></header>
<div id="action-tray" class="action-tray" hidden></div>
<main id="view-root" class="view-root">
<div class="item-row" tabindex="0" data-key="O4.KR2.W8"><span>O4.KR2.W8</span> <span data-phrase>Needs you · Confirm · delivered 11m ago</span></div>
<div class="item-row" tabindex="0" data-key="O4.KR2.W9"><span>O4.KR2.W9</span> <span data-phrase>Landed</span></div>
<div class="item-row" tabindex="0" data-key="O4.KR2.W10"><span>O4.KR2.W10</span> <span data-phrase>Needs you · Confirm</span></div>
<div class="item-row" tabindex="0" data-key="O4.KR2.W11"><span>O4.KR2.W11</span> <span data-phrase>Needs you · Confirm</span></div>
</main></div>
<div id="modal-root" class="modal hidden"></div><div id="toast-stack" class="toast-stack"></div>
<script type="module" src="/harness.js"></script></body></html>`

const detailHarnessJS = `
import { openItem, closeItem, prefetchItem, stageSummary, refreshItem } from "/lib/item-detail.js?v=__V__";
import * as wire from "/lib/actions.js?v=__V__";
import { act } from "/lib/optimistic.js?v=__V__";
import { mountTray } from "/lib/action-sheet.js?v=__V__";
import { getMe, boardView } from "/lib/api.js?v=__V__";
import { isHuman } from "/lib/format.js?v=__V__";
import { setLang } from "/lib/i18n.js?v=__V__";
const me = await getMe();
const modal = document.getElementById("modal-root");
const ctx = {
  me, isHuman: isHuman(me), route: { params: {}, query: new URLSearchParams() },
  refresh: async () => { window.__refreshes++; },
  openArtifact: (sha, title, commitOf) => window.__opened.push({ sha, title, commitOf }),
  openEvidence: (r) => window.__opened.push(r),
  openModal: ({ body }) => { modal.classList.remove("hidden"); modal.replaceChildren(body); },
  closeModal: () => { modal.classList.add("hidden"); modal.replaceChildren(); },
  toast: () => {},
};
Object.assign(window, { __ctx: ctx, __detail: { openItem, closeItem, prefetchItem, stageSummary, refreshItem }, __act: act, __wire: wire, __refreshes: 0, __opened: [],
  __warm: () => boardView().fresh, __setLang: setLang });
mountTray(ctx);
const m = location.hash.match(/^#\/work\/([^/?]+)\?stage=(\w+)/);
if (m) openItem(ctx, decodeURIComponent(m[1]), m[2]);
`

func (f *detailFixture) start(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/h.html", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", strictCSP)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(detailHarnessHTML))
	})
	mux.HandleFunc("/harness.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", strictCSP)
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write([]byte(strings.ReplaceAll(detailHarnessJS, "__V__", webui.AssetsVersion())))
	})
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, 200, map[string]any{"ok": true}) })
	mux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		kind := f.kind
		f.mu.Unlock()
		writeTestJSON(w, 200, map[string]any{"auth": map[string]any{"principal": map[string]any{"id": f.member, "kind": kind}, "owner": f.member, "token_id": "t", "scope": map[string]any{}}})
	})
	mux.HandleFunc("/api/v1/views/board", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.gets[r.URL.Path]++
		f.mu.Unlock()
		writeTestJSON(w, 200, f.board())
	})
	mux.HandleFunc("/api/v1/views/dossiers/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.gets["/api/v1/views/dossiers/"]++
		hold := f.hold
		f.mu.Unlock()
		if hold != nil {
			select {
			case <-hold:
			case <-r.Context().Done():
				return
			}
		}
		writeTestJSON(w, 200, f.view(strings.TrimPrefix(r.URL.Path, "/api/v1/views/dossiers/")))
	})
	mux.HandleFunc("/api/v1/audit", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.gets["/api/v1/audit"]++
		rows := f.auditOverride
		f.mu.Unlock()
		if rows == nil {
			rows = historyRows(r.URL.Query().Get("dossier_id"), 17)
		}
		if r.URL.Query().Get("after") == "15" {
			writeTestJSON(w, 200, map[string]any{"items": rows[15:]})
			return
		}
		if len(rows) > 15 {
			writeTestJSON(w, 200, map[string]any{"items": rows[:15], "next_cursor": "15"})
			return
		}
		writeTestJSON(w, 200, map[string]any{"items": rows})
	})
	write := func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.posts = append(f.posts, detailPost{r.URL.Path, body})
		mode := f.mode
		hold := f.holdWrite
		f.mu.Unlock()
		if hold != nil {
			select {
			case <-hold:
			case <-r.Context().Done():
				return
			}
		}
		switch mode {
		case "refuse":
			writeTestJSON(w, 422, map[string]any{"error": "the delivery changed under you"})
		case "conflict":
			writeTestJSON(w, 409, map[string]any{"error": "changed meanwhile"})
		case "stale_epoch":
			writeTestJSON(w, 409, map[string]any{"code": "stale_epoch", "error": "stale lease epoch"})
		case "hang":
			<-r.Context().Done()
		default:
			writeTestJSON(w, 200, map[string]any{"ok": true})
		}
	}
	for _, p := range []string{"/api/v1/verdicts", "/api/v1/dossiers/", "/api/v1/findings/", "/api/v1/asks/"} {
		mux.HandleFunc(p, write)
	}
	mux.HandleFunc("/api/v1/actions/", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, 200, map[string]any{"found": false}) })
	mux.Handle("/", webui.Handler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func newDetailFixture() *detailFixture {
	return &detailFixture{kind: "human", member: "alice", mode: "ok", gets: map[string]int{}}
}

func TestItemDetailShowsRetainedApproval(t *testing.T) {
	f := newDetailFixture()
	f.retainedFrom = "123456abcdef" + strings.Repeat("0", 52)
	p := openDetailPage(t, f, "#/work", 900)
	p.open("O4.KR2.W9", "review")
	p.eq("review summary", `document.querySelector('[data-stage="review"] .ip-meta').textContent`,
		"Retained approval from 123456abcdef (same patch)")
	p.AssertClean(t)
}

// detailPage starts a browser on the harness at the given viewport height and returns small helpers.
type detailPage struct {
	*cdp.Page
	t   *testing.T
	url string
}

func openDetailPage(t *testing.T, f *detailFixture, hash string, height int) *detailPage {
	t.Helper()
	chromeBin := cdp.RequireChromium(t)
	srv := f.start(t)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	b := cdp.Start(t, ctx, chromeBin)
	b.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{"width": 1280, "height": height, "deviceScaleFactor": 1, "mobile": false}, nil)
	b.Navigate(t, srv.URL+"/h.html"+hash)
	b.Wait(t, `window.__detail && window.__act`)
	return &detailPage{Page: b, t: t, url: srv.URL}
}

func (p *detailPage) eq(what, js, want string) {
	p.t.Helper()
	if got := p.EvalString(p.t, js); got != want {
		p.t.Errorf("%s = %q, want %q", what, got, want)
	}
}

func (p *detailPage) open(handle, stage string) {
	p.t.Helper()
	p.Eval(p.t, fmt.Sprintf(`void window.__detail.openItem(window.__ctx, %q, %q)`, handle, stage))
	p.Wait(p.t, fmt.Sprintf(`document.querySelector("[data-item-panel]")?.dataset.handle === %q &&
		document.querySelector('[data-item-panel] .ip-goal-text') && document.querySelector("[data-item-panel]").getAnimations().length === 0`, handle))
}

func (p *detailPage) pressEscape() {
	p.Eval(p.t, `document.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }))`)
}

func TestPortalActionShowsStaleLeaseEpoch(t *testing.T) {
	t.Parallel()
	f := newDetailFixture()
	f.mode = "stale_epoch"
	p := openDetailPage(t, f, "#/work", 800)
	p.Eval(t, `(async () => {
  const { openSteerSheet } = await import("/lib/action-sheet.js");
  const sheet = openSteerSheet(window.__ctx, { dossier_id: "d-w8" }, {}, "info");
  sheet.reason.value = "Keep going";
  sheet.reason.dispatchEvent(new Event("input"));
  sheet.body.querySelector("[data-confirm]").click();
})()`)
	p.Wait(t, `document.querySelector('[data-sheet-status]:is([data-phase="changed"], [data-phase="refused"])')`)
	p.eq("lease conflict", `document.querySelector("[data-sheet-status]").firstElementChild.textContent`, "Refused: stale lease epoch")
}

// inBody reports whether a stage section's top sits inside the visible part of the panel body.
const inBody = `(() => { const b = document.querySelector(".ip-body").getBoundingClientRect(), s = document.querySelector('[data-stage="%s"]').getBoundingClientRect(); return String(s.top >= b.top - 2 && s.top < b.bottom - 20); })()`

func TestApprovalShowsNotesAfterDelivery(t *testing.T) {
	f := newDetailFixture()
	const note = "The rollout starts Monday"
	f.lateNote = note
	p := openDetailPage(t, f, "#/work", 800)
	p.open("O4.KR2.W8", "confirm")
	p.eq("Confirm shows the message", `document.querySelector('[data-stage="confirm"] [data-late-messages] p').textContent`, note)
	p.eq("Confirm labels the message", `document.querySelector('[data-stage="confirm"] [data-late-messages] h3').textContent`, "Messages this delivery did not take into account")

	const laterNote = "The rollout moved to Tuesday"
	f.set(func() { f.lateNote = laterNote })
	p.Click(t, `[data-action-bar] [data-action="approve"]`)
	p.Wait(t, `document.querySelector(".action-sheet [data-late-messages]")`)
	p.eq("the approval sheet shows current words", `document.querySelector(".action-sheet [data-late-messages] p").textContent`, laterNote)
	if len(f.postsNow()) != 0 {
		t.Fatal("an approval was sent before the sheet showed the updated message")
	}
	p.Click(t, `.action-sheet [data-confirm]`)
	p.Wait(t, `!document.querySelector('.action-sheet')`)
	if posts := f.postsNow(); len(posts) != 1 || posts[0].Body["decision"] != "approve" {
		t.Fatalf("approval writes = %+v", posts)
	}
}

func TestItemDetailStagesOutputAndStickyActions(t *testing.T) {
	t.Parallel()
	f := newDetailFixture()
	p := openDetailPage(t, f, "#/work", 520)

	// Opening on the audit stage shows the six stages in pipeline order, each with a glyph, and scrolls Audit into view.
	p.Eval(t, `document.querySelector('[data-key="O4.KR2.W8"]').focus()`)
	p.Eval(t, `location.hash = "#/work"`)
	p.Eval(t, `void window.__detail.openItem(window.__ctx, "O4.KR2.W8", "audit")`)
	p.Wait(t, `document.querySelector('[data-item-panel] .ip-goal-text')`)
	p.eq("stages", `[...document.querySelectorAll("[data-item-panel] [data-stage]")].map((s) => s.dataset.stage).join()`, "work,verify,review,audit,merge,confirm")
	p.eq("item wait names the person and deadline", `String(/alice.*Until .*2026-12-/.test(document.querySelector("[data-item-panel] [data-wait]").textContent))`, "true")
	p.eq("glyphs", `String([...document.querySelectorAll("[data-item-panel] [data-stage]")].every((s) => s.querySelector(".ip-glyph")?.textContent.trim()))`, "true")
	p.eq("top-level sections", `[...document.querySelector(".ip-body").children].map((c) => c.dataset.stage || c.dataset.section || "intro").join()`, "intro,pipeline,goal,attempts,records")
	p.eq("skipped review is one line", `(() => { const s = document.querySelector('[data-stage="review"]'); return s.dataset.status + "|" + s.querySelector(".ip-stage-body").children.length + "|" + s.querySelector(".ip-meta").textContent; })()`, "skipped|0|skipped")
	p.Wait(t, fmt.Sprintf(inBody, "audit")+` === "true"`)
	p.eq("history", `location.hash`, "#/work/O4.KR2.W8?stage=audit")

	// Output sits under its stage: probes under Verify, findings under Audit, side effects under Merge.
	p.eq("probes under verify", `String(document.querySelectorAll('[data-stage="verify"] .ip-row').length)`, "6")
	p.eq("finding under audit", `String(document.querySelectorAll('[data-stage="audit"] [data-finding="open"]').length)`, "1")
	p.eq("side effect under merge", `String(/Fast-forwarded main/.test(document.querySelector('[data-stage="merge"]').innerText))`, "true")
	p.eq("no record section outside a stage", `String(document.querySelectorAll('[data-section="probes"], [data-section="findings"], [data-section="side-effects"], [data-section="verdicts"]').length)`, "0")
	p.eq("headline phrase", `document.querySelector("[data-item-panel] .ip-phrase").textContent.replace(/\d+m ago/, "Nm ago")`, "Needs you · Confirm · Nm ago")
	p.eq("focus moved to the panel, not the title", `String(document.activeElement.matches("[data-item-panel]"))`, "true")

	// No raw ids or hashes in the panel; they appear only after an evidence link hands them to the drawer.
	text := p.EvalString(t, `document.querySelector("[data-item-panel]").innerText`)
	for _, bad := range []string{hashA, longID, findingA, "id-NODEXXXXXXXXXXXXXXXX4PMQ"} {
		if strings.Contains(text, bad) {
			t.Errorf("panel text carries %q", bad)
		}
	}
	p.eq("long tokens", `String(/[A-Za-z0-9-]{26,}/.test(document.querySelector("[data-item-panel]").innerText))`, "false")
	p.eq("nothing opened yet", `String(window.__opened.length)`, "0")
	p.Click(t, `[data-stage="work"] [data-evidence]`)
	p.eq("drawer got the artifact", `window.__opened[0].sha`, hashA)

	// The action bar is the panel's last child and stays in the viewport at both ends of the scroll.
	p.eq("bar is last child", `String(document.querySelector("[data-item-panel]").lastElementChild.matches("[data-action-bar]"))`, "true")
	visible := `(() => { const r = document.querySelector("[data-action-bar]").getBoundingClientRect(); return String(r.top >= 0 && r.bottom <= innerHeight + 1 && r.height > 0); })()`
	body := `document.querySelector(".ip-body")`
	p.Eval(t, body+`.scrollTop = 0`)
	p.eq("bar visible at top", visible, "true")
	p.Eval(t, body+`.scrollTop = 99999`)
	p.eq("bar visible at bottom", visible, "true")
	p.eq("delivered actions", `[...document.querySelectorAll(".ab-main > [data-action]")].map((b) => b.dataset.action).join()`, "approve,reject")

	// Esc closes, restores #/work and returns focus to the row; Back does the same.
	p.pressEscape()
	p.Wait(t, `!document.querySelector("[data-item-panel]") && location.hash === "#/work"`)
	p.eq("focus back on the row", `document.activeElement.dataset.key`, "O4.KR2.W8")
	p.open("O4.KR2.W8", "")
	p.Eval(t, `history.back()`)
	p.Wait(t, `!document.querySelector("[data-item-panel]") && location.hash === "#/work"`)

	// A confirmed item takes only a note; its human verdict sits under Confirm.
	p.open("O4.KR2.W9", "")
	p.Wait(t, `document.querySelector(".ab-main [data-action]")`)
	p.eq("confirmed actions", `[...document.querySelectorAll("[data-action-bar] [data-action]")].map((b) => b.dataset.action).join()`, "info")
	p.eq("verdict under confirm", `String(/alice/.test(document.querySelector('[data-stage="confirm"]').innerText))`, "true")
	p.eq("confirmed phrase", `String(/confirmed/.test(document.querySelector("[data-item-panel] .ip-phrase").textContent))`, "true")
	p.pressEscape()
	p.Wait(t, `!document.querySelector("[data-item-panel]")`)

	// A read-only session sees no bar.
	f.set(func() { f.kind = "viewer" })
	p.Navigate(t, p.url+"/h.html#/work")
	p.Wait(t, `window.__detail`)
	p.open("O4.KR2.W8", "")
	p.eq("read-only bar", `String(document.querySelectorAll("[data-action-bar]").length)`, "0")
	p.eq("read-only last child", `document.querySelector("[data-item-panel]").lastElementChild.className`, "ip-body")

	// Phone: the panel covers the viewport and the tab bar is gone; the bar still hugs the bottom.
	f.set(func() { f.kind = "human" })
	p.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{"width": 390, "height": 760, "deviceScaleFactor": 2, "mobile": true}, nil)
	p.Navigate(t, p.url+"/h.html#/work")
	p.Wait(t, `window.__detail`)
	p.eq("tab bar before", `getComputedStyle(document.querySelector(".nav-tabs")).visibility`, "visible")
	p.open("O4.KR2.W8", "")
	p.eq("sheet covers the viewport", `(() => { const r = document.querySelector("[data-item-panel]").getBoundingClientRect(); return [r.left, r.top, r.width, r.height].map(Math.round).join(); })()`, "0,0,390,760")
	p.eq("tab bar hidden", `getComputedStyle(document.querySelector(".nav-tabs")).visibility`, "hidden")
	p.Eval(t, body+`.scrollTop = 0`)
	p.eq("phone bar at top", visible, "true")
	p.Eval(t, body+`.scrollTop = 99999`)
	p.eq("phone bar at bottom", visible, "true")
	p.eq("phone targets", `[...document.querySelectorAll("[data-item-panel] button")].filter((b) => b.getClientRects().length && (b.getBoundingClientRect().height < 43.5 || b.getBoundingClientRect().width < 43.5) && !b.matches(".ip-ev, .btn-sm")).map((b) => b.className).join("|")`, "")
}

// ---- Item detail panel: Requirement and Design read their note by hash, with the source item when set --------

// noteFixture serves a Work board and item views carrying Requirement/Design pipeline steps, and the artifact
// route those steps' notes are fetched through.
type noteFixture struct {
	artifacts map[string]string
}

func (f *noteFixture) board() map[string]any {
	reqStep := map[string]any{"stage": "requirement", "status": "passed", "attempts": 1, "artifacts": []string{"sha-req"}}
	designStep := map[string]any{"stage": "design", "status": "passed", "attempts": 1, "artifacts": []string{"sha-design"}, "from": "O5.KR1.D2"}
	withNotes := append([]map[string]any{reqStep, designStep},
		step("work", "passed", 1), step("verify", "passed", 1), step("review", "passed", 1), step("audit", "passed", 1), step("merge", "passed", 1), step("confirm", "passed", 1))
	plain := []map[string]any{step("work", "passed", 1), step("verify", "passed", 1), step("review", "passed", 1), step("audit", "passed", 1), step("merge", "passed", 1), step("confirm", "passed", 1)}
	rows := []any{
		cellOf("d-n1", "O5.KR1.W1", "Item with a requirement and a design note", "delivered", "confirm", "passed", false, withNotes...),
		cellOf("d-n2", "O5.KR1.W2", "Item with neither note", "delivered", "confirm", "passed", false, plain...),
	}
	return map[string]any{"contract_version": 1, "lanes": []any{map[string]any{"objective": map[string]any{"id": "o5", "title": "O5"}, "key_results": []any{map[string]any{"rows": rows}}}}}
}

func (f *noteFixture) start(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/h.html", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", strictCSP)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(detailHarnessHTML))
	})
	mux.HandleFunc("/harness.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", strictCSP)
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write([]byte(strings.ReplaceAll(detailHarnessJS, "__V__", webui.AssetsVersion())))
	})
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, 200, map[string]any{"ok": true}) })
	mux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, 200, map[string]any{"auth": map[string]any{"principal": map[string]any{"id": "alice", "kind": "human"}, "owner": "alice", "token_id": "t", "scope": map[string]any{}}})
	})
	mux.HandleFunc("/api/v1/views/board", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, 200, f.board()) })
	mux.HandleFunc("/api/v1/views/dossiers/", func(w http.ResponseWriter, r *http.Request) {
		d := newDetailFixture()
		writeTestJSON(w, 200, d.view(strings.TrimPrefix(r.URL.Path, "/api/v1/views/dossiers/")))
	})
	mux.HandleFunc("/api/v1/artifacts/", func(w http.ResponseWriter, r *http.Request) {
		sha := strings.TrimPrefix(r.URL.Path, "/api/v1/artifacts/")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, f.artifacts[sha])
	})
	mux.HandleFunc("/api/v1/actions/", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, 200, map[string]any{"found": false}) })
	mux.Handle("/", webui.Handler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestItemDetailReadsRequirementAndDesignNotes(t *testing.T) {
	t.Parallel()
	f := &noteFixture{artifacts: map[string]string{
		"sha-req":    "Requirement note: keep the decision deterministic.",
		"sha-design": "Design note: switch the event shape before coding.",
	}}
	srv := f.start(t)
	chromeBin := cdp.RequireChromium(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	b := cdp.Start(t, ctx, chromeBin)
	b.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{"width": 1280, "height": 900, "deviceScaleFactor": 1, "mobile": false}, nil)

	// The panel opens straight at the DESIGN section, showing its note as text and the source item it came from.
	b.Navigate(t, srv.URL+"/h.html#/work/O5.KR1.W1?stage=design")
	b.Wait(t, fmt.Sprintf(`document.querySelector('[data-stage="design"] .ip-note-text')?.textContent === %q && document.querySelector('[data-stage="design"]').textContent.includes("O5.KR1.D2")`, f.artifacts["sha-design"]))

	// The REQUIREMENT section reads its own note and carries no source item (its `from` is unset).
	b.Wait(t, fmt.Sprintf(`document.querySelector('[data-stage="requirement"] .ip-note-text')?.textContent === %q && !document.querySelector('[data-stage="requirement"]').textContent.includes("O5.KR1")`, f.artifacts["sha-req"]))

	// A forced second refresh on the same item must keep the already-loaded notes without flashing "Loading...".
	b.Eval(t, `(() => {
		window.__noteMutations = 0;
		window.__designNoteEl = document.querySelector('[data-stage="design"] .ip-note-text');
		window.__reqNoteEl = document.querySelector('[data-stage="requirement"] .ip-note-text');
		const obs = new MutationObserver((list) => { window.__noteMutations += list.length; });
		for (const sel of ['[data-stage="design"] .ip-stage-body', '[data-stage="requirement"] .ip-stage-body']) {
			obs.observe(document.querySelector(sel), { childList: true, subtree: true, characterData: true });
		}
		window.__noteObs = obs;
		window.__refreshDone = false;
		window.__detail.openItem(window.__ctx, "O5.KR1.W1", "design", true).then(() => { window.__refreshDone = true; });
	})()`)
	b.Wait(t, `window.__refreshDone === true`)
	if got := b.EvalString(t, `JSON.stringify({
		mutations: window.__noteMutations,
		sameDesign: document.querySelector('[data-stage="design"] .ip-note-text') === window.__designNoteEl,
		sameReq: document.querySelector('[data-stage="requirement"] .ip-note-text') === window.__reqNoteEl,
	})`); got != `{"mutations":0,"sameDesign":true,"sameReq":true}` {
		t.Errorf("forced refresh replaced or mutated loaded notes: %s", got)
	}
	b.Eval(t, `window.__noteObs.disconnect()`)

	// An item with neither note shows neither section.
	b.Navigate(t, srv.URL+"/h.html#/work/O5.KR1.W2?stage=work")
	b.Wait(t, `document.querySelector('[data-item-panel] .ip-goal-text')`)
	if got := b.EvalString(t, `String(!!document.querySelector('[data-stage="design"]') || !!document.querySelector('[data-stage="requirement"]'))`); got != "false" {
		t.Error("an item with no note shows a requirement/design section")
	}
}

// TestArtifactRowsAlign checks the lists of files of a stage: the same columns at the same place in every
// row of every group, one line per row at 1280 px and at most two on a phone, a quiet mark for a clean
// scan and a word otherwise, and a heading that names the run by role, attempt and time.
func TestArtifactRowsAlign(t *testing.T) {
	t.Parallel()
	p := openDetailPage(t, newDetailFixture(), "#/work", 900)
	p.open("O4.KR2.W12", "verify")
	p.Eval(t, `document.querySelector('[data-stage="verify"] .ip-fold').open = true;
window.__rows = () => [...document.querySelectorAll('[data-stage="verify"] [data-artifact]')];
window.__spread = (pick) => new Set(__rows().map((r) => pick(r))).size;
window.__box = (r, cls) => { const b = r.querySelector(cls).getBoundingClientRect(); return Math.round(b.left) + ":" + Math.round(b.right); };`)
	cells := []string{".ip-artifact-what", ".ip-artifact-size", ".ip-artifact-hash", ".ip-artifact-scan", ".ip-artifact-act"}
	aligned := func(when string) {
		t.Helper()
		p.eq(when+": rows listed", `String(__rows().length)`, "10")
		for _, cls := range cells {
			p.eq(when+": "+cls+" stands at one place in every row", fmt.Sprintf(`String(__spread((r) => __box(r, %q)))`, cls), "1")
		}
		p.eq(when+": no sideways scrolling", `String(document.documentElement.scrollWidth <= innerWidth && __rows().every((r) => r.scrollWidth <= r.clientWidth))`, "true")
	}
	aligned("1280")
	p.eq("every row is one line of the same height", `[...new Set(__rows().map((r) => r.getBoundingClientRect().height))].join()`, "28")
	p.eq("size and hash in the mono cut, the size right-aligned", `(() => { const r = __rows()[0], css = (c) => getComputedStyle(r.querySelector(c));
  return [css(".ip-artifact-size").fontFamily === css(".ip-artifact-hash").fontFamily, css(".ip-artifact-size").fontFamily !== css(".ip-artifact-what").fontFamily, css(".ip-artifact-size").textAlign].join(); })()`, "true,true,right")
	p.eq("a commit row shows no reference size", `document.querySelector('[data-artifact="art-6"] .ip-artifact-size').textContent`, "")

	what := `document.querySelector('[data-artifact="art-8"] .ip-artifact-what')`
	p.eq("a long check name is cut", `String(`+what+`.scrollWidth > `+what+`.clientWidth && getComputedStyle(`+what+`).textOverflow === "ellipsis")`, "true")
	p.eq("and stays whole for a screen reader", what+`.textContent`, longCheckID+" · acceptance receipt")
	p.eq("and on hover", what+`.title`, longCheckID+" · acceptance receipt")

	scan := func(sha string) string {
		return fmt.Sprintf(`(() => { const c = document.querySelector('[data-artifact=%q] .ip-artifact-scan'); return [c.querySelector(".pill")?.textContent || "", c.querySelector(".sr-only")?.textContent || "", c.title].join("|"); })()`, sha)
	}
	p.eq("a clean scan is a quiet mark", scan("art-0"), "|clean|clean")
	p.eq("a redacted artifact says so", scan("art-8"), "redacted||redacted")
	p.eq("an artifact without a scan says so", scan("art-9"), "unscanned||unscanned")

	p.eq("opening and downloading are named", `document.querySelector('[data-artifact="art-0"] .ip-artifact-act').title + "," + document.querySelector('[data-artifact="art-7"] .ip-artifact-act').title`, "Evidence,Download")
	p.eq("and look different: an accent arrow opens, a bordered box in the text colour downloads", `(() => { const ink = getComputedStyle(document.querySelector(".ip-artifact-what")).color;
  return ["art-0", "art-7"].map((a) => { const s = getComputedStyle(document.querySelector('[data-artifact="' + a + '"] .ip-artifact-act')); return s.borderTopWidth + " " + (s.color === ink); }).join(); })()`, "0px false,1px true")

	p.eq("the heading names the run", `document.querySelector('[data-artifact-group="run-verify-2"] .ip-artifact-run').textContent.replace(/ · [^·]*$/, "")`, "verifier · attempt 2")
	p.eq("with its time", `document.querySelector('[data-artifact-group="run-verify-2"] .ip-artifact-run time').dateTime`, "2026-12-15T08:05:00Z")

	setViewport(t, p.Page, 390, 844, true)
	aligned("390")
	p.eq("on a phone every row is two lines high", `[...new Set(__rows().map((r) => r.getBoundingClientRect().height))].join()`, "44")
	if dir := os.Getenv("TEUET_SCREENSHOT_DIR"); dir != "" {
		for _, shot := range []struct {
			name, theme string
			width       int
		}{{"phone-light", "light", 390}, {"phone-dark", "dark", 390}, {"wide-light", "light", 1280}, {"wide-dark", "dark", 1280}} {
			setViewport(t, p.Page, shot.width, 844, shot.width == 390)
			p.Eval(t, fmt.Sprintf(`document.documentElement.dataset.theme = %q; document.querySelector('[data-stage="verify"] [data-artifacts]').scrollIntoView()`, shot.theme))
			if err := os.WriteFile(filepath.Join(dir, "artifact-rows-"+shot.name+".png"), p.Screenshot(t), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		setViewport(t, p.Page, 390, 844, true)
	}
	p.eq("with 44 px touch targets", `[...new Set(__rows().map((r) => { const b = r.querySelector(".ip-artifact-act").getBoundingClientRect(); return b.width + "x" + b.height; }))].join()`, "44x44")
}

// ---- Item detail panel: stage artifacts, the audit trail, and the audit-stage-with-no-findings bug -----------------

// TestDetailListsStageArtifacts covers dossier goal item 1: every stage lists its own CAS
// artifacts, grouped per run, collapsing past 5, each opening through the existing evidence
// viewer (text types) or offering a plain download (everything else).
func TestDetailListsStageArtifacts(t *testing.T) {
	t.Parallel()
	f := newDetailFixture()
	p := openDetailPage(t, f, "#/work", 900)
	p.open("O4.KR2.W12", "verify")

	p.eq("one group per run under verify", `String(document.querySelectorAll('[data-stage="verify"] [data-artifact-group]').length)`, "2")
	p.eq("5 visible before the fold", `String(document.querySelectorAll('[data-stage="verify"] [data-artifact-group="run-verify-1"] > [data-artifact]').length)`, "5")
	p.eq("3 folded behind a disclosure", `String(document.querySelectorAll('[data-stage="verify"] .ip-fold [data-artifact]').length)`, "3")
	p.eq("fold summary names the count", `document.querySelector('[data-stage="verify"] .ip-fold summary').textContent`, "3 more artifacts")
	p.eq("a row has one cell per column", `[...document.querySelector('[data-artifact="art-0"]').children].map((c) => c.textContent).join("|")`, "log|100 B|art-0|✓clean|↗")

	// A text artifact opens in the existing evidence viewer.
	p.Click(t, `[data-artifact="art-0"] [data-evidence]`)
	p.eq("opened the text artifact", `window.__opened.at(-1).sha`, "art-0")

	p.eq("a log opens as its content", `String(window.__opened.at(-1).commitOf)`, "")

	// A commit opens as the commit of its item: L0 renders it, the row offers no bare reference.
	p.eq("no download of the reference", `String(!!document.querySelector('[data-artifact="art-6"] a'))`, "false")
	p.Eval(t, `document.querySelector('[data-stage="verify"] .ip-fold').open = true`)
	p.Click(t, `[data-artifact="art-6"] [data-evidence]`)
	p.eq("opened the commit of the item", `window.__opened.at(-1).sha + " of " + window.__opened.at(-1).commitOf`, "art-6 of d-w12")

	// A non-text artifact offers a download instead of an evidence button.
	p.eq("no evidence button on the download artifact", `String(!!document.querySelector('[data-artifact="art-7"] [data-evidence]'))`, "false")
	p.eq("download link points at the artifact route", `document.querySelector('[data-artifact="art-7"] a').getAttribute("href")`, "/api/v1/artifacts/art-7")
	p.eq("download link carries the download attribute", `String(document.querySelector('[data-artifact="art-7"] a').hasAttribute("download"))`, "true")
}

// TestDetailShowsAuditTrail covers dossier goal item 2: a collapsible History section lists the
// dossier's audit events in order with time, kind, actor, and small before→after changes, paging
// long histories, and loading lazily only once the section opens.
func TestDetailShowsAuditTrail(t *testing.T) {
	t.Parallel()
	f := newDetailFixture()
	p := openDetailPage(t, f, "#/work", 900)
	p.open("O4.KR2.W8", "")

	p.eq("history collapsed by default", `String(document.querySelector("[data-history]").open)`, "false")
	p.eq("count known before any fetch (evidence.event_ids)", `document.querySelector("[data-history] summary").textContent`, "History (1)")
	if n := f.count("/api/v1/audit"); n != 0 {
		t.Fatalf("audit fetched before History opened: %d requests", n)
	}

	p.Click(t, `[data-history] summary`)
	p.Wait(t, `document.querySelectorAll("[data-history] [data-event]").length > 0`)
	if n := f.count("/api/v1/audit"); n != 2 {
		t.Fatalf("audit fetch count = %d, want 2", n)
	}
	p.eq("count updated from the fetched rows", `document.querySelector("[data-history] summary").textContent`, "History (17)")
	p.eq("17 events render, newest page only 15 open", `String(document.querySelectorAll("[data-history] [data-event]").length)`, "17")
	p.eq("2 earlier events fold behind a disclosure", `document.querySelector("[data-history] .ip-fold summary").textContent`, "2 earlier events")
	p.eq("a kind renders in plain words, not snake_case", `String(/dossier delivered/.test(document.querySelector("[data-history]").textContent))`, "true")
	p.eq("the actor is shown", `String(/alice/.test(document.querySelector("[data-history]").textContent))`, "true")
	p.eq("a small before→after change renders inline", `String(/state: running → delivered/.test(document.querySelector("[data-history]").textContent))`, "true")

	// Reopening does not fetch again.
	p.Click(t, `[data-history] summary`)
	p.Click(t, `[data-history] summary`)
	if n := f.count("/api/v1/audit"); n != 2 {
		t.Fatalf("audit refetched on reopen: %d requests", n)
	}
}

// TestDetailAuditStageShowsAuditorRun covers dossier goal item 3: the audit-ran-clean item's AUDIT
// stage must show its auditor run and "no findings", never a blank body, even though the run raised nothing.
func TestDetailAuditStageShowsAuditorRun(t *testing.T) {
	t.Parallel()
	f := newDetailFixture()
	p := openDetailPage(t, f, "#/work", 900)
	p.open("O3.KR4.W54", "audit")

	p.eq("not the blank/nothing-recorded body", `String(document.querySelector('[data-stage="audit"] .ip-stage-body').textContent.includes("Nothing recorded"))`, "false")
	p.eq("the auditor run is shown", `String(document.querySelectorAll('[data-stage="audit"] [data-audit-run]').length)`, "1")
	p.eq("its outcome reads succeeded/passed", `String(/opus/.test(document.querySelector('[data-stage="audit"] [data-audit-run]').textContent))`, "true")
	p.eq("no findings is stated, not implied by silence", `document.querySelector('[data-stage="audit"] .ip-meta')?.textContent`, "no findings")
	p.eq("the run's own artifact is listed under audit", `String(document.querySelectorAll('[data-stage="audit"] [data-artifact]').length)`, "1")
}

// TestActionBarGatesStateChangesAndAskAnswers pins both principal gating (state changes only for the owner;
// ask answer buttons only for the addressee while keeping the question, notes and allowed verdicts visible)
// and work-request vs simple-choice Ask flows at 1280 and 390 pixels.
func TestWorkNamesTheAddressee(t *testing.T) {
	for _, tc := range []struct {
		member, lang, build, confirm, question, waiting, supervisor string
	}{
		{"alice", "en", "Needs you · Build", "Waiting for bob · Confirm", "Needs you", "Waiting for bob", "With the supervisor · bob"},
		{"bob", "en", "Waiting for alice · Build", "Needs you · Confirm", "Waiting for alice", "waiting for you", "With the supervisor"},
		{"alice", "zh", "等你 · 构建", "等待bob · 确认", "待你处理", "等待bob", "主管处理中 · bob"},
		{"bob", "zh", "等待alice · 构建", "等你 · 确认", "等待alice", "等待你", "主管处理中"},
	} {
		t.Run(tc.member+"-"+tc.lang, func(t *testing.T) {
			f := newDetailFixture()
			f.member = tc.member
			srv := f.start(t)
			b, cancel := workBrowser(t)
			defer cancel()
			p := &detailPage{Page: b, t: t, url: srv.URL}
			b.Navigate(t, srv.URL+"/h.html")
			b.Eval(t, fmt.Sprintf(`localStorage.setItem("teuet.lang", %q)`, tc.lang))
			for _, width := range []int{1280, 390} {
				setViewport(t, b, width, 800, width == 390)
				b.Navigate(t, srv.URL+"/#/work")
				for _, item := range []struct{ id, phrase string }{
					{"d-workreq", tc.build}, {"d-bob", tc.confirm},
				} {
					row := `[data-key="w:` + item.id + `"]`
					b.WaitSelector(t, row+" .w-phrase")
					p.eq("row", fmt.Sprintf(`document.querySelector('%s .w-phrase').textContent`, row), item.phrase)
					b.Click(t, row+" .w-title")
					b.WaitSelector(t, `[data-action-bar="`+item.id+`"]`)
					p.eq("headline", `document.querySelector(".ip-phrase").textContent.split(" · ").slice(0,2).join(" · ")`, item.phrase)
					if item.id == "d-workreq" {
						p.eq("question", `document.querySelector('[data-stage="confirm"] .ip-row span').textContent`, tc.question)
						p.eq("answer", `String(!!document.querySelector('[data-ask="ask-wr-item"]'))`, fmt.Sprint(tc.member == "alice"))
					} else {
						p.eq("confirmation", `document.querySelector('[data-stage="confirm"] .ip-meta').textContent`, tc.waiting)
						p.eq("supervisor", `document.querySelector('[data-stage="confirm"] .ip-row span').textContent`, tc.supervisor)
						p.eq("verdicts", `String(!!document.querySelector('[data-action="approve"]') && !!document.querySelector('[data-action="reject"]'))`, fmt.Sprint(tc.member == "bob"))
					}
					b.Navigate(t, "about:blank")
					b.Navigate(t, srv.URL+"/#/work")
				}
			}
		})
	}
}

func TestWebuiActionsFollowServer(t *testing.T) {
	t.Run("Work shortcuts", func(t *testing.T) {
		h := newWorkShellWith(t, portalFixture(), true, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, "/api/v1/views/dossiers/") {
					writeTestJSON(w, 200, map[string]any{"allowed_actions": []string{"reject", "info"}})
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		b, cancel := workBrowser(t)
		defer cancel()
		b.Navigate(t, h.srv.URL+"/#/work")
		b.WaitSelector(t, `.w-row[data-needs="true"]`)
		b.Eval(t, `document.querySelector('.w-row[data-needs="true"]').click()`)
		b.Wait(t, `window.__opened?.length === 1`)
		key(t, b, "a")
		key(t, b, "r")
		b.WaitSelector(t, ".w-reason-input")
		if got := b.EvalInt(t, `window.__acts?.length || 0`); got != 0 {
			t.Errorf("denied approve shortcut called act %d times", got)
		}
	})
	f := newDetailFixture()
	p := openDetailPage(t, f, "#/work", 800)
	p.open("O4.KR2.W13", "confirm")
	const buttons = `[...document.querySelectorAll("[data-action-bar] [data-action]")].map(b => b.dataset.action).join()`
	p.eq("ordinary member", buttons, "info")
	p.Eval(t, `for (const key of ["a", "r"]) document.querySelector(".item-panel").dispatchEvent(new KeyboardEvent("keydown", {key, bubbles:true}))`)
	p.eq("blocked keys", `String(!!document.querySelector("[data-reason-input], [data-undo-toast], [data-action-sheet]"))`, "false")

	// A finding is decided only when the server offers it, also if nothing but that answer changes.
	const finding = `j.findings = [{id:"f1", state:"open", severity:"P1", category:"policy"}];`
	const decide = `[...document.querySelectorAll("[data-item-panel] button[data-finding]")].map(b => b.dataset.finding + ":" + b.textContent).join()`
	for _, step := range []struct{ allowed, want string }{
		{`["info"]`, ""},
		{`["info", "dismiss"]`, "dismiss:Dismiss"},
		{`["info", "acknowledge"]`, "acknowledge:Acknowledge"},
		{`["info", "acknowledge", "dismiss"]`, "acknowledge:Acknowledge,dismiss:Dismiss"},
	} {
		p.fetchOverride(t, finding+`j.allowed_actions = `+step.allowed+`;`)
		p.Eval(t, `(async () => { await __detail.refreshItem(__ctx, await __warm(), new Set(["d-bob"])); return true; })()`)
		p.eq("finding controls", decide, step.want)
		p.eq("finding shown", `String(!!document.querySelector('[data-stage="audit"] [data-finding="open"]'))`, "true")
	}

	// The server changes the controls while the item, its owner and state stay the same.
	p.fetchOverride(t, `j.allowed_actions = ["reject", "park", "priority", "info", "cancel"]; j.answerable_asks = ["ask-bob-item"];`)
	p.Eval(t, `(async () => {
        await __detail.refreshItem(__ctx, await __warm(), new Set(["d-bob"]));
        return true;
    })()`)
	p.eq("updated controls", buttons, "reject,park,priority,info,cancel")
	p.eq("answerable question", `document.querySelector("[data-action-bar] [data-ask]").dataset.ask`, "ask-bob-item")
	p.Eval(t, `document.querySelector(".item-panel").dispatchEvent(new KeyboardEvent("keydown", {key:"r", bubbles:true}))`)
	p.WaitSelector(t, "[data-reason-input]")
	if len(f.postsNow()) != 0 {
		t.Fatal("a shortcut sent an unconfirmed action")
	}
}

func TestActionBarGatesStateChangesAndAskAnswers(t *testing.T) {
	t.Parallel()
	for _, width := range []int{1280, 390} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			t.Parallel()
			f := newDetailFixture()
			p := openDetailPage(t, f, "#/work", 800)
			setViewport(t, p.Page, width, 800, width == 390)

			// Own item: owner sees state-changing steers alongside verdicts and notes.
			p.open("O4.KR2.W8", "confirm")
			p.eq("owner actions", `[...document.querySelectorAll("[data-action-bar] [data-action]")].map((b) => b.dataset.action).join()`, "approve,reject,park,priority,info,cancel")

			// Another member's item: Only Note and the question stay visible;
			// only the question addressed to alice gets an answer button.
			p.open("O4.KR2.W13", "confirm")
			p.Wait(t, `document.querySelector('[data-action-bar="d-bob"]')`)
			p.eq("non-owner actions", `[...document.querySelectorAll("[data-action-bar] [data-action]")].map((b) => b.dataset.action).join()`, "info")
			p.eq("bob's question stays visible", `String(document.querySelector('[data-stage="confirm"]').textContent.includes("Should Bob ship this?"))`, "true")
			p.eq("no answer buttons for bob's ask", `String(document.querySelectorAll('[data-action-bar] [data-ask="ask-bob-item"]').length)`, "0")
			p.eq("answer button for alice's ask", `[...document.querySelectorAll('[data-action-bar] [data-ask]')].map((b) => b.dataset.ask + ":" + b.dataset.option).join()`, "ask-alice-item:rerun_check")
			p.eq("no horizontal overflow on bob's item", `String(document.documentElement.scrollWidth <= innerWidth)`, "true")
			if dir := os.Getenv("TEUET_SCREENSHOT_DIR"); dir != "" && !t.Failed() {
				if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("action-bar-other-member-%d.png", width)), p.Screenshot(t), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			// Simple choice like rerun_check stays one tap (undo toast, no action sheet).
			p.Eval(t, holdClock)
			p.Click(t, `[data-action-bar] [data-ask="ask-alice-item"][data-option="rerun_check"]`)
			p.Wait(t, `document.querySelector('#toast-stack [data-undo-toast="answer"]')`)
			p.eq("rerun_check opens no sheet", `String(document.querySelectorAll("form[data-action-sheet]").length)`, "0")
			p.Click(t, `#toast-stack [data-undo]`)
			p.Wait(t, `!document.querySelector('#toast-stack [data-undo]')`)

			// Work request on an item: accept opens the sheet with a Key Result selector (no one-tap write).
			p.open("O4.KR2.W14", "confirm")
			p.Wait(t, `document.querySelector('[data-action-bar="d-workreq"]')`)
			p.Click(t, `[data-action-bar] [data-ask="ask-wr-item"][data-option="accept"]`)
			p.WaitSelector(t, `form[data-action-sheet] [data-action-kr]`)
			p.Wait(t, `document.querySelectorAll('[data-action-kr] option').length === 2`)
			p.eq("confirm disabled without KR", `String(document.querySelector('[data-confirm]').disabled)`, "true")
			p.eq("only alice's open KR listed", `[...document.querySelectorAll('[data-action-kr] option')].map((o) => o.value).join()`, ",kr-alice")
			p.Eval(t, `(() => { const s = document.querySelector('[data-action-kr]'); s.value = "kr-alice"; s.dispatchEvent(new Event("change")); })()`)
			p.Wait(t, `!document.querySelector('[data-confirm]').disabled`)
			p.eq("no horizontal overflow on accept sheet", `String(document.documentElement.scrollWidth <= innerWidth)`, "true")
			if dir := os.Getenv("TEUET_SCREENSHOT_DIR"); dir != "" && !t.Failed() {
				if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("work-request-accept-sheet-%d.png", width)), p.Screenshot(t), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			p.Click(t, `[data-confirm]`)
			p.Wait(t, `!document.querySelector('.action-sheet')`)
			posts := f.postsNow()
			if len(posts) != 1 || posts[0].Path != "/api/v1/asks/ask-wr-item/answer" || posts[0].Body["option"] != "accept" || posts[0].Body["kr_id"] != "kr-alice" {
				t.Fatalf("work request accept write = %+v", posts)
			}
		})
	}
}
