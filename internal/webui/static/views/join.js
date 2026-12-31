// Public /join page (no sign-in): a single link a teammate, or their coding agent, follows
// end to end. The invite token (and, in the current link format, the member it was minted
// for) lives in the URL fragment and is read here client-side only — it is never sent to any
// server (K5; see internal/cli/tokens.go joinURL).

import { el, renderSwitch } from "../lib/components.js";
import { getLang, registerMessages, setLang, t } from "../lib/i18n.js";
import { messages as joinMessages } from "../lib/messages/join.js";
registerMessages(joinMessages);
import { animate, reduced } from "../lib/motion.js";
import { toggleTheme } from "../lib/palette.js";

const INSTALL_CMD = "curl -fsSL https://raw.githubusercontent.com/teuet/teuet/main/scripts/install.sh | sh";
const PLATFORMS = ["macos", "linux", "wsl"];

// renderInlineText turns a message that marks a command with backticks (`cmd`) into the mix of
// plain text and <code> nodes el() wants as children, so the page never shows a raw backtick.
function renderInlineText(text) {
  return text.split(/`([^`]+)`/g).map((part, i) => (i % 2 === 1 ? el("code", {}, part) : part));
}

// The copy button sits inside the code block's own top-right corner (overlaid, not a row above
// it) so each step's block starts directly under its heading instead of costing it a line.
function copyBlock(text) {
  const pre = el("pre", { class: "code-block mono", dataset: { joinCmd: "" } }, text);
  const btn = el(
    "button",
    {
      type: "button",
      class: "btn btn-ghost btn-sm code-block-copy",
      onclick: async () => {
        try {
          await navigator.clipboard.writeText(text);
          btn.textContent = t("join.copied");
        } catch {
          btn.textContent = t("join.copyFailed");
        } finally {
          setTimeout(() => {
            btn.textContent = t("join.copy");
          }, 1600);
        }
      },
    },
    t("join.copy"),
  );
  return el("div", { class: "code-block-wrap" }, pre, btn);
}

// Every platform runs the same `teuet` commands (one static binary, no per-OS path), but what those
// commands actually do, and where, differs enough to be worth saying: WSL needs its own install
// shell, and the background service is a launchd agent, a systemd unit, or (native Windows) nothing
// at all (SPEC §8.3). PLATFORM_NOTES carries that real difference; it is empty wherever there is none.
const PLATFORM_NOTES = {
  macos: { service: "join.service.macos" },
  linux: { service: "join.service.linux" },
  wsl: { install: "join.install.wsl", service: "join.service.wsl" },
};

function buildPanel(platform) {
  const notes = PLATFORM_NOTES[platform] || {};
  const note = (key) => (key ? el("p", { class: "small muted" }, ...renderInlineText(t(key))) : null);
  return el(
    "div",
    { class: "stack", dataset: { panel: platform } },
    el(
      "div",
      { class: "stack" },
      el("h3", {}, t("join.step.install")),
      note(notes.install),
      copyBlock(INSTALL_CMD),
      el("p", { class: "small muted" }, ...renderInlineText(t("join.installFallback"))),
    ),
    el(
      "div",
      { class: "stack" },
      el("h3", {}, t("join.step.join")),
      note("join.pasteLink"),
      copyBlock("teuet join"),
      note(notes.service),
    ),

  );
}

// ctx.token is the fragment read from location.hash by app.js.
export async function render(root, ctx) {
  const params = new URLSearchParams(ctx.token);
  const page = el("div", { class: "page stack", dataset: { view: "join" } });
  const restoreLanguageFocus = document.activeElement?.id === "btn-lang";
  root.replaceChildren(page);
  page.append(
    el(
      "div",
      { class: "row-between wrap" },
      el("h1", {}, t("join.heading")),
      el(
        "div",
        { class: "row" },
        el("button", {
          type: "button",
          id: "btn-lang",
          class: "btn btn-ghost btn-sm",
          title: t("shell.langTitle"),
          "aria-label": t("shell.langTitle"),
          onclick: () => setLang(getLang() === "en" ? "zh" : "en"),
        }, t("shell.lang")),
        el("button", {
          type: "button",
          id: "btn-theme",
          class: "btn btn-ghost btn-sm",
          onclick: () => toggleTheme(),
        }, t("palette.theme")),
      ),
    ),
    el("a", { class: "link", href: "https://github.com/teuet/teuet/blob/main/docs/SETUP.md#join-a-team", rel: "noopener" }, t("join.guide")),
  );
  if (restoreLanguageFocus) page.querySelector("#btn-lang").focus();

  if (!params.get("member") || !params.get("token")) {
    page.append(
      el("p", { class: "banner banner-danger" }, ...renderInlineText(t("join.missingToken"))),
      el("p", {}, el("a", { class: "link", href: "/" }, t("join.goHome"))),
    );
    return;
  }

  page.append(el("p", { class: "muted" }, t("join.intro")));

  const panelHost = el("div", { id: "join-panel", class: "stack", role: "tabpanel" });
  let active = PLATFORMS[0];

  function paint(fade = false) {
    panelHost.replaceChildren(buildPanel(active));
    if (fade && !reduced()) animate(panelHost, [{ opacity: 0 }, { opacity: 1 }], { dur: "fast" });
  }

  const tabs = renderSwitch({
    label: t("join.platformLabel"),
    role: "tablist",
    className: "join-switch",
    value: active,
    items: PLATFORMS.map((id) => ({
      value: id,
      label: t(`join.platform.${id}`),
      dataset: { platform: id },
      controls: "join-panel",
    })),
    onChange: (id) => {
      active = id;
      paint(true);
    },
  });
  page.append(tabs.el, panelHost);
  paint(false);
}
