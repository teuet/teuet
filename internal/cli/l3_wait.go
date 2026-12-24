package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

// waitTimeoutExitCode is `l3 wait`'s distinct exit status (SPEC §7.4, §14.1) for a timeout,
// separate from 0 (new items), 1 (a real error), and 2 (a usage error).
const waitTimeoutExitCode = 3

// waitClientGrace extends the client-side deadline past each poll's own timeout (which the
// request also tells the server to honor) so the server's own graceful TimedOut response, not a
// raced local context cancellation, is what ends the call.
const waitClientGrace = 15 * time.Second

// maxPollDuration bounds every HTTP long-poll `l3 wait` makes. A hosted L3 sits behind a
// Cloudflare tunnel whose own idle timeout (~100s, observed as HTTP 524) is well under the
// --timeout a caller may ask for; keeping each request short avoids racing it, and the command
// loops internally, spending the --timeout budget across as many such polls as it takes.
// It's a var, not a const, so a test can shrink it instead of waiting out a real 50s poll.
var maxPollDuration = 50 * time.Second

// minPollDuration is the smallest remaining budget worth spending on another poll: the server
// only accepts a whole number of seconds for ?timeout= (SPEC §7.4), so anything shorter would
// either round down to zero and be rejected, or buy too little waiting to be worth a round trip.
const minPollDuration = 1 * time.Second

// gatewayRetryBackoff is the pause before retrying a transient gateway error. It's a var, not a
// const, so a test can shrink it instead of waiting out a real backoff.
var gatewayRetryBackoff = time.Second

// errWaitTimedOut is `l3 wait`'s timeout outcome: nothing the inbox router would address to the
// caller appeared before --timeout, as opposed to a real failure.
var errWaitTimedOut = errors.New("l3 wait: timed out; nothing new was addressed to you")

// waitAPI is the one read `l3 wait` needs, local or remote (SPEC §11.1): both resolve to the
// same dial()ed client, so the command never special-cases a joined profile.
type waitAPI interface {
	WaitInbox(ctx context.Context, req kernel.WaitInboxRequest) (domain.WaitInboxResult, error)
}

type waitConfig struct {
	Target     targetOptions
	Cursor     int64 // -1 means unset: read CursorFile, defaulting to 0
	CursorFile string
	Timeout    time.Duration
	DossierID  domain.ID
	Owner      domain.ID
	Output     outputMode
}

func parseL3WaitArgs(args []string) (waitConfig, error) {
	p := newOperatorOptions("l3 wait")
	server := p.String("server", "", "remote team server URL")
	tokenFile := p.String("token-file", "", "private bearer token file")
	after := p.Int64("after", -1, "outbox cursor to wait after; defaults to --cursor-file's stored value")
	cursorFile := p.String("cursor-file", "", "client-owned file holding the outbox cursor between calls")
	timeout := p.Duration("timeout", 5*time.Minute, "how long to wait before exiting with the timeout status")
	dossier := p.String("dossier", "", "also return once this dossier's state changes (e.g. to delivered)")
	owner := p.String("owner", "", "addressee to watch (defaults to the authenticated owner)")
	if err := p.parse(args); err != nil {
		return waitConfig{}, err
	}
	if *after < -1 {
		return waitConfig{}, errors.New("--after must be a nonnegative outbox cursor")
	}
	if *after == -1 && strings.TrimSpace(*cursorFile) == "" {
		return waitConfig{}, errors.New("--after or --cursor-file is required")
	}
	if *timeout <= 0 {
		return waitConfig{}, errors.New("--timeout must be positive")
	}
	return waitConfig{
		Target:     targetOptions{strings.TrimSpace(*server), strings.TrimSpace(*tokenFile)},
		Cursor:     *after,
		CursorFile: strings.TrimSpace(*cursorFile),
		Timeout:    *timeout,
		DossierID:  domain.ID(strings.TrimSpace(*dossier)),
		Owner:      domain.ID(strings.TrimSpace(*owner)),
		Output:     p.outputMode(),
	}, nil
}

// runL3Wait spends cfg.Timeout as a series of short polls (at most maxPollDuration each) rather
// than one long request, so an intermediary gateway's own idle timeout never cuts the call off
// mid-wait. A poll that comes back with a transient gateway error (502/503/504/524, connection
// reset) is retried after a short backoff, still inside the --timeout budget; it only surfaces as
// an error once the budget runs out without ever completing a poll.
func runL3Wait(ctx context.Context, cfg waitConfig, stdout io.Writer, jsonOut bool, client waitAPI) error {
	if cfg.CursorFile != "" {
		// Keep the lock inode stable while writeCursorFile replaces the cursor.
		lock, err := openPrivate(cfg.CursorFile+".lock", os.O_CREATE|os.O_RDWR)
		if err != nil {
			return fmt.Errorf("open lock for cursor file %s: %w", cfg.CursorFile, err)
		}
		defer lock.Close()
		acquired, err := tryFileLock(lock)
		if err != nil {
			return fmt.Errorf("lock cursor file %s: %w", cfg.CursorFile, err)
		}
		if !acquired {
			return fmt.Errorf("cursor file %s is already in use by another l3 wait", cfg.CursorFile)
		}
	}
	cursor := cfg.Cursor
	if cursor < 0 {
		read, err := readCursorFile(cfg.CursorFile)
		if err != nil {
			return err
		}
		cursor = read
	}
	deadline := time.Now().Add(cfg.Timeout)
	var last *domain.WaitInboxResult
	var lastErr error
	for time.Until(deadline) >= minPollDuration {
		pollTimeout := time.Until(deadline)
		if pollTimeout > maxPollDuration {
			pollTimeout = maxPollDuration
		}
		result, err := pollWaitInbox(ctx, client, cfg, cursor, pollTimeout)
		if err != nil {
			lastErr = err
			if !isRetryableGatewayError(err) {
				return err
			}
			if sleepErr := sleepBeforeRetry(ctx, deadline); sleepErr != nil {
				return sleepErr
			}
			continue
		}
		lastErr = nil
		last = &result
		cursor = result.Cursor
		if !result.TimedOut {
			if err := finishWait(stdout, result, jsonOut); err != nil {
				return err
			}
		}
		if cfg.CursorFile != "" {
			if err := writeCursorFile(cfg.CursorFile, result.Cursor); err != nil {
				return err
			}
		}
		if !result.TimedOut {
			return nil
		}
	}
	if last != nil {
		return finishWait(stdout, *last, jsonOut)
	}
	if lastErr != nil {
		return lastErr
	}
	return finishWait(stdout, domain.WaitInboxResult{TimedOut: true, Cursor: cursor, Owner: cfg.Owner}, jsonOut)
}

func tryFileLock(file *os.File) (bool, error) {
	err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
		return false, nil
	}
	return err == nil, err
}

// pollWaitInbox makes one bounded long-poll request, asking the server to honor pollTimeout and
// giving the call waitClientGrace beyond that so the server's own graceful response, not a raced
// local context cancellation, is what ends it.
func pollWaitInbox(ctx context.Context, client waitAPI, cfg waitConfig, cursor int64, pollTimeout time.Duration) (domain.WaitInboxResult, error) {
	pollCtx, cancel := context.WithTimeout(ctx, pollTimeout+waitClientGrace)
	defer cancel()
	return client.WaitInbox(pollCtx, kernel.WaitInboxRequest{
		Owner: cfg.Owner, Cursor: cursor, DossierID: cfg.DossierID, Timeout: pollTimeout,
	})
}

// sleepBeforeRetry pauses for gatewayRetryBackoff, capped to what's left of the --timeout budget,
// before another poll attempt; it returns early if ctx is done.
func sleepBeforeRetry(ctx context.Context, deadline time.Time) error {
	wait := gatewayRetryBackoff
	if remaining := time.Until(deadline); remaining < wait {
		if remaining <= 0 {
			return nil
		}
		wait = remaining
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// isRetryableGatewayError reports a transient intermediary failure worth retrying inside the
// --timeout budget: a gateway error status (502/503/504/524) or a reset connection, as opposed to
// a real failure from the server itself.
func isRetryableGatewayError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, status := range [...]string{"502", "503", "504", "524"} {
		if strings.Contains(msg, "API returned HTTP "+status) {
			return true
		}
	}
	return strings.Contains(strings.ToLower(msg), "connection reset")
}

func finishWait(stdout io.Writer, result domain.WaitInboxResult, jsonOut bool) error {
	if err := writeWaitResult(stdout, result, jsonOut); err != nil {
		return err
	}
	if result.TimedOut {
		return errWaitTimedOut
	}
	return nil
}

// readCursorFile reads the client-owned outbox cursor (SPEC §7.4): an absent file starts at 0,
// the ledger's own earliest cursor, so a first call watches the whole current inbox.
func readCursorFile(path string) (int64, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	cursor, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("cursor file %s: %w", path, err)
	}
	return cursor, nil
}

func writeCursorFile(path string, cursor int64) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.FormatInt(cursor, 10)+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func writeWaitResult(w io.Writer, res domain.WaitInboxResult, jsonOut bool) error {
	if jsonOut {
		return writeJSON(w, res)
	}
	_, err := io.WriteString(w, formatWaitResult(res))
	return err
}

func formatWaitResult(res domain.WaitInboxResult) string {
	if res.TimedOut {
		return fmt.Sprintf("l3 wait: timed out at cursor %d; nothing new was addressed to %s\n", res.Cursor, res.Owner)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "l3 wait: new items for %s (cursor %d)\n", res.Owner, res.Cursor)
	if res.HasMore {
		fmt.Fprintf(&b, "  returned %d items; more outbox rows remain\n", res.Count)
	}
	b.WriteString(waitLines(res))
	return b.String()
}

// waitLines says what happened, one line for each, and counts the open decisions it does not name.
func waitLines(res domain.WaitInboxResult) string {
	var b strings.Builder
	for _, line := range res.Status {
		fmt.Fprintf(&b, "  %s\n", statusText(line, res.AsOf))
	}
	b.WriteString(formatNotices(res.Notices))
	if d := res.Dossier; d != nil && domain.TerminalState(d.State) {
		fmt.Fprintf(&b, "  %s [%s]  is now %s\n", d.DisplayTitle(), shortID(d.ID), d.State)
	}
	if len(res.Summary) > 0 {
		fmt.Fprintf(&b, "Summary (%d):\n", len(res.Summary))
		for _, line := range res.Summary {
			fmt.Fprintf(&b, "  %s\n", line)
		}
	}
	others := 0
	for _, open := range res.Open {
		if !slices.ContainsFunc(res.Status, func(l domain.StatusLine) bool { return l.Key() == open.Key() }) {
			others++
		}
	}
	if others > 0 {
		fmt.Fprintf(&b, "  other open decisions, not repeated here: %d; `teuet status` lists them\n", others)
	}
	return b.String()
}

func formatNotices(notices []domain.WaitNotice) string {
	var b strings.Builder
	for _, n := range notices {
		fmt.Fprintf(&b, "  %s %s from %s: %s\n", n.Kind, cmp.Or(n.Handle, shortID(n.DossierID)), n.Author.ID, n.Text)
	}
	return b.String()
}
