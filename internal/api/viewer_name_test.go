package api

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

func TestViewerInAnotherMembersName(t *testing.T) {
	ctx := t.Context()
	f := newChangeFixture(t, false)
	carol := domain.Principal{ID: "carol", Kind: domain.PrincipalHuman}
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	mint := func(actor domain.Principal, name domain.ID) (string, error) {
		raw, hash, err := GenerateToken()
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.svc.IssueToken(ctx, actor, kernel.IssueTokenRequest{
			Principal: domain.Principal{ID: name, Kind: domain.PrincipalViewer}, Owner: name, TokenHash: hash,
		})
		return raw, err
	}
	for _, p := range []domain.Principal{carol, bob} {
		_, hash, err := GenerateToken()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.IssueToken(ctx, p, kernel.IssueTokenRequest{Principal: p, Owner: p.ID, TokenHash: hash}); err != nil {
			t.Fatal(err)
		}
	}
	d, err := f.svc.CreateDossier(ctx, carol, domain.DossierDraft{KRID: f.kr.ID, Owner: carol.ID, Intent: domain.IntentDraft{Goal: "Carol private work"}})
	if err != nil {
		t.Fatal(err)
	}
	const secret = "SECRET-QUESTION-of-carol"
	if _, err := f.svc.OpenAsk(ctx, carol, kernel.AskRequest{Kind: domain.AskProductTradeoff, DossierIDs: []domain.ID{d.ID},
		Question: secret, Options: []string{"opt-x", "opt-y"}}); err != nil {
		t.Fatal(err)
	}

	if _, err := mint(bob, carol.ID); !errors.Is(err, kernel.ErrForbidden) {
		t.Errorf("bob mints a viewer in carol's name: %v, want forbidden", err)
	}
	if _, err := mint(bob, changeOwner.ID); !errors.Is(err, kernel.ErrForbidden) {
		t.Errorf("bob mints a viewer in the space owner's name: %v, want forbidden", err)
	}
	if _, err := mint(bob, "lobby-screen"); !errors.Is(err, kernel.ErrForbidden) {
		t.Errorf("bob mints a viewer in a name nobody has joined: %v, want forbidden", err)
	}
	for _, tc := range []struct {
		by   domain.Principal
		name domain.ID
	}{{bob, bob.ID}, {changeOwner, "lobby-screen"}} {
		if _, err := mint(tc.by, tc.name); err != nil {
			t.Errorf("%s mints a viewer for %s: %v", tc.by.ID, tc.name, err)
		}
	}

	h := f.handler(t)
	for _, by := range []domain.Principal{carol, changeOwner} {
		raw, err := mint(by, carol.ID)
		if err != nil {
			t.Fatalf("%s mints a viewer for carol: %v", by.ID, err)
		}
		res := hit(h, http.MethodGet, "/api/v1/views/attention", raw, "")
		if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), secret) {
			t.Errorf("carol's viewer made by %s: HTTP %d %s, want her question", by.ID, res.Code, res.Body)
		}
	}

	// The space owner's supervisor is not the owner in person.
	const proof = browserTestProof
	lease, err := f.svc.SwitchL3(ctx, changeOwner, kernel.L3SwitchRequest{
		Mode: domain.L3Manual, Runtime: "local", ExpectedEpoch: new(int64(0)), ProofHash: TokenHash(proof),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx = kernel.WithL3Session(ctx, lease.Epoch, TokenHash(proof))
	if _, err := mint(changeOwner, carol.ID); !errors.Is(err, kernel.ErrForbidden) {
		t.Errorf("the owner's supervisor mints a viewer in carol's name: %v, want forbidden", err)
	}
}
