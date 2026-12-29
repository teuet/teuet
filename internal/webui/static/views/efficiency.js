// Insights section: Efficiency — a verdict strip (are we saving effort, what is off target), then health groups as compact tables, predictability, paired audit health (SPEC §13, §14.1–§14.2).
// insights.js owns the page chrome (header, switch, window buttons, live morph); this module fetches and builds the body. Raw evidence opens in the drawer, never inline.
import { DEFAULT_DAYS, efficiencyRange } from '../lib/efficiency-window.js';
import * as api from '../lib/api.js';
import { t } from '../lib/i18n.js';
import { frame } from '../lib/motion.js';
import { getSnapshotTime, shortID, fmtTime, fmtRelative, fmtUSD, fmtPct, fmtNum, fmtDurationSec } from '../lib/format.js';
import {
  el,
  dossierLink,
  renderReading as renderReadingRaw,
  renderBasisPill as renderBasisPillRaw,
  renderStatusPill,
  renderUnavailable,
  renderTonePill,
  renderChip,
  renderEvidenceButton,
  renderSectionHeader,
  renderEmptyState,
  renderKpi,
  renderFactStrip,
  renderEvidenceInset,
  renderWorkRow,
  renderBar,
  humanToken,
  evidenceLabel,
} from '../lib/components.js';

// Every value on this page is measured unless marked: only estimated/unavailable bases get a pill.
const renderReading = (reading, fmt, opts) => renderReadingRaw(reading, fmt, { ...opts, showBasis: false });
const renderBasisPill = (basis, reason) => (String(basis).toLowerCase() === 'measured' ? null : renderBasisPillRaw(basis, reason));

const METRIC_META = {
  active_corrections_per_confirmed: { better: 'lower', kind: 'ratio_per' },
  post_confirmation_defect_rate: { better: 'lower', kind: 'pct' },
  // Their Ratio is run-settlement coverage (settled/total intersecting runs), not the fraction
  // behind the dollar value, so it needs its own label — a bare "(n/d)" next to a $ or % value
  // reads as if it were that value's own numerator/denominator, and for these two it never is.
  cost_per_confirmed_dossier: { better: 'lower', kind: 'usd', ratioLabel: 'runsSettled' },
  ask_response_median_seconds: { better: 'lower', kind: 'duration' },
  ask_response_p95_seconds: { better: 'lower', kind: 'duration' },
  human_interventions_per_confirmed: { better: 'lower', kind: 'ratio_per' },
  ai_decision_overturn_rate: { better: 'lower', kind: 'pct' },
  meta_overhead_share: { better: 'lower', kind: 'pct', cap: 0.15, ratioLabel: 'runsSettled' },
  linkage_rate: { better: 'higher', kind: 'pct' },
  active_global_rule_count: { better: 'lower', kind: 'count', capCount: 15 },
  audit_precision: { better: 'higher', kind: 'pct' },
  audit_catch_rate: { better: 'higher', kind: 'pct' },
};

function formatMetricScalar(value, kind) {
  switch (kind) {
    case 'pct': return fmtPct(value);
    case 'usd': return fmtUSD(value);
    case 'duration': return fmtDurationSec(value);
    case 'count': return fmtNum(value, 0);
    default: return fmtNum(value, 2);
  }
}

// Health themes: every reading belongs to exactly one, in reading order. Unknown names land in the last theme.
const THEMES = [
  { key: 'autonomy', metrics: ['human_interventions_per_confirmed', 'ai_decision_overturn_rate', 'active_corrections_per_confirmed', 'ask_response_median_seconds', 'ask_response_p95_seconds'] },
  { key: 'quality', metrics: ['post_confirmation_defect_rate'] }, // audit precision + catch rate are appended as a pair
  { key: 'throughput', metrics: ['linkage_rate'] },
  { key: 'cost', metrics: ['cost_per_confirmed_dossier', 'meta_overhead_share', 'active_global_rule_count'] },
];

const STALE_AFTER_MS = 5 * 60 * 1000; // a reading older than this shows its age
const NEAR_CAP = 0.8; // a capped metric turns "near cap" at 80% of its cap

// Display tone for a reading against its already-defined cap (SPEC §15). Metrics without a
// defined target stay neutral: this view never invents a threshold (K4).
function metricTone(meta, reading) {
  if (!reading || reading.unavailable || reading.value == null) return 'unavail';
  const cap = meta.cap ?? meta.capCount;
  if (cap == null) return null;
  if (reading.value > cap) return 'danger';
  return reading.value > cap * NEAR_CAP ? 'warn' : 'ok';
}

const TONE_LABEL = { ok: 'efficiency.status.ok', warn: 'efficiency.status.warn', danger: 'efficiency.status.over' };

const arr = (v) => (Array.isArray(v) ? v : []);
const missing = (name) => ({ name, reading: { unavailable: t('efficiency.audit.missing') } });
const dash = '—';

const dossierChips = (ids, ctx, handles) =>
  el('span', { class: 'row wrap', 'data-named-dossiers': 'true' },
    ...ids.map((id) => dossierLink(ctx, id, handles.get(id)?.handle || shortID(id))));

// The delta of a metric against its prior-window reading (SPEC §5.2 item 7, §4.3): an arrow, the
// absolute change formatted to the metric's own precision, "vs prior Nd", coloured by whether the
// move is in the metric's good direction. A metric with no prior-window reading shows no delta node
// at all — tiles and rows alike — rather than repeating "no prior data" everywhere; the page states
// that once, under the verdict tiles (SPEC §4.3).
function metricDelta(m, meta, days) {
  const cur = m.reading || {};
  if (cur.unavailable || cur.value == null) return null;
  const prior = m.prior;
  if (!prior || prior.unavailable || prior.value == null) return null;
  const diff = cur.value - prior.value;
  const dir = Math.abs(diff) < 1e-9 ? 'flat' : diff > 0 ? 'up' : 'down';
  const good = dir === 'flat' ? null : (meta.better === 'higher') === (dir === 'up');
  const tone = good == null ? 'flat' : good ? 'good' : 'bad';
  const arrow = dir === 'flat' ? '→' : dir === 'up' ? '▲' : '▼';
  const amount = formatMetricScalar(Math.abs(diff), meta.kind);
  return el('span', { class: 'metric-delta', 'data-delta': tone },
    el('span', { 'aria-hidden': 'true' }, arrow), ` ${amount} `,
    el('span', { class: 'muted' }, t('efficiency.delta.vsPrior', { days })),
    cur.basis === 'estimated' || prior.basis === 'estimated' ? renderBasisPill('estimated', cur.note || prior.note) : null);
}

// The one bold reading of a MetricReading as plain text or an unavailable node (SPEC §13.4, K7).
// n<10 shows the raw fraction, never a percentage — but only when that fraction is the value's own
// numerator/denominator (no ratioLabel): a labelled ratio (e.g. run-settlement coverage) is a
// different count from the value and must never stand in for it.
function metricValue(m, meta) {
  const reading = m.reading || {};
  const ratio = m.ratio || null;
  const n = m.sample_size ?? 0;
  const coverage = ratio && meta.ratioLabel ? t(`efficiency.ratio.${meta.ratioLabel}`, { n: ratio.numerator, of: ratio.denominator }) : null;
  if (reading.unavailable) return { node: renderUnavailable(reading.unavailable), ratio: coverage };
  if (ratio && ratio.denominator > 0 && n > 0 && n < 10 && !meta.ratioLabel) return { text: `${ratio.numerator}/${ratio.denominator}`, small: true };
  if (reading.value == null) return { node: renderUnavailable(t('efficiency.noMeasurement')) };
  const f = formatMetricScalar(reading.value, meta.kind);
  const ratioText = ratio && ratio.denominator > 0
    ? (coverage || `(${ratio.numerator}/${ratio.denominator})`)
    : null;
  return { text: meta.capCount ? `${f} / ${meta.capCount}` : f, ratio: ratioText };
}

// A view/metric's own Evidence carries a count and digest, never the id list (live-budget
// requirement 1); evidenceCount/artifactCountOf fall back to array length for a caller (a test
// fixture, mainly) that still hands over the raw ids directly.
const evidenceCountOf = (evidence) => evidence?.event_count ?? arr(evidence?.event_ids).length;
const artifactCountOf = (evidence) => evidence?.artifact_count ?? arr(evidence?.artifact_hashes).length;

// windowOf turns an as_of timestamp and a day count back into the {from, to} the view was
// actually computed over, so a scoped evidence read asks the same window the metric did.
function windowOf(asOf, days) {
  const to = asOf ? new Date(asOf) : null;
  if (!to || Number.isNaN(to.getTime())) return undefined;
  return { from: new Date(to.getTime() - days * 86400 * 1000).toISOString(), to: to.toISOString() };
}

// "evidence (n)": the one way raw ids are reached; it opens the drawer and never expands inline.
// Used once per page, in the footer (SPEC §4.3). scope/window let the button fetch the ids on
// demand when this Evidence is only a count and digest.
function evidenceLink(evidence, ctx, title, extra = {}, scope, window) {
  const eventCount = evidenceCountOf(evidence) + arr(extra.observation_ids).length;
  const artifactCount = artifactCountOf(evidence);
  if (eventCount + artifactCount === 0) return null;
  const merged = {
    artifact_hashes: arr(evidence?.artifact_hashes), artifact_count: artifactCount,
    event_ids: [...arr(evidence?.event_ids), ...arr(extra.observation_ids)], event_count: eventCount,
  };
  const link = renderEvidenceButton(merged, ctx, { title, label: evidenceLabel(eventCount, artifactCount), scope, window });
  link.classList.add('evidence-link');
  return link;
}

// A metric row's evidence: a small "↗" icon button with an accessible name, inline at the end of
// the row (SPEC §4.3) — never a separate underlined "evidence (n)" line under the name. scope/
// window let a click fetch the ids on demand when this Evidence is only a count and digest.
function evidenceIcon(evidence, ctx, title, extra = {}, scope, window) {
  const observationIDs = arr(extra.observation_ids);
  const eventCount = evidenceCountOf(evidence) + observationIDs.length;
  const artifactCount = artifactCountOf(evidence);
  const n = eventCount + artifactCount;
  if (n === 0) return null;
  const eventIDs = [...arr(evidence?.event_ids), ...observationIDs];
  const artifactHashes = arr(evidence?.artifact_hashes);
  const label = evidenceLabel(eventCount, artifactCount);
  return el('button', {
    type: 'button',
    class: 'evidence-link evidence-icon',
    'aria-label': title ? `${title} – ${label}` : label,
    title: label,
    onclick: (ev) => {
      ev.stopPropagation();
      ctx?.openEvidence?.({ title: title || t('common.evidenceTitle'), eventIDs, artifactHashes, eventCount, artifactCount, scope, window });
    },
  }, '↗');
}

// The tooltip carries the category jargon (primary / diagnostic / weight) so rows stay clean.
const categoryTitle = (m) => (m.category ? t(`efficiency.category.${m.category}`) : undefined);
const labelOf = (m) => (METRIC_META[m.name] ? t(`efficiency.metric.${m.name}`) : m.name.replaceAll('_', ' '));
const capText = (meta) => (meta.cap != null ? fmtPct(meta.cap) : meta.capCount != null ? String(meta.capCount) : null);

// One MetricReading as a table row: metric | value | (delta) | (target) | n, evidence an icon at
// the row's end. On the phone each row is a stacked block of label/value pairs. hasDelta/
// hasTarget are decided once per table (never per row) by whether ANY row in it actually has that
// data: a column every row would leave empty is dropped from the table entirely, not printed as
// dead width (SPEC §4.3) — see hasDeltaFor/hasTargetFor and metricsTable below.
function metricRow(m, asOf, ctx, handles, days, hasDelta, hasTarget) {
  const meta = METRIC_META[m.name] || { kind: 'num' };
  const reading = m.reading || {};
  const tone = metricTone(meta, reading);
  const v = metricValue(m, meta);
  const named = arr(m.named_dossiers);
  const cap = capText(meta);

  const nameCell = el('td', { class: 'metric-name', title: categoryTitle(m) },
    el('span', { class: 'metric-label' }, labelOf(m)),
    // Few named dossiers are the point of a small sample; the ids themselves live in the drawer.
    named.length > 0 && (v.small || named.length <= 3)
      ? el('span', { class: 'row wrap small' }, el('span', { class: 'muted' }, t('efficiency.named')), dossierChips(named, ctx, handles))
      : null);
  // A non-measured basis is a pill on the value itself; there is no separate Basis column (SPEC §4.3).
  const old = reading.freshness && !reading.unavailable && Date.parse(asOf) - Date.parse(reading.freshness) > STALE_AFTER_MS;
  const valueCell = el('td', { class: 'metric-value', title: reading.freshness ? fmtTime(reading.freshness) : undefined },
    v.node || el('span', { class: 'num', 'data-small-sample': v.small ? 'true' : null }, v.text),
    v.ratio ? el('span', { class: 'muted mono small num' }, v.ratio) : null,
    !reading.unavailable && reading.basis ? renderBasisPill(reading.basis, reading.note) : null,
    old ? el('span', { class: 'muted small' }, ` ${fmtRelative(reading.freshness, asOf)}`) : null,
    v.small ? renderTonePill(t('efficiency.smallSampleN', { n: m.sample_size ?? 0 }), 'warn') : null,
    TONE_LABEL[tone] ? renderTonePill(t(TONE_LABEL[tone]), tone) : null);
  const deltaCell = hasDelta ? el('td', { class: 'metric-delta-cell' }, metricDelta(m, meta, days)) : null;
  // Target only prints a real numeric cap; the old "lower/higher is better" text is gone — the delta's colour carries direction.
  const targetCell = hasTarget ? el('td', { class: 'muted small metric-target' }, cap != null ? t('efficiency.target.cap', { cap }) : null) : null;
  const nCell = el('td', { class: 'mono num small metric-n' }, String(m.sample_size ?? 0),
    evidenceIcon(m.evidence, ctx, t('efficiency.metricEvidence', { label: labelOf(m) }), { observation_ids: m.observation_ids },
      `efficiency:${m.name}`, windowOf(asOf, days)));
  const tr = el('tr', { 'data-key': m.name, 'data-metric': m.name, 'data-category': m.category || '', 'data-tone': tone || 'neutral' },
    nameCell, valueCell, deltaCell, targetCell, nCell);
  return tr;
}

// Consecutive unavailable readings that share one reason collapse into a single line naming them all (K7 keeps the reason).
function unavailableRun(run, hasDelta, hasTarget) {
  const reason = run[0].reading.unavailable;
  const colspan = 3 + (hasDelta ? 1 : 0) + (hasTarget ? 1 : 0);
  return el('tr', { 'data-key': `unavail:${run[0].name}`, 'data-unavail-group': run.map((m) => m.name).join(' '), 'data-tone': 'unavail' },
    el('td', { colspan }, el('span', { class: 'unavail-names' }, `${run.map(labelOf).join(', ')}: `), renderUnavailable(reason)));
}

function metricRows(list, asOf, ctx, handles, days, hasDelta, hasTarget) {
  const rows = [];
  for (let i = 0; i < list.length;) {
    const reason = list[i].reading?.unavailable;
    let j = i + 1;
    while (reason && !list[i].ratio && j < list.length && !list[j].ratio && list[j].reading?.unavailable === reason) j++;
    rows.push(j - i > 1 ? unavailableRun(list.slice(i, j), hasDelta, hasTarget) : metricRow(list[i], asOf, ctx, handles, days, hasDelta, hasTarget));
    i = j;
  }
  return rows;
}

// hasDeltaFor/hasTargetFor decide, once per table from every row it is about to show (list may
// include a quality table's paired audit rows, appended by the caller), whether the Delta/Target
// column has anything in it at all. A metric with no prior-window reading or no numeric cap still
// renders — K7, it is never hidden — but a whole column no row in the table can fill is dropped
// instead of printed empty (SPEC §4.3, requirement: empty metric columns are hidden).
const hasDeltaFor = (list, days, anyPrior) => anyPrior && list.some((m) => metricDelta(m, METRIC_META[m.name] || { kind: 'num' }, days) != null);
const hasTargetFor = (list) => list.some((m) => capText(METRIC_META[m.name] || {}) != null);

function metricsTable(list, asOf, ctx, handles, days, hasDelta, hasTarget, ...extraBodies) {
  const cols = ['metric', 'value', hasDelta && 'delta', hasTarget && 'target', 'n'].filter(Boolean);
  const head = cols.map((k) => el('th', { scope: 'col', class: `metric-th-${k}` }, t(`efficiency.col.${k}`)));
  return el('div', { class: 'table-wrap', 'data-key': 'rows' },
    el('table', { class: 'table metric-table', 'data-cols': cols.join(' ') }, el('thead', {}, el('tr', {}, ...head)),
      el('tbody', {}, ...metricRows(list, asOf, ctx, handles, days, hasDelta, hasTarget)), ...extraBodies));
}

// The verdict: the four numbers that answer "saving effort without hurting quality?", anything over its cap named first.
// Headline numbers insights.js ticks on a live change (kind -> formatter lives there).
const TICK_KINDS = new Set(['pct', 'usd', 'ratio_per', 'count']);
const VERDICT = ['human_interventions_per_confirmed', 'cost_per_confirmed_dossier', 'post_confirmation_defect_rate', 'meta_overhead_share'];

function verdictSection(all, days, anyPrior) {
  const off = all.filter((m) => ['danger', 'warn'].includes(metricTone(METRIC_META[m.name] || {}, m.reading)));
  const offLine = el('p', { class: `off-target${off.length ? ' tone-danger' : ''}`, 'data-off-target': off.length ? off.map((m) => m.name).join(' ') : 'none' },
    el('strong', {}, `${t('efficiency.off.title')}: `),
    off.length === 0 ? t('efficiency.off.none')
      : off.map((m) => {
        const meta = METRIC_META[m.name];
        const over = metricTone(meta, m.reading) === 'danger';
        return t(over ? 'efficiency.off.over' : 'efficiency.off.near', { label: labelOf(m), value: formatMetricScalar(m.reading.value, meta.kind), cap: capText(meta) });
      }).join(' '));
  const blocks = VERDICT.map((name) => all.find((m) => m.name === name)).filter(Boolean).map((m) => {
    const meta = METRIC_META[m.name];
    const v = metricValue(m, meta);
    const tone = metricTone(meta, m.reading);
    const cap = capText(meta);
    // A target shows only when it is numeric; direction otherwise rides on the delta's colour alone (SPEC §4.3).
    const block = renderKpi(labelOf(m), v.node || v.text, {
      key: m.name, tone: tone && tone !== 'unavail' ? tone : undefined,
      hint: cap != null ? t('efficiency.target.cap', { cap }) : null,
    });
    block.dataset.verdict = m.name;
    // The per-tile delta/"no prior data" line only exists when some metric in the window has
    // prior data; when none does, the page says so once in the footer instead (SPEC §4.3).
    const delta = anyPrior ? metricDelta(m, meta, days) : null;
    if (delta) block.appendChild(delta);
    const value = block.querySelector('.kpi-value');
    if (m.reading?.basis === 'estimated') value.after(renderBasisPill('estimated', m.reading.note));
    if (!v.node && !v.small && TICK_KINDS.has(meta.kind)) Object.assign(value.dataset, { tick: String(meta.kind === 'pct' ? m.reading.value * 100 : m.reading.value), tickKind: meta.kind, tickKey: m.name });
    return block;
  });
  // No section heading here: the sentence itself must sit near the page top (SPEC §4.3), so nothing precedes it.
  return el('section', { class: 'section', 'data-section': 'verdict' }, offLine,
    el('div', { class: 'verdict-strip', 'data-key': 'blocks' }, ...blocks), noPriorNote(all, anyPrior));
}

// Once some metric in the window does have prior data, the per-metric "no prior data" line
// disappears (metricDelta already returns an empty cell for it); this single line under the tiles
// says, once, which metrics still have none — or the generic fallback when most of them don't
// (SPEC §4.3).
function noPriorNote(all, anyPrior) {
  if (!anyPrior) return null; // the whole-system case already has its own once-only footer line
  const hasPrior = (m) => m?.prior && m.prior.value != null;
  const priorless = all.filter((m) => !m.reading?.unavailable && m.reading?.value != null && !hasPrior(m));
  if (priorless.length === 0) return null;
  const text = priorless.length > all.length / 2
    ? t('efficiency.noPriorWindow.most')
    : t('efficiency.noPriorWindow.named', { names: priorless.map(labelOf).join(', ') });
  return el('p', { class: 'muted small', 'data-key': 'no-prior-note' }, text);
}

// A section whose metrics are all unavailable (and carries no extra body) collapses to one muted line (SPEC §4.3).
function themeSection(th, list, asOf, ctx, handles, days, anyPrior, extraMetrics = [], note = null) {
  const allUnavailable = list.length > 0 && extraMetrics.length === 0 && list.every((m) => m.reading?.unavailable && !m.ratio);
  let body;
  if (list.length === 0 && extraMetrics.length === 0) {
    body = el('p', { class: 'small muted', 'data-key': 'unavailable' }, t('efficiency.primary.empty'));
  } else if (allUnavailable) {
    body = el('p', { class: 'small muted', 'data-key': 'unavailable' },
      t('efficiency.section.unavailable', { names: list.map(labelOf).join(', '), reason: humanToken('reason', list[0].reading.unavailable) }));
  } else {
    const combined = [...list, ...extraMetrics];
    const hasDelta = hasDeltaFor(combined, days, anyPrior);
    const hasTarget = hasTargetFor(combined);
    const extra = extraMetrics.length > 0
      ? el('tbody', { 'data-key': 'audit-pair', 'data-audit-pair': 'precision-catch' }, ...extraMetrics.map((m) => metricRow(m, asOf, ctx, handles, days, hasDelta, hasTarget)))
      : null;
    body = metricsTable(list, asOf, ctx, handles, days, hasDelta, hasTarget, extra);
  }
  return section(`theme-${th.key}`, t(`efficiency.theme.${th.key}`), t(`efficiency.theme.${th.key}.sub`), body, note);
}

function section(name, title, sub, ...children) {
  return el('section', { class: 'section', 'data-section': name },
    renderSectionHeader(title, { subtitle: sub }), ...children);
}

// Goal nodes give every dossier its handle; a failed fetch only degrades to short ids (K7: never
// fatal). The goals view (handles, objective titles) doesn't vary with the efficiency window, so
// one fetch serves every window change this session instead of repeating the ~1MB request on each
// range click; a failed fetch is not cached, so the next window click retries it.
let goalsOnce = null;
export async function loadGoals() {
  if (!goalsOnce) {
    goalsOnce = api.getGoals().then((goals) => ({
      history_since: goals?.history_since, as_of: goals?.as_of,
      // DAG nodes carry Title, not the full Goal text, off the wire (live-budget requirement 2).
      handles: Object.fromEntries(arr(goals?.dag).map((n) => [n.dossier_id, { handle: n.handle, title: n.title, objective_id: n.objective_id }])),
      objectives: arr(goals?.objectives).map((o) => ({ id: o.objective.id, handle: o.objective.handle, title: o.objective.title })),
    })).catch(() => { goalsOnce = null; return { handles: {}, objectives: [] }; });
  }
  return goalsOnce;
}

// Every preset (28d included) sends an explicit window so all presets are computed the same way.
// The result is plain JSON so insights.js can cache it.
export async function fetchData(days = DEFAULT_DAYS, asOf) {
  const firstSnapshot = asOf && new Date(asOf);
  const to = firstSnapshot && Number.isFinite(firstSnapshot.getTime()) ? firstSnapshot : getSnapshotTime() || new Date();
  const [view, goals] = await Promise.all([api.getEfficiency(efficiencyRange(days, to)), loadGoals()]);
  return { view, ...goals };
}

export function build({ view, handles: handleMap, objectives }, ctx, firstPaint = false) {
  const handles = new Map(Object.entries(handleMap));
  ctx?.setFreshness?.(view);
  const asOf = view.as_of;
  const win = view.window ?? {};
  const days = win.from && win.to ? Math.round((Date.parse(win.to) - Date.parse(win.from)) / 86400000) : DEFAULT_DAYS;
  const ah = view.audit_health;
  const all = [...arr(view.primary), ...arr(view.diagnostic), ...arr(view.weight)];
  const auditPair = ah ? [ah.precision || missing('audit_precision'), ah.catch_rate || missing('audit_catch_rate')] : [];
  // The Delta column/tile line only exists at all once some metric in the window has prior-window
  // data; when the whole system is younger than one window, say that once in the footer instead
  // of repeating "no prior data" on every tile and row (SPEC §4.3).
  const hasPrior = (m) => m?.prior && m.prior.value != null;
  const anyPrior = [...all, ...auditPair].some(hasPrior);

  const page = el('div', { class: 'view view-efficiency page', 'data-view': 'efficiency' });

  // Verdict first — it sits right under the chrome; every provenance line moves to the footer (SPEC §4.3).
  page.appendChild(verdictSection(all, days, anyPrior));
  const fill = () => {
    if (view.item_elapsed) page.appendChild(itemElapsedSection(view.item_elapsed));
    const byName = (name) => all.find((m) => m.name === name);
    const groups = THEMES.map((th) => th.metrics.map(byName).filter(Boolean));
    const placed = new Set(groups.flat());
    groups[groups.length - 1].push(...all.filter((m) => !placed.has(m)));
    THEMES.forEach((th, i) => {
      // Audit precision and catch rate are always reported together, inside the quality group; the
      // pair shares that table's own Delta/Target columns, so it is passed as data here, not a
      // pre-built tbody -- themeSection decides those columns from the whole table's rows, pair included.
      const extraMetrics = th.key === 'quality' && ah ? auditPair : [];
      const note = th.key === 'cost' && view.shared_supervisor_cost
        ? el('p', { class: 'small', 'data-key': 'shared-supervisor-cost' },
          t('efficiency.cost.sharedSupervisor'), ' ', renderReading(view.shared_supervisor_cost, fmtUSD))
        : null;
      page.appendChild(themeSection(th, groups[i], asOf, ctx, handles, days, anyPrior, extraMetrics, note));
    });
    page.appendChild(el('p', { class: 'muted small', 'data-key': 'scope' }, t('efficiency.weight.scope')));
    if (!ah) page.appendChild(renderUnavailable(t('efficiency.audit.unavailable')));

    if (view.token_waste?.length) page.appendChild(tokenWasteSection(view.token_waste));
    if (view.token_report) page.appendChild(tokenReportSection(view.token_report, ctx, handles));
    if (view.model_use) page.appendChild(modelUseSection(view.model_use));
    if (view.profiles) page.appendChild(profilesSection(view.profiles, view.profiles_total));
    page.appendChild(el('h2', { class: 'section-title', 'data-key': 'drill' }, t('efficiency.drill.title')));
    page.appendChild(auditDetails(ah, asOf, ctx, handles, days, anyPrior));
    page.appendChild(predictabilitySection(arr(view.predictability), ctx, handles));
    page.appendChild(costsSection(arr(view.dossier_costs), arr(objectives), handles, days, view.meta_overhead_totals));

    // One footer line: window range, metric definition version, basis chips, the page's own evidence (SPEC §4.3).
    // When the ledger is younger than this window, every wider window reads back only to
    // history_since and so shows the same numbers as a shorter one; naming the start date once here
    // explains that instead of leaving the windows looking stuck (SPEC §5.2 item 7).
    const basisEntries = Object.entries(view.confirmed_by_basis || {}).sort(([a], [b]) => a.localeCompare(b));
    page.appendChild(el('footer', { class: 'insights-footer row wrap small', 'data-key': 'footer' },
      el('span', { class: 'mono muted' }, t('efficiency.window', { from: win.from ? fmtTime(win.from) : dash, to: win.to ? fmtTime(win.to) : dash })),
      view.history_since ? el('span', { class: 'muted', 'data-key': 'history-since' }, t('efficiency.historySince', { date: fmtTime(view.history_since) })) : null,
      el('span', { class: 'row wrap' },
        ...(basisEntries.length > 0
          ? basisEntries.map(([basis, count]) => renderChip(`${count} ${humanToken('efficiency.basis', basis)}`))
          : [el('span', { class: 'muted' }, t('efficiency.noneInWindow'))])),
      renderChip(t('efficiency.metricDef', { ver: view.metric_def_ver ?? 1 })),
      anyPrior ? null : el('span', { class: 'muted', 'data-key': 'no-prior' }, t('efficiency.noPriorWindow')),
      evidenceLink(view.evidence, ctx, t('efficiency.viewEvidence'), {}, 'efficiency', windowOf(asOf, days))));
  };
  if (firstPaint) {
    // The verdict is real content. Attach the remaining readings after it has a
    // frame, unless a concurrent refresh has already filled this page.
    frame(() => frame(() => {
      if (page.isConnected && page.childElementCount === 1) fill();
    }));
  } else fill();
  return page;
}

const workTypeLabel = (wt) => (wt === 'all' ? t('efficiency.profiles.allTypes') : wt === 'other' ? t('efficiency.profiles.other') : wt);

function itemElapsedSection(elapsed) {
  const msg = (key, args) => t(`efficiency.elapsed.${key}`, args);
  const header = (key) => el('th', { scope: 'col' }, msg(key));
  const reading = (value) => renderReading(value, fmtDurationSec);
  const summaryRow = (key, value) => el('tr', {},
    el('th', { scope: 'row' }, msg(key)),
    el('td', {}, value(elapsed.current)),
    elapsed.prior ? el('td', {}, value(elapsed.prior)) : null);
  const summary = el('table', { class: 'table elapsed-table', 'aria-label': msg('title') },
    el('thead', {}, el('tr', {}, el('td'), header('current'), header('prior'))),
    el('tbody', {},
      el('tr', {},
        el('th', { scope: 'row' }, msg('confirmed')),
        el('td', {}, fmtNum(elapsed.current.confirmed, 0)),
        elapsed.prior ? el('td', {}, fmtNum(elapsed.prior.confirmed, 0))
          : el('td', { rowspan: 3 }, renderUnavailable(elapsed.prior_unavailable))),
      summaryRow('median', (w) => reading(w.median_seconds)),
      summaryRow('p90', (w) => reading(w.p90_seconds))));
  const breakdown = (key, w) => {
    const parts = arr(w.parts);
    const missing = w.confirmed - w.measured;
    if (!parts.length && !missing) return null;
    return el('div', { class: 'stack-sm' },
      el('h3', {}, msg(key)),
      missing ? el('p', { class: 'small muted' }, msg('missing', { count: fmtNum(missing, 0) })) : null,
      parts.length ? el('table', { class: 'table elapsed-table', 'aria-label': msg(key) },
        el('thead', {}, el('tr', {}, header('part'), header('median'), header('total'))),
        el('tbody', {}, ...parts.map((p) => el('tr', {},
          el('th', { scope: 'row' }, msg(p.name)),
          el('td', {}, fmtDurationSec(p.median_seconds)),
          el('td', {}, fmtDurationSec(p.total_seconds)))))) : null);
  };
  return section('item-elapsed', msg('title'), null,
    el('div', { class: 'stack-sm' }, summary, breakdown('current', elapsed.current),
      elapsed.prior ? breakdown('prior', elapsed.prior) : null));
}

function tokenWasteSection(readings) {
  const msg = (key, args) => t(`efficiency.tokenWaste.${key}`, args);
  const number = (n) => fmtNum(n, 0);
  const pct = (n) => fmtPct(n / 100);
  return section('token-waste', msg('title'), null, el('div', {}, ...readings.map((reading) => {
    const priced = reading.unit === 'usd';
    const tokens = msg('tokens', { waste: number(reading.waste_tokens), total: number(reading.total_tokens) });
    const amount = priced
      ? msg('estimated', { share: pct(reading.share_percent), waste: fmtUSD(reading.waste_usd), total: fmtUSD(reading.total_usd) })
      : pct(reading.share_percent);
    return el('div', {},
      el('h3', {}, reading.owner),
      el('p', {}, reading.unavailable || `${amount} · ${tokens}`),
      reading.pricing_reason ? el('p', { class: 'muted small' }, reading.pricing_reason) : null,
      reading.parts?.length ? el('ul', {}, ...reading.parts.map((part) => {
        const tokens = msg('partTokens', { tokens: number(part.tokens) });
        const amount = priced ? `${fmtUSD(part.usd)} · ${tokens}` : tokens;
        return el('li', {}, `${part.cause} · ${amount} · ${pct(part.share_percent)}`);
      })) : null);
  })));
}

function tokenReportSection(report, ctx, handles) {
  const msg = (key, args) => t(`efficiency.tokens.${key}`, args);
  const count = (value) => value == null ? msg('unavailable') : fmtNum(value, 0);
  const stage = (key) => msg(key);
  const parts = (row) => [
    row.tokens == null && row.name === 'supervisor' && row.unavailable
      ? msg('unavailableReason', { reason: humanToken('reason', row.unavailable) }) : count(row.tokens),
    ...[row.input, row.cache_write, row.cache_read, row.output].map(count),
  ];
  const columns = ['total', 'input', 'cacheWrite', 'cacheRead', 'output'];
  const table = (title, keys, rows) => el('div', { class: 'table-wrap model-use-wrap' },
    el('table', { class: 'table model-use-table', 'aria-label': msg(title) },
      el('thead', {}, el('tr', {}, ...keys.map((key) => el('th', { scope: 'col' }, msg(key))))),
      el('tbody', {}, ...rows.map((row) => el('tr', {}, ...row.map((v) => el('td', {}, v)))))));
  const confirmed = report.confirmed;
  const explanation = (run) => [
    ['turns', run.turns, count],
    ['working', run.working_seconds, fmtDurationSec],
    ['waiting', run.waiting_seconds, fmtDurationSec],
    ['perTurn', run.input_per_turn, count],
  ].filter(([, value]) => value != null)
    .map(([key, value, format]) => msg(key, { value: format(value) })).join(' · ');
  const writeCount = (value) => value == null ? msg('noData') : fmtNum(value, 0);
  return section('token-report', msg('byStage'), null, el('div', {},
    el('p', { class: 'muted small' }, msg('scope')),
    el('p', {}, msg('recorded', { value: count(report.total_tokens) })),
    table('byStage', ['stage', 'runs', ...columns, 'share'], (report.stages || []).map((g) =>
      [stage(g.name), fmtNum(g.runs, 0), ...parts(g), g.share == null ? dash : fmtPct(g.share)])),
    el('h3', {}, msg('confirmed')),
    el('p', {}, msg('summary', { count: confirmed.count, mean: count(confirmed.mean),
      median: count(confirmed.median), top: count(confirmed.top_tenth_mean) })),
    confirmed.by_task_type?.length ? table('confirmedByTaskType', ['taskType', 'items', 'mean', 'median'],
      confirmed.by_task_type.map((row) => [
        !row.task_type || row.task_type === 'no_task_type' ? msg('noTaskType') : row.task_type,
        fmtNum(row.count, 0), count(row.mean), count(row.median),
      ])) : null,
    report.further_rounds?.length ? el('h3', {}, msg('furtherRounds')) : null,
    report.further_rounds?.length ? table('furtherRounds', ['cause', 'runs', 'total', 'share'],
      report.further_rounds.map((g) => [stage(g.name), fmtNum(g.runs, 0), count(g.tokens), g.share == null ? dash : fmtPct(g.share)])) : null,
    el('h3', {}, msg('waste')),
    table('waste', ['outcome', 'total'], (report.waste || []).map((g) => [stage(g.name), count(g.tokens)])),
    el('h3', {}, msg('expensive')),
    report.expensive?.length ? table('expensive', ['run', 'item', 'stage', 'model', ...columns, 'beforeFirstWrite', 'afterFirstWrite', 'explanation'],
      report.expensive.map((run) => [shortID(run.id),
        run.item ? dossierLink(ctx, run.item, handles.get(run.item)?.handle || shortID(run.item)) : dash,
        stage(run.stage), run.model || dash, ...parts(run),
        writeCount(run.before_first_write), writeCount(run.after_first_write), explanation(run)]))
      : renderEmptyState(msg('noRuns'))));
}

function modelUseSection(rows) {
  const title = t('efficiency.modelUse.title');
  if (!rows.length) return section('model-use', title, null, renderEmptyState(t('efficiency.modelUse.empty')));

  const cols = [
    ['runtime', null],
    ['model', null],
    ['role', null],
    ['runs', null],
    ['tokens', (v) => fmtNum(v, 0)],
    ['share', fmtPct],
    ['firstPass', fmtPct],
    ['tokensPerConfirmed', (v) => fmtNum(v, 0)],
    ['costPerConfirmed', fmtUSD],
  ];
  const head = el('thead', {}, el('tr', {},
    ...cols.map(([k]) => el('th', { scope: 'col' }, t(`efficiency.modelUse.${k}`)))));
  const trs = rows.map((row) => {
    const model = [row.model, row.effort].filter(Boolean).join('@');
    return el('tr', { 'data-key': JSON.stringify([row.runtime, row.model, row.effort || '', row.role]) },
      el('td', { class: 'mono' }, row.runtime),
      el('td', { class: 'mono' }, model),
      el('td', {}, row.role),
      el('td', { class: 'mono num' }, String(row.runs ?? 0)),
      el('td', { class: 'mono num' }, renderReading(row.tokens, (v) => fmtNum(v, 0))),
      el('td', { class: 'mono num' }, renderReading(row.runtime_token_share, fmtPct)),
      el('td', { class: 'mono num' }, renderReading(row.first_pass_rate, fmtPct)),
      el('td', { class: 'mono num' }, renderReading(row.tokens_per_confirmed, (v) => fmtNum(v, 0))),
      el('td', { class: 'mono num' }, renderReading(row.cost_per_confirmed, fmtUSD)));
  });
  return section('model-use', title, null,
    el('div', { class: 'table-wrap model-use-wrap', 'data-key': 'rows' },
      el('table', { class: 'table model-use-table', 'aria-label': title }, head, el('tbody', {}, ...trs))));
}

function profilesSection(profiles, total) {
  const title = t('efficiency.profiles.title');
  if (!profiles.length) return section('model-profiles', title, null, renderEmptyState(t('efficiency.profiles.empty')));

  const columns = [
    ['firstPassOrSuccess', 'success_rate', fmtPct],
    ['rework', 'rework_rate', fmtPct],
    ['time', 'median_dispatch_to_confirmed_seconds', fmtDurationSec],
    ['cost', 'cost_usd', fmtUSD],
    ['costShare', 'declared_cost_share', fmtPct],
  ].map(([label, key, format]) => [t(`efficiency.profiles.${label}`), key, format]);
  const labels = [t('efficiency.profiles.profile'), t('efficiency.profiles.taskType'), ...columns.map(([label]) => label)];
  const head = el('thead', { class: 'rowgrid-contents' }, el('tr', { class: 'rowgrid-row' },
    ...labels.map((label) => el('th', { scope: 'col' }, label))));
  const rows = profiles.flatMap((profile) => {
    const name = [profile.model, profile.effort].filter(Boolean).join('@');
    const identity = () => el('td', { class: 'profile-identity', 'data-label': labels[0] },
      el('span', { class: 'mono' }, name), ' ', el('span', { class: 'muted small' }, profile.runtime));
    return arr(profile.by_work_type).map((work) => el('tr', {
      class: 'rowgrid-row', 'data-key': JSON.stringify([profile.runtime, profile.model, profile.effort, work.worker, work.complexity, work.work_type]),
    },
      identity(), el('td', { class: 'profile-type', 'data-label': labels[1] }, [workTypeLabel(work.work_type), work.complexity].filter(Boolean).join(' · ')),
      ...columns.map(([label, key, format]) => {
        const cellLabel = key === 'success_rate' ? t(work.worker ? 'efficiency.profiles.firstPass' : 'efficiency.profiles.success') : label;
        return el('td', { 'data-label': cellLabel }, renderReading(key === 'declared_cost_share' ? profile[key] : work[key], format));
      })));
  });
  return section('model-profiles', title, null,
    el('div', { class: 'table-wrap', 'data-key': 'rows' },
      el('table', { class: 'table profile-table', 'aria-label': title }, head,
        el('tbody', { class: 'rowgrid-contents' }, ...rows))),
    total?.has_more ? el('p', { class: 'small muted', 'data-key': 'total' },
      t('efficiency.profiles.count', { shown: profiles.length, total: total.total })) : null);
}

// The blind-sample number (SPEC §5.6): reviewed n, judged wrong k, of these dismissed by the L3
// m, and the share k/n with its 95 percent interval, which stands in for the small-sample rule.
function wrongShareBlock(w, ctx, handles) {
  const share = w?.reviewed
    ? t('efficiency.wrong.share', { share: fmtPct(w.share?.value, 0), low: fmtPct(w.low, 0), high: fmtPct(w.high, 0) })
    : renderUnavailable(w?.share?.unavailable || t('efficiency.audit.missing'));
  const line = el('p', { class: 'wrong-share-line', 'data-key': 'line' },
    t('efficiency.wrong.line', { n: w?.reviewed ?? 0, k: w?.wrong ?? 0, m: w?.dismissed ?? 0 }), ' ', share);
  return el('div', { class: 'stack-sm', 'data-metric': 'wrong_share' },
    el('h3', { class: 'metric-name' }, t('efficiency.wrong.title')),
    line,
    arr(w?.named_dossiers).length ? dossierChips(arr(w.named_dossiers), ctx, handles) : null,
    el('p', { class: 'muted small' }, t('efficiency.wrong.note')));
}

// Secondary audit health behind the quality group: finding density, blind-sample misses, dismissals.
function auditDetails(ah, asOf, ctx, handles, days, anyPrior) {
  if (!ah) return section('audit-health', t('efficiency.audit.detail'), t('efficiency.audit.sub'), renderUnavailable(t('efficiency.audit.unavailable')));
  const f100 = ah.findings_per_100_dossiers;
  const f100Value = f100 && f100.value != null ? fmtNum(f100.value, 1) : renderUnavailable(f100?.unavailable);
  const kids = [
    renderKpi(t('efficiency.audit.findings100'), f100Value, { key: 'findings100' }),
    renderFactStrip([
      { label: t('efficiency.audit.l3Provisional'), value: String(ah.l3_provisional_dismissals ?? 0) },
      { label: t('efficiency.audit.humanVerbatim'), value: String(ah.human_verbatim_dismissals ?? 0) },
      { label: t('efficiency.audit.undecided'), value: String(ah.undecided_findings ?? 0) },
    ]),
    wrongShareBlock(ah.wrong_share, ctx, handles),
  ];
  return section('audit-health', t('efficiency.audit.detail'), t('efficiency.audit.sub'), el('div', { class: 'stack-sm', 'data-key': 'rows' }, ...kids));
}

const fmtRatioX = (v) => `${fmtNum(v, 2)}×`;

// Per tier: samples, expected working time and tokens, and how far the p95 overruns them.
function predictabilitySection(rows, ctx, handles) {
  const cols = [
    ['expectedWorking', 'expected_working_seconds', fmtDurationSec],
    ['workingP95', 'p95_working_ratio', fmtRatioX],
    ['expectedTokens', 'expected_tokens', (v) => fmtNum(v, 0)],
    ['tokensP95', 'p95_tokens_ratio', fmtRatioX],
  ];
  const head = ['pred.tier', 'pred.samples', ...cols.map(([k]) => `pred.${k}`)].map((k) => el('th', { scope: 'col' }, t(`efficiency.${k}`)));
  const trs = rows.map((tp) => {
    const named = arr(tp.named_dossiers);
    return el('tr', { 'data-key': tp.tier, 'data-tier': tp.tier },
      el('td', { class: 'mono', 'data-label': t('efficiency.pred.tier') }, tp.tier),
      el('td', { class: 'mono num', 'data-label': t('efficiency.pred.samples') }, String(tp.sample_size ?? 0)),
      ...cols.map(([k, f, fmt]) => el('td', { 'data-label': t(`efficiency.pred.${k}`) }, renderReading(tp[f], fmt))));
  });
  return section('predictability', t('efficiency.pred.title'), t('efficiency.pred.sub'), trs.length === 0
    ? renderEmptyState(t('efficiency.pred.empty'))
    : el('div', { class: 'table-wrap', 'data-key': 'rows' }, el('table', { class: 'table pred-table' }, el('thead', {}, el('tr', {}, ...head)), el('tbody', {}, ...trs))));
}

const TOP_ITEMS = 10;
const readingValue = (r) => (r && r.value != null ? r.value : null);

function sumCosts(rows, field) {
  let value = 0, basis = 'measured', note;
  for (const row of rows) {
    const reading = row[field];
    if (reading?.value == null) return { unavailable: reading?.unavailable };
    value += reading.value;
    if (reading.basis === 'estimated') basis = reading.basis;
    note ||= reading.note;
  }
  return { value, basis, note };
}

function table(name, cols, rows) {
  return el('div', { class: 'table-wrap', 'data-key': name },
    el('table', { class: 'table cost-table', 'data-table': name },
      el('thead', {}, el('tr', {}, ...cols.map((c) => el('th', { scope: 'col', class: c.num ? 'num' : null }, c.label)))),
      el('tbody', {}, ...rows)));
}

const cell = (label, node, num) => el('td', { 'data-label': label, class: num ? 'num mono' : null }, node);

// Cost reads as a verdict, not a ledger: a rollup per Objective, the ten dearest items, and the full list one download away.
function costsSection(rows, objectives, handles, days, totals) {
  const L = { obj: t('efficiency.cost.objective'), items: t('efficiency.cost.items'), total: t('efficiency.cost.totalShort'), meta: t('efficiency.cost.metaShort'), share: t('efficiency.cost.share'),
    item: t('efficiency.cost.dossier'), title: t('efficiency.cost.titleCol'), state: t('efficiency.cost.state'), runs: t('efficiency.cost.runs') };
  // The subtitle names the actual window ("the last 28 days"), never the placeholder "window W" (SPEC §4.3).
  const sub = t('efficiency.cost.sub', { days });
  const settledUSD = totals && totals.settled_usd > 0 ? totals.settled_usd : null;
  if (rows.length === 0 && settledUSD == null) return section('dossier-costs', t('efficiency.cost.title'), sub, renderEmptyState(t('efficiency.cost.empty')));

  const objOf = (r) => handles.get(r.dossier_id)?.objective_id;
  const groups = objectives.map((o) => ({ id: o.id, label: o.handle || shortID(o.id), title: o.title, rows: rows.filter((r) => objOf(r) === o.id) }));
  const known = new Set(objectives.map((o) => o.id));
  const other = rows.filter((r) => !known.has(objOf(r)));
  groups.push({ id: '', label: t('efficiency.cost.other'), title: '', rows: other });
  const covered = groups.map((g) => ({ g, total: sumCosts(g.rows, 'cost_usd'), meta: sumCosts(g.rows, 'meta_usd') }));
  if (settledUSD != null) {
    const otherRow = covered.at(-1);
    const knownRows = covered.slice(0, -1);
    for (const [key, field] of [['total', 'settled_usd'], ['meta', 'meta_usd']]) {
      if (otherRow[key].value == null || knownRows.some((row) => row[key].value == null)) continue;
      const value = Math.max(0, totals[field] - knownRows.reduce((sum, row) => sum + row[key].value, 0));
      const basis = value > otherRow[key].value ? totals.basis : otherRow[key].basis;
      otherRow[key] = { value, basis, note: value > otherRow[key].value ? totals.note : otherRow[key].note };
    }
  }
  const rollup = covered.filter(({ g, total }) => g.rows.length > 0 || total.value > 0).map(({ g, total, meta }) => {
    const share = settledUSD != null && meta.value != null ? meta.value / settledUSD : null;
    const tr = el('tr', { 'data-key': g.id || 'other', 'data-objective-id': g.id },
      cell(L.obj, el('span', { class: 'cost-obj' }, renderChip(g.label), g.title ? el('span', { class: 'cost-obj-title muted' }, g.title) : null)),
      cell(L.items, String(g.rows.length), true), cell(L.total, renderReading(total, fmtUSD), true), cell(L.meta, renderReading(meta, fmtUSD), true),
      cell(L.share, el('span', { class: 'row wrap', 'data-share': share != null ? share.toFixed(3) : null },
        el('span', { class: 'share-bar' }, renderBar(share ?? 0)), share != null ? renderReading({ value: share, basis: meta.basis === 'estimated' || totals.basis === 'estimated' ? 'estimated' : totals.basis, note: totals.note }, fmtPct) : dash), true));
    return tr;
  });

  const cost = (r) => readingValue(r.cost_usd) ?? -1;
  const top = [...rows].sort((a, b) => cost(b) - cost(a)).slice(0, TOP_ITEMS).map((r) => {
    const node = handles.get(r.dossier_id);
    const handle = r.handle || node?.handle || shortID(r.dossier_id);
    return el('tr', { 'data-key': r.dossier_id, 'data-dossier-id': r.dossier_id },
      cell(L.item, el('a', { class: 'mono', href: `#/work/${handle}` }, handle)),
      cell(L.title, el('span', { class: 'cost-title' }, r.title || dash)),
      cell(L.state, renderStatusPill(r.state)),
      cell(L.total, renderReading(r.cost_usd, fmtUSD), true), cell(L.meta, renderReading(r.meta_usd, fmtUSD), true),
      cell(L.runs, String(r.run_count ?? 0), true));
  });

  const all = rows.map((r) => ({ handle: handles.get(r.dossier_id)?.handle || r.dossier_id, ...r }));
  const csv = ['handle,state,cost_usd,meta_usd,runs,cost_basis,meta_basis,cost_note', ...all.map((r) => [r.handle, r.state, readingValue(r.cost_usd) ?? '', readingValue(r.meta_usd) ?? '', r.run_count ?? 0, r.cost_usd?.basis ?? '', r.meta_usd?.basis ?? '', r.cost_usd?.note ?? ''].join(','))].join('\n');
  const download = (name, type, body, label) => el('a', { class: 'evidence-link', download: name, href: `data:${type};charset=utf-8,${encodeURIComponent(body)}` }, label);
  const n = rows.length;
  return section('dossier-costs', t('efficiency.cost.title'), sub,
    table('objective-rollup', [{ label: L.obj }, { label: L.items, num: true }, { label: L.total, num: true }, { label: L.meta, num: true }, { label: L.share, num: true }], rollup),
    // What this table counts, once: Items is dossiers with an attributable run or confirmation in
    // the window, not every item an Objective ever landed or cancelled (the Work board's own
    // counts), and Meta here excludes shadow-proposal run cost, which the verdict's Meta-overhead
    // share above does include (SPEC §6.4–§6.5, §13.3) — the two numbers answer different questions.
    el('p', { class: 'muted small cost-scope-note' }, t('efficiency.cost.scopeNote')),
    el('h3', { class: 'section-subtitle' }, t('efficiency.cost.top', { n: Math.min(TOP_ITEMS, n) })),
    table('top-items', [{ label: L.item }, { label: L.title }, { label: L.state }, { label: L.total, num: true }, { label: L.meta, num: true }, { label: L.runs, num: true }], top),
    el('p', { class: 'row wrap small', 'data-key': 'all-items' }, t('efficiency.cost.all', { n }), ' ',
      download('item-costs.csv', 'text/csv', csv, 'CSV'), ' / ', download('item-costs.json', 'application/json', JSON.stringify(all, null, 1), 'JSON')));
}
