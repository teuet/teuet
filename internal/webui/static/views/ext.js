import { el, renderErrorState, renderSwitch } from "../lib/components.js";
import { t } from "../lib/i18n.js";
import { fadeSection, skeleton } from "../lib/motion.js";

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
  const page = frame?.contentDocument?.documentElement;
  if (!page) return;
  const portal = document.documentElement;
  page.lang = portal.lang;
  page.dataset.theme = getComputedStyle(portal).colorScheme;
  page.dataset.portalReady = "";
}

// Only the current frame needs updates, even when the theme changes via Ctrl K.
const syncCurrent = () => syncFrame(document.querySelector(".extension-body iframe"));
new MutationObserver(syncCurrent).observe(document.documentElement, { attributeFilter: ["data-theme", "lang"] });
matchMedia("(prefers-color-scheme: dark)").addEventListener("change", syncCurrent);

export function render(root, ctx) {
  const { extensions, route } = ctx;
  const bar = el("div", { class: "extension-bar" });
  const body = el("div", { class: "extension-body" });
  const s = { body, navigate: ctx.navigate };
  shells.set(root, s);
  let source = t("shell.extensionSource");
  if (extensions.length === 1) {
    source = `${route.params.name} · ${source}`;
  } else {
    s.nav = renderSwitch({
      label: t("shell.view.ext"),
      value: route.params.name,
      items: extensions.map((name) => ({ value: name, label: name, href: extensionHash(name) })),
      onChange: (_, item) => ctx.navigate(item.href),
    });
    bar.append(el("div", { class: "extension-tabs" }, s.nav.el));
  }
  bar.append(el("span", { class: "extension-source" }, source));
  root.replaceChildren(bar, body);
  show(s, route.hash);
}

export function followHash(root, { route }) {
  const s = shells.get(root);
  if (!s) return false;
  if (s.hash === route.hash) return true;
  show(s, route.hash);
  fadeSection(s.body);
  return true;
}

// Ledger changes have no bearing on the page or the visitor's filters.
export function update() {}

function show(s, hash) {
  const name = hash.split("/")[2];
  s.hash = hash;
  if (s.nav) {
    s.nav.setValue(name);
    s.nav.items.get(name).scrollIntoView({ block: "nearest", inline: "nearest" });
  }
  const placeholder = skeleton("table");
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
      frame.hidden = false;
      placeholder.remove();
      win.navigation?.addEventListener("currententrychange", reflect);
    },
  });
  s.body.replaceChildren(placeholder, frame);
}
