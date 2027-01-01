// Activity: reverse-chronological feed (grouped by day, filterable, live-patched) plus Decisions.
import * as api from '../lib/api.js';
import { getTeam } from '../lib/api.js';
import { isHuman, shortID, fmtTime, zoneAbbr } from '../lib/format.js';
import { agoText } from "../lib/time.js";
import { patchList, sync } from '../lib/live.js';
import { t, getLang, registerMessages } from '../lib/i18n.js';
import { messages as activityMessages } from '../lib/messages/activity.js';
registerMessages(activityMessages);
import { cached, setPrincipal } from '../lib/swr.js';
import { animate, reduced, reveal, skeleton, whenSlow } from '../lib/motion.js';
import { hoverIntent, pullToRefresh } from '../lib/gesture.js';
import {
  el, principal, renderErrorState, renderStatusPill, renderTonePill, renderPageHeader, renderAwaitingHuman,
  renderWorkRow, renderEvidenceInset, renderSectionHeader, renderSwitch, handleChildren,
} from '../lib/components.js';

const SHOW = 40; // lines shown before "Earlier"
const HANDLES_SHOWN = 3;
const SCROLLED = 200; // px; below this a new line may push content down
const SECTIONS = ['feed', 'decisions'];
const MERGE_WINDOW_MS = 60 * 60 * 1000; // a burst folds same-item lines within this window, same day
const CONFIRMATION_KINDS = new Set(['landed', 'approve_landed']);
const GOAL_KINDS = new Set(['goal_acceptance']);
// Both confirmation kinds use the same verb.
const VERB_ALIAS = { approve_landed: 'landed' };
const FILTERS = ['all', 'landed', 'decisions', 'goals'];
const WEEKDAYS = ['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat'];
const ZH_WEEKDAYS = ['周日', '周一', '周二', '周三', '周四', '周五', '周六'];
const MONTHS = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec'];

// categoryOfKind sorts a recorded kind into one of the four filter buckets.
function categoryOfKind(kind) {
  if (CONFIRMATION_KINDS.has(kind)) return 'landed';
  if (GOAL_KINDS.has(kind)) return 'goals';
  return 'decisions';
}

// GLYPH_BY_KIND gives every decision kind its own glyph, so two different kinds of event — e.g. a priority
// bump and a plain note — never share one mark on the page (SPEC review: Noted and priorities changed both
// read ◆). ◆ remains only as the fallback for a kind this map has never heard of.
const GLYPH_BY_KIND = {
  reject: '✕',
  landed: '✓', approve_landed: '✓',
  finding_acted: '⚑', finding_dismissed: '⚑',
  goal_acceptance: '✎', approach: '✎',
  priority: '⇅',
  cancel: '⊘',
  reactivate: '↻',
  approve: '☑',
  modify: '✏',
  close: '●',
  reopen: '◐',
  move: '⇄',
  renumber: '№',
  park: '⏸',
  info: 'ℹ',
  known: '§',
};

// glyphFor is the one-column kind glyph the design calls for (SPEC §4.1 lists landed ✓, goal revised ✎,
// finding ⚑, rejected ✕; GLYPH_BY_KIND extends the same rule to every other kind the feed renders).
function glyphFor(kind) {
  return GLYPH_BY_KIND[kind] || '◆';
}

function principalText(p) {
  return p?.id || p?.kind ? principal(p) : '—';
}

const list = (v) => (Array.isArray(v) ? v : []);
const shells = new WeakMap(); // outer root -> { ctx, section, nav, body, feed: {...} | null }

// Drop empty fields so an inset shows only what the kernel recorded.
const record = (fields) => Object.fromEntries(Object.entries(fields).filter(([, v]) => v !== undefined && v !== null && v !== '' && !(Array.isArray(v) && v.length === 0)));

// Parts joined by a quiet separator; falsy parts are skipped.
function meta(...parts) {
  const out = [];
  for (const p of parts.filter(Boolean)) {
    if (out.length) out.push(' · ');
    out.push(p);
  }
  return el('span', {}, ...out);
}

const when = (ts, asOf) => el('span', { title: fmtTime(ts) }, agoText(ts, asOf));
const mono = (v) => el('span', { class: 'mono' }, v);

// unpagePage replaces one TeamView history field with its own page's items (the server's capped
// first screen, SPEC §14.1), keeping the page's total and next_cursor alongside it under
// "<field>Page" for callers that want to fetch further pages ("Show more").
function unpagePage(view, field) {
  const page = view[field] || {};
  view[field] = list(page.items);
  view[field + 'Page'] = { total: page.total || 0, nextCursor: page.next_cursor || '' };
}

// Pagination changes the feed's copy, leaving the cached TeamView intact for Fleet.
function feedData(team) {
  const view = { ...team };
  for (const field of ['steers', 'decisions', 'relayed_verdicts']) unpagePage(view, field);
  return { view };
}

async function loadMoreDecisions(st, button) {
  const cursor = st.data.view.decisionsPage?.nextCursor;
  if (!cursor || st.loading) return;
  st.loading = button.disabled = true;
  button.setAttribute('aria-busy', 'true');
  button.textContent = t('common.loading');
  try {
    const more = await getTeam({ cursors: { decisions: cursor } });
    const view = st.data.view;
    if (view.decisionsPage?.nextCursor !== cursor) return;
    unpagePage(more, 'decisions');
    view.decisions = view.decisions.concat(more.decisions);
    view.decisionsPage = more.decisionsPage;
    patchFeed(st);
  } catch (err) {
    st.ctx?.toast?.(t('activity.loadFailed', { error: err?.message || err }), 'danger');
  } finally {
    st.loading = button.disabled = false;
    button.removeAttribute('aria-busy');
    button.textContent = t('team.decisions.showMore');
  }
}

// --- the feed ---

const scrolled = () => Math.max(window.scrollY || 0, document.getElementById('view-root')?.scrollTop || 0);
// Day headers and line times share the viewer's local zone, so a 00:30 line sits under its own local day.
const pad2 = (n) => String(n).padStart(2, '0');
const dayOf = (at) => { const d = new Date(at); return `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())}`; };
// clockOf always carries its own zone abbreviation: a bare "09:05" reads as local time with no way to tell,
// the same gap that left Activity's clock looking like a different rule from Insights/Evolution's UTC-labelled
// stamps (SPEC review: mixed zones). One rule everywhere: local time, zone shown.
const clockOf = (at) => { const d = new Date(at); const zone = zoneAbbr(d); return `${pad2(d.getHours())}:${pad2(d.getMinutes())}${zone ? ' ' + zone : ''}`; };

// gotoItem moves the hash to the item without letting the app's hashchange router tear the current page down: a
// history push changes the URL silently, so by the time the panel's own openItem looks at location.hash it
// already matches and does nothing further (K4: the client renders, it does not re-route itself off the page).
function gotoItem(ctx, handle) {
  const href = `#/work/${encodeURIComponent(handle)}`;
  if (window.location.hash !== href) history.pushState(null, '', href);
  import('../lib/item-detail.js').then((m) => m.openItem(ctx, handle), () => ctx?.navigate?.(href));
}

function handleLink(ctx, item) {
  const handle = item.handle || item.dossier_id;
  if (!handle) return null;
  const href = `#/work/${encodeURIComponent(handle)}`;
  const a = el('a', { class: 'link mono feed-handle', href, 'data-handle': handle }, ...handleChildren(item.handle || shortID(item.dossier_id)));
  a.addEventListener('click', (e) => {
    if (e.defaultPrevented || e.button || e.metaKey || e.ctrlKey || e.shiftKey) return;
    e.preventDefault();
    gotoItem(ctx, handle);
  });
  hoverIntent(a, { open: 150, onOpen: () => import('../lib/item-detail.js').then((m) => m.prefetchItem(ctx, handle), () => {}) });
  return a;
}

// itemLine is one item's own line: an optional leading glyph (or glyph-width spacer, for alignment), the handle
// and its title (falling back to the steer summary text when the item is not on the Board, e.g. an Objective).
// The three are separate grid cells (feed.css: row-list grid + subgrid), not flex items spaced by inserted text,
// so a handle's column lines up across every entry regardless of a neighbouring entry's longer or shorter
// handle; each cell after the first still opens with a literal space so the merged line still reads as a plain
// sentence to a test (or a screen reader) that only looks at textContent.
function itemLine(ctx, it, glyphChild, isKnown = false) {
  if (isKnown) {
    const text = (it.text || '').replace(/\s+/g, ' ').trim();
    const titleSpan = text ? el('span', { class: 'feed-title-wrap muted' }, ' ' + text) : null;
    return el('div', { class: 'feed-item-line' }, ...[glyphChild, titleSpan].filter(Boolean));
  }
  const title = (it.title || it.text || '').replace(/\s+/g, ' ').trim();
  const handle = handleLink(ctx, it);
  if (handle) handle.prepend(' ');
  const titleSpan = title ? el('span', { class: 'feed-title muted' }, ' ' + title) : null;
  return el('div', { class: 'feed-item-line' }, ...[glyphChild, handle, titleSpan].filter(Boolean));
}

const glyphSpacer = () => el('span', { class: 'feed-glyph', 'aria-hidden': 'true' });

// toggleExpand opens a multi-item entry in place to its remaining items (those not already on screen), each with
// its own handle and title; a second click folds it back. The expansion is appended inside .feed-entry-main (the
// column row1/row2 already stack in), never as a sibling of it, so it drops below the verb/time line instead of
// becoming a second flex column beside it; the "+N more" link that opened it hides until it is folded back, so
// there is never a visible way to "open" an already-open entry a second time (SPEC review: a-d-more.png).
function toggleExpand(node, ctx, items, isKnown = false, open) {
  const main = node.querySelector('.feed-entry-main');
  const more = node.querySelector('.feed-more');
  const existing = main.querySelector('.feed-expand');
  if (open === undefined) open = !existing || existing.dataset.closing === '1';
  if (!open && existing) {
    existing.dataset.closing = '1';
    node.setAttribute('aria-expanded', 'false');
    more?.removeAttribute('hidden');
    reveal(existing, false, { onEnd: () => { if (existing.dataset.closing === '1') existing.remove(); } });
    return;
  }
  const next = el('div', { class: 'feed-expand stack-xs', hidden: !existing }, ...items.map((it) => itemLine(ctx, it, glyphSpacer(), isKnown)));
  const box = existing || next;
  if (existing) sync(existing, next);
  delete box.dataset.closing;
  if (!existing) main.appendChild(box);
  node.setAttribute('aria-expanded', 'true');
  more?.setAttribute('hidden', '');
  reveal(box, true);
}

// categoriesOf is every filter bucket a burst's raw decisions touch -- never just the newest member's bucket, so
// a burst that merges a goal change into a later landing (or an approval that lands) still counts under every
// filter an event inside it belongs to, matching the day header's per-event tally.
function categoriesOf(burst) {
  return new Set(burst.decisions.map((d) => categoryOfKind(d.kind)));
}

// burstsOf folds consecutive (newest-first) single-item lines that name the same item, the same day, within
// MERGE_WINDOW_MS of the burst's newest member, into one burst. A multi-item (bulk) line never merges.
function burstsOf(decisions) {
  const out = [];
  let cur = null;
  for (const d of decisions) {
    const items = list(d.items);
    const single = items.length <= 1 && Math.max(d.total || 0, items.length) <= 1;
    const key = single ? (items[0]?.dossier_id || items[0]?.handle || null) : null;
    const day = dayOf(d.at);
    if (cur && key && cur.key === key && cur.day === day && cur.newestAt - Date.parse(d.at) <= MERGE_WINDOW_MS) {
      cur.decisions.push(d);
      continue;
    }
    cur = { day, key, newestAt: Date.parse(d.at), decisions: [d] };
    out.push(cur);
  }
  return out;
}

// buildEntry reads one burst as an entry that reads as one plain sentence: line 1 is the kind glyph with the
// handle and its title (a bulk line instead stacks each of the first HANDLES_SHOWN items, handle and title, on
// its own line, then a "+N more" line that expands the rest in place); line 2 is the verbs in chronological
// order (each already a self-contained sentence, e.g. "Confirmed", "Finding acted on" — never a trailing
// preposition or colon), the actor (only when it is not the signed-in principal) and the time of the newest
// member. No evidence button sits on the line any more; the entry itself opens the detail panel (single item) or
// expands in place (multiple items).
function buildEntry(st, burst, node) {
  const ctx = st.ctx;
  const newest = burst.decisions[0];
  const chronological = [...burst.decisions].reverse();
  const items = list(newest.items);
  const total = Math.max(newest.total || 0, items.length);
  const bulk = total > 1;
  const item = items[0];
  const isKnown = newest.kind === 'known';
  const glyph = glyphFor(newest.kind);
  const showActor = Boolean(newest.actor) && newest.actor !== st.principal;
  // Consecutive identical verbs fold into one.
  const verbs = chronological.map((d) => {
    const n = Math.max(d.total || 0, list(d.items).length, 1);
    const kind = VERB_ALIAS[d.kind] || d.kind;
    return t(n > 1 ? `team.did.${kind}N` : `team.did.${kind}`, { n });
  });
  const verbText = verbs.filter((v, i) => v !== verbs[i - 1]).join(' · ');

  let row1, rest = [];
  if (bulk) {
    const shown = items.slice(0, HANDLES_SHOWN);
    rest = items.slice(shown.length);
    const itemLines = shown.map((it, i) => itemLine(ctx, it, i === 0 ? el('span', { class: 'feed-glyph', 'aria-hidden': 'true' }, glyph) : glyphSpacer(), isKnown));
    if (rest.length) {
      // The label is its own element, not a bare text node: a grid item built from a lone text
      // run (as every other engine's inline-content auto-placement does it too) has no reliable
      // box of its own to stretch across the handles column, so it lands at whatever width its
      // own glyph-run measures instead of the handles column (L3 screenshot review #2).
      const more = el('button', { type: 'button', class: 'feed-more link' }, glyphSpacer(), el('span', {}, t('activity.moreItems', { n: rest.length })));
      itemLines.push(more);
    }
    row1 = el('div', { class: 'feed-entry-line1 stack-xs' }, ...itemLines);
  } else if (isKnown) {
    const knownText = (item?.text || '').replace(/\s+/g, ' ').trim();
    row1 = el('div', { class: 'feed-entry-line1' }, ...[
      el('span', { class: 'feed-glyph', 'aria-hidden': 'true' }, glyph),
      knownText ? el('span', { class: 'feed-title-wrap muted' }, ' ' + knownText) : null,
    ].filter(Boolean));
  } else {
    // Never "wrap": the title line must stay one line (it shrinks and ellipsises instead) so a single-item
    // entry is always exactly two lines (SPEC §4.1, phone 390). Glyph/handle/title are the same three
    // row-list grid cells as a bulk entry's itemLine, so a solo entry's handle lands in the same column.
    const soloHandle = item ? handleLink(ctx, item) : null;
    if (soloHandle) soloHandle.prepend(' ');
    // Same rule as itemLine: the dossier's own title (item.title, set once by L0) wins over the Board's
    // own lookup and over item.text, the steer's rationale (SPEC review: mixed titles).
    const reason = newest.kind === 'close' && item?.text;
    const soloTitle = reason ? el('span', { class: 'feed-title-wrap muted' }, ' ' + reason)
      : item?.title ? el('span', { class: 'feed-title muted' }, ' ' + item.title.replace(/\s+/g, ' ').trim()) : null;
    row1 = el('div', { class: 'feed-entry-line1' }, ...[
      el('span', { class: 'feed-glyph', 'aria-hidden': 'true' }, glyph),
      soloHandle,
      soloTitle,
    ].filter(Boolean));
  }
  const line2 = [];
  if (showActor) line2.push(el('strong', { class: 'feed-actor' }, newest.actor));
  line2.push(el('span', { class: 'feed-verbs' }, verbText));
  line2.push(el('span', { class: 'mono small muted feed-time', title: fmtTime(newest.at) }, clockOf(newest.at)));

  // Never "wrap" for a single item either: the verb+time line stays its own one line, with the verbs ellipsised
  // when long, so a solo entry is always exactly two lines total.
  const row2 = el('div', { class: `feed-entry-line2 row${bulk ? ' wrap' : ''}` }, ...line2);
  for (const child of [...row2.children].slice(1)) child.before(' ');
  if (node) {
    sync(node.querySelector('.feed-entry-line1'), row1);
    sync(node.querySelector('.feed-entry-line2'), row2);
    if (node.getAttribute('aria-expanded') === 'true') toggleExpand(node, ctx, rest, isKnown, rest.length > 0);
  } else {
    node = el('div', { class: 'feed-entry', 'data-entry': '', tabindex: '0', role: 'button' },
      el('div', { class: 'feed-entry-main' }, row1, row2));
  }
  if (bulk && rest.length) {
    node.querySelector('.feed-more').onclick = (e) => { e.stopPropagation(); toggleExpand(node, ctx, rest, isKnown); };
  }
  node.onclick = (e) => {
    if (e.target.closest('a,button')) return;
    if (bulk) { if (rest.length) toggleExpand(node, ctx, rest, isKnown); }
    else if (item && (item.handle || item.dossier_id)) gotoItem(ctx, item.handle || item.dossier_id);
  };
  node.onkeydown = (e) => {
    if (e.key !== 'Enter' && e.key !== ' ') return;
    e.preventDefault();
    node.click();
  };
  return node;
}

// dayLabel is "Today · Wed 16 Dec" / "Yesterday · …" / a plain date, in the viewer's local zone (SPEC §4.1).
function dayLabel(day, asOf) {
  const [y, m, dd] = day.split('-').map(Number);
  const dow = new Date(y, m - 1, dd).getDay();
  const plain = getLang() === 'zh' ? `${m}月${dd}日 ${ZH_WEEKDAYS[dow]}` : `${WEEKDAYS[dow]} ${dd} ${MONTHS[m - 1]}`;
  if (day === dayOf(asOf)) return `${t('activity.today')} · ${plain}`;
  const yesterday = new Date(asOf);
  yesterday.setDate(yesterday.getDate() - 1);
  return day === dayOf(yesterday) ? `${t('activity.yesterday')} · ${plain}` : plain;
}

// daySummary counts the recorded decisions using the same kinds as the filters.
function daySummary(dayLines) {
  let confirmed = 0, rejected = 0, findings = 0, goals = 0;
  for (const d of dayLines) {
    const n = Math.max(d.total || 0, list(d.items).length, 1);
    const kind = d.kind;
    if (CONFIRMATION_KINDS.has(kind)) confirmed += n;
    else if (kind === 'reject') rejected += n;
    else if (kind === 'finding_acted' || kind === 'finding_dismissed') findings += n;
    else if (GOAL_KINDS.has(kind)) goals += n;
  }
  return [
    confirmed ? t('activity.summary.landed', { n: confirmed }) : '',
    rejected ? t('activity.summary.rejected', { n: rejected }) : '',
    findings ? t('activity.summary.findings', { n: findings }) : '',
    goals ? t('activity.summary.goals', { n: goals }) : '',
  ].filter(Boolean).join(' · ');
}

function dayHeader(day, asOf, summary) {
  return el('div', { class: 'feed-day', 'data-key': `day:${day}` },
    el('h3', { class: 'feed-day-label subsection-title' }, dayLabel(day, asOf)),
    el('div', { class: 'feed-day-summary muted small' }, summary));
}

// The desired children of the feed, in order: {key, sig, build}. A line's sig changes only when its content does.
function wanted(st) {
  const lines = [...list(st.data.view.decisions)].sort((a, b) => Date.parse(b.at) - Date.parse(a.at));
  const filter = st.filter || 'all';
  if (filter === 'all' && !lines.length) return [{ key: 'empty', sig: '', build: () => el('div', { class: 'muted small', 'data-key': 'empty' }, t('team.decisions.empty')) }];
  const bursts = burstsOf(lines);
  // "filter on event type, not the summary line" (SPEC review): a burst matches when any of its raw decisions
  // falls in the chosen bucket, not only the newest one the burst's own line is built from.
  const filtered = filter === 'all' ? bursts : bursts.filter((b) => categoriesOf(b).has(filter));
  if (filter !== 'all' && !filtered.length) {
    return [{
      key: 'empty-filter',
      sig: filter,
      build: () => el('div', { class: 'feed-empty-filter row wrap', 'data-key': 'empty-filter' },
        el('span', { class: 'muted small' }, t('activity.filter.empty', { kind: t(`activity.filter.${filter}`) })),
        el('button', {
          type: 'button', class: 'btn btn-sm btn-ghost', 'data-action': 'show-all',
          onclick: () => setFilter(st, 'all'),
        }, t('activity.filter.showAll'))),
    }];
  }
  const out = [];
  let prevDay = '';
  // A burst already on screen stays until L0 drops it, so a live insert never pulls one off the bottom.
  const onScreen = new Set([...st.feed.children].filter((n) => !n.dataset.leaving).map((n) => n.dataset.key));
  const shown = filtered.filter((b, i) => st.all || i < SHOW || onScreen.has(`decision:${b.decisions[0].id}`));
  const shownByDay = new Map();
  for (const b of shown) {
    if (!shownByDay.has(b.day)) shownByDay.set(b.day, []);
    for (const d of b.decisions) {
      if (filter === 'all' || categoryOfKind(d.kind) === filter) shownByDay.get(b.day).push(d);
    }
  }
  for (const b of shown) {
    if (b.day !== prevDay) {
      prevDay = b.day;
      const summary = daySummary(shownByDay.get(b.day) || []);
      out.push({ key: `day:${b.day}`, sig: `${b.day}|${summary}`, build: () => dayHeader(b.day, st.data.view.as_of, summary) });
    }
    const newest = b.decisions[0];
    out.push({
      key: `decision:${newest.id}`,
      sig: JSON.stringify(b.decisions.map((d) => [d.kind, d.total, d.items, d.actor])),
      build: (node) => buildEntry(st, b, node),
    });
  }
  if (shown.length < filtered.length) {
    out.push({ key: 'earlier', sig: String(filtered.length - shown.length), build: () => el('button', {
      class: 'btn btn-sm btn-ghost', type: 'button', 'data-key': 'earlier',
      onclick: () => { st.all = true; patchFeed(st); },
    }, t('team.decisions.earlier', { n: filtered.length - shown.length })) });
  } else if (st.data.view.decisionsPage?.nextCursor) {
    // Every fetched decision is on screen, but the server's capped first page (SPEC §14.1) has
    // more: "Show more" fetches the next page instead of revealing anything already local.
    out.push({ key: 'show-more', sig: st.data.view.decisionsPage.nextCursor, build: () => el('button', {
      class: 'btn btn-sm btn-ghost', type: 'button', 'data-key': 'show-more',
      onclick: (e) => loadMoreDecisions(st, e.currentTarget),
    }, t('team.decisions.showMore')) });
  }
  return out;
}

// Only live arrivals below the reader's scroll threshold wait behind the pill.
function patchFeed(st, live = false) {
  const hold = live && scrolled() > SCROLLED;
  patchList([[st.feed, wanted(st)]], {
    key: (it) => it.key,
    create(it) {
      const node = it.build();
      if (hold) node.classList.add('feed-hold');
      return node;
    },
    update(node, it, settled) {
      if (settled && node._sig !== it.sig) {
        const next = it.build(node);
        if (next !== node) node.replaceChildren(...next.childNodes);
      }
      node._sig = it.sig;
    },
    fx: { on: st.painted },
  });
  if (!hold) showEntries(st);
  showPill(st);
}

function showEntries(st) {
  for (const node of st.feed.querySelectorAll('.feed-hold')) {
    node.classList.remove('feed-hold');
    node.hidden = true;
    reveal(node, true);
  }
}

function showPill(st) {
  const n = st.feed.querySelectorAll('.feed-hold[data-entry]').length;
  st.pill.hidden = n === 0;
  st.pill.textContent = t('activity.new', { n });
}

function revealHeld(st) {
  showEntries(st);
  showPill(st);
  window.scrollTo({ top: 0, behavior: reduced() ? 'auto' : 'smooth' });
  const scroller = document.getElementById('view-root');
  if (scroller) scroller.scrollTop = 0;
}

// --- feed extras: relayed verdicts ---

function extras(st) {
  const { view } = st.data;
  const asOf = view.as_of;
  const box = el('div', { class: 'stack', 'data-key': 'extras' });
  const relayed = list(view.relayed_verdicts);
  const relayedGoals = list(view.relayed_goals);
  if (relayedGoals.length) box.appendChild(relayedGoalsSection(st, relayedGoals, asOf));
  if (relayed.length) box.appendChild(relayedSection(relayed, asOf, st.ctx));
  return box;
}

function applyFeed(fs, team) {
  fs.data = feedData(team);
  fs.principal = isHuman(fs.ctx?.me) ? fs.ctx.me.auth.principal.id : '';
  fs.page.removeAttribute('data-updating');
  fs.page.querySelector('[data-region="error"]')?.remove();
  fs.page.querySelector('[data-skeleton]')?.remove();
  fs.ctx?.setFreshness?.(fs.data.view);
  patchFeed(fs, fs.painted);
  sync(fs.extras, extras(fs));
  fs.painted = true;
  if (fs.restoreY != null && fs.page.isConnected) {
    window.scrollTo(0, fs.restoreY);
    fs.restoreY = null;
  }
}

function failFeed(fs, err, retry) {
  if (fs.painted) return; // keep what is shown; the next live update retries
  fs.page.querySelector('[data-skeleton]')?.remove();
  fs.page.querySelector('[data-region="error"]')?.remove();
  fs.feed.before(renderErrorState(t('activity.loadFailed', { error: err?.message || err }), retry, { dataset: { region: 'error' } }));
}

// filterOf reads the `kind` hash-query param; setFilterHash writes it back without touching the path, so the
// filter survives a live update (it never re-renders the page) and a reload lands on the same tab.
function filterOf() {
  const query = window.location.hash.split('?')[1] || '';
  const k = new URLSearchParams(query).get('kind');
  return FILTERS.includes(k) ? k : 'all';
}

function setFilterHash(k) {
  const path = window.location.hash.replace(/^#/, '').split('?')[0];
  const hash = `#${path}${k === 'all' ? '' : `?kind=${k}`}`;
  history.replaceState(null, '', hash);
}

function setFilter(fs, k) {
  if (fs.filter === k) return;
  fs.filter = k;
  setFilterHash(k);
  for (const b of fs.filters.children) b.setAttribute('aria-pressed', String(b.dataset.filter === k));
  patchFeed(fs);
}

function buildFilters(fs) {
  fs.filters.replaceChildren(...FILTERS.map((k) => {
    const btn = el('button', { type: 'button', class: 'chip feed-filter-btn', 'data-filter': k, 'aria-pressed': String(fs.filter === k) }, t(`activity.filter.${k}`));
    btn.addEventListener('click', () => setFilter(fs, k));
    return btn;
  }));
}

function buildFeed(ctx) {
  const pill = el('button', { type: 'button', class: 'feed-pill', hidden: true, 'data-key': 'new-pill' });
  const filters = el('div', { class: 'feed-filters row wrap', 'data-key': 'filters' });
  const feed = el('div', { class: 'feed stack-sm', 'data-key': 'feed' });
  const extra = el('div', { 'data-key': 'extras' });
  const page = el('div', { class: 'view view-activity-feed', 'data-view': 'activity-feed' }, pill, filters, feed, extra);
  const fs = { ctx, page, feed, filters, extras: extra, pill, data: null, all: false, painted: false, filter: filterOf(), principal: '' };
  buildFilters(fs);
  pill.addEventListener('click', () => revealHeld(fs));
  pullToRefresh(page, () => (ctx?.refresh ? ctx.refresh() : updateFeed(fs, ctx)));
  return fs;
}

function startFeed(fs) {
  const { stale, fresh } = cached('team', getTeam);
  if (stale) {
    applyFeed(fs, stale);
    fs.page.dataset.updating = '';
    fresh.then((team) => applyFeed(fs, team), () => fs.page.removeAttribute('data-updating'));
    return;
  }
  const show = () => {
    const sk = skeleton('feed');
    sk.dataset.skeleton = 'feed';
    fs.feed.before(sk);
    return () => sk.remove();
  };
  whenSlow(fresh, show).then((data) => applyFeed(fs, data), (err) => failFeed(fs, err, () => startFeed(fs)));
}

async function updateFeed(fs, ctx) {
  if (!fs.painted) return;
  fs.ctx = ctx;
  try {
    const { fresh } = cached('team', getTeam);
    applyFeed(fs, await fresh);
  } catch (_) { /* keep what is shown */ }
}

function relayedGoalsSection(fs, goals, asOf) {
  const auth = fs.ctx?.me?.auth?.principal;
  const rows = goals.map((g) => {
    const rev = !!g.reverted_at, sup = !rev && !!g.superseded;
    const btn = !rev && !sup && auth?.kind === 'human' && auth?.id === g.on_behalf_of ? el('button', {
      type: 'button', class: 'btn btn-sm', 'data-action': 'revert-relayed-goal', 'data-event-id': g.event_id,
      onclick: async (ev) => {
        ev.stopPropagation();
        const b = ev.currentTarget;
        b.disabled = true;
        try {
          const { begin, send, revertRelayedGoalRequest } = await import('../lib/actions.js');
          const res = await send(begin(`rg:${g.event_id}`, t('team.relayedGoals.takeBack')), revertRelayedGoalRequest({ eventId: g.event_id }));
          const done = res.phase === 'done';
          if (!done) b.disabled = false;
          fs.ctx?.toast?.(t(done ? 'team.relayedGoals.done' : 'team.relayedGoals.failed', { error: res.message || res.phase }));
          await updateFeed(fs, fs.ctx);
        } catch (err) {
          b.disabled = false;
          fs.ctx?.toast?.(t('team.relayedGoals.failed', { error: err?.message || err }));
        }
      },
    }, t('team.relayedGoals.takeBack')) : null;
    const pill = rev || sup ? renderTonePill(t(rev ? 'team.relayedGoals.takenBack' : 'team.relayedGoals.superseded'), 'muted') : null;
    return renderWorkRow({
      key: `relayed-goal:${g.event_id}`, handle: g.handle || shortID(g.entity_id), status: g.kind.replace('okr.', ''),
      tone: rev || sup ? 'muted' : 'relayed', summary: g.quote ? `“${g.quote}”` : g.title || shortID(g.entity_id),
      meta: meta(g.title, pill,
        el('span', {}, t('team.relayed.by'), ' ', el('strong', {}, principalText(g.actor))),
        g.on_behalf_of ? el('span', {}, t('team.onBehalfOf'), ' ', mono(g.on_behalf_of)) : null,
        g.source_msg_id ? mono(g.source_msg_id) : null, when(g.at, asOf), btn),
    });
  });
  const sec = el('section', { class: 'section stack', 'data-section': 'relayed-goals' });
  sec.appendChild(renderSectionHeader(t('team.relayedGoals.title'), { count: goals.length }));
  sec.appendChild(el('div', { class: 'stack-sm' }, ...rows));
  return sec;
}

function relayedSection(relayed, asOf, ctx) {
  const rows = relayed.map((v) => {
    const denied = Boolean(v.denied_at);
    const title = v.dossier_title || v.dossier_goal;
    const item = { dossier_id: v.dossier_id, handle: v.handle };
    return renderWorkRow({
      key: `verdict:${v.id}`,
      handle: v.handle || shortID(v.dossier_id),
      status: v.decision,
      tone: denied ? 'danger' : v.spot_checked ? 'ok' : 'warn',
      summary: v.quote ? `“${v.quote}”` : title || shortID(v.id),
      meta: meta(
        renderStatusPill(v.provenance || 'relayed', 'relayed'),
        v.spot_checked
          ? renderTonePill(t('team.relayed.spotChecked'), 'ok')
          : renderTonePill(t('team.relayed.unchecked'), 'warn', t('team.relayed.uncheckedTitle')),
        denied ? renderTonePill(t('team.relayed.denied'), 'danger') : null,
        el('span', {}, t('team.relayed.by'), ' ', el('strong', {}, principalText(v.principal))),
        v.on_behalf_of ? el('span', {}, t('team.onBehalfOf'), ' ', mono(v.on_behalf_of)) : null,
        v.source_msg_id ? mono(v.source_msg_id) : null,
        v.grant_ref ? mono(v.grant_ref) : null,
        when(v.created_at, asOf),
        denied ? el('span', { class: 'muted' }, t('team.relayed.deniedAt', { time: fmtTime(v.denied_at) }))
          : v.deny_eligible ? renderAwaitingHuman()
          : v.deny_deadline ? el('span', { class: 'muted' }, t('team.relayed.windowClosed', { time: fmtTime(v.deny_deadline) })) : null,
      ),
      detail: [
        renderEvidenceInset(record({
          verdict_id: v.id,
          dossier_id: v.dossier_id,
          decision: v.decision,
          provenance: v.provenance,
          principal: principalText(v.principal),
          on_behalf_of: v.on_behalf_of,
          source_msg_id: v.source_msg_id,
          grant_ref: v.grant_ref,
          artifact_sha256: v.artifact_sha256,
          spot_checked: String(Boolean(v.spot_checked)),
          deny_eligible: String(Boolean(v.deny_eligible)),
          deny_deadline: v.deny_deadline ? fmtTime(v.deny_deadline) : '',
          denied_at: v.denied_at ? fmtTime(v.denied_at) : '',
          created_at: fmtTime(v.created_at),
        }), t('team.inset.verdict')),
        el('span', { class: 'row wrap' }, handleLink(ctx, item),
          title ? el('span', { class: 'muted small' }, title) : null),
      ],
    });
  });
  const sec = el('section', { class: 'section stack', 'data-section': 'relayed-verdicts' });
  sec.appendChild(renderSectionHeader(t('team.relayed.title'), { subtitle: t('team.relayed.subtitle'), count: relayed.length }));
  sec.appendChild(el('div', { class: 'stack-sm' }, ...rows));
  return sec;
}

// --- Decisions: the attention split, in the open (L0, K4) ---

// l3Row is a compact, read-only line for one item L3 is deciding on the owner's behalf, in the words of its status
// line. It opens the detail panel, the same as a feed handle; an Ask without an item opens its page.
function l3Row(ctx, it, { detailText, whyText }) {
  const handle = it.handle || '';
  const parts = [
    handle ? mono(handle) : el('span', { class: 'mono muted' }, shortID(it.dossier_id || it.ref)),
    el('span', {}, it.title || '—'),
    el('span', { class: 'muted small' }, [whyText(it), detailText(it)].filter(Boolean).join(' · ')),
    it.since ? el('span', { class: 'muted small' }, agoText(it.since)) : null,
  ].filter(Boolean);
  const key = `l3:${it.dossier_id || it.ref}`;
  if (!handle && it.ask && ctx.isHuman) return el('a', { class: 'decisions-l3-row row wrap link', href: `#/now?ask=${encodeURIComponent(it.ref)}`, 'data-key': key }, ...parts);
  if (!handle) return el('div', { class: 'decisions-l3-row row wrap muted', 'data-key': key }, ...parts);
  const row = el('a', { class: 'decisions-l3-row row wrap link', href: `#/work/${encodeURIComponent(handle)}`, 'data-key': key }, ...parts);
  row.addEventListener('click', (e) => {
    if (e.defaultPrevented || e.button || e.metaKey || e.ctrlKey || e.shiftKey) return;
    e.preventDefault();
    import('../lib/item-detail.js').then((m) => m.openItem(ctx, handle), () => ctx?.navigate?.(row.getAttribute('href')));
  });
  return row;
}

function decisionsBody(s, view, words, attention) {
  const owner = list(view.owner);
  const l3 = list(view.l3);
  const queue = attention.renderQueue(s.ctx, { items: owner, idle: owner.length ? null : { l3: l3.length } });
  let page = s.body.querySelector('[data-view="decisions"]');
  if (!page) {
    const needsYou = el('section', { class: 'section stack', 'data-section': 'needs-you' },
      renderSectionHeader(t('activity.decisions.needsYou'), { subtitle: t('activity.decisions.needsYouSub') }),
      el('div', { 'data-key': 'needs-you-host' }, queue));
    const handling = el('section', { class: 'section stack', 'data-section': 'l3-handling' },
      renderSectionHeader(t('activity.decisions.l3Handling'), { count: l3.length }),
      el('div', { class: 'stack-sm', 'data-key': 'l3-rows' }),
      el('p', { class: 'muted small', 'data-key': 'l3-empty' }, t('activity.decisions.l3Empty')));
    page = el('div', { class: 'stack', 'data-view': 'decisions' }, needsYou, handling);
  }
  const handling = page.querySelector('[data-section="l3-handling"]');
  const count = handling.querySelector('.count');
  if (count.textContent !== String(l3.length)) count.textContent = l3.length;
  handling.querySelector('[data-key="l3-empty"]').hidden = l3.length > 0;
  patchList([[handling.querySelector('[data-key="l3-rows"]'), l3]], {
    key: (it) => `l3:${it.dossier_id || it.ref}`,
    create: (it) => l3Row(s.ctx, it, words),
    update(row, it, settled) {
      if (settled) sync(row, l3Row(s.ctx, it, words));
    },
  });
  return page;
}

async function loadDecisions(s, fade = false) {
  const seq = ++s.decisionsSeq;
  const current = () => s.section === 'decisions' && s.decisionsSeq === seq;
  try {
    const req = Promise.all([api.getAttention(), import('../lib/tree.js'), import('../lib/attention.js')]);
    const showSkeleton = () => {
      if (!current() || s.body.firstElementChild?.dataset.view === 'decisions') return;
      const sk = skeleton('feed');
      sk.dataset.skeleton = 'decisions';
      s.body.replaceChildren(sk);
      return () => sk.remove();
    };
    const [view, words, attention] = await whenSlow(req, showSkeleton);
    if (!current()) return;
    const next = decisionsBody(s, view, words, attention);
    if (s.body.firstElementChild === next) return;
    s.body.replaceChildren(next);
    if (fade && !reduced()) animate(s.body, [{ opacity: 0 }, { opacity: 1 }], { dur: 'fast' });
  } catch (err) {
    if (!current() || s.body.firstElementChild?.dataset.view === 'decisions') return;
    s.body.replaceChildren(renderErrorState(t('activity.loadFailed', { error: err?.message || err }), () => loadDecisions(s)));
  }
}

// --- page chrome: header + the Feed/Decisions switch ---

const sectionOf = (ctx) => (SECTIONS.includes(ctx?.route?.params?.section) ? ctx.route.params.section : 'feed');
const hashOf = (section) => `#/activity${section === 'decisions' ? '/decisions' : ''}`;

function showSection(s, fade = false) {
  if (s.section === 'decisions') {
    s.fs = null;
    loadDecisions(s, fade);
    return;
  }
  s.decisionsSeq++;
  s.fs = buildFeed(s.ctx);
  setPrincipal(s.ctx?.me?.auth?.principal?.id);
  startFeed(s.fs);
  s.body.replaceChildren(s.fs.page);
  if (fade && !reduced()) animate(s.body, [{ opacity: 0 }, { opacity: 1 }], { dur: 'fast' });
}

export async function render(root, ctx = {}) {
  const s = { ctx, section: sectionOf(ctx), decisionsSeq: 0 };
  shells.set(root, s);
  s.nav = renderSwitch({
    label: t('activity.switchLabel'),
    role: 'nav',
    className: 'insights-switch activity-switch',
    value: s.section,
    items: SECTIONS.map((name) => ({
      value: name,
      label: t(`shell.view.${name}`),
      href: hashOf(name),
      dataset: { sectionLink: name },
    })),
    onChange: (name) => {
      if (s.section === 'feed') history.replaceState({ feedY: window.scrollY }, '');
      s.section = name;
      history.pushState(null, '', hashOf(name));
      showSection(s, true);
    },
  });
  s.body = el('div', { class: 'activity-body', 'data-key': 'body' });
  const page = el('div', { class: 'view view-activity page', 'data-view': 'activity' },
    renderPageHeader(t('shell.view.activity')), s.nav.el, s.body);
  root.replaceChildren(page);
  showSection(s, false);
}

// Browser Back/Forward between Feed and Decisions slides the switch in place without rebuilding the page.
export function followHash(root, ctx = {}) {
  const s = shells.get(root);
  if (!s) return false;
  s.ctx = ctx;
  const next = sectionOf(ctx);
  if (s.section !== next) {
    s.section = next;
    s.nav.setValue(next);
    showSection(s, true);
    // A short Decisions page can clamp native scroll restoration before the Feed exists.
    if (next === 'feed' && history.state?.feedY != null) {
      if (s.fs.painted) window.scrollTo(0, history.state.feedY);
      else s.fs.restoreY = history.state.feedY;
    }
    return true;
  }
  if (s.section === 'feed' && s.fs) {
    const nextFilter = filterOf();
    if (s.fs.filter !== nextFilter) setFilter(s.fs, nextFilter);
  }
  return true;
}

// A live refresh re-reads the shown section and patches it in place; nothing else is rebuilt.
export async function update(root, ctx = {}) {
  const s = shells.get(root);
  if (!s) return;
  s.ctx = ctx;
  if (s.section === 'decisions') return void loadDecisions(s);
  if (s.fs) await updateFeed(s.fs, ctx);
}
