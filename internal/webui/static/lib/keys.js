// Keyboard navigation: j/k row selection, Enter/→ expand, Esc collapse, g-then-letter view jumps,
// "?" shortcut overlay, and an ARIA live region. Read-only: nothing here mutates fleet state (K4).

import { el } from "./components.js";
import { t } from "./i18n.js";
import { reduced, reveal, scrollToAndFlash } from "./motion.js";

const ROWS = ".w-row, .item-row, tbody > tr, .feed-entry, .decisions-l3-row, .fleet-worker";
export const VIEW_JUMPS = [
  { key: "w", view: "work" },
  { key: "a", view: "activity" },
  { key: "f", view: "fleet" },
  { key: "i", view: "insights" },
];
const JUMP = Object.fromEntries(VIEW_JUMPS.map(({ key, view }) => [key, view]));
const INTERACTIVE = "a,button,summary,input,select,textarea,[contenteditable]";
const SELECTED = "row-selected";

export function isMac() {
  const platform = navigator.platform || navigator.userAgentData?.platform || navigator.userAgent || "";
  return /Mac/i.test(platform);
}

export const paletteKey = () => (isMac() ? "⌘K" : "Ctrl K");

export const isTyping = (target) => Boolean(target?.isContentEditable || target?.closest?.("input,textarea,select,[contenteditable]"));

export function commandShortcut(id) {
  const jump = VIEW_JUMPS.find((j) => `view:${j.view}` === id);
  return jump ? `g ${jump.key}` : "";
}

const baseShortcuts = () => [
  [`${paletteKey()} / /`, "keys.palette"],
  ["j / k", "keys.move"],
  ["Enter / →", "keys.expand"],
  ["Esc", "keys.collapse"],
  [VIEW_JUMPS.map((j) => `g ${j.key}`).join(" · "), "keys.jump"],
  ["?", "keys.help"],
];

const visible = (node) => node.getClientRects().length > 0;

export function createKeys({ viewRoot, go, palette, blocked }) {
  let current = null;
  let pendingG = 0;
  let help = null;
  let helpFocus = null;
  let viewShortcuts = [];
  const live = el("div", { id: "live-announce", class: "sr-only", role: "status", "aria-live": "polite" });
  document.body.append(live);

  const announce = (msg) => {
    live.textContent = msg;
  };

  // Innermost visible rows only: a row that contains other rows is a group, not a row.
  const rows = () => Array.from(viewRoot.querySelectorAll(ROWS)).filter((r) => !r.querySelector(ROWS) && visible(r));

  function select(row, { instant = false } = {}) {
    current?.classList.remove(SELECTED);
    current?.removeAttribute("aria-current");
    current = row;
    if (!row) return;
    row.classList.add(SELECTED);
    row.setAttribute("aria-current", "true");
    if (row.closest(".work-tree")) scrollToAndFlash(row.querySelector(".kr-band") || row, { instant });
    else row.scrollIntoView({ block: "nearest", behavior: instant || reduced() ? "auto" : "smooth" });
    announce((row.textContent || "").replace(/\s+/g, " ").trim().slice(0, 120));
  }

  function step(delta, instant = false) {
    const list = rows();
    if (list.length === 0) return;
    const at = current ? list.indexOf(current) : -1;
    select(list[Math.min(list.length - 1, Math.max(0, at < 0 ? (delta > 0 ? 0 : list.length - 1) : at + delta))], { instant });
  }

  const detailsOf = (row) => (row.matches("details") ? row : row.querySelector("details"));

  function expand() {
    const d = current && detailsOf(current);
    if (d) reveal(d, true);
    else current?.querySelector('a[href^="#/work/"]')?.click();
  }

  function collapse() {
    const d = current && detailsOf(current);
    if (d?.open) reveal(d, false);
    else select(null);
  }

  const shortcuts = () => [...baseShortcuts(), ...viewShortcuts];

  function setViewShortcuts(list) {
    viewShortcuts = Array.isArray(list) ? list : [];
  }

  function toggleHelp(open = !help) {
    if (help) {
      help.remove();
      help = null;
      const back = helpFocus;
      helpFocus = null;
      if (back?.isConnected) back.focus({ preventScroll: true });
    }
    if (!open) return;
    helpFocus = document.activeElement;
    const closeBtn = el("button", { type: "button", class: "btn btn-ghost btn-sm", onclick: () => toggleHelp(false) }, t("common.close"));
    const dialog = el(
      "div",
      { id: "shortcuts", class: "float-layer shortcuts", role: "dialog", "aria-modal": "true", "aria-label": t("keys.title") },
      el("div", { class: "shortcuts-head" }, el("h2", { class: "modal-title" }, t("keys.title")), closeBtn),
      el("dl", { class: "shortcut-list" }, shortcuts().map(([k, msg]) => [el("dt", {}, el("kbd", { class: "palette-kbd mono" }, k)), el("dd", {}, t(msg))])),
    );
    help = el("div", { class: "palette-scrim shortcuts-scrim", onmousedown: (ev) => ev.target === help && toggleHelp(false) }, dialog);
    help.addEventListener("keydown", (ev) => {
      if (ev.key !== "Escape" && ev.key !== "?") ev.stopPropagation();
      if (ev.key === "Tab") ev.preventDefault();
    });
    document.body.append(help);
    closeBtn.focus({ preventScroll: true });
  }

  // onKeydown returns true when it consumed the event.
  function onKeydown(ev) {
    if ((ev.metaKey || ev.ctrlKey) && ev.key.toLowerCase() === "k") {
      if (isTyping(ev.target) || blocked()) return false;
      ev.preventDefault();
      if (help) toggleHelp(false);
      palette.isOpen() ? palette.close() : palette.open();
      return true;
    }
    if (palette.isOpen()) {
      if (ev.key === "Escape") {
        ev.preventDefault();
        palette.close();
        return true;
      }
      return false;
    }
    if (ev.key === "Escape") {
      if (!help) return false;
      ev.preventDefault();
      toggleHelp(false);
      return true;
    }
    if (ev.metaKey || ev.ctrlKey || ev.altKey || isTyping(ev.target) || blocked()) return false;

    if (pendingG && Date.now() - pendingG < 1200 && JUMP[ev.key]) {
      pendingG = 0;
      go(`#/${JUMP[ev.key]}`);
      announce(t(`shell.view.${JUMP[ev.key]}`));
      return true;
    }
    pendingG = ev.key === "g" ? Date.now() : 0;

    const onItself = !ev.target.closest?.(INTERACTIVE);
    switch (ev.key) {
      case "/":
        ev.preventDefault();
        palette.isOpen() ? palette.close() : palette.open();
        return true;
      case "j": step(1, ev.repeat); return true;
      case "k": step(-1, ev.repeat); return true;
      case "?": toggleHelp(); return true;
      case "Enter":
      case "ArrowRight":
        if (!current || !onItself) return false;
        expand();
        return true;
      default: return false;
    }
  }

  return { onKeydown, announce, collapse, setViewShortcuts, shortcuts, selected: () => (current?.isConnected ? current : null) };
}
