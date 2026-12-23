package kernel

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/inbox"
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
	ctx := t.Context()

	unwrap(ff.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: owner.ID, Timezone: "Asia/Tokyo"}))(t)
	unwrap(ff.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: "owner-west", Timezone: "America/Los_Angeles"}))(t)
	unwrap(ff.svc.CreateDossier(ctx, owner, domain.DossierDraft{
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
