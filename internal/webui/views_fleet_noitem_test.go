package webui_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
)

// A run that belongs to no work item (a proposer run) is labelled by its role, never by a raw id.
func TestFleetRunWithoutItemHasPlainLabel(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := fleetFixture(true)
	model := "sonnet"
	run := domain.Run{ID: "E4CBHY7MXYZ", Role: domain.RunProposer, Runtime: "claude", Model: &model, NodeID: "node-1", StartedAt: view.AsOf.Add(-time.Minute)}
	view.ActiveRuns = domain.Measured([]domain.ActiveRun{{Run: run, Stage: domain.StageWork}}, view.AsOf)
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	srv := fleetShell(t, &served)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `[data-view="fleet"] .fleet-worker`)
	got := browser.EvalString(t, `document.querySelector('[data-view="fleet"] .fleet-worker-link').textContent`)
	if got != "Harness proposer run" || strings.Contains(got, "E4CBHY7M") {
		t.Errorf("item cell = %q, want %q", got, "Harness proposer run")
	}
}
