package plugin

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/teuet/teuet/internal/merge"
)

const defaultCancelGrace = 300 * time.Millisecond

type host struct {
	cancelGrace time.Duration
}

type lineMsg struct {
	line []byte
	err  error
}

type hostRuntime struct {
	hs          Handshake
	process     *process
	stdin       io.WriteCloser
	stdout      io.ReadCloser
	stderr      *boundedBuffer
	lines       chan lineMsg
	closed      chan struct{}
	cancelGrace time.Duration
	opMu        sync.Mutex
	// writeMu serializes every stdin write, including ones that race a long-running
	// Start/Resume still holding opMu: cancel and inject (SPEC §2.7) both write directly to stdin without waiting for opMu.
	writeMu   sync.Mutex
	nextID    uint64
	closeOnce sync.Once
}

// IsProcessRuntime reports whether the host launched the runtime as a subprocess.
func IsProcessRuntime(rt Runtime) bool {
	_, ok := rt.(*hostRuntime)
	return ok
}

func (h *host) StartRuntime(ctx context.Context, command string, args ...string) (Runtime, error) {
	return h.startRuntime(ctx, "", MergeEnv(nil, nil), command, args...)
}

func (h *host) startRuntime(ctx context.Context, dir string, env []string, command string, args ...string) (Runtime, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(command) == "" {
		return nil, errors.New("runtime command is required")
	}
	cmd := detachedCommand(dir, slices.Concat(env, merge.CommandEnv(ctx)), command, args...)
	in, stdin, err := commandInput(cmd)
	if err != nil {
		return nil, fmt.Errorf("runtime stdin pipe: %w", err)
	}
	stderr := &boundedBuffer{limit: 16 << 10}
	cmd.Stderr = stderr
	p, stdout, err := startWithOutput(ctx, cmd)
	_ = in.Close()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("start runtime %q: %w", command, err)
	}
	rt := &hostRuntime{
		process: p, stdin: stdin, stdout: stdout, stderr: stderr,
		lines: make(chan lineMsg, 16), closed: make(chan struct{}),
		cancelGrace: cmp.Or(h.cancelGrace, defaultCancelGrace),
	}
	go rt.readOutput()
	if err := rt.readHandshake(ctx); err != nil {
		rt.shutdown(true)
		return nil, err
	}
	return rt, nil
}

func (r *hostRuntime) readOutput() {
	defer close(r.lines)
	defer r.stdout.Close()
	send := func(msg lineMsg) error {
		select {
		case r.lines <- msg:
			return nil
		case <-r.closed:
			return io.ErrClosedPipe
		}
	}
	if err := readLines(r.stdout, func(line []byte) error { return send(lineMsg{line: line}) }); err != nil {
		_ = send(lineMsg{err: err})
	}
}

func (r *hostRuntime) readHandshake(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case msg, ok := <-r.lines:
		if !ok {
			_ = r.Close()
			return fmt.Errorf("%w: runtime exited before handshake%s", ErrBadHandshake, r.stderrSuffix())
		}
		if msg.err != nil {
			return fmt.Errorf("%w: read handshake: %v", ErrBadHandshake, msg.err)
		}
		if err := json.Unmarshal(msg.line, &r.hs); err != nil {
			return fmt.Errorf("%w: decode handshake: %v", ErrBadHandshake, err)
		}
		return ValidateHandshake(r.hs, KindRuntime)
	}
}

func (r *hostRuntime) Handshake() Handshake {
	hs := r.hs
	hs.Capabilities = slices.Clone(hs.Capabilities)
	hs.InstructionSurfaceFiles = slices.Clone(hs.InstructionSurfaceFiles)
	if hs.CacheWriteReadRatio != nil {
		v := *hs.CacheWriteReadRatio
		hs.CacheWriteReadRatio = &v
	}
	if hs.CacheWriteReadRatio1h != nil {
		v := *hs.CacheWriteReadRatio1h
		hs.CacheWriteReadRatio1h = &v
	}
	if len(hs.DefaultModels) > 0 {
		defaults := make([]DefaultModel, len(hs.DefaultModels))
		for i, d := range hs.DefaultModels {
			if d.Cost != nil {
				v := *d.Cost
				d.Cost = &v
			}
			defaults[i] = d
		}
		hs.DefaultModels = defaults
	}
	return hs
}

func (r *hostRuntime) Probe(ctx context.Context, req ProbeRequest) (ProbeResponse, error) {
	resp, err := r.request(ctx, wireRequest{Op: "probe", Probe: &req}, "probe_result", nil)
	if err != nil {
		return ProbeResponse{}, err
	}
	if resp.Probe == nil {
		return ProbeResponse{}, errors.New("probe response missing payload")
	}
	return *resp.Probe, nil
}

// Login proxies a login request over the wire, always: an adapter that never declared
// CapabilityLogin simply answers with the "login not supported" error (serve.go), so callers
// check the handshake capability first to avoid the round trip.
func (r *hostRuntime) Login(ctx context.Context, req LoginRequest) (LoginResponse, error) {
	resp, err := r.request(ctx, wireRequest{Op: "login", Login: &req}, "login_result", nil)
	if err != nil {
		return LoginResponse{}, err
	}
	if resp.Login == nil {
		return LoginResponse{}, errors.New("login response missing payload")
	}
	return *resp.Login, nil
}

func (r *hostRuntime) Start(ctx context.Context, req StartRequest, onEvent func(Event) error) error {
	_, err := r.request(ctx, wireRequest{Op: "start", Start: &req}, "done", onEvent)
	return err
}

func (r *hostRuntime) Resume(ctx context.Context, req StartRequest, onEvent func(Event) error) error {
	if strings.TrimSpace(req.SessionID) == "" {
		return ErrMissingSessionID
	}
	_, err := r.request(ctx, wireRequest{Op: "resume", Start: &req}, "done", onEvent)
	return err
}

func (r *hostRuntime) request(ctx context.Context, req wireRequest, terminal string, onEvent func(Event) error) (wireResponse, error) {
	if err := ctx.Err(); err != nil {
		return wireResponse{}, err
	}
	r.opMu.Lock()
	defer r.opMu.Unlock()
	select {
	case <-r.closed:
		return wireResponse{}, errors.New("runtime plugin is closed")
	default:
	}
	r.nextID++
	req.ID = strconv.FormatUint(r.nextID, 10)
	if err := r.writeLine(req); err != nil {
		return wireResponse{}, err
	}
	for {
		select {
		case <-ctx.Done():
			r.cancelOperation(req.ID, terminal, onEvent)
			return wireResponse{}, ctx.Err()
		case msg, ok := <-r.lines:
			if !ok {
				_ = r.Close()
				return wireResponse{}, fmt.Errorf("runtime exited during %s%s", req.Op, r.stderrSuffix())
			}
			var resp wireResponse
			if msg.err != nil {
				r.shutdown(true)
				return wireResponse{}, fmt.Errorf("read %s response: %w", req.Op, msg.err)
			}
			if err := json.Unmarshal(msg.line, &resp); err != nil {
				r.shutdown(true)
				return wireResponse{}, fmt.Errorf("decode %s response: %w", req.Op, err)
			}
			if resp.ID != "" && resp.ID != req.ID {
				continue
			}
			if resp.Type == terminal {
				switch resp.Error {
				case "":
					return resp, nil
				case ErrMissingSessionID.Error():
					return resp, ErrMissingSessionID
				default:
					return resp, errors.New(resp.Error)
				}
			}
			if terminal != "done" || resp.Type != "event" || resp.Event == nil {
				r.shutdown(true)
				return wireResponse{}, fmt.Errorf("unexpected response type %q for %s", resp.Type, req.Op)
			}
			if err := validateEvent(*resp.Event); err != nil {
				r.shutdown(true)
				return wireResponse{}, fmt.Errorf("invalid runtime event: %w", err)
			}
			if onEvent != nil {
				if err := onEvent(*resp.Event); err != nil {
					r.cancelOperation(req.ID, terminal, nil)
					return wireResponse{}, err
				}
			}
		}
	}
}

// writeLine serializes stdin writes against a concurrent Inject (SPEC §2.7): the single stdin pipe is otherwise unsynchronized across request() (which
// holds opMu for an entire Start/Resume) and Inject, which deliberately does not.
func (r *hostRuntime) writeLine(v any) error {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	return writeJSONLine(r.stdin, v)
}

// Inject writes one live turn to the adapter's stdin without waiting for opMu, so it
// reaches the adapter while a Start/Resume on the same runtime is still in flight
// (SPEC §2.7). Fire-and-forget: any adapter reply arrives as an
// ordinary Output event on the request() loop already reading that run's stream, not
// as a reply to this call.
func (r *hostRuntime) Inject(ctx context.Context, req InjectRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-r.closed:
		return errors.New("runtime plugin is closed")
	default:
	}
	return r.writeLine(wireRequest{Op: "inject", Inject: &req})
}

func (r *hostRuntime) cancelOperation(id, terminal string, onEvent func(Event) error) {
	_ = r.writeLine(wireRequest{ID: id, Op: "cancel"})
	timer := time.NewTimer(r.cancelGrace)
	defer timer.Stop()
	// Deliver events already emitted or flushed before the terminal response so an
	// interrupt does not drop the runtime's session ID or final usage.
	handle := func(msg lineMsg, ok bool) bool {
		if !ok || msg.err != nil {
			r.shutdown(ok)
			return true
		}
		var resp wireResponse
		if json.Unmarshal(msg.line, &resp) != nil || (resp.ID != "" && resp.ID != id) {
			return false
		}
		if resp.Type == terminal {
			return true
		}
		if terminal == "done" && resp.Type == "event" && resp.Event != nil && onEvent != nil && validateEvent(*resp.Event) == nil {
			if onEvent(*resp.Event) != nil {
				onEvent = nil
			}
		}
		return false
	}
	for {
		select {
		case <-timer.C:
			for {
				select {
				case msg, ok := <-r.lines:
					if handle(msg, ok) {
						return
					}
				default:
					r.shutdown(true)
					return
				}
			}
		case msg, ok := <-r.lines:
			if handle(msg, ok) {
				return
			}
		}
	}
}

func (r *hostRuntime) Close() error {
	r.shutdown(false)
	return nil
}

// Closed reports that the process has ended for good, for example because it did not answer a cancel.
func (r *hostRuntime) Closed() bool {
	select {
	case <-r.closed:
		return true
	default:
		return false
	}
}

// Pgid reports the adapter leader's own pid, which detachedCommand's Setpgid also makes
// its process group ID. It is unknown once the process has exited.
func (r *hostRuntime) Pgid() (int, bool) {
	if r.process == nil {
		return 0, false
	}
	select {
	case <-r.process.done:
		return 0, false
	default:
		return r.process.group.pid(), true
	}
}

func (r *hostRuntime) shutdown(force bool) {
	r.closeOnce.Do(func() {
		close(r.closed)
		_ = r.stdin.Close()
		if !force {
			select {
			case <-r.process.done:
			case <-time.After(r.cancelGrace):
				force = true
			}
		}
		if force {
			r.process.group.kill()
		}
		_ = r.stdout.Close()
		<-r.process.done
	})
}

func (r *hostRuntime) stderrSuffix() string {
	if s := compactMessage(r.stderr.String()); s != "" {
		return ": " + s
	}
	return ""
}
