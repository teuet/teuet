// The operator's action bar: the sticky footer of the item detail panel, the one place actions live. It shows the
// verdict, reactivate or Ask-option buttons L0's state calls for, "..." for the other steers, and the inline reason
// field that reject, dismiss, park, note and priority ask for. Every button calls act() (lib/optimistic.js); nothing
// here writes.

import { el, humanToken, visibleItemAsks } from "./components.js";
import { principalId } from "./format.js";
import { registerMessages, t } from "./i18n.js";
import { messages as actionsMessages } from "./messages/actions.js";
import { messages as detailMessages } from "./messages/detail.js";
registerMessages(actionsMessages);
registerMessages(detailMessages);
import { bindMenu, openLayer } from "./layer.js";
import { changeHeight } from "./motion.js";
import { act } from "./optimistic.js";

const TERMINAL = new Set(["confirmed", "cancelled"]);
const TONE = { approve: "btn-ok", reject: "btn-danger", reactivate: "btn-primary", park: "btn-ghost", priority: "btn-ghost", info: "btn-ghost", cancel: "btn-danger" };
const RECENT = "teuet.reasons";

// The bar's actions by dossier state: [primary, more]. A finished dossier only takes a note;
// only the item's owner sees state-changing steers, while allowed verdicts and notes stay visible.
export function barActions(state, isOwner = true) {
  if (TERMINAL.has(state)) return [[], ["info"]];
  if (!isOwner) return [state === "delivered" ? ["approve", "reject"] : [], ["info"]];
  if (state === "parked") return [["reactivate"], ["priority", "info", "cancel"]];
  return [state === "delivered" ? ["approve", "reject"] : [], ["park", "priority", "info", "cancel"]];
}

// ---- recent reasons (offered as chips, never pre-filled) ------------------------------------------------------------

export function recentReasons() {
  try {
    return JSON.parse(localStorage.getItem(RECENT) || "[]").slice(0, 5);
  } catch {
    return [];
  }
}
export function rememberReason(reason) {
  if (!reason) return;
  try {
    localStorage.setItem(RECENT, JSON.stringify([reason, ...recentReasons().filter((r) => r !== reason)].slice(0, 5)));
  } catch {
    // Best effort.
  }
}

// ---- the bar ----------------------------------------------------------------------------------------------------------

// cell: { dossier_id, handle, state }; view: the loaded dossier view. Null unless a signed-in human.
export function actionBar(ctx, cell, view) {
  if (!ctx?.isHuman || !view) return null;
  import("./action-sheet.js").catch(() => {}); // warm the held sheet so a hold-weight action opens at once
  const item = { ...cell, view };
  const me = principalId(ctx.me);
  const isOwner = Boolean(me && view.dossier?.owner === me);
  const [primary, more] = barActions(cell.state, isOwner);
  let menuCtrl = null;
  const button = (name) => el("button", { type: "button", class: `btn ${TONE[name]}`, dataset: { action: name, i18n: `action.${name}` }, onclick: (e) => {
    if (menuCtrl?.isOpen()) menuCtrl.close({ animated: false });
    else e.currentTarget.focus({ preventScroll: true });
    act(ctx, item, name);
  } }, t(`action.${name}`));
  const asks = visibleItemAsks(view)
    .filter((ask) => Boolean(me && ask.addressee === me))
    .flatMap((ask) =>
      (ask.options || []).map((option) => el("button", { type: "button", class: "btn btn-primary", dataset: { option, ask: ask.id }, onclick: () => act(ctx, item, "answer", { ask, option }) }, humanToken("ask.option", option))));
  let menu;
  if (more.length === 1) {
    menu = button(more[0]);
  } else {
    const sum = el("summary", { class: "btn btn-ghost", dataset: { i18nAriaLabel: "action.more" }, "aria-label": t("action.more") }, "…");
    menu = el("details", { class: "more-menu", dataset: { more: "" } }, sum, el("div", { class: "more-items" }, more.map(button)));
    menuCtrl = bindMenu(menu);
  }
  const bar = el("div", { class: "action-bar", role: "group", "aria-label": t("action.bar"), dataset: { actionBar: cell.dossier_id, i18nAriaLabel: "action.bar" } },
    el("div", { class: "ab-main" }, asks, primary.map(button), el("span", { class: "ab-gap" }), menu));
  bar.item = item;
  bar.dispose = () => {
    bar.inert = true;
    menuCtrl?.close({ animated: false, restoreFocus: false });
    bar.querySelector("[data-reason-form]")?.cancel();
    bar.remove();
  };
  return bar;
}

// ---- the inline reason field ------------------------------------------------------------------------------------------

const FIELD = {
  reject: { label: "opt.reason", required: true },
  dismiss: { label: "opt.reason", required: true },
  answer: { label: "opt.reason", required: true },
  park: { label: "opt.reason", required: true },
  info: { label: "opt.note", required: true },
  priority: { label: "opt.value", required: true, number: true },
};

// askInput opens the field in the item's footer, focuses it and resolves {reason, value} on send, null on cancel.
export function askInput(ctx, item, name) {
  const bar = document.querySelector(`[data-action-bar="${CSS.escape(item.dossier_id)}"]`);
  const spec = FIELD[name];
  if (!bar || bar.inert || !spec) return Promise.resolve(null);
  if (bar.querySelector("[data-reason-form]")) return Promise.resolve(null);
  const active = document.activeElement instanceof HTMLElement && document.activeElement !== document.body ? document.activeElement : null;
  const opener = (active && (bar.contains(active) || active.matches?.(".item-panel")))
    ? active
    : bar.querySelector(`[data-action="${CSS.escape(name)}"]`) || bar.querySelector("[data-more] > summary") || bar.closest(".item-panel");
  return new Promise((resolve) => {
    const input = el("input", { class: "input", type: spec.number ? "number" : "text", min: spec.number ? "0" : null, step: spec.number ? "1" : null, inputmode: spec.number ? "numeric" : null,
      autocomplete: "off", "aria-label": t(spec.label), placeholder: t(spec.label), dataset: { reasonInput: "" } });
    const send = el("button", { type: "submit", class: `btn ${TONE[name] || "btn-primary"}`, dataset: { reasonSend: "", i18n: "opt.send" } }, t("opt.send"));
    input.dataset.i18nAriaLabel = spec.label;
    const main = bar.querySelector(".ab-main");
    let closed = false;
    let layer = null;
    const done = (value, fromLayer = false) => {
      if (closed) return;
      closed = true;
      resolve(value);
      if (!fromLayer && layer?.isOpen()) layer.close({ animated: false, restoreFocus: false });
      if (bar.inert) return;
      const restore = () => {
        if (!form.isConnected) return;
        form.replaceWith(main);
        (opener?.isConnected ? opener : bar.closest(".item-panel"))?.focus({ preventScroll: true });
      };
      changeHeight(form, () => {
        main.hidden = false;
        form.replaceChildren(main);
      }, { onEnd: restore });
    };
    const ready = () => (spec.number ? /^\d+$/.test(input.value.trim()) : !spec.required || input.value.trim() !== "");
    const chips = spec.number ? [] : recentReasons().map((text) => el("button", { type: "button", class: "chip reason-chip", onclick: () => { input.value = text; input.dispatchEvent(new Event("input")); input.focus(); } }, text));
    const form = el("form", { class: "ab-input", dataset: { reasonForm: name }, onsubmit: (e) => {
      e.preventDefault();
      if (closed || !ready()) return;
      const text = input.value.trim();
      if (!spec.number) rememberReason(text);
      done(spec.number ? { value: Number(text) } : { reason: text });
    } },
      el("div", { class: "ab-fieldrow" }, input, send, el("button", { type: "button", class: "btn btn-ghost", dataset: { i18n: "opt.cancel" }, onclick: () => done(null) }, t("opt.cancel"))),
      chips.length ? el("div", { class: "reason-chips", role: "group", dataset: { i18nAriaLabel: "action.reason.recent" }, "aria-label": t("action.reason.recent") }, chips) : null);
    input.addEventListener("input", () => { send.disabled = !ready(); });
    send.disabled = true;
    form.cancel = () => done(null);
    const from = main.getBoundingClientRect().height;
    main.hidden = true;
    bar.append(form);
    layer = openLayer({
      node: form,
      modal: false,
      outside: false,
      opener,
      focus: input,
      escape: (ev) => { ev.preventDefault(); ev.stopPropagation(); done(null); return false; },
      onClose: () => done(null, true),
    });
    changeHeight(form, undefined, { from });
  });
}
