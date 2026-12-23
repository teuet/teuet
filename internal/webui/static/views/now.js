import { getAudit, getNow } from "../lib/api.js";
import { el, askRoutingText } from "../lib/components.js";
import { openAskSheet } from "../lib/action-sheet.js";
import { t } from "../lib/i18n.js";

const closeEvents = ["ask.answered", "ask.timed_out", "ask.withdrawn"];

export async function render(root, ctx) {
  const id = ctx.route.query.get("ask");
  root.append(el("h1", {}, id ? "Now" : t("inbox.title")));
  const { inbox, supervisor_asks: supervisorAsks = [] } = await getNow();
  const groups = (inbox?.value || []).flatMap(group => {
    // Without a cause key, each Ask is its own cause.
    if (group.root_cause_key || (group.asks?.length || 0) < 2) return [group];
    return [
      { ...group, asks: [] },
      ...group.asks.map(ask => ({ addressee: group.addressee, asks: [ask] })),
    ];
  });
  groups.push(...supervisorAsks.map(ask => ({ addressee: ask.addressee, asks: [ask] })));
  const target = groups.flatMap(group => group.asks || []).find(ask => ask.id === id);
  const addressee = ctx.me?.auth?.principal?.id;
  const status = key => root.append(el("p", { role: "status", dataset: { askStatus: "" } }, t(key)));

  if (id !== null && !target) {
    const rows = await getAudit({ kinds: closeEvents });
    const closed = rows.some(row => row.entity_kind === "ask" && row.entity_id === id);
    return status(closed ? "inbox.closedAsk" : "inbox.missingAsk");
  }
  if (target && target.addressee !== addressee) return status("inbox.otherAsk");

  const list = el("ul", { class: "queue-list" });
  const supervisor = el("ul", { class: "queue-list", dataset: { supervisorAsks: "" } });
  for (const group of groups) {
    if (group.addressee !== addressee) continue;
    const asks = group.asks || [];
    const ask = asks.includes(target) ? target : asks[0];
    const alerts = group.alerts || [];
    const findings = group.findings || [];
    const conflicts = group.conflicts || [];
    const openConflict = conflicts.some(conflict => !conflict.resolved_at);
    const count = asks.length + alerts.length + findings.length + conflicts.length;
    if (!count) continue;
    const alert = alerts[0];
    const alertTitle = /^ready_unrunnable:model_tier(?::|$)/.test(alert?.root_cause_key)
      ? t("inbox.modelTier", { n: alert.dossier_ids?.length || 0 })
      : alert?.message;
    const title = ask?.question || alertTitle || findings[0]?.recommended_action ||
      t(openConflict ? "inbox.conflict" : "inbox.dissent");
    const face = el("article", { class: "queue-face", style: { overflowWrap: "anywhere" },
      dataset: ask?.supervisor_since ? { supervisorAsk: "" } : { inboxEntry: group.root_cause_key || "" } },
      el("h2", { dataset: openConflict && title === t("inbox.conflict") ? { steerConflict: "" } : {} }, title));
    const routing = ask && askRoutingText(ask);
    if (routing) face.append(el("p", { class: "muted small" }, routing));
    if (openConflict && title !== t("inbox.conflict")) {
      face.append(el("span", { class: "pill pill-warn", dataset: { steerConflict: "" } }, t("inbox.conflict")));
    }
    if (count > 1) {
      face.append(el("p", { class: "muted small", dataset: { inboxCount: "" } }, t("inbox.count", { n: count })));
    }
    if (ask && ask === target) {
      face.id = "linked-ask";
      face.tabIndex = -1;
      face.dataset.askTarget = "";
      face.style.outline = "2px solid var(--focus)";
    }
    if (ask && ctx.isHuman) {
      const options = (ask.options || []).map(option => el("button", {
        type: "button",
        class: "btn btn-ghost",
        dataset: { option },
        onclick: () => openAskSheet(ctx, ask, option),
      }, option));
      face.append(el("div", { class: "queue-actions" }, options));
    }
    if (asks.length > 1) {
      face.append(el("details", {},
        el("summary", {}, t("inbox.relatedQuestions")),
        el("ul", {}, asks.filter(other => other !== ask).map(other =>
          el("li", {}, el("a", { class: "link", href: `#/now?ask=${encodeURIComponent(other.id)}` }, other.question))))));
    }
    const handles = group.dossier_handles || [];
    for (const handle of handles) {
      face.append(el("a", { class: "link", href: `#/work/${encodeURIComponent(handle)}` }, handle));
    }
    if (!ask && alerts.length && !handles.length) {
      face.append(el("a", { class: "link", href: "#/fleet" }, t("shell.view.fleet")));
    }
    (ask?.supervisor_since ? supervisor : list).append(el("li", {}, face));
  }
  root.append(list.children.length ? list : el("p", {}, t("inbox.empty")));
  if (supervisor.children.length) root.append(supervisor);
}
