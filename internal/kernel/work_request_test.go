package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

type workRequestFixture struct {
	*fixture
	alice, bob       domain.Principal
	aliceSup, bobSup domain.Principal
	aliceKR, bobKR   domain.KeyResult
	pushes           []struct {
		recipient domain.ID
		text      string
	}
}

// auditCounter counts the audit queries of one transaction.
type auditCounter struct {
	store.Tx
	reads, whole int // whole counts reads of all requests or answers at once
}

func (a *auditCounter) Audit(ctx context.Context, filter store.AuditFilter) ([]domain.AuditRow, error) {
	a.reads++
	if filter.EntityID == nil && (slices.Contains(filter.Kinds, domain.EventAskOpened) || slices.Contains(filter.Kinds, domain.EventAskAnswered)) {
		a.whole++
	}
	return a.Tx.Audit(ctx, filter)
}

func newWorkRequestFixture(t *testing.T, bobHasSup bool) *workRequestFixture {
	t.Helper()
	ctx := t.Context()
	wf := &workRequestFixture{
		alice:    domain.Principal{ID: "alice", Kind: domain.PrincipalHuman},
		bob:      domain.Principal{ID: "bob", Kind: domain.PrincipalHuman},
		aliceSup: domain.Principal{ID: "alice", Kind: domain.PrincipalL3},
		bobSup:   domain.Principal{ID: "bob", Kind: domain.PrincipalL3},
	}
	f := newFixture(t)
	s := f.svc.(*service)
	s.steering = steer.New(s.ids)
	s.cfg.Inbox = inbox.New(s.ids)
	s.cfg.Notifier = func(_ context.Context, _ domain.InboxTier, text string) (bool, string, error) {
		return true, "", nil
	}
	wf.fixture = f
	for _, m := range []domain.ID{wf.alice.ID, wf.bob.ID} {
		unwrap(f.svc.UpsertMember(ctx, wf.alice, UpsertMemberRequest{MemberID: m, Timezone: "UTC"}))(t)
	}
	routeTestSupervisor(t, f, wf.aliceSup, wf.alice.ID)
	if bobHasSup {
		routeTestSupervisor(t, f, wf.bobSup, wf.bob.ID)
	}
	obj := unwrap(f.svc.CreateObjective(ctx, wf.alice, "Ship shared feature", 1))(t)
	wf.aliceKR = unwrap(f.svc.CreateKeyResult(ctx, wf.alice, obj.ID, "Alice KR", domain.GoalFields{Owner: ptr(wf.alice.ID)}))(t)
	wf.bobKR = unwrap(f.svc.CreateKeyResult(ctx, wf.bob, obj.ID, "Bob KR", domain.GoalFields{Owner: ptr(wf.bob.ID)}))(t)
	return wf
}

func (wf *workRequestFixture) newItem(t *testing.T, actor domain.Principal, kr domain.ID, title, goal string) domain.Dossier {
	t.Helper()
	return unwrap(wf.svc.CreateDossier(t.Context(), actor, domain.DossierDraft{
		KRID: kr, Owner: actor.ID, Intent: domain.IntentDraft{Title: title, Goal: goal},
	}))(t)
}

func (wf *workRequestFixture) pushesFor(t *testing.T, recipient domain.ID) []string {
	t.Helper()
	rows, err := wf.db.tx.Outbox(t.Context(), 0, 500)
	check(t, err)
	var out []string
	for _, row := range rows {
		if row.Event.Kind == domain.EventInboxPushRequested {
			var text, to string
			for _, ch := range row.Event.Detail.Changes {
				if ch.Field == "text" {
					text = strings.Trim(string(ch.After), `"`)
				} else if ch.Field == "recipient" {
					to = strings.Trim(string(ch.After), `"`)
				}
			}
			if to == string(recipient) && text != "" {
				out = append(out, text)
			}
		}
	}
	return out
}

func (wf *workRequestFixture) latestCursor(t *testing.T) int64 {
	t.Helper()
	rows, err := wf.db.tx.Outbox(t.Context(), 0, 500)
	check(t, err)
	if len(rows) == 0 {
		return 0
	}
	return rows[len(rows)-1].Cursor
}

func TestWorkRequestFlows(t *testing.T) {
	ctx := t.Context()

	t.Run("accept creates item and dependency atomically and keeps ownership", func(t *testing.T) {
		wf := newWorkRequestFixture(t, true)
		aliceItem := wf.newItem(t, wf.alice, wf.aliceKR.ID, "Export dashboard", "Build the export dashboard")
		cursor := wf.latestCursor(t)

		ask := unwrap(wf.svc.OpenAsk(ctx, wf.aliceSup, AskRequest{
			Addressee: wf.bob.ID,
			Work: &domain.WorkRequest{
				ForDossierID: aliceItem.ID,
				Goal:         "Expose CSV export endpoint",
				Checks:       []domain.Check{{ID: "c1", Kind: domain.CheckProbe, Spec: "go test ./export/...", Required: true}},
			},
		}))(t)
		equal(t, "supervisor-first routing", ask.SupervisorSince != nil, true)
		if !strings.HasPrefix(ask.Question, "alice (supervisor) asks bob ") || !strings.Contains(ask.Question, "Export dashboard") {
			t.Errorf("question %q must name the supervisor and item title", ask.Question)
		}

		// Alice's item shows it waits for Bob's answer.
		view := unwrap(wf.svc.DossierView(ctx, aliceItem.ID))(t)
		equal(t, "alice item waits on human", view.Dossier.WaitingOn, domain.WaitHuman)
		if view.Wait == nil || view.Wait.Detail == nil || !strings.Contains(view.Wait.Detail.Token, "bob") {
			t.Fatalf("wait detail = %+v, want token naming bob", view.Wait)
		}

		// Bob's supervisor is woken by l3 wait.
		woke := unwrap(wf.svc.WaitInbox(ctx, wf.bobSup, WaitInboxRequest{Cursor: cursor}))(t)
		equal(t, "bob supervisor woken with ask", len(woke.Asks), 1)
		equal(t, "woken ask matches", woke.Asks[0].ID, ask.ID)

		// Accepting without --kr or with Alice's KR is rejected.
		if _, err := wf.svc.AnswerAsk(ctx, wf.bobSup, AskAnswer{AskID: ask.ID, Option: "accept"}); err == nil {
			t.Fatal("accept without KR should fail")
		}
		if _, err := wf.svc.AnswerAsk(ctx, wf.bobSup, AskAnswer{AskID: ask.ID, Option: "accept", KRID: wf.aliceKR.ID}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("accept under alice KR = %v, want ErrForbidden", err)
		}
		// Alice cannot answer Bob's request.
		if _, err := wf.svc.AnswerAsk(ctx, wf.alice, AskAnswer{AskID: ask.ID, Option: "accept", KRID: wf.bobKR.ID}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("alice answering bob's request = %v, want ErrForbidden", err)
		}

		beforeAnswer := wf.latestCursor(t)
		answered := unwrap(wf.svc.AnswerAsk(ctx, wf.bobSup, AskAnswer{
			AskID: ask.ID, Option: "accept", KRID: wf.bobKR.ID,
		}))(t)
		equal(t, "ask answered", answered.State, domain.AskAnswered)
		if !strings.HasPrefix(answered.AnswerSummary, "bob (supervisor) accepted ") || !strings.Contains(answered.AnswerSummary, "alice") || !strings.Contains(answered.AnswerSummary, "Export dashboard") {
			t.Errorf("answer summary %q must name the supervisor and item title", answered.AnswerSummary)
		}

		// Alice's item now depends on Bob's newly created item and waits on deps.
		updated := wf.dossier(aliceItem.ID)
		equal(t, "alice item depends on one new item", len(updated.DependsOn), 1)
		equal(t, "alice item waits on deps", updated.WaitingOn, domain.WaitDeps)
		bobItem := wf.dossier(updated.DependsOn[0])
		equal(t, "created item owner is bob", bobItem.Owner, wf.bob.ID)
		equal(t, "created item KR is bobKR", bobItem.KRID, wf.bobKR.ID)
		equal(t, "created item goal", bobItem.Intent.Goal, "Expose CSV export endpoint")
		equal(t, "created item checks", len(bobItem.Intent.Acceptance), 1)

		// Alice and Alice's supervisor cannot change Bob's new item.
		for _, actor := range []domain.Principal{wf.alice, wf.aliceSup} {
			_, err := wf.svc.RetitleDossier(ctx, actor, bobItem.ID, "Hijacked")
			if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "bob") || !strings.Contains(err.Error(), "teuet ask request") {
				t.Fatalf("retitle by %s = %v, want ErrForbidden naming bob and teuet ask request", actor.ID, err)
			}
		}

		// Alice's supervisor is woken with the answer notice.
		aliceWoke := unwrap(wf.svc.WaitInbox(ctx, wf.aliceSup, WaitInboxRequest{Cursor: beforeAnswer}))(t)
		equal(t, "alice supervisor got answer notice", len(aliceWoke.Notices), 1)
		if !strings.HasPrefix(aliceWoke.Notices[0].Text, "bob (supervisor) accepted ") || !strings.Contains(aliceWoke.Notices[0].Text, "Export dashboard") {
			t.Errorf("notice text %q missing supervisor or item title", aliceWoke.Notices[0].Text)
		}
	})

	t.Run("accept with changes shows goal and check diff", func(t *testing.T) {
		wf := newWorkRequestFixture(t, true)
		aliceItem := wf.newItem(t, wf.alice, wf.aliceKR.ID, "Billing report", "Generate billing report")
		ask := unwrap(wf.svc.OpenAsk(ctx, wf.alice, AskRequest{
			Addressee: wf.bob.ID,
			Work: &domain.WorkRequest{
				ForDossierID: aliceItem.ID,
				Goal:         "Export invoices as CSV",
				Checks:       []domain.Check{{ID: "c1", Kind: domain.CheckProbe, Spec: "go test ./csv/...", Required: true}},
			},
		}))(t)
		beforeAnswer := wf.latestCursor(t)
		answered := unwrap(wf.svc.AnswerAsk(ctx, wf.bobSup, AskAnswer{
			AskID: ask.ID, Option: "accept", KRID: wf.bobKR.ID,
			Goal:   "Export invoices as JSON",
			Checks: []domain.Check{{ID: "c2", Kind: domain.CheckProbe, Spec: "go test ./json/...", Required: true}},
		}))(t)
		for _, want := range []string{"bob (supervisor) accepted", "with changes", "Export invoices as CSV", "Export invoices as JSON", "go test ./csv/...", "go test ./json/..."} {
			if !strings.Contains(answered.AnswerSummary, want) {
				t.Errorf("summary %q missing %q", answered.AnswerSummary, want)
			}
		}
		view := unwrap(wf.svc.DossierView(ctx, aliceItem.ID))(t)
		equal(t, "DossierView projects answer summary", view.Asks[0].AnswerSummary, answered.AnswerSummary)
		aliceWoke := unwrap(wf.svc.WaitInbox(ctx, wf.aliceSup, WaitInboxRequest{Cursor: beforeAnswer}))(t)
		equal(t, "alice woken with diff", len(aliceWoke.Notices), 1)
		if !strings.Contains(aliceWoke.Notices[0].Text, "Export invoices as JSON") {
			t.Fatalf("notice %q missing changed goal", aliceWoke.Notices[0].Text)
		}
	})

	t.Run("refuse requires reason and creates nothing", func(t *testing.T) {
		wf := newWorkRequestFixture(t, true)
		aliceItem := wf.newItem(t, wf.alice, wf.aliceKR.ID, "Search UI", "Build search UI")
		ask := unwrap(wf.svc.OpenAsk(ctx, wf.alice, AskRequest{
			Addressee: wf.bob.ID,
			Work:      &domain.WorkRequest{ForDossierID: aliceItem.ID, Goal: "Add full-text index"},
		}))(t)
		if _, err := wf.svc.AnswerAsk(ctx, wf.bobSup, AskAnswer{AskID: ask.ID, Option: "refuse"}); err == nil {
			t.Fatal("refuse without reason should fail")
		}
		beforeRefuse := wf.latestCursor(t)
		answered := unwrap(wf.svc.AnswerAsk(ctx, wf.bobSup, AskAnswer{
			AskID: ask.ID, Option: "refuse", Reason: "Search index belongs to platform team",
		}))(t)
		equal(t, "refused state", answered.State, domain.AskAnswered)
		if !strings.HasPrefix(answered.AnswerSummary, "bob (supervisor) refused ") || !strings.Contains(answered.AnswerSummary, "Search index belongs to platform team") || !strings.Contains(answered.AnswerSummary, "Search UI") {
			t.Errorf("refusal summary %q missing supervisor, reason, or title", answered.AnswerSummary)
		}
		updated := wf.dossier(aliceItem.ID)
		equal(t, "no dependency added", len(updated.DependsOn), 0)
		equal(t, "alice item no longer waiting on ask", updated.WaitingOn, domain.WaitNone)
		aliceWoke := unwrap(wf.svc.WaitInbox(ctx, wf.aliceSup, WaitInboxRequest{Cursor: beforeRefuse}))(t)
		equal(t, "alice woken with refusal", len(aliceWoke.Notices), 1)
	})

	t.Run("back reports gap on landed item and lets owner answer", func(t *testing.T) {
		wf := newWorkRequestFixture(t, true)
		bobItem := wf.newItem(t, wf.bob, wf.bobKR.ID, "Export API", "Add export API")
		// Land and confirm Bob's item.
		d := wf.dossier(bobItem.ID)
		d.State = domain.DossierConfirmed
		wf.db.tx.dossiers[bobItem.ID] = d

		cursor := wf.latestCursor(t)
		backAsk := unwrap(wf.svc.OpenAsk(ctx, wf.aliceSup, AskRequest{
			Work: &domain.WorkRequest{BackDossierID: bobItem.ID, Reason: "Missing pagination header"},
		}))(t)
		equal(t, "back ask addressed to bob", backAsk.Addressee, wf.bob.ID)
		equal(t, "back ask options", slices.Equal(backAsk.Options, []string{"change", "open_item", "explain"}), true)
		if !strings.HasPrefix(backAsk.Question, "alice (supervisor) reports that bob") || !strings.Contains(backAsk.Question, "Export API") {
			t.Errorf("back question %q must name the supervisor and item title", backAsk.Question)
		}

		// Sweep must not withdraw the back Ask as obsolete even though bobItem is confirmed.
		check(t, wf.svc.Sweep(ctx))
		stillOpen := unwrap(wf.svc.Ask(ctx, backAsk.ID))(t)
		equal(t, "back ask survives sweep", stillOpen.State, domain.AskOpen)

		woke := unwrap(wf.svc.WaitInbox(ctx, wf.bobSup, WaitInboxRequest{Cursor: cursor}))(t)
		equal(t, "bob supervisor woken for back ask", len(woke.Asks), 1)

		// Explaining requires a reason.
		if _, err := wf.svc.AnswerAsk(ctx, wf.bobSup, AskAnswer{AskID: backAsk.ID, Option: "explain"}); err == nil {
			t.Fatal("explain without reason should fail")
		}
		answered := unwrap(wf.svc.AnswerAsk(ctx, wf.bobSup, AskAnswer{
			AskID: backAsk.ID, Option: "explain", Reason: "Cursor is returned in X-Next-Page",
		}))(t)
		equal(t, "back ask answered", answered.State, domain.AskAnswered)
		if !strings.HasPrefix(answered.AnswerSummary, "bob (supervisor) answered ") || !strings.Contains(answered.AnswerSummary, "Export API") || !strings.Contains(answered.AnswerSummary, "X-Next-Page") {
			t.Errorf("back answer summary %q missing supervisor, title, or reason", answered.AnswerSummary)
		}
	})

	t.Run("deadline reminds requester and accepts nothing", func(t *testing.T) {
		wf := newWorkRequestFixture(t, true)
		aliceItem := wf.newItem(t, wf.alice, wf.aliceKR.ID, "Audit view", "Show audit view")
		deadline := wf.clock.Now().Add(2 * time.Hour)
		ask := unwrap(wf.svc.OpenAsk(ctx, wf.alice, AskRequest{
			Addressee: wf.bob.ID,
			Deadline:  &deadline,
			Work:      &domain.WorkRequest{ForDossierID: aliceItem.ID, Goal: "Expose audit endpoint"},
		}))(t)
		beforeTimeout := wf.latestCursor(t)
		wf.clock.at = wf.clock.at.Add(3 * time.Hour)
		check(t, wf.svc.Sweep(ctx))

		closed := unwrap(wf.svc.Ask(ctx, ask.ID))(t)
		equal(t, "ask timed out", closed.State, domain.AskTimedOut)
		equal(t, "nothing created for bob", len(wf.db.tx.dossiers), 1)
		equal(t, "no dependency added", len(wf.dossier(aliceItem.ID).DependsOn), 0)

		aliceWoke := unwrap(wf.svc.WaitInbox(ctx, wf.aliceSup, WaitInboxRequest{Cursor: beforeTimeout}))(t)
		equal(t, "alice reminded via wait", len(aliceWoke.Notices), 1)
		if !strings.Contains(aliceWoke.Notices[0].Text, "bob") || !strings.Contains(aliceWoke.Notices[0].Text, "Audit view") || !strings.Contains(aliceWoke.Notices[0].Text, "Nothing was accepted") {
			t.Fatalf("timeout notice %q missing names/title/non-acceptance", aliceWoke.Notices[0].Text)
		}
	})

	t.Run("second open request for same item and member is rejected", func(t *testing.T) {
		wf := newWorkRequestFixture(t, true)
		aliceItem := wf.newItem(t, wf.alice, wf.aliceKR.ID, "Sync job", "Run sync job")
		first := unwrap(wf.svc.OpenAsk(ctx, wf.alice, AskRequest{
			Addressee: wf.bob.ID,
			Work:      &domain.WorkRequest{ForDossierID: aliceItem.ID, Goal: "Add sync webhook"},
		}))(t)
		_, err := wf.svc.OpenAsk(ctx, wf.alice, AskRequest{
			Addressee: wf.bob.ID,
			Work:      &domain.WorkRequest{ForDossierID: aliceItem.ID, Goal: "Add another webhook"},
		})
		if !errors.Is(err, store.ErrConflict) || !strings.Contains(err.Error(), "bob") || !strings.Contains(err.Error(), "Sync job") {
			t.Fatalf("second open request err = %v, want ErrConflict naming bob and Sync job", err)
		}
		// After withdrawing the first, a new request succeeds.
		unwrap(wf.svc.WithdrawAsk(ctx, wf.alice, first.ID))(t)
		second := unwrap(wf.svc.OpenAsk(ctx, wf.alice, AskRequest{
			Addressee: wf.bob.ID,
			Work:      &domain.WorkRequest{ForDossierID: aliceItem.ID, Goal: "Add another webhook"},
		}))(t)
		equal(t, "second request opened after withdraw", second.State, domain.AskOpen)
	})

	t.Run("member without supervisor receives request directly", func(t *testing.T) {
		wf := newWorkRequestFixture(t, false)
		aliceItem := wf.newItem(t, wf.alice, wf.aliceKR.ID, "Onboarding flow", "Finish onboarding")
		ask := unwrap(wf.svc.OpenAsk(ctx, wf.alice, AskRequest{
			Addressee: wf.bob.ID,
			Work:      &domain.WorkRequest{ForDossierID: aliceItem.ID, Goal: "Provide invite template"},
		}))(t)
		equal(t, "not held by supervisor", ask.SupervisorSince == nil, true)
		equal(t, "owner reason explains no supervisor", ask.OwnerReason, "No supervisor is assigned.")

		att := unwrap(wf.svc.AttentionView(ctx, wf.bob, wf.bob.ID))(t)
		equal(t, "bob sees request in attention owner list", len(att.Owner), 1)
		equal(t, "bob attention ask id", att.Owner[0].AskID, ask.ID)

		// Alice does not see Bob's request in her own attention list.
		aliceAtt := unwrap(wf.svc.AttentionView(ctx, wf.alice, wf.alice.ID))(t)
		equal(t, "alice attention empty", len(aliceAtt.Owner), 0)

		// Bob (person) can answer directly.
		answered := unwrap(wf.svc.AnswerAsk(ctx, wf.bob, AskAnswer{
			AskID: ask.ID, Option: "accept", KRID: wf.bobKR.ID,
		}))(t)
		equal(t, "bob answered directly", answered.State, domain.AskAnswered)
		equal(t, "alice item depends on bob's new item", len(wf.dossier(aliceItem.ID).DependsOn), 1)
	})

	t.Run("transferred work request requires owner answer", func(t *testing.T) {
		wf := newWorkRequestFixture(t, true)
		aliceItem := wf.newItem(t, wf.alice, wf.aliceKR.ID, "Cloud migration", "Migrate storage")
		ask := unwrap(wf.svc.OpenAsk(ctx, wf.alice, AskRequest{
			Addressee: wf.bob.ID,
			Work:      &domain.WorkRequest{ForDossierID: aliceItem.ID, Goal: "Provision paid bucket"},
		}))(t)
		routed := unwrap(wf.svc.AnswerAsk(ctx, wf.bobSup, AskAnswer{
			AskID: ask.ID, ToOwner: true, Reason: "Requires spending decision from bob",
		}))(t)
		equal(t, "ask stays open after transfer", routed.State, domain.AskOpen)

		for _, attempt := range []AskAnswer{
			{AskID: ask.ID, Option: "accept", KRID: wf.bobKR.ID},
			{AskID: ask.ID, Option: "refuse", Reason: "Declined by supervisor"},
		} {
			if _, err := wf.svc.AnswerAsk(ctx, wf.bobSup, attempt); !errors.Is(err, ErrForbidden) {
				t.Fatalf("supervisor answering transferred request (%s) = %v, want ErrForbidden", attempt.Option, err)
			}
		}
		equal(t, "no item created by supervisor", len(wf.db.tx.dossiers), 1)

		answered := unwrap(wf.svc.AnswerAsk(ctx, wf.bob, AskAnswer{
			AskID: ask.ID, Option: "accept", KRID: wf.bobKR.ID,
		}))(t)
		equal(t, "owner can answer transferred request", answered.State, domain.AskAnswered)
		equal(t, "item created by owner", len(wf.db.tx.dossiers), 2)
	})

	t.Run("hosted supervisor cannot accept or refuse after transferring to owner", func(t *testing.T) {
		wf := newWorkRequestFixture(t, false)
		node := unwrap(wf.svc.RegisterNode(ctx, wf.bob, RegisterNodeRequest{
			ID: "node-bob", Owner: wf.bob.ID, TokenHash: domain.SHA256Hex([]byte("bob-node-token")),
		}))(t)
		nodeActor := domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}
		reg := HostingForTest(t, "inst-bob")
		reg.NodeID = node.ID
		hb := unwrap(wf.svc.Heartbeat(ctx, nodeActor, reg))(t)
		proof := domain.SHA256Hex([]byte("bob-hosted-session"))
		lease := unwrap(wf.svc.RequestHostL3(ctx, nodeActor, HostPullForTest{
			NodeID: node.ID, MemberID: wf.bob.ID, Runtime: "alpha", Instance: reg.Instance,
			Epoch: RegistrationEpochForTest(t, hb), Acquire: true, ProofHash: proof,
		}.Request(t)))(t)
		hostedCtx := WithL3Session(ctx, lease.Epoch, proof)

		aliceItem := wf.newItem(t, wf.alice, wf.aliceKR.ID, "Cloud storage", "Use cloud storage")
		ask := unwrap(wf.svc.OpenAsk(ctx, wf.alice, AskRequest{
			Addressee: wf.bob.ID,
			Work:      &domain.WorkRequest{ForDossierID: aliceItem.ID, Goal: "Approve paid storage tier"},
		}))(t)
		routed := unwrap(wf.svc.AnswerAsk(hostedCtx, wf.bob, AskAnswer{
			AskID: ask.ID, ToOwner: true, Reason: "Requires spending approval from bob",
		}))(t)
		equal(t, "ask stays open after hosted transfer", routed.State, domain.AskOpen)

		for _, attempt := range []AskAnswer{
			{AskID: ask.ID, Option: "accept", KRID: wf.bobKR.ID},
			{AskID: ask.ID, Option: "refuse", Reason: "Declined by hosted supervisor"},
		} {
			if _, err := wf.svc.AnswerAsk(hostedCtx, wf.bob, attempt); !errors.Is(err, ErrForbidden) {
				t.Fatalf("hosted supervisor answering transferred request (%s) = %v, want ErrForbidden", attempt.Option, err)
			}
		}
		equal(t, "no item created by hosted supervisor", len(wf.db.tx.dossiers), 1)

		answered := unwrap(wf.svc.AnswerAsk(ctx, wf.bob, AskAnswer{
			AskID: ask.ID, Option: "accept", KRID: wf.bobKR.ID,
		}))(t)
		equal(t, "owner can answer hosted-transferred request", answered.State, domain.AskAnswered)
		equal(t, "item created by owner", len(wf.db.tx.dossiers), 2)
	})

	t.Run("timeout reminder during quiet hours is queued on sweep after quiet ends", func(t *testing.T) {
		wf := newWorkRequestFixture(t, false)
		unwrap(wf.svc.UpsertMember(ctx, wf.alice, UpsertMemberRequest{
			MemberID: wf.alice.ID, Timezone: "UTC",
			NotificationPrefs: json.RawMessage(`{"quiet":"22:00-07:30"}`),
		}))(t)
		wf.clock.at = time.Date(2030, 6, 1, 21, 0, 0, 0, time.UTC)

		item := wf.newItem(t, wf.alice, wf.aliceKR.ID, "Nightly sync", "Sync nightly metrics")
		deadline := wf.clock.Now().Add(2 * time.Hour) // 23:00 UTC (inside quiet hours)
		ask := unwrap(wf.svc.OpenAsk(ctx, wf.alice, AskRequest{
			Addressee: wf.bob.ID,
			Deadline:  &deadline,
			Work:      &domain.WorkRequest{ForDossierID: item.ID, Goal: "Publish nightly feed"},
		}))(t)

		timeoutReminders := func() []string {
			var out []string
			for _, msg := range wf.pushesFor(t, wf.alice.ID) {
				if strings.Contains(msg, "Nightly sync") && strings.Contains(msg, "Nothing was accepted") {
					out = append(out, msg)
				}
			}
			return out
		}

		wf.clock.at = time.Date(2030, 6, 1, 23, 30, 0, 0, time.UTC)
		check(t, wf.svc.Sweep(ctx))
		equal(t, "ask timed out during quiet hours", unwrap(wf.svc.Ask(ctx, ask.ID))(t).State, domain.AskTimedOut)
		equal(t, "no reminder queued during quiet hours", len(timeoutReminders()), 0)

		wf.clock.at = time.Date(2030, 6, 2, 8, 0, 0, 0, time.UTC)
		check(t, wf.svc.Sweep(ctx))
		equal(t, "reminder queued after quiet hours end", len(timeoutReminders()), 1)

		wf.clock.at = wf.clock.at.Add(15 * time.Minute)
		check(t, wf.svc.Sweep(ctx))
		equal(t, "subsequent sweep does not duplicate reminder", len(timeoutReminders()), 1)
		_, err := write(ctx, wf.svc.(*service), wf.alice, func(c command) (struct{}, error) {
			counted := &auditCounter{Tx: c.tx}
			c.tx = counted
			err := c.sweepWorkRequestReminders()
			equal(t, "a sweep after the reminder reads the queued notices only", counted.reads, 1)
			c.at, counted.reads = c.at.Add(workReminderWindow), 0
			err = errors.Join(err, c.sweepWorkRequestReminders())
			equal(t, "a sweep reads nothing for old requests", counted.reads, 0)
			return struct{}{}, err
		})
		check(t, err)
	})

	t.Run("answer deferred by quiet hours is read by its own id", func(t *testing.T) {
		wf := newWorkRequestFixture(t, false)
		unwrap(wf.svc.UpsertMember(ctx, wf.alice, UpsertMemberRequest{
			MemberID: wf.alice.ID, Timezone: "UTC", NotificationPrefs: json.RawMessage(`{"quiet":"22:00-07:30"}`),
		}))(t)
		wf.clock.at = time.Date(2030, 6, 1, 23, 0, 0, 0, time.UTC)
		item := wf.newItem(t, wf.alice, wf.aliceKR.ID, "Nightly sync", "Sync nightly metrics")
		ask := unwrap(wf.svc.OpenAsk(ctx, wf.alice, AskRequest{
			Addressee: wf.bob.ID, Work: &domain.WorkRequest{ForDossierID: item.ID, Goal: "Publish nightly feed"},
		}))(t)
		unwrap(wf.svc.AnswerAsk(ctx, wf.bob, AskAnswer{AskID: ask.ID, Option: "refuse", Reason: "No time this week"}))(t)
		sweep := func(name string, pushes int) {
			_, err := write(ctx, wf.svc.(*service), wf.alice, func(c command) (struct{}, error) {
				counted := &auditCounter{Tx: c.tx}
				c.tx = counted
				err := c.sweepWorkRequestReminders()
				equal(t, name+": reads of the whole history", counted.whole, 0)
				return struct{}{}, err
			})
			check(t, err)
			equal(t, name+": notices", len(wf.pushesFor(t, wf.alice.ID)), pushes)
		}
		sweep("quiet hours", 0)
		wf.clock.at = time.Date(2030, 6, 2, 8, 0, 0, 0, time.UTC)
		sweep("after quiet hours", 1)
		sweep("announced", 1)
	})

	t.Run("owner notification does not suppress answer or deadline notifications", func(t *testing.T) {
		wf := newWorkRequestFixture(t, false)
		hasPush := func(recipient domain.ID, parts ...string) bool {
			return slices.ContainsFunc(wf.pushesFor(t, recipient), func(msg string) bool {
				for _, p := range parts {
					if !strings.Contains(msg, p) {
						return false
					}
				}
				return true
			})
		}

		timeoutItem := wf.newItem(t, wf.alice, wf.aliceKR.ID, "Quota audit", "Audit quotas")
		deadline := wf.clock.Now().Add(2 * time.Hour)
		expiring := unwrap(wf.svc.OpenAsk(ctx, wf.alice, AskRequest{
			Addressee: wf.bob.ID,
			Deadline:  &deadline,
			Work:      &domain.WorkRequest{ForDossierID: timeoutItem.ID, Goal: "Provide quota table"},
		}))(t)
		if !hasPush(wf.bob.ID, "No supervisor is assigned.") {
			t.Fatalf("expected owner push for bob, got %q", wf.pushesFor(t, wf.bob.ID))
		}
		wf.clock.at = wf.clock.at.Add(3 * time.Hour)
		check(t, wf.svc.Sweep(ctx))
		equal(t, "expiring ask timed out", unwrap(wf.svc.Ask(ctx, expiring.ID))(t).State, domain.AskTimedOut)
		if !hasPush(wf.alice.ID, "Quota audit", "Nothing was accepted") {
			t.Fatalf("alice pushes = %q, want deadline reminder after bob owner push", wf.pushesFor(t, wf.alice.ID))
		}

		answerItem := wf.newItem(t, wf.alice, wf.aliceKR.ID, "Export metrics", "Export metrics")
		answeredAsk := unwrap(wf.svc.OpenAsk(ctx, wf.alice, AskRequest{
			Addressee: wf.bob.ID,
			Work:      &domain.WorkRequest{ForDossierID: answerItem.ID, Goal: "Expose metrics endpoint"},
		}))(t)
		if !hasPush(wf.bob.ID, "Expose metrics endpoint") {
			t.Fatalf("expected second owner push for bob, got %q", wf.pushesFor(t, wf.bob.ID))
		}
		unwrap(wf.svc.AnswerAsk(ctx, wf.bob, AskAnswer{
			AskID: answeredAsk.ID, Option: "accept", KRID: wf.bobKR.ID,
		}))(t)
		if !hasPush(wf.alice.ID, "bob accepted", "Export metrics") {
			t.Fatalf("alice pushes = %q, want answer notification after bob owner push", wf.pushesFor(t, wf.alice.ID))
		}
	})

	t.Run("accept with revised check metadata applies change and reports diff", func(t *testing.T) {
		wf := newWorkRequestFixture(t, true)
		wf.db.tx.repositories = append(wf.db.tx.repositories, domain.Repository{ID: "repo-1"})
		aliceItem := unwrap(wf.svc.CreateDossier(ctx, wf.alice, domain.DossierDraft{
			KRID: wf.aliceKR.ID, Owner: wf.alice.ID,
			Intent:      domain.IntentDraft{Title: "CSV parser", Goal: "Parse CSV"},
			RepoTargets: []domain.RepoTarget{{RepoID: "repo-1"}},
		}))(t)
		ask := unwrap(wf.svc.OpenAsk(ctx, wf.alice, AskRequest{
			Addressee: wf.bob.ID,
			Work: &domain.WorkRequest{
				ForDossierID: aliceItem.ID,
				Goal:         "Add streaming reader",
				Checks: []domain.Check{
					{ID: "c1", Kind: domain.CheckProbe, Spec: "go test ./csv/...", Required: true},
					{ID: "c2", Kind: domain.CheckHuman, Spec: "Review CSV schema", Required: true},
				},
			},
		}))(t)
		answered := unwrap(wf.svc.AnswerAsk(ctx, wf.bobSup, AskAnswer{
			AskID: ask.ID, Option: "accept", KRID: wf.bobKR.ID,
			Checks: []domain.Check{
				{ID: "c1", Kind: domain.CheckProbe, Spec: "go test ./csv/...", Required: true, FailOnBase: true},
				{ID: "c2", Kind: domain.CheckHuman, Spec: "Review CSV schema", Required: false},
			},
		}))(t)
		bobItem := wf.dossier(wf.dossier(aliceItem.ID).DependsOn[0])
		equal(t, "revised check count", len(bobItem.Intent.Acceptance), 2)
		equal(t, "revised probe fail_on_base", bobItem.Intent.Acceptance[0].FailOnBase, true)
		equal(t, "revised human check optional", bobItem.Intent.Acceptance[1].Required, false)
		for _, want := range []string{"with changes", "required probe, fail-on-base", "required human", "optional human"} {
			if !strings.Contains(answered.AnswerSummary, want) {
				t.Errorf("summary %q missing %q", answered.AnswerSummary, want)
			}
		}
	})

	t.Run("refusal of changing another member's item names usable command", func(t *testing.T) {
		wf := newWorkRequestFixture(t, true)
		aliceItem := wf.newItem(t, wf.alice, wf.aliceKR.ID, "Release notes", "Draft release notes")
		_, err := wf.svc.ApplySteer(ctx, wf.bob, steer.Request{
			DossierID: aliceItem.ID, BaseRev: &aliceItem.Rev, Kind: domain.SteerStateMutating,
			Scope: domain.SteerApproach, Payload: domain.SteerPayload{Approach: ptr("Changed")},
		})
		if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "`teuet ask request --to alice --goal \"...\"`") {
			t.Fatalf("refusal err = %v, want command naming teuet ask request --to alice", err)
		}
	})
}
