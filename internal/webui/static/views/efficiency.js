// Insights section: Efficiency — a verdict strip (are we saving effort, what is off target), then health groups as compact tables, predictability, paired audit health (SPEC §13, §14.1–§14.2).
// insights.js owns the page chrome (header, switch, window buttons, live morph); this module fetches and builds the body. Raw evidence opens in the drawer, never inline.
import { DEFAULT_DAYS, efficiencyRange } from '../lib/efficiency-window.js';
import * as api from '../lib/api.js';
import { registerMessages, t } from '../lib/i18n.js';
import { messages as efficiencyMessages } from '../lib/messages/efficiency.js';
registerMessages(efficiencyMessages);
import { frame, reveal } from '../lib/motion.js';
import { getSnapshotTime, shortID, fmtTime, fmtUSD, fmtPct, fmtNum } from '../lib/format.js';
import { agoText, elapsedText } from "../lib/time.js";
import {
  el,
  dossierLink,
  renderReading as renderReadingRaw,
  renderCoverage,
  isPartialCoverage,
  renderBasisPill as renderBasisPillRaw,
  renderStatusPill,
  reasonText,
  renderReasonNote,
  renderTonePill,
  renderChip,
  renderEvidenceButton,
  renderSectionHeader,
  renderKpi,
  renderFactStrip,
  renderEvidenceInset,
  renderWorkRow,
  humanToken,
  evidenceLabel,
} from '../lib/components.js';

// Every value on this page is measured unless marked: only estimated/unavailable bases get a pill.
// A figure without a value never leaves its cell blank (K7): "Not available" in quiet text, its
// reason one hover (title), Enter or tap (<details>) away.
function notAvailable(reason) {
  const { text } = reasonText(reason || t('efficiency.noMeasurement'));
  const sum = el('summary', { class: 'reading-unavail-tag', title: text }, t('efficiency.notAvailable'));
  const det = el('details', { class: 'reading-unavail', 'data-unavailable': 'true' },
    sum,
    el('span', { class: 'reading-unavail-reason' }, text));
  sum.addEventListener('click', (e) => { e.preventDefault(); reveal(det); });
  return det;
}
// Where nothing can ever stand, which is not the same as missing. L0 says so with these reasons.
const NOT_APPLICABLE = new Set(['worker runs only']);
const notApplicable = (why) => el('span', { class: 'muted', 'data-not-applicable': 'true', title: why }, t('efficiency.notApplicable'));
// A value L0 reports as incomplete carries the counts it rests on.
const partialMark = (counts, note) => el('span', { class: 'partial-mark small', 'data-partial': 'true', title: note ? humanToken('reason', note) : undefined },
  el('span', { class: 'pill pill-muted' }, t('efficiency.partial')), ` ${counts}`);
const renderReading = (reading, fmt) => (reading?.value != null ? renderReadingRaw(reading, fmt, { showBasis: false })
  : NOT_APPLICABLE.has(reading?.unavailable) ? notApplicable(humanToken('reason', reading.unavailable)) : notAvailable(reading?.unavailable));
const orNotAvailable = (value, reason, fmt = String) => (value == null || value === '' ? notAvailable(reason) : fmt(value));
// A table keeps its columns when it has no rows: one quiet line stands under the header.
const rowsOr = (rows, cols, text) => (rows.length ? rows : [el('tr', { class: 'empty-row' }, el('td', { colspan: cols, class: 'muted' }, text))]);
const renderBasisPill = (basis, reason) => (String(basis).toLowerCase() === 'measured' ? null : renderBasisPillRaw(basis, reason));

const METRIC_META = {
  active_corrections_per_confirmed: { better: 'lower', kind: 'ratio_per' },
  post_confirmation_defect_rate: { better: 'lower', kind: 'pct' },
  cost_per_confirmed_dossier: { better: 'lower', kind: 'usd', ratioLabel: 'itemsPriced' },
  ask_response_median_seconds: { better: 'lower', kind: 'duration' },
  ask_response_p95_seconds: { better: 'lower', kind: 'duration' },
  human_interventions_per_confirmed: { better: 'lower', kind: 'ratio_per' },
  ai_decision_overturn_rate: { better: 'lower', kind: 'pct' },
  meta_overhead_share: { better: 'lower', kind: 'pct', cap: 0.15, ratioLabel: 'runsPriced' },
  linkage_rate: { better: 'higher', kind: 'pct' },
  active_global_rule_count: { better: 'lower', kind: 'count', capCount: 15 },
  audit_precision: { better: 'higher', kind: 'pct' },
  audit_catch_rate: { better: 'higher', kind: 'pct' },
};

function formatMetricScalar(value, kind) {
  switch (kind) {
    case 'pct': return fmtPct(value);
    case 'usd': return fmtUSD(value);
    case 'duration': return elapsedText(value);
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
const missing = (name) => ({ name, reading: { unavailable: t('efficiency.notReported') } });

const dossierChips = (ids, ctx, handles) =>
  el('span', { class: 'row wrap', 'data-named-dossiers': 'true' },
    ...ids.map((id) => dossierLink(ctx, id, handles.get(id)?.handle || shortID(id))));

// The delta of a metric against its prior-window reading (SPEC §5.2 item 7, §4.3): an arrow, the
// absolute change formatted to the metric's own precision, "vs prior Nd", coloured by whether the
// move is in the metric's good direction. Without a prior-window reading there is no delta: a tile
// leaves it out and a table row says "Not available" in its Delta cell.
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
  const partial = !reading.unavailable && reading.value != null && Boolean(coverage) && ratio.numerator > 0 && ratio.numerator < ratio.denominator;
  if (reading.unavailable) return { node: notAvailable(reading.unavailable), ratio: coverage, partial };
  if (ratio && ratio.denominator > 0 && n > 0 && n < 10 && !meta.ratioLabel) return { text: `${ratio.numerator}/${ratio.denominator}`, small: true };
  if (reading.value == null) return { node: notAvailable() };
  const f = formatMetricScalar(reading.value, meta.kind);
  const ratioText = ratio && ratio.denominator > 0
    ? (coverage || `(${ratio.numerator}/${ratio.denominator})`)
    : null;
  return { text: meta.capCount ? `${f} / ${meta.capCount}` : f, ratio: ratioText, partial };
}
// The counts beside a value: marked "partial" when L0 counted fewer than all.
const coverageNode = (v, note) => (!v.ratio ? null : v.partial ? partialMark(v.ratio, note) : el('span', { class: 'muted mono small num' }, v.ratio));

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

// One MetricReading as a table row: metric | value | delta | target | n, evidence an icon at the
// row's end. Every row has all five cells, whatever data it has. On the phone each row is a
// stacked block of label/value pairs.
function metricRow(m, asOf, ctx, handles, days) {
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
    coverageNode(v, reading.note),
    !reading.unavailable && reading.basis ? renderBasisPill(reading.basis, reading.note) : null,
    old ? el('span', { class: 'muted small' }, ` ${agoText(reading.freshness, asOf)}`) : null,
    v.small ? renderTonePill(t('efficiency.smallSampleN', { n: m.sample_size ?? 0 }), 'warn') : null,
    TONE_LABEL[tone] ? renderTonePill(t(TONE_LABEL[tone]), tone) : null);
  const deltaCell = el('td', { class: 'metric-delta-cell', 'data-label': t('efficiency.col.delta') },
    metricDelta(m, meta, days) || notAvailable(reading.unavailable || m.prior?.unavailable || t('efficiency.noPriorWindow')));
  // Target prints a real numeric cap; a metric without a defined one has none to miss.
  const targetCell = el('td', { class: 'muted small metric-target', 'data-label': t('efficiency.col.target') },
    cap != null ? t('efficiency.target.cap', { cap }) : notApplicable(t('efficiency.target.none')));
  const nCell = el('td', { class: 'mono num small metric-n' }, String(m.sample_size ?? 0),
    evidenceIcon(m.evidence, ctx, t('efficiency.metricEvidence', { label: labelOf(m) }), { observation_ids: m.observation_ids },
      `efficiency:${m.name}`, windowOf(asOf, days)));
  const tr = el('tr', { 'data-key': m.name, 'data-metric': m.name, 'data-category': m.category || '', 'data-tone': tone || 'neutral' },
    nameCell, valueCell, deltaCell, targetCell, nCell);
  return tr;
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
  const blocks = VERDICT.map((name) => all.find((m) => m.name === name)).map((m) => {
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
    const delta = anyPrior ? metricDelta(m, meta, days) : null;
    if (delta) block.appendChild(delta);
    const value = block.querySelector('.kpi-value');
    if (meta.ratioLabel && v.ratio) value.after(coverageNode(v, m.reading?.note));
    if (meta.ratioLabel && m.reading?.note) block.appendChild(renderReasonNote(m.reading.note));
    if (m.reading?.basis === 'estimated') value.after(renderBasisPill('estimated', m.reading.note));
    if (!v.node && !v.small && TICK_KINDS.has(meta.kind)) Object.assign(value.dataset, { tick: String(meta.kind === 'pct' ? m.reading.value * 100 : m.reading.value), tickKind: meta.kind, tickKey: m.name });
    return block;
  });
  // No section heading here: the sentence itself must sit near the page top (SPEC §4.3), so nothing precedes it.
  return el('section', { class: 'section', 'data-section': 'verdict' }, offLine,
    el('div', { class: 'verdict-strip', 'data-key': 'blocks' }, ...blocks), noPriorNote(all, anyPrior));
}

// Once some metric in the window has prior data, this single line under the tiles says which
// metrics still have none, or the generic fallback when most of them don't.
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

// One theme: its metrics as a table of always the same five columns; the quality theme appends the audit pair as its own tbody.
function themeSection(th, list, asOf, ctx, handles, days, extraMetrics, note) {
  const row = (m) => metricRow(m, asOf, ctx, handles, days);
  const head = ['metric', 'value', 'delta', 'target', 'n'].map((k) => el('th', { scope: 'col' }, t(`efficiency.col.${k}`)));
  const body = el('div', { class: 'table-wrap', 'data-key': 'rows' },
    el('table', { class: 'table metric-table' }, el('thead', {}, el('tr', {}, ...head)),
      el('tbody', {}, ...list.map(row)),
      extraMetrics.length > 0 ? el('tbody', { 'data-key': 'audit-pair', 'data-audit-pair': 'precision-catch' }, ...extraMetrics.map(row)) : null));
  return section(`theme-${th.key}`, t(`efficiency.theme.${th.key}`), t(`efficiency.theme.${th.key}.sub`), body, note);
}

function section(name, title, sub, ...children) {
  return el('section', { class: 'section', 'data-section': name },
    renderSectionHeader(title, { subtitle: sub }), ...children);
}

// Goal nodes give every dossier its handle; a failed fetch only degrades to short ids (K7: never
// fatal). The goals view (handles and item titles) doesn't vary with the efficiency window, so
// one fetch serves every window change this session instead of repeating the ~1MB request on each
// range click; a failed fetch is not cached, so the next window click retries it.
let goalsOnce = null;
export async function loadGoals() {
  if (!goalsOnce) {
    goalsOnce = api.getGoals().then((goals) => ({
      history_since: goals?.history_since, as_of: goals?.as_of,
      // DAG nodes carry Title, not the full Goal text, off the wire (live-budget requirement 2).
      handles: Object.fromEntries(arr(goals?.dag).map((n) => [n.dossier_id, { handle: n.handle, title: n.title }])),
    })).catch(() => { goalsOnce = null; return { handles: {} }; });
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

export function build({ view, handles: handleMap }, ctx, firstPaint = false) {
  const handles = new Map(Object.entries(handleMap));
  ctx?.setFreshness?.(view);
  const asOf = view.as_of;
  const win = view.window ?? {};
  const days = win.from && win.to ? Math.round((Date.parse(win.to) - Date.parse(win.from)) / 86400000) : DEFAULT_DAYS;
  const ah = view.audit_health;
  // Every metric of the design has its row and tile; one L0 did not report stands as not available.
  const reported = [...arr(view.primary), ...arr(view.diagnostic), ...arr(view.weight)];
  const all = [...reported, ...THEMES.flatMap((th) => th.metrics).filter((name) => !reported.some((m) => m.name === name)).map(missing)];
  const auditPair = [ah?.precision || missing('audit_precision'), ah?.catch_rate || missing('audit_catch_rate')];
  // When the whole system is younger than one window, the footer says so once.
  const hasPrior = (m) => m?.prior && m.prior.value != null;
  const anyPrior = [...all, ...auditPair].some(hasPrior);

  const page = el('div', { class: 'view view-efficiency page', 'data-view': 'efficiency' });

  // Verdict first — it sits right under the chrome; every provenance line moves to the footer (SPEC §4.3).
  page.appendChild(verdictSection(all, days, anyPrior));
  const fill = () => {
    page.appendChild(landingToConfirmationSection(view.landing_to_confirmation || {}));
    page.appendChild(itemElapsedSection(view.item_elapsed || { current: {} }));
    const byName = (name) => all.find((m) => m.name === name);
    const groups = THEMES.map((th) => th.metrics.map(byName).filter(Boolean));
    const placed = new Set(groups.flat());
    groups[groups.length - 1].push(...all.filter((m) => !placed.has(m)));
    THEMES.forEach((th, i) => {
      // Audit precision and catch rate are always reported together, inside the quality group.
      const extraMetrics = th.key === 'quality' ? auditPair : [];
      const note = th.key === 'cost' && view.shared_supervisor_cost
        ? el('p', { class: 'small', 'data-key': 'shared-supervisor-cost' },
          t('efficiency.cost.sharedSupervisor'), ' ', renderReading(view.shared_supervisor_cost, fmtUSD))
        : null;
      page.appendChild(themeSection(th, groups[i], asOf, ctx, handles, days, extraMetrics, note));
    });
    page.appendChild(el('p', { class: 'muted small', 'data-key': 'scope' }, t('efficiency.weight.scope')));

    page.appendChild(tokenWasteSection(arr(view.token_waste)));
    page.appendChild(tokenReportSection(view.token_report || {}, ctx, handles));
    page.appendChild(modelUseSection(arr(view.model_use)));
    page.appendChild(profilesSection(arr(view.profiles), view.profiles_total));
    page.appendChild(el('h2', { class: 'section-title', 'data-key': 'drill' }, t('efficiency.drill.title')));
    page.appendChild(auditDetails(ah || {}, ctx, handles));
    page.appendChild(predictabilitySection(arr(view.predictability), ctx, handles));
    page.appendChild(costsSection(arr(view.dossier_costs), handles, days));

    // One footer line: window range, metric definition version, basis chips, the page's own evidence (SPEC §4.3).
    // When the ledger is younger than this window, every wider window reads back only to
    // history_since and so shows the same numbers as a shorter one; naming the start date once here
    // explains that instead of leaving the windows looking stuck (SPEC §5.2 item 7).
    const basisEntries = Object.entries(view.confirmed_by_basis || {}).sort(([a], [b]) => a.localeCompare(b));
    page.appendChild(el('footer', { class: 'insights-footer row wrap small', 'data-key': 'footer' },
      el('span', { class: 'mono muted' }, t('efficiency.window', { from: win.from ? fmtTime(win.from) : t('efficiency.notAvailable'), to: win.to ? fmtTime(win.to) : t('efficiency.notAvailable') })),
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

const count = (value, reason) => orNotAvailable(value, reason, (v) => fmtNum(v, 0));

function landingToConfirmationSection(landing) {
  return section('landing-to-confirmation', t('efficiency.landing.title'), null, renderFactStrip([
    { label: t('efficiency.elapsed.median'), value: renderReading(landing.median_seconds, elapsedText) },
    { label: t('efficiency.landing.confirmed'), value: count(landing.confirmed) },
    { label: t('efficiency.landing.pending'), value: count(landing.pending) },
  ]));
}

// The parts of an item's elapsed time, in the order L0 assigns them (SPEC §14.1).
const ELAPSED_PARTS = ['waiting', 'writing', 'checks', 'review', 'merge'];

function itemElapsedSection(elapsed) {
  const msg = (key, args) => t(`efficiency.elapsed.${key}`, args);
  const header = (key) => el('th', { scope: 'col' }, msg(key));
  const windows = [elapsed.current, elapsed.prior];
  const summaryRow = (key, value) => el('tr', {},
    el('th', { scope: 'row' }, msg(key)),
    ...windows.map((w) => el('td', {}, w ? value(w) : notAvailable(elapsed.prior_unavailable))));
  const summary = el('table', { class: 'table elapsed-table', 'aria-label': msg('title') },
    el('thead', {}, el('tr', {}, el('td'), header('current'), header('prior'))),
    el('tbody', {},
      summaryRow('confirmed', (w) => count(w.confirmed)),
      summaryRow('median', (w) => renderReading(w.median_seconds, elapsedText)),
      summaryRow('p90', (w) => renderReading(w.p90_seconds, elapsedText))));
  const breakdown = (key, w, why) => {
    const parts = new Map(arr(w?.parts).map((p) => [p.name, p]));
    const reason = why || w?.median_seconds?.unavailable;
    const missing = (w?.confirmed ?? 0) - (w?.measured ?? 0);
    return el('div', { class: 'stack-sm' },
      el('h3', {}, msg(key)),
      missing ? el('p', { class: 'small muted' }, msg('missing', { count: fmtNum(missing, 0) })) : null,
      el('table', { class: 'table elapsed-table', 'aria-label': msg(key) },
        el('thead', {}, el('tr', {}, header('part'), header('median'), header('total'))),
        el('tbody', {}, ...[...new Set([...ELAPSED_PARTS, ...parts.keys()])].map((name) => el('tr', {},
          el('th', { scope: 'row' }, msg(name)),
          // Merge execution has no median of its own: landing to confirmation above stands in its place.
          el('td', {}, name === 'merge' ? notApplicable(msg('mergeMedian')) : orNotAvailable(parts.get(name)?.median_seconds, reason, elapsedText)),
          el('td', {}, orNotAvailable(parts.get(name)?.total_seconds, reason, elapsedText)))))));
  };
  return section('item-elapsed', msg('title'), msg('note'),
    el('div', { class: 'stack-sm' }, summary, breakdown('current', elapsed.current), breakdown('prior', elapsed.prior, elapsed.prior_unavailable)));
}

function tokenWasteSection(readings) {
  const msg = (key, args) => t(`efficiency.tokenWaste.${key}`, args);
  const number = (n) => fmtNum(n, 0);
  const pct = (n) => fmtPct(n / 100);
  if (!readings.length) return section('token-waste', msg('title'), null, el('p', {}, notAvailable(t('efficiency.notReported'))));
  return section('token-waste', msg('title'), null, el('div', {}, ...readings.map((reading) => {
    const priced = reading.unit === 'usd';
    const tokens = msg('tokens', { waste: number(reading.waste_tokens), total: number(reading.total_tokens) });
    const amount = priced
      ? msg('estimated', { share: pct(reading.share_percent), waste: fmtUSD(reading.waste_usd), total: fmtUSD(reading.total_usd) })
      : pct(reading.share_percent);
    return el('div', {},
      el('h3', {}, reading.owner),
      el('p', {}, reading.unavailable ? notAvailable(reading.unavailable) : `${amount} · ${tokens}`),
      reading.pricing_reason ? el('p', { class: 'muted small' }, humanToken('reason', reading.pricing_reason)) : null,
      reading.parts?.length ? el('ul', {}, ...reading.parts.map((part) => {
        const tokens = msg('partTokens', { tokens: number(part.tokens) });
        const amount = priced ? `${fmtUSD(part.usd)} · ${tokens}` : tokens;
        return el('li', {}, `${humanToken('reason', part.cause)} · ${amount} · ${pct(part.share_percent)}`);
      })) : null);
  })));
}

function tokenReportSection(report, ctx, handles) {
  const msg = (key, args) => t(`efficiency.tokens.${key}`, args);
  const text = (value) => (value == null ? t('efficiency.notAvailable') : fmtNum(value, 0)); // inside a sentence
  const stage = (key) => msg(key);
  const withCoverage = (value, coverage) => (coverage ? [value, ' ', renderCoverage(coverage)] : value);
  // An estimated run carries its own coverage; a group's is the "breakdown from" column.
  const parts = (row) => {
    const [tokens, input, cacheWrite, cacheRead, output] = [row.tokens, row.input, row.cache_write, row.cache_read, row.output].map((v) => count(v, row.unavailable));
    return [tokens, withCoverage(input, row.id ? row.coverage : null), withCoverage(cacheWrite, row.cache_write_coverage), cacheRead, output];
  };
  const share = (row) => orNotAvailable(row.share, row.unavailable, fmtPct);
  const columns = ['total', 'input', 'cacheWrite', 'cacheRead', 'output'];
  const table = (title, keys, rows) => el('div', { class: 'table-wrap model-use-wrap' },
    el('table', { class: 'table stacked-table model-use-table', 'aria-label': msg(title) },
      el('thead', {}, el('tr', {}, ...keys.map((key) => el('th', { scope: 'col' }, msg(key))))),
      el('tbody', {}, ...rowsOr(rows.map((row) => el('tr', {}, ...row.map((v, i) => cell(msg(keys[i]), v)))), keys.length, msg('noRuns')))));
  const confirmed = report.confirmed || {};
  const explanation = (run) => [
    ['turns', run.turns, text],
    ['working', run.working_seconds, elapsedText],
    ['waiting', run.waiting_seconds, elapsedText],
    ['perTurn', run.input_per_turn, text],
  ].filter(([, value]) => value != null)
    .map(([key, value, format]) => msg(key, { value: format(value) })).join(' · ');
  return section('token-report', msg('byStage'), null, el('div', {},
    el('p', { class: 'muted small' }, msg('scope')),
    el('p', {}, msg('recorded', { value: text(report.total_tokens) })),
    table('byStage', ['stage', 'runs', ...columns, 'partsFrom', 'share'], arr(report.stages).map((g) =>
      [stage(g.name), fmtNum(g.runs, 0), ...parts(g), renderCoverage(g.coverage) || msg('partsAll'), share(g)])),
    el('h3', {}, msg('confirmed')),
    el('p', {}, withCoverage(msg('summary', { count: text(confirmed.count), mean: text(confirmed.mean),
      median: text(confirmed.median), top: text(confirmed.top_tenth_mean) }), confirmed.coverage)),
    table('confirmedByTaskType', ['taskType', 'items', 'mean', 'median'],
      arr(confirmed.by_task_type).map((row) => [
        !row.task_type || row.task_type === 'no_task_type' ? msg('noTaskType') : row.task_type,
        fmtNum(row.count, 0), count(row.mean), count(row.median),
      ])),
    el('h3', {}, msg('furtherRounds')),
    table('furtherRounds', ['cause', 'runs', 'total', 'share'],
      arr(report.further_rounds).map((g) => [stage(g.name), fmtNum(g.runs, 0), count(g.tokens, g.unavailable), share(g)])),
    el('h3', {}, msg('waste')),
    table('waste', ['outcome', 'total'], arr(report.waste).map((g) => [stage(g.name), count(g.tokens, g.unavailable)])),
    el('h3', {}, msg('expensive')),
    table('expensive', ['run', 'item', 'stage', 'model', ...columns, 'beforeFirstWrite', 'afterFirstWrite', 'explanation'],
      arr(report.expensive).map((run) => [shortID(run.id),
        run.item ? dossierLink(ctx, run.item, handles.get(run.item)?.handle || shortID(run.item)) : notAvailable(),
        stage(run.stage), orNotAvailable(run.model), ...parts(run),
        count(run.before_first_write), count(run.after_first_write), orNotAvailable(explanation(run))]))));
}

function modelUseSection(rows) {
  const title = t('efficiency.modelUse.title');
  const count = (v) => fmtNum(v, 0);
  const cols = [
    ['runtime', (r) => r.runtime, 'mono'],
    ['model', (r) => [r.model, r.effort].filter(Boolean).join('@'), 'mono'],
    ['role', (r) => humanToken('run.role', r.role)],
    ['runs', (r) => count(r.runs ?? 0), NUM],
    ['tokens', (r) => figure(r.tokens, count), NUM],
    ['share', (r) => figure(r.runtime_token_share, fmtPct), NUM],
    ['firstPass', (r) => figure(r.first_pass_rate, fmtPct), NUM],
    ['tokensPerConfirmed', (r) => figure(r.tokens_per_confirmed, count), NUM],
    ['costPerConfirmed', (r) => figure(r.cost_per_confirmed, fmtUSD), NUM],
  ].map(([key, value, cls]) => [t(`efficiency.modelUse.${key}`), value, cls]);
  return section('model-use', title, null, table('model-use', cols, rows.map((row) =>
    el('tr', { 'data-key': JSON.stringify([row.runtime, row.model, row.effort || '', row.role]) },
      ...cols.map(([label, value, cls]) => cell(label, value(row), cls)))), t('efficiency.modelUse.empty')));
}

function profilesSection(profiles, total) {
  const title = t('efficiency.profiles.title');
  const cols = [
    ['profile', (p) => [el('span', { class: 'mono' }, [p.model, p.effort].filter(Boolean).join('@')), ' ', el('span', { class: 'muted small' }, p.runtime)]],
    ['taskType', (p, w) => [workTypeLabel(w.work_type), w.complexity].filter(Boolean).join(' · ')],
    ['firstPassOrSuccess', (p, w) => figure(w.success_rate, fmtPct), NUM],
    ['rework', (p, w) => figure(w.rework_rate, fmtPct), NUM],
    ['time', (p, w) => figure(w.median_dispatch_to_confirmed_seconds, elapsedText), NUM],
    ['cost', (p, w) => figure(w.cost_usd, fmtUSD), NUM],
    ['costShare', (p) => figure(p.declared_cost_share, fmtPct), NUM],
  ].map(([key, value, cls]) => [t(`efficiency.profiles.${key}`), value, cls, key]);
  const rows = profiles.flatMap((profile) => arr(profile.by_work_type).map((work) => el('tr', {
    'data-key': JSON.stringify([profile.runtime, profile.model, profile.effort, work.worker, work.complexity, work.work_type]),
  },
    ...cols.map(([label, value, cls, key]) => cell(
      key === 'firstPassOrSuccess' ? t(work.worker ? 'efficiency.profiles.firstPass' : 'efficiency.profiles.success') : label,
      value(profile, work), cls)))));
  return section('model-profiles', title, null, table('profiles', cols, rows, t('efficiency.profiles.empty')),
    total?.has_more ? el('p', { class: 'small muted', 'data-key': 'total' },
      t('efficiency.profiles.count', { shown: profiles.length, total: total.total })) : null);
}

// The blind-sample number (SPEC §5.6): reviewed n, judged wrong k, of these dismissed by the L3
// m, and the share k/n with its 95 percent interval, which stands in for the small-sample rule.
function wrongShareBlock(w, ctx, handles) {
  const share = w?.reviewed
    ? t('efficiency.wrong.share', { share: fmtPct(w.share?.value, 0), low: fmtPct(w.low, 0), high: fmtPct(w.high, 0) })
    : notAvailable(w?.share?.unavailable || t('efficiency.notReported'));
  const line = el('p', { class: 'wrong-share-line', 'data-key': 'line' },
    t('efficiency.wrong.line', { n: w?.reviewed ?? 0, k: w?.wrong ?? 0, m: w?.dismissed ?? 0 }), ' ', share);
  return el('div', { class: 'stack-sm', 'data-metric': 'wrong_share' },
    el('h3', { class: 'metric-name' }, t('efficiency.wrong.title')),
    line,
    arr(w?.named_dossiers).length ? dossierChips(arr(w.named_dossiers), ctx, handles) : null,
    el('p', { class: 'muted small' }, t('efficiency.wrong.note')));
}

// Secondary audit health behind the quality group: finding density, blind-sample misses, dismissals.
function auditDetails(ah, ctx, handles) {
  const n = (value) => orNotAvailable(value, t('efficiency.audit.unavailable'));
  const kids = [
    renderKpi(t('efficiency.audit.findings100'), renderReading(ah.findings_per_100_dossiers, (v) => fmtNum(v, 1)), { key: 'findings100' }),
    renderFactStrip([
      { label: t('efficiency.audit.l3Provisional'), value: n(ah.l3_provisional_dismissals) },
      { label: t('efficiency.audit.humanVerbatim'), value: n(ah.human_verbatim_dismissals) },
      { label: t('efficiency.audit.undecided'), value: n(ah.undecided_findings) },
    ]),
    wrongShareBlock(ah.wrong_share, ctx, handles),
  ];
  return section('audit-health', t('efficiency.audit.detail'), t('efficiency.audit.sub'), el('div', { class: 'stack-sm', 'data-key': 'rows' }, ...kids));
}

const fmtRatioX = (v) => `${fmtNum(v, 2)}×`;

// Per tier: samples, expected working time and tokens, and how far the p95 overruns them.
function predictabilitySection(rows, ctx, handles) {
  const cols = [
    ['expectedWorking', 'expected_working_seconds', elapsedText],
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
  return section('predictability', t('efficiency.pred.title'), t('efficiency.pred.sub'),
    el('div', { class: 'table-wrap', 'data-key': 'rows' }, el('table', { class: 'table pred-table' }, el('thead', {}, el('tr', {}, ...head)),
      el('tbody', {}, ...rowsOr(trs, head.length, t('efficiency.pred.empty'))))));
}

const TOP_ITEMS = 10;
const readingValue = (r) => (r && r.value != null ? r.value : null);

// A cost table (model use, profiles, items): a column is [label, value, class], and a class with `num` right-aligns it and its heading.
function table(name, cols, rows, empty) {
  return el('div', { class: 'table-wrap', 'data-key': name },
    el('table', { class: 'table cost-table', 'data-table': name },
      el('thead', {}, el('tr', {}, ...cols.map(([label, , cls]) => el('th', { scope: 'col', class: cls?.includes('num') ? 'num' : null }, label)))),
      el('tbody', {}, ...rowsOr(rows, cols.length, empty))));
}

const NUM = 'num mono';
const cell = (label, node, cls) => el('td', { 'data-label': label, class: cls }, node);

// A reason, coverage or estimate note never makes a row taller: the cell holds one short word, and its
// full text opens beside it on hover, keyboard focus and tap. The listeners sit on the document
// because a live update keeps the nodes it finds.
const note = (word, full, partial = false) => el('button', {
  type: 'button', class: 'note', 'aria-label': `${word}: ${full}`, 'data-partial': partial ? 'true' : null,
}, word);
let notePop;
function showNote(event) {
  notePop?.remove();
  const word = event.target.closest?.('.note');
  if (!word) return;
  notePop = el('div', { class: 'float-layer note-pop', role: 'tooltip' }, word.getAttribute('aria-label'));
  document.body.appendChild(notePop);
  const at = word.getBoundingClientRect();
  const left = Math.min(at.left, document.documentElement.clientWidth - notePop.offsetWidth - 8);
  Object.assign(notePop.style, { left: `${Math.max(8, left) + window.scrollX}px`, top: `${at.bottom + 4 + window.scrollY}px` });
}
for (const type of ['pointerover', 'focusin', 'click']) document.addEventListener(type, showNote);

// A partial estimate shares one mark with its coverage.
function figure(reading, fmt) {
  if (reading?.value == null) {
    const { text } = reasonText(reading?.unavailable || t('efficiency.noMeasurement'));
    return note(t(NOT_APPLICABLE.has(reading?.unavailable) ? 'efficiency.notApplicable' : 'efficiency.notAvailable'), text);
  }
  const estimated = String(reading.basis).toLowerCase() === 'estimated';
  const coverage = reading.coverage;
  const value = fmt(reading.value);
  if (!coverage && !estimated) return value;
  const partial = coverage && isPartialCoverage(coverage);
  const detail = [];
  if (coverage) detail.push(t('common.coverageEstimated', { estimated: 0, ...coverage }));
  if (estimated) detail.push(reading.note ? humanToken('reason', reading.note) : t('common.estimatedTitle'));
  return [note(t(partial ? 'efficiency.partial' : 'common.estimatedShort'), detail.join(' · '), partial), ' ', value];
}

function costsSection(rows, handles, days) {
  const L = { total: t('efficiency.cost.totalShort'), meta: t('efficiency.cost.metaShort'),
    item: t('efficiency.cost.dossier'), title: t('efficiency.cost.titleCol'), state: t('efficiency.cost.state'), runs: t('efficiency.cost.runs') };
  const sub = t('efficiency.cost.sub', { days });
  const cost = (r) => readingValue(r.cost_usd) ?? -1;
  const top = [...rows].sort((a, b) => cost(b) - cost(a)).slice(0, TOP_ITEMS).map((r) => {
    const node = handles.get(r.dossier_id);
    const handle = r.handle || node?.handle || shortID(r.dossier_id);
    return el('tr', { 'data-key': r.dossier_id, 'data-dossier-id': r.dossier_id },
      cell(L.item, el('a', { class: 'mono', href: `#/work/${handle}` }, handle)),
      cell(L.title, r.title ? el('span', { class: 'cost-title' }, r.title) : note(t('efficiency.notAvailable'), t('efficiency.noMeasurement'))),
      cell(L.state, renderStatusPill(r.state)),
      cell(L.total, figure(r.cost_usd, fmtUSD), NUM), cell(L.meta, figure(r.meta_usd, fmtUSD), NUM),
      cell(L.runs, fmtNum(r.run_count ?? 0, 0), NUM));
  });

  return section('dossier-costs', t('efficiency.cost.title'), sub,
    el('h3', { class: 'section-subtitle' }, t('efficiency.cost.top', { n: top.length })),
    table('top-items', [[L.item], [L.title], [L.state], [L.total, , NUM], [L.meta, , NUM], [L.runs, , NUM]], top, t('efficiency.cost.empty')));
}
