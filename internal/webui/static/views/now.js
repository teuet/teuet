// The page of one question, where a pushed item leads. What waits for the reader stands on Activity > Decisions.
import { getAsk, getAttention } from "../lib/api.js";
import { el, askRoutingText, humanToken } from "../lib/components.js";
import { openAskSheet } from "../lib/action-sheet.js";
import { principalId } from "../lib/format.js";
import { t } from "../lib/i18n.js";

export async function render(root, ctx) {
  root.append(el("h1", {}, t("shell.view.now")));
  const status = key => root.append(el("p", { role: "status", dataset: { askStatus: "" } }, t(key)));
  let ask;
  try {
    ask = await getAsk(ctx.route.query.get("ask"));
  } catch (err) {
    if (err?.status !== 404) throw err;
    return status("inbox.missingAsk");
  }
  if (ask.addressee !== principalId(ctx.me)) return status("inbox.otherAsk");
  if (ask.state === "timed_out") {
    const view = await getAttention();
    if (![...(view.owner || []), ...(view.l3 || [])].some(line => line.ask?.id === ask.id)) return status("inbox.closedAsk");
  } else if (ask.state !== "open") {
    return status("inbox.closedAsk");
  }
  const routing = askRoutingText(ask);
  root.append(el("article", { id: "linked-ask", class: "queue-face", tabindex: "-1", dataset: { askTarget: "" },
    style: { overflowWrap: "anywhere" } },
    el("h2", {}, ask.question),
    routing ? el("p", { class: "muted small" }, routing) : null,
    ctx.isHuman ? el("div", { class: "queue-actions" }, (ask.options || []).map(option =>
      el("button", { type: "button", class: "btn btn-ghost", dataset: { option }, onclick: () => openAskSheet(ctx, ask, option) }, humanToken("ask.option", option)))) : null));
}
