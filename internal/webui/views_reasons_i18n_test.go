package webui_test

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

func TestChineseLedgerLabels(t *testing.T) {
	p := openDetailPage(t, newDetailFixture(), "#/work", 900)
	p.Eval(t, fmt.Sprintf(`(async () => {
		const {setLang, registerMessages} = await import("/lib/i18n.js?v=%[1]s");
		const {messages: eff} = await import("/lib/messages/efficiency.js?v=%[1]s");
		const {messages: evo} = await import("/lib/messages/evolution.js?v=%[1]s");
		const {humanToken} = await import("/lib/components.js?v=%[1]s");
		const {agoText} = await import("/lib/time.js?v=%[1]s");
		registerMessages(eff);
		registerMessages(evo);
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
		"run.role":             roles,
		"principal.kind":       []domain.PrincipalKind{domain.PrincipalHuman, domain.PrincipalL3, domain.PrincipalRun, domain.PrincipalNode, domain.PrincipalKernel, domain.PrincipalViewer},
		"status":               results,
		"detail.review.reach":  []domain.FindingReach{domain.ReachOrdinary, domain.ReachUnusual},
		"detail.review.effect": []domain.FindingEffect{domain.EffectGoalUnmet, domain.EffectFails, domain.EffectDataOrSecurity, domain.EffectOther},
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
	p.eq("artifact", `[...document.querySelector('[data-artifact="art-6"]').children].slice(0, 3).map((c) => c.textContent).join("|")`, "提交||art-6")
	p.eq("scan", `document.querySelector('[data-artifact="art-6"] .sr-only').textContent`, "未发现敏感信息")
	p.eq("scan words", `[...document.querySelectorAll('[data-stage="verify"] [data-artifact] .pill')].map((c) => c.textContent).join()`, "已脱敏,未扫描")
	p.eq("run heading", `document.querySelector('[data-artifact-group="run-verify-2"] .ip-artifact-run').textContent.replace(/ · [^·]*$/, "")`, "验证者 · 第 2 次尝试")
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
	run := domain.Run{DossierID: new(domain.ID("item")), Role: domain.RunWorker, Runtime: "codex",
		Model: new("example-model"), Tokens: new(int64(100)), LeasedAt: &eff.AsOf, EndedAt: &eff.AsOf}
	eff.Profiles = []domain.ModelProfile{{Runtime: run.Runtime, Model: *run.Model,
		ByWorkType: []domain.ProfileWorkType{{Cost: metrics.Prices{}.RunAmount(run)}}}}
	eff.TokenWaste = append(eff.TokenWaste, metrics.MeasureTokenWaste(
		[]domain.Dossier{{ID: *run.DossierID, Owner: "bob"}}, []domain.Run{run}, nil, nil, eff.AsOf)...)
	eff.TokenWaste = append(eff.TokenWaste, domain.TokenWasteShare{Owner: "carol",
		PricingReason: "Could not price 2 runs and 1 supervisor session (conflicting prices for local/m, run did not record a model, token breakdown is unavailable for other)."})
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
	waste := browser.EvalString(t, `document.querySelector('[data-section="token-waste"]').textContent`)
	for _, want := range []string{
		"无法计算1 次运行的费用（未声明 codex/example-model 的价格）。",
		"无法计算2 次运行和1 次监督者会话的费用（local/m 的价格冲突，运行未记录模型，other 的令牌用量明细不可用）。",
	} {
		if !strings.Contains(waste, want) {
			t.Errorf("token waste missing %q", want)
		}
	}
	if !strings.Contains(browser.EvalString(t, `document.querySelector('[data-table="profiles"] .note[aria-label*="codex/example-model"]').ariaLabel`), "未声明 codex/example-model 的价格") {
		t.Error("profile cost reason missing Chinese")
	}
	text := browser.EvalString(t, `document.querySelector("#view-root").textContent + [...document.querySelectorAll(".note")].map((n) => n.ariaLabel).join(" ")`)
	for _, want := range []string{"事项", "额外开销", "运行数", "执行者", "审阅者", "不适用", "已完成 3 轮，需要 5 轮", "local_runtime", "example_model", "Example_title"} {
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

func TestChineseReviewFindingAndWorkTooltip(t *testing.T) {
	board := workBoard([]wObj{{title: "Ship", krs: []wKR{
		{title: "Review", items: []wItem{{state: domain.DossierOpen, title: "Fix labels"}}},
	}}})
	row := &board.Lanes[0].KeyResults[0].Rows[0]
	row.Pipeline[0].Status = domain.PipelineRunning
	model := "example-model"
	row.Pipeline[0].Worker = &domain.BoardWorker{Role: domain.RunWorker, Runtime: "claude", Model: &model, NodeID: "node-1"}
	row.Pipeline[2].Status = domain.PipelineFailed
	fixTwo, fixOne := 2, 1
	dossierJSON := map[string]any{
		"contract_version": 1,
		"dossier": map[string]any{
			"id": row.DossierID, "handle": row.Handle, "state": "open", "rev": 1,
			"intent": map[string]any{"title": "Fix labels", "goal": "Translate labels"},
		},
		"verdicts": []any{map[string]any{
			"id": "v1", "decision": "reject", "provenance": "agent", "intent_rev": 1,
			"principal": map[string]any{"id": "rev-1", "kind": "run"},
			"findings": []domain.ReviewFinding{
				{Location: "a.go:1", Reach: domain.ReachOrdinary, Effect: domain.EffectGoalUnmet, FixLines: &fixTwo, Scenario: "misses requirement", Blocks: true},
				{Location: "b.go:2", Reach: domain.ReachUnusual, Effect: domain.EffectDataOrSecurity, FixLines: &fixOne, Scenario: "leaks token", Blocks: false},
			},
		}},
		"runs": []any{}, "artifacts": []any{}, "artifact_links": []any{}, "probe_results": []any{}, "asks": []any{}, "conflicts": []any{}, "side_effects": []any{},
	}
	h := newWorkShellWith(t, board, false, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/views/dossiers/"+string(row.DossierID) {
				writeTestJSON(w, http.StatusOK, dossierJSON)
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	browser, cancel := workBrowser(t)
	defer cancel()
	browser.Call(t, "Page.addScriptToEvaluateOnNewDocument", map[string]any{
		"source": `localStorage.setItem('teuet.lang', 'en')`,
	}, nil)
	setViewport(t, browser, 1280, 900, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.WaitSelector(t, `.cell[data-stage="review"]`)

	// English item panel: review findings must not show raw underscore tokens.
	browser.Click(t, `.cell[data-stage="review"]`)
	browser.WaitSelector(t, `[data-item-panel] [data-stage="review"] .ip-finding`)
	enFindings := browser.EvalString(t, `document.querySelector('[data-item-panel] [data-stage="review"]').innerText`)
	for _, want := range []string{"ordinary · goal unmet", "unusual · data or security"} {
		if !strings.Contains(enFindings, want) {
			t.Errorf("en review findings missing %q in %q", want, enFindings)
		}
	}
	for _, leak := range []string{"goal_unmet", "data_or_security"} {
		if strings.Contains(enFindings, leak) {
			t.Errorf("en review findings still show %q in %q", leak, enFindings)
		}
	}

	// Switch to Chinese and verify both Work stage tooltip role and review findings.
	browser.Eval(t, `document.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }))`)
	browser.Wait(t, `!document.querySelector('[data-item-panel]')`)
	browser.Eval(t, `document.getElementById('btn-lang').click()`)
	browser.Wait(t, `document.documentElement.lang === "zh"`)
	browser.WaitSelector(t, `.cell[data-stage="work"]`)
	browser.Eval(t, `document.querySelector('.cell[data-stage="work"]').dispatchEvent(new PointerEvent("pointerenter", { pointerType: "mouse" }))`)
	browser.WaitSelector(t, `.w-tip`)
	tipText := browser.EvalString(t, `document.querySelector('.w-tip').innerText`)
	if !strings.Contains(tipText, "执行者") || strings.Contains(tipText, "worker") {
		t.Errorf("zh work tooltip role = %q, want 执行者 without worker", tipText)
	}

	browser.Click(t, `.cell[data-stage="review"]`)
	browser.WaitSelector(t, `[data-item-panel] [data-stage="review"] .ip-finding`)
	zhFindings := browser.EvalString(t, `document.querySelector('[data-item-panel] [data-stage="review"]').innerText`)
	for _, want := range []string{"常规 · 未达成目标", "罕见 · 数据或安全问题"} {
		if !strings.Contains(zhFindings, want) {
			t.Errorf("zh review findings missing %q in %q", want, zhFindings)
		}
	}
	for _, leak := range []string{"ordinary", "unusual", "goal_unmet", "data_or_security"} {
		if strings.Contains(zhFindings, leak) {
			t.Errorf("zh review findings still show %q in %q", leak, zhFindings)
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

func TestFleetTranslatesNoConfirmedDossiersWithoutInsights(t *testing.T) {
	p := openDetailPage(t, newDetailFixture(), "#/fleet", 900)
	p.Eval(t, fmt.Sprintf(`(async () => {
		const {setLang, translateReason} = await import("/lib/i18n.js?v=%s");
		window.__tr = (lang, s) => { setLang(lang); return translateReason(s); };
	})()`, webui.AssetsVersion()))
	p.eq("en", `window.__tr("en", "no confirmed dossiers in the window")`, "no confirmed items in the window")
	p.eq("zh", `window.__tr("zh", "no confirmed dossiers in the window")`, "此时段没有已确认的事项")
	for reason, want := range map[string]string{
		"no confirmed items with token usage": "没有记录令牌用量的已确认事项",
		"no item is 24 hours old":             "还没有满 24 小时的事项",
		"/var/repo is never scanned":          "/var/repo 从未扫描",
		"no successful repository scan":       "尚无成功的仓库扫描",
		"no_successful_scan":                  "尚无成功的仓库扫描",
	} {
		p.eq("zh "+reason, fmt.Sprintf(`window.__tr("zh", %q)`, reason), want)
	}
}

func containsHan(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

// TestUnavailableReasonsHaveChinese fails when any literal reason passed to domain.Unavailable
// in packages that feed web views lacks a Chinese translation in the webui message catalogs.
func TestUnavailableReasonsHaveChinese(t *testing.T) {
	type tmpl struct {
		re *regexp.Regexp
		zh string
	}
	zhByCode := map[string]string{}
	zhByEn := map[string]string{}
	var templates []tmpl
	anyReasonMessage := regexp.MustCompile(`(?s)"(reason\.[^"]+)":\s*\{\s*en:\s*"((?:[^"\\]|\\.)*)"\s*,\s*zh:\s*"((?:[^"\\]|\\.)*)"`)
	for _, rel := range []string{
		"internal/webui/static/lib/messages/reasons.js",
		"internal/webui/static/lib/messages/efficiency.js",
		"internal/webui/static/lib/messages/work.js",
	} {
		src := repoFile(t, rel)
		for _, m := range anyReasonMessage.FindAllStringSubmatch(src, -1) {
			code := strings.TrimPrefix(m[1], "reason.")
			en, zh := m[2], m[3]
			zhByCode[code] = zh
			if !strings.Contains(en, "{") {
				zhByEn[en] = zh
				continue
			}
			quotedPlaceholder := regexp.MustCompile(`\\\{(\w+)\\\}`)
			pat := regexp.QuoteMeta(en)
			pat = quotedPlaceholder.ReplaceAllStringFunc(pat, func(ph string) string {
				name := ph[2 : len(ph)-2]
				val := map[string]string{
					"title": ".+", "root": ".+", "causes": "[^:]+",
					"date": "[0-9-]+ [0-9:]+ UTC", "tier": "[a-zA-Z]+", "detection": "[^()]+",
				}[name]
				if val == "" {
					val = `\d+`
				}
				return val
			})
			templates = append(templates, tmpl{re: regexp.MustCompile("^" + pat + "$"), zh: zh})
		}
	}

	lookupZh := func(reason string) (string, bool) {
		if zh, ok := zhByCode[reason]; ok {
			return zh, true
		}
		if zh, ok := zhByEn[reason]; ok {
			return zh, true
		}
		for _, tp := range templates {
			if tp.re.MatchString(reason) {
				return tp.zh, true
			}
		}
		return "", false
	}

	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	seen := map[string]bool{}
	for _, pkgDir := range []string{"internal/domain", "internal/evolution", "internal/kernel", "internal/metrics", "internal/broker"} {
		entries, err := os.ReadDir(filepath.Join(root, pkgDir))
		if err != nil {
			t.Fatalf("readdir %s: %v", pkgDir, err)
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
				continue
			}
			filePath := filepath.Join(root, pkgDir, e.Name())
			f, err := parser.ParseFile(fset, filePath, nil, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", filePath, err)
			}
			ast.Inspect(f, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) == 0 {
					return true
				}
				var fnName string
				switch fun := call.Fun.(type) {
				case *ast.IndexExpr:
					if id, ok := fun.X.(*ast.Ident); ok {
						fnName = id.Name
					} else if sel, ok := fun.X.(*ast.SelectorExpr); ok {
						fnName = sel.Sel.Name
					}
				case *ast.Ident:
					fnName = fun.Name
				case *ast.SelectorExpr:
					fnName = fun.Sel.Name
				}
				if fnName != "Unavailable" {
					return true
				}
				switch arg := call.Args[0].(type) {
				case *ast.BasicLit:
					if arg.Kind == token.STRING {
						if s, err := strconv.Unquote(arg.Value); err == nil && s != "" {
							seen[s] = true
						}
					}
				case *ast.BinaryExpr:
					if lit, ok := arg.Y.(*ast.BasicLit); ok && lit.Kind == token.STRING {
						if s, err := strconv.Unquote(lit.Value); err == nil && s == " is never scanned" {
							seen["/path/to/repo"+s] = true
						}
					}
				}
				return true
			})
		}
	}

	if len(seen) == 0 {
		t.Fatal("found no domain.Unavailable literal reasons")
	}
	for reason := range seen {
		zh, ok := lookupZh(reason)
		if !ok {
			t.Errorf("domain.Unavailable reason %q has no translation in reasons.js/efficiency.js/work.js", reason)
			continue
		}
		if !containsHan(zh) {
			t.Errorf("domain.Unavailable reason %q zh %q has no Chinese characters", reason, zh)
		}
	}
}
