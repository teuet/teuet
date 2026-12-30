// A locale-aware wrapper around format.js's fmtRelative. format.js stays fixed English (other
// callers, and the CLI mirror, depend on that exact shape); this module renders the same
// quantity through t() so a view that must speak the active language can (SPEC zh parity --
// "relative times stay English" was the gap: a label could be translated while the clock next
// to it never was).
import { fmtRelative, fmtDurationSec } from "./format.js";
import { t } from "./i18n.js";

const UNIT_NAMES = { s: "seconds", m: "minutes", h: "hours", d: "days" };

export function elapsedText(seconds) {
  return fmtDurationSec(seconds).replace(/(\d+)([smhd])/g, (_, n, unit) =>
    t(`time.unit.${UNIT_NAMES[unit]}`, { n }));
}

// splitRelative pulls the quantity and unit out of fmtRelative's "{n}{unit}[ ago]" / "in {n}{unit}"
// shape. Returns null for "just now" and "unknown", which callers handle as their own whole phrase.
function splitRelative(raw) {
  const future = raw.startsWith("in ");
  const body = future ? raw.slice(3) : raw.replace(/\s*ago$/, "");
  const m = body.match(/^(\d+)([smhd])$/);
  return m ? { n: Number(m[1]), unit: UNIT_NAMES[m[2]], future } : null;
}

// agoText is the full phrase -- "3h ago", "in 3h", "just now" -- in the active language.
export function agoText(ts, now) {
  const raw = fmtRelative(ts, now);
  if (raw === "just now") return t("time.justNow");
  if (raw === "unknown") return t("time.unknown");
  const parts = splitRelative(raw);
  if (!parts) return raw;
  return t(parts.future ? `time.in.${parts.unit}` : `time.ago.${parts.unit}`, { n: parts.n });
}

// durationText is the bare quantity, with no "ago"/"in" of its own, for callers that build their
// own surrounding sentence ("hosted on X, up {time}"). Embedding this inside another "... {time}
// ago" template would double up the word; use agoText there instead.
export function durationText(ts, now) {
  const raw = fmtRelative(ts, now);
  if (raw === "just now") return t("time.justNow");
  if (raw === "unknown") return t("time.unknown");
  const parts = splitRelative(raw);
  if (!parts) return raw.replace(/^in |\s*ago$/g, "");
  return t(`time.unit.${parts.unit}`, { n: parts.n });
}
