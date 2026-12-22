package webui_test

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/testutil/cdp"
)

// TestViewsRenderExpandedByDefault: no disclosure hides operator-relevant content behind a click
// (Insights evidence lives behind a drawer link, not a disclosure), and no view prints a SPEC section reference.
// The human-only parameter list is the one deliberate exception (SPEC §4.3): it is permanent, unreachable
// reference data, not something an operator needs on first read, so it folds behind its own count line.
func TestViewsRenderExpandedByDefault(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	gov := httptest.NewServer(newGovMockState().handler(t))
	defer gov.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)

	views := []struct{ name, url, ready string }{
		{"efficiency", gov.URL + "/#/efficiency", `[data-view="efficiency"] [data-metric]`},
		{"evolution", gov.URL + "/#/evolution", `[data-view="evolution"]`},
	}
	for _, v := range views {
		t.Run(v.name, func(t *testing.T) {
			browser.Navigate(t, v.url)
			browser.WaitSelector(t, v.ready)
			root := `document.querySelector('[data-view="` + v.name + `"]')`
			closed := browser.EvalString(t, `Array.from(`+root+`.querySelectorAll('details:not([data-forbidden-zone])')).filter((d) => !d.open).map((d) => d.querySelector('summary')?.textContent.trim()).join(' | ')`)
			if closed != "" {
				t.Errorf("collapsed by default: %s", closed)
			}
			if strings.Contains(browser.EvalString(t, root+`.textContent`), "SPEC §") {
				t.Errorf("%s view renders a SPEC § reference", v.name)
			}
		})
	}
}
