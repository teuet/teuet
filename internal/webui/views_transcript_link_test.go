package webui_test

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
)

// Build lists each run of the round; the current one is the second row.
const currentRunRow = `[data-stage="work"] .ip-stage-body > .ip-row:nth-of-type(2)`

const currentAttemptTranscript = `.ip-attempts [data-attempt="2"] [data-evidence]`

const currentTranscriptHash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func openCurrentRun(t *testing.T, kind, scan string, width int) *detailPage {
	t.Helper()
	f := newDetailFixture()
	f.kind = kind
	p := openDetailPage(t, f, "#/work", 900)
	p.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": 900, "deviceScaleFactor": 1, "mobile": false}, nil)
	p.Eval(t, fmt.Sprintf(`(() => {
		const fetchOriginal = window.fetch;
		window.fetch = async (url, ...args) => {
			const response = await fetchOriginal(url, ...args);
			if (!String(url).includes("/views/dossiers/")) return response;
			const view = await response.json();
			const current = view.runs[0];
			const previous = { ...current, id: "run-previous", outcome: "failed",
				queued_at: "2026-12-15T06:00:00Z", leased_at: "2026-12-15T06:00:00Z", ended_at: "2026-12-15T06:10:00Z" };
			view.runs.unshift(previous);
			const log = (sha256, secret_scan) => ({ type: "log", sha256, secret_scan, size: 100 });
			const previousLog = log("b".repeat(64), "clean");
			const artifacts = [...view.artifacts];
			const scan = %q;
			const attempt = view.attempts.at(-1);
			attempt.run_ids = [current.id];
			if (scan) {
				const currentLog = log(%q, scan);
				artifacts.push(currentLog);
				view.artifacts.push(currentLog);
				attempt.artifact_hashes.push(currentLog.sha256);
			}
			view.stage_artifacts = [
				{ stage: "work", run_id: previous.id, artifacts: [previousLog] },
				{ stage: "work", run_id: current.id, artifacts },
			];
			view.artifacts.push(previousLog);
			view.attempts.unshift({ attempt_no: 1, run_ids: [previous.id], artifact_hashes: [previousLog.sha256] });
			return new Response(JSON.stringify(view), { headers: { "content-type": "application/json" } });
		};
	})()`, scan, currentTranscriptHash))
	p.open("O4.KR2.W8", "work")
	return p
}

func TestCurrentRunRowLinksTranscript(t *testing.T) {
	t.Parallel()
	for _, width := range []int{1280, 390} {
		t.Run(strconv.Itoa(width), func(t *testing.T) {
			for _, scan := range []string{"clean", "redacted"} {
				t.Run(scan, func(t *testing.T) {
					p := openCurrentRun(t, "human", scan, width)
					const selector = currentRunRow + ` button.ip-record`
					const transcript = `document.querySelector('` + selector + `')`
					if !p.Eval(t, `Boolean(`+transcript+`?.checkVisibility())`).(bool) {
						t.Fatal("current transcript control is missing or hidden")
					}
					p.eq("transcript control label", `document.querySelector('`+selector+` .ip-record-label')?.textContent ?? ""`, "Transcript")

					point := p.Eval(t, `(() => {
				const button = `+transcript+`;
				button.scrollIntoView({ block: "center", behavior: "instant" });
				const rect = button.getBoundingClientRect();
				return { x: rect.x + rect.width / 2, y: rect.y + rect.height / 2 };
			})()`).(map[string]any)
					for _, event := range []string{"mousePressed", "mouseReleased"} {
						p.Call(t, "Input.dispatchMouseEvent", map[string]any{
							"type": event, "button": "left", "clickCount": 1, "x": point["x"], "y": point["y"],
						}, nil)
					}
					p.eq("opens the current run's uploaded log", `JSON.stringify(window.__opened.at(-1) ?? null)`,
						fmt.Sprintf(`{"sha":%q,"title":"Transcript"}`, currentTranscriptHash))
					p.Eval(t, `window.__opened.length = 0; document.querySelector('`+currentAttemptTranscript+`').click()`)
					p.eq("current attempt opens the same log", `JSON.stringify(window.__opened.at(-1))`,
						fmt.Sprintf(`{"sha":%q,"title":"Transcript"}`, currentTranscriptHash))
					p.Eval(t, `document.querySelector('.ip-attempts [data-attempt="1"] [data-evidence]').click()`)
					p.eq("previous attempt opens its own log", `window.__opened.at(-1).sha`, strings.Repeat("b", 64))
				})
			}
		})
	}
}

func TestNoTranscriptNoBrokenLink(t *testing.T) {
	t.Parallel()
	for _, width := range []int{1280, 390} {
		t.Run(strconv.Itoa(width), func(t *testing.T) {
			for _, tc := range []struct {
				name, kind, scan string
			}{
				{"absent", "human", ""},
				{"viewer", "viewer", "clean"},
				{"blocked", "human", "blocked"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					p := openCurrentRun(t, tc.kind, tc.scan, width)
					p.eq("no transcript link", `String(!!document.querySelector('`+currentRunRow+` button.ip-record'))`, "false")
					p.eq("muted transcript note", `document.querySelector('`+currentRunRow+` .muted')?.textContent ?? ""`, "no transcript yet")
					p.eq("no current attempt transcript control",
						`String(!!document.querySelector('`+currentAttemptTranscript+`'))`, "false")
					p.eq("unrelated diff evidence remains",
						`String(!!document.querySelector('[data-artifacts="work"] [data-artifact] a[download]'))`, "true")
					p.eq("no current log control in the artifact list",
						`String(!!document.querySelector('[data-artifact="`+currentTranscriptHash+`"] [data-evidence]'))`, "false")
				})
			}
		})
	}
}
