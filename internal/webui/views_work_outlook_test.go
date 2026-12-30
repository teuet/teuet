package webui_test

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestWorkKRHeaderShowsOutlook(t *testing.T) {
	t.Parallel()
	board := workBoard([]wObj{{title: "Ship the release", krs: []wKR{
		{title: "Verify the release", items: []wItem{{state: domain.DossierOpen}}},
		{title: "Publish the release", items: []wItem{{state: domain.DossierOpen}}},
	}}})
	for i, raw := range []string{
		`{"owner":"bob","eta_seconds":{"value":5400}}`,
		`{"owner":"alice","eta_seconds":{"unavailable":"{\"code\":\"kr_eta_no_wall_history\",\"tier\":\"M\"}"}}`,
	} {
		if err := json.Unmarshal([]byte(raw), &board.Lanes[0].KeyResults[i].Progress); err != nil {
			t.Fatal(err)
		}
	}
	h := newWorkShell(t, board)
	for _, width := range []int{1280, 390} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			browser, cancel := workBrowser(t)
			defer cancel()
			browser.Call(t, "Page.addScriptToEvaluateOnNewDocument", map[string]any{
				"source": `localStorage.setItem('teuet.lang', 'en')`,
			}, nil)
			setViewport(t, browser, width, 900, width == 390)
			browser.Navigate(t, h.srv.URL+"/#/work")
			browser.WaitSelector(t, `[data-view="work"] .kr-band`)
			assertHeader := func(i int, owner, eta string) {
				t.Helper()
				band := fmt.Sprintf(`document.querySelector('[data-kr-id="kr-1-%d"] .kr-band')`, i+1)
				js := fmt.Sprintf(`(() => {
					const band = %s;
					const outlook = band.querySelector('.kr-outlook');
					if (!outlook || !outlook.checkVisibility()) return false;
					const r = outlook.getBoundingClientRect();
					return r.left >= 0 && r.right <= innerWidth && outlook.scrollWidth <= outlook.clientWidth
						&& outlook.innerText.includes(%q) && outlook.innerText.includes(%q);
				})()`, band, owner, eta)
				if browser.Eval(t, js) != true {
					t.Errorf("header %d does not visibly show %q and %q", i+1, owner, eta)
				}
			}
			assertHeader(0, "Owner: bob", "ETA: 1h 30m")
			assertHeader(1, "Owner: alice", "ETA: no confirmed wall-time history for tier M")
			browser.Eval(t, `document.getElementById('btn-lang').click()`)
			browser.Wait(t, `document.querySelector('.kr-owner')?.innerText.includes('负责人')`)
			assertHeader(0, "负责人：bob", "预计耗时：1 小时 30 分钟")
			assertHeader(1, "负责人：alice", "预计耗时：M 级没有已确认工作的历史耗时")
			browser.AssertClean(t)
		})
	}
}
