package webui_test

import (
	"maps"
	"strings"
	"testing"
)

// roundsView is an item with one earlier round and, when present is set, one present round. Each of the
// six stages holds one record of every kind it lists in each round.
func roundsView(present bool) map[string]any {
	run := func(id, role, outcome string) map[string]any {
		return map[string]any{"id": id, "role": role, "model": "sonnet", "outcome": outcome, "queued_at": "2026-12-15T07:00:00Z", "ended_at": "2026-12-15T07:05:00Z"}
	}
	verdict := func(id, provenance, decision string) map[string]any {
		return map[string]any{"id": id, "provenance": provenance, "decision": decision, "reason": "reason of " + id, "created_at": "2026-12-15T08:00:00Z", "principal": map[string]any{"id": "alice", "kind": "human"}}
	}
	probe := func(id, result string) map[string]any {
		return map[string]any{"id": id, "check_id": "t1", "result": result, "intent_rev": 1}
	}
	finding := func(id, state string) map[string]any {
		return map[string]any{"id": id, "state": state, "severity": "P2", "category": "scope_violation", "recommended_action": "narrow the change"}
	}
	effect := func(op, state string) map[string]any {
		return map[string]any{"op_id": op, "action": "merge", "target": "refs/heads/main", "state": state, "result_ref": "4e17df5aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "updated_at": "2026-12-15T08:00:00Z"}
	}
	group := func(stage, run string, artifacts ...any) map[string]any {
		return map[string]any{"stage": stage, "run_id": run, "artifacts": artifacts}
	}
	dossier := map[string]any{"id": "d-rounds", "handle": "O4.KR2.W8", "state": "running", "waiting_on": "none", "rev": 3,
		"intent": map[string]any{"goal": "Go through two rounds.", "acceptance": []any{map[string]any{"id": "t1", "kind": "probe", "spec": "go vet ./...", "required": true}}}}
	v := map[string]any{"contract_version": 1, "as_of": "2026-12-15T09:00:00Z", "dossier": dossier,
		"risk":           map[string]any{"class": "code_config", "why": "recorded by L0", "requires": "probe"},
		"intent_history": []any{}, "attempts": []any{}, "moves": []any{}, "artifacts": []any{}, "artifact_links": []any{}, "conflicts": []any{}, "decisions": []any{},
		"cost": map[string]any{"value": 0.1}, "evidence": map[string]any{"event_ids": []string{}, "artifact_hashes": []string{}},
		"runs":          []any{run("w1", "worker", "succeeded"), run("v1", "verifier", "succeeded"), run("a1", "auditor", "succeeded")},
		"probe_results": []any{probe("p1", "fail")}, "current_probes": []any{},
		"verdicts":     []any{verdict("rv1", "agent", "approve"), verdict("hv1", "human", "reject")},
		"findings":     []any{finding("f1", "acknowledged")},
		"side_effects": []any{effect("op1", "fence_rejected")},
		"asks":         []any{},
		// The worker's transcript is a link on its run, no row of its own.
		"stage_artifacts": []any{group("work", "w1", stageArtifact("patch-1", "patch", 10), stageArtifact("log-1", "log", 10)), group("verify", "v1", stageArtifact("receipt-1", "acceptance_receipt", 10))},
		"return":          map[string]any{"kind": "sent_back", "reason": "Missing nil guard", "at": "2026-12-15T08:30:00Z", "by": map[string]any{"id": "alice", "kind": "human"}},
		"present":         map[string]any{"delivery_current": false},
	}
	if !present {
		return v
	}
	dossier["state"] = "delivered"
	dossier["delivery"] = map[string]any{"artifact_sha256": hashA, "intent_rev": 1, "delivered_at": "2026-12-15T08:40:00Z"}
	v["runs"] = append(v["runs"].([]any), run("w2", "worker", "succeeded"), run("v2", "verifier", "succeeded"), run("a2", "auditor", "succeeded"))
	v["probe_results"] = append(v["probe_results"].([]any), probe("p2", "pass"))
	v["current_probes"] = []any{probe("p2", "pass")}
	v["verdicts"] = append(v["verdicts"].([]any), verdict("rv2", "agent", "approve"))
	v["findings"] = append(v["findings"].([]any), finding("f2", "open"))
	v["side_effects"] = append(v["side_effects"].([]any), effect("op2", "committed"))
	v["asks"] = []any{map[string]any{"id": "ask-1", "state": "open", "addressee": "alice", "question": "Is the guard enough?"}}
	v["stage_artifacts"] = append(v["stage_artifacts"].([]any), group("work", "w2", stageArtifact("patch-2", "patch", 10)), group("verify", "v2", stageArtifact("receipt-2", "acceptance_receipt", 10)))
	v["present"] = map[string]any{"delivery_current": true, "run_ids": []string{"w2", "v2", "a2"}, "verdict_ids": []string{"rv2"}, "finding_ids": []string{"f2"}, "effect_op_ids": []string{"op2"}}
	delete(v, "return")
	return v
}

// stageReport reads, for each of the six stages, the heading and the rows shown of both parts and the
// summary in the head. It fails in the page when a heading counts other than its rows, when the head and
// the preview in Work differ, or when "Nothing recorded" stands beside a list.
const stageReport = `(async () => {
  const view = await (await fetch("/api/v1/views/dossiers/d-rounds")).json();
  const cell = (await (await fetch("/api/v1/views/board")).json()).lanes[0].key_results[0].rows[0];
  const count = (text) => (text ? Number(text.match(/\((\d+)\)$/)?.[1] ?? -1) : 0);
  return ["work", "verify", "review", "audit", "merge", "confirm"].map((stage) => {
    const sec = document.querySelector('[data-item-panel] [data-stage="' + stage + '"]'), body = sec.querySelector(".ip-stage-body");
    const fold = body.querySelector(":scope > details[data-earlier-round]");
    const earlier = fold ? fold.querySelectorAll("[data-rec]").length : 0, present = body.querySelectorAll("[data-rec]").length - earlier;
    const heads = [body.querySelector(':scope > [data-part="present"]')?.textContent, fold?.querySelector("summary").textContent];
    const head = sec.querySelector(".ip-meta").textContent, summary = window.__detail.stageSummary(view, stage, cell, "alice").textContent;
    const empty = body.textContent.includes("Nothing recorded");
    const faults = [
      heads[0] && count(heads[0]) !== present && "present heading counts other than its rows",
      count(heads[1]) !== earlier && "earlier heading counts other than its rows",
      !head.endsWith(summary) && "head and preview differ: " + head,
      summary.includes(earlier + " from earlier attempts") !== earlier > 0 && "summary does not count the earlier rows",
      empty && present + earlier > 0 && "empty beside a list",
    ].filter(Boolean);
    return [stage, heads[0] || "-", heads[1] || "-", summary, ...(empty ? ["empty"] : []), ...faults].join(" | ");
  }).join("\n");
})()`

// TestStageHeadsAgreeWithLists goes through all six stages of an item delivered again after it was sent
// back, of one sent back and not yet started again, and of one with nothing recorded.
func TestStageHeadsAgreeWithLists(t *testing.T) {
	t.Parallel()
	pipeline := func(statuses ...string) []map[string]any {
		steps := make([]map[string]any, len(statuses))
		for i, stage := range []string{"work", "verify", "review", "audit", "merge", "confirm"} {
			steps[i] = map[string]any{"stage": stage, "status": statuses[i], "attempts": 1}
		}
		return steps
	}
	empty := roundsView(false)
	for _, key := range []string{"runs", "probe_results", "verdicts", "findings", "side_effects", "stage_artifacts"} {
		empty[key] = []any{}
	}
	delete(empty, "return")
	for _, tc := range []struct {
		name     string
		view     map[string]any
		pipeline []map[string]any
		want     []string
	}{
		{"delivered again", roundsView(true), pipeline("passed", "passed", "passed", "flagged", "passed", "waiting_human"), []string{
			"work | This delivery (2) | Earlier attempts (2) | delivery ab12cd3 · rev 1 · 0 artifacts · 2 from earlier attempts",
			"verify | This delivery (2) | Earlier attempts (2) | 1/1 probes · 2 from earlier attempts",
			"review | This delivery (1) | Earlier attempts (1) | passed · 1 from earlier attempts",
			"audit | This delivery (2) | Earlier attempts (2) | 1 finding, Open · 2 from earlier attempts",
			"merge | This delivery (1) | Earlier attempts (1) | merge 4e17df5 · 1 from earlier attempts",
			"confirm | This delivery (1) | Earlier attempts (1) | waiting on human · 1 from earlier attempts",
		}},
		{"sent back", roundsView(false), pipeline("failed", "failed", "pending", "pending", "pending", "pending"), []string{
			"work | - | Earlier attempts (2) | not started in this round · 2 from earlier attempts",
			"verify | - | Earlier attempts (2) | No verifier results for this delivery · 2 from earlier attempts",
			"review | - | Earlier attempts (1) | Not reached yet · 1 from earlier attempts",
			"audit | - | Earlier attempts (2) | Not reached yet · 2 from earlier attempts",
			"merge | - | Earlier attempts (1) | Not reached yet · 1 from earlier attempts",
			"confirm | - | Earlier attempts (1) | Not reached yet · 1 from earlier attempts",
		}},
		{"nothing recorded", empty, pipeline("failed", "failed", "pending", "pending", "pending", "pending"), []string{
			"work | - | - | not started in this round | empty",
			"verify | - | - | No verifier results for this delivery | empty",
			"review | - | - | Not reached yet.",
			"audit | - | - | Not reached yet.",
			"merge | - | - | Not reached yet.",
			"confirm | - | - | Not reached yet.",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newChangeDetailFixture()
			cell := cellOf("d-rounds", "O4.KR2.W8", "Two rounds", "running", "work", "running", false, tc.pipeline...)
			f.boardOverride = map[string]any{"contract_version": 1, "lanes": []any{map[string]any{
				"objective":   map[string]any{"id": "o4", "title": "O4"},
				"key_results": []any{map[string]any{"progress": map[string]any{"owner": "alice", "key_result": map[string]any{"id": "kr", "handle": "O4.KR2", "title": "KR2", "owner": "alice"}}, "rows": []any{cell}}},
			}}}
			f.viewOverride = func(v map[string]any) {
				clear(v)
				maps.Copy(v, tc.view)
			}
			p := openChangePage(t, f, 1280, 900, false)
			p.open("O4.KR2.W8", "")
			p.eq("stages", stageReport, strings.Join(tc.want, "\n"))
			p.AssertClean(t)
		})
	}
}
