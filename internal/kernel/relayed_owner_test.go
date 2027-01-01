package kernel

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestRelayedVerdictNeedsAMemberWhoMayDecide(t *testing.T) {
	ctx := t.Context()
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	sup := domain.Principal{ID: owner.ID, Kind: domain.PrincipalL3}

	for _, tc := range []struct {
		name     string
		grant    string // scope of the owner's grant to bob, if any
		decision domain.Decision
		allowed  bool
	}{
		{"approval without a grant", "", domain.DecisionApprove, false},
		{"send back without a grant", "", domain.DecisionReject, false},
		{"approval under a verdict grant", "verdict", domain.DecisionApprove, false},
		{"approval under an acceptance grant", "acceptance", domain.DecisionApprove, true},
		{"send back under its verdict grant", "verdict:reject", domain.DecisionReject, true},
		{"send back under a grant for another decision", "verdict:modify", domain.DecisionReject, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.svc.(*service).cfg.VerifyMessage = func(context.Context, domain.ID, string, string, time.Time) (bool, error) {
				return true, nil
			}
			d := f.deliver(f.create())
			if tc.grant != "" {
				unwrap(f.svc.CreateGrant(ctx, owner, CreateGrantRequest{GranteeID: bob.ID, Scope: tc.grant}))(t)
			}
			before := len(unwrap(f.db.tx.Verdicts(ctx, d.ID))(t))
			_, err := f.svc.RecordVerdict(ctx, sup, VerdictRequest{
				DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: d.Delivery.ArtifactSHA256,
				Decision: tc.decision, Provenance: domain.VerdictHumanRelayed,
				OnBehalfOf: &bob.ID, SourceMsgID: "msg-bob", Quote: "My decision.", IdempotencyKey: "relay",
			})
			if tc.allowed {
				check(t, err)
				return
			}
			if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "bob may not give this verdict") {
				t.Fatalf("err = %v, want a refusal of bob", err)
			}
			equal(t, "item unchanged", f.dossier(d.ID).State, domain.DossierDelivered)
			equal(t, "verdicts", len(unwrap(f.db.tx.Verdicts(ctx, d.ID))(t)), before)
		})
	}
}
