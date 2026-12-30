// Operator action client: the one module that writes. The operator issues the EXISTING L3 operations
// (answer an Ask, record a verdict, park/reactivate a dossier) on their EXISTING /api/v1 routes with their own
// session cookie. It selects no principal, widens no permission and never paints fleet state (K1, K4): the server
// checks are the control, and the read client (lib/api.js) keeps its write-free contract.
//
// Idempotency: one intent = one action token, held in sessionStorage so it survives reload and app-switch.
// Every send and retry of that intent carries the same token; the server replays (principal, token) to the
// original result instead of acting twice. A request whose outcome is unknown is CHECKED (token lookup),
// never retried blind.

export const PREFIX = "portal:";
export const TIMING = { sending: 4000, slow: 20000, hard: 30000 };

const STORE = "teuet.actions";
const enc = encodeURIComponent;

// The only write routes this module may call (actions 1-9), plus the token lookup read.
export const ROUTES = Object.freeze({
  answerAsk: (askId) => `/api/v1/asks/${enc(askId)}/answer`,
  verdict: () => "/api/v1/verdicts",
  steer: (dossierId) => `/api/v1/dossiers/${enc(dossierId)}/steer`,
  decideFinding: (findingId) => `/api/v1/findings/${enc(findingId)}/decide`,
  revertRelayedGoal: (eventId) => `/api/v1/okr/relayed/${enc(eventId)}/revert`,
  decideRule: (ruleId) => `/api/v1/rules/${enc(ruleId)}/decide`,
  lookup: (token) => `/api/v1/actions/${enc(token)}`,
});

// ---- request builders: fields identical to the CLI, each pinning what the operator saw ----------------------------

export const askAnswerRequest = ({ askId, option, reason, krId }) => ({
  path: ROUTES.answerAsk(askId), field: "action_token",
  body: { ask_id: askId, option, ...(reason ? { reason } : {}), ...(krId ? { kr_id: krId } : {}) },
});

export const verdictRequest = ({ dossierId, artifactSha, intentRev, decision, reason }) => ({
  path: ROUTES.verdict(),
  field: "idempotency_key",
  body: { dossier_id: dossierId, intent_rev: intentRev, artifact_sha256: artifactSha, decision, provenance: "human", ...(reason ? { reason } : {}) },
});

// One steer builder for every scope: park carries its reason, priority a number, info an append-only note;
// reactivate and cancel carry nothing (the reason a sheet asks for them stays on the device).
export const steerRequest = ({ dossierId, baseRev, scope, reason, value }) => ({
  path: ROUTES.steer(dossierId),
  field: "action_token",
  body: {
    ...(scope === "info" ? { kind: "append_only" } : { kind: "state_mutating", base_rev: baseRev }),
    scope,
    payload: { park: { park: { kind: "steer", text: reason } }, priority: { priority: value }, info: { note: reason } }[scope] || {},
  },
});

// Acknowledge or dismiss one audit finding; a dismissal records the operator's reason.
export const findingRequest = ({ findingId, action, reason }) => ({
  path: ROUTES.decideFinding(findingId),
  field: "action_token",
  body: { finding_id: findingId, action, ...(reason ? { reason } : {}) },
});

export const revertRelayedGoalRequest = ({ eventId }) => ({
  path: ROUTES.revertRelayedGoal(eventId),
  field: "action_token",
  body: {},
});

export const vetoRuleRequest = ({ ruleId }) => ({
  path: ROUTES.decideRule(ruleId),
  field: "action_token",
  body: { keep: false },
});

// ---- intents held in session storage -------------------------------------------------------------------------------

const memory = {};
const listeners = new Set();
const checked = new Set();

function all() {
  try {
    return JSON.parse(sessionStorage.getItem(STORE) || "{}");
  } catch {
    return { ...memory };
  }
}
function put(next) {
  Object.keys(memory).forEach((k) => delete memory[k]);
  Object.assign(memory, next);
  try {
    sessionStorage.setItem(STORE, JSON.stringify(next));
  } catch {
    // Session storage can be unavailable; the in-memory copy still serves this page.
  }
  for (const fn of listeners) fn(Object.values(next));
}
function save(rec) {
  put({ ...all(), [rec.key]: rec });
}
function drop(rec) {
  const next = all();
  delete next[rec.key];
  put(next);
}

export const subscribe = (fn) => (listeners.add(fn), () => listeners.delete(fn));
// Intents the client is still unsure about: the sheet reopens them, the tray lists them.
export const unresolved = () => Object.values(all()).filter((r) => r.state !== "draft");

function mint() {
  if (globalThis.crypto?.randomUUID) return PREFIX + crypto.randomUUID();
  const bytes = crypto.getRandomValues(new Uint8Array(16));
  return PREFIX + Array.from(bytes, (b) => b.toString(16).padStart(2, "0")).join("");
}

// begin returns the intent held for `key` (same token, so every send and retry of it replays), else mints a new
// intent and token. An intent that was settled is gone from storage, so the next one is new.
export function begin(key, label) {
  const prior = all()[key];
  if (prior) return prior;
  const rec = { key, label, token: mint(), state: "draft" };
  save(rec);
  return rec;
}

// Where an unresolved intent was last attempted, to tell the operator what is unknown.
const outcome = (phase, message = "", data = null) => ({ phase, message, data });

function classify(status, data) {
  const message = (data && typeof data === "object" && (data.error || data.message)) || "";
  if (status >= 200 && status < 300) return outcome("done", "", data);
  if (status === 401) return outcome("auth", message);
  if (status === 409 && data?.code === "stale_epoch") return outcome("refused", message, data);
  if (status === 404 || status === 409) return outcome("changed", message, data);
  if (status >= 400 && status < 500) return outcome("refused", message, data);
  return outcome("unknown", message);
}

// send issues the request once. The result is one of done | changed | refused | auth (nothing was written; the
// intent is closed) or unknown (it may have been written; the intent stays, with its attempt time, to be CHECKED).
export async function send(rec, request, onPhase = () => {}, { keepalive = false } = {}) {
  const live = { ...rec, ...request, state: "sending", attemptAt: new Date().toISOString() };
  live.body = { ...request.body, [request.field]: rec.token };
  save(live);
  const controller = new AbortController();
  const timers = [
    setTimeout(() => onPhase("sending"), TIMING.sending),
    setTimeout(() => onPhase("slow"), TIMING.slow),
    setTimeout(() => controller.abort(), TIMING.hard),
  ];
  let result;
  try {
    const res = await fetch(live.path, {
      method: "POST",
      credentials: "same-origin",
      headers: { Accept: "application/json", "Content-Type": "application/json" },
      body: JSON.stringify(live.body),
      signal: controller.signal,
      keepalive,
    });
    const raw = await res.text();
    let data = null;
    try { data = raw ? JSON.parse(raw) : null; } catch { data = null; }
    result = classify(res.status, data);
  } catch {
    result = outcome("unknown");
  } finally {
    timers.forEach(clearTimeout);
  }
  if (result.phase === "unknown") save({ ...live, state: "unknown" });
  else drop(live);
  return result;
}

// check looks the token up: found (the action landed), empty (nothing recorded), or error (could not ask).
export async function check(rec) {
  checked.add(rec.key);
  let res;
  try {
    res = await fetch(ROUTES.lookup(rec.token), { credentials: "same-origin", headers: { Accept: "application/json" } });
  } catch {
    return "error";
  }
  if (!res.ok) return "error";
  const data = await res.json().catch(() => null);
  if (data?.found) {
    drop(rec);
    return "found";
  }
  save({ ...rec, state: "empty", checkedAt: new Date().toISOString() });
  return "empty";
}

// resume runs one check per unresolved intent per page load (on start and on reconnect); never a resend.
export async function resume() {
  for (const rec of unresolved()) if (!checked.has(rec.key)) await check(rec);
}

// witness is the live stream's say: any event may be the one that carries the action, so look pending tokens up
// again (throttled). The entry appearing resolves the marker.
let lastWitness = 0;
export async function witness(now = Date.now()) {
  if (now - lastWitness < 3000) return;
  lastWitness = now;
  for (const rec of unresolved()) await check(rec);
}

if (typeof window !== "undefined") window.addEventListener("online", () => { checked.clear(); resume(); });
