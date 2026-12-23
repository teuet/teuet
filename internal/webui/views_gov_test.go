package webui_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

func TestWebGovModulesPresentAndValid(t *testing.T) {
	staticFS := webui.StaticFS()
	files := []string{
		"views/insights.js",
		"views/activity.js",
		"views/efficiency.js",
		"views/evolution.js",
	}
	for _, name := range files {
		raw, err := fs.ReadFile(staticFS, name)
		if err != nil {
			t.Fatalf("read embedded %s: %v", name, err)
		}
		src := string(raw)
		// Pages export render(root, ctx); the two Insights sections export fetchData and build for insights.js.
		want := "export async function render(root, ctx"
		if name == "views/efficiency.js" || name == "views/evolution.js" {
			want = "export function build("
		}
		if !strings.Contains(src, want) {
			t.Errorf("%s missing frozen %s", name, want)
		}
		if strings.Contains(src, "innerHTML") {
			t.Errorf("%s must not use innerHTML", name)
		}
		if strings.Contains(src, "style:") || strings.Contains(src, "'style'") || strings.Contains(src, `"style"`) {
			t.Errorf("%s must not set inline style attributes (violates strict CSP style-src 'self')", name)
		}
	}
}

func TestWebGovBrowserViews(t *testing.T) {
	t.Parallel()
	chromePath := cdp.RequireChromium(t)

	mock := newGovMockState()
	srv := httptest.NewServer(mock.handler(t))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	browser := cdp.Start(t, ctx, chromePath)

	t.Run("TeamViewReadOnly", func(t *testing.T) {
		browser.ResetErrors()
		browser.Navigate(t, srv.URL+"/#/team")
		browser.WaitSelector(t, `[data-view="activity"] [data-key^="decision:"]`)
		browser.WaitSelector(t, `[data-view="activity"] [data-section="conflicts-dissents"]`)
		browser.AssertClean(t)

		// Instrument structure: relayed verdicts and conflicts stay work-rows; the feed is one line per decision.
		for _, sel := range []string{
			`[data-view="activity"] [data-section="relayed-verdicts"] .work-row[data-key="verdict:verdict-relayed-1"] .meta-line`,
			`[data-view="activity"] [data-section="conflicts-dissents"] .work-row[data-key="conflict:conflict-1"]`,
		} {
			if n := browser.EvalString(t, `String(document.querySelectorAll('`+sel+`').length)`); n == "0" {
				t.Errorf("team instrument structure missing %s", sel)
			}
		}
		if !strings.Contains(browser.EvalString(t, `document.body.textContent`), "bob Noted") {
			t.Error("decision log missing bob's note sentence")
		}

		// Expand every remaining work-row (relayed verdicts, conflicts) so their evidence is part of the readable text.
		browser.EvalString(t, `document.querySelectorAll('[data-view="activity"] .work-row.is-expandable').forEach((r) => r.setAttribute('open', '')); ''`)

		text := browser.EvalString(t, `document.querySelector('[data-view="activity"]').innerText`)
		for _, want := range []string{
			"alice", "human-relayed", "l3-delegated", "msg-im-42", "Ship it after lint passes",
			"unchecked · 0.5× weight", "grant-abc-1", "contested",
			"Use streaming parser", "Keep buffered reader", "Recorded Dissents",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("team view missing %q\nDOM text:\n%s", want, text)
			}
		}

		// The verdict artifact hash is shown inline in the row's evidence inset, not in a drawer.
		artText := browser.EvalString(t, `document.querySelector('[data-key="verdict:verdict-relayed-1"] .evidence-inset').innerText`)
		if !strings.Contains(artText, "aaaaaaaaaaaa") {
			t.Errorf("verdict inset missing artifact sha256, got: %s", artText)
		}

		// Read-only: an open conflict is a status routed to L3, with no deny/resolve controls.
		if !strings.Contains(text, "awaiting human decision") {
			t.Errorf("team view must show open conflicts as awaiting a human decision")
		}
		if n := browser.EvalString(t, `String(document.querySelectorAll('[data-view="activity"] [data-action="deny-verdict"], [data-view="activity"] [data-action="resolve-conflict"], [data-conflict-id] input').length)`); n != "0" {
			t.Errorf("team view rendered %s write controls, want 0", n)
		}

		browser.AssertClean(t)
		browser.Screenshot(t)
	})

	t.Run("EfficiencyViewStatsK7AndPairedAudit", func(t *testing.T) {
		browser.ResetErrors()
		browser.Navigate(t, srv.URL+"/#/efficiency")
		browser.WaitSelector(t, `[data-view="efficiency"]`)
		browser.AssertClean(t)

		// Verify SPEC §13.4: n<10 shows raw fraction + named dossiers and NEVER a percentage.
		smallSampleText := browser.EvalString(t, `document.querySelector('[data-metric="active_corrections_per_confirmed"]').innerText`)
		if !strings.Contains(smallSampleText, "1/4") || !strings.Contains(smallSampleText, "dos-alph") {
			t.Errorf("n<10 metric should show raw fraction 1/4 and named dossiers, got: %s", smallSampleText)
		}
		if strings.Contains(smallSampleText, "%") {
			t.Errorf("n<10 metric MUST NOT display a percentage, got: %s", smallSampleText)
		}

		// Verify K7 unavailable with reason (never 0).
		defectText := browser.EvalString(t, `document.querySelector('[data-metric="post_confirmation_defect_rate"]').innerText`)
		if !strings.Contains(defectText, "Unavailable") || !strings.Contains(defectText, "no mature confirmations") {
			t.Errorf("unavailable metric must show Unavailable + reason, got: %s", defectText)
		}

		// Verify estimated vs measured basis visual distinction.
		costBasis := browser.EvalString(t, `document.querySelector('[data-metric="cost_per_confirmed_dossier"] .pill-estimated')?.innerText || ''`)
		if costBasis != "est." {
			t.Errorf("estimated cost metric must render .pill-estimated 'est.', got %q", costBasis)
		}

		// Verify always-paired audit precision + catch rate in one container.
		pairText := browser.EvalString(t, `document.querySelector('[data-audit-pair="precision-catch"]').innerText`)
		for _, want := range []string{"Audit precision", "75.0%", "(9/12)", "Audit catch rate", "4/6"} {
			if !strings.Contains(pairText, want) {
				t.Errorf("paired audit panel missing %q\ntext:\n%s", want, pairText)
			}
		}
		catchText := browser.EvalString(t, `document.querySelector('[data-metric="audit_catch_rate"]').innerText`)
		if strings.Contains(catchText, "%") {
			t.Errorf("n=6 catch rate MUST NOT display a percentage, got: %s", catchText)
		}

		// Verify predictability, dossier costs, repo freshness, and evidence drill-down.
		fullText := browser.EvalString(t, `document.querySelector('[data-view="efficiency"]').innerText`)
		for _, want := range []string{
			"Metric definition v1", "3 by probe", "1 by human",
			"Findings / 100 items", "18.5",
			"no reviewed blind samples", "Auditor Cold-Start Held-Out Eval",
			"1.45×", "no historical wall-time measurements for tier",
			"Observation scope",
			"run cost is unavailable for run-open-9",
		} {
			if !strings.Contains(fullText, want) {
				t.Errorf("efficiency view missing %q", want)
			}
		}

		// Structure: a verdict strip, then each theme is a compact table of metric rows; an unavailable
		// metric is one dashed line with its reason, never an id list.
		structure := browser.EvalString(t, `(() => {
			const out = [];
			if (!document.querySelector('[data-section="verdict"] [data-verdict]')) out.push('verdict');
			for (const k of ['autonomy', 'quality', 'throughput', 'cost']) {
				const s = document.querySelector('[data-section="theme-' + k + '"]');
				if (!s || !s.querySelector('table.metric-table tr[data-metric], table.metric-table tr[data-unavail-group]')) out.push('theme ' + k);
			}
			const u = document.querySelector('[data-metric="post_confirmation_defect_rate"]');
			if (!u || !u.querySelector('[data-unavailable] .reading-unavail-reason')) out.push('unavailable row');
			if (document.querySelector('.ledger-row, .kpi-block[data-hero]')) out.push('legacy ledger/hero');
			return out.join(',');
		})()`)
		if structure != "" {
			t.Errorf("efficiency structure missing: %s", structure)
		}

		// Evidence is never inline: the metric carries an icon button whose accessible name is "evidence (n)" and opens the drawer with its ids.
		if got := browser.EvalString(t, `String(document.querySelector('[data-metric="active_corrections_per_confirmed"]').textContent.includes('ev-corr-1'))`); got != "false" {
			t.Errorf("event id printed inline in the metric row: %s", got)
		}
		if got := browser.EvalString(t, `document.querySelector('[data-metric="active_corrections_per_confirmed"] .evidence-link').getAttribute('aria-label')`); !strings.Contains(got, "evidence (1 events)") {
			t.Errorf("metric evidence control aria-label = %q, want it to contain evidence (1 events)", got)
		}
		browser.Eval(t, `document.querySelector('[data-metric="active_corrections_per_confirmed"] .evidence-link').click()`)
		browser.Wait(t, `!document.querySelector('#evidence-drawer').hidden && document.querySelector('#evidence-drawer').textContent.includes('ev-corr-1')`)

		// Exercise window preset (7d) query propagation.
		browser.Eval(t, `(() => {
			const btn = Array.from(document.querySelectorAll('.btn-group button')).find((b) => b.textContent === '7d');
			btn.click();
		})()`)
		browser.Wait(t, `Array.from(document.querySelectorAll('.btn-group button')).find((b) => b.textContent === '7d')?.getAttribute('aria-pressed') === 'true'`)
		if !mock.sawEfficiencyWindowQuery() {
			t.Errorf("expected from/to query params on 7d efficiency fetch")
		}

		browser.AssertClean(t)
		browser.Screenshot(t)
	})

	t.Run("EvolutionViewTrajectoryReadOnly", func(t *testing.T) {
		browser.ResetErrors()
		browser.Navigate(t, srv.URL+"/#/evolution")
		browser.WaitSelector(t, `[data-view="evolution"]`)
		browser.AssertClean(t)

		text := browser.EvalString(t, `document.querySelector('[data-view="evolution"]').innerText`)
		for _, want := range []string{
			"Cold-start shadow mode active",
			"router-v2", "policy-v2",
			"Live now", "Timeline", "In the funnel", "policy layer",
			"Tighten SQLite timeout guidance",
			"Stage 1 · Offline Replay", "Stage 2 · Paired Shadow", "Stage 3 · Online Canary (ITT + SPRT)",
			"defect_rate", "non-inferior",
			"Active Experiments (Layer-Isolated ITT / SPRT)",
			"Global Rules (2 / 15)", "deletion candidate · ≥30d unmatched",
			"Tag-Scoped Anti-Patterns", "Deterministic Verifier Scripts", "Audit Lenses",
			"human-only parameters ›",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("evolution view missing %q", want)
			}
		}

		// The folded forbidden-zone list is still in the DOM, not in the visible text.
		if got := browser.EvalString(t, `document.querySelector('[data-view="evolution"] details[data-forbidden-zone]').textContent`); !strings.Contains(got, "metric_definitions") || !strings.Contains(got, "budget_caps") {
			t.Errorf("forbidden-zone details missing targets: %q", got)
		}

		// Verify the per-layer version track rendered one dot per genome version.
		dotCount := browser.EvalString(t, `String(document.querySelectorAll('.evo-dot-wrap').length)`)
		if dotCount != "4" {
			t.Errorf("expected 4 genome version dots in the version track, got %s", dotCount)
		}

		// Read-only: the awaiting proposal is a status, and no approve/reject/rollback/restore control exists.
		if got := browser.EvalString(t, `String(document.querySelector('[data-proposal-id="prop-1"]').innerText.includes('awaiting human decision'))`); got != "true" {
			t.Errorf("awaiting_approval proposal must render an awaiting-human status")
		}

		// With learned routing off (default), Evolution says recording only and how to switch it on, not cold start until.
		mock.evolution.LearnedRouting = false
		browser.Navigate(t, srv.URL+"/#/efficiency")
		browser.WaitSelector(t, `[data-view="efficiency"]`)
		browser.Navigate(t, srv.URL+"/#/evolution")
		browser.WaitSelector(t, `[data-cold-start="recording-only"]`)
		offText := browser.EvalString(t, `document.querySelector('[data-key="cold-start"]').innerText`)
		for _, want := range []string{"recording only", "teuet autonomy set --learned-routing on"} {
			if !strings.Contains(offText, want) {
				t.Errorf("recording-only banner missing %q: %q", want, offText)
			}
		}
		if strings.Contains(strings.ToLower(offText), "cold-start") || strings.Contains(strings.ToLower(offText), "until") {
			t.Errorf("recording-only banner must not mention cold-start until: %q", offText)
		}
		mock.evolution.LearnedRouting = true
		if n := browser.EvalString(t, `String(document.querySelectorAll('[data-view="evolution"] [data-action], [data-view="evolution"] input, [data-view="evolution"] textarea').length)`); n != "0" {
			t.Errorf("evolution view rendered %s write controls, want 0", n)
		}

		// Instrument structure: distinct changed / proposed / held sections framed by prose, rows as work-rows.
		for _, sel := range []string{
			`[data-view="evolution"] [data-section="changed"] .work-row .state-rail`,
			`[data-view="evolution"] [data-section="trajectory"] [data-key="tracks"] .evo-dot-wrap`,
			`[data-view="evolution"] [data-section="proposed"] .work-row[data-proposal-id="prop-2"] .work-row-summary`,
			`[data-view="evolution"] [data-section="held"] .work-row[data-cooldown-layer="policy"]`,
		} {
			if n := browser.EvalString(t, `String(document.querySelectorAll('`+sel+`').length)`); n == "0" {
				t.Errorf("evolution instrument structure missing %s", sel)
			}
		}
		// Populated page: nothing collapses into the "Not in use" line, SPEC refs stay out of visible text.
		if n := browser.EvalString(t, `String(document.querySelectorAll('[data-view="evolution"] [data-not-in-use]').length)`); n != "0" {
			t.Errorf("populated evolution view rendered a Not-in-use line")
		}
		if strings.Contains(text, "SPEC §") {
			t.Errorf("evolution view shows SPEC references in visible text")
		}
		// A proposal row expands in place: its evidence inset becomes visible, with no modal or drawer.
		row := `[data-view="evolution"] .work-row[data-proposal-id="prop-2"]`
		if got := browser.EvalString(t, `String(document.querySelector('`+row+`').hasAttribute('open'))`); got != "false" {
			t.Fatalf("prop-2 row should start collapsed, open=%s", got)
		}
		browser.Click(t, row+` .work-row-head`)
		browser.Wait(t, `document.querySelector('`+row+` .evidence-inset').getBoundingClientRect().height > 20`)
		if got := browser.EvalString(t, `String(document.querySelectorAll('[role="dialog"], dialog[open], .drawer.open, .modal').length)`); got != "0" {
			t.Errorf("row expand opened %s modal/drawer elements, want 0", got)
		}
		if got := browser.EvalString(t, `document.querySelector('`+row+` .evidence-inset').innerText`); !strings.Contains(got, "Cross-repo invariant") {
			t.Errorf("expanded inset missing proposal evidence: %q", got)
		}

		browser.AssertClean(t)
		browser.Screenshot(t)
	})

	t.Run("EvolutionEmptyComponentsCollapse", func(t *testing.T) {
		mock.setEvolution(func(v *domain.EvolutionView) {
			v.Proposals, v.ActiveExperiments, v.GlobalRules = nil, nil, nil
			v.AntiPatterns, v.VerifierScripts, v.AuditLenses = nil, nil, nil
		})
		browser.ResetErrors()
		browser.Navigate(t, srv.URL+"/?r=1#/evolution")
		browser.WaitSelector(t, `[data-view="evolution"] [data-not-in-use]`)
		browser.AssertClean(t)

		if got := browser.EvalString(t, `document.querySelector('[data-view="evolution"] [data-not-in-use]').innerText`); got != "Not in use: experiments, global rules, anti-patterns, verifier scripts, audit lenses" {
			t.Errorf("not-in-use line = %q", got)
		}
		if got := browser.EvalString(t, `document.querySelector('[data-view="evolution"] [data-no-proposals], [data-view="evolution"] [data-key="no-proposals"]').innerText`); got != "No proposals in flight" {
			t.Errorf("funnel line = %q", got)
		}
		// Empty components get no section of their own.
		if n := browser.EvalString(t, `String(document.querySelectorAll('[data-view="evolution"] [data-section="global-rules"], [data-view="evolution"] [data-section="policy-inventory"], [data-view="evolution"] .empty-state').length)`); n != "0" {
			t.Errorf("empty components rendered %s boxes, want 0", n)
		}
		// The forbidden-zone list is folded behind its count line by default.
		if got := browser.EvalString(t, `String(document.querySelector('[data-view="evolution"] details[data-forbidden-zone]').open)`); got != "false" {
			t.Errorf("forbidden-zone details open=%s, want false", got)
		}
		if got := browser.EvalString(t, `String(document.querySelector('[data-view="evolution"] details[data-forbidden-zone] code').textContent.length > 0)`); got != "true" {
			t.Errorf("forbidden-zone list not inside details")
		}
	})
}

// --- Stateful mock backend using real domain.* structs ---

type govMockState struct {
	mu                 sync.Mutex
	role               domain.PrincipalKind
	team               domain.TeamView
	efficiency         domain.EfficiencyView
	evolution          domain.EvolutionView
	dossierRev         domain.Revision
	lastDeniedID       string
	lastResolvedConfID string
	lastApprovedPropID string
	lastRejectedPropID string
	lastRollbackTrack  string
	lastRollbackVer    int64
	sawEffWindow       bool
}

func newGovMockState() *govMockState {
	now := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	alice := domain.ID("alice")
	bob := domain.ID("bob")
	rev1 := domain.Revision(1)
	rev2 := domain.Revision(2)
	rev3 := domain.Revision(3)
	denyUntil := now.Add(5 * 24 * time.Hour)
	coldUntil := now.Add(10 * 24 * time.Hour)
	measured := domain.BasisMeasured
	estimated := domain.BasisEstimated
	ver1 := int64(1)
	ver2 := int64(2)
	layerPolicy := domain.LayerPolicy
	prop1ID := domain.ID("prop-1")

	prevSteer := domain.TeamSteerRow{
		ID: "steer-prev-1", DossierID: "dos-alpha-001", DossierGoal: "Harden JSONL stream parser",
		Author: domain.Principal{ID: "l3-alice", Kind: domain.PrincipalL3}, OnBehalfOf: &alice,
		SourceMsgID: "msg-steer-1", Kind: domain.SteerStateMutating, Scope: domain.SteerApproach,
		BaseRev: &rev1, AppliedRev: &rev2, Overrides: []domain.ID{},
		Summary: "Use streaming parser", Disposition: domain.SteerApplied, Unsolicited: true,
		CreatedAt: now.Add(-2 * time.Hour),
	}
	chalSteer := domain.TeamSteerRow{
		ID: "steer-chal-2", DossierID: "dos-alpha-001", DossierGoal: "Harden JSONL stream parser",
		Author: domain.Principal{ID: "l3-bob", Kind: domain.PrincipalL3},
		Kind:   domain.SteerStateMutating, Scope: domain.SteerApproach,
		BaseRev: &rev2, AppliedRev: &rev3, Overrides: []domain.ID{"steer-prev-1"},
		Summary: "Keep buffered reader", Disposition: domain.SteerApplied, Unsolicited: false,
		CreatedAt: now.Add(-1 * time.Hour),
	}
	dissentSteer := domain.TeamSteerRow{
		ID: "steer-dis-3", DossierID: "dos-alpha-001", DossierGoal: "Harden JSONL stream parser",
		Author: domain.Principal{ID: "l3-alice", Kind: domain.PrincipalL3},
		Kind:   domain.SteerStateMutating, Scope: domain.SteerApproach,
		Overrides: []domain.ID{"steer-chal-2"}, Summary: "Streaming avoids OOM on 200MB logs",
		Disposition: domain.SteerDissent, CreatedAt: now.Add(-45 * time.Minute),
	}

	// infoSteer is a plain info steer, not part of any conflict or dissent: long enough that the Redacted
	// Steer Log must truncate it to its first sentence until the line is tapped open.
	infoSteer := domain.TeamSteerRow{
		ID: "steer-info-4", DossierID: "dos-beta-002", DossierGoal: "Add retry jitter",
		Author: domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo,
		Overrides:   []domain.ID{},
		Summary:     "Noted the jitter ceiling for now. Will revisit once the retry budget metric ships next week.",
		Disposition: domain.SteerApplied, CreatedAt: now.Add(-10 * time.Minute),
	}

	aliceLastActive := now.Add(-20 * time.Minute)
	runtimeClaude := "claude"
	team := domain.TeamView{
		ContractVersion: domain.ReadContractVersion,
		AsOf:            now,
		Members: []domain.TeamMemberStatus{
			{
				Member: domain.TeamMember{
					ID: alice, Timezone: "America/Los_Angeles", DeputyID: &bob, HeadlessL3: true,
					JoinedAt: now.Add(-30 * 24 * time.Hour), UpdatedAt: now.Add(-24 * time.Hour),
				},
				OnlineNodes: 2, ActiveL3Count: 1, OwnedDossiers: 5,
				InFlight:       []domain.MineRow{{DossierID: "dos-alpha-001", Handle: "O1.KR1.W1", Goal: "Harden JSONL stream parser", State: domain.DossierRunning, WaitingOn: domain.WaitNone, Since: now.Add(-2 * time.Hour)}},
				LastActivityAt: &aliceLastActive,
			},
			{
				Member: domain.TeamMember{
					ID: bob, Timezone: "Europe/Berlin", HeadlessL3: false,
					JoinedAt: now.Add(-14 * 24 * time.Hour), UpdatedAt: now.Add(-48 * time.Hour),
				},
				OnlineNodes: 1, ActiveL3Count: 1, OwnedDossiers: 3,
			},
		},
		Nodes: []domain.NodeStatus{
			{ID: "node-alice-1", Owner: alice, Healthy: true, CurrentRun: &domain.NodeCurrentRun{DossierID: "dos-alpha-001", Handle: "O1.KR1.W1", Stage: domain.StageWork, Runtime: runtimeClaude}},
			{ID: "node-alice-2", Owner: alice, Healthy: true},
			{ID: "node-bob-1", Owner: bob, Healthy: true},
		},
		Steers: domain.TeamPage[domain.TeamSteerRow]{Items: []domain.TeamSteerRow{infoSteer, prevSteer, chalSteer, dissentSteer}, Total: 4},
		Decisions: domain.TeamPage[domain.TeamDecision]{Items: []domain.TeamDecision{{
			ID: infoSteer.ID, Actor: "bob", Kind: "info", At: infoSteer.CreatedAt, EventIDs: []domain.ID{},
			Items: []domain.TeamDecisionItem{{DossierID: infoSteer.DossierID, Handle: "O1.KR1.W2", Text: infoSteer.Summary}},
		}}, Total: 1},
		RelayedVerdicts: domain.TeamPage[domain.TeamVerdictRow]{Total: 2, Items: []domain.TeamVerdictRow{
			{
				ID: "verdict-relayed-1", DossierID: "dos-alpha-001", DossierGoal: "Harden JSONL stream parser",
				ArtifactSHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				Decision:       domain.DecisionApprove, Provenance: domain.VerdictHumanRelayed,
				Principal:  domain.Principal{ID: "l3-alice", Kind: domain.PrincipalL3},
				OnBehalfOf: &alice, SourceMsgID: "msg-im-42", Quote: "Ship it after lint passes",
				SpotChecked: false, DenyEligible: true, DenyDeadline: &denyUntil,
				CreatedAt: now.Add(-3 * time.Hour),
			},
			{
				ID: "verdict-deleg-2", DossierID: "dos-beta-002", DossierGoal: "Add retry jitter",
				ArtifactSHA256: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
				Decision:       domain.DecisionApprove, Provenance: domain.VerdictL3Delegated,
				Principal:  domain.Principal{ID: "l3-bob", Kind: domain.PrincipalL3},
				OnBehalfOf: &bob, GrantRef: "grant-abc-1",
				SpotChecked: true, DenyEligible: true, DenyDeadline: &denyUntil,
				CreatedAt: now.Add(-6 * time.Hour),
			},
		}},
		Conflicts: domain.TeamPage[domain.TeamConflictRow]{Total: 1, Items: []domain.TeamConflictRow{
			{
				Conflict: domain.SteerConflict{
					ID: "conflict-1", DossierID: "dos-alpha-001", Owner: alice,
					PreviousSteerID: prevSteer.ID, ChallengingSteerID: chalSteer.ID, EffectiveSteerID: chalSteer.ID,
					OpenedAt: now.Add(-1 * time.Hour),
				},
				DossierGoal:      "Harden JSONL stream parser",
				PreviousSteer:    &prevSteer,
				ChallengingSteer: &chalSteer,
				EffectiveSteer:   &chalSteer,
				Open:             true,
			},
		}},
		Dissents: domain.TeamPage[domain.TeamSteerRow]{Items: []domain.TeamSteerRow{dissentSteer}, Total: 1},
		Evidence: domain.Evidence{
			EventIDs:       []domain.ID{"ev-team-1", "ev-team-2"},
			ArtifactHashes: []domain.Hash{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		},
	}

	eff := domain.EfficiencyView{
		ContractVersion:  domain.ReadContractVersion,
		MetricDefVer:     1,
		AsOf:             now,
		Window:           domain.TimeRange{From: now.Add(-28 * 24 * time.Hour), To: now},
		ConfirmedByBasis: map[domain.ConfirmBasis]int{domain.ConfirmProbe: 3, domain.ConfirmHuman: 1},
		Primary: []domain.MetricReading{
			{
				Name: "active_corrections_per_confirmed", Category: "primary",
				Reading:       domain.Reading[float64]{Basis: &measured, Freshness: &now},
				Ratio:         &domain.MetricRatio{Numerator: 1, Denominator: 4},
				SampleSize:    4,
				NamedDossiers: []domain.ID{"dos-alpha-001", "dos-beta-002", "dos-gamma-003", "dos-delta-004"},
				Evidence:      domain.Evidence{EventIDs: []domain.ID{"ev-corr-1"}, ArtifactHashes: []domain.Hash{}},
			},
			{
				Name: "post_confirmation_defect_rate", Category: "primary",
				Reading:  domain.Unavailable[float64]("no mature confirmations for ledger-reported defects", now),
				Evidence: domain.EmptyEvidence(),
			},
			{
				Name: "cost_per_confirmed_dossier", Category: "primary",
				Reading:    domain.Reading[float64]{Value: ptrFloat(4.25), Basis: &estimated, Freshness: &now},
				SampleSize: 4,
				Evidence:   domain.Evidence{EventIDs: []domain.ID{"ev-cost-1"}, ArtifactHashes: []domain.Hash{}},
			},
		},
		Diagnostic: []domain.MetricReading{
			{
				Name: "ask_response_median_seconds", Category: "diagnostic",
				Reading: domain.Measured(540.0, now), SampleSize: 5, Evidence: domain.EmptyEvidence(),
			},
			{
				Name: "ask_response_p95_seconds", Category: "diagnostic",
				Reading: domain.Measured(1800.0, now), SampleSize: 5, Evidence: domain.EmptyEvidence(),
			},
			{
				Name: "human_interventions_per_confirmed", Category: "diagnostic",
				Reading: domain.Reading[float64]{Basis: &measured, Freshness: &now},
				Ratio:   &domain.MetricRatio{Numerator: 6, Denominator: 4}, SampleSize: 4,
				NamedDossiers: []domain.ID{"dos-alpha-001"}, Evidence: domain.EmptyEvidence(),
			},
			{
				Name: "ai_decision_overturn_rate", Category: "diagnostic",
				Reading: domain.Measured(0.10, now), Ratio: &domain.MetricRatio{Numerator: 1, Denominator: 10},
				SampleSize: 10, Evidence: domain.EmptyEvidence(),
			},
		},
		Weight: []domain.MetricReading{
			{
				Name: "meta_overhead_share", Category: "weight",
				Reading: domain.Measured(0.11, now), SampleSize: 14, Evidence: domain.EmptyEvidence(),
			},
			{
				Name: "linkage_rate", Category: "weight",
				Reading: domain.Measured(0.90, now), Ratio: &domain.MetricRatio{Numerator: 9, Denominator: 10},
				SampleSize: 10, Evidence: domain.EmptyEvidence(),
			},
			{
				Name: "active_global_rule_count", Category: "weight",
				Reading: domain.Measured(2.0, now), SampleSize: 2, Evidence: domain.EmptyEvidence(),
			},
			{
				Name: "core_object_count", Category: "weight",
				Reading: domain.Measured(5.0, now), SampleSize: 5, Evidence: domain.EmptyEvidence(),
			},
		},
		AuditHealth: domain.AuditHealthReading{
			Precision: domain.MetricReading{
				Name: "audit_precision", Category: "diagnostic",
				Reading: domain.Measured(0.75, now), Ratio: &domain.MetricRatio{Numerator: 9, Denominator: 12},
				SampleSize: 12, Evidence: domain.Evidence{EventIDs: []domain.ID{"ev-aud-1"}, ArtifactHashes: []domain.Hash{}},
			},
			CatchRate: domain.MetricReading{
				Name: "audit_catch_rate", Category: "diagnostic",
				Reading: domain.Reading[float64]{Basis: &measured, Freshness: &now},
				Ratio:   &domain.MetricRatio{Numerator: 4, Denominator: 6}, SampleSize: 6,
				NamedDossiers: []domain.ID{"dos-alpha-001", "dos-beta-002"},
				Evidence:      domain.Evidence{EventIDs: []domain.ID{"ev-aud-2"}, ArtifactHashes: []domain.Hash{}},
			},
			FindingsPer100Dossiers:  domain.Measured(18.5, now),
			WrongShare:              domain.WrongShare{Share: domain.Unavailable[float64]("no reviewed blind samples in the window", now), Evidence: domain.EmptyEvidence()},
			L3ProvisionalDismissals: 2,
			HumanVerbatimDismissals: 1,
			ExpiredFindings:         3,
			ColdStartEval: &domain.ColdStartEvalReport{
				PolicyPackVer: "policy-v2", SplitAt: now.Add(-7 * 24 * time.Hour),
				TrainCount: 20, HeldOutCount: 10, TruePositives: 8, FalsePositives: 1, FalseNegatives: 2,
				Precision: domain.Measured(0.89, now), CatchRate: domain.Measured(0.80, now),
				Passed: true, EvaluatedAt: now.Add(-24 * time.Hour),
			},
		},
		Predictability: []domain.TierPredictability{
			{
				Tier: domain.ComplexityS, SampleSize: 3,
				ExpectedWallSec: domain.Measured(120.0, now), MedianWallRatio: domain.Measured(1.12, now), P95WallRatio: domain.Measured(1.45, now),
				ExpectedTokens: domain.Measured(12000.0, now), MedianTokensRatio: domain.Measured(0.95, now), P95TokensRatio: domain.Measured(1.20, now),
				NamedDossiers: []domain.ID{"dos-alpha-001"},
			},
			{
				Tier: domain.ComplexityM, SampleSize: 0,
				ExpectedWallSec:   domain.Unavailable[float64]("no historical wall-time measurements for tier", now),
				MedianWallRatio:   domain.Unavailable[float64]("no historical wall-time measurements for tier", now),
				P95WallRatio:      domain.Unavailable[float64]("no historical wall-time measurements for tier", now),
				ExpectedTokens:    domain.Unavailable[float64]("no historical token measurements for tier", now),
				MedianTokensRatio: domain.Unavailable[float64]("no historical token measurements for tier", now),
				P95TokensRatio:    domain.Unavailable[float64]("no historical token measurements for tier", now),
			},
		},
		DossierCosts: []domain.DossierCostRow{
			{DossierID: "dos-alpha-001", State: domain.DossierConfirmed, CostUSD: domain.Measured(3.40, now), MetaUSD: domain.Measured(0.40, now), RunCount: 2},
			{DossierID: "dos-open-9", State: domain.DossierRunning, CostUSD: domain.Unavailable[float64]("run cost is unavailable for run-open-9", now), MetaUSD: domain.Unavailable[float64]("run cost is unavailable for run-open-9", now), RunCount: 1},
		},
		Repositories: []domain.RepositoryStatus{
			{RepoID: "repo-core", LastSuccess: domain.Measured(now.Add(-5*time.Minute), now.Add(-5*time.Minute))},
			{
				RepoID:      "repo-unscanned",
				LastSuccess: domain.Unavailable[time.Time]("no successful repository scan", now),
				SuspendedBindings: []domain.RefBinding{
					{Ref: "refs/heads/feat-x", DossierID: "dos-alpha-001", SuspendReason: "anchor_rewritten"},
				},
			},
		},
		Evidence: domain.Evidence{EventIDs: []domain.ID{"ev-eff-1"}, ArtifactHashes: []domain.Hash{}},
	}

	routerPayload, _ := json.Marshal(domain.RouterStatePayload{
		ExplorationShare: 0.05, HalfLifeDays: 14, MinRunsForAutoRouting: 30, StepCapPerHour: 0.10,
		Arms: []domain.RouterArmState{{Runtime: "claude", Model: "sonnet", Bucket: "S", Alpha: 8, Beta: 2, Runs: 10, Weight: 0.8}},
	})
	rv1 := domain.GenomeVersion{
		Track: domain.TrackRouterState, Version: 1, Label: "router-v1",
		SHA256:    "1111111111111111111111111111111111111111111111111111111111111111",
		CreatedBy: domain.Principal{ID: "l0", Kind: domain.PrincipalKernel},
		Active:    false, PayloadJSON: string(routerPayload), CreatedAt: now.Add(-5 * 24 * time.Hour),
	}
	rv2 := domain.GenomeVersion{
		Track: domain.TrackRouterState, Version: 2, Label: "router-v2",
		SHA256:    "2222222222222222222222222222222222222222222222222222222222222222",
		ParentVer: &ver1, CreatedBy: domain.Principal{ID: "l0", Kind: domain.PrincipalKernel},
		Active: true, PayloadJSON: string(routerPayload), CreatedAt: now.Add(-12 * time.Hour),
	}
	pv1 := domain.GenomeVersion{
		Track: domain.TrackPolicyPack, Version: 1, Label: "policy-v1",
		SHA256:    "3333333333333333333333333333333333333333333333333333333333333333",
		CreatedBy: domain.Principal{ID: "l0", Kind: domain.PrincipalKernel},
		Active:    false, CreatedAt: now.Add(-5 * 24 * time.Hour),
	}
	pv2 := domain.GenomeVersion{
		Track: domain.TrackPolicyPack, Version: 2, Label: "policy-v2",
		SHA256:    "4444444444444444444444444444444444444444444444444444444444444444",
		ParentVer: &ver1, CreatedBy: domain.Principal{ID: alice, Kind: domain.PrincipalHuman},
		Layer: &layerPolicy, Active: true, CreatedAt: now.Add(-24 * time.Hour),
	}

	staleAt := now.Add(-40 * 24 * time.Hour)
	recentAt := now.Add(-2 * time.Hour)
	evo := domain.EvolutionView{
		ContractVersion:  domain.ReadContractVersion,
		AsOf:             now,
		ColdStartActive:  true,
		ColdStartUntil:   &coldUntil,
		LearnedRouting:   true,
		ActiveRouter:     &rv2,
		ActivePolicy:     &pv2,
		RouterTrajectory: []domain.GenomeVersion{rv1, rv2},
		PolicyVersions:   []domain.GenomeVersion{pv1, pv2},
		LayerCooldowns: []domain.LayerCooldown{
			{Layer: domain.LayerPolicy, PromotedVer: ver2, Until: now.Add(6 * 24 * time.Hour)},
		},
		ActiveExperiments: []domain.Experiment{
			{
				ID: "exp-2", ProposalID: "prop-2", Layer: domain.LayerAudit, State: domain.ExperimentActive,
				ControlVer: "policy-v2", TreatmentVer: "policy-cand-2", FrozenMetricDefVer: 1, FrozenOpposingVer: "router-v2",
				CanaryShare: 0.10, MinMeaningfulEffect: 0.05, ObservationWindow: 14 * 24 * time.Hour,
				StopLossLine: 0.15, DefectMarginPP: 0.02, CorrectionMarginRel: 0.10, Alpha: 0.05,
				StartedAt: now.Add(-48 * time.Hour), WindowEndsAt: now.Add(12 * 24 * time.Hour),
			},
		},
		Proposals: []domain.Proposal{
			{
				ID: prop1ID, Track: domain.TrackPolicyPack, Layer: domain.LayerPolicy,
				LadderRung: domain.LadderAntiPattern, Title: "Tighten SQLite timeout guidance",
				NamedFailures: []domain.ID{"dos-alpha-001", "dos-beta-002"},
				CreatedBy:     domain.Principal{ID: "proposer-1", Kind: domain.PrincipalRun},
				BaseGenomeVer: ver2, State: domain.ProposalAwaitingApproval,
				CreatedAt: now.Add(-72 * time.Hour), ExpiresAt: now.Add(11 * 24 * time.Hour), UpdatedAt: now.Add(-2 * time.Hour),
				ReplayReport: &domain.ReplayReport{
					TotalCases: 12, BaselineBlocked: 7, CandidateBlocked: 10, FalsePositives: 0,
					NamedCasesImproved: []domain.ID{"case-1", "case-2"}, NamedCasesRegress: []domain.ID{},
					Passed: true, Summary: "Blocked 3 additional SQLite lock regressions", EvaluatedAt: now.Add(-48 * time.Hour),
				},
				ShadowReport: &domain.ShadowReport{
					PairedCount: 8, BaselineFirstPass: 5, CandidateFirstPass: 7,
					BaselineMeanCost: domain.Measured(2.10, now), CandidateMeanCost: domain.Measured(1.85, now),
					BaselineBlockingP01: 3, CandidateBlocking01: 1, Passed: true,
					Summary: "Higher first-pass acceptance at lower cost", EvaluatedAt: now.Add(-24 * time.Hour),
				},
				CanaryReport: &domain.CanaryReport{
					ExperimentID: "exp-1",
					Control: domain.ArmITTStats{
						Arm: domain.ArmControl, EnrolledCount: 14, ConfirmedWithinWindow: 12, UnresolvedCount: 2,
						ConfirmedRate: domain.Measured(0.857, now), MeanCostUSD: domain.Measured(2.20, now),
						CorrectionsPerConfirm: domain.Measured(0.25, now), DefectRate: domain.Measured(0.0, now),
					},
					Treatment: domain.ArmITTStats{
						Arm: domain.ArmTreatment, EnrolledCount: 14, ConfirmedWithinWindow: 13, UnresolvedCount: 1,
						ConfirmedRate: domain.Measured(0.929, now), MeanCostUSD: domain.Measured(1.90, now),
						CorrectionsPerConfirm: domain.Measured(0.15, now), DefectRate: domain.Measured(0.0, now),
					},
					DefectTest: domain.SequentialTestResult{
						Metric: "defect_rate", Margin: 0.02, Alpha: 0.05, EValue: 24.5, Threshold: 20.0, NonInferior: true,
					},
					CorrectionTest: domain.SequentialTestResult{
						Metric: "corrections_per_confirmed", Margin: 0.10, Alpha: 0.05, EValue: 22.1, Threshold: 20.0, NonInferior: true,
					},
					CostLowerOrSimpler: true, Passed: true, Summary: "Non-inferior guardrails and lower mean cost",
					EvaluatedAt: now.Add(-2 * time.Hour),
				},
			},
			{
				ID: "prop-2", Track: domain.TrackPolicyPack, Layer: domain.LayerAudit,
				LadderRung: domain.LadderGlobalRule, SkipJustification: "Cross-repo invariant cannot be tag-scoped",
				Title: "Audit lens for over-building", NamedFailures: []domain.ID{"dos-gamma-003"},
				CreatedBy:     domain.Principal{ID: "proposer-2", Kind: domain.PrincipalRun},
				BaseGenomeVer: ver2, State: domain.ProposalCanary,
				CreatedAt: now.Add(-48 * time.Hour), ExpiresAt: now.Add(12 * 24 * time.Hour), UpdatedAt: now.Add(-1 * time.Hour),
			},
		},
		GlobalRules: []domain.GlobalRule{
			{ID: "rule-1", Text: "Always pin base_rev on state-mutating steers", SourceProposalID: &prop1ID, AddedAt: now.Add(-10 * 24 * time.Hour), HitCount: 14, LastMatchedAt: &recentAt},
			{ID: "rule-2", Text: "Legacy CSV escaping checklist", AddedAt: staleAt, HitCount: 0, DeletionCandidate: true},
		},
		AntiPatterns: []domain.AntiPattern{
			{ID: "ap-1", Tags: []string{"go", "sqlite"}, Text: "Set busy_timeout before opening concurrent readers", MatchCount: 7, LastMatchedAt: &recentAt, AddedAt: now.Add(-5 * 24 * time.Hour)},
		},
		VerifierScripts: []domain.VerifierScript{
			{ID: "vs-1", Name: "go-vet-check", Tags: []string{"go"}, Spec: "go vet ./...", AddedAt: now.Add(-5 * 24 * time.Hour)},
		},
		AuditLenses: []domain.Lens{
			{ID: "lens-1", Name: "Scope Drift", Kind: "audit", Category: domain.AuditOverBuilding, Prompt: "Check diff against stated acceptance checks.", Active: true},
		},
		ForbiddenZone: domain.ForbiddenZoneTargets,
		Evidence:      domain.Evidence{EventIDs: []domain.ID{"ev-evo-1"}, ArtifactHashes: []domain.Hash{}},
	}

	return &govMockState{
		role:       domain.PrincipalHuman,
		team:       team,
		efficiency: eff,
		evolution:  evo,
		dossierRev: 3,
	}
}

func (m *govMockState) setEvolution(f func(*domain.EvolutionView)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f(&m.evolution)
}

func (m *govMockState) setRole(kind domain.PrincipalKind) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.role = kind
}

func (m *govMockState) resetMutableActions() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.team.RelayedVerdicts.Items[0].DeniedAt = nil
	m.team.RelayedVerdicts.Items[0].DenyEligible = true
	m.team.Conflicts.Items[0].Open = true
	m.team.Conflicts.Items[0].Conflict.ResolvedAt = nil
}

func (m *govMockState) deniedVerdictID() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastDeniedID
}

func (m *govMockState) resolvedConflictID() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastResolvedConfID
}

func (m *govMockState) approvedProposalID() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastApprovedPropID
}

func (m *govMockState) rejectedProposalID() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastRejectedPropID
}

func (m *govMockState) rolledBackTrack() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastRollbackTrack
}

func (m *govMockState) lastRollbackToVer() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastRollbackVer
}

func (m *govMockState) sawEfficiencyWindowQuery() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sawEffWindow
}

func (m *govMockState) handler(t *testing.T) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	const strictCSP = "default-src 'self'; style-src 'self'; script-src 'self'"

	writeStatic := func(w http.ResponseWriter, contentType, body string) {
		w.Header().Set("Content-Security-Policy", strictCSP)
		w.Header().Set("Content-Type", contentType)
		_, _ = io.WriteString(w, body)
	}
	writeJSON := func(w http.ResponseWriter, status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}

	// Serve REAL embedded view modules owned by web-gov.
	staticFS := webui.StaticFS()
	mux.HandleFunc("/views/", func(w http.ResponseWriter, r *http.Request) {
		raw, err := fs.ReadFile(staticFS, strings.TrimPrefix(r.URL.Path, "/"))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		writeStatic(w, "text/javascript; charset=utf-8", string(raw))
	})

	// In-test fake web-shell assets (strict CSP, frozen lib/* contracts).
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" && r.URL.Path != "/index.html" {
			http.NotFound(w, r)
			return
		}
		writeStatic(w, "text/html; charset=utf-8", testShellIndexHTML)
	})
	mux.HandleFunc("/styles.css", func(w http.ResponseWriter, r *http.Request) {
		writeStatic(w, "text/css; charset=utf-8", testShellCSS)
	})
	mux.HandleFunc("/app.js", func(w http.ResponseWriter, r *http.Request) {
		writeStatic(w, "text/javascript; charset=utf-8", testShellAppJS)
	})
	mux.HandleFunc("/lib/api.js", func(w http.ResponseWriter, r *http.Request) {
		writeStatic(w, "text/javascript; charset=utf-8", testFakeLibAPIJS)
	})
	mux.HandleFunc("/lib/format.js", func(w http.ResponseWriter, r *http.Request) {
		writeStatic(w, "text/javascript; charset=utf-8", testFakeLibFormatJS)
	})
	mux.Handle("/lib/components.js", webui.Handler())
	mux.Handle("/lib/live.js", webui.Handler())
	mux.Handle("/lib/motion.js", webui.Handler())
	mux.Handle("/lib/gesture.js", webui.Handler())
	mux.Handle("/lib/swr.js", webui.Handler())
	mux.Handle("/css/", webui.Handler())
	mux.Handle("/lib/i18n.js", webui.Handler())
	mux.Handle("/lib/messages/", webui.Handler())

	// Mock /api/v1/* endpoints returning real domain structs.
	mux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		role := m.role
		m.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"auth": domain.AuthenticatedPrincipal{
				Principal: domain.Principal{ID: "alice", Kind: role},
				Owner:     "alice",
			},
		})
	})
	mux.HandleFunc("/api/v1/views/team", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		v := m.team
		m.mu.Unlock()
		writeJSON(w, http.StatusOK, v)
	})
	// Empty DAG: every other gov view already pins its dossier labels against the no-goals-endpoint
	// fallback (shortID), so this stays empty rather than resolving handles out from under those assertions.
	mux.HandleFunc("/api/v1/views/goals", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, domain.GoalsView{ContractVersion: domain.ReadContractVersion, AsOf: time.Now(), DAG: []domain.DAGNode{}})
	})
	mux.HandleFunc("/api/v1/views/efficiency", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		if r.URL.Query().Get("from") != "" && r.URL.Query().Get("to") != "" {
			m.sawEffWindow = true
		}
		v := m.efficiency
		m.mu.Unlock()
		writeJSON(w, http.StatusOK, v)
	})
	mux.HandleFunc("/api/v1/views/evolution", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		v := m.evolution
		m.mu.Unlock()
		writeJSON(w, http.StatusOK, v)
	})
	mux.HandleFunc("/api/v1/views/dossiers/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/views/dossiers/")
		m.mu.Lock()
		rev := m.dossierRev
		m.mu.Unlock()
		writeJSON(w, http.StatusOK, domain.DossierView{
			ContractVersion: domain.ReadContractVersion,
			Dossier:         domain.Dossier{ID: domain.ID(id), Rev: rev, State: domain.DossierRunning},
		})
	})
	mux.HandleFunc("/api/v1/verdicts/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/deny") {
			http.NotFound(w, r)
			return
		}
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/verdicts/"), "/deny")
		m.mu.Lock()
		now := m.team.AsOf.Add(time.Minute)
		m.lastDeniedID = id
		for i := range m.team.RelayedVerdicts.Items {
			if string(m.team.RelayedVerdicts.Items[i].ID) == id {
				m.team.RelayedVerdicts.Items[i].DeniedAt = &now
				m.team.RelayedVerdicts.Items[i].DenyEligible = false
			}
		}
		m.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"id": id, "denied_at": now})
	})
	mux.HandleFunc("/api/v1/dossiers/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/steer") {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		confID, _ := body["resolves_conflict_id"].(string)
		m.mu.Lock()
		now := m.team.AsOf.Add(2 * time.Minute)
		m.dossierRev++
		m.lastResolvedConfID = confID
		for i := range m.team.Conflicts.Items {
			if string(m.team.Conflicts.Items[i].Conflict.ID) == confID {
				m.team.Conflicts.Items[i].Open = false
				m.team.Conflicts.Items[i].Conflict.ResolvedAt = &now
				resID := domain.ID("steer-res-1")
				m.team.Conflicts.Items[i].Conflict.ResolutionSteerID = &resID
			}
		}
		m.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"outcome": "applied"})
	})
	mux.HandleFunc("/api/v1/proposals/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		rest := strings.TrimPrefix(r.URL.Path, "/api/v1/proposals/")
		switch {
		case strings.HasSuffix(rest, "/approve"):
			id := strings.TrimSuffix(rest, "/approve")
			m.mu.Lock()
			m.lastApprovedPropID = id
			ver3 := int64(3)
			ver2 := int64(2)
			for i := range m.evolution.Proposals {
				if string(m.evolution.Proposals[i].ID) == id {
					m.evolution.Proposals[i].State = domain.ProposalPromoted
					m.evolution.Proposals[i].PromotedGenomeVer = &ver3
				}
			}
			for i := range m.evolution.PolicyVersions {
				m.evolution.PolicyVersions[i].Active = false
			}
			pv3 := domain.GenomeVersion{
				Track: domain.TrackPolicyPack, Version: ver3, Label: "policy-v3",
				SHA256:    "5555555555555555555555555555555555555555555555555555555555555555",
				ParentVer: &ver2, CreatedBy: domain.Principal{ID: "alice", Kind: domain.PrincipalHuman},
				Active: true, CreatedAt: m.evolution.AsOf.Add(time.Minute),
			}
			m.evolution.PolicyVersions = append(m.evolution.PolicyVersions, pv3)
			m.evolution.ActivePolicy = &pv3
			m.mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		case strings.HasSuffix(rest, "/reject"):
			id := strings.TrimSuffix(rest, "/reject")
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			reason, _ := body["reason"].(string)
			m.mu.Lock()
			m.lastRejectedPropID = id
			for i := range m.evolution.Proposals {
				if string(m.evolution.Proposals[i].ID) == id {
					m.evolution.Proposals[i].State = domain.ProposalRejected
					m.evolution.Proposals[i].DecisionReason = reason
				}
			}
			m.mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	})
	mux.HandleFunc("/api/v1/genome/rollback", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		track, _ := body["track"].(string)
		toVer, _ := body["to_version"].(float64)
		m.mu.Lock()
		m.lastRollbackTrack = track
		m.lastRollbackVer = int64(toVer)
		if track == string(domain.TrackPolicyPack) && m.evolution.ActivePolicy != nil {
			fromVer := m.evolution.ActivePolicy.Version
			nextVer := fromVer + 1
			for i := range m.evolution.PolicyVersions {
				m.evolution.PolicyVersions[i].Active = false
			}
			rb := domain.GenomeVersion{
				Track: domain.TrackPolicyPack, Version: nextVer, Label: fmt.Sprintf("policy-v%d", nextVer),
				SHA256:    "4444444444444444444444444444444444444444444444444444444444444444",
				ParentVer: &fromVer, RolledBackFrom: &fromVer,
				CreatedBy: domain.Principal{ID: "alice", Kind: domain.PrincipalHuman},
				Active:    true, CreatedAt: m.evolution.AsOf.Add(2 * time.Minute),
			}
			m.evolution.PolicyVersions = append(m.evolution.PolicyVersions, rb)
			m.evolution.ActivePolicy = &rb
		} else if track == string(domain.TrackRouterState) && m.evolution.ActiveRouter != nil {
			fromVer := m.evolution.ActiveRouter.Version
			nextVer := fromVer + 1
			for i := range m.evolution.RouterTrajectory {
				m.evolution.RouterTrajectory[i].Active = false
			}
			rb := domain.GenomeVersion{
				Track: domain.TrackRouterState, Version: nextVer, Label: fmt.Sprintf("router-v%d", nextVer),
				SHA256:    "1111111111111111111111111111111111111111111111111111111111111111",
				ParentVer: &fromVer, RolledBackFrom: &fromVer,
				CreatedBy: domain.Principal{ID: "alice", Kind: domain.PrincipalHuman},
				Active:    true, PayloadJSON: m.evolution.ActiveRouter.PayloadJSON,
				CreatedAt: m.evolution.AsOf.Add(3 * time.Minute),
			}
			m.evolution.RouterTrajectory = append(m.evolution.RouterTrajectory, rb)
			m.evolution.ActiveRouter = &rb
		}
		m.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	return mux
}

func ptrFloat(v float64) *float64 { return &v }

// --- Minimal fake web-shell & lib/* for isolated lane testing ---

const testShellIndexHTML = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <title>teuet web-gov test shell</title>
  <link rel="stylesheet" href="/styles.css">
</head>
<body>
  <header class="topbar"><strong>teuet</strong><nav><a href="#/team">Team</a> <a href="#/efficiency">Efficiency</a> <a href="#/evolution">Evolution</a></nav></header>
  <main id="app"></main>
  <div id="modal-root"></div>
  <aside id="evidence-drawer" hidden></aside>
  <script type="module" src="/app.js"></script>
</body>
</html>`

const testShellCSS = `
:root {
  --ink: #24312e; --muted: #5c6b67; --line: #cfd9d6; --line-soft: #dce4e1;
  --canvas: #f6f8f7; --surface: #ffffff; --surface-subtle: #eef1f0;
  --l0: #3d5a80; --l0-bg: #eaf0f7; --ok: #2a9d8f; --ok-bg: #e8f6f4;
  --rsi: #1f7a8c; --rsi-bg: #e6f3f6; --warn: #d08a1e; --warn-bg: #fdf5e6;
  --danger: #c8553d; --danger-bg: #fbeeea; --relayed: #7b5ea7; --relayed-bg: #f3eff9;
  --unavail: #687672; --unavail-bg: #eef1f0;
  --ease-out: cubic-bezier(0.2, 0, 0, 1); --ease-in-out: cubic-bezier(0.4, 0, 0.2, 1);
}
body { margin: 0; font-family: system-ui, sans-serif; background: var(--canvas); color: var(--ink); }
.topbar { background: var(--ink); color: #fff; padding: 10px 16px; display: flex; gap: 16px; }
.topbar a { color: #dce4e1; text-decoration: none; }
#app { max-width: 1180px; margin: 0 auto; padding: 16px; }
.panel { background: var(--surface); border: 1px solid var(--line); border-radius: 8px; padding: 14px; margin-bottom: 14px; }
.section-head { display: flex; justify-content: space-between; align-items: center; gap: 12px; margin-bottom: 10px; }
.kpi-strip, .metric-grid, .genome-grid, .paired-audit-grid, .conflict-positions { display: grid; gap: 10px; }
.kpi-strip, .metric-grid-4 { grid-template-columns: repeat(4, minmax(0, 1fr)); }
.metric-grid-3 { grid-template-columns: repeat(3, minmax(0, 1fr)); }
.genome-grid, .paired-audit-grid, .conflict-positions { grid-template-columns: repeat(2, minmax(0, 1fr)); }
.metric-block, .kpi-block, .item-row { border: 1px solid var(--line); border-radius: 6px; padding: 10px; background: var(--surface); }
.accent-relayed { border-left: 3px solid var(--relayed); }
.accent-warn { border-left: 3px solid var(--warn); }
.accent-ok { border-left: 3px solid var(--ok); }
.accent-danger { border-left: 3px solid var(--danger); }
.accent-rsi { border-left: 3px solid var(--rsi); }
.accent-l0 { border-left: 3px solid var(--l0); }
.badge-unavail { display: inline-block; border: 1px dashed var(--unavail); background: var(--unavail-bg); color: var(--unavail); padding: 2px 6px; border-radius: 4px; font-size: 12px; }
.pill { display: inline-block; padding: 2px 6px; border-radius: 4px; font-size: 12px; margin-right: 4px; }
.pill-measured { border: 1px solid var(--ok); background: var(--ok-bg); color: var(--ok); }
.pill-estimated { border: 1px dashed var(--warn); background: var(--warn-bg); color: var(--warn); }
.pill-relayed { background: var(--relayed-bg); color: var(--relayed); }
.pill-danger { background: var(--danger-bg); color: var(--danger); }
.pill-warn { background: var(--warn-bg); color: var(--warn); }
.pill-ok { background: var(--ok-bg); color: var(--ok); }
.pill-l0 { background: var(--l0-bg); color: var(--l0); }
.pill-rsi { background: var(--rsi-bg); color: var(--rsi); }
.pill-neutral { background: var(--surface-subtle); color: var(--ink); }
.data-table { width: 100%; border-collapse: collapse; font-size: 13px; }
.data-table th, .data-table td { border-bottom: 1px solid var(--line-soft); padding: 6px 8px; text-align: left; }
.mono { font-family: ui-monospace, monospace; }
.tabular { font-variant-numeric: tabular-nums; }
.muted { color: var(--muted); }
.trajectory-svg { width: 100%; max-height: 160px; display: block; }
`

const testShellAppJS = `
import { getMe } from './lib/api.js';
import * as insights from './views/insights.js';
import * as team from './views/activity.js';

const routes = { team, insights };
const legacy = { efficiency: 'efficiency', evolution: 'evolution' }; // old heads land on an Insights section

async function route() {
  const root = document.getElementById('app');
  const drawer = document.getElementById('evidence-drawer');
  const hash = (location.hash || '#/team').replace(/^#\/?/, '');
  const head = hash.split('/')[0] || 'team';
  const section = head === 'insights' ? (hash.split('/')[1] || 'efficiency').split('?')[0] : legacy[head];
  const mod = routes[section ? 'insights' : head] || team;
  const me = await getMe();
  const ctx = {
    me,
    params: {},
    route: { params: { section }, query: new URLSearchParams(location.hash.split('?')[1] || '') },
    openEvidence(request) {
      drawer.hidden = false;
      drawer.textContent = JSON.stringify(request);
    },
    async refresh() {
      await route();
    },
    openModal({ body }) {
      const m = document.getElementById('modal-root');
      m.replaceChildren(body);
    },
    closeModal() {
      document.getElementById('modal-root').replaceChildren();
    },
    toast() {},
    setFreshness() {},
    openModal({ body }) {
      const m = document.getElementById('test-modal') || document.body.appendChild(Object.assign(document.createElement('div'), { id: 'test-modal' }));
      m.replaceChildren(body);
    },
    closeModal() {
      document.getElementById('test-modal')?.remove();
    },
  };
  await mod.render(root, ctx);
}

window.addEventListener('hashchange', route);
route();
`

const testFakeLibAPIJS = `
async function req(method, path, body) {
  const opts = { method, headers: { 'Accept': 'application/json' } };
  if (body !== undefined) {
    opts.headers['Content-Type'] = 'application/json';
    opts.body = JSON.stringify(body);
  }
  const res = await fetch(path, opts);
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error || ('HTTP ' + res.status));
  return data;
}
function qs(params) {
  if (!params) return '';
  const sp = new URLSearchParams();
  for (const [k, v] of Object.entries(params)) {
    if (v != null && v !== '') sp.set(k, String(v));
  }
  const s = sp.toString();
  return s ? '?' + s : '';
}
export const getMe = () => req('GET', '/api/v1/auth/me');
export const getTeam = (f) => req('GET', '/api/v1/views/team' + qs(f));
export const getGoals = () => req('GET', '/api/v1/views/goals');
export const getEfficiency = (w) => req('GET', '/api/v1/views/efficiency' + qs(w));
export const getEvolution = () => req('GET', '/api/v1/views/evolution');
export const getDossier = (id) => req('GET', '/api/v1/views/dossiers/' + encodeURIComponent(id));
export const denyVerdict = (id, body) => req('POST', '/api/v1/verdicts/' + encodeURIComponent(id) + '/deny', body || {});
export const applySteer = (id, body) => req('POST', '/api/v1/dossiers/' + encodeURIComponent(id) + '/steer', body || {});
export const approveProposal = (id, body) => req('POST', '/api/v1/proposals/' + encodeURIComponent(id) + '/approve', body || {});
export const rejectProposal = (id, body) => req('POST', '/api/v1/proposals/' + encodeURIComponent(id) + '/reject', body || {});
export const rollbackGenome = (body) => req('POST', '/api/v1/genome/rollback', body || {});
`

const testFakeLibFormatJS = `
export const shortID = (id) => {
  const s = String(id || '');
  return s.length > 10 ? s.slice(0, 8) : (s || '—');
};
export const shortHash = (h) => {
  const s = String(h || '');
  return s.length > 12 ? s.slice(0, 12) : (s || '—');
};
export const getSnapshotTime = () => null;
export const zoneAbbr = () => 'UTC';
export const fmtTime = (ts) => ts ? String(ts).replace('T', ' ').replace('Z', ' UTC') : '—';
export const fmtRelative = (ts) => ts ? String(ts).slice(0, 16).replace('T', ' ') : '—';
export const fmtUSD = (v) => '$' + Number(v || 0).toFixed(2);
export const fmtPct = (v) => (Number(v || 0) * 100).toFixed(1) + '%';
export const fmtNum = (v, d = 2) => Number(v || 0).toFixed(d);
export const fmtDurationSec = (sec) => {
  const s = Math.round(Number(sec || 0));
  return s >= 60 ? Math.floor(s / 60) + 'm ' + (s % 60) + 's' : s + 's';
};
export const isHuman = (me) => {
  const p = me?.auth?.principal ?? me?.principal ?? me;
  return (p?.Kind ?? p?.kind) === 'human';
};
`
