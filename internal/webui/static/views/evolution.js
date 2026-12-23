// View 6: Evolution (SPEC §6, §14.1–§14.2). Answers: what changed in the harness recently, is anything being tried now,
// did changes help. Order: Live now, Timeline, In the funnel, Held and why; unused components collapse into one line.
// Read-only (K4): every row expands in place to its evidence inset; nothing here writes.
import { getEvolution } from '../lib/api.js';
import { shortID, shortHash, fmtTime, fmtRelative, fmtUSD, fmtPct, fmtNum } from '../lib/format.js';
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
  renderBarRow,
  renderEmptyState,
  renderAwaitingHuman,
  renderWorkRow,
  renderFactStrip,
  renderEvidenceInset,
  evidenceLabel,
} from '../lib/components.js';
import { t } from '../lib/i18n.js';

// trackLabel/layerLabel turn the ledger's own track ("router_state"/"policy_pack") and layer
// ("routing"/"policy"/"audit") tokens into the reader's words wherever a row or its evidence
// inset would otherwise print the raw code (SPEC §6.1, §6.5).
const trackLabel = (track) => humanToken('evolution.track', track);
const layerLabel = (layer) => humanToken('evolution.layer', layer);

const MAX_GLOBAL_RULES = 15;
const STAGES = ['draft', 'replaying', 'shadowing', 'canary', 'awaiting_approval', 'promoted', 'rejected', 'expired', 'rolled_back'];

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

export const fetchData = () => getEvolution();

export function build(view, ctx) {
  ctx?.setFreshness?.(view);
  const asOf = view.as_of;
  const proposals = arr(view.proposals);
  const routerVersions = arr(view.router_trajectory);
  const policyVersions = arr(view.policy_versions);
  const experiments = arr(view.active_experiments);
  const rules = arr(view.global_rules);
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
    timelineSection(routerVersions, policyVersions, proposals, asOf),
    funnelSection(proposals, experiments, view.proposal_blockers || {}, asOf),
    heldSection(arr(view.layer_cooldowns), view.track_status || {}, view.top_blockers, arr(view.forbidden_zone), asOf),
  );
  if (rules.length > 0) page.appendChild(renderRulesSection(rules, asOf));
  if (antiPatterns.length + scripts.length + lenses.length > 0) page.appendChild(renderInventorySection(antiPatterns, scripts, lenses, asOf));

  // Components with nothing in them collapse into one quiet line instead of a box each.
  const unused = [
    [experiments, 'experiments'], [rules, 'globalRules'], [antiPatterns, 'antiPatterns'],
    [scripts, 'verifierScripts'], [lenses, 'auditLenses'],
  ].filter(([items]) => items.length === 0).map(([, key]) => t(`evolution.unused.${key}`));
  if (unused.length > 0) {
    page.appendChild(el('p', { class: 'small muted', 'data-key': 'not-in-use', 'data-not-in-use': '' }, t('evolution.notInUse', { list: unused.join(', ') })));
  }
  return page;
}

// ---- Live now: the two live genomes and the shadow / cooldown status ----

function liveSection(view, proposals, versions, asOf) {
  const sec = el('section', { class: 'section stack-sm', 'data-section': 'changed' });
  sec.appendChild(renderSectionHeader(t('evolution.liveTitle')));

  if (view.learned_routing && view.cold_start_active) {
    const untilText = view.cold_start_until
      ? t('evolution.coldStartUntil', { time: fmtTime(view.cold_start_until), relative: fmtRelative(view.cold_start_until, asOf) })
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
    .map((k) => (typeof after[k] === 'object' ? k : `${k} ${before[k]}→${after[k]}`));
  return moved.length > 0 ? moved.join(', ') : t('evolution.noParamChange');
}

function genomeRow(track, title, gv, versions, propById, asOf) {
  if (!gv) {
    return renderWorkRow({
      key: track,
      handle: track,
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
    handle: track,
    status: 'active',
    summary: `${title} · ${gv.label || `v${gv.ver}`}`,
    meta: el('span', { title: fmtTime(gv.created_at) },
      t('evolution.metaBy'), principal(gv.created_by), ' · ', fmtRelative(gv.created_at, asOf), ' · ', changeLine(gv, versions, propById),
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
      el('span', { class: 'muted', title: fmtTime(gv.created_at) }, fmtRelative(gv.created_at, asOf)), ' · ',
      el('span', { class: 'muted' }, changeLine(gv, versions, propById))));
}

// ---- In the funnel: proposals by stage, only when any exist ----

function funnelSection(proposals, experiments, blockers, asOf) {
  const sec = el('section', { class: 'section stack-sm', 'data-section': 'proposed' });
  sec.appendChild(renderSectionHeader(t('evolution.funnelTitle'), { subtitle: t('evolution.funnelSubtitle') }));

  const inFlight = proposals.filter((p) => !['promoted', 'rejected', 'expired', 'rolled_back'].includes(p.state));
  if (inFlight.length === 0 && experiments.length === 0) {
    sec.appendChild(el('p', { class: 'small muted', 'data-key': 'no-proposals' }, t('evolution.noProposalsInFlight')));
    return sec;
  }

  if (inFlight.length > 0) {
    const counts = Object.fromEntries(STAGES.map((s) => [s, 0]));
    for (const p of inFlight) if (p.state in counts) counts[p.state] += 1;
    sec.appendChild(renderFactStrip(STAGES.filter((s) => counts[s] > 0).map((s) => ({ label: s, value: String(counts[s]) }))));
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
  }
  if (experiments.length > 0) sec.appendChild(experimentsBlock(experiments, proposals, asOf));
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
      `${trackLabel(p.track)} / ${layerLabel(p.layer)} · ${rung} · ${t('evolution.expires', { relative: fmtRelative(p.expires_at, asOf) })}`,
      blocker ? ` · ${t('evolution.blockedOn')}${blocker}` : '',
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
      canary: p.canary_report ? renderCanaryReport(p.canary_report) : null,
    }), t('evolution.proposalStory')),
  });
  row.dataset.proposalId = p.id;
  row.dataset.proposalState = p.state;
  return row;
}

function experimentsBlock(experiments, proposals, asOf) {
  const wrap = el('div', { class: 'stack-sm', 'data-key': 'experiments' },
    renderSubheading(t('evolution.experimentsTitle')),
  );
  const propById = new Map(proposals.map((p) => [p.id, p]));
  for (const exp of experiments) {
    const prop = propById.get(exp.proposal_id);
    const row = renderWorkRow({
      key: exp.id,
      status: exp.state,
      summary: `${exp.control_ver} vs ${exp.treatment_ver}`,
      meta: `${t('evolution.layerName', { layer: layerLabel(exp.layer) })} · ${t('evolution.experimentShare', { share: fmtPct(exp.canary_share ?? 0), relative: fmtRelative(exp.window_ends_at, asOf) })}`,
      detail: renderEvidenceInset(record({
        proposal: shortID(exp.proposal_id),
        frozen_metric_def: `v${exp.frozen_metric_def_ver}`,
        frozen_opposing: exp.frozen_opposing_ver,
        defect_margin: `+${fmtPct(exp.defect_margin_pp ?? 0)}`,
        corr_margin: `+${fmtPct(exp.correction_margin_rel ?? 0)}`,
        stop_loss: fmtNum(exp.stop_loss_line ?? 0, 2),
        alpha: fmtNum(exp.alpha ?? 0, 2),
        stop_reason: exp.stop_reason && t('evolution.stopReason', { reason: exp.stop_reason }),
        canary: prop?.canary_report ? renderCanaryReport(prop.canary_report) : null,
      }), t('evolution.experimentStory')),
    });
    row.dataset.experimentId = exp.id;
    wrap.appendChild(row);
  }
  return wrap;
}

// ---- What is held, and why ----

function heldSection(cooldowns, trackStatus, topBlockers, forbidden, asOf) {
  const sec = el('section', { class: 'section stack-sm', 'data-section': 'held' });
  sec.append(
    renderSectionHeader(t('evolution.heldTitle'), { subtitle: t('evolution.heldSubtitle') }),
  );

  // The kernel's own words for what happens to each track next (K4: computed in L0, rendered as-is).
  const tracks = ['router_state', 'policy_pack'].filter((tr) => trackStatus[tr]);
  if (tracks.length > 0) {
    sec.append(
      el('div', { class: 'stack-sm', 'data-key': 'track-status' },
        tracks.map((tr) => el('div', { class: 'row wrap small', 'data-track-status': tr },
          el('span', { class: 'mono' }, trackLabel(tr)), el('span', {}, trackStatus[tr])))),
    );
  }

  // Why in-flight proposals are not promoting, most common first.
  if (arr(topBlockers).length > 0) {
    sec.appendChild(el('div', { class: 'row wrap small', 'data-top-blockers': '' },
      renderSubheading(t('evolution.topBlockers')),
      ...topBlockers.map((b) => renderChip(`${b.reason}: ${b.count}`)),
    ));
  }

  if (cooldowns.length > 0) {
    sec.appendChild(el('div', { class: 'stack-sm', 'data-key': 'cooldowns' }, cooldowns.map((cd) => {
      const row = renderWorkRow({
        key: `cd-${cd.layer}`,
        handle: cd.layer,
        status: 'held',
        tone: 'warn',
        summary: t('evolution.cooldownSummary', { layer: layerLabel(cd.layer), ver: cd.promoted_ver }),
        meta: el('span', { title: fmtTime(cd.until) }, t('evolution.cooldownEnds', { relative: fmtRelative(cd.until, asOf), time: fmtTime(cd.until) })),
        detail: renderEvidenceInset(record({ layer: layerLabel(cd.layer), promoted_ver: `v${cd.promoted_ver}`, until: fmtTime(cd.until) }), t('evolution.cooldownStory')),
      });
      row.dataset.cooldownLayer = cd.layer;
      return row;
    })));
  }

  sec.appendChild(forbiddenBlock(forbidden));
  return sec;
}

// Permanent facts about the system, not a live defect state: folded behind a count line until opened,
// read-only (K4), off the status palette (SPEC §4.3: "22 human-only parameters ›").
function forbiddenBlock(targets) {
  return el('details', { class: 'fold', open: false, 'data-key': 'forbidden-zone', 'data-forbidden-zone': '' },
    el('summary', {}, t('evolution.forbiddenTitle', { n: targets.length })),
    el('div', { class: 'fold-body stack-sm' },
      el('p', { class: 'small muted', 'data-forbidden-note': '' }, t('evolution.forbiddenNote')),
      targets.length === 0
        ? el('p', { class: 'small muted' }, t('evolution.forbiddenUnavailable'))
        : el('div', { class: 'chip-list' }, targets.map((name) => el('code', { class: 'mono' }, name))),
    ),
  );
}

function renderReplayReport(r) {
  const improved = Array.isArray(r.named_cases_improved) ? r.named_cases_improved : [];
  const regressed = Array.isArray(r.named_cases_regressed) ? r.named_cases_regressed : [];
  return el('div', { class: 'stack-sm report', 'data-report': 'replay' },
    el('div', { class: 'row wrap' },
      renderSubheading(t('evolution.replayStage')),
      renderStatusPill(r.passed ? 'passed' : 'failed'),
      el('span', { class: 'mono muted small' }, `cases=${r.total_cases} · blocked ${r.baseline_blocked}→${r.candidate_blocked} · FP=${r.false_positives}`),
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
      el('span', { class: 'mono muted small' }, `paired=${s.paired_count} · first-pass ${s.baseline_first_pass}→${s.candidate_first_pass} · blocking P0/P1 ${s.baseline_blocking_p0_p1}→${s.candidate_blocking_p0_p1}`),
    ),
    metaRow(
      el('span', {}, t('evolution.baselineMeanCost'), renderReading(s.baseline_mean_cost, fmtUSD)),
      el('span', {}, t('evolution.candidateMeanCost'), renderReading(s.candidate_mean_cost, fmtUSD)),
    ),
    s.summary ? el('div', { class: 'small' }, s.summary) : null,
  );
}

function renderCanaryReport(c) {
  const armsTable = el('table', { class: 'table' },
    el('thead', {},
      el('tr', {},
        el('th', { scope: 'col' }, t('evolution.thIttArm')),
        el('th', { scope: 'col' }, t('evolution.thEnrolled')),
        el('th', { scope: 'col' }, t('evolution.thActivated')),
        el('th', { scope: 'col' }, t('evolution.thConfirmed')),
        el('th', { scope: 'col' }, t('evolution.thUnresolved')),
        el('th', { scope: 'col' }, t('evolution.thConfirmedRate')),
        el('th', { scope: 'col' }, t('evolution.thMeanCost')),
        el('th', { scope: 'col' }, t('evolution.thCorrections')),
        el('th', { scope: 'col' }, t('evolution.thDefectRate')),
        el('th', { scope: 'col' }, t('evolution.thPinDev')),
      ),
    ),
    el('tbody', {},
      ...[c.control, c.treatment].filter(Boolean).map((arm) => el('tr', {},
        el('td', {}, el('strong', { class: 'mono' }, arm.arm)),
        el('td', { class: 'tabular' }, String(arm.enrolled_count ?? 0)),
        el('td', { class: 'tabular' }, String(arm.activated_count ?? 0)),
        el('td', { class: 'tabular' }, String(arm.confirmed_within_window ?? 0)),
        el('td', { class: 'tabular' }, String(arm.unresolved_count ?? 0)),
        el('td', {}, renderReading(arm.confirmed_rate, fmtPct)),
        el('td', {}, renderReading(arm.mean_cost_usd, fmtUSD)),
        el('td', {}, renderReading(arm.corrections_per_confirmed, (v) => fmtNum(v, 2))),
        el('td', {}, renderReading(arm.defect_rate, fmtPct)),
        el('td', { class: 'tabular' }, String(arm.pin_deviation_count ?? 0)),
      )),
    ),
  );

  const sprtRows = [c.defect_test, c.correction_test].filter(Boolean);
  const sprtTable = el('table', { class: 'table' },
    el('thead', {},
      el('tr', {},
        el('th', { scope: 'col' }, t('evolution.thSprt')),
        el('th', { scope: 'col' }, t('evolution.thMargin')),
        el('th', { scope: 'col' }, 'α'),
        el('th', { scope: 'col' }, t('evolution.thEvalue')),
        el('th', { scope: 'col' }, t('evolution.thResult')),
      ),
    ),
    el('tbody', {},
      ...sprtRows.map((test) => el('tr', {},
        el('td', { class: 'mono' }, test.metric || '—'),
        el('td', { class: 'tabular' }, fmtNum(test.margin ?? 0, 3)),
        el('td', { class: 'tabular' }, fmtNum(test.alpha ?? 0, 3)),
        el('td', { class: 'tabular mono' }, `${fmtNum(test.e_value ?? 0, 2)} / ${fmtNum(test.threshold ?? 0, 2)}`),
        el('td', {}, test.insufficient_evidence
          ? renderTonePill(t('evolution.insufficientEvidence'), 'warn')
          : renderStatusPill(test.non_inferior ? 'non-inferior' : 'inferior')),
      )),
    ),
  );

  return el('div', { class: 'stack-sm report', 'data-report': 'canary' },
    el('div', { class: 'row wrap' },
      renderSubheading(t('evolution.canaryStage')),
      renderStatusPill(c.passed ? 'passed' : 'failed'),
      c.summary === 'uninformative' ? renderTonePill(t('evolution.uninformative'), 'warn', t('evolution.uninformativeTitle')) : null,
      c.cost_lower_or_simpler ? renderTonePill(t('evolution.costLower'), 'ok') : null,
      c.stop_loss_tripped ? renderTonePill(t('evolution.stopLoss'), 'danger') : null,
      c.insufficient_sample ? renderTonePill(t('evolution.insufficientSample'), 'warn') : null,
      c.experiment_id ? el('code', { class: 'mono muted' }, shortID(c.experiment_id)) : null,
    ),
    el('div', { class: 'table-wrap' }, armsTable),
    sprtRows.length > 0 ? el('div', { class: 'table-wrap' }, sprtTable) : null,
    c.summary ? el('div', { class: 'small' }, c.summary) : null,
  );
}

function renderRulesSection(rules, asOf) {
  const sec = el('section', { class: 'section', 'data-section': 'global-rules' });
  sec.appendChild(renderSectionHeader(
    t('evolution.rulesTitle', { n: rules.length, max: MAX_GLOBAL_RULES }),
    { subtitle: t('evolution.rulesSubtitle') },
  ));

  const tone = rules.length >= MAX_GLOBAL_RULES ? 'warn' : 'rsi';
  sec.appendChild(renderBarRow(t('evolution.ruleBudget'), Math.min(1, rules.length / MAX_GLOBAL_RULES), `${rules.length} / ${MAX_GLOBAL_RULES}`, tone));

  const table = el('table', { class: 'table' },
    el('thead', {},
      el('tr', {},
        el('th', { scope: 'col' }, 'ID'),
        el('th', { scope: 'col' }, t('evolution.thRule')),
        el('th', { scope: 'col' }, t('evolution.thSourceProposal')),
        el('th', { scope: 'col' }, t('evolution.thHits')),
        el('th', { scope: 'col' }, t('evolution.thLastMatched')),
        el('th', { scope: 'col' }, t('evolution.thStatus')),
      ),
    ),
    el('tbody', {},
      ...rules.map((r) => el('tr', {
        'data-rule-id': r.id,
        'data-deletion-candidate': r.deletion_candidate ? 'true' : 'false',
      },
        el('td', { class: 'mono' }, shortID(r.id)),
        el('td', {}, r.text || '—'),
        el('td', { class: 'mono' }, r.source_proposal_id ? shortID(r.source_proposal_id) : t('evolution.metaSeed')),
        el('td', { class: 'tabular' }, String(r.hit_count ?? 0)),
        el('td', { class: 'muted' }, r.last_matched_at ? fmtRelative(r.last_matched_at, asOf) : t('evolution.never')),
        el('td', {}, r.deletion_candidate
          ? renderTonePill(t('evolution.deletionCandidate'), 'danger')
          : renderTonePill(t('evolution.active'), 'ok')),
      )),
    ),
  );
  sec.appendChild(el('div', { class: 'table-wrap' }, table));
  return sec;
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
            el('td', { class: 'muted' }, ap.last_matched_at ? fmtRelative(ap.last_matched_at, asOf) : t('evolution.never')),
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
            el('td', { class: 'muted', title: fmtTime(vs.added_at) }, fmtRelative(vs.added_at, asOf)),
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
            el('td', {}, el('strong', {}, l.name || '—'), l.kind ? el('span', { class: 'muted' }, ` (${l.kind})`) : null),
            el('td', { class: 'mono' }, l.category || '—'),
            el('td', {}, l.active ? renderTonePill(t('evolution.active'), 'ok') : renderTonePill(t('evolution.inactive'), 'muted')),
            el('td', {}, l.prompt || '—'),
          )),
        ),
      ),
    ));
  }

  return sec;
}
