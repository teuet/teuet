package webui_test

import (
	"regexp"
	"strings"
	"testing"
)

// extractFunc returns the named top-level function's source text from a static JS source string
// (from the "function <name>(" that opens it up to the next top-level "function "), for assertions
// that pin a function's behavior without a browser.
func extractFunc(t *testing.T, src, name string) string {
	t.Helper()
	marker := "function " + name + "("
	start := strings.Index(src, marker)
	if start < 0 {
		t.Fatalf("source has no %s function", marker)
	}
	end := strings.Index(src[start+len(marker):], "\nfunction ")
	if end < 0 {
		return src[start:]
	}
	return src[start : start+len(marker)+end]
}

// TestFleetL3RowSaysLastItemNotWoke pins the L3 screenshot review fix: an L3 row's own-activity line
// never says "woke" (which read as contradicting "not connected"), it says what it actually is --
// the newest inbox item addressed to that L3 -- and it is shown only while the presence word is "not
// connected" or "idle", never alongside "active" where it would again read as contradicting it.
func TestFleetL3RowSaysLastItemNotWoke(t *testing.T) {
	fleet := readStatic(t, "views/fleet.js")
	now := readStatic(t, "lib/messages/now.js")

	if strings.Contains(fleet, "woke") || strings.Contains(fleet, "fleet.l3.wake") {
		t.Error("views/fleet.js still says \"woke\" (fleet.l3.wake); want it replaced by a last-item line")
	}
	if strings.Contains(now, "fleet.l3.wake") || strings.Contains(now, `"woke`) {
		t.Error("lib/messages/now.js still carries the \"woke\" string")
	}
	if !strings.Contains(fleet, `t("fleet.l3.lastItem"`) {
		t.Error("views/fleet.js does not render fleet.l3.lastItem")
	}
	re := regexp.MustCompile(regexp.QuoteMeta(`"fleet.l3.lastItem"`) + `:\s*\{\s*en:\s*"([^"]*)"`)
	m := re.FindStringSubmatch(now)
	if m == nil {
		t.Fatal("lib/messages/now.js has no en string for fleet.l3.lastItem")
	}
	if !strings.Contains(m[1], "last item for L3") {
		t.Errorf("fleet.l3.lastItem en string = %q, want it to name the thing it is (\"last item for L3\"), not \"woke\"", m[1])
	}

	rowUpdate := extractFunc(t, fleet, "l3RowUpdate")
	if !strings.Contains(rowUpdate, "l3ShowsLastItem(") {
		t.Error("l3RowUpdate does not gate the last-item line on l3ShowsLastItem; it would show alongside \"active\"")
	}

	showsLastItem := extractFunc(t, fleet, "l3ShowsLastItem")
	if !strings.Contains(showsLastItem, "stale") {
		t.Error("l3ShowsLastItem does not consider the idle (stale) state")
	}
	if !strings.Contains(showsLastItem, "unavailable") && !strings.Contains(showsLastItem, "value") {
		t.Error("l3ShowsLastItem does not consider the not-connected state")
	}
}

// TestFleetPoolRowHidesUnreportedQuota pins the L3 screenshot review fix: a pool row's quota line
// only carries information -- a measured remaining fraction, an open circuit (with its retry time
// when known), or an unavailable reading with an informative reason -- never the same uninformative
// "the quota check did not report units" sentence a healthy pool with no unit data repeated on every
// row.
func TestFleetPoolRowHidesUnreportedQuota(t *testing.T) {
	fleet := readStatic(t, "views/fleet.js")

	if !strings.Contains(fleet, `"probe_omitted_units"`) {
		t.Error("views/fleet.js does not single out probe_omitted_units as the uninformative reason")
	}

	poolUpdate := extractFunc(t, fleet, "poolUpdate")
	if !strings.Contains(poolUpdate, "uninformative") {
		t.Error("poolUpdate does not branch on an uninformative quota state")
	}
	if !strings.Contains(poolUpdate, `p.circuit !== "open"`) {
		t.Error("poolUpdate's uninformative branch does not exempt an open circuit (which must still show)")
	}
	if !strings.Contains(poolUpdate, "retry_at") {
		t.Error("poolUpdate does not surface the open circuit's retry time")
	}
	if !strings.Contains(poolUpdate, "fleet.circuitOpenRetry") {
		t.Error("poolUpdate has no retry-time variant of the circuit-open message")
	}
}
