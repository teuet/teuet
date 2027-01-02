// Work: the one Objective > Key Result > item tree with its Objective rail and goal map. A click selects, the
// selected item opens in the detail panel (lib/item-detail.js) and the tree never navigates away. render() paints
// cache or skeleton and returns; the board hydrates in place, and every later update patches by data-key so nodes,
// scroll and focus survive (R1, R5).
import { patchList, sync } from "../lib/live.js";
import { createMap } from "../lib/goal-map.js";
import { boardLanes, boardView, primeBoard, sameItem } from "../lib/api.js";
import { parseDate, principalId, shortID } from "../lib/format.js";
import { agoText } from "../lib/time.js";
import { el, humanToken, renderErrorState, renderSwitch } from "../lib/components.js";
import { t } from "../lib/i18n.js";
import { isTyping } from "../lib/keys.js";
import { hasOpenLayer, openLayer } from "../lib/layer.js";
import { skeleton, whenSlow, scrollToAndFlash, isGliding, whenGlideEnds, frame, beginUpdate, finishAnimations, select, reveal, animate, reduced, observeLiveMotion, observeReveals } from "../lib/motion.js";
import { pullToRefresh, hoverIntent } from "../lib/gesture.js";
import {
  createBlock, createRail, patchBlock, patchPlanning, patchRail, shownRows, step, stageName, statusName, outcomeText,
  unfoldKR, expandAll, allExpanded, workerLabel, STAGES, EARLY_STAGES, LATE_STAGES,
} from "../lib/tree.js";

const KNOWN_STAGES = [...STAGES, ...EARLY_STAGES, ...LATE_STAGES];

const hashParts = () => {
  const [path, query] = window.location.hash.replace(/^#\/?/, "").split("?");
  const [view, id] = path.split("/");
  const raw = id ? decodeURIComponent(id) : "";
  // id is lowercased for matching cells/tree nodes case-insensitively; rawId keeps what the
  // reader actually typed, for the one place nothing was found and the panel reports the
  // handle back to them (goal item 1: as typed, never lowercased).
  const params = new URLSearchParams(query || "");
  return { view, id: raw.toLowerCase(), rawId: raw, stage: params.get("stage") || "", mode: params.get("view") || "", full: params.get("full") === "1" };
};
const isDirectItemHash = (id) => Boolean(id) && !/^o\d+(\.kr\d+)?$/i.test(id);

// This module loads only once the shell already knows it is rendering Work for a signed-in reader
// (app.js imports it from inside renderActiveRoute(), itself only reached past the sign-in check),
// so priming the board read the moment the module is evaluated -- before render() itself runs --
// starts it alongside health/attention rather than after them (W70 requirement 1), with no need
// for the shell to know, from the route name alone, that Work is what needs a board at all.
primeBoard();

const FIRST_SLICE = 4;
const SLICE = 20; // rows revealed per idle slice, split across KRs as needed (R2: no slice's own task exceeds ~200ms even under CPU throttling)

// The panel and the optimistic action path belong to sibling modules; keep only a successful load so a
// brief outage never leaves clicks silent until a full reload.
let loaded = null;
const modules = () => (loaded ? Promise.resolve(loaded) : Promise.all([
  import("../lib/item-detail.js"),
  import("../lib/optimistic.js"),
]).then(([detail, optimistic]) => (loaded = { ...detail, ...optimistic })));
if (isDirectItemHash(hashParts().id)) modules().catch(() => {});

let pendingPanel = null;
function clearPendingPanel() {
  if (!pendingPanel) return false;
  const p = pendingPanel;
  if (!p.layer.isOpen()) return true;
  pendingPanel = null;
  if (!loaded || !isDirectItemHash(hashParts().id)) p.layer.close({ animated: false });
  else {
    // The loaded detail takes over this node and its running layer.
    p.opener?.focus({ preventScroll: true });
    queueMicrotask(() => {
      if (p.layer.isOpen()) p.layer.close({ animated: false, restoreFocus: false });
    });
  }
  return false;
}
function showPendingPanel(handle, title = "") {
  if (loaded && !pendingPanel) return;
  const phoneMode = !!globalThis.matchMedia?.("(max-width: 640px)").matches;
  if (!pendingPanel) {
    const opener = document.activeElement !== document.body ? document.activeElement : null;
    const scrim = phoneMode ? el("div", { class: "ip-scrim", dataset: { itemScrim: "", pendingPanel: "" } }) : null;
    const panel = el("aside", {
      class: "item-panel",
      role: "dialog",
      tabindex: "-1",
      "aria-modal": phoneMode ? "true" : "false",
      "aria-labelledby": "ip-title",
      dataset: { itemPanel: "", pendingPanel: "", mode: phoneMode ? "sheet" : "panel" },
    },
      el("header", { class: "ip-head" }, el("span", { class: "ip-grabber", "aria-hidden": "true" }),
        el("div", { class: "ip-navrow" }), el("nav", { class: "ip-context" })),
      el("div", { class: "ip-body" },
        el("div", { class: "ip-intro" },
          el("p", { class: "ip-handle mono muted small", dataset: { itemHandle: "" } }),
          el("h2", { class: "ip-title", id: "ip-title", tabindex: "-1", dataset: { itemTitle: "" } })),
        skeleton("detail")));
    if (scrim) document.body.append(scrim);
    if (hashParts().full) {
      panel.dataset.full = "1";
      document.body.dataset.itemFull = "1";
    }
    document.body.append(panel);
    const entry = { panel, opener };
    entry.open = () => openLayer({
      node: panel,
      backdrop: scrim,
      from: phoneMode ? "bottom" : "right",
      tabs: phoneMode && document.querySelector(".nav-tabs"),
      modal: phoneMode,
      outside: phoneMode || ((target) => !target.closest("a, button, summary, input, select, textarea, [role=button], [tabindex='0']")),
      opener,
      focus: panel,
      onClose: () => {
        delete document.body.dataset.itemOpen;
        if (pendingPanel !== entry) return;
        if (W) {
          W.selected = "";
          markSelected();
        }
        if (hashParts().id) {
          if (W.ctx.route?.hash === location.hash) history.replaceState(null, "", location.hash.split("/").slice(0, 2).join("/"));
          else history.back();
        }
      },
      onClosed: () => {
        panel.remove();
        scrim?.remove();
        delete document.body.dataset.itemFull;
        if (pendingPanel === entry) pendingPanel = null;
      },
    });
    pendingPanel = entry;
  }
  if (!pendingPanel.layer?.isOpen()) {
    document.body.dataset.itemOpen = "1";
    pendingPanel.layer = pendingPanel.open();
  }
  const nav = pendingPanel.panel.querySelector(".ip-context");
  const intro = pendingPanel.panel.querySelector(".ip-intro");
  const ctx = W.cells.get(W.selected);
  if (!ctx) {
    nav.replaceChildren(el("div", { class: "skeleton skeleton-line" }), el("div", { class: "skeleton skeleton-line" }));
    intro.hidden = true;
    intro.querySelector("[data-item-handle]").textContent = "";
    intro.querySelector("[data-item-title]").textContent = "";
    return;
  }
  intro.hidden = false;
  nav.replaceChildren();
  for (const [kind, item] of [["o", ctx.objective], ["kr", ctx.kr]]) {
    const link = el("span", { class: "ip-ctx-link ip-ctx-" + kind },
      el("span", { class: "ip-ctx-pill mono" }, item?.handle?.split(".").pop()),
      el("span", { class: "ip-ctx-title" }, item?.title));
    nav.append(link);
    patchPlanning(link, item);
  }
  intro.querySelector("[data-item-handle]").textContent = handle || "";
  intro.querySelector("[data-item-title]").textContent = title || handle || "";
}

let W = null; // the Work page that is shown

// ---- selection -----------------------------------------------------------------------------------------
const cellOf = (id) => [...W.cells.values()].find((c) => sameItem(c, id));
const rowOf = (c) => c && W.tree.querySelector(`.w-row[data-key="w:${CSS.escape(c.dossier_id)}"]`);

function markSelected(animateSelection = false) {
  const prev = W.root.querySelector('.w-row[aria-current="true"]');
  W.root.querySelectorAll('[aria-current="true"]:not(.row-selected)').forEach((n) => n.removeAttribute("aria-current"));
  const row = rowOf(W.cells.get(W.selected));
  row?.setAttribute("aria-current", "true");
  if (animateSelection && row && row !== prev) select(row);
}

// unfoldTo opens the KR that owns cell c, if its block has rendered, so a selected item is never hidden behind a
// collapse or among the rows its KR does not show yet.
function unfoldTo(c) {
  const blk = c && W.tree.querySelector(`.kr[data-kr-id="${CSS.escape(String(c.kr_id ?? ""))}"]`);
  if (blk) unfoldKR(blk, c);
}

// The router attaches a new page after render and then places the scroll: a jump waits for both.
function whenShown(fn, jump = false) {
  const { root, ctx } = W;
  if (root.isConnected) return fn();
  const y = window.scrollY;
  const wait = () => {
    if (W.root !== root || ctx.isCurrent?.(root) === false) return;
    if (root.isConnected) {
      if (!jump || !window.scrollY) fn();
    } else if (!jump || window.scrollY === y) frame(wait);
  };
  frame(wait);
}

// selectCell reveals cell c's row: unfold its KR, mark it current, and glide if off-screen.
function selectCell(c, resame, opts) {
  unfoldTo(c);
  let row = rowOf(c);
  if (!W.painted) {
    paintAll();
    unfoldTo(c);
    row = rowOf(c);
  }
  W.sought = row ? "" : c.dossier_id; // a later slice may still bring its Key Result
  markSelected(!resame);
  if (!row || resame) return;
  const reveal = () => {
    if (row.isConnected) scrollToAndFlash(row, opts);
  };
  whenShown(reveal, true);
}

// pick selects an item: one history entry for the first selection, a replace for every move after it, so Back closes the panel.
// The tree already holds the board (W.view); it hands the panel its own locate() lookup so opening never asks
// the board again, or re-renders the tree, just to open an item that is already on screen (R1).
function pick(c, stage = "") {
  const item = `#/work/${encodeURIComponent(c.handle)}`;
  const hash = `${item}${stage ? `?stage=${stage}` : ""}`;
  if (window.location.hash !== hash) window.history[W.selected ? "replaceState" : "pushState"](null, "", hash);
  const resame = W.selected === c.dossier_id;
  W.selected = c.dossier_id;
  selectCell(c, resame);
  showPendingPanel(c.handle, c.title);
  modules().then((m) => {
    const dismissed = clearPendingPanel();
    clearFailed();
    // A later click can leave this item while the detail module is loading; another stage of it still opens.
    if (!dismissed && window.location.hash.split("?")[0] === item) m.openItem?.(W.ctx, c.handle, stage, false, m.locate?.(W.view, c.handle));
  }, (err) => {
    clearPendingPanel();
    if (window.location.hash.split("?")[0] === item) fail(err, () => pick(c, stage));
  });
}

// ---- prefetch and the stage preview --------------------------------------------------------------------

const asked = new Map();
async function fallbackWarm(c) {
  if (!asked.has(c.dossier_id)) {
    const p = import("../lib/api.js").then((a) => a.getDossier(c.dossier_id)).catch((err) => {
      asked.delete(c.dossier_id);
      throw err;
    });
    asked.set(c.dossier_id, p);
  }
  return asked.get(c.dossier_id);
}
const warm = (c) => modules().then((m) => (m.prefetchItem ? m.prefetchItem(W.ctx, c.handle, m.locate?.(W.view, c.handle)) : fallbackWarm(c))).catch(() => null);

let tip = null;
let tipAnchor = null;
function hideTip(anchor) {
  if (anchor && anchor !== tipAnchor) return;
  tip?.remove();
  tip = null;
  tipAnchor = null;
}

function tipLines(c, stage, asOf) {
  const p = step(c, stage);
  const w = p.worker || c.worker;
  const role = w ? humanToken("run.role", w.role) : "";
  const label = w ? workerLabel(w) : "";
  const h = c.headline || {};
  const since = p.ended_at || (h.stage === stage ? h.since : "");
  return [
    el("div", { class: "tip-head" }, `${stageName(p.name || stage)} · ${statusName(p.status)}`),
    since ? el("div", { class: "tip-line" }, t("work.tip.when", { status: statusName(p.status), when: agoText(since, asOf) })) : null,
    w ? el("div", { class: "tip-line mono" }, [role, label !== role && label].filter(Boolean).join(" · ")) : null,
    p.attempts > 1 ? el("div", { class: "tip-line" }, t("work.tip.reruns", { n: p.attempts })) : null,
  ];
}

function placeTip(anchor, mine) {
  tip = mine;
  tipAnchor = anchor;
  document.body.append(mine);
  const r = anchor.getBoundingClientRect();
  const w = mine.offsetWidth;
  mine.style.left = `${Math.max(8, Math.min(window.innerWidth - w - 8, r.left + r.width / 2 - w / 2))}px`;
  mine.style.top = `${r.bottom + 6 + mine.offsetHeight > window.innerHeight ? Math.max(8, r.top - mine.offsetHeight - 6) : r.bottom + 6}px`;
}

function showTip(cell, row) {
  hideTip();
  const [c, stage] = [row._cell, cell.dataset.stage];
  const mine = el("div", { class: "w-tip", role: "tooltip" }, tipLines(c, stage, W.view?.as_of));
  placeTip(cell, mine);
  Promise.all([modules(), warm(c)]).then(([m, view]) => {
    if (tip === mine && view && m.stageSummary) mine.append(el("div", { class: "tip-line tip-summary" }, m.stageSummary(view, stage, c, rowHooks.me)));
  }).catch(() => {});
}

function showTitleTip(anchor, titleEl) {
  const text = titleEl?.title || titleEl?.textContent?.trim();
  if (!text) return;
  if (titleEl.scrollWidth <= titleEl.clientWidth + 1 && titleEl.scrollHeight <= titleEl.clientHeight + 1) return;
  hideTip();
  placeTip(anchor, el("div", { class: "w-tip", role: "tooltip" }, el("div", { class: "tip-head" }, text)));
}

// Every row is bound once at creation: click selects, hover or focus prefetches, a cell shows its preview.
const rowHooks = {
  get me() { return principalId(W.ctx.me); },
  get status() { return W.status; },
  bindTitle(anchor, titleEl) {
    hoverIntent(anchor, { onOpen: () => showTitleTip(anchor, titleEl), onClose: () => hideTip(anchor) });
  },
  bind(row) {
    row.addEventListener("click", (e) => {
      if (e.target.closest("a")) e.preventDefault();
      const line = W.status.get(row._cell.dossier_id);
      pick(row._cell, e.target.closest(".cell, .w-mark")?.dataset.stage || (line?.why === "failed" ? line.stage : ""));
    });
    row.addEventListener("keydown", (e) => {
      if (e.target === row && (e.key === "Enter" || e.key === " ")) { e.preventDefault(); pick(row._cell); }
    });
    // Warm the dossier view on pointerdown/touchstart, not just on click: by the time the click (or tap) fires
    // and opens the panel, the fetch is usually already in flight or done.
    row.addEventListener("pointerdown", () => warm(row._cell));
    hoverIntent(row, { open: 150, close: 0, longPress: 1e9, onOpen: () => warm(row._cell) });
    for (const cell of row.querySelectorAll(".cell, .w-mark")) {
      hoverIntent(cell, { onOpen: () => showTip(cell, row), onClose: () => hideTip(cell) });
    }
  },
};

// ---- the tree ------------------------------------------------------------------------------------------

// The sticky Objective header compresses once its block has scrolled 24px under the top bar: an observer on a sentinel, no scroll handler.
let compactor;
function watchBlock(obj) {
  if (typeof IntersectionObserver !== "function") return;
  if (!compactor) {
    const stick = parseFloat(getComputedStyle(obj.querySelector(".o-head")).top) || 48;
    compactor = new IntersectionObserver((entries) => {
      for (const e of entries) e.target.parentElement.classList.toggle("is-compact", !e.isIntersecting && e.boundingClientRect.top < (e.rootBounds?.top ?? 0));
    }, { rootMargin: `-${stick + 24}px 0px 0px 0px` });
  }
  compactor.observe(obj.querySelector(".o-sentinel"));
}

const isNarrowLayout = () => Boolean(window.matchMedia?.("(max-width: 900px)").matches);

// The rail's accent mark follows the Objective currently in view.
let here;
function scheduleHere() {
  if (!W?.root.isConnected || W._hereQueued) return;
  W._hereQueued = true;
  frame(() => {
    if (!W) return;
    W._hereQueued = false;
    markHere();
  });
}
function watchKR(blk) {
  if (typeof IntersectionObserver !== "function") return;
  here ??= new IntersectionObserver(() => scheduleHere(), { rootMargin: "-120px 0px 0px 0px", threshold: [0, 1] });
  here.observe(blk.querySelector(".kr-band"));
}
function syncNavOffset(height) {
  if (!W?.rail?.isConnected || !isNarrowLayout()) return;
  const h = height ?? W.rail.getBoundingClientRect().height;
  const next = `${Math.ceil(h)}px`;
  if (W._railH !== next) {
    W._railH = next;
    W.root.style.setProperty("--rail-h", next);
  }
}
function activeCutoff() {
  return (W?.rail && isNarrowLayout())
    ? Math.ceil(W.rail.getBoundingClientRect().bottom) + 24
    : 140;
}
function currentObjective(blocks) {
  if (W?.jumpedObj) {
    if (W.jumpedAt != null && Math.abs(Math.round(window.scrollY) - W.jumpedAt) <= 2) {
      const idx = blocks.findIndex((b) => b.dataset.key === W.jumpedObj);
      if (idx >= 0) return idx;
    }
    W.jumpedObj = "";
    W.jumpedAt = null;
  }
  if (!W?.scrolled) return 0;
  const cut = activeCutoff();
  return blocks.filter((b) => b.getBoundingClientRect().top <= cut).length - 1;
}
function markHere() {
  if (!W?.root.isConnected) return;
  W._hereMarked = true;
  const blocks = [...W.tree.querySelectorAll(".o-block:not([data-leaving])")];
  const obj = blocks[Math.max(0, currentObjective(blocks))];
  const previous = W.rail.querySelector("[aria-current]");
  const entry = obj && W.rail.querySelector(`[data-target="${CSS.escape(obj.dataset.key)}"]`);
  const narrow = isNarrowLayout();
  const list = narrow ? W.rail.querySelector(".rail-list") : null;
  // Read all geometry before writing aria-current or mark styles so no read follows a write.
  let scrollDelta = 0;
  let scrollLeft = null;
  if (previous !== entry && entry) {
    if (!narrow && W.rail.scrollHeight > W.rail.clientHeight) {
      const rail = W.rail.getBoundingClientRect();
      const active = entry.getBoundingClientRect();
      if (active.top < rail.top) scrollDelta = active.top - rail.top;
      else if (active.bottom > rail.bottom) scrollDelta = active.bottom - rail.bottom;
    } else if (narrow && !W.railPointer && !W.railTouch && list && list.scrollWidth > list.clientWidth) {
      const box = list.getBoundingClientRect();
      const active = entry.getBoundingClientRect();
      const pad = Math.min(32, Math.max(0, (box.width - active.width) / 2));
      let delta = 0;
      if (active.left < box.left + pad) delta = active.left - (box.left + pad);
      else if (active.right > box.right - pad) delta = active.right - (box.right - pad);
      if (delta) {
        const target = Math.max(0, Math.min(list.scrollWidth - list.clientWidth, list.scrollLeft + delta));
        if (Math.abs(target - list.scrollLeft) >= 1) scrollLeft = target;
      }
    }
  }
  const top = entry && !narrow ? entry.offsetTop : 0;
  const height = entry && !narrow ? entry.offsetHeight : 0;
  if (previous !== entry) {
    previous?.removeAttribute("aria-current");
    entry?.setAttribute("aria-current", "location");
    if (scrollDelta) W.rail.scrollTop += scrollDelta;
    if (scrollLeft !== null) list.scrollTo?.({ left: scrollLeft, behavior: reduced() ? "instant" : "smooth" });
  }
  const mark = W.rail.querySelector(".rail-mark");
  const hide = !entry;
  if (mark.hidden !== hide) mark.hidden = hide;
  if (entry && !narrow) {
    const transform = `translateY(${top}px)`;
    const hPx = `${height}px`;
    if (mark.style.transform !== transform) mark.style.transform = transform;
    if (mark.style.height !== hPx) mark.style.height = hPx;
  }
}
window.addEventListener("scroll", () => {
  if (!W?.root.isConnected) return;
  W.scrolled = true;
  scheduleHere();
}, { passive: true });

// toggleExpandAll flips every Key Result between all its rows and its first ones; syncExpandAllLabel
// keeps its button's own wording ("Expand all" / "Collapse all") matching the tree's real fold
// state, including after a reader opens or closes a KR by hand.
function toggleExpandAll(expand = !allExpanded(W.tree)) {
  const place = holdPlace();
  paintAll();
  expandAll(W.tree, expand ? "all" : "");
  // Rows under the sticky heading can still count as in view. Settle those before restoring the anchor.
  for (const rows of W.tree.querySelectorAll(".kr-rows")) {
    if (place.above(rows) && rows.getBoundingClientRect().bottom <= 140) finishAnimations(rows);
  }
  place.back();
  // Scrolling to the anchor can compress the Objective header on the next frame.
  const y = window.scrollY;
  frame(() => { if (window.scrollY === y) place.back(); });
  syncExpandAllLabel();
  settleOffscreen();
  W.liveMotion?.sync();
  W.reveals?.sync();
}

// settleOffscreen lets the browser lay out every .kr-rows at the current width (recording each
// list's real height via contain-intrinsic-block-size: auto) before skipping off-screen lists.
function settleOffscreen(ready = W?.painted) {
  if (!W?.tree) return;
  delete W.tree.dataset.settled;
  const w = W;
  const gen = (w._settleGen = (w._settleGen || 0) + 1);
  if (!ready || w.tree.hidden) return;
  const arm = () => whenShown(() => frame(() => frame(() => {
    if (W === w && w._settleGen === gen && w.painted && !w.tree.hidden) w.tree.dataset.settled = "true";
  })));
  if (document.fonts && document.fonts.status !== "loaded") document.fonts.ready.then(arm);
  else arm();
}

function syncExpandAllLabel() {
  if (!W.expandButton) return;
  const label = t(allExpanded(W.tree) ? "work.collapseAll" : "work.expandAll");
  if (W.expandButton.textContent !== label) W.expandButton.textContent = label;
}

// paintAll finishes a sliced load at once, so no later slice moves what the reader is taken to.
function paintAll() {
  settle();
  if (!W.view || W.painted) return;
  paint(W.view, Infinity, beginUpdate(W.root, false));
  W.painted = true;
}

// scrollToKR brings a Key Result's block into view (from a meter segment or the rail), unfolding it first.
function scrollToKR(id, opts) {
  if (W.viewMode === "people") setViewMode("goal");
  paintAll();
  finishAnimations(W.rail);
  syncNavOffset();
  const blk = W.tree.querySelector(`.kr[data-kr-id="${CSS.escape(String(id))}"]`);
  if (!blk) return;
  unfoldKR(blk);
  const band = blk.querySelector(".kr-band");
  scrollToAndFlash(band && !band.hidden ? band : blk.closest(".o-block") || blk, opts);
}

function jumpTo(target, opts) {
  if (W.viewMode === "people") setViewMode("goal");
  paintAll();
  finishAnimations(W.rail);
  syncNavOffset();
  const obj = W.tree.querySelector(`[data-key="${CSS.escape(target)}"]`);
  if (!obj) return;
  const gen = (W._jumpGen = (W._jumpGen || 0) + 1);
  W.jumpedObj = "";
  W.jumpedAt = null;
  scrollToAndFlash(obj, opts);
  whenGlideEnds(() => {
    if (!W?.root.isConnected || !obj.isConnected || W._jumpGen !== gen) return;
    const r = obj.getBoundingClientRect();
    if (r.top < window.innerHeight && r.bottom > 0) {
      W.jumpedObj = target;
      W.jumpedAt = Math.round(window.scrollY);
      scheduleHere();
    }
  });
}

function jumpFromMap({ kr, item }) {
  if (kr) return scrollToKR(kr);
  const c = W.cells.get(item);
  if (!c) return;
  if (W.viewMode === "people") setViewMode("goal");
  paintAll();
  unfoldTo(c);
  const row = rowOf(c);
  row?.focus({ preventScroll: true });
  if (row) scrollToAndFlash(row);
}

// lastConfirmedText names the most recently confirmed row when nothing is in flight.
function lastConfirmedText(view) {
  let best = null;
  for (const lane of boardLanes(view)) {
    for (const kr of lane.objective.closed ? [] : lane.key_results || []) {
      for (const c of kr.rows || []) {
        if (c.state !== "confirmed") continue;
        const ended = parseDate(step(c, "confirm").ended_at);
        if (ended && (!best || ended > best.ended)) best = { ended, c };
      }
    }
  }
  if (!best) return "";
  const outcome = outcomeText(best.c.outcome);
  return t(outcome ? "work.lastDone" : "work.lastConfirmed", { handle: best.c.handle, when: agoText(best.ended, view.as_of), outcome });
}

// rowsPlan budgets how many rows of each KR this paint reveals (chunked per KR).
function rowsPlan(lane, left) {
  return (lane.key_results || []).map((kr) => {
    const own = shownRows(kr);
    if (left.n === Infinity || own.length <= left.n) {
      left.n -= own.length;
      return { kr, rows: own };
    }
    const rows = left.n > 0 ? own.slice(0, left.n) : undefined;
    left.n = 0;
    return { kr, rows };
  });
}

// rowsComplete says whether plan's rows already cover every one of kr's own rows (R2's definition of "this
// Key Result needs no further chunk").
const rowsComplete = ({ kr, rows }) => rows !== undefined && rows.length === shownRows(kr).length;

// holdPlace notes the first band or row the reader sees below the Objective head, once all above the tree is
// out of sight. back() puts that one where it stood, whatever came or went above it since; above(node) says
// that node stands before it.
function holdPlace() {
  if (!W.scrolled && !window.scrollY) return { above: () => false, back() {} };
  const seen = (n) => n.getBoundingClientRect().bottom > 140;
  const blk = W.tree.getBoundingClientRect().top < 0 ? [...W.tree.querySelectorAll(".kr")].find(seen) : null;
  const anchor = blk && [...blk.querySelectorAll(".kr-band, .w-row")].find(seen);
  const top = Math.round(anchor?.getBoundingClientRect().top);
  return {
    above: (node) => Boolean(anchor && anchor.compareDocumentPosition(node) & Node.DOCUMENT_POSITION_PRECEDING),
    back() {
      if (!anchor?.isConnected || anchor.dataset.leaving || isGliding()) return;
      const dy = Math.round(anchor.getBoundingClientRect().top) - top;
      if (dy) window.scrollBy({ top: dy, behavior: "instant" });
    },
  };
}

// paint patches the rail, the goal map and the tree to view. budget limits the rows of every Objective
// (first-paint slices); Infinity shows all. cells and the map are each O(total rows)
// to compute, so both are cached per view: a chunked load calls paint() many times for the same
// view, and recomputing either on every call would make each slice's cost grow with the whole board instead
// of with what is newly shown.
function paint(view, budget, fx) {
  const lanes = boardLanes(view);
  W.view = view;
  if (W._cellsView !== view) {
    W.cells = new Map(lanes.flatMap(({ objective, key_results }) => (key_results || []).flatMap(({ progress, rows }) =>
      (rows || []).map((c) => [c.dossier_id, { ...c, objective, kr: progress?.key_result, kr_id: progress?.key_result?.id }]))));
    W.status = new Map((view.status || []).filter((l) => l.dossier_id).map((l) => [l.dossier_id, l]));
    rowHooks.holds = new Map((view.holds || []).map((h) => [h.from.dossier_id, h.count]));
    W._cellsView = view;
  }
  W.ctx.setFreshness?.(view);
  delete W.rail.dataset.loading;
  delete W.map.dataset.loading;
  const place = holdPlace();
  fx.above = place.above;
  patchRail(W.rail, view, lanes.filter((lane) => lane !== view.unfiled), fx);
  W.empty.textContent = view.closed_objectives > 0
    ? t(view.closed_objectives === 1 ? "work.allClosedOne" : "work.allClosed", { n: view.closed_objectives })
    : t("work.empty");
  if (W._mapView !== view) {
    patchStart(view, fx);
    W._mapView = view;
    W.map.update(view, lanes, W.cells, rowHooks.me, lastConfirmedText(view));
    W.ctx.boardLines?.(view.status);
  }
  syncVisibility();
  paintKnown(view.known, fx);
  paintPeople(view.people, fx);
  const left = { n: budget };
  let complete = true;
  const plans = lanes.map((lane) => {
    const plan = rowsPlan(lane, left);
    if (!plan.every(rowsComplete)) complete = false;
    return { lane, rows: plan };
  });
  const selected = W.cells.get(W.selected);
  delete W.tree.dataset.settled;
  patchList([[W.tree, plans]], {
    key: ({ lane }) => `o:${lane.objective.id}`,
    create: () => {
      const obj = createBlock(rowHooks);
      watchBlock(obj);
      return obj;
    },
    update: (obj, { lane, rows }, settled) => {
      patchBlock(obj, lane, fx, settled, rows, scrollToKR, view.as_of);
      for (const blk of obj.querySelectorAll(".kr:not([data-watched])")) { blk.dataset.watched = "true"; watchKR(blk); }
    },
    fx,
  });
  place.back();
  // The panel can open before a later slice adds the selected row.
  if (selected && W.sought === W.selected) selectCell(selected);
  else markSelected();
  clearLanded();
  syncExpandAllLabel();
  W.scheduleMotion?.();
  if (W.scrolled || (W._hereMarked && !W.rail.querySelector("[aria-current]")) || typeof ResizeObserver !== "function") scheduleHere();
  if (complete) settleOffscreen(true);
  return complete;
}

// A pending mark goes once L0 moved the item on.
function clearLanded() {
  for (const mark of W.tree.querySelectorAll(".w-pending")) if (mark.closest(".w-row")._cell?.state !== "delivered") mark.remove();
}

function paintKnown(known, fx) {
  const entries = known?.entries || [];
  const show = entries.length > 0;
  if (show) {
    const sig = JSON.stringify(known);
    if (W._knownSig !== sig) {
      W._knownSig = sig;
      W.knownHead.querySelector(".known-ver").textContent = `v${known.version}`;
      W.knownList.replaceChildren(...entries.map((e) => {
        const parts = [t(e.source === "person" ? "work.known.saidBy" : "work.known.concludedBy", { who: e.whose }), e.date];
        if (e.dossier_id) parts.push(t("work.known.item", { id: shortID(e.dossier_id) }));
        if (e.source_msg_id) parts.push(t(e.quote ? "work.known.msgQuote" : "work.known.msg", { id: e.source_msg_id, quote: e.quote }));
        return el("li", { class: "known-item", dataset: { entryId: e.id } },
          el("span", { class: "known-id mono" }, e.id),
          el("div", { class: "known-body" },
            el("div", { class: "known-text" }, e.text),
            el("div", { class: "known-meta muted small" }, parts.filter(Boolean).join(" · "))));
      }));
    }
  }
  reveal(W.knownStrip, show, { animated: Boolean(fx?.on && W.painted), fx });
}

function paintPeople(people, fx) {
  const listSep = t("work.people.sep");
  const rows = people?.length ? people : [null];
  patchList([[W.people, rows]], {
    key: (p) => p ? `person:${p.member}` : "empty",
    create: personRow,
    update(row, p, settled) {
      const sig = JSON.stringify(p);
      if (settled && row._sig !== sig) sync(row, personRow(p));
      row._sig = sig;
    },
    fx,
  });

  function personRow(p) {
    if (!p) return el("p", { class: "people-empty muted", "data-key": "empty" }, t("work.people.empty"));
    const running = (p.running || []).length
      ? p.running.flatMap((it, i) => [
        i ? el("span", { class: "muted" }, listSep) : null,
        el("button", {
          type: "button", class: "people-item", on: {
            click: () => {
              const c = W.cells.get(it.dossier_id);
              if (c) pick(c);
              else if (it.handle) window.location.hash = `#/work/${encodeURIComponent(it.handle)}`;
            },
          },
        }, it.stage ? `${it.title} (${stageName(it.stage)})` : it.title),
      ])
      : [el("span", { class: "muted" }, t("work.people.idle"))];
    const waits = [
      (p.waits_for || []).length ? el("span", { class: "people-wait" }, t("work.people.waitsFor", { names: p.waits_for.join(listSep) })) : null,
      (p.waited_by || []).length ? el("span", { class: "people-wait" }, t("work.people.waitedBy", { names: p.waited_by.join(listSep) })) : null,
    ].filter(Boolean);
    const meta = [
      p.next_due ? el("span", { class: "people-due mono" }, t("planning.due", { date: p.next_due })) : null,
      p.on_critical_path ? el("span", { class: "people-tag people-critical" }, t("work.people.critical")) : null,
      p.at_risk ? el("span", { class: "people-tag people-risk" }, t("work.people.atRisk", {
        reasons: (p.risk_reasons || []).map((r) => t(`work.people.risk.${r}`)).join(listSep),
      })) : null,
    ].filter(Boolean);
    return el("div", { class: "people-row", dataset: { key: `person:${p.member}`, member: p.member, risk: String(Boolean(p.at_risk)) } },
      el("span", { class: "people-member mono" }, p.member),
      el("span", { class: "people-running" }, ...running),
      waits.length ? el("span", { class: "people-waits muted" }, ...waits) : el("span", { class: "people-waits" }),
      el("span", { class: "people-meta" }, ...meta));
  }
}

let guideModule;

function canStart(view, ctx) {
  return typeof view.reader_has_items === "boolean" && (ctx.gettingStarted || !view.reader_has_items);
}

function prepareStart(view, ctx, refresh = false) {
  if (!canStart(view, ctx)) return;
  if (guideModule) return guideModule.prepareStart(view, ctx, refresh);
  return import("../lib/work-start.js").then((module) => {
    guideModule = module;
    return module.prepareStart(view, ctx, refresh);
  }, () => null);
}

function patchStart(view, fx) {
  const start = W.start;
  const previous = start.firstElementChild;
  const guide = canStart(view, W.ctx) && guideModule?.startCard(view, W.ctx, previous);
  if (guide && guide === previous) return;
  if (!guide && start.hidden) return;
  if (guide) start.replaceChildren(guide);
  reveal(start, Boolean(guide), {
    animated: Boolean(fx?.on && W.painted), fx,
    onEnd: () => {
      if (!start.hidden) return;
      start.replaceChildren();
      if (W.start === start) syncVisibility();
    },
  });
}

function syncVisibility(animateMap = false) {
  const hasLanes = Boolean(W.view && boardLanes(W.view).length > 0);
  const people = W.viewMode === "people";
  W.viewBar.hidden = !hasLanes;
  const { map } = W;
  const clip = map.parentElement;
  // Fold only the visible tail. Moving the scroll offset into the clip keeps the switch
  // in place even when hiding the tree shortens the page below the current scroll position.
  if (animateMap && !reduced() && !clip.style.maxHeight && (people ? window.scrollY : map.hidden)) {
    const height = people ? clip.getBoundingClientRect().height - window.scrollY : innerHeight - W.viewBar.getBoundingClientRect().bottom;
    if (height > 0) {
      clip.style.maxHeight = `${height}px`;
      if (people) window.scrollTo(0, 0);
    }
  }
  reveal(map, !people && hasLanes, {
    animated: animateMap, symmetric: true, clip,
    onEnd: () => {
      if (!clip.style.maxHeight || map.hidden) return;
      const height = clip.getBoundingClientRect().height;
      clip.style.maxHeight = "";
      const extra = clip.getBoundingClientRect().height - height;
      if (extra > 0) window.scrollBy(0, extra);
    },
  });
  W.expandButton.hidden = people || !hasLanes;
  W.tree.hidden = people;
  W.people.hidden = !people;
  W.empty.hidden = people || !W.view || hasLanes || !W.start.hidden;
}

function setViewMode(mode) {
  const next = mode === "people" ? "people" : "goal";
  if (W.viewMode === next) return;
  W.viewMode = next;
  W.viewSwitch.setValue(next);
  syncVisibility(true);
  const panel = next === "people" ? W.people : W.tree;
  if (!reduced()) animate(panel, [{ opacity: 0 }, { opacity: 1 }], { dur: "fast" });
  if (next === "goal") settleOffscreen();
  W.liveMotion?.sync();
  W.reveals?.sync();
}

// showProgressive paints a board: headers, figures and the map for every Objective at once (cheap
// regardless of size), then real rows in SLICE-sized chunks, a KR too big for one chunk spilling into the
// next, so row 1350 never delays row 1 and no one KR's size decides how long a chunk takes. The very first
// chunk paints synchronously with the rest of this call (a board within FIRST_SLICE rows needs no idle wait at
// all); every chunk after it waits for an idle slice.
function showProgressive(view) {
  const w = W;
  let budget = FIRST_SLICE;
  const paintSlice = () => {
    if (budget !== FIRST_SLICE && (W !== w || w.view !== view)) return;
    if (paint(view, budget, beginUpdate(w.root, false))) {
      w.painted = true;
      return;
    }
    const schedule = () => {
      if (W !== w || w.view !== view || w.painted) return;
      w.slice = (window.requestIdleCallback || ((f) => setTimeout(f, 0)))(paintSlice);
    };
    if (budget === FIRST_SLICE) {
      // Give the first rows a frame before the remaining tree takes idle slices.
      frame(() => frame(schedule));
    } else schedule();
    budget += SLICE;
  };
  paintSlice();
}

function settle() {
  if (!W.slice) return;
  (window.cancelIdleCallback || clearTimeout)(W.slice);
  W.slice = 0;
}

function clearFailed() {
  W.root.querySelector(".work-failed")?.remove();
}

function paintBoard(view) {
  clearFailed();
  settle();
  const hidden = document.visibilityState === "hidden" || W.wasHidden;
  if (document.visibilityState !== "hidden") W.wasHidden = false;
  if (W.painted) paint(view, Infinity, beginUpdate(W.root, !hidden));
  else if (!W.tree.firstElementChild) showProgressive(view);
  else { paint(view, Infinity, beginUpdate(W.root, false)); W.painted = true; }
}

// Only a live or explicit refresh invalidates item views. Hydrating a cached tree may
// already have opened the requested item while the fresh board was in flight.
function apply(view, force, changed) {
  if (!force && W.down && Date.now() - W.down < 3000) {
    W.pending = { view, changed };
    return;
  }
  if (!force && isGliding()) {
    W.pending = { view, changed };
    whenGlideEnds(() => {
      if (W?.pending && !isGliding()) apply(W.pending.view, false, W.pending.changed);
    });
    return;
  }
  W.pending = null;
  paintBoard(view);
  if (loaded) modules().then((m) => m.refreshItem?.(W.ctx, view, changed));
}

function fail(err, retry = () => refresh(true).catch(fail)) {
  const w = W;
  w.ctx.setFreshness?.();
  clearFailed();
  w.main.prepend(renderErrorState(t("work.failed", { reason: err?.message || "unavailable" }), retry, { class: "work-failed" }));
  if (err?.status === 401) w.ctx.openLogin?.();
}

async function refresh(force = false, changed = null) {
  const w = W;
  w.root.dataset.updating = "true";
  try {
    const view = await boardView().fresh;
    if (W !== w) return;
    const revision = w.revision = (w.revision || 0) + 1;
    const ready = prepareStart(view, w.ctx, true);
    if (ready) await ready;
    if (W === w && revision === w.revision) apply(view, force, changed);
  } finally {
    delete w.root.dataset.updating;
  }
}

// ---- keys: o, e, n, [, ], a, r (the shell owns j, k, Enter, Esc, /, ⌘K/Ctrl-K and ?) ---------------------

const WORK_SHORTCUTS = [
  ["o", "work.keys.o"],
  ["e", "work.keys.e"],
  ["[ / ]", "work.keys.brackets"],
  ["n", "work.keys.n"],
  ["a / r", "work.keys.ar"],
  ["h / l", "work.keys.stages"],
  ["z", "work.keys.undo"],
];
const [[fold], [expand], [previous, nextObjective], [flight], [approve, reject]] = WORK_SHORTCUTS.map(([keys]) => keys.split(" / "));

function openReason(c) {
  const previous = W.main.querySelector(".w-reason");
  if (previous?.dataset.item === c.dossier_id) {
    reveal(previous, true);
    previous.querySelector("input").focus({ preventScroll: true });
    return;
  }
  previous?.remove();
  const input = el("input", { class: "w-reason-input", type: "text", "aria-label": t("attention.reason"), placeholder: t("attention.reason") });
  const close = () => {
    rowOf(c)?.focus({ preventScroll: true });
    reveal(form, false, { onEnd: () => form.remove() });
  };
  const form = el("form", { class: "w-reason", hidden: true, dataset: { item: c.dossier_id }, on: { submit: (e) => {
    e.preventDefault();
    const reason = input.value.trim();
    if (!reason) return;
    close();
    decide(c, "reject", { reason });
  }, keydown: (e) => { if (e.key === "Escape") { e.stopPropagation(); close(); } } } },
    input, el("button", { type: "submit", class: "btn btn-primary" }, t("attention.send")));
  W.main.append(form);
  reveal(form, true);
  input.focus({ preventScroll: true });
}

// decide runs an action through act(); the row carries a pending mark until L0 says otherwise.
async function decide(c, name, opts) {
  let m;
  try {
    m = await modules();
  } catch (err) {
    fail(err, () => decide(c, name, opts));
    return;
  }
  clearFailed();
  if (!m.act) return;
  const row = rowOf(c);
  const mark = el("span", { class: "w-pending" }, el("i", { class: "m-pending-dot", "aria-hidden": "true" }), t(`work.pending.${name}`));
  row?.querySelector(".w-main").append(mark);
  const result = await m.act(W.ctx, c, name, opts);
  if (result === "undone" || result === "refused") mark.remove();
}

async function verdictKey(c, name) {
  const view = await warm(c);
  if (!view?.allowed_actions?.includes(name) || W?.cells.get(W.selected) !== c || document.body.dataset.itemOpen || hasOpenLayer()) return;
  if (name === "approve") decide(c, name);
  else openReason(c);
}

function onKey(e) {
  if (!W?.root.isConnected || e.metaKey || e.ctrlKey || e.altKey || isTyping(e.target) || hasOpenLayer()) return;
  if (e.key === "Escape" && tip) { hideTip(); return; }
  const c = W.cells.get(W.selected);
  const blocks = [...W.tree.querySelectorAll(".o-block")];
  if (e.key === flight) {
    const lines = [...W.status.values()].filter((l) => l.group === "needs_you" || l.group === "running");
    const at = lines.findIndex((l) => l.dossier_id === W.selected);
    const next = lines[(at + 1) % lines.length];
    const cell = W.cells.get(next?.dossier_id);
    if (cell) {
      pick(cell, next.why === "failed" ? next.stage : "");
      rowOf(cell)?.focus({ preventScroll: true });
    }
  } else if (e.key === previous || e.key === nextObjective) {
    paintAll();
    const now = currentObjective(blocks);
    const to = blocks[Math.max(0, Math.min(blocks.length - 1, now + (e.key === nextObjective ? 1 : -1)))];
    if (to) jumpTo(to.dataset.key);
  } else if (e.key === fold) {
    const blk = (W.tree.querySelector(".w-row.row-selected") || rowOf(c))?.closest(".kr");
    if (blk) blk.querySelector(".kr-band").click();
  } else if (e.key === expand) {
    toggleExpandAll(true);
  } else if ((e.key === approve || e.key === reject) && !document.body.dataset.itemOpen && c && W.ctx?.isHuman) {
    void verdictKey(c, e.key === approve ? "approve" : "reject");
  } else return;
  e.preventDefault();
}
document.addEventListener("keydown", onKey);

document.addEventListener("visibilitychange", () => {
  if (!W) return;
  if (document.visibilityState === "hidden") {
    W.wasHidden = true;
    finishAnimations(W.root);
  }
});

const release = () => {
  if (!W) return;
  W.down = 0;
  W.railPointer = false;
  if (W.pending) apply(W.pending.view, false, W.pending.changed);
};
window.addEventListener("pointerup", release);
window.addEventListener("pointercancel", release);

const releaseTouch = (e) => {
  if (!W || e.touches?.length) return;
  W.railTouch = false;
};
window.addEventListener("touchend", releaseTouch, { passive: true });
window.addEventListener("touchcancel", releaseTouch, { passive: true });

// ---- page ----------------------------------------------------------------------------------------------

function build(root, ctx) {
  const rail = createRail(() => {
    if (W?.knownStrip && !W.knownStrip.hidden) {
      paintAll();
      scrollToAndFlash(W.knownStrip);
    }
  });
  W?.map.dispose();
  W?.liveMotion?.dispose();
  W?.reveals?.dispose();
  const seenReveals = new Set();
  const liveMotion = observeLiveMotion(root);
  const reveals = observeReveals(root, seenReveals);
  let motionQueued = false;
  const scheduleMotion = () => {
    if (motionQueued) return;
    motionQueued = true;
    frame(() => {
      motionQueued = false;
      if (!root.isConnected) return;
      liveMotion.sync();
      reveals.sync();
    });
  };
  const map = createMap(jumpFromMap, scheduleMotion);
  const expandButton = el("button", { type: "button", class: "btn btn-sm work-expand", onclick: () => toggleExpandAll() }, t("work.expandAll"));
  const knownList = el("ul", { class: "known-list" });
  const knownHead = el("div", { class: "known-head" },
    el("span", { class: "known-title" }, t("work.known.heading")),
    el("span", { class: "known-ver mono muted" }));
  const knownStrip = el("section", { class: "known-strip", dataset: { section: "known" }, "aria-label": t("work.known.heading"), hidden: true },
    knownHead, knownList);
  const viewSwitch = renderSwitch({
    label: t("work.view.label"),
    role: "tablist",
    size: "sm",
    className: "work-view-switch",
    value: "goal",
    items: ["goal", "people"].map((m) => ({
      value: m,
      label: t(`work.view.${m}`),
      dataset: { viewMode: m },
      controls: m === "goal" ? "work-panel-goal" : "work-panel-people",
    })),
    onChange: (m) => setViewMode(m),
  });
  const viewBar = el("div", { class: "work-view-bar", hidden: true }, viewSwitch.el, expandButton);
  const people = el("section", { id: "work-panel-people", class: "work-people", role: "tabpanel", dataset: { section: "people" }, "aria-label": t("work.view.people"), hidden: true });
  const tree = el("div", { id: "work-panel-goal", class: "work-tree", role: "tabpanel", dataset: { section: "tree" } });
  const empty = el("p", { class: "work-empty muted", hidden: true }, t("work.empty"));
  rail.dataset.loading = "true";
  map.dataset.loading = "true";
  const start = el("div", { hidden: true });
  const clip = el("div", { style: { display: "grid", alignContent: "end", gridTemplateColumns: "minmax(0, 1fr)" } }, map);
  const main = el("div", { class: "work-main" }, start, clip, knownStrip, viewBar, people, tree, empty);
  root.classList.add("work");
  root.replaceChildren(el("div", { class: "work-layout" }, rail, main));
  W = { root, ctx, rail, start, viewBar, viewSwitch, people, map, liveMotion, reveals, scheduleMotion, seenReveals, expandButton, status: new Map(), knownStrip, knownHead, knownList, tree, empty, main, viewMode: "goal", view: null, cells: new Map(), selected: "", painted: false, slice: 0, down: 0, pending: null, wasHidden: false, scrolled: false, railPointer: false, railTouch: false };
  ctx.setViewSurface?.({
    shortcuts: WORK_SHORTCUTS,
    commands: [
      { id: "work:goal", label: t("work.view.goal"), run: () => setViewMode("goal") },
      { id: "work:people", label: t("work.view.people"), run: () => setViewMode("people") },
      { id: "work:expand-all", label: t("work.expandAll"), shortcut: WORK_SHORTCUTS[1][0], run: () => toggleExpandAll(true) },
      { id: "work:collapse-all", label: t("work.collapseAll"), run: () => toggleExpandAll(false) },
    ],
  });
  root.addEventListener("pointerdown", () => { W.down = Date.now(); });
  rail.addEventListener("pointerdown", () => { W.railPointer = true; });
  rail.addEventListener("touchstart", () => { W.railTouch = true; }, { passive: true });
  tree.addEventListener("click", (e) => {
    if (e.target.closest(".kr-band, .kr-more")) frame(() => { W.liveMotion?.sync(); W.reveals?.sync(); });
  });
  rail.addEventListener("click", (e) => { const b = e.target.closest("[data-target]"); if (b) jumpTo(b.dataset.target); });
  rail.addEventListener("toggle", () => { syncNavOffset(); scheduleHere(); }, true);
  if (typeof ResizeObserver === "function") {
    new ResizeObserver((entries) => {
      const e = entries[0];
      syncNavOffset(e?.borderBoxSize?.[0]?.blockSize ?? e?.contentRect?.height);
      markHere();
    }).observe(rail);
    let treeW = 0;
    new ResizeObserver((entries) => {
      const w = Math.round(entries[0]?.borderBoxSize?.[0]?.inlineSize ?? entries[0]?.contentRect?.width ?? 0);
      if (w > 0 && w !== treeW) {
        treeW = w;
        if (W?.painted) settleOffscreen();
      }
    }).observe(tree);
  }
  pullToRefresh(root, () => refresh(true).catch(fail));
}

// treeTarget resolves an Objective or Key Result handle (#/work/O3 or #/work/O3.KR4 — goal item 2: those have
// no item cell, so cellOf finds nothing) to the id the tree itself keys nodes by ("o:<id>" / "kr:<id>",
// lib/tree.js), case-insensitively like cellOf.
function treeTarget(view, id) {
  for (const lane of boardLanes(view)) {
    if (lane.objective?.handle?.toLowerCase() === id || lane.objective?.id?.toLowerCase() === id) return { kind: "o", id: lane.objective.id };
    for (const kr of lane.key_results || []) {
      const k = kr.progress?.key_result;
      if (k?.handle?.toLowerCase() === id || k?.id?.toLowerCase() === id) return { kind: "kr", id: k.id };
    }
  }
  return null;
}

// Select what the address names, once the rows exist: a cold load of #/work/<handle>?stage=<stage> opens the
// panel without a second navigation; an Objective or Key Result address instead scrolls to and highlights that
// node, closing any open item panel (goal item 2: a real route for each, not just items).
export function followHash(root, ctx) {
  const cold = !root;
  const opts = cold ? { instant: true } : undefined;
  const { id, rawId, stage, mode } = hashParts();
  if (root) {
    if (W?.root !== root || !W.view || (!id && !W.selected)) return false;
    if (ctx.gettingStarted !== W.ctx.gettingStarted) return false;
    W.ctx = ctx;
  }
  if (mode === "people") setViewMode("people");
  const c = id && cellOf(id);
  if (c) {
    if (W.selected !== c.dossier_id) {
      W.selected = c.dossier_id;
      selectCell(c, false, opts);
      const targetStage = KNOWN_STAGES.includes(stage) ? stage : "";
      showPendingPanel(c.handle, c.title);
      modules().then((m) => {
        const dismissed = clearPendingPanel();
        clearFailed();
        if (!dismissed && hashParts().id === id) m.openItem?.(W.ctx, c.handle, targetStage, false, m.locate?.(W.view, c.handle));
      }, (err) => {
        clearPendingPanel();
        fail(err, () => pick(c, targetStage));
      });
    }
    return true;
  }
  W.selected = "";
  markSelected();
  const target = id && W.view && treeTarget(W.view, id);
  if (target) {
    clearPendingPanel();
    // Close whatever panel module is already loaded, but never load it just to find out there is
    // nothing to close -- item-detail.js is lazy, for when a panel actually opens (W70 requirement 2).
    if (loaded) modules().then((m) => m.closeItem?.());
    const jump = () => {
      if (hashParts().id !== id || !W.root.isConnected) return;
      if (target.kind === "o") jumpTo(`o:${target.id}`, opts);
      else scrollToKR(target.id, opts);
    };
    whenShown(jump, true);
  } else if (id) {
    // Neither a cell nor an Objective/KR: let the panel open and report there is no such item (goal
    // item 1), naming it as the reader actually typed it, not the lowercased id used to match above.
    const targetStage = KNOWN_STAGES.includes(stage) ? stage : "";
    showPendingPanel(rawId);
    modules().then((m) => {
      const dismissed = clearPendingPanel();
      clearFailed();
      if (!dismissed && hashParts().id === id) m.openItem?.(W.ctx, rawId, targetStage);
    }, (err) => {
      clearPendingPanel();
      fail(err, () => followHash());
    });
  } else {
    clearPendingPanel();
    if (loaded) modules().then((m) => m.closeItem?.());
  }
  return true;
}

export async function render(root, ctx = {}) {
  build(root, ctx);
  const w = W;
  const initial = hashParts();
  if (isDirectItemHash(initial.id)) showPendingPanel(initial.rawId);
  const { stale, fresh } = boardView();
  const land = async (view) => {
    if (W !== w) return;
    if (w.revision) return;
    const ready = prepareStart(view, ctx);
    if (ready) await ready;
    if (W !== w || w.revision) return;
    const previous = w.view;
    paintBoard(view);
    if (!previous || !treeTarget(previous, hashParts().id)) followHash();
  };
  if (stale) {
    root.dataset.updating = "true";
    const ready = prepareStart(stale, ctx);
    let received = false;
    const cached = () => {
      if (W !== w || received || w.view || w.revision) return;
      w.painted = paint(stale, Infinity, beginUpdate(w.root, false));
      followHash();
    };
    if (ready) ready.then(cached);
    else cached();
    fresh.then((view) => {
      received = true;
      return land(view);
    }, fail).finally(() => delete root.dataset.updating);
    return;
  }
  let showedSkeleton = false;
  const skRail = skeleton("rail");
  const skMap = skeleton("map");
  const skTree = skeleton("tree");
  skRail.dataset.skeleton = "rail";
  skMap.dataset.skeleton = "map";
  skTree.dataset.skeleton = "tree";
  const clearSkeleton = () => {
    skRail.remove();
    skMap.remove();
    skTree.remove();
  };
  const ready = (ctx.waitForData ? fresh : whenSlow(fresh, () => {
    showedSkeleton = true;
    w.rail.append(skRail);
    w.map.append(skMap);
    w.tree.append(skTree);
    return clearSkeleton;
  })).then(async (view) => {
    await land(view);
    if (showedSkeleton && W === w && !reduced()) animate(w.main, [{ opacity: 0 }, { opacity: 1 }], { dur: "fast" });
  }, (err) => {
    clearSkeleton();
    delete w.rail.dataset.loading;
    delete w.map.dataset.loading;
    if (W === w) syncVisibility();
    fail(err);
  });
  if (ctx.waitForData) return ready;
}

export async function update(root, ctx, changed) {
  if (!W || W.root !== root) return;
  await refresh(false, changed).catch(fail);
}
