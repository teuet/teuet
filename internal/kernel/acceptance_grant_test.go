package kernel

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func delegatedApprove(d domain.Dossier, key string, grantID domain.ID) VerdictRequest {
	req := verdict(d, key, domain.DecisionApprove)
	req.Provenance = domain.VerdictL3Delegated
	req.GrantRef = string(grantID)
	return req
}

func deliverWithDraft(f *fixture, draft domain.DossierDraft) domain.Dossier {
	f.t.Helper()
	if draft.KRID == "" {
		draft.KRID = f.kr.ID
	}
	if draft.Owner == "" {
		draft.Owner = "alice"
	}
	if draft.Intent.Goal == "" {
		draft.Intent.Goal = "Deliver work"
	}
	actor := domain.Principal{ID: draft.Owner, Kind: domain.PrincipalHuman}
	d := unwrap(f.svc.CreateDossier(f.t.Context(), actor, draft))(f.t)
	return f.deliver(d)
}

func passProbe(f *fixture, d domain.Dossier) {
	f.t.Helper()
	cur := f.dossier(d.ID)
	run := f.start(cur, domain.RunVerifier)
	unwrap(f.svc.RecordReceipt(f.t.Context(), actorFor(run), probeReceipt(run, d, domain.VerificationPass)))(f.t)
}

func TestGrantedSupervisorClosesHumanCheck(t *testing.T) {
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	aliceL3 := domain.Principal{ID: "alice", Kind: domain.PrincipalL3}
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	ctx := t.Context()

	t.Run("acceptance grant satisfies human checks", func(t *testing.T) {
		f := newFixture(t)
		grant := unwrap(f.svc.CreateGrant(ctx, alice, CreateGrantRequest{
			GranteeID: aliceL3.ID, Scope: "acceptance",
		}))(t)
		d := deliverWithDraft(f, domain.DossierDraft{
			Owner: alice.ID,
			Intent: domain.IntentDraft{
				Goal:       "Check human",
				Acceptance: []domain.Check{{ID: "h1", Kind: domain.CheckHuman, Spec: "owner sign-off", Required: true}},
			},
		})
		unwrap(f.svc.RecordVerdict(ctx, aliceL3, delegatedApprove(d, "approve-human", grant.ID)))(t)
		got := f.dossier(d.ID)
		equal(t, "confirmed state", got.State, domain.DossierConfirmed)
		if got.ConfirmBasis == nil || *got.ConfirmBasis != domain.ConfirmHuman {
			t.Fatalf("confirm basis = %v, want human", got.ConfirmBasis)
		}
	})

	t.Run("other required checks still apply", func(t *testing.T) {
		f := newFixture(t)
		grant := unwrap(f.svc.CreateGrant(ctx, alice, CreateGrantRequest{
			GranteeID: aliceL3.ID, Scope: "acceptance",
		}))(t)
		d := deliverWithDraft(f, domain.DossierDraft{
			Owner: alice.ID,
			Intent: domain.IntentDraft{
				Goal: "Human plus probe",
				Acceptance: []domain.Check{
					{ID: "h1", Kind: domain.CheckHuman, Spec: "review", Required: true},
					{ID: "check", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true},
				},
			},
		})
		unwrap(f.svc.RecordVerdict(ctx, aliceL3, delegatedApprove(d, "approve-before-probe", grant.ID)))(t)
		equal(t, "still delivered while probe pending", f.dossier(d.ID).State, domain.DossierDelivered)

		passProbe(f, d)
		equal(t, "confirmed once probe passes", f.dossier(d.ID).State, domain.DossierConfirmed)
	})

	t.Run("without grant and non-human create grant rejected", func(t *testing.T) {
		f := newFixture(t)
		_, err := f.svc.CreateGrant(ctx, aliceL3, CreateGrantRequest{GranteeID: aliceL3.ID, Scope: "acceptance"})
		wantTeamError(t, err, ErrForbidden)

		d := deliverWithDraft(f, domain.DossierDraft{
			Owner: alice.ID,
			Intent: domain.IntentDraft{
				Goal:       "No grant",
				Acceptance: []domain.Check{{ID: "h1", Kind: domain.CheckHuman, Spec: "review", Required: true}},
			},
		})
		_, err = f.svc.RecordVerdict(ctx, aliceL3, delegatedApprove(d, "no-grant", ""))
		wantTeamError(t, err, ErrForbidden)
		_, err = f.svc.RecordVerdict(ctx, aliceL3, delegatedApprove(d, "missing-grant", "grant-does-not-exist"))
		wantTeamError(t, err, ErrForbidden)
		equal(t, "stays delivered", f.dossier(d.ID).State, domain.DossierDelivered)
	})

	t.Run("old verdict and verdict:approve grants never close item", func(t *testing.T) {
		for _, scope := range []string{"verdict", "verdict:approve"} {
			f := newFixture(t)
			grant := unwrap(f.svc.CreateGrant(ctx, alice, CreateGrantRequest{
				GranteeID: aliceL3.ID, Scope: scope,
			}))(t)
			d := deliverWithDraft(f, domain.DossierDraft{
				Owner: alice.ID,
				Intent: domain.IntentDraft{
					Goal:       "Legacy scope " + scope,
					Acceptance: []domain.Check{{ID: "h1", Kind: domain.CheckHuman, Spec: "review", Required: true}},
				},
			})
			unwrap(f.svc.RecordVerdict(ctx, aliceL3, delegatedApprove(d, "legacy-"+scope, grant.ID)))(t)
			equal(t, "stays delivered for "+scope, f.dossier(d.ID).State, domain.DossierDelivered)
		}
	})

	t.Run("expired and revoked grants rejected", func(t *testing.T) {
		f := newFixture(t)
		exp := f.clock.at.Add(time.Hour)
		expiredGrant := unwrap(f.svc.CreateGrant(ctx, alice, CreateGrantRequest{
			GranteeID: aliceL3.ID, Scope: "acceptance", ExpiresAt: &exp,
		}))(t)
		revokedGrant := unwrap(f.svc.CreateGrant(ctx, alice, CreateGrantRequest{
			GranteeID: aliceL3.ID, Scope: "acceptance",
		}))(t)
		check(t, f.svc.RevokeGrant(ctx, alice, revokedGrant.ID))

		d := deliverWithDraft(f, domain.DossierDraft{
			Owner: alice.ID,
			Intent: domain.IntentDraft{
				Goal:       "Expiry and revocation",
				Acceptance: []domain.Check{{ID: "h1", Kind: domain.CheckHuman, Spec: "review", Required: true}},
			},
		})
		f.clock.at = exp.Add(time.Second)
		_, err := f.svc.RecordVerdict(ctx, aliceL3, delegatedApprove(d, "expired", expiredGrant.ID))
		wantTeamError(t, err, ErrForbidden)
		_, err = f.svc.RecordVerdict(ctx, aliceL3, delegatedApprove(d, "revoked", revokedGrant.ID))
		wantTeamError(t, err, ErrForbidden)
		equal(t, "stays delivered", f.dossier(d.ID).State, domain.DossierDelivered)
	})

	t.Run("wrong repository rejected", func(t *testing.T) {
		f := newFixture(t)
		f.db.tx.repositories = []domain.Repository{{ID: "repo-alice"}, {ID: "repo-bob"}}
		grant := unwrap(f.svc.CreateGrant(ctx, alice, CreateGrantRequest{
			GranteeID: aliceL3.ID, Scope: "acceptance", Repos: []domain.ID{"repo-alice"},
		}))(t)
		d := deliverWithDraft(f, domain.DossierDraft{
			Owner:       alice.ID,
			RepoTargets: []domain.RepoTarget{{RepoID: "repo-bob", PathsHint: []string{"docs/guide.md"}}},
			Intent: domain.IntentDraft{
				Goal:       "Wrong repo",
				Acceptance: []domain.Check{{ID: "h1", Kind: domain.CheckHuman, Spec: "review", Required: true}},
			},
		})
		_, err := f.svc.RecordVerdict(ctx, aliceL3, delegatedApprove(d, "wrong-repo", grant.ID))
		wantTeamError(t, err, ErrForbidden)
		equal(t, "stays delivered", f.dossier(d.ID).State, domain.DossierDelivered)
	})

	t.Run("excluded tag, excluded task type, and malformed except list", func(t *testing.T) {
		f := newFixture(t)
		for _, bad := range []string{
			"acceptance except",
			"acceptance except ",
			"acceptance except ,",
			"acceptance except billing,",
			"acceptance except ,billing",
			"acceptance except billing,,security",
			"acceptance except billing security",
			"acceptance foo",
			"acceptance:approve",
		} {
			_, err := f.svc.CreateGrant(ctx, alice, CreateGrantRequest{GranteeID: aliceL3.ID, Scope: bad})
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("CreateGrant(%q) err = %v, want ErrInvalid", bad, err)
			}
		}

		grant := unwrap(f.svc.CreateGrant(ctx, alice, CreateGrantRequest{
			GranteeID: aliceL3.ID, Scope: "acceptance except security,billing",
		}))(t)
		excludedByTag := deliverWithDraft(f, domain.DossierDraft{
			Owner: alice.ID,
			Tags:  []string{"Security"},
			Intent: domain.IntentDraft{
				Goal:       "Excluded by tag",
				Acceptance: []domain.Check{{ID: "h1", Kind: domain.CheckHuman, Spec: "review", Required: true}},
			},
		})
		_, err := f.svc.RecordVerdict(ctx, aliceL3, delegatedApprove(excludedByTag, "excluded-tag", grant.ID))
		wantTeamError(t, err, ErrForbidden)
		equal(t, "excluded tag stays delivered", f.dossier(excludedByTag.ID).State, domain.DossierDelivered)

		excludedByType := deliverWithDraft(f, domain.DossierDraft{
			Owner:    alice.ID,
			TaskType: "billing",
			Intent: domain.IntentDraft{
				Goal:       "Excluded by task type",
				Acceptance: []domain.Check{{ID: "h1", Kind: domain.CheckHuman, Spec: "review", Required: true}},
			},
		})
		_, err = f.svc.RecordVerdict(ctx, aliceL3, delegatedApprove(excludedByType, "excluded-type", grant.ID))
		wantTeamError(t, err, ErrForbidden)
		equal(t, "excluded task type stays delivered", f.dossier(excludedByType.ID).State, domain.DossierDelivered)

		allowed := deliverWithDraft(f, domain.DossierDraft{
			Owner:    alice.ID,
			TaskType: "docs",
			Tags:     []string{"routine"},
			Intent: domain.IntentDraft{
				Goal:       "Not excluded",
				Acceptance: []domain.Check{{ID: "h1", Kind: domain.CheckHuman, Spec: "review", Required: true}},
			},
		})
		unwrap(f.svc.RecordVerdict(ctx, aliceL3, delegatedApprove(allowed, "allowed-item", grant.ID)))(t)
		equal(t, "non-excluded confirms", f.dossier(allowed.ID).State, domain.DossierConfirmed)
	})

	t.Run("owner denial within 7 days records defect", func(t *testing.T) {
		f := newFixture(t)
		grant := unwrap(f.svc.CreateGrant(ctx, alice, CreateGrantRequest{
			GranteeID: aliceL3.ID, Scope: "acceptance",
		}))(t)
		d := deliverWithDraft(f, domain.DossierDraft{
			Owner: alice.ID,
			Intent: domain.IntentDraft{
				Goal:       "Denial afterwards",
				Acceptance: []domain.Check{{ID: "h1", Kind: domain.CheckHuman, Spec: "review", Required: true}},
			},
		})
		v := unwrap(f.svc.RecordVerdict(ctx, aliceL3, delegatedApprove(d, "approve-deny", grant.ID)))(t)
		equal(t, "confirmed before denial", f.dossier(d.ID).State, domain.DossierConfirmed)

		// Bob cannot deny alice's delegated verdict.
		_, err := f.svc.DenyVerdict(ctx, bob, DenyVerdictRequest{VerdictID: v.ID, Reason: "wrong owner"})
		wantTeamError(t, err, ErrForbidden)

		// Alice denies within the 7-day window.
		f.clock.at = f.clock.at.Add(6 * 24 * time.Hour)
		denied := unwrap(f.svc.DenyVerdict(ctx, alice, DenyVerdictRequest{VerdictID: v.ID, Reason: "needed owner review"}))(t)
		if denied.DeniedAt == nil {
			t.Fatal("expected denied_at set")
		}
		equal(t, "confirmed dossier is not reopened", f.dossier(d.ID).State, domain.DossierConfirmed)
		defects := unwrap(f.svc.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDefectReported}}))(t)
		equal(t, "one defect recorded", len(defects), 1)
		equal(t, "defect reason", defects[0].Detail.ReasonCode, "verdict_denied")
		equal(t, "defect cites verdict", slices.Contains(defects[0].Detail.RelatedIDs, v.ID), true)
	})
}

func TestIrreversibleItemsStayWithOwner(t *testing.T) {
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	aliceL3 := domain.Principal{ID: "alice", Kind: domain.PrincipalL3}
	ctx := t.Context()

	t.Run("every irreversible task type stays with owner", func(t *testing.T) {
		for _, taskType := range []string{"deploy", "migration", "release", "publish", "purchase"} {
			f := newFixture(t)
			grant := unwrap(f.svc.CreateGrant(ctx, alice, CreateGrantRequest{
				GranteeID: aliceL3.ID, Scope: "acceptance",
			}))(t)
			d := deliverWithDraft(f, domain.DossierDraft{
				Owner:    alice.ID,
				TaskType: taskType,
				Intent: domain.IntentDraft{
					Goal: "Run " + taskType,
					Acceptance: []domain.Check{
						{ID: "h1", Kind: domain.CheckHuman, Spec: "owner sign-off", Required: true},
						{ID: "check", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true},
					},
				},
			})
			passProbe(f, d)
			equal(t, "DeriveRisk class for "+taskType, domain.DeriveRisk(d, false).Class, domain.RiskIrreversible)

			_, err := f.svc.RecordVerdict(ctx, aliceL3, delegatedApprove(d, "approve-"+taskType, grant.ID))
			wantTeamError(t, err, ErrForbidden)
			equal(t, taskType+" stays delivered", f.dossier(d.ID).State, domain.DossierDelivered)

			// Alice herself can approve and confirm it.
			unwrap(f.svc.RecordVerdict(ctx, alice, verdict(d, "owner-approve-"+taskType, domain.DecisionApprove)))(t)
			equal(t, taskType+" confirmed by owner", f.dossier(d.ID).State, domain.DossierConfirmed)
		}
	})

	t.Run("authorization and irreversible-risk Asks stay with owner", func(t *testing.T) {
		for _, kind := range []domain.AskKind{domain.AskAuthorization, domain.AskIrreversibleRisk} {
			f := newFixture(t)
			grant := unwrap(f.svc.CreateGrant(ctx, alice, CreateGrantRequest{
				GranteeID: aliceL3.ID, Scope: "acceptance",
			}))(t)
			d := deliverWithDraft(f, domain.DossierDraft{
				Owner: alice.ID,
				Intent: domain.IntentDraft{
					Goal:       "Guarded by " + string(kind),
					Acceptance: []domain.Check{{ID: "h1", Kind: domain.CheckHuman, Spec: "owner sign-off", Required: true}},
				},
			})
			ask := unwrap(f.svc.OpenAsk(ctx, alice, AskRequest{
				Kind: kind, DossierIDs: []domain.ID{d.ID}, Question: "Authorize action?",
				Options: []string{"approve", "reject"}, TimeoutDefault: domain.TimeoutKeepWaiting,
			}))(t)

			// L3 cannot answer the Ask directly.
			_, err := f.svc.AnswerAsk(ctx, aliceL3, AskAnswer{AskID: ask.ID, Option: "approve"})
			wantTeamError(t, err, ErrForbidden)

			// L3 cannot record a verdict citing the Ask.
			reqWithAsk := delegatedApprove(d, "with-ask-"+string(kind), grant.ID)
			reqWithAsk.AskID = &ask.ID
			_, err = f.svc.RecordVerdict(ctx, aliceL3, reqWithAsk)
			wantTeamError(t, err, ErrForbidden)

			// L3 cannot bypass the open Ask with an unsolicited delegated approval.
			_, err = f.svc.RecordVerdict(ctx, aliceL3, delegatedApprove(d, "bypass-ask-"+string(kind), grant.ID))
			wantTeamError(t, err, ErrForbidden)
			equal(t, "stays delivered while "+string(kind)+" open", f.dossier(d.ID).State, domain.DossierDelivered)

			// Alice answers the Ask.
			answered := unwrap(f.svc.AnswerAsk(ctx, alice, AskAnswer{AskID: ask.ID, Option: "approve"}))(t)
			equal(t, "ask answered by owner", answered.State, domain.AskAnswered)
		}
	})
}

func TestDelegatedApprovalIsRecordedAsSupervisor(t *testing.T) {
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	aliceL3 := domain.Principal{ID: "alice", Kind: domain.PrincipalL3}
	ctx := t.Context()

	f := newFixture(t)
	grant := unwrap(f.svc.CreateGrant(ctx, alice, CreateGrantRequest{
		GranteeID: aliceL3.ID, Scope: "acceptance",
	}))(t)
	d := deliverWithDraft(f, domain.DossierDraft{
		Owner: alice.ID,
		Intent: domain.IntentDraft{
			Goal:       "Supervisor acceptance record",
			Acceptance: []domain.Check{{ID: "h1", Kind: domain.CheckHuman, Spec: "sign-off", Required: true}},
		},
	})

	v := unwrap(f.svc.RecordVerdict(ctx, aliceL3, delegatedApprove(d, "supervisor-approve", grant.ID)))(t)
	equal(t, "provenance", v.Provenance, domain.VerdictL3Delegated)
	equal(t, "principal", v.Principal, aliceL3)
	if v.OnBehalfOf == nil || *v.OnBehalfOf != alice.ID {
		t.Fatalf("on_behalf_of = %v, want %s", v.OnBehalfOf, alice.ID)
	}
	equal(t, "grant_ref", v.GrantRef, string(grant.ID))

	// Audit trail: verdict recorded without human_intervention, confirmation evidence cites verdict and grant.
	rows := unwrap(f.svc.Audit(ctx, store.AuditFilter{DossierID: &d.ID}))(t)
	var sawVerdict, sawConfirm bool
	for _, row := range rows {
		switch row.Kind {
		case domain.EventVerdictRecorded:
			if row.EntityID == v.ID {
				sawVerdict = true
				equal(t, "verdict actor is L3", row.Actor, aliceL3)
				equal(t, "no human_intervention on verdict", row.Detail.HumanIntervention, false)
			}
		case domain.EventDossierStateChanged:
			if row.Detail.ReasonCode == "acceptance_satisfied" {
				sawConfirm = true
				equal(t, "confirm actor is L3", row.Actor, aliceL3)
				equal(t, "no human_intervention on confirm", row.Detail.HumanIntervention, false)
				equal(t, "confirm evidence cites verdict", slices.Contains(row.Detail.RelatedIDs, v.ID), true)
				equal(t, "confirm evidence cites grant", slices.Contains(row.Detail.RelatedIDs, grant.ID), true)
			}
		}
	}
	equal(t, "saw verdict event", sawVerdict, true)
	equal(t, "saw confirm event", sawConfirm, true)

	// Item view shows L3 provenance, principal, and grant.
	view := unwrap(f.svc.DossierView(ctx, d.ID))(t)
	equal(t, "item view state", view.Dossier.State, domain.DossierConfirmed)
	equal(t, "item view verdict count, with that of the reviewer", len(view.Verdicts), 2)
	equal(t, "item view provenance", view.Verdicts[1].Provenance, domain.VerdictL3Delegated)
	equal(t, "item view principal", view.Verdicts[1].Principal, aliceL3)
	equal(t, "item view grant_ref", view.Verdicts[1].GrantRef, string(grant.ID))

	// Daily digest includes the delegated approval for alice when a notifier is configured.
	f.svc.(*service).cfg.Notifier = func(context.Context, domain.InboxTier, string) (bool, string, error) {
		return true, "", nil
	}
	check(t, f.svc.Sweep(ctx))
	digests := unwrap(f.svc.Digests(ctx, domain.DigestRelayedDaily))(t)
	equal(t, "one daily digest", len(digests), 1)
	equal(t, "digest addressee", digests[0].Addressee, alice.ID)
	equal(t, "digest item count", digests[0].ItemCount, 1)

	digestEvents := unwrap(f.svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventDigestRelayedSent}}))(t)
	equal(t, "one digest event", len(digestEvents), 1)
	equal(t, "digest cites verdict", slices.Contains(digestEvents[0].Detail.RelatedIDs, v.ID), true)

	// TeamView lists the delegated verdict with grant ref and 7-day deny eligibility.
	team := unwrap(f.svc.TeamView(ctx, TeamFilter{MemberID: &alice.ID, DossierID: &d.ID}))(t)
	equal(t, "team relayed verdicts", len(team.RelayedVerdicts.Items), 1)
	equal(t, "team verdict provenance", team.RelayedVerdicts.Items[0].Provenance, domain.VerdictL3Delegated)
	equal(t, "team verdict grant_ref", team.RelayedVerdicts.Items[0].GrantRef, string(grant.ID))
	equal(t, "team verdict deny eligible", team.RelayedVerdicts.Items[0].DenyEligible, true)
}

func TestItemCreatedByL3BelongsToItsHuman(t *testing.T) {
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	aliceL3 := domain.Principal{ID: "alice", Kind: domain.PrincipalL3}
	unregisteredL3 := domain.Principal{ID: "unregistered-l3", Kind: domain.PrincipalL3}
	ctx := t.Context()

	f := newFixture(t)
	unwrap(f.svc.IssueToken(ctx, alice, IssueTokenRequest{
		Principal: aliceL3,
		Owner:     alice.ID,
		TokenHash: domain.SHA256Hex([]byte("alice-l3-token")),
	}))(t)

	// L3 with a registered token owner gets its human owner regardless of draft.Owner.
	fromL3 := unwrap(f.svc.CreateDossier(ctx, aliceL3, domain.DossierDraft{
		KRID:   f.kr.ID,
		Owner:  aliceL3.ID,
		Intent: domain.IntentDraft{Goal: "Created by L3 with L3 owner"},
	}))(t)
	equal(t, "l3 item owner is token owner", fromL3.Owner, alice.ID)

	fromL3Override := unwrap(f.svc.CreateDossier(ctx, aliceL3, domain.DossierDraft{
		KRID:   f.kr.ID,
		Owner:  bob.ID,
		Intent: domain.IntentDraft{Goal: "Created by L3 with other owner"},
	}))(t)
	equal(t, "l3 item owner overrides requested owner", fromL3Override.Owner, alice.ID)

	// L3 without a registered token keeps the requested owner.
	fromUnregistered := unwrap(f.svc.CreateDossier(ctx, unregisteredL3, domain.DossierDraft{
		KRID:   f.kr.ID,
		Owner:  unregisteredL3.ID,
		Intent: domain.IntentDraft{Goal: "Created by unregistered L3"},
	}))(t)
	equal(t, "unregistered l3 keeps requested owner", fromUnregistered.Owner, unregisteredL3.ID)

	// Human creator keeps the requested owner.
	fromHuman := unwrap(f.svc.CreateDossier(ctx, bob, domain.DossierDraft{
		KRID:   f.kr.ID,
		Owner:  bob.ID,
		Intent: domain.IntentDraft{Goal: "Created by human"},
	}))(t)
	equal(t, "human item keeps requested owner", fromHuman.Owner, bob.ID)
}

func TestAcceptanceGrantCoversItemsOwnedByItsGrantee(t *testing.T) {
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	aliceL3 := domain.Principal{ID: "alice", Kind: domain.PrincipalL3}
	bobL3 := domain.Principal{ID: "bob", Kind: domain.PrincipalL3}
	ctx := t.Context()

	f := newFixture(t)
	grant := unwrap(f.svc.CreateGrant(ctx, alice, CreateGrantRequest{
		GranteeID: aliceL3.ID,
		Scope:     "acceptance",
	}))(t)

	// Older item stored with the grantee L3 as owner is closed by the delegated approval.
	granteeOwned := f.deliver(unwrap(f.svc.CreateDossier(ctx, aliceL3, domain.DossierDraft{
		KRID:  f.kr.ID,
		Owner: aliceL3.ID,
		Intent: domain.IntentDraft{
			Goal:       "Older item owned by grantee L3",
			Acceptance: []domain.Check{{ID: "h1", Kind: domain.CheckHuman, Spec: "owner sign-off", Required: true}},
		},
	}))(t))
	unwrap(f.svc.RecordVerdict(ctx, aliceL3, delegatedApprove(granteeOwned, "approve-grantee-owned", grant.ID)))(t)
	equal(t, "grantee-owned item confirmed", f.dossier(granteeOwned.ID).State, domain.DossierConfirmed)

	// Item owned by another L3 is refused.
	otherL3Owned := f.deliver(unwrap(f.svc.CreateDossier(ctx, bobL3, domain.DossierDraft{
		KRID:  f.kr.ID,
		Owner: bobL3.ID,
		Intent: domain.IntentDraft{
			Goal:       "Item owned by another L3",
			Acceptance: []domain.Check{{ID: "h1", Kind: domain.CheckHuman, Spec: "owner sign-off", Required: true}},
		},
	}))(t))
	_, err := f.svc.RecordVerdict(ctx, aliceL3, delegatedApprove(otherL3Owned, "approve-other-l3", grant.ID))
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("other L3 item error = %v, want ErrForbidden", err)
	}

	// Item owned by another person is refused.
	otherHumanOwned := deliverWithDraft(f, domain.DossierDraft{
		Owner: bob.ID,
		Intent: domain.IntentDraft{
			Goal:       "Item owned by another human",
			Acceptance: []domain.Check{{ID: "h1", Kind: domain.CheckHuman, Spec: "owner sign-off", Required: true}},
		},
	})
	_, err = f.svc.RecordVerdict(ctx, aliceL3, delegatedApprove(otherHumanOwned, "approve-other-human", grant.ID))
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("other human item error = %v, want ErrForbidden", err)
	}
}

func TestDelegatedApprovalWithoutApplicableGrantGuidesSupervisor(t *testing.T) {
	f := newFixture(t)
	d := f.deliver(f.create())
	_, err := f.svc.RecordVerdict(t.Context(), teamL3, delegatedApprove(d, "approve-no-grant", ""))
	wantTeamError(t, err, ErrForbidden)
	const guidance = "ask the owner for an applicable acceptance grant or direct approval"
	if !strings.Contains(err.Error(), guidance) {
		t.Errorf("refusal = %q, want %q", err, guidance)
	}
}

func TestRefusedDelegatedVerdictNamesReason(t *testing.T) {
	ctx := t.Context()
	f := newFixture(t)
	grant := func(grantee domain.ID, scope string) domain.ID {
		return unwrap(f.svc.CreateGrant(ctx, owner, CreateGrantRequest{GranteeID: grantee, Scope: scope}))(t).ID
	}
	d := f.deliver(f.create())
	irreversible := deliverWithDraft(f, domain.DossierDraft{Owner: owner.ID, TaskType: "deploy"})
	asked := deliverWithDraft(f, domain.DossierDraft{Owner: owner.ID})
	ask := unwrap(f.svc.OpenAsk(ctx, owner, AskRequest{
		Kind: domain.AskAuthorization, DossierIDs: []domain.ID{asked.ID}, Question: "Authorize action?",
		Options: []string{"approve", "reject"}, TimeoutDefault: domain.TimeoutKeepWaiting,
	}))(t)
	own, ended, other := grant(teamL3.ID, "acceptance"), grant(teamL3.ID, "acceptance"), grant("bob", "acceptance")
	check(t, f.svc.RevokeGrant(ctx, owner, ended))
	endedOther := grant("bob", "verdict:reject")
	check(t, f.svc.RevokeGrant(ctx, owner, endedOther))

	const notHeld = "the grant is unknown or covers another supervisor; pass one that the owner of the item gave to yours"
	for _, tc := range []struct {
		name  string
		item  domain.Dossier
		grant domain.ID
		ask   *domain.ID
		want  string
	}{
		{"with ask", asked, own, &ask.ID, "--ask does not go with --provenance l3-delegated; leave it out, and answer the question with teuet ask answer"},
		{"no grant covers the item", irreversible, "", nil, "no grant of the owner covers this verdict"},
		{"unknown grant", d, "no-such-grant", nil, notHeld},
		{"grant of somebody else", d, other, nil, notHeld},
		{"ended grant of somebody else", d, endedOther, nil, notHeld},
		{"ended grant", d, ended, nil, "the grant has ended"},
		{"other decision", d, grant(teamL3.ID, "verdict:reject"), nil, "the grant does not cover this decision"},
		{"irreversible item", irreversible, own, nil, "the item is irreversible; only the owner approves it"},
		{"open question of the owner", asked, own, nil, "an open question that only the owner answers"},
	} {
		req := delegatedApprove(tc.item, tc.name, tc.grant)
		req.AskID = tc.ask
		_, err := f.svc.RecordVerdict(ctx, teamL3, req)
		wantTeamError(t, err, ErrForbidden)
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, err, tc.want)
		}
	}
	refused := unwrap(f.svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventVerdictRejectedProvenance}}))(t)
	equal(t, "every refusal is audited", len(refused), 9)
}
