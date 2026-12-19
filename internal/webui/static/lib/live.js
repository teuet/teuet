// Live-data motion: keyed in-place reconcile (FLIP on reorder) and a value flash. One helper, reused by every view that opts into update().
// Motion animates only transform/opacity; under prefers-reduced-motion the slide is dropped and the flash colour stays.

const reduced = () => window.matchMedia("(prefers-reduced-motion: reduce)").matches;
const cssVar = (name) => getComputedStyle(document.documentElement).getPropertyValue(name).trim();
const MOVE_MS = 240;

// flash tints the changed VALUE and decays it (CSS .flash); the glyph carries direction so colour is never alone.
export function flash(node, dir = "change") {
  node.classList.remove("flash");
  node.dataset.flash = dir;
  void node.offsetWidth; // restart the animation on rapid repeats
  node.classList.add("flash");
}

// reconcile makes container's keyed children match items, in order, without rebuilding nodes that persist.
// create(item) -> node (stamp data-key); update(node, item) patches a surviving node in place, or returns its replacement. Keys are stable domain ids, never indexes.
// elKey(node) names a live child (default: its data-key).
export function reconcile(container, items, { key, create, update, elKey = (n) => n.dataset.key }) {
  const live = new Map([...container.children].map((n) => [elKey(n), n]));
  const before = new Map([...live.values()].map((n) => [n, n.getBoundingClientRect()]));
  const next = items.map((item) => {
    const k = key(item);
    const node = live.get(k);
    if (node) {
      live.delete(k);
      return update(node, item) || node;
    }
    return Object.assign(create(item), { isNew: true });
  });
  for (const gone of live.values()) gone.remove();
  next.forEach((node, i) => {
    if (container.children[i] !== node) container.insertBefore(node, container.children[i] || null);
  });
  animate(next, before);
}

function animate(nodes, before) {
  const slide = !reduced();
  const ease = cssVar("--ease-in-out");
  const moves = nodes.map((n) => [n, before.get(n), n.getBoundingClientRect()]); // read every rect, then write
  for (const [n, a, b] of moves) {
    if (n.isNew) {
      delete n.isNew;
      n.animate?.([{ opacity: 0 }, { opacity: 1 }], { duration: 200, easing: cssVar("--ease-out") });
    } else if (slide && a && Math.abs(a.top - b.top) > 1) {
      n.animate?.([{ transform: `translate(${a.left - b.left}px, ${a.top - b.top}px)` }, { transform: "none" }], { duration: MOVE_MS, easing: ease });
    }
  }
}

// Expand state is user-owned: sync never reverts it to the fresh tree's value.
const KEEP = ["open", "aria-expanded"];
const num = (s) => parseFloat(s.replace(/[^\d.\-]/g, ""));

// sync morphs live to match fresh (a just-built tree of the same view), keeping live nodes — and so scroll, focus,
// selection and open <details> — in place. Keyed children (data-key or data-section) match by id; the rest by order. Changed leaf text flashes.
export function sync(live, fresh) {
  for (const a of [...live.attributes]) if (!fresh.hasAttribute(a.name) && ![...KEEP, "data-flash", "class"].includes(a.name)) live.removeAttribute(a.name);
  for (const a of fresh.attributes) {
    if (KEEP.includes(a.name) || live.getAttribute(a.name) === a.value) continue;
    live.setAttribute(a.name, a.name === "class" && live.classList.contains("flash") ? `${a.value} flash` : a.value);
  }
  if (!fresh.children.length) {
    if (live.textContent !== fresh.textContent) {
      const [a, b] = [num(live.textContent), num(fresh.textContent)];
      live.textContent = fresh.textContent;
      if (fresh.textContent) flash(live, Number.isNaN(a) || Number.isNaN(b) || a === b ? "change" : b > a ? "up" : "down");
    }
    return;
  }
  const text = [...fresh.childNodes].some((n) => n.nodeType === 3 && n.data.trim());
  if (text) {
    if (live.innerHTML !== fresh.innerHTML) live.replaceChildren(...fresh.childNodes);
    return;
  }
  const keys = new Map();
  for (const side of [live, fresh]) {
    const seen = {};
    for (const n of side.children) keys.set(n, n.dataset.key ?? n.dataset.section ?? `~${n.tagName}${(seen[n.tagName] = (seen[n.tagName] ?? -1) + 1)}`);
  }
  reconcile(live, [...fresh.children], {
    key: (n) => keys.get(n),
    elKey: (n) => keys.get(n),
    create: (n) => n,
    update: (n, f) => (n.tagName === "BUTTON" || n.tagName === "A" ? replaceKeepingFocus(n, f) : sync(n, f)),
  });
}

// Buttons and links carry listeners bound to the fresh data, so take the fresh node.
function replaceKeepingFocus(node, fresh) {
  const focused = document.activeElement === node;
  node.replaceWith(fresh);
  if (focused) fresh.focus({ preventScroll: true });
  return fresh;
}
