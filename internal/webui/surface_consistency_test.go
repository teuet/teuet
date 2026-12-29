package webui_test

import (
	"io/fs"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/webui"
)

// TestViewsReadL0Fields pins K4 on the UI side: each view reads the L0-derived field straight from
// the served JSON (the keys the kernel and API tests pin) instead of recomputing it client-side.
func TestViewsReadL0Fields(t *testing.T) {
	for file, reads := range map[string][]string{
		// budget_remaining_usd (remaining of a non-gating reference cap) is read here no longer: the
		// capped branch now shows spend-to-date instead of "remaining of reference" (L3 rev3 #5), and
		// that reading has no honest spend-to-date meaning to recompute client-side from.
		"views/fleet.js":      {"view.budget_capped"},
		"lib/item-detail.js":  {"renderReading(view.cost, fmtUSD", "view.findings"},
		"views/efficiency.js": {"view.dossier_costs", "r.cost_usd"},
	} {
		src, err := fs.ReadFile(webui.StaticFS(), file)
		if err != nil {
			t.Fatal(err)
		}
		for _, read := range reads {
			if !strings.Contains(string(src), read) {
				t.Errorf("%s no longer reads %s from the served view", file, read)
			}
		}
	}
}
