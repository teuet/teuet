package cli

import (
	"context"
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/testutil"
)

type projection struct {
	kernel.Service
	view domain.NowView
}

func (p *projection) Now(context.Context) (domain.NowView, error) { return p.view, nil }

func measured[T any](value T) domain.Reading[T] {
	return domain.Measured(value, testTime)
}

func TestNow(t *testing.T) {
	const (
		waiting domain.ID = "id-dossier-wait1234"
		parked  domain.ID = "id-dossier-park5678"
	)
	ask := domain.Ask{
		ID: "id-ask-0000ask11111", Kind: "field_acceptance", Tier: "P1", Addressee: testActor.ID,
		Deadline: testTime.Add(time.Hour), DossierIDs: []domain.ID{waiting}, State: domain.AskOpen,
		Question: "Ready to ship?", Options: []string{"yes", "no"},
	}
	conflict := domain.SteerConflict{
		ID: "id-conf-000conf2222", DossierID: waiting,
		EffectiveSteerID: "id-steer-00effe3333", ChallengingSteerID: "id-steer-00chal4444",
	}
	parkReason := &domain.ParkReason{Kind: domain.ParkSteer, Text: "Pause work"}
	ops := &projection{
		view: domain.NowView{
			ContractVersion: domain.ReadContractVersion, AsOf: testTime,
			Inbox: measured([]domain.InboxGroup{{
				Addressee: testActor.ID, Tier: "P1", RootCauseKey: "acceptance", DossierIDs: []domain.ID{waiting},
				Asks: []domain.Ask{ask}, Conflicts: []domain.SteerConflict{conflict}, Alerts: []domain.Alert{},
				Evidence: domain.Evidence{EventIDs: []domain.ID{"ask-event"}, ArtifactHashes: []domain.Hash{}},
			}}),
			Waiting: measured([]domain.DossierWait{
				{DossierID: waiting, State: domain.DossierOpen, WaitingOn: domain.WaitNode, Since: testTime.Add(-3 * time.Minute),
					Detail: &domain.WaitDetail{Token: "filter_model_tier: required tier high, offered models: alice (mid)"}, Evidence: domain.Evidence{EventIDs: []domain.ID{"tier-wait-event"}, ArtifactHashes: []domain.Hash{}}},
				{DossierID: parked, State: domain.DossierParked, WaitingOn: domain.WaitNone, Since: testTime.Add(-2 * time.Hour), ParkReason: parkReason, Evidence: domain.EmptyEvidence()},
				{DossierID: "old-park", State: domain.DossierParked, WaitingOn: domain.WaitNone, Since: testTime.Add(-time.Hour), Evidence: domain.EmptyEvidence()},
			}),
			ActiveRuns: measured([]domain.ActiveRun{
				{Run: domain.Run{ID: "id-run-0000run11111", DossierID: ptr(waiting), Role: "worker", NodeID: "node-1", LeaseEpoch: 6, StartedAt: testTime.Add(-45 * time.Second), Cost: ptr(0.0), CostBasis: ptr(domain.BasisMeasured)}},
				{Run: domain.Run{ID: "run-2", Role: "verifier", LeaseEpoch: 1, StartedAt: testTime, Tokens: ptr(int64(100))}},
				{Run: domain.Run{ID: "run-3", Role: "reviewer", StartedAt: testTime, Cost: ptr(2.3), CostBasis: ptr(domain.BasisEstimated)}},
			}),
			Unclaimed: measured([]domain.UnclaimedItem{{
				ID: "id-item-000item9999", ObservationID: "id-obs-0000obs88888",
				RepoID: "id-repo-000repo1111", Ref: "refs/heads/main",
				GitOID: "1234567890abcdef1234567890abcdef12345678", ShortOID: "1234567",
				State: domain.UnclaimedOpen, ObservedAt: testTime.Add(-12 * time.Minute), ExpiresAt: testTime.Add(24 * time.Hour),
			}}),
			Repositories: measured([]domain.RepositoryStatus{
				{RepoID: "id-repo-000repo1111", LastSuccess: measured(testTime.Add(-time.Minute))},
				{RepoID: "id-repo-000repo2222", LastSuccess: domain.Unavailable[time.Time]("no successful repository scan", testTime)},
			}),
			Nodes:          domain.Unavailable[[]domain.NodeStatus]("node heartbeat feed is not available yet", testTime),
			Pools:          domain.Unavailable[[]domain.PoolSnapshot]("provider pool feed is not available yet", testTime),
			DetectorAlerts: domain.Unavailable[int]("phase_2_detector_catalog", testTime),
			NodeHealth:     domain.Unavailable[int]("node heartbeat feed is not available yet", testTime),
			Quota:          domain.Unavailable[float64]("provider quota feed is not available yet", testTime),
			Budget:         measured(0.0),
		},
	}
	home := t.TempDir()
	start := &operator{l0: &queryWatcher{projection: ops}, actor: testActor, clock: fixedClock{}}
	startCommandSocket(t, home, start)

	// Default output is compact human-readable text.
	var textOut strings.Builder
	if exit := Run(t.Context(), []string{"--home", home, "now"}, nil, &textOut, io.Discard); exit != 0 {
		t.Fatalf("now text exit = %d", exit)
	}
	text := textOut.String()
	for _, want := range []string{
		"Now (as of 2026-01-02 03:04 UTC)",
		"Inbox (2)",
		"[P1] ask11111",
		"due in 1h",
		"conf2222",
		"Waiting (3)",
		"reason=Model tier unavailable (required tier high, offered models: alice (mid))",
		"wait1234",
		"3m ago",
		"park5678",
		`reason="Pause work"`,
		"2h ago",
		"old-park  parked",
		"park_reason unavailable (" + missingParkReason + ")",
		"Running (3)",
		"run11111",
		"45s ago",
		"Unclaimed (1)",
		"item9999",
		"repo=repo1111",
		"refs/heads/main",
		"1234567",
		"12m ago",
		"expires in 1d",
		"Repositories (2)",
		"repo1111",
		"scanned 1m ago",
		"repo2222",
		"unavailable (no successful repository scan)",
		"Alerts",
		"detectors: unavailable",
		"nodes:     unavailable",
		"quota:     unavailable",
		"budget:    $0.00 (measured)",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("now text missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "Empty:") {
		t.Errorf("non-empty sections should not appear under Empty:\n%s", text)
	}

	// --json returns the full versioned JSON view.
	var out strings.Builder
	if exit := Run(t.Context(), []string{"--home", home, "now", "--json"}, nil, &out, io.Discard); exit != 0 {
		t.Fatalf("now --json exit = %d", exit)
	}
	var got struct {
		domain.NowView
		ActiveRuns domain.Reading[[]struct {
			ID         domain.ID
			DossierID  *domain.ID `json:"dossier_id"`
			Role       domain.RunRole
			NodeID     domain.ID `json:"node_id"`
			LeaseEpoch int64     `json:"lease_epoch"`
			StartedAt  time.Time `json:"started_at"`
			Tokens     domain.Reading[int64]
			Cost       domain.Reading[float64]
		}] `json:"active_runs"`
		Unclaimed domain.Reading[[]struct {
			domain.UnclaimedItem
			ClaimArgs []string `json:"claim_args"`
		}] `json:"unclaimed"`
	}
	if err := json.Unmarshal([]byte(out.String()), &got); err != nil {
		t.Fatal(err)
	}
	if got.ContractVersion != ops.view.ContractVersion || got.AsOf != testTime {
		t.Fatalf("Now version or freshness: %+v", got)
	}
	group := (*got.Inbox.Value)[0]
	if row := group.Asks[0]; row.ID != ask.ID || row.Kind != ask.Kind || row.Tier != ask.Tier || row.Deadline != ask.Deadline || !reflect.DeepEqual(row.DossierIDs, ask.DossierIDs) {
		t.Fatalf("Ask row = %+v", row)
	}
	if group.Conflicts[0] != conflict || !reflect.DeepEqual(group.Evidence.EventIDs, []domain.ID{"ask-event"}) {
		t.Fatalf("inbox evidence or contest changed: %+v", group)
	}
	wait := (*got.Waiting.Value)[0]
	if wait.DossierID != waiting || wait.State != domain.DossierOpen || wait.WaitingOn != domain.WaitNode || wait.Evidence.EventIDs[0] != "tier-wait-event" {
		t.Fatalf("wait = %+v", wait)
	}
	park := (*got.Waiting.Value)[1]
	if park.DossierID != parked || park.State != domain.DossierParked || !reflect.DeepEqual(park.ParkReason, parkReason) {
		t.Fatalf("parked row = %+v", park)
	}
	if !strings.Contains(out.String(), `"park_reason_unavailable": "`+missingParkReason+`"`) {
		t.Fatalf("missing park reason was lost: %s", &out)
	}
	if item := (*got.Unclaimed.Value)[0]; item.ID != "id-item-000item9999" || item.ObservationID != "id-obs-0000obs88888" ||
		item.RepoID != "id-repo-000repo1111" || item.Ref != "refs/heads/main" || item.ShortOID != "1234567" ||
		!item.ObservedAt.Equal(testTime.Add(-12*time.Minute)) ||
		item.ExpiresAt.IsZero() || !reflect.DeepEqual(item.ClaimArgs, []string{"claim", "--item", "id-item-000item9999"}) {
		t.Fatalf("unclaimed item = %+v", item)
	}
	if repos := *got.Repositories.Value; *repos[0].LastSuccess.Value != testTime.Add(-time.Minute) || repos[1].LastSuccess.Unavailable == "" {
		t.Fatalf("repository freshness = %+v", repos)
	}
	runs := *got.ActiveRuns.Value
	if r := runs[0]; r.ID != "id-run-0000run11111" || *r.DossierID != waiting || r.Role != "worker" || r.NodeID != "node-1" || r.LeaseEpoch != 6 || r.StartedAt != testTime.Add(-45*time.Second) {
		t.Fatalf("active run = %+v", r)
	}
	if runs[0].Cost.Value == nil || *runs[0].Cost.Value != 0 || *runs[0].Cost.Basis != domain.BasisMeasured || *runs[2].Cost.Basis != domain.BasisEstimated {
		t.Fatalf("run cost basis = %+v, %+v", runs[0].Cost, runs[2].Cost)
	}
	if runs[1].Cost.Value != nil || !strings.Contains(runs[1].Cost.Unavailable, "cost") || *runs[1].Cost.Freshness != testTime || *runs[1].Tokens.Value != 100 {
		t.Fatalf("missing run cost = %+v", runs[1])
	}
	for _, check := range []struct {
		label, reason string
		value         bool
		fresh         *time.Time
	}{
		{"detector", got.DetectorAlerts.Unavailable, got.DetectorAlerts.Value != nil, got.DetectorAlerts.Freshness},
		{"heartbeat", got.NodeHealth.Unavailable, got.NodeHealth.Value != nil, got.NodeHealth.Freshness},
		{"quota", got.Quota.Unavailable, got.Quota.Value != nil, got.Quota.Freshness},
	} {
		if check.value || !strings.Contains(check.reason, check.label) || check.fresh == nil || *check.fresh != testTime {
			t.Errorf("missing %s = %+v", check.label, check)
		}
	}
	if got.Budget.Value == nil || *got.Budget.Value != 0 || *got.Budget.Basis != domain.BasisMeasured || *got.Budget.Freshness != testTime {
		t.Fatalf("measured budget = %+v", got.Budget)
	}
}

// TestUserOutputHasNoPhaseZero covers requirement 4: an unavailable feed's reason must
// read as plain product wording, never leak an internal project-phase label like
// "Phase 0" into `now` or `metrics` output (text or JSON).
func TestUserOutputHasNoPhaseZero(t *testing.T) {
	l0 := &projection{view: domain.NowView{
		ContractVersion: domain.ReadContractVersion, AsOf: testTime,
		Inbox: measured([]domain.InboxGroup{}), Waiting: measured([]domain.DossierWait{}),
		ActiveRuns: measured([]domain.ActiveRun{}), Unclaimed: measured([]domain.UnclaimedItem{}),
		Repositories:   measured([]domain.RepositoryStatus{}),
		Nodes:          domain.Unavailable[[]domain.NodeStatus]("node heartbeat feed is not available yet", testTime),
		Pools:          domain.Unavailable[[]domain.PoolSnapshot]("provider pool feed is not available yet", testTime),
		DetectorAlerts: domain.Unavailable[int]("detector catalog is not available yet", testTime),
		NodeHealth:     domain.Unavailable[int]("node heartbeat feed is not available yet", testTime),
		Quota:          domain.Unavailable[float64]("provider quota feed is not available yet", testTime),
		Budget:         measured(0.0),
	}}
	home := t.TempDir()
	report := fakeReporter(func(context.Context, domain.TimeRange) (metrics.Report, error) {
		return metrics.Report{AsOf: testTime, Window: domain.TimeRange{From: testTime, To: testTime}}, nil
	})
	startCommandSocket(t, home, &operator{l0: l0, actor: testActor, clock: fixedClock{}, metrics: report})

	for _, args := range [][]string{
		{"now"}, {"now", "--json"},
		{"metrics"}, {"metrics", "--json"},
	} {
		out := runRenderCommand(t, home, args...)
		if strings.Contains(out, "Phase 0") {
			t.Fatalf("output of %v leaks \"Phase 0\":\n%s", args, out)
		}
	}
}

type queryWatcher struct {
	*projection
	repos []domain.Repository
}

func (q *queryWatcher) Repositories(context.Context) ([]domain.Repository, error) {
	return q.repos, nil
}

func TestNowUnclaimedGroupingAndListing(t *testing.T) {
	const (
		repoA domain.ID = "id-repo-0000aaaa1111"
		repoB domain.ID = "id-repo-0000bbbb2222"
	)
	makeItem := func(suffix string, repo domain.ID, ref, shaPrefix string, age time.Duration) domain.UnclaimedItem {
		oid := shaPrefix + strings.Repeat("0", 40-len(shaPrefix))
		return domain.UnclaimedItem{
			ID:            domain.ID("id-item-0000" + suffix),
			ObservationID: domain.ID("id-obs-00000" + suffix),
			RepoID:        repo,
			Ref:           ref,
			GitOID:        oid,
			ShortOID:      domain.ShortGitOID(oid),
			State:         domain.UnclaimedOpen,
			ObservedAt:    testTime.Add(-age),
			ExpiresAt:     testTime.Add(7*24*time.Hour - age),
		}
	}
	items := []domain.UnclaimedItem{
		// 7 items on repoA refs/heads/feat (should group and show newest 3 + "... 4 more")
		makeItem("feat0001", repoA, "refs/heads/feat", "1111111", 70*time.Minute),
		makeItem("feat0002", repoA, "refs/heads/feat", "2222222", 60*time.Minute),
		makeItem("feat0003", repoA, "refs/heads/feat", "3333333", 50*time.Minute),
		makeItem("feat0004", repoA, "refs/heads/feat", "4444444", 40*time.Minute),
		makeItem("feat0005", repoA, "refs/heads/feat", "5555555", 30*time.Minute),
		makeItem("feat0006", repoA, "refs/heads/feat", "6666666", 20*time.Minute),
		makeItem("feat0007", repoA, "refs/heads/feat", "7777777", 10*time.Minute),
		// 2 items on repoA refs/heads/main (<= 5, no group truncation)
		makeItem("main0001", repoA, "refs/heads/main", "aaaa111", 5*time.Minute),
		makeItem("main0002", repoA, "refs/heads/main", "aaaa222", 2*time.Minute),
		// 6 items on repoB refs/heads/dev (should group and show newest 3 + "... 3 more")
		makeItem("dev00001", repoB, "refs/heads/dev", "b111111", 6*time.Hour),
		makeItem("dev00002", repoB, "refs/heads/dev", "b222222", 5*time.Hour),
		makeItem("dev00003", repoB, "refs/heads/dev", "b333333", 4*time.Hour),
		makeItem("dev00004", repoB, "refs/heads/dev", "b444444", 3*time.Hour),
		makeItem("dev00005", repoB, "refs/heads/dev", "b555555", 2*time.Hour),
		makeItem("dev00006", repoB, "refs/heads/dev", "b666666", 1*time.Hour),
	}
	ops := &projection{view: domain.NowView{
		ContractVersion: domain.ReadContractVersion,
		AsOf:            testTime,
		Inbox:           measured([]domain.InboxGroup{}),
		Waiting:         measured([]domain.DossierWait{}),
		ActiveRuns:      measured([]domain.ActiveRun{}),
		Unclaimed:       measured(items),
		Repositories:    measured([]domain.RepositoryStatus{}),
	}}
	home := t.TempDir()
	qw := &queryWatcher{
		projection: ops,
		repos:      []domain.Repository{{ID: repoA, Root: "/work/a"}, {ID: repoB, Root: "/work/b"}},
	}
	startCommandSocket(t, home, &operator{l0: qw, actor: testActor, clock: fixedClock{}})

	// 1. Default `teuet now`: collapses groups > 5 to newest 3 + ellipsis hint.
	var out strings.Builder
	if exit := Run(t.Context(), []string{"--home", home, "now"}, nil, &out, io.Discard); exit != 0 {
		t.Fatalf("now exit = %d", exit)
	}
	nowText := out.String()
	for _, want := range []string{
		"Unclaimed (15)",
		"repo=aaaa1111  refs/heads/feat (7 items)",
		"feat0007  repo=aaaa1111  refs/heads/feat  7777777  10m ago",
		"feat0006  repo=aaaa1111  refs/heads/feat  6666666  20m ago",
		"feat0005  repo=aaaa1111  refs/heads/feat  5555555  30m ago",
		"… 4 more, `teuet now --unclaimed --all`",
		"main0002  repo=aaaa1111  refs/heads/main  aaaa222  2m ago",
		"main0001  repo=aaaa1111  refs/heads/main  aaaa111  5m ago",
		"repo=bbbb2222  refs/heads/dev (6 items)",
		"dev00006  repo=bbbb2222  refs/heads/dev  b666666  1h ago",
		"… 3 more, `teuet now --unclaimed --all`",
	} {
		if !strings.Contains(nowText, want) {
			t.Errorf("now text missing %q:\n%s", want, nowText)
		}
	}
	for _, hidden := range []string{"feat0001", "feat0004", "dev00001", "dev00003"} {
		if strings.Contains(nowText, hidden) {
			t.Errorf("now text should hide older item %q when grouped:\n%s", hidden, nowText)
		}
	}

	// 2. `teuet now --unclaimed`: unclaimed-only section, still grouped when > 5.
	out.Reset()
	if exit := Run(t.Context(), []string{"--home", home, "now", "--unclaimed"}, nil, &out, io.Discard); exit != 0 {
		t.Fatalf("now --unclaimed exit = %d", exit)
	}
	unclaimedOnly := out.String()
	if strings.Contains(unclaimedOnly, "Alerts") || strings.Contains(unclaimedOnly, "Empty:") {
		t.Errorf("now --unclaimed should omit non-unclaimed sections:\n%s", unclaimedOnly)
	}
	if !strings.Contains(unclaimedOnly, "… 4 more, `teuet now --unclaimed --all`") {
		t.Errorf("now --unclaimed should still collapse >5 groups:\n%s", unclaimedOnly)
	}

	// 3. `teuet now --unclaimed --all`: expands all 15 items without truncation.
	out.Reset()
	if exit := Run(t.Context(), []string{"--home", home, "now", "--unclaimed", "--all"}, nil, &out, io.Discard); exit != 0 {
		t.Fatalf("now --unclaimed --all exit = %d", exit)
	}
	allText := out.String()
	if strings.Contains(allText, "… ") {
		t.Errorf("now --unclaimed --all should not truncate:\n%s", allText)
	}
	for _, want := range []string{"feat0001", "feat0007", "main0001", "dev00001", "dev00006"} {
		if !strings.Contains(allText, want) {
			t.Errorf("now --unclaimed --all missing %q:\n%s", want, allText)
		}
	}

	// 4. `teuet unclaimed`: lists all items; supports --repo short ID and --ref filters, and --json.
	out.Reset()
	if exit := Run(t.Context(), []string{"--home", home, "unclaimed"}, nil, &out, io.Discard); exit != 0 {
		t.Fatalf("unclaimed exit = %d", exit)
	}
	if out.String() != allText {
		t.Fatalf("unclaimed listing should show all items:\n%s", &out)
	}
	for _, flag := range []string{"--all", "--all=false"} {
		if got := runRenderCommand(t, home, "unclaimed", flag, "--text"); got != allText {
			t.Fatalf("unclaimed %s should show all items:\n%s", flag, got)
		}
	}
	out.Reset()
	if exit := Run(t.Context(), []string{"--home", home, "unclaimed", "--repo", "aaaa1111", "--ref", "refs/heads/feat"}, nil, &out, io.Discard); exit != 0 {
		t.Fatalf("filtered unclaimed exit = %d", exit)
	}
	filtered := out.String()
	if !strings.Contains(filtered, "Unclaimed (7)") || !strings.Contains(filtered, "feat0001") || strings.Contains(filtered, "main0001") || strings.Contains(filtered, "dev00006") {
		t.Fatalf("filtered unclaimed = \n%s", filtered)
	}
	out.Reset()
	if exit := Run(t.Context(), []string{"--home", home, "unclaimed", "--json"}, nil, &out, io.Discard); exit != 0 {
		t.Fatalf("unclaimed --json exit = %d", exit)
	}
	var jsonList struct {
		Unclaimed domain.Reading[[]domain.UnclaimedItem] `json:"unclaimed"`
	}
	if err := json.Unmarshal([]byte(out.String()), &jsonList); err != nil || jsonList.Unclaimed.Value == nil || len(*jsonList.Unclaimed.Value) != 15 {
		t.Fatalf("unclaimed --json = %+v, err=%v", jsonList, err)
	}
}

func TestTerminalSaysWhatIsNeeded(t *testing.T) {
	now := func(waits ...domain.DossierWait) string {
		return formatNowWithOptions(encodeNow(domain.NowView{AsOf: testTime, Waiting: measured(waits)}), false)
	}
	delivered := func(id domain.ID, on domain.WaitingOn) domain.DossierWait {
		return domain.DossierWait{DossierID: id, State: domain.DossierDelivered, WaitingOn: on, Since: testTime}
	}
	noNode := domain.DossierWait{DossierID: "gpu-item", State: domain.DossierOpen, WaitingOn: domain.WaitNode, Since: testTime,
		Detail: &domain.WaitDetail{Token: kernel.CapabilityWaitPrefix + "gpu"}}
	approval := delivered("alice-item", domain.WaitHuman)
	approval.Detail = &domain.WaitDetail{Token: kernel.ApprovalWait}
	item := func(changed string, independence domain.ReviewerIndependence, wait *domain.DossierWait) string {
		return formatDossierView(encodeDossier(domain.DossierView{
			AsOf:    testTime,
			Dossier: domain.Dossier{Delivery: &domain.Delivery{ArtifactSHA256: "abc", IntentRev: 1, DeliveredAt: testTime}},
			Change:  &domain.ChangeSummary{Closeout: &domain.ApproachCloseout{Changed: changed}},
			Runs:    []domain.Run{{ID: "review", Role: domain.RunReviewer, ReviewerIndependence: independence}},
			Wait:    wait,
		}), testTime)
	}
	var help strings.Builder
	Run(t.Context(), []string{"dossier", "add", "--help"}, nil, &help, &help)

	const outside, sameVendor = "(intent rev 1, just now)  Changed on the external system\n", "same vendor as the author"
	for _, tc := range []struct{ name, text, want, not string }{
		{"decisions of a person only", now(
			delivered("alice-item", domain.WaitHuman), delivered("review-item", domain.WaitNone),
			delivered("node-item", domain.WaitNode), delivered("outside-item", domain.WaitExternal),
			domain.DossierWait{DossierID: "open-item", State: domain.DossierOpen, WaitingOn: domain.WaitHuman, Since: testTime},
			delivered("bob-item", domain.WaitHuman)),
			"  awaiting approve/reject: " + "ice-item, bob-item\n", ""},
		{"no decision due", now(delivered("review-item", domain.WaitNone)), "waiting_on=none", "awaiting approve/reject"},
		{"delivery from outside", item(kernel.ChangedOutside, "", nil), outside, sameVendor},
		{"delivery of a worker", item("Adds a flag", domain.ReviewerSessionOnly, nil), sameVendor, "external system"},
		{"approval without a check", now(approval), "reason=" + kernel.ApprovalWait + "\n  awaiting approve/reject: ", ""},
		{"missing capability in now", now(noNode), "reason=no node offers the capability gpu\n", ""},
		{"missing capability of the item", item("", "", &noNode), "Reason:     no node offers the capability gpu\n", ""},
		{"cost cap", help.String(), "it limits nothing", "spend cap"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !strings.Contains(tc.text, tc.want) || tc.not != "" && strings.Contains(tc.text, tc.not) {
				t.Fatalf("want %q and not %q in:\n%s", tc.want, tc.not, tc.text)
			}
		})
	}
}

func TestNowEmptyAndCollapsed(t *testing.T) {
	p := &projection{view: domain.NowView{
		ContractVersion: domain.ReadContractVersion,
		AsOf:            testTime,
		Inbox:           measured([]domain.InboxGroup{}),
		Waiting:         measured([]domain.DossierWait{}),
		ActiveRuns:      measured([]domain.ActiveRun{}),
		Unclaimed:       measured([]domain.UnclaimedItem{}),
		Repositories:    measured([]domain.RepositoryStatus{}),
	}}
	home := t.TempDir()
	startCommandSocket(t, home, &operator{l0: p})
	data := runRenderCommand(t, home, "now", "--json")
	var rows struct {
		Inbox      domain.Reading[json.RawMessage] `json:"inbox"`
		ActiveRuns domain.Reading[json.RawMessage] `json:"active_runs"`
	}
	if err := json.Unmarshal([]byte(data), &rows); err != nil {
		t.Fatal(err)
	}
	for _, row := range []domain.Reading[json.RawMessage]{rows.Inbox, rows.ActiveRuns} {
		if row.Value == nil || string(*row.Value) != "[]" {
			t.Fatalf("inbox and runs should render as measured empty: %s", data)
		}
	}
	text := runRenderCommand(t, home, "now", "--text")
	if !strings.Contains(text, "Empty: Inbox, Waiting, Running, Unclaimed, Repositories") {
		t.Fatalf("empty sections should collapse:\n%s", text)
	}
	for _, header := range []string{"Inbox (", "Waiting (", "Running (", "Unclaimed (", "Repositories ("} {
		if strings.Contains(text, header) {
			t.Errorf("empty section header %q should be collapsed:\n%s", header, text)
		}
	}
}

func runRenderCommand(t *testing.T, home string, args ...string) string {
	t.Helper()
	var out, stderr strings.Builder
	if exit := Run(t.Context(), append([]string{"--home", home}, args...), nil, &out, &stderr); exit != 0 {
		t.Fatalf("teuet %v exit = %d: %s", args, exit, &stderr)
	}
	return out.String()
}

func TestRelativeTime(t *testing.T) {
	tests := []struct {
		t    time.Time
		want string
	}{
		{time.Time{}, "unknown"},
		{testTime, "just now"},
		{testTime.Add(-45 * time.Second), "45s ago"},
		{testTime.Add(-3 * time.Minute), "3m ago"},
		{testTime.Add(-5 * time.Hour), "5h ago"},
		{testTime.Add(-72 * time.Hour), "3d ago"},
		{testTime.Add(30 * time.Second), "in 30s"},
		{testTime.Add(15 * time.Minute), "in 15m"},
		{testTime.Add(4 * time.Hour), "in 4h"},
		{testTime.Add(48 * time.Hour), "in 2d"},
	}
	for _, tc := range tests {
		if got := relativeTime(tc.t, testTime); got != tc.want {
			t.Errorf("relativeTime(%v) = %q, want %q", tc.t, got, tc.want)
		}
	}
}

func testLocalDossierShow(t *testing.T) {
	d := domain.Dossier{
		ID: "id-dossier-000012345678", KRID: "id-kr-00000000aabbccdd", Owner: "alice", Rev: 4,
		State: domain.DossierDelivered, WaitingOn: domain.WaitHuman,
		ComplexityTier: ptr(domain.ComplexityM), Priority: ptr(2),
		Intent: domain.Intent{
			Rev: 2,
			IntentDraft: domain.IntentDraft{
				Goal:       "Ship compact CLI output",
				Acceptance: []domain.Check{{ID: "c1", Kind: domain.CheckHuman, Spec: "looks clean", Required: true}},
			},
		},
		DependsOn: []domain.ID{"id-dossier-0000dep00001"},
		Delivery: &domain.Delivery{
			ArtifactSHA256: "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789",
			IntentRev:      2,
			DeliveredAt:    testTime.Add(-3 * time.Minute),
		},
		CreatedAt:   testTime.Add(-2 * time.Hour),
		LastEventAt: testTime.Add(-3 * time.Minute),
	}
	home := t.TempDir()
	startCommandSocket(t, home, &operator{l0: &routes{dossiers: map[domain.ID]domain.Dossier{d.ID: d}}, actor: testActor, clock: fixedClock{}})
	text := runRenderCommand(t, home, "dossier", "show", string(d.ID), "--text")
	for _, want := range []string{
		"Dossier 12345678 (rev 4)",
		"State:      delivered (waiting_on: human)",
		"KR: aabbccdd",
		"Owner: alice",
		"Goal:       Ship compact CLI output (intent rev 2)",
		"c1 [human, required]: looks clean",
		"Depends on: dep00001",
		"Delivery:   abcdef012345 (intent rev 2, 3m ago)",
		"updated 3m ago, created 2h ago",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("dossier text missing %q:\n%s", want, text)
		}
	}
}

func TestMetrics(t *testing.T) {
	window := domain.TimeRange{From: testTime, To: testTime.Add(24 * time.Hour)}
	l0 := &projection{view: domain.NowView{
		AsOf: testTime, Repositories: measured([]domain.RepositoryStatus{{RepoID: "id-repo-0000repo1111", LastSuccess: measured(testTime.Add(-3 * time.Minute))}, {RepoID: "repo-elsewhere"}}),
	}}
	for _, bounds := range []struct {
		flags []string
		want  domain.TimeRange
	}{
		{},
		{flags: []string{"--from", "2026-01-02T11:04:05+08:00", "--to", "2026-01-03T03:04:05Z"}, want: window},
	} {
		report := fakeReporter(func(_ context.Context, got domain.TimeRange) (metrics.Report, error) {
			if got != bounds.want {
				t.Fatalf("metric window = %+v, want %+v", got, bounds.want)
			}
			return metrics.Report{
				ContractVersion: 1, MetricDefVer: 1, AsOf: testTime, Window: window, RepoIDs: []domain.ID{"id-repo-0000repo1111"},
				ConfirmedByBasis: map[domain.ConfirmBasis]int{domain.ConfirmHuman: 3},
				Measurements: []metrics.Measurement{
					{Name: metrics.ActiveCorrections, Ratio: &metrics.Ratio{Numerator: 1, Denominator: 3}, SampleSize: 3,
						Reading: domain.Reading[float64]{Freshness: ptr(testTime), Basis: ptr(domain.BasisMeasured)}, NamedDossiers: []domain.ID{"id-d-00000001", "id-d-00000002", "id-d-00000003"},
						Evidence: domain.Evidence{EventIDs: []domain.ID{"correction-1"}}},
					{Name: metrics.ExpiredRate, Ratio: &metrics.Ratio{Numerator: 0, Denominator: 4}, SampleSize: 4,
						Reading: measured(0.0), ObservationIDs: []domain.ID{"u1", "u2", "u3", "u4"}},
					{Name: metrics.LinkageRate, Reading: domain.Reading[float64]{Unavailable: "unscanned repository"}},
					{Name: metrics.ReportedDefectRate, Reading: measured(0.0), Ratio: &metrics.Ratio{Numerator: 0, Denominator: 12}, SampleSize: 12},
				},
			}, nil
		})
		home := t.TempDir()
		startCommandSocket(t, home, &operator{l0: l0, metrics: report})
		args := append([]string{"metrics"}, bounds.flags...)
		raw := runRenderCommand(t, home, append(args, "--json")...)
		var got metricView
		if err := json.Unmarshal([]byte(raw), &got); err != nil || strings.Contains(raw, "%") {
			t.Fatalf("metrics JSON = %s, err = %v", raw, err)
		}
		if got.MetricDefVer != 1 || got.ContractVersion != 1 || got.ConfirmedByBasis[domain.ConfirmHuman] != 3 || got.From != window.From || got.To != window.To {
			t.Fatalf("metric header = %+v", got)
		}
		if got.SessionScope.Unavailable == "" || got.SessionScope.Value != nil || len(*got.RepoFreshness.Value) != 1 || !strings.Contains(got.GitScope, "outside") {
			t.Fatalf("metric source scope = %+v", got)
		}
		m := got.Measurements
		if m[0].Fraction != "1/3" || m[0].Reading.Value != nil || !reflect.DeepEqual(m[0].NamedDossiers, []domain.ID{"id-d-00000001", "id-d-00000002", "id-d-00000003"}) || m[0].Evidence.EventIDs[0] != "correction-1" || m[0].Reading.Unavailable != "" {
			t.Fatalf("small correction cohort = %+v", m[0])
		}
		if m[1].Fraction != "0/4" || m[1].Reading.Value != nil || len(m[1].ObservationIDs) != 4 || *m[1].Reading.Basis != domain.BasisMeasured {
			t.Fatalf("measured zero fraction = %+v", m[1])
		}
		if m[2].Reading.Unavailable != "unscanned repository" || m[2].Reading.Value != nil || *m[2].Reading.Freshness != testTime {
			t.Fatalf("unavailable metric = %+v", m[2])
		}
		if m[3].Reading.Value == nil || *m[3].Reading.Value != 0 || *m[3].Reading.Basis != domain.BasisMeasured {
			t.Fatalf("measured zero = %+v", m[3])
		}
		text := runRenderCommand(t, home, append(args, "--text")...)
		for _, want := range []string{
			"METRIC", "VALUE / STATUS", "SAMPLES", "BASIS",
			"1/3 (small sample) [00000001,00000002,00000003]",
			"0/4 (small sample)",
			"unavailable (unscanned repository)",
			"0.00 (0/12)",
			"Confirmed by basis: human=3",
			"repo1111 (scanned 3m ago)",
			"Session scope: unavailable",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("metrics text missing %q:\n%s", want, text)
			}
		}
		if strings.Contains(text, "%") {
			t.Errorf("metrics text should not show percentages for small cohorts:\n%s", text)
		}
	}
}

type summaryRoutes struct{ *routes }

func (summaryRoutes) Outbox(context.Context, int64, int) ([]domain.OutboxRow, error) {
	return nil, nil
}

func TestOperatorTextSummaries(t *testing.T) {
	tests := []struct {
		args  []string
		steer steer.Result
		want  string
		err   string
	}{
		{args: strings.Fields("objective priority --objective id-obj-000011112222 --priority 3"),
			want: "objective 11112222 priority set to 3"},
		{args: strings.Fields("repo add --path /work/app --all"),
			want: "repo repo-1 registered: /work/app (all history)"},
		{args: strings.Fields("repo add --path /work/app --since 2025-12-26T03:04:00Z"),
			want: "repo repo-1 registered: /work/app (since 2025-12-26 03:04 UTC)"},
		{args: strings.Fields("claim --item id-u-0000eeee5555 --dossier id-d-0000cccc3333 --base-rev 1"),
			want: "claimed item eeee5555 -> dossier cccc3333 (rev 2, delivered)"},
		{args: strings.Fields("steer --scope park --dossier id-d-0000cccc3333 --base-rev 3 --reason Pause"),
			steer: steer.Result{Outcome: steer.Applied, CurrentRev: 4, Steer: &domain.Steer{ID: "id-s-0000ffff6666", DossierID: "id-d-0000cccc3333", Scope: domain.SteerPark}},
			want:  "steer ffff6666 applied to dossier cccc3333 (scope=park, rev 4)"},
		{args: strings.Fields("steer --scope park --dossier id-d-0000cccc3333 --base-rev 5 --reason Pause"),
			steer: steer.Result{Outcome: steer.RateLimited, CurrentRev: 5, RetryAt: ptr(time.Date(2026, 1, 2, 3, 34, 5, 0, time.UTC))},
			want:  "steer rate-limited on dossier cccc3333 (current rev 5): interrupting correction limit reached; next accepted at 2026-01-02T03:34:05Z; use `teuet say` to reach the running worker without ending it",
			err:   "interrupting correction limit reached"},
		{args: strings.Fields("verdict --dossier id-d-0000cccc3333 --intent-rev 2 --artifact abcdef0123456789 --decision approve --reason LGTM"),
			want: `verdict v-1 approve on dossier cccc3333 (intent rev 2, artifact abcdef012345): "LGTM"`},
		{args: []string{"ask", "open", "--kind", "authorization", "--dossier", "d-1", "--question", "Deploy?", "--tier", "P1", "--option", "yes"},
			want: `ask ask-1 opened [P1] (authorization, due in 1h): "Deploy?"`},
		{args: strings.Fields("ask answer --ask id-a-00005678efgh --option yes"),
			want: `ask 5678efgh answered: "yes"`},
		{args: strings.Fields("ask withdraw --ask id-a-00005678efgh"),
			want: "ask 5678efgh withdrawn"},
		{args: strings.Fields("defect report --dossier id-d-0000cccc3333 --follow-up id-d-0000ffff9999"),
			want: "defect reported on dossier cccc3333 (follow-up ffff9999)"},
		{args: strings.Fields("events --after 41"), want: "no events after cursor 41"},
	}
	for _, tc := range tests {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			home := testutil.SocketDir(t)
			l0 := summaryRoutes{&routes{steerResult: tc.steer}}
			startCommandSocket(t, home, &operator{l0: l0, actor: testActor, clock: fixedClock{}, git: &gitRoutes{discoverOut: "/work/app"}})
			args := append([]string{"--home", home, "--text"}, tc.args...)
			var out, stderr strings.Builder
			exit := Run(t.Context(), args, nil, &out, &stderr)
			if tc.err == "" && exit != 0 || tc.err != "" && (exit != 1 || !strings.Contains(stderr.String(), tc.err)) {
				t.Fatalf("exit = %d, stderr = %q, want error %q", exit, &stderr, tc.err)
			}
			if out.String() != tc.want+"\n" {
				t.Fatalf("summary = %q, want %q", &out, tc.want+"\n")
			}
		})
	}
}

func TestSupervisorAskExcludedFromInboxCount(t *testing.T) {
	at := time.Date(2030, 1, 2, 3, 4, 0, 0, time.UTC)
	view := domain.NowView{
		AsOf:           at,
		SupervisorAsks: []domain.Ask{{ID: "alice-held", Question: "Review the retry logs?", SupervisorSince: &at}},
		Inbox: domain.Measured([]domain.InboxGroup{{Addressee: "alice", Asks: []domain.Ask{
			{ID: "alice-owner", Question: "Decide whether to retry.", OwnerReason: "The logs were checked."},
		}}}, at),
	}
	got := formatNowWithOptions(encodeNow(view), false)
	for _, want := range []string{"Inbox (1)", "with the supervisor since", "The logs were checked."} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %s", want, got)
		}
	}
}
