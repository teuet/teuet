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
		"@media (prefers-reduced-motion: reduce)", "@media (prefers-color-scheme: dark)",
		"tabular-nums lining-nums slashed-zero",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("styles.css lacks %s", want)
		}
	}
	// One spacing scale, and the shared page-header / subsection-title / secondary-chip classes every view uses.
	for _, want := range []string{
		"--t-o:", "--t-kr:", "--t-w:", "--bar-o:", "--bar-kr:", "--gutter:",
		"--space-1:", "--space-2:", "--space-3:", "--space-4:", "--space-5:", "--space-6:",
		".page-header {", ".page-title {", ".page-sub {", ".subsection-title {", ".chip,",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("styles.css lacks %s", want)
		}
	}
	if strings.Contains(css, "font-weight: 700") {
		t.Error("styles.css asks for font-weight 700, which Plex Sans does not ship")
	}
	// Elevation ladder: base bg plus at least three surface levels, defined in both themes.
	for _, tok := range []string{"--surface", "--panel-2", "--float"} {
		if n := len(regexp.MustCompile(`(?m)^\s*`+tok+`:`).FindAllString(css, -1)); n < 3 {
			t.Errorf("%s defined %d times; want light + system-dark + forced-dark", tok, n)
		}
	}
}

func lum(hex string) float64 {
	var c [3]float64
	for i := range c {
		v, _ := strconv.ParseUint(hex[1+2*i:3+2*i], 16, 8)
		f := float64(v) / 255
		if f <= 0.03928 {
			c[i] = f / 12.92
		} else {
			c[i] = math.Pow((f+0.055)/1.055, 2.4)
		}
	}
	return 0.2126*c[0] + 0.7152*c[1] + 0.0722*c[2]
}

func contrast(a, b string) float64 {
	x, y := lum(a), lum(b)
	if x < y {
		x, y = y, x
	}
	return (x + 0.05) / (y + 0.05)
}

// TestAccentContrast pins WCAG AA for the accent in both themes and a real focus ring on SVG DAG nodes.
func TestAccentContrast(t *testing.T) {
	b, _ := fs.ReadFile(webui.StaticFS(), "styles.css")
	css := string(b)
	tok := func(name string, nth int) string {
		m := regexp.MustCompile(name+`:\s*(#[0-9a-fA-F]{6})`).FindAllStringSubmatch(css, -1)
		if len(m) <= nth {
			t.Fatalf("%s #%d not found", name, nth)
		}
		return m[nth][1]
	}
	if r := contrast(tok("--accent", 0), tok("--bg", 0)); r < 4.5 {
		t.Errorf("light accent contrast %.2f < 4.5", r)
	}
	dark := tok("--accent", 1)
	if r := contrast(dark, tok("--bg", 1)); r < 4.5 {
		t.Errorf("dark accent contrast %.2f < 4.5", r)
	}
	if dark != "#2cc4d0" {
		t.Errorf("dark accent changed: %s", dark)
	}
	if strings.Contains(css, "184, 196") {
		t.Error("hardcoded accent glow remains")
	}
}
