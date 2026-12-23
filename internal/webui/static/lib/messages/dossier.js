// Dossier view: intent history, attempts, run timeline, CAS artifacts, verdicts, governance.
// Domain tokens (states, severities, waiting_on, codes, SPEC refs) stay canonical English and are never routed through t().

export const messages = {
  "dossier.durationRunning": { en: "running", zh: "运行中" },
  "dossier.runTokensUnavailable": { en: "run tokens unavailable", zh: "运行 token 数不可用" },
  "dossier.runCostUnavailable": { en: "run cost unavailable", zh: "运行成本不可用" },
  "dossier.runTierUnavailable": { en: "tier unavailable (unlisted model)", zh: "等级不可用（未列出模型）" },
  "dossier.runCostUnlisted": { en: "cost unavailable (unlisted model)", zh: "成本不可用（未列出模型）" },
  "dossier.probeResults": { en: "Probe Results", zh: "探针结果" },
  "dossier.denied": { en: "Denied verdict {id}.", zh: "已拒绝裁决 {id}。" },
  "dossier.deniedAt": { en: "denied {when}", zh: "已拒绝 {when}" },
  "dossier.scenario": { en: "Scenario: {text}", zh: "场景：{text}" },
  "dossier.by": { en: "By: {who}", zh: "提交者：{who}" },
};
