// Activity: the chrome (header, two-item switch) for two sections. Feed is one reverse-chronological feed grouped
// by day, one burst per item: a day header (Today/Yesterday/date, with a landed/rejected/findings/goals summary
// line) followed by entries. Landed deliveries and human decisions share the list (L0 merges and orders it, K4);
// the browser further folds consecutive single-item lines that name the same item within 60 minutes into one
// entry with its verbs in order (each already a plain sentence, e.g. "Landed", "Finding acted on" — never a
// trailing preposition or colon), a kind glyph, the item's title (from the Board read already loaded for
// handles), and the actor only when it is not the signed-in principal. A line with many objects stacks the first
// three as handle + title, then a "+N more" line that expands the rest in place. Handles and entries open
// the detail panel in place (a history push, not a hash navigation, so the feed never unmounts). Four filter
// toggles (All/Landed/Decisions/Goal changes) keep their state in the hash query across live updates. Live
// updates patch the feed by data-key, so existing lines keep their DOM nodes; while the page is scrolled away
// from the top, new lines wait behind a "N new" pill instead of moving what the reader is looking at. Conflicts,
// dissents and relayed verdicts render below the feed only when there is something to show.
// Decisions (#/activity/decisions) is the one place the attention split (L0, K4) is visible: "Needs you" shows
// the owner's items in full (reusing the Needs-you queue), usually empty because L3 is handling the rest;
// "L3 is handling" lists those items as compact read-only lines. Both sections are read-only (K4).
import * as api from '../lib/api.js';
import { getTeam } from '../lib/api.js';
import { shortID, fmtTime, fmtRelative, zoneAbbr } from '../lib/format.js';
import { sync } from '../lib/live.js';
import { t } from '../lib/i18n.js';
import { cached, setPrincipal } from '../lib/swr.js';
import { enter, leave, pulse, reduced, skeleton, whenSlow } from '../lib/motion.js';
import { hoverIntent, pullToRefresh } from '../lib/gesture.js';
import {
  el, renderStatusPill, renderTonePill, renderPageHeader, renderAwaitingHuman,
  renderWorkRow, renderEvidenceInset, renderSectionHeader, oneLine, handleChildren,
} from '../lib/components.js';

const SHOW = 40; // lines shown before "Earlier"
const HANDLES_SHOWN = 3;
const TEXT_MAX = 120;
const SCROLLED = 200; // px; below this a new line may push content down
const SECTIONS = ['feed', 'decisions'];
const MERGE_WINDOW_MS = 60 * 60 * 1000; // a burst folds same-item lines within this window, same day
const LANDED_KINDS = new Set(['landed', 'approve_landed']);
const GOAL_KINDS = new Set(['goal_acceptance']);
const GOAL_GLYPH_KINDS = new Set(['goal_acceptance', 'approach']);
const FINDING_KINDS = new Set(['finding_acted', 'finding_dismissed']);
// approve_landed reads and glyphs exactly as "landed" (never a second verb for one outcome); "approved" alone
// stays its own verb for a verdict that did not land.
const VERB_ALIAS = { approve_landed: 'landed' };
const FILTERS = ['all', 'landed', 'decisions', 'goals'];
const WEEKDAYS = ['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat'];
const MONTHS = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec'];

// categoryOfKind sorts an (already-effective) kind into one of the four filter buckets.
function categoryOfKind(kind) {
  if (LANDED_KINDS.has(kind)) return 'landed';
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
  const id = p?.id ?? '';
  return p?.kind ? `${id} (${p.kind})` : (id || '—');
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

const when = (ts, asOf) => el('span', { title: fmtTime(ts) }, fmtRelative(ts, asOf));
const mono = (v) => el('span', { class: 'mono' }, v);

// One Goals call for dossier_id -> {handle, title}, only when the lower sections need it (K7: a
// failure means short ids). DAG nodes carry Title, not the full Goal text, off the wire
// (live-budget requirement 2).
async function loadHandles() {
  try {
    const goals = await api.getGoals();
    return list(goals?.dag).map((n) => [n.dossier_id, { handle: n.handle, title: n.title }]);
  } catch (_) {
    return [];
  }
}

// One Board call for dossier_id -> {title, state}, the same read the Work view already loads for handles
// (K7: a failure just means entries print without a title, and never read as landed).
async function loadTitles() {
  try {
    const board = await api.getBoard();
    const out = [];
    const take = (lane) => { for (const kr of list(lane.key_results)) for (const row of list(kr.rows)) out.push([row.dossier_id, { title: row.title, state: row.state }]); };
    for (const lane of list(board?.lanes)) take(lane);
    for (const lane of list(board?.archived)) take(lane);
    return out;
  } catch (_) {
    return [];
  }
}

// unpagePage replaces one TeamView history field with its own page's items (the server's capped
// first screen, SPEC §14.1), keeping the page's total and next_cursor alongside it under
// "<field>Page" for callers that want to fetch further pages ("Show more").
function unpagePage(view, field) {
  const page = view[field] || {};
  view[field] = list(page.items);
  view[field + 'Page'] = { total: page.total || 0, nextCursor: page.next_cursor || '' };
}

async function load() {
  const view = await getTeam({});
  for (const field of ['steers', 'decisions', 'dissents', 'relayed_verdicts', 'conflicts']) unpagePage(view, field);
  const extra = list(view.relayed_verdicts).length || list(view.conflicts).length || list(view.dissents).length;
  const [handles, titles] = await Promise.all([
    extra ? loadHandles() : Promise.resolve([]),
    list(view.decisions).length ? loadTitles() : Promise.resolve([]),
  ]);
  return { view, handles, titles };
}

// loadMoreDecisions fetches the Decisions list's next page (SPEC §14.1 "Show more") and appends
// it to the already-rendered feed; a caller with no next_cursor has nothing to fetch.
async function loadMoreDecisions(view) {
  const cursor = view.decisionsPage?.nextCursor;
  if (!cursor) return false;
  const more = await getTeam({ cursors: { decisions: cursor } });
  unpagePage(more, 'decisions');
  view.decisions = view.decisions.concat(more.decisions);
  view.decisionsPage = more.decisionsPage;
  return true;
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
function itemLine(ctx, st, it, glyphChild, isKnown = false) {
  if (isKnown) {
    const text = (it.text || '').replace(/\s+/g, ' ').trim();
    const titleSpan = text ? el('span', { class: 'feed-title-wrap muted' }, ' ' + text) : null;
    return el('div', { class: 'feed-item-line' }, ...[glyphChild, titleSpan].filter(Boolean));
  }
  // it.title is the dossier's own DisplayTitle, set once by L0 (K4): the same title the Board and the Now
  // strip show. It wins over the Board's own title lookup (kept for servers that predate the field) and
  // over it.text, the steer's rationale -- never a title, and never shown as if it were one, so a goal
  // change's own goal text and a priority bump's short rationale no longer read as two registers of "title"
  // on the same line (SPEC review: mixed titles).
  const title = it.title || titleFor(st, it.dossier_id) || it.text || '';
  const handle = handleLink(ctx, it);
  if (handle) handle.prepend(' ');
  const titleSpan = title ? el('span', { class: 'feed-title muted' }, ' ' + oneLine(title, TEXT_MAX)) : null;
  return el('div', { class: 'feed-item-line' }, ...[glyphChild, handle, titleSpan].filter(Boolean));
}

const glyphSpacer = () => el('span', { class: 'feed-glyph', 'aria-hidden': 'true' });

// toggleExpand opens a multi-item entry in place to its remaining items (those not already on screen), each with
// its own handle and title; a second click folds it back. The expansion is appended inside .feed-entry-main (the
// column row1/row2 already stack in), never as a sibling of it, so it drops below the verb/time line instead of
// becoming a second flex column beside it; the "+N more" link that opened it hides until it is folded back, so
// there is never a visible way to "open" an already-open entry a second time (SPEC review: a-d-more.png).
function toggleExpand(node, ctx, st, items, isKnown = false) {
  const main = node.querySelector('.feed-entry-main');
  const more = node.querySelector('.feed-more');
  const open = main.querySelector('.feed-expand');
  if (open) { open.remove(); more?.removeAttribute('hidden'); return; }
  main.appendChild(el('div', { class: 'feed-expand stack-xs' }, ...items.map((it) => itemLine(ctx, st, it, glyphSpacer(), isKnown))));
  more?.setAttribute('hidden', '');
}

// titleFor is the item's title from the Board read (empty when the item is not on the board, e.g. an Objective).
function titleFor(st, dossierID) {
  return (dossierID && st.titles?.get(dossierID)?.title) || '';
}

// stateFor is the item's current Board lifecycle state, when known.
function stateFor(st, dossierID) {
  return dossierID ? st.titles?.get(dossierID)?.state : undefined;
}

// isLandedApproval: a plain "approve" verdict (DecisionApprove) whose every named item is already
// confirmed on the Board is the confirmation that landed it -- it reads and glyphs as a landing, not
// a bare verdict, so it never borrows the ◆ reserved for KR/objective changes (SPEC review #3). The
// kernel already folds an approval into "approve_landed" when it lands within the pairing window; this
// covers the item still showing confirmed once that window has passed.
function isLandedApproval(st, kind, decisionItems) {
  if (kind !== 'approve') return false;
  const items = list(decisionItems);
  return items.length > 0 && items.every((it) => it.dossier_id && stateFor(st, it.dossier_id) === 'confirmed');
}

// effectiveKind is the one kind every other read (glyph, verb, day summary, filter) agrees on for a raw decision:
// VERB_ALIAS's rename, or "landed" for a plain approve that isLandedApproval already reads as a landing. Computing
// this once here, instead of re-deriving the raw kind in each reader, is what keeps the day summary's tally, the
// filter chips, and the entry's own glyph/verb from disagreeing on the same event (SPEC review: filters vs day
// headers).
function effectiveKind(st, d) {
  return isLandedApproval(st, d.kind, d.items) ? 'landed' : (VERB_ALIAS[d.kind] || d.kind);
}

// categoriesOf is every filter bucket a burst's raw decisions touch -- never just the newest member's bucket, so
// a burst that merges a goal change into a later landing (or an approval that lands) still counts under every
// filter an event inside it belongs to, matching the day header's per-event tally.
function categoriesOf(st, burst) {
  return new Set(burst.decisions.map((d) => categoryOfKind(effectiveKind(st, d))));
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
// order (each already a self-contained sentence, e.g. "Landed", "Finding acted on" — never a trailing
// preposition or colon), the actor (only when it is not the signed-in principal) and the time of the newest
// member. No evidence button sits on the line any more; the entry itself opens the detail panel (single item) or
// expands in place (multiple items).
function buildEntry(st, burst) {
  const ctx = st.ctx;
  const newest = burst.decisions[0];
  const chronological = [...burst.decisions].reverse();
  const items = list(newest.items);
  const total = Math.max(newest.total || 0, items.length);
  const bulk = total > 1;
  const item = items[0];
  const isKnown = effectiveKind(st, newest) === 'known';
  const glyph = glyphFor(effectiveKind(st, newest));
  const showActor = Boolean(newest.actor) && newest.actor !== st.principal;
  // Consecutive identical verbs (e.g. a plain approve and its later confirmation both reading as "Landed") fold
  // into one: the sentence names each distinct thing that happened, never the same word twice in a row.
  const verbs = chronological.map((d) => {
    const n = Math.max(d.total || 0, list(d.items).length, 1);
    const kind = effectiveKind(st, d);
    return t(n > 1 ? `team.did.${kind}N` : `team.did.${kind}`, { n });
  });
  const verbText = verbs.filter((v, i) => v !== verbs[i - 1]).join(' · ');

  let row1, rest = [];
  if (bulk) {
    const shown = items.slice(0, HANDLES_SHOWN);
    rest = items.slice(shown.length);
    const itemLines = shown.map((it, i) => itemLine(ctx, st, it, i === 0 ? el('span', { class: 'feed-glyph', 'aria-hidden': 'true' }, glyph) : glyphSpacer(), isKnown));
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
    const soloTitle = item ? (() => { const title = item.title || titleFor(st, item.dossier_id); return title ? el('span', { class: 'feed-title muted' }, ' ' + oneLine(title, TEXT_MAX)) : null; })() : null;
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
  const node = el('div', { class: 'feed-entry', 'data-key': `decision:${newest.id}`, 'data-entry': '', tabindex: '0', role: 'button' },
    el('div', { class: 'feed-entry-main' }, row1, row2));
  if (bulk && rest.length) {
    row1.querySelector('.feed-more').addEventListener('click', (e) => { e.stopPropagation(); toggleExpand(node, ctx, st, rest, isKnown); });
  }
  node.addEventListener('click', (e) => {
    if (e.target.closest('a,button')) return;
    if (bulk) { if (rest.length) toggleExpand(node, ctx, st, rest, isKnown); }
    else if (item && (item.handle || item.dossier_id)) gotoItem(ctx, item.handle || item.dossier_id);
  });
  node.addEventListener('keydown', (e) => {
    if (e.key !== 'Enter' && e.key !== ' ') return;
    e.preventDefault();
    node.click();
  });
  return node;
}

// dayLabel is "Today · Wed 16 Dec" / "Yesterday · …" / a plain date, in the viewer's local zone (SPEC §4.1).
function dayLabel(day, asOf) {
  const [y, m, dd] = day.split('-').map(Number);
  const plain = `${WEEKDAYS[new Date(y, m - 1, dd).getDay()]} ${dd} ${MONTHS[m - 1]}`;
  if (day === dayOf(asOf)) return `${t('activity.today')} · ${plain}`;
  const yesterday = new Date(asOf);
  yesterday.setDate(yesterday.getDate() - 1);
  return day === dayOf(yesterday) ? `${t('activity.yesterday')} · ${plain}` : plain;
}

// daySummary tallies the day's raw (unmerged) L0 lines into the one summary sentence under the day header, by
// the same effectiveKind every filter chip reads: a plain approve that already landed counts as landed here too,
// so the header's count never exceeds what the Landed filter can actually show (SPEC review: filters vs day
// headers).
function daySummary(st, dayLines) {
  let landed = 0, rejected = 0, findings = 0, goals = 0;
  for (const d of dayLines) {
    const n = Math.max(d.total || 0, list(d.items).length, 1);
    const kind = effectiveKind(st, d);
    if (LANDED_KINDS.has(kind)) landed += n;
    else if (kind === 'reject') rejected += n;
    else if (kind === 'finding_acted' || kind === 'finding_dismissed') findings += n;
    else if (GOAL_KINDS.has(kind)) goals += n;
  }
  return [
    landed ? t('activity.summary.landed', { n: landed }) : '',
    rejected ? t('activity.summary.rejected', { n: rejected }) : '',
    findings ? t('activity.summary.findings', { n: findings }) : '',
    goals ? t('activity.summary.goals', { n: goals }) : '',
  ].filter(Boolean).join(' · ');
}

function dayHeader(st, day, asOf, dayLines) {
  return el('div', { class: 'feed-day', 'data-key': `day:${day}` },
    el('h3', { class: 'feed-day-label subsection-title' }, dayLabel(day, asOf)),
    el('div', { class: 'feed-day-summary muted small' }, daySummary(st, dayLines)));
}

// The desired children of the feed, in order: {key, sig, build}. A line's sig changes only when its content does.
function wanted(st) {
  const lines = [...list(st.data.view.decisions)].sort((a, b) => Date.parse(b.at) - Date.parse(a.at));
  if (!lines.length) return [{ key: 'empty', sig: '', build: () => el('div', { class: 'muted small', 'data-key': 'empty' }, t('team.decisions.empty')) }];
  const byDay = new Map();
  for (const d of lines) {
    const day = dayOf(d.at);
    if (!byDay.has(day)) byDay.set(day, []);
    byDay.get(day).push(d);
  }
  const bursts = burstsOf(lines);
  const filter = st.filter || 'all';
  // "filter on event type, not the summary line" (SPEC review): a burst matches when any of its raw decisions
  // falls in the chosen bucket, not only the newest one the burst's own line is built from.
  const filtered = filter === 'all' ? bursts : bursts.filter((b) => categoriesOf(st, b).has(filter));
  const out = [];
  let prevDay = '';
  // A burst already on screen stays until L0 drops it, so a live insert never pulls one off the bottom.
  const onScreen = new Set([...st.feed.children].map((n) => n.dataset.key));
  const shown = filtered.filter((b, i) => st.all || i < SHOW || onScreen.has(`decision:${b.decisions[0].id}`));
  for (const b of shown) {
    if (b.day !== prevDay) {
      prevDay = b.day;
      const dayLines = byDay.get(b.day) || [];
      out.push({ key: `day:${b.day}`, sig: `${b.day}|${dayLines.length}`, build: () => dayHeader(st, b.day, st.data.view.as_of, dayLines) });
    }
    const newest = b.decisions[0];
    out.push({
      key: `decision:${newest.id}`,
      sig: JSON.stringify(b.decisions.map((d) => [d.kind, d.total, d.items, d.actor])),
      build: () => buildEntry(st, b),
    });
  }
  if (shown.length < filtered.length) {
    out.push({ key: 'earlier', sig: String(filtered.length - shown.length), build: () => el('button', {
      class: 'btn btn-sm btn-ghost', type: 'button', 'data-key': 'earlier',
      onclick: () => { st.all = true; patchFeed(st, false); },
    }, t('team.decisions.earlier', { n: filtered.length - shown.length })) });
  } else if (st.data.view.decisionsPage?.nextCursor) {
    // Every fetched decision is on screen, but the server's capped first page (SPEC §14.1) has
    // more: "Show more" fetches the next page instead of revealing anything already local.
    out.push({ key: 'show-more', sig: st.data.view.decisionsPage.nextCursor, build: () => el('button', {
      class: 'btn btn-sm btn-ghost', type: 'button', 'data-key': 'show-more',
      onclick: async () => { if (await loadMoreDecisions(st.data.view)) patchFeed(st, false); },
    }, t('team.decisions.showMore')) });
  }
  return out;
}

// patchFeed morphs the feed to the wanted list: existing nodes stay (and move only if out of order), new ones are
// inserted, gone ones leave. While scrolled away from the top, new lines are held (display: none) behind the pill.
function patchFeed(st, animate) {
  const { feed } = st;
  const items = wanted(st);
  const keep = new Set(items.map((it) => it.key));
  const live = new Map([...feed.children].filter((n) => !n.dataset.leaving).map((n) => [n.dataset.key, n]));
  for (const [key, node] of live) {
    if (keep.has(key)) continue;
    live.delete(key);
    if (animate) { node.dataset.leaving = ''; leave(node); } else node.remove();
  }
  const hold = animate && scrolled() > SCROLLED;
  const born = [];
  let cursor = feed.firstElementChild;
  for (const it of items) {
    let node = live.get(it.key);
    if (node && node._sig !== it.sig) {
      node._sig = it.sig;
      node.replaceChildren(...it.build().childNodes);
    } else if (!node) {
      node = it.build();
      node._sig = it.sig;
      born.push(node);
    }
    while (cursor?.dataset.leaving !== undefined) cursor = cursor.nextElementSibling;
    if (node === cursor) cursor = cursor.nextElementSibling;
    else feed.insertBefore(node, cursor);
  }
  if (!animate) return void showPill(st);
  if (hold) born.forEach((n) => n.classList.add('feed-hold'));
  else reveal(feed, born);
  if (!hold) reveal(feed, [...feed.querySelectorAll('.feed-hold')]);
  showPill(st);
}

function reveal(feed, nodes) {
  for (const n of nodes) {
    n.classList.remove('feed-hold');
    enter(n);
    pulse(n, 'new');
  }
}

function showPill(st) {
  const n = st.feed.querySelectorAll('.feed-hold[data-entry]').length;
  st.pill.hidden = n === 0;
  st.pill.textContent = t('activity.new', { n });
}

function revealHeld(st) {
  reveal(st.feed, [...st.feed.querySelectorAll('.feed-hold')]);
  showPill(st);
  window.scrollTo({ top: 0, behavior: reduced() ? 'auto' : 'smooth' });
  const scroller = document.getElementById('view-root');
  if (scroller) scroller.scrollTop = 0;
}

// --- feed extras: conflicts, dissents, relayed verdicts ---

function extras(st) {
  const { view } = st.data;
  const handles = new Map(st.data.handles);
  const asOf = view.as_of;
  const handleOf = (id) => handles.get(id)?.handle || shortID(id);
  const goalOf = (id, goal) => goal || handles.get(id)?.title || '';
  const ref = (id, goal) => {
    const text = goal || handles.get(id)?.title;
    const wrap = el('span', { class: 'row wrap' }, handleLink(st.ctx, { dossier_id: id, handle: handles.get(id)?.handle }));
    if (text) wrap.appendChild(el('span', { class: 'muted small' }, text));
    return wrap;
  };
  const box = el('div', { class: 'stack', 'data-key': 'extras' });
  const conflicts = list(view.conflicts);
  const dissents = list(view.dissents);
  const relayed = list(view.relayed_verdicts);
  if (conflicts.length || dissents.length) box.appendChild(conflictsSection(conflicts, dissents, asOf, ref, handleOf, goalOf));
  if (relayed.length) box.appendChild(relayedSection(relayed, asOf, ref, handleOf, goalOf));
  return box;
}

function applyFeed(fs, data) {
  const animate = fs.painted;
  fs.data = data;
  fs.principal = fs.ctx?.me?.auth?.principal?.id || '';
  fs.titles = new Map(data.titles);
  fs.page.removeAttribute('data-updating');
  fs.page.querySelector('[data-region="error"]')?.remove();
  fs.page.querySelector('[data-skeleton]')?.remove();
  fs.ctx?.setFreshness?.(data.view);
  patchFeed(fs, animate);
  sync(fs.extras, extras(fs));
  fs.painted = true;
}

function failFeed(fs, err, retry) {
  if (fs.painted) return; // keep what is shown; the next live update retries
  fs.page.querySelector('[data-skeleton]')?.remove();
  fs.page.querySelector('[data-region="error"]')?.remove();
  fs.feed.before(el('div', { class: 'banner banner-danger', role: 'alert', 'data-region': 'error' },
    el('div', {}, t('activity.loadFailed', { error: err?.message || err })),
    el('button', { class: 'btn btn-sm', type: 'button', onclick: retry }, t('common.retry'))));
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

function buildFilters(fs) {
  fs.filters.replaceChildren(...FILTERS.map((k) => {
    const btn = el('button', { type: 'button', class: 'chip feed-filter-btn', 'data-filter': k, 'aria-pressed': String(fs.filter === k) }, t(`activity.filter.${k}`));
    btn.addEventListener('click', () => {
      if (fs.filter === k) return;
      fs.filter = k;
      setFilterHash(k);
      for (const b of fs.filters.children) b.setAttribute('aria-pressed', String(b.dataset.filter === k));
      patchFeed(fs, false);
    });
    return btn;
  }));
}

function buildFeed(ctx) {
  const pill = el('button', { type: 'button', class: 'feed-pill', hidden: true, 'data-key': 'new-pill' });
  const filters = el('div', { class: 'feed-filters row wrap', 'data-key': 'filters' });
  const feed = el('div', { class: 'feed stack-sm', 'data-key': 'feed' });
  const extra = el('div', { 'data-key': 'extras' });
  const page = el('div', { class: 'view view-activity-feed', 'data-view': 'activity-feed' }, pill, filters, feed, extra);
  const fs = { ctx, page, feed, filters, extras: extra, pill, data: null, all: false, painted: false, filter: filterOf(), principal: '', titles: new Map() };
  buildFilters(fs);
  pill.addEventListener('click', () => revealHeld(fs));
  pullToRefresh(page, () => (ctx?.refresh ? ctx.refresh() : updateFeed(fs, ctx)));
  return fs;
}

function startFeed(fs) {
  const { stale, fresh } = cached('activity', load);
  if (stale) {
    applyFeed(fs, stale);
    fs.page.dataset.updating = '';
    fresh.then((data) => applyFeed(fs, data), () => fs.page.removeAttribute('data-updating'));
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
    const { fresh } = cached('activity', load);
    applyFeed(fs, await fresh);
  } catch (_) { /* keep what is shown */ }
}

function relayedSection(relayed, asOf, ref, handleOf, goalOf) {
  const rows = relayed.map((v) => {
    const denied = Boolean(v.denied_at);
    return renderWorkRow({
      key: `verdict:${v.id}`,
      handle: handleOf(v.dossier_id),
      status: v.decision,
      tone: denied ? 'danger' : v.spot_checked ? 'ok' : 'warn',
      summary: v.quote ? `“${v.quote}”` : goalOf(v.dossier_id, v.dossier_title || v.dossier_goal) || shortID(v.id),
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
        ref(v.dossier_id, v.dossier_title || v.dossier_goal),
      ],
    });
  });
  const sec = el('section', { class: 'section stack', 'data-section': 'relayed-verdicts' });
  sec.appendChild(renderSectionHeader(t('team.relayed.title'), { subtitle: t('team.relayed.subtitle'), count: relayed.length }));
  sec.appendChild(el('div', { class: 'stack-sm' }, ...rows));
  return sec;
}

function positionRecord(steerRow, fallbackId, effective) {
  return record({
    steer_id: steerRow?.id || fallbackId,
    effective: effective ? t('team.pos.effectiveBadge') : '',
    author: steerRow ? principalText(steerRow.author) : '',
    on_behalf_of: steerRow?.on_behalf_of,
    scope: steerRow?.scope,
    applied_rev: steerRow?.applied_rev,
    summary: steerRow ? steerRow.summary || '—' : t('team.pos.missing'),
  });
}

function conflictsSection(conflicts, dissents, asOf, ref, handleOf, goalOf) {
  const rows = conflicts.map((row) => {
    const c = row.conflict;
    const timing = [
      c.opened_at ? t('team.conflicts.opened', { time: fmtRelative(c.opened_at, asOf) }) : '',
      c.resolved_at ? t('team.conflicts.resolved', { time: fmtRelative(c.resolved_at, asOf) }) : '',
    ].filter(Boolean).join(' · ');
    const eff = c.effective_steer_id;
    const insets = [
      renderEvidenceInset(record({
        conflict_id: c.id,
        dossier_id: c.dossier_id,
        owner: c.owner,
        resolution_steer_id: c.resolution_steer_id,
        resolution_verdict_id: c.resolution_verdict_id,
      }), t('team.inset.conflict')),
      renderEvidenceInset(positionRecord(row.previous_steer, c.previous_steer_id, eff === c.previous_steer_id), t('team.pos.previous')),
      renderEvidenceInset(positionRecord(row.challenging_steer, c.challenging_steer_id, eff === c.challenging_steer_id), t('team.pos.challenging')),
    ];
    if (row.effective_steer && eff !== c.previous_steer_id && eff !== c.challenging_steer_id) {
      insets.push(renderEvidenceInset(positionRecord(row.effective_steer, eff, true), t('team.pos.effective')));
    }
    return renderWorkRow({
      key: `conflict:${c.id}`,
      handle: handleOf(c.dossier_id),
      status: row.open ? 'contested' : 'resolved',
      tone: row.open ? 'warn' : 'ok',
      summary: goalOf(c.dossier_id, row.dossier_title || row.dossier_goal) || shortID(c.id),
      meta: meta(
        mono(shortID(c.id)),
        el('span', {}, `${t('team.conflicts.owner')}: `, mono(c.owner || '—')),
        timing,
        row.open ? renderAwaitingHuman() : null,
      ),
      detail: [...insets, ref(c.dossier_id, '')],
    });
  });
  const dissentRows = dissents.map((d) => renderWorkRow({
    key: `dissent:${d.id}`,
    handle: handleOf(d.dossier_id),
    status: d.scope,
    tone: 'warn',
    summary: d.summary || '—',
    meta: meta(
      principalText(d.author),
      d.on_behalf_of ? t('team.dissents.for', { who: d.on_behalf_of }) : '',
      when(d.created_at, asOf),
    ),
    detail: renderEvidenceInset(record({
      steer_id: d.id,
      dossier_id: d.dossier_id,
      author: principalText(d.author),
      on_behalf_of: d.on_behalf_of,
      scope: d.scope,
      kind: d.kind,
      overrides: d.overrides,
      disposition: d.disposition,
      summary: d.summary,
    }), t('team.inset.dissent')),
  }));
  const sec = el('section', { class: 'section stack', 'data-section': 'conflicts-dissents' });
  sec.appendChild(renderSectionHeader(t('team.conflicts.title'), { subtitle: t('team.conflicts.subtitle') }));
  if (rows.length) sec.appendChild(el('div', { class: 'stack-sm', 'data-key': 'conflicts' }, ...rows));
  if (dissentRows.length) {
    sec.appendChild(el('h3', { class: 'subsection-title', 'data-key': 'dissents-h' }, t('team.dissents.heading', { n: dissents.length })));
    sec.appendChild(el('div', { class: 'stack-sm', 'data-key': 'dissents' }, ...dissentRows));
  }
  return sec;
}

// --- Decisions: the attention split, in the open (L0, K4) ---

// l3Row is a compact, read-only line for one item L3 is deciding on the owner's behalf: handle · title · kind ·
// since. It opens the detail panel, the same as a feed handle.
function l3Row(ctx, it) {
  const handle = it.handle || '';
  const parts = [
    handle ? mono(handle) : el('span', { class: 'mono muted' }, shortID(it.dossier_id || it.ask_id || '')),
    el('span', {}, it.title || '—'),
    el('span', { class: 'muted small' }, t(`activity.decisions.l3Kind.${it.kind}`)),
    it.since ? el('span', { class: 'muted small' }, fmtRelative(it.since)) : null,
  ].filter(Boolean);
  if (!handle) return el('div', { class: 'decisions-l3-row row wrap muted', 'data-key': `l3:${it.ask_id || it.title}` }, ...parts);
  const row = el('a', { class: 'decisions-l3-row row wrap link', href: `#/work/${encodeURIComponent(handle)}`, 'data-key': `l3:${it.dossier_id}` }, ...parts);
  row.addEventListener('click', (e) => {
    if (e.defaultPrevented || e.button || e.metaKey || e.ctrlKey || e.shiftKey) return;
    e.preventDefault();
    import('../lib/item-detail.js').then((m) => m.openItem(ctx, handle), () => {});
  });
  return row;
}

function decisionsBody(ctx, view) {
  const owner = list(view.owner);
  const l3 = list(view.l3);
  const needsYou = el('section', { class: 'section stack', 'data-section': 'needs-you' },
    renderSectionHeader(t('activity.decisions.needsYou'), { subtitle: t('activity.decisions.needsYouSub') }));
  const host = el('div', { 'data-key': 'needs-you-host' });
  needsYou.append(el('a', { href: "#/now?inbox", class: "link" }, t("inbox.title")), host);
  import('../lib/attention.js').then((m) => {
    host.replaceChildren(m.renderQueue(ctx, { items: owner, idle: owner.length ? null : { l3: l3.length } }));
  });
  const handling = el('section', { class: 'section stack', 'data-section': 'l3-handling' },
    renderSectionHeader(t('activity.decisions.l3Handling'), { count: l3.length }),
    l3.length
      ? el('div', { class: 'stack-sm', 'data-key': 'l3-rows' }, ...l3.map((it) => l3Row(ctx, it)))
      : el('p', { class: 'muted small', 'data-key': 'l3-empty' }, t('activity.decisions.l3Empty')));
  return el('div', { class: 'stack', 'data-view': 'decisions' }, needsYou, handling);
}

async function loadDecisions(ctx, body) {
  try {
    const view = await api.getAttention();
    body.replaceChildren(decisionsBody(ctx, view));
  } catch (err) {
    body.replaceChildren(el('div', { class: 'banner banner-danger', role: 'alert' },
      el('div', {}, t('activity.loadFailed', { error: err?.message || err })),
      el('button', { class: 'btn btn-sm', type: 'button', onclick: () => loadDecisions(ctx, body) }, t('common.retry'))));
  }
}

// --- page chrome: header + the Feed/Decisions switch ---

const sectionOf = (ctx) => (SECTIONS.includes(ctx?.route?.params?.section) ? ctx.route.params.section : 'feed');
const hashOf = (section) => `#/activity${section === 'decisions' ? '/decisions' : ''}`;

function markNav(s) {
  s.nav.dataset.active = String(SECTIONS.indexOf(s.section));
  for (const a of s.nav.querySelectorAll('a')) {
    if (a.dataset.sectionLink === s.section) a.setAttribute('aria-current', 'page'); else a.removeAttribute('aria-current');
  }
}

function showSection(s) {
  s.body.replaceChildren();
  if (s.section === 'decisions') {
    s.fs = null;
    s.body.append(el('div', { 'data-view': 'decisions-loading' }));
    loadDecisions(s.ctx, s.body);
    return;
  }
  s.fs = buildFeed(s.ctx);
  s.body.append(s.fs.page);
  setPrincipal(s.ctx?.me?.auth?.principal?.id);
  startFeed(s.fs);
}

export async function render(root, ctx = {}) {
  const s = { ctx, section: sectionOf(ctx) };
  shells.set(root, s);
  s.mark = el('span', { class: 'switch-mark', 'aria-hidden': 'true' });
  s.nav = el('nav', { class: 'insights-switch activity-switch', 'aria-label': t('activity.switchLabel') }, s.mark,
    ...SECTIONS.map((name) => el('a', {
      href: hashOf(name), 'data-section-link': name,
      onclick: (e) => {
        e.preventDefault();
        if (s.section === name) return;
        s.section = name;
        markNav(s);
        history.pushState(null, '', hashOf(name));
        showSection(s);
      },
    }, t(`shell.view.${name}`))));
  s.body = el('div', { class: 'activity-body', 'data-key': 'body' });
  markNav(s);
  const page = el('div', { class: 'view view-activity page', 'data-view': 'activity' },
    renderPageHeader(t('shell.view.activity')), s.nav, s.body);
  root.replaceChildren(page);
  showSection(s);
}

// A live refresh re-reads the shown section and patches it in place; nothing else is rebuilt.
export async function update(root, ctx = {}) {
  const s = shells.get(root);
  if (!s) return;
  s.ctx = ctx;
  if (s.section === 'decisions') return void loadDecisions(s.ctx, s.body);
  if (s.fs) await updateFeed(s.fs, ctx);
}
