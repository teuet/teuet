import { el, renderErrorState, renderSwitch } from "../lib/components.js";
import { t } from "../lib/i18n.js";
import { fadeSection, skeleton } from "../lib/motion.js";

const shells = new WeakMap();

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
      items: extensions.map((name) => ({ value: name, label: name, href: `#/ext/${name}/` })),
      onChange: (_, item) => ctx.navigate(item.href),
    });
    bar.append(el("div", { class: "extension-tabs" }, s.nav.el));
  }
  bar.append(el("span", { class: "extension-source" }, source));
  root.replaceChildren(bar, body);
  show(s, route);
}

export function followHash(root, { route }) {
  const s = shells.get(root);
  if (!s) return false;
  if (s.hash === route.hash) return true;
  show(s, route);
  fadeSection(s.body);
  return true;
}

// Ledger changes have no bearing on the page or the visitor's filters.
export function update() {}

function show(s, route) {
  const { name } = route.params;
  s.hash = route.hash;
  if (s.nav) {
    s.nav.setValue(name);
    s.nav.items.get(name).scrollIntoView({ block: "nearest", inline: "nearest" });
  }
  const placeholder = skeleton("table");
  const frame = el("iframe", {
    src: route.params.src, title: name, hidden: true,
    onload: () => {
      if (!frame.isConnected) return;
      const page = frame.contentDocument?.documentElement;
      if (!page || page.hasAttribute("data-extension-unavailable")) {
        s.body.replaceChildren(renderErrorState(t("shell.extensionUnavailable", { name }), () => show(s, route)));
        return;
      }
      syncFrame(frame);
      frame.hidden = false;
      placeholder.remove();
      // Let the shell own history for links within this page's back end.
      frame.contentDocument.addEventListener("click", (event) => {
        if (event.defaultPrevented || event.button || event.ctrlKey || event.metaKey || event.shiftKey || event.altKey) return;
        const link = event.target.closest("a[href]");
        if (!link || link.target || link.download || link.origin !== location.origin || !link.pathname.startsWith(`/x/${name}/`)) return;
        event.preventDefault();
        s.navigate("#/ext/" + link.pathname.slice(3) + link.search + link.hash);
      });
    },
  });
  s.body.replaceChildren(placeholder, frame);
}
