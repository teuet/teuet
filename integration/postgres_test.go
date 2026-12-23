package integration

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
	"github.com/teuet/teuet/internal/work"
)

func isolatedPostgres(t *testing.T) store.PostgresConfig {
	t.Helper()
	dsn := os.Getenv("TEUET_PG_URL")
	if dsn == "" {
		t.Skip("TEUET_PG_URL is unset")
	}
	base, err := url.Parse(dsn)
	check(t, err)
	admin, err := pgx.Connect(t.Context(), dsn)
	check(t, err)
	t.Cleanup(func() { check(t, admin.Close(context.Background())) })
	name := "teuet_m3_" + strings.ToLower(rand.Text())
	schema := pgx.Identifier{name}.Sanitize()
	_, err = admin.Exec(t.Context(), "CREATE SCHEMA "+schema)
	check(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testutil.WaitTimeout)
		defer cancel()
		_, err := admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		check(t, err)
	})
	q := base.Query()
	q.Set("search_path", name)
	q.Set("application_name", name)
	base.RawQuery = q.Encode()
	key := fnv.New64a()
	_, _ = key.Write([]byte(name))
	return store.PostgresConfig{DSN: base.String(), LeaderLockKey: int64(key.Sum64())}
}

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

type postgresReplica struct {
	db  store.TeamDatabase
	svc kernel.Service
	cfg kernel.LeaderConfig
	api api.Config
}

func newPostgresReplica(t *testing.T, pg store.PostgresConfig, name string, at time.Time, deliveries chan<- string) postgresReplica {
	t.Helper()
	db, err := store.OpenPostgres(t.Context(), pg)
	check(t, err)
	t.Cleanup(func() { check(t, db.Close()) })
	ids := &ids{prefix: name}
	clock := &clock{at: at}
	svc := kernel.New(db, clock, ids, kernel.Config{
		Inbox: inbox.New(ids),
		Notifier: func(ctx context.Context, _ domain.InboxTier, _ string) (bool, string, error) {
			select {
			case deliveries <- name:
				return true, "", nil
			case <-ctx.Done():
				return false, "", ctx.Err()
			}
		},
	}, steer.New(ids), work.New(ids))
	var leader atomic.Bool
	return postgresReplica{db: db, svc: svc, cfg: kernel.LeaderConfig{
		Elector: db, RetryInterval: 25 * time.Millisecond, SweepInterval: 50 * time.Millisecond,
		OnLeaderChange: leader.Store, OnSweepError: func(err error) { t.Errorf("%s leader sweep: %v", name, err) },
	}, api: api.Config{Service: svc, Outbox: db, Clock: clock, IsLeader: leader.Load}}
}

func (r postgresReplica) start(t *testing.T) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := kernel.RunLeaderLoop(ctx, r.svc, r.cfg); err != nil {
			t.Errorf("leader loop: %v", err)
		}
	}()
	stop := func() {
		cancel()
		select {
		case <-done:
		case <-time.After(testutil.WaitTimeout):
			t.Error("leader loop did not exit")
		}
	}
	t.Cleanup(stop)
	return stop
}

func TestM3PostgresLeaderAndSSE(t *testing.T) {
	pg := isolatedPostgres(t)
	ctx, cancel := context.WithTimeout(t.Context(), testutil.WaitTimeout)
	defer cancel()
	deliveries := make(chan string, 20)
	a := newPostgresReplica(t, pg, "replica-a", fleetStart, deliveries)
	b := newPostgresReplica(t, pg, "replica-b", fleetStart.AddDate(0, 0, 1), deliveries)
	waiting := make(chan int64, 20)
	b.api.Outbox = observedOutbox{OutboxStream: b.db, waiting: waiting}
	const raw = "m3-replica-human-fixture"
	issueTeamToken(t, a.svc, owner, owner.ID, raw, domain.TokenScope{})
	serverA, serverB := teamServer(t, a.api), teamServer(t, b.api)
	clientA, clientB := teamClient(t, serverA, raw), teamClient(t, serverB, raw)
	o, err := clientA.CreateObjective(ctx, "Exercise replicated writes", 1)
	check(t, err)
	kr, err := clientA.CreateKeyResult(ctx, o.ID, "Preserve the event cursor")
	check(t, err)
	_, err = clientA.CreateDossier(ctx, domain.DossierDraft{
		KRID: kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Trigger the daily digest"},
	})
	check(t, err)

	stopA := a.start(t)
	assertDailyDigests(t, clientA, deliveries, "replica-a", fleetStart)
	b.start(t)
	assertLeader := func(c *api.Client, want bool) {
		t.Helper()
		status, err := c.Health(ctx)
		check(t, err)
		equal(t, "replica reports healthy", status.OK, true)
		equal(t, "team health", status.Mode, "team")
		equal(t, "replica leadership", status.IsLeader, want)
	}
	assertLeader(clientA, true)
	assertLeader(clientB, false)
	rows, err := clientB.Outbox(ctx, 0, 100)
	check(t, err)
	if len(rows) == 0 {
		t.Fatal("standby cannot read the shared outbox")
	}
	cursor := rows[len(rows)-1].Cursor
	listener, err := pgx.Connect(ctx, pg.DSN)
	check(t, err)
	defer listener.Close(context.Background())
	_, err = listener.Exec(ctx, "LISTEN "+pgx.Identifier{store.DefaultNotifyChannel}.Sanitize())
	check(t, err)
	stopStream := errors.New("received the cross-replica event")
	received := make(chan streamResult, 1)
	streamCtx, stop := context.WithTimeout(ctx, testutil.WaitTimeout)
	defer stop()
	go func() {
		var row domain.OutboxRow
		err := streamTestEvents(streamCtx, serverB.URL, raw, cursor, func(event domain.OutboxRow) error {
			row = event
			return stopStream
		})
		received <- streamResult{row, err}
	}()
	select {
	case waitingAt := <-waiting:
		equal(t, "standby waiting at saved cursor", waitingAt, cursor)
	case <-streamCtx.Done():
		t.Fatal("standby stream did not reach its live wait")
	}
	live, err := clientA.CreateObjective(ctx, "Commit while the standby is listening", 2)
	check(t, err)
	result := <-received
	expectError(t, result.err, stopStream)
	equal(t, "live objective event", result.row.Event.EntityID, live.ID)
	if result.row.Cursor <= cursor {
		t.Fatalf("live cursor %d did not advance past %d", result.row.Cursor, cursor)
	}
	cursor = result.row.Cursor
	// The notification channel is database-wide, including concurrent schemas.
	// Match the cursor and the committing session's test-specific application name.
	listenerConfig, err := pgx.ParseConfig(pg.DSN)
	check(t, err)
	for {
		notice, err := listener.WaitForNotification(streamCtx)
		check(t, err)
		if notice.Payload != strconv.FormatInt(cursor, 10) {
			continue
		}
		var sameFixture bool
		check(t, listener.QueryRow(streamCtx, `SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity WHERE pid = $1 AND application_name = $2
		)`, notice.PID, listenerConfig.RuntimeParams["application_name"]).Scan(&sameFixture))
		if sameFixture {
			break
		}
	}
	assertLeader(clientA, true)
	assertLeader(clientB, false)
	assertDailyDigests(t, clientA, deliveries, "replica-a", fleetStart)

	missed, err := clientA.CreateObjective(ctx, "Commit during the SSE disconnect", 3)
	check(t, err)
	err = streamTestEvents(ctx, serverB.URL, raw, cursor, func(row domain.OutboxRow) error {
		equal(t, "first replayed entity", row.Event.EntityID, missed.ID)
		if row.Cursor <= cursor {
			t.Fatalf("reconnect replayed an acknowledged row: %+v", row)
		}
		return stopStream
	})
	expectError(t, err, stopStream)

	stopA()
	assertDailyDigests(t, clientB, deliveries, "replica-b", fleetStart, fleetStart.AddDate(0, 0, 1))
	assertLeader(clientA, false)
	assertLeader(clientB, true)
	audit, err := clientB.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventDigestSent}})
	check(t, err)
	// The fixture has one addressee and each sweep period emits the daily and P1 digests.
	equal(t, "paired daily and P1 digest creation events", len(audit), 4)
	pairedEvents(t, b.db)
}

type streamResult struct {
	row domain.OutboxRow
	err error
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

func assertDailyDigests(t *testing.T, client *api.Client, deliveries <-chan string, replica string, days ...time.Time) {
	t.Helper()
	awaitM3(t, replica+" to deliver its daily digest", func() bool {
		digests, err := client.Digests(t.Context(), "daily")
		check(t, err)
		if len(digests) < len(days) {
			return false
		}
		equal(t, "daily digest count", len(digests), len(days))
		periods := make(map[string]bool, len(digests))
		for _, d := range digests {
			equal(t, "daily digest addressee", d.Addressee, owner.ID)
			periods[d.PeriodKey] = d.Delivered
		}
		for _, day := range days {
			if !periods[day.Format(time.DateOnly)] {
				return false
			}
		}
		return true
	})
	for {
		select {
		case sent := <-deliveries:
			equal(t, "notifier replica", sent, replica)
		default:
			return
		}
	}
}
