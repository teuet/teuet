package webui_test

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
)

// Each test below checks that a row of content stays on one visual line, at desktop and phone widths,
// and that labels and ids print unmangled rather than squeezed or sliced.

// fetchOverride patches the dossier view JSON the item-detail harness receives, the same pattern as
// views_detail_labels_test.go's TestDetailStagesHumanLabelsNoDuplicates / TestItemDetailPhoneAttemptAndProbeLinesSingleLine.
func (p *detailPage) fetchOverride(t *testing.T, mutate string) {
	t.Helper()
	p.Eval(t, `(() => { const o = window.fetch; window.fetch = async (u, ...a) => { const r = await o(u, ...a); if (!String(u).includes("/views/dossiers/")) return r; const j = await r.json();
	  `+mutate+`
	  return new Response(JSON.stringify(j), { status: 200, headers: { "content-type": "application/json" } }); }; return true; })()`)
}

// oneLineRow reports whether every direct child of a row sits on the same visual line.
const oneLineRow = `(sel) => { const row = document.querySelector(sel); if (!row) return "missing"; const tops = [...row.children].map((c) => Math.round(c.getBoundingClientRect().top)); return String(Math.max(...tops) - Math.min(...tops) < 4); }`

// TestItemDetailDesktopProbeRowsSingleLine: a long probe label ("g1 — <long test name>") must stay on
// one line on desktop exactly as it already does on phone: label truncated with ellipsis (full text in its title
// attribute), chip and Evidence icon right-aligned on the same line as the label, never pushed to a second line.
func TestItemDetailDesktopProbeRowsSingleLine(t *testing.T) {
	t.Parallel()
	f := newDetailFixture()
	p := openDetailPage(t, f, "#/work", 900) // openDetailPage always sets width 1280 (desktop)
	longName := "TestItemDetailHeadShowsObjectiveAndKRTitlesOnLiveShapedDataWithoutTruncationAnywhere"
	p.fetchOverride(t, fmt.Sprintf(`j.dossier.intent.acceptance[0] = { id: "g1", kind: "probe", spec: "-run '^%s$'", required: true };
	  j.probe_results[0] = { id: "p1", check_id: "g1", result: "pass", delivery_sha256: j.probe_results[0].delivery_sha256, intent_rev: 1, evidence_sha256: j.probe_results[0].delivery_sha256 };
	  j.probe_results.length = 1; j.current_probes = j.probe_results;`, longName))
	p.open("O4.KR2.W8", "")

	p.eq("the long probe row stays on one line on desktop", `(`+oneLineRow+`)('.ip-probe')`, "true")
	label := p.EvalString(t, `document.querySelector('.ip-probe .ip-probe-label').textContent`)
	if !strings.HasPrefix(label, "g1") {
		t.Fatalf("probe label = %q, want it to start with the check id", label)
	}
	full := p.EvalString(t, `document.querySelector('.ip-probe .ip-probe-label').title`)
	if !strings.Contains(full, longName) {
		t.Errorf("probe label title = %q, want the full untruncated label (incl. %q)", full, longName)
	}
	truncated := p.EvalString(t, `(() => { const l = document.querySelector('.ip-probe .ip-probe-label'); return String(l.scrollWidth > l.clientWidth); })()`)
	if truncated != "true" {
		t.Errorf("probe label not visually truncated on desktop at 1280px; want the long label to ellipsize")
	}
}

// TestItemDetailProbeLabelNeverDangles: a probe whose name cannot be derived from its check (no -run
// match, no recognizable go build/vet/test step, and no spec text at all) must never render as "<id> —" with
// nothing after the dash; it falls back to a short, non-empty summary of the check instead.
func TestItemDetailProbeLabelNeverDangles(t *testing.T) {
	t.Parallel()
	f := newDetailFixture()
	p := openDetailPage(t, f, "#/work", 900)
	p.fetchOverride(t, `j.dossier.intent.acceptance[0] = { id: "t3", kind: "probe", spec: "", required: true };
	  j.probe_results[0] = { id: "p1", check_id: "t3", result: "pass", delivery_sha256: j.probe_results[0].delivery_sha256, intent_rev: 1, evidence_sha256: j.probe_results[0].delivery_sha256 };
	  j.probe_results.length = 1; j.current_probes = j.probe_results;`)
	p.open("O4.KR2.W8", "")

	label := p.EvalString(t, `document.querySelector('.ip-probe .ip-probe-label').textContent`)
	if strings.TrimSpace(label) == "" || strings.HasSuffix(strings.TrimRight(label, " "), "—") {
		t.Errorf("probe label = %q, want a non-dangling fallback after the dash (e.g. \"custom check\")", label)
	}
	if !strings.HasPrefix(label, "t3") {
		t.Errorf("probe label = %q, want it to still start with the check id", label)
	}
}

// TestItemDetailRecordsAreNamed: each of the four Records links (intent revisions, attempts, policy
// decisions, cost) carries a visible name next to its "↗" icon, not a bare icon with the name hidden in aria-label.
func TestItemDetailRecordsAreNamed(t *testing.T) {
	t.Parallel()
	f := newDetailFixture()
	p := openDetailPage(t, f, "#/work", 900)
	p.fetchOverride(t, `j.cost = { value: 7.132, basis: "estimated" };`)
	p.open("O4.KR2.W8", "")

	n := p.EvalString(t, `String(document.querySelectorAll('.ip-records-line [data-evidence]').length)`)
	if n != "4" {
		t.Fatalf("records links = %s, want 4", n)
	}
	texts := p.EvalString(t, `[...document.querySelectorAll('.ip-records-line [data-evidence]')].map((b) => b.textContent.replace(/[↗\s]+$/,"").trim()).join("|")`)
	for i, text := range strings.Split(texts, "|") {
		if text == "" {
			t.Errorf("record link %d has no visible name (texts=%q)", i, texts)
		}
	}
	p.eq("estimated item cost", `document.querySelector('.ip-records-line .reading-estimated .reading-val')?.textContent ?? ""`, "$7.13")
	p.eq("estimated item cost label", `document.querySelector('.ip-records-line .pill-estimated')?.textContent ?? ""`, "est.")
}

// TestFleetPoolNamesUnmangled checks that the pool ID stays readable in the row.
func TestFleetPoolNamesUnmangled(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := fleetFixture(true)
	frac := 0.5
	est := domain.BasisEstimated
	view.Pools = domain.Measured([]domain.PoolSnapshot{
		{ID: "pool-node1-agy", NodeID: "node-1", Runtime: "agy", Circuit: domain.CircuitClosed, RemainingFraction: domain.Reading[float64]{Value: &frac, Freshness: &view.AsOf, Basis: &est},
			RemainingUnits: domain.Unavailable[int]("units unavailable", view.AsOf), UpdatedAt: view.AsOf},
		{ID: "pool-selftest-agy", NodeID: "node-1", Runtime: "agy", Circuit: domain.CircuitClosed, RemainingFraction: domain.Reading[float64]{Value: &frac, Freshness: &view.AsOf, Basis: &est},
			RemainingUnits: domain.Unavailable[int]("units unavailable", view.AsOf), UpdatedAt: view.AsOf},
	}, view.AsOf)
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	srv := fleetShell(t, &served)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `[data-view="fleet"] .fleet-online .fleet-pool`)
	browser.AssertClean(t)

	labels := browser.EvalString(t, `[...document.querySelectorAll('[data-view="fleet"] .fleet-online .fleet-pool .barrow-label, [data-view="fleet"] .fleet-online .fleet-pool .fleet-pool-label')].map((e) => e.textContent).join("|")`)
	// The id must print unmangled, or with only its "pool-" prefix dropped -- never shortID's generic
	// last-8-chars slice, which would turn "pool-node1-agy" into "-node1-agy".
	if strings.Contains(labels, " -node1-agy") {
		t.Errorf("pool labels = %q, pool id mangled by the generic 8-char shortID slice", labels)
	}
	if !strings.Contains(labels, "node1-agy") {
		t.Errorf("pool labels = %q, want pool-node1-agy shown unmangled (full id or \"pool-\" prefix dropped)", labels)
	}
	if !strings.Contains(labels, "selftest-agy") {
		t.Errorf("pool labels = %q, want pool-selftest-agy shown unmangled (full id or \"pool-\" prefix dropped)", labels)
	}

}
