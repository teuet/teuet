package kernel

import (
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

var bobSupervisor = domain.Principal{ID: "bob-l3", Kind: domain.PrincipalL3}

// aliceLanding is a confirmed item of alice, landed as commit, in a space with bob and a supervisor of bob.
func aliceLanding(t *testing.T) (*fleetFixture, domain.Dossier, string) {
	t.Helper()
	ff, _, _ := confirmPostMergeItem(t)
	// The post-merge item passes, so that alice's landing is the only one in question.
	ff.branchChecks(landedCommit, domain.VerificationPass)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	put(&ff.db.tx.tokens, "bob-l3", domain.PrincipalToken{ID: "bob-l3", Principal: bobSupervisor, Owner: bobMember.ID, CreatedAt: ff.clock.at})
	commit := strings.Repeat("b", 40)
	return ff, ff.landOther(alice, commit), commit
}

// reportAs reports the checks of commit with the credential of actor.
func (ff *fleetFixture) reportAs(actor domain.Principal, commit string, result domain.VerificationResult) BranchChecksResult {
	ff.t.Helper()
	ff.clock.at = ff.clock.at.Add(time.Second)
	req := BranchChecksRequest{RepoID: "repo-1", Commit: commit, Result: result}
	if result == domain.VerificationFail {
		req.FailedChecks = []domain.PublicationCheckFailure{{Name: "race", Summary: "failed"}}
	}
	return unwrap(ff.svc.ReportBranchChecks(ff.t.Context(), actor, req))(ff.t)
}

func TestBranchFailureOfAnotherMemberDoesNotReopen(t *testing.T) {
	for name, actor := range map[string]domain.Principal{"person": bobMember, "supervisor": bobSupervisor} {
		t.Run(name, func(t *testing.T) {
			ff, d, commit := aliceLanding(t)
			res := ff.reportAs(actor, commit, domain.VerificationFail)
			equal(t, "recorded", res.Recorded, true)
			equal(t, "sent back", res.SentBack, "")
			equal(t, "state", ff.dossier(d.ID).State, domain.DossierConfirmed)
			equal(t, "intent", ff.dossier(d.ID).Intent.Rev, d.Intent.Rev)
			notices := ff.branchNotices()
			if len(notices) != 1 || !strings.HasSuffix(notices[0].RootCauseKey, ":alice") {
				t.Fatalf("notices = %+v, want one for alice", notices)
			}
			events := len(ff.branchEvents())
			equal(t, "repeat recorded", ff.reportAs(actor, commit, domain.VerificationFail).Recorded, false)
			equal(t, "events of a repeat", len(ff.branchEvents()), events)

			// bob's report does not stand in the way of alice's.
			alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
			equal(t, "alice sends back", ff.reportAs(alice, commit, domain.VerificationFail).SentBack, d.ID)
			equal(t, "state after alice", ff.dossier(d.ID).State, domain.DossierRunning)
		})
	}
}

func TestBranchPassOfAnotherMemberDoesNotSettle(t *testing.T) {
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	for name, later := range map[string]bool{"same commit": false, "bob's later commit": true} {
		t.Run(name, func(t *testing.T) {
			ff, d, commit := aliceLanding(t)
			equal(t, "sent back", ff.reportAs(alice, commit, domain.VerificationFail).SentBack, d.ID)
			passed := commit
			if later {
				passed = strings.Repeat("c", 40)
				ff.landOther(bobMember, passed)
			}
			res := ff.reportAs(bobSupervisor, passed, domain.VerificationPass)
			equal(t, "recorded", res.Recorded, true)
			equal(t, "state", ff.dossier(d.ID).State, domain.DossierRunning)
			equal(t, "notices: the failure and the pass", len(ff.branchNotices()), 2)
			equal(t, "repeat recorded", ff.reportAs(bobSupervisor, passed, domain.VerificationPass).Recorded, false)

			// alice's pass of the same commit is news, and settles her failure.
			equal(t, "alice recorded", ff.reportAs(alice, passed, domain.VerificationPass).Recorded, true)
			equal(t, "state after alice", ff.dossier(d.ID).State, domain.DossierConfirmed)
			equal(t, "notices after alice", len(ff.branchNotices()), 0)
		})
	}
}

func TestBranchPassOfAnotherMemberDoesNotHideAFailure(t *testing.T) {
	ff, d, commit := aliceLanding(t)
	ff.reportAs(bobMember, commit, domain.VerificationPass)
	later := strings.Repeat("c", 40)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	ff.landOther(alice, later)
	ff.reportAs(bobMember, later, domain.VerificationPass)
	equal(t, "sent back", ff.reportAs(alice, commit, domain.VerificationFail).SentBack, d.ID)
}

// A CI that reports the whole branch with one member's credential narrows the suspects with every
// pass, also with one of another member's landing.
func TestBranchPassOfAnotherLandingNarrowsOwnFailure(t *testing.T) {
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	aliceSupervisor := domain.Principal{ID: "alice-l3", Kind: domain.PrincipalL3}
	for name, actor := range map[string]domain.Principal{"person": alice, "supervisor": aliceSupervisor} {
		t.Run(name, func(t *testing.T) {
			ff, _, _ := aliceLanding(t)
			put(&ff.db.tx.tokens, "alice-l3", domain.PrincipalToken{ID: "alice-l3", Principal: aliceSupervisor, Owner: alice.ID, CreatedAt: ff.clock.at})
			other, own := strings.Repeat("c", 40), strings.Repeat("d", 40)
			ff.landOther(bobMember, other)
			d := ff.landOther(alice, own)
			// Somebody else reporting the same pass first does not make this one a repeat.
			ff.reportAs(domain.Principal{ID: "carol", Kind: domain.PrincipalHuman}, other, domain.VerificationPass)
			equal(t, "recorded", ff.reportAs(actor, other, domain.VerificationPass).Recorded, true)
			equal(t, "repeat recorded", ff.reportAs(actor, other, domain.VerificationPass).Recorded, false)
			equal(t, "sent back", ff.reportAs(actor, own, domain.VerificationFail).SentBack, d.ID)
		})
	}
}
