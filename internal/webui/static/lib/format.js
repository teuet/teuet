// Pure display formatting helpers (no business-state derivation; SPEC §1.3 K4).

const ZERO_YEAR_PREFIX = "0001-01-01";

export function parseDate(ts) {
  if (!ts) return null;
  if (ts instanceof Date) return Number.isNaN(ts.getTime()) ? null : ts;
  if (typeof ts === "string" && ts.startsWith(ZERO_YEAR_PREFIX)) return null;
  const d = new Date(ts);
  return Number.isNaN(d.getTime()) ? null : d;
}

export function shortID(id) {
  if (id === undefined || id === null || id === "") return "—";
  const s = String(id);
  return s.length <= 8 ? s : s.slice(-8);
}

// Node and pool IDs are the only ones a human can choose directly, so this is
// the one place that checks for the "id-" prefix marking an opaque,
// system-generated ID (see domain.IDGenerator on the Go side) before
// shortening: every other entity's ID is always generated, and uses shortID.
export function nodeDisplayID(id) {
  if (id === undefined || id === null || id === "") return "—";
  const s = String(id);
  return s.startsWith("id-") ? shortID(s) : s;
}

export function shortHash(hash) {
  if (hash === undefined || hash === null || hash === "") return "—";
  const s = String(hash).replace(/^cas:sha256:/, "");
  return s.length <= 12 ? s : s.slice(0, 12);
}

let zoneFormat;

// zoneAbbr is the viewer's own time zone, short form ("GMT+8", "UTC", "EST"): every absolute time in the
// app reads in this same zone, with this same label, so a reader is never left guessing whether a stamp is
// local or UTC (SPEC review: mixed zones across views).
export function zoneAbbr(d = new Date()) {
  zoneFormat ??= new Intl.DateTimeFormat("en-US", { timeZoneName: "short" });
  const part = zoneFormat.formatToParts(d).find((p) => p.type === "timeZoneName");
  return part?.value || "";
}

export function fmtTime(ts) {
  const d = parseDate(ts);
  if (!d) return "—";
  const pad = (n) => String(n).padStart(2, "0");
  const zone = zoneAbbr(d);
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ` +
    `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}${zone ? " " + zone : ""}`;
}

// Demo health supplies a fixed reference for ages and reporting windows.
let snapshotTime;
export const getSnapshotTime = () => snapshotTime;
export function setSnapshotTime(ts) {
  snapshotTime = parseDate(ts);
}

export function fmtRelative(ts, now = snapshotTime) {
  const d = parseDate(ts);
  if (!d) return "unknown";
  const ref = parseDate(now) || new Date();
  let diffMs = ref.getTime() - d.getTime();
  const future = diffMs < 0;
  if (future) diffMs = -diffMs;

  // A scan can finish just after the demo snapshot clock.
  if (diffMs < 1000 || (future && diffMs <= 60000)) return "just now";
  const sec = Math.floor(diffMs / 1000);
  let qty;
  if (sec < 60) qty = `${sec}s`;
  else if (sec < 3600) qty = `${Math.floor(sec / 60)}m`;
  else if (sec < 86400) qty = `${Math.floor(sec / 3600)}h`;
  else qty = `${Math.floor(sec / 86400)}d`;
  return future ? `in ${qty}` : `${qty} ago`;
}

export function fmtUSD(amount) {
  if (amount === undefined || amount === null || amount === "") return "—";
  const n = Number(amount);
  if (!Number.isFinite(n)) return "—";
  return n < 0 ? `-$${Math.abs(n).toFixed(2)}` : `$${n.toFixed(2)}`;
}

export function fmtPct(fraction, digits = 1) {
  if (fraction === undefined || fraction === null || fraction === "") return "—";
  const n = Number(fraction);
  if (!Number.isFinite(n)) return "—";
  return `${(n * 100).toFixed(digits)}%`;
}

const numberFormats = new Map();

export function fmtNum(value, digits) {
  if (value === undefined || value === null || value === "") return "—";
  const n = Number(value);
  if (!Number.isFinite(n)) return "—";
  const places = typeof digits === "number" ? digits : undefined;
  let format = numberFormats.get(places);
  if (!format) {
    const options = places === undefined
      ? { maximumFractionDigits: 2 }
      : { minimumFractionDigits: places, maximumFractionDigits: places };
    numberFormats.set(places, (format = new Intl.NumberFormat("en-US", options)));
  }
  return format.format(n);
}

export function fmtDurationSec(seconds) {
  if (seconds === undefined || seconds === null || seconds === "") return "—";
  const n = Number(seconds);
  if (!Number.isFinite(n) || n < 0) return "—";
  const total = Math.round(n);
  if (total < 60) return `${total}s`;
  const days = Math.floor(total / 86400);
  const hours = Math.floor((total % 86400) / 3600);
  const mins = Math.floor((total % 3600) / 60);
  const secs = total % 60;
  if (days > 0) return hours > 0 ? `${days}d ${hours}h` : `${days}d`;
  if (hours > 0) return mins > 0 ? `${hours}h ${mins}m` : `${hours}h`;
  return secs > 0 ? `${mins}m ${secs}s` : `${mins}m`;
}

export function isHuman(me) {
  return me?.auth?.principal?.kind === "human";
}

export function principalId(me) {
  return me?.auth?.principal?.id || me?.auth?.owner || "";
}
