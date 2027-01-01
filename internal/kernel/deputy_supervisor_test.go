package kernel

import (
	"errors"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// TestDeputyDecidesOnlyInPerson covers that the deputy's authority does not pass to the deputy's
// supervisor session, which holds the deputy's own credential.
func TestDeputyDecidesOnlyInPerson(t *testing.T) {
	ff, d, _ := confirmPostMergeItem(t)
	ctx := t.Context()
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	unwrap(ff.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: owner.ID, DeputyID: ptr(bob.ID)}))(t)
	proof := domain.SHA256Hex([]byte("bob-supervisor-session"))
	lease := unwrap(ff.svc.SwitchL3(ctx, bob, L3SwitchRequest{
		Mode: domain.L3Manual, Runtime: "alpha", ExpectedEpoch: new(int64(0)), ProofHash: proof,
	}))(t)

	req := ReopenRequest{DossierID: d.ID, Reason: "broken", Evidence: []string{"file.go:1"}}
	if _, err := ff.svc.ReopenDossier(WithL3Session(ctx, lease.Epoch, proof), bob, req); !errors.Is(err, ErrForbidden) {
		t.Fatalf("another member's supervisor reopen err = %v, want ErrForbidden", err)
	}
	reopened := unwrap(ff.svc.ReopenDossier(ctx, owner, req))(t)
	equal(t, "owner reopened in person", reopened.State, domain.DossierRunning)
}
