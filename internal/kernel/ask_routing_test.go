package kernel

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/store"
)

var (
	aliceOwner      = domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	aliceSupervisor = domain.Principal{ID: "alice", Kind: domain.PrincipalL3}
)

func routeTestSupervisor(t *testing.T, f *fixture, actor domain.Principal, member domain.ID) {
	t.Helper()
	issuer := domain.Principal{ID: member, Kind: domain.PrincipalHuman}
	unwrap(f.svc.IssueToken(t.Context(), issuer, IssueTokenRequest{
		Owner: member, Principal: actor, TokenHash: domain.SHA256Hex([]byte(actor.ID)),
	}))(t)
	check(t, f.db.RecordL3Heartbeat(t.Context(), member, f.clock.at))
}

func routeTestItem(t *testing.T, f *fixture, task string) domain.Dossier {
	t.Helper()
	draft := f.draft()
	draft.Owner, draft.TaskType = aliceOwner.ID, task
	return unwrap(f.svc.CreateDossier(t.Context(), aliceOwner, draft))(t)
}

func routeTestAsk(t *testing.T, f *fixture, d domain.Dossier, prefix domain.AskTopic, tier domain.InboxTier) domain.Ask {
	t.Helper()
	a := domain.Ask{Kind: domain.AskProductTradeoff, Addressee: d.Owner, DossierIDs: []domain.ID{d.ID},
		RootCauseKey: prefix.Key(string(d.ID)), Question: "Review the check results?", Options: []string{"acknowledge", "retry"},
		OpenedAt: utc(f.clock.at), Deadline: utc(f.clock.at).Add(48 * time.Hour), Tier: tier, State: domain.AskOpen}
	return unwrap(write(t.Context(), f.svc.(*service), l0, func(c command) (domain.Ask, error) {
		return c.openAsk(a)
	}))(t)
}

func TestSupervisorAskRootsAndExceptions(t *testing.T) {
	f := newFixture(t)
	routeTestSupervisor(t, f, aliceSupervisor, aliceOwner.ID)
	d, irreversible := routeTestItem(t, f, ""), routeTestItem(t, f, "deploy")
	for _, tc := range []struct {
		prefix domain.AskTopic
		item   domain.Dossier
		tier   domain.InboxTier
		held   bool
	}{
		{domain.AboutReworkCap, d, domain.InboxP1, true},
		{domain.AboutWakeBudget, d, domain.InboxP1, true},
		{domain.AboutEscalation, d, domain.InboxP1, true},
		{domain.AboutPlatformRefusal, d, domain.InboxP1, false},
		{domain.AboutUnknownOutcome, d, domain.InboxP1, false},
		{domain.AboutReworkCap, d, domain.InboxP0, false},
		{domain.AboutReworkCap, irreversible, domain.InboxP1, false},
	} {
		t.Run(string(tc.prefix)+string(tc.tier)+tc.item.TaskType, func(t *testing.T) {
			a := routeTestAsk(t, f, tc.item, tc.prefix, tc.tier)
			view := unwrap(f.svc.DossierView(t.Context(), tc.item.ID))(t)
			i := slices.IndexFunc(view.Asks, func(projected domain.Ask) bool { return projected.ID == a.ID })
			if i < 0 {
				t.Fatal("question missing from item")
			}
			equal(t, "held", view.Asks[i].SupervisorSince != nil, tc.held)
		})
	}
}

func TestSupervisorAskDeliveryOverTime(t *testing.T) {
	for _, mode := range []string{"none", "interactive", "hosted", "four_hours"} {
		t.Run(mode, func(t *testing.T) {
			ff := newFleetFixture(t)
			ctx := t.Context()
			d := routeTestItem(t, ff.fixture, "")
			var messages []string
			s := ff.svc.(*service)
			s.cfg.Notifier = func(ctx context.Context, tier domain.InboxTier, message string) (bool, string, error) {
				if strings.HasPrefix(inbox.DeepLink(ctx), "#/now?ask=") {
					equal(t, "tier", tier, domain.InboxP1)
					messages = append(messages, message)
				}
				return true, "", nil
			}
			if mode == "hosted" {
				check(t, ff.db.tx.RecordHostedL3Heartbeat(ctx, domain.HostedL3Heartbeat{
					MemberID: aliceOwner.ID, StartedAt: ff.clock.at, LastSeenAt: ff.clock.at,
				}))
			} else if mode != "none" {
				routeTestSupervisor(t, ff.fixture, aliceSupervisor, aliceOwner.ID)
			}
			a := routeTestAsk(t, ff.fixture, d, domain.AboutReworkCap, domain.InboxP1)
			want := "No supervisor is assigned."
			if mode != "none" {
				check(t, ff.svc.Sweep(ctx))
				equal(t, "held notification count", len(messages), 0)
				for _, digest := range unwrap(ff.svc.Digests(ctx, ""))(t) {
					if digest.Addressee == aliceOwner.ID {
						equal(t, "held digest count", digest.ItemCount, 0)
					}
				}
				view := unwrap(ff.svc.Now(ctx, aliceOwner.ID))(t)
				equal(t, "held question", view.Status[0].SupervisorSince != nil, true)
				want = "The supervisor is absent."
				if mode == "four_hours" {
					want = "The question has been open for four hours."
					ff.clock.at = a.OpenedAt.Add(supervisorAskWindow - time.Second)
					check(t, ff.db.RecordL3Heartbeat(ctx, aliceOwner.ID, ff.clock.at))
					check(t, ff.svc.Sweep(ctx))
					equal(t, "before four hours", len(messages), 0)
					ff.clock.at = a.OpenedAt.Add(supervisorAskWindow)
				} else {
					ff.clock.at = a.OpenedAt.Add(audit.L3AbsentAfter)
				}
			}
			check(t, ff.svc.Sweep(ctx))
			check(t, ff.svc.Sweep(ctx))
			equal(t, "one question notification", len(messages), 1)
			equal(t, "notification body", messages[0], a.Question+"\n"+want)
			check(t, ff.db.RecordL3Heartbeat(ctx, aliceOwner.ID, ff.clock.at))
			view := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
			equal(t, "reason survives return", view.Asks[0].OwnerReason, want)
		})
	}
}

func TestSupervisorAskTransferAndOwnerAnswer(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	d := routeTestItem(t, f, "")
	routeTestSupervisor(t, f, aliceSupervisor, aliceOwner.ID)
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalL3}
	routeTestSupervisor(t, f, bob, "bob")
	cursor := waitCursor(t, f)
	a := routeTestAsk(t, f, d, domain.AboutReworkCap, domain.InboxP1)
	wait := unwrap(f.svc.WaitInbox(ctx, aliceSupervisor, WaitInboxRequest{Cursor: cursor}))(t)
	equal(t, "supervisor wait", wait.Asks[0].ID, a.ID)
	equal(t, "personal decisions while held", len(unwrap(f.svc.AttentionView(ctx, aliceOwner, ""))(t).Owner), 0)
	req := AskAnswer{AskID: a.ID, ToOwner: true, Reason: "Checked the retry logs. Decide whether to retry."}
	for _, actor := range []domain.Principal{bob, aliceOwner} {
		_, err := f.svc.AnswerAsk(ctx, actor, req)
		equal(t, "only addressed supervisor may transfer", errors.Is(err, ErrForbidden), true)
	}
	routed := unwrap(f.svc.AnswerAsk(ctx, aliceSupervisor, req))(t)
	equal(t, "still open", routed.State, domain.AskOpen)
	equal(t, "owner reason", routed.OwnerReason, req.Reason)
	_, err := f.svc.AnswerAsk(ctx, aliceSupervisor, req)
	equal(t, "second transfer conflicts", errors.Is(err, store.ErrConflict), true)
	rows := unwrap(f.db.tx.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventAskRoutedToOwner}}))(t)
	equal(t, "one audited transfer", len(rows), 1)
	equal(t, "audited supervisor", rows[0].Actor, aliceSupervisor)
	equal(t, "owner decisions after transfer", len(unwrap(f.svc.AttentionView(ctx, aliceOwner, ""))(t).Owner), 1)

	held := routeTestAsk(t, f, d, domain.AboutWakeBudget, domain.InboxP1)
	answer := unwrap(f.svc.AnswerAsk(ctx, aliceOwner, AskAnswer{AskID: held.ID, Option: "acknowledge"}))(t)
	equal(t, "owner can answer while held", answer.State, domain.AskAnswered)
}

func TestRefusedSupervisorAnswerRoutesBlockingAskToOwner(t *testing.T) {
	f, ctx := newFixture(t), t.Context()
	d := routeTestItem(t, f, "")
	routeTestSupervisor(t, f, aliceSupervisor, aliceOwner.ID)
	a := routeTestAsk(t, f, d, domain.AboutReworkCap, domain.InboxP1)
	f.system(func(c command) error {
		_, err := c.setWaiting(d, domain.WaitL3, "rework_cap")
		return err
	})
	assertWait := func(on domain.WaitingOn, needsPerson bool) {
		t.Helper()
		view := unwrap(f.svc.DossierView(ctx, d.ID))(t)
		now := unwrap(f.svc.Now(ctx, aliceOwner.ID))(t)
		i := slices.IndexFunc(now.Status, func(line domain.StatusLine) bool { return line.DossierID == d.ID })
		if i < 0 || now.Status[i].Ask == nil {
			t.Fatal("status lacks the item's question")
		}
		status := now.Status[i]
		equal(t, "item wait", view.Wait.WaitingOn, on)
		equal(t, "status wait", status.WaitingOn, on)
		equal(t, "item waits for owner", view.Asks[0].NeedsPerson(), needsPerson)
		equal(t, "status waits for owner", status.Ask.NeedsPerson(), needsPerson)
	}
	assertWait(domain.WaitL3, false)
	req := AskAnswer{AskID: a.ID, Option: "retry"}
	for range 2 {
		_, err := f.svc.AnswerAsk(ctx, aliceSupervisor, req)
		if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "missing acceptance grant") {
			t.Fatalf("missing grant refusal: %v", err)
		}
	}
	assertWait(domain.WaitHuman, true)
	rows := unwrap(f.db.tx.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventAskRoutedToOwner}}))(t)
	equal(t, "one audited transfer", len(rows), 1)
	equal(t, "the Ask remains open until the owner answers", unwrap(f.db.tx.Ask(ctx, a.ID))(t).State, domain.AskOpen)
	req.Option = "acknowledge"
	equal(t, "owner can answer", unwrap(f.svc.AnswerAsk(ctx, aliceOwner, req))(t).State, domain.AskAnswered)
}

func TestAnswerAskRecordsHumanReason(t *testing.T) {
	f := newFixture(t)
	d := routeTestItem(t, f, "")
	for _, tc := range []struct {
		name   string
		kind   domain.AskKind
		option string
		reason string
	}{
		{"authorization", domain.AskAuthorization, "approve", "checked the release window"},
		{"decline_irreversible", domain.AskIrreversibleRisk, "deny", "freeze is still active"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := domain.Ask{
				Kind: tc.kind, Addressee: d.Owner, DossierIDs: []domain.ID{d.ID},
				RootCauseKey: "reason_test:" + tc.name, Question: "Proceed?",
				Options: []string{"approve", "deny"}, OpenedAt: utc(f.clock.at),
				Deadline: utc(f.clock.at).Add(48 * time.Hour), Tier: domain.InboxP1, State: domain.AskOpen,
			}
			opened := unwrap(write(t.Context(), f.svc.(*service), l0, func(c command) (domain.Ask, error) {
				return c.openAsk(a)
			}))(t)
			unwrap(f.svc.AnswerAsk(t.Context(), aliceOwner, AskAnswer{
				AskID: opened.ID, Option: tc.option, Reason: tc.reason,
			}))(t)
			rows, err := f.db.tx.Audit(t.Context(), store.AuditFilter{
				EntityID: &opened.ID, Kinds: []domain.EventKind{domain.EventAskAnswered},
			})
			check(t, err)
			if len(rows) != 1 {
				t.Fatalf("got %d ask.answered rows, want 1", len(rows))
			}
			got, ok := changeString(rows[0], "reason")
			if !ok || got != tc.reason {
				t.Fatalf("ledger ask.answered reason = (%q, %v), want (%q, true); changes=%+v", got, ok, tc.reason, rows[0].Detail.Changes)
			}
		})
	}
}
