// Now's linked Ask view uses the inbox projection for open questions and the
// ledger's close events for questions that have left the inbox.
import { getAudit, getNow } from "../lib/api.js";
import { el } from "../lib/components.js";
import { openAskSheet } from "../lib/action-sheet.js";

const closeEvents = ["ask.answered", "ask.timed_out", "ask.withdrawn"];

export async function render(root, ctx) {
  root.append(el("h1", {}, "Now"));
  const id = ctx.route.query.get("ask");
  const { inbox } = await getNow();
  const asks = (inbox?.value || []).flatMap(group => group.asks || []);
  const target = asks.find(ask => ask.id === id);
  const addressee = ctx.me?.auth?.principal?.id;
  const status = (message) => root.append(el("p", { role: "status", dataset: { askStatus: "" } }, message));

  if (!target) {
    const rows = await getAudit({ kinds: closeEvents });
    const closed = rows.some(row => row.entity_kind === "ask" && row.entity_id === id);
    return status(closed ? "This question was already answered" : "This question was not found");
  }
  if (target.addressee !== addressee) return status("This question is addressed to someone else");

  const list = el("ul", { class: "queue-list" });
  for (const ask of asks.filter(ask => ask.addressee === addressee)) {
    const face = el("article", { class: "queue-face" }, el("h2", {}, ask.question));
    if (ask === target) {
      face.id = "linked-ask";
      face.tabIndex = -1;
      face.dataset.askTarget = "";
      face.style.outline = "2px solid var(--focus)";
    }
    if (ctx.isHuman) {
      const options = (ask.options || []).map(option => el("button", {
        type: "button",
        class: "btn btn-ghost",
        dataset: { option },
        onclick: () => openAskSheet(ctx, ask, option),
      }, option));
      face.append(el("div", { class: "queue-actions" }, options));
    }
    list.append(el("li", {}, face));
  }
  root.append(list);
}
