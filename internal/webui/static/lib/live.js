import { flip, reveal } from "./motion.js";

// flash tints the changed VALUE and decays it (CSS .flash); the glyph carries direction so colour is never alone.
export function flash(node, dir = "change") {
  node.classList.remove("flash");
  node.dataset.flash = dir;
  void node.offsetWidth; // restart the animation on rapid repeats
  node.classList.add("flash");
}

// Groups share keys so a row crossing a section boundary moves with its neighbours.
export function patchList(groups, { key, create, update, fx, elKey }) {
  const have = new Map();
  for (const [parent] of groups) {
    for (const node of parent.children) {
      const k = elKey ? elKey(node) : node.dataset.key;
      if (k) have.set(k, node);
    }
  }
  const kept = [], entering = [];
  let reordered = false;
  const next = groups.map(([parent, items]) => {
    let last = null;
    const nodes = items.map((item) => {
      const k = key(item);
      let node = have.get(k);
      const settled = Boolean(node);
      if (!settled) {
        node = create(item);
        if (!elKey) node.dataset.key = k;
      }
      node = update?.(node, item, settled) || node;
      if (settled) {
        have.delete(k);
        if (node.parentNode !== parent || (last?.compareDocumentPosition(node) & Node.DOCUMENT_POSITION_PRECEDING)) reordered = true;
        last = node;
        kept.push(node);
      }
      if (!settled || node.dataset.leaving) entering.push(node);
      return node;
    });
    return [parent, nodes];
  });
  const place = () => {
    for (const [parent, nodes] of next) {
      let ref = parent.firstElementChild;
      for (const node of nodes) {
        while (ref?.dataset.leaving && ref !== node) ref = ref.nextElementSibling;
        if (ref === node) ref = ref.nextElementSibling;
        else if (parent.moveBefore && node.isConnected) parent.moveBefore(node, ref);
        else parent.insertBefore(node, ref);
      }
    }
  };
  // Keep the focused row's box stable while Work restores the reader's place.
  if (reordered) {
    const focus = document.activeElement;
    flip(kept.filter((node) => !node.contains(focus)), place, fx);
    if (focus?.isConnected && document.activeElement !== focus) focus.focus({ preventScroll: true });
  } else place();

  const animated = fx?.on !== false;
  for (const node of entering) {
    if (node.dataset.leaving) delete node.dataset.leaving;
    else {
      if (!animated || node.hidden || node.tagName === "DETAILS" || !node.isConnected) continue;
      node.hidden = true;
    }
    reveal(node, true, { animated, fx });
  }
  for (const node of have.values()) {
    if (node.dataset.leaving) continue;
    node.dataset.leaving = "true";
    reveal(node, false, { animated, fx, onEnd: () => node.remove() });
  }
}

// Expand state is user-owned: sync never reverts it to the fresh tree's value.
const KEEP = ["open", "aria-expanded", "data-leaving"];
const num = (s) => parseFloat(s.replace(/[^\d.\-]/g, ""));

// sync morphs live to match fresh (a just-built tree of the same view), keeping live nodes — and so scroll, focus,
// selection and open <details> — in place. Keyed children (data-key or data-section) match by id; the rest by order. Changed leaf text flashes.
export function sync(live, fresh) {
  for (const a of [...live.attributes]) if (!fresh.hasAttribute(a.name) && ![...KEEP, "data-flash", "class"].includes(a.name)) live.removeAttribute(a.name);
  for (const a of fresh.attributes) {
    if (KEEP.includes(a.name) || live.getAttribute(a.name) === a.value) continue;
    live.setAttribute(a.name, a.name === "class" && live.classList.contains("flash") ? `${a.value} flash` : a.value);
  }
  if (!fresh.children.length && (!live.children.length || fresh.textContent)) {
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
  let keyed = false;
  for (const side of [live, fresh]) {
    const seen = {};
    for (const n of side.children) {
      const id = n.dataset.key ?? n.dataset.section;
      if (id) keyed = true;
      keys.set(n, id ?? `~${n.tagName}${(seen[n.tagName] = (seen[n.tagName] ?? -1) + 1)}`);
    }
  }
  patchList([[live, [...fresh.children]]], {
    // A view can fill in its remaining sections after the first paint.
    fx: { on: keyed && !live.dataset.view },
    key: (n) => keys.get(n),
    elKey: (n) => keys.get(n),
    create: (n) => n,
    update(n, f, settled) {
      if (!settled) return;
      if (n.tagName === "BUTTON" || n.tagName === "A") return replaceKeepingFocus(n, f);
      sync(n, f);
    },
  });
}

// Buttons and links carry listeners bound to the fresh data, so take the fresh node.
function replaceKeepingFocus(node, fresh) {
  const focused = document.activeElement === node;
  node.replaceWith(fresh);
  if (focused) fresh.focus({ preventScroll: true });
  return fresh;
}
