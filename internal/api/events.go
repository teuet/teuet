package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

const (
	eventBatch     = 100
	eventKeepalive = 15 * time.Second
	pollInterval   = time.Second
)

func eventCursor(raw string) (int64, error) {
	if raw == "" {
		return 0, nil
	}
	cursor, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || cursor < 0 {
		return 0, invalidQuery("event cursor")
	}
	return cursor, nil
}

func eventPage(q url.Values) (int64, int, error) {
	cursor, err := eventCursor(q.Get("after"))
	if err != nil {
		return 0, 0, err
	}
	limit := eventBatch
	if raw := q.Get("limit"); raw != "" {
		limit, err = strconv.Atoi(raw)
		if err != nil || limit <= 0 {
			return 0, 0, invalidQuery("limit")
		}
	}
	return cursor, limit, nil
}

func (s *Server) outbox(r *http.Request, _ domain.AuthenticatedPrincipal) ([]domain.OutboxRow, error) {
	cursor, limit, err := eventPage(r.URL.Query())
	if err != nil {
		return nil, err
	}
	rows, err := s.cfg.Service.Outbox(r.Context(), cursor, limit)
	return list(rows), err
}

// DefaultSSELimit is the default number of concurrent streams per credential.
const DefaultSSELimit = 4

type streamCaller struct {
	token     domain.ID
	principal domain.Principal
}

func (s *Server) acquireStream(parent context.Context, auth domain.AuthenticatedPrincipal) (context.Context, func(), bool) {
	key := streamCaller{token: auth.TokenID}
	if key.token == "" {
		key.principal = auth.Principal
	}
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	active := s.streams[key]
	for ctx := range active {
		if ctx.Err() != nil {
			delete(active, ctx)
		}
	}
	if len(active) >= s.cfg.SSELimit {
		return nil, nil, false
	}
	if active == nil {
		active = make(map[context.Context]context.CancelFunc)
		s.streams[key] = active
	}
	ctx, cancel := context.WithCancel(parent)
	active[ctx] = cancel
	return ctx, func() {
		cancel()
		s.streamMu.Lock()
		defer s.streamMu.Unlock()
		delete(s.streams[key], ctx)
		if len(s.streams[key]) == 0 {
			delete(s.streams, key)
		}
	}, true
}

func (s *Server) revokeToken(ctx context.Context, actor domain.Principal, id domain.ID) error {
	if err := s.cfg.Service.RevokeToken(ctx, actor, id); err != nil {
		return err
	}
	s.cancelTokenStreams(id)
	return nil
}

func (s *Server) cancelTokenStreams(id domain.ID) {
	key := streamCaller{token: id}
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	for _, cancel := range s.streams[key] {
		cancel()
	}
	delete(s.streams, key)
}

func (rt router) stream(w http.ResponseWriter, r *http.Request, auth domain.AuthenticatedPrincipal) {
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", "text/event-stream")
		return
	}
	rawCursor := r.Header.Get("Last-Event-ID")
	if rawCursor == "" {
		rawCursor = r.URL.Query().Get("after")
	}
	cursor, err := eventCursor(rawCursor)
	if err != nil {
		writeError(w, r, err)
		return
	}
	ctx, release, ok := rt.acquireStream(r.Context(), auth)
	if !ok {
		w.Header().Set("Retry-After", "1")
		http.Error(w, http.StatusText(http.StatusTooManyRequests), http.StatusTooManyRequests)
		return
	}
	defer release()
	r = r.WithContext(ctx)
	// Close the race between route authentication and registering the stream.
	if auth.TokenID != "" {
		if _, err := rt.authenticate(r); err != nil {
			writeError(w, r, err)
			return
		}
	}
	rows, err := rt.cfg.Service.Outbox(ctx, cursor, eventBatch)
	if err != nil {
		writeError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")

	rc := http.NewResponseController(w)
	if err := flushEvent(rc, w, ": connected\n\n"); err != nil {
		return
	}
	nextCheck := time.Now().Add(eventKeepalive)
	for {
		for _, row := range rows {
			if ctx.Err() != nil {
				return
			}
			if row.Event.Kind == domain.EventTokenRevoked && auth.TokenID != "" && row.Event.EntityID == auth.TokenID {
				rt.cancelTokenStreams(auth.TokenID)
				return
			}
			if row.Cursor <= cursor {
				continue
			}
			if strings.ContainsAny(string(row.Event.Kind), "\r\n") {
				return
			}
			data, err := json.Marshal(row)
			if err != nil {
				return
			}
			frame := fmt.Sprintf("id: %d\nevent: %s\ndata: %s\n\n", row.Cursor, row.Event.Kind, data)
			if err := flushEvent(rc, w, frame); err != nil {
				return
			}
			cursor = row.Cursor
		}
		if len(rows) == 0 {
			if err := rt.waitForEvents(ctx, cursor, time.Until(nextCheck)); err != nil {
				return
			}
		}
		if !time.Now().Before(nextCheck) {
			auth, err := rt.authenticate(r)
			if err != nil || role(auth)&viewerReads == 0 {
				return
			}
			if err := flushEvent(rc, w, ": ping\n\n"); err != nil {
				return
			}
			nextCheck = time.Now().Add(eventKeepalive)
		}
		rows, err = rt.cfg.Service.Outbox(ctx, cursor, eventBatch)
		if err != nil || ctx.Err() != nil {
			return
		}
	}
}

func (s *Server) waitForEvents(ctx context.Context, cursor int64, remaining time.Duration) error {
	if s.cfg.Outbox == nil {
		timer := time.NewTimer(min(pollInterval, remaining))
		defer timer.Stop()
		select {
		case <-timer.C:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	wait, cancel := context.WithTimeout(ctx, remaining)
	defer cancel()
	err := s.cfg.Outbox.Wait(wait, cursor)
	if errors.Is(err, context.DeadlineExceeded) {
		return ctx.Err()
	}
	return err
}

func flushEvent(rc *http.ResponseController, w http.ResponseWriter, frame string) error {
	_ = rc.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(w, frame); err != nil {
		return err
	}
	if err := rc.Flush(); err != nil {
		return err
	}
	_ = rc.SetWriteDeadline(time.Time{})
	return nil
}

func eventsQuery(after int64) url.Values {
	return url.Values{"after": {strconv.FormatInt(after, 10)}}
}
