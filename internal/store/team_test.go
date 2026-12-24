package store

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestTeamRecords(t *testing.T) {
	testLedgerDialects(t, func(t *testing.T, open func() TeamDatabase) {
		ctx := t.Context()
		db := open()
		dossier := makeDossier("team-dossier")
		insertDossiers(t, db, dossier)

		l3 := domain.Principal{ID: "l3-1", Kind: domain.PrincipalL3}
		later := testTime.Add(time.Hour)
		token := domain.PrincipalToken{
			ID: "token-a", Principal: l3, Owner: testActor.ID, TokenHash: testHash("b"),
			Scope: domain.TokenScope{HeadlessL3: true}, CreatedBy: testActor, CreatedAt: testTime, ExpiresAt: &later,
		}
		otherToken := domain.PrincipalToken{
			ID: "token-b", Principal: testActor, Owner: "human-2", TokenHash: testHash("c"),
			Scope: domain.TokenScope{InviteOnly: true}, CreatedBy: testActor, CreatedAt: testTime,
		}
		member := domain.TeamMember{ID: testActor.ID, JoinedAt: testTime, UpdatedAt: testTime}
		grant := domain.AuthorizationGrant{
			ID: "grant-a", HumanID: testActor.ID, GranteeID: l3.ID, Scope: "approve",
			Repos: []domain.ID{"repo-a"}, CreatedAt: testTime, ExpiresAt: &later,
		}
		artifact := domain.Artifact{
			SHA256: testHash("d"), Type: domain.ArtifactPatch, SchemaVer: 1, CASRef: "test/object", SecretScan: domain.ScanClean,
		}
		relayed := domain.Verdict{
			ID: "verdict-a", ArtifactSHA256: artifact.SHA256, DossierID: dossier.ID, IntentRev: dossier.Intent.Rev,
			Decision: domain.DecisionApprove, Reason: "Verified approval", Provenance: domain.VerdictHumanRelayed,
			Principal: l3, OnBehalfOf: &testActor.ID, SourceMsgID: "message-1", Quote: "Approved",
			IdempotencyKey: "relayed", CreatedAt: testTime,
		}
		delegated := relayed
		delegated.ID, delegated.IdempotencyKey, delegated.Provenance = "verdict-b", "delegated", domain.VerdictL3Delegated
		delegated.GrantRef, delegated.OnBehalfOf, delegated.SourceMsgID, delegated.Quote = string(grant.ID), nil, "", ""
		steer := domain.Steer{
			ID: "steer-a", DossierID: dossier.ID, Author: l3, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo,
			Disposition: domain.SteerApplied, CreatedAt: testTime, Live: true,
		}
		// IDs are random: the later message may well have the lower one.
		laterSteer := steer
		laterSteer.ID, laterSteer.CreatedAt = "steer-0", testTime.Add(time.Second)
		issued := event("token-issue", domain.EventTokenIssued, domain.EntityToken, token.ID)
		must(t, db.Update(ctx, func(tx Tx) error {
			must(t, tx.InsertToken(ctx, token, issued))
			must(t, tx.InsertToken(ctx, token, issued))
			must(t, tx.InsertToken(ctx, otherToken, event("invite-issue", domain.EventTokenIssued, domain.EntityToken, otherToken.ID)))
			must(t, tx.UpsertTeamMember(ctx, member, event("member-join", domain.EventMemberJoined, domain.EntityMember, member.ID)))
			must(t, tx.InsertGrant(ctx, grant, event("grant-create", domain.EventGrantCreated, domain.EntityGrant, grant.ID)))
			must(t, tx.InsertArtifact(ctx, artifact, event("add-artifact", domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(artifact.SHA256))))
			for _, verdict := range []domain.Verdict{delegated, relayed} {
				e := event(verdict.ID+"-record", domain.EventVerdictRecorded, domain.EntityVerdict, verdict.ID)
				must(t, tx.InsertVerdict(ctx, verdict, e))
			}
			must(t, tx.InsertSteer(ctx, laterSteer, event("add-later-steer", domain.EventSteerApplied, domain.EntitySteer, laterSteer.ID)))
			return tx.InsertSteer(ctx, steer, event("add-steer", domain.EventSteerApplied, domain.EntitySteer, steer.ID))
		}))

		initial := readEvents(t, db)
		must(t, db.View(ctx, func(r Reader) error {
			checkValue(t, token, r.TokenByHash, ctx, token.TokenHash)
			checkValue(t, []domain.PrincipalToken{token, otherToken}, r.Tokens, ctx, nil)
			checkValue(t, []domain.PrincipalToken{token}, r.Tokens, ctx, &token.Owner)
			checkValue(t, []domain.AuthorizationGrant{grant}, r.Grants, ctx, &l3.ID)
			checkValue(t, []domain.AuthorizationGrant{}, r.Grants, ctx, &testActor.ID)
			verdicts, err := r.AllVerdicts(ctx)
			must(t, err)
			equal(t, verdicts, []domain.Verdict{relayed, delegated})
			steers, err := r.AllSteers(ctx)
			must(t, err)
			equal(t, steers, []domain.Steer{laterSteer, steer})
			checkValue(t, []domain.Steer{steer, laterSteer}, r.Steers, ctx, dossier.ID)
			checkValue(t, []domain.Steer{steer, laterSteer}, r.PendingLiveMessages, ctx, dossier.ID)

			profile, err := r.TeamMember(ctx, member.ID)
			must(t, err)
			equal(t, profile.Timezone, "UTC")
			equal(t, string(profile.NotificationPrefs), "{}")
			equal(t, string(profile.AuthorizationPrefs), "{}")
			_, err = r.TokenByHash(ctx, testHash("a"))
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("missing token returned %v", err)
			}
			return nil
		}))

		duplicate := otherToken
		duplicate.TokenHash = token.TokenHash
		duplicate.ID = "duplicate"
		revoked := event("token-revoke", domain.EventTokenRevoked, domain.EntityToken, token.ID)
		err := db.Update(ctx, func(tx Tx) error {
			must(t, tx.RevokeToken(ctx, token.ID, later, revoked))
			// An ignored uniqueness failure still poisons the transaction.
			_ = tx.InsertToken(ctx, duplicate, event("duplicate-issue", domain.EventTokenIssued, domain.EntityToken, duplicate.ID))
			return nil
		})
		if !errors.Is(err, ErrConflict) {
			t.Fatalf("duplicate hash returned %v", err)
		}
		equal(t, readEvents(t, db), initial)
		equal(t, readValue(t, db, func(r Reader) (domain.PrincipalToken, error) { return r.Token(ctx, token.ID) }), token)

		member.Timezone, member.DeputyID, member.HeadlessL3, member.UpdatedAt = "Europe/Paris", &otherToken.Owner, true, later
		member.NotificationPrefs = json.RawMessage(`{"digest":true}`)
		member.AuthorizationPrefs = json.RawMessage(`{"allow":false}`)
		updated := event("member-update", domain.EventMemberUpdated, domain.EntityMember, member.ID)
		checked := event("verdict-check", domain.EventVerdictRecorded, domain.EntityVerdict, relayed.ID)
		denied := event("verdict-deny", domain.EventVerdictDenied, domain.EntityVerdict, delegated.ID)
		must(t, db.Update(ctx, func(tx Tx) error {
			must(t, tx.RevokeToken(ctx, token.ID, later, revoked))
			must(t, tx.RevokeGrant(ctx, grant.ID, later, event("grant-revoke", domain.EventGrantRevoked, domain.EntityGrant, grant.ID)))
			must(t, tx.UpsertTeamMember(ctx, member, updated))
			must(t, tx.UpsertTeamMember(ctx, member, updated))
			must(t, tx.MarkVerdictSpotChecked(ctx, relayed.ID, checked))
			return tx.DenyVerdict(ctx, delegated.ID, later, denied)
		}))
		after := readEvents(t, db)
		equal(t, len(after), len(initial)+5)
		for _, change := range []func(Tx) error{
			func(tx Tx) error { return tx.RevokeToken(ctx, token.ID, later.Add(time.Second), revoked) },
			func(tx Tx) error { return tx.DenyVerdict(ctx, delegated.ID, later.Add(time.Second), denied) },
			func(tx Tx) error {
				return tx.MarkVerdictSpotChecked(ctx, delegated.ID, event("delegated-check", domain.EventVerdictRecorded, domain.EntityVerdict, delegated.ID))
			},
		} {
			if err := db.Update(ctx, change); !errors.Is(err, ErrConflict) {
				t.Fatalf("invalid transition returned %v", err)
			}
		}
		equal(t, readEvents(t, db), after)
		token.RevokedAt, grant.RevokedAt, relayed.SpotChecked, delegated.DeniedAt = &later, &later, true, &later
		must(t, db.Close())
		db = open()
		must(t, db.View(ctx, func(r Reader) error {
			checkValue(t, token, r.Token, ctx, token.ID)
			checkValue(t, grant, r.Grant, ctx, grant.ID)
			checkValue(t, relayed, r.Verdict, ctx, relayed.ID)
			checkValue(t, delegated, r.Verdict, ctx, delegated.ID)
			members, err := r.TeamMembers(ctx)
			must(t, err)
			equal(t, members, []domain.TeamMember{member})
			return nil
		}))
	})
}
