package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

func contractEventRows(n int) []domain.OutboxRow {
	rows := make([]domain.OutboxRow, n)
	for i := range rows {
		rows[i] = domain.OutboxRow{Cursor: int64(i + 1), Event: domain.AuditRow{
			EventID: domain.ID(fmt.Sprintf("event-%d", i+1)), Kind: domain.EventSteerApplied,
			EntityKind: domain.EntityObjective, EntityID: "objective-1", At: testTime,
			Actor: domain.Principal{ID: "alice", Kind: domain.PrincipalHuman},
		}}
	}
	return rows
}

type endContractStream struct{}

func (endContractStream) Wait(context.Context, int64) error {
	return io.EOF
}

func contractEventsHandler(t *testing.T, svc kernel.Service) http.Handler {
	t.Helper()
	return newTestServer(t, Config{Service: svc, Outbox: endContractStream{}}).Handler(TransportHTTP)
}

func contractEventsPage(t *testing.T, h http.Handler, token string, after int64, limit int) []domain.OutboxRow {
	t.Helper()
	res := hit(h, http.MethodGet, fmt.Sprintf("/api/v1/events?after=%d&limit=%d", after, limit), token, "")
	var rows []domain.OutboxRow
	if err := json.Unmarshal(res.Body.Bytes(), &rows); res.Code != http.StatusOK || err != nil {
		t.Fatalf("events page: HTTP %d, decode %v, body %s", res.Code, err, res.Body)
	}
	return rows
}

func contractEventsStream(t *testing.T, h http.Handler, token string, after int64, lastID string) []domain.OutboxRow {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
	defer cancel()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/events/stream?after=%d", after), nil).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Last-Event-ID", lastID)
	res := httptest.NewRecorder()
	h.ServeHTTP(res, req)
	if ctx.Err() != nil || res.Code != http.StatusOK || res.Header().Get("Content-Type") != "text/event-stream" {
		t.Fatalf("events stream: HTTP %d, content type %q, context %v", res.Code, res.Header().Get("Content-Type"), ctx.Err())
	}
	// Use the emitted frame headers as part of the wire contract, including
	// the ID that an SSE client would send back when reconnecting.
	wire := res.Body.String()
	var rows []domain.OutboxRow
	err := readTestSSE(res.Body, func(row domain.OutboxRow) error {
		rows = append(rows, row)
		return nil
	})
	if !errors.Is(err, io.EOF) {
		t.Fatalf("decode SSE: %v", err)
	}
	var frames []string
	for _, frame := range strings.Split(wire, "\n\n") {
		if frame != "" && !strings.HasPrefix(frame, ":") {
			frames = append(frames, frame)
		}
	}
	if len(frames) != len(rows) {
		t.Fatalf("got %d SSE frames for %d rows", len(frames), len(rows))
	}
	for i, row := range rows {
		want := fmt.Sprintf("id: %d\nevent: %s\ndata: ", row.Cursor, row.Event.Kind)
		if !strings.HasPrefix(frames[i], want) {
			t.Fatalf("frame %d = %q, want prefix %q", i, frames[i], want)
		}
	}
	return rows
}

func assertContractEvents(t *testing.T, got, want []domain.OutboxRow) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("event rows = %+v, want %+v", got, want)
	}
}

func TestEventsPagedMatchesSSE(t *testing.T) {
	f := &eventKernel{testKernel: newTestKernel(), rows: contractEventRows(6)}
	h := contractEventsHandler(t, f)
	const token = "human-secret"
	after := int64(1)
	var paged []domain.OutboxRow
	for _, want := range [][]domain.OutboxRow{f.rows[1:3], f.rows[3:5], f.rows[5:]} {
		page := contractEventsPage(t, h, token, after, 2)
		assertContractEvents(t, page, want)
		paged = append(paged, page...)
		after = page[len(page)-1].Cursor
	}
	if tail := contractEventsPage(t, h, token, after, 2); len(tail) != 0 {
		t.Fatalf("page after last cursor: %+v", tail)
	}
	assertContractEvents(t, contractEventsStream(t, h, token, 1, ""), paged)
}

func TestEventsCursorHeaderPrecedence(t *testing.T) {
	f := &eventKernel{testKernel: newTestKernel(), rows: contractEventRows(5)}
	h := contractEventsHandler(t, f)
	// SPEC §11.2 resumes SSE using Last-Event-ID.
	assertContractEvents(t, contractEventsStream(t, h, "human-secret", 1, "3"), f.rows[3:])
	assertContractEvents(t, contractEventsStream(t, h, "human-secret", 1, ""), f.rows[1:])
}

func TestEventsViewerRedaction(t *testing.T) {
	f := &eventKernel{testKernel: newTestKernel(), rows: contractEventRows(3)}
	f.rows[1].Event.Detail.ReasonCode = "Contact bob@example.invalid for details"
	h := contractEventsHandler(t, f)
	wantViewer := append([]domain.OutboxRow(nil), f.rows...)
	wantViewer[1].Event.Detail.ReasonCode = "Contact [REDACTED_EMAIL] for details"
	assertContractEvents(t, contractEventsPage(t, h, "human-secret", 0, 10), f.rows)
	assertContractEvents(t, contractEventsStream(t, h, "human-secret", 0, ""), f.rows)
	assertContractEvents(t, contractEventsStream(t, h, "viewer-secret", 0, ""), wantViewer)
	if res := hit(h, http.MethodGet, "/api/v1/events?after=0", "viewer-secret", ""); res.Code != http.StatusForbidden {
		t.Fatalf("viewer events page: HTTP %d, want 403", res.Code)
	}
}

type sqliteContractEvents struct {
	*testKernel
	kernelEvents kernel.Service
}

func (s sqliteContractEvents) Outbox(ctx context.Context, after int64, limit int) ([]domain.OutboxRow, error) {
	return s.kernelEvents.Outbox(ctx, after, limit)
}

func appendContractEvents(t *testing.T, db store.Database, rows []domain.OutboxRow) {
	t.Helper()
	ctx := t.Context()
	if err := db.Update(ctx, func(tx store.Tx) error {
		for _, row := range rows {
			if err := tx.AppendEvent(ctx, row.Event); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestAuditPages(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	events := contractEventRows(eventBatch + 2)
	appendContractEvents(t, db, events[:eventBatch+1])
	svc := askLedgerService{kernel.New(db, nil, nil, kernel.Config{}, nil, nil), newTestKernel()}
	h := contractEventsHandler(t, svc)
	read := func(query string) ([]domain.AuditRow, string) {
		t.Helper()
		res := hit(h, http.MethodGet, "/api/v1/audit"+query, "human-secret", "")
		var page auditPage
		if err := json.Unmarshal(res.Body.Bytes(), &page); err != nil || res.Code != http.StatusOK {
			t.Fatalf("audit %q: HTTP %d, decode %v, %d bytes", query, res.Code, err, res.Body.Len())
		}
		return page.Items, page.NextCursor
	}
	first, next := read("")
	if len(first) != eventBatch || next == "" {
		t.Fatalf("first page: %d rows, next %q", len(first), next)
	}
	if capped, cursor := read("?limit=999999"); len(capped) != eventBatch || cursor != next {
		t.Fatalf("oversized limit: %d rows, next %q", len(capped), cursor)
	}
	appendContractEvents(t, db, events[eventBatch+1:])
	last, end := read("?after=" + next + "&limit=2")
	if len(last) != 2 || end != "" {
		t.Fatalf("last page: %d rows, next %q", len(last), end)
	}
	for i, row := range append(first, last...) {
		if row.EventID != events[i].Event.EventID {
			t.Fatalf("row %d: got %s, want %s", i, row.EventID, events[i].Event.EventID)
		}
	}
	selected, next := read("?limit=1&event_ids=event-102,event-2&event_ids=event-2")
	if len(selected) != 1 || selected[0].EventID != "event-2" || next == "" {
		t.Fatalf("selected page: %v, next %q", selected, next)
	}
	selected, end = read("?after=" + next + "&event_ids=event-2,event-102")
	if len(selected) != 1 || selected[0].EventID != "event-102" || end != "" {
		t.Fatalf("selected last page: %v, next %q", selected, end)
	}
	for _, query := range []string{"?after=-1", "?after=bad", "?limit=0", "?limit=bad"} {
		if res := hit(h, http.MethodGet, "/api/v1/audit"+query, "human-secret", ""); res.Code != http.StatusBadRequest {
			t.Errorf("audit %q: HTTP %d, want 400", query, res.Code)
		}
	}

	server := httptest.NewServer(h)
	defer server.Close()
	client := newTestClient(t, server.URL, "human-secret")
	rows, err := client.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventSteerApplied}})
	if err != nil || !reflect.DeepEqual(rows, append(first, last...)) {
		t.Fatalf("client audit: %d rows, error %v", len(rows), err)
	}
	rows, err = client.Audit(ctx, store.AuditFilter{
		AfterPosition: 1, EventIDs: []domain.ID{"event-1", "event-2", "event-102"}, Limit: 1,
	})
	if err != nil || len(rows) != 1 || rows[0].EventID != "event-2" {
		t.Fatalf("limited client audit: %v, error %v", rows, err)
	}
}

func TestEventsResumeAfterPrune(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "ledger.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows := contractEventRows(6)
	for i := range rows[:4] {
		rows[i].Event.At = testTime.Add(-31 * 24 * time.Hour)
	}
	appendContractEvents(t, db, rows)
	h := contractEventsHandler(t, sqliteContractEvents{newTestKernel(), kernel.New(db, nil, nil, kernel.Config{}, nil, nil)})
	assertContractEvents(t, contractEventsPage(t, h, "human-secret", 0, 10), rows)
	if err := store.PruneOutbox(ctx, db, testTime.Add(-30*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	assertContractEvents(t, contractEventsPage(t, h, "human-secret", 0, 10), rows[4:])
	assertContractEvents(t, contractEventsStream(t, h, "human-secret", 0, "0"), rows[4:])
}

func TestEventsUnknownKindsAdvanceOnce(t *testing.T) {
	rows := contractEventRows(3)
	rows[1].Event.Kind = "future.event"
	f := &eventKernel{testKernel: newTestKernel(), rows: rows[:2]}
	h := contractEventsHandler(t, f)
	var seen, processed []domain.OutboxRow
	var lastID string
	consume := func(batch []domain.OutboxRow) {
		for _, row := range batch {
			lastID = fmt.Sprint(row.Cursor)
			seen = append(seen, row)
			if row.Event.Kind == domain.EventSteerApplied {
				processed = append(processed, row)
			}
		}
	}
	consume(contractEventsStream(t, h, "human-secret", 0, ""))
	f.rows = rows
	consume(contractEventsStream(t, h, "human-secret", 0, lastID))
	assertContractEvents(t, seen, rows)
	assertContractEvents(t, processed, []domain.OutboxRow{rows[0], rows[2]})
}
