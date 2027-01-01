// View 6: Evolution (SPEC §6, §14.1–§14.2). Answers: what changed in the harness recently, is anything being tried now,
// did changes help. Order: Live now, Timeline, In the funnel, Held and why; unused components collapse into one line.
// Every row expands in place to its evidence inset; the only write is the veto of a rule.
import { getEvolution, getRules } from '../lib/api.js';
import { shortID, shortHash, fmtTime, fmtUSD, fmtPct, fmtNum } from '../lib/format.js';
import { agoText } from "../lib/time.js";
import { reveal } from '../lib/motion.js';
import {
  el,
  dossierLink,
  principal,
  humanToken,
  renderReading,
  renderStatusPill,
  renderTonePill,
  renderChip,
  renderSubheading,
  renderEvidenceButton,
  renderSectionHeader,
  renderEmptyState,
  renderAwaitingHuman,
  renderWorkRow,
  renderEvidenceInset,
  evidenceLabel,
} from '../lib/components.js';
import { registerMessages, t } from '../lib/i18n.js';
import { messages as evolutionMessages } from '../lib/messages/evolution.js';
import { messages as efficiencyMessages } from '../lib/messages/efficiency.js';
registerMessages(evolutionMessages);
registerMessages(efficiencyMessages);

// trackLabel/layerLabel turn the ledger's own track ("router_state"/"policy_pack") and layer
// ("routing"/"policy"/"audit") tokens into the reader's words wherever a row or its evidence
// inset would otherwise print the raw code (SPEC §6.1, §6.5).
const trackLabel = (track) => humanToken('evolution.track', track);
const layerLabel = (layer) => humanToken('evolution.layer', layer);

// A row of small secondary facts: muted label/value pairs that wrap on narrow screens.
function metaRow(...children) {
  return el('div', { class: 'row wrap small' }, ...children);
}

function parseRouterSummary(payloadJSON) {
  if (!payloadJSON) return null;
  try {
    return JSON.parse(payloadJSON);
  } catch {
    return null;
  }
}

// Drop empty fields so an evidence inset only shows what the kernel actually recorded.
function record(fields) {
  return Object.fromEntries(Object.entries(fields).filter(([, v]) => v !== undefined && v !== null && v !== ''));
}

// A short prose lede under a section title.
const lede = (text, attr) => el('p', { class: 'small muted', 'data-prose': attr }, text);

const arr = (v) => (Array.isArray(v) ? v : []);

export async function fetchData() {
  const [view, rules] = await Promise.all([getEvolution(), getRules()]);
  return { ...view, rules };
}

export function build(view, ctx) {
  ctx?.setFreshness?.(view);
  const asOf = view.as_of;
  const proposals = arr(view.proposals);
  const comparisons = arr(view.comparisons);
  const routerVersions = arr(view.router_trajectory);
  const policyVersions = arr(view.policy_versions);
  const rules = arr(view.rules);
  const antiPatterns = arr(view.anti_patterns);
  const scripts = arr(view.verifier_scripts);
  const lenses = arr(view.audit_lenses);

  const page = el('div', { class: 'view view-evolution page', 'data-view': 'evolution' });
  // event_count/artifact_count (L0, domain.SummarizeEvidence) are the true sizes whether or not
  // this Evidence still carries the raw id arrays; evidenceLabel names which of the two every
  // count is, so it is never a bare number with no definition next to Efficiency's own (SPEC §4.3).
  const evidenceEvents = view.evidence?.event_count ?? arr(view.evidence?.event_ids).length;
  const evidenceArtifacts = view.evidence?.artifact_count ?? arr(view.evidence?.artifact_hashes).length;
  const evidence = evidenceEvents + evidenceArtifacts > 0
    ? renderEvidenceButton(view.evidence, ctx, { title: t('evolution.evidenceTitle'), label: evidenceLabel(evidenceEvents, evidenceArtifacts) })
    : null;
  evidence?.classList.add('evidence-link');
  page.appendChild(el('div', { class: 'row wrap small', 'data-key': 'meta' }, el('span', { class: 'muted' }, t('evolution.subtitle')), evidence));

  page.append(
    liveSection(view, proposals, { router_state: routerVersions, policy_pack: policyVersions }, asOf),
    ...(comparisons.length > 0 ? [comparisonsSection(comparisons)] : []),
    timelineSection(routerVersions, policyVersions, proposals, asOf),
    proposalsSection(proposals, view.proposal_blockers || {}, asOf),
    heldSection(view.track_status || {}, view.top_blockers, arr(view.forbidden_zone)),
  );
  if (rules.length > 0) page.appendChild(renderRulesSection(rules, asOf, ctx));
  if (antiPatterns.length + scripts.length + lenses.length > 0) page.appendChild(renderInventorySection(antiPatterns, scripts, lenses, asOf));

  // Components with nothing in them collapse into one quiet line instead of a box each.
  const unused = [
    [rules, 'globalRules'], [antiPatterns, 'antiPatterns'],
    [scripts, 'verifierScripts'], [lenses, 'auditLenses'],
  ].filter(([items]) => items.length === 0).map(([, key]) => t(`evolution.unused.${key}`));
  if (unused.length > 0) {
    page.appendChild(el('p', { class: 'small muted', 'data-key': 'not-in-use', 'data-not-in-use': '' }, t('evolution.notInUse', { list: unused.join(', ') })));
  }
  return page;
}

// ---- Live now: the two live genomes and routing status ----

function liveSection(view, proposals, versions, asOf) {
  const sec = el('section', { class: 'section stack-sm', 'data-section': 'changed' });
  sec.appendChild(renderSectionHeader(t('evolution.liveTitle')));

  if (view.learned_routing && view.cold_start_active) {
    const untilText = view.cold_start_until
      ? t('evolution.coldStartUntil', { time: fmtTime(view.cold_start_until), relative: agoText(view.cold_start_until, asOf) })
      : '';
    sec.appendChild(el('div', { class: 'banner banner-warn', 'data-key': 'cold-start', 'data-cold-start': 'active', role: 'status' },
      el('strong', {}, t('evolution.coldStartActive')),
      el('span', {}, `${untilText}${t('evolution.coldStartBody')}`),
    ));
  } else {
    const off = !view.learned_routing;
    sec.appendChild(el('div', { class: 'row wrap small', 'data-key': 'cold-start', 'data-cold-start': off ? 'recording-only' : 'inactive' },
      renderTonePill(t(off ? 'evolution.recordingOnly' : 'evolution.coldStartDone'), off ? 'muted' : 'ok'),
      el('span', { class: 'muted' }, off ? t('evolution.recordingOnlyBody', { cmd: 'teuet autonomy set --learned-routing on' }) : t('evolution.dualTrack')),
    ));
  }

  const propById = new Map(proposals.map((p) => [p.id, p]));
  sec.appendChild(el('div', { class: 'stack-sm' },
    genomeRow('router_state', t('evolution.fastTrack'), view.active_router, versions.router_state, propById, asOf),
    genomeRow('policy_pack', t('evolution.slowTrack'), view.active_policy, versions.policy_pack, propById, asOf),
  ));
  return sec;
}

// One line on what a version changed against its parent: the proposal that made it, else the router parameters that moved.
function changeLine(gv, versions, propById) {
  if (gv.rolled_back_from != null) return t('evolution.rolledBackFrom', { ver: gv.rolled_back_from });
  const prop = gv.proposal_id && propById.get(gv.proposal_id);
  if (prop?.title) return prop.title;
  const parent = gv.parent_ver != null && versions.find((v) => v.ver === gv.parent_ver);
  if (!parent) return t('evolution.metaSeed');
  const before = parseRouterSummary(parent.payload_json);
  const after = parseRouterSummary(gv.payload_json);
  if (!before || !after) return t('evolution.changedFrom', { ver: parent.ver });
  const moved = Object.keys(after).filter((k) => JSON.stringify(before[k]) !== JSON.stringify(after[k]))
    .map((k) => {
      const label = humanToken('evolution.param', k);
      return typeof after[k] === 'object' ? label : `${label} ${before[k]}→${after[k]}`;
    });
  return moved.length > 0 ? moved.join(', ') : t('evolution.noParamChange');
}

function genomeRow(track, title, gv, versions, propById, asOf) {
  if (!gv) {
    return renderWorkRow({
      key: track,
      handle: trackLabel(track),
      status: 'unavailable',
      tone: 'muted',
      summary: t('evolution.noActiveVersion', { track: trackLabel(track) }),
    });
  }
  const parsed = track === 'router_state' ? parseRouterSummary(gv.payload_json) : null;
  const params = parsed && record({
    exploration_share: fmtPct(parsed.exploration_share ?? 0),
    half_life_days: fmtNum(parsed.half_life_days ?? 0, 0),
    step_cap_per_hour: fmtPct(parsed.step_cap_per_hour ?? 0),
    arms: arr(parsed.arms).length,
    reviewer_weights: arr(parsed.reviewer_weights).length,
  });
  const row = renderWorkRow({
    key: track,
    handle: trackLabel(track),
    status: 'active',
    summary: `${title} · ${gv.label || `v${gv.ver}`}`,
    meta: el('span', { title: fmtTime(gv.created_at) },
      t('evolution.metaBy'), principal(gv.created_by), ' · ', agoText(gv.created_at, asOf), ' · ', changeLine(gv, versions, propById),
    ),
    detail: renderEvidenceInset(record({
      ver: `v${gv.ver}`,
      sha256: gv.sha256,
      parent_ver: gv.parent_ver != null ? `v${gv.parent_ver}` : t('evolution.metaSeed'),
      created_by: principal(gv.created_by),
      layer: layerLabel(gv.layer),
      proposal_id: gv.proposal_id,
      rolled_back_from: gv.rolled_back_from != null ? `v${gv.rolled_back_from}` : null,
      created_at: fmtTime(gv.created_at),
      ...(params ? { router_params: params } : {}),
    }), title),
  });
  row.dataset.genomeTrack = track;
  return row;
}

// ---- Version track: one track per layer (track = router_state / policy_pack), oldest to newest; each dot is a promotion
// or rollback and carries who/when/why underneath it. Replaces the old separate Timeline list + trajectory SVG with a
// single structure (SPEC §4.3, §1.5): the dots ARE the record, so nothing is drawn twice.

function timelineSection(routerVersions, policyVersions, proposals, asOf) {
  const sec = el('section', { class: 'section stack-sm', 'data-section': 'trajectory' });
  sec.appendChild(renderSectionHeader(t('evolution.timelineTitle'), { subtitle: t('evolution.timelineSubtitle') }));

  const propById = new Map(proposals.map((p) => [p.id, p]));
  const layers = [
    { key: 'router_state', versions: routerVersions },
    { key: 'policy_pack', versions: policyVersions },
  ].filter((l) => l.versions.length > 0);

  if (layers.length === 0) {
    sec.appendChild(renderEmptyState(t('evolution.noVersions')));
    return sec;
  }
  sec.appendChild(el('div', { class: 'stack-sm', 'data-key': 'tracks' },
    layers.map((l) => layerTrack(l.key, l.versions, propById, asOf))));
  return sec;
}

function layerTrack(layerKey, versions, propById, asOf) {
  const sorted = [...versions].sort((a, b) => a.ver - b.ver);
  return el('div', { class: 'evo-track', 'data-layer': layerKey },
    el('div', { class: 'evo-track-label mono' }, trackLabel(layerKey)),
    el('div', { class: 'evo-track-dots' }, sorted.map((gv) => evoDot(gv, versions, propById, asOf))));
}

function evoDot(gv, versions, propById, asOf) {
  const rb = gv.rolled_back_from != null;
  const liveTag = gv.active ? renderTonePill(t('evolution.liveTag'), 'ok') : null;
  liveTag?.classList.add('evo-live-tag');
  return el('div', { class: `evo-dot-wrap${gv.active ? ' is-live' : ''}`, 'data-ver': gv.ver, 'data-live': gv.active ? 'true' : 'false' },
    el('span', { class: `evo-dot${rb ? ' is-rollback' : ''}`, title: shortHash(gv.sha256) }, `v${gv.ver}`, liveTag),
    el('div', { class: 'evo-dot-caption small' },
      el('span', { class: 'mono' }, gv.label || `v${gv.ver}`), ' · ',
      el('span', {}, principal(gv.created_by)), ' · ',
      el('span', { class: 'muted', title: fmtTime(gv.created_at) }, agoText(gv.created_at, asOf)), ' · ',
      el('span', { class: 'muted' }, changeLine(gv, versions, propById))));
}

// ---- Under comparison: live 50/50 rule comparisons computed by L0 ----

function comparisonsSection(comparisons) {
  const sec = el('section', { class: 'section stack-sm', 'data-section': 'comparisons' });
  sec.appendChild(renderSectionHeader(t('evolution.comparisonsTitle'), { subtitle: t('evolution.comparisonsSubtitle') }));
  for (const c of comparisons) {
    const tone = c.verdict === 'propose_keep' ? 'ok'
      : c.verdict === 'stop_worse' ? 'danger'
        : c.verdict === 'propose_remove' ? 'warn' : 'muted';
    const concurrent = arr(c.concurrent);
    const box = el('div', { class: 'stack-sm report', 'data-comparison-id': c.change_id, 'data-verdict': c.verdict },
      el('div', { class: 'row wrap' },
        el('strong', {}, c.text || shortID(c.change_id)),
        el('span', { class: 'mono muted small' }, shortID(c.change_id)),
        renderTonePill(humanToken('evolution.verdict', c.verdict), tone),
      ),
      el('div', { class: 'small' }, humanToken('reason', c.summary)),
      concurrent.length > 0
        ? el('div', { class: 'small muted' }, t('evolution.alongside', { ids: concurrent.map(shortID).join(', ') }))
        : null,
      c.kind === 'wording' ? null : el('div', { class: 'table-wrap' },
        el('table', { class: 'table' },
          el('thead', {}, el('tr', {},
            el('th', { scope: 'col' }, t('evolution.thHalf')),
            el('th', { scope: 'col' }, t('evolution.thItems')),
            el('th', { scope: 'col' }, t('evolution.thFirstPass')),
            el('th', { scope: 'col' }, t('evolution.thTokensClosed')),
            el('th', { scope: 'col', title: t('evolution.postMergeHelp') }, t('evolution.thPostMerge')),
          )),
          el('tbody', {},
            comparisonHalfRow(t('evolution.halfWith'), c.with),
            comparisonHalfRow(t('evolution.halfWithout'), c.without),
          ),
        ),
      ),
    );
    sec.appendChild(box);
  }
  return sec;
}

function comparisonHalfRow(label, half) {
  return el('tr', {},
    el('td', {}, label),
    el('td', { class: 'tabular' }, `${half?.compared_items ?? 0} / ${half?.items ?? 0}`),
    el('td', { class: 'tabular' }, renderReading(half?.first_pass_rate, fmtPct)),
    el('td', { class: 'tabular' }, renderReading(half?.tokens_per_closed, (v) => fmtNum(v, 0))),
    el('td', { class: 'tabular' }, renderReading(half?.post_merge_problems, fmtPct)),
  );
}

// ---- Proposals: awaiting decision or comparison slot ----

function proposalsSection(proposals, blockers, asOf) {
  const sec = el('section', { class: 'section stack-sm', 'data-section': 'proposed' });
  sec.appendChild(renderSectionHeader(t('evolution.funnelTitle'), { subtitle: t('evolution.funnelSubtitle') }));

  const inFlight = proposals.filter((p) => !['promoted', 'rejected', 'expired'].includes(p.state));
  if (inFlight.length === 0) {
    sec.appendChild(el('p', { class: 'small muted', 'data-key': 'no-proposals' }, t('evolution.noProposalsInFlight')));
    return sec;
  }

  const awaiting = inFlight.filter((p) => p.state === 'awaiting_approval');
  const rest = inFlight.filter((p) => p.state !== 'awaiting_approval');
  if (awaiting.length > 0) {
    sec.append(
      renderSubheading(t('evolution.awaitingApproval', { n: awaiting.length })),
      el('p', { class: 'small muted' }, t('evolution.awaitingApprovalNote')),
      el('div', { class: 'stack-sm', 'data-key': 'awaiting' }, awaiting.map((p) => proposalRow(p, blockers[p.id], asOf, true))),
    );
  }
  if (rest.length > 0) {
    sec.append(
      renderSubheading(t('evolution.inFunnel', { n: rest.length })),
      el('div', { class: 'stack-sm', 'data-key': 'funnel' }, rest.map((p) => proposalRow(p, blockers[p.id], asOf, false))),
    );
  }
  return sec;
}

function proposalRow(p, blocker, asOf, open) {
  // Every ladder rung is "Rung {n}" (evolution.rung.other); there is no separate wording for
  // rungs 1-4, so there is nothing for a missing evolution.rung.<n> key to fall back to raw.
  const rung = t('evolution.rung.other', { n: p.ladder_rung });
  const named = arr(p.named_failures);
  // No handle column: a proposal has no human-chosen handle, only its opaque id (SPEC review: a bare
  // shortened id, e.g. "YMI2W74W", shown as if it were one). The id stays reachable as a copyable detail
  // -- the palette's "Copy id" command on this row, and proposal_id in the evidence inset below.
  const row = renderWorkRow({
    key: p.id,
    status: p.state,
    summary: p.title || shortID(p.id),
    open,
    meta: el('span', { title: fmtTime(p.expires_at) },
      `${trackLabel(p.track)} / ${layerLabel(p.layer)} · ${rung} · ${t('evolution.expires', { relative: agoText(p.expires_at, asOf) })}`,
      blocker ? ` · ${t('evolution.blockedOn')}${humanToken('reason', blocker)}` : '',
      p.state === 'awaiting_approval' ? [' · ', renderAwaitingHuman()] : null,
    ),
    detail: renderEvidenceInset(record({
      proposal_id: p.id,
      track: trackLabel(p.track),
      layer: layerLabel(p.layer),
      base_genome_ver: `v${p.base_genome_ver}${p.promoted_genome_ver != null ? ` → v${p.promoted_genome_ver}` : ''}`,
      created_by: principal(p.created_by),
      replaces_rule: p.replace_rule_id && shortID(p.replace_rule_id),
      deletes_rule: p.deletes_rule_id && shortID(p.deletes_rule_id),
      skip_justification: p.skip_justification,
      decision_reason: p.decision_reason,
      named_failures: named.length ? el('span', { class: 'row wrap' }, named.map((id) => dossierLink(null, id))) : null,
      replay: p.replay_report ? renderReplayReport(p.replay_report) : null,
      shadow: p.shadow_report ? renderShadowReport(p.shadow_report) : null,
    }), t('evolution.proposalStory')),
  });
  row.dataset.proposalId = p.id;
  row.dataset.proposalState = p.state;
  return row;
}

// ---- What is held, and why ----

function heldSection(trackStatus, topBlockers, forbidden) {
  const sec = el('section', { class: 'section stack-sm', 'data-section': 'held' });
  sec.append(
    renderSectionHeader(t('evolution.heldTitle'), { subtitle: t('evolution.heldSubtitle') }),
  );

  // L0 determines the next action for each track.
  const tracks = ['router_state', 'policy_pack'].filter((tr) => trackStatus[tr]);
  if (tracks.length > 0) {
    sec.append(
      el('div', { class: 'stack-sm', 'data-key': 'track-status' },
        tracks.map((tr) => el('div', { class: 'row wrap small', 'data-track-status': tr },
          el('span', { class: 'mono' }, trackLabel(tr)), el('span', {}, humanToken('reason', trackStatus[tr]))))),
    );
  }

  // Why in-flight proposals are not promoting, most common first.
  if (arr(topBlockers).length > 0) {
    sec.appendChild(el('div', { class: 'row wrap small', 'data-top-blockers': '' },
      renderSubheading(t('evolution.topBlockers')),
      ...topBlockers.map((b) => renderChip(`${humanToken('reason', b.reason)}: ${b.count}`)),
    ));
  }

  sec.appendChild(forbiddenBlock(forbidden));
  return sec;
}

// Permanent facts about the system, not a live defect state: folded behind a count line until opened,
// read-only (K4), off the status palette (SPEC §4.3: "22 human-only parameters ›").
function forbiddenBlock(targets) {
  const summary = el('summary', {}, t('evolution.forbiddenTitle', { n: targets.length }));
  const details = el('details', { class: 'fold', 'data-key': 'forbidden-zone', 'data-forbidden-zone': '' },
    summary,
    el('div', { class: 'fold-body stack-sm' },
      el('p', { class: 'small muted', 'data-forbidden-note': '' }, t('evolution.forbiddenNote')),
      targets.length === 0
        ? el('p', { class: 'small muted' }, t('evolution.forbiddenUnavailable'))
        : el('div', { class: 'chip-list' }, targets.map((name) => el('code', {}, humanToken('evolution.parameter', name)))),
    ),
  );
  summary.addEventListener('click', (e) => { e.preventDefault(); reveal(details); });
  return details;
}

function renderReplayReport(r) {
  const improved = Array.isArray(r.named_cases_improved) ? r.named_cases_improved : [];
  const regressed = Array.isArray(r.named_cases_regressed) ? r.named_cases_regressed : [];
  return el('div', { class: 'stack-sm report', 'data-report': 'replay' },
    el('div', { class: 'row wrap' },
      renderSubheading(t('evolution.replayStage')),
      renderStatusPill(r.passed ? 'passed' : 'failed'),
      el('span', { class: 'mono muted small' }, t('evolution.replaySummary', { cases: r.total_cases, before: r.baseline_blocked, after: r.candidate_blocked, fp: r.false_positives })),
    ),
    r.summary ? el('div', { class: 'small' }, r.summary) : null,
    (improved.length > 0 || regressed.length > 0)
      ? el('div', { class: 'row wrap small mono muted' },
          improved.length > 0 ? el('span', {}, `${t('evolution.improved')}${improved.map(shortID).join(', ')}`) : null,
          regressed.length > 0 ? renderTonePill(`${t('evolution.regressed')}${regressed.map(shortID).join(', ')}`, 'danger') : null,
        )
      : null,
  );
}

function renderShadowReport(s) {
  return el('div', { class: 'stack-sm report', 'data-report': 'shadow' },
    el('div', { class: 'row wrap' },
      renderSubheading(t('evolution.shadowStage')),
      renderStatusPill(s.passed ? 'passed' : 'failed'),
      el('span', { class: 'mono muted small' }, t('evolution.shadowSummary', { paired: s.paired_count, before: s.baseline_first_pass, after: s.candidate_first_pass, blockedBefore: s.baseline_blocking_p0_p1, blockedAfter: s.candidate_blocking_p0_p1 })),
    ),
    metaRow(
      el('span', {}, t('evolution.baselineMeanCost'), renderReading(s.baseline_mean_cost, fmtUSD)),
      el('span', {}, t('evolution.candidateMeanCost'), renderReading(s.candidate_mean_cost, fmtUSD)),
    ),
    s.summary ? el('div', { class: 'small' }, s.summary) : null,
  );
}

// Every rule with whose it is, their words and the date. A person can veto each one except another person's.
function renderRulesSection(rules, asOf, ctx) {
  const sec = el('section', { class: 'section', 'data-section': 'global-rules' });
  sec.appendChild(renderSectionHeader(t('evolution.rulesTitle', { n: rules.length }), { subtitle: t('evolution.rulesSubtitle') }));
  const me = ctx?.me?.auth?.principal;
  const head = ['ID', t('evolution.thRule'), t('evolution.thFor'), t('evolution.thFrom'), t('evolution.thSaid'), t('evolution.thStatus'), ''];
  sec.appendChild(el('div', { class: 'table-wrap' }, el('table', { class: 'table' },
    el('thead', {}, el('tr', {}, ...head.map((h) => el('th', { scope: 'col' }, h)))),
    el('tbody', {}, ...rules.map((row) => {
      const r = row.rule;
      const person = r.relay?.on_behalf_of;
      const relayed = !(r.author?.kind === 'human' && r.author.id === person);
      const mayVeto = r.state !== 'stopped' && me?.kind === 'human' && (!person || person === me.id);
      return el('tr', { 'data-key': `rule:${r.id}`, 'data-rule-id': r.id, 'data-deletion-candidate': r.deletion_candidate ? 'true' : 'false' },
        el('td', { class: 'mono' }, shortID(r.id)),
        el('td', {}, r.text || '—'),
        el('td', {}, r.role?.split(',').map(role => humanToken('run.role', role)).join(', ') || (row.kind === 'rule' ? '—' : humanToken('evolution.kind', row.kind))),
        el('td', {},
          person ? el('strong', {}, person) : null, person && relayed ? ` ${t('evolution.via')} ` : null,
          relayed ? principal(r.author) : null, ' · ',
          el('span', { class: 'muted', title: fmtTime(r.added_at) }, agoText(r.added_at, asOf)),
          r.relay?.quote ? el('div', { class: 'small muted' }, `“${r.relay.quote}”`) : null),
        el('td', {}, row.times_said ? t('evolution.said', {
          n: row.times_said, last: agoText(row.last_said_at, asOf), missed: row.not_reached || 0, ignored: row.not_followed || 0,
        }) : '—', row.measure ? el('div', { class: 'small muted', 'data-rule-measure': '' }, measureText(row.measure, asOf)) : null),
        el('td', {}, r.deletion_candidate
          ? renderTonePill(t('evolution.deletionCandidate'), 'danger')
          : renderStatusPill(r.state || 'active')),
        el('td', {}, mayVeto ? el('button', { type: 'button', class: 'btn btn-sm', 'data-action': 'veto-rule', onclick: (ev) => vetoRule(ev, ctx) }, t('evolution.veto')) : null));
    })),
  )));
  return sec;
}

const measureText = (m, asOf) => {
  const key = m.before.items + m.since.items > 0 ? 'evolution.repeatedIn' : 'evolution.repeated'; // a rule for supervisors has no items
  const use = (u) => t(key, { n: u.repeated, items: u.items });
  return m.changed_at
    ? t('evolution.repeatedSince', { since: use(m.since), changed: agoText(m.changed_at, asOf), before: use(m.before) })
    : use(m.since);
};

async function vetoRule(ev, ctx) {
  const button = ev.currentTarget;
  const ruleId = button.closest('[data-rule-id]').dataset.ruleId; // the row may have been morphed since it was built
  button.disabled = true;
  try {
    const { begin, send, vetoRuleRequest } = await import('../lib/actions.js');
    const res = await send(begin(`veto:${ruleId}`, t('evolution.veto')), vetoRuleRequest({ ruleId }));
    const done = res.phase === 'done';
    button.disabled = done;
    ctx?.toast?.(t(done ? 'evolution.vetoed' : 'evolution.vetoFailed', { error: res.message || res.phase }));
  } catch (err) {
    button.disabled = false;
    ctx?.toast?.(t('evolution.vetoFailed', { error: err?.message || err }));
  }
}

function renderInventorySection(antiPatterns, scripts, lenses, asOf) {
  const sec = el('section', { class: 'section stack', 'data-section': 'policy-inventory' });
  sec.appendChild(renderSectionHeader(
    t('evolution.inventoryTitle'),
    { subtitle: t('evolution.inventorySubtitle') },
  ));

  // Anti-patterns
  if (antiPatterns.length > 0) sec.appendChild(renderSubheading(t('evolution.antiPatterns', { n: antiPatterns.length })));
  if (antiPatterns.length > 0) {
    sec.appendChild(el('div', { class: 'table-wrap' },
      el('table', { class: 'table' },
        el('thead', {}, el('tr', {}, el('th', { scope: 'col' }, 'ID'), el('th', { scope: 'col' }, t('evolution.thTags')), el('th', { scope: 'col' }, t('evolution.thGuidance')), el('th', { scope: 'col' }, t('evolution.thMatches')), el('th', { scope: 'col' }, t('evolution.thLastMatched')))),
        el('tbody', {},
          ...antiPatterns.map((ap) => el('tr', {},
            el('td', { class: 'mono' }, shortID(ap.id)),
            el('td', {}, el('div', { class: 'row wrap' }, ...(Array.isArray(ap.tags) ? ap.tags : []).map((tag) => renderChip(tag)))),
            el('td', {}, ap.text || '—'),
            el('td', { class: 'tabular' }, String(ap.match_count ?? 0)),
            el('td', { class: 'muted' }, ap.last_matched_at ? agoText(ap.last_matched_at, asOf) : t('evolution.never')),
          )),
        ),
      ),
    ));
  }

  // Verifier scripts
  if (scripts.length > 0) sec.appendChild(renderSubheading(t('evolution.verifierScripts', { n: scripts.length })));
  if (scripts.length > 0) {
    sec.appendChild(el('div', { class: 'table-wrap' },
      el('table', { class: 'table' },
        el('thead', {}, el('tr', {}, el('th', { scope: 'col' }, 'ID'), el('th', { scope: 'col' }, t('evolution.thName')), el('th', { scope: 'col' }, t('evolution.thTags')), el('th', { scope: 'col' }, t('evolution.thSpec')), el('th', { scope: 'col' }, t('evolution.thAdded')))),
        el('tbody', {},
          ...scripts.map((vs) => el('tr', {},
            el('td', { class: 'mono' }, shortID(vs.id)),
            el('td', {}, el('strong', {}, vs.name || '—')),
            el('td', {}, el('div', { class: 'row wrap' }, ...(Array.isArray(vs.tags) ? vs.tags : []).map((tag) => renderChip(tag)))),
            el('td', { class: 'mono' }, vs.spec || '—'),
            el('td', { class: 'muted', title: fmtTime(vs.added_at) }, agoText(vs.added_at, asOf)),
          )),
        ),
      ),
    ));
  }

  // Audit lenses
  if (lenses.length > 0) sec.appendChild(renderSubheading(t('evolution.auditLenses', { n: lenses.length })));
  if (lenses.length > 0) {
    sec.appendChild(el('div', { class: 'table-wrap' },
      el('table', { class: 'table' },
        el('thead', {}, el('tr', {}, el('th', { scope: 'col' }, 'ID'), el('th', { scope: 'col' }, t('evolution.thName')), el('th', { scope: 'col' }, t('evolution.thCategory')), el('th', { scope: 'col' }, t('evolution.thStatus')), el('th', { scope: 'col' }, t('evolution.thPrompt')))),
        el('tbody', {},
          ...lenses.map((l) => el('tr', {},
            el('td', { class: 'mono' }, shortID(l.id)),
            el('td', {}, el('strong', {}, l.name || '—'), l.kind ? el('span', { class: 'muted' }, ` (${humanToken('evolution.kind', l.kind)})`) : null),
            el('td', { class: 'mono' }, humanToken('status', l.category) || '—'),
            el('td', {}, l.active ? renderTonePill(t('evolution.active'), 'ok') : renderTonePill(t('evolution.inactive'), 'muted')),
            el('td', {}, l.prompt || '—'),
          )),
        ),
      ),
    ));
  }

  return sec;
}
