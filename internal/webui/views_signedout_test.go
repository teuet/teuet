package webui_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

// noNoiseFixture fakes a normal (non-demo) `teuet serve` deployment that answers GET
// /api/v1/auth/demo/config the way a fixed, non-demo server must (SPEC §14.4, W67 requirement 2):
// 200 {"demo":false}, never a 404. Every other protected read 401s until sign-in, exactly like
// signedOutFixture.
type noNoiseFixture struct{}

func (noNoiseFixture) start(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/auth/demo/config", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"demo": false})
	})
	mux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized", "code": "unauthorized"})
	})
	mux.Handle("/", webui.Handler())

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// TestSignedOutLoadHasNoConsoleNoise pins W67 requirements 1 and 2: a signed-out load against a
// fixed non-demo server logs no console warning (the stray font preload) and no console error
// (a 404 from /api/v1/auth/demo/config) beyond the one expected 401 from /api/v1/auth/me.
func TestSignedOutLoadHasNoConsoleNoise(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	srv := noNoiseFixture{}.start(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	b := cdp.Start(t, ctx, chromeBin)
	b.AllowBootstrap401(true)
	b.Navigate(t, srv.URL+"/#/work")

	b.WaitSelector(t, "#login-token-input")
	b.AssertClean(t)

	if w := b.Warnings(t); len(w) != 0 {
		t.Fatalf("signed-out load logged %d console warning(s): %v", len(w), w)
	}
}

// TestSignInDialogSingleDismiss pins W67 requirement 3: the sign-in dialog offers exactly one way
// to dismiss it ("Cancel"), not a redundant "Close" alongside it, and that control closes it.
func TestSignInDialogSingleDismiss(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	f := &signedOutFixture{}
	srv := f.start(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	b := cdp.Start(t, ctx, chromeBin)
	b.Navigate(t, srv.URL+"/#/work")

	b.WaitSelector(t, "#login-token-input")

	// No redundant header "Close" button alongside the form's own "Cancel".
	if n := b.EvalInt(t, `document.querySelectorAll('.modal-head button').length`); n != 0 {
		t.Fatalf("sign-in dialog header has %d button(s), want 0 (no redundant Close)", n)
	}
	cancelSel := `[...document.querySelectorAll('#modal-root button')].find(b => b.textContent.trim() === 'Cancel')`
	if n := b.EvalInt(t, `[...document.querySelectorAll('#modal-root button')].filter(b => b.textContent.trim() === 'Cancel').length`); n != 1 {
		t.Fatalf("sign-in dialog has %d 'Cancel' button(s), want exactly 1", n)
	}

	b.Eval(t, `(`+cancelSel+`).click()`)
	b.Wait(t, `document.getElementById('modal-backdrop').classList.contains('hidden')`)
}
