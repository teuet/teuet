// Keyboard navigation: j/k row selection, Enter/→ expand, Esc collapse, g-then-letter view jumps,
// "?" shortcut overlay, and an ARIA live region. Read-only: nothing here mutates fleet state (K4).

import { el } from "./components.js";
import { t } from "./i18n.js";

const ROWS = "[data-key], .item-row, tbody > tr";
const JUMP = { w: "work", a: "activity", f: "fleet", i: "insights" };
const INTERACTIVE = "a,button,summary,input,select,textarea,[contenteditable]";
const SELECTED = "row-selected";

const visible = (node) => node.getClientRects().length > 0;

export function createKeys({ viewRoot, go, palette, blocked }) {
  let current = null;
  let pendingG = 0;
  let help = null;
  const live = el("div", { id: "live-announce", class: "sr-only", role: "status", "aria-live": "polite" });
  document.body.append(live);

  const announce = (msg) => {
    live.textContent = msg;
  };

  // Innermost visible rows only: a row that contains other rows is a group, not a row.
  const rows = () => Array.from(viewRoot.querySelectorAll(ROWS)).filter((r) => !r.querySelector(ROWS) && visible(r));

  function select(row) {
    current?.classList.remove(SELECTED);
    current?.removeAttribute("aria-current");
    current = row;
    if (!row) return;
    row.classList.add(SELECTED);
    row.setAttribute("aria-current", "true");
    row.scrollIntoView({ block: "nearest" });
    announce((row.textContent || "").replace(/\s+/g, " ").trim().slice(0, 120));
  }

  function step(delta) {
    const list = rows();
    if (list.length === 0) return;
    const at = current ? list.indexOf(current) : -1;
    select(list[Math.min(list.length - 1, Math.max(0, at < 0 ? (delta > 0 ? 0 : list.length - 1) : at + delta))]);
  }

  const detailsOf = (row) => (row.matches("details") ? row : row.querySelector("details"));

  function expand() {
    const d = current && detailsOf(current);
    if (d) d.open = true;
    else current?.querySelector('a[href^="#/work/"]')?.click();
  }

  function collapse() {
    const d = current && detailsOf(current);
    if (d?.open) d.open = false;
    else select(null);
  }

  function toggleHelp(open = !help) {
    help?.remove();
    help = null;
    if (!open) return;
    const bindings = [
      ["⌘K / Ctrl-K", "keys.palette"],
      ["j / k", "keys.move"],
      ["Enter / →", "keys.expand"],
      ["Esc", "keys.collapse"],
      ["g w · g a · g f · g i", "keys.jump"],
      ["?", "keys.help"],
    ];
    help = el(
      "div",
      { id: "shortcuts", class: "float-layer shortcuts", role: "dialog", "aria-label": t("keys.title") },
      el("h2", { class: "modal-title" }, t("keys.title")),
      el("dl", { class: "shortcut-list" }, bindings.map(([k, msg]) => [el("dt", { class: "mono" }, k), el("dd", {}, t(msg))])),
    );
    document.body.append(help);
  }

  const typing = (target) => target?.matches?.("input,textarea,select,[contenteditable]");

  // onKeydown returns true when it consumed the event.
  function onKeydown(ev) {
    if ((ev.metaKey || ev.ctrlKey) && ev.key.toLowerCase() === "k") {
      ev.preventDefault();
      palette.isOpen() ? palette.close() : palette.open();
      return true;
    }
    if (palette.isOpen()) return false;
    if (ev.key === "Escape") {
      if (!help) return false;
      toggleHelp(false);
      return true;
    }
    if (ev.metaKey || ev.ctrlKey || ev.altKey || typing(ev.target) || blocked()) return false;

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
      case "j": step(1); return true;
      case "k": step(-1); return true;
      case "?": toggleHelp(); return true;
      case "Enter":
      case "ArrowRight":
        if (!current || !onItself) return false;
        expand();
        return true;
      default: return false;
    }
  }

  return { onKeydown, announce, collapse, selected: () => (current?.isConnected ? current : null) };
}
