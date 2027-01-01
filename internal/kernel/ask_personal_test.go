package kernel

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestQuestionWithoutItem(t *testing.T) {
	for _, action := range []string{"answer", "withdraw"} {
		t.Run(action, func(t *testing.T) {
			f := newFixture(t)
			ctx := t.Context()
			routeTestSupervisor(t, f, aliceSupervisor, aliceOwner.ID)
			var notified bool
			f.svc.(*service).cfg.Notifier = func(_ context.Context, _ domain.InboxTier, message string) (bool, string, error) {
				notified = notified || strings.Contains(message, "Which direction?")
				return true, "", nil
			}
			req := AskRequest{Kind: domain.AskProductTradeoff, Question: "Which direction?", Options: []string{"left", "right"}}
			if action == "answer" {
				req.Tier = domain.InboxP0
			}
			a := unwrap(f.svc.OpenAsk(ctx, aliceSupervisor, req))(t)
			equal(t, "addressee", a.Addressee, aliceOwner.ID)
			equal(t, "default", a.TimeoutDefault, domain.TimeoutKeepWaiting)
			equal(t, "push", notified, a.Tier == domain.InboxP0)
			visible := func(state domain.AskState) {
				t.Helper()
				now := unwrap(f.svc.Now(ctx, aliceOwner.ID))(t)
				brief := unwrap(f.svc.L3Brief(ctx, aliceSupervisor, aliceOwner.ID))(t)
				decisions := unwrap(f.svc.AttentionView(ctx, aliceOwner, aliceOwner.ID))(t)
				for _, lines := range [][]domain.StatusLine{now.Status, brief.Waiting, decisions.Owner} {
					if len(lines) != 1 || lines[0].Group != domain.StatusNeedsYou || lines[0].Ask == nil ||
						lines[0].Ask.ID != a.ID || lines[0].Ask.State != state || lines[0].DossierID != "" {
						t.Fatalf("want the %s question for the person, got %+v", state, lines)
					}
				}
			}
			visible(domain.AskOpen)
			f.clock.at = a.Deadline
			check(t, f.svc.Sweep(ctx))
			visible(domain.AskTimedOut)
			cursor := waitCursor(t, f)
			if action == "answer" {
				closed := unwrap(f.svc.AnswerAsk(ctx, aliceOwner, AskAnswer{AskID: a.ID, Option: "left", Reason: "shorter route"}))(t)
				equal(t, "answered", closed.State, domain.AskAnswered)
				news := unwrap(f.svc.WaitInbox(ctx, aliceSupervisor, WaitInboxRequest{Cursor: cursor}))(t)
				if len(news.Notices) != 1 || !strings.Contains(news.Notices[0].Text, "left — shorter route") {
					t.Fatalf("missing answer in supervisor news: %+v", news)
				}
			} else {
				closed := unwrap(f.svc.WithdrawAsk(ctx, aliceSupervisor, a.ID))(t)
				equal(t, "withdrawn", closed.State, domain.AskWithdrawn)
			}
			equal(t, "resolved", len(unwrap(f.svc.Now(ctx, aliceOwner.ID))(t).Status), 0)
		})
	}
}

func TestQuestionWithoutItemAuthority(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	req := AskRequest{Kind: domain.AskProductTradeoff, Question: "Which?", Options: []string{"a", "b"}, TimeoutDefault: domain.TimeoutPark}
	if _, err := f.svc.OpenAsk(ctx, owner, req); err == nil || !strings.Contains(err.Error(), "nothing to park") {
		t.Fatalf("park: %v", err)
	}
	req.TimeoutDefault, req.Addressee = "", aliceOwner.ID
	if _, err := f.svc.OpenAsk(ctx, owner, req); !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "teuet ask request") {
		t.Fatalf("another member: %v", err)
	}
	d := f.create()
	run := f.start(d, domain.RunWorker)
	req.Addressee = ""
	if _, err := f.svc.OpenAsk(ctx, actorFor(run), req); !errors.Is(err, ErrForbidden) {
		t.Fatalf("run: %v", err)
	}
	req.RootCauseKey = "direction"
	req.Addressee = aliceOwner.ID
	req.DossierIDs = []domain.ID{d.ID}
	item := unwrap(f.svc.OpenAsk(ctx, owner, req))(t)
	req.DossierIDs = nil
	personal := unwrap(f.svc.OpenAsk(ctx, aliceSupervisor, req))(t)
	if personal.ID == item.ID || len(personal.DossierIDs) != 0 || personal.Addressee != aliceOwner.ID {
		t.Fatalf("unexpected personal question: %+v", personal)
	}
}

func TestQuestionWithoutItemRoutesToDeputy(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	unwrap(f.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: owner.ID, DeputyID: &aliceOwner.ID}))(t)
	supervisor := domain.Principal{ID: owner.ID, Kind: domain.PrincipalL3}
	a := unwrap(f.svc.OpenAsk(ctx, supervisor, AskRequest{
		Kind: domain.AskProductTradeoff, Addressee: owner.ID, Question: "Which?", Options: []string{"a", "b"},
		TimeoutDefault: domain.TimeoutRouteToDeputy,
	}))(t)
	f.clock.at = a.Deadline
	check(t, f.svc.Sweep(ctx))
	equal(t, "owner decisions", len(unwrap(f.svc.AttentionView(ctx, owner, owner.ID))(t).Owner), 0)
	lines := unwrap(f.svc.AttentionView(ctx, aliceOwner, aliceOwner.ID))(t).Owner
	if len(lines) != 1 || lines[0].Ask == nil || lines[0].Ask.Question != a.Question || len(lines[0].Ask.DossierIDs) != 0 {
		t.Fatalf("deputy decisions: %+v", lines)
	}
	// The answer belongs to the original member even if the appointment has ended.
	unwrap(f.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: owner.ID}))(t)
	cursor := waitCursor(t, f)
	unwrap(f.svc.AnswerAsk(ctx, aliceOwner, AskAnswer{AskID: lines[0].Ask.ID, Option: "b"}))(t)
	for _, member := range []domain.ID{supervisor.ID, aliceSupervisor.ID, "other"} {
		news := unwrap(f.svc.(*service).checkWaitInbox(ctx, &f.db.tx, member, cursor, ""))(t)
		notices := news.result.Notices
		if member == "other" {
			equal(t, "unrelated supervisor", len(notices), 0)
		} else if len(notices) != 1 || notices[0].Author != aliceOwner || !strings.Contains(notices[0].Text, "Which?: b") {
			t.Fatalf("answer for %s: %+v", member, notices)
		}
	}
}
