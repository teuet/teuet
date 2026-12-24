package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/steer"
)

const maxRequest = 1 << 20

var errWatcherUnavailable = errors.New("watcher is unavailable; start teuet watch")

var quietHTTPLog = log.New(io.Discard, "", 0)

type request struct {
	session        string            // Client only. Sent in the session header, never the JSON body.
	Args           []string          `json:"args,omitempty"`
	Directory      string            `json:"directory"`
	Registration   *nodeRegistration `json:"node_registration,omitempty"`
	JournalContent []byte            `json:"journal_content,omitempty"` // Base64 keeps any bounded input within maxRequest.
}

type response struct {
	Result json.RawMessage `json:"result,omitempty"`
	Text   string          `json:"text,omitempty"`
	Error  string          `json:"error,omitempty"`
	Code   string          `json:"code,omitempty"`
}

func (s *operator) handleCommand(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost || r.URL.Path != "/command" {
		writeResponse(w, http.StatusNotFound, response{Error: "unknown command endpoint"})
		return
	}
	// The legacy Unix contract executes as the local owner.
	if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
		writeResponse(w, http.StatusForbidden, response{Error: "legacy commands require the local Unix owner"})
		return
	}
	req, err := readRequest[request](w, r)
	if err != nil || !filepath.IsAbs(req.Directory) {
		writeResponse(w, http.StatusBadRequest, response{Error: "invalid command request"})
		return
	}
	var run operation
	var localPlanner bool
	if reg := req.Registration; reg != nil {
		if len(req.Args) != 0 || req.JournalContent != nil {
			writeResponse(w, http.StatusBadRequest, response{Error: "invalid command request"})
			return
		}
		if err := errors.Join(validateTokenHash(reg.TokenHash), reg.validateQuotaSharing()); err != nil {
			writeResponse(w, http.StatusBadRequest, response{Error: err.Error()})
			return
		}
		run = func(ctx context.Context, s *operator, _ string) (opResult, error) {
			return s.registerNode(ctx, *reg)
		}
	} else {
		parsed, err := parseOperatorInput(req.Args, bytes.NewReader(req.JournalContent))
		if err != nil {
			writeResponse(w, http.StatusBadRequest, response{Error: err.Error()})
			return
		}
		if req.JournalContent != nil && parsed.journalContent == nil {
			writeResponse(w, http.StatusBadRequest, response{Error: "invalid command request"})
			return
		}
		run, localPlanner = parsed.run, parsed.localPlanner
	}
	if !localPlanner && len(r.Header.Values(api.L3SessionHeader)) != 0 {
		writeResponse(w, http.StatusForbidden, response{Error: "session not allowed for this local command"})
		return
	}
	res, err := run(r.Context(), s, req.Directory)
	if errors.Is(err, kernel.ErrStaleEpoch) {
		writeResponse(w, http.StatusConflict, response{Error: err.Error(), Code: "stale_epoch"})
		return
	}
	if err != nil && r.Context().Err() != nil {
		panic(http.ErrAbortHandler) // a stopping watcher refuses nothing
	}
	if err != nil {
		writeResponse(w, http.StatusUnprocessableEntity, response{Error: err.Error()})
		return
	}
	status, rejection := steerStatus(res)
	writeResult(w, r, status, response{Text: res.text, Error: rejection}, res.data, "could not encode command result")
}

func steerStatus(res opResult) (int, string) {
	if result, ok := res.data.(steer.Result); ok {
		switch result.Outcome {
		case steer.Stale:
			return http.StatusConflict, "stale steer; use the current revision and review the delta"
		case steer.RateLimited:
			return http.StatusTooManyRequests, result.RateLimitMessage()
		}
	}
	return http.StatusOK, ""
}

func writeResult(w http.ResponseWriter, r *http.Request, status int, message response, result any, onError string) {
	data, err := encodeNoEscape(result)
	if err != nil {
		api.LogFailure(r, err)
		writeResponse(w, http.StatusInternalServerError, response{Error: onError})
		return
	}
	message.Result = data
	writeResponse(w, status, message)
}

func readRequest[T any](w http.ResponseWriter, r *http.Request) (T, error) {
	body := http.MaxBytesReader(w, r.Body, maxRequest)
	defer body.Close()
	return strictJSON[T](body)
}

func writeResponse(w http.ResponseWriter, status int, message response) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(5 * time.Second))
	data, err := encodeNoEscape(message)
	if err != nil {
		data, _ = encodeNoEscape(response{Error: "could not encode response"})
	}
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

// encodeNoEscape marshals v without HTML-escaping `<`, `>`, and `&`: dossier and
// goal text containing those characters is ordinary content, not markup, for
// every consumer of this socket (CLI, API, node agents) (N1; P2-6 belongs here,
// not in the client's own re-encode in writeJSON).
func encodeNoEscape(v any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func call(ctx context.Context, home string, args []string, stdout io.Writer, jsonOut bool) error {
	return callLocal(ctx, home, request{Args: args}, stdout, jsonOut)
}

func callLocal(ctx context.Context, home string, req request, stdout io.Writer, jsonOut bool) error {
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	req.Directory = cwd
	message, err := commandResponse(ctx, home, req)
	if err != nil {
		return err
	}
	return writeCallOutput(message, stdout, jsonOut)
}

func commandResponse(ctx context.Context, home string, req request) (response, error) {
	message, status, err := postSocket(ctx, home, "/command", "", req)
	if err == nil && message.Error == "" && (status != http.StatusOK || len(message.Result) == 0) {
		err = errors.New("invalid response from watcher")
	}
	return message, err
}

func postSocket(ctx context.Context, home, path, token string, payload any) (response, int, error) {
	if err := requireLedgerHome(home); err != nil {
		return response{}, 0, err
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return response{}, 0, err
	}
	client := &http.Client{Transport: unixTransport(home), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://teuet"+path, bytes.NewReader(data))
	if err != nil {
		return response{}, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if cmd, ok := payload.(request); ok && cmd.session != "" {
		req.Header.Set(api.L3SessionHeader, cmd.session)
	}
	res, err := client.Do(req)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
			err = errWatcherUnavailable
		}
		return response{}, 0, err
	}
	defer res.Body.Close()
	message, err := strictJSON[response](res.Body)
	if err != nil {
		err = fmt.Errorf("read watcher response: %w", err)
	}
	return message, res.StatusCode, err
}

func writeJSON(w io.Writer, value any) error {
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	encoder.SetEscapeHTML(false)
	return encoder.Encode(value)
}

func writeCallOutput(message response, stdout io.Writer, jsonOut bool) error {
	if len(message.Result) != 0 {
		if jsonOut || message.Text == "" {
			if err := writeJSON(stdout, message.Result); err != nil {
				return err
			}
		} else if _, err := io.WriteString(stdout, message.Text); err != nil {
			return err
		}
	}
	if message.Error != "" {
		return errors.New(message.Error)
	}
	if len(message.Result) == 0 {
		return errors.New("invalid response from watcher")
	}
	return nil
}

func unixTransport(home string) *http.Transport {
	return &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		dialer := net.Dialer{Timeout: 5 * time.Second}
		return dialer.DialContext(ctx, "unix", filepath.Join(home, socketName))
	}}
}
