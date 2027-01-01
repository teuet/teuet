import { el, renderErrorState } from "../lib/components.js";
import { t } from "../lib/i18n.js";
import { skeleton, viewTransition } from "../lib/motion.js";

const shells = new WeakMap();
const extensionHash = (name) => `#/ext/${name}/`;

export function register(names, tabs, navigate) {
  let last;
  try { last = localStorage.getItem("teuet.extension"); } catch {}
  const tab = el("a", {
    class: "nav-tab", dataset: { view: "ext", i18n: "shell.view.ext" },
    href: extensionHash(names.includes(last) ? last : names[0]),
  }, t("shell.view.ext"));
  tabs.at(-1).after(tab);
  tabs.push(tab);
  return {
    names,
    remember(route) {
      tab.href = route.hash;
      try { localStorage.setItem("teuet.extension", route.params.name); } catch {}
    },
    commands: () => names.map((name) => ({
      id: `ext:${name}`, label: name, hint: t("shell.view.ext"), run: () => navigate(extensionHash(name)),
    })),
    canonical(hash) {
      const path = hash.slice(6).split(/[?#]/)[0];
      const [name, ...parts] = path.split("/");
      if (!names.includes(name)) return "#/work";
      if (parts.some((part) => /^(?:\.|%2e){1,2}$/i.test(part)) || /\\|%2f|%5c/i.test(path)) return "#/work";
      return parts.length ? hash : extensionHash(name) + hash.slice(6 + name.length);
    },
  };
}

function syncFrame(frame) {
  const page = frame.contentDocument?.documentElement;
  if (!page) return;
  const portal = document.documentElement;
  page.lang = portal.lang;
  page.dataset.theme = getComputedStyle(portal).colorScheme;
  page.dataset.portalReady = "";
}

const syncCurrent = () => document.querySelectorAll(".extension-body iframe").forEach(syncFrame);
new MutationObserver(syncCurrent).observe(document.documentElement, { attributeFilter: ["data-theme", "lang"] });
matchMedia("(prefers-color-scheme: dark)").addEventListener("change", syncCurrent);

function fitFrame(frame) {
  const { documentElement: root, body } = frame.contentDocument;
  root.style.overflow = "hidden";
  const fit = () => {
    // scrollHeight includes the viewport. Measure without that floor so filters can shrink the page.
    // Hold the container meanwhile: a shorter portal page would lose its scroll position.
    const area = frame.parentElement;
    area.style.minHeight = area.offsetHeight + "px";
    frame.style.height = "0px";
    frame.style.height = root.scrollHeight + "px";
    area.style.minHeight = "";
  };
  fit();
  const observer = new ResizeObserver(fit);
  observer.observe(body);
  frame.contentWindow.addEventListener("pagehide", () => observer.disconnect(), { once: true });
}

export function render(root, ctx) {
  const { extensions, route } = ctx;
  const bar = el("div", { class: "extension-bar" });
  const body = el("div", { class: "extension-body" }, skeleton("table"));
  const s = { body, navigate: ctx.navigate };
  shells.set(root, s);
  const source = el("span", { class: "extension-source" });
  if (extensions.length === 1) {
    source.append(`${route.params.name} · `);
  } else {
    s.tabs = el("nav", { class: "extension-tabs", "aria-label": t("shell.view.ext"), "data-i18n-aria-label": "shell.view.ext" },
      extensions.map((name) => el("a", { class: "nav-tab", href: extensionHash(name) }, name)));
    bar.append(s.tabs);
    const resize = new ResizeObserver(() => revealTab(s.tabs));
    resize.observe(s.tabs);
    // The portal font can change the width of the links after the bar is laid out.
    for (const tab of s.tabs.children) resize.observe(tab);
  }
  source.append(el("span", { "data-i18n": "shell.extensionSource" }, t("shell.extensionSource")));
  bar.append(source);
  root.replaceChildren(bar, body);
  show(s, route.hash);
}

function revealTab(tabs) {
  const active = tabs.querySelector("[aria-current]");
  const { left, right } = active.getBoundingClientRect();
  const bounds = tabs.getBoundingClientRect();
  tabs.scrollLeft += Math.min(0, left - bounds.left) || Math.max(0, Math.ceil(right - bounds.right));
}

export function followHash(root, { route }) {
  const s = shells.get(root);
  if (!s) return false;
  if (s.hash !== route.hash) show(s, route.hash);
  return true;
}

// Ledger changes have no bearing on the page or the visitor's filters.
export function update() {}

function show(s, hash) {
  const name = hash.split("/")[2];
  s.hash = hash;
  if (s.tabs) {
    s.tabs.querySelector("[aria-current]")?.removeAttribute("aria-current");
    s.tabs.querySelector(`[href="${extensionHash(name)}"]`).setAttribute("aria-current", "page");
    revealTab(s.tabs);
  }
  s.body.querySelector("iframe[hidden]")?.remove();
  const frame = el("iframe", {
    src: "/x/" + hash.slice(6), title: name, hidden: true,
    onload: () => {
      if (!frame.isConnected) return;
      // A frame navigation already participates in browser history. Mirror its
      // address in the current entry without adding another Back step.
      const win = frame.contentWindow;
      const reflect = () => {
        if (!frame.isConnected || !frame.contentDocument) return;
        const { pathname, search, hash } = win.location;
        if (!pathname.startsWith(`/x/${name}/`)) return;
        const address = "#/ext/" + pathname.slice(3) + search + hash;
        if (s.hash === address) return;
        s.hash = address;
        s.navigate(address, true);
      };
      reflect();
      const page = frame.contentDocument?.documentElement;
      if (!page || page.hasAttribute("data-extension-unavailable")) {
        s.body.replaceChildren(renderErrorState(t("shell.extensionUnavailable", { name }), () => show(s, s.hash)));
        return;
      }
      syncFrame(frame);
      fitFrame(frame);
      if (frame.hidden) {
        const previous = s.body.firstElementChild;
        viewTransition(() => {
          if (!frame.isConnected) return;
          frame.hidden = false;
          previous.remove();
        }, !previous.matches(".skeleton-stack"));
      }
      win.navigation?.addEventListener("currententrychange", reflect);
      // A link gets its own portal history entry, which outlives this frame.
      frame.contentDocument.addEventListener("click", (event) => {
        if (event.defaultPrevented || event.button || event.ctrlKey || event.metaKey || event.shiftKey || event.altKey) return;
        const link = event.target.closest("a[href]");
        if (!link || link.target || link.download || link.origin !== location.origin || !link.pathname.startsWith(`/x/${name}/`)) return;
        event.preventDefault();
        s.navigate("#/ext/" + link.pathname.slice(3) + link.search + link.hash);
      });
    },
  });
  s.body.append(frame);
}
