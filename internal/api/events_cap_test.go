package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

const capStreamPath = "/api/v1/events/stream"

type capTestKernel struct{ *testKernel }

func (f capTestKernel) RevokeToken(_ context.Context, _ domain.Principal, id domain.ID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for hash, auth := range f.auth {
		if auth.TokenID == id {
			delete(f.auth, hash)
		}
	}
	return nil
}

func capHandler(t *testing.T) http.Handler {
	f := capTestKernel{newTestKernel()}
	alice := f.auth[TokenHash("human-secret")]
	alice.TokenID = "alice-token"
	f.auth[TokenHash("human-secret")] = alice
	alice.TokenID = "alice-other-token"
	f.auth[TokenHash("alice-other-secret")] = alice
	return newTestServer(t, Config{Service: f}).Handler(TransportHTTP)
}

type capResponse struct {
	*httptest.ResponseRecorder
	ready chan struct{}
}

func (w capResponse) Flush() {
	if !w.Flushed {
		w.ResponseRecorder.Flush()
		close(w.ready)
	}
}

func capConnect(t *testing.T, h http.Handler, token string, want int) (context.CancelFunc, <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	r := httptest.NewRequest(http.MethodGet, capStreamPath, nil).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer "+token)
	w := capResponse{httptest.NewRecorder(), make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(w, r)
	}()
	select {
	case <-w.ready:
	case <-done:
	case <-time.After(testcmd.WaitTimeout):
		t.Fatal("stream did not respond")
	}
	if w.Code != want {
		t.Fatalf("stream returned HTTP %d, want %d", w.Code, want)
	}
	if want == http.StatusTooManyRequests && w.Header().Get("Retry-After") == "" {
		t.Fatal("missing Retry-After")
	}
	return cancel, done
}

func TestSSECapPerCaller(t *testing.T) {
	h := capHandler(t)
	for range 4 {
		capConnect(t, h, "human-secret", http.StatusOK)
	}
	capConnect(t, h, "human-secret", http.StatusTooManyRequests)
}

func TestSSECapFreedOnDisconnectAndRevoke(t *testing.T) {
	h := capHandler(t)
	cancel, _ := capConnect(t, h, "human-secret", http.StatusOK)
	for range 3 {
		capConnect(t, h, "human-secret", http.StatusOK)
	}
	cancel()
	_, done := capConnect(t, h, "human-secret", http.StatusOK)

	res := hit(h, http.MethodPost, "/api/v1/tokens/alice-token/revoke", "alice-other-secret", "")
	if res.Code != http.StatusOK {
		t.Fatalf("revoke returned HTTP %d, want 200", res.Code)
	}
	select {
	case <-done:
	case <-time.After(testcmd.WaitTimeout):
		t.Fatal("revocation did not close the stream")
	}
	capConnect(t, h, "alice-other-secret", http.StatusOK)
}

func TestSSECapIsolatedBetweenCallers(t *testing.T) {
	h := capHandler(t)
	for range 4 {
		capConnect(t, h, "human-secret", http.StatusOK)
	}
	capConnect(t, h, "alice-other-secret", http.StatusOK)
	capConnect(t, h, "human-secret", http.StatusTooManyRequests)
}
