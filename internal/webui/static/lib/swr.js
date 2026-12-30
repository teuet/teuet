// Stale-while-revalidate cache: memory plus sessionStorage, keyed by view and signed-in principal.
// cached() hands back what is stored (or null) at once and a promise for fresh data; large values stay in memory only.

const SEP = "\u0001";
const MAX_STORED = 1 << 20; // bytes of JSON allowed into sessionStorage
const memory = new Map();
const pending = new Map();
let principal = "";

// setPrincipal scopes every later read and write to the signed-in principal.
export function setPrincipal(id) {
  principal = String(id ?? "");
}

const store = () => {
  try {
    return globalThis.sessionStorage ?? null;
  } catch {
    return null;
  }
};
const fullKey = (key) => `swr${SEP}${principal}${SEP}${key}`;

export function read(key) {
  const k = fullKey(key);
  if (memory.has(k)) return memory.get(k);
  try {
    const raw = store()?.getItem(k);
    if (raw != null) {
      const value = JSON.parse(raw);
      memory.set(k, value);
      return value;
    }
  } catch { /* unreadable entry counts as a miss */ }
  return null;
}

function write(key, value) {
  const k = fullKey(key);
  memory.set(k, value);
  try {
    const raw = JSON.stringify(value);
    if (raw.length <= MAX_STORED) store()?.setItem(k, raw);
    else store()?.removeItem(k);
  } catch { /* quota or serialisation: memory copy still serves */ }
}

export function cached(key, fetcher) {
  const stale = read(key);
  const k = fullKey(key);
  let fresh = pending.get(k);
  if (!fresh) {
    fresh = Promise.resolve().then(fetcher).then((value) => {
      write(key, value);
      return value;
    }).finally(() => pending.delete(k));
    pending.set(k, fresh);
  }
  return { stale, fresh };
}

// invalidate drops every entry whose key starts with prefix, for all principals.
export function invalidate(prefix) {
  const match = (k) => k.startsWith(`swr${SEP}`) && k.split(SEP).slice(2).join(SEP).startsWith(prefix);
  for (const k of [...memory.keys()]) if (match(k)) memory.delete(k);
  const s = store();
  if (!s) return;
  try {
    for (const k of Object.keys(s)) if (match(k)) s.removeItem(k);
  } catch { /* storage unavailable */ }
}
