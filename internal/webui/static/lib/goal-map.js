import { el, oneLine, renderHandle } from "./components.js";
import { t } from "./i18n.js";
import { frame } from "./motion.js";
import { agoText } from "./time.js";
import { lastSeg, patchPlanMeter, planMeter, phrase, signed, stateMark, stateWord } from "./tree.js";

const states = ["running", "person", "blocked", "queued", "landed"];
const active = states.slice(0, 3);
const cellOrder = ["landed", ...states.slice(0, 4)];
const phone = window.matchMedia("(max-width: 640px)");
const present = (counts) => active.some((s) => counts?.[s] > 0);
const linkTo = (goal) => "#/work/" + encodeURIComponent(goal.handle || goal.id);
const unknown = () => t("work.plan.unknown");

function counter(state, n) {
  return el("span", { class: "map-count", dataset: { state }, title: stateWord(state) }, stateMark(state),
    n != null && el("b", { class: "mono" }, n), el("span", { class: "map-word" }, stateWord(state)));
}

function counts(data, keys) {
  return keys.filter((s) => data?.[s] != null).map((s) => counter(s, data[s]));
}

// The plan's unit can differ from the number of items. Its scale comes from
// the goal's readings, independently of the cell bar underneath it.
function pace(plan, expected, bar) {
  const reached = plan?.reached?.value;
  const target = plan?.target?.value;
  const today = expected ? plan?.expected?.value : null;
  const timeShare = plan?.time_share?.value;
  const behind = today != null && plan.behind === true;
  const known = today != null && plan.difference != null;
  const text = known ? signed(plan.difference) : timeShare != null ? Math.round(timeShare * 100) + "%" : unknown();
  const label = known
    ? [t("planning.expected", { value: today }), t("planning.difference", { difference: text }), behind && t("work.plan.behind")]
    : [timeShare != null ? t("work.plan.timePassed", { percent: Math.round(timeShare * 100) }) : unknown()];
  const node = el("span", { class: "map-pace mono", dataset: { behind }, title: label.filter(Boolean).join(" · ") }, text);
  const meter = planMeter();
  patchPlanMeter(meter, { reached: reached ?? 0, target: target ?? 0, expectedVal: today, behind, timeShare });
  if (reached == null) meter.firstChild.hidden = true;
  bar.append(meter);
  return node;
}

function gauge(view, lane) {
  const goal = lane?.objective;
  const plan = goal ? goal.plan : view.plan;
  const bar = el("span", { class: "map-dial" });
  const diff = pace(plan, goal ? goal.expected : view.expected_objectives, bar);
  const meter = bar.firstChild;
  const tick = meter.querySelector(".plan-meter-tick");
  meter.style.setProperty("--reach", meter.firstChild.style.width);
  meter.style.setProperty("--tick", tick.hidden ? "0%" : tick.style.left);
  if (!tick.hidden) tick.style.transform = "rotate(" + (parseFloat(tick.style.left) * 1.8 - 90) + "deg)";
  const reached = plan?.reached?.value;
  const target = plan?.target?.value;
  const figure = reached != null && target != null ? reached + "/" + target : unknown();
  bar.append(el("b", { class: "mono" }, figure));
  const coverage = !goal && view.expected_objectives > 0 && t("work.map.coverage", { n: view.expected_objectives });
  return el("div", { class: "map-gauge", title: diff.title }, bar,
    el("span", {}, t("work.plan.title"), " ", diff, coverage ? el("small", {}, coverage) : null));
}

function statusLinks(view) {
  const lines = (view.status || []).filter((l) => !l.dossier_id || l.why === "ask" || l.why === "finding" || l.why === "alert");
  const links = [];
  for (const group of ["needs_you", "supervisor", "quota"]) {
    const n = lines.filter((l) => l.group === group).length;
    if (n) links.push(el("a", { href: group === "quota" ? "#/fleet" : "#/activity/decisions", dataset: { group } },
      t("work.map." + group, { n })));
  }
  // A goal with no work until a future date has its own destination.
  for (const line of lines) {
    if (line.group === "waiting" && line.handle) links.push(el("a", { href: linkTo(line) }, line.handle));
  }
  return links;
}

function summary(view, lane, last) {
  const data = lane || view;
  const behind = view.furthest_behind && view.lanes?.find((l) => l.objective.id === view.furthest_behind);
  const reached = lane ? lane.outcome?.achieved : view.overview?.all?.reached;
  const target = lane ? lane.outcome?.krs : view.overview?.all?.target;
  const figure = reached != null && target != null ? reached + "/" + target : unknown();
  return [
    el("span", { class: "map-total" }, el("b", { class: "mono" }, figure), t("work.krsUnit"), stateMark("landed"), stateWord("landed")),
    ...counts(data.counts, states.slice(0, 4)),
    !lane && behind ? el("span", { class: "map-behind" }, t("work.map.behind", { handle: behind.objective.handle })) : null,
    ...statusLinks(view),
    view.status?.some((l) => l.group !== "quota") ? null : el("span", { class: "map-last" }, last || t("work.map.idle")),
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
  for (const state of cellOrder) {
    const n = data[state];
    if (!n) continue;
    const segment = el("i", { dataset: { state }, style: { flexGrow: grouped ? n : 1 }, title: n + " " + stateWord(state) });
    if (grouped) bar.append(segment);
    else for (let i = 0; i < n; i++) bar.append(segment.cloneNode());
  }
  return bar;
}

function worker(c) {
  const w = c.worker;
  return [w?.runtime, w?.model, w?.node_id].filter(Boolean).join(" · ") || t("work.map.worker");
}

function itemLink(c, latest, me) {
  const state = c.display_state;
  const name = t("work.map.item", { handle: c.handle, title: c.title, state: stateWord(state).toLowerCase() });
  const who = state === "running" ? worker(c) : "";
  const title = [name, phrase(c, me), who].filter(Boolean).join(" ");
  return el("a", { class: "map-item", href: linkTo(c), title, "aria-label": title,
    dataset: { item: c.dossier_id, latest: latest || null } },
    el("b", { class: "mono" }, c.label), who && el("span", {}, who));
}

function items(kr, asOf, me) {
  const rows = (kr.rows || []).filter((c) => active.includes(c.display_state)).sort((a, b) => a.display_rank - b.display_rank);
  const groups = [];
  for (const state of active) {
    if (!kr.counts[state]) continue;
    const group = rows.filter((c) => c.display_state === state);
    groups.push(el("div", { class: "map-items", dataset: { state } }, counter(state, kr.counts[state]),
      ...group.map((c) => itemLink(c, c.dossier_id === kr.latest_running, me))));
  }
  if (kr.counts.running) {
    const c = rows.find((r) => r.dossier_id === kr.latest_running);
    groups.push(el("div", { class: "map-recent" }, c ? [
      stateMark("running"), el("span", { title: c.title }, c.label, " ", c.title, " · ", phrase(c, me)),
      el("b", { class: "mono" }, agoText(c.changed_at, asOf)),
    ] : t("work.map.latest")));
  }
  return groups;
}

function result(kr, asOf, me, warnings) {
  const k = kr.progress.key_result;
  const large = present(kr.counts);
  const count = kr.tree ? kr.tree.landed + "/" + kr.tree.scope : unknown();
  const handle = lastSeg(k.handle) || t("work.unfiled");
  const name = t("work.map.result", { handle: k.handle || handle, title: k.title, count });
  const bar = cells(kr);
  const diff = pace(k.plan, k.expected, bar);
  const notes = warnings.get(k.id) || [];
  const totals = states.filter((s) => kr.counts?.[s] > 0).map((s) => kr.counts[s] + " " + stateWord(s));
  const label = [name, ...totals, diff.title, ...notes].join(" ");
  const heading = el("a", { class: "map-result", href: linkTo(k), title: label, "aria-label": label, dataset: { kr: k.id } },
    el("span", { class: "map-title" }, renderHandle(handle),
      large ? el("strong", {}, k.title) : null,
      large ? diff : null,
      !large && kr.state === "achieved" ? stateMark("landed") : el("b", { class: "mono" }, count)),
    bar, ...notes.map((text) => el("span", { class: "map-warning" }, "⚠ ", text)));
  return el("li", { class: "map-block", dataset: { large, live: kr.counts?.running > 0 } },
    heading, large ? items(kr, asOf, me) : null);
}

function objective(lane) {
  const o = lane.objective;
  const handle = o.handle || t("work.unfiled");
  const count = lane.outcome ? lane.outcome.achieved + "/" + lane.outcome.krs : unknown();
  const meter = el("span", { class: "map-meter" });
  const diff = pace(o.plan, o.expected, meter);
  const title = t("work.map.goal", { handle, title: o.title, count });
  const tally = counts(lane.counts, active);
  const name = [title, diff.title, ...tally.map((n) => n.textContent)].join(" ");
  return el("summary", { title: name, "aria-label": name },
    el("span", { class: "map-title" }, renderHandle(handle), el("strong", {}, oneLine(o.title, 62)), diff),
    meter, el("span", { class: "map-tally" }, el("b", { class: "mono" }, count), t("work.krsUnit"),
      ...tally));
}

function dependencies(view, cells) {
  const warnings = new Map();
  const edges = [];
  const warn = (id, text) => {
    if (!warnings.has(id)) warnings.set(id, []);
    warnings.get(id).push(text);
  };
  for (const hold of [...(view.holds || [])].sort((a, b) => b.count - a.count)) {
    const from = cells.get(hold.from.dossier_id)?.handle || hold.from.dossier_id;
    for (const target of hold.to) {
      const to = cells.get(target.dossier_id)?.handle || target.dossier_id;
      warn(hold.from.kr_id, t("work.map.holds", { from, to }));
      warn(target.kr_id, t("work.map.waits", { from, to }));
      edges.push([hold.from.kr_id, target.kr_id]);
    }
  }
  return { warnings, edges };
}

export function createMap(jump) {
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
    const visible = (r) => r.top >= 0 && r.bottom <= innerHeight && r.width > 0 && r.left >= 0 && r.right <= innerWidth;
    const connected = new Set();
    const lines = [];
    for (const [from, to] of edges) {
      if (phone.matches || lines.length === 6) break;
      const pair = from + "/" + to;
      if (connected.has(pair)) continue;
      const a = blocks.get(from)?.getBoundingClientRect();
      const b = blocks.get(to)?.getBoundingClientRect();
      if (!a || !b || !visible(a) || !visible(b) || from === to) continue;
      connected.add(pair);
      const x = a.left + a.width / 2, y = a.top + a.height / 2;
      const dx = b.left + b.width / 2 - x, dy = b.top + b.height / 2 - y;
      const distance = Math.hypot(dx, dy);
      const inset = (r) => distance / 2 / Math.max(Math.abs(dx) / r.width, Math.abs(dy) / r.height);
      const start = inset(a);
      lines.push(el("i", { class: "map-arrow", "aria-hidden": "true", dataset: { from, to }, style: {
        left: x - box.left + start * dx / distance + "px",
        top: y - box.top + start * dy / distance + "px",
        width: distance - start - inset(b) + "px", transform: "rotate(" + Math.atan2(dy, dx) + "rad)",
      } }));
    }
    root.querySelectorAll(".map-arrow").forEach((n) => n.remove());
    root.append(...lines);
  };
  const schedule = () => {
    if (!pending && edges?.length) pending = frame(draw);
  };
  const filter = () => {
    const lane = view.lanes?.find((l) => l.objective.id === scope.value);
    all.setAttribute("aria-pressed", String(!lane));
    for (const node of list.children) node.hidden = !!lane && node.dataset.objective !== scope.value;
    line.replaceChildren(...summary(view, lane, last).filter(Boolean));
    top.querySelector(".map-gauge")?.remove();
    top.append(gauge(view, lane));
    schedule();
  };
  all.onclick = () => { scope.value = ""; filter(); };
  scope.onchange = filter;
  list.onclick = (e) => {
    const a = e.target.closest("a");
    if (!a || e.ctrlKey || e.metaKey || e.shiftKey || e.altKey) return;
    e.preventDefault();
    jump(a.dataset);
  };
  const observer = new ResizeObserver(schedule);
  const resize = () => {
    for (const node of list.children) node.firstChild.open = !phone.matches || node._busy;
    schedule();
  };
  phone.addEventListener("change", resize);
  observer.observe(root);
  window.addEventListener("scroll", schedule, { passive: true });
  window.addEventListener("resize", schedule);
  list.addEventListener("scroll", schedule, true);
  root.dispose = () => {
    observer.disconnect();
    phone.removeEventListener("change", resize);
    window.removeEventListener("scroll", schedule);
    window.removeEventListener("resize", schedule);
  };
  root.update = (board, lanes, cells, me, confirmed) => {
    const first = !view;
    view = board;
    last = confirmed;
    root.querySelectorAll(".map-arrow").forEach((n) => n.remove());
    const deps = dependencies(view, cells);
    blocks.clear();
    edges = deps.edges;
    const selected = scope.value;
    const goals = view.lanes || [];
    scope.replaceChildren(el("option", { value: "" }, t("work.rail.objectives")),
      ...goals.map(({ objective: o }) => el("option", { value: o.id }, t("work.map.one", { handle: o.handle }))));
    scope.value = goals.some((l) => l.objective.id === selected) ? selected : "";
    scope.disabled = !goals.length;
    const focus = list.contains(document.activeElement) && document.activeElement.closest("li.map-well")?.dataset.objective;
    const href = focus && document.activeElement.getAttribute("href");
    const previous = new Map([...list.children].map((n) => [n.dataset.objective, n]));
    list.replaceChildren(...lanes.map((lane) => {
      const id = lane.objective.id;
      const old = previous.get(id);
      const busy = present(lane.counts);
      const finished = (lane.objective.closed || lane.status === "done") && !busy && !lane.counts?.queued;
      const open = old && busy === old._busy ? old.firstChild.open : !phone.matches || busy;
      const results = (lane.key_results || []).map((kr) => {
        const block = result(kr, view.as_of, me, deps.warnings);
        blocks.set(kr.progress.key_result.id, block);
        return block;
      });
      const node = el("li", { class: "map-well", dataset: { objective: id, finished } },
        el("details", { open }, objective(lane), el("ul", { class: "map-results", role: "list" }, results)));
      node._busy = busy;
      return node;
    }));
    filter();
    if (first && phone.matches && !window.scrollY && location.hash === "#/work") {
      const live = list.querySelector('.map-block[data-large="true"]');
      if (live && live.getBoundingClientRect().top >= innerHeight) {
        live.closest(".map-well").scrollIntoView({ block: "center", behavior: "instant" });
      }
    }
    if (focus) {
      const target = href ? list.querySelector('a[href="' + CSS.escape(href) + '"]') : list.querySelector('[data-objective="' + CSS.escape(focus) + '"] summary');
      target?.focus({ preventScroll: true });
    }
  };
  return root;
}
