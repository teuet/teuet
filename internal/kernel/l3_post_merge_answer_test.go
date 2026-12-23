package kernel

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

var aliceL3 = domain.Principal{ID: "alice-l3", Kind: domain.PrincipalL3}

// l3RegressionFixture opens a post-merge regression Ask on an item whose owner has an L3
// holding one grant with the given scope and repositories (none when scope is empty).
func l3RegressionFixture(t *testing.T, scope string, repos []domain.ID) (*fleetFixture, domain.Dossier, domain.Ask, domain.AuthorizationGrant) {
	t.Helper()
	ff, d, _, ask := regressedPostMergeFixture(t)
	put(&ff.db.tx.tokens, "tok-alice", domain.PrincipalToken{ID: "tok-alice", Principal: aliceL3, Owner: owner.ID, CreatedAt: ff.clock.at})
	var grant domain.AuthorizationGrant
	if scope != "" {
		grant = unwrap(ff.svc.CreateGrant(t.Context(), owner, CreateGrantRequest{GranteeID: aliceL3.ID, Scope: scope, Repos: repos}))(t)
	}
	return ff, d, ask, grant
}

func answerAs(ff *fleetFixture, ask domain.Ask, option, reason string) (domain.Ask, error) {
	return ff.svc.AnswerAsk(ff.t.Context(), aliceL3, AskAnswer{AskID: ask.ID, Option: option, Reason: reason})
}

func TestGrantedL3AnswersPostMergeAsk(t *testing.T) {
	for _, option := range []string{"no_action", "file_fix_forward"} {
		t.Run(option, func(t *testing.T) {
			ff, d, ask, grant := l3RegressionFixture(t, "acceptance", []domain.ID{"repo-1"})
			ctx := t.Context()
			ff.svc.(*service).cfg.Notifier = func(context.Context, domain.InboxTier, string) (bool, string, error) {
				return true, "", nil
			}
			check(t, ff.svc.Sweep(ctx))
			ff.clock.at = ff.clock.at.Add(24 * time.Hour)

			answered := unwrap(answerAs(ff, ask, option, "flaky check, merge is sound"))(t)
			equal(t, "ask answered", answered.State, domain.AskAnswered)
			equal(t, "option recorded", *answered.AnswerOption, option)
			equal(t, "item confirms", ff.dossier(d.ID).State, domain.DossierConfirmed)

			var row domain.AuditRow
			for _, r := range unwrap(ff.db.tx.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventAskAnswered}}))(t) {
				if r.EntityID == ask.ID {
					row = r
				}
			}
			equal(t, "recorded as the L3", row.Actor, aliceL3)
			equal(t, "not a person", row.Detail.HumanIntervention, false)
			equal(t, "grant recorded", slices.Contains(row.Detail.RelatedIDs, grant.ID), true)
			equal(t, "reason recorded", len(row.Detail.Changes), 1)

			check(t, ff.svc.Sweep(ctx))
			digests := unwrap(ff.svc.Digests(ctx, domain.DigestRelayedDaily))(t)
			equal(t, "one daily digest", len(digests), 1)
			equal(t, "digest addressee", digests[0].Addressee, owner.ID)
			sent := unwrap(ff.svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventDigestRelayedSent}}))(t)
			equal(t, "digest cites the answered Ask", slices.Contains(sent[0].Detail.RelatedIDs, ask.ID), true)
		})
	}
}

func TestUngrantedL3CannotCloseAsk(t *testing.T) {
	forbidden := func(t *testing.T, ff *fleetFixture, ask domain.Ask, option, reason string) {
		t.Helper()
		if _, err := answerAs(ff, ask, option, reason); !errors.Is(err, ErrForbidden) {
			t.Fatalf("%s: err = %v, want forbidden", option, err)
		}
		equal(t, "ask stays open", unwrap(ff.db.tx.Ask(t.Context(), ask.ID))(t).State, domain.AskOpen)
	}
	both := func(t *testing.T, ff *fleetFixture, ask domain.Ask) {
		forbidden(t, ff, ask, "no_action", "reason")
		forbidden(t, ff, ask, "file_fix_forward", "reason")
	}

	t.Run("no grant", func(t *testing.T) {
		ff, _, ask, _ := l3RegressionFixture(t, "", nil)
		both(t, ff, ask)
	})
	t.Run("revoked grant", func(t *testing.T) {
		ff, _, ask, grant := l3RegressionFixture(t, "acceptance", nil)
		check(t, ff.svc.RevokeGrant(t.Context(), owner, grant.ID))
		both(t, ff, ask)
	})
	t.Run("another repository", func(t *testing.T) {
		ff, _, ask, _ := l3RegressionFixture(t, "acceptance", []domain.ID{"repo-2"})
		both(t, ff, ask)
	})
	t.Run("excluded task type", func(t *testing.T) {
		ff, d, ask, _ := l3RegressionFixture(t, "acceptance except docs", nil)
		d.TaskType = "docs"
		put(&ff.db.tx.dossiers, d.ID, d)
		both(t, ff, ask)
	})
	t.Run("irreversible item", func(t *testing.T) {
		ff, d, ask, _ := l3RegressionFixture(t, "acceptance", nil)
		d.TaskType = "deploy"
		put(&ff.db.tx.dossiers, d.ID, d)
		both(t, ff, ask)
	})
	t.Run("missing reason", func(t *testing.T) {
		ff, _, ask, _ := l3RegressionFixture(t, "acceptance", nil)
		_, err := answerAs(ff, ask, "no_action", " ")
		if err == nil || errors.Is(err, ErrForbidden) {
			t.Fatalf("err = %v, want a validation error", err)
		}
		equal(t, "ask stays open", unwrap(ff.db.tx.Ask(t.Context(), ask.ID))(t).State, domain.AskOpen)
	})
	t.Run("another kind of Ask", func(t *testing.T) {
		ff, d, _, _ := l3RegressionFixture(t, "acceptance", nil)
		other := domain.Ask{
			ID: "ask-other", Kind: domain.AskProductTradeoff, Addressee: owner.ID, DossierIDs: []domain.ID{d.ID},
			RootCauseKey: "other", Question: "q", Options: []string{"no_action"},
			Deadline: ff.clock.at.Add(time.Hour), State: domain.AskOpen, OpenedAt: ff.clock.at,
		}
		put(&ff.db.tx.asks, other.ID, other)
		forbidden(t, ff, other, "no_action", "reason")
	})
}
