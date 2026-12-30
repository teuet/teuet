package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/testutil/testcmd"
)

const transcriptDir = "testdata/transcripts"

type transcriptRun struct {
	op     string
	start  StartRequest
	events []Event
	cancel bool
	done   *wireResponse
}

func readAdapterTranscript(t *testing.T, path, cwd string) (Handshake, []transcriptRun) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	var hs Handshake
	var runs []transcriptRun
	err = readLines(f, func(line []byte) error {
		var frame struct {
			Handshake
			wireResponse
			Op    string        `json:"op"`
			Start *StartRequest `json:"start"`
		}
		if err := json.Unmarshal(line, &frame); err != nil {
			return err
		}
		if hs.Kind == "" {
			hs = frame.Handshake
			return ValidateHandshake(hs, KindRuntime)
		}
		if frame.Op == "start" || frame.Op == "resume" {
			if frame.Start == nil || frame.ID != fmt.Sprint(len(runs)+1) ||
				(len(runs) > 0 && runs[len(runs)-1].done == nil) {
				return fmt.Errorf("unexpected request: %s", line)
			}
			frame.Start.CWD = cwd
			runs = append(runs, transcriptRun{op: frame.Op, start: *frame.Start})
			return nil
		}
		if len(runs) == 0 || runs[len(runs)-1].done != nil || frame.ID != fmt.Sprint(len(runs)) {
			return fmt.Errorf("frame outside its request: %s", line)
		}
		run := &runs[len(runs)-1]
		switch {
		case frame.Type == "event" && frame.Event != nil && !run.cancel:
			run.events = append(run.events, *frame.Event)
		case frame.Op == "cancel" && len(run.events) > 0 && !run.cancel:
			run.cancel = true
		case frame.Type == "done":
			run.done = &frame.wireResponse
		default:
			return fmt.Errorf("unexpected frame: %s", line)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if len(runs) == 0 {
		t.Fatalf("%s has no runs", path)
	}
	return hs, runs
}

func TestAdapterTranscriptsSessionResumeCancelTerminal(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	runAdapterTranscripts(t, bin, "")
}

func TestAdapterTranscriptsAgainstExternalOptIn(t *testing.T) {
	bin := os.Getenv("TEUET_TEST_ADAPTER")
	if bin == "" {
		t.Skip("set TEUET_TEST_ADAPTER to the path of a transcript-compatible adapter binary")
	}
	abs, err := filepath.Abs(bin)
	if err != nil {
		t.Fatal(err)
	}
	helper, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	runAdapterTranscripts(t, helper, abs)
}

func runAdapterTranscripts(t *testing.T, helper, external string) {
	t.Helper()
	for _, name := range []string{"session", "error", "eof"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(transcriptDir, "adapter-"+name+".jsonl")
			cwd := t.TempDir()
			_, runs := readAdapterTranscript(t, path, cwd)
			ctx, stop := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
			defer stop()

			bin, args := helper, []string{"-test.run=^TestAdapterTranscriptProcess$", "--", path, cwd}
			if external != "" {
				bin, args = external, nil
				if name == "eof" {
					bin, args = helper, []string{"-test.run=^TestAdapterTranscriptProcess$", "--", "--eof", external}
				}
			}
			rt, err := NewHost().StartRuntime(ctx, bin, args...)
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Close()

			var sessionID string
			for _, run := range runs {
				runCtx, cancel := context.WithCancel(ctx)
				invoke := rt.Start
				if run.op == "resume" {
					invoke = rt.Resume
					if external != "" {
						run.start.SessionID = sessionID
					}
				}
				var events []Event
				err := invoke(runCtx, run.start, func(event Event) error {
					events = append(events, event)
					if run.cancel && ((external == "" && len(events) == len(run.events)) ||
						(external != "" && event.Exit == nil && event.Error == nil)) {
						cancel()
					}
					return nil
				})
				cancel()

				if external != "" {
					checkExternalEvents(t, run, events, &sessionID)
				} else if !reflect.DeepEqual(events, run.events) {
					t.Fatalf("%s events = %s, want %s", run.op, transcriptJSON(events), transcriptJSON(run.events))
				}
				switch {
				case run.cancel:
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("%s error = %v, want context.Canceled", run.op, err)
					}
				case run.done == nil:
					if err == nil || !strings.HasPrefix(err.Error(), "runtime exited during "+run.op) {
						t.Fatalf("%s without done error = %v, want abrupt EOF", run.op, err)
					}
				case run.done.Error != "":
					if external != "" && err == nil {
						break // A reported error event may be followed by a successful done frame.
					}
					if err == nil || err.Error() != run.done.Error {
						t.Fatalf("%s error = %v, want %q", run.op, err, run.done.Error)
					}
				case err != nil:
					t.Fatalf("%s: %v", run.op, err)
				}
			}
		})
	}
}

func checkExternalEvents(t *testing.T, run transcriptRun, events []Event, sessionID *string) {
	t.Helper()
	if run.done == nil || run.done.Error == "" {
		for _, event := range events {
			if event.Error != nil {
				t.Fatalf("%s unexpected error event %s", run.op, transcriptJSON(event))
			}
		}
	}
	for _, want := range run.events {
		matched := false
		for len(events) > 0 && !matched {
			got := events[0]
			events = events[1:]
			switch {
			case run.cancel:
				matched = got.Exit == nil && got.Error == nil
			case want.SessionID != "":
				matched = strings.TrimSpace(got.SessionID) != ""
				if matched {
					*sessionID = got.SessionID
				}
			case want.Exit != nil:
				matched = got.Exit != nil && got.Exit.Code == want.Exit.Code
			case want.Error != nil:
				matched = got.Error != nil && got.Error.Class == want.Error.Class
			}
		}
		if !matched {
			t.Fatalf("%s missing transcript event %s", run.op, transcriptJSON(want))
		}
	}
}

func transcriptJSON(v any) string {
	data, _ := json.Marshal(v)
	return string(data)
}

// TestAdapterTranscriptProcess is the subprocess entry point used by the local replay.
func TestAdapterTranscriptProcess(t *testing.T) {
	args := os.Args
	if len(args) < 4 || args[len(args)-3] != "--" {
		return
	}
	if args[len(args)-2] == "--eof" {
		if err := replayUntilDone(t.Context(), args[len(args)-1]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	hs, runs := readAdapterTranscript(t, args[len(args)-2], args[len(args)-1])
	handler := &transcriptAdapter{runs: runs}
	if err := ServeRuntime(t.Context(), os.Stdin, os.Stdout, hs, handler); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0) // Keep the Go test runner's output off the wire.
}

// replayUntilDone puts a transport break after the external adapter's events.
func replayUntilDone(ctx context.Context, bin string) error {
	cmd := exec.CommandContext(ctx, bin)
	cmd.Stdin, cmd.Stderr = os.Stdin, os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	err = readLines(stdout, func(line []byte) error {
		var frame wireResponse
		if json.Unmarshal(line, &frame) == nil && frame.Type == "done" {
			return io.EOF
		}
		_, err := fmt.Fprintln(os.Stdout, string(line))
		return err
	})
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

type transcriptAdapter struct {
	runs []transcriptRun
}

func (*transcriptAdapter) Probe(context.Context, ProbeRequest) (ProbeResponse, error) {
	return ProbeResponse{}, errors.New("probe is outside the transcript")
}

func (a *transcriptAdapter) Start(ctx context.Context, req StartRequest, emit func(Event) error) error {
	return a.run(ctx, "start", req, emit)
}

func (a *transcriptAdapter) Resume(ctx context.Context, req StartRequest, emit func(Event) error) error {
	return a.run(ctx, "resume", req, emit)
}

func (a *transcriptAdapter) run(ctx context.Context, op string, req StartRequest, emit func(Event) error) error {
	if len(a.runs) == 0 {
		return fmt.Errorf("unexpected %s after end of transcript", op)
	}
	run := a.runs[0]
	a.runs = a.runs[1:]
	if op != run.op || !reflect.DeepEqual(req, run.start) {
		return fmt.Errorf("got %s %s, want %s %s", op, transcriptJSON(req), run.op, transcriptJSON(run.start))
	}
	for _, event := range run.events {
		if err := emit(event); err != nil {
			return err
		}
	}
	if run.cancel {
		<-ctx.Done()
		return ctx.Err()
	}
	if run.done == nil {
		os.Exit(0) // Close stdout without a done frame.
	}
	if run.done.Error != "" {
		return errors.New(run.done.Error)
	}
	return nil
}
