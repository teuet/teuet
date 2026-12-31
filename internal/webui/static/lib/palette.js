// Command palette (⌘K / Ctrl-K): a keyboard-first, read-only hub. Jump between views, open a dossier by
// handle or id, toggle language/theme, open evidence for the selected row, copy its id. It opens instantly
// (no entrance motion) and never mutates fleet state (K4).

import { el, handleChildren } from "./components.js";
import { getLang, setLang, t } from "./i18n.js";
import { boardLanes, boardSnapshot, boardView } from "./api.js";
import { commandShortcut } from "./keys.js";
import { openLayer } from "./layer.js";
import { reduced } from "./motion.js";

const RECENT_KEY = "teuet.palette.recent";
const THEME_KEY = "teuet.theme";
const MAX_SHOWN = 50;

// --- Theme: html[data-theme] overrides the system preference; the choice persists. ---

export function initTheme() {
  try {
    const saved = localStorage.getItem(THEME_KEY);
    if (saved === "light" || saved === "dark") document.documentElement.dataset.theme = saved;
  } catch {
    /* storage unavailable: follow the system preference */
  }
}

export function toggleTheme() {
  const root = document.documentElement;
  const dark = root.dataset.theme ? root.dataset.theme === "dark" : matchMedia("(prefers-color-scheme: dark)").matches;
  const next = dark ? "light" : "dark";
  root.dataset.theme = next;
  try {
    localStorage.setItem(THEME_KEY, next);
  } catch {
    /* persistence is best effort */
  }
  return next;
}

// --- Fuzzy matching: ordered subsequence; lower is better, null is no match. ---

export function fuzzy(query, text) {
  const q = query.toLowerCase();
  const s = text.toLowerCase();
  let score = 0;
  let at = -1;
  for (const ch of q) {
    const i = s.indexOf(ch, at + 1);
    if (i < 0) return null;
    score += i - at - 1 - (i === 0 || " .-_/".includes(s[i - 1]) ? 1 : 0);
    at = i;
  }
  return score + s.length / 100;
}

const readRecent = () => {
  try {
    return JSON.parse(localStorage.getItem(RECENT_KEY)) || [];
  } catch {
    return [];
  }
};

function remember(id) {
  try {
    localStorage.setItem(RECENT_KEY, JSON.stringify([id, ...readRecent().filter((r) => r !== id)].slice(0, 8)));
  } catch {
    /* persistence is best effort */
  }
}

// --- Commands ---

// boardTargets flattens the Work board (cached under the same key work.js reads) into one list of Objectives,
// Key Results and items, so a typed handle or id only offers "Open" when it names a real node (K4: the
// palette renders what L0 already computed, it resolves nothing of its own).
function boardTargets(view) {
  const out = [];
  const add = (kind, h) => {
    if (!h) return;
    const id = h.id || h.dossier_id;
    if (id === "unfiled-objective" || id === "unfiled-kr") return;
    if (!h.handle && !id) return;
    out.push({ kind, id, handle: h.handle || "", title: h.title });
  };
  for (const lane of boardLanes(view)) {
    add("objective", lane.objective);
    for (const kr of lane.key_results || []) {
      add("kr", kr.progress?.key_result);
      for (const row of kr.rows || []) add("item", row);
    }
  }
  return out;
}

// targetCommand turns one flattened board node into an "Open" command, searchable (via matches()'s fuzzy pass)
// by its title and its handle alike, not just an exact id match.
// targetCommand's label is the item's own title or handle, with no "Open " prefix: once a query is typed
// every row in the list is a board target, so repeating the one verb on every line said nothing a reader
// didn't already know from being in this list (SPEC review: a results list that is "Open" fifty times).
function targetCommand(x, go) {
  const target = x.handle || x.id;
  return {
    id: `open:${x.id || x.handle}`,
    label: x.title || target,
    hint: x.handle || x.id || "",
    run: () => go(`#/work/${encodeURIComponent(target)}`),
  };
}

function dossierTargets(go) {
  const seen = new Set();
  const out = [];
  for (const a of document.querySelectorAll('#view-root a[href^="#/work/"], #view-root a[href^="#/dossier/"]')) {
    const href = a.getAttribute("href");
    if (seen.has(href)) continue;
    seen.add(href);
    const tail = decodeURIComponent(href.replace(/^#\/\w+\//, ""));
    out.push({ id: `target:${href}`, label: a.textContent.trim() || tail, hint: tail, run: () => go(href) });
  }
  return out;
}

// env: { views, go(hash), selected() -> row|null, announce(msg), viewCommands() -> [] }
function rootCommands(env) {
  const row = env.selected();
  const rowID = row?.dataset.key || row?.id || "";
  const evidence = row?.querySelector(".btn-evidence");
  const cmds = env.views.map((v) => {
    const id = `view:${v}`;
    const shortcut = commandShortcut(id);
    return { id, label: t("palette.view", { view: t(`shell.view.${v}`) }), hint: shortcut ? "" : `#/${v}`, shortcut, run: () => env.go(`#/${v}`) };
  });
  cmds.push({ id: "jump", label: t("palette.jump"), hint: "O1.KR2.W3", children: () => dossierTargets(env.go) });
  for (const extra of env.viewCommands?.() || []) cmds.push(extra);
  if (evidence) cmds.push({ id: "evidence", label: t("palette.evidence"), hint: rowID, run: () => evidence.click() });
  if (rowID) {
    cmds.push({
      id: "copy",
      label: t("palette.copy", { id: rowID }),
      hint: "",
      run: () => navigator.clipboard?.writeText(rowID).then(() => env.announce(t("palette.copied"))),
    });
  }
  cmds.push(
    { id: "lang", label: t("palette.lang"), hint: getLang() === "en" ? "中文" : "English", run: () => setLang(getLang() === "en" ? "zh" : "en") },
    { id: "theme", label: t("palette.theme"), hint: "", run: () => env.announce(toggleTheme()) },
  );
  return cmds;
}

// --- The layer ---

export function createPalette(env) {
  let box = null;
  let layer = null;
  let input = null;
  let list = null;
  let levels = []; // stack of { title, items }
  let shown = [];
  let active = 0;
  let targets = []; // the Work board flattened, for resolving a typed handle/id into an "Open" command

  const isOpen = () => Boolean(layer?.isOpen());

  // matches scores the current level's commands by fuzzy(label + hint); at the root level, with a query typed,
  // it also searches the board itself — every Objective, Key Result and work item, by title and by handle alike
  // (not only an exact handle/id match) — so typing a title like "Truncated lists" finds that work item
  // the same way typing its handle does. Only at the root, and only once something is typed: the base command
  // list stays short and board-free when the palette first opens.
  function matches() {
    const q = input.value.trim();
    const ql = q.toLowerCase();
    const base = levels[levels.length - 1].items;
    const items = q && levels.length === 1 ? [...base, ...targets.map((x) => targetCommand(x, env.go))] : base;
    const recent = readRecent();
    const scored = [];
    const seen = new Set();
    for (const item of items) {
      if (seen.has(item.id)) continue;
      const hay = `${item.label} ${item.hint || ""} ${item.shortcut || ""}`;
      const f = q ? fuzzy(q, hay) : 0;
      if (f === null) continue;
      seen.add(item.id);
      const r = recent.indexOf(item.id);
      // An exact substring or exact handle match answers the query outright, so it always outranks a
      // looser fuzzy hit -- whatever the fuzzy scorer's own gap cost happens to be for either one (SPEC
      // review: "stale" ranked "Stable…"/"Security…"/"State…" above an item whose text actually contains
      // "stale", only because fuzzy() charges a bigger gap cost for a late match than a short unrelated one).
      const exact = !q || hay.toLowerCase().includes(ql) || (item.hint || "").toLowerCase() === ql;
      scored.push({ item, tier: exact ? 0 : 1, rank: f - (r < 0 ? 0 : (8 - r) * 2) });
    }
    scored.sort((a, b) => (a.tier - b.tier) || (a.rank - b.rank));
    return scored.map((s) => s.item).slice(0, MAX_SHOWN);
  }

  function render() {
    shown = matches();
    active = Math.min(active, Math.max(0, shown.length - 1));
    list.textContent = "";
    shown.forEach((item, i) => {
      const on = i === active;
      list.append(
        el(
          "li",
          {
            id: `palette-opt-${i}`,
            class: `palette-item${on ? " is-active" : ""}`,
            role: "option",
            "aria-selected": on ? "true" : "false",
            onmousedown: (ev) => ev.preventDefault(),
            onclick: () => run(item),
          },
          el("span", {}, item.label),
          item.children
            ? el("span", { class: "palette-hint" }, "›")
            : item.shortcut
              ? el("kbd", { class: "palette-kbd mono" }, item.shortcut)
              : el("span", { class: "palette-hint mono" }, ...handleChildren(item.hint || "")),
        ),
      );
    });
    if (shown.length === 0) list.append(el("li", { class: "palette-empty" }, t("palette.empty")));
    input.setAttribute("aria-activedescendant", shown.length ? `palette-opt-${active}` : "");
    list.children[active]?.scrollIntoView?.({ block: "nearest", behavior: "auto" });
  }

  function stepActive(delta, repeat) {
    if (!shown.length) return;
    const prev = active;
    active = (active + delta + shown.length) % shown.length;
    if (list.children.length !== shown.length) return render();
    list.children[prev]?.classList.remove("is-active");
    list.children[prev]?.setAttribute("aria-selected", "false");
    const cur = list.children[active];
    cur?.classList.add("is-active");
    cur?.setAttribute("aria-selected", "true");
    input.setAttribute("aria-activedescendant", `palette-opt-${active}`);
    cur?.scrollIntoView?.({ block: "nearest", behavior: repeat || reduced() ? "auto" : "smooth" });
  }

  function run(item) {
    if (item.children) {
      levels.push({ items: item.children() });
      input.value = "";
      active = 0;
      render();
      return;
    }
    remember(item.id);
    close();
    item.run();
  }

  function onKey(ev) {
    const move = { ArrowDown: 1, ArrowUp: -1 }[ev.key];
    if (move) {
      stepActive(move, ev.repeat);
    } else if (ev.key === "Enter") {
      if (shown[active]) run(shown[active]);
    } else {
      return;
    }
    ev.preventDefault();
    ev.stopPropagation();
  }

  function open() {
    if (isOpen()) return;
    document.getElementById("palette")?.remove();
    levels = [{ items: rootCommands(env) }];
    active = 0;
    const snap = boardSnapshot();
    if (snap) {
      targets = boardTargets(snap);
    } else {
      targets = [];
      boardView().fresh.then((view) => {
        targets = boardTargets(view);
        if (isOpen()) render();
      }, () => null);
    }
    input = el("input", {
      class: "palette-input",
      type: "text",
      role: "combobox",
      autocomplete: "off",
      spellcheck: "false",
      "aria-autocomplete": "list",
      "aria-expanded": "true",
      "aria-controls": "palette-list",
      "aria-label": t("palette.title"),
      placeholder: t("palette.placeholder"),
      onkeydown: onKey,
      oninput: () => {
        active = 0;
        render();
      },
    });
    list = el("ul", { id: "palette-list", class: "palette-list", role: "listbox", "aria-label": t("palette.title") });
    const dialog = el("div", { class: "float-layer palette-box", role: "dialog", "aria-modal": "true", "aria-label": t("palette.title") }, input, list);
    const scrim = el("div", { id: "palette", class: "palette-scrim" }, dialog);
    box = scrim;
    document.body.append(scrim);
    render();
    layer = openLayer({
      node: dialog,
      backdrop: scrim,
      focus: input,
      exit: [{ opacity: 1, transform: "none" }, { opacity: 0, transform: "translateY(8px)" }],
      onClose: () => {
        if (box === scrim) box = null;
        layer = null;
      },
      onClosed: () => scrim.remove(),
    });
  }

  function close() {
    layer?.close();
  }

  return { open, close, isOpen };
}
