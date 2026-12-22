package webui_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/testutil/cdp"
)

// viewportComment matches the pinned-viewport marker every docs/figures/*.html file
// carries, e.g. "<!-- viewport 817x620 -->".
var viewportComment = regexp.MustCompile(`<!--\s*viewport\s+(\d+)x(\d+)\s*-->`)

// TestDesignFiguresHaveNoTextOverflow loads every docs/figures/*.html at its pinned
// viewport and fails if any element carrying visible text renders past its own box:
// scrollHeight/scrollWidth exceeding clientHeight/clientWidth by more than a pixel of
// rounding slop, either because the computed overflow clips/hides the excess or because
// the element is itself a bordered box whose text spills past that border. A figure
// that reports clean here still needs its PNG re-rendered and re-reviewed by hand; this
// guard only keeps a fixed layout from silently regressing.
func TestDesignFiguresHaveNoTextOverflow(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)

	dir := "../../docs/figures"
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.Handle("/", http.FileServer(http.Dir(abs)))
	srv := httptest.NewServer(mux)
	defer srv.Close()

	var names []string
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".html" {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		t.Fatalf("no figure HTML files found in %s", dir)
	}

	const probe = `(() => {
		const hits = [];
		document.querySelectorAll('body *').forEach((el) => {
			const text = (el.textContent || '').trim();
			if (!text) return;
			const overW = el.scrollWidth > el.clientWidth + 1;
			const overH = el.scrollHeight > el.clientHeight + 1;
			if (!overW && !overH) return;
			const cs = getComputedStyle(el);
			const clips = cs.overflow === 'hidden' || cs.overflow === 'clip' ||
				cs.overflowX === 'hidden' || cs.overflowX === 'clip' ||
				cs.overflowY === 'hidden' || cs.overflowY === 'clip';
			const bordered = ['Top', 'Right', 'Bottom', 'Left'].some(
				(side) => parseFloat(cs['border' + side + 'Width']) > 0);
			if (!clips && !bordered) return;
			const label = text.length > 70 ? text.slice(0, 70) + '…' : text;
			hits.push(el.tagName.toLowerCase() + (el.className ? '.' + el.className : '') +
				' "' + label + '" (scroll ' + el.scrollWidth + 'x' + el.scrollHeight +
				' > client ' + el.clientWidth + 'x' + el.clientHeight + ')');
		});
		return hits.join('\n');
	})()`

	for _, name := range names {
		name := name
		t.Run(name, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(abs, name))
			if err != nil {
				t.Fatal(err)
			}
			width, height := 1280, 900
			if m := viewportComment.FindSubmatch(raw); m != nil {
				width, _ = strconv.Atoi(string(m[1]))
				height, _ = strconv.Atoi(string(m[2]))
			} else {
				t.Fatalf("%s has no pinned '<!-- viewport WxH -->' marker", name)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			browser := cdp.Start(t, ctx, chromeBin)
			browser.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{
				"width": width, "height": height, "deviceScaleFactor": 1, "mobile": false,
			}, nil)
			browser.Navigate(t, srv.URL+"/"+name)

			if hits := browser.EvalString(t, probe); hits != "" {
				t.Errorf("%s: text overflows its box:\n%s", name, hits)
			}
		})
	}
}
