// The Needs-you queue (en/zh).

export const messages = {
  "attention.title": { en: "Needs you", zh: "等你处理" },
  "attention.empty": { en: "Nothing needs you", zh: "没有需要你处理的事项" },
  "attention.emptyL3": { en: "Nothing needs you — L3 is handling {n} items", zh: "没有需要你处理的事项 — L3 正在处理 {n} 项" },
  "attention.running": { en: "{n} running", zh: "{n} 项运行中" },
  "attention.lastLanded": { en: "last landed {handle} {ago}", zh: "最近落地 {handle}（{ago}）" },
  // These attention.kind.* lines are owner-only: the Needs-you queue entry for a work item only the owner can settle.
  // "L3 is handling" lines on Activity > Decisions use the parallel activity.decisions.l3Kind.* keys in
  // lib/messages/activity.js instead, which never say "waiting for you" — that phrase belongs to the owner alone.
  "attention.kind.confirm": { en: "Delivered · waiting for your decision", zh: "已交付 · 等你决定" },
  "attention.kind.conflict": { en: "Held on you before delivery", zh: "交付前被搁置，等你处理" },
  "attention.kind.ask": { en: "Ask", zh: "询问" },
  "attention.kind.finding": { en: "Audit finding waiting for you", zh: "有审计发现等你处理" },
  "attention.open": { en: "Open", zh: "打开" },
  "attention.confirmApprove": { en: "Confirm approve", zh: "确认批准" },
  "attention.swipeApprove": { en: "Approve", zh: "批准" },
  "attention.swipeReject": { en: "Reject", zh: "驳回" },
  "attention.reason": { en: "Reason", zh: "理由" },
  "attention.send": { en: "Send", zh: "发送" },
};
