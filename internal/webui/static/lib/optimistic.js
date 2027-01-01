// Optimistic actions with undo (R3). Approval first reloads the delivery and its messages.
// The risk weight L0 already assigns decides the flow:
//   tap    applied on screen at once; a 5s undo toast; the request is DEFERRED until the 5s end, so Undo means
//          nothing was ever sent. A second action on the item, pagehide or a dismissed toast sends it sooner.
//   reason reject, dismiss (and the steers that need words) ask inline in the footer first, then behave as tap.
//   hold   irreversible or high-risk approve, cancel: the held confirm sheet, no undo, because none exists.
// While pending the row carries data-pending and the optimistic phrase; a refusal rolls it back with L0's reason;
// an unknown result rolls nothing back and the item stays in the action tray until L0 answers.

import { el, toastTone, trayLabel } from "./components.js";
import { getDossier } from "./api.js";
import { dismissMessage, hasOpenLayer } from "./layer.js";
import { animate } from "./motion.js";
import { registerMessages, t } from "./i18n.js";
import { messages as actionsMessages } from "./messages/actions.js";
import { messages as detailMessages } from "./messages/detail.js";
registerMessages(actionsMessages);
registerMessages(detailMessages);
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
  if (name === "answer") return wire.askAnswerRequest({ askId: o.ask.id, option: o.option, reason: o.reason });
  return wire.steerRequest({ dossierId: item.dossier_id, baseRev: d.rev, scope: name, reason: o.reason, value: o.value });
}

// ---- the row ------------------------------------------------------------------------------------------------------------

const rowsOf = (item) => [...document.querySelectorAll(`[data-key="${esc(item.handle)}"], [data-key="${esc(item.dossier_id)}"], [data-item-panel][data-handle="${esc(item.handle)}"]`)];

// A repaint or a reopened panel needs the latest underlying phrase for undo or resolution.
export function paintPanelPhrase(panel, before) {
  const phrase = panel.querySelector("[data-phrase]");
  const matches = (j) => j.item.handle === panel.dataset.handle;
  const job = [...unknown.values()].find(matches) || [...jobs.values()].find(matches);
  phrase.textContent = job?.unknownLabel || job?.doing || before;
  if (!job) return;
  job.saved = job.saved.filter(({ row }) => !row.matches("[data-item-panel]"));
  job.saved.push({ row: panel, phrase, before });
}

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
    if ((restore && phrase.textContent === job.doing) || (job.unknownLabel && phrase.textContent === job.unknownLabel)) {
      phrase.textContent = before;
      fade(phrase);
    }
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
  if (!host) return;
  const live = [...host.children].filter((c) => c.dataset.leaving !== "true");
  while (live.length > MAX_TOASTS) {
    const oldest = live.shift();
    if (oldest._job) start(oldest._job); // a toast that goes sends its write: the window ends with it
    dismissMessage(oldest);
  }
}

function toast(tone, text, buttons, { job, opener = job?.opener } = {}) {
  const kind = toastTone(tone);
  const node = el("div", { class: `toast toast-${kind}`, role: kind === "danger" ? "alert" : "status", dataset: { toast: kind } },
    el("span", { class: "toast-text" }, text), buttons,
    el("button", { type: "button", class: "toast-x", "aria-label": t("opt.dismiss"), onclick: () => (job ? start(job) : dismissMessage(node)) }, "×"));
  node._job = job;
  node._opener = opener;
  stack()?.append(node);
  trim();
  return node;
}

function undoToast(job) {
  const line = el("span", { class: "toast-line" });
  const node = toast("ok", t(`opt.did.${job.name}`, { handle: job.item.handle }),
    el("button", { type: "button", class: "btn btn-ghost btn-sm toast-btn", dataset: { undo: "" }, onclick: (e) => { e.currentTarget.focus({ preventScroll: true }); undo(job); } }, t("opt.undo")), { job });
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
  // A toast can appear under a stationary pointer. Only movement inside it signals interest.
  for (const [on, off] of [["mousemove", "mouseleave"], ["focusin", "focusout"]]) {
    node.addEventListener(on, pause);
    node.addEventListener(off, () => job.state === "queued" && !job.since && run());
  }
  job.toast = node;
  run();
}

// ---- the queue --------------------------------------------------------------------------------------------------------

function sameAction(job, name, opts) {
  const first = job.opts;
  // A button press can precede the inline reason or value the first press already supplied.
  return job.name === name && first.ask?.id === opts.ask?.id && first.option === opts.option &&
    first.finding?.id === opts.finding?.id && (opts.value == null || first.value === opts.value) &&
    (!opts.reason || first.reason === opts.reason);
}

function undo(job) {
  if (job.state !== "queued") return;
  clearTimeout(job.timer);
  job.state = "undone";
  jobs.delete(job.item.dossier_id);
  dismissMessage(job.toast);
  unmark(job, { restore: true });
  job.resolve("undone");
}

async function start(job, { keepalive = false } = {}) {
  if (job.state !== "queued") return job.done;
  job.state = "sending";
  clearTimeout(job.timer);
  dismissMessage(job.toast);
  const res = await wire.send(wire.begin(job.key, job.label), job.request, undefined, { keepalive });
  finish(job, res);
  return job.done;
}

function refuse(job, res) {
  unmark(job, { restore: true });
  shake(job);
  const reason = res.message || t(res.phase === "changed" ? "action.phase.changed" : res.phase === "auth" ? "action.phase.auth" : "action.phase.refused", { reason: "" });
  toast("danger", t("opt.refused", { label: job.label, reason }), [
    el("button", { type: "button", class: "btn btn-ghost btn-sm toast-btn", dataset: { retry: "" }, onclick: (e) => { dismissMessage(e.target.closest(".toast")); act(job.ctx, job.item, job.name, { ...job.opts, retry: true }); } }, t("opt.retry")),
    el("button", { type: "button", class: "btn btn-ghost btn-sm toast-btn", dataset: { open: "" }, onclick: () => import("./item-detail.js").then((m) => m.openItem(job.ctx, job.item.handle)) }, t("opt.open")),
  ], { opener: job.opener });
  if (res.phase === "auth") job.ctx.openLogin?.();
  return "refused";
}

async function finish(job, res) {
  jobs.delete(job.item.dossier_id);
  if (res.phase === "done") {
    import("./item-detail.js").then((m) => m.forgetItem(job.item.handle)).catch(() => {});
    job.resolve("sent");
    await job.ctx.refresh?.();
    unmark(job, { restore: true }); // a fresh view has repainted the row by now; only an untouched phrase goes back
  } else if (res.phase === "unknown") {
    unknown.set(job.key, job);
    import("./action-sheet.js").then((m) => m.mountTray(job.ctx)).catch(() => {});
    job.unknownLabel = trayLabel(wire.unresolved().find((r) => r.key === job.key));
    const panel = job.saved.find(({ row }) => row.matches("[data-item-panel]"));
    if (panel?.row.dataset.handle === job.item.handle) panel.phrase.textContent = job.unknownLabel;
    job.toast = toast("warn", t("opt.unknown", { label: job.label }), null, { opener: job.opener });
    job.resolve("unknown");
  } else {
    job.resolve(refuse(job, res));
  }
}

// The tray resolving an unknown intent (L0 answered) takes its pending mark away.
wire.subscribe((list) => {
  for (const [key, job] of unknown) {
    if (list.some((r) => r.key === key)) continue;
    unknown.delete(key);
    dismissMessage(job.toast);
    unmark(job, { restore: false });
    job.ctx.refresh?.();
  }
});

async function queue(job) {
  const { item, name, opts } = job;
  const id = item.dossier_id;
  // Two presses can share a reload and reach the queue together.
  while (jobs.has(id)) {
    const pending = jobs.get(id);
    if (sameAction(pending, name, opts)) return pending.done;
    await start(pending);
  }
  const d = item.view.dossier;
  job.state = "queued";
  job.left = UNDO_MS;
  job.since = 0;
  job.key = `opt:${id}:${name}:${opts.finding?.id || opts.ask?.id || ""}:${d.rev}`;
  job.request = requestOf(item, name, opts);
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
  if (!opts.retry && item.active?.() === false) return "undone";
  const opener = document.activeElement;
  const pending = jobs.get(item.dossier_id);
  if (pending && sameAction(pending, name, opts)) return pending.done;
  if (pending) await start(pending);
  const sheet = await import("./action-sheet.js");
  const job = { ctx, item, name, opts, opener, label: t(`opt.did.${name}`, { handle: item.handle }) };
  const prev = item.view?.dossier?.delivery;
  let view;
  try {
    view = name === "approve" || opts.retry ? await getDossier(item.dossier_id) :
      item.view || (await import("./item-detail.js").then((m) => m.prefetchItem(ctx, item.handle)));
  } catch (err) {
    return refuse(job, { message: err.message, phase: err.status === 401 ? "auth" : "refused" });
  }
  if (!opts.retry && item.active?.() === false) return "undone";
  if ((name === "approve" || name === "reject") && !view.allowed_actions?.includes(name)) return "refused";
  const next = view.dossier?.delivery;
  if ((name === "approve" || name === "reject") && prev && (prev.artifact_sha256 !== next?.artifact_sha256 || prev.intent_rev !== next?.intent_rev)) {
    const m = await import("./item-detail.js");
    m.forgetItem(item.handle);
    await m.openItem(ctx, item.handle, "", true);
    return "refused";
  }
  item = { ...item, view, state: view.dossier?.state || item.state };
  const weight = weightOf(sheet, name, view, opts);
  if (weight === "hold" || (name === "approve" && view.notes_after_delivery?.length) || (name === "answer" && sheet.askNeedsSheet(opts.ask, opts.option))) {
    return confirmInSheet(ctx, sheet, item, name, opts);
  }
  if (needsInput(name, weight, opts)) {
    if (!document.querySelector(`[data-action-bar="${esc(item.dossier_id)}"]`)) await import("./item-detail.js").then((m) => m.openItem(ctx, item.handle));
    const input = await askInput(ctx, item, name);
    if (!input) return "undone";
    opts = { ...opts, ...input };
  }
  job.item = item;
  job.opts = opts;
  return queue(job);
}

// ---- leaving, hiding, z -------------------------------------------------------------------------------------------------

const flushAll = () => [...jobs.values()].forEach((job) => start(job, { keepalive: true }));
if (typeof window !== "undefined") {
  window.addEventListener("pagehide", flushAll);
  document.addEventListener("visibilitychange", () => document.visibilityState === "hidden" && flushAll());
  document.addEventListener("keydown", (e) => {
    if (e.key !== "z" || e.metaKey || e.ctrlKey || e.altKey || e.target.closest?.("input,textarea,select,[contenteditable]")) return;
    const newest = [...jobs.values()].reverse().find((j) => j.state === "queued");
    if (!newest || hasOpenLayer(newest.toast?.closest?.(".item-panel") || null)) return;
    undo(newest);
  });
}
