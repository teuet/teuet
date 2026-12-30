package webui_test

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
)

// TestHeldReviewNamesVendor: a review or audit held back for another vendor says so on its stage and on
// the row in the Work tree; one that is only queued, or runs, does not. TEUET_SCREENSHOT_DIR keeps the pictures.
func TestHeldReviewNamesVendor(t *testing.T) {
	t.Parallel()
	const vendor = "alice"
	// The first item's review and the second item's audit have the given status and wait; the third is only queued.
	board := func(status domain.PipelineStatus, vendor string) domain.BoardView {
		view := workBoard([]wObj{{title: "Reviews by another vendor", krs: []wKR{{title: "Held reviews", items: []wItem{
			{state: domain.DossierDelivered, title: "Review waits"},
			{state: domain.DossierDelivered, title: "Audit waits"},
			{state: domain.DossierDelivered, title: "Review is queued"},
		}}}}})
		rows := view.Lanes[0].KeyResults[0].Rows
		for i := range rows {
			rows[i].Pipeline[1].Status = domain.PipelinePassed
		}
		rows[1].Pipeline[2].Status = domain.PipelinePassed
		for i, at := range []int{2, 3} {
			rows[i].Pipeline[at].Status, rows[i].Pipeline[at].OtherVendorThan = status, vendor
		}
		for i := range rows {
			rows[i].Headline = headlineOf(rows[i].State, rows[i].NeedsHuman, rows[i].Pipeline, domain.WaitNone)
		}
		// A check queued beside the held review leaves Verify pending; the kernel keeps the headline on the review.
		rows[0].Pipeline[1].Status = domain.PipelinePending
		view.Status = nil // the strip has a test of its own
		return view
	}
	held := board(domain.PipelinePending, vendor)
	h := newWorkShellWith(t, held, false)
	browser, cancel := workBrowser(t)
	defer cancel()

	for lang, want := range map[string]struct{ held, queued, noPool, node, limit string }{
		"en": {"Waiting for a reviewer of another vendor than alice", "Not reached yet.", "no credential pool available", "Waiting for a node", "Limit of 2 on node/bob set by alice"},
		"zh": {"等待 alice 以外厂商的审阅者", "尚未到达此阶段。", "没有可用的凭据资源池", "等待节点", "alice 为 node/bob 设置的上限为 2"},
	} {
		for _, width := range []int{1280, 390} {
			name := fmt.Sprintf("%s-%d", lang, width)
			eq := func(what, js, want string) {
				t.Helper()
				if got := browser.EvalString(t, js); got != want {
					t.Errorf("%s: %s = %q, want %q", name, what, got, want)
				}
			}
			fits := func(what, selector string) {
				t.Helper()
				if browser.Eval(t, fmt.Sprintf(`(() => { const e = document.querySelector(%q);
					return e.scrollWidth <= e.clientWidth && document.documentElement.scrollWidth <= innerWidth; })()`, selector)) != true {
					t.Errorf("%s: %s overflows", name, what)
				}
			}
			shoot := func(what string) {
				dir := os.Getenv("TEUET_SCREENSHOT_DIR")
				if dir == "" {
					return
				}
				var shot struct{ Data string }
				browser.Call(t, "Page.captureScreenshot", map[string]any{"format": "png"}, &shot)
				raw, err := base64.StdEncoding.DecodeString(shot.Data)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("held-%s-%s.png", what, name)), raw, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			phrase := func(item int) string {
				return fmt.Sprintf(`.w-row[data-key="w:d-O1.KR1.W%d"] .w-phrase`, item)
			}
			text := func(selector string) string {
				return fmt.Sprintf(`(document.querySelector(%q)?.textContent ?? "")`, selector)
			}

			h.serve(held)
			setViewport(t, browser, width, 900, width == 390)
			browser.Navigate(t, h.srv.URL+"/?"+name+"#/work")
			browser.Eval(t, fmt.Sprintf(`localStorage.setItem("teuet.lang", %q)`, lang))
			browser.Navigate(t, h.srv.URL+"/?again="+name+"#/work")
			// The page may first paint the board it kept from the previous visit.
			browser.Wait(t, fmt.Sprintf(`%s === %q`, text(phrase(1)), want.held))
			for _, item := range []int{1, 2} {
				eq("row", text(phrase(item)), want.held)
				fits("row", phrase(item))
			}
			eq("queued row names no vendor", fmt.Sprintf(`String(%s.includes("alice"))`, text(phrase(3))), "false")
			shoot("tree")

			// The wait of an item, as the ledger states it, reads the same; other reasons keep their text.
			for reason, want := range map[string]string{
				dispatch.VendorWaitPrefix + vendor: want.held,
				"no_pool":                          want.noPool,
				"":                                 want.node,
			} {
				eq(fmt.Sprintf("wait %q", reason), fmt.Sprintf(`import(%q).then((m) =>
					m.waitDetailText({ waiting_on: "node", detail: { token: %q } }))`, bundledModuleURL(t, browser, "/lib/components.js"), reason), want)
			}

			eq("machine limit", fmt.Sprintf(`import(%q).then((m) =>
                m.waitDetailText({ waiting_on: "none", detail: { token: "limit:node/bob:2", ref: "alice" } }))`, bundledModuleURL(t, browser, "/lib/components.js")), want.limit)
			eq("held effect", fmt.Sprintf(`import(%q).then((m) => String(
				m.waitDetailText({ waiting_on: "none", detail: { token: "an answer", held_predicate: "an answer" } }).endsWith("an answer")))`, bundledModuleURL(t, browser, "/lib/components.js")), "true")

			open := func(item int, stage, want string) {
				t.Helper()
				browser.Eval(t, fmt.Sprintf(`void (location.hash = "#/work/O1.KR1.W%d")`, item))
				browser.Wait(t, fmt.Sprintf(`document.querySelector('[data-item-panel][data-handle="O1.KR1.W%d"] .ip-goal-text') && document.querySelector('[data-stage="%s"] .ip-meta').textContent`, item, stage))
				eq(stage+" stage", text(`[data-stage="`+stage+`"] .ip-meta`), want)
				fits("panel", "[data-item-body]")
			}
			open(3, "review", want.queued)
			open(2, "audit", want.held)
			open(1, "review", want.held)
			shoot("item")

			h.serve(board(domain.PipelineRunning, ""))
			h.push()
			browser.Wait(t, `document.querySelector('[data-item-panel] [data-stage="review"]').dataset.status === "running"`)
			browser.Wait(t, fmt.Sprintf(`!document.body.textContent.includes(%q)`, want.held))
		}
	}
	browser.AssertClean(t)
}
