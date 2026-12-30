// Fleet: infrastructure only. One sentence (nodes, running, quota), a budget line, then one block per online
// node (band: name/owner/roles/heartbeat; rows: its workers, then its pools), offline nodes collapsed to
// one line, and repositories. update() patches in place; a surviving block/row keeps its node.
import { getNow, getTeam } from "../lib/api.js";
import { getSnapshotTime, shortID, nodeDisplayID, fmtPct, fmtUSD, parseDate, fmtDurationSec, fmtTime } from "../lib/format.js";
import { agoText, durationText } from "../lib/time.js";
import { t } from "../lib/i18n.js";
import { el, renderUnavailable, renderBarRow, renderTonePill, renderBasisPill, humanToken, block } from "../lib/components.js";
import { tick, pulse, enter, leave, flip, skeleton, whenSlow } from "../lib/motion.js";
import { cached } from "../lib/swr.js";
import { pullToRefresh } from "../lib/gesture.js";

const NUL = "\u0000";
const val = (reading) => reading?.value ?? null;

// --- keyed patching ---------------------------------------------------------------------------------

// patchRows makes parent's children match items in order. A surviving row keeps its node (update patches it);
// a new row enters, a vanished one leaves, and rows that change place slide with FLIP.
function patchRows(parent, items, { key, create, update }) {
  const live = new Map([...parent.children].filter((n) => !n.dataset.leaving).map((n) => [n.dataset.key, n]));
  const fresh = [];
  const next = items.map((item) => {
    const k = key(item);
    const node = live.get(k);
    if (node) {
      live.delete(k);
      update(node, item);
      return node;
    }
    const made = create(item);
    made.dataset.key = k;
    update(made, item);
    fresh.push(made);
    return made;
  });
  const kept = next.filter((n) => !fresh.includes(n));
  const place = () => {
    let ref = parent.firstChild;
    for (const node of next) {
      while (ref && ref !== node && ref.dataset?.leaving) ref = ref.nextSibling;
      if (node === ref) ref = ref.nextSibling;
      else parent.insertBefore(node, ref);
    }
  };
  flip([...kept, ...live.values()], place);
  for (const gone of live.values()) {
    gone.dataset.leaving = "true";
    leave(gone);
  }
  if (parent.isConnected) fresh.forEach((n) => enter(n));
}

// setText only touches the DOM when the text changed.
function setText(node, text) {
  if (node.textContent !== text) node.textContent = text;
}

// A relative time that the page clock advances in place: a container holding <time data-rel="ISO">.
function setRel(host, reading, fallback) {
  const ts = val(reading);
  if (ts == null) {
    const sig = `u:${reading?.unavailable ?? ""}`;
    if (host._sig !== sig) {
      host._sig = sig;
      host.replaceChildren(renderUnavailable(reading?.unavailable || fallback));
    }
    return;
  }
  let time = host.querySelector("time");
  if (!time) {
    host._sig = "t";
    time = el("time", { class: "tabular" });
    host.replaceChildren(time);
  }
  time.dataset.rel = ts;
  time.title = String(ts);
  setText(time, agoText(ts, host.closest("[data-view]")?._now?.()));
}

// --- workers (grouped by the item they run) ----------------------------------------------------------

// One line per item: a reviewer and an auditor on the same item share a row. L0 names the item (handle, Board title, stage).
function byItem(runs) {
  const items = new Map();
  for (const run of runs) {
    const key = run.handle || run.dossier_id || run.id;
    const item = items.get(key) || { key, handle: run.handle, title: run.title, stage: run.stage, dossier_id: run.dossier_id, role: run.role, runs: [] };
    item.runs.push(run);
    items.set(key, item);
  }
  return [...items.values()];
}

function itemLink(item) {
  if (!item.dossier_id) return el("span", { class: "muted" }, t("fleet.run.noItem", { role: humanToken("run.role", item.role) }));
  if (!item.handle) return el("span", { class: "muted mono" }, shortID(item.dossier_id));
  const stage = item.stage ? humanToken("board.stage", item.stage) : "";
  // The stage word (fleet-stage) never shrinks or truncates (SPEC 4.2); the title takes the
  // ellipsis instead. Each gap between printed pieces gets its own separator node, so neither the
  // title span nor the stage span ever holds a "·" of its own: " · " between handle and title and
  // between title and stage, and a plain space between handle and stage when there is no title
  // (SPEC 4.2, L3 screenshot review).
  const sep = (text) => el("span", { class: "fleet-sep" }, text);
  return el("a", { class: "link fleet-item", href: `#/work/${encodeURIComponent(item.handle)}` },
    el("span", { class: "mono" }, item.handle),
    item.title ? sep(" · ") : "",
    item.title ? el("span", { class: "fleet-title" }, item.title) : "",
    stage ? sep(item.title ? " · " : " ") : "",
    stage ? el("span", { class: "fleet-stage" }, stage) : "");
}

// nodeLabel names a node by the person who owns it, never by its opaque id: "<owner> node"
// when the id is system-generated ("id-" prefixed); a human-chosen test id is already readable, shown as-is.
function nodeLabel(node) {
  const id = String(node.id ?? "");
  return id.startsWith("id-") && node.owner ? t("fleet.node.label", { owner: node.owner }) : nodeDisplayID(node.id);
}

const workerRow = () => el("div", { class: "fleet-row fleet-worker" }, el("span", { class: "fleet-worker-link" }), el("span", { class: "fleet-worker-since muted tabular" }));
function workerUpdate(row, item) {
  const [link, since] = row.children;
  const sig = JSON.stringify([item.handle, item.title, item.stage, item.role, item.runs.map((r) => r.id)]);
  if (link._sig !== sig) {
    link._sig = sig;
    link.replaceChildren(itemLink(item));
  }
  setRel(since, { value: item.runs.map((r) => r.leased_at || r.queued_at).sort()[0] }, "fleet.node.noStart");
}

// --- pools --------------------------------------------------------------------------------------------

// poolDisplayID drops only the "pool-" prefix a system-generated pool id always carries, unlike shortID's
// generic last-8-chars slice (which would mangle "pool-node1-agy" into "-node1-agy"): a pool id is
// otherwise shown exactly as L0 recorded it.
function poolDisplayID(id) {
  if (id === undefined || id === null || id === "") return "—";
  const s = String(id);
  return s.startsWith("pool-") ? s.slice(5) : s;
}

function poolModelsText(p) {
  const caps = new Map((p.model_capabilities || []).map((c) => [c.name, c]));
  const names = [...new Set([...(p.models || []), ...(p.model_capabilities || []).map((c) => c.name)].filter(Boolean))];
  if (names.length === 0) return "";
  return names.map((name) => {
    const c = caps.get(name);
    const meta = [];
    if (c?.tier) meta.push(c.tier);
    if (c?.efforts?.length) meta.push(c.efforts.map((effort) => effort.name ?? effort).join("/"));
    return meta.length ? `${name} (${meta.join(" · ")})` : name;
  }).join(", ");
}

const PROBE_OMITTED_UNITS = "probe_omitted_units";
const quotaRuntimes = new Set(["codex", "claude", "claude-code", "agy", "grok"]);
// PROBE_STALE marks a pool whose quota reading is simply out of date. When every pool a node hosts
// shares that one reason, repeating "last quota check is out of date" on each pool row says nothing
// a reader doesn't already know from the first one: nodeQuotaStale lets the
// node header state it once, and the pool rows drop their own copy of the same sentence.
const PROBE_STALE = "probe_stale";

function nodeQuotaStale(pools) {
  return pools.length > 0 && pools.every((p) => val(p.remaining_fraction) == null && p.remaining_fraction?.unavailable === PROBE_STALE);
}

// A pool row has exactly two cells, the same two columns a run row uses (main, tail -- see
// fleet.css): main carries whichever of the bar/label/reason content applies, tail carries the
// circuit pill and/or models text when there is any. Keeping that shape constant, instead of a
// variable list of flex siblings, is what lets the row-list grid line a pool row's tail up with
// every run row's started-at time above it, whatever that pool's own reason or model list reads.
const poolRow = () => el("div", { class: "fleet-row fleet-pool" }, el("span", { class: "fleet-pool-main" }), el("span", { class: "fleet-pool-tail" }));
function poolUpdate(row, p, hideStaleReason) {
  const [main, tail] = row.children;
  const label = `${p.runtime || ""} ${poolDisplayID(p.id)}`.trim();
  const fraction = val(p.remaining_fraction);
  const remaining = val(p.remaining_units);
  const failed = p.probe_ok === false && fraction !== 0 && remaining !== 0;
  const v = failed ? null : fraction;
  const modelsText = poolModelsText(p);
  const profile = p.profile;
  const success = val(profile?.success_rate);
  const median = val(profile?.median_dispatch_to_confirmed_seconds);
  const headline = success == null ? '' : [
    [profile.model, profile.effort].filter(Boolean).join('@'),
    t("fleet.profileSuccess", { rate: fmtPct(success, 0) }),
    median == null ? '' : t("fleet.profileMedian", { time: fmtDurationSec(median) }),
  ].filter(Boolean).join(' · ');
  const realRuntime = quotaRuntimes.has(p.runtime);
  const units = failed ? null : remaining;
  const reportedReason = p.unavailable === "awaiting_probe" ? p.unavailable : p.remaining_fraction?.unavailable;
  const reason = failed && (!reportedReason || reportedReason === PROBE_OMITTED_UNITS)
    ? "quota_probe_failed"
    : realRuntime && reportedReason === PROBE_OMITTED_UNITS ? "quota_source_unsupported" : reportedReason;
  const staleShownOnHeader = Boolean(hideStaleReason) && reason === PROBE_STALE;
  const reservedCompletely = p.reserve_percent === 100;
  const reserve = reservedCompletely ? t("fleet.quotaReservedCompletely") : p.reserve_percent == null ? "" : p.actual_remaining_percent == null || (v == null && units == null)
    ? t("fleet.quotaReserve", { reserve: p.reserve_percent })
    : t("fleet.quotaActualAndReserve", { left: p.actual_remaining_percent, reserve: p.reserve_percent });
  const sig = JSON.stringify([label, reserve, p.remaining_fraction, p.remaining_units, p.window, p.resets_at, p.windows, p.probe_ok, p.unavailable, p.circuit, p.retry_at, modelsText, staleShownOnHeader, headline]);
  if (row._sig === sig) return;
  row._sig = sig;
  const uninformative = v == null && p.circuit !== "open" && (reason === PROBE_OMITTED_UNITS || staleShownOnHeader);
  if (reservedCompletely) {
    main.replaceChildren(
      el("span", { class: "fleet-pool-label mono" }, label),
      el("span", { class: "fleet-pool-reason muted" }, reserve),
    );
  } else if (v != null) {
    main.replaceChildren(renderBarRow(label, p.remaining_fraction, fmtPct(v)));
  } else if (units != null) {
    main.replaceChildren(
      el("span", { class: "fleet-pool-label mono" }, label),
      el("span", { class: "fleet-pool-reason muted" }, t("fleet.quotaUnits", { n: units })),
    );
  } else if (uninformative) {
    main.replaceChildren(el("span", { class: "fleet-pool-label mono" }, label));
  } else {
    main.replaceChildren(
      el("span", { class: "fleet-pool-label mono" }, label),
      el("span", { class: "fleet-pool-reason muted" }, humanToken("reason", reason || t("common.unavailableReason"))),
    );
  }
  if (!reservedCompletely && p.windows?.length) {
    if (reserve) main.append(el("span", { class: "fleet-pool-reason muted" }, reserve));
    main.append(el("ul", { class: "fleet-pool-windows small muted" }, ...p.windows.map(window => {
      const reset = parseDate(window.resets_at);
      const detail = [
        t("fleet.quotaWindowReading", { name: window.name, left: window.remaining_percent }),
        window.governing && t("fleet.quotaGoverning"),
        reset ? t("fleet.quotaReset", { time: fmtTime(reset) }) : t("fleet.quotaResetMissing"),
      ].filter(Boolean).join(" · ");
      return el("li", {}, detail);
    })));
  } else if (!reservedCompletely && (reserve || v != null || units != null)) {
    const reset = parseDate(p.resets_at);
    const measured = realRuntime && (p.remaining_fraction?.basis === "measured" || p.remaining_units?.basis === "measured");
    const detail = [
      reserve,
      p.window ? t("fleet.quotaWindow", { window: p.window }) : measured && t("fleet.quotaWindowMissing"),
      reset ? t("fleet.quotaReset", { time: fmtTime(reset) }) : measured && t("fleet.quotaResetMissing"),
    ].filter(Boolean).join(" · ");
    if (detail) main.append(el("span", { class: "fleet-pool-reason muted" }, detail));
  }
  if (headline) main.append(el("span", { class: "fleet-pool-profile small muted", title: headline }, headline));
  const tailChildren = [];
  delete row._tickRetry;
  if (!reservedCompletely && p.circuit === "open") {
    const pill = renderTonePill(t("fleet.circuitOpen"), "danger");
    const retryAt = parseDate(p.retry_at);
    if (retryAt) {
      row._tickRetry = (now) => {
        const remaining = retryAt - now;
        if (remaining <= 0) {
          setText(pill, t("fleet.circuitOpenRetryDue"));
          return;
        }
        // The general relative formatter calls future times within a minute "just now".
        const time = remaining < 60000 ? t("time.in.seconds", { n: Math.max(1, Math.floor(remaining / 1000)) })
          : remaining === 60000 ? t("time.in.minutes", { n: 1 }) : agoText(retryAt, now);
        setText(pill, t("fleet.circuitOpenRetry", { time }));
      };
    }
    tailChildren.push(pill);
  }
  if (modelsText) tailChildren.push(el("span", { class: "fleet-pool-models muted mono", title: modelsText }, modelsText));
  tail.replaceChildren(...tailChildren);
}

// --- node blocks ----------------------------------------------------------------------------------------

function nodeBand() {
  return el("div", { class: "fleet-band" },
    el("span", { class: "fleet-band-name mono" }),
    el("span", { class: "fleet-band-owner muted" }),
    el("span", { class: "fleet-band-limit muted" }),
    el("span", { class: "fleet-band-quota muted" }),
    el("span", { class: "fleet-band-version muted mono" }),
    el("span", { class: "fleet-band-instance muted mono" }),
    el("span", { class: "fleet-band-heartbeat muted tabular" }),
    el("span", { class: "fleet-band-parts muted" }));
}

// nodeVersionText shows this node's own self-reported running version against the fleet-wide
// target L0 advertises (SPEC requirement 1, 3): "pinned" for a pinned policy (never behind,
// whatever the target), "update available" for any other policy once version and target
// disagree, or just the version when it already matches. Empty on a node that never reported
// one (an unstamped build, SPEC requirement 1), the same as its own heartbeat.
function nodeVersionText(node, targetVersion) {
  if (!node.version) return "";
  if ((node.upgrade_policy || "").startsWith("pinned")) return t("fleet.node.versionPinned", { ver: node.version });
  if (targetVersion && node.version !== targetVersion) return t("fleet.node.versionUpdateAvailable", { ver: node.version, target: targetVersion });
  return t("fleet.node.version", { ver: node.version });
}

// nodeInstanceText shows this node's self-reported build, so build skew across the fleet is
// visible at a glance (SPEC §8.3, §9.3). The process instance id churns on every restart and
// identifies nothing a person acts on, so it never prints here -- nodeBandUpdate still carries
// it as the element's title tooltip, the one place someone pasting it into a bug report needs it
// (Fleet raw-id review: "GR6S7ASS", "45W4IN63" changing between loads).
function nodeInstanceText(node) {
  return node.build ? t("fleet.node.build", { id: shortID(node.build) }) : "";
}
function nodeParts(node, supervisors) {
  const roles = node.runtime_roles;
  const writers = roles?.worker?.join(", ");
  const reviewers = roles?.reviewer?.join(", ");
  const coordinators = roles?.coordinator?.join(", ");
  const parts = [];
  if (writers && writers === reviewers) {
    parts.push(t("fleet.node.writesAndReviews", { clis: writers }));
  } else {
    if (writers) parts.push(t("fleet.node.writes", { clis: writers }));
    if (reviewers) parts.push(t("fleet.node.reviews", { clis: reviewers }));
  }
  if (coordinators) parts.push(t("fleet.node.coordinates", { clis: coordinators }));
  for (const { member, hosted_l3: hosted } of supervisors) {
    parts.push(t("fleet.node.supervisor", { member: member.id, cli: hosted.runtime }));
  }
  return parts.join(" · ");
}

// nodeOwnerText: the band already names the node once (nodeLabel); the owner span repeats that
// only when it says something the name did not already say -- never "selftest node selftest" or
// "alice node alice" (nodeLabel's own "<owner> node" form already carries the owner).
function nodeOwnerText(label, owner) {
  return owner && !label.includes(owner) ? owner : "";
}

function nodeBandUpdate(band, node, pools, supervisors, targetVersion) {
  const [name, owner, limit, quota, version, instance, beat, parts] = band.children;
  const label = nodeLabel(node);
  setText(name, label);
  name.title = String(node.id ?? "");
  setText(owner, nodeOwnerText(label, node.owner));
  setText(parts, nodeParts(node, supervisors));
  setText(limit, node.run_limit || "");
  // Said once here instead of on every pool row below when they all share it.
  setText(quota, nodeQuotaStale(pools) ? humanToken("reason", PROBE_STALE) : "");
  setText(version, nodeVersionText(node, targetVersion));
  setText(instance, nodeInstanceText(node));
  // The visible text is a labelled, shortened form ("instance {id}"); the full instance id -- the one
  // thing a human ever needs to paste into a search or a bug report -- stays reachable as a copyable
  // detail in the title tooltip (SPEC review: bare instance codes with no label).
  instance.title = node.instance || "";
  setRel(beat, node.last_heartbeat, "no_heartbeat_recorded");
}

function nodeBlock() {
  // rail starts unset ("none") so the first update, right after create, never reads as a change.
  const blk = block({ rail: "none", band: nodeBand(), body: [el("div", { class: "fleet-workers" }), el("div", { class: "fleet-pools" })] });
  blk.classList.add("fleet-node");
  return blk;
}

function nodeUpdate(blk, { node, online, runs, pools, supervisors = [], targetVersion }) {
  const changedState = blk.dataset.rail !== "none" && blk.dataset.rail !== (online ? "ok" : "idle");
  blk.classList.toggle("is-offline", !online);
  blk.dataset.rail = online ? "ok" : "idle";
  if (changedState) pulse(blk);
  nodeBandUpdate(blk.querySelector(".fleet-band"), node, pools, supervisors, targetVersion);
  const workers = blk.querySelector(".fleet-workers");
  if (node.supervisor_only || runs.length === 0) {
    const mode = node.supervisor_only ? "supervisorOnly" : "idle";
    if (workers.dataset.mode !== mode) {
      workers.dataset.mode = mode;
      workers.replaceChildren(el("div", { class: "fleet-row muted" }, t(`fleet.node.${mode}`)));
    }
  } else {
    workers.dataset.mode = "list";
    patchRows(workers, byItem(runs), { key: (i) => i.key, create: workerRow, update: workerUpdate });
  }
  const hideStaleReason = nodeQuotaStale(pools);
  patchRows(blk.querySelector(".fleet-pools"), pools, { key: (p) => p.id, create: poolRow, update: (row, p) => poolUpdate(row, p, hideStaleReason) });
}

function groupByNode(items, nodeID = (item) => item.node_id) {
  const map = new Map();
  for (const it of items) {
    const id = nodeID(it);
    const list = map.get(id) || [];
    list.push(it);
    map.set(id, list);
  }
  return map;
}

// "3 offline: selftest node (3d), alice node (3d), carol node (never seen)" -- named by owner, never a raw id.
function offlineSummaryText(nodes, now) {
  const list = nodes.map((n) => {
    const hb = val(n.last_heartbeat);
    const age = hb ? durationText(hb, now) : t("fleet.offline.neverSeen");
    return `${nodeLabel(n)} (${age})`;
  }).join(", ");
  return t(nodes.length === 1 ? "fleet.offline.summary" : "fleet.offline.summary.other", { n: nodes.length, list });
}

function patchFleetArea(area, view, members, retry, now) {
  const nodesReading = view.nodes;
  const nodes = val(nodesReading);
  const mode = nodes == null ? "failed" : nodes.length === 0 ? "empty" : "ok";
  if (area.dataset.mode !== mode) {
    area.dataset.mode = mode;
    if (mode === "failed") {
      area.replaceChildren(el("div", { class: "fleet-failed", role: "alert" }, el("span", {}, ""), el("button", { class: "btn", type: "button", on: { click: retry } }, t("common.retry"))));
    } else if (mode === "empty") {
      area.replaceChildren(el("p", { class: "muted" }, t("fleet.nodes.empty")));
    } else {
      area.replaceChildren(
        el("div", { class: "fleet-online" }),
        el("details", { class: "fleet-offline" }, el("summary", {}, el("span", { class: "fleet-offline-label" })), el("div", { class: "fleet-offline-body" })),
      );
    }
  }
  if (mode === "failed") {
    setText(area.querySelector(".fleet-failed span"), t("fleet.sectionFailed", { reason: humanToken("reason", nodesReading?.unavailable || "unavailable") }));
    return;
  }
  if (mode === "empty") return;

  const poolsOK = val(view.pools) != null;
  let note = area.querySelector(".fleet-pools-note");
  if (!poolsOK) {
    if (!note) {
      note = el("div", { class: "fleet-failed fleet-pools-note", role: "alert" }, el("span", {}, ""), el("button", { class: "btn", type: "button", on: { click: retry } }, t("common.retry")));
      area.prepend(note);
    }
    setText(note.querySelector("span"), t("fleet.pools.failed", { reason: humanToken("reason", view.pools?.unavailable || "unavailable") }));
  } else if (note) {
    note.remove();
  }

  const runsByNode = groupByNode(val(view.active_runs) || []);
  const poolsByNode = groupByNode((val(view.pools) || []).map((p) => ({ ...p, profile: view.pool_profiles?.[p.id] })));
  const supervisorsByNode = groupByNode(members.filter((m) => m.member?.id && m.hosted_l3?.runtime), (m) => m.hosted_l3.node_id);
  const online = nodes.filter((n) => n.healthy || n.supervisor_only);
  const offline = nodes.filter((n) => !n.healthy && !n.supervisor_only);
  // target_version is a plain string field (SPEC requirement 1, 3), not a Reading: L0 either
  // advertises one or leaves it empty, there is no separate staleness to report.
  const targetVersion = view.target_version || "";

  patchRows(area.querySelector(".fleet-online"), online, {
    key: (n) => n.id,
    create: nodeBlock,
    update: (blk, n) => nodeUpdate(blk, { node: n, online: true, runs: runsByNode.get(n.id) || [], pools: poolsByNode.get(n.id) || [], supervisors: supervisorsByNode.get(n.id), targetVersion }),
  });

  const details = area.querySelector(".fleet-offline");
  details.hidden = offline.length === 0;
  if (offline.length) {
    const label = details.querySelector(".fleet-offline-label");
    setText(label, offlineSummaryText(offline, now));
    label.title = offline.map((n) => String(n.id ?? "")).join(", ");
    patchRows(details.querySelector(".fleet-offline-body"), offline, {
      key: (n) => n.id,
      create: nodeBlock,
      update: (blk, n) => nodeUpdate(blk, { node: n, online: false, runs: runsByNode.get(n.id) || [], pools: poolsByNode.get(n.id) || [], targetVersion }),
    });
  }
}

// --- repositories: one line unless a binding is suspended --------------------------------------------

function section(name, title) {
  return el("section", { class: "fleet-section", dataset: { section: name } }, el("h2", { class: "section-title" }, t(title)), el("div", { class: "fleet-body" }));
}

const repoRow = () => el("div", { class: "fleet-row fleet-repo" },
  el("span", { class: "fleet-repo-name mono" }),
  el("span", { class: "muted" }, t("fleet.repos.scanned")),
  el("span", { class: "fleet-repo-scan muted" }),
  el("span", { class: "fleet-repo-suspended" }));
function repoUpdate(row, r) {
  const [name, , scan, suspended] = row.children;
  setText(name, r.name || nodeDisplayID(r.repo_id));
  setRel(scan, r.last_success, "no_successful_scan");
  const n = (r.suspended_bindings || []).length;
  setText(suspended, n > 0 ? t(n === 1 ? "fleet.repos.suspended" : "fleet.repos.suspended.other", { n }) : "");
}

function patchRepositories(sec, reading, retry) {
  const body = sec.querySelector(".fleet-body");
  const rows = val(reading);
  const mode = rows == null ? "failed" : rows.length === 0 ? "empty" : "list";
  if (body.dataset.mode !== mode) {
    body.dataset.mode = mode;
    if (mode === "failed") body.replaceChildren(el("div", { class: "fleet-failed", role: "alert" }, el("span", {}, ""), el("button", { class: "btn", type: "button", on: { click: retry } }, t("common.retry"))));
    else if (mode === "empty") body.replaceChildren(el("p", { class: "muted" }, t("fleet.repos.empty")));
    else body.replaceChildren();
  }
  if (mode === "failed") {
    setText(body.querySelector(".fleet-failed span"), t("fleet.sectionFailed", { reason: humanToken("reason", reading?.unavailable || "unavailable") }));
    return;
  }
  if (mode === "empty") return;
  patchRows(body, rows, { key: (r) => r.repo_id, create: repoRow, update: repoUpdate });
}

// --- L3 presence: supervision lives in Fleet, not Activity (SPEC §7.6, §7.8, K7) ----------------------
//
// One compact row per member: handle, the presence said once -- active, idle, or not connected, the
// three states basis/stale honesty can report on l3_last_seen.unavailable/.stale -- and, only while
// the member is not connected or idle, the newest item routed to that L3 ("last item for
// L3"). An active member already has a live L3, so that line would read as contradicting "active"
// rather than explaining it, and is left off. Never a duplicated title and badge saying the same
// thing twice, never an explanatory subtitle. A member with no L3 ever seen
// and no node carries nothing worth a row of its own; every such member collapses into one muted line.
function l3PresenceText(seen, now) {
  if (!seen?.value || seen.unavailable) return t("fleet.l3.notConnected");
  // "active" carries agoText's full phrase ("3h ago", "just now") -- fleet.l3.active never
  // appends its own "ago", so a member seen inside the last second reads "active just now",
  // not "active just now ago". "idle" states a bare duration instead (idle *for* this long).
  if (seen.stale) return t("fleet.l3.idle", { time: durationText(seen.value, now) });
  return t("fleet.l3.active", { time: agoText(seen.value, now) });
}

// l3ShowsLastItem: the last-item line only helps when the presence word itself is "not connected"
// or "idle" -- never alongside "active".
function l3ShowsLastItem(seen) {
  const notConnected = !seen?.value || Boolean(seen?.unavailable);
  return notConnected || Boolean(seen?.stale);
}

function hostedL3Text(hosted, now) {
  if (!hosted?.started_at || hosted.started_at.startsWith("0001-")) return "";
  const time = durationText(hosted.started_at, now);
  const n = hosted.restarts || 0;
  return t(n === 1 ? "fleet.l3.hosted" : "fleet.l3.hosted.other", { time, n });
}

const l3Row = () => el("div", { class: "fleet-row fleet-l3" },
  el("span", { class: "fleet-l3-handle mono" }),
  el("span", { class: "fleet-l3-presence" }),
  el("span", { class: "fleet-l3-wake muted tabular" }),
  el("span", { class: "fleet-l3-hosted muted tabular" }));
function l3RowUpdate(row, m, now, nodesByID) {
  const [handle, presence, wake, hosted] = row.children;
  setText(handle, m.member?.id || "");
  const host = nodesByID.get(m.hosted_l3?.node_id);
  const online = host && (host.healthy || host.supervisor_only);
  const seen = host && !online ? null : m.l3_last_seen;
  setText(presence, l3PresenceText(seen, now));
  const lastItem = l3ShowsLastItem(seen) && m.last_activity_at;
  setText(wake, lastItem ? t("fleet.l3.lastItem", { time: agoText(m.last_activity_at, now) }) : "");
  setText(hosted, online ? hostedL3Text(m.hosted_l3, now) : "");
}

// l3Rows splits members into individual rows and a collapsed "No L3: ..." group (members never
// seen that also run no node, so an individual row would say nothing worth a line).
function l3Rows(members, now, nodesByID) {
  const solo = [];
  const collapsedIDs = [];
  for (const m of members || []) {
    const never = !m.l3_last_seen?.value || Boolean(m.l3_last_seen?.unavailable);
    if (never && !(m.online_nodes > 0)) collapsedIDs.push(m.member?.id || "");
    else solo.push(m);
  }
  const rows = solo.map((m) => {
    const row = l3Row();
    l3RowUpdate(row, m, now, nodesByID);
    return row;
  });
  if (collapsedIDs.length) rows.push(el("div", { class: "fleet-row fleet-l3 muted" }, t("fleet.l3.collapsed", { list: collapsedIDs.join(", ") })));
  return rows;
}

function patchCost(node, team) {
  const reading = team?.cost_per_confirmed_item;
  const v = val(reading);
  const mode = v == null ? "unavailable" : "value";
  const reason = reading?.unavailable || (team ? "" : t("fleet.costFetchFailed"));
  const key = JSON.stringify([mode, v, reason, reading?.basis, reading?.note, team?.cost_window_days, team?.cost_window_all_history]);
  if (node.dataset.cacheKey === key) return;
  node.dataset.mode = mode;
  node.dataset.cacheKey = key;
  if (v == null) {
    node.replaceChildren(t("fleet.costLabel"), " ", renderUnavailable(reason));
  } else {
    const msg = team.cost_window_all_history ? "fleet.costPerConfirmedAllHistory" : "fleet.costPerConfirmed";
    node.replaceChildren(el("span", {}, t(msg, { days: team.cost_window_days, amount: fmtUSD(v) })),
      ...(reading.basis === "estimated" ? [" ", renderBasisPill(reading.basis, reading.note)] : []),
      ...(reading.note ? [" ", el("span", { class: "muted small" }, humanToken("reason", reading.note))] : []));
  }
}

// Read both views concurrently so the first Fleet render includes the Team cost reading.
function readFleet() {
  const fleet = cached("fleet", () => getNow());
  const team = cached("team", getTeam);
  return {
    stale: fleet.stale && team.stale ? [fleet.stale, team.stale] : null,
    fresh: Promise.all([fleet.fresh, team.fresh.catch(() => team.stale)]),
  };
}

// --- the sentence -----------------------------------------------------------------------------------

// A clause is "<text> <number> <text>" with the number in its own node so it can tick. n == null prints the template only.
function clauseText(template) {
  return t(template, { n: NUL }).split(NUL);
}
function setClause(span, template, n, format = String) {
  const [pre, post = ""] = clauseText(template);
  if (!span.firstChild) span.append(document.createTextNode(""), el("span", { class: "num tabular" }), document.createTextNode(""));
  const [a, num, b] = span.childNodes;
  a.data = pre;
  b.data = post;
  num.hidden = n == null;
  if (n != null) tick(num, n, { format });
}

// The quota clause when no pool contributed a reading: name the kernel's own reason plainly (e.g. "no
// pool is currently usable" for no_closed_pools) rather than a fixed, misleading "no pools reported"
// that would print even when pools exist but are all paused.
function quotaClause(view, now) {
  const pools = val(view.pools) || [];
  const unknown = pools.filter((p) => val(p.remaining_fraction) == null).length;
  if (unknown > 0) return [unknown === 1 ? "fleet.quotaUnknown" : "fleet.quotaUnknown.other", unknown];
  const quota = view.quota || {};
  const tightest = val(quota);
  if (tightest == null) return ["fleet.quotaUnavailable", null, { reason: humanToken("reason", quota.unavailable || "no_pools_reported") }];
  // A stale aggregate must show its age, not a bare current-looking percent.
  if (quota.stale && quota.freshness) return ["fleet.quotaTightestStale", null, { pct: fmtPct(tightest, 0), age: agoText(quota.freshness, now) }];
  return ["fleet.quotaTightest", null, { pct: fmtPct(tightest, 0) }];
}

function sentence(view, now) {
  const nodes = val(view.nodes);
  const online = nodes ? nodes.filter((n) => n.healthy || n.supervisor_only).length : null;
  const runs = val(view.active_runs)?.length ?? null;
  return [
    online == null ? ["fleet.nodesUnavailable", null] : [online === 1 ? "fleet.nodesOnline" : "fleet.nodesOnline.other", online],
    runs === 0 ? ["fleet.nothingRunning", null] : runs == null ? ["fleet.running", null] : ["fleet.running", runs],
    quotaClause(view, now),
  ];
}

function patchSentence(p, view) {
  const clauses = sentence(view, p.closest("[data-view]")?._now?.());
  while (p.children.length < clauses.length) p.append(p.children.length ? ", " : "", el("span", { class: "fleet-clause" }));
  clauses.forEach(([key, n, params], i) => {
    const span = p.children[i];
    if (params) {
      span.replaceChildren(t(key, params));
      span._ticking = false;
    } else {
      if (span._ticking === false) span.replaceChildren();
      span._ticking = true;
      setClause(span, key, n);
    }
  });
}

// --- the budget line: "No spending cap" when uncapped, or nothing when capped ------------------------
//
// The capped reading (budget_remaining_usd) is "remaining of a reference cap that never gates
// execution" (cost never gates, SPEC; the team/local cap is observe-only): printing a dollar
// figure derived from it, labelled as spend, would still misrepresent that reference value. The
// genuine measured cost figure (cost_per_confirmed_dossier, patchCost above) comes from the Team
// view payload this page already fetches for L3 presence -- Fleet never requests the Efficiency
// view itself (SPEC §5.2 item 6): a page whose own job is infrastructure, not cost accounting,
// never makes that request on its own account. Capped gates whether this line exists at all; when
// it is capped and this view carries no honest spend figure of its own, the line is omitted
// entirely (K7: never a label with no value).
function patchBudget(node, view) {
  const capped = Boolean(view.budget_capped);
  const mode = capped ? "empty" : "nocap";
  if (node.dataset.mode === mode) return;
  node.dataset.mode = mode;
  node.replaceChildren(capped ? "" : el("span", {}, t("fleet.budget.noCap")));
}

// --- page -------------------------------------------------------------------------------------------

function patch(root, [view, team]) {
  const q = (name) => root.querySelector(`[data-section="${name}"]`);
  const wallTime = Date.now();
  const now = parseDate(view.as_of) || getSnapshotTime() || new Date(wallTime);
  const skew = now.getTime() - wallTime;
  root._now = () => getSnapshotTime() ? now : new Date(Date.now() + skew);
  patchSentence(root.querySelector(".fleet-sentence"), view);
  patchBudget(root.querySelector(".fleet-budget"), view);
  const retry = () => refresh(root);
  patchFleetArea(q("nodes"), view, team?.members || [], retry, now);
  patchCost(root.querySelector(".fleet-cost"), team);
  if (team) {
    const nodesByID = new Map((val(view.nodes) || []).map((n) => [n.id, n]));
    q("l3").querySelector(".fleet-body").replaceChildren(...l3Rows(team.members, now, nodesByID));
  }
  patchRepositories(q("repositories"), view.repositories, retry);
  patchTimes(root, now);
}

function build(root) {
  root.classList.add("fleet");
  root.replaceChildren(
    el("p", { class: "fleet-sentence", "aria-live": "polite" }),
    el("p", { class: "fleet-budget" }),
    el("p", { class: "fleet-cost muted small" }),
    el("div", { class: "fleet-area", dataset: { section: "nodes" } }),
    section("l3", "fleet.l3.title"),
    section("repositories", "fleet.repos.title"),
  );
}

function patchTimes(root, now) {
  root.querySelectorAll("[data-rel]").forEach((n) => setText(n, agoText(n.dataset.rel, now)));
  root.querySelectorAll(".fleet-pool").forEach((row) => row._tickRetry?.(now));
}

// One 1s timer advances every relative time in place; it stops when the page leaves the document.
function startClock(root) {
  const id = setInterval(() => {
    if (!root.isConnected) return clearInterval(id);
    if (root._now) patchTimes(root, root._now());
  }, 1000);
}

// refresh fetches (and caches) the view and patches the shown page; the same path serves SSE updates, Retry and pull-to-refresh.
async function refresh(root) {
  root.dataset.updating = "true";
  try {
    patch(root, await readFleet().fresh);
    root.querySelector(".fleet-error")?.remove();
  } finally {
    delete root.dataset.updating;
  }
}

export async function render(root, ctx = {}) {
  build(root);
  const { stale, fresh } = readFleet();
  if (!getSnapshotTime()) startClock(root);
  pullToRefresh(root, () => refresh(root));
  const fail = (err) => {
    root.querySelector(".fleet-error")?.remove();
    root.prepend(el("div", { class: "fleet-error fleet-failed", role: "alert" }, el("span", {}, t("fleet.failed", { reason: err?.message || "unavailable" })), el("button", { class: "btn", type: "button", on: { click: () => refresh(root).catch(fail) } }, t("common.retry"))));
  };
  if (stale) {
    patch(root, stale);
    root.dataset.updating = "true";
    fresh.then((view) => patch(root, view), fail).finally(() => delete root.dataset.updating);
    return;
  }
  const sk = skeleton("table");
  sk.dataset.skeleton = "table";
  try {
    const view = await whenSlow(fresh, () => (root.prepend(sk), () => sk.remove()));
    patch(root, view);
  } catch (err) {
    fail(err);
  }
}

export async function update(root) {
  await refresh(root);
}
