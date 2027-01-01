// Insights: weekly reads at #/insights/efficiency and #/insights/evolution.
// This module owns the chrome (header, two-item switch, window buttons) and keeps those nodes for the life of the page;
// a section or window change only swaps the body, which fades in, and numbers morph in place (the old ones stay, dimmed, until the new arrive).
import { registerMessages, t } from '../lib/i18n.js';
import { messages as efficiencyMessages } from '../lib/messages/efficiency.js';
import { fmtPct, fmtUSD, fmtNum } from '../lib/format.js';
import { el, renderErrorState, renderPageHeader, renderSwitch } from '../lib/components.js';
import { cached } from '../lib/swr.js';
import { skeleton, whenSlow, tick } from '../lib/motion.js';
import { pullToRefresh } from '../lib/gesture.js';
import { sync } from '../lib/live.js';
import { WINDOWS, DEFAULT_DAYS, historyDays, allowedWindows } from '../lib/efficiency-window.js';
import * as efficiency from './efficiency.js';

registerMessages(efficiencyMessages);

const NAMES = ['efficiency', 'evolution'];
// How a ticking headline number prints; data-tick holds the number in the units its text shows.
const FORMAT = { pct: (v) => fmtPct(v / 100), usd: fmtUSD, ratio_per: (v) => fmtNum(v, 2), count: (v) => fmtNum(v, 0) };

const shells = new WeakMap();

const sectionOf = (ctx) => (ctx?.route?.params?.section === 'evolution' ? 'evolution' : 'efficiency');
const daysOf = (ctx) => {
  const d = Number(ctx?.route?.query?.get('days'));
  return WINDOWS.includes(d) ? d : null;
};
const hashOf = (s) => `#/insights/${s.section}${s.section === 'efficiency' && s.days != null && s.days !== DEFAULT_DAYS ? `?days=${s.days}` : ''}`;

export async function render(root, ctx = {}) {
  const s = { section: sectionOf(ctx), days: daysOf(ctx), seq: 0 };
  shells.set(root, s);

  s.nav = renderSwitch({
    label: t('insights.switchLabel'),
    role: 'nav',
    className: 'insights-switch',
    value: s.section,
    items: NAMES.map((name) => ({
      value: name,
      label: t(`shell.view.${name}`),
      href: `#/insights/${name}`,
      dataset: { sectionLink: name },
    })),
    onChange: (name) => {
      s.section = name;
      mark(s);
      history.pushState(null, '', hashOf(s)); // no hashchange: the chrome stays, only the body swaps
      show(root, ctx, 'section');
    },
  });
  s.windows = renderSwitch({
    label: t('efficiency.windowLabel'),
    role: 'radiogroup',
    size: 'sm',
    className: 'insights-window-switch',
    value: s.days,
    items: WINDOWS.map((d) => ({
      value: d,
      label: `${d}d`,
      dataset: { days: d },
    })),
    onChange: (d) => {
      s.days = d;
      mark(s);
      history.replaceState(null, '', hashOf(s));
      show(root, ctx, 'window');
    },
  });
  // windowNote states, in visible text (never only a button's title tooltip, SPEC §5.2 item 7),
  // which effective window is actually shown once the chosen/default one reaches further back
  // than the recorded history -- e.g. "last 7 days (all history)" when a 28d read answers from
  // only 7 days of ledger history.
  s.windowNote = el('span', { class: 'muted small window-note', 'data-key': 'window-note' });
  // Windows sit below the section switch so hiding them on Evolution never pulls the switch up under the finger.
  s.windowRow = el('div', { class: 'insights-windows row wrap', 'data-key': 'windows' }, s.windows.el, s.windowNote);
  s.body = el('div', { class: 'insights-body', 'data-key': 'body', 'aria-live': 'polite' });
  mark(s);
  s.windowRow.hidden = s.section !== 'efficiency';
  root.replaceChildren(renderPageHeader(t('shell.view.insights')), s.nav.el, s.windowRow, s.body);
  pullToRefresh(root, () => show(root, ctx, 'live'));
  const ready = show(root, ctx, 'first');
  if (ctx.waitForData) return ready;
}

// Browser Back/Forward between Efficiency and Evolution slides the switch in place without rebuilding the page.
export function followHash(root, ctx = {}) {
  const s = shells.get(root);
  if (!s) return false;
  const nextSection = sectionOf(ctx);
  const nextDays = nextSection === 'efficiency' ? daysOf(ctx) : s.days;
  if (s.section === nextSection && s.days === nextDays) return true;
  const mode = s.section !== nextSection ? 'section' : 'window';
  s.section = nextSection;
  s.days = nextDays;
  mark(s);
  show(root, ctx, mode);
  return true;
}

// A live tick (SSE) re-reads the shown section and morphs it in place.
export async function update(root, ctx = {}) {
  if (shells.has(root)) await show(root, ctx, 'live');
}

function mark(s) {
  s.nav.setValue(s.section);
  s.windows.setValue(s.days);
}

function replaceBody(s, next) {
  if (s.section !== 'efficiency' && s.windowRow.contains(document.activeElement)) {
    s.nav.items.get(s.section).focus({ preventScroll: true });
  }
  s.windowRow.hidden = s.section !== 'efficiency';
  if (s.section !== 'efficiency') s.windowNote.textContent = '';
  s.body.replaceChildren(next);
}

// Disable windows that extend past recorded history and select the largest available one.
function boundWindows(s, data) {
  if (s.section !== 'efficiency') return false;
  const span = historyDays(data?.view);
  const enabled = allowedWindows(span);
  const largestEnabled = enabled.at(-1);
  const reselected = !enabled.includes(s.days);
  if (reselected) s.days = s.days == null && enabled.includes(DEFAULT_DAYS) ? DEFAULT_DAYS : largestEnabled;
  const allHistory = span != null && span <= s.days;
  for (const days of WINDOWS) {
    const disabled = !enabled.includes(days);
    s.windows.setDisabled(days, disabled);
    s.windows.setTitle(days, disabled ? t('efficiency.windowBeyondHistory')
      : (days === s.days && allHistory) ? t('efficiency.windowLimitedToHistory', { days: span }) : '');
  }
  // The active window's own effective reach, stated once in visible text (never only a tooltip):
  // when it reaches further back than the recorded history, say so in the page itself rather than
  // leaving a reader to notice the number never changes across windows (SPEC §5.2 item 7).
  s.windowNote.textContent = allHistory ? t('efficiency.windowEffective', { days: span }) : '';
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
  // Every efficiency fetch starts the 60s clock for automatic refreshes,
  // so a live tick right after load does not issue a second request for the same numbers.
  if (s.section === 'efficiency') {
    const now = Date.now();
    if (mode === 'live' && s.lastEfficiencyFetch != null && now - s.lastEfficiencyFetch < EFFICIENCY_LIVE_REFRESH_MS) return;
    s.lastEfficiencyFetch = now;
  }
  const my = ++s.seq;
  const { section, body } = s;
  // The address can change before the router receives hashchange.
  const current = () => my === s.seq && (!ctx?.isCurrent ||
    (ctx.isCurrent(root) && location.hash.split('?')[0] === `#/insights/${section}`));
  const shown = body.firstElementChild?.dataset.view === section;
  const reselect = () => { mark(s); history.replaceState(null, '', hashOf(s)); };
  const failed = (err) => {
    if (current()) fail(s, ctx, err, () => show(root, ctx, 'retry'));
  };

  const load = async () => {
    let asOf;
    if (section === 'efficiency') {
      const goals = await efficiency.loadGoals();
      if (mode === 'first') asOf = goals.as_of;
      if (!current()) return null;
      if ((mode === 'first' || historyDays(goals) != null) && boundWindows(s, { view: goals })) reselect();
    }
    const { days } = s;
    const mod = section === 'evolution' ? await import('./evolution.js') : efficiency;
    if (section === 'evolution' && !current()) return null;
    // Evolution's data does not vary with the efficiency window, so it keeps one cache key instead
    // of a fresh one per `days` value — switching windows on efficiency must never cause Evolution
    // to refetch its own (multi-second) view.
    const { stale, fresh } = cached(`insights/${section}${section === 'efficiency' ? `/${days}` : ''}`, () => mod.fetchData(days, asOf));
    const draw = (data) => {
      if (!current()) return;
      if (boundWindows(s, data)) reselect();
      paint(s, mod, data, ctx);
    };
    body.setAttribute('aria-busy', 'true');
    if (shown && !stale && mode !== 'live') body.dataset.stale = ''; // previous numbers stay, dimmed
    const update = fresh.then(draw).catch(failed).finally(() => {
      if (!current()) return;
      body.removeAttribute('aria-busy');
      delete body.dataset.stale;
    });
    if (stale && mode !== 'live') draw(stale);
    else await update;
  };

  try {
    const showSkeleton = () => {
      if (!current() || body.firstElementChild?.dataset.view === section) return;
      const sk = el('div', { class: 'insights-skeleton', 'data-skeleton': '' }, skeleton('table'));
      replaceBody(s, sk);
      return () => sk.remove();
    };
    await (mode === 'first' && ctx.waitForData ? load() : whenSlow(load(), showSkeleton));
  } catch (err) {
    failed(err);
  }
}

function paint(s, mod, data, ctx) {
  const cur = s.body.firstElementChild;
  const next = mod.build(data, ctx, !cur?.dataset.view);
  if (cur?.dataset.view === next.dataset.view) return morph(cur, next);
  replaceBody(s, next);
  if (!cur?.dataset.view) return; // Expose the first result as soon as it is ready.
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
  ctx?.setFreshness?.();
  if (s.body.firstElementChild?.dataset.view === s.section) return ctx?.toast?.(t(`${s.section}.loadFailed`, { error: err.message || err }), 'danger');
  replaceBody(s, renderErrorState(t(`${s.section}.loadFailed`, { error: err.message || err }), retry));
}
