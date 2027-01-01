// API client contract for /api/v1/* reads, SSE, and snapshots (SPEC §11.2, §14). The portal is read-only:
// every decision goes through the L3 channel (CLI/API with L3 credentials), never through this client.

import { cached, read } from "./swr.js";

export class APIError extends Error {
  constructor(message, { status = 0, code = "", data = null } = {}) {
    super(message || `HTTP ${status}`);
    this.name = "APIError";
    this.status = status;
    this.code = code;
    this.data = data;
  }
}

function buildQuery(params = {}) {
  const sp = new URLSearchParams();
  for (const [k, v] of Object.entries(params || {})) {
    if (v === undefined || v === null || v === "") continue;
    if (Array.isArray(v)) {
      if (v.length > 0) sp.set(k, v.join(","));
    } else {
      sp.set(k, String(v));
    }
  }
  const qs = sp.toString();
  return qs ? `?${qs}` : "";
}

// Boot fires several GETs at once (health, me, demo config, attention, board) so they race the network
// instead of chaining through it; a view that asks for one of them a moment later (Work's own getBoard(),
// the shell's own refreshAttention()) should land on that same flight, not open a second one. inFlightGETs
// coalesces by path alone (GET has no body to vary on) and only while the request is still outstanding, so a
// later call after it settles always gets a fresh fetch -- this is request coalescing, not a cache.
const inFlightGETs = new Map();

async function requestJSON(path, { method = "GET", body, headers = {}, signal, credentials = "same-origin" } = {}) {
  if (method === "GET" && !signal && Object.keys(headers).length === 0 && inFlightGETs.has(path)) {
    return inFlightGETs.get(path);
  }

  const init = {
    method,
    credentials,
    headers: { Accept: "application/json", ...headers },
    signal,
  };
  if (body !== undefined) {
    init.headers["Content-Type"] = "application/json";
    init.body = JSON.stringify(body);
  }

  const plainGET = method === "GET" && !signal && Object.keys(headers).length === 0;
  const run = async () => {
    let res;
    try {
      const reads = globalThis.portalReads;
      const early = plainGET && reads?.get(path);
      if (early) reads.delete(path);
      res = (early && await early) || await fetch(path, init);
    } catch (err) {
      throw new APIError(err?.message || "network request failed", { status: 0, code: "network_error" });
    }
    return finishJSON(res);
  };

  let promise;
  if (plainGET) {
    promise = run();
    inFlightGETs.set(path, promise);
    // .then(cleanup, cleanup), not .finally(cleanup): .finally() re-throws into a derived promise
    // that nothing here consumes, so a rejected request (a 401 nobody has awaited yet) would log
    // as an unhandled rejection for this bookkeeping alone, on top of whatever the real caller does
    // with the same rejection on the promise they hold.
    const forget = () => {
      if (inFlightGETs.get(path) === promise) inFlightGETs.delete(path);
    };
    promise.then(forget, forget);
  } else {
    promise = run();
  }
  return promise;
}

async function finishJSON(res) {
  let data = null;
  if (res.status !== 204) {
    const raw = await res.text();
    if (raw) {
      try {
        data = JSON.parse(raw);
      } catch {
        data = raw;
      }
    }
  }

  if (!res.ok) {
    const msg = (data && typeof data === "object" && (data.error || data.message)) ||
      (typeof data === "string" && data) ||
      `HTTP ${res.status} ${res.statusText}`;
    const code = (data && typeof data === "object" && data.code) || "";
    throw new APIError(msg, { status: res.status, code, data });
  }
  return data;
}

function omitUndefined(obj) {
  const out = {};
  for (const [k, v] of Object.entries(obj)) {
    if (v !== undefined) out[k] = v;
  }
  return out;
}

// --- Health & Auth ---

export function getHealth(opts) {
  return requestJSON("/api/v1/health", opts);
}

export function getMe(opts) {
  return requestJSON("/api/v1/auth/me", { ...opts, credentials: "include" });
}

export function getExtensions() {
  return requestJSON("/x/");
}

export function loginSession(token) {
  globalThis.portalReads?.clear();
  const trimmed = String(token || "").trim();
  return requestJSON("/api/v1/auth/session", {
    method: "POST",
    headers: trimmed ? { Authorization: `Bearer ${trimmed}` } : {},
    body: { token: trimmed },
  });
}

export function logoutSession() {
  globalThis.portalReads?.clear();
  return requestJSON("/api/v1/auth/session", { method: "DELETE" });
}

// --- Demo mode (SPEC §14.4): anonymous read-only entry ---

export function getDemoConfig(opts) {
  return requestJSON("/api/v1/auth/demo/config", { ...opts, credentials: "include" });
}

export function loginDemo(turnstileToken) {
  globalThis.portalReads?.clear();
  return requestJSON("/api/v1/auth/demo", { method: "POST", body: { turnstile_token: turnstileToken || "" } });
}

// --- Read Views & Drill-down (SPEC §14) ---

export function getNow(opts) {
  return requestJSON("/api/v1/views/now", opts);
}

export function getGoals(opts) {
  return requestJSON("/api/v1/views/goals", opts);
}

// primedBoard is a one-slot journal for a board read fired before anything asks for it (the
// shell fires one the instant auth is confirmed, W70 requirement 1): a plain in-flight-GET
// coalescing dedupe (what every other read in this file relies on) could just as easily miss a
// fast board that has already settled by the time the Work view's own getBoard() call happens a
// few milliseconds later -- a race, not a guarantee -- so the one request that matters most for
// first paint gets a deterministic journal instead.
let primedBoard = null;

// primeBoard starts a board read now and holds it for the first getBoard() call to claim, however
// much later that call happens.
export function primeBoard() {
  primedBoard = requestJSON("/api/v1/views/board");
  primedBoard.catch(() => {});
  return primedBoard;
}

export function getBoard(opts) {
  if (!opts && primedBoard) {
    const p = primedBoard;
    primedBoard = null;
    return p;
  }
  return requestJSON("/api/v1/views/board", opts);
}

const BOARD = "board";
export const boardView = () => cached(BOARD, getBoard);
export const boardSnapshot = () => read(BOARD);

export function getAsk(id, opts) {
  return requestJSON(`/api/v1/asks/${encodeURIComponent(id)}`, opts);
}

export function getAttention(opts) {
  return requestJSON("/api/v1/views/attention", opts);
}

export function getDossier(id, opts) {
  return requestJSON(`/api/v1/views/dossiers/${encodeURIComponent(id)}`, opts);
}

// cursors pages one TeamView history list ("steers", "decisions", "dissents", "relayed_verdicts",
// "conflicts", SPEC §14.1) past its first page: a client echoes back the TeamPage.next_cursor
// (next_cursor on the field itself) a prior read gave it, e.g. { decisions: page.decisions.next_cursor }.
// Board lanes as Work displays them: every objective, closed ones included, in L0's order, then the unfiled lane.
export const boardLanes = (view) => [...(view?.lanes || []), ...(view?.unfiled ? [view.unfiled] : [])];

export function sameItem(cell, ref) {
  const key = ref.toLowerCase();
  return cell?.dossier_id?.toLowerCase() === key || cell?.handle?.toLowerCase() === key;
}

export function getTeam({ member_id, dossier_id, from, to, cursors, all } = {}, opts) {
  const cursorParams = {};
  for (const [field, cursor] of Object.entries(cursors || {})) cursorParams[`${field}_cursor`] = cursor;
  const qs = buildQuery({ member_id, dossier_id, from, to, all, ...cursorParams });
  return requestJSON(`/api/v1/views/team${qs}`, opts);
}

export async function getEfficiency({ from, to } = {}, opts) {
  const path = `/api/v1/views/efficiency${buildQuery({ from, to })}`;
  const reads = globalThis.portalReads;
  if (!opts && reads?.has("efficiency")) {
    const early = reads.get("efficiency");
    reads.delete("efficiency");
    const started = await early.catch(() => null);
    if (started?.path === path) {
      const response = await started.response.catch(() => null);
      if (response) return finishJSON(response);
    }
  }
  return requestJSON(path, opts);
}

// getViewEvidence answers the full event/artifact ids a first-screen view's summarized Evidence
// stands for (live-budget requirement 1): scope is "goals", "efficiency" or
// "efficiency:<metric name>"; from/to scope the efficiency computation the same way they scope
// getEfficiency itself.
export function getViewEvidence(scope, { from, to } = {}, opts) {
  const qs = buildQuery({ scope, from, to });
  return requestJSON(`/api/v1/views/evidence${qs}`, opts);
}

export function getEvolution(opts) {
  return requestJSON("/api/v1/views/evolution", opts);
}

export function getRules(opts) {
  return requestJSON("/api/v1/rules", opts);
}

export async function getAudit(filters = {}, opts) {
  const rows = [];
  let after;
  do {
    const page = await requestJSON(`/api/v1/audit${buildQuery({ ...filters, after })}`, opts);
    rows.push(...page.items);
    after = page.next_cursor;
  } while (after);
  return rows;
}

export async function getArtifact(sha256, opts = {}) {
  const path = `/api/v1/artifacts/${encodeURIComponent(sha256)}`;
  let res;
  try {
    res = await fetch(path, { credentials: "same-origin", signal: opts.signal });
  } catch (err) {
    throw new APIError(err?.message || "artifact fetch failed", { status: 0, code: "network_error" });
  }

  const ct = res.headers.get("content-type") || "text/plain";
  const rawText = await res.text();
  if (!res.ok) {
    let parsed = null;
    try { parsed = JSON.parse(rawText); } catch { /* ignore */ }
    throw new APIError(parsed?.error || rawText || `HTTP ${res.status}`, {
      status: res.status,
      code: parsed?.code || "",
      data: parsed,
    });
  }

  const headerArtifact = omitUndefined({
    sha256,
    type: res.headers.get("x-artifact-type") || undefined,
    secret_scan: res.headers.get("x-secret-scan") || undefined,
    size: res.headers.get("x-artifact-size") ? Number(res.headers.get("x-artifact-size")) : undefined,
  });

  if (ct.includes("application/json")) {
    try {
      const parsed = JSON.parse(rawText);
      if (parsed && typeof parsed === "object" && (parsed.artifact || parsed.Artifact) && (parsed.content !== undefined || parsed.Content !== undefined)) {
        const meta = parsed.artifact || parsed.Artifact;
        let content = parsed.content !== undefined ? parsed.content : parsed.Content;
        if (parsed.encoding === "base64" && typeof content === "string") {
          try { content = atob(content); } catch { /* keep raw */ }
        }
        return {
          sha256,
          contentType: ct,
          artifact: meta,
          text: typeof content === "string" ? content : JSON.stringify(content, null, 2),
          raw: parsed,
        };
      }
      return {
        sha256,
        contentType: ct,
        artifact: Object.keys(headerArtifact).length > 1 ? headerArtifact : null,
        text: JSON.stringify(parsed, null, 2),
        raw: parsed,
      };
    } catch {
      // Fall through to plain text.
    }
  }

  return {
    sha256,
    contentType: ct,
    artifact: Object.keys(headerArtifact).length > 1 ? headerArtifact : null,
    text: rawText,
    raw: rawText,
  };
}

// getArtifactBytes reads an artifact's content as bytes, for files that need not be text.
export async function getArtifactBytes(sha256) {
  const res = await fetch(`/api/v1/artifacts/${encodeURIComponent(sha256)}`, { credentials: "same-origin" });
  if (!res.ok) throw new APIError(`HTTP ${res.status}`, { status: res.status });
  return new Uint8Array(await res.arrayBuffer());
}

// commitPath is the text of a commit of an item: object ID, message and diff, also its download.
export const commitPath = (dossierID, sha256) => `/api/v1/dossiers/${encodeURIComponent(dossierID)}/commits/${encodeURIComponent(sha256)}`;

export async function getPatchText({ patchURL, patchRef } = {}, opts = {}) {
  if (patchURL) {
    let res;
    try {
      res = await fetch(patchURL, { credentials: "same-origin", signal: opts.signal });
    } catch (err) {
      throw new APIError(err?.message || "patch fetch failed", { status: 0, code: "network_error" });
    }
    const text = await res.text();
    if (!res.ok) throw new APIError(text || `HTTP ${res.status}`, { status: res.status });
    return text;
  }
  if (patchRef) {
    const art = await getArtifact(patchRef, opts);
    return art.text;
  }
  throw new APIError("patch unavailable", { status: 404 });
}

// --- Live SSE Event Stream with Last-Event-ID Catch-up (SPEC §11.2) ---
// Uses fetch + ReadableStream so every named SSE `event: <kind>` is delivered reliably.

export function connectEventStream({
  afterCursor = 0,
  onEvent,
  onStatus,
  onError,
  retryMs = 1500,
  maxRetryMs = 10000,
} = {}) {
  let closed = false;
  let lastID = afterCursor ? String(afterCursor) : "";
  let attempt = 0;
  let controller = null;
  let retryTimer = null;
  const seenEventIDs = new Set();

  function rememberEvent(id) {
    if (!id) return false;
    if (seenEventIDs.has(id)) return true;
    seenEventIDs.add(id);
    if (seenEventIDs.size > 512) {
      const oldest = seenEventIDs.values().next().value;
      seenEventIDs.delete(oldest);
    }
    return false;
  }

  function dispatchBlock(block) {
    let id = "";
    let eventName = "message";
    const dataLines = [];
    for (const rawLine of block.split(/\r?\n/)) {
      if (!rawLine || rawLine.startsWith(":")) continue;
      const idx = rawLine.indexOf(":");
      const field = idx === -1 ? rawLine : rawLine.slice(0, idx);
      let val = idx === -1 ? "" : rawLine.slice(idx + 1);
      if (val.startsWith(" ")) val = val.slice(1);
      if (field === "id") id = val;
      else if (field === "event") eventName = val || "message";
      else if (field === "data") dataLines.push(val);
    }
    if (id) lastID = id;
    if (dataLines.length === 0) return;

    const rawData = dataLines.join("\n");
    let parsed = rawData;
    try { parsed = JSON.parse(rawData); } catch { /* leave as string */ }

    const evID = parsed && typeof parsed === "object"
      ? (parsed.Event?.EventID || parsed.event?.event_id || parsed.EventID || parsed.event_id)
      : null;
    if (evID && rememberEvent(String(evID))) return;

    if (typeof onEvent === "function") {
      onEvent({
        id: id || lastID,
        cursor: id ? Number(id) : (parsed?.Cursor ?? parsed?.cursor ?? null),
        event: eventName,
        data: parsed,
      });
    }
  }

  async function pump() {
    if (closed) return;
    controller = new AbortController();
    const qs = lastID ? `?after=${encodeURIComponent(lastID)}` : "";
    const headers = { Accept: "text/event-stream" };
    if (lastID) headers["Last-Event-ID"] = lastID;

    try {
      const res = await fetch(`/api/v1/events/stream${qs}`, {
        credentials: "same-origin",
        headers,
        signal: controller.signal,
      });

      if (res.status === 401 || res.status === 403) {
        onStatus?.("unauthorized");
        onError?.(new APIError("authentication required for event stream", { status: res.status }));
        return;
      }
      if (!res.ok || !res.body) {
        throw new APIError(`event stream HTTP ${res.status}`, { status: res.status });
      }

      attempt = 0;
      onStatus?.("live");

      const reader = res.body.getReader();
      const decoder = new TextDecoder();
      let buffer = "";

      while (!closed) {
        const { done, value } = await reader.read();
        if (done) break;
        buffer += decoder.decode(value, { stream: true }).replace(/\r\n/g, "\n");
        let sep;
        while ((sep = buffer.indexOf("\n\n")) !== -1) {
          const block = buffer.slice(0, sep);
          buffer = buffer.slice(sep + 2);
          dispatchBlock(block);
        }
      }
    } catch (err) {
      if (closed || err?.name === "AbortError") return;
      onError?.(err);
    }

    if (closed) return;
    attempt += 1;
    onStatus?.("reconnecting");
    const delay = Math.min(maxRetryMs, retryMs * Math.pow(2, Math.min(attempt - 1, 4)));
    retryTimer = setTimeout(pump, delay);
  }

  pump();

  return {
    close() {
      closed = true;
      if (retryTimer) clearTimeout(retryTimer);
      controller?.abort();
    },
    getLastCursor() {
      return lastID;
    },
  };
}
