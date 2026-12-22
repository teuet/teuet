package webui_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
}

// TestFleetPoolNamesUnmangledAndNodeListsAllRuntimes: a pool id like "pool-node1-agy" or
// "pool-selftest-agy" must print unmangled (not shortID's generic last-8-chars slice, which turns
// "pool-node1-agy" into "-node1-agy" and prints "agy -node1-agy"). A node that serves more than one runtime
// (one runtime on the node record, a different one on one of its pools) lists every runtime it serves.
func TestFleetPoolNamesUnmangledAndNodeListsAllRuntimes(t *testing.T) {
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
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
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

	runtimes := browser.EvalString(t, `document.querySelector('[data-view="fleet"] .fleet-online .fleet-band-runtimes').textContent`)
	if !strings.Contains(runtimes, "claude-code") || !strings.Contains(runtimes, "agy") {
		t.Errorf("node runtimes = %q, want both claude-code (node record) and agy (its pools)", runtimes)
	}
}

// TestInsightsCostTableRowsSingleLineWithCoverageFootnote: an Attributable Cost rollup row stays on
// one line: the Objective's pill and title never wrap onto two lines, and a row with partial coverage marks its
// number with a short marker instead of squeezing a full sentence into the Total/Meta column, with one footnote
// under the table explaining the marker.
func TestInsightsCostTableRowsSingleLineWithCoverageFootnote(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	mock := newGovMockState()
	eff := mock.efficiency
	now := eff.AsOf
	measured := domain.BasisMeasured
	reading := func(v float64) domain.Reading[float64] {
		return domain.Reading[float64]{Value: ptrFloat(v), Basis: &measured, Freshness: &now}
	}
	unavail := domain.Unavailable[float64]("run cost not reported", now)

	eff.DossierCosts = []domain.DossierCostRow{
		{DossierID: "dos-1", Handle: "O4.KR1.W1", State: domain.DossierConfirmed, CostUSD: reading(255.21), MetaUSD: reading(10), RunCount: 2},
	}
	for i := 2; i <= 38; i++ {
		eff.DossierCosts = append(eff.DossierCosts, domain.DossierCostRow{
			DossierID: domain.ID(fmt.Sprintf("dos-%d", i)), Handle: fmt.Sprintf("O4.KR1.W%d", i), State: domain.DossierConfirmed, CostUSD: unavail, MetaUSD: unavail, RunCount: 1,
		})
	}
	goals := domain.GoalsView{ContractVersion: domain.ReadContractVersion, AsOf: now, DAG: func() []domain.DAGNode {
		var nodes []domain.DAGNode
		for i := 1; i <= 38; i++ {
			nodes = append(nodes, domain.DAGNode{DossierID: domain.ID(fmt.Sprintf("dos-%d", i)), Handle: fmt.Sprintf("O4.KR1.W%d", i), ObjectiveID: "obj-4", Goal: fmt.Sprintf("g%d", i)})
		}
		return nodes
	}(), Objectives: []domain.ObjectiveProgress{
		{Objective: domain.Objective{ID: "obj-4", Title: "A very long Objective title that would otherwise wrap the pill onto its own second line", Handle: domain.Handle{Handle: "O4"}}},
	}}

	inner := insightsServer(t, func(int) domain.EfficiencyView { return eff })
	mux := http.NewServeMux()
	mux.Handle("/", inner.Config.Handler)
	mux.HandleFunc("/api/v1/views/goals", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, http.StatusOK, goals) })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/insights/efficiency")
	browser.WaitSelector(t, `[data-table="objective-rollup"] tbody tr`)
	browser.AssertClean(t)

	// The row's own cells (pill+title, items, total, meta, share) all sit on one visual line.
	oneLine := browser.EvalString(t, `(() => { const row = document.querySelector('[data-objective-id="obj-4"]'); const tops = [...row.children].map((c) => Math.round(c.getBoundingClientRect().top)); return String(Math.max(...tops) - Math.min(...tops) < 4); })()`)
	if oneLine != "true" {
		t.Errorf("objective rollup row is not one line (title dropped below the pill)")
	}
	totalCell := browser.EvalString(t, `document.querySelector('[data-objective-id="obj-4"] td:nth-child(3)').textContent`)
	if len(totalCell) > 12 {
		t.Errorf("total cell text = %q, want a short marker (e.g. \"$255.21*\"), not a full sentence squeezed into the column", totalCell)
	}
	if !strings.Contains(totalCell, "255.21") {
		t.Errorf("total cell text = %q, want the measured $255.21 figure", totalCell)
	}

	footnote := browser.EvalString(t, `document.querySelector('[data-table="objective-rollup"]').closest('section').textContent`)
	if !strings.Contains(footnote, "measured cost") {
		t.Errorf("no footnote explaining the coverage marker found near the table; section text = %q", footnote)
	}
}
