// Dependency-free i18n: one catalog assembled from per-area modules in ./messages.
// Each module exports `messages = { key: { en, zh } }`; keys are namespaced by area ("shell.", "common.", ...).

import { messages as common } from "./messages/common.js";
import { messages as shell } from "./messages/shell.js";
import { messages as now } from "./messages/now.js";
import { messages as dossier } from "./messages/dossier.js";
import { messages as activity } from "./messages/activity.js";
import { messages as efficiency } from "./messages/efficiency.js";
import { messages as evolution } from "./messages/evolution.js";
import { messages as reasons } from "./messages/reasons.js";
import { messages as actions } from "./messages/actions.js";
import { messages as attention } from "./messages/attention.js";
import { messages as work } from "./messages/work.js";
import { messages as detail } from "./messages/detail.js";
import { messages as join } from "./messages/join.js";

export const LANGS = ["en", "zh"];
const STORAGE_KEY = "teuet.lang";

const catalog = Object.assign({}, common, shell, now, dossier, activity, efficiency, evolution, reasons, actions, attention, work, detail, join);
const listeners = new Set();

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

// L0 also sends complete sentences. Match the whole English template and pass
// its values through the same catalog as coded reasons.
const reasonsBySentence = new Map();
const reasonTemplates = [];
for (const [key, { en }] of Object.entries(catalog)) {
  if (!key.startsWith("reason.")) continue;
  if (!en.includes("{")) {
    reasonsBySentence.set(en, key);
    continue;
  }
  const pattern = en.replace(/[.*+?^$()|[\]\\]/g, "\\$&")
    .replace(/\{(\w+)\}/g, (_, name) => {
      const value = { title: ".+", date: "[0-9-]+ [0-9:]+ UTC", tier: "[a-zA-Z]+", detection: "[^()]+" }[name] || "\\d+";
      return "(?<" + name + ">" + value + ")";
    });
  reasonTemplates.push([key, new RegExp("^" + pattern + "$")]);
}

export function translateReason(raw) {
  if (hasMessage("reason." + raw)) return t("reason." + raw);
  if (lang === "en") return raw;
  if (reasonsBySentence.has(raw)) return t(reasonsBySentence.get(raw));
  for (const [key, pattern] of reasonTemplates) {
    const match = pattern.exec(raw);
    if (!match) continue;
    const params = match.groups;
    if (params.tier && hasMessage("tier." + params.tier)) params.tier = t("tier." + params.tier);
    if (params.detection) {
      const detail = translateReason(params.detection);
      if (detail === params.detection) return raw;
      params.detection = detail;
    }
    return t(key, params);
  }
  // Cost failures can be an arbitrary list of counted causes. Keep the
  // original sentence if any cause is unknown.
  const parts = raw.split(", ");
  if (parts.length === 1 || !parts.every(part => /\(\d+\)$/.test(part))) return raw;
  const translated = parts.map(translateReason);
  return translated.some((part, i) => part === parts[i]) ? raw : translated.join("，");
}

// t returns the active-language message with {name} placeholders filled from params,
// falling back to English, then to the key itself. Unknown placeholders are left as written.
export function t(key, params = {}) {
  const entry = catalog[key];
  const text = entry?.[lang] ?? entry?.en ?? key;
  return text.replace(/\{(\w+)\}/g, (whole, name) => (name in params ? String(params[name]) : whole));
}
