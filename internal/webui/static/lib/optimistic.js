// Optimistic actions with undo (R3). Approval first reloads the delivery and its messages.
// The risk weight L0 already assigns decides the flow:
//   tap    applied on screen at once; a 5s undo toast; the request is DEFERRED until the 5s end, so Undo means
//          nothing was ever sent. A second action on the item, pagehide or a dismissed toast sends it sooner.
//   reason reject, dismiss (and the steers that need words) ask inline in the footer first, then behave as tap.
//   hold   irreversible or high-risk approve, cancel: the held confirm sheet, no undo, because none exists.
// While pending the row carries data-pending and the optimistic phrase; a refusal rolls it back with L0's reason;
// an unknown result rolls nothing back and the item stays in the action tray until L0 answers.

import { el } from "./components.js";
import { getDossier } from "./api.js";
import { animate } from "./motion.js";
import { t } from "./i18n.js";
import * as wire from "./actions.js";
import { askInput } from "./action-bar.js";

export const UNDO_MS = 5000;
const MAX_TOASTS = 3;
const jobs = new Map(); // dossier id -> the one queued or sending job
const unknown = new Map(); // action key -> job whose result L0 has not answered

const esc = (s) => CSS.escape(String(s));
const reducedMotion = () => !!globalThis.matchMedia?.("(prefers-reduced-motion: reduce)").matches;
const stack = () => document.getElementById("toast-stack");
const fade = (node) => animate(node, [{ opacity: 0 }, { opacity: 1 }], { dur: "fast" });

// ---- weights and requests --------------------------------------------------------------------------------------------

function weightOf(sheet, name, view, opts) {
  switch (name) {
    case "approve": return sheet.verdictWeight("approve", view?.risk);
    case "cancel": return "hold";
    case "reject": case "dismiss": return "reason";
    case "answer": return sheet.askWeight(opts.ask, opts.option);
    default: return "tap";
  }
}

const needsInput = (name, weight, o) =>
  name === "priority" ? o.value == null : (["reject", "dismiss", "park", "info"].includes(name) || (name === "answer" && weight === "reason")) && !o.reason;

function requestOf(item, name, o) {
  const d = item.view.dossier;
  if (name === "approve" || name === "reject") return wire.verdictRequest({ dossierId: item.dossier_id, artifactSha: d.delivery?.artifact_sha256, intentRev: d.delivery?.intent_rev, decision: name, reason: o.reason });
  if (name === "acknowledge" || name === "dismiss") return wire.findingRequest({ findingId: o.finding.id, action: name === "acknowledge" ? "acknowledged" : "dismissed", reason: o.reason });
  if (name === "answer") return wire.askAnswerRequest({ askId: o.ask.id, option: o.option });
  return wire.steerRequest({ dossierId: item.dossier_id, baseRev: d.rev, scope: name, reason: o.reason, value: o.value });
}

// ---- the row ------------------------------------------------------------------------------------------------------------

const rowsOf = (item) => [...document.querySelectorAll(`[data-key="${esc(item.handle)}"], [data-key="${esc(item.dossier_id)}"], [data-item-panel][data-handle="${esc(item.handle)}"]`)];

// show the optimistic phrase and the pending mark; remember what to put back.
function mark(job) {
  job.saved = [];
  for (const row of rowsOf(job.item)) {
    const phrase = row.matches("[data-phrase]") ? row : row.querySelector("[data-phrase]");
    row.dataset.pending = job.name;
    if (!phrase) continue;
    job.saved.push({ row, phrase, before: phrase.textContent });
    phrase.textContent = t(`opt.doing.${job.name}`);
    fade(phrase);
    if (!phrase.parentNode.querySelector("[data-pending-dot]")) phrase.before(el("span", { class: "m-pending-dot", dataset: { pendingDot: "" }, "aria-hidden": "true" }), " ");
  }
  job.doing = t(`opt.doing.${job.name}`);
}

function unmark(job, { restore }) {
  for (const { row, phrase, before } of job.saved || []) {
    delete row.dataset.pending;
    row.querySelector("[data-pending-dot]")?.remove();
    if (restore && phrase.textContent === job.doing) { phrase.textContent = before; fade(phrase); }
  }
}

function shake(job) {
  for (const { row } of job.saved || []) {
    row.classList.add("m-shake");
    setTimeout(() => row.classList.remove("m-shake"), 240);
  }
}

// ---- toasts -----------------------------------------------------------------------------------------------------------

function trim() {
  const host = stack();
  while (host && host.children.length > MAX_TOASTS) {
    const oldest = host.firstElementChild;
    if (oldest._job) start(oldest._job); // a toast that goes sends its write: the window ends with it
    oldest.remove();
  }
}

function toast(tone, text, buttons, job) {
  const node = el("div", { class: `toast toast-${tone}`, role: tone === "danger" ? "alert" : "status", dataset: { toast: tone } },
    el("span", { class: "toast-text" }, text), buttons,
    el("button", { type: "button", class: "toast-x", "aria-label": t("opt.dismiss"), onclick: () => (job ? start(job) : node.remove()) }, "×"));
  node._job = job;
  stack()?.append(node);
  fade(node);
  trim();
  return node;
}

function undoToast(job) {
  const line = el("span", { class: "toast-line" });
  const node = toast("ok", t(`opt.did.${job.name}`, { handle: job.item.handle }),
    el("button", { type: "button", class: "btn btn-ghost btn-sm toast-btn", dataset: { undo: "" }, onclick: () => undo(job) }, t("opt.undo")), job);
  node.dataset.undoToast = job.name;
  node.append(line);
  let anim = null;
  const run = () => {
    job.since = performance.now();
    clearTimeout(job.timer);
    job.timer = setTimeout(() => start(job), job.left);
    if (!reducedMotion() && node.isConnected) anim = animate(line, [{ transform: `scaleX(${job.left / UNDO_MS})` }, { transform: "scaleX(0)" }], { dur: job.left, easing: "linear", fill: "forwards" });
  };
  const pause = () => {
    if (job.state !== "queued" || !job.since) return;
    clearTimeout(job.timer);
    job.left = Math.max(0, job.left - (performance.now() - job.since));
    job.since = 0;
    anim?.cancel();
    line.style.transform = `scaleX(${job.left / UNDO_MS})`;
  };
  for (const [on, off] of [["mouseenter", "mouseleave"], ["focusin", "focusout"]]) {
    node.addEventListener(on, pause);
    node.addEventListener(off, () => job.state === "queued" && !job.since && run());
  }
  job.toast = node;
  run();
}

// ---- the queue --------------------------------------------------------------------------------------------------------

// settle sends a queued job now and waits for the answer, so a second action on the item starts from L0's state.
async function settle(id) {
  const job = jobs.get(id);
  if (job) await start(job);
}

function undo(job) {
  if (job.state !== "queued") return;
  clearTimeout(job.timer);
  job.state = "undone";
  jobs.delete(job.item.dossier_id);
  job.toast?.remove();
  unmark(job, { restore: true });
  job.resolve("undone");
}

async function start(job, { keepalive = false } = {}) {
  if (job.state !== "queued") return job.done;
  job.state = "sending";
  clearTimeout(job.timer);
  job.toast?.remove();
  const res = await wire.send(wire.begin(job.key, job.label), job.request, undefined, { keepalive });
  finish(job, res);
  return job.done;
}

async function finish(job, res) {
  const id = job.item.dossier_id;
  if (res.phase === "done") {
    jobs.delete(id);
    import("./item-detail.js").then((m) => m.forgetItem(job.item.handle));
    job.resolve("sent");
    await job.ctx.refresh?.();
    unmark(job, { restore: true }); // a fresh view has repainted the row by now; only an untouched phrase goes back
  } else if (res.phase === "unknown") {
    jobs.delete(id);
    unknown.set(job.key, job);
    toast("warn", t("opt.unknown", { label: job.label }));
    job.resolve("unknown");
  } else {
    jobs.delete(id);
    unmark(job, { restore: true });
    shake(job);
    const reason = res.message || t(res.phase === "changed" ? "action.phase.changed" : res.phase === "auth" ? "action.phase.auth" : "action.phase.refused", { reason: "" });
    toast("danger", t("opt.refused", { label: job.label, reason }), [
      el("button", { type: "button", class: "btn btn-ghost btn-sm toast-btn", dataset: { retry: "" }, onclick: (e) => { e.target.closest(".toast").remove(); act(job.ctx, job.item, job.name, job.opts); } }, t("opt.retry")),
      el("button", { type: "button", class: "btn btn-ghost btn-sm toast-btn", dataset: { open: "" }, onclick: () => import("./item-detail.js").then((m) => m.openItem(job.ctx, job.item.handle)) }, t("opt.open")),
    ]);
    if (res.phase === "auth") job.ctx.openLogin?.();
    job.resolve("refused");
  }
}

// The tray resolving an unknown intent (L0 answered) takes its pending mark away.
wire.subscribe((list) => {
  for (const [key, job] of unknown) {
    if (list.some((r) => r.key === key)) continue;
    unknown.delete(key);
    unmark(job, { restore: false });
    job.ctx.refresh?.();
  }
});

async function queue(ctx, item, name, opts) {
  const id = item.dossier_id;
  while (jobs.has(id)) await settle(id);
  const d = item.view.dossier;
  const job = { ctx, item, name, opts, state: "queued", left: UNDO_MS, since: 0,
    label: t(`opt.did.${name}`, { handle: item.handle }), key: `opt:${id}:${name}:${opts.finding?.id || opts.ask?.id || ""}:${d.rev}`, request: requestOf(item, name, opts) };
  job.done = new Promise((resolve) => { job.resolve = resolve; });
  jobs.set(id, job);
  mark(job);
  undoToast(job);
  if (navigator.userActivation?.hasBeenActive) navigator.vibrate?.(10);
  return job.done;
}

function confirmInSheet(ctx, sheet, item, name, opts) {
  return new Promise((resolve) => {
    const end = (v) => { obs.disconnect(); resolve(v); };
    const shown = name === "answer" ? sheet.openAskSheet(ctx, opts.ask, opts.option, () => end("sent")) : sheet.openBarAction(ctx, item, item.view, name, () => end("sent"));
    const obs = new MutationObserver(() => shown.body.isConnected || end("undone"));
    obs.observe(document.body, { childList: true, subtree: true });
  });
}

// act runs one operator action on item ({dossier_id, handle, state, view?}). It resolves "sent" (L0 took it),
// "undone", "refused" (rolled back, Retry offered) or "unknown" (nothing rolled back; the tray holds it).
// name: approve | reject | park | reactivate | priority | info | cancel | acknowledge | dismiss | answer.
// opts: { reason, value, finding, ask, option }.
export async function act(ctx, item, name, opts = {}) {
  // The one choke point every write passes through (SPEC §9.2): a non-human principal — a read-only viewer
  // included — never reaches the request builder, even if a caller forgot its own isHuman check.
  if (!ctx?.isHuman) return "refused";
  await settle(item.dossier_id);
  const sheet = await import("./action-sheet.js");
  const view = name === "approve" ? await getDossier(item.dossier_id) :
    item.view || (await import("./item-detail.js").then((m) => m.prefetchItem(ctx, item.handle)));
  item = { ...item, view, state: view.dossier?.state || item.state };
  const weight = weightOf(sheet, name, view, opts);
  if (weight === "hold" || (name === "approve" && view.notes_after_delivery?.length) || (name === "answer" && sheet.isCommentContinuation(opts.ask, opts.option))) {
    return confirmInSheet(ctx, sheet, item, name, opts);
  }
  if (needsInput(name, weight, opts)) {
    if (!document.querySelector(`[data-action-bar="${esc(item.dossier_id)}"]`)) await import("./item-detail.js").then((m) => m.openItem(ctx, item.handle));
    const input = await askInput(ctx, item, name);
    if (!input) return "undone";
    opts = { ...opts, ...input };
  }
  return queue(ctx, item, name, opts);
}

// ---- leaving, hiding, z -------------------------------------------------------------------------------------------------

const flushAll = () => [...jobs.values()].forEach((job) => start(job, { keepalive: true }));
if (typeof window !== "undefined") {
  window.addEventListener("pagehide", flushAll);
  document.addEventListener("visibilitychange", () => document.visibilityState === "hidden" && flushAll());
  document.addEventListener("keydown", (e) => {
    if (e.key !== "z" || e.metaKey || e.ctrlKey || e.altKey || e.target.closest?.("input,textarea,select,[contenteditable]")) return;
    const newest = [...jobs.values()].reverse().find((j) => j.state === "queued");
    if (newest) undo(newest);
  });
}
