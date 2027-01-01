// Reusable white-box DOM builders (SPEC §14.2: K7 unavailable badges, measured/estimated pills, evidence drill-down).

import { fmtTime, shortID, shortHash, fmtNum, fmtUSD } from "./format.js";
import { elapsedText } from "./time.js";
import { t, hasMessage, translateReason, reasonParts } from "./i18n.js";
import { meter as animateMeter, reveal } from "./motion.js";

// humanToken turns a ledger code into its plain phrase. A JSON-coded reason ({"code":...,
// ...params}, K7) is decoded and its code+params looked up and filled in first (SPEC §1.3 K7:
// L0 gives a stable code instead of English prose, so zh translates it instead of showing it
// raw). Unmapped snake_case tokens are spaced out, never shown raw; anything else is free text
// and passes through.
export function humanToken(prefix, token) {
  const raw = token === undefined || token === null ? "" : String(token);
  if (raw.startsWith("{")) {
    try {
      const { code, ...params } = JSON.parse(raw);
      if (code && hasMessage(`${prefix}.${code}`)) return t(`${prefix}.${code}`, params);
    } catch {
      // Not a reason-code payload; fall through to plain-token handling below.
    }
  }
  if (prefix === "reason") return translateReason(raw);
  if (prefix === "ask.option") return hasMessage(`ask.option.${raw}`) ? t(`ask.option.${raw}`) : raw;
  if (hasMessage(`${prefix}.${raw}`)) return t(`${prefix}.${raw}`);
  return /^[a-z0-9]+(_[a-z0-9]+)+$/.test(raw) ? raw.replace(/_/g, " ") : raw;
}

export const waitOnLabel = (on) => humanToken("wait.on", on || "none");

// Mirrors dispatch.VendorWaitPrefix; the author's vendor follows it.
const VENDOR_WAIT_PREFIX = "waiting for a reviewer of another vendor than ";

export function mergeWaitText(title) {
  return title ? t("wait.mergeBusy.item", { title }) : t("wait.mergeBusy");
}

export function mergeWaitDetail(w) {
  return w?.detail?.token?.startsWith("merge_busy:") ? mergeWaitText(w.waits_for?.[0]?.title || w.detail.ref) : "";
}

// Plain sentence for a kernel-derived wait; ask kinds, dependency states, and reason codes are translated.
export function waitDetailText(w) {
  const mergeWait = mergeWaitDetail(w);
  if (mergeWait) return mergeWait;
  const { token, held_predicate: held } = w.detail;
  if (held) return t("wait.waitingFor", { what: held });
  if (token?.startsWith("limit:")) {
    const [, scope, max] = token.split(":");
    return t("wait.limit", { scope, max, by: w.detail.ref });
  }
  const key = w.waiting_on === "human" || w.waiting_on === "deps" ? w.waiting_on : w.waiting_on === "none" ? "review" : "reason";
  if (key === "reason" && token?.startsWith(VENDOR_WAIT_PREFIX)) return t("wait.otherVendor", { vendor: token.slice(VENDOR_WAIT_PREFIX.length) });
  const word = key === "human" ? humanToken("status", token) : humanToken("reason", token);
  return key === "reason" && !token ? t("wait.waitingFor", { what: waitOnLabel(w.waiting_on) }) : t(`wait.detail.${key}`, { token: word });
}

export function trayLabel(rec) {
  return t("action.tray.item", { label: rec.label || rec.key, time: fmtTime(rec.attemptAt) });
}

// Only the named member gets second-person wording.
export function waitingLabel(who, me, personalKey) {
  if (!who) return t("board.st.waiting_human");
  return who === me ? t(personalKey) : t("wait.waitingFor", { what: who });
}

export function visibleItemAsks(view) {
  const held = view.wait?.waiting_on === "human" && view.wait?.detail?.ref;
  return (view.asks || []).filter((ask) => ask.state === "open" || ask.state === "timed_out" && ask.id === held);
}

export function askRoutingText(ask) {
  if (ask.supervisor_since) {
    return t("inbox.supervisorSince", { time: fmtTime(ask.supervisor_since) });
  }
  const key = {
    "No supervisor is assigned.": "inbox.noSupervisor",
    "The supervisor is absent.": "inbox.supervisorAbsent",
    "The question has been open for four hours.": "inbox.supervisorExpired",
  }[ask.owner_reason];
  return typeof key === "string" ? t(key) : ask.owner_reason;
}

const STATUS_TONES = {
  // Dossier / run / verdict states
  open: "l0",
  running: "ok",
  active: "ok",
  delivered: "rsi",
  confirmed: "ok",
  succeeded: "ok",
  passed: "ok",
  approved: "ok",
  approve: "ok",
  promoted: "ok",
  healthy: "ok",
  closed: "ok",
  clean: "ok",
  pass: "ok",
  applied: "ok",

  parked: "warn",
  waiting: "warn",
  awaiting_approval: "warn",
  draft: "muted",
  inconclusive: "warn",
  modify: "warn",
  redacted: "warn",
  acknowledged: "l0",
  acted: "ok",
  P1: "warn",
  FYI: "muted",

  cancelled: "muted",
  expired: "muted",
  dismissed: "muted",
  withdrawn: "muted",
  stopped: "muted",
  rejected: "danger",
  reject: "danger",
  failed: "danger",
  fail: "danger",
  blocked: "danger",
  unhealthy: "danger",
  lease_lost: "danger",
  outcome_unknown: "danger",
  contested: "danger",
  dissent: "warn",
  P0: "danger",

  // Provenance
  human: "dark",
  "human-relayed": "relayed",
  "l3-delegated": "relayed",
  l3: "relayed",
  agent: "l0",
  kernel: "l0",
};

// renderHandle prints a handle (an Objective, Key Result or item code) the one way every view draws one -- the side rail, the goal
// strip, Activity and search alike -- so a leading Objective "O" never shares its look with a mono face's
// digit 0 (SPEC review: "O3" read as "03" at the 1280/390 review). The "O" alone switches to the page's own
// sans font, a shape digit 0 never takes; everything after it, including every other handle this doesn't
// match, stays exactly as before.
export function handleChildren(handle) {
  const s = handle === undefined || handle === null ? "" : String(handle);
  if (!/^O\d/.test(s)) return [s];
  return [el("span", { class: "handle-o" }, "O"), s.slice(1)];
}

export function renderHandle(handle, extraClass = "") {
  const cls = extraClass ? `mono ${extraClass}` : "mono";
  return el("span", { class: cls }, ...handleChildren(handle));
}

export function copyButton(text, className = "") {
  const btn = el("button", {
    type: "button", class: `btn btn-ghost btn-sm ${className}`,
    onclick: async () => {
      try {
        await navigator.clipboard.writeText(text);
        btn.textContent = t("common.copied");
      } catch {
        btn.classList.add("copy-failed");
        btn.textContent = t("common.copyFailed");
      } finally {
        setTimeout(() => {
          btn.classList.remove("copy-failed");
          btn.textContent = t("common.copy");
        }, 1600);
      }
    },
  }, t("common.copy"));
  return btn;
}

export function copyBlock(text) {
  return el("div", { class: "code-block-wrap" },
    el("pre", { class: "code-block mono", dataset: { joinCmd: "" } }, text),
    copyButton(text, "code-block-copy"));
}

export function el(tag, attrs = {}, ...children) {
  const node = document.createElement(tag);
  if (attrs && typeof attrs === "object") {
    for (const [key, val] of Object.entries(attrs)) {
      if (val === undefined || val === null || val === false) continue;
      if (key === "class" || key === "className") {
        node.className = String(val);
      } else if (key === "dataset" && typeof val === "object") {
        for (const [dk, dv] of Object.entries(val)) {
          if (dv !== undefined && dv !== null) node.dataset[dk] = String(dv);
        }
      } else if (key === "style" && typeof val === "object") {
        // CSSOM property assignment stays compliant with CSP style-src 'self'.
        Object.assign(node.style, val);
      } else if (key === "on" && typeof val === "object") {
        for (const [ev, fn] of Object.entries(val)) {
          if (typeof fn === "function") node.addEventListener(ev, fn);
        }
      } else if (key.startsWith("on") && typeof val === "function") {
        node.addEventListener(key.slice(2).toLowerCase(), val);
      } else if (key === "textContent" || key === "value" || key === "checked" || key === "disabled" || key === "selected") {
        node[key] = val;
      } else if (val === true) {
        node.setAttribute(key, "");
      } else {
        node.setAttribute(key, String(val));
      }
    }
  }

  const append = (item) => {
    if (item === undefined || item === null || item === false) return;
    if (Array.isArray(item)) {
      for (const sub of item) append(sub);
    } else if (item instanceof Node) {
      node.appendChild(item);
    } else {
      node.appendChild(document.createTextNode(String(item)));
    }
  };
  for (const child of children) append(child);
  return node;
}

export function navigate(ctx, hash) {
  if (typeof ctx?.navigate === "function") ctx.navigate(hash);
  else window.location.hash = hash;
}

// cls: "link mono" for a handle or id; "link" when the label is prose (a goal summary).
export function dossierLink(ctx, id, label, cls = "link mono") {
  const href = `#/dossier/${encodeURIComponent(id)}`;
  const a = el("a", { class: cls, href }, label || shortID(id));
  a.addEventListener("click", (e) => {
    if (typeof ctx?.navigate === "function") {
      e.preventDefault();
      navigate(ctx, href);
    }
  });
  return a;
}

// A reason that lists runs states their number; the raw list stays in `full`.
const RUN_LIST = /^run cost is unavailable for (.+,.+)$/s;
const TOKEN_BREAKDOWN_RUN = /^token breakdown is unavailable for .+ \(run [^)]+\)$/;
const MISSING_MODEL_RUN = /^run \S+ did not record a model$/;
export function reasonText(reason) {
  const raw = String(reason);
  const m = RUN_LIST.exec(raw);
  if (m) return { text: t("common.runCostRuns", { n: m[1].split(/,\s*/).length }), full: reason };
  if (!raw.includes("; ")) return { text: humanToken("reason", raw) };
  const other = [];
  let breakdown = 0, noModel = 0, lastBreakdown = "", lastNoModel = "";
  for (const p of raw.split("; ")) {
    if (TOKEN_BREAKDOWN_RUN.test(p)) { breakdown++; lastBreakdown = p; }
    else if (MISSING_MODEL_RUN.test(p)) { noModel++; lastNoModel = p; }
    else other.push(humanToken("reason", p));
  }
  if (breakdown > 1 || noModel > 1) {
    if (breakdown > 1) other.push(t("common.tokenBreakdownRuns", { n: breakdown }));
    else if (breakdown === 1) other.push(humanToken("reason", lastBreakdown));
    if (noModel > 1) other.push(t("common.missingModelRuns", { n: noModel }));
    else if (noModel === 1) other.push(humanToken("reason", lastNoModel));
    return { text: other.join("; "), full: reason };
  }
  return { text: humanToken("reason", raw) };
}

// One shared renderer for cost/reason notes: translates each clause via translateReason, shows the
// first two inline, and puts any remaining clauses behind a <details> fold animated with reveal().
export function renderReasonNote(note) {
  const parts = reasonParts(note).map((p) => translateReason(p));
  if (parts.length === 0) return null;
  const sep = t("common.listSep");
  if (parts.length <= 2) return el("span", { class: "muted small" }, parts.join(sep));
  const head = parts.slice(0, 2).join(sep);
  const rest = parts.slice(2);
  const sum = el("summary", { class: "reason-more-toggle" }, t("common.moreNotes", { n: rest.length }));
  const det = el("details", { class: "reason-more" }, sum, el("span", { class: "reason-more-rest" }, rest.join(sep)));
  sum.addEventListener("click", (e) => { e.preventDefault(); reveal(det, undefined, { large: true }); });
  return el("span", { class: "muted small" }, head, " ", det);
}

// One line of prose: the first sentence, hard-truncated with an ellipsis.
export function oneLine(text, max = 110) {
  const flat = String(text || "").replace(/\s+/g, " ").trim();
  const first = flat.match(/^.+?[.!?。！？](?=\s|$)/)?.[0] || flat;
  return first.length > max ? `${first.slice(0, max - 1).trimEnd()}…` : first;
}

// renderInlineCode turns `backtick` spans in worker-authored prose (Changed/Decision/Risk closeout
// text, attempt approach text) into <code> elements; everything else is plain, escaped text — no
// other markdown, no HTML injection, since each piece is a DOM text node or an el("code", ...).
export function renderInlineCode(text) {
  const raw = String(text || "");
  const nodes = [];
  const re = /`([^`]+)`/g;
  let last = 0;
  let m;
  while ((m = re.exec(raw)) !== null) {
    if (m.index > last) nodes.push(document.createTextNode(raw.slice(last, m.index)));
    nodes.push(el("code", { class: "ip-inline-code mono" }, m[1]));
    last = re.lastIndex;
  }
  if (last < raw.length) nodes.push(document.createTextNode(raw.slice(last)));
  return nodes;
}

export function renderUnavailable(reason, freshness) {
  const { text, full } = reason ? reasonText(reason) : { text: t("common.missingMeasurement") };
  const attrs = { class: "reading-unavail", dataset: { unavailable: "true" } };
  if (full) attrs.title = full;
  if (freshness) attrs.title = t("common.freshness", { time: fmtTime(freshness) });
  return el(
    "span",
    attrs,
    el("span", { class: "reading-unavail-tag" }, t("common.unavailable")),
    " — ", // a real text node: CSS gap alone leaves no space in .textContent/.innerText between tag and reason
    el("span", { class: "reading-unavail-reason" }, text),
  );
}

// One pill for the three K7 readings: measured, estimated (with any note on the estimate in the tooltip),
// or unavailable (with its reason as the tooltip).
export function renderBasisPill(basis, reason) {
  if (!basis) return null;
  const norm = String(basis).toLowerCase();
  if (norm === "estimated") {
    return el("span", { class: "pill pill-estimated", dataset: { basis: "estimated", status: "estimated" }, title: reason ? `${t("common.estimatedTitle")}: ${humanToken("reason", reason)}` : t("common.estimatedTitle") }, t("common.estimatedShort"));
  }
  if (norm === "measured") {
    return el("span", { class: "pill pill-measured", dataset: { basis: "measured", status: "measured" }, title: t("common.measuredTitle") }, t("common.measuredShort"));
  }
  if (norm === "unavailable") {
    return el("span", { class: "pill pill-unavail", dataset: { basis: "unavailable", status: "unavailable" }, title: reason ? humanToken("reason", reason) : undefined }, t("common.unavailable"));
  }
  return el("span", { class: "pill pill-muted", dataset: { basis: norm, status: norm } }, norm);
}

export function renderStalePill() {
  return el("span", { class: "pill pill-stale", dataset: { stale: "true", status: "stale" }, title: t("common.staleTitle") }, t("common.staleShort"));
}

export const isPartialCoverage = (c) => c.counted > 0 && c.counted < c.of;

// How complete a partial figure is, as L0 counted it; a complete figure carries no coverage.
export function renderCoverage(c) {
  if (!c) return null;
  const key = c.of === 1 && c.estimated === 1 ? "common.coverageRun" : c.estimated ? "common.coverageEstimated" : "common.coverage";
  const partial = isPartialCoverage(c);
  return el("span", { class: "reading-coverage muted small", dataset: { coverage: "partial", partial: partial ? "true" : undefined } },
    partial ? [el("span", { class: "pill pill-muted" }, t("efficiency.partial")), " "] : null,
    t(key, c));
}

export function renderReading(reading, formatter, opts = {}) {
  if (!reading || reading.value === undefined || reading.value === null) {
    return renderUnavailable(
      reading?.unavailable || opts.fallbackReason || t("common.dataUnavailable"),
      reading?.freshness,
    );
  }
  const formatted = typeof formatter === "function" ? formatter(reading.value) : String(reading.value);
  const basis = reading.basis ? String(reading.basis).toLowerCase() : "";
  const stale = Boolean(reading.stale);
  const cls = `reading ${stale ? "reading-stale" : basis === "estimated" ? "reading-estimated" : "reading-measured"}`;
  const attrs = { class: cls, dataset: { basis: basis || "measured", stale } };
  if (reading.freshness) attrs.title = t(stale ? "common.freshnessStale" : "common.freshness", { time: fmtTime(reading.freshness) });

  const showPill = basis === "estimated" || (basis === "measured" && opts.showBasis !== false);
  return el(
    "span",
    attrs,
    el("span", { class: "reading-val tabular" }, formatted),
    stale ? renderStalePill() : showPill ? renderBasisPill(basis, reading.note) : null,
    renderCoverage(reading.coverage),
  );
}

export function renderStatusPill(status, tone, title) {
  const label = status === undefined || status === null || status === "" ? "unknown" : String(status);
  const resolved = tone || STATUS_TONES[label] || STATUS_TONES[label.toLowerCase()] || "muted";
  return el("span", { class: `pill pill-${resolved}`, dataset: { status: label }, title }, humanToken("status", label));
}

// A pill whose text is an already-localized phrase (not a ledger status
// token): the tone is its data-status, so it still draws the state dot.
export function renderTonePill(label, tone, title) {
  return el("span", { class: `pill pill-${tone}`, dataset: { status: tone }, title }, label);
}

// evidenceLabel names what an evidence count is made of -- ledger events, and artifacts too when
// there are any -- instead of a bare "evidence (n)" with no definition of what n counts (SPEC
// §4.3): two such counts on different pages (a metric's own window-scoped events, a whole page's
// unscoped ones) can differ by an order of magnitude for reasons that have nothing to do with
// which is "right"; naming the unit, computed once here from the counts L0 already reports, is
// what lets a reader compare them at all.
export function evidenceLabel(eventCount, artifactCount) {
  return artifactCount > 0
    ? t("insights.evidenceEventsArtifacts", { events: eventCount, artifacts: artifactCount })
    : t("insights.evidenceEvents", { n: eventCount });
}

// A first-screen view's Evidence is a count and digest, never the id list (live-budget
// requirement 1): eventCount/artifactCount (event_count/artifact_count on the wire) are the true
// sizes once EventIDs/ArtifactHashes are summarized away. When opts.scope names the view or
// metric this evidence came from, a click that finds no ids already in hand asks for them
// on demand (Queries.ViewEvidence via GET /api/v1/views/evidence) instead of showing nothing.
export function renderEvidenceButton(evidence, ctx, opts = {}) {
  const events = evidence?.event_ids ?? evidence?.EventIDs;
  const artifacts = evidence?.artifact_hashes ?? evidence?.ArtifactHashes;
  const eventIDs = Array.isArray(events) ? events : [];
  const artifactHashes = Array.isArray(artifacts) ? artifacts : [];
  const eventCount = evidence?.event_count ?? evidence?.EventCount ?? eventIDs.length;
  const artifactCount = evidence?.artifact_count ?? evidence?.ArtifactCount ?? artifactHashes.length;
  const total = eventCount + artifactCount;
  const label = opts.label || (total > 0 ? t("common.evidenceN", { n: total }) : t("common.evidence"));
  return el(
    "button",
    {
      type: "button",
      class: "btn btn-evidence",
      dataset: { evidenceCount: total },
      onclick: (ev) => {
        ev.stopPropagation();
        ctx?.openEvidence?.({
          title: opts.title || t("common.evidenceTitle"),
          eventIDs,
          artifactHashes,
          eventCount,
          artifactCount,
          scope: opts.scope,
          window: opts.window,
          dossierID: opts.dossierID,
        });
      },
    },
    label,
  );
}

// The one page title of a view: h1, a quiet subtitle, and optional right-hand actions (a Node or an array).
export function renderPageHeader(title, subtitle, actions) {
  return el(
    "header",
    { class: "page-header" },
    el("div", { class: "page-header-main" }, el("h1", { class: "page-title" }, title), subtitle ? el("p", { class: "page-sub" }, subtitle) : null),
    actions ? el("div", { class: "section-actions" }, actions) : null,
  );
}

// A secondary chip: a composite key:value label (tier:2, waiting:human). State goes through renderStatusPill instead.
export function renderChip(text, title) {
  return el("span", { class: "chip", title }, text);
}

// A subsection heading: the one h3 pattern below a section title.
export function renderSubheading(text) {
  return el("h3", { class: "subsection-title" }, text);
}

export function renderSectionHeader(title, opts = {}) {
  const cfg = typeof opts === "string" ? { subtitle: opts } : (opts || {});
  const left = el(
    "div",
    { class: "section-head-left" },
    el("h2", { class: "section-title" }, title),
    cfg.count !== undefined && cfg.count !== null
      ? el("span", { class: "count tabular" }, String(cfg.count))
      : null,
    cfg.badge || null,
    cfg.subtitle ? el("span", { class: "section-sub" }, cfg.subtitle) : null,
  );
  const rightItems = [];
  if (cfg.evidence && cfg.ctx) {
    rightItems.push(renderEvidenceButton(cfg.evidence, cfg.ctx, { title: t("common.evidenceOf", { title }), dossierID: cfg.dossierID }));
  }
  if (Array.isArray(cfg.actions)) {
    rightItems.push(...cfg.actions);
  } else if (cfg.actions instanceof Node) {
    rightItems.push(cfg.actions);
  }
  return el(
    "div",
    { class: "section-head" },
    left,
    rightItems.length > 0 ? el("div", { class: "section-actions" }, rightItems) : null,
  );
}

// A bare progress track filled to fraction (0..1), clamped.
export function renderBar(fraction, tone = "l0") {
  const raw = Number(fraction);
  const pct = Number.isFinite(raw) ? Math.max(0, Math.min(100, raw * 100)) : 0;
  return el("span", { class: "bar" }, el("i", { class: `bar-fill bar-${tone}`, style: { width: `${pct.toFixed(1)}%` } }));
}

export function renderBarRow(label, fractionOrReading, valueText, tone = "l0") {
  const isReading = fractionOrReading && typeof fractionOrReading === "object" &&
    ("value" in fractionOrReading || "unavailable" in fractionOrReading);

  if (isReading && (fractionOrReading.value === undefined || fractionOrReading.value === null)) {
    return el(
      "div",
      { class: "barrow" },
      el("span", { class: "barrow-label" }, label),
      renderUnavailable(fractionOrReading.unavailable || t("common.unavailableReason"), fractionOrReading.freshness),
      el("span", { class: "barrow-val" }),
    );
  }

  const raw = isReading ? Number(fractionOrReading.value) : Number(fractionOrReading);
  const pct = Number.isFinite(raw) ? Math.max(0, Math.min(100, raw * 100)) : 0;
  const basisPill = isReading && fractionOrReading.basis === "estimated"
    ? renderBasisPill("estimated", fractionOrReading.note)
    : null;

  return el(
    "div",
    { class: "barrow" },
    el("span", { class: "barrow-label" }, label),
    renderBar(pct / 100, tone),
    el("span", { class: "barrow-val tabular" }, valueText ?? `${pct.toFixed(0)}%`, basisPill),
  );
}

export function renderEmptyState(title, detail) {
  return el(
    "div",
    { class: "empty-state" },
    el("div", { class: "empty-state-title" }, title),
    detail ? el("div", { class: "small muted" }, detail) : null,
  );
}

const TOAST_TONES = new Set(["info", "ok", "warn", "danger"]);

export function toastTone(tone = "info") {
  if (!TOAST_TONES.has(tone)) throw new RangeError(`unknown toast tone: ${tone}`);
  return tone;
}

export function renderErrorState(message, onRetry, opts = {}) {
  const cls = opts.class ? `error-state ${opts.class}` : "error-state";
  const attrs = { class: cls, role: "alert", ...(opts.dataset ? { dataset: opts.dataset } : null) };
  return el(
    "div",
    attrs,
    opts.detail
      ? el("strong", { class: "error-state-msg" }, message)
      : el("span", { class: "error-state-msg" }, message),
    opts.detail ? el("span", { class: "small mono" }, opts.detail) : null,
    onRetry ? el("button", { type: "button", class: "btn btn-sm", "data-action": "retry", onclick: onRetry }, t("common.retry")) : null,
  );
}

// renderAwaitingHuman marks an item that waits on a human decision. The portal is read-only:
// the decision is made through the L3 channel (CLI/API with L3 credentials), so no control is shown.
export function renderAwaitingHuman() {
  return renderStatusPill(t("common.awaitingHuman"), "warn");
}

// A readout: label over a tabular lining value. A Node value (e.g. renderUnavailable) passes through; plain values are text,
// so live sync can flash a changed number. tone colors the rail by kernel meaning.
export function renderKpi(label, value, opts = {}) {
  return el(
    "div",
    { class: `kpi-block${opts.tone ? ` tone-${opts.tone}` : ""}`, dataset: { key: opts.key } },
    el("span", { class: "kpi-label" }, label),
    el("span", { class: "kpi-value num" }, value),
    opts.hint ? el("span", { class: "kpi-hint" }, opts.hint) : null,
  );
}

// A quiet inline run of facts: [{ label, value }]; falsy value parts are skipped. Text is already translated.
export function renderFactStrip(facts) {
  return el(
    "dl",
    { class: "fact-strip" },
    facts.filter((f) => f && f.value !== undefined && f.value !== null && f.value !== "")
      .map((f) => el("div", { class: "fact" }, el("dt", {}, f.label), el("dd", { class: "num" }, f.value))),
  );
}

// A mono record docked under a row: keys tertiary, values primary. Objects print as compact JSON; a Node value passes through.
export function renderEvidenceInset(record, title) {
  const show = (v) => (v instanceof Node ? v : v !== null && typeof v === "object" ? JSON.stringify(v) : String(v ?? ""));
  return el(
    "section",
    { class: "evidence-inset" },
    title ? el("div", { class: "evidence-inset-title" }, title) : null,
    el("dl", { class: "mono" }, Object.entries(record || {}).map(([k, v]) => el("div", {}, el("dt", {}, humanToken("field", k)), el("dd", {}, show(v))))),
  );
}

// workRow: [state-rail] handle · status pill · one-line summary, a dim meta line, and an in-place expand.
// Clicking the head toggles `open` on the row (grid 0fr->1fr), never rebuilds it: the open attribute and aria-expanded
// are the only expand state and live sync leaves both alone, so a row stays open across live updates. No modal.
// opts: { key, handle, status, tone, summary, meta, detail (Node|Node[]), open }
export function renderWorkRow(opts) {
  const tone = opts.tone || STATUS_TONES[opts.status] || "muted";
  const expandable = opts.detail !== undefined && opts.detail !== null;
  const toggle = (e) => {
    const row = e.currentTarget.closest(".work-row");
    const open = !row.hasAttribute("open");
    row.toggleAttribute("open", open);
    e.currentTarget.setAttribute("aria-expanded", String(open));
  };
  const head = el(
    "div",
    {
      class: "work-row-head",
      role: expandable ? "button" : undefined,
      tabindex: expandable ? "0" : undefined,
      "aria-expanded": expandable ? String(Boolean(opts.open)) : undefined,
      onclick: expandable ? toggle : undefined,
      onkeydown: expandable ? (e) => { if (e.target === e.currentTarget && (e.key === "Enter" || e.key === " ")) { e.preventDefault(); toggle(e); } } : undefined,
    },
    el("span", { class: "state-rail", "aria-hidden": "true" }),
    el(
      "div",
      { class: "work-row-main" },
      el("div", { class: "work-row-line" }, opts.handle ? el("span", { class: "handle mono" }, opts.handle) : null, opts.status ? renderStatusPill(opts.status, opts.tone) : null, el("span", { class: "work-row-summary" }, opts.summary)),
      opts.meta ? el("div", { class: "meta-line" }, opts.meta) : null,
    ),
  );
  return el(
    "div",
    { class: `work-row tone-${tone}${expandable ? " is-expandable" : ""}`, dataset: { key: opts.key }, open: opts.open && expandable },
    head,
    expandable ? el("div", { class: "work-row-expand" }, el("div", { class: "work-row-inset" }, opts.detail)) : null,
  );
}

// ---- The containment rule (SPEC 2.1): shared across Work, Detail and Fleet so the three levels never drift. -------------

// block({ rail, band, body }): the band + rail + rows container of a Key Result. rail is a KR state token
// ("ok" | "ok-quiet" | "l0" | "idle" | "none") or { state, dashed } for the no-work hollow outline (2.4).
export function block({ rail, band, body } = {}) {
  const state = rail && typeof rail === "object" ? rail.state : rail;
  const dashed = Boolean(rail && typeof rail === "object" && rail.dashed);
  return el(
    "div",
    { class: "blk", dataset: { rail: state || "none", dashed: dashed || undefined } },
    el("span", { class: "blk-rail", "aria-hidden": "true" }),
    el("div", { class: "blk-band" }, band),
    el("div", { class: "blk-rows" }, body),
  );
}

// patchMeter brings container (a persistent ".meter" element a caller holds onto, e.g. across a KR's
// lifetime) to segments: a surviving segment keeps its button and only touches attributes that actually
// changed (a no-op when nothing did), so a paint that finds a KR's bar unchanged (the common case on a 30 s
// idle refresh, or an untouched Objective during a chunked first load) never tears down and rebuilds its
// buttons. segments = [{ state, landed, scope, title, onClick }], state one of achieved | landed_open |
// in_progress | no_work | paused. Fill length is landed/scope except achieved and landed_open, which always
// draw full length; a KR with no work yet draws an empty dashed outline instead of a fill.
export function patchMeter(container, segments, fx = null) {
  const segs = segments || [];
  while (container.children.length > segs.length) container.lastElementChild.remove();
  segs.forEach((s, i) => {
    let btn = container.children[i];
    const created = !btn;
    if (!btn) container.append((btn = el("button", { type: "button", class: "meter-seg" }, el("span", { class: "meter-fill" }))));
    const scope = Number(s.scope) || 0;
    const landedFrac = scope > 0 ? Math.max(0, Math.min(1, (Number(s.landed) || 0) / scope)) : 0;
    const state = s.state || "no_work";
    const fill = state === "achieved" || state === "landed_open" ? 1 : state === "in_progress" ? landedFrac : 0;
    const sig = `${state}:${fill}:${s.title}`;
    btn.onclick = s.onClick; // cheap to rebind every time; never worth comparing a closure
    if (btn.dataset.sig === sig) return;
    const prevRaw = btn.style.getPropertyValue("--fill");
    const prev = created || prevRaw === "" ? fill : Number(prevRaw);
    btn.dataset.sig = sig;
    btn.dataset.state = state;
    if (state === "no_work") btn.dataset.dashed = "true";
    else delete btn.dataset.dashed;
    btn.title = s.title;
    btn.style.setProperty("--fill", String(fill)); // a custom property: style-object assignment is a silent no-op
    if (!created && fx?.on && Number.isFinite(prev) && Math.abs(prev - fill) > 0.001) {
      animateMeter(btn.querySelector(".meter-fill"), prev, fill, fx);
    }
  });
}

// meter(segments): the Objective's segmented KR bar (2.3), built fresh. Callers that repaint the same bar in
// place (the Work tree's Objective block and rail entry) should hold the container and call patchMeter instead.
export function meter(segments) {
  const container = el("div", { class: "meter", role: "img" });
  patchMeter(container, segments);
  return container;
}

// The Objective/KR state chip tones of SPEC 2.4 (achieved ok-text, landed-open ink-2, in-progress/idle plain
// ink, no-work/paused/next muted); "done" reuses the achieved tone.
export function stateChip(kind, text) {
  return el("span", { class: "chip-state", dataset: { kind } }, text);
}

// ---- What a dossier produced -------------------------------------------------------------------------------------------
// One builder shared by the Dossier view and the Board peek, so the two can never drift (K4: every value is L0 state shown as computed).

export const record = (fields) => Object.fromEntries(Object.entries(fields).filter(([, v]) => v !== undefined && v !== null && v !== "" && !(Array.isArray(v) && v.length === 0)));
// L0ActorID (domain.go) is the one principal id every reader sees that is itself a raw internal
// token ("l0"); every other id a human picked, or an opaque generated one with nothing readable
// to map it to, is shown as recorded. The kind beside it always goes through humanToken so
// "kernel" reads as a word, not the ledger's own enum value (SPEC §9.2).
const PRINCIPAL_ID_LABELS = { l0: "L0" };
export const principal = (p) => {
  if (!p) return "-";
  const id = PRINCIPAL_ID_LABELS[p.id] || p.id || "-";
  return p.kind ? `${id} (${humanToken("principal.kind", p.kind)})` : id;
};
const verdictTone = (d) => (d === "approve" ? "ok" : d === "reject" ? "danger" : "warn");
const provenanceTone = (p) => (p === "human" ? "ok" : p === "human-relayed" || p === "l3-delegated" ? "relayed" : "l0");
const scanTone = (s) => (s === "clean" ? "ok" : s === "redacted" ? "warn" : "danger");
export const verificationTone = (r) => (r === "pass" ? "ok" : r === "fail" ? "danger" : "warn");
export const tierTone = (x) => (x === "P0" ? "danger" : x === "P1" ? "warn" : "l0");

// outputRows(view, rel, wrap) -> { runs, artifacts, verdicts }, each an array of work rows. rel formats a timestamp;
// wrap(row, kind, key) lets a caller (the Dossier split panel) hook an artifact row.
export function outputRows(view, rel, wrap = (row) => row) {
  const linksBySha = new Map();
  for (const l of view?.artifact_links || []) linksBySha.set(l.artifact_sha256, [...(linksBySha.get(l.artifact_sha256) || []), l]);

  const runs = (view?.runs || []).map((r) => {
    const parts = [];
    if (r.leased_at && r.ended_at) {
      parts.push(`${t("run.working")} ${elapsedText(Math.max(0, Math.round((new Date(r.ended_at) - new Date(r.leased_at)) / 1000)))}`);
    } else if (r.leased_at) {
      parts.push(t("run.working"));
    }
    if (r.queued_at && (r.leased_at || r.ended_at)) {
      const w = Math.max(0, Math.round((new Date(r.leased_at || r.ended_at) - new Date(r.queued_at)) / 1000));
      if (w > 0 || !r.leased_at) parts.push(`${t("run.waiting")} ${elapsedText(w)}`);
    } else if (!r.leased_at && !r.ended_at) {
      parts.push(t("run.waiting"));
    }
    const secs = parts.join(" · ") || t("dossier.durationRunning");
    const since = r.leased_at || r.queued_at;
    const unlisted = Boolean(r.model && !r.model_tier);
    const tier = r.model_tier ? ` (${r.model_tier})` : (unlisted ? ` (${t("dossier.runTierUnavailable")})` : "");
    const tokens = renderReading(r.tokens == null ? { unavailable: t("dossier.runTokensUnavailable") } : { value: r.tokens }, (v) => fmtNum(v));
    const cost = renderReading(r.cost == null ? { unavailable: r.cost_unavailable || t(unlisted ? "dossier.runCostUnlisted" : "dossier.runCostUnavailable") } : { value: r.cost, basis: r.cost_basis, note: r.cost_note }, (v) => fmtUSD(v));
    return renderWorkRow({
      key: `run:${r.id}`,
      handle: shortID(r.id),
      status: r.outcome || (r.lease_epoch ? "active" : "queued"),
      summary: `${humanToken("run.role", r.role) || t("principal.kind.run")} · ${r.runtime || "-"}${r.model ? ` / ${r.model}` : ""}${r.effort ? ` · ${r.effort}` : ""}${tier}${r.reviewer_independence === "session_only" ? ` · ${t("detail.sameVendor")}` : ""}`,
      meta: [since ? `${rel(since)} (${secs})` : secs, el("span", { class: "num" }, tokens), el("span", { class: "num" }, cost)],
      detail: renderEvidenceInset(record({ id: r.id, node: `${r.node_id || "-"} · e${r.lease_epoch ?? 0}`, provenance: r.provenance, reviewer_independence: r.reviewer_independence, tokens, cost })),
    });
  });

  const artifacts = (view?.artifacts || []).map((a) => {
    const scan = a.secret_scan || "clean";
    const revs = [...new Set((linksBySha.get(a.sha256) || []).map((l) => t("common.revision", { rev: l.intent_rev })))].join(", ");
    return wrap(
      renderWorkRow({
        key: `artifact:${a.sha256}`,
        handle: shortHash(a.sha256),
        status: scan,
        tone: scanTone(scan),
        summary: `${humanToken("artifact", a.type || "artifact")} · ${fmtNum(a.size ?? 0)} B`,
        meta: [a.retention_class, revs],
        detail: renderEvidenceInset(record({ sha256: a.sha256, type: humanToken("artifact", a.type), size: a.size, secret_scan: humanToken("status", scan), retention_class: a.retention_class, linked: revs })),
      }),
      "artifact",
      a.sha256
    );
  });
  const probes = (view?.probe_results || []).map((p) =>
    renderWorkRow({
      key: `probe:${p.check_id}:${p.run_id}`,
      handle: p.check_id,
      status: p.result,
      tone: verificationTone(p.result),
      summary: t("dossier.probeResults"),
      meta: [p.recorded_at ? rel(p.recorded_at) : null, p.run_id ? shortID(p.run_id) : null],
      detail: renderEvidenceInset(record({ check_id: p.check_id, run_id: p.run_id, delivery_sha256: p.delivery_sha256, evidence_sha256: p.evidence_sha256 })),
    })
  );

  const verdicts = (view?.verdicts || []).map((v) => {
    const pending = (v.provenance === "human-relayed" || v.provenance === "l3-delegated") && !v.denied_at && !v.spot_checked;
    return renderWorkRow({
      key: `verdict:${v.id}`,
      handle: shortID(v.id),
      status: v.decision,
      tone: v.denied_at ? "danger" : verdictTone(v.decision),
      summary: oneLine(v.reason || v.production_scenario || ""),
      meta: [
        renderStatusPill(v.provenance, provenanceTone(v.provenance)),
        v.severity ? renderStatusPill(v.severity, tierTone(v.severity)) : null,
        v.spot_checked ? renderStatusPill("spot-checked", "l0") : null,
        v.denied_at ? renderTonePill(t("dossier.deniedAt", { when: rel(v.denied_at) }), "danger") : null,
        pending ? renderAwaitingHuman() : null,
        t("dossier.by", { who: principal(v.principal) }),
      ],
      detail: [
        v.reason ? el("div", {}, v.reason) : null,
        v.production_scenario ? el("div", { class: "muted" }, t("dossier.scenario", { text: v.production_scenario })) : null,
        v.quote ? el("blockquote", { class: "quote muted" }, `"${v.quote}"`) : null,
        renderEvidenceInset(record({ id: v.id, intent_rev: v.intent_rev, artifact_sha256: v.artifact_sha256, on_behalf_of: v.on_behalf_of, source_msg_id: v.source_msg_id, grant_ref: v.grant_ref, created_at: v.created_at })),
      ],
    });
  });
  return { runs, artifacts: [...artifacts, ...probes], verdicts };
}

export function notesAfterDelivery(view) {
  const notes = view.notes_after_delivery || [];
  if (!notes.length) return [];
  return [el("section", { class: "ip-messages", dataset: { lateMessages: "" } },
    el("h3", { class: "ip-label" }, t("detail.messages.afterDelivery")),
    ...notes.map((note) => el("div", { class: "ip-row ip-message" },
      el("span", { class: "muted small" }, principal(note.author)),
      el("p", { class: "ip-message-text" }, note.payload.note))))];
}

// One segmented switch shared by Work, Activity, Insights and Joining: recessed track, sliding
// mark (transform only), roving tabindex, right ARIA roles (nav/tablist/radiogroup) and Arrow/Home/End keys.
export function renderSwitch(opts = {}) {
  const specs = opts.items || [];
  const isNav = opts.role === "nav" || (!opts.role && specs.some((it) => it.href));
  const role = isNav ? "nav" : (opts.role || "tablist");
  const itemRole = isNav ? undefined : (role === "radiogroup" ? "radio" : "tab");
  const activeAttr = isNav ? "aria-current" : (role === "radiogroup" ? "aria-checked" : "aria-selected");
  const activeTrue = isNav ? "page" : "true";

  const mark = el("span", { class: "switch-mark", "aria-hidden": "true" });
  const cls = ["ui-switch", opts.size === "sm" ? "ui-switch-sm" : "", opts.className || ""].filter(Boolean).join(" ");
  const container = el(isNav ? "nav" : "div", {
    class: cls,
    role: isNav ? undefined : role,
    "aria-label": opts.label,
  }, mark);
  container.style.setProperty("--switch-count", String(Math.max(1, specs.length)));

  const nodes = new Map();
  const ordered = [];
  let current = "value" in opts ? opts.value : specs[0]?.value;

  const isDisabled = (node) => Boolean(node.disabled) || node.getAttribute("aria-disabled") === "true";

  function applyActive(val) {
    const hadFocus = typeof document !== "undefined" && container.contains(document.activeElement);
    current = val;
    const idx = specs.findIndex((it) => it.value === current);
    const hasActive = idx >= 0;
    mark.hidden = !hasActive;
    if (hasActive) {
      container.dataset.active = String(idx);
      container.style.setProperty("--switch-index", String(idx));
    } else {
      delete container.dataset.active;
      container.style.removeProperty("--switch-index");
    }
    const fallback = hasActive ? -1 : ordered.findIndex((o) => !isDisabled(o.node));
    for (let i = 0; i < ordered.length; i++) {
      const { spec, node } = ordered[i];
      const on = hasActive && spec.value === current;
      if (isNav) {
        if (on) node.setAttribute(activeAttr, activeTrue);
        else node.removeAttribute(activeAttr);
      } else {
        node.setAttribute(activeAttr, String(on));
      }
      node.tabIndex = on || (!hasActive && i === (fallback >= 0 ? fallback : 0)) ? 0 : -1;
    }
    if (hadFocus && hasActive) nodes.get(current)?.focus({ preventScroll: true });
  }

  function pick(spec, viaKeyboard = false) {
    const entry = ordered.find((o) => o.spec === spec);
    if (!entry || isDisabled(entry.node)) return;
    if (viaKeyboard) entry.node.focus({ preventScroll: true });
    if (spec.value === current) return;
    applyActive(spec.value);
    opts.onChange?.(spec.value, spec, { viaKeyboard });
  }

  function moveFrom(index, step) {
    const n = ordered.length;
    for (let i = 1; i <= n; i++) {
      const cand = ordered[(index + step * i + n * n) % n];
      if (!isDisabled(cand.node)) return void pick(cand.spec, true);
    }
  }

  function moveEdge(fromEnd) {
    const list = fromEnd ? [...ordered].reverse() : ordered;
    const cand = list.find((o) => !isDisabled(o.node));
    if (cand) pick(cand.spec, true);
  }

  specs.forEach((spec, idx) => {
    const attrs = {
      class: "ui-switch-item",
      role: itemRole,
      dataset: spec.dataset,
      title: spec.title,
      "aria-controls": spec.controls,
    };
    if (isNav) attrs.href = spec.href || "#";
    else {
      attrs.type = "button";
      attrs.disabled = Boolean(spec.disabled);
    }
    const node = el(isNav ? "a" : "button", attrs, spec.label);
    node.addEventListener("click", (e) => {
      if (isNav) {
        if (e.defaultPrevented || e.button || e.metaKey || e.ctrlKey || e.shiftKey) return;
        e.preventDefault();
      }
      pick(spec, false);
    });
    node.addEventListener("keydown", (e) => {
      if (e.altKey || e.ctrlKey || e.metaKey) return;
      if (e.key === "ArrowRight" || (itemRole === "radio" && e.key === "ArrowDown")) { e.preventDefault(); moveFrom(idx, 1); }
      else if (e.key === "ArrowLeft" || (itemRole === "radio" && e.key === "ArrowUp")) { e.preventDefault(); moveFrom(idx, -1); }
      else if (e.key === "Home") { e.preventDefault(); moveEdge(false); }
      else if (e.key === "End") { e.preventDefault(); moveEdge(true); }
    });
    nodes.set(spec.value, node);
    ordered.push({ spec, node });
    container.append(node);
  });

  applyActive(current);

  return {
    el: container,
    mark,
    items: nodes,
    getValue: () => current,
    setValue: (val) => applyActive(val),
    setDisabled: (val, disabled) => {
      const node = nodes.get(val);
      if (!node) return;
      if (isNav) {
        if (disabled) node.setAttribute("aria-disabled", "true");
        else node.removeAttribute("aria-disabled");
      } else {
        node.disabled = Boolean(disabled);
      }
    },
    setTitle: (val, title) => {
      const node = nodes.get(val);
      if (node) node.title = title || "";
    },
  };
}
