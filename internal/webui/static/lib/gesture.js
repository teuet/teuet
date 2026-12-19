// Gesture helpers (WP-K). Listeners attach to the given node only, never to window or document.

// drag reports a one-axis gesture once it is clearly that axis: past `start` px and `lock` times the cross axis.
// A gesture that turns cross-axis first is left alone so scrolling is never hijacked.
export function drag(node, { axis = "x", lock = 2, start = 10, onMove, onEnd }) {
    const stamp = (e) => (Number.isFinite(e.timeStamp) && e.timeStamp > 0 ? e.timeStamp : globalThis.performance.now());
  let g = null;
  const down = (e) => { g = { id: e.pointerId, x: e.clientX, y: e.clientY, on: false, dead: false, pts: [{ x: e.clientX, y: e.clientY, t: stamp(e) }] }; };
  const delta = (e) => ({ dx: e.clientX - g.x, dy: e.clientY - g.y });
  const move = (e) => {
    if (!g || g.dead) return;
    const d = delta(e);
    const [m, c] = axis === "x" ? [d.dx, d.dy] : [d.dy, d.dx];
    if (!g.on) {
      if (Math.abs(c) > start && Math.abs(c) >= Math.abs(m)) return void (g.dead = true);
      if (Math.abs(m) <= start || Math.abs(m) <= lock * Math.abs(c)) return;
      g.on = true;
      node.setPointerCapture?.(g.id);
    }
    const p = { x: e.clientX, y: e.clientY, t: stamp(e) };
    g.pts = [...g.pts.filter((q) => q.t > p.t - 100), p]; // the last 100ms decide the release velocity
    onMove?.(d.dx, d.dy);
  };
  const up = (e) => {
    const was = g;
    g = null;
    if (!was?.on) return;
    const [a, b] = [was.pts[0], was.pts[was.pts.length - 1]];
    const dt = Math.max(1, b.t - a.t);
    onEnd?.({ dx: e.clientX - was.x, dy: e.clientY - was.y, vx: (b.x - a.x) / dt, vy: (b.y - a.y) / dt });
  };
  node.style.touchAction = axis === "x" ? "pan-y" : "pan-x";
  node.addEventListener("pointerdown", down);
  node.addEventListener("pointermove", move);
  node.addEventListener("pointerup", up);
  node.addEventListener("pointercancel", up);
  return () => {
    for (const [t, f] of [["pointerdown", down], ["pointermove", move], ["pointerup", up], ["pointercancel", up]]) node.removeEventListener(t, f);
  };
}

// pullToRefresh lets a downward pull at scroll 0 refresh. The page follows the finger at `resistance`; past `threshold` px of pull it arms.
export function pullToRefresh(root, onRefresh, { threshold = 64, resistance = 0.5 } = {}) {
  let g = null;
  const atTop = () => Math.max(root.scrollTop || 0, globalThis.scrollY || 0, document.scrollingElement?.scrollTop || 0) === 0;
  const mark = (state, px = 0) => {
    if (state) root.dataset.pull = state; else delete root.dataset.pull;
    root.style?.setProperty?.("--pull", `${px}px`);
  };
  const down = (e) => {
    if (e.pointerType === "mouse" || g || document.querySelector("[data-sheet-open]") || !atTop()) return;
    g = { x: e.clientX, y: e.clientY, armed: false, on: false };
  };
  const move = (e) => {
    if (!g) return;
    const [dx, dy] = [e.clientX - g.x, e.clientY - g.y];
    if (!g.on && (Math.abs(dx) > Math.abs(dy) || dy < 0)) return void (g = null);
    if (dy <= 0) return;
    g.on = true;
    g.pull = dy;
    const armed = dy >= threshold;
    if (armed && !g.armed) globalThis.navigator?.vibrate?.(10);
    g.armed = armed;
    mark(armed ? "armed" : "pulling", dy * resistance);
  };
  const up = async () => {
    const was = g;
    g = null;
    if (!was?.on) return;
    if (!was.armed) return mark(null);
    mark("refreshing", threshold * resistance);
    const t0 = globalThis.performance.now();
    try {
      await onRefresh();
    } finally {
      const left = 400 - (globalThis.performance.now() - t0);
      if (left > 0) await new Promise((r) => setTimeout(r, left));
      mark(null);
    }
  };
  const events = [["pointerdown", down], ["pointermove", move], ["pointerup", up], ["pointercancel", up]];
  for (const [t, f] of events) root.addEventListener(t, f);
  return () => { for (const [t, f] of events) root.removeEventListener(t, f); };
}

// hoverIntent opens after `open` ms of hover (or at once on keyboard focus, or after a `longPress` ms touch hold) and closes `close` ms after leaving.
export function hoverIntent(node, { open = 150, close = 100, longPress = 400, onOpen, onClose }) {
  let isOpen = false;
  let timer = null;
  const later = (ms, fn) => { clearTimeout(timer); timer = setTimeout(fn, ms); };
  const show = () => { if (!isOpen) { isOpen = true; onOpen?.(); } };
  const hide = () => { if (isOpen) { isOpen = false; onClose?.(); } };
  const enter = (e) => { if (e.pointerType !== "touch") later(open, show); };
  const leave = (e) => { if (e.pointerType !== "touch") later(isOpen ? close : 0, hide); };
  const down = (e) => { if (e.pointerType === "touch") later(longPress, show); };
  const release = (e) => { if (e.pointerType === "touch") later(isOpen ? close : 0, hide); };
  const focus = () => { clearTimeout(timer); show(); };
  const blur = () => later(close, hide);
  const events = [["pointerenter", enter], ["pointerleave", leave], ["pointerdown", down], ["pointerup", release], ["pointercancel", release], ["focusin", focus], ["focusout", blur]];
  for (const [t, f] of events) node.addEventListener(t, f);
  return () => {
    clearTimeout(timer);
    for (const [t, f] of events) node.removeEventListener(t, f);
  };
}
