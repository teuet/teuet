package webui_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

func TestChineseLedgerLabels(t *testing.T) {
	p := openDetailPage(t, newDetailFixture(), "#/work", 900)
	p.Eval(t, fmt.Sprintf(`(async () => {
		const {setLang} = await import("/lib/i18n.js?v=%[1]s");
		const {humanToken} = await import("/lib/components.js?v=%[1]s");
		const {agoText} = await import("/lib/time.js?v=%[1]s");
		setLang("zh");
		window.label = humanToken;
		window.relative = agoText;
	})()`, webui.AssetsVersion()))
	p.eq("past", `relative(120000, 300000)`, "3 分钟前")
	p.eq("future", `relative(600000, 300000)`, "5 分钟后")
	roles := append(domain.MemoryRoles(), domain.RunMerge, domain.ReaderSupervisor)
	results := []string{
		string(domain.RunSucceeded), string(domain.RunFailed), string(domain.RunCancelled), string(domain.RunLeaseLost), string(domain.RunOutcomeUnknown),
		string(domain.VerificationPass), string(domain.VerificationFail), string(domain.VerificationInconclusive),
		string(domain.ScanClean), string(domain.ScanRedacted), string(domain.ScanBlocked),
		string(domain.DecisionApprove), string(domain.DecisionReject), string(domain.DecisionModify),
		string(domain.WakeReviewBlock),
	}
	for _, class := range domain.FailureClasses() {
		results = append(results, string(class))
	}
	for prefix, values := range map[string]any{
		"run.role":       roles,
		"principal.kind": []domain.PrincipalKind{domain.PrincipalHuman, domain.PrincipalL3, domain.PrincipalRun, domain.PrincipalNode, domain.PrincipalKernel, domain.PrincipalViewer},
		"status":         results,
	} {
		keys, err := json.Marshal(values)
		if err != nil {
			t.Fatal(err)
		}
		if missing := p.EvalString(t, fmt.Sprintf(`%s.filter(key => !/\p{Script=Han}/u.test(label(%q, key))).join(", ")`, keys, prefix)); missing != "" {
			t.Errorf("%s missing Chinese for %s", prefix, missing)
		}
	}
	for reason, want := range map[string]string{
		"no confirmed dossiers in the window":                               "此时段没有已确认的事项",
		"no price declared (3), unsettled run (1)":                          "未声明价格（3），运行未结算（1）",
		"3 finished rounds, 5 needed":                                       "已完成 3 轮，需要 5 轮",
		"7 finished rounds, 12 needed":                                      "已完成 7 轮，需要 12 轮",
		"missing model (1), no price declared (25), unsettled run (4)":      "缺少模型（1），未声明价格（25），运行未结算（4）",
		"worker runs only":                                                  "仅限执行者的运行",
		"awaiting comparison slot":                                          "等待对比名额",
		"awaiting human approval":                                           "等待人工批准",
		"Waiting for the router seed.":                                      "等待路由器初始化。",
		"Waiting for recurring evidence and an eligible mid-tier proposer.": "等待重复出现的证据和符合条件的中级提案者。",
		"Learning in shadow until 2026-12-15 09:00 UTC. L0 then publishes the accumulated learning automatically.": "影子学习持续到 2026-12-15 09:00 UTC。届时 L0 自动发布学习成果。",
		"Recording only; using static order. Switch on with `teuet autonomy set --learned-routing on`.":            "仅记录数据，按固定顺序路由。运行 `teuet autonomy set --learned-routing on` 即可启用学习式路由。",
		"example_name — Awaiting approval.":     "example_name — 等待批准。",
		"unknown_reason (2), unsettled run (1)": "unknown_reason (2), unsettled run (1)",
	} {
		p.eq(reason, fmt.Sprintf(`label("reason", %q)`, reason), want)
	}
	p.open("O4.KR2.W12", "verify")
	p.eq("artifact", `document.querySelector('[data-artifact="art-6"] .ip-artifact-label').textContent`, "提交 · 42 B · art-6")
	p.eq("scan", `document.querySelector('[data-artifact="art-6"] .pill').textContent`, "未发现敏感信息")
}

func TestChineseInsights(t *testing.T) {
	mock := newGovMockState()
	eff := liveShapedEfficiency(mock.efficiency)
	eff.ModelUse = []domain.ModelUseRow{
		{Role: domain.RunWorker, Runtime: "local_runtime", Model: "example_model"},
		{Role: domain.RunReviewer, FirstPassRate: domain.Unavailable[float64]("worker runs only", eff.AsOf)},
	}
	eff.DossierCosts = []domain.DossierCostRow{{Handle: "O1.KR1.W1", Title: "Example_title", State: domain.DossierConfirmed}}
	eff.TokenWaste = []domain.TokenWasteShare{{Owner: "alice", Unavailable: "3 finished rounds, 5 needed"}}
	mock.evolution.TrackStatus = map[domain.GenomeTrack]string{
		domain.TrackRouterState: "Waiting for the router seed.",
		domain.TrackPolicyPack:  "Example_title — Awaiting approval.",
	}
	mock.evolution.TopBlockers = []domain.BlockerTally{{Reason: "awaiting comparison slot", Count: 2}}
	inner := insightsServer(t, func(int) domain.EfficiencyView { return eff })
	mux := http.NewServeMux()
	mux.Handle("/", inner.Config.Handler)
	mux.HandleFunc("/api/v1/views/evolution", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, mock.evolution)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, cdp.RequireChromium(t))
	browser.Navigate(t, srv.URL+"/#/insights/evolution")
	browser.WaitSelector(t, "[data-track-status]")
	for _, lang := range []string{"en", "zh"} {
		if lang == "zh" {
			browser.Eval(t, `localStorage.setItem("teuet.lang", "zh")`)
			browser.Navigate(t, srv.URL+"/#/insights/evolution")
			browser.WaitSelector(t, "html[lang=zh] [data-track-status]")
			if got := browser.EvalString(t, `document.querySelector('.auth-principal [data-role="kind"]').textContent`); got != "人类" {
				t.Errorf("account kind = %q", got)
			}
		}
		text := browser.EvalString(t, `document.querySelector("#view-root").innerText`)
		for _, leak := range []string{"router_state", "policy_pack"} {
			if strings.Contains(text, leak) {
				t.Errorf("%s Evolution shows %q", lang, leak)
			}
		}
		if lang == "zh" {
			for _, want := range []string{"快轨", "慢轨", "系统近期", "等待路由器初始化", "Example_title — 等待批准", "等待对比名额", "建议移除", "可检出至少 48 个百分点的差异"} {
				if !strings.Contains(text, want) {
					t.Errorf("Evolution missing %q in %q", want, text)
				}
			}
		}
	}
	browser.Eval(t, `location.hash = "#/insights/efficiency"`)
	browser.WaitSelector(t, `[data-table="top-items"]`)
	text := browser.EvalString(t, `document.querySelector("#view-root").innerText`)
	for _, want := range []string{"事项", "额外开销", "运行数", "执行者", "审阅者", "仅限执行者的运行", "已完成 3 轮，需要 5 轮", "local_runtime", "example_model", "Example_title"} {
		if !strings.Contains(text, want) {
			t.Errorf("Efficiency missing %q in %q", want, text)
		}
	}
	for _, leak := range []string{"no mature confirmations", "no reviewed blind samples", "no Git observations", "no historical"} {
		if strings.Contains(text, leak) {
			t.Errorf("Efficiency shows %q", leak)
		}
	}
	browser.AssertClean(t)
}

// metricReasonCases are the K7 "unavailable" reason codes internal/metrics' linkage rate and
// per-tier predictability emit via metrics.ReasonCode, each with representative parameters. They
// replaced English prose baked straight into Reading.Unavailable (final review #8: stable codes
// plus parameters in the view payload, translated by the web UI, instead of raw English rendered
// in zh mode) -- K7 still always gives a reason, just never a hand-written sentence.
var metricReasonCases = []struct {
	code   string
	params map[string]any
}{
	{"no_window_observations", nil},
	{"no_window_observations_baseline_excluded", map[string]any{"excluded": 15}},
	{"no_window_observations_fleet_excluded", nil},
	{"no_historical_tier_measurements_working_time", nil},
	{"no_historical_tier_measurements_token", nil},
	{"no_window_tier_measurements_working_time", nil},
	{"no_window_tier_measurements_token", nil},
	{"tier_expected_median_zero_working_time", nil},
	{"tier_expected_median_zero_token", nil},
}

// repoFile reads a file relative to the repository root, resolved from this test file's own path
// so it works regardless of the working directory the test runner uses.
func repoFile(t *testing.T, rel string) string {
	t.Helper()
	root := filepath.Join("..", "..") // go test runs in this package's directory
	data, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(data)
}

// TestMetricReasonsAreCodes pins final review #8: internal/metrics' K7 unavailable reasons for the
// linkage rate and per-tier predictability round-trip through metrics.ReasonCode/DecodeReasonCode
// as a stable code plus parameters, and the two call sites no longer build the reason by
// formatting an English sentence directly.
func TestMetricReasonsAreCodes(t *testing.T) {
	for _, tc := range metricReasonCases {
		encoded := metrics.ReasonCode(tc.code, tc.params)
		if !strings.HasPrefix(encoded, "{") {
			t.Fatalf("ReasonCode(%q, %v) = %q, want a JSON-coded reason", tc.code, tc.params, encoded)
		}
		if strings.ContainsAny(tc.code, " .") {
			t.Fatalf("code %q looks like an English sentence, not a stable code", tc.code)
		}
		gotCode, gotParams, ok := metrics.DecodeReasonCode(encoded)
		if !ok || gotCode != tc.code {
			t.Fatalf("DecodeReasonCode(%q) = (%q, %v, %v), want (%q, _, true)", encoded, gotCode, gotParams, ok, tc.code)
		}
		for k, want := range tc.params {
			got, present := gotParams[k]
			if !present {
				t.Fatalf("%s: decoded params missing %q", tc.code, k)
			}
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("%s: param %q = %v, want %v", tc.code, k, got, want)
			}
		}
	}
	if _, _, ok := metrics.DecodeReasonCode(""); ok {
		t.Fatalf(`DecodeReasonCode("") reported ok, want false`)
	}
	if _, _, ok := metrics.DecodeReasonCode("a free-text reason, not a code"); ok {
		t.Fatalf("DecodeReasonCode of free text reported ok, want false (legacy reasons stay free text)")
	}

	for _, rel := range []string{"internal/metrics/linkage.go", "internal/metrics/efficiency.go"} {
		src := repoFile(t, rel)
		for _, banned := range []string{
			"no Git observations that count in this window",
			"no in-window %s measurements for tier",
			"no historical %s measurements for tier",
			"expected %s median is zero",
		} {
			if strings.Contains(src, banned) {
				t.Errorf("%s: still builds the English-prose reason %q instead of ReasonCode(...)", rel, banned)
			}
		}
	}
}

// reasonMessage matches a single "reason.<code>": { en: "...", zh: "..." } catalog entry across
// lines, since several of these carry a long zh translation split onto its own line.
var reasonMessage = regexp.MustCompile(`(?s)"(reason\.[a-zA-Z0-9_]+)":\s*\{\s*en:\s*"((?:[^"\\]|\\.)*)"\s*,\s*zh:\s*"((?:[^"\\]|\\.)*)"`)

var placeholder = regexp.MustCompile(`\{(\w+)\}`)

// fillPlaceholders mirrors lib/i18n.js's t(): {name} is replaced from params, unknown names are
// left as written.
func fillPlaceholders(text string, params map[string]any) string {
	return placeholder.ReplaceAllStringFunc(text, func(m string) string {
		name := m[1 : len(m)-1]
		if v, ok := params[name]; ok {
			return fmt.Sprint(v)
		}
		return m
	})
}

var englishWord = regexp.MustCompile(`[A-Za-z]{3,}`)

// canonicalDomainTokens are proper nouns/domain tokens the catalog deliberately keeps in English
// in both languages (lib/messages/efficiency.js: "Domain tokens stay canonical English in both
// languages"); any other ASCII word in a rendered zh reason is an untranslated English fragment.
var canonicalDomainTokens = map[string]bool{"Git": true, "token": true}

// TestZhInsightsReasonsTranslated pins requirement 2: every metricReasonCases code has a zh
// catalog entry (lib/messages/efficiency.js), and once its parameters are filled in, the rendered
// zh text carries no English fragment -- the defect reported live in Insights ("no confirmed
// dossier in the sample" and similar unavailable reasons shown verbatim to a zh reader).
func TestZhInsightsReasonsTranslated(t *testing.T) {
	src := repoFile(t, "internal/webui/static/lib/messages/efficiency.js")
	zhByCode := map[string]string{}
	enByCode := map[string]string{}
	for _, m := range reasonMessage.FindAllStringSubmatch(src, -1) {
		key, en, zh := m[1], m[2], m[3]
		code := strings.TrimPrefix(key, "reason.")
		enByCode[code] = en
		zhByCode[code] = zh
	}

	for _, tc := range metricReasonCases {
		zh, ok := zhByCode[tc.code]
		if !ok {
			t.Errorf("reason.%s has no zh translation in lib/messages/efficiency.js", tc.code)
			continue
		}
		rendered := fillPlaceholders(zh, tc.params)
		if strings.Contains(rendered, "{") {
			t.Errorf("reason.%s: zh %q left an unfilled {placeholder} after substituting %v", tc.code, rendered, tc.params)
		}
		for _, w := range englishWord.FindAllString(rendered, -1) {
			if !canonicalDomainTokens[w] {
				t.Errorf("reason.%s: rendered zh %q still shows the English fragment %q", tc.code, rendered, w)
			}
		}
		if en, ok := enByCode[tc.code]; ok && rendered == fillPlaceholders(en, tc.params) {
			t.Errorf("reason.%s: zh translation is identical to en %q", tc.code, en)
		}
	}
}
