package api

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
)

const askRequestBody = `{"kind":"authorization","question":"Proceed?","dossier_ids":["dossier-1"],"options":["yes","no"]}`

type askLedgerService struct {
	kernel.Service
	credentials *testKernel
}

func (s askLedgerService) AuthenticateToken(ctx context.Context, hash domain.Hash) (domain.AuthenticatedPrincipal, error) {
	return s.credentials.AuthenticateToken(ctx, hash)
}

func TestNodeCannotOpenAskHTTP(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "ledger.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc := askLedgerService{kernel.New(db, nil, nil, kernel.Config{}, nil, nil), newTestKernel()}
	handler := newTestServer(t, Config{Service: svc}).Handler(TransportHTTP)
	for _, body := range []string{askRequestBody, "{"} {
		res := hit(handler, http.MethodPost, "/api/v1/asks", "node-secret", body)
		if res.Code != http.StatusForbidden {
			t.Errorf("POST with body %q = %d, want 403: %s", body, res.Code, res.Body)
		}
	}
	if err := db.View(ctx, func(r store.Reader) error {
		asks, err := r.Asks(ctx, nil)
		if err != nil {
			return err
		}
		events, err := r.Audit(ctx, store.AuditFilter{})
		if err != nil {
			return err
		}
		if len(asks) != 0 || len(events) != 0 {
			t.Errorf("node POST wrote %d Ask rows and %d audit events", len(asks), len(events))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRunAndPlannerStillOpenAsks(t *testing.T) {
	handler := newTestServer(t, Config{Service: newTestKernel()}).Handler(TransportHTTP)
	res := hit(handler, http.MethodPost, "/api/v1/asks", "run-secret", `{"kind":"authorization","question":"Proceed?","options":["yes","no"]}`)
	if res.Code != http.StatusForbidden || !strings.Contains(res.Body.String(), "teuet ask open --dossier") {
		t.Fatalf("run without an item = %d: %s", res.Code, res.Body)
	}
	for _, tc := range []struct {
		name, token string
	}{
		{"run", "run-secret"},
		{"l3", "l3-secret"},
		{"human", "human-secret"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := hit(handler, http.MethodPost, "/api/v1/asks", tc.token, askRequestBody)
			if res.Code != http.StatusOK {
				t.Fatalf("POST = %d, want 200: %s", res.Code, res.Body)
			}
		})
	}
}
