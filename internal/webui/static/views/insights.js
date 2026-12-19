// Insights: weekly reads at #/insights/efficiency and #/insights/evolution.
// This module owns the chrome (header, two-item switch, window buttons) and keeps those nodes for the life of the page;
// a section or window change only swaps the body, which fades in, and numbers morph in place (the old ones stay, dimmed, until the new arrive).
import { t } from '../lib/i18n.js';
import { fmtPct, fmtUSD, fmtNum } from '../lib/format.js';
import { el, renderPageHeader } from '../lib/components.js';
import { cached } from '../lib/swr.js';
import { skeleton, whenSlow, tick } from '../lib/motion.js';
import { pullToRefresh } from '../lib/gesture.js';
import { sync } from '../lib/live.js';
import * as efficiency from './efficiency.js';
import * as evolution from './evolution.js';

const SECTIONS = { efficiency, evolution };
const NAMES = Object.keys(SECTIONS);
// How a ticking headline number prints; data-tick holds the number in the units its text shows.
const FORMAT = { pct: (v) => fmtPct(v / 100), usd: fmtUSD, ratio_per: (v) => fmtNum(v, 2), count: (v) => fmtNum(v, 0) };

const shells = new WeakMap();

const sectionOf = (ctx) => (ctx?.route?.params?.section === 'evolution' ? 'evolution' : 'efficiency');
const daysOf = (ctx) => {
  const d = Number(ctx?.route?.query?.get('days'));
  return efficiency.WINDOWS.includes(d) ? d : efficiency.DEFAULT_DAYS;
};
const hashOf = (s) => `#/insights/${s.section}${s.section === 'efficiency' && s.days !== efficiency.DEFAULT_DAYS ? `?days=${s.days}` : ''}`;

export async function render(root, ctx = {}) {
  const s = { section: sectionOf(ctx), days: daysOf(ctx), seq: 0 };
  shells.set(root, s);

  s.windows = el('div', { class: 'btn-group row', role: 'group', 'aria-label': t('efficiency.windowLabel') },
    ...efficiency.WINDOWS.map((d) => el('button', {
      class: 'btn btn-sm btn-ghost', type: 'button', 'data-days': d,
      onclick: () => { s.days = d; mark(s); history.replaceState(null, '', hashOf(s)); show(root, ctx, 'window'); },
    }, `${d}d`)));
  // windowNote states, in visible text (never only a button's title tooltip, SPEC §5.2 item 7),
  // which effective window is actually shown once the chosen/default one reaches further back
  // than the recorded history -- e.g. "last 7 days (all history)" when a 28d read answers from
  // only 7 days of ledger history.
  s.windowNote = el('span', { class: 'muted small window-note', 'data-key': 'window-note' });
  s.mark = el('span', { class: 'switch-mark', 'aria-hidden': 'true' });
  s.nav = el('nav', { class: 'insights-switch', 'aria-label': t('insights.switchLabel') }, s.mark,
    ...NAMES.map((name) => el('a', {
      href: `#/insights/${name}`, 'data-section-link': name,
      onclick: (e) => {
        e.preventDefault();
        if (s.section === name) return;
        s.section = name;
        mark(s);
        history.pushState(null, '', hashOf(s)); // no hashchange: the chrome stays, only the body swaps
        show(root, ctx, 'section');
      },
    }, t(`shell.view.${name}`))));
  s.body = el('div', { class: 'insights-body', 'data-key': 'body', 'aria-live': 'polite' });
  mark(s);
  // Header is title + window switch only (SPEC §4.3): every other provenance line moves to each
  // section's own footer, so the verdict sentence sits near the page top.
  root.replaceChildren(renderPageHeader(t('shell.view.insights'), null, [s.windows, s.windowNote]), s.nav, s.body);
  pullToRefresh(root, () => show(root, ctx, 'live'));
  await show(root, ctx, 'first');
}

// A live tick (SSE) re-reads the shown section and morphs it in place.
export async function update(root, ctx = {}) {
  if (shells.has(root)) await show(root, ctx, 'live');
}

function mark(s) {
  s.nav.dataset.active = String(NAMES.indexOf(s.section));
  for (const a of s.nav.querySelectorAll('a')) {
    if (a.dataset.sectionLink === s.section) a.setAttribute('aria-current', 'page'); else a.removeAttribute('aria-current');
  }
  s.windows.hidden = s.section !== 'efficiency';
  if (s.section !== 'efficiency') s.windowNote.textContent = '';
  for (const b of s.windows.children) {
    const active = Number(b.dataset.days) === s.days;
    b.setAttribute('aria-pressed', String(active));
    // Roving tabindex: only the active window sits in the default Tab order. Tabbing a native
    // button into focus always draws its own focus ring, and every window button shares one
    // (identical) look for "pressed" and "focused" -- so without this, Tab could land on a window
    // that is not the active one and the page would show two buttons looking selected at once
    // (the focused one's ring, the active one's own highlight). Keeping every other button out of
    // sequential Tab order means Tab can only ever reach the one button that is already active.
    b.tabIndex = active ? 0 : -1;
  }
}

// Disable windows that extend past recorded history and select the largest available one.
function boundWindows(s, data) {
  const since = s.section === 'efficiency' ? data?.view?.history_since : null;
  const asOf = data?.view?.as_of;
  const historyDays = since && asOf ? Math.ceil((Date.parse(asOf) - Date.parse(since)) / 86400000) : null;
  const cap = historyDays != null ? Math.max(historyDays, efficiency.WINDOWS[0]) : null;
  const enabled = cap == null ? efficiency.WINDOWS : efficiency.WINDOWS.filter((d) => d <= cap);
  const largestEnabled = enabled[enabled.length - 1];
  const limited = cap != null && largestEnabled < efficiency.WINDOWS[efficiency.WINDOWS.length - 1];
  const reselected = cap != null && s.days > cap;
  if (reselected) s.days = largestEnabled;
  for (const b of s.windows.children) {
    const days = Number(b.dataset.days);
    const disabled = cap != null && days > cap;
    b.disabled = disabled;
    b.title = disabled ? t('efficiency.windowBeyondHistory')
      : (days === s.days && limited && days === largestEnabled) ? t('efficiency.windowLimitedToHistory', { days: historyDays }) : '';
  }
  // The active window's own effective reach, stated once in visible text (never only a tooltip):
  // when it reaches further back than the recorded history, say so in the page itself rather than
  // leaving a reader to notice the number never changes across windows (SPEC §5.2 item 7).
  if (s.section === 'efficiency') {
    s.windowNote.textContent = limited && largestEnabled === s.days ? t('efficiency.windowEffective', { days: historyDays }) : '';
  }
  return reselected;
}

// Efficiency refreshes at most once per 60s on a live tick (live-budget requirement 6): the
// server's own Efficiency cache (see cachedEfficiencyView, internal/kernel/queries.go) already
// recomputes a window at most that often, so refetching on every live event (every ~8s on a busy
// ledger) bought nothing but repeat requests for the same cached answer.
const EFFICIENCY_LIVE_REFRESH_MS = 60000;

// Resolve the history bound before starting the efficiency request, then paint cached or fresh data.
async function show(root, ctx, mode) {
  const s = shells.get(root);
  // Every efficiency fetch (first load, window or section change included) starts the 60s clock,
  // so a live tick right after load does not issue a second request for the same numbers.
  if (s.section === 'efficiency') {
    const now = Date.now();
    if (mode === 'live' && s.lastEfficiencyFetch != null && now - s.lastEfficiencyFetch < EFFICIENCY_LIVE_REFRESH_MS) return;
    s.lastEfficiencyFetch = now;
  }
  const my = ++s.seq;
  const { section, body } = s;
  if (section === 'efficiency') {
    const goals = await efficiency.loadGoals();
    if (my !== s.seq) return;
    if (boundWindows(s, { view: goals })) { mark(s); history.replaceState(null, '', hashOf(s)); }
  }
  const { days } = s;
  const mod = SECTIONS[section];
  // Evolution's data does not vary with the efficiency window, so it keeps one cache key instead
  // of a fresh one per `days` value — switching windows on efficiency must never cause Evolution
  // to refetch its own (multi-second) view.
  const { stale, fresh } = cached(`insights/${section}${section === 'efficiency' ? `/${days}` : ''}`, () => mod.fetchData(days));
  const current = () => my === s.seq;
  const shown = body.firstElementChild?.dataset.view === section;
  const reselect = () => { mark(s); history.replaceState(null, '', hashOf(s)); };

  try {
    if (stale && mode !== 'live') {
      if (boundWindows(s, stale)) reselect();
      paint(s, mod, stale, ctx);
    } else if (!shown && !stale) {
      const slow = (p) => whenSlow(p, () => {
        const sk = el('div', { class: 'insights-skeleton', 'data-skeleton': '' }, skeleton('table'));
        body.replaceChildren(sk);
        return () => sk.remove();
      });
      await slow(fresh.catch(() => null)); // the real outcome is read below
    }
    body.setAttribute('aria-busy', 'true');
    if (shown && !stale && mode !== 'live') body.dataset.stale = ''; // previous numbers stay, dimmed
    const data = await fresh;
    if (current()) {
      if (boundWindows(s, data)) reselect();
      paint(s, mod, data, ctx);
    }
  } catch (err) {
    if (current()) fail(s, ctx, err, () => show(root, ctx, 'live'));
  } finally {
    if (current()) {
      body.removeAttribute('aria-busy');
      delete body.dataset.stale;
    }
  }
}

function paint(s, mod, data, ctx) {
  const next = mod.build(data, ctx);
  const cur = s.body.firstElementChild;
  if (cur?.dataset.view === next.dataset.view) return morph(cur, next);
  s.body.replaceChildren(next);
  s.body.classList.remove('insights-fade');
  void s.body.offsetWidth;
  s.body.classList.add('insights-fade'); // 120ms cross-fade, opacity only
}

// morph keeps every live node (scroll, focus, open state) and lets the headline numbers count to their new values.
function morph(live, next) {
  const ticks = [];
  for (const n of next.querySelectorAll('[data-tick]')) {
    const old = live.querySelector(`[data-tick-key="${n.dataset.tickKey}"]`);
    if (!old || old.dataset.tick === n.dataset.tick) continue;
    ticks.push([old, Number(n.dataset.tick), n.dataset.tickKind]);
    n.textContent = old.textContent; // sync sees no change; tick() animates it instead
    n.dataset.tick = old.dataset.tick;
  }
  sync(live, next);
  for (const [node, to, kind] of ticks) {
    node.dataset.tick = String(to);
    tick(node, to, { dur: 400, format: FORMAT[kind] });
  }
}

// An error replaces only the body, in place, with the reason and Retry; a good page already shown is kept.
function fail(s, ctx, err, retry) {
  if (s.body.firstElementChild?.dataset.view === s.section) return ctx?.toast?.(t(`${s.section}.loadFailed`, { error: err.message || err }), 'error');
  s.body.replaceChildren(el('div', { class: 'error-state', role: 'alert' },
    el('span', {}, t(`${s.section}.loadFailed`, { error: err.message || err })), ' ',
    el('button', { class: 'btn btn-sm', type: 'button', 'data-action': 'retry', onclick: retry }, t('common.retry'))));
}
