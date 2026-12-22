package webui_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

const probeHTML = `<!doctype html><html lang="en"><head><meta charset="utf-8"><link rel="stylesheet" href="/styles.css"></head>
<body><main id="root"></main><script type="module" src="/probe.js"></script></body></html>`

// The probe renders the shared instrument vocabulary from the real components.js, styles.css and live.js.
const probeJS = `
import { renderWorkRow, renderKpi, renderEvidenceInset, renderFactStrip, renderLiveDot, renderBasisPill } from "/lib/components.js";
import { sync } from "/lib/live.js";
const build = (summary) => {
  const root = document.createElement("main");
  root.id = "root";
  root.append(
    renderWorkRow({ key: "w1", handle: "O1.KR2.W3", status: "running", summary, meta: "claimed 2m ago",
      detail: renderEvidenceInset({ run: "r1", cost: { usd: 1.5 } }, "evidence") }),
    renderKpi("confirmed", "12"),
    renderFactStrip([{ label: "runs", value: "3" }]),
    renderLiveDot("live"),
    renderBasisPill("unavailable", "no_heartbeat"),
  );
  return root;
};
document.getElementById("root").replaceWith(build("first summary"));
window.__resync = () => sync(document.getElementById("root"), build("second summary"));
`

func TestInstrumentComponentsHeadless(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/probe.html", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, probeHTML)
	})
	mux.HandleFunc("/probe.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = io.WriteString(w, probeJS)
	})
	mux.Handle("/", webui.Handler())
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/probe.html")
	browser.WaitSelector(t, `.work-row`)

	count := func(sel string) string {
		return browser.EvalString(t, `String(document.querySelectorAll('`+sel+`').length)`)
	}
	for _, sel := range []string{`.work-row > .work-row-head .state-rail`, `.work-row .handle`, `.work-row .pill[data-status]`, `.work-row [aria-expanded="false"]`, `.fact-strip .fact`, `.pulse-dot[data-live]`, `.pill-unavail`} {
		if count(sel) != "1" {
			t.Errorf("%s: want exactly 1 match", sel)
		}
	}
	if h := browser.EvalString(t, `document.querySelector('.handle').textContent`); h != "O1.KR2.W3" {
		t.Errorf("handle = %q", h)
	}
	if browser.EvalString(t, `getComputedStyle(document.querySelector('.state-rail')).width`) != "2px" {
		t.Errorf("state rail is not 2px wide")
	}
	if v := browser.EvalString(t, `getComputedStyle(document.querySelector('.kpi-value')).fontVariantNumeric`); v == "normal" || !strings.Contains(v, "tabular-nums") || !strings.Contains(v, "lining-nums") {
		t.Errorf("kpi numerals = %q, want tabular lining", v)
	}

	inset := `(() => { const r = document.querySelector('.work-row-inset'); return getComputedStyle(r).visibility + ":" + Math.round(r.getBoundingClientRect().height); })()`
	if got := browser.EvalString(t, inset); got != "hidden:0" {
		t.Fatalf("collapsed inset = %q, want hidden:0", got)
	}
	browser.Click(t, `.work-row-head`)
	browser.Wait(t, `document.querySelector('.work-row-inset').getBoundingClientRect().height > 20`)
	if v := browser.EvalString(t, `getComputedStyle(document.querySelector('.work-row-inset')).visibility`); v != "visible" {
		t.Errorf("expanded inset visibility = %q", v)
	}
	if k := browser.EvalString(t, `document.querySelector('.evidence-inset dt').textContent + "=" + document.querySelector('.evidence-inset dd').textContent`); k != "run=r1" {
		t.Errorf("evidence record = %q", k)
	}

	// Expand state and node identity survive a live sync; the summary text updates in place.
	browser.EvalString(t, `(() => { window.__row = document.querySelector('.work-row'); window.__resync(); return ""; })()`)
	if got := browser.EvalString(t, `String(document.querySelector('.work-row') === window.__row && window.__row.hasAttribute('open') && window.__row.querySelector('.work-row-head').getAttribute('aria-expanded') === 'true' && window.__row.querySelector('.work-row-summary').textContent === 'second summary')`); got != "true" {
		t.Errorf("row identity / expand state lost across sync")
	}
	browser.AssertClean(t)
}
