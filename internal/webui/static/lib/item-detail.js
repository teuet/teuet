// The item detail panel: one component for the desktop side panel, the phone bottom sheet and the full-width page
// (R2). Its body is the pipeline in six stages; the records that have a stage live inside it, what has none is one
// "Records" line that opens the evidence drawer. The sticky footer is the action bar, the one place actions live.
// Selection is the URL: opening pushes one history entry, moving to another item replaces it, so Back closes.

import { boardLanes, sameItem, boardView, boardSnapshot, getDossier, getArtifact, getArtifactBytes, getPatchText, getAudit } from "./api.js";
import { changeHeight, skeleton, whenSlow, reduced, frame, animate, resize, reveal, scrollToAndFlash, finishAnimations, DUR } from "./motion.js";
import { hasOpenLayer, openLayer } from "./layer.js";
import { outcomeText, patchPlanning, phrase, unfoldKR } from "./tree.js";
import { drag } from "./gesture.js";
import { el, humanToken, notesAfterDelivery, oneLine, principal, renderInlineCode, renderReading, visibleItemAsks, askRoutingText, mergeWaitText, mergeWaitDetail, waitDetailText, waitingLabel } from "./components.js";
import { getLang, onLangChange, registerMessages, t } from "./i18n.js";
import { messages as detailMessages } from "./messages/detail.js";
import { messages as actionsMessages } from "./messages/actions.js";
registerMessages(detailMessages);
registerMessages(actionsMessages);
import { fmtNum, fmtTime, fmtUSD, principalId, shortHash } from "./format.js";
import { agoText, elapsedText } from "./time.js";
import { actionBar } from "./action-bar.js";
import { act, paintPanelPhrase } from "./optimistic.js";
import { parseUnifiedDiff, renderDiffViewer, renderMarkdown } from "./diff.js";

export const STAGES = ["work", "verify", "review", "audit", "merge", "confirm"];
// Requirement and Design sit before Work, Feedback after Confirm; each exists only when the item's pipeline
// carries it (a plan/design note behind it, or a defect reported after it landed — SPEC §14.1).
const NOTE_STAGES = ["requirement", "design", "feedback"];
const GLYPH = { passed: "✓", running: "◐", pending: "○", failed: "✕", skipped: "–", flagged: "!", waiting_human: "…" };
const CACHE_MAX = 30;
const CACHE_TTL = 60000;
const DISMISS_FRACTION = 0.3;
const DISMISS_VELOCITY = 0.5;
const STEP_PX = 96; // same commit thresholds as the queue swipe (section 3.5)
const STEP_VELOCITY = 0.5;

// ---- the view cache: the last 30 items, each the board cell plus its dossier view -------------------------------------

const cache = new Map(); // handle -> { cell, view, at }
const inflight = new Map(); // handle -> Promise<entry>
const partial = new Map(); // handle -> the cell found while the view is still loading

export function forgetItem(handle) {
  cache.delete(handle);
  inflight.delete(handle);
}

// locate finds a handle's board cell and the Objective/KR it sits under, plus its order within the KR
// (cancelled rows skipped — SPEC §2.8) for the position readout and prev/next stepping. Exported so a host page
// that already holds the live board (the Work tree) can locate a handle itself and hand the result to
// openItem/prefetchItem as `known`, instead of this module re-fetching the board to do the same lookup.
export function locate(board, handle) {
  for (const lane of boardLanes(board))
    for (const kr of lane.key_results || []) {
      const hit = (kr.rows || []).find((c) => sameItem(c, handle));
      if (hit) return { cell: hit, objective: lane.objective, kr: kr.progress?.key_result, order: (kr.rows || []).filter((c) => c.state !== "cancelled") };
    }
  return null;
}

const handleSeg = (handle, n) => (handle || "").split(".").slice(0, n).join(".");

// objectiveInfo/krInfo fall back to the item's own handle segments when the board cell carries no Objective or
// KR title yet (a thinner board payload); this mirrors the tree's own `title || lastSeg(handle)` convention.
function objectiveInfo(ctx) {
  const seg = handleSeg(ctx?.cell?.handle, 1);
  return { handle: ctx?.objective?.handle || seg, title: ctx?.objective?.title || seg };
}
function krInfo(ctx) {
  const seg = handleSeg(ctx?.cell?.handle, 2);
  return { handle: ctx?.kr?.handle || seg, title: ctx?.kr?.title || seg.split(".").pop() || seg };
}

function remember(handle, entry) {
  cache.delete(handle);
  cache.set(handle, { ...entry, at: Date.now() });
  while (cache.size > CACHE_MAX) cache.delete(cache.keys().next().value);
}

const fresh = (handle) => {
  const hit = cache.get(handle);
  return hit && Date.now() - hit.at < CACHE_TTL ? hit : null;
};

// loadEntry resolves the board cell, its Objective/KR context, and the dossier view of a handle, asking once
// however many callers there are. `known` is a locate() result the caller already has in hand (the Work tree
// knows its own board); when given, this never asks the board at all — only the one small dossier view
// (R1: opening or stepping an item must not refetch the board).
function loadEntry(handle, onCtx, known) {
  const hit = fresh(handle);
  if (hit) return Promise.resolve(hit);
  if (inflight.has(handle)) return inflight.get(handle);
  const run = (async () => {
    const ctx = known || locate(boardSnapshot(), handle) || locate(await boardView().fresh.catch(() => null), handle);
    if (!ctx) throw Object.assign(new Error(t("detail.unknownItem")), { unknown: true });
    partial.set(handle, ctx);
    onCtx?.(ctx);
    const view = await getDossier(ctx.cell.dossier_id);
    const entry = { ...ctx, view };
    if (inflight.get(handle) === run) remember(handle, entry);
    return entry;
  })();
  inflight.set(handle, run);
  const done = () => inflight.get(handle) === run && inflight.delete(handle);
  run.then(done, done);
  return run;
}

// prefetchItem fills the cache (hover, keyboard focus, touch start) and resolves the item's dossier view. `known`
// is the caller's own locate() result, same as openItem's.
export function prefetchItem(ctx, handle, known) {
  known ||= locate(boardSnapshot(), handle);
  return loadEntry(known?.cell.handle || handle, undefined, known).then((e) => e.view);
}

// ---- what a stage says ----------------------------------------------------------------------------------------------------

const word = (status) => t(`detail.status.${status}`);
const latestProbes = (view) => view?.current_probes || [];

// checkPhrase: the human phrase for an acceptance check — a recognized name (a -run match, or a go
// build/vet/test step) when one can be derived from the spec, else the spec itself in short form (mono: true),
// else "custom check" when there is no spec at all to show (section 2.8). A custom shell
// check never renders as the literal "custom check" label while its spec is sitting right there unused.
function checkPhrase(c) {
  const spec = c?.spec || "";
  const run = spec.match(/-run\s+'?"?\^?([\w/]+)/)?.[1];
  const steps = [["build", /\bgo build\b/], ["vet", /\bgo vet\b/], ["all tests", /\bgo test\b/]].filter(([, re]) => re.test(spec)).map(([w]) => w);
  const named = run || steps.join(", ");
  if (named) return { text: named, mono: false };
  if (spec) return { text: oneLine(spec, 60), mono: true };
  return { text: t("detail.check.custom"), mono: false };
}
const agentVerdicts = (view) => (view?.verdicts || []).filter((v) => v.provenance === "agent");
const humanVerdicts = (view) => (view?.verdicts || []).filter((v) => v.provenance !== "agent");

const deliveryIsCurrent = (d, view) => (view?.present ? Boolean(view.present.delivery_current) : Boolean(d?.delivery));
const stepOf = (cell, stage) => (cell?.pipeline || []).find((p) => p.stage === stage);
// A pending stage that is not queued has not been reached in this round.
const reached = (step) => !(step?.status === "pending" && !step.queued);

// ---- what a stage lists: this round and earlier attempts ----------------------------------------------------------------

const PRESENT_IDS = { run: ["run_ids", "id"], verdict: ["verdict_ids", "id"], finding: ["finding_ids", "id"], effect: ["effect_op_ids", "op_id"] };

// inPresent is the one place that says whether a record of a stage belongs to this round or to an earlier
// attempt. L0 names the present round in view.present and view.current_probes (K4); here only IDs are compared.
// An open question is always of this round; a stage this round has not reached holds nothing else of it.
function inPresent(view, step, { kind, rec, run }) {
  if (kind === "ask") return true;
  if (!reached(step)) return false;
  if (kind === "check") return (view.current_probes || []).some((p) => p.id === rec.id);
  if (kind === "artifact") return inPresent(view, step, { kind: "run", rec: { id: run } });
  const [ids, key] = PRESENT_IDS[kind];
  return view.present ? (view.present[ids] || []).includes(rec[key]) : true;
}

// stageRecords lists every record a stage shows, in the order it shows them. A worker's transcript is a
// link on its run, so it is no artifact row of Build.
function stageRecords(view, stage, step) {
  const recs = (kind, list) => (list || []).map((rec) => ({ kind, rec }));
  const runs = (role) => (view.runs || []).filter((r) => r.role === role);
  const own = {
    work: () => recs("run", (view.runs || []).filter((r) => r.role === "worker" || r.id === view.present?.repair_run_id)),
    verify: () => {
      const cur = latestProbes(view);
      return recs("check", [...cur, ...(view.probe_results || []).filter((p) => !cur.some((c) => c.id === p.id))]);
    },
    review: () => recs("verdict", agentVerdicts(view)),
    audit: () => [...recs("run", runs("auditor").filter((r) => r.outcome || !step?.other_vendor_than)), ...recs("finding", view.findings)],
    merge: () => recs("effect", view.side_effects),
    confirm: () => [
      ...recs("verdict", humanVerdicts(view).sort((a, b) => new Date(b.created_at || 0) - new Date(a.created_at || 0))),
      ...recs("ask", visibleItemAsks(view)),
    ],
  }[stage]?.() || [];
  const artifacts = (view.stage_artifacts || []).filter((g) => g.stage === stage)
    .flatMap((g) => g.artifacts.filter((a) => stage !== "work" || a.type !== "log").map((rec) => ({ kind: "artifact", rec, run: g.run_id })));
  return [...own, ...artifacts];
}

// stageParts splits what a stage lists into this round and earlier attempts. The summary in the head counts
// these lists and the body renders them, so the two cannot disagree. A skipped stage lists nothing.
function stageParts(view, stage, step) {
  if (!view?.dossier || step?.status === "skipped") return { present: [], earlier: [] };
  const all = stageRecords(view, stage, step);
  const present = all.filter((e) => inPresent(view, step, e));
  return { present, earlier: all.filter((e) => !present.includes(e)) };
}
const presentOf = (view, stage, step, kind) => stageParts(view, stage, step).present.filter((e) => e.kind === kind).map((e) => e.rec);

// latestSideEffect picks the side effect the merge stage's one-line summary names: the committed one when
// there is one (a retried merge's earlier fence_rejected attempt must never outrank the push that actually
// landed), else the most recently updated attempt, same tie-break as the kernel's own mergeStep (goal item 3 /
// L3 note: the header must name the latest/committed side effect, not whichever happens to sort last).
function latestSideEffect(effects) {
  if (!effects.length) return null;
  const committed = effects.filter((e) => e.state === "committed");
  const pool = committed.length ? committed : effects;
  return pool.reduce((a, b) => {
    const [at, bt] = [new Date(a.updated_at || 0), new Date(b.updated_at || 0)];
    return bt > at || (bt.getTime() === at.getTime() && b.op_id > a.op_id) ? b : a;
  });
}

const ALREADY_PRESENT = "already present on the branch";
const STAGE_ROLE = { audit: "auditor", review: "reviewer" };
function stageFailureReason(view, step) {
  const stage = step.stage;
  const runs = view.runs || [];
  let reason;
  if (stage === "merge") {
    const run = runs.find((r) => r.id === step.run_id);
    const effect = latestSideEffect((view.side_effects || []).filter((e) => e.run_id === step.run_id));
    reason = effect?.reason?.includes("cas:sha256:") ? effect.reason : run?.error_message || effect?.reason || run?.error_class;
  } else {
    const run = runs.filter((r) => r.role === STAGE_ROLE[stage]).at(-1);
    reason = run?.error_message || humanToken("status", run?.outcome);
  }
  return reason ? t("detail.failed.reason", { reason: oneLine(String(reason), 100) }) : t("detail.failed.unknown");
}

// presentText says where the stage stands in this round.
function presentText(view, stage, cell, me) {
  const d = view?.dossier;
  if (!d) return "";
  if (stage === "merge") {
    const title = cell?.headline?.merge_wait;
    const wait = title != null ? mergeWaitText(title) : mergeWaitDetail(view.wait);
    if (wait) return wait;
  }
  const step = stepOf(cell, stage);
  const status = step?.status || "pending";
  if (stage === "review" && view.review_retained_from && status !== "pending") {
    return t("detail.review.retained", { sha: shortHash(view.review_retained_from) });
  }
  if (status === "skipped") return step.skip_reason ? t(`detail.skip.${step.skip_reason}`) : word(status);
  if (step?.other_vendor_than) return t("wait.otherVendor", { vendor: step.other_vendor_than });
  // Why L0 requires the review of a small delivery stands beside whatever the stage says.
  const why = stage === "review" && step?.review_reason ? ` · ${t(`detail.review.${step.review_reason}`)}` : "";
  // A queued stage waits for a lease; an unqueued pending stage has not been reached yet.
  if (status === "pending") {
    if (step?.queued) {
      const wait = view.wait?.detail ? waitDetailText(view.wait) : "";
      return (wait || t("detail.status.queued")) + why;
    }
    return t("detail.notReached") + why;
  }
  if (status === "failed" && (stage === "merge" || stage in STAGE_ROLE) && !step?.review_decision) return stageFailureReason(view, step) + why;
  const last = (list) => list[list.length - 1];
  switch (stage) {
    case "work": {
      if (deliveryIsCurrent(d, view)) {
        let text = t("detail.delivery", { sha: shortHash(d.delivery.artifact_sha256).slice(0, 7), rev: d.delivery.intent_rev, n: (view.artifacts || []).length });
        const run = workRun(step, view);
        if (run?.role === "reviewer") text += ` · ${runLabel(run)}`;
        // How often the item was delivered and its goal revised (L0-derived; replaces the old rework number).
        return view.deliveries > 1 || view.goal_revisions > 0 ? `${text} · ${t("detail.history", { d: view.deliveries, r: view.goal_revisions })}` : text;
      }
      const n = presentOf(view, stage, step, "run").length;
      return n ? t(n === 1 ? "detail.runs.one" : "detail.runs", { n }) : t("detail.runs.none");
    }
    case "verify": { const p = latestProbes(view); return p.length ? t("detail.probes", { p: p.filter((x) => x.result === "pass").length, n: p.length }) : t("detail.probes.unavailable"); }
    case "review": return (last(presentOf(view, stage, step, "verdict"))?.repair ? t("detail.review.repaired") : humanToken("status", step?.review_decision) || word(status)) + why;
    case "audit": {
      const f = presentOf(view, stage, step, "finding");
      const states = [...new Set(f.map((x) => x.state))].map((state) => humanToken("status", state));
      return f.length ? `${t(f.length === 1 ? "detail.findings.one" : "detail.findings.n", { n: f.length })}, ${states.join("/")}` : t("detail.findings.none");
    }
    case "merge": {
      const s = latestSideEffect(presentOf(view, stage, step, "effect"));
      if (s?.reason === ALREADY_PRESENT) return t("detail.merge.alreadyPresent");
      const landed = s?.state === "committed" && s.result_ref;
      if (view.merge_name) return s ? (landed ? oneLine(s.result_ref, 40) : humanToken("status", s.state)) : t("detail.merge.none");
      return s ? `${humanToken("effect", s.action)} ${landed ? shortHash(s.result_ref).slice(0, 7) : humanToken("status", s.state)}` : t("detail.merge.none");
    }
    default: {
      const [v] = presentOf(view, stage, step, "verdict");
      if (d.state === "confirmed") return outcomeText(view.outcome) || t("detail.confirmed");
      if (v) return humanToken("status", v.decision);
      if (d.state !== "delivered") return t("detail.confirm.none");
      return waitingLabel(view.wait?.for, me, "detail.confirm.waiting");
    }
  }
}

// summaryText is the one line in the head of a stage: where it stands in this round, then how much it lists
// from earlier attempts, so it never says 0 or "none" alone above a list.
function summaryText(view, stage, cell, me) {
  const n = stageParts(view, stage, stepOf(cell, stage)).earlier.length;
  const text = presentText(view, stage, cell, me);
  return n ? [text.replace(/[.。]$/, ""), t("detail.earlier", { n })].filter(Boolean).join(" · ") : text;
}

// stageSummary: the one-line summary of a stage from the item view, for the panel header and the cell preview.
// `cell` is the board cell (its pipeline step), when the caller has one at hand (SPEC: K4 computed state).
export const stageSummary = (view, stage, cell, me) => el("span", { class: "ip-summary", dataset: { stageSummary: stage } }, summaryText(view, stage, cell, me));

// Build names the run that delivered the repair, or the step's worker, else the latest.
function workRun(step, view) {
  const runs = presentOf(view, "work", step, "run");
  const id = view.present?.repair_run_id || step?.run_id;
  return runs.find((r) => r.id === id) || runs.at(-1);
}

function runTone(r) {
  if (r?.outcome) return statusTone(r.outcome, r.outcome === "succeeded" ? "ok" : "danger");
  if (r?.lease_epoch > 0) return tone(word("running"), "l0");
  return tone(t("detail.status.queued"), "warn");
}

function workMeta(step, view) {
  const w = step?.worker;
  const run = workRun(step, view);
  if (run?.role === "reviewer") return "";
  const n = presentOf(view, "work", step, "run").length;
  return [w?.model || run?.model, w?.effort || run?.effort, w?.node_id ? t("detail.node", { id: String(w.node_id).slice(-4) }) : null, n > 1 ? `×${n}` : null].filter(Boolean).join(" · ");
}

function runLabel(r) {
  if (!r) return "";
  const reviewer = r.role === "reviewer";
  const model = reviewer ? r.model || r.runtime : r.model;
  const node = r.node_id ? t("detail.node", { id: String(r.node_id).slice(-4) }) : null;
  return [reviewer && humanToken("run.role", r.role), model, r.effort, node].filter(Boolean).join(" · ");
}

function phraseOf(cell) {
  const h = cell?.headline;
  if (!h?.stage) return "";
  const label = cell.state === "confirmed" ? outcomeText(cell.outcome) || [t(`detail.stage.${h.name || h.stage}`), t("detail.confirmed")].join(" · ") : phrase(cell, principalId(S.ctx.me));
  return [label, h.since ? agoText(h.since) : null].filter(Boolean).join(" · ");
}

// ---- stage bodies ---------------------------------------------------------------------------------------------------------

const row = (...cells) => el("div", { class: "ip-row" }, cells.map((c) => (c instanceof Node ? c : el("span", {}, c))));
const tone = (label, kind) => el("span", { class: `pill pill-${kind}`, dataset: { status: kind } }, label);
const statusTone = (status, kind) => tone(humanToken("status", status), kind);
// Safari can activate a button without focusing it. Give the drawer the actual opener.
const openFromButton = (open) => (event) => {
  event.currentTarget.focus({ preventScroll: true });
  open();
};
// evidence is a 24px icon button (no visible label — section 2.8): the accessible name carries "Evidence".
const evidence = (label, open) => el("button", { type: "button", class: "ip-ev", dataset: { evidence: "" }, "aria-label": label, onclick: openFromButton(open) }, "↗");
// recordLink is a Records-line entry: unlike the bare evidence() icon, each record carries its own visible
// name next to the "↗" glyph -- "intent revisions 2", not a nameless icon with the name hidden
// in aria-label.
const recordLink = (text, open) => el("button", { type: "button", class: "ip-ev ip-record", dataset: { evidence: "" }, onclick: openFromButton(open) },
  el("span", { class: "ip-record-label" }, text), el("span", { "aria-hidden": "true" }, " ↗"));

// ---- CAS artifacts, grouped per run under their stage (view.stage_artifacts, L0-computed) ------------------------

const ARTIFACT_FOLD = 5;
// Logs, acceptance receipts, probe evidence, patches and commits open in the existing viewer;
// every other artifact type offers a download instead (goal item 1).
const TEXT_ARTIFACT_TYPES = new Set(["log", "acceptance_receipt", "test_receipt", "patch", "commit"]);
// A commit opens as the commit L0 renders for the item, every other artifact as its content.
const openArtifactOf = (ctx, view, sha, title) => ctx.openArtifact?.(sha, title,
  (view.artifacts || []).some((a) => a.sha256 === sha && a.type === "commit") ? view.dossier.id : "");

function fmtBytes(n) {
  if (!(n > 0)) return "0 B";
  const units = ["B", "KB", "MB", "GB"];
  let i = 0;
  let v = n;
  while (v >= 1024 && i < units.length - 1) { v /= 1024; i++; }
  return `${i === 0 ? v : v.toFixed(1)} ${units[i]}`;
}

// checkIDFor names the acceptance check an artifact is evidence for, by matching its hash against the
// dossier's own probe results (L3 note: an acceptance receipt must show which check — suite/t1/t2 — it is
// for, not just its type and size).
function checkIDFor(view, sha256) {
  return (view?.probe_results || []).find((p) => p.evidence_sha256 === sha256)?.check_id || "";
}

function mergeRejection(ctx, view, reason) {
  if (!canReadArtifacts(ctx)) return reason;
  const parts = reason.split(/(cas:sha256:[a-f0-9]{64})/g);
  return el("span", {}, ...parts.map((part, i) => {
    if (i % 2 === 0) return part;
    const sha = part.slice("cas:sha256:".length);
    return (view.artifacts || []).some((artifact) => artifact.sha256 === sha)
      ? el("a", { href: `/api/v1/artifacts/${sha}`, onclick: (event) => {
        if (!ctx.openArtifact) return;
        event.preventDefault();
        ctx.openArtifact(sha, part);
      } }, part)
      : part;
  }));
}

// scanWord is the word a row shows for its secret scan; a clean artifact shows a quiet mark instead.
const scanWord = (a) => (a.secret_scan ? humanToken("status", a.secret_scan) : t("detail.artifacts.unscanned"));

// artifactRow is one row of fixed columns: what it is, size, short hash, scan result, action. Every row
// has the same columns, so the rows of all groups of a stage line up (detail.css, .ip-artifact). A receipt
// leads with its check, which tells the receipts of a stage apart where the column is cut.
function artifactRow(a, open, checkID) {
  const what = [checkID, humanToken("artifact", a.type)].filter(Boolean).join(" · ");
  const clean = a.secret_scan === "clean";
  const action = TEXT_ARTIFACT_TYPES.has(a.type)
    ? evidence(t("detail.evidence"), () => open(a))
    : el("a", { class: "ip-artifact-dl", href: `/api/v1/artifacts/${encodeURIComponent(a.sha256)}`, download: "", "aria-label": t("detail.artifacts.download") }, "↓");
  action.title = action.getAttribute("aria-label");
  action.classList.add("ip-artifact-act");
  return el("div", { class: "ip-artifact", dataset: { artifact: a.sha256, rec: "artifact" } },
    el("span", { class: "ip-artifact-what", title: what }, what),
    el("span", { class: "ip-artifact-size mono" }, a.type === "commit" ? "" : fmtBytes(a.size)),
    el("span", { class: "ip-artifact-hash mono" }, shortHash(a.sha256)),
    el("span", { class: "ip-artifact-scan", dataset: { scan: a.secret_scan || "none" }, title: scanWord(a) },
      ...(clean ? [el("span", { "aria-hidden": "true" }, "✓"), el("span", { class: "sr-only" }, scanWord(a))] : [tone(scanWord(a), "warn")])),
    action);
}

function foldDetails(attrs, label, children) {
  const sum = el("summary", {}, label);
  const det = el("details", attrs, sum, el("div", { class: "ip-part" }, ...children));
  sum.addEventListener("click", (e) => { e.preventDefault(); reveal(det, undefined, { symmetric: true }); });
  return det;
}

// artifactGroup renders one run's artifacts under a heading that names the run as L0 gave it (role,
// attempt, time), collapsing past ARTIFACT_FOLD behind a disclosure.
function artifactGroup(g, open, view) {
  const rows = g.artifacts.map((a) => artifactRow(a, open, checkIDFor(view, a.sha256)));
  const head = el("p", { class: "muted small ip-artifact-run" }, [
    g.role && humanToken("run.role", g.role),
    g.attempt && t("detail.artifacts.attempt", { n: g.attempt }),
    g.at && el("time", { datetime: g.at, title: fmtTime(g.at) }, agoText(g.at, view.as_of)),
  ].filter(Boolean).flatMap((part, i) => (i ? [" · ", part] : [part])));
  const rest = rows.splice(ARTIFACT_FOLD);
  return el("div", { class: "ip-artifact-group", dataset: { artifactGroup: g.run_id } }, head, ...rows,
    rest.length ? foldDetails({ class: "ip-fold" }, t("detail.artifacts.more", { n: rest.length }), rest) : null);
}

function canReadArtifacts(ctx) {
  const auth = ctx.me?.auth;
  return !auth?.scope?.invite_only && ["human", "l3"].includes(auth?.principal?.kind);
}

function canOpenTranscript(ctx, artifact) {
  return artifact.type === "log" && /^[a-f0-9]{64}$/.test(artifact.sha256) &&
    ["clean", "redacted"].includes(artifact.secret_scan) &&
    Boolean(ctx.openArtifact) && canReadArtifacts(ctx);
}

// artifactsBlock lists the artifacts of one part of a stage, one group per run, in the order L0 gave
// them in view.stage_artifacts (K4). The scan column is wide only in a stage where a row needs a word.
function artifactsBlock(ctx, view, stage, entries) {
  if (!entries.length) return [];
  const ofStage = (view.stage_artifacts || []).filter((g) => g.stage === stage);
  const groups = ofStage.map((g) => ({ ...g, artifacts: entries.filter((e) => e.run === g.run_id).map((e) => e.rec) })).filter((g) => g.artifacts.length);
  const open = (a) => openArtifactOf(ctx, view, a.sha256, humanToken("artifact", a.type));
  const words = ofStage.some((g) => g.artifacts.some((a) => a.secret_scan !== "clean"));
  return [el("div", { class: "ip-artifacts", dataset: { artifacts: stage, scanWords: String(words) } }, ...groups.map((g) => artifactGroup(g, open, view)))];
}

function askLabel(ask, me) {
  if (!ask.supervisor_since) return waitingLabel(ask.addressee, me, "detail.needsYou");
  const label = t("inbox.withSupervisor");
  return ask.addressee && ask.addressee !== me ? `${label} · ${ask.addressee}` : label;
}

// partRows renders the records of one part of a stage. Each record's first row carries data-rec, so the
// rows shown can be counted against the heading of the part.
function partRows(ctx, item, stage, step, entries, present) {
  const view = item.view;
  const d = view.dossier;
  const art = (sha, title) => evidence(t("detail.evidence"), () => openArtifactOf(ctx, view, sha, title));
  const of = (kind) => entries.filter((e) => e.kind === kind).map((e) => e.rec);
  const lastRun = present ? workRun(step, view) : null;
  const latestEffect = latestSideEffect(of("effect"));
  const workRunRow = (r) => {
    const delivered = r === lastRun && deliveryIsCurrent(d, view);
    const transcript = (view.stage_artifacts || []).find((g) => g.run_id === r.id)?.artifacts?.find((a) => canOpenTranscript(ctx, a));
    const label = t("detail.attempts.transcript");
    return [row(...[
      runLabel(r),
      delivered && canReadArtifacts(ctx) && art(d.delivery.artifact_sha256, t("detail.delivery", { sha: shortHash(d.delivery.artifact_sha256).slice(0, 7), rev: d.delivery.intent_rev, n: (view.artifacts || []).length })),
      transcript ? recordLink(label, () => ctx.openArtifact?.(transcript.sha256, label)) : r === lastRun && el("span", { class: "muted small" }, t("detail.runs.noTranscript")),
      delivered ? statusTone("succeeded", "ok") : runTone(r),
    ].filter(Boolean))];
  };
  const auditRunRow = (r) => [el("div", { class: "ip-row ip-audit-run", dataset: { auditRun: r.id } }, el("span", {}, runLabel(r)), runTone(r))];
  const checkRow = (p) => {
    const c = (d.intent?.acceptance || []).find((x) => x.id === p.check_id);
    const id = c?.id || p.check_id;
    const { text, mono } = checkPhrase(c);
    return [el("div", { class: "ip-row ip-probe" },
      el("span", { class: "ip-probe-label", title: `${id} — ${text}` }, `${id} — `, mono ? el("code", { class: "ip-probe-spec" }, text) : text),
      statusTone(p.result, p.result === "pass" ? "ok" : p.result === "fail" ? "danger" : "warn"),
      p.evidence_sha256 ? art(p.evidence_sha256, c?.spec || "") : el("span", {}))];
  };
  const reviewRows = (v) => [
    row(statusTone(v.decision, v.decision === "approve" ? "ok" : "warn"), (v.findings || []).length ? "" : oneLine(v.reason || "", 100)),
    ...(v.findings || []).map((f) => el("div", { class: "ip-row ip-finding", dataset: { review: f.blocks ? "blocked" : "noted" } },
      el("span", { title: f.scenario }, `${humanToken("detail.review.reach", f.reach)} · ${humanToken("detail.review.effect", f.effect)} — ${oneLine(f.scenario, 90)} (${f.location})`),
      tone(t(f.blocks ? "detail.review.blocked" : "detail.review.noted"), f.blocks ? "warn" : "l0"))),
    ...(v.repair ? [el("div", { class: "ip-row ip-finding", dataset: { review: "repaired" } },
      el("span", {}, t("detail.review.wrote", { model: v.repair.model, files: v.repair.files.map((f) => `${f.path} +${f.added} −${f.deleted}`).join(", ") }),
        v.repair.unseen ? ` ${t("detail.review.unseen")}` : ""),
      tone(t("detail.review.repaired"), "warn"))] : []),
  ];
  const humanVerdictRow = (v) => [el("div", { class: "ip-row ip-verdict", dataset: { decision: v.decision } },
    statusTone(v.decision, v.decision === "approve" ? "ok" : "warn"), el("span", { class: "muted small mono" }, v.created_at ? agoText(v.created_at, view.as_of) : ""),
    el("span", {}, v.principal ? principal(v.principal) : ""), el("span", {}, oneLine(v.reason || "", 100)))];
  const findingRow = (f) => {
    const open = f.state === "open" && ctx.isHuman && view.allowed_actions?.includes("acknowledge");
    const go = (name) => act(ctx, item, name, { finding: f });
    return [el("div", { class: "ip-row ip-finding", dataset: { finding: f.state } },
      el("span", {}, `${f.severity} ${humanToken("status", f.category)} — ${oneLine(f.recommended_action || "", 90)}`), statusTone(f.state, f.state === "open" ? "warn" : "ok"),
      open ? el("span", { class: "ip-finding-actions" },
        el("button", { type: "button", class: "btn btn-ghost btn-sm", dataset: { finding: "acknowledge" }, onclick: () => go("acknowledge") }, t("action.finding.acknowledged")),
        el("button", { type: "button", class: "btn btn-ghost btn-sm", dataset: { finding: "dismiss" }, onclick: () => go("dismiss") }, t("action.finding.dismissed"))) : null)];
  };
  const mergeTarget = (rawTarget) => {
    const raw = String(rawTarget || "");
    const m = raw.match(/^(.*)@([0-9a-f]{8,})$/i);
    const base = (m ? m[1] : raw).replace(/^(?:id-[A-Z2-7]+:)?refs\/heads\//, "");
    return oneLine(m ? `${base}@${m[2].slice(0, 7)}` : base, 60);
  };
  const effectRows = (s) => {
    if (s.reason === ALREADY_PRESENT) return [row(t("detail.merge.alreadyPresent"))];
    const dec = (view.decisions || []).at(-1)?.decision;
    const allowed = dec ? t(dec.disposition?.kind === "Proceed" ? "detail.merge.allowed" : "detail.merge.decided", { policy: dec.policy_version || "policy", kind: humanToken("status", String(dec.disposition?.kind || "").toLowerCase()) }) : "";
    const done = s.state === "committed", bad = s.state === "fence_rejected" || s.state === "outcome_unknown";
    const target = mergeTarget(s.target);
    const line = view.merge_name ? (done ? t("detail.publish.done", { target, version: oneLine(s.result_ref, 40) }) : target)
      : done && s.action === "merge" && s.result_ref ? t(s === latestEffect ? "detail.merge.target" : "detail.merge.done", { target, sha: shortHash(s.result_ref).slice(0, 7) }) : `${humanToken("effect", s.action)} ${target}`;
    const stRow = row([line, allowed].filter(Boolean).join(" · "), done ? "" : statusTone(s.state, bad ? "danger" : "warn"), s.irreversible && !view.merge_name ? (bad ? statusTone("irreversible", "danger") : tone(t("detail.merge.push", { target }), "muted")) : "");
    return s.state === "fence_rejected" && s.reason ? [stRow, row(mergeRejection(ctx, view, s.reason))] : [stRow];
  };
  const askRow = (a) => [row(tone(askLabel(a, principalId(ctx.me)), a.supervisor_since ? "muted" : "warn"),
    el("span", { style: { overflowWrap: "anywhere" } }, oneLine(a.question, 110),
      askRoutingText(a) && el("span", { class: "muted small" }, " · ", askRoutingText(a))))];
  const render = {
    run: stage === "work" ? workRunRow : auditRunRow, check: checkRow, verdict: stage === "review" ? reviewRows : humanVerdictRow,
    finding: findingRow, effect: effectRows, ask: askRow,
  };
  const rows = entries.filter((e) => e.kind !== "artifact").flatMap((e) => {
    const nodes = render[e.kind](e.rec);
    nodes[0].dataset.rec = e.kind;
    return nodes;
  });
  return [...rows, ...artifactsBlock(ctx, view, stage, entries.filter((e) => e.kind === "artifact"))];
}

// stageBody shows the two parts of a stage apart: this delivery (this round while there is none) and the
// earlier attempts. Each heading counts the records of its own part.
function stageBody(ctx, item, stage, step, { present, earlier }) {
  const view = item.view;
  const body = stage === "confirm" && reached(step) ? notesAfterDelivery(view) : [];
  if (present.length && earlier.length) {
    body.push(el("p", { class: "ip-label", dataset: { part: "present" } },
      t(deliveryIsCurrent(view.dossier, view) ? "detail.part.delivery" : "detail.part.round", { n: present.length })));
  }
  body.push(...partRows(ctx, item, stage, step, present, true));
  if (earlier.length) {
    body.push(foldDetails({ class: "ip-fold", dataset: { earlierRound: "" } },
      t("detail.part.earlier", { n: earlier.length }),
      partRows(ctx, item, stage, step, earlier, false)));
  }
  if (body.length || step?.status === "pending" || ["review", "audit", "merge"].includes(stage)) return body;
  return [el("p", { class: "muted small" }, t(stage === "confirm" && item.state === "confirmed" ? "detail.confirm.landedNoVerdict" : "detail.nothing"))];
}

// ---- Attempts: every attempt of the item, folded retries included (SPEC §2.6, §14.1) ------------------------------
// view.attempts is already in order (earlier folded dossiers first, this item's own attempts last); folded ones
// carry folded_from, the handle of the dossier they came from.

const ATTEMPTS_COLLAPSED = 3;

function attemptRun(a, view) {
  const ids = a.run_ids || [];
  return (view.runs || []).find((r) => ids.includes(r.id))
    || (a.folded_from ? (view.folded_runs || []).find((r) => ids.includes(r.id)) : undefined);
}

function attemptWorker(a, view) {
  return runLabel(attemptRun(a, view));
}

function attemptWhen(a, view) {
  const run = attemptRun(a, view);
  const at = run?.ended_at || run?.leased_at || run?.queued_at;
  return at ? agoText(at) : "";
}

function attemptOutcome(a) {
  return a.verification?.result || a.failure_class || "";
}

// attemptTranscript finds this attempt's node-local run transcript, if one was uploaded: the
// log-type artifact among its artifact_hashes (SPEC §9.1, §11.3). Every other artifact type
// already has its own evidence link (delivery, probe); the transcript's is here.
function attemptTranscript(ctx, a, view) {
  const hashes = new Set(a.artifact_hashes || []);
  return (view.artifacts || []).find((art) => hashes.has(art.sha256) && canOpenTranscript(ctx, art));
}

// attemptApproachLine renders a one-line excerpt of this attempt's raw approach text (inline
// `code` spans rendered, not shown as literal backticks — SPEC detail polish), omitted when the
// worker reported none (K7: a missing measurement stays absent, never a placeholder).
const ATTEMPT_APPROACH_NOT_REPORTED = "not reported"; // mirrors domain.AttemptApproachNotReported

function attemptApproachLine(a) {
  const raw = String(a.approach || "").trim();
  if (!raw || raw === ATTEMPT_APPROACH_NOT_REPORTED) return null;
  return el("p", { class: "ip-attempt-approach muted small" }, el("strong", {}, t("detail.attempts.workerReport")), " ", ...renderInlineCode(raw));
}

function attemptRow(ctx, a, view, n) {
  const label = a.folded_from ? t("detail.attempts.folded", { n, handle: a.folded_from }) : t("detail.attempts.n", { n });
  const outcome = attemptOutcome(a);
  const transcript = attemptTranscript(ctx, a, view);
  // .ip-attempt-worker truncates the model/node part at phone width (section 2.8) so the row never wraps.
  const cells = el("div", { class: "ip-row ip-attempt-cells" },
    el("span", {}, label), el("span", { class: "ip-attempt-worker" }, attemptWorker(a, view)),
    outcome ? statusTone(outcome, outcome === "pass" ? "ok" : outcome === "fail" ? "danger" : "warn") : el("span", {}),
    el("span", {}, attemptWhen(a, view)), el("span", { class: "muted small" }, t("common.revision", { rev: a.intent_rev })),
    transcript && evidence(t("detail.attempts.transcript"), () => ctx.openArtifact(transcript.sha256, t("detail.attempts.transcript"))));
  return el("div", { class: "ip-attempt", dataset: { attempt: String(n) } }, cells, attemptApproachLine(a));
}

// attemptsBlock collapses to the latest ATTEMPTS_COLLAPSED attempts; earlier ones (including folded retries) sit
// behind a <details> disclosure, one tap away.
function attemptsBlock(ctx, view) {
  const attempts = view.attempts || [];
  if (!attempts.length) return [];
  const rows = attempts.map((a, i) => attemptRow(ctx, a, view, i + 1));
  const latest = rows.slice(-ATTEMPTS_COLLAPSED);
  const earlier = rows.slice(0, -ATTEMPTS_COLLAPSED);
  return [
    el("h3", { class: "ip-label" }, t("detail.attempts.title")),
    ...(earlier.length ? [foldDetails({ class: "ip-attempts-earlier" }, t("detail.attempts.more", { n: earlier.length }), earlier)] : []),
    ...latest,
  ];
}

// messageRow shows one live `teuet say` note and, once the running adapter answered it, the reply
// directly beneath it (SPEC inject protocol addendum: the reply appears beside its message).
function messageRow(m) {
  return el("div", { class: "ip-row ip-message", dataset: { message: m.id } },
    el("p", { class: "ip-message-text" }, m.payload?.note || ""),
    m.reply ? el("p", { class: "ip-message-reply", dataset: { reply: m.id } }, m.reply) : null);
}

// renderMessagesSection builds the dossier's live say notes, oldest first, each with its reply
// (if any) right beneath it, or null when there are none: like .ip-change, the section itself
// only exists in the DOM once there is something to show, so it never shifts the fixed
// intro/pipeline/goal/attempts/records order (SPEC inject protocol addendum).
function renderMessagesSection(view) {
  const messages = view.live_messages || [];
  if (!messages.length) return null;
  return el("section", { class: "ip-messages", dataset: { section: "messages" } },
    el("h3", { class: "ip-label" }, t("detail.messages.title")), ...messages.map(messageRow));
}

// ---- Requirement, Design and Feedback: present only with a note or a defect behind them --------------------------------

const noteCache = new Map(); // artifact sha256 -> its text, fetched once through the existing artifact route
function noteText(sha256) {
  if (!noteCache.has(sha256)) noteCache.set(sha256, getArtifact(sha256).then((a) => a.text).catch(() => null));
  return noteCache.get(sha256);
}

// ensureNoteSection creates the section once (inserted right before `before`) and reuses it after that.
function ensureNoteSection(stage, before) {
  let sec = $(`[data-stage="${stage}"]`);
  if (sec) return sec;
  sec = el("section", { class: "ip-stage ip-note", dataset: { stage } },
    el("div", { class: "ip-stage-head" }, el("span", { class: "ip-glyph", dataset: { status: "pending" } }, GLYPH.pending), el("span", { class: "ip-word" }, t(`detail.stage.${stage}`))),
    el("div", { class: "ip-stage-body" }));
  before.before(sec);
  return sec;
}

// paintNote fills one Requirement/Design/Feedback section from the board cell's pipeline step alone: the note
// text (fetched by hash through the artifact route) and, when the step's `from` is set, the upstream item it
// belongs to. A step with neither a note nor a `from` reports the upstream item's own live status instead.
function paintNote(sec, cell, stage) {
  const st = stepOf(cell, stage) || {};
  if (!changed(sec, st)) return;
  const status = st.status || "pending";
  sec.dataset.status = status;
  const glyph = sec.querySelector(".ip-glyph");
  glyph.dataset.status = status;
  glyph.textContent = GLYPH[status] || GLYPH.pending;
  glyph.setAttribute("aria-label", word(status));
  const bodyEl = sec.querySelector(".ip-stage-body");
  sec.querySelector(".ip-word").textContent = t(`detail.stage.${stage}`);
  if (!changed(bodyEl, st.from, st.artifacts, st.design_by, st.review_decision, st.review_reason)) return;
  bodyEl.replaceChildren();
  if (st.from) bodyEl.append(el("p", { class: "ip-note-from muted small" }, t("detail.note.from", { handle: st.from })));
  if (st.design_by) {
    const byKey = `detail.design.by.${st.design_by}`;
    const byText = t(byKey) !== byKey ? t(byKey) : t("detail.design.by", { by: st.design_by });
    bodyEl.append(el("p", { class: "ip-design-by muted small" }, byText));
  }
  if (st.artifacts?.length) {
    for (const sha of st.artifacts) {
      const p = el("p", { class: "ip-note-text" }, t("detail.note.loading"));
      bodyEl.append(p);
      noteText(sha).then(text => changeHeight(p, () => { p.textContent = text ?? t("detail.note.unavailable"); }));
    }
  } else if (!st.from && !st.design_by && !st.review_decision) {
    bodyEl.append(el("p", { class: "muted small" }, t("detail.nothing")));
  }
  if (st.review_decision) {
    const revKey = `detail.design.review.${st.review_decision}`;
    const revText = t(revKey) !== revKey ? t(revKey) : t("detail.design.review", { decision: st.review_decision });
    bodyEl.append(el("p", { class: "ip-design-review small" }, revText));
  }
  if (st.review_reason) {
    bodyEl.append(el("p", { class: "ip-design-reason muted small" }, st.review_reason));
  }
}

// syncNoteSections keeps exactly the sections the cell's pipeline carries, in order: Requirement, Design before
// Work; Feedback after Confirm.
function syncNoteSections(cell) {
  const have = (stage) => (cell?.pipeline || []).some((p) => p.stage === stage);
  if (have("design")) paintNote(ensureNoteSection("design", $('[data-stage="work"]')), cell, "design");
  else $('[data-stage="design"]')?.remove();
  if (have("requirement")) paintNote(ensureNoteSection("requirement", $('[data-stage="design"]') || $('[data-stage="work"]')), cell, "requirement");
  else $('[data-stage="requirement"]')?.remove();
  if (have("feedback")) paintNote(ensureNoteSection("feedback", $(".ip-goal")), cell, "feedback");
  else $('[data-stage="feedback"]')?.remove();
}

// ---- History: the dossier's audit trail, read lazily once the collapsible section opens (goal item 2) ------------

const HISTORY_PAGE = 15;

// fmtChangeValue reads one FieldChange side (JSON-encoded) as a short display string; a value too
// long to show inline (goal item 2: "when small") is signalled by returning null.
function fmtChangeValue(raw) {
  if (raw === undefined || raw === null) return "–";
  let v;
  try { v = JSON.parse(raw); } catch { v = raw; }
  const s = typeof v === "string" ? v : JSON.stringify(v);
  return s.length <= 40 ? s : null;
}

// historyRow shows one audit event in plain words: when, what kind (humanized, not the raw
// snake_case EventKind), who, and — only for small values — the changed fields' before→after.
function historyRow(e, steerTexts) {
  const text = e.kind === "steer.applied" && steerTexts.get(e.entity_id);
  const changes = (e.detail?.changes || [])
    .map((c) => ({ field: c.field, before: fmtChangeValue(c.before), after: fmtChangeValue(c.after) }))
    .filter((c) => c.before !== null && c.after !== null)
    .slice(0, 4);
  const parts = [];
  if (e.detail?.reason_code) parts.push(humanToken("status", e.detail.reason_code));
  if (changes.length) parts.push(changes.map((c) => `${c.field}: ${c.before} → ${c.after}`).join("; "));
  return el("div", { class: "ip-row ip-history-row", dataset: { event: e.event_id } },
    el("span", { class: "muted small mono", title: e.at }, e.at ? agoText(e.at) : ""),
    el("span", { class: "ip-history-kind" }, String(e.kind || "").replace(/_/g, " ")),
    el("span", { class: "muted small" }, e.actor ? principal(e.actor) : ""),
    parts.length ? el("span", { class: "ip-history-changes muted small" }, parts.join(" · ")) : null,
    text ? el("span", { class: "ip-history-text" }, text) : null);
}

// renderHistoryRows folds every event but the latest HISTORY_PAGE behind a disclosure, same
// convention as attemptsBlock's earlier-attempts fold (goal item 2: "paging for long histories").
function renderHistoryRows(rows, steers) {
  const texts = new Map(steers.map(s => [s.id, s.text]));
  const items = rows.map(e => historyRow(e, texts));
  if (items.length <= HISTORY_PAGE) return items;
  const earlier = items.slice(0, -HISTORY_PAGE), latest = items.slice(-HISTORY_PAGE);
  return [foldDetails({ class: "ip-fold" }, t("detail.history.more", { n: earlier.length }), earlier), ...latest];
}

// historySection builds the collapsible History block; its audit rows are fetched only once it is
// opened, and only the first time (goal: "load evidence lazily when its section opens").
function historySection(view) {
  const summary = el("summary", {}, t("detail.history.count", { n: view.evidence?.event_ids?.length || 0 }));
  const body = el("div", { class: "ip-history-body" });
  const details = el("details", { class: "ip-history", dataset: { history: "" } }, summary, body);
  let request;
  const load = () => {
    if (request) return;
    if (!body.childElementCount) body.replaceChildren(el("p", { class: "muted small" }, t("detail.history.loading")));
    const pending = request = getAudit({ dossier_id: view.dossier.id });
    pending.then((rows) => {
      if (!details.isConnected || pending !== request) return;
      summary.textContent = t("detail.history.count", { n: rows.length });
      const content = rows.length ? renderHistoryRows(rows, view.steer_texts || []) : [el("p", { class: "muted small" }, t("detail.history.empty"))];
      changeHeight(details, () => replaceRows(body, content));
    }).catch(() => {
      if (details.isConnected && pending === request) {
        changeHeight(details, () => body.replaceChildren(el("p", { class: "muted small" }, t("detail.history.unavailable"))));
      }
    });
  };
  details.refresh = (next) => {
    view = next;
    summary.textContent = t("detail.history.count", { n: view.evidence?.event_ids?.length || 0 });
    request = null;
    if (details.open) load();
  };
  summary.addEventListener("click", (e) => {
    e.preventDefault();
    if (!details.open) load();
    reveal(details, undefined, { symmetric: true });
  });
  details.addEventListener("toggle", () => { if (details.open) load(); });
  return details;
}

// ---- the panel -----------------------------------------------------------------------------------------------------------

const S = { ctx: null, handle: "", stage: "", panel: null, scrim: null, bar: null, layer: null, syncRoute: true, seq: 0, pushed: false, closing: false, full: false, opener: null, entry: null, sig: "", off: [], order: [] };
const phone = () => !!globalThis.matchMedia?.("(max-width: 640px)").matches;

// Three segments identify an item handle even before the board arrives. IDs
// need a cell match to distinguish them from Objective and Key Result routes.
const isItemHandle = (handle) => handle.split(".").length >= 3;

const currentCell = () => S.entry?.cell || partial.get(S.handle)?.cell;

function itemRoute(cell = currentCell()) {
  const m = location.hash.match(/^#\/work\/([^/?]+)(?:\?(.*))?$/);
  if (!m) return null;
  const handle = decodeURIComponent(m[1]);
  if (!isItemHandle(handle) && !sameItem(cell, handle) && !locate(boardSnapshot(), handle)) return null;
  const q = new URLSearchParams(m[2] || "");
  return { handle, stage: q.get("stage") || "", full: q.get("full") === "1" };
}

function hashFor(handle, stage, full) {
  const q = new URLSearchParams();
  if (stage) q.set("stage", stage);
  if (full) q.set("full", "1");
  return `#/work/${encodeURIComponent(handle)}${q.size ? `?${q}` : ""}`;
}

// ctxLink is one context line: a pill with the Objective/KR handle and its title, carrying a real route to
// that Objective or Key Result (goal item 2: #/work/<handle> for it, not href="#") so a reader can copy or
// open it in a new tab; a plain click instead takes the fast path, scrolling the tree in place to the node the
// board already keys as `${kind}:${id}` (section 2.8), without leaving the item it was opened from.
function ctxLink(kind) {
  return el("a", { href: "#", class: `ip-ctx-link ip-ctx-${kind}`, dataset: { ctx: kind }, onclick: (e) => {
    if (e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return; // let the browser open a new tab itself
    e.preventDefault();
    scrollTree(e.currentTarget.dataset.target);
  } },
    el("span", { class: "ip-ctx-pill mono" }), el("span", { class: "ip-ctx-title" }));
}

function build() {
  const phoneMode = phone();
  const head = el("header", { class: "ip-head", dataset: { itemHead: "" } },
    el("span", { class: "ip-grabber", "aria-hidden": "true", title: t("detail.grabber") }),
    el("div", { class: "ip-navrow" },
      el("button", { type: "button", class: "ip-btn ip-step", dataset: { step: "prev" }, "aria-label": t("detail.prev"), title: t("detail.prev"), onclick: () => stepItem(-1) }, "‹"),
      el("span", { class: "ip-pos", dataset: { pos: "" } }),
      el("button", { type: "button", class: "ip-btn ip-step", dataset: { step: "next" }, "aria-label": t("detail.next"), title: t("detail.next"), onclick: () => stepItem(1) }, "›"),
      el("span", { class: "ip-gap" }),
      el("button", { type: "button", class: "ip-btn", dataset: { expand: "" }, "aria-label": t("detail.expand"), title: t("detail.expand"), onclick: toggleFull }, "⤢"),
      el("button", { type: "button", class: "ip-btn", dataset: { close: "" }, "aria-label": t("detail.close"), title: t("detail.close"), onclick: () => closeItem() }, "×")),
    el("nav", { class: "ip-context", dataset: { context: "" } }, ctxLink("o"), ctxLink("kr")));
  const body = el("div", { class: "ip-body", dataset: { itemBody: "" } },
    el("div", { class: "ip-intro" },
      el("p", { class: "ip-handle mono muted small", dataset: { itemHandle: "" } }),
      el("h2", { class: "ip-title", id: "ip-title", tabindex: "-1", dataset: { itemTitle: "" } }),
      el("p", { class: "ip-phrase", dataset: { phrase: "" } }),
      el("div", { class: "ip-return", dataset: { itemReturn: "" } }),
      el("div", { dataset: { itemConflict: "" } })), ...content());
  const panel = el("aside", { class: "item-panel", role: "dialog", tabindex: "-1", "aria-modal": phoneMode ? "true" : "false", "aria-labelledby": "ip-title", dataset: { itemPanel: "", mode: phoneMode ? "sheet" : "panel" } }, head, body);
  const scrim = phoneMode ? el("div", { class: "ip-scrim", dataset: { itemScrim: "" } }) : null;
  return { panel, scrim, head, body };
}

function content() {
  return [
    el("div", { class: "ip-pipeline", dataset: { section: "pipeline" } },
      el("div", { class: "ip-rail", "aria-hidden": "true" }),
      STAGES.map((s) => el("section", { class: "ip-stage", dataset: { stage: s } },
        el("button", { type: "button", class: "ip-stage-head", "aria-expanded": "true", onclick: (e) => toggleStage(e.currentTarget) },
          el("span", { class: "ip-glyph", dataset: { status: "pending" } }, GLYPH.pending),
          el("div", { class: "ip-head-main" }, el("span", { class: "ip-word" }, t(`detail.stage.${s}`)), el("span", { class: "ip-meta" })),
          el("span", { class: "ip-dur mono" })),
        el("div", { class: "ip-stage-body" })))),
    el("section", { class: "ip-goal", dataset: { section: "goal" } }),
    el("section", { class: "ip-attempts", dataset: { section: "attempts" } }),
    el("section", { class: "ip-records", dataset: { section: "records" } })];
}

// scrollTree jumps to the Objective/KR node the Work tree already keys as `o:<id>`/`kr:<id>` (lib/tree.js), when
// that tree happens to be in the document (the Work page beside the panel); elsewhere this is a quiet no-op. A KR
// target unfolds first so its heading is visible even after the reader collapsed it.
function scrollTree(target) {
  if (!target) return;
  const node = document.querySelector(`[data-key="${CSS.escape(target)}"]`);
  if (!node) return;
  if (target.startsWith("kr:")) {
    unfoldKR(node);
    return scrollToAndFlash(node.querySelector(".kr-band") || node);
  }
  const row = S.entry?.cell?.dossier_id && node.querySelector(`[data-key="w:${CSS.escape(S.entry.cell.dossier_id)}"]`);
  scrollToAndFlash(row || node);
}

// stepItem moves to the previous/next item in the current KR (cancelled rows already excluded from S.order),
// replacing the URL without closing the panel or replaying the open animation (section 2.8).
function stepItem(dir) {
  const i = S.order.findIndex((c) => c.handle === S.handle);
  const next = i < 0 ? null : S.order[i + dir];
  // The current entry already carries this KR's Objective/KR and the full order; stepping within it needs no
  // board lookup at all, board fetch included (R1).
  if (next) openItem(S.ctx, next.handle, "", false, { cell: next, objective: S.entry?.objective, kr: S.entry?.kr, order: S.order });
}

const $ = (sel) => S.panel?.querySelector(sel);
// shownStages leaves out the merge stage of an item without an outside target (paintContent hides it).
const shownStages = () => STAGES.filter((s) => !$(`[data-stage="${s}"]`)?.hidden);

function toggleStage(btn) {
  const open = btn.getAttribute("aria-expanded") !== "true";
  btn.setAttribute("aria-expanded", String(open));
  reveal(btn.nextElementSibling, open, { symmetric: true });
}

function toggleFull() {
  setFull(!S.full);
  setURL(S.handle, S.stage, S.full, true);
}

function setFull(full) {
  const panel = S.panel;
  S.full = full;
  const before = panel.offsetWidth;
  panel.dataset.full = document.body.dataset.itemFull = full ? "1" : "";
  if (panel.dataset.mode === "sheet") return;
  // Lay out the wide panel once. The clip and the content move together; the right-hand buttons stay where they are.
  if (S.width) return S.width.forEach(a => a.reverse());
  const dx = Math.abs(panel.offsetWidth - before);
  const move = (node, narrow, wide) => animate(node, full ? [narrow, wide] : [wide, narrow], { dur: DUR.move, easing: "ease-in-out" });
  const shift = (nodes, x) => [...nodes].map(n => move(n, { translate: `${x}px` }, { translate: "0px" }));
  const clip = move(panel, { clipPath: `inset(0 0 0 ${dx}px)` }, { clipPath: "inset(0)" });
  if (!clip) return;
  S.width = [clip, ...shift(panel.children, dx), ...shift(panel.querySelectorAll("[data-expand], [data-close], .ab-gap ~ *"), -dx)];
  panel.dataset.resizing = "";
  clip.onfinish = () => {
    delete panel.dataset.resizing;
    S.width = null;
    paintRail(S.entry?.cell);
  };
}

function setURL(handle, stage, full, replace) {
  const hash = hashFor(handle, stage, full);
  if (location.hash === hash) return;
  if (replace) location.replace(hash);
  else history.pushState(null, "", hash);
}

// paintNav fills the two context lines and the prev/next/position readout from the board's own Objective/KR
// and this KR's row order (section 2.8); it runs on every paint, cell-only or full, since all of this is
// already on the board cell.
function paintNav(ctx) {
  const o = objectiveInfo(ctx), kr = krInfo(ctx);
  const oLink = $('[data-ctx="o"]'), krLink = $('[data-ctx="kr"]');
  oLink.dataset.target = ctx?.objective?.id ? `o:${ctx.objective.id}` : "";
  oLink.href = ctx?.objective?.handle ? hashFor(ctx.objective.handle) : "#";
  oLink.querySelector(".ip-ctx-pill").textContent = o.handle;
  oLink.querySelector(".ip-ctx-title").textContent = o.title;
  patchPlanning(oLink, ctx?.objective);
  const krSeg = kr.handle.split(".").pop() || kr.handle;
  krLink.dataset.target = ctx?.kr?.id ? `kr:${ctx.kr.id}` : "";
  krLink.href = ctx?.kr?.handle ? hashFor(ctx.kr.handle) : "#";
  krLink.querySelector(".ip-ctx-pill").textContent = krSeg;
  krLink.querySelector(".ip-ctx-title").textContent = kr.title;
  patchPlanning(krLink, ctx?.kr);

  S.order = ctx?.order || [];
  const i = S.order.findIndex((c) => c.handle === S.handle);
  const pos = $("[data-pos]"), prev = $('[data-step="prev"]'), next = $('[data-step="next"]');
  pos.textContent = i >= 0 && S.order.length ? t("detail.position", { i: i + 1, n: S.order.length, kr: krSeg }) : "";
  prev.disabled = i <= 0;
  next.disabled = i < 0 || i >= S.order.length - 1;
}

// paintRail draws one rail segment between each pair of consecutive stage icons, centred on their measured
// glyph column and stopping at each icon's own edge rather than running one long line behind them
// (section 2.8): solid --ok through every consecutively-passed stage from the top, dashed --line through the
// rest, identical on desktop and phone because it is measured, not guessed from fixed offsets.
function paintRail(cell) {
  const rail = $(".ip-rail");
  if (!rail) return;
  const stages = shownStages();
  const glyphs = stages.map((s) => $(`[data-stage="${s}"] .ip-glyph`)).filter(Boolean);
  while (rail.children.length >= glyphs.length && rail.lastChild) rail.lastChild.remove();
  let through = 0;
  for (const s of stages) {
    if ((cell?.pipeline?.find((p) => p.stage === s)?.status || "pending") !== "passed") break;
    through++;
  }
  const base = rail.getBoundingClientRect();
  for (let i = 0; i < glyphs.length - 1; i++) {
    const a = glyphs[i].getBoundingClientRect(), b = glyphs[i + 1].getBoundingClientRect();
    const cx = a.left + a.width / 2 - base.left;
    const seg = rail.children[i] || rail.appendChild(el("div", { class: "ip-rail-seg" }));
    if (seg.dataset.solid !== String(i < through)) seg.dataset.solid = String(i < through);
    seg.style.left = `${cx - 1}px`;
    seg.style.top = `${a.bottom - base.top}px`;
    seg.style.height = `${Math.max(0, b.top - a.bottom)}px`;
  }
}

function paintReturn(ret, asOf) {
  const slot = $("[data-item-return]");
  if (!slot) return;
  if (!ret?.kind) {
    slot.replaceChildren();
    return;
  }
  const head = el("div", { class: "ip-return-head" },
    el("span", { class: "ip-return-kind" }, t(`detail.return.${ret.kind}`)),
    ret.by?.id ? el("span", { class: "muted" }, principal(ret.by)) : null,
    ret.at ? el("span", { class: "muted mono" }, agoText(ret.at, asOf)) : null);
  slot.replaceChildren(head, ret.reason ? el("p", { class: "ip-return-reason" }, ret.reason) : null);
}

// paintShell fills what a board cell already knows: the Objective/KR context, title, phrase, the stage statuses
// and the rail. ctx is a locate() result: { cell, objective, kr, order }.
function paintShell(ctx) {
  if (!S.panel) return;
  const cell = ctx?.cell;
  const handle = S.handle;
  // The title can lead the view. Only bind the panel to the item once its actions and records are ready.
  if (ctx?.view) S.panel.dataset.handle = handle;
  else delete S.panel.dataset.handle;
  // A previous open on this same panel may have hidden the intro for an unknown handle
  // (paintError below); painting a new one always starts from it shown again.
  $(".ip-intro").hidden = false;
  $(".ip-grabber")?.setAttribute("title", t("detail.grabber"));
  for (const [sel, key] of [['[data-step="prev"]', "detail.prev"], ['[data-step="next"]', "detail.next"], ["[data-expand]", "detail.expand"], ["[data-close]", "detail.close"]]) {
    const btn = $(sel);
    if (!btn) continue;
    btn.setAttribute("aria-label", t(key));
    btn.title = t(key);
  }
  if (changed("nav", handle, ctx?.objective, ctx?.kr, ctx?.order?.map(c => c.handle))) paintNav(ctx);
  else S.order = ctx?.order || [];
  if (changed($("[data-item-title]"), handle, cell?.title)) {
    $("[data-item-handle]").textContent = handle;
    $("[data-item-title]").textContent = cell?.title || handle;
  }
  const phrase = $("[data-phrase]");
  const deadline = ctx?.view ? ctx.view.dossier.deadline : cell?.deadline;
  if (changed(phrase, S.panel.dataset.handle, phraseOf(cell), deadline)) {
    paintPanelPhrase(S.panel, phraseOf(cell));
    patchPlanning(phrase, { deadline });
  }
  const ret = ctx?.view?.return || cell?.headline?.return;
  if (changed($("[data-item-return]"), ret)) paintReturn(ret, ctx?.view?.as_of);
  if (!ctx?.view) return;
  for (const s of STAGES) {
    const step = cell?.pipeline?.find((p) => p.stage === s);
    const sec = $(`[data-stage="${s}"]`);
    const status = step?.status || "pending";
    if (!changed(sec, step, cell?.headline?.stage === s, s === "merge" && ctx.view.merge_name)) continue;
    sec.dataset.status = status;
    sec.dataset.current = String(cell?.headline?.stage === s);
    sec.querySelector(".ip-word").textContent = t(`detail.stage.${s === "merge" ? ctx?.view?.merge_name || "merge" : s}`);
    const glyph = sec.querySelector(".ip-glyph");
    glyph.dataset.status = status;
    glyph.textContent = GLYPH[status] || GLYPH.pending;
    glyph.setAttribute("aria-label", word(status));
    if (status === "skipped") sec.querySelector(".ip-meta").textContent = step.skip_reason ? t(`detail.skip.${step.skip_reason}`) : word("skipped");
    const dur = [];
    if (step?.working_seconds != null) dur.push(`${t("run.working")} ${elapsedText(step.working_seconds)}`);
    if (step?.waiting_seconds != null && (step.waiting_seconds > 0 || step.working_seconds == null)) dur.push(`${t("run.waiting")} ${elapsedText(step.waiting_seconds)}`);
    sec.querySelector(".ip-dur").textContent = dur.join(" · ");
  }
  syncNoteSections(cell);
}

function skeletons(height) {
  const slot = el("div", { class: "ip-loading", dataset: { loading: "", skeleton: "" } }, skeleton("detail"));
  if (height) slot.style.height = height + "px";
  $(".ip-intro").after(slot);
}

function showContent() {
  const pipeline = $(".ip-pipeline");
  if (!pipeline.hidden && !pipeline.inert) return;
  $("[data-loading]")?.remove();
  if (pipeline.inert) $("[data-item-body]").replaceChildren($(".ip-intro"), ...content());
  else pipeline.hidden = false;
  S.rail.disconnect();
  S.rail.observe($(".ip-pipeline"));
}

// ---- Files: what an item without a repository delivered, a bundle of untrusted files ------------------------------------

const TEXT_MAX = 512 * 1024;
const IMAGE_TYPES = { png: "image/png", jpg: "image/jpeg", gif: "image/gif", webp: "image/webp" };
const baseName = (path) => path.split("/").pop();

// artifactBody reads an artifact without its "<type>\x001\x00" frame, which the artifact route may already have cut.
async function artifactBody(sha256, type) {
  const bytes = await getArtifactBytes(sha256);
  const frame = new TextEncoder().encode(`${type}\x001\x00`);
  return frame.every((b, i) => bytes[i] === b) ? bytes.subarray(frame.length) : bytes;
}

// filePreview is the node that shows a file in the page, or null when the file can only be downloaded.
function filePreview(path, body) {
  const ext = baseName(path).match(/\.([^.]+)$/)?.[1].toLowerCase() || "";
  if (Object.hasOwn(IMAGE_TYPES, ext)) {
    const url = URL.createObjectURL(new Blob([body], { type: IMAGE_TYPES[ext] }));
    const done = () => URL.revokeObjectURL(url);
    return el("img", { class: "ip-file-image", src: url, alt: path, onload: done, onerror: done });
  }
  if (/^(svg|html?|xhtml)$/.test(ext) || body.length > TEXT_MAX || body.includes(0)) return null;
  let text;
  try { text = new TextDecoder("utf-8", { fatal: true }).decode(body); } catch { return null; }
  return ext === "md" ? renderMarkdown(text) : el("pre", { class: "ip-doc-pre mono" }, text);
}

function saveFile(path, body) {
  const url = URL.createObjectURL(new Blob([body], { type: "application/octet-stream" }));
  el("a", { href: url, download: baseName(path) }).click();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}

// fileRow: the path opens the file in the page, or saves it when the page cannot show it.
function fileRow(file) {
  const view = el("div", { class: "ip-file-view", hidden: true });
  const unavailable = () => changeHeight(view, () => view.replaceChildren(el("p", { class: "muted small" }, t("detail.files.unavailable"))));
  const load = () => artifactBody(file.artifact_sha256, "other");
  const download = () => load().then(body => saveFile(file.path, body)).catch(() => {
    unavailable();
    name.setAttribute("aria-expanded", "true");
    reveal(view, true, { symmetric: true });
  });
  let pending;
  const open = () => {
    const expanded = name.getAttribute("aria-expanded") !== "true";
    name.setAttribute("aria-expanded", String(expanded));
    if (expanded && !pending) {
      view.replaceChildren(el("p", { class: "muted small" }, t("detail.note.loading")));
      pending = load().then((body) => {
        if (!view.isConnected) return;
        const shown = filePreview(file.path, body);
        if (shown) return changeHeight(view, () => view.replaceChildren(shown));
        if (name.getAttribute("aria-expanded") === "true" && !view.closest("[inert]")) saveFile(file.path, body);
        name.setAttribute("aria-expanded", "false");
        reveal(view, false, { animated: false });
        pending = null;
      }).catch(() => {
        unavailable();
        pending = null;
      });
    }
    reveal(view, expanded, { symmetric: true });
  };
  const name = el("button", { type: "button", class: "ip-ev ip-file-path mono", "aria-expanded": "false", onclick: open }, file.path);
  return el("li", { dataset: { file: file.path, artifact: file.artifact_sha256 } },
    el("div", { class: "ip-file-row" }, name, el("span", { class: "muted small tabular ip-file-size" }, fmtBytes(file.size)),
      el("button", { type: "button", class: "btn btn-ghost btn-sm ip-file-dl", dataset: { i18n: "detail.artifacts.download" }, onclick: download }, t("detail.artifacts.download"))),
    view);
}

// syncFiles keeps the section of the current delivery across repaints, so a live update closes no open file.
function syncFiles(ctx, view) {
  const sha = deliveryIsCurrent(view.dossier, view) ? view.delivery_files || view.dossier.delivery?.artifact_sha256 : null;
  const bundle = canReadArtifacts(ctx) && (view.artifacts || []).some((a) => a.sha256 === sha && a.type === "bundle");
  const existing = $(".ip-files");
  if (bundle && existing?.dataset.bundle === sha) return;
  if (!bundle) return existing?.remove();
  const section = existing || el("section", { class: "ip-files", dataset: { section: "files" } },
    el("h3", { class: "ip-label", dataset: { i18n: "detail.files.title" } }, t("detail.files.title")),
    el("ul", { class: "ip-file-list" }));
  if (!existing) $(".ip-intro").after(section);
  section.dataset.bundle = sha;
  artifactBody(sha, "bundle").then(body => {
    if (!section.isConnected || section.inert || section.dataset.bundle !== sha) return;
    const files = JSON.parse(new TextDecoder().decode(body));
    const list = section.querySelector("ul");
    const previous = new Map([...list.children].map(row => [row.dataset.file, row]));
    const rows = files.map(file => {
      const old = previous.get(file.path);
      if (old && old.dataset.artifact === file.artifact_sha256) return old;
      const row = fileRow(file);
      if (old?.querySelector('[aria-expanded="true"]')) row.querySelector(".ip-file-path").click();
      return row;
    });
    list.replaceChildren(...rows);
  }).catch(() => {
    if (section.dataset.bundle !== sha) return;
    delete section.dataset.bundle;
    section.querySelector("ul").replaceChildren(el("li", { class: "muted small" }, t("detail.files.listUnavailable")));
  });
}

// ---- What it did: structured delivery summary + on-demand diff / design reader ------------------------------------------

const patchCache = new Map(); // patch_ref|patch_url -> Promise<string>
const TEST_NAME_RE = /\b(?:(?:Test|Benchmark|Fuzz|Example)[A-Za-z0-9_]+|test_[A-Za-z0-9_]+)\b/g;

function loadPatch(change) {
  const key = change?.patch_ref || change?.patch_url;
  if (!key) return Promise.reject(new Error("patch unavailable"));
  if (!patchCache.has(key)) {
    const req = getPatchText({ patchURL: change.patch_url, patchRef: change.patch_ref });
    patchCache.set(key, req);
    req.catch(() => patchCache.delete(key));
  }
  return patchCache.get(key);
}

function verifiedTests(view) {
  const checks = new Map((view.dossier.intent?.acceptance || []).map((c) => [c.id, c.spec]));
  return latestProbes(view).flatMap((probe) => {
    const spec = checks.get(probe.check_id) || "";
    const name = spec.match(/-run\s+'?"?\^?([\w]+)\$?(?:['"\s]|$)/)?.[1];
    return name && name.match(TEST_NAME_RE)?.[0] === name ? [{ name, result: probe.result }] : [];
  });
}

function renderChangeSection(ctx, view, tests) {
  const ch = view?.change;
  if (!ch || typeof ch !== "object") return null;
  const closeout = ch.closeout || {};
  const origin = String(closeout.changed || "").trim();
  const changed = origin === "Changed on the external system" ? t("detail.change.external") : origin;
  const decision = String(closeout.decision || "").trim();
  const areas = Array.isArray(ch.areas) ? ch.areas.filter((a) => a && a.component) : [];
  const docs = Array.isArray(ch.docs_changed) ? ch.docs_changed.filter(Boolean) : [];
  const canViewPatch = Boolean(ctx?.isHuman && (ch.patch_url || ch.patch_ref));

  if (!changed && !decision && !tests.length && !areas.length && !canViewPatch) {
    return null;
  }

  const children = [el("h3", { class: "ip-label" }, t("detail.change.title"))];
  if (changed) children.push(el("p", { class: "ip-change-lead", dataset: { change: "changed" } }, ...renderInlineCode(changed)));
  if (decision) {
    children.push(el("p", { class: "ip-change-meta", dataset: { change: "decision" } },
      el("span", { class: "ip-change-k" }, t("detail.change.decision")), " ", ...renderInlineCode(decision)));
  }
  if (tests.length) {
    children.push(el("div", { class: "ip-change-evidence", dataset: { change: "evidence" } },
      tests.map(({ name, result: res }) => {
        const cls = res === "pass" ? "ip-change-chip ip-chip-pass" : res === "fail" ? "ip-change-chip ip-chip-fail" : "ip-change-chip";
        const glyph = res === "pass" ? GLYPH.passed : res === "fail" ? GLYPH.failed : "";
        return el("span", { class: cls, dataset: { testChip: name, result: res }, title: name },
          glyph ? el("span", { class: "ip-chip-glyph", "aria-hidden": "true" }, glyph) : null,
          el("span", { class: "ip-chip-name mono" }, name));
      })));
  }

  if (areas.length) {
    const maxChurn = Math.max(1, ...areas.map((a) => Number(a.added || 0) + Number(a.deleted ?? a.removed ?? 0)));
    children.push(el("ul", { class: "ip-change-areas", dataset: { change: "areas" } },
      areas.map((a) => {
        const add = Number(a.added || 0);
        const del = Number(a.deleted ?? a.removed ?? 0);
        const addPct = Math.round((add / maxChurn) * 100);
        const delPct = Math.round((del / maxChurn) * 100);
        return el("li", { class: "ip-area-row", dataset: { area: a.component } },
          el("span", { class: "ip-area-name mono", title: a.component }, a.component),
          el("span", { class: "ip-area-bar", "aria-hidden": "true" },
            addPct > 0 ? el("span", { class: "ip-area-bar-add", style: { width: `${addPct}%` } }) : null,
            delPct > 0 ? el("span", { class: "ip-area-bar-del", style: { width: `${delPct}%` } }) : null),
          el("span", { class: "ip-area-counts mono tabular" },
            add > 0 || del === 0 ? el("span", { class: "ip-count-add" }, `+${add}`) : null,
            del > 0 ? el("span", { class: "ip-count-del" }, `−${del}`) : null));
      })));
  }

  if (canViewPatch) {
    // "View changes" and "Read the design" are two entry points into the same git-style diff
    // view (owner decision, superseding the earlier separate doc reader): both toggle the one
    // diffSlot, fetching the patch at most once. A changed markdown file renders formatted inside
    // its own per-file panel (renderDiffViewer), not as a second tree.
    const diffSlot = el("div", { class: "ip-diff-slot", dataset: { diffSlot: "", patch: ch.patch_ref || ch.patch_url } });
    diffSlot.hidden = true;
    let pending;

    const labelKey = (btn) => btn.dataset.changeAction === "design" ? "detail.change.readDesign" : "detail.change.viewDiff";
    const hideKey = (btn) => btn.dataset.changeAction === "design" ? "detail.change.hideDesign" : "detail.change.hideDiff";
    const buttons = [];
    const toggle = () => {
      const open = buttons[0].getAttribute("aria-expanded") !== "true";
      for (const btn of buttons) {
        btn.setAttribute("aria-expanded", String(open));
        btn.textContent = t(open ? hideKey(btn) : labelKey(btn));
      }
      if (open && !pending) {
        diffSlot.replaceChildren(el("p", { class: "muted small" }, t("detail.change.loading")));
        pending = loadPatch(ch).then((patchText) => {
          if (!diffSlot.isConnected) return;
          const diff = renderDiffViewer(parseUnifiedDiff(patchText));
          changeHeight(diffSlot, () => diffSlot.replaceChildren(diff));
        }).catch(() => {
          changeHeight(diffSlot, () => diffSlot.replaceChildren(el("p", { class: "muted small" }, t("detail.change.unavailable"))));
          pending = null;
        });
      }
      reveal(diffSlot, open, { symmetric: true });
    };

    const diffBtn = el("button", { type: "button", class: "btn btn-ghost btn-sm ip-change-btn", dataset: { changeAction: "diff" }, "aria-expanded": "false", onclick: toggle }, t("detail.change.viewDiff"));
    buttons.push(diffBtn);
    if (docs.length) {
      const docBtn = el("button", { type: "button", class: "btn btn-ghost btn-sm ip-change-btn", dataset: { changeAction: "design" }, "aria-expanded": "false", onclick: toggle }, t("detail.change.readDesign"));
      buttons.push(docBtn);
    }

    children.push(el("div", { class: "ip-change-actions" }, ...buttons), diffSlot);
  }

  return el("section", { class: "ip-change", dataset: { section: "change" } }, ...children);
}

// ---- paintContent fills the loaded view into the sections, then the footer.
const signatures = new Map();

function changed(part, ...data) {
  const key = JSON.stringify([getLang(), ...data]);
  if (signatures.get(part) === key) return false;
  signatures.set(part, key);
  return true;
}

// Match a disclosure by its role within the section, or by its run for artifact groups.
function replaceRows(section, rows) {
  const open = new Set([...section.querySelectorAll("details[open]")].map(d => d.parentNode.dataset.artifactGroup || d.className));
  section.replaceChildren(...rows);
  for (const d of section.querySelectorAll("details")) {
    if (open.has(d.parentNode.dataset.artifactGroup || d.className)) d.open = true;
  }
}

function paintContent(entry) {
  const ctx = S.ctx;
  const { cell, view } = entry;
  const d = view.dossier;
  showContent();
  const pipeline = $(".ip-pipeline");
  const item = { dossier_id: d.id, handle: S.handle, state: d.state, view,
    active: () => pipeline.isConnected && !pipeline.closest("[inert]") };
  const body = $("[data-item-body]");
  const top = body.scrollTop;
  const focused = document.activeElement;
  const box = body.getBoundingClientRect();
  const anchor = S.entry && top ? document.elementFromPoint(box.left + box.width / 2, box.top + 1) : null;
  const offset = anchor?.getBoundingClientRect().top;
  const me = principalId(ctx.me);
  const merge = $('[data-stage="merge"]');
  if (changed("operation", view.operation, view.no_target, view.wait?.for)) {
    merge.hidden = Boolean(view.no_target || view.operation);
    $("[data-operation]")?.remove();
    $("[data-no-target]")?.remove();
    if (view.no_target) merge.after(el("p", { class: "ip-no-target muted small", dataset: { noTarget: "" } }, t("detail.noTarget")));
    if (view.operation) {
      const { place, state } = view.operation;
      const key = `detail.operation.${state}`;
      let label = t(key);
      if (state === "authorization_required") label = waitingLabel(view.wait?.for, me, key);
      if (state === "outcome_unknown") {
        label = t(key, { answer: waitingLabel(view.wait?.for, me, "detail.operation.answer") });
      }
      $('[data-stage="work"]').after(el("p", { class: "ip-no-target muted small", dataset: { operation: state } },
        t("detail.operation", { place, state: label })));
    }
  }
  if (changed("repositories", view.repositories)) {
    pipeline.querySelectorAll("[data-repository]").forEach((line) => line.remove());
    $('[data-stage="work"]').after(...(view.repositories || []).map((r) => el("p", { class: "ip-no-target muted small", dataset: { repository: r.repo_id } },
      [r.name || r.repo_id, t(`detail.repository.${r.state}`), oneLine(r.ref || "", 60), oneLine(r.reason || "", 120)].filter(Boolean).join(" · "))));
  }
  const stays = d.state === "cancelled" || d.state === "parked";
  if (changed("landed", view.landed_commits, stays)) {
    pipeline.querySelectorAll("[data-landed-commit]").forEach((line) => line.remove());
    merge.after(...(view.landed_commits || []).map((c) => el("p", { class: "ip-no-target muted small", dataset: { landedCommit: c.commit } },
      t(stays ? "detail.landed.stays" : "detail.landed.open", { commit: oneLine(c.commit, 12), branch: c.branch }))));
  }
  paintShell(entry);
  syncFiles(ctx, view);
  const conflict = view.conflicts?.some(c => !c.resolved_at);
  if (changed($("[data-item-conflict]"), conflict)) $("[data-item-conflict]").replaceChildren(...(conflict ? [
    el("span", { class: "pill pill-warn", dataset: { steerConflict: "" } }, t("inbox.conflict")),
  ] : []));
  const change = view.return && !deliveryIsCurrent(d, view) ? null : view.change;
  const tests = change && verifiedTests(view);
  if (changed("change", change, tests, ctx.isHuman)) {
    const changeSec = change && renderChangeSection(ctx, view, tests);
    const existingChange = $(".ip-change");
    if (!changeSec) existingChange?.remove();
    else if (!existingChange) pipeline.before(changeSec);
    else {
      const oldDiff = existingChange.querySelector("[data-diff-slot]");
      const newDiff = changeSec.querySelector("[data-diff-slot]");
      if (oldDiff && newDiff && oldDiff.dataset.patch === newDiff.dataset.patch) {
        newDiff.replaceWith(oldDiff);
        changeSec.querySelector(".ip-change-actions").replaceWith(existingChange.querySelector(".ip-change-actions"));
      } else if (oldDiff && !oldDiff.hidden && newDiff) {
        changeSec.querySelector("[data-change-action]").click();
      }
      existingChange.replaceWith(changeSec);
    }
  }
  const checks = d.intent?.acceptance || [];
  const goal = $(".ip-goal");
  const passedIDs = latestProbes(view).filter(p => p.result === "pass").map(p => p.check_id);
  if (changed(goal, d.intent?.goal, checks, view.wait, passedIDs, d.required_capabilities, view.comments, view.tokens)) {
    const expanded = goal.querySelector(".ip-goal-toggle")?.getAttribute("aria-expanded") === "true";
    const goalContent = [el("h3", { class: "ip-label" }, t("detail.goal")), ...goalBlocks(d.intent?.goal || "", expanded)];
    for (const role of ["workers", "reviewers"]) {
      const n = view.tokens?.[role + "_missing"];
      if (!n) continue;
      const value = fmtNum(view.tokens[role] ?? 0, 0);
      const usage = t(n === 1 ? "detail.tokens.one" : "detail.tokens.missing", { value, n });
      goalContent.push(el("p", { class: "muted small" }, t("detail.tokens." + role), " · ", usage));
    }
    if (view.wait) {
      const w = view.wait;
      const wait = [w.detail && waitDetailText(w), w.for && principal({ id: w.for, kind: "human" }), w.since && agoText(w.since, view.as_of),
        w.until ? t("wait.until", { time: fmtTime(w.until) }) : w.until_unavailable && t("wait.noDeadline")];
      goalContent.push(el("p", { class: "muted small", dataset: { wait: "" } }, wait.filter(Boolean).join(" · ")));
    }
    const commandChecks = checks.filter((c) => c.kind === "probe" || c.kind === "mutation");
    if (commandChecks.length) {
      const passed = commandChecks.filter(c => passedIDs.includes(c.id)).length;
      goalContent.push(el("p", { class: "muted small" }, t("detail.acceptance", { n: commandChecks.length, p: passed })));
      const beforeLanding = commandChecks.filter(c => c.before_landing);
      if (beforeLanding.length) {
        goalContent.push(el("p", { class: "muted small" }, t("detail.beforeLanding", { checks: beforeLanding.map(c => c.id).join(", ") })));
      }
    }
    if (d.required_capabilities?.length) {
      goalContent.push(el("p", { class: "muted small", dataset: { routing: "" } }, t("detail.routing", { words: routingWords(d.required_capabilities) })));
    }
    if (view.comments?.length) {
      goalContent.push(el("h3", { class: "ip-label" }, t("detail.comments")),
        el("ul", {}, view.comments.map(c => el("li", {}, c.author, " · ", c.text, " · ",
          t("detail.comment." + (c.decision || "pending")), c.delivery ? " · " + c.delivery : "", c.reason ? " · " + c.reason : ""))));
    }
    goal.replaceChildren(...goalContent);
  }
  if (changed("messages", view.live_messages)) {
    const messagesSec = renderMessagesSection(view);
    const existingMessages = $('[data-section="messages"]');
    if (!messagesSec) existingMessages?.remove();
    else if (existingMessages) existingMessages.replaceWith(messagesSec);
    else $(".ip-attempts").before(messagesSec);
  }
  const attempts = $(".ip-attempts");
  const runs = (view.attempts || []).map(a => attemptRun(a, view));
  const transcripts = (view.attempts || []).map(a => attemptTranscript(ctx, a, view));
  if (changed(attempts, view.attempts, runs, transcripts)) {
    replaceRows(attempts, attemptsBlock(ctx, view));
  }
  for (const s of STAGES) {
    const sec = $(`[data-stage="${s}"]`);
    const bodyEl = sec.querySelector(".ip-stage-body");
    const skipped = sec.dataset.status === "skipped";
    const head = sec.querySelector(".ip-stage-head");
    const step = stepOf(cell, s);
    const parts = stageParts(view, s, step);
    const extra = {
      work: [d.delivery, deliveryIsCurrent(d, view), view.artifacts?.length, view.stage_artifacts?.filter(g => g.stage === s)],
      verify: checks,
      audit: view.allowed_actions,
      merge: [view.merge_name, view.decisions?.at(-1)],
      confirm: [d.state, view.notes_after_delivery],
    }[s];
    if (changed(bodyEl, parts, extra, step?.status, parts.earlier.length && deliveryIsCurrent(d, view))) {
      replaceRows(bodyEl, skipped ? [] : stageBody(ctx, item, s, step, parts));
      head.disabled = skipped;
      reveal(bodyEl, !skipped && head.getAttribute("aria-expanded") === "true", { animated: false });
    }
    if (!skipped) {
      const meta = sec.querySelector(".ip-meta");
      const text = [s === "work" ? workMeta(step, view) : "", summaryText(view, s, cell, me)].filter(Boolean).join(" · ");
      if (meta.textContent !== text) meta.replaceChildren(el("span", {}, text));
    }
  }
  paintRail(cell);
  const records = $(".ip-records");
  const history = records.querySelector(".ip-history");
  if (changed(records, view.intent_history, view.attempts, view.decisions, view.cost, view.evidence)) {
    const open = (title, events = [], hashes = []) => ctx.openEvidence?.({ title, eventIDs: events, artifactHashes: hashes, dossierID: d.id });
    const link = (key, n, events, hashes) => recordLink(t(`detail.records.${key}`, { n }), () => open(t(`detail.records.${key}`, { n, v: "" }).trim(), events, hashes));
    const heading = el("h3", { class: "ip-label" }, t("detail.records"));
    const line = el("div", { class: "ip-records-line" },
      link("intent", (view.intent_history || []).length, (view.intent_history || []).map((x) => x.event_id), []),
      link("attempts", (view.attempts || []).length, [], (view.attempts || []).flatMap((a) => a.artifact_hashes || [])),
      link("decisions", (view.decisions || []).length, (view.decisions || []).map((x) => x.event_id), []),
      recordLink(el("span", {}, t("detail.records.cost", { v: "" }).trim(), " ", renderReading(view.cost, fmtUSD, { showBasis: false })),
        () => open(t("detail.records.cost", { v: "" }).trim(), view.evidence?.event_ids, view.evidence?.artifact_hashes)));
    // The history node stays in place: moving it would drop the focus inside it.
    if (history) {
      records.children[0].replaceWith(heading);
      records.children[1].replaceWith(line);
    } else records.replaceChildren(heading, line, historySection(view));
  }
  if (changed("history", view.evidence?.event_ids, view.steer_texts)) history?.refresh(view);
  if (!S.bar?.querySelector("[data-reason-form]") && changed("bar", view.allowed_actions, view.answerable_asks, visibleItemAsks(view), ctx.isHuman)) {
    S.bar?.dispose();
    S.bar = actionBar(ctx, item, view);
    if (S.bar) S.panel.append(S.bar);
  }
  if (S.bar) Object.assign(S.bar.item, item);
  if (focused && !focused.isConnected && focused.matches("button,summary")) {
    const replacement = focused.dataset.action ? $(`[data-action="${CSS.escape(focused.dataset.action)}"]`) : null;
    replacement?.focus({ preventScroll: true });
  }
  body.scrollTop = body.contains(anchor) ? body.scrollTop + anchor.getBoundingClientRect().top - offset : top;
  S.entry = entry;
  S.sig = entrySignature(entry);
}

// plainGoal turns a markdown task prompt into readable text: no heading hashes, bullets for list items, no emphasis marks.
function plainGoal(src) {
  return src.replace(/^\s{0,3}#{1,6}\s+/gm, "").replace(/^(\s*)[-*+]\s+/gm, "$1• ").replace(/(\*\*|__|`)/g, "").trim();
}

// goalBlocks shows the first paragraph clamped to four lines; the toggle expands the whole goal in place.
// routingWords states required_capabilities in words, as domain.RoutingWords does:
// "worker: codex/gpt-6.2-sol, never: agy, needs: gpu".
const routingWords = (list) => list.map((raw) => {
  const never = raw.trim().startsWith("not:");
  const name = raw.trim().replace(/^not:\s*/, "");
  return `${never ? "never" : name.includes("/") ? "worker" : "needs"}: ${name}`;
}).join(", ");

function goalBlocks(src, expanded) {
  const [first, ...rest] = plainGoal(src).split(/\n\s*\n/);
  const text = el("p", { class: "ip-goal-text", dataset: { clamped: "" } }, first || "");
  const more = el("p", { class: "ip-goal-text ip-goal-rest" }, rest.join("\n\n"));
  more.hidden = true;
  const toggle = el("button", { type: "button", class: "ip-ev ip-goal-toggle", "aria-expanded": "false", onclick: () => {
    const open = toggle.getAttribute("aria-expanded") !== "true";
    toggle.setAttribute("aria-expanded", String(open));
    toggle.textContent = t(open ? "detail.goal.less" : "detail.goal.more");
    const fromH = text.getBoundingClientRect().height;
    if (open) {
      delete text.dataset.clamped;
      const toH = text.getBoundingClientRect().height;
      if (Math.abs(toH - fromH) > 1) resize(text, fromH, toH);
    } else {
      text.dataset.clamped = "";
      const toH = text.getBoundingClientRect().height;
      if (Math.abs(toH - fromH) > 1 && !reduced()) {
        delete text.dataset.clamped;
        resize(text, fromH, toH).then(() => {
          if (toggle.getAttribute("aria-expanded") !== "true") text.dataset.clamped = "";
        });
      }
    }
    if (rest.length) reveal(more, open, { symmetric: true });
  } }, t("detail.goal.more"));
  if (expanded) {
    toggle.setAttribute("aria-expanded", "true");
    toggle.textContent = t("detail.goal.less");
    delete text.dataset.clamped;
    more.hidden = !rest.length;
  }
  toggle.hidden = !rest.length && !expanded;
  if (!rest.length && !expanded) frame(() => { reveal(toggle, text.scrollHeight > text.clientHeight + 1); });
  return [text, more, toggle];
}

// paintError replaces the whole panel body with the failure, including a missing item's own handle (goal item
// 1): the previous item's attempts, Records and action bar must never still sit underneath it just because
// this item never got far enough to repaint them.
function paintError(err) {
  $("[data-item-body]").replaceChildren($(".ip-intro"), ...content());
  S.entry = null;
  signatures.clear();
  const message = err?.unknown ? t("detail.error.missing", { handle: S.handle }) : t("detail.error", { reason: err?.message || String(err) });
  $(".ip-goal").replaceChildren(el("div", { class: "ip-error", role: "alert" }, el("span", {}, message),
    err?.unknown ? null : el("button", { type: "button", class: "btn btn-ghost btn-sm", onclick: () => { forgetItem(S.handle); openItem(S.ctx, S.handle, S.stage, true); } }, t("detail.retry"))));
  S.bar?.dispose();
  S.bar = null;
  // An unknown handle (goal item 1) has no cell to show a title, phrase or six-stage pipeline
  // for; paintShell already drew that shell on open (it has only the handle to go on), so the
  // panel must hide it now and show only this message, with the handle exactly as typed.
  $(".ip-intro").hidden = Boolean(err?.unknown);
  $(".ip-pipeline").hidden = true;
}

// goStage scrolls to a named stage, or — when no stage is named — to the top of the panel: opening or stepping
// to an item always starts at its title and BUILD head, never mid-pipeline at whatever stage happens to be
// running (section 2.8).
function goStage(stage, { smooth = true } = {}) {
  const body = $("[data-item-body]");
  const known = STAGES.includes(stage) || NOTE_STAGES.includes(stage);
  const sec = known && $(`[data-stage="${stage}"]`);
  if (!sec) {
    body.scrollTo({ top: 0, behavior: smooth && !reduced() ? "smooth" : "auto" });
    return;
  }
  S.stage = stage;
  body.scrollTo({ top: Math.max(0, sec.offsetTop - body.offsetTop), behavior: smooth && !reduced() ? "smooth" : "auto" });
}

// ---- opening and closing -----------------------------------------------------------------------------------------------

// openItem opens the panel on `handle`, scrolled to `stage` (default: the item's current stage). It resolves when the
// item view has been painted. The shell (title, phrase, six stage headers) paints at once from the board cell.
// `known` is a locate() result the caller already has (the Work tree hands its own board lookup here) so opening
// never asks the board itself (R1); callers with no live board of their own (the Activity feed) omit it and this
// falls back to asking the board the one time it actually needs to.
export async function openItem(ctx, handle, stage = "", force = false, known = null) {
  S.ctx = ctx;
  known ||= locate(boardSnapshot(), handle);
  handle = known?.cell.handle || handle;
  if (S.panel && S.handle === handle && !force) {
    if (stage) goStage(stage);
    return;
  }
  const first = !S.panel || S.closing;
  const switching = S.panel && S.handle !== handle;
  const seq = ++S.seq;
  const route = itemRoute(known?.cell);
  if (switching) {
    S.bar?.dispose();
    S.bar = null;
    for (const part of S.panel.querySelectorAll(".ip-body > :not(.ip-intro)")) part.inert = true;
  }
  S.handle = handle;
  S.stage = stage;
  if (switching || first) {
    S.entry = null;
    signatures.clear();
  }
  let continued = false;
  if (first) {
    if (S.closing && S.full !== !!route?.full) setFull(!!route?.full);
    S.full = !!route?.full;
    S.opener = document.activeElement !== document.body ? document.activeElement : null;
    // Work and the feed push the item before loading this module. A direct link is already the page route.
    S.pushed = !route || Boolean(ctx?.route?.hash && ctx.route.hash !== location.hash);
    continued = mount();
  }
  if (!route || (route.handle !== handle && !sameItem(known?.cell, route.handle))) setURL(handle, stage, S.full, !first || !!route);
  const body = $("[data-item-body]");
  const height = first ? 0 : body.lastElementChild.getBoundingClientRect().bottom -
    $(".ip-intro").nextElementSibling.getBoundingClientRect().top;
  if (first) $(".ip-pipeline").hidden = true;
  if (switching && !stage) body.scrollTop = 0;
  if (known) partial.set(handle, known);
  const hit = fresh(handle);
  if (first || switching) S.panel.focus({ preventScroll: true });
  if (hit) {
    paintContent(hit);
    goStage(stage, { smooth: false });
    return;
  }
  if (!S.entry) paintShell(partial.get(handle));
  if (continued) skeletons();
  const ready = loadEntry(handle, (c) => seq === S.seq && !S.entry && paintShell(c), known);
  try {
    const entry = await (continued || S.entry ? ready : whenSlow(ready, () => {
      if (seq === S.seq && !$("[data-loading]")) skeletons(height);
    }, { delay: first ? 80 : 120 }));
    if (seq !== S.seq) return;
    paintContent(entry);
    goStage(stage, { smooth: false });
  } catch (err) {
    if (seq === S.seq) paintError(err);
  }
}

function mount() {
  const pending = document.querySelector("[data-item-panel][data-pending-panel]:not([data-leaving])");
  const fresh = S.closing ? S : build();
  const panel = pending || fresh.panel;
  const scrim = pending ? document.querySelector("[data-item-scrim][data-pending-panel]:not([data-leaving])") : fresh.scrim;
  const head = fresh.head || panel.querySelector(".ip-head");
  const body = fresh.body || panel.querySelector(".ip-body");
  if (pending) panel.replaceChildren(head, body);
  delete panel.dataset.pendingPanel;
  if (scrim) delete scrim.dataset.pendingPanel;
  S.panel = panel;
  S.scrim = scrim;
  S.closing = false;
  S.syncRoute = true;
  panel.dataset.full = document.body.dataset.itemFull = S.full ? "1" : "";
  if (!panel.isConnected) {
    if (scrim) document.body.append(scrim);
    document.body.append(panel);
  }
  const toasts = document.getElementById("toast-stack");
  if (toasts && toasts.parentElement !== panel) body.before(toasts);
  document.body.dataset.itemOpen = "1";
  const sheet = panel.dataset.mode === "sheet";
  const onKey = (e) => keydown(e);
  const keyHost = sheet ? panel : document;
  keyHost.addEventListener("keydown", onKey);
  // A width change (rotation, the side panel's own breakpoint) moves the glyph column; redraw the rail's
  // measured segments rather than leave them at the previous layout's positions.
  const onResize = () => paintRail(S.entry?.cell);
  const observer = new ResizeObserver(onResize);
  S.rail = observer;
  addEventListener("resize", onResize);
  S.off = [() => observer.disconnect(), () => keyHost.removeEventListener("keydown", onKey), () => removeEventListener("resize", onResize)];
  if (sheet) S.off.push(...sheetGestures(panel, head, body));
  S.layer = openLayer({
    node: panel,
    from: sheet ? "bottom" : "right",
    tabs: sheet && document.querySelector(".nav-tabs"),
    backdrop: scrim,
    modal: sheet,
    // The desktop panel stays open while the reader uses the tree or another control.
    outside: sheet || ((target) => !target.closest("a, button, summary, input, select, textarea, [role=button], [tabindex='0']")),
    opener: S.opener,
    focus: panel,
    escape: (ev) => !ev.target.closest?.("input,textarea,select,[contenteditable]"),
    onClose: () => {
      S.closing = true;
      S.seq++;
      S.handle = "";
      S.off.forEach((f) => f());
      S.off = [];
      delete document.body.dataset.itemOpen;
      if (!S.opener?.isConnected) {
        const fallback = document.querySelector(`[data-key="${CSS.escape(panel.dataset.handle || "")}"]`);
        fallback?.focus?.({ preventScroll: true });
      }
      if (S.syncRoute) {
        S.syncRoute = false;
        const pushed = S.pushed;
        S.pushed = false;
        if (itemRoute()) {
          if (pushed) history.back();
          else location.replace(location.hash.split("/").slice(0, 2).join("/"));
        }
      }
    },
    onClosed: teardown,
  });
  return Boolean(pending);
}

function teardown() {
  signatures.clear();
  S.off.forEach((f) => f());
  S.off = [];
  S.width?.forEach(a => a.cancel());
  const toasts = $("#toast-stack");
  if (toasts) document.body.append(toasts);
  finishAnimations(S.panel);
  S.panel?.remove();
  S.scrim?.remove();
  Object.assign(S, { panel: null, scrim: null, bar: null, layer: null, width: null, syncRoute: true, closing: false, handle: "" });
  delete document.body.dataset.itemOpen;
  delete document.body.dataset.itemFull;
}

// closeVisual runs the shared layer close transition without mutating history (used on hashchange).
function closeVisual() {
  if (!S.panel || S.closing) return;
  S.syncRoute = false;
  S.layer?.close();
}

// Return to the opening entry, or to the parent of a direct link.
export function closeItem() {
  if (!S.panel || S.closing) return;
  S.syncRoute = true;
  S.layer?.close();
}

// Invalidate prefetches too. A poll, manual refresh or event without a dossier ID
// has no narrower scope. The panel may have stepped past the tree's selected row.
export async function refreshItem(ctx, board, changed) {
  for (const [handle, entry] of partial) {
    if (!changed || changed.has(entry.cell.dossier_id)) forgetItem(handle);
  }
  if (!S.panel || S.closing || !S.entry) return;
  if (changed && !changed.has(S.entry.cell.dossier_id)) return;
  S.ctx = ctx;
  const seq = S.seq;
  const known = locate(board, S.entry.cell.dossier_id);
  if (!known) return;
  const entry = await loadEntry(S.handle, undefined, known).catch(() => null);
  if (!entry || seq !== S.seq || entrySignature(entry) === S.sig) return;
  paintContent(entry);
}

function entrySignature({ cell, objective, kr, view, order }) {
  return JSON.stringify([cell, objective, kr, order?.map(c => c.handle), { ...view, as_of: 0 }]);
}

addEventListener("hashchange", () => {
  const route = itemRoute();
  if (!route) return void closeVisual();
  if (S.panel && route.full !== S.full) setFull(route.full);
  if (S.ctx && route.handle !== S.handle && !sameItem(currentCell(), route.handle)) {
    if (S.ctx.route?.view !== "work") openItem(S.ctx, route.handle, route.stage);
  } else if (S.panel && route.stage) goStage(route.stage);
});

onLangChange(() => {
  if (!S.panel || S.closing) return;
  if (S.entry) paintContent(S.entry);
  else paintShell(fresh(S.handle) || partial.get(S.handle));
});

// ---- keyboard ---------------------------------------------------------------------------------------------------------------

function keydown(e) {
  if (!S.panel || S.closing) return;
  const typing = e.target.closest?.("input,textarea,select,[contenteditable]");
  if (e.metaKey || e.ctrlKey || e.altKey || typing || hasOpenLayer(S.panel)) return;
  if (e.key === "j" || e.key === "k") {
    // The shell also binds j/k to the background row list (lib/keys.js, on window); stop it here so stepping
    // within the KR never also moves the hidden list behind the panel.
    e.stopPropagation();
    e.preventDefault();
    return void stepItem(e.key === "j" ? 1 : -1);
  }
  if (!S.entry) return;
  if (e.key === "h" || e.key === "l") {
    const stages = shownStages();
    const at = stages.findIndex((s) => $(`[data-stage="${s}"]`)?.dataset.current === "true" || s === S.stage);
    const next = stages[Math.min(stages.length - 1, Math.max(0, (at < 0 ? 0 : at) + (e.key === "l" ? 1 : -1)))];
    S.stage = next;
    for (const s of stages) $(`[data-stage="${s}"]`).dataset.current = String(s === next);
    goStage(next);
    $(`[data-stage="${next}"] .ip-stage-head`).focus({ preventScroll: true });
  } else if (e.key === "a" || e.key === "r") {
    const name = e.key === "a" ? "approve" : "reject";
    if (S.bar?.item.view.allowed_actions?.includes(name)) act(S.ctx, S.bar.item, name);
  }
}

// ---- the phone sheet: dragging down from the header, or from a body scrolled to its top -------------------------------

function sheetGestures(panel, head, body) {
  const height = () => panel.getBoundingClientRect().height || 1;
  const move = (dy) => S.layer.drag(Math.max(0, Math.min(1, dy / height())));
  const release = (dy, vy) => {
    if (dy > DISMISS_FRACTION * height() || vy > DISMISS_VELOCITY) return closeItem();
    S.layer.drag(null);
  };
  // Horizontal swipe on the header steps to the previous/next item in the KR (section 3.5); same thresholds as
  // the queue swipe (drag()'s own 10px/2x axis lock), committing past 96px or 0.5px/ms.
  const offs = [
    drag(head, { axis: "y", onMove: (dx, dy) => move(dy), onEnd: ({ dy, vy }) => release(dy, vy) }),
    drag(head, { axis: "x", onEnd: ({ dx, vx }) => { if (Math.abs(dx) > STEP_PX || Math.abs(vx) > STEP_VELOCITY) stepItem(dx < 0 ? 1 : -1); } }),
  ];
  head.style.touchAction = "none"; // both axes of the header's own gesture are ours; nothing here should pan
  // The body drags only when it started scrolled to the top; touches use touch events so native scrolling keeps working.
  let g = null;
  const down = (e) => { g = e.pointerType === "touch" ? null : { y: e.clientY, x: e.clientX, top: body.scrollTop === 0, on: false, t: e.timeStamp, last: e.clientY }; };
  const mv = (e) => {
    if (!g?.top) return;
    const [dy, dx] = [e.clientY - g.y, e.clientX - g.x];
    if (!g.on && (dy < 10 || dy < 2 * Math.abs(dx))) return;
    g.on = true;
    g.v = (e.clientY - g.last) / Math.max(1, e.timeStamp - g.t);
    [g.last, g.t] = [e.clientY, e.timeStamp];
    move(dy);
  };
  const up = (e) => { const was = g; g = null; if (was?.on) release(e.clientY - was.y, was.v || 0); };
  body.addEventListener("pointerdown", down);
  body.addEventListener("pointermove", mv);
  body.addEventListener("pointerup", up);
  let tg = null;
  const ts = (e) => { tg = { y: e.touches[0].clientY, top: body.scrollTop === 0, on: false, t: e.timeStamp, last: e.touches[0].clientY, v: 0 }; };
  const tm = (e) => {
    if (!tg?.top) return;
    const dy = e.touches[0].clientY - tg.y;
    if (!tg.on && dy < 10) return;
    tg.on = true;
    e.preventDefault();
    tg.v = (e.touches[0].clientY - tg.last) / Math.max(1, e.timeStamp - tg.t);
    [tg.last, tg.t] = [e.touches[0].clientY, e.timeStamp];
    move(dy);
  };
  const te = (e) => { const was = tg; tg = null; if (was?.on) release(e.changedTouches[0].clientY - was.y, was.v); };
  body.addEventListener("touchstart", ts, { passive: true });
  body.addEventListener("touchmove", tm, { passive: false });
  body.addEventListener("touchend", te);
  return [...offs, () => ["pointerdown", "pointermove", "pointerup"].forEach((n, i) => body.removeEventListener(n, [down, mv, up][i])),
    () => body.removeEventListener("touchstart", ts), () => body.removeEventListener("touchmove", tm), () => body.removeEventListener("touchend", te)];
}
