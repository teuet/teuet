// White-box Web SPA shell: hash router, SSE live refresh, account menu, Needs-you badge, health banner,
// slide-over EvidenceDrawer (audit rows + CAS artifacts), and modal/toast helpers (SPEC §14).

import * as api from "./lib/api.js";
import { fmtTime, setSnapshotTime, isHuman, shortHash, shortID } from "./lib/format.js";
import { el, humanToken, principal, renderEmptyState, renderErrorState, renderStatusPill, renderTonePill, renderUnavailable, toastTone } from "./lib/components.js";
import { getLang, onLangChange, setLang, t } from "./lib/i18n.js";
import { createKeys, paletteKey } from "./lib/keys.js";
import { bindMenu, closeLayers, dismissMessage, hasOpenLayer, openLayer } from "./lib/layer.js";
import { frame, reduced, reveal, skeleton, watchPageVisibility, whenSlow } from "./lib/motion.js";
import { cached } from "./lib/swr.js";
import { createPalette, initTheme, toggleTheme } from "./lib/palette.js";

const VIEWS = {
  work: () => import("./views/work.js"),
  now: () => import("./views/now.js"),
  activity: () => import("./views/activity.js"),
  fleet: () => import("./views/fleet.js"),
  insights: () => import("./views/insights.js"),
  ext: () => import("./views/ext.js"),
};

const viewTitle = (view) => t(`shell.view.${VIEWS[view] ? view : "work"}`);

const state = {
  started: false,
  me: null,
  extensions: [],
  health: undefined, // until the first read answers; null once a read failed
  route: null,
  renderSeq: 0,
  sse: null,
  lastCursor: 0,
  refreshTimer: null,
  changedItems: new Set(),
  pollTimer: null,
  loginPrompted: false,
  attention: 0, // items waiting on the human; the Needs-you badge, the title prefix and the Activity tab count
  gettingStarted: 0,
  sseStatus: "", // unset until the stream reports, so the boot label stays "Connecting…"
  loaded: false,
  announce: null,
  build: "", // server build id from the first health response; a change means a deploy
  reloading: false,
  shown: "", // the view last painted, so only a move to another page cross-fades
  demoConfig: null, // GET /api/v1/auth/demo/config result, or null outside demo mode
};

let dom = null;
let viewCommands = [];
let setViewShortcuts = null;
initTheme();

// boot holds the five boot-time reads (W70 requirement 1), fired together in start() before anything is
// awaited. bootOnce hands each one's result to whichever function asks for it first, then clears the slot,
// so every later ask for the same thing -- a poll, a manual refresh, a retry -- opens its own fresh request.
let boot = null;
function bootOnce(key, make) {
  const p = boot?.[key];
  if (boot) boot[key] = null;
  return p || make();
}

function bindDOM() {
  dom = {
    viewRoot: document.getElementById("view-root"),
    authBar: document.getElementById("auth-bar"),
    sseDot: document.getElementById("sse-dot"),
    sseLabel: document.getElementById("sse-label"),
    healthBanner: document.getElementById("health-banner"),
    topbarRight: document.querySelector(".topbar-right"),
    accountMenu: document.getElementById("account-menu"),
    btnTheme: document.getElementById("btn-theme"),
    btnLang: document.getElementById("btn-lang"),
    btnRefresh: document.getElementById("btn-refresh"),
    btnSearch: document.getElementById("btn-search"),
    accountDisc: document.getElementById("account-disc"),
    navTabs: Array.from(document.querySelectorAll(".nav-tab")),
    drawerBackdrop: document.getElementById("drawer-backdrop"),
    drawer: document.getElementById("evidence-drawer"),
    drawerTitle: document.getElementById("drawer-title"),
    drawerSub: document.getElementById("drawer-sub"),
    drawerBody: document.getElementById("drawer-body"),
    drawerClose: document.getElementById("drawer-close"),
    modalBackdrop: document.getElementById("modal-backdrop"),
    modalRoot: document.getElementById("modal-root"),
    toastStack: document.getElementById("toast-stack"),
  };
}

// --- Routing ---

// Legacy heads end on their new route and never 404 (SPEC 2.3).
const LEGACY = { now: "work", goals: "work", board: "work", dossier: "work", team: "activity", efficiency: "insights/efficiency", evolution: "insights/evolution" };

function extensionHash(name) {
  return `#/ext/${name}/`;
}

async function loadExtensions(me) {
  if (!isHuman(me) || !document.documentElement.hasAttribute("data-extensions")) return;
  const names = await api.getExtensions().catch(() => []);
  if (me !== state.me || !Array.isArray(names) || !names.length) return;
  state.extensions = names;
  let last;
  try { last = localStorage.getItem("teuet.extension"); } catch {}
  const tab = el("a", {
    class: "nav-tab", dataset: { view: "ext", i18n: "shell.view.ext" },
    href: extensionHash(names.includes(last) ? last : names[0]),
  }, t("shell.view.ext"));
  dom.navTabs.at(-1).after(tab);
  dom.navTabs.push(tab);
}

// canonicalHash maps any hash, legacy or empty, to the route it lands on.
export function canonicalHash(rawHash) {
  if (rawHash?.startsWith("#/ext/")) {
    const path = rawHash.slice(6).split(/[?#]/)[0];
    const [name, ...parts] = path.split("/");
    if (!state.extensions.includes(name)) return "#/work";
    if (parts.some((part) => /^(?:\.|%2e){1,2}$/i.test(part)) || /\\|%2f|%5c/i.test(path)) return "#/work";
    return parts.length ? rawHash : extensionHash(name) + rawHash.slice(6 + name.length);
  }
  const [pathPart, queryPart] = String(rawHash || "").replace(/^#/, "").split("?");
  const segments = (pathPart || "").replace(/^\/+/, "").split("/").filter(Boolean);
  const head = (segments[0] || "").toLowerCase();
  const rest = segments.slice(1);
  let path = ["work"];
  const query = new URLSearchParams(queryPart);
  if (head === "now" && query.has("ask")) path = ["now"];
  else if (head !== "now" && head !== "ext" && VIEWS[head]) path = [head, ...rest];
  else if (LEGACY[head]) path = LEGACY[head].split("/").concat(head === "board" || head === "dossier" ? rest : []);
  if (path[0] === "insights") path[1] = path[1] === "evolution" ? "evolution" : "efficiency";
  return `#/${path.join("/")}${queryPart ? `?${queryPart}` : ""}`;
}

export function parseHash(rawHash) {
  const hash = canonicalHash(rawHash);
  if (hash.startsWith("#/ext/")) {
    const name = hash.split("/")[2];
    return { view: "ext", params: { name, src: "/x/" + hash.slice(6) }, hash };
  }
  const [pathPart, queryPart] = hash.slice(1).split("?");
  const [view, arg] = pathPart.replace(/^\//, "").split("/").map(decodeURIComponent);
  const params = view === "work" ? { id: arg || "" } : view === "insights" || view === "activity" ? { section: arg } : {};
  return { view, params, query: new URLSearchParams(queryPart || ""), hash };
}

function navigate(target) {
  let hash = String(target || "#/work");
  if (!hash.startsWith("#")) {
    hash = hash.startsWith("/") ? `#${hash}` : `#/${hash}`;
  }
  if (window.location.hash === hash) {
    renderActiveRoute();
  } else {
    window.location.hash = hash;
  }
}

function updateNavActive(view) {
  for (const tab of dom.navTabs) {
    const isActive = tab.dataset.view === view;
    if (isActive && view === "ext") {
      tab.href = state.route.hash;
      try { localStorage.setItem("teuet.extension", state.route.params.name); } catch {}
    }
    tab.classList.toggle("active", isActive);
    if (isActive) tab.setAttribute("aria-current", "page");
    else tab.removeAttribute("aria-current");
  }
  renderTitle();
}

function renderTitle() {
  const view = state.route?.view || "work";
  document.title = `${state.attention > 0 ? `(${state.attention}) ` : ""}${viewTitle(view)} - teuet`;
}

// --- Needs-you badge: only what L0's attention split (K4) says only the owner can settle, on every page.
// What their supervisor can settle never raises this badge.

function renderBadge() {
  dom.topbarRight.querySelector("#needs-badge")?.remove();
  if (state.attention > 0) {
    const badge = el(
      "a",
      { id: "needs-badge", class: "needs-badge", href: "#/activity/decisions", "aria-label": t("shell.needsYou", { n: state.attention }), title: t("shell.needsYou", { n: state.attention }) },
      el("span", {}, String(state.attention)),
    );
    dom.topbarRight.insertBefore(badge, dom.accountMenu);
  }
  renderActivityTabCount();
  renderTitle();
}

// The Activity tab badge is the Needs-you count alone (K4): what only the owner can settle, never L3's count of
// what it is already handling on the owner's behalf. A badge that also counted l3Held could read "Activity 2"
// next to a page that itself says "Nothing needs you" -- the same split the badge claims to carry.
function renderActivityTabCount() {
  const tab = dom.navTabs.find((tb) => tb.dataset.view === "activity");
  tab?.querySelector(".nav-tab-count")?.remove();
  if (tab && state.attention > 0) {
    tab.appendChild(el("span", { class: "nav-tab-count", dataset: { tone: "needs" }, title: t("shell.needsYou", { n: state.attention }) }, ` ${state.attention}`));
  }
}

// ownerLines picks the lines that L0 leaves to the person alone out of the board's.
export const ownerLines = (lines) => (lines || []).filter((l) => l.group === "needs_you");

function setAttention(owner) {
  state.attention = owner?.length || 0;
  renderBadge();
}

async function refreshAttention() {
  if (parseHash(window.location.hash).view === "work") return; // the board brings the same lines
  try {
    setAttention((await bootOnce("attention", api.getAttention))?.owner);
  } catch (err) {
    if (err?.status === 404 || err?.status === 401) setAttention([]); // not served yet / signed out: nothing waits
    // transient: keep the last counts
  }
}

// --- Freshness & Health ---

const SSE_STATUS = {
  live: { dot: "pulse-live", label: "shell.sse.live" },
  reconnecting: { dot: "pulse-reconnecting", label: "shell.sse.reconnecting" },
  unauthorized: { dot: "pulse-error", label: "shell.sse.unauthorized" },
  polling: { dot: "pulse-polling", label: "shell.sse.polling" },
};

function renderSSEStatus() {
  if (!dom?.sseDot || !dom?.sseLabel || !state.sseStatus) return;
  const view = SSE_STATUS[state.sseStatus];
  dom.sseDot.className = `pulse-dot ${view.dot}`;
  dom.sseLabel.textContent = t(view.label);
}

function setSSEStatus(status) {
  const next = SSE_STATUS[status] ? status : "polling";
  if (next !== state.sseStatus && state.sseStatus) state.announce?.(t(SSE_STATUS[next].label));
  state.sseStatus = next;
  renderSSEStatus();
  renderHealthBar();
  if (state.sseStatus === "reconnecting") startPolling();
  else if (state.sseStatus !== "polling") stopPolling();
}

// A full-width banner appears only when the kernel is degraded or the live stream is down, and says so in words.
function renderHealthBar() {
  if (!dom?.healthBanner) return;
  const h = state.health;
  let message = "";
  if (!state.loaded) message = "";
  else if (h === null) message = t("shell.healthUnreachable");
  else if (h && !h.ok) message = t("shell.degradedBanner");
  else if (state.sseStatus === "reconnecting") message = t("shell.staleBanner");
  dom.healthBanner.textContent = message;
  dom.healthBanner.hidden = !message;
}

function enablePortalFonts() {
  document.documentElement.dataset.portalReady = "";
}

function setFreshness() {
  enablePortalFonts();
}

// --- Auth Bar & Session Login Modal (SPEC §9.2, K5) ---

function principalInfo(me) {
  const p = me?.auth?.principal;
  if (!p) return null;
  const id = p.id || me?.auth?.owner || "";
  const kind = String(p.kind || "").toLowerCase();
  if (!id && !kind) return null;
  return { id, kind };
}

// Give the longer demo notice its own row so it can wrap on phones.
function renderViewerNotice() {
  if (!dom?.topbarRight) return;
  document.getElementById("viewer-notice")?.remove();
  if (principalInfo(state.me)?.kind !== "viewer") return;
  const notice = el("span", { id: "viewer-notice", class: "pill pill-muted", role: "status" }, t("shell.readOnly"));
  if (!state.demoConfig) return dom.topbarRight.insertBefore(notice, dom.accountMenu);

  const stamp = fmtTime(state.health?.as_of);
  // Local time with its zone, same rule as everywhere else (SPEC review: mixed zones) -- fmtTime's own
  // "YYYY-MM-DD HH:MM:SS ZONE" shape, with the date and seconds dropped for this one-line pill.
  const label = stamp === "—" ? t("shell.snapshotUnavailable") : t("shell.snapshot", { time: stamp.slice(11, 16) + stamp.slice(19) });
  notice.className = "demo-notice muted small";
  notice.append(el("span", { title: stamp }, label));
  dom.healthBanner.before(notice);
}

function renderAuthBar() {
  if (!isHuman(state.me) && state.extensions.length) {
    dom.navTabs.pop().remove();
    state.extensions = [];
  }
  renderViewerNotice();
  if (!dom?.authBar) return;
  dom.authBar.textContent = "";
  const info = principalInfo(state.me);
  if (dom.accountDisc) dom.accountDisc.textContent = info?.id ? info.id[0].toUpperCase() : "?";
  // Refresh acts on data nobody is signed in to read; signed out, it does not show at all rather than
  // sitting there disabled or erroring.
  if (dom.btnRefresh) dom.btnRefresh.hidden = !info;
  if (!info) {
    dom.authBar.append(
      el("span", { class: "small muted" }, t("shell.unauthenticated")),
      el("button", { type: "button", class: "btn btn-ghost btn-sm", id: "btn-sign-in", onclick: () => openLoginModal() }, t("common.signIn")),
    );
    return;
  }
  const kindClass = info.kind === "human" ? "pill pill-ok" : info.kind === "l3" ? "pill pill-relayed" : "pill pill-l0";
  const kindLabel = humanToken("principal.kind", info.kind) || "principal";
  dom.authBar.append(
    el(
      "span",
      { class: "auth-principal", dataset: { principalId: info.id, principalKind: info.kind } },
      el("span", {}, info.id),
      el("span", { class: kindClass, dataset: { role: "kind" } }, kindLabel),
    ),
    el("button", { type: "button", class: "btn btn-ghost btn-sm", id: "btn-sign-out", onclick: handleLogout }, t("shell.signOut")),
  );
}

// --- Demo mode (SPEC §14.4): "View the live demo" replaces token login entirely ---

const TURNSTILE_SCRIPT_URL = "https://challenges.cloudflare.com/turnstile/v0/api.js?render=explicit";
let turnstileLoad = null;

// loadTurnstileScript injects Cloudflare's widget script at most once per successful load.
// A failed load resets the cached promise and removes the failed script tag so Retry can try again.
function loadTurnstileScript() {
  if (window.turnstile) return Promise.resolve();
  if (!turnstileLoad) {
    turnstileLoad = new Promise((resolve, reject) => {
      const script = el("script", { src: TURNSTILE_SCRIPT_URL, async: true });
      const fail = (msg) => {
        turnstileLoad = null;
        script.remove();
        reject(new Error(msg));
      };
      script.onload = () => {
        if (window.turnstile) resolve();
        else fail("Turnstile widget unavailable");
      };
      script.onerror = () => fail("failed to load the Turnstile widget script");
      document.head.appendChild(script);
    });
  }
  return turnstileLoad;
}

// renderSignedOutPage paints the page behind the sign-in dialog: plain copy and its own Sign in
// button, so cancelling (or simply not having submitted yet) never leaves a blank page.
function renderSignedOutPage() {
  dom.viewRoot.replaceChildren(
    el(
      "div",
      { class: "page stack signed-out-page", id: "signed-out-page" },
      el("h1", {}, t("shell.signedOutTitle")),
      el("p", { class: "muted" }, t("shell.signedOutBody")),
      // .page/.stack stretch their children's cross axis by default, which would stretch this
      // lone call-to-action button to the full page width; size it to its own content instead
      // (W67 requirement 3).
      el("button", { type: "button", class: "btn btn-primary", id: "btn-sign-in-page", style: { alignSelf: "flex-start" }, onclick: () => openLoginModal() }, t("common.signIn")),
    ),
  );
}

// showSignInLanding mirrors showDemoLanding for the normal (non-demo) sign-in path: while there is
// no session, never fetch health or views, so the calm background behind the dialog shows neither
// the health-unreachable banner nor an auth-error view (same no-fetch-before-entry rule as demo mode).
function showSignInLanding() {
  stopSSE();
  stopPolling();
  state.me = null;
  state.gettingStarted = 0;
  state.loaded = false;
  state.renderSeq++;
  renderSignedOutPage();
  renderAuthBar();
  setSSEStatus("unauthorized");
  openLoginModal();
  return false;
}

function showDemoLanding() {
  stopSSE();
  stopPolling();
  state.me = null;
  state.gettingStarted = 0;
  state.loaded = false;
  state.renderSeq++;
  dom.viewRoot.replaceChildren();
  renderAuthBar();
  renderHealthBar();

  const errEl = el("div", { class: "banner banner-danger hidden", id: "demo-error" });
  const siteKey = state.demoConfig?.site_key || "";
  let turnstileToken = "";
  const turnstileHost = siteKey ? el("div", { id: "cf-turnstile", class: "cf-turnstile", dataset: { sitekey: siteKey } }) : null;

  const enterBtn = el(
    "button",
    {
      type: "button",
      class: "btn btn-primary",
      id: "btn-demo-enter",
      disabled: Boolean(siteKey), // waits for a verified Turnstile token when one is required
      onclick: async () => {
        enterBtn.disabled = true;
        errEl.classList.add("hidden");
        try {
          await api.loginDemo(turnstileToken);
          closeModal();
          state.loginPrompted = false;
          if (!await startSession()) return;
          toast(t("shell.signedInDemo"), "ok");
        } catch (err) {
          errEl.textContent = err?.message || t("shell.demoEntryFailed");
          errEl.classList.remove("hidden");
          enterBtn.disabled = Boolean(siteKey) && !turnstileToken;
        }
      },
    },
    t("shell.demoEnter"),
  );

  const showTurnstileError = () => {
    turnstileToken = "";
    enterBtn.disabled = true;
    errEl.replaceChildren(
      el("span", {}, t("shell.demoBotCheckFailed")),
      el("button", { type: "button", class: "btn btn-ghost btn-sm", id: "btn-demo-retry", onclick: mountTurnstile }, t("common.retry")),
    );
    errEl.classList.remove("hidden");
  };

  const mountTurnstile = () => {
    if (!turnstileHost) return;
    turnstileToken = "";
    enterBtn.disabled = true;
    errEl.classList.add("hidden");
    errEl.replaceChildren();
    turnstileHost.replaceChildren();
    loadTurnstileScript()
      .then(() => {
        if (!turnstileHost.isConnected) return;
        window.turnstile.render(turnstileHost, {
          sitekey: siteKey,
          callback: (token) => {
            turnstileToken = token;
            enterBtn.disabled = false;
          },
          "expired-callback": () => {
            turnstileToken = "";
            enterBtn.disabled = true;
          },
          "error-callback": showTurnstileError,
        });
      })
      .catch(showTurnstileError);
  };

  openModal({
    title: t("shell.demoTitle"),
    logo: true,
    body: el(
      "div",
      { class: "stack" },
      errEl,
      el("p", { class: "small muted" }, t("shell.demoHint")),
      turnstileHost,
      el("div", { class: "form-actions" }, enterBtn),
    ),
  });

  if (siteKey) mountTurnstile();
}

function openLoginModal(notice = "") {
  if (state.demoConfig) return showDemoLanding();
  // Work and the stream can both report the same missing session.
  if (document.getElementById("login-token-input")) return;
  const errEl = el("div", { class: "banner banner-danger hidden", id: "login-error" });
  const input = el("input", {
    type: "password",
    id: "login-token-input",
    class: "input mono",
    autocomplete: "off",
    placeholder: t("shell.tokenPlaceholder"),
    required: true,
  });
  const submitBtn = el("button", { type: "submit", class: "btn btn-primary" }, t("common.signIn"));

  const form = el(
    "form",
    {
      class: "stack",
      onsubmit: async (ev) => {
        ev.preventDefault();
        const token = input.value.trim();
        if (!token) return;
        submitBtn.disabled = true;
        errEl.classList.add("hidden");
        try {
          await api.loginSession(token);
          input.value = "";
          closeModal();
          state.loginPrompted = false;
          if (!await startSession()) return;
          const p = principalInfo(state.me);
          toast(p ? t("shell.signedInAs", { id: p.id, kind: humanToken("principal.kind", p.kind) }) : t("shell.signedIn"), "ok");
        } catch {
          // Never show the raw API error text here (it talks about Bearer tokens and HTTP status
          // codes): whatever went wrong, the reader just needs to know the token didn't work.
          errEl.textContent = t("shell.invalidToken");
          errEl.classList.remove("hidden");
        } finally {
          submitBtn.disabled = false;
        }
      },
    },
    notice ? el("div", { class: "banner banner-info small" }, notice) : null,
    errEl,
    el(
      "label",
      { class: "field" },
      el("span", { class: "field-label" }, t("shell.tokenLabel")),
      input,
      el("span", { class: "small muted" }, t("shell.tokenHint")),
    ),
    el(
      "div",
      { class: "form-actions" },
      el("button", { type: "button", class: "btn btn-ghost", onclick: closeModal }, t("common.cancel")),
      submitBtn,
    ),
  );

  // The form's own "Cancel" button is this dialog's one dismiss action; suppress the header's
  // redundant "Close" button so the dialog offers a single way to back out (W67 requirement 3).
  openModal({ title: t("shell.authTitle"), body: form, logo: true, dismiss: false, focus: input });
}

async function handleLogout() {
  closeLayers();
  try {
    await api.logoutSession();
  } catch {
    // Ignore logout errors on unauthenticated / unix sessions.
  }
  if (state.demoConfig) return showDemoLanding();
  stopSSE();
  stopPolling();
  state.me = null;
  state.gettingStarted = 0;
  state.loaded = false;
  state.renderSeq++;
  renderSignedOutPage();
  renderAuthBar();
  setSSEStatus("unauthorized");
  toast(t("shell.signedOut"), "info");
  openLoginModal(t("shell.sessionCleared"));
}

// --- Modal & Toast Helpers ---

let modalLayer = null;

// dismiss defaults to true (a header "Close" button); pass false when the body already
// supplies its own single dismiss action (e.g. the sign-in dialog's "Cancel"), so the dialog
// never offers two controls that do the same thing.
function openModal({ title = t("shell.dialog"), body = null, actions = null, sheet = false, logo = false, dismiss = true, focus = null } = {}) {
  if (!dom?.modalRoot || !dom?.modalBackdrop) return;
  dom.modalRoot.textContent = "";
  dom.modalRoot.classList.toggle("sheet", sheet);
  dom.modalRoot.append(
    ...[
      logo ? el("img", { src: "/logo.png", alt: "teuet", class: "modal-logo", width: 140 }) : null,
      el(
        "div",
        { class: "modal-head" },
        el("h2", { id: "modal-title", class: "modal-title" }, title),
        dismiss ? el("button", { type: "button", class: "btn btn-ghost btn-sm", onclick: closeModal, "aria-label": t("shell.closeDialog") }, t("common.close")) : null,
      ),
      body instanceof Node ? body : el("div", {}, body ? String(body) : ""),
      actions ? el("div", { class: "form-actions" }, actions) : null,
    ].filter(Boolean),
  );
  dom.modalBackdrop.classList.remove("hidden");
  dom.modalRoot.classList.remove("hidden");
  modalLayer = openLayer({
    node: dom.modalRoot,
    backdrop: dom.modalBackdrop,
    focus,
    from: sheet && matchMedia("(max-width: 640px)").matches ? "bottom" : "near",
    onClosed: () => {
      dom.modalBackdrop.classList.add("hidden");
      dom.modalRoot.classList.add("hidden");
      dom.modalRoot.textContent = "";
    },
  });
}

function closeModal() {
  if (!dom?.modalRoot || !dom?.modalBackdrop) return;
  if (modalLayer?.isOpen()) return void modalLayer.close();
  dom.modalBackdrop.classList.add("hidden");
  dom.modalRoot.classList.add("hidden");
  dom.modalRoot.textContent = "";
}

function toast(message, tone = "info", durationMs = 4200) {
  const kind = toastTone(tone);
  if (!dom?.toastStack) return;
  const node = el("div", { class: `toast toast-${kind}`, role: kind === "danger" ? "alert" : "status" }, String(message));
  dom.toastStack.appendChild(node);
  setTimeout(() => {
    dismissMessage(node);
  }, durationMs);
}

// --- Slide-over EvidenceDrawer (SPEC §14.2: drill-down to audit events & CAS artifacts) ---

let drawerLayer = null;

function closeDrawer() {
  if (!dom?.drawer || !dom?.drawerBackdrop) return;
  if (drawerLayer?.isOpen()) return void drawerLayer.close();
  dom.drawer.classList.add("hidden");
  dom.drawerBackdrop.classList.add("hidden");
}

function renderAuditRowBlock(row) {
  const eventID = row.event_id;
  const kind = row.kind || t("shell.eventKind");
  const entityKind = row.entity_kind || "";
  const entityID = row.entity_id || "";
  const dossierRev = row.dossier_rev;
  const actor = row.actor || {};
  const at = row.at;
  const detail = row.detail || {};

  const badges = [renderStatusPill(kind, "l0")];
  if (dossierRev !== undefined && dossierRev !== null) {
    badges.push(el("span", { class: "pill pill-muted mono" }, t("common.revision", { rev: dossierRev })));
  }
  if (detail.reason_code) {
    badges.push(el("span", { class: "pill pill-warn" }, humanToken("status", detail.reason_code)));
  }
  if (detail.active_correction) {
    badges.push(el("span", { class: "pill pill-danger" }, t("status.active_correction")));
  }
  if (detail.human_intervention) {
    badges.push(el("span", { class: "pill pill-dark" }, t("principal.kind.human")));
  }

  const changes = Array.isArray(detail.changes) ? detail.changes : [];
  const detailsSummary = el("summary", { class: "muted" }, changes.length > 0 ? t("shell.inspectChanges", { n: changes.length }) : t("shell.inspectRaw"));
  const detailsNode = el(
    "details",
    { class: "small" },
    detailsSummary,
    el("pre", { class: "code-block" }, JSON.stringify(row, null, 2)),
  );
  detailsSummary.addEventListener("click", (ev) => { ev.preventDefault(); reveal(detailsNode); });

  return el(
    "div",
    { class: "evidence-item", dataset: { eventId: eventID || "" } },
    el(
      "div",
      { class: "row-between wrap" },
      el("div", { class: "row wrap" }, badges),
      el("span", { class: "small muted mono tabular" }, fmtTime(at)),
    ),
    el(
      "div",
      { class: "small mono" },
      t("shell.auditLine", { event: shortID(eventID), entity: `${humanToken("status", entityKind)}:${shortID(entityID)}`, actor: principal(actor) }),
    ),
    detailsNode,
  );
}

// commitOf names the item whose commit this is: L0 then serves the commit, not its bare reference.
function renderArtifactBlock(sha256, { autoLoad = false, commitOf = "" } = {}) {
  const viewer = el("div", { class: "stack-sm" });
  const btn = el("button", { type: "button", class: "btn btn-sm" }, t("shell.inspectCAS"));
  let loaded = false;

  async function loadContent() {
    if (loaded) return;
    btn.disabled = true;
    btn.textContent = t("common.loading");
    viewer.textContent = "";
    try {
      if (commitOf) {
        const path = api.commitPath(commitOf, sha256);
        const [{ renderCommit }, patch] = await Promise.all([import("./lib/diff.js"), api.getPatchText({ patchURL: path })]);
        viewer.append(renderCommit(patch),
          el("a", { class: "btn btn-ghost btn-sm", href: path, download: "", dataset: { commitDownload: "" } }, t("detail.artifacts.download")));
        loaded = true;
        btn.textContent = t("shell.loaded");
        return;
      }
      const res = await api.getArtifact(sha256);
      loaded = true;
      btn.textContent = t("shell.loaded");
      const meta = res.artifact;
      const metaPills = [];
      if (meta) {
        const type = meta.Type || meta.type;
        const scan = meta.SecretScan || meta.secret_scan;
        const size = meta.Size ?? meta.size;
        if (type) metaPills.push(renderStatusPill(humanToken("artifact", type), "rsi"));
        if (scan) metaPills.push(renderTonePill(t("common.scan", { result: humanToken("status", scan) }), scan === "clean" ? "ok" : scan === "redacted" ? "warn" : "danger"));
        if (size !== undefined) metaPills.push(el("span", { class: "pill pill-muted mono tabular" }, `${size} B`));
      }
      if (metaPills.length > 0) {
        viewer.appendChild(el("div", { class: "row wrap" }, metaPills));
      }
      viewer.appendChild(el("pre", { class: "code-block", dataset: { artifactContent: sha256 } }, res.text || t("shell.emptyArtifact")));
    } catch (err) {
      btn.disabled = false;
      btn.textContent = t("common.retry");
      viewer.appendChild(renderUnavailable(err?.message || t("shell.artifactFailed")));
    }
  }

  btn.addEventListener("click", loadContent);
  if (autoLoad) loadContent();

  return el(
    "div",
    { class: "evidence-artifact", dataset: { artifactSha: sha256 } },
    el(
      "div",
      { class: "row-between wrap" },
      el("span", { class: "mono small", title: sha256 }, `cas:sha256:${shortHash(sha256)}`),
      btn,
    ),
    viewer,
  );
}

// openEvidence shows the drawer for ids already in hand, or -- when the caller only had a
// summarized Evidence (count and digest, live-budget requirement 1) -- fetches the ids for one
// view or metric on demand first (scope/window select the GET /api/v1/views/evidence read).
async function openEvidence({
  title = t("common.evidenceTitle"), eventIDs = [], artifactHashes = [], dossierID = "", autoLoadArtifact = "", commitOf = "",
  eventCount = 0, artifactCount = 0, scope = "", window: evWindow = null,
} = {}) {
  if (!dom?.drawer || !dom?.drawerBackdrop) return;
  let evList = Array.from(new Set((eventIDs || []).filter(Boolean)));
  const hashSet = new Set((artifactHashes || []).filter(Boolean));
  if (autoLoadArtifact) hashSet.add(autoLoadArtifact);

  dom.drawerTitle.textContent = title;
  dom.drawerSub.textContent = t("shell.drawerSub", { events: evList.length, artifacts: hashSet.size });
  dom.drawerBody.textContent = "";
  dom.drawerBackdrop.classList.remove("hidden");
  dom.drawer.classList.remove("hidden");
  drawerLayer = openLayer({
    node: dom.drawer,
    backdrop: dom.drawerBackdrop,
    focus: dom.drawerClose,
    from: "right",
    onClosed: () => {
      dom.drawer.classList.add("hidden");
      dom.drawerBackdrop.classList.add("hidden");
    },
  });

  if (evList.length === 0 && hashSet.size === 0 && scope && (eventCount > 0 || artifactCount > 0)) {
    dom.drawerBody.appendChild(el("div", { class: "loading-state small" }, t("shell.loadingEvents")));
    try {
      const fetched = await api.getViewEvidence(scope, evWindow || {});
      for (const id of fetched?.event_ids || []) if (id) evList.push(id);
      for (const hash of fetched?.artifact_hashes || []) if (hash) hashSet.add(hash);
      evList = Array.from(new Set(evList));
      dom.drawerSub.textContent = t("shell.drawerSub", { events: evList.length, artifacts: hashSet.size });
    } catch (err) {
      dom.drawerBody.textContent = "";
      dom.drawerBody.appendChild(renderUnavailable(err?.message || t("shell.auditUnavailable")));
      return;
    }
    dom.drawerBody.textContent = "";
  }

  const artifactsSection = el("section", { class: "stack" }, el("h3", {}, t("shell.casArtifacts")));
  const eventsSection = el("section", { class: "stack" }, el("h3", {}, t("shell.auditEvents")));
  dom.drawerBody.append(artifactsSection, eventsSection);

  function renderArtifactList() {
    artifactsSection.textContent = "";
    artifactsSection.appendChild(el("h3", {}, t("shell.casArtifactsN", { n: hashSet.size })));
    if (hashSet.size === 0) {
      artifactsSection.appendChild(renderEmptyState(t("shell.noArtifacts"), t("shell.noArtifactsDetail")));
      return;
    }
    for (const sha of hashSet) {
      const auto = sha === autoLoadArtifact;
      artifactsSection.appendChild(renderArtifactBlock(sha, { autoLoad: auto || hashSet.size === 1, commitOf: auto ? commitOf : "" }));
    }
  }

  renderArtifactList();

  if (evList.length === 0 && !dossierID) {
    eventsSection.appendChild(renderEmptyState(t("shell.noEvents"), t("shell.noEventsDetail")));
    return;
  }

  eventsSection.appendChild(el("div", { class: "loading-state small" }, t("shell.loadingEvents")));
  try {
    const shown = await api.getAudit({ dossier_id: dossierID || undefined, event_ids: evList.length > 0 ? evList : undefined });

    let addedHashes = false;
    for (const r of shown) {
      const detail = r.detail;
      if (Array.isArray(detail?.artifact_hashes)) {
        for (const h of detail.artifact_hashes) {
          if (h && !hashSet.has(h)) {
            hashSet.add(h);
            addedHashes = true;
          }
        }
      }
    }
    if (addedHashes) {
      dom.drawerSub.textContent = t("shell.drawerSubLoaded", { events: shown.length, artifacts: hashSet.size });
      renderArtifactList();
    }

    eventsSection.textContent = "";
    eventsSection.appendChild(el("h3", {}, t("shell.auditEventsN", { n: shown.length })));
    if (shown.length === 0) {
      eventsSection.appendChild(renderEmptyState(t("shell.noRows"), t("shell.noRowsDetail")));
    } else {
      for (const r of shown) {
        eventsSection.appendChild(renderAuditRowBlock(r));
      }
    }
  } catch (err) {
    eventsSection.textContent = "";
    eventsSection.appendChild(el("h3", {}, t("shell.auditEvents")));
    eventsSection.appendChild(renderUnavailable(err?.message || t("shell.auditUnavailable")));
  }
}

function openArtifact(sha256, title, commitOf = "") {
  return openEvidence({
    title: title || t("shell.casArtifact", { hash: shortHash(sha256) }),
    artifactHashes: [sha256],
    autoLoadArtifact: sha256,
    commitOf,
  });
}

// --- SSE Live Refresh & Polling Fallback ---

function stopSSE() {
  if (state.sse) {
    state.sse.close();
    state.sse = null;
  }
  if (state.refreshTimer) {
    clearTimeout(state.refreshTimer);
    state.refreshTimer = null;
    state.changedItems.clear();
  }
}

function startPolling() {
  if (state.pollTimer) return;
  state.pollTimer = setInterval(() => {
    if (document.visibilityState === "hidden") return;
    refreshHealth();
    renderActiveRoute({ silent: true });
  }, 30000);
}

function stopPolling() {
  if (state.pollTimer) {
    clearInterval(state.pollTimer);
    state.pollTimer = null;
  }
}

// Coalesce SSE events for 2s from the first event so a steady stream still refreshes the view.
const LIVE_REFRESH_DELAY_MS = 2000;

function scheduleRefresh(id) {
  state.changedItems.add(id);
  if (state.refreshTimer) return;
  state.refreshTimer = setTimeout(() => {
    state.refreshTimer = null;
    const changed = state.changedItems;
    state.changedItems = new Set();
    refreshHealth();
    renderActiveRoute({ silent: true, changed: changed.has(undefined) ? null : changed });
  }, LIVE_REFRESH_DELAY_MS);
}

function connectSSE() {
  stopSSE();
  state.sse = api.connectEventStream({
    afterCursor: state.lastCursor,
    onStatus: (status) => {
      if (state.demoConfig && status === "unauthorized") return showDemoLanding();
      setSSEStatus(status);
      if (status === "unauthorized" && !state.loginPrompted) {
        state.loginPrompted = true;
        openLoginModal(t("shell.authForLive"));
      }
    },
    onEvent: (ev) => {
      if (ev?.cursor && Number.isFinite(ev.cursor)) {
        state.lastCursor = Math.max(state.lastCursor, ev.cursor);
      }
      scheduleRefresh(ev.data?.event?.dossier_id || undefined);
      if (hasUnresolvedActions()) import("./lib/actions.js").then((m) => m.witness()).catch(() => {});
    },
  });
}

// --- Session, Health & View Rendering ---

// Reload once for a build change, even if a stale shell comes back after the reload.
export function checkBuild(health, previous = state.build) {
  const next = health?.build;
  if (!next) return;
  state.build ||= next;
  if (!previous || previous === next || state.reloading) return;
  try {
    const change = `${previous}:${next}`;
    if (sessionStorage.getItem("teuet.buildReload") === change) return;
    sessionStorage.setItem("teuet.buildReload", change);
  } catch {
    // The page guard still applies when session storage is unavailable.
  }
  state.reloading = true;
  location.reload();
}

async function refreshHealth() {
  if (!state.loaded) return;
  // Health and attention (not on Work) run together, not one after the other: refreshAttention() fires its own
  // read right away and is awaited only after health's own result is in, so neither waits on the
  // other's round trip (W70 requirement 1).
  const attention = refreshAttention();
  try {
    state.health = await bootOnce("health", api.getHealth);
    if (state.demoConfig) {
      setSnapshotTime(state.health.as_of);
      renderViewerNotice();
    }
    checkBuild(state.health);
  } catch (err) {
    if (state.demoConfig && err?.status === 401) return showDemoLanding();
    state.health = null;
  }
  renderHealthBar();
  await attention;
}

// loadDemoConfig is fetched once at boot (SPEC §14.4): the endpoint always answers 200, with
// demo:true meaning the server is running `teuet serve --demo` (so the login modal offers
// anonymous entry instead of a token field) and demo:false (or a request failure) meaning
// login works as usual.
async function loadDemoConfig() {
  try {
    const cfg = await bootOnce("demo", api.getDemoConfig);
    state.demoConfig = cfg.demo ? cfg : null;
  } catch {
    state.demoConfig = null;
  }
}

async function startSession() {
  state.me = await bootOnce("me", api.getMe).catch(() => null);
  if (!state.me) {
    enablePortalFonts();
    return state.demoConfig ? showDemoLanding() : showSignInLanding();
  }
  renderAuthBar();
  state.loaded = true;
  const extensions = loadExtensions(state.me);
  if (location.hash.startsWith("#/ext/")) await extensions;
  // The session read captured this cursor before any view read starts. Resume here
  // so the stream covers concurrent changes without replaying the previous history.
  state.lastCursor = state.me.cursor ?? 0;
  connectSSE();
  // Health/attention and the active route's own module+data load race each other (W70
  // requirement 1), not one after the other: the view module decides for itself what data it
  // needs and primes it the instant it is imported (work.js does this for the board at its own
  // top level, the moment it is first evaluated -- before render() itself runs -- rather than
  // waiting on health/attention or the shell guessing from the route name alone that Work is what
  // needs a board at all). Board is never fired any earlier than this: a signed-out visitor must
  // see zero requests to a protected view (SPEC §9.2, K5), and work.js is only ever imported once
  // getMe() has already confirmed a session. A render cancelled mid-flight by refreshHealth() (a
  // demo session's health check coming back 401) is already handled by renderActiveRoute()'s own
  // renderSeq guard, the same one a live refresh or a second navigation relies on, so running the
  // two concurrently needs nothing new.
  await Promise.all([
    refreshHealth(),
    renderActiveRoute().then(() => {
      if (hasUnresolvedActions()) mountActions();
    }),
  ]);
  return state.loaded;
}

function hasUnresolvedActions() {
  try {
    const raw = sessionStorage.getItem("teuet.actions");
    if (!raw || raw === "{}") return false;
    return Object.values(JSON.parse(raw)).some((r) => r && r.state !== "draft");
  } catch {
    return false;
  }
}

// A signed-in human may act: show the intents whose result is unknown and check each once. Viewers get nothing.
function mountActions() {
  if (!isHuman(state.me)) return;
  Promise.all([import("./lib/action-sheet.js"), import("./lib/actions.js")]).then(([sheet, actions]) => {
    if (!state.loaded || !isHuman(state.me)) return;
    sheet.mountTray(buildContext(state.route || parseHash(window.location.hash)));
    return actions.resume();
  }).catch((err) => {
    if (!state.reloading) console.error(err);
  });
}

// Warm deferred modules once the page is idle so the first click does not wait on a cold network fetch.
let warmTimer = null;
const warmedViews = new Set();
let warmedShared = false;
function scheduleWarm() {
  if (!state.loaded) return;
  const view = state.route?.view;
  if (warmedShared && (!view || warmedViews.has(view))) return;
  if (warmTimer) clearTimeout(warmTimer);
  const run = () => {
    warmTimer = null;
    if (!state.loaded || document.hidden) return;
    const cur = state.route?.view;
    if (!warmedShared) {
      warmedShared = true;
      import("./lib/diff.js").catch(() => {});
      if (isHuman(state.me)) {
        import("./lib/action-sheet.js").then((sheet) => {
          if (state.loaded && isHuman(state.me)) sheet.mountTray(buildContext(state.route || parseHash(window.location.hash)));
        }).catch(() => {});
      }
    }
    if (cur && !warmedViews.has(cur)) {
      warmedViews.add(cur);
      if (cur === "work") {
        import("./lib/item-detail.js").catch(() => {});
        import("./lib/optimistic.js").catch(() => {});
      } else if (cur === "insights") {
        import("./views/evolution.js").catch(() => {});
      }
    }
  };
  warmTimer = setTimeout(() => {
    if (typeof requestIdleCallback === "function") requestIdleCallback(run, { timeout: 2000 });
    else run();
  }, 1500);
}

function buildContext(route, seq = state.renderSeq) {
  return {
    route,
    extensions: state.extensions,
    isCurrent: (root) => state.route?.view === route.view && (!root || root.isConnected || seq === state.renderSeq),
    me: state.me,
    gettingStarted: state.gettingStarted,
    health: state.health,
    isHuman: isHuman(state.me),
    navigate,
    refresh: () => {
      refreshHealth();
      return renderActiveRoute({ silent: true });
    },
    openEvidence,
    openArtifact,
    openModal,
    closeModal,
    openLogin: openLoginModal,
    toast,
    setFreshness,
    boardLines: (lines) => setAttention(ownerLines(lines)),
    setViewSurface: ({ commands = [], shortcuts = [] } = {}) => {
      viewCommands = commands;
      setViewShortcuts?.(shortcuts);
    },
  };
}

// Live (silent) re-renders swap in a fresh page; carry over what the user was doing.
const FOCUSABLE = "a[href],button,input,select,textarea,summary,[tabindex]";

function captureViewState(root) {
  const active = document.activeElement;
  const focusables = [...root.querySelectorAll(FOCUSABLE)];
  const focusIdx = active && root.contains(active) ? focusables.indexOf(active) : -1;
  return {
    x: window.scrollX,
    y: window.scrollY,
    rootTop: root.scrollTop,
    focusId: focusIdx >= 0 ? active.id : "",
    focusIdx,
    selection: focusIdx >= 0 && typeof active.selectionStart === "number" ? [active.selectionStart, active.selectionEnd] : null,
    details: [...root.querySelectorAll("details")].map((d) => d.open),
  };
}

function restoreViewState(root, s) {
  root.querySelectorAll("details").forEach((d, i) => {
    if (i < s.details.length) d.open = s.details[i];
  });
  const target = (s.focusId && root.querySelector(`#${CSS.escape(s.focusId)}`)) || root.querySelectorAll(FOCUSABLE)[s.focusIdx];
  if (s.focusIdx >= 0 && target) {
    target.focus({ preventScroll: true });
    if (s.selection) {
      try {
        target.setSelectionRange(...s.selection);
      } catch {
        /* input type without selection support */
      }
    }
  }
  root.scrollTop = s.rootTop;
  window.scrollTo(s.x, s.y);
}

const nextFrame = () => new Promise(frame);

// Per-route scroll restoration (3.7): each route (its path, not its query) remembers where the reader left it,
// so Back lands exactly where Forward left off. A route visited for the first time starts at the top.
const routeScroll = new Map();
const scrollKey = (hash) => String(hash || "").split("?")[0];

// swapPage puts the new page in place. Moving to another page cross-fades (motion.css sets the 120ms); the first paint,
// a live refresh, a reload of the same page and reduced motion swap plainly.
async function swapPage(page, fade) {
  const put = () => dom.viewRoot.replaceChildren(page);
  if (!fade || reduced() || typeof document.startViewTransition !== "function") return put();
  const vt = document.startViewTransition(put);
  vt.ready.catch(() => {}); // a resize can abort the fade; the swap itself still happens
  vt.finished.catch(() => {});
  await vt.updateCallbackDone;
}

async function refreshPanel(ctx, changed) {
  try {
    const [panel, board] = await Promise.all([import("./lib/item-detail.js"), api.boardView().fresh]);
    await panel.refreshItem(ctx, board, changed);
  } catch {
    /* keep what is shown; the next live update retries */
  }
}

async function renderActiveRoute({ silent = false, changed = null, navigation = false } = {}) {
  if (!state.loaded) return;
  const address = parseHash(window.location.hash);
  // An item can own the address while another page still owns the view.
  const overlay = address.view === "work" && address.params.id && document.body.dataset.itemOpen && state.route?.view !== "work";
  if (overlay && navigation) return;
  if (overlay) silent = true;
  const route = overlay ? state.route : address;
  if (silent && state.shown && state.shown !== route.view) return;
  const seq = ++state.renderSeq;
  enablePortalFonts();
  if (address.hash !== window.location.hash) history.replaceState(null, "", address.hash); // legacy hash: land on the new route, no reload
  // A route change (not a refresh of the one shown) remembers where the reader leaves it and restores where it
  // lands; a refresh of the same route leaves the scroll position exactly where the reader had it.
  const routeChanged = !silent && Boolean(state.route) && state.route.hash !== route.hash;
  if (routeChanged) routeScroll.set(scrollKey(state.route.hash), { x: window.scrollX, y: window.scrollY });
  state.route = route;
  updateNavActive(route.view);

  const load = VIEWS[route.view];
  const title = viewTitle(route.view);
  const shown = dom.viewRoot.firstElementChild;
  const inPlace = navigation && shown?.dataset.view === route.view && !shown.querySelector("[data-skeleton]");
  const ctx = buildContext(route, seq);
  const fade = !silent && state.shown && state.shown !== route.view;
  ctx.waitForData = !silent && Boolean(shown);

  try {
    const prepare = async () => {
      const mod = await load();
      if (seq !== state.renderSeq) return;
      if (inPlace && mod.followHash?.(shown, ctx)) return;
      if (silent && mod.update && shown?.dataset.view === route.view) {
        await nextFrame();
        // Work re-reads its own panel; over another page the shell does.
        if (seq === state.renderSeq) await Promise.all([mod.update(shown, ctx, changed), overlay && refreshPanel(ctx, changed)]);
        return;
      }
      const page = el("div", { class: "page", dataset: { view: route.view } });
      viewCommands = [];
      setViewShortcuts?.([]);
      await mod.render(page, ctx);
      // The feed starts its shared read during render. Join it on a cold visit.
      if (fade && page.querySelector('[data-view="activity-feed"]')) {
        const { stale, fresh } = cached("team", api.getTeam);
        if (!stale) await fresh.catch(() => {});
      }
      return page;
    };
    const staging = await whenSlow(prepare(), () => {
      if (seq !== state.renderSeq || silent || inPlace || shown?.dataset.view === route.view) return;
      const sk = skeleton("table");
      sk.dataset.skeleton = "page";
      dom.viewRoot.replaceChildren(sk);
    });
    if (!staging || seq !== state.renderSeq) return;
    const saved = silent ? captureViewState(dom.viewRoot) : null;
    await swapPage(staging, fade);
    state.shown = route.view;
    if (seq !== state.renderSeq) return;
    if (saved) restoreViewState(dom.viewRoot, saved);
    else if (routeChanged) {
      // An address that names a target places itself; a saved position would keep it off screen.
      const pos = route.view === "work" && route.params.id ? null : routeScroll.get(scrollKey(route.hash));
      window.scrollTo(pos?.x ?? 0, pos?.y ?? 0);
    }
    if (!silent && route.view === "now") {
      const ask = staging.querySelector("[data-ask-target]");
      ask?.focus({ preventScroll: true });
      ask?.scrollIntoView({ block: "center" });
    }
    if (!silent) scheduleWarm();
  } catch (err) {
    if (seq !== state.renderSeq) return;
    enablePortalFonts();
    dom.viewRoot.textContent = "";
    if (err?.status === 401) {
      if (state.demoConfig) return showDemoLanding();
      dom.viewRoot.appendChild(
        el(
          "div",
          { class: "error-state stack" },
          el("strong", {}, t("shell.authRequired")),
          el("span", { class: "small" }, err.message || t("shell.authRequiredDetail")),
          el("div", {}, el("button", { type: "button", class: "btn btn-primary", onclick: () => openLoginModal() }, t("common.signIn"))),
        ),
      );
      if (!state.loginPrompted) {
        state.loginPrompted = true;
        openLoginModal(t("shell.authRequiredByAPI"));
      }
      return;
    }

    dom.viewRoot.appendChild(
      renderErrorState(t("shell.renderFailed", { view: title }), () => renderActiveRoute(), {
        detail: err?.message || String(err),
      }),
    );
  }
}

// applyLanguage localizes the static chrome (data-i18n*) and every dynamic shell element.
function applyLanguage() {
  document.documentElement.lang = getLang();
  for (const node of document.querySelectorAll("[data-i18n]")) node.textContent = t(node.dataset.i18n);
  for (const node of document.querySelectorAll("[data-i18n-title]")) node.title = t(node.dataset.i18nTitle);
  for (const node of document.querySelectorAll("[data-i18n-aria-label]")) {
    node.setAttribute("aria-label", t(node.dataset.i18nAriaLabel));
    if (node.matches("[data-reason-input]")) node.placeholder = node.getAttribute("aria-label");
  }
  renderSSEStatus();
  if (state.loaded) renderHealthBar();
  else if (dom.viewRoot?.firstElementChild?.id === "signed-out-page") renderSignedOutPage();
  else return;
  renderAuthBar();
}

// The public /join page (SPEC §14: one invite link, no sign-in) never fetches health, auth,
// or views: it only reads the invite token from location.hash, which stays client-side (K5).
async function startJoinPage() {
  document.querySelector(".topbar")?.remove();
  dom.healthBanner?.remove();
  document.getElementById("action-tray")?.remove();
  const mod = await import("./views/join.js");
  const paint = async () => {
    document.documentElement.lang = getLang();
    document.title = `${t("join.title")} - teuet`;
    await mod.render(dom.viewRoot, {
      token: window.location.hash.slice(1),
    });
  };
  onLangChange(paint);
  await paint();
}

export async function start() {
  if (state.started) return;
  state.started = true;
  bindDOM();
  enablePortalFonts();
  watchPageVisibility();
  if (window.location.pathname === "/join") {
    enablePortalFonts();
    return startJoinPage();
  }

  applyLanguage();
  const searchKbd = dom.btnSearch?.querySelector("kbd");
  if (searchKbd) searchKbd.textContent = paletteKey();
  onLangChange(() => {
    applyLanguage();
    renderActiveRoute();
  });
  document.getElementById("btn-start")?.addEventListener("click", () => {
    state.gettingStarted++;
    navigate("#/work");
    window.scrollTo(0, 0);
  });
  dom.btnLang?.addEventListener("click", () => setLang(getLang() === "en" ? "zh" : "en"));
  dom.btnTheme?.addEventListener("click", () => keys.announce(toggleTheme()));
  dom.btnRefresh?.addEventListener("click", () => {
    refreshHealth();
    const route = parseHash(window.location.hash);
    // An extension has no live update, so the button draws it again.
    const same = route.view !== "ext" && (state.route?.hash === route.hash || (route.view === "work" && dom.viewRoot.firstElementChild?.dataset.view === "work"));
    renderActiveRoute({ silent: same });
  });
  bindMenu(dom.accountMenu);
  dom.drawerClose?.addEventListener("click", closeDrawer);

  const palette = createPalette({
    views: Object.keys(VIEWS).filter((view) => view !== "ext"),
    go: navigate,
    selected: () => keys.selected(),
    announce: (msg) => keys.announce(msg),
    viewCommands: () => [...viewCommands, ...state.extensions.map((name) => ({
      id: `ext:${name}`, label: name, hint: t("shell.view.ext"), run: () => navigate(extensionHash(name)),
    }))],
  });
  const keys = createKeys({ viewRoot: dom.viewRoot, go: navigate, palette, blocked: hasOpenLayer });
  setViewShortcuts = keys.setViewShortcuts;
  state.announce = keys.announce;
  dom.btnSearch?.addEventListener("click", () => (palette.isOpen() ? palette.close() : palette.open()));
  window.addEventListener("keydown", (ev) => {
    if (keys.onKeydown(ev) || ev.key !== "Escape") return;
    keys.collapse();
  });

  window.addEventListener("hashchange", () => {
    renderActiveRoute({ navigation: true });
  });

  // Demo config and the auth check race the network together instead of chaining through it (W70
  // requirement 1): fired here, before anything is awaited, so loadDemoConfig()/startSession() take
  // their first read from here (bootOnce) rather than opening a second request for the same thing.
  // Health, attention and the board join the race too, but only once startSession() has itself
  // confirmed there is a session (inside startSession/refreshHealth) -- a signed-out visitor must
  // see zero requests to those protected views (SPEC §9.2, K5), so they cannot fire this early.
  boot = { demo: api.getDemoConfig(), me: api.getMe() };
  for (const p of Object.values(boot)) p.catch(() => {});

  await loadDemoConfig();
  await startSession();
}
