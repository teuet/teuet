package webui_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/testutil/cdp"
)

// unifiedProbe inspects the rendered view root and returns the violated invariants of the shared visual vocabulary.
const unifiedProbe = `(() => {
  const name = %q;
  const root = document.querySelector('[data-view="' + name + '"]');
  const bad = [];
  if (!root) return JSON.stringify(["no view root"]);
  if (document.querySelector(".error-state")) bad.push("view rendered .error-state");
  for (const c of ["view", "view-" + name]) if (!root.classList.contains(c)) bad.push("root lacks ." + c);
  root.querySelectorAll(".pill").forEach((p) => {
    if (!(p.dataset.status || "").trim()) bad.push("pill without data-status: " + p.outerHTML.slice(0, 120));
  });
  for (const c of %s) {
    const n = root.querySelectorAll("." + c).length;
    if (n > 0) bad.push("undefined class ." + c + " rendered " + n + "x");
  }
  if (document.querySelectorAll("style").length > 0) bad.push("a <style> element was injected");
  if (root.querySelectorAll("th:not([scope])").length > 0) bad.push("th without scope");
  // Insights sections sit under the Insights page, which owns the one header.
  const page = root.closest(".insights-body")?.parentElement || root;
  if (page.querySelectorAll(".page-header h1").length !== 1) bad.push("page header missing or duplicated");
  if (page.querySelectorAll("h1").length !== 1) bad.push("view must have exactly one h1");
  if (name === "efficiency") {
    const texts = [...root.querySelectorAll(".pill")].map((p) => p.textContent.trim());
    for (const x of texts) if (/^(online|offline)$/i.test(x)) bad.push("node-status word on a pill: " + x);
    if (!texts.some((x) => ["healthy", "near cap", "over cap"].includes(x))) bad.push("no health pill with its localized label: " + texts.join("|"));
  }
  return JSON.stringify(bad);
})()`

// TestUnifiedViewVocabulary renders every view populated and pins the shared vocabulary:
// no undefined classes, every pill carries data-status, one page header, no injected stylesheet.
func TestUnifiedViewVocabulary(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	undefined, _ := json.Marshal([]string{"grid", "work-rows", "tag", "view-title", "view-header", "view-sub", "btn-subtle", "btn-active"})

	gov := httptest.NewServer(newGovMockState().handler(t))
	defer gov.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)

	cases := []struct{ name, view, url, ready string }{
		{"efficiency", "efficiency", gov.URL + "/#/efficiency", `[data-view="efficiency"]`},
		{"activity", "activity", gov.URL + "/#/team", `[data-view="activity"] [data-key^="decision:"]`},
		{"evolution", "evolution", gov.URL + "/#/evolution", `[data-view="evolution"]`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			browser.ResetErrors()
			browser.Navigate(t, c.url)
			browser.WaitSelector(t, c.ready)
			browser.EvalString(t, `document.querySelectorAll("details").forEach((d) => { d.open = true; }); ""`)
			var bad []string
			js := fmtProbe(c.view, string(undefined))
			if err := json.Unmarshal([]byte(browser.EvalString(t, js)), &bad); err != nil {
				t.Fatal(err)
			}
			for _, b := range bad {
				t.Error(b)
			}
			browser.AssertClean(t)
		})
	}
}

func fmtProbe(view, undefined string) string { return fmt.Sprintf(unifiedProbe, view, undefined) }
