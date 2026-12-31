// The Needs-you queue: full items, each the shortcut to the detail panel's footer buttons, for the owner items of
// L0's attention split (K4) — only what only the owner can settle, not what L3 is already handling. It lives on
// Activity > Decisions ("Needs you"), not on the Work page. L0 decides the list and its order; this module renders
// it and patches it in place. It holds no request code: every decision goes through act(), which owns weight,
// undo and the write.

import { openAskSheet } from "./action-sheet.js";
import { el, humanToken } from "./components.js";
import { drag } from "./gesture.js";
import { principalId } from "./format.js";
import { agoText } from "./time.js";
import { t } from "./i18n.js";
import { enter, flip, leave, reveal, tick } from "./motion.js";
import { openItem } from "./item-detail.js";
import { act } from "./optimistic.js";
import { detailText, whyText } from "./tree.js";

const ARM_PX = 96; // a swipe arms past this distance, or past 35% of the face
const REST_PX = 168; // where an armed face rests open
const OPEN_MS = 4000; // an open face closes itself

// The primary buttons per next step: [action name, tone]. Same set the panel footer shows for the same state.
const PRIMARY = { approve: [["approve", "btn-ok"], ["reject", "btn-danger"]], acknowledge: [["acknowledge", "btn-ok"], ["dismiss", "btn-danger"]] };
const REASON = new Set(["reject", "dismiss"]);

const keyOf = (it) => it.dossier_id || it.ref;
const label = (name) => t(`action.${name === "acknowledge" ? "finding.acknowledged" : name === "dismiss" ? "finding.dismissed" : name}`);
const signature = (it) => [it.next, it.ref, ...(it.ask?.options || [])].join("\u0001");

let current = null; // the mounted queue; a second renderQueue call patches it instead of building another

export function renderQueue(ctx, attention) {
  if (!current?.root.isConnected) current = mount(ctx);
  current.ctx = ctx;
  current.update(attention);
  return current.root;
}

function mount(ctx) {
  const count = el("span", { class: "queue-count", "aria-live": "polite" });
  const heading = el("h2", { class: "queue-heading" }, t("attention.title"), " ", count);
  const list = el("ul", { class: "queue-list" });
  const idle = el("p", { class: "queue-idle muted" });
  const root = el("section", { class: "queue", "aria-label": t("attention.title"), dataset: { queue: "" } }, heading, list, idle);
  const q = { ctx, root, hidden: new Set(), itemNodes: new Map(), items: [], pending: null, down: false, shown: null, holding: new Set() };

  // An update that lands while a pointer is down waits for the release.
  const release = () => { q.down = false; if (q.pending) { const a = q.pending; q.pending = null; q.update(a); } };
  root.addEventListener("pointerdown", () => { q.down = true; });
  root.addEventListener("pointerup", release);
  root.addEventListener("pointercancel", release);

  q.update = (attention) => {
    if (q.down) return void (q.pending = attention);
    q.last = attention;
    const items = attention?.items || [];
    const keys = new Set(items.map(keyOf));
    for (const k of q.hidden) if (!keys.has(k) && !q.holding.has(k)) q.hidden.delete(k); // L0 caught up with an action
    q.items = items.filter((it) => !q.hidden.has(keyOf(it)));
    patch(q, list);
    const n = q.items.length;
    heading.hidden = n === 0;
    list.hidden = n === 0;
    if (n > 0 && q.shown !== n) tick(count, n);
    q.shown = n;
    idle.hidden = n > 0;
    idle.replaceChildren(...(n > 0 ? [] : [idleLine(attention?.idle)]));
  };
  return q;
}

function idleLine(i) {
  // The Decisions page passes { l3 } instead of the fleet idle shape: L3 is handling everything else.
  if (i && "l3" in i) return i.l3 > 0 ? t("attention.emptyL3", { n: i.l3 }) : t("attention.empty");
  const parts = [t("attention.empty")];
  if (i?.running > 0) parts.push(t("attention.running", { n: i.running }));
  const last = i?.last_landed;
  if (last) {
    const key = last.state === "confirmed" ? "attention.lastConfirmed" : "attention.lastDelivered";
    parts.push(t(key, { handle: last.handle, ago: agoText(last.since) }));
  }
  return parts.join(" · ");
}

// patch brings the list to q.items in order, keeping every node that survives.
function patch(q, list) {
  const live = (n) => !n.dataset.leaving;
  const want = q.items.map(keyOf);
  for (const [k, node] of q.itemNodes) {
    if (!want.includes(k) && live(node)) { node.dataset.leaving = ""; q.itemNodes.delete(k); leave(node); }
  }
  const kept = want.filter((k) => q.itemNodes.has(k));
  const settled = [...list.children].filter(live).map((n) => n.dataset.key).filter((k) => kept.includes(k));
  const reorder = kept.some((k, i) => k !== settled[i]);
  const place = () => {
    let cursor = list.firstElementChild;
    const born = [];
    q.items.forEach((it) => {
      while (cursor && !live(cursor)) cursor = cursor.nextElementSibling;
      let node = q.itemNodes.get(keyOf(it));
      if (!node) { node = itemNode(q, it); q.itemNodes.set(keyOf(it), node); born.push(node); } else refresh(q, node, it);
      if (node === cursor) cursor = cursor.nextElementSibling;
      else list.insertBefore(node, cursor);
    });
    return born;
  };
  let born = [];
  if (reorder) flip([...q.itemNodes.values()].filter((n) => n.isConnected), () => { born = place(); });
  else born = place();
  born.forEach(enter);
}

function itemNode(q, it) {
  const face = el("article", { class: "queue-face", tabindex: "-1", dataset: { attentionItem: "", why: it.why } });
  const canAct = Boolean(q.ctx?.isHuman);
  const item = el("li", { class: "queue-item", dataset: { key: keyOf(it) } },
    ...(canAct ? [
      el("div", { class: "queue-back queue-back-right" }, el("span", {}, t("attention.swipeApprove")),
        el("button", { type: "button", class: "btn btn-ok queue-confirm", tabindex: "-1", dataset: { action: "confirm-approve" }, onclick: () => { close(face); run(q, item, "approve"); } }, t("attention.confirmApprove"))),
      el("div", { class: "queue-back queue-back-left", "aria-hidden": "true" }, el("span", {}, t("attention.swipeReject"))),
    ] : []),
    face);
  item._face = face;
  item._it = it;
  face.append(
    el("div", { class: "queue-head" },
      el("button", { type: "button", class: "queue-handle mono link", onclick: () => open(q, item) }),
      el("span", { class: "queue-title" })),
    el("div", { class: "queue-sub small muted" }, el("span", { class: "queue-kind" }), " ", el("span", { class: "queue-summary" })),
    el("div", { class: "queue-actions" }),
    ...(canAct ? [reasonForm(q, item)] : []));
  fill(q, item, it, true);
  if (canAct) swipe(q, item);
  return item;
}

function refresh(q, item, it) {
  item._it = it;
  fill(q, item, it, false);
}

// fill writes only what changed, so a surviving item keeps its nodes, focus and open state.
function fill(q, item, it, first) {
  const face = item._face;
  const set = (sel, text) => { const n = face.querySelector(sel); if (n.textContent !== text) n.textContent = text; };
  set(".queue-handle", it.handle || t("attention.title"));
  face.querySelector(".queue-handle").hidden = !it.handle;
  set(".queue-title", it.title || "");
  set(".queue-kind", whyText(it));
  set(".queue-summary", detailText(it));
  if (!first && item._sig === signature(it)) return;
  item._sig = signature(it);
  const button = (name, tone, extra = {}) => el("button", { type: "button", class: `btn ${tone}`, dataset: { action: name, ...extra.dataset }, onclick: extra.onclick || (() => run(q, item, name)) }, extra.text || label(name));
  // Navigation (Open) is never an action: a viewer keeps it even though q.ctx.isHuman gates every button above.
  const open_ = el("button", { type: "button", class: "btn btn-ghost", dataset: { nav: "open" }, onclick: () => open(q, item) }, t("attention.open"));
  const me = principalId(q.ctx?.me);
  const canAnswer = !it.ask?.addressee || it.ask.addressee === me;
  const buttons = q.ctx?.isHuman
    ? [...(it.ask
        ? (canAnswer ? (it.ask.options || []).map((o, i) => button("answer", i === 0 ? "btn-primary" : "btn-ghost", { text: humanToken("ask.option", o), dataset: { option: o }, onclick: () => (it.dossier_id ? run(q, item, "answer", { ask: item._it.ask, option: o }) : openAskSheet(q.ctx, item._it.ask, o)) })) : [])
        : (PRIMARY[it.next] || []).map(([name, tone]) => button(name, tone))), open_]
    : [open_];
  face.querySelector(".queue-actions").replaceChildren(...buttons);
}

function setReasonOpen(item, open, { animated = true } = {}) {
  item._reasonOpen = open;
  reveal(item._reason, open, { animated });
}

function reasonForm(q, item) {
  const input = el("input", { type: "text", class: "queue-reason-input", "aria-label": t("attention.reason"), placeholder: t("attention.reason") });
  const send = el("button", { type: "submit", class: "btn btn-danger", disabled: true, dataset: { action: "reason-send" } }, t("attention.send"));
  const form = el("form", { class: "queue-reason", hidden: true, onsubmit: (e) => {
    e.preventDefault();
    const reason = input.value.trim();
    if (!reason) return;
    setReasonOpen(item, false, { animated: false });
    run(q, item, item._it.next === "acknowledge" ? "dismiss" : "reject", { reason });
  } }, input, send);
  input.addEventListener("input", () => { send.disabled = input.value.trim() === ""; });
  form.addEventListener("keydown", (e) => { if (e.key === "Escape") { setReasonOpen(item, false); e.stopPropagation(); } });
  item._reason = form;
  item._reasonOpen = false;
  return form;
}

const open = (q, item) => item._it.handle && openItem(q.ctx, item._it.handle, undefined);

// run hides the item at once and hands the decision to act(). Undo, a refusal or a rollback brings it back in place.
async function run(q, item, name, extra = {}) {
  if (REASON.has(name) && extra.reason === undefined && !item._reasonOpen) {
    setReasonOpen(item, true);
    return void item._reason.querySelector("input").focus();
  }
  const key = keyOf(item._it);
  q.hidden.add(key);
  q.holding.add(key);
  const next = item.nextElementSibling || item.previousElementSibling;
  q.update(q.last);
  next?._face?.focus();
  if (name === "acknowledge" || name === "dismiss") extra.finding = { id: item._it.ref };
  const result = await act(q.ctx, item._it, name, extra);
  q.holding.delete(key);
  if (result === "undone" || result === "refused") { q.hidden.delete(key); q.update(q.last); }
}

function close(face) {
  clearTimeout(face._close);
  delete face.parentElement.dataset.open;
  face.classList.add("is-settling");
  face.style.transform = "";
}

// swipe: right arms Approve (resting open for a deliberate confirm tap), left opens the reason field. Neither acts.
function swipe(q, item) {
  const face = item._face;
  face.addEventListener("transitionend", () => face.classList.remove("is-settling"));
  drag(face, {
    axis: "x",
    onMove: (dx) => {
      clearTimeout(face._close);
      face.classList.remove("is-settling");
      item.dataset.side = dx > 0 ? "right" : "left";
      face.style.transform = `translateX(${Math.max(-REST_PX, Math.min(REST_PX, dx))}px)`;
    },
    onEnd: ({ dx }) => {
      const { next } = item._it;
      const armed = Math.abs(dx) >= Math.min(ARM_PX, face.offsetWidth * 0.35);
      if (armed && dx > 0 && next === "approve") {
        item.dataset.open = "approve";
        face.classList.add("is-settling");
        face.style.transform = `translateX(${REST_PX}px)`;
        face._close = setTimeout(() => close(face), OPEN_MS);
        return;
      }
      close(face);
      if (armed && dx < 0 && PRIMARY[next]) {
        setReasonOpen(item, true);
        item._reason.querySelector("input").focus();
      }
    },
  });
}
