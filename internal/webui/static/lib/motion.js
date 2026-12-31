// Shared motion layer: one vocabulary, one 40-node budget, transform/opacity (plus row height).
const MAX_ANIMATED = 40;
export const DUR = { stage: 160, ring: 480, meter: 280, enter: 200, leave: 160, move: 240, select: 120, count: 160, reduced: 120 };

const running = new Set();
const pulses = new Map();

export const reduced = () => !!globalThis.matchMedia?.("(prefers-reduced-motion: reduce)").matches;
const pageHidden = () => globalThis.document?.visibilityState === "hidden";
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
  if (typeof node?.animate !== "function") return null;
  const duration = typeof dur === "number" ? dur : num(cssVar(`--dur-${dur}`, "200"));
  return node.animate(frames, { duration, easing: easing ?? cssVar("--ease-out", "ease-out"), ...rest });
}

function run(node, frames, options, fx = null, onEnd = null) {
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
  if (!node || pageHidden() || (!force && !claim(node, fx))) return;
  const ms = reduced() ? DUR.reduced : DUR.ring;
  clearTimeout(pulses.get(node));
  node.classList.remove("m-pulse");
  void node.offsetWidth;
  node.classList.add("m-pulse");
  pulses.set(node, setTimeout(() => { pulses.delete(node); node.classList.remove("m-pulse"); }, ms));
}

export function stageChange(node, fx = null) {
  if (!node || !claim(node, fx)) return Promise.resolve();
  pulse(node, fx);
  return run(node, [{ opacity: 0.15 }, { opacity: 1 }], { duration: reduced() ? DUR.reduced : DUR.stage, easing: cssVar("--ease-out", "ease-out") }, fx);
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

export function enter(node, fx = null) {
  if (reduced() || still(node, fx)) return Promise.resolve();
  const opts = { duration: DUR.enter, easing: cssVar("--ease-out", "ease-out") };
  const h = node.getBoundingClientRect?.().height ?? 0;
  return run(node, [{ height: "0px", overflow: "hidden" }, { height: `${h}px`, overflow: "hidden" }], opts, fx);
}

export function leave(node, fx = null) {
  if (still(node, fx)) return Promise.resolve(node.remove());
  const opts = { duration: reduced() ? DUR.reduced : DUR.leave, easing: cssVar("--ease-in-out", "ease-in-out") };
  const h = node.getBoundingClientRect?.().height ?? 0;
  const frames = reduced() ? [{ opacity: 1 }, { opacity: 0 }] : [{ height: `${h}px`, opacity: 1, overflow: "hidden" }, { height: "0px", opacity: 0, overflow: "hidden" }];
  return run(node, frames, opts, fx, () => node.remove());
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

export function slide(node, { from, open }) {
  const sheet = from === "bottom";
  const hidden = sheet ? "translateY(100%)" : "translateX(24px)";
  const dur = sheet ? (open ? 300 : 240) : open ? 240 : 180;
  const easing = sheet ? "cubic-bezier(0.32, 0.72, 0, 1)" : cssVar("--ease-out", "ease-out");
  const a = open ? [hidden, "none"] : ["none", hidden];
  const o = open ? [0, 1] : [1, 0];
  if (reduced()) return run(node, [{ opacity: o[0] }, { opacity: o[1] }], { duration: DUR.reduced, easing, fill: "both" });
  return run(node, [{ transform: a[0], opacity: o[0] }, { transform: a[1], opacity: o[1] }], { duration: dur, easing, fill: "both" });
}

export function scrollToAndFlash(node, { instant = false } = {}) {
  const far = Math.abs(node.getBoundingClientRect().top) > 4000;
  node.scrollIntoView?.({ block: "start", behavior: instant || far || reduced() ? "auto" : "smooth" });
  pulse(node, { force: true });
}

const el = (cls) => Object.assign(document.createElement("div"), { className: cls });
const stack = (...kids) => { const s = el("skeleton-stack"); s.append(...kids); return s; };
const lines = (n, cls) => Array.from({ length: n }, () => el(`skeleton ${cls}`));

export function skeleton(shape) {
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
  [".map-block[data-live='true'] :is(.map-items, .map-recent) .rail-glyph[data-state='running']", 1],
  [".map-well summary .map-count[data-state='running'] .rail-glyph[data-state='running']", 1],
  [".w-row[data-hl='running'] .w-track", 1],
  [".w-row[data-hl='running'] .cell[data-status='running'] .glyph", 1],
  [".w-row[data-display='running'] .w-handle .rail-glyph[data-state='running']", 1],
  [".map-block[data-live='true'] .map-cells i[data-state='running']", 2],
];

export function countUp(node) {
  if (!node || reduced() || pageHidden()) return;
  const finalText = node.textContent || "";
  const m = finalText.match(/^([+\-\u2212]?)(\d+)(.*)$/);
  if (!m) return;
  const [, pre, digits, suf] = m;
  const to = Number(digits);
  if (!Number.isFinite(to) || to <= 0) return;
  const dur = Math.min(480, 220 + Math.min(to, 20) * 12);
  let start = 0;
  let stopped = false;
  const done = () => {
    if (stopped) return;
    stopped = true;
    running.delete(entry);
    node.textContent = finalText;
    delete node.dataset.counting;
  };
  const entry = { node, end: done };
  running.add(entry);
  node.dataset.counting = "true";
  node.textContent = `${pre}0${suf}`;
  const stepFrame = (now) => {
    if (stopped || !node.isConnected || reduced() || pageHidden()) return done();
    if (!start) start = now;
    const p = Math.min(1, (now - start) / dur);
    const eased = 1 - Math.pow(1 - p, 3);
    node.textContent = `${pre}${Math.round(to * eased)}${suf}`;
    if (p < 1) frame(stepFrame);
    else done();
  };
  frame(stepFrame);
}

// observeLiveMotion gates lasting CSS animations to elements currently in view, capped at MAX_ANIMATED total animations,
// and pauses everything when the page is hidden or reduced motion is requested.
export function observeLiveMotion(root, { max = MAX_ANIMATED } = {}) {
  const observed = new Map(); // node -> weight
  const visible = new Set();
  let ordered = [];

  const syncHidden = () => {
    if (document?.documentElement) document.documentElement.dataset.pageHidden = String(pageHidden());
  };

  const apply = () => {
    syncHidden();
    const allow = !reduced() && !pageHidden();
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
        if (inView(node)) visible.add(node);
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
  syncHidden();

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
    if (node.dataset.countUp === "true") countUp(node);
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
      if (!io || inView(node)) reveal(node);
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
