package webui_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

type fixedRelayedClock struct{ at time.Time }

func (c fixedRelayedClock) Now() time.Time { return c.at }

type seqRelayedIDs struct{ n int }

func (s *seqRelayedIDs) NewID() domain.ID {
	s.n++
	return domain.ID("id-relayed-" + string(rune('a'+s.n)))
}

// TestActivityRelayedGoalsPageAndTakeBack exercises the Activity page's relayed-goals list and
// one-click take-back in both en and zh at 1280px and 390px, including when active work exists
// under the newly relayed goal (kept, parked, and saying why).
func TestActivityRelayedGoalsPageAndTakeBack(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)

	for _, tc := range []struct {
		name  string
		lang  string
		width int
		want  struct{ heading, button, takenBack, superseded string }
	}{
		{
			name: "en-1280", lang: "en", width: 1280,
			want: struct{ heading, button, takenBack, superseded string }{"Goals Entered by Supervisor", "Take back", "taken back", "superseded"},
		},
		{
			name: "en-390", lang: "en", width: 390,
			want: struct{ heading, button, takenBack, superseded string }{"Goals Entered by Supervisor", "Take back", "taken back", "superseded"},
		},
		{
			name: "zh-1280", lang: "zh", width: 1280,
			want: struct{ heading, button, takenBack, superseded string }{"由主管录入或修改的目标", "撤回", "已撤回", "已被后续修改"},
		},
		{
			name: "zh-390", lang: "zh", width: 390,
			want: struct{ heading, button, takenBack, superseded string }{"由主管录入或修改的目标", "撤回", "已撤回", "已被后续修改"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "ledger.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()

			alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
			aliceL3 := domain.Principal{ID: "alice", Kind: domain.PrincipalL3}
			const aliceTok = "alice-browser-token"
			svc := kernel.New(db, fixedRelayedClock{time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)}, &seqRelayedIDs{}, kernel.Config{
				VerifyMessage: func(context.Context, domain.ID, string, string, time.Time) (bool, error) { return true, nil },
			}, nil, nil)
			if _, err := svc.UpsertMember(ctx, alice, kernel.UpsertMemberRequest{MemberID: alice.ID}); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.IssueToken(ctx, alice, kernel.IssueTokenRequest{
				Principal: alice, Owner: alice.ID, TokenHash: api.TokenHash(aliceTok),
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.IssueToken(ctx, alice, kernel.IssueTokenRequest{
				Principal: aliceL3, Owner: alice.ID, TokenHash: api.TokenHash("alice-l3-token"),
			}); err != nil {
				t.Fatal(err)
			}

			relay := domain.MessageRelay{OnBehalfOf: alice.ID, SourceMsgID: "msg-ui-1", Quote: "Ship onboarding flow"}
			obj, err := svc.CreateObjective(ctx, aliceL3, "Ship onboarding", 1, domain.GoalFields{MessageRelay: relay})
			if err != nil {
				t.Fatal(err)
			}
			// Relayed edit on obj followed by a newer human edit -> superseded, must not offer Take back.
			if err := svc.EditObjective(ctx, aliceL3, obj.ID, "Ship onboarding v2", domain.GoalFields{MessageRelay: relay}); err != nil {
				t.Fatal(err)
			}
			if err := svc.EditObjective(ctx, alice, obj.ID, "Ship onboarding final"); err != nil {
				t.Fatal(err)
			}
			kr, err := svc.CreateKeyResult(ctx, aliceL3, obj.ID, "First signup succeeds", domain.GoalFields{MessageRelay: relay})
			if err != nil {
				t.Fatal(err)
			}
			dos, err := svc.CreateDossier(ctx, aliceL3, domain.DossierDraft{
				KRID: kr.ID, Owner: alice.ID,
				Intent: domain.IntentDraft{Goal: "Add signup smoke test"},
			})
			if err != nil {
				t.Fatal(err)
			}

			apiSrv, err := api.NewServer(api.Config{Service: svc})
			if err != nil {
				t.Fatal(err)
			}
			mux := http.NewServeMux()
			mux.Handle("/api/", apiSrv.Handler(api.TransportHTTP))
			mux.Handle("/", webui.Handler())
			srv := httptest.NewServer(mux)
			defer func() {
				srv.CloseClientConnections()
				srv.Close()
			}()

			setViewport(t, browser, tc.width, 900, tc.width <= 480)
			browser.Navigate(t, srv.URL+"/")
			browser.Eval(t, `localStorage.setItem('teuet.lang', '`+tc.lang+`')`)
			if status := browser.EvalString(t, `fetch('/api/v1/auth/session', {method:'POST', headers:{'Authorization':'Bearer `+aliceTok+`'}}).then(r => String(r.status))`); status != "200" {
				t.Fatalf("login status = %s, want 200", status)
			}
			browser.Navigate(t, srv.URL+"/?t="+tc.name+"#/activity")
			browser.WaitSelector(t, `[data-section="relayed-goals"] [data-action="revert-relayed-goal"]`)

			sectionText := browser.EvalString(t, `document.querySelector('[data-section="relayed-goals"]').innerText`)
			actor := map[string]string{"en": "alice (L3)", "zh": "alice (L3 主管)"}[tc.lang]
			for _, want := range []string{tc.want.heading, "Ship onboarding flow", actor, tc.want.button, tc.want.superseded} {
				if !strings.Contains(sectionText, want) {
					t.Errorf("relayed-goals section missing %q:\n%s", want, sectionText)
				}
			}
			if btnCount := browser.EvalString(t, `String(document.querySelectorAll('[data-section="relayed-goals"] [data-action="revert-relayed-goal"]').length)`); btnCount != "1" {
				t.Errorf("take-back button count = %s, want 1 (only untouched KR create; superseded obj entries have no button)", btnCount)
			}
			if overflow := browser.EvalString(t, `String(document.documentElement.scrollWidth > document.documentElement.clientWidth)`); overflow != "false" {
				t.Errorf("horizontal overflow at %dpx", tc.width)
			}

			// Click "Take back" on the KR entry (which has dos under it) and wait for the feed to refresh.
			browser.Eval(t, `document.querySelector('[data-section="relayed-goals"] [data-action="revert-relayed-goal"]').click()`)
			browser.Wait(t, `document.querySelectorAll('[data-section="relayed-goals"] [data-action="revert-relayed-goal"]').length === 0`)
			afterText := browser.EvalString(t, `document.querySelector('[data-section="relayed-goals"]').innerText`)
			if !strings.Contains(afterText, tc.want.takenBack) {
				t.Errorf("expected %q after take-back, got:\n%s", tc.want.takenBack, afterText)
			}

			// Verify in kernel: KR is closed, work under it is kept, waits (parked), and says why.
			gotDossier, err := svc.Dossier(ctx, dos.ID)
			if err != nil {
				t.Fatal(err)
			}
			if gotDossier.State != domain.DossierParked {
				t.Fatalf("dossier state = %s, want parked", gotDossier.State)
			}
			if gotDossier.ParkReason == nil || !strings.Contains(gotDossier.ParkReason.Text, "taken back") {
				t.Fatalf("dossier park reason = %+v, want taken back reason", gotDossier.ParkReason)
			}
		})
	}
}
