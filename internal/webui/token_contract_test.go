package webui_test

import (
	"io/fs"
	"math"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/webui"
)

// TestStyleTokenContract pins the Lit Graphite design-token vocabulary, material rules, and hygiene.
func TestStyleTokenContract(t *testing.T) {
	b, err := fs.ReadFile(webui.StaticFS(), "styles.css")
	if err != nil {
		t.Fatal(err)
	}
	css := string(b)
	for _, want := range []string{
		`[data-theme="dark"]`, `[data-theme="light"]`,
		"--ease-out:", "--ease-in-out:", "--dur-fast:", "--dur-base:", "--dur-panel:",
		"@media (prefers-reduced-motion: reduce)", "@media (prefers-reduced-transparency: reduce)",
		"@media (prefers-color-scheme: dark)",
		"tabular-nums lining-nums slashed-zero",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("styles.css lacks %s", want)
		}
	}
	// Lit Graphite material, type, radius, and spacing tokens.
	for _, want := range []string{
		"--t-o: 18px;", "--t-kr: 13.5px;", "--t-w: 13px;", "--gutter:",
		"--r-block: 14px;", "--r-ctl: 9px;", "--r-tag: 6px;",
		"--space-1: 4px;", "--space-2: 8px;", "--space-3: 12px;", "--space-4: 16px;", "--space-5: 24px;",
		"--edge-top:", "--edge-ring:", "--amb-1:", "--amb-2:", "--sheen:", "--recess:", "--fill-hi:", "--glow-live:",
		"--glass:", "--glass-shadow:", "--wash-warm:", "--wash-cool:",
		"--live:", "--live-hi:", "--live-ink:", "--live-bg:", "--done:", "--hold:", "--hold-ink:", "--danger:", "--danger-ink:",
		"letter-spacing: -0.012em;",
		".page-header {", ".page-title {", ".page-sub {", ".subsection-title {", ".chip,",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("styles.css lacks %s", want)
		}
	}
	// No second legacy token set beside the Lit Graphite tokens.
	for _, legacy := range []string{
		"--surface:", "--panel-2:", "--band:", "--float:", "--muted:", "--unavail:",
		"--code-bg:", "--accent-bg:", "--accent-line:", "--accent-fill:",
		"--ok:", "--ok-text:", "--ok-bg:", "--ok-line:",
		"--hold-text:", "--hold-line:", "--danger-text:", "--danger-line:",
		"--rail-idle:", "--shadow-float:", "--r-float:",
	} {
		if strings.Contains(css, legacy) {
			t.Errorf("styles.css still defines legacy token %s", legacy)
		}
	}
	// Every custom property declared in styles.css must be referenced somewhere in static assets.
	var allStatic strings.Builder
	var allCSS strings.Builder
	_ = fs.WalkDir(webui.StaticFS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if strings.HasSuffix(p, ".css") || strings.HasSuffix(p, ".js") || strings.HasSuffix(p, ".html") {
			if raw, rerr := fs.ReadFile(webui.StaticFS(), p); rerr == nil {
				allStatic.Write(raw)
				allStatic.WriteByte('\n')
				if strings.HasSuffix(p, ".css") {
					allCSS.Write(raw)
					allCSS.WriteByte('\n')
				}
			}
		}
		return nil
	})
	all := allStatic.String()
	seen := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^\s*(--[a-z0-9-]+):`).FindAllStringSubmatch(css, -1) {
		name := m[1]
		if seen[name] {
			continue
		}
		seen[name] = true
		if !strings.Contains(all, "var("+name) {
			t.Errorf("styles.css defines unused token %s", name)
		}
	}
	if strings.Contains(css, "font-weight: 700") {
		t.Error("styles.css asks for font-weight 700, which Plex Sans does not ship")
	}
	treeCSS, err := fs.ReadFile(webui.StaticFS(), "css/tree.css")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(treeCSS), "font-weight: 700") {
		t.Error("css/tree.css asks for font-weight 700, which Plex Sans does not ship")
	}
	// Elevation ladder: base bg plus three surface levels (--s1, --s2, --s3) and recessed --well in all three theme blocks.
	for _, tok := range []string{"--s1", "--s2", "--s3", "--well"} {
		if n := len(regexp.MustCompile(`(?m)^\s*`+tok+`:`).FindAllString(css, -1)); n < 3 {
			t.Errorf("%s defined %d times; want light + system-dark + forced-dark", tok, n)
		}
	}
	// Colour wash alpha stays at or below 5% (0.05) and is used only on the overview/map.
	for _, m := range regexp.MustCompile(`--wash-(?:warm|cool):\s*rgba\([^,]+,[^,]+,[^,]+,\s*([0-9.]+)\)`).FindAllStringSubmatch(css, -1) {
		a, _ := strconv.ParseFloat(m[1], 64)
		if a > 0.05 {
			t.Errorf("wash alpha %.3f exceeds 0.05: %s", a, m[0])
		}
	}
	// Glass (backdrop-filter) is restricted to the top bar (shell.css) and command palette (styles.css) with @supports fallback.
	shellCSS, err := fs.ReadFile(webui.StaticFS(), "css/shell.css")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(css, "@supports ((backdrop-filter:") || !strings.Contains(string(shellCSS), "@supports ((backdrop-filter:") {
		t.Error("glass surfaces must gate backdrop-filter behind @supports for solid fallback")
	}
	_ = fs.WalkDir(webui.StaticFS(), "css", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || p == "css/shell.css" {
			return nil
		}
		raw, _ := fs.ReadFile(webui.StaticFS(), p)
		if strings.Contains(string(raw), "backdrop-filter") || strings.Contains(string(raw), "var(--glass") {
			t.Errorf("%s uses glass/backdrop-filter outside top bar and command palette", p)
		}
		return nil
	})
	// No all-caps labels anywhere in stylesheets except the single-letter account avatar disc.
	for _, m := range regexp.MustCompile(`([^\n{}]*\{[^}]*text-transform:\s*uppercase[^}]*\})`).FindAllStringSubmatch(allCSS.String(), -1) {
		if !strings.Contains(m[1], ".account-disc") {
			t.Errorf("unexpected uppercase label rule: %s", strings.TrimSpace(m[1]))
		}
	}
}

type rgbColor struct{ r, g, b float64 }

func parseHex(hex string) rgbColor {
	var c [3]float64
	for i := range c {
		v, _ := strconv.ParseUint(hex[1+2*i:3+2*i], 16, 8)
		c[i] = float64(v)
	}
	return rgbColor{c[0], c[1], c[2]}
}

var rgbaRe = regexp.MustCompile(`rgba\(\s*([0-9.]+)\s*,\s*([0-9.]+)\s*,\s*([0-9.]+)\s*,\s*([0-9.]+)\s*\)`)

func blendOver(fgVal string, bg rgbColor) rgbColor {
	if strings.HasPrefix(fgVal, "#") {
		return parseHex(fgVal)
	}
	m := rgbaRe.FindStringSubmatch(fgVal)
	if m == nil {
		return bg
	}
	r, _ := strconv.ParseFloat(m[1], 64)
	g, _ := strconv.ParseFloat(m[2], 64)
	b, _ := strconv.ParseFloat(m[3], 64)
	a, _ := strconv.ParseFloat(m[4], 64)
	return rgbColor{
		r: r*a + bg.r*(1-a),
		g: g*a + bg.g*(1-a),
		b: b*a + bg.b*(1-a),
	}
}

func lumRGB(c rgbColor) float64 {
	ch := [3]float64{c.r, c.g, c.b}
	for i, v := range ch {
		f := v / 255
		if f <= 0.03928 {
			ch[i] = f / 12.92
		} else {
			ch[i] = math.Pow((f+0.055)/1.055, 2.4)
		}
	}
	return 0.2126*ch[0] + 0.7152*ch[1] + 0.0722*ch[2]
}

func contrastRGB(a, b rgbColor) float64 {
	x, y := lumRGB(a), lumRGB(b)
	if x < y {
		x, y = y, x
	}
	return (x + 0.05) / (y + 0.05)
}

func contrast(a, b string) float64 {
	return contrastRGB(parseHex(a), parseHex(b))
}

// TestAccentContrast pins WCAG AA for text and focus tokens against every real surface they stand on, in both themes.
func TestAccentContrast(t *testing.T) {
	b, _ := fs.ReadFile(webui.StaticFS(), "styles.css")
	css := string(b)
	tok := func(name string, nth int) string {
		m := regexp.MustCompile(`(?m)^\s*`+regexp.QuoteMeta(name)+`:\s*(#[0-9a-fA-F]{6}|rgba\([^)]+\))`).FindAllStringSubmatch(css, -1)
		if len(m) <= nth {
			t.Fatalf("%s #%d not found", name, nth)
		}
		return m[nth][1]
	}

	themes := []struct {
		name     string
		idx      int
		surfaces []string
		want     map[string]string
	}{
		{"light", 0, []string{"--bg", "--s1", "--s2", "--s3", "--well"}, map[string]string{
			"--bg": "#F4F6FA", "--s1": "#FFFFFF", "--s2": "#F1F4F9", "--s3": "#FFFFFF", "--well": "#EDF0F6",
			"--line": "#DCE1EA", "--line-soft": "#EAEEF4", "--ink": "#0F1620", "--ink-2": "#434E5C", "--ink-faint": "#5A6573",
			"--accent": "#2F6FE0", "--live": "#0E9E6E", "--done": "#3E9E79", "--hold": "#B9770E", "--danger": "#D33B3B",
		}},
		{"system-dark", 1, []string{"--bg", "--s1", "--s2", "--s3", "--well"}, map[string]string{
			"--bg": "#0A0B0E", "--s1": "#111317", "--s2": "#171A20", "--s3": "#1E222A", "--well": "#0C0D11",
			"--line": "#242932", "--line-soft": "#1B1F27", "--ink": "#EEF1F6", "--ink-2": "#AEB7C4", "--ink-faint": "#8A94A3",
			"--accent": "#5B9DFF", "--live": "#2FD79B", "--done": "#5FB49A", "--hold": "#F2B43A", "--danger": "#FF6B6B",
		}},
		{"forced-dark", 2, []string{"--bg", "--s1", "--s2", "--s3", "--well"}, map[string]string{
			"--bg": "#0A0B0E", "--s1": "#111317", "--s2": "#171A20", "--s3": "#1E222A", "--well": "#0C0D11",
			"--line": "#242932", "--line-soft": "#1B1F27", "--ink": "#EEF1F6", "--ink-2": "#AEB7C4", "--ink-faint": "#8A94A3",
			"--accent": "#5B9DFF", "--live": "#2FD79B", "--done": "#5FB49A", "--hold": "#F2B43A", "--danger": "#FF6B6B",
		}},
	}

	for _, th := range themes {
		for k, wantHex := range th.want {
			if got := tok(k, th.idx); !strings.EqualFold(got, wantHex) {
				t.Errorf("%s %s = %s, want %s", th.name, k, got, wantHex)
			}
		}
		focus := tok("--focus", th.idx)
		for _, surf := range th.surfaces {
			bgHex := tok(surf, th.idx)
			bg := parseHex(bgHex)
			if r := contrastRGB(parseHex(focus), bg); r < 3.0 {
				t.Errorf("%s --focus (%s) on %s (%s) = %.2f < 3.0", th.name, focus, surf, bgHex, r)
			}
			for _, fgTok := range []string{"--ink", "--ink-2", "--ink-faint", "--accent-text", "--live-ink", "--hold-ink", "--danger-ink"} {
				fgHex := tok(fgTok, th.idx)
				if r := contrastRGB(parseHex(fgHex), bg); r < 4.5 {
					t.Errorf("%s %s (%s) on %s (%s) = %.2f < 4.5", th.name, fgTok, fgHex, surf, bgHex, r)
				}
			}
		}
		for _, pair := range [][2]string{
			{"--accent-text", "--accent-quiet"},
			{"--danger-ink", "--danger-bg"},
			{"--hold-ink", "--hold-bg"},
			{"--live-ink", "--live-bg"},
		} {
			fg := parseHex(tok(pair[0], th.idx))
			tint := tok(pair[1], th.idx)
			for _, surf := range []string{"--bg", "--s1", "--s2", "--s3", "--well"} {
				bg := blendOver(tint, parseHex(tok(surf, th.idx)))
				if r := contrastRGB(fg, bg); r < 4.5 {
					t.Errorf("%s %s on %s over %s = %.2f < 4.5", th.name, pair[0], pair[1], surf, r)
				}
			}
		}
	}

	if strings.Contains(css, "184, 196") {
		t.Error("hardcoded accent glow remains")
	}
}
