// Fleet page (infrastructure only) plus the three state words the work outline shares.
// Domain tokens (runtimes, circuit states, ids) stay canonical English in both languages.

export const messages = {
  "inbox.withSupervisor": { en: "With the supervisor", zh: "主管处理中" },
  "inbox.supervisorSince": { en: "With the supervisor since {time}", zh: "自 {time} 起由主管处理" },
  "inbox.noSupervisor": { en: "No supervisor is assigned.", zh: "尚未指定主管。" },
  "inbox.supervisorAbsent": { en: "The supervisor is absent.", zh: "主管当前不在线。" },
  "inbox.supervisorExpired": { en: "The question has been open for four hours.", zh: "此提问已等待四小时。" },
  "inbox.title": { en: "Inbox", zh: "收件箱" },
  "inbox.empty": { en: "Inbox is clear.", zh: "收件箱暂无待处理事项。" },
  "inbox.relatedQuestions": { en: "Related questions", zh: "相关问题" },
  "inbox.count": { en: "{n} related notices", zh: "{n} 条相关通知" },
  "inbox.modelTier": { en: "No offered model meets the required tier ({n} affected)", zh: "没有可用模型达到所需等级（影响 {n} 个工作项）" },
  "inbox.conflict": { en: "Open steer conflict", zh: "待解决的指令冲突" },
  "inbox.dissent": { en: "Recorded dissent", zh: "已记录的异议" },
  "inbox.closedAsk": { en: "This question was already answered", zh: "此问题已回答" },
  "inbox.missingAsk": { en: "This question was not found", zh: "未找到此问题" },
  "inbox.otherAsk": { en: "This question is addressed to someone else", zh: "此问题由其他人处理" },
  "now.summary.running": { en: "in progress", zh: "进行中" },
  "now.summary.blocked": { en: "blocked", zh: "阻塞" },
  "now.summary.needs": { en: "to confirm", zh: "待确认" },
  "fleet.nodesOnline": { en: "{n} node online", zh: "{n} 个节点在线" },
  "fleet.nodesOnline.other": { en: "{n} nodes online", zh: "{n} 个节点在线" },
  "fleet.nodesUnavailable": { en: "node feed unavailable", zh: "节点数据源不可用" },
  "fleet.nothingRunning": { en: "nothing running", zh: "没有运行中的工作" },
  "fleet.running": { en: "{n} running", zh: "{n} 个运行中" },
  "fleet.quotaUnknown": { en: "quota unknown on {n} pool", zh: "{n} 个资源池配额未知" },
  "fleet.quotaUnknown.other": { en: "quota unknown on {n} pools", zh: "{n} 个资源池配额未知" },
  "fleet.quotaTightest": { en: "tightest quota {pct}", zh: "最紧张的配额 {pct}" },
  // A stale minimum states its own age instead of reading like a live number.
  "fleet.quotaTightestStale": { en: "tightest quota {pct} (as of {age})", zh: "最紧张的配额 {pct}（截至{age}）" },
  // The kernel's own reason, plain (e.g. "no pool is currently usable"), never a fixed "no pools
  // reported" string that would print even when pools exist but are all paused.
  "fleet.quotaUnits": { en: "{n} units remaining", zh: "剩余 {n} 单位" },
  "fleet.quotaActualAndReserve": { en: "{left}% left, {reserve}% reserved", zh: "剩余 {left}%，预留 {reserve}%" },
  "fleet.quotaReserve": { en: "{reserve}% reserved", zh: "预留 {reserve}%" },
  "fleet.quotaReservedCompletely": { en: "reserved completely", zh: "完全预留" },
  "fleet.quotaWindow": { en: "{window} window", zh: "{window} 窗口" },
  "fleet.quotaWindowMissing": { en: "window not reported", zh: "未上报配额窗口" },
  "fleet.quotaReset": { en: "resets {time}", zh: "{time} 重置" },
  "fleet.quotaResetMissing": { en: "reset time not reported", zh: "未上报重置时间" },
  "fleet.quotaUnavailable": { en: "{reason}", zh: "{reason}" },
  "fleet.budget.noCap": { en: "No spending cap", zh: "没有支出上限" },
  "fleet.failed": { en: "Fleet state could not be read: {reason}", zh: "无法读取集群状态：{reason}" },
  "fleet.run.noItem": { en: "Harness {role} run", zh: "系统 {role} 运行" },
  "fleet.sectionFailed": { en: "Could not be read: {reason}", zh: "无法读取：{reason}" },
  "fleet.nodes.empty": { en: "No registered nodes.", zh: "没有已注册的节点。" },
  "fleet.pools.failed": { en: "Pools could not be read: {reason}", zh: "无法读取资源池：{reason}" },
  "fleet.node.idle": { en: "idle", zh: "空闲" },
  "fleet.node.label": { en: "{owner} node", zh: "{owner} 的节点" },
  "fleet.offline.summary": { en: "{n} offline: {list}", zh: "{n} 个离线：{list}" },
  "fleet.offline.summary.other": { en: "{n} offline: {list}", zh: "{n} 个离线：{list}" },
  "fleet.offline.neverSeen": { en: "never seen", zh: "从未上线" },
  "fleet.profileSuccess": { en: "{rate} ok", zh: "{rate} 成功" },
  "fleet.profileMedian": { en: "{time} median", zh: "中位数 {time}" },
  "fleet.circuitOpen": { en: "circuit open", zh: "熔断已触发" },
  "fleet.circuitOpenRetry": { en: "circuit open, retry {time}", zh: "熔断已触发，{time}重试" },
  // retry_at already in the past: never "retry {time} ago" (reads as if the wait were still
  // ongoing) -- the wait is over, so this says the retry is due instead (L3 screenshot review).
  "fleet.circuitOpenRetryDue": { en: "circuit open, retry due", zh: "熔断已触发，已到重试时间" },
  // The confirmed-item cost figure Insights' own verdict strip reports, restored to Fleet's
  // headline from the Team view's own payload (never a second /views/efficiency request, SPEC
  // §5.2 item 6, L3 screenshot review).
  "fleet.costLabel": { en: "Cost / confirmed item:", zh: "每个已确认工作项的成本：" },
  "fleet.costFetchFailed": { en: "could not load cost data", zh: "无法加载成本数据" },
  "fleet.costPerConfirmed": { en: "Cost / confirmed item (last {days} days): {amount}", zh: "每个已确认工作项的成本（最近 {days} 天）：{amount}" },
  // Shown instead of the line above when the ledger's recorded history is shorter than the 28d
  // window the headline asks for: {days} is already that shorter effective window, and naming it
  // "all history" in visible text (never only a tooltip) says so without a reader having to guess
  // why a wider window shows the same number (SPEC §5.2 item 7).
  "fleet.costPerConfirmedAllHistory": { en: "Cost / confirmed item (last {days} days, all history): {amount}", zh: "每个已确认工作项的成本（最近 {days} 天，全部历史）：{amount}" },
  "fleet.repos.title": { en: "Repositories", zh: "仓库" },
  "fleet.repos.empty": { en: "No registered repositories.", zh: "没有已注册的仓库。" },
  "fleet.repos.scanned": { en: " · scanned", zh: " · 已扫描" },
  "fleet.repos.suspended": { en: "{n} suspended binding", zh: "{n} 个暂停的绑定" },
  "fleet.repos.suspended.other": { en: "{n} suspended bindings", zh: "{n} 个暂停的绑定" },
  // L3 presence (SPEC §7.6, §8.3, K7), one compact row per member: the three basis/stale states
  // (active/idle/not connected) said once each, never a duplicated title+badge. The newest inbox
  // item addressed to that L3 ("last item for L3") is separate information, shown only when known
  // and only while it still helps explain the presence word -- not connected or idle -- never
  // alongside "active", where it would read as contradicting it.
  "fleet.l3.title": { en: "L3", zh: "L3" },
  // {time} is lib/time.js's agoText: already the full phrase ("3h ago", "just now"), so the
  // template never appends its own "ago" -- that would read "active just now ago" for a member
  // seen inside the last second (SPEC L3 screenshot review).
  "fleet.l3.active": { en: "L3 active {time}", zh: "L3 {time}活跃" },
  "fleet.l3.idle": { en: "L3 idle {time}", zh: "L3 空闲 {time}" },
  "fleet.l3.notConnected": { en: "L3 not connected", zh: "L3 未连接" },
  "fleet.l3.lastItem": { en: "last item for L3 {time}", zh: "L3 最近一条事项 {time}" },
  // teuet-hosted L3 (SPEC hosted-L3 addendum, requirement 5): shown only while a hosting lease
  // is live for this member, alongside the ordinary presence row above.
  "fleet.l3.hosted": { en: "hosted on {node}, up {time}, {n} restart", zh: "由 {node} 托管，已运行 {time}，重启 {n} 次" },
  "fleet.l3.hosted.other": { en: "hosted on {node}, up {time}, {n} restarts", zh: "由 {node} 托管，已运行 {time}，重启 {n} 次" },
  // Members with no L3 ever seen and no nodes carry nothing to say individually; they collapse
  // into one muted line naming them, rather than a tall "L3 never seen" block each (L3 rev screenshot #1).
  // Named first, then the plain-language state -- never the "No L3 ever seen, no node run:" phrasing,
  // which reads as a log line rather than a sentence (L3 live review).
  "fleet.l3.collapsed": { en: "{list}: no L3 or node connected yet", zh: "{list}：尚未连接 L3 或节点" },
  // The node's self-reported build (nodeInstanceText): kept out of nodeInstanceText's raw string
  // build so it follows the active language instead of staying fixed English next to an
  // already-localized band. The matching process instance id is never printed in this visible
  // text -- it stays reachable only as the element's title tooltip (Fleet raw-id review).
  "fleet.node.build": { en: "build {id}", zh: "构建 {id}" },
  // A node's self-upgrade version against the fleet's advertised target (SPEC requirement 3):
  // plain when it matches, "update available" when it is a notify-policy node behind target,
  // "pinned" when its policy holds it at a version on purpose.
  "fleet.node.version": { en: "{ver}", zh: "{ver}" },
  "fleet.node.versionUpdateAvailable": { en: "{ver} (update available: {target})", zh: "{ver}（有更新：{target}）" },
  "fleet.node.versionPinned": { en: "{ver} (pinned)", zh: "{ver}（已锁定）" },
};
