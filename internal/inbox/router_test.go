package inbox_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/store"
)

var (
	epoch = time.Date(2026, 4, 1, 8, 0, 0, 0, time.UTC)
	owner = domain.ID("human-1")
	other = domain.ID("human-2")
)

func TestAggregateEmpty(t *testing.T) {
	groups, err := inbox.New(nil).Aggregate(t.Context(), &mem{}, epoch)
	if err != nil || groups == nil || len(groups) != 0 {
		t.Fatalf("empty inbox = %#v, %v", groups, err)
	}
}

func TestAggregateRootCauseTiers(t *testing.T) {
	now := epoch
	soon := now.Add(inbox.P1DigestInterval)
	later := soon.Add(time.Microsecond)
	pool := domain.ID("pool-a")
	cause := "(quota_exhausted, pool-a)"
	db := &mem{
		asks: []domain.Ask{
			ask("ask-b", domain.AskProductTradeoff, owner, cause, domain.InboxP1, []domain.ID{"d2", "d1"}, later, domain.AskOpen),
			ask("ask-a", domain.AskIrreversibleRisk, owner, cause, domain.InboxP1, []domain.ID{"d1"}, soon, domain.AskOpen),
			ask("ask-fyi", domain.AskFieldAcceptance, other, "", domain.InboxFYI, []domain.ID{"d3"}, later, domain.AskOpen),
			ask("ask-closed", domain.AskAuthorization, owner, cause, domain.InboxP0, []domain.ID{"d1"}, soon, domain.AskAnswered),
			ask("ask-solo", domain.AskAuthorization, owner, "", domain.InboxP1, []domain.ID{"d4"}, later, domain.AskOpen),
			ask("ask-other", domain.AskProductTradeoff, other, cause, domain.InboxP1, []domain.ID{"d9"}, later, domain.AskOpen),
		},
		alerts: []domain.Alert{
			alert("alert-failover", domain.AlertFailover, owner, cause, domain.InboxP1, []domain.ID{"d2"}, &pool),
			alert("alert-credential", domain.AlertCredentialInvalid, owner, "credential_invalid:pool-b", domain.InboxFYI, nil, nil),
			alert("alert-stop", domain.AlertBudgetStop, other, "budget:team", domain.InboxP1, []domain.ID{"d8"}, nil),
			alert("alert-warn", domain.AlertBudgetWarning, other, "budget:warn", domain.InboxFYI, nil, nil),
			{ID: "alert-closed", Kind: domain.AlertFailover, RootCauseKey: cause, Addressee: owner, Tier: domain.InboxP0, State: domain.AlertResolved, OpenedAt: now},
		},
		events: []domain.AuditRow{
			{EventID: "ev-ask-a", Kind: domain.EventAskOpened, EntityKind: domain.EntityAsk, EntityID: "ask-a"},
			{EventID: "ev-ask-b", Kind: domain.EventAskOpened, EntityKind: domain.EntityAsk, EntityID: "ask-b"},
			{EventID: "ev-failover", Kind: domain.EventAlertOpened, EntityKind: domain.EntityAlert, EntityID: "alert-failover"},
		},
	}

	groups, err := inbox.New(nil).Aggregate(t.Context(), db, now.In(time.FixedZone("UTC+8", 8*60*60)))
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 7 {
		t.Fatalf("groups = %d, want 7: %#v", len(groups), summarize(groups))
	}
	// P0, then P1, then FYI. Ties break by addressee, root cause, and item id.
	assertGroup(t, groups[0], owner, cause, domain.InboxP0, []domain.ID{"ask-a", "ask-b"}, []domain.ID{"alert-failover"}, []domain.ID{"d1", "d2"}, []domain.ID{"ev-ask-a", "ev-ask-b", "ev-failover"})
	assertGroup(t, groups[1], owner, "credential_invalid:pool-b", domain.InboxP0, nil, []domain.ID{"alert-credential"}, nil, nil)
	assertGroup(t, groups[2], other, "budget:team", domain.InboxP0, nil, []domain.ID{"alert-stop"}, []domain.ID{"d8"}, nil)
	assertGroup(t, groups[3], owner, "", domain.InboxP1, []domain.ID{"ask-solo"}, nil, []domain.ID{"d4"}, nil)
	assertGroup(t, groups[4], other, cause, domain.InboxP1, []domain.ID{"ask-other"}, nil, []domain.ID{"d9"}, nil)
	assertGroup(t, groups[5], other, "", domain.InboxFYI, []domain.ID{"ask-fyi"}, nil, []domain.ID{"d3"}, nil)
	assertGroup(t, groups[6], other, "budget:warn", domain.InboxFYI, nil, []domain.ID{"alert-warn"}, nil, nil)

	failover := groups[0].Alerts[0]
	if failover.ID != "alert-failover" || failover.PoolID == nil || *failover.PoolID != pool {
		t.Fatalf("pool link = %+v", failover)
	}
	for _, group := range groups {
		if slices.ContainsFunc(group.Asks, func(ask domain.Ask) bool { return ask.ID == "ask-closed" }) {
			t.Fatal("answered Ask remained in the inbox")
		}
		if slices.ContainsFunc(group.Alerts, func(alert domain.Alert) bool { return alert.ID == "alert-closed" }) {
			t.Fatal("resolved alert remained in the inbox")
		}
	}
}

func TestAggregateReadErrorsAndCancel(t *testing.T) {
	broken := errors.New("fixture read failure")
	for _, stage := range []string{"Asks", "alerts", "audit findings", "inbox evidence"} {
		t.Run(stage, func(t *testing.T) {
			_, err := inbox.New(nil).Aggregate(t.Context(), &mem{fail: stage, err: broken, asks: []domain.Ask{{ID: "ask-open", State: domain.AskOpen}}}, epoch)
			if !errors.Is(err, broken) || !strings.Contains(err.Error(), stage) {
				t.Fatalf("error = %v", err)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := inbox.New(nil).Aggregate(ctx, &mem{}, epoch); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled aggregate returned %v", err)
	}
}

func TestAggregateAlertKinds(t *testing.T) {
	cases := []struct {
		kind  domain.AlertKind
		tier  domain.InboxTier
		cause string
		want  domain.InboxTier
	}{
		{domain.AlertCredentialInvalid, domain.InboxP1, "credential_invalid:pool-1", domain.InboxP0},
		{domain.AlertBudgetStop, domain.InboxFYI, "budget:100:team", domain.InboxP0},
		{domain.AlertDeadman, domain.InboxFYI, "deadman:2030-06-02", domain.InboxP0},
		{domain.AlertBudgetWarning, "", "budget:70:team", domain.InboxP1},
		{domain.AlertFailover, "", "failover:pool-1", domain.InboxP1},
		{domain.AlertDispatchStall, "", "dispatch_stall:codex", domain.InboxP1},
		{domain.AlertReadyUnrunnable, "", "ready_unrunnable:missing_capability", domain.InboxP1},
		{domain.AlertIdleWait, "", "idle_wait:l2:d1", domain.InboxP1},
		{domain.AlertLoop, "", "loop:wrong_approach:d1", domain.InboxP1},
	}
	db := &mem{}
	for i, tc := range cases {
		id := domain.ID(fmt.Sprintf("al-%02d", i))
		db.alerts = append(db.alerts, alert(id, tc.kind, owner, tc.cause, tc.tier, []domain.ID{"d1"}, nil))
		db.events = append(db.events, domain.AuditRow{
			EventID: domain.ID(fmt.Sprintf("ev-det-%02d", i)), Kind: domain.EventDetectorAlert,
			EntityKind: domain.EntityAlert, EntityID: id,
		})
	}
	groups, err := inbox.New(nil).Aggregate(t.Context(), db, epoch)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != len(cases) {
		t.Fatalf("groups = %d, want %d", len(groups), len(cases))
	}
	gotTier := map[string]domain.InboxTier{}
	for _, g := range groups {
		gotTier[g.RootCauseKey] = g.Tier
		if len(g.Evidence.EventIDs) != 1 {
			t.Fatalf("group %s detector evidence = %v, want 1 event", g.RootCauseKey, g.Evidence.EventIDs)
		}
	}
	for _, tc := range cases {
		if gotTier[tc.cause] != tc.want {
			t.Fatalf("alert %s tier = %s, want %s", tc.kind, gotTier[tc.cause], tc.want)
		}
	}
}

func TestInboxExcludesDecidedFindings(t *testing.T) {
	l3 := domain.ID("l3-1")
	db := &mem{
		findings: []domain.AuditFinding{
			// P0 is never capped/held even if HeldFromDigest is erroneously true.
			finding("f-p0-open", "d1", domain.AuditIntentDeviation, domain.SeverityP0, owner, domain.FindingOpen, true),
			// Open P1 and P2 findings wait for the next review or for L2.
			finding("f-p1-open", "d2", domain.AuditOverBuilding, domain.SeverityP1, l3, domain.FindingOpen, false),
			finding("f-p1-ack", "d2", domain.AuditOverBuilding, domain.SeverityP1, l3, domain.FindingAcknowledged, false),
			finding("f-p2", "d4", domain.AuditOverBuilding, domain.SeverityP2, l3, domain.FindingOpen, false),
			// Those L0 passed on from one key result share a group.
			passedOn(finding("f-passed-1", "d2", domain.AuditOverBuilding, domain.SeverityP1, l3, domain.FindingAcknowledged, false)),
			passedOn(finding("f-passed-2", "d3", domain.AuditMisprioritization, domain.SeverityP2, l3, domain.FindingAcknowledged, true)),
			// Closed findings never enter inbox.
			finding("f-acted", "d5", domain.AuditIntentDeviation, domain.SeverityP0, owner, domain.FindingActed, false),
			finding("f-dismissed", "d6", domain.AuditIntentDeviation, domain.SeverityP1, l3, domain.FindingDismissed, false),
			finding("f-expired", "d7", domain.AuditIntentDeviation, domain.SeverityP1, l3, domain.FindingExpired, false),
		},
		events: []domain.AuditRow{
			{EventID: "ev-f-p0", Kind: domain.EventFindingOpened, EntityKind: domain.EntityFinding, EntityID: "f-p0-open"},
			{EventID: "ev-f-p1-open", Kind: domain.EventFindingOpened, EntityKind: domain.EntityFinding, EntityID: "f-p1-open"},
			{EventID: "ev-f-p1-ack", Kind: domain.EventFindingAcknowledged, EntityKind: domain.EntityFinding, EntityID: "f-p1-ack"},
			{EventID: "ev-f-passed-1", Kind: domain.EventFindingAcknowledged, EntityKind: domain.EntityFinding, EntityID: "f-passed-1"},
		},
	}

	groups, err := inbox.New(nil).Aggregate(t.Context(), db, epoch)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 2 {
		t.Fatalf("groups = %d, want 2: %#v", len(groups), summarize(groups))
	}
	if groups[0].Tier != domain.InboxP0 || groups[0].Addressee != owner || groups[0].RootCauseKey != "audit:intent_deviation:d1" ||
		!slices.Equal(idsOfFindings(groups[0].Findings), []domain.ID{"f-p0-open"}) ||
		!slices.Equal(groups[0].DossierIDs, []domain.ID{"d1"}) ||
		!slices.Equal(groups[0].Evidence.EventIDs, []domain.ID{"ev-f-p0"}) {
		t.Fatalf("p0 finding group = %+v", groups[0])
	}
	if groups[1].Tier != domain.InboxP1 || groups[1].Addressee != l3 || groups[1].RootCauseKey != "closed_findings:KR:kr-1" ||
		!slices.Equal(idsOfFindings(groups[1].Findings), []domain.ID{"f-passed-1", "f-passed-2"}) ||
		!slices.Equal(groups[1].DossierIDs, []domain.ID{"d2", "d3"}) ||
		!slices.Equal(groups[1].Evidence.EventIDs, []domain.ID{"ev-f-passed-1"}) {
		t.Fatalf("p1 finding group = %+v", groups[1])
	}
	if groups[0].Findings[0].EvidenceRefs == nil {
		t.Fatal("nil evidence refs was not normalized to empty slice")
	}

	// P1 digest for l3 includes the one group of findings passed on (and excludes the rest).
	notify := &pushes{accept: true}
	router := inbox.New(&seq{})
	res, err := router.Digest(t.Context(), db, inbox.DigestRequest{
		Kind: inbox.DigestP1Batch, Addressee: l3, PeriodKey: "2026-04-01T08", Now: epoch, Notify: notify.call,
	})
	if err != nil || !res.Created || res.Digest.ItemCount != 1 || db.events[len(db.events)-1].Detail.ReasonCode != string(domain.InboxP1) {
		t.Fatalf("l3 p1 digest = %+v err=%v", res, err)
	}

	// Daily digest for owner sees the P0 finding group at P0 push tier.
	notifyOwner := &pushes{accept: true}
	resOwner, err := router.Digest(t.Context(), db, inbox.DigestRequest{
		Kind: inbox.DigestDaily, Addressee: owner, PeriodKey: "2026-04-01", Now: epoch, Notify: notifyOwner.call,
	})
	if err != nil || !resOwner.Created || resOwner.Digest.ItemCount != 1 || db.events[len(db.events)-1].Detail.ReasonCode != string(domain.InboxP0) {
		t.Fatalf("owner daily digest = %+v err=%v", resOwner, err)
	}
}

func TestTimeoutsBatchOrderAndLegacyDefault(t *testing.T) {
	due := epoch.Add(time.Hour)
	db := &mem{
		asks: []domain.Ask{
			askAt("ask-park", domain.AskAuthorization, owner, domain.TimeoutPark, domain.InboxP1, []domain.ID{"d-b", "d-a", "d-b"}, epoch, due, nil),
			askAt("ask-empty", domain.AskProductTradeoff, owner, "", domain.InboxP1, nil, epoch, due, nil),
		},
		dossiers: map[domain.ID]domain.Dossier{
			"d-a": {ID: "d-a", State: domain.DossierRunning},
			"d-b": {ID: "d-b", State: domain.DossierRunning},
		},
	}
	life := &effects{}
	result, err := inbox.New(&seq{}).Timeouts(t.Context(), db, life, due)
	if err != nil {
		t.Fatal(err)
	}
	if got := idsOfAsks(result.TimedOut); !slices.Equal(got, []domain.ID{"ask-empty", "ask-park"}) {
		t.Fatalf("timed out = %v", got)
	}
	if !slices.Equal(life.parks, []domain.ID{"d-a", "d-b"}) {
		t.Fatalf("parks = %v", life.parks)
	}
	if db.events[0].Detail.ReasonCode != "keep_waiting" {
		t.Fatalf("legacy timeout event = %+v", db.events[0])
	}
}

func TestTimeoutsRejectUnknownDefault(t *testing.T) {
	due := epoch.Add(time.Hour)
	db := &mem{asks: []domain.Ask{
		askAt("ask-bad", domain.AskAuthorization, owner, "approve", domain.InboxP1, nil, epoch, due, []string{"approve"}),
	}}
	_, err := inbox.New(&seq{}).Timeouts(t.Context(), db, nil, due)
	if err == nil || db.asks[0].State != domain.AskOpen || len(db.events) != 0 {
		t.Fatalf("unsupported timeout returned %v, ask = %+v, events = %+v", err, db.asks[0], db.events)
	}
}

func TestIrreversibleTierBoundary(t *testing.T) {
	db := &mem{asks: []domain.Ask{
		ask("due", domain.AskIrreversibleRisk, owner, "risk", domain.InboxFYI, []domain.ID{"d"}, epoch.Add(inbox.P1DigestInterval), domain.AskOpen),
		ask("later", domain.AskIrreversibleRisk, owner, "later", domain.InboxFYI, []domain.ID{"d"}, epoch.Add(inbox.P1DigestInterval+time.Microsecond), domain.AskOpen),
	}}
	groups, err := inbox.New(nil).Aggregate(t.Context(), db, epoch)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 2 || groups[0].RootCauseKey != "risk" || groups[0].Tier != domain.InboxP0 || groups[1].RootCauseKey != "later" || groups[1].Tier != domain.InboxFYI {
		t.Fatalf("tiers = %v", summarize(groups))
	}
}

func TestDigestDeliveryAndIdempotency(t *testing.T) {
	period := "2026-04-01"
	next := "2026-04-01T12"
	db := &mem{
		asks: []domain.Ask{
			ask("ask-p1", domain.AskProductTradeoff, owner, "cause-a", domain.InboxP1, []domain.ID{"d1"}, epoch.Add(48*time.Hour), domain.AskOpen),
			ask("ask-fyi", domain.AskFieldAcceptance, owner, "", domain.InboxFYI, []domain.ID{"d2"}, epoch.Add(72*time.Hour), domain.AskOpen),
		},
		alerts: []domain.Alert{
			alert("alert-stop", domain.AlertBudgetStop, owner, "budget:team", domain.InboxP1, []domain.ID{"d1"}, nil),
			alert("alert-other", domain.AlertBudgetWarning, other, "budget:warn", domain.InboxP1, nil, nil),
		},
	}
	ids := &seq{}
	notify := &pushes{accept: true}
	req := inbox.DigestRequest{Kind: inbox.DigestDaily, Addressee: owner, PeriodKey: period, Now: epoch, Notify: notify.call}
	first, err := inbox.New(ids).Digest(t.Context(), db, req)
	if err != nil || !first.Created || first.Digest.Delivered || first.Digest.Unavailable != "delivery_pending" || first.Digest.ItemCount != 3 || notify.calls != 0 {
		t.Fatalf("daily digest = %+v, %v", first, err)
	}
	if len(db.events) != 2 || db.events[0].Kind != domain.EventDigestSent || db.events[1].Kind != domain.EventInboxPushRequested {
		t.Fatalf("events = %+v", db.events)
	}
	if ok, reason := inbox.SendPush(t.Context(), notify.call, db.events[1]); !ok || reason != "" {
		t.Fatalf("send committed digest = %v %q", ok, reason)
	}
	if notify.calls != 1 || notify.tier != domain.InboxP0 || notify.text != "daily 2026-04-01 addressee=human-1 items=3 p0=1 p1=1 fyi=1" {
		t.Fatalf("push = %d %s %q", notify.calls, notify.tier, notify.text)
	}
	used := ids.n
	second, err := inbox.New(ids).Digest(t.Context(), db, req)
	if err != nil || second.Created || second.Digest != first.Digest || notify.calls != 1 || ids.n != used {
		t.Fatalf("replay = %+v, calls %d, ids %d to %d, %v", second, notify.calls, used, ids.n, err)
	}

	db.asks = append(db.asks, ask("ask-later", domain.AskAuthorization, owner, "cause-b", domain.InboxP1, []domain.ID{"d3"}, epoch.Add(24*time.Hour), domain.AskOpen))
	stale, err := inbox.New(ids).Digest(t.Context(), db, req)
	if err != nil || stale.Created || stale.Digest.ItemCount != 3 {
		t.Fatalf("existing period changed = %+v, %v", stale, err)
	}

	p1 := &pushes{accept: true}
	p1req := inbox.DigestRequest{Kind: inbox.DigestP1Batch, Addressee: owner, PeriodKey: next, Now: epoch, Notify: p1.call}
	batched, err := inbox.New(ids).Digest(t.Context(), db, p1req)
	if err != nil || batched.Digest.ItemCount != 2 || db.events[len(db.events)-1].Detail.ReasonCode != string(domain.InboxP0) {
		t.Fatalf("P1 batch = %+v, tier %s, %v", batched, p1.tier, err)
	}

	quiet := &mem{}
	emptyReq := inbox.DigestRequest{Kind: inbox.DigestDaily, Addressee: owner, PeriodKey: period, Now: epoch, Notify: nil}
	empty, err := inbox.New(&seq{}).Digest(t.Context(), quiet, emptyReq)
	if err != nil || empty.Created || len(quiet.digests) != 0 || len(quiet.events) != 0 {
		t.Fatalf("unconfigured digest = %+v, digests=%d, events=%d, %v", empty, len(quiet.digests), len(quiet.events), err)
	}

	declined := &pushes{reason: "channel down"}
	declinedReq := inbox.DigestRequest{Kind: inbox.DigestP1Batch, Addressee: other, PeriodKey: next, Now: epoch, Notify: declined.call}
	declinedRow, err := inbox.New(&seq{}).Digest(t.Context(), quiet, declinedReq)
	if err != nil || declinedRow.Digest.Delivered || declinedRow.Digest.ItemCount != 0 {
		t.Fatalf("declined digest = %+v, %v", declinedRow, err)
	}
	if ok, reason := inbox.SendPush(t.Context(), declined.call, quiet.events[len(quiet.events)-1]); ok || reason != "channel down" {
		t.Fatalf("declined push = %v %q", ok, reason)
	}

	blank := &pushes{}
	blankReq := inbox.DigestRequest{Kind: inbox.DigestDaily, Addressee: other, PeriodKey: "2026-04-02", Now: epoch, Notify: blank.call}
	blankDB := &mem{}
	blankRow, err := inbox.New(&seq{}).Digest(t.Context(), blankDB, blankReq)
	if err != nil || blankRow.Digest.Delivered {
		t.Fatalf("empty decline = %+v, %v", blankRow, err)
	}
	if ok, reason := inbox.SendPush(t.Context(), blank.call, blankDB.events[1]); ok || reason != "notifier_declined" {
		t.Fatalf("empty decline push = %v %q", ok, reason)
	}

	boom := errors.New("notifier unavailable")
	failing := &pushes{err: boom}
	before := len(quiet.digests)
	failedRow, err := inbox.New(&seq{}).Digest(t.Context(), quiet, inbox.DigestRequest{
		Kind: inbox.DigestDaily, Addressee: "human-3", PeriodKey: period, Now: epoch, Notify: failing.call,
	})
	if err != nil || len(quiet.digests) != before+1 || failedRow.Digest.Delivered {
		t.Fatalf("failed notify = %+v, %v, digests %d", failedRow, err, len(quiet.digests))
	}
	if ok, reason := inbox.SendPush(t.Context(), failing.call, quiet.events[len(quiet.events)-1]); ok || reason != "notifier_failed" {
		t.Fatalf("failed push = %v %q", ok, reason)
	}

	for _, bad := range []inbox.DigestRequest{
		{Kind: "hourly", Addressee: owner, PeriodKey: period, Now: epoch},
		{Kind: inbox.DigestDaily, PeriodKey: period, Now: epoch},
		{Kind: inbox.DigestDaily, Addressee: owner, Now: epoch},
		{Kind: inbox.DigestDaily, Addressee: owner, PeriodKey: period},
	} {
		if _, err := inbox.New(&seq{}).Digest(t.Context(), &mem{}, bad); err == nil {
			t.Fatalf("accepted invalid digest %+v", bad)
		}
	}
}

type seq struct{ n int }

func (s *seq) NewID() domain.ID {
	s.n++
	return domain.ID(fmt.Sprintf("id-%02d", s.n))
}

type effects struct {
	parks []domain.ID
}

func (e *effects) ParkForAskTimeout(_ context.Context, _ store.Tx, dossierID, _ domain.ID, _ time.Time) error {
	e.parks = append(e.parks, dossierID)
	return nil
}

func (*effects) EscalateAskTimeout(context.Context, store.Tx, domain.Ask, time.Time) error {
	return errors.New("unexpected escalation")
}

type pushes struct {
	calls  int
	tier   domain.InboxTier
	text   string
	accept bool
	reason string
	err    error
}

func (p *pushes) call(_ context.Context, tier domain.InboxTier, text string) (bool, string, error) {
	p.calls++
	p.tier = tier
	p.text = text
	return p.accept, p.reason, p.err
}

type mem struct {
	store.Tx
	asks     []domain.Ask
	alerts   []domain.Alert
	findings []domain.AuditFinding
	digests  []domain.Digest
	dossiers map[domain.ID]domain.Dossier
	events   []domain.AuditRow
	fail     string
	err      error
}

func (m *mem) read(stage string) error {
	if m.fail == stage {
		return m.err
	}
	return nil
}

func (m *mem) Asks(_ context.Context, _ *domain.ID) ([]domain.Ask, error) {
	return append([]domain.Ask{}, m.asks...), m.read("Asks")
}

func (m *mem) PendingAsks(ctx context.Context) ([]domain.Ask, error) { return m.Asks(ctx, nil) }

func (m *mem) PendingFindings(ctx context.Context, _ []domain.ID) ([]domain.AuditFinding, error) {
	return m.AuditFindings(ctx, nil)
}

func (m *mem) Ask(_ context.Context, id domain.ID) (domain.Ask, error) {
	for _, ask := range m.asks {
		if ask.ID == id {
			return ask, nil
		}
	}
	return domain.Ask{}, store.ErrNotFound
}

func (m *mem) Alerts(_ context.Context, state *domain.AlertState) ([]domain.Alert, error) {
	if err := m.read("alerts"); err != nil {
		return nil, err
	}
	var out []domain.Alert
	for _, alert := range m.alerts {
		if state == nil || alert.State == *state {
			out = append(out, alert)
		}
	}
	return out, nil
}

func (m *mem) AuditFindings(_ context.Context, dossierID *domain.ID) ([]domain.AuditFinding, error) {
	if err := m.read("audit findings"); err != nil {
		return nil, err
	}
	var out []domain.AuditFinding
	for _, f := range m.findings {
		if dossierID == nil || f.DossierID == *dossierID {
			out = append(out, f)
		}
	}
	return out, nil
}

func (m *mem) Dossier(_ context.Context, id domain.ID) (domain.Dossier, error) {
	dossier, ok := m.dossiers[id]
	if !ok {
		return domain.Dossier{}, store.ErrNotFound
	}
	return dossier, nil
}

func (m *mem) Audit(_ context.Context, filter store.AuditFilter) ([]domain.AuditRow, error) {
	if err := m.read("inbox evidence"); err != nil {
		return nil, err
	}
	var rows []domain.AuditRow
	for _, event := range m.events {
		if len(filter.Kinds) == 0 || slices.Contains(filter.Kinds, event.Kind) {
			rows = append(rows, event)
		}
	}
	return rows, nil
}

func (m *mem) Digests(_ context.Context, kind string) ([]domain.Digest, error) {
	var out []domain.Digest
	for _, digest := range m.digests {
		if kind == "" || digest.Kind == kind {
			out = append(out, digest)
		}
	}
	return out, nil
}

func (m *mem) UpdateAsk(_ context.Context, state domain.AskState, ask domain.Ask, event domain.AuditRow) error {
	for i := range m.asks {
		if m.asks[i].ID != ask.ID {
			continue
		}
		if m.asks[i].State != state {
			return store.ErrConflict
		}
		m.asks[i] = ask
		m.events = append(m.events, event)
		return nil
	}
	return store.ErrNotFound
}

func (m *mem) InsertDigest(_ context.Context, digest domain.Digest, event domain.AuditRow) error {
	for _, existing := range m.digests {
		if existing.Kind == digest.Kind && existing.Addressee == digest.Addressee && existing.PeriodKey == digest.PeriodKey {
			return store.ErrConflict
		}
	}
	m.digests = append(m.digests, digest)
	m.events = append(m.events, event)
	return nil
}

func (m *mem) AppendEvent(_ context.Context, event domain.AuditRow) error {
	m.events = append(m.events, event)
	return nil
}

func ask(id domain.ID, kind domain.AskKind, addressee domain.ID, cause string, tier domain.InboxTier, dossiers []domain.ID, deadline time.Time, state domain.AskState) domain.Ask {
	item := askAt(id, kind, addressee, domain.TimeoutKeepWaiting, tier, dossiers, epoch, deadline, nil)
	item.RootCauseKey = cause
	item.State = state
	return item
}

func askAt(id domain.ID, kind domain.AskKind, addressee domain.ID, timeout domain.AskTimeout, tier domain.InboxTier, dossiers []domain.ID, opened, deadline time.Time, options []string) domain.Ask {
	return domain.Ask{
		ID: id, Kind: kind, Addressee: addressee, DossierIDs: append([]domain.ID{}, dossiers...),
		Question: "Choose", Options: append([]string{}, options...), Deadline: deadline, TimeoutDefault: timeout,
		Tier: tier, State: domain.AskOpen, OpenedAt: opened,
	}
}

func alert(id domain.ID, kind domain.AlertKind, addressee domain.ID, cause string, tier domain.InboxTier, dossiers []domain.ID, pool *domain.ID) domain.Alert {
	return domain.Alert{
		ID: id, Kind: kind, RootCauseKey: cause, Addressee: addressee, Tier: tier,
		Message: "example", DossierIDs: dossiers, PoolID: pool, State: domain.AlertOpen, OpenedAt: epoch,
	}
}

func finding(id, dossierID domain.ID, cat domain.AuditCategory, sev domain.Severity, addressee domain.ID, state domain.FindingState, held bool) domain.AuditFinding {
	return domain.AuditFinding{
		ID: id, DossierID: dossierID, Category: cat, Severity: sev,
		RecommendedAction: "align with KR intent", Addressee: addressee, State: state,
		HeldFromDigest: held, CreatedAt: epoch,
	}
}

func passedOn(f domain.AuditFinding) domain.AuditFinding {
	f.ShardKey, f.DecisionBy = "KR:kr-1", &domain.Principal{ID: domain.L0ActorID, Kind: domain.PrincipalKernel}
	return f
}

func idsOfFindings(findings []domain.AuditFinding) []domain.ID {
	out := make([]domain.ID, len(findings))
	for i, f := range findings {
		out[i] = f.ID
	}
	return out
}

func assertGroup(t *testing.T, group domain.InboxGroup, addressee domain.ID, cause string, tier domain.InboxTier, asks, alerts, dossiers, events []domain.ID) {
	t.Helper()
	if group.Addressee != addressee || group.RootCauseKey != cause || group.Tier != tier ||
		!slices.Equal(idsOfAsks(group.Asks), orEmpty(asks)) ||
		!slices.Equal(idsOfAlerts(group.Alerts), orEmpty(alerts)) ||
		!slices.Equal(group.DossierIDs, orEmpty(dossiers)) ||
		!slices.Equal(group.Evidence.EventIDs, orEmpty(events)) {
		t.Fatalf("group = addressee %s cause %q tier %s asks %v alerts %v dossiers %v events %v",
			group.Addressee, group.RootCauseKey, group.Tier, idsOfAsks(group.Asks),
			idsOfAlerts(group.Alerts), group.DossierIDs, group.Evidence.EventIDs)
	}
}

func orEmpty(ids []domain.ID) []domain.ID {
	if ids == nil {
		return []domain.ID{}
	}
	return ids
}

func idsOfAsks(asks []domain.Ask) []domain.ID {
	out := make([]domain.ID, len(asks))
	for i, ask := range asks {
		out[i] = ask.ID
	}
	return out
}

func idsOfAlerts(alerts []domain.Alert) []domain.ID {
	out := make([]domain.ID, len(alerts))
	for i, alert := range alerts {
		out[i] = alert.ID
	}
	return out
}

func summarize(groups []domain.InboxGroup) []string {
	out := make([]string, len(groups))
	for i, group := range groups {
		out[i] = string(group.Addressee) + " " + group.RootCauseKey + " " + string(group.Tier)
	}
	return out
}
