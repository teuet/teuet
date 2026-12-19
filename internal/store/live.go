package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

func (s *ledgerDB) signalOutbox() {
	s.outboxMu.Lock()
	defer s.outboxMu.Unlock()
	close(s.wakeup)
	s.wakeup = make(chan struct{})
}

func (s *ledgerDB) Wait(ctx context.Context, afterCursor int64) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(s.lifetime, cancel)
	defer stop()
	// Polling also covers replica lag, commits from another SQLite handle, and a
	// Postgres disconnect between a commit and notification delivery.
	poll := time.NewTicker(5 * time.Second)
	defer poll.Stop()
	query := s.dialect.bind("SELECT EXISTS (SELECT 1 FROM outbox WHERE cursor > ?)")
	for {
		// Subscribe before checking the durable cursor to close the read/wait race.
		s.outboxMu.Lock()
		wakeup := s.wakeup
		s.outboxMu.Unlock()
		var ready bool
		if err := s.db.QueryRowContext(ctx, query, afterCursor).Scan(&ready); err != nil {
			return err
		}
		if ready {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wakeup:
		case <-poll.C:
		}
	}
}

func (s *pgDB) listen() {
	defer close(s.listening)
	for s.lifetime.Err() == nil {
		conn, err := pgx.ConnectConfig(s.lifetime, s.connConfig)
		if err == nil {
			s.receiveNotifications(conn)
			closePGSession(conn)
		}
		if waitDelay(s.lifetime, time.Second) != nil {
			return
		}
	}
}

func (s *pgDB) receiveNotifications(conn *pgx.Conn) {
	// The frozen trigger always publishes on the default channel. An optional
	// channel can also wake readers, which always verify the durable cursor.
	if _, err := conn.Exec(s.lifetime, "LISTEN "+pgx.Identifier{DefaultNotifyChannel}.Sanitize()); err != nil {
		return
	}
	if s.channel != DefaultNotifyChannel {
		if _, err := conn.Exec(s.lifetime, "LISTEN "+pgx.Identifier{s.channel}.Sanitize()); err != nil {
			return
		}
	}
	s.signalOutbox()
	for {
		if _, err := conn.WaitForNotification(s.lifetime); err != nil {
			return
		}
		s.signalOutbox()
	}
}

type leaderLease struct {
	cancel context.CancelFunc
	lost   chan struct{}
}

func (l *leaderLease) Lost() <-chan struct{} { return l.lost }

func (l *leaderLease) Release(ctx context.Context) error {
	l.cancel()
	select {
	case <-l.lost:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *sqliteDB) TryAcquire(ctx context.Context) (LeaderLease, bool, error) {
	return s.tryAcquire(ctx, nil)
}

func (s *pgDB) TryAcquire(ctx context.Context) (LeaderLease, bool, error) {
	if s.readOnly {
		return nil, false, ErrReadOnly
	}
	return s.tryAcquire(ctx, s.acquireLeader)
}

func (s *ledgerDB) tryAcquire(ctx context.Context, acquire func(context.Context) (*pgx.Conn, bool, error)) (LeaderLease, bool, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(s.lifetime, cancel)
	defer stop()

	s.leaderMu.Lock()
	defer s.leaderMu.Unlock()
	if s.lifetime.Err() != nil {
		return nil, false, sql.ErrConnDone
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if s.leader != nil {
		return nil, false, nil
	}
	var conn *pgx.Conn
	if acquire != nil {
		session, acquired, err := acquire(ctx)
		if err != nil || !acquired {
			return nil, false, err
		}
		conn = session
	}
	term, end := context.WithCancel(s.lifetime)
	l := &leaderLease{cancel: end, lost: make(chan struct{})}
	s.leader = l
	go func() {
		defer end()
		if conn == nil {
			<-term.Done()
		} else {
			monitorLeader(term, conn)
			closePGSession(conn)
		}
		s.leaderMu.Lock()
		defer s.leaderMu.Unlock()
		s.leader = nil
		close(l.lost)
	}()
	return l, true, nil
}

func (s *pgDB) acquireLeader(ctx context.Context) (*pgx.Conn, bool, error) {
	conn, err := pgx.ConnectConfig(ctx, s.connConfig)
	if err != nil {
		return nil, false, fmt.Errorf("connect leader session: %w", err)
	}
	var acquired bool
	err = conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", s.lockKey).Scan(&acquired)
	if err != nil || !acquired {
		closePGSession(conn)
	}
	return conn, acquired, err
}

func monitorLeader(ctx context.Context, conn *pgx.Conn) {
	for waitDelay(ctx, time.Second) == nil {
		ping, cancel := context.WithTimeout(ctx, time.Second)
		err := conn.Ping(ping)
		cancel()
		if err != nil {
			return
		}
	}
}

func closePGSession(conn *pgx.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = conn.Close(ctx)
}
