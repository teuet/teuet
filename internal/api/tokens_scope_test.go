package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

// A member lists only their own credentials; the space owner in person lists anyone's.
func TestTokenListIsScopedToTheMember(t *testing.T) {
	f := newChangeFixture(t, false)
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	bobRaw, bobHash, err := GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.IssueToken(t.Context(), bob, kernel.IssueTokenRequest{Principal: bob, Owner: bob.ID, TokenHash: bobHash}); err != nil {
		t.Fatal(err)
	}
	h := f.handler(t)

	for _, tc := range []struct {
		name, token, query string
		owners             []domain.ID // nil means refused
	}{
		{"member, another member", bobRaw, "?owner=alice", nil},
		{"member, own", bobRaw, "?owner=bob", []domain.ID{"bob"}},
		{"member, unfiltered", bobRaw, "", []domain.ID{"bob"}},
		{"space owner, another member", f.ownerRaw, "?owner=bob", []domain.ID{"bob"}},
		{"space owner, unfiltered", f.ownerRaw, "", []domain.ID{"alice", "bob", "viewer-1"}},
	} {
		res := hit(h, http.MethodGet, "/api/v1/tokens"+tc.query, tc.token, "")
		if tc.owners == nil {
			if res.Code != http.StatusForbidden {
				t.Errorf("%s: HTTP %d, want 403: %s", tc.name, res.Code, res.Body)
			}
			continue
		}
		var tokens []domain.PrincipalToken
		if err := json.Unmarshal(res.Body.Bytes(), &tokens); res.Code != http.StatusOK || err != nil {
			t.Fatalf("%s: HTTP %d, %v: %s", tc.name, res.Code, err, res.Body)
		}
		var owners []domain.ID
		for _, token := range tokens {
			owners = append(owners, token.Owner)
		}
		slices.Sort(owners)
		if !slices.Equal(owners, tc.owners) {
			t.Errorf("%s: owners %v, want %v", tc.name, owners, tc.owners)
		}
	}
}
