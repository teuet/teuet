import { el, renderHandle } from "./components.js";
import { t } from "./i18n.js";
import { frame, reveal, beginUpdate, inView } from "./motion.js";
import { durationText } from "./time.js";
import { boardPlanState, krChip, lastSeg, moreButton, patchMore, patchPlanMeter, planMeter, phrase, signed, stageName, stateMark, stateWord, workerLabel, workerTitle } from "./tree.js";

const states = ["running", "person", "blocked", "queued", "landed"];
const active = states.slice(0, 3);
const cellOrder = ["landed", ...states.slice(0, 4)];
const phone = window.matchMedia("(max-width: 640px)");
const present = (counts) => active.some((s) => counts?.[s] > 0);
const linkTo = (goal) => "#/work/" + encodeURIComponent(goal.handle || goal.id);
const unknown = () => t("work.plan.unknown");

function counter(state, n, revealKey = "") {
  const num = n != null
    ? el("b", { class: "mono", dataset: revealKey ? { countUp: "true", revealKey } : {} }, n)
    : null;
  return el("span", { class: "map-count", dataset: { state }, title: stateWord(state) }, stateMark(state),
    num, el("span", { class: "map-word" }, stateWord(state)));
}

function counts(data, keys, prefix = "") {
  return keys.filter((s) => data?.[s] > 0).map((s) => counter(s, data[s], prefix ? `${prefix}:${s}` : ""));
}

const SVG_NS = "http://www.w3.org/2000/svg";
function svgEl(tag, attrs = {}, ...children) {
  const node = document.createElementNS(SVG_NS, tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (v != null && v !== false) node.setAttribute(k, String(v));
  }
  for (const child of children) if (child) node.append(child);
  return node;
}

// The plan's unit can differ from the number of items. Its scale comes from
// the goal's readings, independently of the cell bar underneath it.
function pace(plan, expected, bar, finished = false, overlayOnly = false) {
  const reached = plan?.reached?.value;
  const target = plan?.target?.value;
  const today = expected ? plan?.expected?.value : null;
  const timeShare = plan?.time_share?.value;
  const behind = today != null && plan.behind === true;
  const known = today != null && plan.difference != null;
  const text = known ? signed(plan.difference) : finished || timeShare != null ? "" : unknown();
  const label = known
    ? [t("planning.expected", { value: today }), t("planning.difference", { difference: text }), behind && t("work.plan.behind")]
    : [timeShare != null ? t("work.plan.timePassed", { percent: Math.round(timeShare * 100) }) : finished ? "" : unknown()];
  const node = text ? el("span", { class: "map-pace mono", dataset: { behind }, title: label.filter(Boolean).join(" · ") }, text) : null;
  if (!overlayOnly || today != null || timeShare != null) {
    const meter = planMeter();
    patchPlanMeter(meter, { reached: reached ?? 0, target: target ?? 0, expectedVal: today, behind, timeShare });
    if (reached == null) meter.firstChild.hidden = true;
    bar.append(meter);
  }
  return node;
}

function gauge(view, lane) {
  const goal = lane?.objective;
  let hasCount, reached, target, expectedVal, difference, behind, timeShare, finished;
  if (goal) {
    const plan = goal.plan;
    const fallback = lane.outcome && { reached: { value: lane.outcome.achieved }, target: { value: lane.outcome.krs } };
    const dialPlan = plan?.reached?.value != null && plan?.target?.value != null
      ? plan
      : fallback ? { ...plan, ...fallback } : plan;
    reached = dialPlan?.reached?.value;
    target = dialPlan?.target?.value;
    hasCount = reached != null && target != null;
    expectedVal = goal.expected ? dialPlan?.expected?.value ?? null : null;
    difference = expectedVal != null ? dialPlan?.difference ?? null : null;
    behind = expectedVal != null && dialPlan?.behind === true;
    timeShare = dialPlan?.time_share?.value ?? null;
    finished = Boolean(goal.closed || lane.status === "done" || lane.status === "archived");
  } else {
    const state = boardPlanState(view);
    ({ hasCount, reached, target, expectedVal, difference, behind, timeShare } = state);
    finished = state.openLanes.length === 0;
  }
  const scopeKey = goal ? goal.id : "all";
  const bar = el("span", { class: "map-dial" });
  const meter = planMeter();
  patchPlanMeter(meter, { reached: reached ?? 0, target: target ?? 0, expectedVal, behind, timeShare });
  if (reached == null) meter.firstChild.hidden = true;
  const known = expectedVal != null && difference != null;
  const text = known ? signed(difference) : finished || hasCount ? "" : unknown();
  const label = known
    ? [t("planning.expected", { value: expectedVal }), t("planning.difference", { difference: text }), behind && t("work.plan.behind")]
    : [timeShare != null ? t("work.plan.timePassed", { percent: Math.round(timeShare * 100) }) : finished || hasCount ? "" : unknown()];
  const diff = text ? el("span", { class: "map-pace mono", dataset: { behind }, title: label.filter(Boolean).join(" · ") }, text) : null;
  const tick = meter.querySelector(".plan-meter-tick");
  const reachPct = parseFloat(meter.firstChild.style.width) || 0;
  const tickPct = tick.hidden ? 0 : (parseFloat(tick.style.left) || 0);
  const arcPath = "M8 44 A38 38 0 0 1 84 44";
  const arc = svgEl("path", {
    class: "map-dial-arc", d: arcPath, pathLength: 100,
    "stroke-dasharray": "100", "stroke-dashoffset": (100 - reachPct).toFixed(2),
    "data-behind": String(behind), "data-reveal-key": `dial:${scopeKey}`,
  });
  const svg = svgEl("svg", { class: "map-dial-svg", viewBox: "0 0 92 52", "aria-hidden": "true" },
    svgEl("path", { class: "map-dial-track", d: arcPath }),
    behind && tickPct > reachPct ? svgEl("path", { class: "map-dial-deficit", d: arcPath, pathLength: 100, "stroke-dasharray": `${tickPct.toFixed(2)} 100` }) : null,
    reachPct > 0 ? arc : null,
    !tick.hidden ? svgEl("line", { class: "map-dial-tick", x1: 46, y1: 1, x2: 46, y2: 11, transform: `rotate(${(tickPct * 1.8 - 90).toFixed(1)} 46 44)` }) : null,
  );
  const figure = hasCount ? reached + "/" + target : unknown();
  bar.append(svg, el("b", { class: "mono", dataset: { countUp: "true", revealKey: `dial-fig:${scopeKey}` } }, figure));
  const coverage = !goal && view.expected_objectives > 0 && t("work.map.coverage", { n: view.expected_objectives });
  return el("div", { class: "map-gauge", title: diff?.title || label.filter(Boolean).join(" · ") }, bar,
    el("span", {}, t("work.plan.title"), diff ? " " : "", diff, coverage ? el("small", {}, coverage) : null));
}

function statusLinks(view) {
  const lines = (view.status || []).filter((l) => !l.dossier_id || l.why === "ask" || l.why === "finding" || l.why === "alert");
  const links = [];
  for (const group of ["needs_you", "supervisor", "quota"]) {
    const n = lines.filter((l) => l.group === group).length;
    if (n) links.push(el("a", { href: group === "quota" ? "#/fleet" : "#/activity/decisions", dataset: { group } },
      t("work.map." + group, { n })));
  }
  return links;
}

function summary(view, lane, last) {
  const data = lane || view;
  const behind = view.furthest_behind && view.lanes?.find((l) => l.objective.id === view.furthest_behind);
  const plan = lane ? null : boardPlanState(view);
  const reached = lane ? lane.outcome?.achieved : plan.reached;
  const target = lane ? lane.outcome?.krs : plan.target;
  const figure = reached != null && target != null ? reached + "/" + target : unknown();
  const scopeKey = lane ? lane.objective.id : "all";
  return [
    el("span", { class: "map-total" }, el("b", { class: "mono", dataset: { countUp: "true", revealKey: `map-total:${scopeKey}` } }, figure), t("work.krsUnit"), stateMark("landed"), stateWord("landed")),
    ...counts(data.counts, states.slice(0, 4), `map-sum:${scopeKey}`),
    !lane && behind ? el("span", { class: "map-behind" }, t("work.map.behind", { handle: behind.objective.handle })) : null,
    ...statusLinks(view),
    present(data.counts) ? null : el("span", { class: "map-last" }, t("work.map.idle"), last ? " · " + last : ""),
  ];
}

// Only a small bar has one DOM cell per item. In a large bar the five
// segments share the available space by count, with room for every live state.
function cells(kr) {
  const bar = el("span", { class: "map-cells", "aria-hidden": "true" });
  const data = kr.counts;
  if (!data || !kr.tree?.scope) return bar;
  const grouped = kr.tree.scope > 40;
  bar.classList.toggle("grouped", grouped);
  let runIndex = 0;
  for (const state of cellOrder) {
    const n = data[state];
    if (!n) continue;
    if (grouped) {
      const segment = el("i", { dataset: { state }, style: { flexGrow: n }, title: n + " " + stateWord(state) });
      if (state === "running") segment.style.setProperty("--i", String(runIndex++));
      bar.append(segment);
    } else {
      for (let i = 0; i < n; i++) {
        const segment = el("i", { dataset: { state }, style: { flexGrow: 1 }, title: n + " " + stateWord(state) });
        if (state === "running") segment.style.setProperty("--i", String(runIndex++));
        bar.append(segment);
      }
    }
  }
  return bar;
}

function worker(c, multiNode) {
  return workerLabel(c.worker, multiNode) || t("work.map.worker");
}

function runStage(c) {
  const s = c.headline?.stage;
  return s ? stageName(s) : "";
}

function runTime(c, asOf) {
  if (c.running_since?.value) return durationText(c.running_since.value, asOf);
  if (c.running_since?.unavailable) return t("time.unknown");
  const ts = c.headline?.since || c.changed_at;
  return ts ? durationText(ts, asOf) : t("time.unknown");
}

function itemLink(c, latest, asOf, me, multiNode) {
  const state = c.display_state;
  const name = t("work.map.item", { handle: c.handle, title: c.title, state: stateWord(state).toLowerCase() });
  const running = state === "running";
  const stage = running ? runStage(c) : "";
  const who = running ? worker(c, multiNode) : "";
  const fullWho = running ? workerTitle(c.worker, multiNode) || who : "";
  const dur = running ? runTime(c, asOf) : "";
  const title = [name, phrase(c, me), fullWho, dur].filter(Boolean).join(" · ");
  const aria = [name, phrase(c, me), who, dur].filter(Boolean).join(" · ");
  return el("a", { class: "map-item", href: linkTo(c), title, "aria-label": aria,
    dataset: { item: c.dossier_id, latest: latest || null } },
    el("b", { class: "mono" }, c.label),
    stage && el("span", { class: "map-item-stage" }, stage),
    who && el("span", { class: "map-item-worker" }, who),
    dur && el("span", { class: "map-item-time mono" }, dur));
}

function items(kr, asOf, me, multiNode) {
  const rows = (kr.rows || []).filter((c) => active.includes(c.display_state)).sort((a, b) => a.display_rank - b.display_rank);
  const groups = [];
  for (const state of active) {
    if (!kr.counts[state]) continue;
    const group = rows.filter((c) => c.display_state === state);
    groups.push(el("div", { class: "map-items", dataset: { state } }, counter(state, kr.counts[state]),
      ...group.map((c) => itemLink(c, c.dossier_id === kr.latest_running, asOf, me, multiNode))));
  }
  if (kr.counts.running) {
    const c = rows.find((r) => r.dossier_id === kr.latest_running) || rows.find((r) => r.display_state === "running");
    const stage = c ? runStage(c) : "";
    const who = c ? worker(c, multiNode) : "";
    const fullWho = c ? workerTitle(c.worker, multiNode) || who : "";
    const dur = c ? runTime(c, asOf) : "";
    groups.push(el("div", { class: "map-recent", title: c ? [c.label, c.title, stage || phrase(c, me), fullWho, dur].filter(Boolean).join(" · ") : "" }, c ? [
      stateMark("running"),
      el("b", { class: "mono" }, c.label),
      el("span", { class: "map-recent-title", title: c.title }, c.title),
      el("span", { class: "map-recent-meta" }, [stage || phrase(c, me), who].filter(Boolean).join(" · ")),
      el("b", { class: "mono map-recent-time" }, dur),
    ] : t("work.map.latest")));
  }
  return groups;
}

function renderWarning(w) {
  if (w.kind === "waits") {
    return el("span", { class: "map-warning", dataset: { kind: "waits", fromKr: w.fromKR, toKr: w.toKR } },
      "⚠ ", w.text, el("span", { class: "map-dep-fallback" }, " · ", w.fallback));
  }
  return el("span", { class: "map-warning", dataset: { kind: "holds" } }, "⚠ ", w.text);
}

function result(kr, asOf, me, warnings, low, multiNode, liveIndex = 0, unfiled = false) {
  const k = kr.progress.key_result;
  const isUnfiled = unfiled || k.id === "unfiled-kr";
  const large = !low && present(kr.counts);
  const live = kr.counts?.running > 0;
  const achieved = kr.state === "achieved";
  const empty = kr.tree && kr.tree.scope === 0;
  const count = empty ? t("work.map.noItems") : kr.tree ? kr.tree.landed + "/" + kr.tree.scope : unknown();
  const handle = isUnfiled ? t("work.unfiled") : lastSeg(k.handle) || t("work.unfiled");
  const titleText = isUnfiled ? "" : k.title;
  const name = empty
    ? t("work.map.resultEmpty", { handle: k.handle || handle, title: titleText })
    : t("work.map.result", { handle: k.handle || handle, title: titleText, count });
  const bar = cells(kr);
  const diff = isUnfiled ? null : pace(k.plan, k.expected, bar, achieved, true);
  const notes = warnings.get(k.id) || [];
  const totals = states.filter((s) => kr.counts?.[s] > 0).map((s) => kr.counts[s] + " " + stateWord(s));
  const noteLabels = notes.map((w) => (w.fallback ? w.text + " " + w.fallback : w.text));
  const label = [name, achieved && t("work.achieved"), ...totals, diff?.title, ...noteLabels].filter(Boolean).join(" ");
  const countNode = !large && achieved
    ? stateMark("landed")
    : empty
      ? el("span", { class: "map-empty" }, count)
      : el("b", { class: "mono" }, count);
  const heading = el("a", { class: "map-result", href: linkTo(k), title: label, "aria-label": label, dataset: { kr: k.id, title: titleText || handle } },
    el("span", { class: "map-title" }, isUnfiled ? null : renderHandle(handle),
      large && titleText ? el("strong", { title: titleText }, titleText) : null,
      large ? diff : null,
      countNode),
    !empty ? bar : null,
    ...notes.map(renderWarning));
  const block = el("li", { class: "map-block", dataset: { large, live, empty: empty && !achieved } },
    live ? el("i", { class: "map-sweep", "aria-hidden": "true" }) : null,
    heading, large ? items(kr, asOf, me, multiNode) : null);
  if (live) block.style.setProperty("--d", String(liveIndex));
  return block;
}

function objective(lane) {
  const o = lane.objective;
  if (o.id === "unfiled-objective") {
    const label = t("work.unfiled");
    const tally = counts(lane.counts, active);
    const name = [label, ...tally.map((n) => n.textContent)].filter(Boolean).join(" ");
    return el("button", { class: "map-objective", type: "button", title: name, "aria-label": name, dataset: { title: label } },
      el("span", { class: "map-title" }, el("strong", { title: label }, label)),
      tally.length ? el("span", { class: "map-tally" }, ...tally) : null);
  }
  const handle = o.handle || t("work.unfiled");
  const count = lane.outcome ? lane.outcome.achieved + "/" + lane.outcome.krs : unknown();
  const meter = el("span", { class: "map-meter" });
  const fallback = !o.plan && lane.outcome ? { reached: { value: lane.outcome.achieved }, target: { value: lane.outcome.krs } } : o.plan;
  const finished = Boolean(o.closed || lane.status === "done" || lane.status === "archived");
  const diff = pace(fallback, o.expected, meter, finished);
  meter.querySelector(".plan-meter-fill")?.setAttribute("data-reveal-key", `map-meter:${o.id}`);
  const title = t("work.map.goal", { handle, title: o.title, count });
  const tally = counts(lane.counts, active);
  const name = [title, diff?.title, ...tally.map((n) => n.textContent)].filter(Boolean).join(" ");
  return el("button", { class: "map-objective", type: "button", title: name, "aria-label": name, dataset: { title: o.title } },
    el("span", { class: "map-title" }, renderHandle(handle), el("strong", { title: o.title }, o.title), diff),
    meter, el("span", { class: "map-tally" }, el("b", { class: "mono", dataset: { countUp: "true", revealKey: `map-tally:${o.id}` } }, count), t("work.krsUnit"),
      ...tally));
}

function resultLine(kr) {
  const k = kr.progress.key_result;
  const count = kr.tree ? kr.tree.landed + "/" + kr.tree.scope : unknown();
  return el("a", { class: "map-line", href: linkTo(k), dataset: { kr: k.id } },
    renderHandle(k.handle || t("work.unfiled")), el("span", { class: "map-line-title" }, k.title),
    krChip(kr), el("b", { class: "mono" }, count));
}

function resultList(heading, id, krs, old, schedule) {
  const panel = el("div", { class: "map-lines", id: "map-lines-" + id, hidden: true });
  const open = old?.querySelector(".map-objective").matches('[aria-expanded="true"]') ?? false;
  const all = old?.querySelector(".kr-more")?.matches('[aria-expanded="true"]') ?? false;
  heading.setAttribute("aria-controls", panel.id);
  heading.setAttribute("aria-expanded", String(open));
  const build = () => {
    panel.append(...krs.slice(0, 8).map(resultLine));
    const rest = krs.slice(8);
    if (!rest.length) return;
    const extra = el("div", { hidden: true });
    const toggle = (show, onEnd, animated = true) => {
      patchMore(more, rest.length, show);
      if (show && !extra.childElementCount) extra.append(...rest.map(resultLine));
      reveal(extra, show, {
        animated,
        onEnd: () => {
          if (extra.hidden) extra.replaceChildren();
          onEnd?.();
          if (animated) schedule();
        },
      });
    };
    const more = moreButton(extra, toggle);
    panel.append(extra, more);
    toggle(all, null, false);
  };
  if (open || all) {
    build();
    panel.hidden = !open;
  }
  heading.onclick = () => {
    const show = heading.getAttribute("aria-expanded") !== "true";
    if (show && !panel.childElementCount) build();
    heading.setAttribute("aria-expanded", String(show));
    reveal(panel, show, { onEnd: schedule });
  };
  return panel;
}

function dependencies(view, cells) {
  const warnings = new Map();
  const edges = [];
  const warn = (id, entry) => {
    if (!warnings.has(id)) warnings.set(id, []);
    warnings.get(id).push(entry);
  };
  for (const hold of [...(view.holds || [])].sort((a, b) => b.count - a.count)) {
    const from = cells.get(hold.from.dossier_id)?.handle || hold.from.dossier_id;
    const count = hold.count || hold.to?.length || 0;
    if (!count) continue;
    const held = [t("work.map.holdsCount", { from, n: count })];
    const byKR = new Map();
    for (const target of hold.to || []) {
      if (target.kr_id === hold.from.kr_id) {
        held.push(cells.get(target.dossier_id)?.handle || target.dossier_id);
        continue;
      }
      byKR.set(target.kr_id, (byKR.get(target.kr_id) || 0) + 1);
    }
    warn(hold.from.kr_id, { kind: "holds", text: held.join(" · ") });
    for (const [toKR, n] of byKR) {
      warn(toKR, {
        kind: "waits",
        fromKR: hold.from.kr_id,
        toKR,
        text: t("work.map.blockedCount", { n }),
        fallback: t("work.map.waitsOn", { from }),
      });
      edges.push([hold.from.kr_id, toKR]);
    }
  }
  return { warnings, edges };
}

export function createMap(jump, onDraw) {
  const scope = el("select", { class: "map-scope", "aria-label": t("work.rail.label") });
  const all = el("button", { class: "scope-btn", type: "button" }, t("work.map.all"));
  const line = el("div", { class: "map-summary" });
  const top = el("div", { class: "map-top" }, line, el("div", { class: "map-choice" }, all, scope));
  const list = el("ul", { class: "map-list", role: "list" });
  const legend = el("div", { class: "map-legend" }, ...states.map((s) => counter(s)),
    el("span", { class: "map-key" }, t("work.map.tick")), t("work.map.cell"));
  const root = el("section", { class: "goal-map", "aria-label": t("work.map.label") }, top, list, legend);
  let view, last, edges, pending;
  const blocks = new Map();
  const draw = () => {
    pending = false;
    if (!root.isConnected) return;
    const box = root.getBoundingClientRect();
    const visible = (x, y) => x >= 0 && y >= 0 && x <= innerWidth && y <= innerHeight;
    const connected = new Set();
    const existing = new Map();
    for (const n of root.querySelectorAll(".map-arrow")) {
      existing.set(n.dataset.from + "/" + n.dataset.to, n);
    }
    const toAdd = [];
    let count = 0;
    for (const [from, to] of edges || []) {
      if (phone.matches || count === 6) break;
      const pair = from + "/" + to;
      if (connected.has(pair)) continue;
      const a = blocks.get(from)?.getBoundingClientRect();
      const b = blocks.get(to)?.getBoundingClientRect();
      if (!a?.width || !b?.width || from === to) continue;
      const x = a.left + a.width / 2, y = a.top + a.height / 2;
      const dx = b.left + b.width / 2 - x, dy = b.top + b.height / 2 - y;
      const distance = Math.hypot(dx, dy);
      if (distance < 4) continue;
      const inset = (r) => distance / 2 / Math.max(Math.abs(dx) / r.width, Math.abs(dy) / r.height);
      const start = inset(a);
      const end = distance - inset(b);
      const ux = dx / distance, uy = dy / distance;
      if (!visible(x + start * ux, y + start * uy) ||
          !visible(x + end * ux, y + end * uy)) continue;
      connected.add(pair);
      const len = Math.max(8, end - start);
      const x1 = x - box.left + start * ux, y1 = y - box.top + start * uy;
      const w = Math.ceil(len);
      const left = `${x1.toFixed(1)}px`;
      const top = `${(y1 - 6).toFixed(1)}px`;
      const width = `${w}px`;
      const transform = `rotate(${Math.atan2(dy, dx).toFixed(4)}rad)`;
      const place = `${left}|${top}|${width}|${transform}`;
      const e = String(count++);
      const prev = existing.get(pair);
      if (prev && prev.dataset.place === place) {
        existing.delete(pair);
        if (prev.style.getPropertyValue("--e") !== e) prev.style.setProperty("--e", e);
        continue;
      }
      const arrow = el("span", {
        class: "map-arrow", "aria-hidden": "true", dataset: { from, to, place },
        style: { left, top, width, transform },
      },
        el("i", { class: "map-arrow-base" }),
        el("span", { class: "map-arrow-track" },
          el("i", { class: "map-arrow-dash" }),
          el("i", { class: "map-arrow-spark" }),
        ),
        el("i", { class: "map-arrow-origin" }),
        el("i", { class: "map-arrow-head" }),
      );
      arrow.style.setProperty("--e", e);
      arrow.style.setProperty("--len", `${w + 16}px`);
      toAdd.push(arrow);
    }
    for (const n of existing.values()) n.remove();
    if (toAdd.length) root.append(...toAdd);
    let fallbackChanged = false;
    for (const fb of root.querySelectorAll('.map-warning[data-kind="waits"] .map-dep-fallback')) {
      const w = fb.parentElement;
      const hide = connected.has(w.dataset.fromKr + "/" + w.dataset.toKr);
      if (fb.hidden !== hide) {
        fb.hidden = hide;
        fallbackChanged = true;
      }
    }
    onDraw?.();
    if (fallbackChanged) schedule();
  };
  const schedule = () => {
    if (!pending && (edges?.length || root.querySelector(".map-arrow"))) pending = frame(draw);
  };
  const filter = (animated = false) => {
    const lane = view.lanes?.find((l) => l.objective.id === scope.value);
    all.setAttribute("aria-pressed", String(!lane));
    const wells = [...list.children];
    const visible = animated ? new Set(wells.filter((n) => !n.hidden && inView(n))) : null;
    const fx = animated ? beginUpdate(list, true) : null;
    for (const node of wells) {
      const show = !lane || node.dataset.objective === scope.value;
      reveal(node, show, { animated: animated && (show || visible.has(node)), fx, onEnd: animated ? schedule : null });
    }
    const lineActive = line.contains(document.activeElement) ? document.activeElement : null;
    const lineGroup = lineActive?.dataset.group || "";
    const lineHref = lineActive?.getAttribute("href") || "";
    line.replaceChildren(...summary(view, lane, last).filter(Boolean));
    if (lineGroup || lineHref) {
      const sel = lineGroup ? `a[data-group="${CSS.escape(lineGroup)}"]` : `a[href="${CSS.escape(lineHref)}"]`;
      line.querySelector(sel)?.focus({ preventScroll: true });
    }
    top.querySelector(".map-gauge")?.remove();
    top.append(gauge(view, lane));
    if (!animated && root.isConnected) draw();
    else {
      onDraw?.();
      schedule();
    }
  };
  all.onclick = () => { scope.value = ""; filter(true); };
  scope.onchange = () => filter(true);
  list.onclick = (e) => {
    const a = e.target.closest("a");
    if (!a || e.ctrlKey || e.metaKey || e.shiftKey || e.altKey) return;
    e.preventDefault();
    jump(a.dataset);
  };
  let holdTimer = null;
  let held = null;
  const clearHold = () => {
    clearTimeout(holdTimer);
    holdTimer = null;
    if (held) { delete held.dataset.tip; held = null; }
  };
  list.addEventListener("pointerdown", (e) => {
    if (e.pointerType !== "touch") return;
    const target = e.target.closest(".map-objective, .map-result");
    if (!target?.dataset.title) return;
    clearHold();
    holdTimer = setTimeout(() => { held = target; target.dataset.tip = "open"; }, 400);
  });
  list.addEventListener("pointerup", clearHold);
  list.addEventListener("pointercancel", clearHold);
  const observer = new ResizeObserver(schedule);
  observer.observe(root);
  document.fonts?.addEventListener?.("loadingdone", schedule);
  window.addEventListener("scroll", schedule, { passive: true });
  window.addEventListener("resize", schedule);
  list.addEventListener("scroll", schedule, true);
  root.dispose = () => {
    clearHold();
    observer.disconnect();
    document.fonts?.removeEventListener?.("loadingdone", schedule);
    window.removeEventListener("scroll", schedule);
    window.removeEventListener("resize", schedule);
  };
  root.update = (board, lanes, cells, me, confirmed) => {
    view = board;
    last = confirmed;
    const deps = dependencies(view, cells);
    blocks.clear();
    edges = deps.edges;
    const activeNodes = new Set();
    for (const c of cells.values()) {
      if (c.display_state === "running" && c.worker?.node_id) activeNodes.add(c.worker.node_id);
    }
    const multiNode = activeNodes.size > 1;
    let liveIndex = 0;
    const selected = scope.value;
    const goals = view.lanes || [];
    scope.replaceChildren(el("option", { value: "" }, t("work.rail.objectives")),
      ...goals.map(({ objective: o }) => el("option", { value: o.id }, t("work.map.one", { handle: o.handle }))));
    scope.value = goals.some((l) => l.objective.id === selected) ? selected : "";
    scope.disabled = !goals.length;
    const focused = list.contains(document.activeElement) ? document.activeElement : null;
    const focus = focused?.closest(".map-well").dataset.objective;
    const connected = new Set([...root.querySelectorAll(".map-arrow")].map((n) => n.dataset.from + "/" + n.dataset.to));
    const previous = new Map([...list.children].map((n) => [n.dataset.objective, n]));
    list.replaceChildren(...lanes.map((lane) => {
      const id = lane.objective.id;
      const old = previous.get(id);
      const low = !present(lane.counts);
      const finished = (lane.objective.closed || lane.status === "done") && low && !lane.counts?.queued;
      const krs = lane.key_results || [];
      const largeKRs = low ? [] : krs.filter((kr) => present(kr.counts));
      const smallKRs = low ? krs : krs.filter((kr) => !present(kr.counts));
      const unfiled = id === "unfiled-objective";
      const ordered = [];
      const mkBlock = (kr) => {
        ordered.push(kr);
        const block = result(kr, view.as_of, me, deps.warnings, low, multiNode, kr.counts?.running > 0 ? liveIndex++ : 0, unfiled);
        blocks.set(kr.progress.key_result.id, block);
        return block;
      };
      const results = largeKRs.map(mkBlock);
      if (low) results.push(...smallKRs.map(mkBlock));
      else if (smallKRs.length) {
        const grid = el("ul", { class: "map-mini-grid", role: "list" }, smallKRs.map(mkBlock));
        results.push(el("li", { class: "map-minis" }, grid));
      }
      const heading = objective(lane);
      const row = el("div", { class: "map-row" }, heading, el("ul", { class: "map-results", role: "list" }, results));
      return el("li", { class: "map-well", dataset: { objective: id, finished, low } },
        row, resultList(heading, id, ordered, old, schedule));
    }));
    for (const fb of root.querySelectorAll('.map-warning[data-kind="waits"] .map-dep-fallback')) {
      const w = fb.parentElement;
      fb.hidden = connected.has(w.dataset.fromKr + "/" + w.dataset.toKr);
    }
    filter();
    if (focus) {
      const well = list.querySelector(`[data-objective="${CSS.escape(focus)}"]`);
      const selector = focused.matches("a")
        ? `.${focused.className}[href="${CSS.escape(focused.getAttribute("href"))}"]`
        : "." + focused.className;
      well?.querySelector(selector)?.focus({ preventScroll: true });
    }
  };
  return root;
}
