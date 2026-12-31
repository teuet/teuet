// The O > KR > item tree: Objective block, Key Result band, item row, six-stage track, the map and the
// Objective rail. Everything here renders what L0 sent (progress, outcome, headline); nothing is recomputed (K4).
// Each part has a create function and a patch function so a live update keeps every surviving node (R1).

import { el, block, oneLine, patchMeter, stateChip, handleChildren, humanToken, principal, mergeWaitText, mergeWaitDetail, waitDetailText, waitOnLabel, askRoutingText, waitingLabel } from "./components.js";
import { t, hasMessage } from "./i18n.js";
import { fmtTime, shortID } from "./format.js";
import { agoText, elapsedText, durationText } from "./time.js";
import { tick, stageChange, phraseChange, meter, resize, enter, leave, flip, reveal, beginUpdate, inView, frame } from "./motion.js";

export const STAGES = ["work", "verify", "review", "audit", "merge", "confirm"];
// Requirement and Design appear before the six when a plan/design note is behind the item; Feedback after
// Confirm when a defect came back. Every one is absent unless L0 has evidence for it (SPEC §14.1).
export const EARLY_STAGES = ["requirement", "design"];
export const LATE_STAGES = ["feedback"];
const NOT_PAINTED = Symbol("not-painted"); // a KR block's rows, never yet patched

export const lastSeg = (handle) => String(handle || "").split(".").pop();
export const stageName = (s) => t(`board.stage.${s}`);
export const statusName = (s) => t(`board.st.${s}`);
export const step = (c, stage) => (c.pipeline || []).find((p) => p.stage === stage) || { stage, status: "pending", attempts: 0 };

function setText(node, text) {
  if (node.textContent !== text) node.textContent = text;
}

// closedText splits the closed items of a Key Result by their blind check, as L0 counted them.
function closedText({ confirmed_count, checks } = {}) {
  if (!checks) return "";
  const parts = ["right", "wrong", "not_yet", "impossible"].filter((k) => checks[k]).map((k) => t(`planning.checks.${k}`, { n: checks[k] }));
  return t("planning.closed", { n: confirmed_count, parts: parts.join(", ") });
}

const planNumber = new Intl.NumberFormat("en-US", { maximumSignificantDigits: 6 });
export const signed = (n) => `${n > 0 ? "+" : n < 0 ? "−" : "±"}${planNumber.format(Math.abs(n))}`;

// planParts says what L0 knows of a goal's course, and what nobody said. A closed goal keeps only its start.
function planParts({ starts_on, expected, plan }) {
  const open = plan && plan.time_share?.unavailable !== "goal_closed";
  const parts = [
    starts_on ? t("planning.starts", { date: starts_on }) : open && t("planning.startUnknown"),
    plan?.time_share?.value != null && t("planning.time", { percent: Math.round(plan.time_share.value * 100) }),
  ];
  if (!open) return [parts, []];
  if (!expected) return [parts, [t("planning.expectedNone")]];
  const basis = t("planning.expectedBy", { who: principal(expected.by), date: String(expected.at).slice(0, 10) });
  if (plan.expected?.value == null) return [parts, [t("planning.expectedFrom", { date: expected.points?.[0]?.on }), basis]];
  const difference = plan.difference == null
    ? t("planning.differenceNone", { reason: humanToken("reason", plan.reached?.unavailable) })
    : t("planning.difference", { difference: signed(plan.difference) });
  return [parts, [t("planning.expected", { value: planNumber.format(plan.expected.value) }), difference, basis]];
}

export function patchPlanning(anchor, { owner, deadline, current_value, current_value_status, target_value, recheck, closed, ...course } = {}) {
  const [time, expected] = planParts(course);
  const fields = [
    owner && t("work.krOwner", { owner }),
    time[0],
    deadline?.due_on && t(deadline.own === false ? "planning.inherited" : "planning.due", { date: deadline.due_on }),
    time[1],
    current_value && t("planning.current", { value: current_value }),
    current_value_status && t(`planning.valueStatus.${current_value_status}`),
    target_value && t("planning.target", { value: target_value }),
    ...expected,
    recheck && t("planning.recheck", { percent: recheck }),
    closed,
  ].filter(Boolean);
  const status = deadline?.overdue ? "overdue" : deadline?.due_soon ? "soon" : "";
  let line = anchor.nextElementSibling;
  if (!line?.matches(".planning")) line = null;
  if (!fields.length) {
    line?.remove();
    return;
  }
  if (!line) {
    line = el("span", { class: "planning" });
    anchor.after(line);
  }
  const mark = status ? t(`planning.${status}`) : "";
  const text = fields.join(" · ");
  if (line.textContent === text + (mark ? ` · ${mark}` : "")) return;
  line.replaceChildren(text);
  if (mark) line.append(" · ", el("span", { dataset: { due: status } }, mark));
}

// A counter node shows its final number at once with 160ms of emphasis when it changes on a live update.
function setNum(node, n, fx) {
  if (!fx.on || !node.firstChild) { setText(node, String(n)); return; }
  tick(node, n, { fx });
}

// numberPair builds an "a/b" figure whose two numbers tick independently (the Objective's KRs-achieved figure,
// a Key Result's own landed/scope figure).
function numberPair(cls) {
  return el("span", { class: cls }, el("span", { class: "n-a tabular" }), "/", el("span", { class: "n-b tabular" }));
}
function setNumberPair(node, a, b, fx) {
  setNum(node.querySelector(".n-a"), a, fx);
  setNum(node.querySelector(".n-b"), b, fx);
}

// A short day-month figure ("12-14") for an achieved date or an old landed-at column; recent times stay relative.
function shortDate(ts) {
  const d = ts ? new Date(ts) : null;
  if (!d || Number.isNaN(d.getTime())) return "";
  const pad = (n) => String(n).padStart(2, "0");
  return `${pad(d.getUTCMonth() + 1)}-${pad(d.getUTCDate())}`;
}

// warmth says how lately an item changed; "" when unknown.
function warmth(ts, asOf) {
  const hours = (Date.parse(asOf) - Date.parse(ts)) / 3600000;
  if (Number.isNaN(hours)) return "";
  return hours < 1 ? "fresh" : hours < 24 ? "recent" : "settled";
}

// ageText is a bare duration, or the day-month once it is a week old.
function ageText(ts, asOf) {
  if (!ts) return "";
  const d = new Date(ts);
  const ref = asOf ? new Date(asOf) : new Date();
  if (Number.isNaN(d.getTime())) return "";
  const days = Math.floor((ref.getTime() - d.getTime()) / 86400000);
  if (days >= 7) return shortDate(ts);
  return durationText(ts, asOf);
}

// ---- keyed list patching -------------------------------------------------------------------------------

// patchList makes parent's children equal items, in order. A surviving child keeps its node; a new one enters
// with a highlight, a vanished one fades and collapses, and a child that changed place slides (FLIP).
export function patchList(parent, items, { key, create, update, fx }) {
  const have = new Map([...parent.children].filter((n) => !n.dataset.leaving && n.dataset.key).map((n) => [n.dataset.key, n]));
  const fresh = [];
  const next = items.map((item) => {
    const k = key(item);
    let node = have.get(k);
    if (node) have.delete(k);
    else {
      node = create(item);
      node.dataset.key = k;
      fresh.push(node);
    }
    update(node, item, !fresh.includes(node));
    return node;
  });
  const order = () => {
    let ref = parent.firstChild;
    for (const node of next) {
      while (ref && ref !== node && ref.dataset?.leaving) ref = ref.nextSibling;
      if (node === ref) ref = ref.nextSibling;
      else parent.insertBefore(node, ref);
    }
  };
  if (fx.on) {
    const added = new Set(fresh);
    const kept = next.filter((n) => !added.has(n));
    const at = new Map(kept.map((n, i) => [n, i]));
    const inOrder = [...parent.children].filter((n) => at.has(n)).every((n, i, all) => i === 0 || at.get(all[i - 1]) < at.get(n));
    if (inOrder) order();
    else flip(kept, order, fx);
  } else order();
  for (const gone of have.values()) {
    if (fx.on) {
      gone.dataset.leaving = "true";
      leave(gone, fx);
    } else gone.remove();
  }
  if (!parent.isConnected || !fx.on) return;
  for (const n of fresh) enter(n, fx);
}

// ---- fold (per browser): a Key Result shows its first items; "all" of them or a "shut" block is remembered ----

const FOLD_KEY = "teuet.work.fold";
const loadFold = () => { try { return JSON.parse(localStorage.getItem(FOLD_KEY) || "{}"); } catch { return {}; } };
let foldMap = loadFold();
const saveFold = () => { try { localStorage.setItem(FOLD_KEY, JSON.stringify(foldMap)); } catch { /* best effort */ } };
const QUIET = { on: false, take: () => false };

const foldOf = (krID) => foldMap[`kr:${krID}`] || "";

// setFold brings blk to "all", "shut" or "" (its first items) and builds or drops the rows that follow from it.
function setFold(blk, state, animated = false, fx = null, onEnd = null) {
  const key = `kr:${blk.dataset.krId}`;
  const prev = foldOf(blk.dataset.krId);
  const wasShut = prev === "shut";
  const wasAll = prev === "all";
  if (state) foldMap[key] = state;
  else delete foldMap[key];
  if (state === "shut") {
    paintFold(blk, animated, fx, () => {
      if (wasAll && blk._kr) paintRows(blk, shownRows(blk._kr), QUIET);
      onEnd?.();
    });
    return;
  }
  const isAll = state === "all";
  if (blk._kr && wasAll !== isAll) {
    const kr = blk._kr;
    const first = firstRowsOf(kr);
    const firstSet = new Set(first);
    const extraEl = blk.querySelector(".kr-rows-extra");
    const firstEl = blk.querySelector(".kr-rows-first");
    const body = blk.querySelector(".kr-rows");
    const full = shownRows(kr);
    body.dataset.sliced = "true";
    sizeRows(body, full);
    patchRows(firstEl, first, blk._rowHooks, blk._asOf, QUIET);
    blk._lastRows = full;
    blk._lastMember = blk._rowHooks.me;
    const tail = blk.querySelector(".kr-rows-tail");
    while (tail.children.length > 0) tail.lastElementChild.remove();
    const more = blk.querySelector(".kr-more");
    const rest = rowsOf(kr).length - first.length;
    more.hidden = rest === 0 || wasShut;
    more.setAttribute("aria-expanded", String(isAll));
    setText(more, isAll ? t("work.showFewer") : t("work.showMore", { n: rest }));
    if (isAll) {
      const extra = rowsOf(kr).filter((c) => !firstSet.has(c));
      patchRows(extraEl, extra, blk._rowHooks, blk._asOf, QUIET);
      reveal(extraEl, extra.length > 0, { animated: animated && !wasShut, fx, onEnd: wasShut ? null : onEnd });
    } else {
      reveal(extraEl, false, { animated: animated && !wasShut, fx, onEnd: () => { if (extraEl.hidden) extraEl.replaceChildren(); if (!wasShut) onEnd?.(); } });
    }
    paintFold(blk, animated, fx, wasShut ? onEnd : null);
    return;
  }
  if (blk._kr) paintRows(blk, shownRows(blk._kr), QUIET);
  paintFold(blk, animated, fx, onEnd);
}

// expandAll shows every row of every Key Result rendered in tree; collapseAll returns each to its first items.
export function expandAll(tree, state = "all") {
  const blocks = [...tree.querySelectorAll(".kr[data-kr-id]")];
  const visible = new Set(blocks.filter((b) => inView(b)));
  const fx = beginUpdate(tree, true);
  for (const blk of blocks) setFold(blk, state, visible.has(blk), fx);
  saveFold();
}
export const collapseAll = (tree) => expandAll(tree, "");

// allExpanded reports whether every Key Result rendered in tree shows all its rows, so a caller can
// label its toggle button by the tree's real fold state rather than its own guess at it.
export function allExpanded(tree) {
  const blocks = [...tree.querySelectorAll(".kr[data-kr-id]")];
  return blocks.length > 0 && blocks.every((b) => foldOf(b.dataset.krId) === "all");
}

function toggleFold(blk) {
  setFold(blk, foldOf(blk.dataset.krId) === "shut" ? "" : "shut", true);
  saveFold();
}

// unfoldKR opens one Key Result (navigating to #/work/<handle>) without touching any other, and shows all
// its rows when item c (selected, linked to or searched for) is not among the first.
export function unfoldKR(blk, c) {
  const hides = c && c.state !== "cancelled" && blk._kr && !shownRows(blk._kr).some((r) => r.dossier_id === c.dossier_id);
  if (!hides && foldOf(blk.dataset.krId) !== "shut") return;
  setFold(blk, hides ? "all" : "", true);
  saveFold();
}

function paintFold(blk, animated = false, fx = null, onEnd = null) {
  const shut = foldOf(blk.dataset.krId) === "shut";
  const body = blk.querySelector(".kr-rows");
  const tail = blk.querySelector(".kr-rows-tail");
  if (shut === (blk.getAttribute("aria-expanded") === "false") && blk.hasAttribute("data-fold-painted")) {
    onEnd?.();
    return;
  }
  blk.setAttribute("data-fold-painted", "true");
  blk.setAttribute("aria-expanded", String(!shut));
  blk.querySelector(".kr-band").setAttribute("aria-expanded", String(!shut));
  if (blk._kr && rowsOf(blk._kr).length > firstRowsOf(blk._kr).length) {
    reveal(blk.querySelector(".kr-more"), !shut, { animated, fx });
  }
  reveal(tail, !shut, { animated, fx });
  reveal(body, !shut, { animated, fx, onEnd });
}

// Board display states share the navigation glyphs and ink across items and totals.
const glyphState = { running: "running", person: "needs", blocked: "blocked", queued: "queued", landed: "done" };

export function stateMark(state) {
  return el("i", { class: "rail-glyph", dataset: { state: glyphState[state] }, "aria-hidden": "true" });
}

export const stateWord = (state) => t(`work.state.${state}`);

function stateCounts(counts, failed) {
  const chips = [];
  for (const state of ["running", "person", "blocked"]) {
    const n = counts?.[state];
    if (n > 0) chips.push(el("span", { class: `chip chip-${glyphState[state]}` }, stateMark(state), `${n} ${stateWord(state)}`));
  }
  if (failed > 0) chips.push(el("span", { class: "chip chip-stuck" }, t("work.chip.failed", { n: failed })));
  return chips;
}

// ---- item row ------------------------------------------------------------------------------------------

const isLanded = (c) => c.state === "confirmed";

// outcomeText words how a confirmed item without a merge ended (L0's outcome); a merge, which landed, has none.
export const outcomeText = (o) => (!o || o.kind === "merged" ? "" : [t(`detail.outcome.${o.kind}`), oneLine(o.version || "", 40)].filter(Boolean).join(" · "));

// headlineKind reads L0's computed display kind for a cell (K4); the browser does not infer
// running vs waiting from state or missing outcomes.
function headlineKind(c) {
  if (c.headline?.kind) return c.headline.kind;
  if (isLanded(c)) return "landed";
  if (c.state === "cancelled") return "cancelled";
  if (c.state === "parked") return "parked";
  return "waiting";
}

// The one phrase of a live row; a landed row has none.
export function phrase(c, me) {
  const kind = headlineKind(c);
  const h = c.headline || {};
  const stage = stageName(h.name || h.stage || "work");
  let text;
  switch (kind) {
    case "landed":
      return "";
    case "cancelled": {
      const date = shortDate(h.since);
      return date ? t("work.phrase.cancelledOn", { date }) : t("work.phrase.cancelled");
    }
    case "parked":
      return t("work.phrase.parked");
    case "needs":
      text = t("work.phrase.needs", { stage, label: h.with_supervisor ? t("inbox.withSupervisor") : waitingLabel(h.waiting_for, me, "work.needsYou") });
      break;
    case "failed":
      text = t("work.phrase.failed", { stage });
      break;
    case "reverifying":
      text = t("work.phrase.reverifying");
      break;
    case "waitingNode":
      text = t("work.phrase.waitingNode");
      break;
    case "waitingQuota":
      text = t("work.phrase.waitingQuota");
      break;
    case "waitingVendor":
      text = t("wait.otherVendor", { vendor: step(c, h.stage).other_vendor_than });
      break;
    case "waitingOn":
      text = blockedText(h);
      break;
    case "waiting":
      text = h.merge_wait != null ? mergeWaitText(h.merge_wait) : h.stage && c.state !== "open" ? t("work.phrase.waitingStage", { stage }) : t("work.phrase.waiting");
      break;
    default:
      text = t("work.phrase.running", { stage });
      break;
  }
  return h.return?.kind ? `${t(`work.phrase.${h.return.kind}`)} · ${text}` : text;
}

function blockedText(h) {
  return t("work.phrase.waitingOn", { on: h.blocked_by?.filter(Boolean).join(", ") || t("work.plan.unknown") });
}

// workerLabel names a running worker concisely for both the goal map and the item rows:
// model (or tier/runtime), or the non-model role name (such as verifier or merge) when no model applies,
// plus the node owner only when more than one node takes part and the read supplies an owner — never an opaque node id.
const MODEL_ROLES = new Set(["worker", "reviewer"]);
export function workerLabel(w, multiNode = false) {
  if (!w) return "";
  const who = w.model || w.model_tier || w.runtime || (w.role && !MODEL_ROLES.has(w.role) ? humanToken("run.role", w.role) : "");
  const node = multiNode && w.node_owner ? t("fleet.node.label", { owner: w.node_owner }) : "";
  return [who, node].filter(Boolean).join(" · ");
}

export function workerTitle(w, multiNode) {
  if (!w) return "";
  const label = workerLabel(w, multiNode);
  return [w.model || w.model_tier ? w.runtime : "", label].filter(Boolean).join(" · ");
}

function rowPhrase(c, me) {
  const state = c.display_state;
  if (state === "landed") return outcomeText(c.outcome) || stateWord(state);

  const h = c.headline || {};
  if (state === "queued" && h.kind === "waiting" && !h.merge_wait && !h.return && c.state === "open") {
    return stateWord(state);
  }
  const text = phrase(c, me);
  if (state === "running") {
    const worker = workerLabel(c.worker);
    return `${text} · ${worker || t("work.plan.unknown")}`;
  }
  if (state === "blocked" && h.kind !== "waitingOn" && !h.merge_wait) {
    return `${text} · ${blockedText(h)}`;
  }
  return text;
}

function cellLabel(c, stage) {
  const p = step(c, stage);
  return t("work.cell", { handle: c.handle || c.label, stage: stageName(p.name || stage), status: statusName(p.status) });
}

function stageCell(stage) {
  return el("button", { type: "button", class: "cell", dataset: { stage, status: "pending" } }, el("i", { class: "glyph", "aria-hidden": "true" }));
}

// patchCell sets one cell. A change after the first paint fades the old glyph for the new one and rings the cell.
// headline is true for the one cell that holds the row's headline (2.5): it carries the band pill on a live row.
function patchCell(cell, c, stage, fx, settled, headline) {
  const p = step(c, stage);
  const changed = settled && cell.dataset.status !== p.status;
  cell.dataset.status = p.status;
  if (headline) cell.dataset.headline = "true";
  else delete cell.dataset.headline;
  if (p.status === "flagged") cell.dataset.resolved = String(Object.keys(p.findings || {}).every((k) => k === "acted" || k === "dismissed"));
  else delete cell.dataset.resolved;
  const label = cellLabel(c, stage);
  cell.setAttribute("aria-label", label);
  cell.title = label; // native hover tooltip (desktop mouse); aria-label alone reaches only assistive tech
  if (changed && fx.on) stageChange(cell, fx);
}

// A mark is Requirement, Design or Feedback: absent unless L0 found a note or a defect behind it (SPEC §14.1).
function markLabel(c, stage) {
  const p = step(c, stage);
  return t("work.cell", { handle: c.handle || c.label, stage: stageName(stage), status: statusName(p.status) });
}

function markButton(stage) {
  const btn = el("button", { type: "button", class: "w-mark", dataset: { stage } });
  if (stage === "feedback") btn.append(el("i", { class: "mg", "aria-hidden": "true" }));
  else btn.textContent = stage === "requirement" ? "R" : "D";
  return btn;
}

// patchMarks keeps slot's children exactly the stages present, in `order`, each carrying its live status.
function patchMarks(slot, c, order) {
  const present = order.filter((s) => (c.pipeline || []).some((p) => p.stage === s));
  for (const node of [...slot.children]) if (!present.includes(node.dataset.stage)) node.remove();
  for (const s of present) {
    let node = slot.querySelector(`[data-stage="${s}"]`);
    if (!node) slot.append((node = markButton(s)));
    const label = markLabel(c, s);
    node.dataset.status = step(c, s).status;
    node.title = label;
    node.setAttribute("aria-label", label);
  }
}

// createRow builds one item row; hooks.bind(row) attaches the view's click, hover and focus behaviour once.
function createRow(hooks) {
  const row = el("div", { class: "w-row", tabindex: "0" },
    el("span", { class: "w-handle mono" }),
    el("div", { class: "w-main" }, el("a", { class: "w-title" }), el("span", { class: "w-phrase", "aria-live": "off" }), el("span", { class: "w-holds" })),
    el("div", { class: "w-stages" },
      el("div", { class: "w-early" }),
      el("span", { class: "w-reruns mono", hidden: true }),
      el("div", { class: "w-track-wrap" }, el("div", { class: "w-track" }, STAGES.map(stageCell))),
      el("div", { class: "w-flag" })),
    el("span", { class: "w-age mono" }));
  hooks.bind(row);
  return row;
}

// rowSignature captures every field patchRow reads. A cheap string compare against the row's last signature
// lets patchRow skip its DOM work (several querySelector calls, translation lookups, cell-by-cell patching)
// whenever a fetch brought back the same cell unchanged — the common case for most rows on a 30 s idle
// refresh, where only a handful of items actually moved.
const rowSignature = (c, asOf, me, holds) => JSON.stringify([c.display_state, c.worker, c.outcome, holds, c.state, c.needs_human, c.label, c.handle, c.title, c.headline, c.pipeline, c.deadline, c.changed_at, asOf, me]);

// patchRow brings a row to its cell c. A density change (live to landed) animates the height.
function patchRow(row, c, fx, settled, asOf, me, holds) {
  const sig = rowSignature(c, asOf, me, holds);
  if (settled && row.dataset.rowSig === sig) {
    row._cell = c; // keep click/keydown handlers reading the latest object even when nothing visible changed
    return;
  }
  row.dataset.rowSig = sig;
  // A cancelled row is settled history too (SPEC §2.6): it gets the same compact, one-line
  // density as a landed row, never the live six-dot track a still-open item carries.
  const landed = isLanded(c) || c.state === "cancelled";
  const wasLanded = row.dataset.landed === "true";
  const before = settled && wasLanded !== landed ? row.getBoundingClientRect().height : 0;
  row.dataset.landed = String(landed);
  row.dataset.state = c.state;
  row.dataset.display = c.display_state || "";
  const handle = row.querySelector(".w-handle");
  const label = c.label || lastSeg(c.handle);
  handle.replaceChildren(c.display_state ? stateMark(c.display_state) : "", label);
  row.dataset.needs = String(!!c.needs_human);
  row.dataset.hl = headlineKind(c);
  row._cell = c;
  const title = row.querySelector(".w-title");
  setText(title, c.title || c.handle);
  title.href = `#/work/${encodeURIComponent(c.handle)}`;
  const ph = row.querySelector(".w-phrase");
  const text = rowPhrase(c, me);
  const held = row.querySelector(".w-holds");
  held.hidden = !(holds > 0);
  setText(held, held.hidden ? "" : t("work.holds", { n: holds }));
  row.setAttribute("aria-label", [c.handle, c.title, c.display_state && stateWord(c.display_state), text, held.textContent].filter(Boolean).join(" · "));
  if (ph.textContent !== text) {
    const had = ph.textContent !== "";
    ph.textContent = text;
    if (settled && had && text && fx.on) phraseChange(ph, fx);
  }
  ph.hidden = text === "";
  patchPlanning(ph, { deadline: c.deadline });
  const headlineStage = landed ? "" : c.headline?.stage || "";
  const track = row.querySelector(".w-track");
  STAGES.forEach((s, i) => patchCell(track.children[i], c, s, fx, settled, s === headlineStage));
  const firstOpen = STAGES.findIndex((_, i) => track.children[i].dataset.status !== "passed");
  const wrap = track.parentElement;
  wrap.style.setProperty("--through", String(firstOpen < 0 ? 1 : firstOpen / (STAGES.length - 1)));
  if (c.display_state === "running") wrap.style.setProperty("--r", String(Math.min((c.display_rank || 1) - 1, 12)));
  const light = wrap.querySelector(".w-track-light");
  if (row.dataset.hl === "running") {
    if (!light) wrap.append(el("i", { class: "w-track-light", "aria-hidden": "true" }));
  } else light?.remove();
  patchMarks(row.querySelector(".w-early"), c, EARLY_STAGES);
  patchMarks(row.querySelector(".w-flag"), c, LATE_STAGES);
  // One rerun figure per row (not one per cell), from the Work stage's own attempts (2.5).
  const reruns = row.querySelector(".w-reruns");
  const attempts = step(c, "work").attempts || 0;
  reruns.hidden = !(attempts > 1);
  setText(reruns, attempts > 1 ? `×${attempts}` : "");
  row.dataset.warm = warmth(c.changed_at, asOf);
  const age = row.querySelector(".w-age");
  setText(age, ageText(c.changed_at, asOf) || t("work.plan.unknown"));
  age.title = c.changed_at ? t("work.changedAgo", { when: agoText(c.changed_at, asOf) }) : "";
  if (before && fx.on) {
    const after = row.getBoundingClientRect().height;
    resize(row, before, after, fx);
  }
}

// ---- Key Result band (2.1, 2.4): a band + a 3px state rail + its rows, inside the Objective block -------

function krBarFig() {
  return numberPair("kr-figure mono");
}

// patchChanged counts the items changed within a day.
function patchChanged(node, n) {
  node.hidden = !n;
  setText(node, n ? t("work.changed", { n }) : "");
}

function krChip(kr, p) {
  const k = kr.progress?.key_result || {};
  let chip;
  switch (kr.state) {
    case "achieved":
      chip = stateChip("achieved", `✓ ${t("work.achieved")}${k.closed_at ? ` ${shortDate(k.closed_at)}` : ""}`);
      break;
    case "landed_open":
    case "no_work":
      const label = kr.state === "landed_open" ? "work.chip.landedOpen" : "work.noWork";
      chip = stateChip(kr.state, k.deadline && !k.deadline.overdue ? t("work.why.kr_idle", { date: k.deadline.due_on }) : t(label));
      break;
    case "paused":
      chip = stateChip("paused", t("work.paused"));
      break;
    default:
      chip = stateChip("in_progress", t("work.chip.inProgress"));
  }
  return el("span", { class: "kr-chips" }, chip, stateCounts(kr.counts, p.failed));
}

function createKR(rowHooks) {
  const handle = el("span", { class: "kr-handle mono" });
  const title = el("h3", { class: "kr-title" });
  const figure = krBarFig();
  const nowork = el("span", { class: "kr-nowork muted" }, t("work.noWork"));
  const barFill = el("i", { class: "kr-bar-fill" });
  const bar = el("span", { class: "kr-bar" }, barFill);
  const state = el("span", { class: "kr-state" });
  const chev = el("i", { class: "chev", "aria-hidden": "true" });
  const stats = el("span", { class: "kr-stats" }, el("span", { class: "changed", hidden: true }), figure, nowork, state);
  const outlook = el("span", { class: "kr-outlook muted", hidden: true },
    el("span", { class: "kr-owner" }), el("span", { class: "kr-eta" }));
  const bandInner = el("div", { class: "kr-band-inner" }, handle, title, chev, stats, outlook);
  const band = el("div", { class: "kr-band", role: "button", tabindex: "0", "aria-expanded": "true" }, bandInner, bar);
  const firstRows = el("div", { class: "kr-rows-first" });
  const extraRows = el("div", { class: "kr-rows-extra", hidden: true });
  const body = el("div", { class: "kr-rows" }, firstRows, extraRows);
  // kr-rows-tail stands in for this KR's rows beyond what the current load budget has reached (R2):
  // a few skeleton placeholders, never the real row count, so a KR with hundreds of rows reveals them
  // in chunks across idle slices instead of in one task sized by its own total.
  const tail = el("div", { class: "kr-rows-tail" });
  // Cancelled dossiers are history, not progress (SPEC §2.6): never one of the KR's own rows,
  // only reachable, on request, inside this one collapsed fold. Its rows build lazily on first
  // expand, so a KR nobody ever opens never pays to render them.
  const cancelRows = el("div", { class: "kr-cancel-rows", hidden: true });
  const cancelToggle = el("button", { type: "button", class: "kr-cancel-toggle", "aria-expanded": "false", hidden: true });
  const onCancelToggle = () => {
    const open = cancelToggle.getAttribute("aria-expanded") !== "true";
    cancelToggle.setAttribute("aria-expanded", String(open));
    if (open && cancelRows.dataset.built !== "true") {
      cancelRows.dataset.built = "true";
      patchCancelRows(cancelRows, blk);
    }
    reveal(cancelRows, open);
  };
  cancelToggle.addEventListener("click", onCancelToggle);
  cancelToggle.addEventListener("keydown", (e) => { if (e.key === "Enter" || e.key === " ") { e.preventDefault(); onCancelToggle(); } });
  const numberHistory = el("p", { class: "kr-number-history muted small", hidden: true });
  // The rows after the first ones L0 marked are built only once this button, or an item among them, asks.
  const more = el("button", { type: "button", class: "kr-more", "aria-expanded": "false", hidden: true });
  more.addEventListener("click", () => {
    const top = more.getBoundingClientRect().top;
    const closing = more.getAttribute("aria-expanded") === "true";
    // Closing takes away the rows above the button: the page follows it, so the reader stays where they were.
    const pin = () => {
      const dy = more.getBoundingClientRect().top - top;
      if (Math.abs(dy) >= 1) window.scrollBy({ top: dy, behavior: "instant" });
    };
    setFold(blk, closing ? "" : "all", true, null, closing ? pin : null);
    saveFold();
    if (closing) {
      const keep = () => {
        if (more.getAttribute("aria-expanded") !== "false" || extraRows.hidden) return;
        pin();
        frame(keep);
      };
      frame(keep);
    }
  });
  const wrap = el("div", { class: "kr-rows-wrap" }, body, tail, more, cancelToggle, cancelRows, numberHistory);
  const blk = block({ rail: "idle", band, body: wrap });
  blk.classList.add("kr");
  blk.setAttribute("aria-expanded", "true");
  const onToggle = () => toggleFold(blk);
  band.addEventListener("click", onToggle);
  band.addEventListener("keydown", (e) => { if (e.key === "Enter" || e.key === " ") { e.preventDefault(); onToggle(); } });
  rowHooks.bindTitle?.(band, title);
  blk._rowHooks = rowHooks;
  blk._cancelled = [];
  blk._lastRows = NOT_PAINTED; // distinct from a real `undefined` rows argument, so patchKR's first call always paints
  return blk;
}

function patchRows(container, cells, hooks, asOf, fx) {
  patchList(container, cells, {
    key: (c) => `w:${c.dossier_id}`,
    create: () => createRow(hooks),
    update: (n, c, s) => {
      patchRow(n, c, fx, s, asOf, hooks.me, hooks.holds?.get(c.dossier_id));
      const line = hooks.status?.get(c.dossier_id);
      const detail = line && detailText(line, asOf);
      const description = line ? [whyText(line), line.stale && t("work.stale"), agoText(line.since, asOf), detail].filter(Boolean).join(" · ") : "";
      if (n.title !== description) n.title = description;
      if (description) n.setAttribute("aria-description", description);
      else n.removeAttribute("aria-description");
      n.dataset.group = line?.group || "";
      const reason = n.querySelector(".w-status");
      if (detail && detail !== n.querySelector(".w-phrase").textContent) {
        const text = reason || n.querySelector(".w-main").appendChild(el("span", { class: "w-status" }));
        setText(text, detail);
      } else reason?.remove();
    },
    fx,
  });
}

// Cancelled rows age with each snapshot after their first expansion, without animation.
function patchCancelRows(container, blk) {
  patchRows(container, blk._cancelled, blk._rowHooks, blk._asOf, QUIET);
}

// rowsOf's result is cached per kr object: the same board payload keeps the same kr (and cell) references
// across every paint of one load (first paint, each chunked slice, a live patch), so a caller that compares
// two rowsOf(kr) calls by reference (patchKR, below) can tell "this KR's rows have not changed" for free,
// without walking its rows again.
const rowsOfCache = new WeakMap();
export function rowsOf(kr) {
  let rows = rowsOfCache.get(kr);
  if (!rows) {
    rows = (kr.rows || []).filter((c) => c.state !== "cancelled");
    rows.sort((a, b) => (a.display_rank ?? 0) - (b.display_rank ?? 0));
    rowsOfCache.set(kr, rows);
  }
  return rows;
}
const cancelledRowsOf = (kr) => (kr.rows || []).filter((c) => c.state === "cancelled");

// shownRows is what a Key Result shows now: all its rows once the reader asked for them, else the first ones
// L0 marked (K4). A board read before L0 marked any shows all.
const firstRowsCache = new WeakMap();
function firstRowsOf(kr) {
  let rows = firstRowsCache.get(kr);
  if (!rows) {
    rows = rowsOf(kr).filter((c) => c.first);
    if (!rows.length) rows = rowsOf(kr);
    firstRowsCache.set(kr, rows);
  }
  return rows;
}
export const shownRows = (kr) => (foldOf(kr.progress?.key_result?.id) === "all" ? rowsOf(kr) : firstRowsOf(kr));

// sizeRows gives an off-screen .kr-rows its row-count height estimate for content-visibility: auto,
// using the responsive --h-w and --h-w-live tokens so jumps and scrollbars stay accurate before first paint.
function sizeRows(body, rows) {
  let landed = 0;
  let live = 0;
  for (const c of rows) {
    if (isLanded(c) || c.state === "cancelled") landed++;
    else live++;
  }
  body.style.setProperty("--rows-landed", String(landed));
  body.style.setProperty("--rows-live", String(live));
}

// paintRows brings blk's rows to rows, a prefix of shownRows(kr), with placeholders for what the load budget
// has not reached and the button that says how many more rows there are.
function paintRows(blk, rows, fx) {
  const kr = blk._kr;
  const body = blk.querySelector(".kr-rows");
  const firstEl = blk.querySelector(".kr-rows-first");
  const extraEl = blk.querySelector(".kr-rows-extra");
  const tail = blk.querySelector(".kr-rows-tail");
  const full = shownRows(kr);
  if (blk._lastRows === full) rows = full; // a load budget takes back no row the reader already has
  const total = full.length;
  const shown = rows === undefined ? [] : rows;
  const me = blk._rowHooks.me;
  if (blk._lastRows !== rows || blk._lastMember !== me) {
    // rows is a prefix of a cached array: once this exact reference has already been painted
    // (the KR was fully revealed on an earlier chunk of this same load, and nothing in it has changed
    // since), skip walking every one of its rows again — the only part of a chunked load whose cost would
    // otherwise grow with how much has already been shown, not with how much is new.
    body.dataset.sliced = shown.length === total ? "true" : shown.length > 0 ? "partial" : "false";
    sizeRows(body, shown);
    const firstSet = new Set(firstRowsOf(kr));
    const firstSlice = shown.filter((c) => firstSet.has(c));
    const extraSlice = shown.filter((c) => !firstSet.has(c));
    // A rank change can move a surviving row across the cutoff. Transfer it before either keyed patch.
    const focus = body.contains(document.activeElement) ? document.activeElement : null;
    if (extraSlice.length || extraEl.children.length) {
      const firstKeys = new Set(firstSlice.map((c) => `w:${c.dossier_id}`));
      const extraKeys = new Set(extraSlice.map((c) => `w:${c.dossier_id}`));
      for (const row of [...firstEl.children]) if (extraKeys.has(row.dataset.key)) extraEl.prepend(row);
      for (const row of [...extraEl.children]) if (firstKeys.has(row.dataset.key)) firstEl.append(row);
    }
    patchRows(firstEl, firstSlice, blk._rowHooks, blk._asOf, fx);
    if (extraSlice.length) {
      patchRows(extraEl, extraSlice, blk._rowHooks, blk._asOf, fx);
      reveal(extraEl, true, { animated: false });
    } else {
      reveal(extraEl, false, { animated: false, onEnd: () => { if (extraEl.hidden) extraEl.replaceChildren(); } });
    }
    if (focus?.isConnected && document.activeElement !== focus) focus.focus({ preventScroll: true });
    blk._lastRows = rows;
    blk._lastMember = me;
  }
  const want = Math.min(3, total - shown.length);
  while (tail.children.length < want) tail.append(el("div", { class: "skeleton skeleton-row" }));
  while (tail.children.length > want) tail.lastElementChild.remove();
  const more = blk.querySelector(".kr-more");
  const rest = rowsOf(kr).length - firstRowsOf(kr).length;
  const open = total > firstRowsOf(kr).length;
  more.hidden = rest === 0 || blk.getAttribute("aria-expanded") === "false";
  more.setAttribute("aria-expanded", String(open));
  setText(more, open ? t("work.showFewer") : t("work.showMore", { n: rest }));
}

// patchKR brings blk to kr. rows, when given, is the prefix of shownRows(kr) the current load budget has
// reached so far (R2): fewer than shownRows(kr).length means the rest trail behind a few skeleton placeholders
// (kr-rows-tail) rather than all landing in one task sized by however many rows this one KR happens to
// show; undefined means the budget has not reached this KR at all yet, so every one of its rows is still a
// placeholder.
function patchKR(blk, kr, fx, settled, rows, asOf) {
  const k = kr.progress?.key_result || {};
  const p = kr.tree || {};
  blk.dataset.krId = String(k.id);
  setText(blk.querySelector(".kr-handle"), lastSeg(k.handle));
  const title = blk.querySelector(".kr-title");
  setText(title, k.title || lastSeg(k.handle));
  title.title = k.title || "";
  const outlook = blk.querySelector(".kr-outlook");
  const { owner, eta_seconds: eta } = kr.progress || {};
  const outlookOwner = k.owner ? "" : owner;
  const etaText = eta?.value == null ? humanToken("reason", eta?.unavailable) : elapsedText(eta.value);
  outlook.hidden = !outlookOwner && !etaText;
  setText(outlook.querySelector(".kr-owner"), outlookOwner ? t("work.krOwner", { owner: outlookOwner }) : "");
  setText(outlook.querySelector(".kr-eta"), etaText ? t("work.krETA", { eta: etaText }) : "");
  patchPlanning(outlook, { ...k, closed: closedText(kr.progress) });
  patchChanged(blk.querySelector(".kr-stats .changed"), p.changed);
  const figure = blk.querySelector(".kr-figure");
  const nowork = blk.querySelector(".kr-nowork");
  const bar = blk.querySelector(".kr-bar");
  if (p.scope === 0) {
    figure.hidden = true;
    nowork.hidden = false;
    bar.hidden = true;
  } else {
    figure.hidden = false;
    nowork.hidden = true;
    bar.hidden = false;
    setNumberPair(figure, p.landed, p.scope, fx);
    const fillEl = blk.querySelector(".kr-bar-fill");
    fillEl.dataset.revealKey = `kr-bar:${k.id}`;
    const nextFill = Math.max(0, Math.min(1, p.landed / p.scope));
    const prevRaw = fillEl.style.getPropertyValue("--fill");
    const prevFill = prevRaw === "" ? nextFill : Number(prevRaw);
    fillEl.style.setProperty("--fill", String(nextFill));
    if (settled && fx.on && Number.isFinite(prevFill) && Math.abs(prevFill - nextFill) > 0.001) {
      meter(fillEl, prevFill, nextFill, fx);
    }
  }
  blk.querySelector(".kr-state").replaceChildren(krChip(kr, p));
  paintFold(blk);
  blk._kr = kr;
  blk._asOf = asOf;
  paintRows(blk, rows, fx);
  blk._cancelled = cancelledRowsOf(kr);
  const cancelRows = blk.querySelector(".kr-cancel-rows");
  if (cancelRows.dataset.built === "true") patchCancelRows(cancelRows, blk);
  const cancelToggle = blk.querySelector(".kr-cancel-toggle");
  const n = p.cancelled ?? blk._cancelled.length;
  if (n > 0) setText(cancelToggle, t("work.cancelled", { n }));
  reveal(cancelToggle, n > 0, { animated: settled && fx.on, fx });
  if (n === 0 && cancelToggle.getAttribute("aria-expanded") === "true") {
    cancelToggle.setAttribute("aria-expanded", "false");
    reveal(cancelRows, false, { animated: settled && fx.on, fx });
  }
  const history = blk.querySelector(".kr-number-history");
  const folded = kr.folded_handles || [];
  const missing = kr.missing_numbers || 0;
  const parts = [
    folded.length ? t("work.foldedNumbers", { handles: folded.join(", ") }) : "",
    missing ? t(missing === 1 ? "work.missingNumber" : "work.missingNumbers", { n: missing }) : "",
  ].filter(Boolean);
  if (parts.length) setText(history, parts.join(" · "));
  reveal(history, parts.length > 0, { animated: settled && fx.on, fx, onEnd: () => { if (!parts.length && history.hidden) setText(history, ""); } });
}

// ---- Objective block (2.1, 2.3, 2.6): a container whose header prints L0's own KRs-achieved figure -------

export function createBlock(rowHooks) {
  const body = el("div", { class: "o-body" });
  const title = el("h2", { class: "o-title", tabindex: "0" });
  rowHooks.bindTitle?.(title, title);
  const head = el("header", { class: "o-head" },
    el("div", { class: "o-line" }, el("span", { class: "o-pill mono" }), title,
      el("span", { class: "o-figures" }, numberPair("o-num tabular mono"), el("span", { class: "o-unit muted" }))),
    el("div", { class: "o-meter-row" }, el("div", { class: "meter", role: "img" })),
    el("div", { class: "o-meta" }, el("span", { class: "o-items mono" }), el("span", { class: "counts o-counts" }), el("span", { class: "changed", hidden: true }), el("span", { class: "o-suffix muted" }),
      // The leading and trailing spacers keep these six heads lined up with the row track below (2.5): each
      // sits in its own 44px column, with a real space between them so the rendered line reads as six words,
      // never one run-together string.
      // Each head carries its full word as the element's real text (unchanged: textContent still
      // reads as six spaced words, never a run-together string) plus a one-character compact form
      // in data-short, which phone's CSS shows instead -- the full word would not fit above a
      // 44px dot column there, so a phone's six-stage track is never a row of unlabelled dots
      // (SPEC §14.1, Work phone layout review).
      el("span", { class: "o-stages", "aria-hidden": "true" }, el("i", { class: "o-stages-pad" }),
        STAGES.flatMap((s, i) => [i > 0 ? " " : null, el("span", { class: "w-head", dataset: { stage: s, short: t(`board.stage.short.${s}`) } }, stageName(s))]),
        el("i", { class: "o-stages-pad" }))));
  const obj = el("article", { class: "o-block" }, el("div", { class: "o-sentinel", "aria-hidden": "true" }), head, body);
  obj._rowHooks = rowHooks;
  return obj;
}

// objMeterTitle names one KR segment for the meter's hover/click (2.3).
function objMeterTitle(kr) {
  const k = kr.progress?.key_result || {};
  const p = kr.tree || {};
  const suffix = kr.state === "achieved" ? t("work.achieved") : kr.state === "no_work" ? t("work.noWork") : kr.state === "paused" ? t("work.paused") : t("work.notYetAchieved");
  return t("work.meter.seg", { handle: lastSeg(k.handle), landed: p.landed ?? 0, scope: p.scope ?? 0, state: suffix });
}

// laneCount says an Objective's state in words beside L0's two numbers ("652/656 in progress"): the state is
// never told by colour, so a finished Objective looks like any other.
const laneCount = (lane) => t(`work.count.${lane.status}`, { landed: lane.progress?.landed ?? 0, scope: lane.progress?.scope ?? 0 });

// patchBlock brings a block to lane. plan is the ordered [{ kr, rows }] the caller sliced; rows undefined means
// "not yet sliced in" for that KR (skeleton rows).
export function patchBlock(obj, lane, fx, settled, plan, scrollToKR, asOf) {
  const o = lane.objective || {};
  const p = lane.progress || {};
  const outcome = lane.outcome || {};
  setText(obj.querySelector(".o-pill"), lastSeg(o.handle));
  const title = obj.querySelector(".o-title");
  const unfiled = o.id === "unfiled-objective";
  setText(title, unfiled ? t("work.unfiled") : o.title || lastSeg(o.handle));
  for (const part of obj.querySelectorAll(".o-pill, .o-figures, .o-meter-row, .o-items, .o-counts")) {
    part.hidden = unfiled;
  }
  title.title = o.title || "";
  patchPlanning(title.parentElement, { ...o, closed: "" }); // an Objective's closed is a flag, not a planning text
  setNumberPair(obj.querySelector(".o-num"), outcome.achieved ?? 0, outcome.krs ?? 0, fx);
  setText(obj.querySelector(".o-unit"), t("work.krsUnit"));
  patchMeter(obj.querySelector(".o-meter-row .meter"), (lane.key_results || []).map((kr) => ({
    state: kr.state, landed: kr.tree?.landed, scope: kr.tree?.scope, title: objMeterTitle(kr),
    onClick: () => scrollToKR(kr.progress?.key_result?.id),
  })), fx);
  setText(obj.querySelector(".o-items"), laneCount(lane));
  const counts = obj.querySelector(".o-counts");
  counts.replaceChildren(...stateCounts(lane.counts, p.failed));
  patchChanged(obj.querySelector(".o-meta .changed"), unfiled ? 0 : p.changed);
  // Cancelled dossiers are history, not progress (SPEC §2.6): the Objective header never
  // advertises a count of them; each one stays reachable inside its own KR's Cancelled fold.
  setText(obj.querySelector(".o-suffix"), "");
  const body = obj.querySelector(".o-body");
  patchList(body, plan, {
    key: ({ kr }) => `kr:${kr.progress?.key_result?.id}`,
    create: () => createKR(obj._rowHooks),
    update: (node, { kr, rows }, s) => {
      patchKR(node, kr, fx, s, rows, asOf);
      node.querySelector(".kr-band").hidden = unfiled;
    },
    fx,
  });
  obj.dataset.empty = String((lane.key_results || []).length === 0);
}

// ---- left column: compact plan summary, all objectives in order, shortcuts ---------------------------------

const hasExpectedDiff = (plan) => Boolean(plan && plan.expected?.value != null && plan.difference != null);
const hasBoardCounts = (c) => Boolean(c && (c.running || c.person || c.blocked || c.queued || c.landed));

export function planMeter() {
  return el("span", { class: "plan-meter", "aria-hidden": "true" },
    el("span", { class: "plan-meter-fill" }), el("span", { class: "plan-meter-deficit" }), el("span", { class: "plan-meter-tick" }));
}

export function patchPlanMeter(meter, { reached, target, expectedVal, behind, timeShare }) {
  const scale = Math.max(target, reached, expectedVal ?? 0);
  const pct = (v) => (scale > 0 ? Math.max(0, Math.min(100, (v / scale) * 100)) : 0);
  const reachedPct = pct(reached);
  meter.dataset.behind = String(Boolean(behind));
  meter.querySelector(".plan-meter-fill, .rail-meter-fill").style.width = `${reachedPct}%`;
  const deficit = meter.querySelector(".plan-meter-deficit, .rail-meter-deficit");
  const tick = meter.querySelector(".plan-meter-tick, .rail-meter-tick");
  const hasExpected = expectedVal != null && scale > 0;
  deficit.hidden = !(behind && hasExpected);
  if (hasExpected) {
    const expPct = pct(expectedVal);
    tick.hidden = false;
    tick.dataset.kind = "expected";
    tick.style.left = `${expPct}%`;
    if (behind) {
      deficit.style.left = `${Math.min(reachedPct, expPct)}%`;
      deficit.style.width = `${Math.abs(expPct - reachedPct)}%`;
    }
  } else if (timeShare != null) {
    tick.hidden = false;
    tick.dataset.kind = "time";
    tick.style.left = `${Math.max(0, Math.min(100, timeShare * 100))}%`;
  } else {
    tick.hidden = true;
    delete tick.dataset.kind;
  }
}

function createPlanBox() {
  const summary = el("summary", { class: "plan-box-summary" },
    el("span", { class: "plan-sum-title" }, t("work.plan.title")),
    el("span", { class: "plan-sum-fig mono tabular" }),
    el("span", { class: "plan-sum-state mono tabular", hidden: true }));
  const body = el("div", { class: "plan-box-body" },
    el("div", { class: "plan-top" },
      el("span", { class: "plan-title" }, t("work.plan.title")),
      el("span", { class: "plan-fig mono tabular" })),
    el("div", { class: "plan-verdict" },
      el("span", { class: "plan-verdict-label" }, t("work.plan.vsExpected")),
      el("span", { class: "plan-verdict-val mono tabular", dataset: { countUp: "true", revealKey: "plan-verdict" } })),
    el("div", { class: "plan-behind", hidden: true }),
    el("div", { class: "plan-meter", role: "img" },
      el("span", { class: "plan-meter-fill", dataset: { revealKey: "plan-meter" } }),
      el("span", { class: "plan-meter-deficit", hidden: true }),
      el("span", { class: "plan-meter-tick", hidden: true })),
    el("div", { class: "plan-time" }),
    el("div", { class: "plan-kv" },
      el("span", { class: "plan-reached" }),
      el("span", { class: "plan-expected" })),
    el("a", { class: "plan-blocker", hidden: true },
      el("span", { class: "rail-glyph", dataset: { state: "blocked" }, "aria-hidden": "true" }),
      el("span", { class: "plan-blocker-text" })));
  const details = el("details", { class: "plan-box-details" }, summary, body);
  summary.addEventListener("click", (e) => {
    e.preventDefault();
    reveal(details);
  });
  const narrowMQ = window.matchMedia?.("(max-width: 900px)");
  details.open = !narrowMQ?.matches;
  narrowMQ?.addEventListener?.("change", (e) => { details.open = !e.matches; });
  return el("section", { class: "plan-box", dataset: { section: "plan" }, "aria-label": t("work.plan.title"), hidden: true }, details);
}

// boardPlanState computes the board-wide plan reading shared by the sidebar plan box and the map dial:
// totals come from L0's overview (or 0/0 when no open objectives exist), and pace / expected values
// appear only when every open objective carries an expectation with a measured difference.
export function boardPlanState(view, lanes = view?.lanes || []) {
  const ov = view?.overview;
  const openLanes = lanes.filter((l) => !l.objective?.closed);
  const plan = view?.plan;
  const allExpected = openLanes.length > 0 && view?.expected_objectives === openLanes.length;
  const allCovered = allExpected && hasExpectedDiff(plan);
  const hasCount = ov?.all != null || openLanes.length === 0;
  const reached = ov?.all?.reached ?? (openLanes.length === 0 ? 0 : null);
  const target = ov?.all?.target ?? (openLanes.length === 0 ? 0 : null);
  const expectedVal = allCovered ? plan.expected.value : null;
  const difference = allCovered ? plan.difference : null;
  const behind = allCovered && plan.behind === true;
  const onPace = allCovered && plan.behind === false;
  // With no expectations L0 averages all open objectives, otherwise only those with expectations.
  const timeShare = allExpected || view?.expected_objectives === 0 ? plan?.time_share?.value ?? null : null;
  return { openLanes, hasCount, reached, target, allExpected, allCovered, expectedVal, difference, behind, onPace, timeShare };
}

function patchPlanBox(box, view, lanes) {
  const ov = view.overview;
  const state = boardPlanState(view, lanes);
  const hasPlan = Boolean(ov && (ov.objectives?.length || ov.all?.target > 0 || ov.all?.reached > 0 || ov.top_blocker)) || state.openLanes.length > 0;
  box.hidden = !hasPlan;
  if (!hasPlan) return;

  const reached = state.reached ?? 0;
  const target = state.target ?? 0;
  const figText = `${planNumber.format(reached)}/${planNumber.format(target)}`;
  setText(box.querySelector(".plan-fig"), figText);
  setText(box.querySelector(".plan-sum-fig"), figText);

  const { allCovered, expectedVal, difference, behind: planBehind, onPace: planOnPace, timeShare } = state;
  const behindCount = ov?.behind_count ?? 0;
  const behindText = behindCount > 0 ? t(behindCount === 1 ? "work.plan.behindOne" : "work.plan.behindMany", { n: behindCount }) : "";

  const verdict = box.querySelector(".plan-verdict-val");
  const sumState = box.querySelector(".plan-sum-state");
  if (allCovered) {
    const tone = planBehind ? "behind" : planOnPace ? "ok" : "neutral";
    const text = signed(difference);
    setText(verdict, text);
    verdict.dataset.tone = tone;
    setText(sumState, behindText ? `${text} · ${behindText}` : text);
    sumState.dataset.tone = behindCount > 0 ? "behind" : tone;
    sumState.hidden = false;
  } else {
    setText(verdict, t("work.plan.unknown"));
    verdict.dataset.tone = "unknown";
    setText(sumState, behindText || t("work.plan.unknown"));
    sumState.dataset.tone = behindText ? "behind" : "unknown";
    sumState.hidden = false;
  }

  const behindNode = box.querySelector(".plan-behind");
  behindNode.hidden = !behindText;
  setText(behindNode, behindText);

  box.dataset.risk = (planBehind || behindCount > 0) ? "behind" : planOnPace ? "ontime" : "neutral";
  const meter = box.querySelector(".plan-meter");
  patchPlanMeter(meter, { reached, target, expectedVal, behind: planBehind, timeShare });
  const scale = Math.max(target, reached, expectedVal ?? 0);
  meter.setAttribute("aria-label", allCovered
    ? `${figText} · ${t("planning.expected", { value: planNumber.format(expectedVal) })}${planBehind ? ` · ${t("work.plan.behind")}` : ""}`
    : figText);

  setText(box.querySelector(".plan-time"), timeShare != null
    ? t("work.plan.timePassed", { percent: Math.round(timeShare * 100) })
    : t("work.plan.timeUnknown"));
  setText(box.querySelector(".plan-reached"), target > 0
    ? t("work.plan.reached", { percent: Math.round((reached / target) * 100) })
    : t("work.plan.reachedNone"));
  setText(box.querySelector(".plan-expected"), allCovered && scale > 0
    ? t("work.plan.expectedPct", { percent: Math.round((expectedVal / scale) * 100) })
    : t("work.plan.expectedUnknown"));

  const blocker = box.querySelector(".plan-blocker");
  const tb = ov?.top_blocker;
  blocker.hidden = !(tb && tb.handle && tb.count > 0);
  if (!blocker.hidden) {
    blocker.href = `#/work/${encodeURIComponent(tb.handle)}`;
    setText(blocker.querySelector(".plan-blocker-text"), t("work.plan.topBlocker", { handle: tb.handle, n: tb.count }));
  }
}

function hasDependencyWait(lane) {
  return (lane.key_results || []).some((kr) => (kr.rows || []).some((c) =>
    c.state !== "confirmed" && c.state !== "cancelled" && (c.headline?.kind === "waitingOn" || (c.headline?.blocked_by?.length || 0) > 0)));
}

function railGlyphState(lane) {
  if (lane.objective?.closed || lane.status === "done" || lane.status === "archived") return "done";
  const c = lane.counts;
  if (hasBoardCounts(c)) {
    if (c.running > 0) return "running";
    if (c.person > 0) return "needs";
    if (c.blocked > 0) return "blocked";
    return "queued";
  }
  const p = lane.progress || {};
  if (p.running > 0) return "running";
  if (p.needs_human > 0) return "needs";
  if (hasDependencyWait(lane)) return "blocked";
  return "queued";
}

function railEntry() {
  return el("button", { type: "button", class: "rail-entry" },
    el("span", { class: "rail-glyph", "aria-hidden": "true" }),
    el("span", { class: "rail-handle mono" }),
    el("span", { class: "rail-title" }),
    el("span", { class: "sr-only rail-state" }),
    el("span", { class: "rail-diff mono tabular" }),
    el("span", { class: "rail-meter", "aria-hidden": "true" },
      el("span", { class: "rail-meter-fill" }),
      el("span", { class: "rail-meter-deficit", hidden: true }),
      el("span", { class: "rail-meter-tick", hidden: true })),
    el("span", { class: "rail-num mono tabular" }));
}

function patchRailEntry(node, lane) {
  const o = lane.objective || {};
  const outcome = lane.outcome || {};
  const plan = o.plan;
  const hasDiff = hasExpectedDiff(plan);
  const behind = plan?.behind === true;
  const onPace = plan?.behind === false;
  const timeShare = plan?.time_share?.value ?? null;
  node.dataset.target = `o:${o.id}`;
  const titleText = o.title || lastSeg(o.handle);
  const state = railGlyphState(lane);
  const stateText = t(`work.rail.state.${state}`);
  node.title = `${titleText} · ${stateText} · ${laneCount(lane)}`;
  // An Objective's own handle ("O3") keeps the leading O in the page's sans font -- see .handle-o -- so it
  // never reads like "03" in the rail's mono face (SPEC review).
  node.querySelector(".rail-handle").replaceChildren(...handleChildren(lastSeg(o.handle)));
  setText(node.querySelector(".rail-title"), titleText);
  setText(node.querySelector(".rail-state"), stateText);

  const glyph = node.querySelector(".rail-glyph");
  glyph.dataset.state = state;

  const diff = node.querySelector(".rail-diff");
  if (hasDiff) {
    setText(diff, signed(plan.difference));
    diff.dataset.tone = behind ? "behind" : onPace ? "ok" : "neutral";
  } else if (o.closed) {
    setText(diff, t("work.rail.closed"));
    diff.dataset.tone = "neutral";
  } else if (lane.status === "done" || timeShare != null) {
    setText(diff, "");
    diff.dataset.tone = "neutral";
  } else {
    setText(diff, t("work.plan.unknown"));
    diff.dataset.tone = "unknown";
  }

  const reached = plan?.reached?.value ?? outcome.achieved ?? 0;
  const target = plan?.target?.value ?? outcome.krs ?? 0;
  node.querySelector(".rail-meter-fill").dataset.revealKey = `rail-meter:${o.id}`;
  patchPlanMeter(node.querySelector(".rail-meter"), {
    reached, target, expectedVal: plan?.expected?.value ?? null, behind, timeShare,
  });
  setText(node.querySelector(".rail-num"), `${outcome.achieved ?? 0}/${outcome.krs ?? 0}`);
}

const isNarrowRail = () => Boolean(window.matchMedia?.("(max-width: 900px)").matches);

function syncRailFade(list) {
  if (!isNarrowRail()) {
    if (list.dataset.fade) delete list.dataset.fade;
    return;
  }
  const overflow = list.scrollWidth > list.clientWidth + 2;
  const left = overflow && list.scrollLeft > 2;
  const right = overflow && list.scrollLeft + list.clientWidth < list.scrollWidth - 2;
  const fade = left && right ? "both" : right ? "right" : left ? "left" : "";
  if ((list.dataset.fade || "") !== fade) {
    if (fade) list.dataset.fade = fade;
    else delete list.dataset.fade;
  }
}

export function createRail(onKnown) {
  const box = createPlanBox();
  const objLabel = el("div", { class: "rail-section-label" },
    el("span", {}, t("work.rail.objectives")),
    el("span", { class: "mono" }, t("work.rail.krs")));
  const list = el("div", { class: "rail-list" }, el("i", { class: "rail-mark", hidden: true }));
  list.addEventListener("scroll", () => syncRailFade(list), { passive: true });
  if (typeof ResizeObserver === "function") new ResizeObserver(() => syncRailFade(list)).observe(list);
  const needsLink = el("a", { class: "rail-shortcut", href: "#/activity/decisions", dataset: { shortcut: "needs" } },
    el("span", { class: "rail-glyph", dataset: { state: "queued" }, "aria-hidden": "true" }),
    el("span", { class: "rail-shortcut-label" }, t("work.rail.waitingPerson")),
    el("span", { class: "rail-shortcut-count mono tabular" }, "0"));
  const knownBtn = el("button", { type: "button", class: "rail-shortcut", dataset: { shortcut: "known" }, hidden: true, on: { click: () => onKnown?.() } },
    el("span", { class: "rail-glyph", dataset: { state: "queued" }, "aria-hidden": "true" }),
    el("span", { class: "rail-shortcut-label" }, t("work.known.heading")),
    el("span", { class: "rail-shortcut-count mono tabular" }, "0"));
  const shortcuts = el("div", { class: "rail-shortcuts" },
    el("div", { class: "rail-section-label" }, el("span", {}, t("work.rail.shortcuts"))),
    needsLink, knownBtn);
  return el("nav", { class: "work-rail", "aria-label": t("work.rail.label") }, box, objLabel, list, shortcuts);
}

// patchRail updates the compact plan summary, the list of all objectives in L0's order, and the shortcuts.
export function patchRail(rail, view, lanes, fx) {
  patchPlanBox(rail.querySelector(".plan-box"), view, lanes);
  const list = rail.querySelector(".rail-list");
  patchList(list, lanes, {
    key: (lane) => `o:${lane.objective.id}`,
    create: railEntry,
    update: (node, lane) => patchRailEntry(node, lane),
    fx: { ...fx, on: false },
  });
  const prevSig = list._railSig;
  const nextSig = lanes.map((lane) => `${lane.objective.id}:${lastSeg(lane.objective.handle)}:${lane.outcome?.achieved ?? 0}/${lane.outcome?.krs ?? 0}`).join(",");
  list._railSig = nextSig;
  if (prevSig !== undefined && prevSig !== nextSig && isNarrowRail() && !list._fadeQueued) {
    list._fadeQueued = true;
    frame(() => { list._fadeQueued = false; syncRailFade(list); });
  }
  const needsN = (view.status || []).filter((l) => l.group === "needs_you" || l.group === "supervisor").length;
  const needs = rail.querySelector('[data-shortcut="needs"]');
  needs.dataset.active = String(needsN > 0);
  needs.querySelector(".rail-glyph").dataset.state = needsN > 0 ? "needs" : "queued";
  setText(needs.querySelector(".rail-shortcut-count"), String(needsN));
  const knownN = (view.known?.entries || []).length;
  const known = rail.querySelector('[data-shortcut="known"]');
  known.hidden = knownN === 0;
  setText(known.querySelector(".rail-shortcut-count"), String(knownN));
}

export function whyText(l) {
  let why;
  if (l.why === "running" || l.why === "failed") why = t(`work.phrase.${l.why}`, { stage: stageName(l.stage || "work") });
  else if (l.why === "waiting") why = t("work.phrase.waiting");
  else if (l.group === "waiting" && l.member) why = t("work.why.member", { why: t(`work.why.${l.why}`), member: l.member });
  else why = t(`work.why.${l.why}`, { left: l.left || "", date: l.deadline?.due_on || "" });
  return l.return?.kind ? `${t(`work.phrase.${l.return.kind}`)} · ${why}` : why;
}

function waitText(l) {
  const mergeWait = mergeWaitDetail(l);
  if (mergeWait) return mergeWait;
  const items = (l.waits_for || []).map((b) => t("work.blocker", { title: b.title, state: b.state ? humanToken("status", b.state) : t("work.blocker.unknown") }));
  if (items.length) return t("work.waitsFor", { items: items.join(", ") });
  if (l.why !== "waiting") return "";
  if (l.detail) return waitDetailText(l);
  return l.waiting_on && l.waiting_on !== "none" ? t("wait.waitingFor", { what: waitOnLabel(l.waiting_on) }) : "";
}

function nextText(l, asOf) {
  if (!l.next) return "";
  const next = hasMessage(`work.next.${l.next}`) ? t(`work.next.${l.next}`) : stageName(l.next);
  const command = l.next === "close" && l.ref && l.group !== "waiting" ? ` · teuet kr close ${shortID(l.ref)}${l.group === "supervisor" ? " --reason REASON" : ""}` : "";
  const reset = l.group === "quota" && l.until ? ` ${agoText(l.until, asOf)}` : "";
  return t("work.next", { next }) + reset + command;
}

export function detailText(l, asOf) {
  const wait = waitText(l);
  return [
    l.question && l.question + (l.more ? ` (+${l.more})` : ""), askRoutingText(l),
    l.return?.reason && l.return.reason !== l.reason && l.return.reason,
    l.why === "decision" && l.stage && t("work.phrase.failed", { stage: stageName(l.stage) }),
    l.landed && t("work.phrase.landed"),
    l.reason, l.reason_unavailable && humanToken("reason", l.reason_unavailable), wait !== l.reason && wait, nextText(l, asOf),
    l.until && l.group !== "quota" ? t("wait.until", { time: fmtTime(l.until) }) : l.until_unavailable && t("wait.noDeadline"),
  ].filter(Boolean).join(" · ");
}
