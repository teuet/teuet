import { getTeam } from "./api.js";
import { copyBlock, copyButton, el } from "./components.js";
import { parseDate, principalId } from "./format.js";
import { registerMessages, t } from "./i18n.js";
import { stageName } from "./tree.js";

registerMessages({
  "start.name": { en: "supervisor", zh: "主管" },
  "start.today": { en: ", you joined this project today", zh: "，你今天加入了这个项目" },
  "start.yesterday": { en: ", you joined this project yesterday", zh: "，你昨天加入了这个项目" },
  "start.days": { en: ", you joined this project {n} days ago", zh: "，你{n}天前加入了这个项目" },
  "start.machine": { en: "Machine connected", zh: "机器已连接" },
  "start.machineOffline": { en: "Machine offline", zh: "机器离线" },
  "start.supervisor": { en: "Supervisor online", zh: "主管在线" },
  "start.supervisorOffline": { en: "Supervisor offline", zh: "主管离线" },
  "start.title.project": { en: "This page only shows progress. To get something done, tell your supervisor.", zh: "这一页只看进展。想做事，跟你的主管说。" },
  "start.title.connect": { en: "Connect your machine to get started.", zh: "先连上你的机器。" },
  "start.title.link": { en: "One more step. Connect your supervisor.", zh: "还差一步：连上你的主管。" },
  "start.title.empty": { en: "This space is empty. Tell your supervisor your first objective and it will appear here.", zh: "这里还是空的。说出第一个目标，它就会出现在这一页。" },
  "start.lead.project": {
    en: "Your | runs on your own machine as your AI assistant. Tell it what you want in everyday language. It breaks the work into items, arranges execution and follows through to completion. You can see progress here.",
    zh: "|是跑在你自己机器上的 AI 助手。你用平常的话告诉它想做什么，它来拆成工作项、安排执行、盯到完成，进展会出现在这一页。",
  },
  "start.lead.missing": {
    en: "Your | is an AI assistant on your own machine. Tell it what you want in everyday language. It arranges the work and tracks progress. This page only shows progress.",
    zh: "|是跑在你自己机器上的 AI 助手。在 teuet 里不靠点网页做事：你用平常的话告诉它想做什么，它来安排和盯进度，这一页只显示进展。",
  },
  "start.lead.empty": {
    en: "Tell your | (the AI assistant on your own machine) your objective in everyday language. It breaks the work into items, arranges execution and follows through to completion. This page only shows progress.",
    zh: "在 teuet 里不靠点网页做事。你用平常的话把目标告诉|（跑在你自己机器上的 AI 助手），它来拆成工作项、安排执行、盯到完成；这一页只显示进展。",
  },
  "start.ask": { en: "Unsure where to begin? Send this to your supervisor", zh: "不知道从哪开始？把这句话发给你的主管" },
  "start.sentence": { en: "Tell me how far this project is and who is working on what, then suggest one thing I could take on.", zh: "给我讲讲这个项目做到哪了、谁在做什么，再建议一件我能接手的事。" },
  "start.hint": { en: "Say it in your supervisor’s chat window.", zh: "在主管的对话窗口里直接说。" },
  "start.running": { en: "Who is doing what", zh: "谁在做什么" },
  "start.idle": { en: "Nobody on it yet", zh: "还没有人做" },
  "start.connect": { en: "Connect your machine", zh: "连上你的机器" },
  "start.link": { en: "Connect your supervisor", zh: "连上你的主管" },
  "start.retry": { en: "Run the join command again on your machine. It will pick up where you left off and tell you what is missing.", zh: "在你的机器上再运行一次加入命令。它会接着上次继续，并说明还缺什么。" },
  "start.then": { en: "Then say your first words to your supervisor", zh: "然后对主管说第一句话" },
  "start.first": { en: "Tell your supervisor your first objective", zh: "对主管说出第一个目标" },
  "start.example": { en: ", for example", zh: "，比如：" },
  "start.goal": { en: "I want the home page to open faster. Help me set an objective and measurable results, then get started.", zh: "我想让首页打开更快。帮我定成目标和可衡量的结果，然后开始做。" },
});

const styles = new Promise((resolve, reject) => {
  const url = new URL("../css/work-start.css", import.meta.url);
  url.search = new URL(import.meta.url).search;
  document.head.append(el("link", { rel: "stylesheet", href: url, onload: resolve, onerror: reject }));
});

// One team snapshot per reader, shared by cached and fresh boards.
let reader;

function emptySpace(view) {
  return !view.lanes?.length && !view.closed_objectives;
}

function eligible(view, ctx) {
  const days = reader.status?.days;
  return ctx.gettingStarted || emptySpace(view) || days === undefined || (days >= 0 && days < 14);
}

export function prepareStart(view, ctx, refresh) {
  const id = ctx.me?.auth?.owner || principalId(ctx.me);
  if (reader?.id !== id) reader = { id };
  if (!eligible(view, ctx)) return;
  const manual = ctx.gettingStarted && reader.menu !== ctx.gettingStarted;
  if (reader.pending && !manual) return reader.pending;
  if (!manual && reader.status !== undefined && !(refresh && reader.status?.missing)) return;

  const current = reader;
  current.menu = ctx.gettingStarted;
  const pending = readStatus(id).then((status) => {
    if (current.pending !== pending) return;
    current.status = status ?? current.status ?? null;
    current.pending = null;
  });
  current.pending = pending;
  return pending;
}

async function readStatus(id) {
  const signal = AbortSignal.timeout(2000);
  const expired = new Promise((_, reject) => signal.addEventListener("abort", reject, { once: true }));
  try {
    const data = Promise.all([getTeam({ member_id: id, all: true }, { signal }), styles]);
    const [team] = await Promise.race([data, expired]);
    const person = team.members?.find((p) => p.member.id === id);
    if (!person) return null;
    const machine = team.nodes?.some((node) => node.owner === id);
    const supervisor = !!person.l3_last_seen?.value;
    const joined = parseDate(person.member.joined_at);
    const asOf = parseDate(team.as_of);
    const days = joined && asOf ? Math.floor((asOf - joined) / 86400000) : NaN;
    return { name: person.member.id, days, machine, supervisor, missing: !machine || !supervisor,
      online: person.online_nodes > 0, present: !person.l3_last_seen?.stale };
  } catch {
    return null;
  }
}

function list(label, rows) {
  if (!rows.length) return null;
  return el("div", {}, el("h3", {}, t(label)), el("ul", { class: "start-list" },
    ...rows.map(({ name, handle, title, stage }) => el("li", {},
      el("span", { class: "mono" }, name),
      el("span", {}, el("a", { href: `#/work/${encodeURIComponent(handle)}` }, title),
        stage && el("small", {}, " ", stageName(stage)))))));
}

function project(view) {
  const running = [];
  for (const p of view.people || []) {
    for (const it of p.running || []) {
      if (running.length < 3) running.push({ ...it, name: p.member });
    }
  }
  const idle = [];
  for (const lane of view.lanes || []) {
    if (lane.objective.closed) continue;
    for (const kr of lane.key_results || []) {
      if (idle.length === 3 || kr.state !== "no_work" || kr.rows?.length) continue;
      const k = kr.progress.key_result;
      idle.push({ handle: k.handle, name: k.handle, title: k.title });
    }
  }
  return { running, idle };
}

function quote(text) {
  return el("p", { class: "start-quote" }, el("span", {}, text), copyButton(text));
}

function prompt(empty) {
  return el("div", { class: empty ? "" : "start-say" },
    empty ? [el("b", {}, t("start.first")), t("start.example")] : el("p", { class: "start-label" }, t("start.ask")),
    quote(t(empty ? "start.goal" : "start.sentence")),
    el("p", { class: "start-hint" }, t("start.hint")));
}

function steps({ machine, supervisor }, empty) {
  const now = !machine ? 0 : !supervisor ? 1 : 2;
  const step = (index, content) => el("li", { dataset: { step: index < now ? "done" : index === now ? "now" : "next" } },
    el("i", { "aria-hidden": "true" }), el("div", {}, content));
  const join = [el("p", {}, t("start.retry")), copyBlock("teuet join")];
  const last = now === 2 ? prompt(true) : [
    el("b", {}, t(empty ? "start.first" : "start.then")),
    el("p", { class: "start-quote" }, t(empty ? "start.goal" : "start.sentence")),
  ];
  return el("ol", { class: "start-steps" },
    step(0, [el("b", {}, t(machine ? "start.machine" : "start.connect")), now === 0 && join]),
    step(1, [el("b", {}, t(supervisor ? "start.supervisor" : "start.link")), now === 1 && join]),
    step(2, last));
}

function eyebrow({ name, days, machine, supervisor, missing, online, present }, empty) {
  const status = (online, label) => {
    if (online && (empty || missing)) return null;
    return el("span", { class: online ? "start-ok" : "start-off needs-connection" },
      online ? `✓ ${t(label)}` : t(`${label}Offline`));
  };
  const node = machine && status(online, "start.machine");
  const l3 = supervisor && status(present, "start.supervisor");
  if (empty && !node && !l3) return null;
  const joined = days === 0 ? t("start.today") : days === 1 ? t("start.yesterday") : days > 1 ? t("start.days", { n: days }) : "";
  return el("div", { class: "start-eyebrow" },
    !empty && el("span", {}, el("b", {}, name), joined),
    el("span", { class: "start-gap" }), node, l3);
}

export function startCard(view, ctx, previous) {
  const state = reader?.status;
  if (!state || !eligible(view, ctx)) return null;
  const empty = emptySpace(view);
  const { running, idle } = empty ? { running: [], idle: [] } : project(view);
  const key = JSON.stringify([state, empty, running, idle]);
  if (previous?.guideKey === key) return previous;
  const variant = empty ? "empty" : !state.machine ? "connect" : !state.supervisor ? "link" : "project";
  const [before, after] = t(`start.lead.${empty ? "empty" : state.missing ? "missing" : "project"}`).split("|");
  const guide = el("section", { class: "start", dataset: { section: "start" }, "aria-label": t("shell.start") },
    eyebrow(state, empty),
    el("div", { class: "start-main" },
      el("h2", { class: "start-title" }, t(`start.title.${variant}`)),
      el("p", { class: "start-lead" }, before, el("b", {}, t("start.name")), after),
      empty || state.missing ? steps(state, empty) : prompt(false)),
    !empty && (running.length || idle.length) && el("aside", { class: "start-side" },
      list("start.running", running), list("start.idle", idle)));
  guide.guideKey = key;
  return guide;
}
