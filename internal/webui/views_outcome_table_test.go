package webui_test

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/teuet/teuet/internal/testutil/cdp"
)

// TestConfirmedItemSaysWhatHappened: the top of the page and its last stage translate the outcome L0 sent.
func TestConfirmedItemSaysWhatHappened(t *testing.T) {
	t.Parallel()
	b := cdp.Start(t, t.Context(), cdp.RequireChromium(t))
	for _, tc := range []struct {
		outcome       map[string]any
		en, zh, stage string
	}{
		{map[string]any{"kind": "reviewed"}, "done after review, no outside target", "评审通过即完成，没有外部目标", ""},
		{map[string]any{"kind": "seen"}, "done, seen by the L3, no separate review", "已完成，L3 已阅，未另行评审", ""},
		{map[string]any{"kind": "published", "version": "version-2"}, "published · version-2", "已发布 · version-2", ""},
		{map[string]any{"kind": "published"}, "published", "已发布", ""},
		{map[string]any{"kind": "operated"}, "done", "已完成", ""},
		{map[string]any{"kind": "merged"}, "Confirm · landed and confirmed", "确认 · 已落地并确认", "landed and confirmed"},
	} {
		f := newChangeDetailFixture()
		f.boardOverride = f.board()
		kr := f.boardOverride["lanes"].([]any)[0].(map[string]any)["key_results"].([]any)[0].(map[string]any)
		cell := cellOf("d-w9", "O4.KR1.W1", "Report by alice", "confirmed", "confirm", "passed", false, step("confirm", "passed", 1))
		cell["outcome"] = tc.outcome
		kr["rows"] = []any{cell}
		f.viewOverride = func(v map[string]any) {
			v["outcome"] = tc.outcome
			v["dossier"].(map[string]any)["state"] = "confirmed"
		}
		srv := f.startChange(t)
		for lang, want := range map[string]string{"en": tc.en, "zh": tc.zh} {
			b.Navigate(t, srv.URL+"/h.html?"+lang+"#/work")
			b.Eval(t, fmt.Sprintf(`localStorage.setItem("teuet.lang", %q)`, lang))
			b.Navigate(t, srv.URL+"/h.html?again="+lang+"#/work")
			b.Wait(t, `window.__detail`)
			b.Eval(t, `void window.__detail.openItem(window.__ctx, "O4.KR1.W1")`)
			b.Wait(t, `document.querySelector('[data-stage="confirm"] .ip-meta')?.textContent`)
			if got := b.EvalString(t, `document.querySelector(".ip-intro [data-phrase]").textContent.split(" · ").slice(0, -1).join(" · ")`); got != want {
				t.Errorf("%v in %s: top = %q, want %q", tc.outcome, lang, got, want)
			}
			if lang == "zh" {
				continue
			}
			if tc.stage != "" {
				want = tc.stage
			}
			if got := b.EvalString(t, `document.querySelector('[data-stage="confirm"] .ip-meta').textContent`); got != want {
				t.Errorf("%v: confirm stage = %q, want %q", tc.outcome, got, want)
			}
		}
	}
}

// TestReportTableStaysReadable: a table of long package names keeps every word whole and scrolls in its own box.
// TEUET_SCREENSHOT_DIR keeps the pictures.
func TestReportTableStaysReadable(t *testing.T) {
	t.Parallel()
	const report = "# Test report by alice\n\nbob ran the suites of every package.\n\n" +
		"| Package | Command | Notes | Result |\n|---|---|---|---|\n" +
		"| example.invalid/alice/project/internal/integration | `go test ./internal/integration/... -run TestPublishedVersion` | Runs the whole fleet against a fake publisher | pass |\n" +
		"| example.invalid/alice/project/internal/observability-exporter | `go vet ./internal/observability-exporter` | No findings | pass |\n" +
		"| integration | `internal/webui` | Pages at both widths | pass |\n"
	const list = `[{"path":"report.md","size":1,"sha256":"file-0","artifact_sha256":"file-0"}]`
	f := newChangeDetailFixture()
	f.viewOverride = func(v map[string]any) {
		v["no_target"] = true
		v["dossier"].(map[string]any)["delivery"].(map[string]any)["artifact_sha256"] = "bundle-sha"
		v["artifacts"] = []any{stageArtifact("bundle-sha", "bundle", int64(len(list)))}
	}
	srv := f.startArtifacts(t, map[string]string{"bundle-sha": "bundle\x001\x00" + list, "file-0": "other\x001\x00" + report})
	b := cdp.Start(t, t.Context(), cdp.RequireChromium(t))
	for _, width := range []int{1280, 390} {
		setViewport(t, b, width, 900, width == 390)
		b.Navigate(t, fmt.Sprintf("%s/h.html?w=%d#/work", srv.URL, width))
		b.Wait(t, `window.__detail`)
		b.Eval(t, `void window.__detail.openItem(window.__ctx, "O4.KR2.W8")`)
		b.Wait(t, `document.querySelector('[data-file="report.md"]')`)
		b.Click(t, `[data-file="report.md"] .ip-file-path`)
		b.Wait(t, `document.querySelector(".ip-doc-body .table")?.checkVisibility()`)
		// A word, or a whole span of inline code, that is drawn on more than one line is broken.
		if got := b.EvalString(t, `(() => {
			const table = document.querySelector(".ip-doc-body .table"), broken = [];
			const walk = document.createTreeWalker(table, NodeFilter.SHOW_TEXT);
			for (let n; (n = walk.nextNode());) for (const m of n.data.matchAll(n.parentElement.closest("code") ? /.+/g : /\S+/g)) {
				const r = document.createRange();
				r.setStart(n, m.index);
				r.setEnd(n, m.index + m[0].length);
				if (new Set([...r.getClientRects()].map((c) => Math.round(c.top))).size > 1) broken.push(m[0]);
			}
			return broken.join(", ");
		})()`); got != "" {
			t.Errorf("%d: broken words: %s", width, got)
		}
		for what, expr := range map[string]string{
			"the box scrolls":           `(() => { const w = document.querySelector(".ip-doc-body .table-wrap"); w.scrollLeft = 40; const moved = w.scrollLeft === 40; w.scrollLeft = 0; return moved && w.scrollWidth > w.clientWidth; })()`,
			"the page does not scroll":  `document.documentElement.scrollWidth <= innerWidth`,
			"the panel does not scroll": `(() => { const p = document.querySelector("[data-item-body]"); return p.scrollWidth <= p.clientWidth; })()`,
		} {
			if b.Eval(t, expr) != true {
				t.Errorf("%d: %s: false", width, what)
			}
		}
		if dir := os.Getenv("TEUET_SCREENSHOT_DIR"); dir != "" {
			b.Eval(t, `document.querySelector('[data-file="report.md"]').scrollIntoView()`)
			var shot struct{ Data string }
			b.Call(t, "Page.captureScreenshot", map[string]any{"format": "png"}, &shot)
			raw, err := base64.StdEncoding.DecodeString(shot.Data)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("report-table-%d.png", width)), raw, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
}
