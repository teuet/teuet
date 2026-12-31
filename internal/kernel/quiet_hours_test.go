package kernel

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

// TestP1BatchHeldDuringQuietHoursThenDelivered covers a P1 alert opened at 23:00 member-local
// time (inside a 22:00-07:30 quiet window): the P1 batch must not be sent until the 07:30 local
// batch, and it must be delivered exactly once (SPEC §7.4, §7.6-§7.7, §8.2).
func TestP1BatchHeldDuringQuietHoursThenDelivered(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	d := ff.create()

	unwrap(ff.svc.UpsertMember(ctx, owner, UpsertMemberRequest{
		MemberID: owner.ID, Timezone: "Asia/Tokyo", // UTC+9, no DST.
		NotificationPrefs: json.RawMessage(`{"quiet":"22:00-07:30"}`),
	}))(t)

	// 23:00 local (Asia/Tokyo) on June 1 = 14:00 UTC June 1.
	ff.clock.at = time.Date(2030, 6, 1, 14, 0, 0, 0, time.UTC)
	unwrap(ff.svc.OpenAsk(ctx, owner, AskRequest{
		Kind: domain.AskProductTradeoff, Addressee: owner.ID, DossierIDs: []domain.ID{d.ID},
		RootCauseKey: "rc-quiet-1", Question: "Pick an approach?", Options: []string{"a", "b"},
	}))(t)

	var batchRecipients []domain.ID
	ff.svc.(*service).cfg.Notifier = func(ctx context.Context, _ domain.InboxTier, text string) (bool, string, error) {
		if strings.HasPrefix(text, "p1_batch ") {
			batchRecipients = append(batchRecipients, inbox.Recipient(ctx))
		}
		return true, "", nil
	}
	check(t, ff.svc.Sweep(ctx))
	held := unwrap(ff.svc.Digests(ctx, "p1_batch"))(t)
	equal(t, "p1 batch held during quiet hours", len(held), 0)

	// 07:30 local (the quiet window's own end) = 22:30 UTC June 1.
	ff.clock.at = time.Date(2030, 6, 1, 22, 30, 0, 0, time.UTC)
	check(t, ff.svc.Sweep(ctx))
	delivered := unwrap(ff.svc.Digests(ctx, "p1_batch"))(t)
	equal(t, "p1 batch delivered after quiet ends", len(delivered), 1)
	equal(t, "p1 batch period key uses member local time", delivered[0].PeriodKey, "2030-06-02-p1")
	equal(t, "p1 batch folds the held item", delivered[0].ItemCount, 1)
	equal(t, "p1 batch deliveries", len(batchRecipients), 1)
	equal(t, "p1 batch recipient", batchRecipients[0], owner.ID)

	// A later sweep inside the same local bucket must not add a second copy.
	ff.clock.at = ff.clock.at.Add(time.Minute)
	check(t, ff.svc.Sweep(ctx))
	again := unwrap(ff.svc.Digests(ctx, "p1_batch"))(t)
	equal(t, "p1 batch delivered exactly once", len(again), 1)
	equal(t, "p1 batch id unchanged on resweep", again[0].ID, delivered[0].ID)
}

// TestP0IgnoresQuietHoursAndCopiesAwakeDeputy covers a P0 alert opened at 03:00 member-local time
// (inside the member's own quiet window): the push to the member must go out immediately despite
// quiet hours, and because the member has a deputy whose own local time (11:00) is not within any
// quiet window of the deputy's own, the deputy must receive a copy too (SPEC §7.6-§7.7).
func TestP0IgnoresQuietHoursAndCopiesAwakeDeputy(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	var pushed []string
	var recipients []domain.ID
	ff.svc.(*service).cfg.Notifier = func(ctx context.Context, tier domain.InboxTier, text string) (bool, string, error) {
		pushed = append(pushed, string(tier)+":"+text)
		recipients = append(recipients, inbox.Recipient(ctx))
		return true, "", nil
	}

	unwrap(ff.svc.UpsertMember(ctx, owner, UpsertMemberRequest{
		MemberID: "alice", Timezone: "America/New_York", DeputyID: ptr(domain.ID("bob")), // UTC-4 in June.
		NotificationPrefs: json.RawMessage(`{"quiet":"22:00-07:30"}`),
	}))(t)
	unwrap(ff.svc.UpsertMember(ctx, owner, UpsertMemberRequest{
		MemberID: "bob", Timezone: "Asia/Dubai", // UTC+4 year-round, no quiet window configured.
	}))(t)
	node := unwrap(ff.svc.RegisterNode(ctx, owner, RegisterNodeRequest{
		ID: "alice-node", Owner: "alice", TokenHash: domain.SHA256Hex([]byte("alice-node-token")), Runtimes: []string{"fake"},
	}))(t)

	// 03:00 member-local (inside the member's quiet window) = 07:00 UTC; the deputy's local time
	// at the same instant is 11:00 (awake).
	ff.clock.at = time.Date(2030, 6, 1, 7, 0, 0, 0, time.UTC)
	unwrap(ff.svc.ReportProbe(ctx, domain.Principal{Kind: domain.PrincipalNode, ID: node.ID}, ReportProbeRequest{
		PoolID: "pool-1", NodeID: node.ID, Runtime: "fake", OK: false, ErrorClass: "auth",
	}))(t)

	equal(t, "P0 pushed to the member and copied to the awake deputy", len(pushed), 2)
	equal(t, "alert recipient", recipients[0], "alice")
	equal(t, "alert copy recipient", recipients[1], "bob")
	for _, text := range pushed {
		if !strings.HasPrefix(text, string(domain.InboxP0)+":") {
			t.Fatalf("push not tiered P0: %q", text)
		}
	}
	deputyCopies := 0
	for _, text := range pushed {
		if strings.Contains(text, "deputy copy for alice") {
			deputyCopies++
		}
	}
	equal(t, "exactly one deputy copy", deputyCopies, 1)
}

// TestDailyDigestKeyedOnMemberTimezone covers two members in different timezones at the same UTC
// instant getting distinct period keys for their own local dates (SPEC §7.4, §7.6-§7.7, §8.2).
func TestDailyDigestKeyedOnMemberTimezone(t *testing.T) {
	ff := newFleetFixture(t)
	ff.svc.(*service).cfg.Notifier = func(context.Context, domain.InboxTier, string) (bool, string, error) {
		return true, "", nil
	}
	ctx := t.Context()

	unwrap(ff.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: owner.ID, Timezone: "Asia/Tokyo"}))(t)
	unwrap(ff.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: "owner-west", Timezone: "America/Los_Angeles"}))(t)
	unwrap(ff.svc.CreateDossier(ctx, domain.Principal{ID: "owner-west", Kind: domain.PrincipalHuman}, domain.DossierDraft{
		KRID: ff.kr.ID, Owner: "owner-west", Intent: domain.IntentDraft{Goal: "West coast work"},
	}))(t)

	// Tokyo (UTC+9) is already the next local day; Los Angeles (UTC-7 in June) is still the same one.
	ff.clock.at = time.Date(2030, 6, 1, 20, 0, 0, 0, time.UTC)
	check(t, ff.svc.Sweep(ctx))

	daily := unwrap(ff.svc.Digests(ctx, "daily"))(t)
	keys := map[domain.ID]string{}
	for _, dg := range daily {
		keys[dg.Addressee] = dg.PeriodKey
	}
	equal(t, "Tokyo member keyed on its own local date", keys[owner.ID], "2030-06-02")
	equal(t, "Los Angeles member keyed on its own local date", keys["owner-west"], "2030-06-01")
}

func TestUrgentAskIsPushedOnOpen(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	first, second := ff.create(), ff.create()
	ff.clock.at = time.Date(2030, 6, 1, 3, 0, 0, 0, time.UTC)
	unwrap(ff.svc.UpsertMember(ctx, owner, UpsertMemberRequest{
		MemberID: "alice", Timezone: "UTC", DeputyID: ptr(domain.ID("bob")),
		NotificationPrefs: json.RawMessage(`{"quiet":"22:00-07:30"}`),
	}))(t)
	unwrap(ff.svc.UpsertMember(ctx, owner, UpsertMemberRequest{
		MemberID: "bob", Timezone: "Asia/Tokyo",
		NotificationPrefs: json.RawMessage(`{"quiet":"22:00-07:30"}`),
	}))(t)

	var pushed []string
	var recipients []domain.ID
	ff.svc.(*service).cfg.Notifier = func(ctx context.Context, tier domain.InboxTier, text string) (bool, string, error) {
		pushed = append(pushed, string(tier)+":"+text)
		recipients = append(recipients, inbox.Recipient(ctx))
		return true, "", nil
	}
	req := AskRequest{
		Kind: domain.AskIrreversibleRisk, Addressee: "alice", DossierIDs: []domain.ID{first.ID},
		RootCauseKey: "release-risk", Question: "Proceed with the release?",
		Tier: domain.InboxP1, Deadline: ptr(ff.clock.at.Add(30 * time.Minute)),
	}
	opened := unwrap(ff.svc.OpenAsk(ctx, owner, req))(t)
	equal(t, "stored tier", opened.Tier, domain.InboxP1)
	equal(t, "push count after open", len(pushed), 2)
	equal(t, "push during alice's quiet hours", pushed[0], "P0:"+req.Question)
	equal(t, "push to bob", pushed[1], "P0:"+req.Question+" (deputy copy for alice)")
	equal(t, "ask recipient", recipients[0], "alice")
	equal(t, "ask copy recipient", recipients[1], "bob")

	req.DossierIDs = []domain.ID{second.ID}
	merged := unwrap(ff.svc.OpenAsk(ctx, owner, req))(t)
	equal(t, "merged Ask ID", merged.ID, opened.ID)
	equal(t, "merged dossiers", len(merged.DossierIDs), 2)
	equal(t, "push count after merge", len(pushed), 2)

	req.Kind, req.RootCauseKey = domain.AskProductTradeoff, ""
	unwrap(ff.svc.OpenAsk(ctx, owner, req))(t)
	equal(t, "push count after ordinary P1", len(pushed), 2)

	ff.clock.at = time.Date(2030, 6, 1, 14, 0, 0, 0, time.UTC) // 23:00 for bob.
	req.Tier, req.Deadline = domain.InboxP0, nil
	unwrap(ff.svc.OpenAsk(ctx, owner, req))(t)
	equal(t, "push count during bob's quiet hours", len(pushed), 3)
	equal(t, "explicit P0 push", pushed[2], "P0:"+req.Question)
}

func TestNotifierGatedDigestsAndPushes(t *testing.T) {
	t.Run("without a notifier L0 makes no digests or pushes while keeping questions, alerts and findings", func(t *testing.T) {
		ctx := t.Context()
		db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
		t.Cleanup(func() { check(t, db.Close()) })
		clock := &manualClock{at: time.Date(2030, 6, 1, 9, 0, 0, 0, time.UTC)}
		ids := &sequentialIDs{}
		svc := New(db, clock, ids, Config{
			LocalOwner: owner.ID,
		}, steer.New(ids), nil)
		unwrap(svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: "alice", Timezone: "UTC"}))(t)
		o := unwrap(svc.CreateObjective(ctx, owner, "Objective", 1))(t)
		kr := unwrap(svc.CreateKeyResult(ctx, owner, o.ID, "Result"))(t)
		d := unwrap(svc.CreateDossier(ctx, domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}, domain.DossierDraft{
			KRID: kr.ID, Owner: "alice", Intent: domain.IntentDraft{Goal: "Alice work"},
		}))(t)
		ask := unwrap(svc.OpenAsk(ctx, owner, AskRequest{
			Kind: domain.AskIrreversibleRisk, Addressee: "alice", Tier: domain.InboxP0,
			DossierIDs: []domain.ID{d.ID}, Question: "Ship release?", Options: []string{"yes", "no"},
			TimeoutDefault: domain.TimeoutPark,
		}))(t)
		alert := domain.Alert{
			ID: "alert-p0", Kind: domain.AlertFailover, RootCauseKey: "failover:pool-1", Addressee: "alice",
			Tier: domain.InboxP0, Message: "pool down", State: domain.AlertOpen, OpenedAt: clock.at,
		}
		auditorRun := domain.Run{
			ID: "run-auditor-1", DossierID: &d.ID, IntentRev: d.Intent.Rev, Role: domain.RunAuditor,
			Runtime: "fake", Model: ptr("test"), PoolID: "pool-1", LeaseEpoch: 1,
			NodeID: "node-1", RouterStateVer: "router-v1", PolicyPackVer: "p", QueuedAt: clock.at,
		}
		check(t, db.Update(ctx, func(tx store.Tx) error {
			if err := tx.InsertAlert(ctx, alert, domain.AuditRow{
				EventID: "ev-alert-p0", Kind: domain.EventAlertOpened, EntityKind: domain.EntityAlert,
				EntityID: alert.ID, Actor: l0, At: clock.at,
			}); err != nil {
				return err
			}
			return tx.InsertRun(ctx, auditorRun, domain.AuditRow{
				EventID: "ev-auditor-1", Kind: domain.EventRunStarted, EntityKind: domain.EntityRun,
				EntityID: auditorRun.ID, DossierID: &d.ID, Actor: l0, At: clock.at,
			})
		}))
		findings := unwrap(svc.SubmitAuditFindings(ctx, l0, SubmitAuditFindingsRequest{
			RunID: auditorRun.ID, LeaseEpoch: auditorRun.LeaseEpoch,
			Findings: []audit.FindingDraft{{
				DossierID: d.ID, Category: domain.AuditOverBuilding, Severity: domain.SeverityP0,
				Scope: "s", EvidenceRefs: []string{"x"}, RecommendedAction: "Keep finding recorded",
			}},
		}))(t)

		check(t, svc.Sweep(ctx))
		clock.at = clock.at.Add(4 * time.Hour)
		check(t, svc.Sweep(ctx))

		equal(t, "no digests created", len(unwrap(svc.Digests(ctx, ""))(t)), 0)
		events := unwrap(svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{
			domain.EventDigestSent, domain.EventDigestRelayedSent, domain.EventInboxPushRequested,
		}}))(t)
		equal(t, "no digest or push events", len(events), 0)
		check(t, db.View(ctx, func(r store.Reader) error {
			gotAsk, err := r.Ask(ctx, ask.ID)
			if err != nil {
				return err
			}
			equal(t, "question stays open", gotAsk.State, domain.AskOpen)
			alerts, err := r.Alerts(ctx, nil)
			if err != nil {
				return err
			}
			equal(t, "alert stays recorded", slices.ContainsFunc(alerts, func(a domain.Alert) bool { return a.ID == alert.ID }), true)
			storedFindings, err := r.AuditFindings(ctx, nil)
			if err != nil {
				return err
			}
			equal(t, "finding stays recorded", len(storedFindings), len(findings))
			return nil
		}))
	})

	t.Run("with a notifier digests and P0 pushes are created and sent", func(t *testing.T) {
		ff := newFleetFixture(t)
		ctx := t.Context()
		var pushes []string
		ff.svc.(*service).cfg.Notifier = func(_ context.Context, _ domain.InboxTier, text string) (bool, string, error) {
			pushes = append(pushes, text)
			return true, "", nil
		}
		unwrap(ff.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: "alice", Timezone: "UTC"}))(t)
		d := unwrap(ff.svc.CreateDossier(ctx, domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}, domain.DossierDraft{
			KRID: ff.kr.ID, Owner: "alice", Intent: domain.IntentDraft{Goal: "Alice work"},
		}))(t)
		unwrap(ff.svc.OpenAsk(ctx, owner, AskRequest{
			Kind: domain.AskIrreversibleRisk, Addressee: "alice", Tier: domain.InboxP0,
			DossierIDs: []domain.ID{d.ID}, Question: "Ship release?", Options: []string{"yes", "no"},
			TimeoutDefault: domain.TimeoutPark,
		}))(t)
		check(t, ff.svc.Sweep(ctx))

		daily := unwrap(ff.svc.Digests(ctx, "daily"))(t)
		p1 := unwrap(ff.svc.Digests(ctx, "p1_batch"))(t)
		equal(t, "daily digests created", len(daily) > 0, true)
		equal(t, "p1 digests created", len(p1) > 0, true)
		equal(t, "notifier received pushes", len(pushes) >= 3, true)
		equal(t, "daily digest delivered", daily[0].Delivered, true)
	})

	t.Run("setting up a notifier later starts with the current period and sends nothing from earlier periods", func(t *testing.T) {
		ff := newFleetFixture(t)
		ctx := t.Context()
		unwrap(ff.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: "alice", Timezone: "UTC"}))(t)
		d := unwrap(ff.svc.CreateDossier(ctx, domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}, domain.DossierDraft{
			KRID: ff.kr.ID, Owner: "alice", Intent: domain.IntentDraft{Goal: "Alice work"},
		}))(t)
		ff.clock.at = time.Date(2030, 6, 1, 9, 0, 0, 0, time.UTC)
		unwrap(ff.svc.OpenAsk(ctx, owner, AskRequest{
			Kind: domain.AskProductTradeoff, Addressee: "alice", Tier: domain.InboxP1,
			DossierIDs: []domain.ID{d.ID}, Question: "Question while off", Options: []string{"yes", "no"},
			TimeoutDefault: domain.TimeoutKeepWaiting,
		}))(t)
		check(t, ff.svc.Sweep(ctx))
		equal(t, "nothing before notifier", len(unwrap(ff.svc.Digests(ctx, ""))(t)), 0)

		var pushes []string
		ff.svc.(*service).cfg.Notifier = func(_ context.Context, _ domain.InboxTier, text string) (bool, string, error) {
			pushes = append(pushes, text)
			return true, "", nil
		}
		ff.clock.at = time.Date(2030, 6, 2, 9, 0, 0, 0, time.UTC)
		check(t, ff.svc.Sweep(ctx))
		for _, dg := range unwrap(ff.svc.Digests(ctx, "daily"))(t) {
			equal(t, "daily digest starts at current period", dg.PeriodKey, "2030-06-02")
			equal(t, "daily digest delivered", dg.Delivered, true)
		}
		for _, dg := range unwrap(ff.svc.Digests(ctx, "p1_batch"))(t) {
			equal(t, "p1 digest starts at current period", dg.PeriodKey, "2030-06-02-p2")
			equal(t, "p1 digest delivered", dg.Delivered, true)
		}
		equal(t, "notifier received current period pushes", len(pushes) >= 2, true)
	})

	t.Run("unsent digest is retried within its period and closed once its period ends", func(t *testing.T) {
		ctx := t.Context()
		db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
		t.Cleanup(func() { check(t, db.Close()) })
		clock := &manualClock{at: time.Date(2030, 6, 1, 9, 0, 0, 0, time.UTC)}
		ids := &sequentialIDs{}
		newSvc := func(notify inbox.NotifyFunc) Service {
			return New(db, clock, ids, Config{Notifier: notify, ScanInterval: time.Minute}, nil, nil)
		}

		reject := func(_ context.Context, _ domain.InboxTier, _ string) (bool, string, error) {
			return false, "down", nil
		}
		svc := newSvc(reject)
		unwrap(svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: "alice", Timezone: "UTC"}))(t)
		obj := unwrap(svc.CreateObjective(ctx, owner, "Obj", 1))(t)
		kr := unwrap(svc.CreateKeyResult(ctx, owner, obj.ID, "KR"))(t)
		d := unwrap(svc.CreateDossier(ctx, domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}, domain.DossierDraft{
			KRID: kr.ID, Owner: "alice", Intent: domain.IntentDraft{Goal: "Alice work"},
		}))(t)
		unwrap(svc.ApplySteer(ctx, domain.Principal{ID: d.Owner, Kind: domain.PrincipalHuman}, steer.Request{
			DossierID: d.ID, BaseRev: &d.Rev, Scope: domain.SteerPark, Kind: domain.SteerStateMutating,
			Payload: domain.SteerPayload{Park: &domain.ParkReason{Text: "Resume when the owner is ready"}},
		}))(t)

		// 2030-06-01 09:00: daily (2030-06-01) and P1 (2030-06-01-p2) both fail.
		check(t, svc.Sweep(ctx))
		for _, dg := range unwrap(svc.Digests(ctx, ""))(t) {
			equal(t, "initial digest undelivered", dg.Delivered, false)
		}

		// Still in 2030-06-01-p2 after restart: retry delivers both.
		var pushes []string
		okNotify := func(_ context.Context, _ domain.InboxTier, text string) (bool, string, error) {
			pushes = append(pushes, text)
			return true, "", nil
		}
		clock.at = time.Date(2030, 6, 1, 9, 30, 0, 0, time.UTC)
		check(t, newSvc(okNotify).Sweep(ctx))
		equal(t, "in-period retry delivers both digests", len(pushes), 2)
		for _, dg := range unwrap(svc.Digests(ctx, ""))(t) {
			equal(t, "retried digest delivered", dg.Delivered, true)
		}

		// Next day 2030-06-02 09:00: fail both daily (2030-06-02) and P1 (2030-06-02-p2).
		clock.at = time.Date(2030, 6, 2, 9, 0, 0, 0, time.UTC)
		check(t, newSvc(reject).Sweep(ctx))

		// Advance past P1 period (to 12:30 -> 2030-06-02-p3) while daily 2030-06-02 is still current.
		pushes = nil
		clock.at = time.Date(2030, 6, 2, 12, 30, 0, 0, time.UTC)
		check(t, newSvc(okNotify).Sweep(ctx))
		// Only still-current daily (2030-06-02) + new P1 (2030-06-02-p3) are sent; expired 2030-06-02-p2 is closed.
		equal(t, "expired P1 not sent; current daily and new P1 sent", len(pushes), 2)
		p1Digests := unwrap(svc.Digests(ctx, "p1_batch"))(t)
		var expiredP1 domain.Digest
		for _, dg := range p1Digests {
			if dg.PeriodKey == "2030-06-02-p2" {
				expiredP1 = dg
			}
		}
		equal(t, "expired P1 stays undelivered", expiredP1.Delivered, false)
		equal(t, "expired P1 closed as period_expired", expiredP1.Unavailable, digestPeriodExpired)

		// Next day 2030-06-03 09:00: fail daily (2030-06-03), then jump to 2030-06-04 09:00 with working notifier.
		clock.at = time.Date(2030, 6, 3, 9, 0, 0, 0, time.UTC)
		check(t, newSvc(reject).Sweep(ctx))
		pushes = nil
		clock.at = time.Date(2030, 6, 4, 9, 0, 0, 0, time.UTC)
		check(t, newSvc(okNotify).Sweep(ctx))
		equal(t, "expired daily and P1 not sent; only 2030-06-04 digests sent", len(pushes), 2)
		var expiredDaily domain.Digest
		for _, dg := range unwrap(svc.Digests(ctx, "daily"))(t) {
			if dg.PeriodKey == "2030-06-03" {
				expiredDaily = dg
			}
		}
		equal(t, "expired daily stays undelivered", expiredDaily.Delivered, false)
		equal(t, "expired daily closed as period_expired", expiredDaily.Unavailable, digestPeriodExpired)
	})
}

func TestAuditP0FindingCopiesAwakeDeputy(t *testing.T) {
	t.Run("without supervisor", func(t *testing.T) { checkFindingPush(t, false, []domain.ID{owner.ID, "deputy"}) })
	t.Run("with supervisor", func(t *testing.T) { checkFindingPush(t, true, nil) })
}

func checkFindingPush(t *testing.T, supervised bool, want []domain.ID) {
	t.Helper()
	ctx := t.Context()
	f := newFixture(t)
	unwrap(f.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: "deputy", Timezone: "UTC"}))(t)
	unwrap(f.svc.UpsertMember(ctx, owner, UpsertMemberRequest{
		MemberID: owner.ID, Timezone: "UTC", DeputyID: ptr(domain.ID("deputy")),
	}))(t)
	if supervised {
		routeTestSupervisor(t, f, ownerL3, owner.ID)
	}
	d := f.create()
	run := f.start(d, domain.RunAuditor)

	var recipients []domain.ID
	f.svc.(*service).cfg.Notifier = func(ctx context.Context, tier domain.InboxTier, text string) (bool, string, error) {
		if tier == domain.InboxP0 && strings.Contains(text, "P0 audit finding") {
			recipients = append(recipients, inbox.Recipient(ctx))
		}
		return true, "", nil
	}
	findings := unwrap(f.svc.SubmitAuditFindings(ctx, l0, SubmitAuditFindingsRequest{
		RunID: run.ID, LeaseEpoch: run.LeaseEpoch,
		Findings: []audit.FindingDraft{{
			DossierID: d.ID, Category: domain.AuditOverBuilding, Severity: domain.SeverityP0,
			Scope: "delivery", EvidenceRefs: []string{"review-evidence"}, RecommendedAction: "Check the delivery.",
		}},
	}))(t)
	equal(t, "finding addressee", findings[0].Addressee, owner.ID)
	if !slices.Equal(recipients, want) {
		t.Fatalf("P0 finding recipients=%v, want %v", recipients, want)
	}
}
