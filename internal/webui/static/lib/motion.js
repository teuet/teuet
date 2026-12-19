// Shared motion primitives (WP-K). Only transform/opacity animate (plus progress width and row height).
// At most MAX_ANIMATED nodes animate at once; beyond that the change applies with no animation and the final state is still correct.

const MAX_ANIMATED = 40;
let active = 0;

export const reduced = () => !!globalThis.matchMedia?.("(prefers-reduced-motion: reduce)").matches;
const cssVar = (name, fallback) => (globalThis.getComputedStyle?.(document.documentElement).getPropertyValue(name).trim() || fallback);
const num = (s) => parseFloat(String(s).replace(/[^\d.\-]/g, ""));
const now = () => globalThis.performance.now();

// frame runs fn on the next animation frame (a timer where there is none).
export const frame = (fn) => (globalThis.requestAnimationFrame ?? ((f) => setTimeout(f, 16)))(fn);

// animate is the one door to the Web Animations API for other modules. dur is a token name ("fast", "base", "panel") or milliseconds;
// the easing defaults to --ease-out. It returns the Animation, or null where the API is missing.
export function animate(node, frames, { dur = "base", easing, ...rest } = {}) {
  if (typeof node?.animate !== "function") return null;
  const duration = typeof dur === "number" ? dur : num(cssVar(`--dur-${dur}`, "200"));
  return node.animate(frames, { duration, easing: easing ?? cssVar("--ease-out", "ease-out"), ...rest });
}

// run animates node and resolves when it ends. Over budget, or without the Web Animations API, it resolves at once.
function run(node, frames, options) {
  if (active >= MAX_ANIMATED || typeof node.animate !== "function") return Promise.resolve();
  active++;
  return new Promise((resolve) => {
    let done = false;
    const finish = () => {
      if (done) return;
      done = true;
      active--;
      resolve();
    };
    const a = node.animate(frames, options);
    a.onfinish = finish;
    a.oncancel = finish;
    setTimeout(finish, options.duration + 50); // an animation that never reports must not leak budget
  });
}

// tick counts node's number to toNumber through intermediate integers; a jump over 20 snaps after dur instead.
export function tick(node, toNumber, { dur = 400, format = String } = {}) {
  const from = num(node.textContent);
  const token = (node._tick = {});
  const set = (v) => { node.textContent = format(v); };
  if (reduced() || Number.isNaN(from) || from === toNumber) return set(toNumber);
  if (Math.abs(toNumber - from) > 20) {
    setTimeout(() => node._tick === token && set(toNumber), dur);
    return;
  }
  const t0 = now();
  const step = () => {
    if (node._tick !== token) return;
    const t = Math.min(1, (now() - t0) / dur);
    if (t >= 1) return set(toNumber);
    set(Math.round(from + (toNumber - from) * (1 - (1 - t) ** 3)));
    frame(step);
  };
  step();
}

// pulse marks a change: a 600ms accent ring, or for "new" a 1200ms --l0-bg highlight.
export function pulse(node, kind = "change") {
  const [cls, ms] = kind === "new" ? ["m-new", 1200] : ["m-pulse", 600];
  clearTimeout(node._pulse);
  node.classList.remove("m-new", "m-pulse");
  void node.offsetWidth; // restart on rapid repeats
  node.classList.add(cls);
  node._pulse = setTimeout(() => node.classList.remove(cls), ms);
}

// enter animates a freshly inserted node open (height 0 to full, opacity 0 to 1, 200ms).
export function enter(node) {
  const opts = { duration: reduced() ? 120 : 200, easing: cssVar("--ease-out", "ease-out") };
  if (reduced()) return run(node, [{ opacity: 0 }, { opacity: 1 }], opts);
  const h = node.getBoundingClientRect?.().height ?? 0;
  return run(node, [{ height: "0px", opacity: 0, overflow: "hidden" }, { height: `${h}px`, opacity: 1, overflow: "hidden" }], opts);
}

// leave fades a node and collapses it over 160ms, then detaches it.
export function leave(node) {
  const opts = { duration: 160, easing: cssVar("--ease-in-out", "ease-in-out") };
  const h = node.getBoundingClientRect?.().height ?? 0;
  const frames = reduced() ? [{ opacity: 1 }, { opacity: 0 }] : [{ height: `${h}px`, opacity: 1, overflow: "hidden" }, { height: "0px", opacity: 0, overflow: "hidden" }];
  return run(node, frames, reduced() ? { ...opts, duration: 120 } : opts).then(() => node.remove());
}

// flip records each node's box, runs mutate (which moves the DOM), then slides every moved node from its old place over 240ms.
export function flip(nodes, mutate) {
  const list = [...nodes];
  if (list.length > MAX_ANIMATED || reduced()) return void mutate();
  const before = list.map((n) => n.getBoundingClientRect());
  mutate();
  const ease = cssVar("--ease-in-out", "ease-in-out");
  const after = list.map((n) => n.getBoundingClientRect());
  list.forEach((n, i) => {
    const [dx, dy] = [before[i].left - after[i].left, before[i].top - after[i].top];
    if (Math.abs(dx) > 1 || Math.abs(dy) > 1) run(n, [{ transform: `translate(${dx}px, ${dy}px)` }, { transform: "none" }], { duration: 240, easing: ease });
  });
}

// slide opens or closes a panel (from the right) or a sheet (from the bottom).
export function slide(node, { from, open }) {
  const sheet = from === "bottom";
  const hidden = sheet ? "translateY(100%)" : "translateX(24px)";
  const dur = sheet ? (open ? 300 : 240) : open ? 240 : 180;
  const easing = sheet ? "cubic-bezier(0.32, 0.72, 0, 1)" : cssVar("--ease-out", "ease-out");
  const a = open ? [hidden, "none"] : ["none", hidden];
  const o = open ? [0, 1] : [1, 0];
  if (reduced()) return run(node, [{ opacity: o[0] }, { opacity: o[1] }], { duration: 120, easing, fill: "both" });
  return run(node, [{ transform: a[0], opacity: o[0] }, { transform: a[1], opacity: o[1] }], { duration: dur, easing, fill: "both" });
}

// scrollToAndFlash scrolls smoothly (instantly beyond 4000px, under reduced motion, or when `instant` is set)
// and highlights the target. `instant` is for a caller that may run this again in quick succession on a
// different target (selecting one row right after another): starting a second smooth scroll before the
// browser's own compositor has settled the first can leave its scroll animation stuck on neither target.
export function scrollToAndFlash(node, { instant = false } = {}) {
  const far = Math.abs(node.getBoundingClientRect().top) > 4000;
  node.scrollIntoView?.({ block: "start", behavior: instant || far || reduced() ? "auto" : "smooth" });
  pulse(node, "new");
}

const el = (cls) => Object.assign(document.createElement("div"), { className: cls });
const stack = (...kids) => { const s = el("skeleton-stack"); s.append(...kids); return s; };
const lines = (n, cls) => Array.from({ length: n }, () => el(`skeleton ${cls}`));

// skeleton builds placeholder blocks with the real page's geometry.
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
  return stack(el("skeleton skeleton-line"), ...lines(8, "skeleton-row")); // table
}

// whenSlow shows a skeleton only if promise outlasts delay, keeps it at least min, and passes the promise's outcome through.
// showSkeleton() may return a function that removes the skeleton.
export async function whenSlow(promise, showSkeleton, { delay = 120, min = 300 } = {}) {
  let shown = null;
  const timer = setTimeout(() => { shown = { at: now(), hide: showSkeleton() }; }, delay);
  try {
    return await promise;
  } finally {
    clearTimeout(timer);
    if (shown) {
      const left = min - (now() - shown.at);
      if (left > 0) await new Promise((r) => setTimeout(r, left));
      if (typeof shown.hide === "function") shown.hide();
    }
  }
}
