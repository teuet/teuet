// Shared floating-layer helper for dialogs, sheets, drawers and menus; toasts share only dismissMessage().

import { DUR, finishAnimations, leave, reveal } from "./motion.js";

const FOCUSABLE = 'a[href], button:not(:disabled), input:not([type="hidden"]):not(:disabled), select:not(:disabled), textarea:not(:disabled), summary, [tabindex]:not([tabindex="-1"])';
const stack = [];
const byNode = new WeakMap();

const isVisible = (n) => Boolean(n && !n.hidden && !n.closest?.("[hidden],details:not([open])>:not(summary)") && (n.getClientRects?.().length ?? 1) > 0);
const focusables = (root) => [...root.querySelectorAll(FOCUSABLE)].filter(isVisible);

function focusFirst(root, preferred = null) {
  if (preferred && isVisible(preferred)) return void preferred.focus({ preventScroll: true });
  const target = root.querySelector("[autofocus]") || focusables(root)[0];
  if (target && isVisible(target)) return void target.focus({ preventScroll: true });
  if (!root.hasAttribute("tabindex")) root.tabIndex = -1;
  root.focus({ preventScroll: true });
}

function hasTyped(root) {
  for (const el of root.querySelectorAll("input, textarea")) {
    if (el.disabled || el.hidden || el.type === "hidden" || el.type === "checkbox" || el.type === "radio" || el.type === "search") continue;
    if (el.getAttribute("role") === "combobox" || el.closest("[hidden]")) continue;
    if (String(el.value || "").trim() !== "") return true;
  }
  return false;
}

function onKeydown(ev) {
  if (!stack.length) return;
  const top = stack[stack.length - 1];
  if (ev.key === "Escape") {
    if (typeof top.escape === "function" && !top.escape(ev)) return;
    ev.preventDefault();
    ev.stopPropagation();
    if (top.dismissible()) top.close({ reason: "escape" });
    return;
  }
  const modal = ev.key === "Tab" && stack.findLast((l) => l.modal);
  if (modal) {
    const list = focusables(modal.panel);
    if (list.length <= 1) {
      ev.preventDefault();
      list[0]?.focus({ preventScroll: true });
      return;
    }
    const first = list[0];
    const last = list[list.length - 1];
    const cur = document.activeElement;
    if (ev.shiftKey && (cur === first || !modal.panel.contains(cur))) {
      ev.preventDefault();
      last.focus({ preventScroll: true });
    } else if (!ev.shiftKey && (cur === last || !modal.panel.contains(cur))) {
      ev.preventDefault();
      first.focus({ preventScroll: true });
    }
  }
}

function onDocClick(ev) {
  if (!stack.length) return;
  const top = stack[stack.length - 1];
  if (!top.outside) return;
  const t = ev.target;
  if (top.panel.contains(t) || top.trigger?.contains(t)) return;
  if (top.backdrop && t !== top.backdrop) return;
  if (typeof top.outside === "function" && !top.outside(t)) return;
  if (top.modal) ev.stopPropagation();
  if (top.dismissible()) top.close({ reason: "outside" });
}

function syncListeners() {
  const on = stack.length > 0;
  if (on === syncListeners.on) return;
  syncListeners.on = on;
  const op = on ? "addEventListener" : "removeEventListener";
  document[op]("keydown", onKeydown, true);
  document[op]("click", onDocClick, true);
}
syncListeners.on = false;

export const hasOpenLayer = (below) => below ? stack.at(-1)?.node !== below : stack.some((l) => l.modal);

export function closeLayers() {
  while (stack.length) stack.at(-1).close({ animated: false, restoreFocus: false });
}

export function openLayer(opts) {
  const { node, backdrop = null, modal = Boolean(backdrop), outside = true, onClose = null, onClosed = null, exit = null, dur = DUR.leave, escape = true } = opts;
  const isDetails = node.tagName === "DETAILS";
  const panel = isDetails ? ([...node.children].find((c) => c.tagName !== "SUMMARY") || node) : node;
  const trigger = opts.trigger ?? (isDetails ? node.querySelector(":scope > summary") : null);

  let state = byNode.get(node);
  if (!state) {
    state = { gen: 0, opener: null, entry: null, leaving: false };
    byNode.set(node, state);
  }
  const activeOpener = document.activeElement instanceof HTMLElement && document.activeElement !== document.body ? document.activeElement : null;
  if (!state.entry && !state.leaving) state.opener = opts.opener ?? trigger ?? activeOpener;
  else if (opts.opener) state.opener = opts.opener;

  state.gen++;
  state.leaving = false;
  if (state.entry) {
    const idx = stack.indexOf(state.entry);
    if (idx >= 0) stack.splice(idx, 1);
    state.entry.cleanup?.();
    state.entry = null;
  }
  if (!isDetails && !opts.continuing) {
    finishAnimations(panel);
    if (backdrop) finishAnimations(backdrop);
  }
  panel.inert = false;
  delete panel.dataset.leaving;
  if (backdrop) {
    backdrop.inert = false;
    delete backdrop.dataset.leaving;
  }

  const stopModalKey = (ev) => {
    if (ev.key === "Escape" || ev.key === "?" || ((ev.metaKey || ev.ctrlKey) && ev.key.toLowerCase() === "k")) return;
    ev.stopPropagation();
  };
  if (modal) panel.addEventListener("keydown", stopModalKey);

  const close = ({ animated = true, restoreFocus = true, reason = "programmatic" } = {}) => {
    const idx = stack.indexOf(entry);
    if (idx < 0) return;
    stack.splice(idx, 1);
    state.entry = null;
    if (modal) panel.removeEventListener("keydown", stopModalKey);
    syncListeners();

    const myGen = state.gen;
    state.leaving = true;
    panel.inert = true;
    panel.dataset.leaving = "true";
    if (backdrop) {
      backdrop.inert = true;
      backdrop.dataset.leaving = "true";
    }
    onClose?.();

    const back = state.opener;
    const cur = document.activeElement;
    const keepClicked = reason === "outside" && !modal && cur && cur !== document.body && !node.contains(cur);
    if (restoreFocus && !keepClicked && back?.isConnected) back.focus({ preventScroll: true });

    const finish = () => {
      if (state.gen !== myGen) return;
      state.leaving = false;
      panel.inert = false;
      delete panel.dataset.leaving;
      if (backdrop) {
        backdrop.inert = false;
        delete backdrop.dataset.leaving;
      }
      onClosed?.();
    };

    if (isDetails) {
      trigger?.setAttribute("aria-expanded", "false");
      reveal(node, false, { animated, onEnd: finish });
      return;
    }
    if (!animated) return void finish();
    const frames = typeof exit === "function" ? exit() : exit;
    if (backdrop && backdrop !== panel) {
      leave(backdrop, { frames: [{ opacity: Number(backdrop.style.opacity || 1) }, { opacity: 0 }], dur, remove: false });
    }
    leave(panel, { frames, dur, onEnd: finish });
  };

  const entry = {
    node,
    panel,
    backdrop,
    trigger,
    modal,
    outside,
    escape,
    close,
    cleanup: () => { if (modal) panel.removeEventListener("keydown", stopModalKey); },
    dismissible: () => Boolean(escape) && !hasTyped(panel),
  };
  state.entry = entry;
  stack.push(entry);
  syncListeners();

  if (isDetails) {
    trigger?.setAttribute("aria-expanded", "true");
    reveal(node, true, { animated: opts.animated !== false });
  }
  focusFirst(panel, opts.focus);
  return { close, isOpen: () => stack.includes(entry) };
}

// bindMenu wires a <details> popover menu (account menu, action-bar more menu) to the shared layer helper.
export function bindMenu(details) {
  if (!details) return null;
  const summary = details.querySelector(":scope > summary");
  let handle = null;
  summary?.setAttribute("aria-expanded", String(details.open));
  const open = (opts = {}) => {
    handle = openLayer({ node: details, trigger: summary, opener: summary, modal: false, ...opts });
    return handle;
  };
  const close = (opts = {}) => handle?.close(opts);
  const isOpen = () => Boolean(handle?.isOpen());
  summary?.addEventListener("click", (ev) => {
    ev.preventDefault();
    if (isOpen()) close();
    else open();
  });
  return { open, close, isOpen };
}

const messageExit = (node) => (node.closest?.(".item-panel")
  ? [{ opacity: 1 }, { opacity: 0 }]
  : [{ opacity: 1, transform: "none" }, { opacity: 0, transform: "translateY(24px)" }]);

// dismissMessage runs a short mirrored exit via leave() on a toast message and makes it inert at once.
export function dismissMessage(node) {
  if (!node || !node.isConnected || node.dataset.leaving === "true") return Promise.resolve();
  const target = node.contains(document.activeElement) ? (node._opener?.isConnected && node._opener !== document.body ? node._opener : node.closest?.(".item-panel")) : null;
  node.inert = true;
  node.dataset.leaving = "true";
  target?.focus?.({ preventScroll: true });
  return leave(node, { frames: messageExit(node), dur: DUR.leave });
}
