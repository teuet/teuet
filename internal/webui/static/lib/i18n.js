// Dependency-free i18n: one catalog assembled from per-area modules in ./messages.
// Each module exports `messages = { key: { en, zh } }`; keys are namespaced by area ("shell.", "common.", ...).
// Shared areas load with the shell; view- and sheet-specific areas register themselves when imported.

import { messages as common } from "./messages/common.js";
import { messages as shell } from "./messages/shell.js";
import { messages as dossier } from "./messages/dossier.js";
import { messages as reasons } from "./messages/reasons.js";
import { messages as attention } from "./messages/attention.js";

export const LANGS = ["en", "zh"];
const STORAGE_KEY = "teuet.lang";

// Share the catalog across module URL variants (e.g. versioned vs bare imports in test harnesses).
const shared = (globalThis.__teuetI18n ??= {
  catalog: {},
  reasonsBySentence: new Map(),
  reasonTemplates: [],
  indexedReasons: new Set(),
});
const { catalog, reasonsBySentence, reasonTemplates, indexedReasons } = shared;
const listeners = new Set();

// registerMessages merges an area's dictionary into the catalog and indexes any
// reason.* sentence templates it brings, so L0 sentences translate as soon as the area loads.
export function registerMessages(dict) {
  if (!dict) return;
  for (const [key, entry] of Object.entries(dict)) {
    catalog[key] = entry;
    if (!key.startsWith("reason.") || indexedReasons.has(key) || !entry?.en) continue;
    indexedReasons.add(key);
    const { en } = entry;
    if (!en.includes("{")) {
      reasonsBySentence.set(en, key);
      continue;
    }
    const pattern = en.replace(/[.*+?^$()|[\]\\]/g, "\\$&")
      .replace(/\{(\w+)\}/g, (_, name) => {
        const value = { title: ".+", root: ".+", model: ".+", details: ".+",
          counts: "\\d+ runs?(?: and \\d+ supervisor sessions?)?|\\d+ supervisor sessions?",
          causes: "[^:]+", date: "[0-9-]+ [0-9:]+ UTC", tier: "[a-zA-Z]+", detection: "[^()]+" }[name] || "\\d+";
        return "(?<" + name + ">" + value + ")";
      });
    reasonTemplates.push([key, new RegExp("^" + pattern + "$")]);
  }
}

for (const base of [common, shell, dossier, reasons, attention]) registerMessages(base);

function initialLang() {
  try {
    const saved = localStorage.getItem(STORAGE_KEY);
    if (LANGS.includes(saved)) return saved;
  } catch {
    // Storage may be unavailable (privacy mode); fall through to the browser default.
  }
  return String(globalThis.navigator?.language || "").toLowerCase().startsWith("zh") ? "zh" : "en";
}

let lang = initialLang();

export function getLang() {
  return lang;
}

export function setLang(next) {
  if (!LANGS.includes(next) || next === lang) return;
  lang = next;
  try {
    localStorage.setItem(STORAGE_KEY, next);
  } catch {
    // Persistence is best effort.
  }
  for (const fn of listeners) fn(lang);
}

export function onLangChange(fn) {
  listeners.add(fn);
  return () => listeners.delete(fn);
}

export function hasMessage(key) {
  return key in catalog;
}

function translateSingleReason(raw) {
  if (hasMessage("reason." + raw)) return { text: t("reason." + raw), matched: true };
  if (reasonsBySentence.has(raw)) return { text: t(reasonsBySentence.get(raw)), matched: true };
  for (const [key, pattern] of reasonTemplates) {
    const match = pattern.exec(raw);
    if (!match) continue;
    const params = { ...match.groups };
    if (params.counts && lang === "zh") {
      params.counts = params.counts.split(" and ").map((group) => {
        const [n, kind] = group.split(" ");
        return t(kind === "run" || kind === "runs" ? "reason.unpriced_runs" : "reason.unpriced_sessions", { n });
      }).join("和");
      params.details = params.details.split(", ").map(translateReason).join(t("common.listSep"));
    }
    if (params.tier && hasMessage("tier." + params.tier)) params.tier = t("tier." + params.tier);
    if (params.detection) {
      const detail = translateReason(params.detection);
      if (lang !== "en" && detail === params.detection) return { text: raw, matched: false };
      params.detection = detail;
    }
    if (params.causes) {
      const detail = translateReason(params.causes);
      if (lang !== "en" && detail === params.causes) return { text: raw, matched: false };
      params.causes = detail;
    }
    return { text: t(key, params), matched: true };
  }
  return { text: raw, matched: false };
}

// reasonParts splits a joined cost/reason note into clauses without breaking a single
// sentence template or detaching counted causes from a "missing shared ...: " prefix.
export function reasonParts(raw) {
  const s = String(raw || "");
  if (!s) return [];
  if (translateSingleReason(s).matched) return [s];
  const rawParts = s.split(", ");
  if (rawParts.length === 1) return [s];
  const merged = [];
  for (const part of rawParts) {
    if (merged.length && /\(\d+\)$/.test(part) && !part.includes(": ") && /^missing shared [^:]+: /.test(merged[merged.length - 1])) {
      merged[merged.length - 1] += ", " + part;
    } else {
      merged.push(part);
    }
  }
  if (merged.length === 1) return merged;
  return merged.some((p) => translateSingleReason(p).matched) ? merged : [s];
}

export function translateReason(raw) {
  const s = String(raw || "");
  const single = translateSingleReason(s);
  if (single.matched) return single.text;
  const parts = reasonParts(s);
  if (parts.length === 1) return s;
  const allCounted = parts.every((p) => /\(\d+\)$/.test(p));
  const results = parts.map((p) => translateSingleReason(p));
  // Keep an arbitrary list of counted causes verbatim if any cause is unknown.
  if (allCounted && results.some((r) => !r.matched)) return s;
  return results.map((r) => r.text).join(t("common.listSep"));
}

// t returns the active-language message with {name} placeholders filled from params,
// falling back to English, then to the key itself. Unknown placeholders are left as written.
export function t(key, params = {}) {
  const entry = catalog[key];
  const text = entry?.[lang] ?? entry?.en ?? key;
  return text.replace(/\{(\w+)\}/g, (whole, name) => (name in params ? String(params[name]) : whole));
}
