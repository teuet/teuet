package webui_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

// startArtifacts serves the fixture with these artifacts, and its page under the CSP the server sends.
func (f *changeDetailFixture) startArtifacts(t *testing.T, artifacts map[string]string) *httptest.Server {
	t.Helper()
	fixture := f.startChange(t).Config.Handler
	shell := httptest.NewRecorder()
	webui.Handler().ServeHTTP(shell, httptest.NewRequest(http.MethodGet, "/", nil))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if body, ok := artifacts[strings.TrimPrefix(r.URL.Path, "/api/v1/artifacts/")]; ok {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte(body))
			return
		}
		if r.URL.Path == "/h.html" {
			w.Header().Set("Content-Security-Policy", shell.Header().Get("Content-Security-Policy"))
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(detailHarnessHTML))
			return
		}
		fixture.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestBundleFilesOpenInTheItemPage covers an item without a repository: its delivered files are listed first, open in
// the page or are saved without their frame, and the page names no merge. The page carries the CSP the server sends.
func TestBundleFilesOpenInTheItemPage(t *testing.T) {
	t.Parallel()
	var picture bytes.Buffer
	if err := png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 1600, 300))); err != nil {
		t.Fatal(err)
	}
	wide := strings.Repeat("wide", 100)
	const script = `<script>window.__ran = true</script><img src="x" onerror="window.__ran = true">`
	contents := []struct{ path, body string }{
		{"docs/report.md", "# Report by alice\n\n    # indented\n\n| Name | Result |\n|---|:-:|\n| bob | **pass** a\\|b |\n| " + wide + " | open |\n\n" + script + "\n\n[bad](javascript:window.__ran=true)\n"},
		{"notes.txt", script + wide},
		{"chart.png", picture.String()},
		{"data.bin", "\x00\x01\xff\xfe"},
		{"page.html", script},
		{"icon.svg", `<svg xmlns="http://www.w3.org/2000/svg"><script>window.__ran = true</script></svg>`},
		{"edge.txt", strings.Repeat("a", 512<<10)},
		{"long.txt", strings.Repeat("a", 512<<10+1)},
	}
	const bundleSHA = "bundle-sha"
	files := []map[string]any{}
	artifacts := map[string]string{}
	for i, c := range contents {
		sha := fmt.Sprintf("file-%d", i)
		files = append(files, map[string]any{"path": c.path, "size": len(c.body), "sha256": sha, "artifact_sha256": sha})
		artifacts[sha] = "other\x001\x00" + c.body
	}
	list, err := json.Marshal(files)
	if err != nil {
		t.Fatal(err)
	}
	artifacts[bundleSHA] = "bundle\x001\x00" + string(list)
	artifacts["file-1"] = contents[1].body // the artifact route may already have cut the frame

	f := newChangeDetailFixture()
	f.changeByID["d-w8"] = map[string]any{"closeout": map[string]any{"changed": "Wrote the report."}}
	var operation atomic.Bool
	f.viewOverride = func(v map[string]any) {
		d := v["dossier"].(map[string]any)
		if d["id"] != "d-w8" {
			return
		}
		v["no_target"] = !operation.Load()
		if operation.Load() {
			v["operation"] = map[string]any{"place": "example.invalid/notes", "state": "outcome_unknown"}
		}
		d["delivery"].(map[string]any)["artifact_sha256"] = bundleSHA
		v["artifacts"] = []any{stageArtifact(bundleSHA, "bundle", int64(len(list)))}
	}
	srv := f.startArtifacts(t, artifacts)

	b := cdp.Start(t, t.Context(), cdp.RequireChromium(t))
	for _, width := range []int{390, 1280} {
		b.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": 900, "deviceScaleFactor": 1, "mobile": width == 390}, nil)
		b.Navigate(t, fmt.Sprintf("%s/h.html?w=%d#/work", srv.URL, width))
		b.Wait(t, `window.__detail`)
		b.Eval(t, `(() => {
			window.__blobs = []; window.__saved = [];
			const create = URL.createObjectURL.bind(URL);
			URL.createObjectURL = (blob) => { window.__blobs.push(blob); return create(blob); };
			HTMLAnchorElement.prototype.click = function () { window.__saved.push({ name: this.download, blob: window.__blobs.at(-1) }); };
			window.__file = (path) => document.querySelector('[data-file="' + path + '"]');
			window.__noScroll = () => { const p = document.querySelector("[data-item-body]"); return document.documentElement.scrollWidth <= innerWidth && p.scrollWidth <= p.clientWidth; };
			window.__detail.openItem(window.__ctx, "O4.KR2.W8");
		})()`)
		b.Wait(t, `document.querySelectorAll("[data-file]").length === 8`)
		if got := b.EvalString(t, `document.querySelector(".ip-intro").nextElementSibling.dataset.section`); got != "files" {
			t.Errorf("%d: first evidence section = %q, want files", width, got)
		}
		if got := b.EvalString(t, `__file("data.bin").textContent`); !strings.Contains(got, "data.bin") || !strings.Contains(got, "4 B") {
			t.Errorf("%d: row does not name path and size: %q", width, got)
		}
		for _, path := range []string{"docs/report.md", "notes.txt", "chart.png", "edge.txt"} {
			b.Click(t, fmt.Sprintf(`[data-file=%q] .ip-file-path`, path))
			b.Wait(t, fmt.Sprintf(`__file(%q).querySelector(".ip-file-view").checkVisibility()`, path))
		}
		b.Wait(t, `__file("chart.png").querySelector("img").naturalWidth === 1600`)
		for what, expr := range map[string]string{
			"formatted report":   `(() => { const r = __file("docs/report.md"); return r.querySelector("h1").textContent === "Report by alice" && r.querySelectorAll("th").length === 2 && r.querySelectorAll("tbody tr").length === 2 && r.querySelector("td strong").textContent === "pass" && r.querySelector("tbody tr").cells[1].textContent === "pass a|b"; })()`,
			"text as text":       `__file("notes.txt").querySelector("pre").textContent.startsWith("<script>")`,
			"no file markup":     `!document.querySelector(".ip-files script, .ip-files a, .ip-files [onerror]")`,
			"script did not run": `window.__ran === undefined`,
			"no page scroll":     `__noScroll()`,
			"no merge stage":     `!document.querySelector('[data-stage="merge"]').checkVisibility()`,
			"no target line":     `document.querySelector("[data-no-target]").textContent === "No outside target: the item ends with its review and checks."`,
			"nothing saved yet":  `__saved.length === 0`,
		} {
			if b.Eval(t, expr) != true {
				t.Errorf("%d: %s: false", width, what)
			}
		}
		for i, path := range []string{"data.bin", "page.html", "icon.svg", "long.txt"} {
			b.Click(t, fmt.Sprintf(`[data-file=%q] .ip-file-path`, path))
			b.Wait(t, fmt.Sprintf(`__saved.length === %d`, i+1))
			if b.Eval(t, fmt.Sprintf(`__saved.at(-1).name === %[1]q && !__file(%[1]q).querySelector(".ip-file-view").checkVisibility()`, path)) != true {
				t.Errorf("%d: %s was not a plain download", width, path)
			}
		}
		b.Click(t, `[data-file="docs/report.md"] .ip-artifact-dl`)
		b.Wait(t, `__saved.length === 5`)
		if got := b.EvalString(t, `__saved[4].blob.text().then((text) => __saved[4].name + ":" + text)`); got != "report.md:"+contents[0].body {
			t.Errorf("%d: saved report = %q", width, got)
		}
		if got := b.EvalString(t, `__saved[0].blob.arrayBuffer().then((b) => [...new Uint8Array(b)].join())`); got != "0,1,255,254" {
			t.Errorf("%d: saved binary = %s", width, got)
		}
		// An item with a repository keeps its merge stage in the same panel.
		b.Eval(t, `window.__detail.openItem(window.__ctx, "O4.KR2.W9")`)
		b.Wait(t, `document.querySelector('[data-stage="merge"]').checkVisibility() && !document.querySelector("[data-no-target], .ip-files")`)
	}
	b.Eval(t, `localStorage.setItem("teuet.lang", "zh")`)
	b.Navigate(t, srv.URL+"/h.html?zh#/work")
	b.Wait(t, `window.__detail`)
	b.Eval(t, `void window.__detail.openItem(window.__ctx, "O4.KR2.W8")`)
	b.Wait(t, `document.querySelector("[data-no-target]")?.textContent === "没有外部目标：该条目在评审和检查后结束。"`)

	// An operation names its place and state right after the worker and has no merge stage.
	operation.Store(true)
	b.Eval(t, `localStorage.setItem("teuet.lang", "en")`)
	b.Navigate(t, srv.URL+"/h.html?operation#/work")
	b.Wait(t, `window.__detail`)
	b.Eval(t, `void window.__detail.openItem(window.__ctx, "O4.KR2.W8")`)
	b.Wait(t, `document.querySelector('[data-stage="work"] + [data-operation]')?.textContent === "Operation on example.invalid/notes: may have happened, needs your answer" &&
		!document.querySelector('[data-stage="merge"]').checkVisibility() && !document.querySelector("[data-no-target]")`)
}

// TestPublishStageIsNamed: the page and the row of an item for an external place call the merge stage by the name L0
// sent, and the page shows the whole version at the place.
func TestPublishStageIsNamed(t *testing.T) {
	t.Parallel()
	f := newChangeDetailFixture()
	f.viewOverride = func(v map[string]any) {
		if v["dossier"].(map[string]any)["id"] != "d-w8" {
			return
		}
		v["merge_name"] = "publish"
		v["side_effects"] = []any{map[string]any{
			"op_id": "op-1", "action": "merge", "target": "example.invalid/alice/notes", "state": "committed", "result_ref": "version-12", "irreversible": true,
		}}
	}
	srv := f.startChange(t)
	b := cdp.Start(t, t.Context(), cdp.RequireChromium(t))
	b.Navigate(t, srv.URL+"/h.html#/work")
	b.Wait(t, `window.__detail`)
	b.Eval(t, `window.__detail.openItem(window.__ctx, "O4.KR2.W8")`)
	b.Wait(t, `document.querySelector('[data-stage="merge"] .ip-word')?.textContent === "Publish"`)
	if got := b.EvalString(t, `document.querySelector('[data-stage="merge"]').textContent`); !strings.Contains(got, "Published to example.invalid/alice/notes as version-12") {
		t.Errorf("publish stage = %q", got)
	}
	b.Eval(t, `(() => { import("/lib/tree.js?v=`+webui.AssetsVersion()+`").then((m) => { window.__tree = m; }); })()`)
	b.Wait(t, `window.__tree`)
	row := `{ state: "running", headline: { stage: "merge", status: "running", waiting_on: "none", blocked_by: []%s } }`
	if got := b.EvalString(t, `__tree.phrase(`+fmt.Sprintf(row, `, name: "publish"`)+`)`); !strings.Contains(got, "Publish") {
		t.Errorf("row of a publication = %q", got)
	}
	if got := b.EvalString(t, `__tree.phrase(`+fmt.Sprintf(row, "")+`)`); !strings.Contains(got, "Merge") {
		t.Errorf("row of a merge = %q", got)
	}
}

// TestEachRepositoryHasALine: the item page says for every repository of an item over several how far it is.
func TestEachRepositoryHasALine(t *testing.T) {
	t.Parallel()
	f := newChangeDetailFixture()
	f.viewOverride = func(v map[string]any) {
		if v["dossier"].(map[string]any)["id"] == "d-w8" {
			v["repositories"] = []any{
				map[string]any{"repo_id": "repo-1", "name": "alice", "state": "landed", "ref": "0123abcd"},
				map[string]any{"repo_id": "repo-2", "name": "bob", "state": "closed", "ref": "change-2", "reason": "needs a <b>test</b>"},
			}
		}
	}
	srv := f.startChange(t)
	b := cdp.Start(t, t.Context(), cdp.RequireChromium(t))
	b.Navigate(t, srv.URL+"/h.html#/work")
	b.Wait(t, `window.__detail`)
	b.Eval(t, `window.__detail.openItem(window.__ctx, "O4.KR2.W8")`)
	b.Wait(t, `[...document.querySelectorAll("[data-repository]")].map((line) => line.textContent).join("|") ===
		"alice · landed · 0123abcd|bob · closed · change-2 · needs a <b>test</b>"`)
	b.Eval(t, `window.__detail.openItem(window.__ctx, "O4.KR2.W9")`)
	b.Wait(t, `!document.querySelector("[data-repository]")`)
}
