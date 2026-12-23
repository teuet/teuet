// Public /join page (no sign-in): a single link a teammate, or their coding agent, follows
// end to end. The invite token (and, in the current link format, the member it was minted
// for) lives in the URL fragment and is read here client-side only — it is never sent to any
// server (K5; see internal/cli/tokens.go joinURL).

import { el } from "../lib/components.js";
import { t } from "../lib/i18n.js";

const INSTALL_CMD = "curl -fsSL https://raw.githubusercontent.com/teuet/teuet/main/scripts/install.sh | sh";
const PLATFORMS = ["macos", "linux", "wsl"];

// A `/join#member=<member>&token=<token>` fragment carries both the member the invite was
// minted for and the token; an older `/join#<token>` link carries only the token, so the
// page still falls back to the <member> placeholder for it.
export function parseFragment(raw) {
  if (/(^|&)token=/.test(raw)) {
    const params = new URLSearchParams(raw);
    const token = params.get("token");
    if (token) return { member: params.get("member") || "", token };
  }
  return { member: "", token: raw };
}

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

function buildPanel(server, member, platform) {
  const join = member ? "teuet join" : `teuet join ${server} --member <member> --token-file invite.token`;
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
      note(member ? "join.pasteLink" : "join.legacyLink"),
      copyBlock(join),
      note(notes.service),
    ),

  );
}

// render(root, ctx): ctx.server is the origin to join (e.g. "https://fleet.example.com"),
// ctx.token is the raw fragment read from location.hash by the caller (app.js) — either
// `member=<member>&token=<token>` (current link format) or a bare token (older links).
export async function render(root, ctx) {
  const { server } = ctx;
  const { member, token } = parseFragment(ctx.token);
  const page = el("div", { class: "page stack", dataset: { view: "join" } });
  root.replaceChildren(page);
  page.append(el("h1", {}, t("join.heading")));

  if (!token) {
    page.append(
      el("p", { class: "banner banner-danger" }, ...renderInlineText(t("join.missingToken"))),
      el("p", {}, el("a", { class: "link", href: "#/work" }, t("join.goHome"))),
    );
    return;
  }

  page.append(el("p", { class: "muted" }, t("join.intro")));

  const tabs = el("div", { class: "row", role: "tablist" });
  const panelHost = el("div", { class: "stack" });
  page.append(tabs, panelHost);

  let active = PLATFORMS[0];
  const buttons = new Map();

  function paint() {
    panelHost.replaceChildren(buildPanel(server, member, active));
    for (const [id, btn] of buttons) {
      const isActive = id === active;
      btn.className = `btn btn-sm ${isActive ? "btn-primary" : "btn-ghost"}`;
      btn.setAttribute("aria-selected", String(isActive));
    }
  }

  for (const id of PLATFORMS) {
    const btn = el(
      "button",
      {
        type: "button",
        role: "tab",
        dataset: { platform: id },
        onclick: () => {
          active = id;
          paint();
        },
      },
      t(`join.platform.${id}`),
    );
    buttons.set(id, btn);
    tabs.append(btn);
  }
  paint();

  page.append(
    el(
      "p",
      { class: "small muted" },
      el("a", { href: "https://github.com/teuet/teuet/blob/main/docs/SETUP.md", rel: "noopener" }, "docs/SETUP.md"),
    ),
  );
}
