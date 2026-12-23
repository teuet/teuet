package webui_test

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/metrics"
)

// metricReasonCases are the K7 "unavailable" reason codes internal/metrics' bypass cohort and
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
// bypass cohort and per-tier predictability round-trip through metrics.ReasonCode/DecodeReasonCode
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

	for _, rel := range []string{"internal/metrics/bypass.go", "internal/metrics/efficiency.go"} {
		src := repoFile(t, rel)
		for _, banned := range []string{
			"no in-window Git observations in bypass cohort",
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
