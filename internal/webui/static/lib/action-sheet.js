// The confirm sheet is used for hold-weight actions and Ask answers that need a confirmation form.
// It is a bottom sheet on a phone, the shell modal on a wide screen. Its weight comes from L0 facts the view already carries (reversibility/risk, Ask kind), never from
// the client; a fact that is unavailable takes the heaviest weight (K7). Between tap and projection it shows only its
// own pending marker, labelled as this device's, never fleet state (K4).

import { boardView } from "./api.js";
import { el, humanToken, notesAfterDelivery, renderTonePill, trayLabel } from "./components.js";
import { fmtTime, principalId } from "./format.js";
import { registerMessages, t } from "./i18n.js";
import { messages as actionsMessages } from "./messages/actions.js";
registerMessages(actionsMessages);
import * as act from "./actions.js";
import { recentReasons as recent, rememberReason as remember } from "./action-bar.js";
import { reveal } from "./motion.js";

export const HOLD_MS = 1000;

// ---- weight from L0 facts -------------------------------------------------------------------------------------------

// Options that decline rather than proceed; any other option on an irreversible_risk Ask proceeds.
const DECLINES = new Set(["deny", "reject", "decline", "no", "abort", "cancel", "stop", "keep_waiting"]);
const REVERSIBLE_RISK = new Set(["docs_mechanical", "code_config"]);

export const isCommentContinuation = (ask, option) =>
  option === "continue" && /^publication_comments:[^:]+:(review|owner):/.test(ask?.root_cause_key || "");

const isWorkRequestAccept = (ask, option) =>
  option === "accept" && Boolean(ask?.root_cause_key?.startsWith("work_request:"));

const isWorkRequestReason = (ask, option) =>
  (option === "refuse" && Boolean(ask?.root_cause_key?.startsWith("work_request:"))) ||
  (option === "explain" && Boolean(ask?.root_cause_key?.startsWith("work_request_back:")));

export const askNeedsSheet = (ask, option) =>
  isCommentContinuation(ask, option) || isWorkRequestAccept(ask, option) || isWorkRequestReason(ask, option);

export function askWeight(ask, option) {
  if (isWorkRequestReason(ask, option)) return "reason";
  switch (ask?.kind) {
    case "product_tradeoff":
    case "field_acceptance":
      return "tap";
    case "authorization":
      return "reason";
    case "irreversible_risk":
      return DECLINES.has(option) ? "reason" : "hold";
    default:
      return "hold";
  }
}
export const verdictWeight = (decision, risk) => (decision === "reject" ? "reason" : REVERSIBLE_RISK.has(risk?.class) ? "tap" : "hold");
// Cancel is the one steer that cannot be taken back: it is held. Reactivate is a tap; park, priority and info need words.
export const steerWeight = (scope) => (scope === "reactivate" ? "tap" : scope === "cancel" ? "hold" : "reason");

// ---- the sheet -----------------------------------------------------------------------------------------------------

const PHASE_TONE = { sending: "warn", slow: "warn", unknown: "warn", empty: "warn", changed: "warn", refused: "danger", auth: "warn", checkFailed: "warn" };
const SETTLED = new Set(["changed", "refused", "auth"]);

function holdButton(label, ready, onComplete) {
  const fill = el("span", { class: "hold-fill", "aria-hidden": "true" });
  const btn = el("button", { type: "button", class: "btn btn-danger btn-hold", dataset: { hold: "" } }, fill, el("span", { class: "hold-label" }, label));
  let timer = null;
  const stop = () => {
    clearTimeout(timer);
    timer = null;
    btn.classList.remove("is-holding");
  };
  const start = () => {
    if (timer || btn.disabled || !ready()) return;
    btn.classList.add("is-holding");
    timer = setTimeout(() => {
      stop();
      onComplete();
    }, HOLD_MS);
  };
  btn.addEventListener("pointerdown", start);
  for (const ev of ["pointerup", "pointerleave", "pointercancel", "blur"]) btn.addEventListener(ev, stop);
  btn.addEventListener("keydown", (e) => {
    if ((e.key === " " || e.key === "Enter") && !e.repeat) {
      e.preventDefault();
      start();
    }
  });
  btn.addEventListener("keyup", stop);
  btn.addEventListener("contextmenu", (e) => e.preventDefault());
  return btn;
}

// spec: { key, label, title, facts: [[label, value]], weight, note, confirm, tone, reasonRecorded, reasonLabel, pill, field, build(reason, value) -> request, settled() }
// `field` ({ label }) adds one required non-negative whole number (the priority); `reasonLabel` renames the text box (the info note).
export function openActionSheet(ctx, spec) {
  mountTray(ctx);
  let rec = act.begin(spec.key, spec.label);
  const status = el("div", { class: "sheet-status", role: "status", "aria-live": "polite", dataset: { sheetStatus: "" } });
  const reason = el("textarea", { class: "textarea", rows: "3", id: "action-reason", dataset: { actionReason: "" } });
  const confirmBtn = el("button", { type: "button", class: `btn ${spec.tone || "btn-primary"}`, dataset: { confirm: "" } }, spec.confirm);
  const checkBtn = el("button", { type: "button", class: "btn btn-ghost", dataset: { check: "" } }, t("action.check"));
  const againBtn = el("button", { type: "button", class: "btn btn-primary", dataset: { sendAgain: "" } }, t("action.sendAgain"));
  const closeBtn = el("button", { type: "button", class: "btn btn-ghost", dataset: { cancel: "" }, onclick: () => ctx.closeModal() }, t("action.close"));
  let busy = false;

  const isSelect = spec.field?.kind === "select";
  const value = isSelect
    ? el("select", { class: "select", id: "action-value", dataset: { actionValue: "", actionKr: "" } })
    : el("input", { class: "input", type: "number", min: "0", step: "1", inputmode: "numeric", id: "action-value", dataset: { actionValue: "" } });
  const needsReason = !spec.hideReason && spec.weight !== "tap";
  const valueOk = () => !spec.field || (isSelect ? value.value !== "" : /^\d+$/.test(value.value.trim()));
  const ready = () => !busy && rec.state === "draft" && valueOk() && (!needsReason || reason.value.trim() !== "");
  const holdWord = t("action.confirm");
  const typed = el("input", { class: "input", id: "action-typed", autocomplete: "off", autocapitalize: "off", dataset: { holdWord: "" } });
  const typedBtn = el("button", { type: "button", class: "btn btn-danger", dataset: { confirmTyped: "" }, disabled: true }, spec.confirm);

  function setPhase(phase, detail = {}) {
    const text = t(`action.phase.${phase}`, detail);
    status.dataset.phase = phase;
    status.replaceChildren(renderTonePill(text, PHASE_TONE[phase] || "muted"));
    if (!SETTLED.has(phase)) status.append(el("span", { class: "small muted", dataset: { clientMarker: "" } }, t("action.clientMarker")));
  }
  let initialized = false;
  function refresh() {
    const pending = rec.state !== "draft";
    const settled = SETTLED.has(status.dataset.phase);
    const anim = initialized;
    confirmBtn.disabled = hold.disabled = !ready() || settled;
    confirmBtn.hidden = spec.weight === "hold" || pending;
    hold.hidden = spec.weight !== "hold" || pending;
    holdAlt.hidden = hold.hidden;
    typedBtn.disabled = !ready() || typed.value.trim().toLowerCase() !== holdWord.toLowerCase() || settled;
    checkBtn.hidden = !pending || busy;
    againBtn.hidden = rec.state !== "empty" || busy;
    if (fieldWrap) reveal(fieldWrap, !pending, { animated: anim });
    value.disabled = busy || settled || pending || (isSelect && value.options.length <= 1);
    reveal(reasonField, !(pending || settled || Boolean(spec.hideReason)), { animated: anim });
    reason.disabled = busy || settled;
    initialized = true;
  }

  async function send(request) {
    busy = true;
    refresh();
    status.setAttribute("aria-busy", "true");
    const result = await act.send(rec, request, setPhase);
    busy = false;
    status.removeAttribute("aria-busy");
    settle(result);
  }
  function run() {
    if (!ready()) return;
    send(spec.build(reason.value.trim(), isSelect ? value.value : Number(value.value)));
  }
  function settle(result) {
    const recorded = result.phase === "done" || result.phase === "found";
    if (recorded) {
      if (result.phase === "done") remember(reason.value.trim());
      off();
      if (body.isConnected) ctx.closeModal();
    }
    if (recorded || result.phase === "changed") {
      spec.settled?.(result);
      ctx.refresh?.();
    }
    if (recorded) return;
    rec = act.unresolved().find((r) => r.key === spec.key) || { ...rec, state: "draft" };
    if (result.phase === "unknown") setPhase("unknown", { time: fmtTime(rec.attemptAt) });
    else if (result.phase === "refused") setPhase("refused", { reason: result.message || "" });
    else setPhase(result.phase);
    if (result.phase === "auth") ctx.openLogin?.();
    refresh();
  }
  async function verify() {
    busy = true;
    refresh();
    const found = await act.check(rec);
    busy = false;
    settle({ phase: found === "error" ? "checkFailed" : found });
  }

  const hold = holdButton(t("action.hold"), ready, run);
  const holdAltSummary = el("summary", {}, t("action.holdAlt"));
  const holdAlt = el("details", { class: "hold-alt" },
    holdAltSummary,
    el("div", { class: "hold-alt-body" },
      el("label", { class: "field", for: "action-typed" }, el("span", { class: "field-label" }, t("action.holdWord", { word: holdWord })), typed),
      typedBtn));
  holdAltSummary.addEventListener("click", (e) => { e.preventDefault(); reveal(holdAlt); });
  const chips = recent().map((text) => el("button", { type: "button", class: "chip reason-chip", onclick: () => { reason.value = text; reason.dispatchEvent(new Event("input")); reason.focus(); } }, text));
  const reasonField = el("div", { class: "field" },
    el("label", { class: "field-label", for: "action-reason" }, t(spec.reasonLabel || (needsReason ? "action.reason.required" : "action.reason.optional"))),
    reason,
    spec.reasonRecorded === false && needsReason && !spec.reasonLabel ? el("span", { class: "small muted" }, t("action.reason.notRecorded")) : null,
    chips.length ? el("div", { class: "reason-chips", role: "group", "aria-label": t("action.reason.recent") }, chips) : null);

  reason.addEventListener("input", refresh);
  value.addEventListener("input", refresh);
  value.addEventListener("change", refresh);
  typed.addEventListener("input", refresh);
  confirmBtn.addEventListener("click", run);
  typedBtn.addEventListener("click", run);
  checkBtn.addEventListener("click", verify);
  againBtn.addEventListener("click", () => send(rec));

  const fieldWrap = spec.field ? el("div", { class: "field" }, el("label", { class: "field-label", for: "action-value" }, spec.field.label), value) : null;
  const facts = el("dl", { class: "sheet-facts" }, (spec.facts || []).flatMap(([k, v]) => [el("dt", {}, k), el("dd", { class: "mono" }, v)]));
  const body = el("form", { class: "action-sheet stack", dataset: { actionSheet: spec.key, weight: spec.weight }, onsubmit: (e) => e.preventDefault() },
    rec.state === "draft" ? renderTonePill(t(`action.weight.${spec.pill || spec.weight}`), spec.pillTone || (spec.weight === "tap" ? "l0" : spec.weight === "reason" ? "warn" : "danger")) : null,
    spec.note ? el("p", { class: "small" }, spec.note) : null,
    facts,
    ...(spec.context || []),
    fieldWrap,
    reasonField,
    status,
    el("div", { class: "sheet-actions" }, closeBtn, el("span", { class: "sheet-gap", "aria-hidden": "true" }), checkBtn, againBtn, confirmBtn, hold),
    holdAlt);
  if (rec.state !== "draft") setPhase(rec.state === "empty" ? "empty" : "unknown", { time: fmtTime(rec.attemptAt) });
  refresh();
  ctx.openModal({ title: spec.title, body, sheet: true });

  if (isSelect && spec.field.load) {
    value.replaceChildren(el("option", { value: "" }, t("common.loading")));
    spec.field.load((options) => {
      if (!body.isConnected) return;
      const prev = value.value;
      const first = options.length ? t(spec.field.placeholder || "action.kr.choose") : t(spec.field.empty || "action.kr.empty");
      value.replaceChildren(el("option", { value: "" }, first), ...options.map((o) => el("option", { value: o.value }, o.label)));
      if (prev && options.some((o) => o.value === prev)) value.value = prev;
      refresh();
    });
  }

  const off = act.subscribe((list) => {
    if (!body.isConnected) return off();
    if (busy || rec.state === "draft") return;
    const current = list.find((r) => r.key === spec.key);
    if (!current) return settle({ phase: "found" });
    if (current.state === rec.state) return;
    rec = current;
    if (rec.state === "empty") setPhase("empty");
    refresh();
  });
  return { body, reason, status };
}

// ---- entry points: each pins what the operator saw --------------------------------------------------------------------

const handleOf = (c) => c?.handle || c?.dossier_id || "";

function openKeyResults(board, addressee) {
  const out = [];
  for (const lane of board?.lanes || []) {
    if (lane.objective?.closed) continue;
    for (const bkr of lane.key_results || []) {
      const kr = bkr.progress?.key_result;
      if (!kr?.id || kr.closed || (kr.owner && addressee && kr.owner !== addressee)) continue;
      out.push({ value: kr.id, label: kr.handle ? `${kr.handle} — ${kr.title}` : kr.title || kr.id });
    }
  }
  return out;
}

export function openAskSheet(ctx, ask, option, settled) {
  const weight = askWeight(ask, option);
  const acceptKR = isWorkRequestAccept(ask, option);
  const addressee = ask.addressee || principalId(ctx?.me);
  const optionLabel = humanToken("ask.option", option);
  return openActionSheet(ctx, {
    key: `ask:${ask.id}:${option}`,
    label: t("action.answerAs", { option: optionLabel }),
    title: t("action.sheet.askTitle", { option: optionLabel }),
    facts: [[t("action.fact.question"), ask.question || ask.id], [t("action.fact.kind"), ask.kind || t("common.unavailable")]],
    weight,
    pill: acceptKR ? "kr" : null,
    pillTone: acceptKR ? "warn" : null,
    hideReason: acceptKR,
    field: acceptKR ? {
      kind: "select",
      label: t("action.kr.required"),
      load: (onOptions) => {
        const { stale, fresh } = boardView();
        if (stale) onOptions(openKeyResults(stale, addressee));
        fresh.then((b) => onOptions(openKeyResults(b, addressee)), () => { if (!stale) onOptions([]); });
      },
    } : null,
    confirm: t("action.answerAs", { option: optionLabel }),
    tone: weight === "hold" ? "btn-danger" : "btn-primary",
    build: (reason, krId) => act.askAnswerRequest({
      askId: ask.id,
      option,
      reason: acceptKR ? undefined : reason,
      krId: acceptKR ? krId : undefined,
    }),
    settled,
  });
}

export function openVerdictSheet(ctx, cell, view, decision, settled) {
  const delivery = view?.dossier?.delivery;
  const weight = verdictWeight(decision, view?.risk);
  const risk = view?.risk?.class ? `${view.risk.class} — ${view.risk.why || ""}` : t("action.fact.riskUnavailable");
  return openActionSheet(ctx, {
    key: `verdict:${cell.dossier_id}:${decision}:${delivery?.artifact_sha256}:${delivery?.intent_rev}`,
    label: `${t(`action.${decision}`)} ${handleOf(cell)}`,
    title: t("action.sheet.verdictTitle", { decision: t(`action.${decision}`), handle: handleOf(cell) }),
    facts: [
      [t("action.fact.dossier"), handleOf(cell)],
      [t("action.fact.artifact"), delivery?.artifact_sha256 || ""],
      [t("action.fact.intentRev"), String(delivery?.intent_rev ?? "")],
      [t("action.fact.risk"), risk],
    ],
    weight,
    context: notesAfterDelivery(view),
    confirm: t(`action.${decision}`),
    tone: decision === "reject" || weight === "hold" ? "btn-danger" : "btn-primary",
    build: (reason) => act.verdictRequest({ dossierId: cell.dossier_id, artifactSha: delivery.artifact_sha256, intentRev: delivery.intent_rev, decision, reason }),
    settled,
  });
}

// Steers pin the dossier revision the operator saw. Priority takes a number; info is an append-only note (no revision
// to pin); cancel shows L0's recorded state and risk, because it cannot be undone.
export function openSteerSheet(ctx, cell, view, scope, settled) {
  const d = view?.dossier;
  const risk = view?.risk?.class ? `${view.risk.class} — ${view.risk.why || ""}` : t("action.fact.riskUnavailable");
  return openActionSheet(ctx, {
    key: `steer:${cell.dossier_id}:${scope}:${d?.rev}`,
    label: `${t(`action.${scope}`)} ${handleOf(cell)}`,
    title: t("action.sheet.steerTitle", { scope: t(`action.${scope}`), handle: handleOf(cell) }),
    facts: [
      [t("action.fact.dossier"), handleOf(cell)],
      [t("action.fact.baseRev"), String(d?.rev ?? "")],
      ...(scope === "cancel" ? [[t("action.fact.state"), d?.state || t("common.unavailable")], [t("action.fact.risk"), risk]] : []),
      ...(scope === "priority" ? [[t("action.fact.priority"), d?.priority != null ? String(d.priority) : t("common.unavailable")]] : []),
    ],
    weight: steerWeight(scope),
    note: scope === "cancel" ? t("action.cancelNote") : null,
    reasonRecorded: scope !== "priority",
    reasonLabel: scope === "info" ? "action.note.required" : null,
    pill: scope === "info" ? "note" : null,
    field: scope === "priority" ? { label: t("action.priority.value") } : null,
    confirm: t(`action.${scope}`),
    tone: scope === "cancel" ? "btn-danger" : "btn-primary",
    build: (reason, value) => act.steerRequest({ dossierId: cell.dossier_id, baseRev: d?.rev, scope, reason, value }),
    settled,
  });
}

export function openBarAction(ctx, cell, view, name, settled) {
  return name === "approve" || name === "reject" ? openVerdictSheet(ctx, cell, view, name, settled) : openSteerSheet(ctx, cell, view, name, settled);
}

// ---- the pending tray: intents whose result the client does not know --------------------------------------------------

let mountedTrayHost = null;
export function mountTray(ctx) {
  const host = document.getElementById("action-tray");
  if (!host || mountedTrayHost === host) return;
  mountedTrayHost = host;
  const paint = () => {
    const rows = act.unresolved();
    host.hidden = rows.length === 0;
    host.replaceChildren(...(rows.length ? [
      el("strong", { class: "small" }, t("action.tray.title")),
      ...rows.map((r) => el("div", { class: "tray-item row wrap", dataset: { trayKey: r.key, phase: r.state } },
        renderTonePill(trayLabel(r), "warn"),
        el("button", { type: "button", class: "btn btn-ghost", onclick: () => openActionSheet(ctx, { key: r.key, label: r.label, title: r.label, weight: "tap", confirm: t("action.confirm"), build: () => r }) }, t("action.tray.open")))),
    ] : []));
  };
  act.subscribe(paint);
  paint();
}
