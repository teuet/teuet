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

// TestStyleTokenContract pins the design-token vocabulary later UI work consumes.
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
	// One spacing scale in steps of 4px, exact type/radius tokens, and shared page classes.
	for _, want := range []string{
		"--t-o: 18px;", "--t-kr: 13.5px;", "--t-w: 13px;", "--gutter:",
		"--r-block: 10px;", "--r-ctl: 8px;", "--r-tag: 6px;",
		"--space-1: 4px;", "--space-2: 8px;", "--space-3: 12px;", "--space-4: 16px;", "--space-5: 24px;",
		".page-header {", ".page-title {", ".page-sub {", ".subsection-title {", ".chip,",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("styles.css lacks %s", want)
		}
	}
	// Every custom property declared in styles.css must be referenced somewhere in static assets.
	var allStatic strings.Builder
	_ = fs.WalkDir(webui.StaticFS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if strings.HasSuffix(p, ".css") || strings.HasSuffix(p, ".js") || strings.HasSuffix(p, ".html") {
			if raw, rerr := fs.ReadFile(webui.StaticFS(), p); rerr == nil {
				allStatic.Write(raw)
				allStatic.WriteByte('\n')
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
	// Elevation ladder: base bg plus at least three surface levels, defined in both themes.
	for _, tok := range []string{"--surface", "--panel-2", "--float"} {
		if n := len(regexp.MustCompile(`(?m)^\s*`+tok+`:`).FindAllString(css, -1)); n < 3 {
			t.Errorf("%s defined %d times; want light + system-dark + forced-dark", tok, n)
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
		{"light", 0, []string{"--bg", "--surface", "--panel-2", "--band", "--float"}, map[string]string{
			"--bg": "#F4F6FA", "--surface": "#FFFFFF", "--panel-2": "#F1F4F9", "--float": "#FFFFFF",
			"--line": "#DCE1EA", "--line-soft": "#EAEEF4", "--ink": "#0F1620", "--muted": "#434E5C",
			"--accent": "#2F6FE0",
		}},
		{"system-dark", 1, []string{"--bg", "--surface", "--panel-2", "--band", "--float"}, map[string]string{
			"--bg": "#0A0B0E", "--surface": "#111317", "--panel-2": "#171A20", "--float": "#1E222A",
			"--line": "#242932", "--line-soft": "#1B1F27", "--ink": "#EEF1F6", "--muted": "#AEB7C4",
			"--accent": "#5B9DFF",
		}},
		{"forced-dark", 2, []string{"--bg", "--surface", "--panel-2", "--band", "--float"}, map[string]string{
			"--bg": "#0A0B0E", "--surface": "#111317", "--panel-2": "#171A20", "--float": "#1E222A",
			"--line": "#242932", "--line-soft": "#1B1F27", "--ink": "#EEF1F6", "--muted": "#AEB7C4",
			"--accent": "#5B9DFF",
		}},
	}

	for _, th := range themes {
		for k, wantHex := range th.want {
			if got := tok(k, th.idx); !strings.EqualFold(got, wantHex) {
				t.Errorf("%s %s = %s, want %s", th.name, k, got, wantHex)
			}
		}
		accent := tok("--accent", th.idx)
		focus := tok("--focus", th.idx)
		if !strings.EqualFold(focus, accent) {
			t.Errorf("%s: --focus (%s) != --accent (%s)", th.name, focus, accent)
		}
		for _, surf := range th.surfaces {
			bgHex := tok(surf, th.idx)
			bg := parseHex(bgHex)
			if r := contrastRGB(parseHex(focus), bg); r < 3.0 {
				t.Errorf("%s --focus (%s) on %s (%s) = %.2f < 3.0", th.name, focus, surf, bgHex, r)
			}
			for _, fgTok := range []string{"--ink", "--ink-2", "--muted", "--accent-text", "--ok-text", "--hold-text", "--danger-text"} {
				fgHex := tok(fgTok, th.idx)
				if r := contrastRGB(parseHex(fgHex), bg); r < 4.5 {
					t.Errorf("%s %s (%s) on %s (%s) = %.2f < 4.5", th.name, fgTok, fgHex, surf, bgHex, r)
				}
			}
		}
		for _, pair := range [][2]string{
			{"--accent-text", "--accent-bg"},
			{"--danger-text", "--danger-bg"},
			{"--hold-text", "--hold-bg"},
			{"--ok-text", "--ok-bg"},
		} {
			fg := parseHex(tok(pair[0], th.idx))
			tint := tok(pair[1], th.idx)
			for _, surf := range []string{"--bg", "--surface", "--band", "--panel-2"} {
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
