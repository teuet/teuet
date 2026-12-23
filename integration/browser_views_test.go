package integration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

func TestM3BrowserViewsAndLiveWrites(t *testing.T) {
	t.Parallel()
	bin := cdp.RequireChromium(t)
	f := seedBrowserLedger(t)
	server := teamServer(t, api.Config{
		Service: f.l0, CAS: f.cas, Clock: f.clock, Outbox: f.db.(store.TeamDatabase), WebUI: webui.Handler(),
	})
	page := cdp.Start(t, t.Context(), bin)
	page.AllowBootstrap401(true)
	artifacts := t.TempDir()
	page.Call(t, "Browser.setDownloadBehavior", map[string]any{"behavior": "allow", "downloadPath": artifacts}, nil)
	page.Navigate(t, server.URL+"/#/now") // a legacy head: the shell lands on Work without a reload
	page.Wait(t, `document.querySelector('#login-token-input')`)
	page.SetInput(t, "#login-token-input", webToken)
	page.Click(t, "#modal-root form button[type=submit]")
	page.Wait(t, fmt.Sprintf(`document.querySelector('[data-principal-kind="human"][data-principal-id="%s"]')
		&& document.querySelector('#sse-label').innerText === 'Live stream' && location.hash === '#/work'`, owner.ID))
	page.AllowBootstrap401(false)
	equal(t, "session cookie is hidden from page scripts", page.Eval(t, `document.cookie`), "")
	var cookies struct {
		Cookies []struct {
			HTTPOnly bool
			SameSite string
		}
	}
	page.Call(t, "Network.getCookies", map[string]any{"urls": []string{server.URL}}, &cookies)
	equal(t, "browser session cookie count", len(cookies.Cookies), 1)
	equal(t, "session cookie HttpOnly", cookies.Cookies[0].HTTPOnly, true)
	equal(t, "session cookie SameSite", cookies.Cookies[0].SameSite, "Strict")

	for _, view := range []struct{ name, route string }{
		{"work", "work"},
		{"item", "work/" + f.dossier.Handle.Handle},
		{"activity", "activity"},
		{"decisions", "activity/decisions"},
		{"fleet", "fleet"},
		{"efficiency", "insights/efficiency"},
		{"evolution", "insights/evolution"},
	} {
		showBrowserView(t, page, view.route)
		switch view.name {
		case "work":
			// L0's objective order leads the tree, and the waiting item reads as waiting on its upstream.
			page.Wait(t, fmt.Sprintf(`document.querySelector('[data-section="tree"] > [data-key^="o:"]')?.dataset.key === 'o:%s'
				&& document.querySelector('[data-key="o:%s"] [data-key="w:%s"]')?.dataset.hl === 'waitingOn'`, f.m2Fleet.objective, f.objective.ID, f.waiter.ID))
		case "item":
			page.Wait(t, fmt.Sprintf(`document.querySelector('[data-item-panel] [data-ask="%s"]')
				&& document.querySelector('[data-item-panel] [data-stage="confirm"]').innerText.includes(%q)
				&& document.querySelector('[data-item-panel] [data-section="attempts"]').innerText.includes('wrong_approach')`, f.ask.ID, webQuestion))
			history := f.viewDossier(f.dossier.ID).IntentHistory
			equal(t, "intent revisions behind the diff", len(history), 2)
			page.Click(t, `[data-item-panel] [data-section="records"] [data-evidence]`) // the first record: intent revisions
			page.Wait(t, fmt.Sprintf(`['dossier.intent_revised', 'Review the initial candidate'].every(text =>
				document.querySelector('#evidence-drawer:not(.hidden) [data-event-id="%s"]')?.textContent.includes(text))`, history[1].EventID))
			page.Click(t, "#drawer-close")
			page.WaitSelector(t, "#evidence-drawer.hidden")
			page.Click(t, `[data-item-panel] [data-stage="work"] [data-evidence]`) // the delivery's artifact
			preview := fmt.Sprintf(`document.querySelector('#evidence-drawer:not(.hidden) [data-artifact-content="%s"]')`, f.log.SHA256)
			page.Wait(t, preview+`?.innerText.includes('[REDACTED_TOKEN]')`)
			if strings.Contains(page.EvalString(t, preview+`.innerText`), webToken) {
				t.Fatal("artifact preview disclosed the fixture token")
			}
			page.Click(t, "#drawer-close")
			page.WaitSelector(t, "#evidence-drawer.hidden")
		case "activity":
			// The conflict keeps both positions in its evidence inset, folded until opened.
			page.Wait(t, fmt.Sprintf(`[...document.querySelectorAll('[data-key="verdict:%s"] .pill-danger')].some(e => e.textContent === 'denied')
				&& document.querySelector('[data-section="conflicts-dissents"]')?.textContent.includes('Review raw evidence')`, f.delegated.ID))
		case "decisions":
			// The Ask and the open finding ride on their item, which L3 holds: nothing there is the owner's alone.
			page.Wait(t, fmt.Sprintf(`document.querySelector('[data-section="l3-handling"] [data-key="l3:%s"]')
				&& document.querySelector('[data-section="needs-you"] [data-queue]')
				&& !document.querySelector('[data-section="needs-you"] [data-attention-item]')`, f.dossier.ID))
		case "fleet":
			// K7: the missing quota reading is stated in words, never as its raw reason token.
			page.Wait(t, `document.querySelector('#view-root').innerText.includes('no credential pools reported')
				&& !document.querySelector('#view-root').innerText.includes('no_credential_pools')`)
		case "efficiency":
			// The audit pair, the dismissal counts (a fact strip without a metric hook) and a K7 reason.
			page.Wait(t, `document.querySelector('[data-audit-pair] [data-metric="audit_precision"]')
				&& document.querySelector('[data-audit-pair] [data-metric="audit_catch_rate"]')
				&& document.querySelector('[data-section="audit-health"] .fact-strip')
				&& document.querySelector('#view-root .reading-unavail-reason')`)
		case "evolution":
			page.Wait(t, fmt.Sprintf(`document.querySelector('[data-rule-id="old-review-rule"][data-deletion-candidate="true"]')
				&& ['replay', 'shadow', 'canary'].every(stage => document.querySelector('[data-proposal-id="%s"] [data-report="' + stage + '"]'))`, f.proposal.ID))
		}
		check(t, os.WriteFile(filepath.Join(artifacts, view.name+".png"), page.Screenshot(t), 0o600))
		page.AssertClean(t)
	}

	// Leave the browser on Work while a separate client commits an Ask on the waiting item. The Activity tab's
	// own count is the Needs-you read alone (never L3's), so what L3 holds is read straight from the attention
	// view instead.
	showBrowserView(t, page, "work")
	l3Held := func(n int) string {
		return fmt.Sprintf(`(async () => (await (await fetch('/api/v1/views/attention')).json()).l3.length === %d)()`, n)
	}
	page.Wait(t, l3Held(1))                                                                  // L3 already holds the seeded Ask's item
	page.Wait(t, `!document.querySelector('.nav-tab[data-view="activity"] .nav-tab-count')`) // nothing needs the owner yet
	page.Wait(t, fmt.Sprintf(`document.querySelector('[data-key="w:%s"]')`, f.waiter.ID))
	// Stamp the item's row and scroll, so the update below can prove it patched in place.
	page.Eval(t, fmt.Sprintf(`(() => {
		document.querySelector('#view-root').style.paddingBottom = '3000px';
		window.scrollTo(0, 40);
		window.__probe = { row: document.querySelector('[data-key="w:%s"]'), y: window.scrollY };
		window.__probe.row.__stamp = 'kept';
	})()`, f.waiter.ID))
	operator := teamClient(t, server, webToken)
	_, err := operator.OpenAsk(f.ctx(), kernel.AskRequest{
		Kind: domain.AskProductTradeoff, DossierIDs: []domain.ID{f.waiter.ID},
		Question: "Should the live release check continue?", Options: []string{"Approve", "Hold"},
	})
	check(t, err)
	// The live refresh was surgical: the same row now waits on a human, L3's held count moved (the Ask is a
	// product-tradeoff, which L3 still handles, never the owner), scroll untouched.
	page.Wait(t, `window.__probe.row.dataset.hl === 'needs'`)
	page.Wait(t, l3Held(2))
	equal(t, "item row node survived the live update", page.Eval(t, fmt.Sprintf(`window.__probe.row.isConnected
		&& window.__probe.row === document.querySelector('[data-key="w:%s"]') && window.__probe.row.__stamp === 'kept'`, f.waiter.ID)), any(true))
	equal(t, "scroll survived the live update", page.Eval(t, `window.scrollY === window.__probe.y && window.scrollY > 0`), any(true))
	page.Eval(t, `document.querySelector('#view-root').style.paddingBottom = ''`)
	// The live Ask's item joins what L3 holds.
	showBrowserView(t, page, "activity/decisions")
	page.Wait(t, fmt.Sprintf(`document.querySelector('[data-section="l3-handling"] [data-key="l3:%s"]')`, f.waiter.ID))

	page.Click(t, "#btn-export-snapshot")
	page.Wait(t, `document.querySelector('#toast-stack').innerText.includes('External snapshot exported')`)
	var snapshot []byte
	awaitM3(t, "the snapshot download", func() bool {
		downloads, err := filepath.Glob(filepath.Join(artifacts, "teuet-snapshot-*.json"))
		check(t, err)
		if len(downloads) != 1 {
			return false
		}
		snapshot, err = os.ReadFile(downloads[0])
		check(t, err)
		return len(snapshot) > 0
	})
	assertBrowserSnapshot(t, snapshot)
	page.AssertClean(t)
	pairedEvents(t, f.db)
}

// showBrowserView moves the page to route and waits until its destination (the route's head) is painted and current.
func showBrowserView(t *testing.T, page *cdp.Page, route string) {
	t.Helper()
	view := strings.SplitN(route, "/", 2)[0]
	page.Eval(t, fmt.Sprintf("location.hash = %q", "#/"+route))
	page.Wait(t, fmt.Sprintf(`document.querySelector('#view-root [data-view="%s"]')
		&& document.querySelector('.nav-tab[data-view="%s"][aria-current="page"]')`, view, view))
}

func assertBrowserSnapshot(t *testing.T, raw []byte) {
	t.Helper()
	fields := decodeJSON[map[string]json.RawMessage](t, raw)
	allow := strings.Fields("snapshot_version contract_version metric_def_ver generated_at redactions_made window confirmed_by_basis objectives dossiers primary diagnostic weight audit_health active_router_ver active_policy_ver active_rule_count node_health quota budget_remaining_usd")
	equal(t, "snapshot top-level field count", len(fields), len(allow))
	for _, name := range allow {
		if _, ok := fields[name]; !ok {
			t.Errorf("snapshot omitted %s", name)
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var snap domain.ExternalSnapshot
	check(t, decoder.Decode(&snap))
	equal(t, "snapshot schema", snap.SnapshotVersion, domain.SnapshotVersion)
	equal(t, "snapshot read contract", snap.ContractVersion, domain.ReadContractVersion)
	equal(t, "snapshot redaction count", snap.RedactionsMade, len(snapshotSentinels))
	for _, metrics := range [][]domain.MetricReading{
		snap.Primary, snap.Diagnostic, snap.Weight,
		{snap.AuditHealth.Precision, snap.AuditHealth.CatchRate, snap.AuditHealth.BlindSampleMissRate},
	} {
		for _, metric := range metrics {
			if len(metric.ObservationIDs)+len(metric.NamedDossiers)+len(metric.Evidence.EventIDs)+len(metric.Evidence.ArtifactHashes) != 0 {
				t.Errorf("snapshot metric %s includes internal evidence references", metric.Name)
			}
		}
	}
	if snap.AuditHealth.ColdStartEval != nil {
		t.Error("snapshot includes internal evaluation data")
	}
	for _, sentinel := range append(append([]string{}, snapshotSentinels...), relayedQuote, "Reviewed the redacted release evidence") {
		if bytes.Contains(raw, []byte(sentinel)) {
			t.Error("external snapshot leaked private fixture content")
		}
	}
	for _, marker := range []string{"[REDACTED_PATH]", "[REDACTED_HOST]", "[REDACTED_TOKEN]", "[REDACTED_EMAIL]"} {
		if !bytes.Contains(raw, []byte(marker)) {
			t.Errorf("external snapshot omitted redaction marker %q", marker)
		}
	}
}
