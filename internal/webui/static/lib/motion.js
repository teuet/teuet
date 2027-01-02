// Shared motion layer: one vocabulary, one 40-node budget, transform/opacity (plus row height).
const MAX_ANIMATED = 40;
export const DUR = { stage: 160, ring: 480, meter: 280, enter: 200, leave: 160, move: 240, select: 120, count: 160, reduced: 120 };

const running = new Set();
const pulses = new Map();
const folds = new WeakMap();

export const reduced = () => !!globalThis.matchMedia?.("(prefers-reduced-motion: reduce)").matches;

export async function viewTransition(put, fade = true) {
  if (!fade || reduced() || typeof document.startViewTransition !== "function") return put();
  const vt = document.startViewTransition(put);
  vt.ready.catch(() => {}); // a resize can abort the fade; the swap itself still happens
  vt.finished.catch(() => {});
  await vt.updateCallbackDone;
}
const pageHidden = () => globalThis.document?.visibilityState === "hidden";
const syncPageHidden = () => {
  if (globalThis.document?.documentElement) globalThis.document.documentElement.dataset.pageHidden = String(pageHidden());
};

export function watchPageVisibility() {
  syncPageHidden();
  globalThis.document?.addEventListener("visibilitychange", syncPageHidden);
  return () => globalThis.document?.removeEventListener("visibilitychange", syncPageHidden);
}
const cssVar = (name, fallback) => (globalThis.getComputedStyle?.(document.documentElement).getPropertyValue(name).trim() || fallback);
const num = (s) => parseFloat(String(s).replace(/[^\d.\-]/g, ""));
const isBudget = (fx) => Boolean(fx && typeof fx === "object" && typeof fx.take === "function");

export const frame = (fn) => (globalThis.requestAnimationFrame ?? ((f) => setTimeout(f, 16)))(fn);

const rectInView = (r, vh) => {
  if (vh <= 0) return true;
  const bottom = r.bottom ?? (r.top + (r.height ?? 0));
  if (r.width === 0 && r.height === 0 && r.top === 0 && bottom === 0) return false;
  return bottom > 0 && r.top < vh;
};

export function inView(node) {
  if (!node || typeof node.getBoundingClientRect !== "function") return true;
  const vh = globalThis.innerHeight || globalThis.document?.documentElement?.clientHeight || 0;
  const rect = node.getBoundingClientRect();
  return rectInView(rect, vh);
}

const inRoot = (root, node) => !root || !node || !node.isConnected || root === node || (typeof root.contains === "function" && root.contains(node));

export function finishAnimations(root = null) {
  if (activeJump && pageHidden()) activeJump.cancel();
  for (const entry of [...running]) if (inRoot(root, entry.node)) entry.end();
  for (const [node, timer] of [...pulses]) {
    if (!inRoot(root, node)) continue;
    clearTimeout(timer);
    pulses.delete(node);
    node.classList?.remove("m-pulse");
  }
}

export function beginUpdate(root, enabled = true) {
  finishAnimations(root);
  const on = Boolean(enabled) && !pageHidden();
  const nodes = new Set();
  return {
    on,
    root,
    take(node) {
      if (!this.on || (node && !inView(node))) return false;
      if (node && nodes.has(node)) return true;
      if (nodes.size >= MAX_ANIMATED) return false;
      if (node) nodes.add(node);
      return true;
    },
    count: () => nodes.size,
  };
}

function claim(node, fx) {
  if (pageHidden()) return false;
  if (isBudget(fx)) return fx.take(node);
  if (node && !inView(node)) return false;
  const s = new Set();
  for (const e of running) if (e.node) s.add(e.node);
  for (const n of pulses.keys()) s.add(n);
  return (node && s.has(node)) || s.size < MAX_ANIMATED;
}

export function animate(node, frames, { dur = "base", easing, ...rest } = {}) {
  if (reduced() || pageHidden() || typeof node?.animate !== "function") return null;
  const duration = typeof dur === "number" ? dur : num(cssVar(`--dur-${dur}`, "200"));
  return node.animate(frames, { duration, easing: easing ?? cssVar("--ease-out", "ease-out"), ...rest });
}

function run(node, frames, options, fx = null, onEnd = null, clearFill = false) {
  if (typeof node?.animate !== "function" || !claim(node, fx)) {
    onEnd?.();
    return Promise.resolve();
  }
  return new Promise((resolve) => {
    let done = false;
    let timer = 0;
    const finish = (cancel = false) => {
      if (done) return;
      done = true;
      clearTimeout(timer);
      running.delete(entry);
      if (cancel) try { a.cancel?.(); } catch { /* ignore */ }
      onEnd?.();
      if (!cancel && clearFill) try { a.cancel?.(); } catch { /* ignore */ }
      resolve();
    };
    const entry = { node, end: () => finish(true) };
    running.add(entry);
    const a = node.animate(frames, options);
    a.onfinish = () => finish(false);
    a.oncancel = () => finish(false);
    timer = setTimeout(() => finish(false), (options.duration || 0) + 50);
  });
}

function emphasize(node, duration, fx) {
  if (!node || reduced()) return Promise.resolve();
  return run(node, [{ transform: "translateY(-2px)" }, { transform: "none" }], { duration, easing: cssVar("--ease-out", "ease-out") }, fx);
}

export function tick(node, toNumber, { format = String, fx = null } = {}) {
  const next = format(toNumber);
  const prev = node.textContent;
  node.textContent = next;
  if (prev && prev !== next) emphasize(node, DUR.count, fx);
}

export function pulse(node, fx = null) {
  const force = Boolean(fx && typeof fx === "object" && fx.force === true);
  if (!node || reduced() || pageHidden() || (!force && !claim(node, fx))) return;
  clearTimeout(pulses.get(node));
  node.classList.remove("m-pulse");
  void node.offsetWidth;
  node.classList.add("m-pulse");
  pulses.set(node, setTimeout(() => { pulses.delete(node); node.classList.remove("m-pulse"); }, DUR.ring));
}

export function stageChange(node, fx = null) {
  if (!node || reduced() || !claim(node, fx)) return Promise.resolve();
  pulse(node, fx);
  return run(node, [{ opacity: 0.15 }, { opacity: 1 }], { duration: DUR.stage, easing: cssVar("--ease-out", "ease-out") }, fx);
}

export function phraseChange(node, fx = null) {
  return emphasize(node, DUR.stage, fx);
}

export function meter(node, from, to, fx = null) {
  if (!node || reduced() || Math.abs(to - from) <= 0.001) return Promise.resolve();
  return run(node, [{ transform: `scaleX(${from})` }, { transform: `scaleX(${to})` }], { duration: DUR.meter, easing: cssVar("--ease-out", "ease-out") }, fx);
}

export function select(node, fx = null) {
  if (!node || reduced()) return Promise.resolve();
  return run(node, [{ transform: "scaleY(0)" }, { transform: "none" }], {
    pseudoElement: "::after", duration: DUR.select, easing: cssVar("--ease-out", "ease-out"),
  }, fx);
}

// A height that changes above the reader's place (fx.above) would move the page under them: it changes at once.
const still = (node, fx) => Boolean(fx?.above?.(node));

export function resize(node, from, to, fx = null) {
  if (!node || reduced() || still(node, fx) || Math.abs(to - from) <= 1) return Promise.resolve();
  return run(node, [{ height: `${from}px`, overflow: "hidden" }, { height: `${to}px`, overflow: "hidden" }], { duration: DUR.leave, easing: cssVar("--ease-in-out", "ease-in-out") }, fx);
}

// Retarget a fold from its displayed height, including while the loading row is still opening.
export function changeHeight(node, update, { from, onEnd } = {}) {
  return reveal(node, true, { update, from, onEnd, symmetric: true });
}

// Parts taller than LARGE_REVEAL_HEIGHT (or explicitly marked large) fade opacity only, avoiding per-frame layout.
export const LARGE_REVEAL_HEIGHT = 1200;

// reveal opens or closes a part (or native <details>) with height and fade below 250ms, clipped, setting
// hidden (or details.open = false) when closed, and reversing cleanly from mid-flight on a second click.
export function reveal(node, open, { animated = true, fx = null, onEnd = null, large = false, update, from, symmetric = false, clip = null } = {}) {
  if (!node) {
    onEnd?.();
    return Promise.resolve();
  }
  const isDetails = node.tagName === "DETAILS";
  // A clipping parent can fold at any height while its contents keep their layout.
  const target = clip ?? (isDetails ? [...(node.children || [])].find((c) => c.tagName !== "SUMMARY") : node);
  const prev = folds.get(node);
  const want = open === undefined ? (prev ? !prev.open : isDetails ? !node.open : Boolean(node.hidden)) : Boolean(open);
  const resizing = update || from != null;
  if (update && !(prev?.open ?? (isDetails ? node.open : !node.hidden))) {
    update();
    return Promise.resolve();
  }
  const setOpen = (v) => {
    if (clip) clip.hidden = !v;
    if (isDetails) node.open = v;
    else node.hidden = !v;
  };
  if (!target) {
    setOpen(want);
    onEnd?.();
    return Promise.resolve();
  }
  if (!resizing && !prev && (isDetails ? node.open : !node.hidden) === want) {
    onEnd?.();
    return Promise.resolve();
  }
  const instant = !animated || reduced() || pageHidden() || still(node, fx) || typeof target.animate !== "function" || node.isConnected === false;
  if (instant) {
    prev?.supersede();
    update?.();
    setOpen(want);
    onEnd?.();
    return Promise.resolve();
  }
  const cs = globalThis.getComputedStyle?.(target) || {};
  const fromMargin = clip && prev ? cs.marginBottom : null;
  const fromO = prev && Number.isFinite(parseFloat(cs.opacity)) ? parseFloat(cs.opacity) : (resizing || !want ? 1 : 0);
  let fromH = 0, fromPT = "0px", fromPB = "0px";
  if (!large) {
    const measure = prev || resizing || !want;
    fromH = from ?? (measure ? target.getBoundingClientRect().height : 0);
    fromPT = measure ? cs.paddingTop || "0px" : "0px";
    fromPB = measure ? cs.paddingBottom || "0px" : "0px";
  }
  prev?.supersede();
  update?.();
  if (want) setOpen(true);
  if (!claim(target, fx)) {
    setOpen(want);
    onEnd?.();
    return Promise.resolve();
  }
  const toO = want ? 1 : 0;
  let fadeOnly = Boolean(large);
  let toH = 0, toPT = "0px", toPB = "0px";
  if (!fadeOnly) {
    const toCS = globalThis.getComputedStyle?.(target) || {};
    toH = want ? (target.getBoundingClientRect?.().height ?? 0) : 0;
    toPT = want ? (toCS.paddingTop || "0px") : "0px";
    toPB = want ? (toCS.paddingBottom || "0px") : "0px";
    if (!clip && Math.max(fromH, toH) > LARGE_REVEAL_HEIGHT) fadeOnly = true;
  }
  if ((fadeOnly || Math.abs(toH - fromH) <= 1) && Math.abs(toO - fromO) <= 0.01) {
    setOpen(want);
    onEnd?.();
    return Promise.resolve();
  }

  const entering = want && !symmetric;
  const duration = entering ? DUR.enter : DUR.leave;
  const easing = entering ? cssVar("--ease-out", "ease-out") : cssVar("--ease-in-out", "ease-in-out");
  const frames = fadeOnly
    ? [{ opacity: fromO }, { opacity: toO }]
    : [
        { height: `${fromH}px`, paddingTop: fromPT, paddingBottom: fromPB, opacity: fromO, overflow: "hidden", boxSizing: "border-box" },
        { height: `${toH}px`, paddingTop: toPT, paddingBottom: toPB, opacity: toO, overflow: "hidden", boxSizing: "border-box" },
      ];
  if (clip) {
    const closed = `-${getComputedStyle(clip.parentElement).rowGap}`;
    frames[0].marginBottom = fromMargin ?? (want ? closed : "0px");
    frames[1].marginBottom = want ? "0px" : closed;
  }

  return new Promise((resolve) => {
    let done = false;
    let timer = 0;
    const finish = (cancel = false, superseded = false) => {
      if (done) return;
      done = true;
      clearTimeout(timer);
      running.delete(entry);
      if (folds.get(node) === foldState) folds.delete(node);
      if (cancel) try { a.cancel?.(); } catch { /* ignore */ }
      if (!superseded) {
        if (!want) setOpen(false);
        onEnd?.();
      }
      resolve();
    };
    const a = target.animate(frames, { duration, easing });
    const entry = { node: target, fold: a, end: () => finish(true, false) };
    const foldState = { open: want, supersede: () => finish(true, true) };
    running.add(entry);
    folds.set(node, foldState);
    a.onfinish = () => finish(false, false);
    a.oncancel = () => finish(false, false);
    // A clip's owner measures it at the end: give a late first frame time, and cancel whatever still runs.
    timer = setTimeout(() => finish(Boolean(clip), false), duration + (clip ? 1000 : 50));
  });
}

export function enter(node, fx = null) {
  if (reduced() || still(node, fx)) return Promise.resolve();
  const opts = { duration: DUR.enter, easing: cssVar("--ease-out", "ease-out") };
  const h = node.getBoundingClientRect?.().height ?? 0;
  return run(node, [{ height: "0px", overflow: "hidden" }, { height: `${h}px`, overflow: "hidden" }], opts, fx);
}

export function leave(node, opt = null) {
  const custom = Boolean(opt && typeof opt === "object" && !isBudget(opt) && ("frames" in opt || "onEnd" in opt || "remove" in opt || "dur" in opt));
  const fx = custom ? (opt.fx ?? null) : opt;
  const finish = () => {
    if (custom && opt.onEnd) opt.onEnd();
    else if (!custom || opt.remove !== false) node.remove();
  };
  if (!node || still(node, fx) || (custom && reduced())) return Promise.resolve(finish());
  if (custom) {
    const frames = opt.frames || [{ opacity: 1 }, { opacity: 0 }];
    const opts = { duration: opt.dur ?? DUR.leave, easing: opt.easing ?? cssVar("--ease-out", "ease-out"), fill: "forwards" };
    return run(node, frames, opts, fx, finish, true);
  }
  const opts = { duration: reduced() ? DUR.reduced : DUR.leave, easing: cssVar("--ease-in-out", "ease-in-out") };
  const h = node.getBoundingClientRect?.().height ?? 0;
  const frames = reduced() ? [{ opacity: 1 }, { opacity: 0 }] : [{ height: `${h}px`, opacity: 1, overflow: "hidden" }, { height: "0px", opacity: 0, overflow: "hidden" }];
  return run(node, frames, opts, fx, finish);
}

export function flip(nodes, mutate, fx = null) {
  const list = [...nodes];
  if (reduced() || pageHidden() || (isBudget(fx) && !fx.on)) return void mutate();
  const vh = globalThis.innerHeight || globalThis.document?.documentElement?.clientHeight || 0;
  const before = list.map((n) => n.getBoundingClientRect());
  mutate();
  const ease = cssVar("--ease-in-out", "ease-in-out");
  const after = list.map((n) => n.getBoundingClientRect());
  list.forEach((n, i) => {
    const [dx, dy] = [before[i].left - after[i].left, before[i].top - after[i].top];
    if ((Math.abs(dx) <= 1 && Math.abs(dy) <= 1) || (!rectInView(before[i], vh) && !rectInView(after[i], vh))) return;
    run(n, [{ transform: `translate(${dx}px, ${dy}px)` }, { transform: "none" }], { duration: DUR.move, easing: ease }, fx);
  });
}

let activeJump = null;
const glideWaiters = new Set();

export const isGliding = () => Boolean(activeJump?.gliding);
export function whenGlideEnds(fn) {
  if (!isGliding()) return void fn();
  glideWaiters.add(fn);
}
function flushGlideWaiters() {
  if (isGliding() || !glideWaiters.size) return;
  const fns = [...glideWaiters];
  glideWaiters.clear();
  for (const fn of fns) fn();
}

function fullyInView(node, r, vh) {
  if (!node.matches?.(".w-row") || !r || vh <= 0) return false;
  const head = node.closest?.(".o-block")?.querySelector(".o-head");
  const rail = node.closest?.(".work")?.querySelector(".work-rail")?.getBoundingClientRect();
  let topInset = globalThis.document?.querySelector?.(".topbar")?.getBoundingClientRect().bottom ?? 0;
  if (head && getComputedStyle(head).position === "sticky") topInset = Math.max(topInset, head.getBoundingClientRect().bottom);
  if (rail && rail.right > r.left) topInset = Math.max(topInset, rail.bottom);
  const bottom = r.bottom ?? (r.top + (r.height ?? 0));
  if (r.width === 0 && r.height === 0 && r.top === 0 && bottom === 0) return false;
  return r.top >= topInset && bottom <= vh;
}

function glowOnce(node) {
  if (!node || pageHidden()) return () => {};
  const glow = globalThis.document?.createElement?.("span");
  if (glow) {
    glow.className = "m-jump-glow";
    glow.setAttribute?.("aria-hidden", "true");
    node.appendChild?.(glow);
  }
  node.classList?.add("m-jump");
  let cleaned = false;
  const clear = () => {
    if (cleaned) return;
    cleaned = true;
    clearTimeout(timer);
    glow?.remove?.();
    node.classList?.remove("m-jump");
  };
  const timer = setTimeout(clear, DUR.ring);
  return clear;
}

const MAX_JUMP_ADJUST = 4;
const JUMP_ADJUST_EPS = 24;

function targetScrollY(node) {
  if (!node || node.isConnected === false || typeof node.getBoundingClientRect !== "function") return null;
  const docEl = globalThis.document?.documentElement;
  const vh = globalThis.innerHeight || docEl?.clientHeight || 0;
  const sh = docEl?.scrollHeight || 0;
  if (vh <= 0 || sh <= 0) return null;
  const r = node.getBoundingClientRect();
  const bottom = r.bottom ?? (r.top + (r.height ?? 0));
  if (r.width === 0 && r.height === 0 && r.top === 0 && bottom === 0) return null;
  const scrollY = globalThis.scrollY ?? 0;
  const viewport = getComputedStyle(docEl);
  const target = getComputedStyle(node);
  const top = (parseFloat(viewport.scrollPaddingTop) || 0) + (parseFloat(target.scrollMarginTop) || 0);
  const end = (parseFloat(viewport.scrollPaddingBottom) || 0) + (parseFloat(target.scrollMarginBottom) || 0);
  const maxScroll = Math.max(0, sh - vh);
  const desired = scrollY + (r.top + bottom - vh - top + end) / 2;
  return Math.max(0, Math.min(maxScroll, desired));
}

function needsAdjust(node) {
  const y = targetScrollY(node);
  return y != null && Math.abs(y - (globalThis.scrollY ?? 0)) > JUMP_ADJUST_EPS;
}

export function scrollToAndFlash(node, { instant = false } = {}) {
  if (!node) return;
  activeJump?.cancel();
  const vh = globalThis.innerHeight || globalThis.document?.documentElement?.clientHeight || 0;
  const rect = node.getBoundingClientRect?.();
  const head = node.querySelector?.(":scope > .o-head, :scope > .known-head");
  const stickyHead = Boolean(head && globalThis.getComputedStyle?.(head).position === "sticky");
  const sentinel = stickyHead && node.querySelector?.(":scope > .o-sentinel");
  const stickyTop = Math.max(0, parseFloat(globalThis.getComputedStyle?.(node).scrollMarginTop) || 0);
  const tall = Boolean(rect && vh > 0 && (rect.height > vh || (head && rect.height > vh - 2 * stickyTop)));
  const markNode = tall && head ? head : node;
  const scrollNode = tall && (sentinel || head) ? (sentinel || head) : node;
  let inPlace = fullyInView(node, rect, vh);

  let clearGlow = null;
  let timer = 0;
  let done = false;
  let started = false;
  let startY = globalThis.scrollY ?? 0;
  let expectedY = null;
  let adjusts = 0;
  const win = typeof globalThis.addEventListener === "function" ? globalThis : null;

  const stopListeners = () => {
    clearTimeout(timer);
    win?.removeEventListener("scrollend", arrive);
    win?.removeEventListener("scroll", onScroll);
    win?.removeEventListener("wheel", abort, true);
    win?.removeEventListener("touchstart", abort, true);
    win?.removeEventListener("keydown", abortKey, true);
  };

  const finish = (cancelled) => {
    if (done) return;
    done = true;
    stopListeners();
    if (activeJump === jump) jump.gliding = false;
    if (cancelled) {
      clearGlow?.();
      clearGlow = null;
      if (activeJump === jump) activeJump = null;
    }
    flushGlideWaiters();
  };

  const hasScrollEnd = Boolean(win && "onscrollend" in win);
  const armFallback = () => {
    clearTimeout(timer);
    timer = setTimeout(arrive, started && hasScrollEnd ? 1500 : 160);
  };

  const startGlide = () => {
    started = false;
    startY = globalThis.scrollY ?? 0;
    expectedY = targetScrollY(scrollNode);
    win?.removeEventListener("scrollend", arrive);
    armFallback();
    scrollNode.scrollIntoView?.({ block: "center", behavior: "smooth" });
  };

  const arrive = () => {
    if (done) return;
    if (!inPlace && !instant && !reduced()) {
      const y = targetScrollY(scrollNode);
      const scrollY = globalThis.scrollY ?? 0;
      if (y != null && Math.abs(y - scrollY) > JUMP_ADJUST_EPS) {
        const moved = expectedY != null && Math.abs(y - expectedY) > JUMP_ADJUST_EPS;
        const onTrack = moved && scrollY >= Math.min(expectedY, y) - JUMP_ADJUST_EPS && scrollY <= Math.max(expectedY, y) + JUMP_ADJUST_EPS;
        if (!onTrack) {
          finish(true);
          return;
        }
        if (adjusts < MAX_JUMP_ADJUST) {
          adjusts++;
          startGlide();
          return;
        }
      }
    }
    finish(false);
    clearGlow = glowOnce(markNode);
  };

  const onScroll = () => {
    if (!started && Math.abs((globalThis.scrollY ?? 0) - startY) < 2) return;
    if (!started) {
      started = true;
      win?.addEventListener("scrollend", arrive, { once: true });
    }
    armFallback();
  };
  const abort = () => finish(true);
  const abortKey = () => {
    finish(true);
    globalThis.scrollTo?.({ top: globalThis.scrollY ?? 0, left: globalThis.scrollX ?? 0, behavior: "instant" });
  };

  const jump = {
    gliding: false,
    cancel() {
      finish(true);
      clearGlow?.();
      clearGlow = null;
      if (activeJump === jump) activeJump = null;
    },
  };
  activeJump = jump;

  if (instant || reduced()) {
    for (let i = 0; !inPlace && i <= MAX_JUMP_ADJUST; i++) {
      scrollNode.scrollIntoView?.({ block: "center", behavior: "instant" });
      if (!needsAdjust(scrollNode)) break;
    }
    return arrive();
  }

  // A fold above a visible row can push it out of view before the jump finishes.
  const tree = inPlace ? node.closest?.(".work-tree") : null;
  const settling = [];
  for (const { node: part, fold } of running) {
    if (!fold || !tree?.contains(part) || part.contains(node)) continue;
    if (part.compareDocumentPosition(node) & Node.DOCUMENT_POSITION_FOLLOWING) settling.push(fold.finished);
  }
  if (inPlace && !settling.length) return arrive();
  const start = () => {
    if (done) return;
    if (settling.length) inPlace = fullyInView(node, node.getBoundingClientRect(), vh);
    if (inPlace) return arrive();
    win?.addEventListener("scroll", onScroll, { passive: true });
    startGlide();
  };

  jump.gliding = true;
  win?.addEventListener("wheel", abort, { capture: true, passive: true });
  win?.addEventListener("touchstart", abort, { capture: true, passive: true });
  win?.addEventListener("keydown", abortKey, { capture: true });
  if (settling.length) Promise.allSettled(settling).then(start);
  else start();
}

const el = (cls) => Object.assign(document.createElement("div"), { className: cls });
const stack = (...kids) => { const s = el("skeleton-stack"); s.append(...kids); return s; };
const lines = (n, cls) => Array.from({ length: n }, () => el(`skeleton ${cls}`));

export function fadeSection(body) {
  body.classList.remove("section-fade");
  void body.offsetWidth;
  body.classList.add("section-fade");
}

export function skeleton(shape) {
  if (shape === "map") return stack(el("skeleton skeleton-head"), ...lines(10, "skeleton-goal"));
  if (shape === "rail") {
    const list = el("skeleton-rail-list");
    list.append(...lines(6, "skeleton-rail-item"));
    const rail = el("skeleton-rail");
    rail.append(el("skeleton skeleton-rail-plan"), list);
    return rail;
  }
  if (shape === "tree") {
    const block = () => {
      const c = el("skeleton-block");
      c.append(el("skeleton skeleton-head"), ...lines(3, "skeleton-kr"), ...lines(8, "skeleton-row"));
      return c;
    };
    return stack(block(), block());
  }
  if (shape === "detail") return stack(el("skeleton skeleton-head"), ...lines(6, "skeleton-line"));
  if (shape === "feed") return stack(...lines(8, "skeleton-row"));
  return stack(el("skeleton skeleton-line"), ...lines(8, "skeleton-row"));
}

export async function whenSlow(promise, showSkeleton, { delay = 120 } = {}) {
  let hide;
  const timer = setTimeout(() => { hide = showSkeleton(); }, delay);
  try {
    return await promise;
  } finally {
    clearTimeout(timer);
    if (typeof hide === "function") hide();
  }
}

// Lasting CSS motion candidates in priority order with their animation count (so total running CSS animations stays <= 40).
const LIVE_CANDIDATES = [
  [".map-block[data-live='true']", 2],
  [".map-arrow", 2],
  [".map-block[data-live='true'] .map-recent .rail-glyph[data-state='running']", 1],
  [".w-row[data-hl='running'] .w-track", 1],
  [".w-row[data-hl='running'] .cell[data-status='running'] .glyph", 1],
  [".w-row[data-display='running'] .w-handle .rail-glyph[data-state='running']", 1],
  [".map-block[data-live='true'] .map-cells i[data-state='running']", 2],
];

export function countUp(node, fx = null) {
  if (!node || reduced() || pageHidden()) return;
  if (!/\d/.test(node.textContent)) return;
  run(node, [{ transform: "translateY(3px)" }, { transform: "none" }], { duration: 320, easing: cssVar("--ease-out", "ease-out") }, fx);
}

// observeLiveMotion gates lasting CSS animations to elements currently in view, capped at MAX_ANIMATED total animations,
// and pauses everything when the page is hidden or reduced motion is requested.
export function observeLiveMotion(root, { max = MAX_ANIMATED } = {}) {
  const observed = new Map(); // node -> weight
  const visible = new Set();
  let ordered = [];

  const apply = () => {
    syncPageHidden();
    const allow = !reduced();
    let used = 0;
    for (const node of ordered) {
      if (!node.isConnected) continue;
      const weight = observed.get(node) || 1;
      const on = allow && visible.has(node) && used + weight <= max;
      if (on) {
        used += weight;
        if (node.dataset.motionLive !== "on") node.dataset.motionLive = "on";
      } else if (node.dataset.motionLive) {
        delete node.dataset.motionLive;
      }
    }
  };

  const io = typeof IntersectionObserver === "function"
    ? new IntersectionObserver((entries) => {
      for (const e of entries) {
        if (e.isIntersecting) visible.add(e.target);
        else visible.delete(e.target);
      }
      apply();
    }, { threshold: 0 })
    : null;

  const sync = () => {
    if (!root?.isConnected) return;
    const next = new Map();
    const list = [];
    for (const [sel, weight] of LIVE_CANDIDATES) {
      for (const node of root.querySelectorAll(sel)) {
        if (next.has(node)) continue;
        next.set(node, weight);
        list.push(node);
      }
    }
    for (const node of observed.keys()) {
      if (!next.has(node)) {
        io?.unobserve(node);
        visible.delete(node);
        delete node.dataset.motionLive;
      }
    }
    for (const [node, weight] of next) {
      if (!observed.has(node)) {
        io?.observe(node);
        if (!io && inView(node)) visible.add(node);
      }
      observed.set(node, weight);
    }
    for (const node of [...observed.keys()]) if (!next.has(node)) observed.delete(node);
    ordered = list;
    apply();
  };

  const onVis = () => apply();
  const mq = globalThis.matchMedia?.("(prefers-reduced-motion: reduce)");
  const onMQ = () => apply();
  document?.addEventListener("visibilitychange", onVis);
  mq?.addEventListener?.("change", onMQ);
  syncPageHidden();

  return {
    sync,
    dispose() {
      io?.disconnect();
      document?.removeEventListener("visibilitychange", onVis);
      mq?.removeEventListener?.("change", onMQ);
      for (const node of observed.keys()) delete node.dataset.motionLive;
      observed.clear();
      visible.clear();
      ordered = [];
    },
  };
}

// observeReveals plays one-shot meter fills and number count-ups the first time each keyed node enters view in a visit.
export function observeReveals(root, seen = new Set()) {
  const watched = new Set();
  const reveal = (node) => {
    const key = node.dataset.revealKey;
    if (!key || seen.has(key)) return;
    seen.add(key);
    if (reduced() || pageHidden()) return;
    if (node.dataset.countUp === "true") countUp(node, { on: true, take: () => true });
    else node.dataset.reveal = "in";
  };

  const io = typeof IntersectionObserver === "function"
    ? new IntersectionObserver((entries) => {
      for (const e of entries) {
        if (!e.isIntersecting) continue;
        io.unobserve(e.target);
        watched.delete(e.target);
        reveal(e.target);
      }
    }, { threshold: 0.05 })
    : null;

  const sync = () => {
    if (!root?.isConnected) return;
    for (const node of root.querySelectorAll("[data-reveal-key]")) {
      const key = node.dataset.revealKey;
      if (!key || seen.has(key) || watched.has(node)) continue;
      if (!io) reveal(node);
      else {
        watched.add(node);
        io.observe(node);
      }
    }
  };

  return {
    sync,
    dispose() {
      io?.disconnect();
      watched.clear();
    },
  };
}
