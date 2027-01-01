package webui_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// motionScript drives the three helper modules against a tiny DOM stub with a controlled clock.
// Each check prints "ok <name>" or "FAIL <name>: detail"; argv[3] selects the group.
const motionScript = `
import { pathToFileURL } from "node:url";
import { join } from "node:path";
let reducedMotion = false;
const timers = new Map();
let now = 0, lastTimer = 0;
globalThis.setTimeout = (fn, ms = 0, ...args) => { const id = ++lastTimer; timers.set(id, { at: now + Math.max(0, ms), run: () => fn(...args) }); return id; };
globalThis.clearTimeout = (id) => timers.delete(id);
globalThis.performance.now = () => now;
const advance = async (ms) => {
  const end = now + ms;
  for (;;) {
    const [id, timer] = [...timers].filter(([, t]) => t.at <= end).sort(([, a], [, b]) => a.at - b.at)[0] || [];
    if (!timer) break;
    timers.delete(id);
    now = timer.at;
    timer.run();
    await Promise.resolve();
  }
  now = end;
  await Promise.resolve();
};
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
class El extends EventTarget {
  constructor(tag = "div") { super(); this.tag = tag; this.style = { setProperty() {} }; this.dataset = {}; this.attrs = {}; this.anims = []; this.removed = false; this.textContent = ""; this.children = [];
    this.classList = { s: new Set(), add: (c) => this.classList.s.add(c), remove: (...c) => c.forEach((x) => this.classList.s.delete(x)), contains: (c) => this.classList.s.has(c) }; this.top = 0; this.offsetWidth = 1; }
  set className(v) { this._cn = v; } get className() { return this._cn ?? ""; }
  append(...c) { this.children.push(...c); } appendChild(c) { this.children.push(c); return c; }
  setAttribute(k, v) { this.attrs[k] = v; } remove() { this.removed = true; }
  getBoundingClientRect() { return { top: this.top, left: 0, height: 40, width: 100 }; }
  animate(frames, opts) { const a = { frames, opts, cancelled: false, cancel() { this.cancelled = true; } }; this.anims.push(a); setTimeout(() => { if (!a.cancelled) a.onfinish?.(); }, opts.duration); return a; }
}
const links = [];
globalThis.document = { visibilityState: "visible", head: { appendChild: (l) => links.push(l) }, querySelector: (s) => (sheetOpen && s === "[data-sheet-open]" ? {} : null), createElement: (t) => new El(t), documentElement: new El(), scrollingElement: { scrollTop: 0 } };
let sheetOpen = false;
globalThis.getComputedStyle = () => ({ getPropertyValue: () => "" });
globalThis.matchMedia = () => ({ get matches() { return reducedMotion; } });
globalThis.requestAnimationFrame = (f) => setTimeout(f, 16);
const out = [];
const check = (name, ok, detail = "") => out.push(ok ? "ok " + name : "FAIL " + name + ": " + detail);
const root = process.argv[2];
const load = (f, q = "") => import(pathToFileURL(join(root, f)).href + q);
const ev = (node, type, props = {}) => { const e = new Event(type); for (const [k, v] of Object.entries(props)) Object.defineProperty(e, k, { value: v }); node.dispatchEvent(e); };

if (process.argv[3] === "motion") {
  const m = await load("lib/motion.js", "?v=abc123");
  check("signatures", [["reduced", 0], ["tick", 2], ["pulse", 1], ["stageChange", 1], ["meter", 3], ["select", 1], ["enter", 1], ["leave", 1], ["reveal", 2], ["flip", 2], ["animate", 2], ["scrollToAndFlash", 1], ["skeleton", 1], ["whenSlow", 2], ["beginUpdate", 1], ["finishAnimations", 0]].every(([n, len]) => typeof m[n] === "function" && m[n].length === len), JSON.stringify(Object.keys(m)));
  check("vocabulary durations", m.DUR.stage === 160 && m.DUR.ring === 480 && m.DUR.meter === 280 && m.DUR.enter === 200 && m.DUR.leave === 160 && m.DUR.move === 240 && m.DUR.select === 120 && m.DUR.count === 160 && m.DUR.reduced === 120, JSON.stringify(m.DUR));
  check("importing motion.js attaches no stylesheet (index.html links it)", links.length === 0, JSON.stringify(links));
  const n = new El(); n.textContent = "45";
  m.tick(n, 48);
  check("tick sets final value at once with 160ms emphasis", n.textContent === "48" && n.anims.length === 1 && n.anims[0].opts.duration === 160, n.textContent + " " + JSON.stringify(n.anims));
  await advance(200);
  const snap = new El(); snap.textContent = "10"; m.tick(snap, 90);
  check("tick big jump sets final value at once", snap.textContent === "90" && snap.anims.length === 1 && snap.anims[0].opts.duration === 160);
  await advance(200);
  const f = new El(); f.textContent = "7%"; m.tick(f, 8, { format: (v) => v + "%" }); await advance(200);
  check("tick format", f.textContent === "8%", f.textContent);
  const sc = new El(); m.stageChange(sc);
  check("stageChange 160ms fade and 480ms ring", sc.anims[0].opts.duration === 160 && sc.classList.contains("m-pulse"));
  await advance(479); check("stageChange ring still on at 479ms", sc.classList.contains("m-pulse"));
  await advance(1); check("stageChange ring off at 480ms", !sc.classList.contains("m-pulse"));
  const mt = new El(); m.meter(mt, 0.25, 0.75);
  check("meter 280ms scaleX", mt.anims[0].opts.duration === 280 && mt.anims[0].frames[0].transform === "scaleX(0.25)" && mt.anims[0].frames[1].transform === "scaleX(0.75)");
  await advance(300);
  const sl = new El(); m.select(sl);
  check("select 120ms", sl.anims[0].opts.duration === 120);
  await advance(150);
  const e = new El(); const t1 = now; const ep = m.enter(e); await advance(200); await ep;
  check("enter 200ms", e.anims[0].opts.duration === 200 && now - t1 === 200);
  const opaque = (node) => node.anims.every(a => a.frames.every(f => (f.opacity ?? 1) === 1));
  const phrase = new El(); m.phraseChange(phrase);
  check("selection keeps the row legible", opaque(sl));
  check("count emphasis keeps the final number legible", opaque(n));
  check("changed phrase stays legible", opaque(phrase));
  check("entering row stays legible", opaque(e));
  globalThis.matchMedia = (query) => ({ matches: query.includes("reduced-transparency") });
  const selected = new El(), count = new El();
  count.textContent = "1";
  m.select(selected); m.tick(count, 2);
  check("reduced transparency keeps selection and count opaque", opaque(selected) && opaque(count) && count.textContent === "2");
  globalThis.matchMedia = () => ({ matches: reducedMotion });
  const l = new El(); const t2 = now; const lp = m.leave(l); await advance(160); await lp;
  check("leave 160ms and detaches", l.removed && now - t2 === 160);
  // reveal: height + fade below 250ms, sets hidden on close, reverses on second click, supports <details>.
  const rv = new El(); rv.hidden = true;
  const rp1 = m.reveal(rv, true);
  check("reveal opens with height+fade <250ms", !rv.hidden && rv.anims.length === 1 && rv.anims[0].opts.duration === 200 && rv.anims[0].frames[0].height === "0px" && rv.anims[0].frames[0].opacity === 0 && rv.anims[0].frames[1].opacity === 1 && rv.anims[0].frames[0].overflow === "hidden");
  await advance(80);
  const rp2 = m.reveal(rv, false);
  check("reveal second click cancels open and starts close", rv.anims[0].cancelled && rv.anims.length === 2 && !rv.hidden && rv.anims[1].opts.duration === 160);
  await advance(160); await Promise.all([rp1, rp2]);
  check("reveal sets hidden after close finishes", rv.hidden === true);
  const det = new El("DETAILS"); det.tagName = "DETAILS"; det.open = false;
  const sum = new El("SUMMARY"); sum.tagName = "SUMMARY";
  const body = new El("DIV"); body.tagName = "DIV";
  det.append(sum, body);
  const dp = m.reveal(det, true);
  check("reveal opens native details via body", det.open === true && body.anims.length === 1);
  await advance(200); await dp;
  const dp2 = m.reveal(det, false);
  check("reveal keeps details open while closing", det.open === true && body.anims.length === 2);
  await advance(160); await dp2;
  check("reveal closes details when done", det.open === false);
  // Large parts fade opacity only (no height keyframes, avoiding per-frame layout).
  const big = new El(); big.hidden = true;
  const bp = m.reveal(big, true, { large: true });
  check("reveal large fades opacity only", !big.hidden && big.anims.length === 1 && big.anims[0].frames[0].opacity === 0 && big.anims[0].frames[1].opacity === 1 && big.anims[0].frames[0].height === undefined);
  await advance(200); await bp;
  const tall = new El(); tall.hidden = true; tall.getBoundingClientRect = () => ({ top: 0, left: 0, width: 400, height: m.LARGE_REVEAL_HEIGHT + 200, bottom: m.LARGE_REVEAL_HEIGHT + 200 });
  const tp = m.reveal(tall, true);
  check("reveal over LARGE_REVEAL_HEIGHT fades opacity only", !tall.hidden && tall.anims.length === 1 && tall.anims[0].frames[0].opacity === 0 && tall.anims[0].frames[0].height === undefined);
  await advance(200); await tp;
  const fl = [new El(), new El()]; let moved = false;
  m.flip(fl, () => { fl[0].top = 80; moved = true; }); await advance(300);
  check("flip 240ms", moved && fl[0].anims[0].opts.duration === 240 && fl[0].anims[0].frames[0].transform.includes("-80") && fl[0].anims[0].frames[1].transform === "none" && fl[1].anims.length === 0);
  // Shared 40-node budget across all kinds in one update.
  const rootEl = new El(); rootEl.contains = () => true;
  const fx = m.beginUpdate(rootEl, true);
  const enters = Array.from({ length: 15 }, () => new El());
  const leaves = Array.from({ length: 15 }, () => new El());
  const cells = Array.from({ length: 15 }, () => new El());
  enters.forEach((x) => m.enter(x, fx));
  leaves.forEach((x) => m.leave(x, fx));
  cells.forEach((x) => m.stageChange(x, fx));
  const animatedTotal = [...enters, ...leaves, ...cells].filter((x) => x.anims.length > 0).length;
  check("one 40-node budget across all kinds", animatedTotal === 40 && fx.count() === 40, String(animatedTotal));
  // Newer snapshot ends running animations cleanly (including detaching leaving nodes and clearing rings).
  const fx2 = m.beginUpdate(rootEl, true);
  check("newer snapshot cancels running animations and detaches leaving nodes", enters[0].anims[0].cancelled && leaves.every((x) => x.removed) && !cells[0].classList.contains("m-pulse") && fx2.count() === 0);
  await advance(500);
  // Out-of-sight nodes are not animated and do not spend budget.
  globalThis.innerHeight = 900;
  const off = new El(); off.top = 1200;
  const on = new El(); on.top = 100;
  const fx3 = m.beginUpdate(rootEl, true);
  m.enter(off, fx3); m.enter(on, fx3);
  check("out-of-sight node skipped", off.anims.length === 0 && on.anims.length === 1 && fx3.count() === 1);
  await advance(250);
  // Hidden page plays nothing.
  globalThis.document.visibilityState = "hidden";
  const hid = new El(); hid.top = 100;
  const fxH = m.beginUpdate(rootEl, true);
  m.enter(hid, fxH); m.stageChange(hid, fxH);
  check("hidden page plays nothing", !fxH.on && hid.anims.length === 0 && !hid.classList.contains("m-pulse"));
  globalThis.document.visibilityState = "visible";
  delete globalThis.innerHeight;
  let shown = 0; const fast = m.whenSlow(sleep(50), () => shown++); await advance(120); await fast;
  check("whenSlow quiet for fast promise", shown === 0);
  let hidden = 0, resolve;
  const pending = new Promise((r) => { resolve = r; });
  const vp = m.whenSlow(pending, () => {
    shown++;
    resolve("ready");
    return () => hidden++;
  });
  await advance(120);
  const v = await vp;
  check("whenSlow removes the skeleton when the data arrives", shown === 1 && hidden === 1 && v === "ready");
  for (const text of ["2", "−3", "−3.75", "−1,234"]) {
    const label = new El();
    label.isConnected = true;
    label.textContent = text;
    m.countUp(label);
    check("first frame keeps " + text, label.textContent === text, label.textContent);
    await advance(80);
    check("entrance keeps " + text, label.textContent === text, label.textContent);
    m.finishAnimations();
  }
  reducedMotion = true;
  const stage = new El();
  check("reduced animate stays still", m.animate(stage, [{opacity: 0}, {opacity: 1}]) === null && stage.anims.length === 0);
  m.stageChange(stage);
  check("reduced stage stays still", !stage.anims.length && !stage.classList.contains("m-pulse"));
  const jumpCalls = [];
  const jump = new El();
  jump.top = 5000;
  jump.scrollIntoView = (o) => jumpCalls.push(o);
  m.scrollToAndFlash(jump);
  check("reduced jump is instant with a still mark that goes away", jumpCalls[0]?.behavior === "instant" && jumpCalls[0]?.block === "center" && jump.classList.contains("m-jump") && !jump.classList.contains("m-pulse"));
  await advance(480);
  check("reduced jump mark clears", !jump.classList.contains("m-jump") && jump.children.every((c) => c.removed));
  const r = new El(); r.textContent = "45"; m.tick(r, 48);
  check("tick synchronous with no animation under reduced motion", r.textContent === "48" && r.anims.length === 0);
  const rm = new El(); m.meter(rm, 0, 1);
  check("meter instant under reduced motion", rm.anims.length === 0);
  const q = new El(); const qp = m.enter(q); await advance(120); await qp;
  check("reduced enter is immediate and opaque", q.anims.length === 0);
  const rq = new El(); rq.hidden = true;
  await m.reveal(rq, true);
  check("reduced reveal opens immediately without animation", rq.hidden === false && rq.anims.length === 0);
  await m.reveal(rq, false);
  check("reduced reveal closes immediately without animation", rq.hidden === true && rq.anims.length === 0);
  reducedMotion = false;
  // Normal jump: smooth center even past 4000px, pulses on arrival (fallback when scrollend does not fire), clears cleanly.
  globalThis.innerHeight = 900;
  const farCalls = [];
  const far = new El();
  far.top = 6000;
  far.scrollIntoView = (o) => farCalls.push(o);
  m.scrollToAndFlash(far);
  check("far jump glides smoothly to center", farCalls[0]?.behavior === "smooth" && farCalls[0]?.block === "center" && m.isGliding() && !far.classList.contains("m-jump"));
  await advance(160);
  check("far jump pulses on arrival", !m.isGliding() && far.classList.contains("m-jump") && far.children.some((c) => c.className === "m-jump-glow" && !c.removed));
  await advance(480);
  check("far jump pulse leaves nothing behind", !far.classList.contains("m-jump") && far.children.every((c) => c.removed));
  // Already fully in view: no scroll, only pulse.
  const seenCalls = [];
  const seen = new El();
  seen.matches = (selector) => selector === ".w-row";
  seen.top = 200;
  seen.scrollIntoView = (o) => seenCalls.push(o);
  m.scrollToAndFlash(seen);
  check("in-view target is not scrolled, only pulsed", seenCalls.length === 0 && seen.classList.contains("m-jump"));
  await advance(480);
  delete globalThis.innerHeight;
  for (const s of ["tree", "detail", "feed", "table"]) check("skeleton " + s, m.skeleton(s).children.length > 0);
}

if (process.argv[3] === "gesture") {
  const g = await load("lib/gesture.js");
  const s = await load("lib/swr.js");
  check("signatures", [["drag", 2], ["pullToRefresh", 2], ["hoverIntent", 2]].every(([n, len]) => typeof g[n] === "function" && g[n].length === len) && typeof s.cached === "function" && s.cached.length === 2 && typeof s.invalidate === "function" && s.invalidate.length === 1);
  const mk = (axis) => { const node = new El(); const log = { moves: 0, end: null }; const off = g.drag(node, { axis, onMove: () => log.moves++, onEnd: (e) => (log.end = e) }); return { node, log, off }; };
  const swipe = async (node, dx, dy, steps = 4) => {
    ev(node, "pointerdown", { clientX: 0, clientY: 0, pointerId: 1, timeStamp: 1000 });
    for (let i = 1; i <= steps; i++) ev(node, "pointermove", { clientX: (dx * i) / steps, clientY: (dy * i) / steps, pointerId: 1, timeStamp: 1000 + i * 10 });
    ev(node, "pointerup", { clientX: dx, clientY: dy, pointerId: 1, timeStamp: 1000 + steps * 10 });
  };
  let d = mk("x"); await swipe(d.node, 15, 80); check("drag ignores vertical-dominant", d.log.moves === 0 && d.log.end === null);
  d = mk("x"); await swipe(d.node, 40, 5); check("drag engages horizontal", d.log.moves > 0 && d.log.end.dx === 40 && Math.abs(d.log.end.vx - 1) < 0.01, JSON.stringify(d.log.end));
  d.off(); d.log.moves = 0; await swipe(d.node, 40, 5); check("drag dispose", d.log.moves === 0);
  const pull = async (dy, scroll) => {
    const root = new El(); root.scrollTop = scroll; let n = 0; const off = g.pullToRefresh(root, async () => { n++; });
    ev(root, "pointerdown", { clientX: 0, clientY: 0, pointerType: "touch" }); ev(root, "pointermove", { clientX: 0, clientY: dy / 2, pointerType: "touch" }); ev(root, "pointermove", { clientX: 0, clientY: dy, pointerType: "touch" }); ev(root, "pointerup", { clientX: 0, clientY: dy, pointerType: "touch" });
    await advance(450); off(); return n;
  };
  check("pull refreshes once at scroll 0", (await pull(100, 0)) === 1);
  check("pull ignored at scroll 300", (await pull(100, 300)) === 0);
  sheetOpen = true; check("pull ignored with a sheet open", (await pull(100, 0)) === 0); sheetOpen = false;
  const hover = async (hold, type = "mouse") => {
    const node = new El(); let opened = 0; const off = g.hoverIntent(node, { onOpen: () => opened++ });
    if (type === "touch") ev(node, "pointerdown", { pointerType: "touch" }); else ev(node, "pointerenter", { pointerType: "mouse" });
    await advance(hold);
    if (type === "touch") ev(node, "pointerup", { pointerType: "touch" }); else ev(node, "pointerleave", { pointerType: "mouse" });
    await advance(60); off(); return opened;
  };
  check("hover opens after 150ms", (await hover(150)) === 1);
  check("hover pass-over of 149ms does not open", (await hover(149)) === 0);
  check("touch hold of 400ms opens", (await hover(400, "touch")) === 1);
  check("touch tap does not open", (await hover(399, "touch")) === 0);
  s.setPrincipal("alice");
  const a = s.cached("view/work", async () => ({ n: 1 })); check("cached first call is stale null", a.stale === null); await a.fresh;
  check("cached second call returns stored", JSON.stringify(s.cached("view/work", async () => ({ n: 2 })).stale) === '{"n":1}');
  s.setPrincipal("bob"); check("cached is keyed by principal", s.cached("view/work", async () => 0).stale === null);
  s.setPrincipal("alice"); await s.cached("view/other", async () => 5).fresh; s.invalidate("view/");
  check("invalidate clears by prefix", s.cached("view/work", async () => 0).stale === null && s.cached("view/other", async () => 0).stale === null);
  const store = new Map(); globalThis.sessionStorage = { getItem: (k) => store.get(k) ?? null, setItem: (k, v) => store.set(k, v), removeItem: (k) => store.delete(k), key: (i) => [...store.keys()][i], get length() { return store.size; } };
  await s.cached("big", async () => "x".repeat(1100000)).fresh; await s.cached("small", async () => "y").fresh;
  check("over 1MB stays in memory only", [...store.keys()].some((k) => k.endsWith("small")) && ![...store.keys()].some((k) => k.endsWith("big")) && s.cached("big", async () => 0).stale.length === 1100000, store.size + " " + [...store.keys()].map(JSON.stringify));
}
console.log(out.join("\n"));
`

func runMotionGroup(t *testing.T, group string) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is unavailable")
	}
	script := filepath.Join(t.TempDir(), "motion.mjs")
	if err := os.WriteFile(script, []byte(motionScript), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := exec.Command(node, script, "static", group).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, raw)
	}
	checks := 0
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		checks++
		if !strings.HasPrefix(line, "ok ") {
			t.Error(line)
		}
	}
	if checks < 10 {
		t.Fatalf("only %d checks ran:\n%s", checks, raw)
	}
}

func TestMotionHelpersHonourSignaturesBudgetsAndReducedMotion(t *testing.T) {
	runMotionGroup(t, "motion")
	css, err := os.ReadFile("static/css/motion.css")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(css), "@media (prefers-reduced-motion: reduce)") {
		t.Error("stylesheet lacks the reduced-motion block")
	}
	for _, gone := range []string{"m-shimmer", "m-highlight", ".m-new", "@keyframes m-pulse"} {
		if strings.Contains(string(css), gone) {
			t.Errorf("motion.css still contains removed %q", gone)
		}
	}
	if lit := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b|\b(?:rgb|hsl)a?\(|\b(?:transparent|white|black)\b`).FindString(string(css)); lit != "" {
		t.Errorf("stylesheet has a colour literal %q; use tokens", lit)
	}
	for _, f := range []string{"static/lib/motion.js", "static/lib/gesture.js", "static/lib/swr.js"} {
		src, _ := os.ReadFile(f)
		if regexp.MustCompile(`(?m)^\s*(?:window|document|globalThis)\.addEventListener|fetch\(`).Match(src) {
			t.Errorf("%s attaches a global listener or hits the network at import", f)
		}
	}
}

func TestGestureThresholdsAndStaleWhileRevalidateCache(t *testing.T) {
	runMotionGroup(t, "gesture")
}
