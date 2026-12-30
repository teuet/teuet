package integration

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

type observedOutbox struct {
	store.OutboxStream
	waiting chan int64
}

func (s observedOutbox) Wait(ctx context.Context, cursor int64) error {
	select {
	case s.waiting <- cursor:
	case <-ctx.Done():
		return ctx.Err()
	}
	return s.OutboxStream.Wait(ctx, cursor)
}

func TestM3EventStreamResumesAtCursor(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
	defer cancel()
	f := newFleet(t)
	const raw = "m3-stream-human-fixture"
	issueTeamToken(t, f.l0, owner, owner.ID, raw, domain.TokenScope{})
	waiting := make(chan int64, 20)
	server := teamServer(t, api.Config{Service: f.l0, Outbox: observedOutbox{f.db, waiting}, Clock: f.clock})
	client := teamClient(t, server, raw)
	rows, err := client.Outbox(ctx, 0, 100)
	check(t, err)
	cursor := rows[len(rows)-1].Cursor

	stopStream := errors.New("received the event")
	next := func() (row domain.OutboxRow, err error) {
		err = streamTestEvents(ctx, server.URL, raw, cursor, func(event domain.OutboxRow) error {
			row = event
			return stopStream
		})
		return row, err
	}
	var live domain.OutboxRow
	received := make(chan error, 1)
	go func() {
		var err error
		live, err = next()
		received <- err
	}()
	select {
	case at := <-waiting:
		equal(t, "stream waits at the saved cursor", at, cursor)
	case err := <-received:
		t.Fatalf("stream ended before its live wait: %v", err)
	}
	written, err := client.CreateObjective(ctx, "Commit while the stream is listening", 2)
	check(t, err)
	expectError(t, <-received, stopStream)
	equal(t, "live objective event", live.Event.EntityID, written.ID)
	if live.Cursor <= cursor {
		t.Fatalf("live cursor %d did not advance past %d", live.Cursor, cursor)
	}
	cursor = live.Cursor

	missed, err := client.CreateObjective(ctx, "Commit while the stream is disconnected", 3)
	check(t, err)
	replayed, err := next()
	expectError(t, err, stopStream)
	equal(t, "first replayed entity", replayed.Event.EntityID, missed.ID)
}

func TestM3DigestsAreSentOncePerDay(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	deliveries := 0
	f.configure(kernel.Config{Notifier: func(context.Context, domain.InboxTier, string) (bool, string, error) {
		deliveries++
		return true, "", nil
	}})
	_, err := f.l0.CreateDossier(f.ctx(), owner, domain.DossierDraft{
		KRID: f.kr(), Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Trigger the daily digest"},
	})
	check(t, err)
	for day := 1; day <= 2; day++ {
		f.sweep()
		sent := deliveries
		f.sweep()
		equal(t, "deliveries by a second sweep of the day", deliveries-sent, 0)
		digests, err := f.l0.Digests(f.ctx(), "daily")
		check(t, err)
		equal(t, "daily digests", len(digests), day)
		for _, d := range digests {
			equal(t, "daily digest addressee", d.Addressee, owner.ID)
			equal(t, "daily digest delivered", d.Delivered, true)
		}
		// The fixture has one addressee and each day emits the daily and P1 digests.
		audit, err := f.l0.Audit(f.ctx(), store.AuditFilter{Kinds: []domain.EventKind{domain.EventDigestSent}})
		check(t, err)
		equal(t, "daily and P1 digest events", len(audit), 2*day)
		f.advance(24 * time.Hour)
	}
	pairedEvents(t, f.db)
}

func streamTestEvents(ctx context.Context, baseURL, token string, afterCursor int64, onEvent func(domain.OutboxRow) error) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/v1/events/stream", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Last-Event-ID", strconv.FormatInt(afterCursor, 10))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("event stream HTTP %d", res.StatusCode)
	}
	scanner := bufio.NewScanner(res.Body)
	for scanner.Scan() {
		if payload, ok := strings.CutPrefix(scanner.Text(), "data: "); ok {
			var row domain.OutboxRow
			if err := json.Unmarshal([]byte(payload), &row); err != nil {
				return err
			}
			if row.Cursor > afterCursor {
				if err := onEvent(row); err != nil {
					return err
				}
				afterCursor = row.Cursor
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return io.EOF
}
