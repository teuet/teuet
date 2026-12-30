// Shared display strings used by lib/components.js and every view.

export const messages = {
  "common.unavailable": { en: "Unavailable", zh: "不可用" },
  "common.missingMeasurement": { en: "missing measurement", zh: "缺少测量值" },
  "common.dataUnavailable": { en: "data unavailable", zh: "数据不可用" },
  "common.countItems": { en: "{n} items", zh: "{n} 项" },
  "common.unavailableReason": { en: "unavailable", zh: "不可用" },
  "common.freshness": { en: "Freshness: {time}", zh: "新鲜度：{time}" },
  "common.freshnessStale": { en: "Freshness: {time} (stale)", zh: "新鲜度：{time}（已过期）" },
  "common.estimatedTitle": { en: "Estimated value", zh: "估算值" },
  "common.measuredTitle": { en: "Measured value", zh: "测量值" },
  "common.staleTitle": { en: "Measured, but older than its freshness bound", zh: "已测量，但超出新鲜度上限" },
  "common.estimatedShort": { en: "est.", zh: "估算" },
  "common.measuredShort": { en: "measured", zh: "已测量" },
  "common.staleShort": { en: "stale", zh: "过期" },
  "common.evidence": { en: "Evidence", zh: "证据" },
  "common.evidenceN": { en: "Evidence ({n})", zh: "证据（{n}）" },
  "common.evidenceTitle": { en: "Underlying Evidence", zh: "底层证据" },
  "common.evidenceOf": { en: "{title} — Evidence", zh: "{title} — 证据" },
  "common.close": { en: "Close", zh: "关闭" },
  "common.cancel": { en: "Cancel", zh: "取消" },
  "common.retry": { en: "Retry", zh: "重试" },
  "common.loading": { en: "Loading…", zh: "加载中…" },
  "common.awaitingHuman": { en: "awaiting human decision — routed to L3", zh: "等待人工决策 — 已转交 L3" },
  "common.signIn": { en: "Sign in", zh: "登录" },

  // principal.kind labels a Principal's kind (components.js `principal()`); shown wherever a
  // "created by" / "actor" field would otherwise print the ledger's own lowercase kind token
  // ("kernel", "human", ...) to the reader.
  "principal.kind.human": { en: "human", zh: "人类" },
  "principal.kind.l3": { en: "L3", zh: "L3 主管" },
  "principal.kind.run": { en: "run", zh: "运行" },
  "principal.kind.node": { en: "node", zh: "节点" },
  "principal.kind.kernel": { en: "kernel", zh: "内核" },
  "principal.kind.viewer": { en: "viewer", zh: "查看者" },

  "run.role.worker": { en: "worker", zh: "执行者" },
  "run.role.reviewer": { en: "reviewer", zh: "审阅者" },
  "run.role.verifier": { en: "verifier", zh: "验证者" },
  "run.role.coordinator": { en: "coordinator", zh: "协调者" },
  "run.role.auditor": { en: "auditor", zh: "审计者" },
  "run.role.proposer": { en: "proposer", zh: "提案者" },
  "run.role.merge": { en: "merge", zh: "合并" },
  "run.role.supervisor": { en: "supervisor", zh: "主管" },
  "run.working": { en: "working", zh: "工作" },
  "run.waiting": { en: "waiting", zh: "等待" },
  "tier.low": { en: "low", zh: "低" },
  "tier.mid": { en: "mid", zh: "中" },
  "tier.high": { en: "high", zh: "高" },
  "tier.strong": { en: "strong", zh: "强" },
  "common.scan": { en: "scan:{result}", zh: "扫描结果：{result}" },
  "common.revision": { en: "rev {rev}", zh: "版本 {rev}" },

  // time.* backs lib/time.js's locale-aware wrapper around format.js's fmtRelative: the same
  // English shape ("{n}h ago", "just now") so no caller's existing English text changes, but
  // every unit routes through t() so the active language renders it instead of leaving the
  // relative clock itself fixed in English (SPEC zh parity).
  "time.justNow": { en: "just now", zh: "刚刚" },
  "time.unknown": { en: "unknown", zh: "未知" },
  "time.ago.seconds": { en: "{n}s ago", zh: "{n} 秒前" },
  "time.ago.minutes": { en: "{n}m ago", zh: "{n} 分钟前" },
  "time.ago.hours": { en: "{n}h ago", zh: "{n} 小时前" },
  "time.ago.days": { en: "{n}d ago", zh: "{n} 天前" },
  "time.in.seconds": { en: "in {n}s", zh: "{n} 秒后" },
  "time.in.minutes": { en: "in {n}m", zh: "{n} 分钟后" },
  "time.in.hours": { en: "in {n}h", zh: "{n} 小时后" },
  "time.in.days": { en: "in {n}d", zh: "{n} 天后" },
  "time.unit.seconds": { en: "{n}s", zh: "{n} 秒" },
  "time.unit.minutes": { en: "{n}m", zh: "{n} 分钟" },
  "time.unit.hours": { en: "{n}h", zh: "{n} 小时" },
  "time.unit.days": { en: "{n}d", zh: "{n} 天" },
};
