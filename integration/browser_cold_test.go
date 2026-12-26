package integration

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

func TestColdPhoneViews(t *testing.T) {
	if os.Getenv("TEUET_PERF") != "1" {
		t.Skip("set TEUET_PERF=1 to measure the throttled phone")
	}
	testColdViews(t, true, "")
}

func TestColdViewTransferBudget(t *testing.T) {
	testColdViews(t, false, os.Getenv("TEUET_SCREENSHOTS"))
}

func testColdViews(t *testing.T, throttle bool, screenshots string) {
	bin := cdp.RequireChromium(t)
	f := seedBrowserLedger(t)
	const items, runsPerItem = 300, 10
	for i := range items {
		d := f.create(domain.DossierDraft{Intent: domain.IntentDraft{
			Goal: fmt.Sprintf("Check release component %03d", i+1),
		}})
		f.update(func(tx store.Tx) error {
			for j := range runsPerItem {
				at := f.clock.Now()
				id := f.ids.NewID()
				run := domain.Run{ID: id, DossierID: &d.ID, IntentRev: d.Intent.Rev, Role: domain.RunWorker,
					Runtime: m1Runtime, NodeID: "worker-node", LeaseEpoch: 1, QueuedAt: at, EndedAt: &at,
					Outcome: new(domain.RunSucceeded), Cost: new(float64(j+1) / 100), CostBasis: new(domain.BasisMeasured)}
				if err := tx.InsertRun(f.ctx(), run, f.event(domain.EventRunStarted, domain.EntityRun, id, &d.ID)); err != nil {
					return err
				}
			}
			return nil
		})
	}

	server, err := api.NewServer(api.Config{Service: f.l0, CAS: f.cas, Clock: f.clock, Outbox: f.db, WebUI: webui.Handler()})
	check(t, err)
	srv := httptest.NewUnstartedServer(server.Handler(api.TransportHTTP))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	login, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/api/v1/auth/session", nil)
	check(t, err)
	login.Header.Set("Authorization", "Bearer "+webToken)
	res, err := srv.Client().Do(login)
	check(t, err)
	res.Body.Close()
	cookies := res.Cookies()
	if res.StatusCode != http.StatusOK || len(cookies) != 1 {
		t.Fatalf("fixture login: %d, %d cookies", res.StatusCode, len(cookies))
	}

	if screenshots != "" {
		check(t, os.MkdirAll(screenshots, 0o755))
	}
	for _, view := range []struct {
		name, selector string
		maxRequests    int
		maxKiB         int
	}{
		{"work", ".w-row a.w-title", 19, 265},
		{"activity", ".feed-entry", 18, 240},
		{"fleet", ".fleet-sentence", 18, 230},
		{"insights", ".insights-body [data-verdict]", 19, 265},
	} {
		t.Run(view.name, func(t *testing.T) {
			page := cdp.Start(t, t.Context(), bin)
			page.Call(t, "Network.setCacheDisabled", map[string]any{"cacheDisabled": true}, nil)
			page.Call(t, "Security.enable", nil, nil)
			page.Call(t, "Security.setIgnoreCertificateErrors", map[string]any{"ignore": true}, nil)
			page.Call(t, "Network.setCookie", map[string]any{
				"url": srv.URL, "name": cookies[0].Name, "value": cookies[0].Value,
				"httpOnly": true, "secure": true, "sameSite": "Strict",
			}, nil)
			viewport := func(width, height int) {
				page.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{
					"width": width, "height": height, "deviceScaleFactor": 1, "mobile": width == 390,
				}, nil)
			}
			viewport(390, 844)
			if throttle {
				page.Call(t, "Emulation.setCPUThrottlingRate", map[string]any{"rate": 4}, nil)
				page.Call(t, "Network.emulateNetworkConditions", map[string]any{"offline": false, "latency": 150,
					"downloadThroughput": 1_600_000 / 8, "uploadThroughput": 750_000 / 8, "connectionType": "cellular4g",
				}, nil)
			}
			ready := "true"
			if throttle {
				ready = "performance.now()"
			}
			page.Call(t, "Page.enable", nil, nil)
			page.Call(t, "Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": fmt.Sprintf(`(() => {
				// Match the ledger's test clock for date filters and relative labels.
				// Navigation, network and frame timings keep their real clocks.
				const WallClock = Date;
				const offset = %d - WallClock.now();
				window.Date = class extends WallClock {
					constructor(...args) { super(...(args.length ? args : [Date.now()])); }
					static now() { return WallClock.now() + offset; }
				};
				const measure = () => {
					for (const el of document.querySelectorAll(%q)) {
						const rect = el.getBoundingClientRect();
						if (el.textContent.trim() && el.checkVisibility({opacityProperty:true, visibilityProperty:true})
							&& rect.width > 0 && rect.height > 0 && rect.top < innerHeight && rect.bottom > 0) {
							// The next frame runs after the frame with viewport-visible content.
							requestAnimationFrame(() => { window.mainPaint = %s });
							return;
						}
					}
					requestAnimationFrame(measure);
				};
				requestAnimationFrame(measure);
			})()`, f.clock.Now().Add(time.Minute).UnixMilli(), "#view-root "+view.selector, ready)}, nil)

			address := srv.URL + "/#/" + view.name
			page.Navigate(t, address)
			page.Wait(t, `document.querySelector('#sse-dot.pulse-live')`)
			page.Wait(t, `window.mainPaint`)
			page.Eval(t, "document.fonts.ready.then(() => true)")
			count, bytes := page.NetworkTransfer(t)
			if throttle {
				logColdPhoneTiming(t, page, count, bytes)
			} else {
				t.Logf("%d encoded bytes, %d requests", bytes, count)
				maxBytes := view.maxKiB * 1024
				if count > view.maxRequests || bytes > maxBytes {
					t.Errorf("cold open: %d requests and %d bytes, budget %d requests and %d bytes", count, bytes, view.maxRequests, maxBytes)
				}
			}
			if screenshots != "" {
				for _, width := range []int{390, 1280} {
					height := 900
					if width == 390 {
						height = 844
					}
					viewport(width, height)
					for _, lang := range []string{"en", "zh"} {
						for _, theme := range []string{"light", "dark"} {
							page.Eval(t, fmt.Sprintf(`localStorage.setItem("teuet.lang", %q); localStorage.setItem("teuet.theme", %q)`, lang, theme))
							page.Navigate(t, address)
							page.Wait(t, fmt.Sprintf(`window.mainPaint && document.documentElement.lang.startsWith(%q)
								&& document.documentElement.dataset.theme === %q`, lang, theme))
							page.Eval(t, "document.fonts.ready.then(() => true)")
							name := fmt.Sprintf("%s-%d-%s-%s.png", view.name, width, lang, theme)
							check(t, os.WriteFile(filepath.Join(screenshots, name), page.Screenshot(t), 0o644))
						}
					}
				}
			}
			page.AssertClean(t)
		})
	}
}

func logColdPhoneTiming(t *testing.T, page *cdp.Page, count, bytes int) {
	t.Helper()
	timing := page.Eval(t, `(() => {
		const paint = window.mainPaint;
		const documentEnd = Math.min(paint, performance.getEntriesByType("navigation")[0].responseEnd);
		// These startup requests can overlap. Use the last response before paint as
		// the boundary, so their durations are not added together.
		const startup = performance.getEntriesByType("resource")
			.filter(r => /^\/(startup\.js|portal\.css|api\/v1\/(auth\/me|views\/(board|team|now|goals|efficiency)))$/.test(new URL(r.name).pathname)
				&& r.responseEnd >= documentEnd && r.responseEnd <= paint)
			.sort((a, b) => b.responseEnd - a.responseEnd)[0];
		const startupEnd = startup?.responseEnd ?? documentEnd;
		const phases = [
			["document fetch", documentEnd],
			[startup ? "startup requests (last response " + new URL(startup.name).pathname + ")" : "startup requests", startupEnd - documentEnd],
			["browser work after startup responses", paint - startupEnd],
		];
		const [phase, ms] = phases.reduce((largest, next) => next[1] > largest[1] ? next : largest);
		return {paint, phase, ms};
	})()`).(map[string]any)
	t.Logf("%.0f ms to main content, %d encoded bytes, %d requests; largest measured phase: %s (%.0f ms)",
		timing["paint"], bytes, count, timing["phase"], timing["ms"])
}
