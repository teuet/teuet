package plugin

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/merge"
)

type boundedBuffer struct {
	buf      []byte
	cut      bool
	next     int
	limit    int
	onOutput func()
	check    *checkOutput
	goOutput *goOutput
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	written := len(p)
	if len(p) > 0 && b.onOutput != nil {
		b.onOutput()
	}
	if b.check != nil {
		b.check.write(p)
	}
	if !b.cut {
		n := min(len(p), b.limit-len(b.buf))
		b.buf = append(b.buf, p[:n]...)
		p = p[n:]
		if len(p) == 0 {
			return written, nil
		}
		b.cut = true
		if b.goOutput != nil {
			b.goOutput.start(b.buf[:b.limit/2])
		}
	}
	// Keep the beginning for parsers and the end for the failure diagnostic.
	tail := b.buf[b.limit/2:]
	if b.goOutput != nil {
		n := min(len(p), len(tail)-b.next)
		b.goOutput.write(tail[b.next : b.next+n])
		b.goOutput.write(tail[:min(len(p)-n, b.next)])
		if len(p) > len(tail) {
			b.goOutput.write(p[:len(p)-len(tail)])
		}
	}
	if len(p) >= len(tail) {
		copy(tail, p[len(p)-len(tail):])
		b.next = 0
	} else {
		n := copy(tail[b.next:], p)
		copy(tail, p[n:])
		b.next = (b.next + len(p)) % len(tail)
	}
	return written, nil
}

func (b *boundedBuffer) String() string {
	if !b.cut {
		return string(b.buf)
	}
	head := b.limit / 2
	tail := b.buf[head:]
	if b.goOutput != nil {
		if out, ok := b.goOutput.render(b.buf[:head], tail[b.next:], tail[:b.next]); ok {
			return out
		}
	}
	if head < len(outputCut) {
		return string(b.buf[:head]) + string(tail[b.next:]) + string(tail[:b.next])
	}
	return string(b.buf[:head-len(outputCut)]) + outputCut + string(tail[b.next:]) + string(tail[:b.next])
}

type process struct {
	group *processGroup
	done  chan struct{}
	code  int
	err   error
}

// detachedCommand prepares a command in a process group of its own. When env carries the mark of a
// run, the command gets its own part of it for endLeft.
func detachedCommand(dir string, env []string, name string, args ...string) *exec.Cmd {
	cmd := platformCommand(env, name, args...)
	env = cmd.Env
	if len(marksIn(env)) > 0 {
		entry, _ := NewMark(env)
		env = append(slices.Clip(env), entry)
		cmd.WaitDelay = outputGrace
	}
	cmd.Dir, cmd.Env = dir, env
	return cmd
}

func startProcess(ctx context.Context, cmd *exec.Cmd) (*process, error) {
	group, err := startDetachedProcess(cmd)
	if err != nil {
		return nil, err
	}
	p := &process{group: group, done: make(chan struct{}), code: -1}
	go func() {
		p.code, p.err = group.wait(ctx)
		if errors.Is(p.err, exec.ErrWaitDelay) {
			p.err = nil // the command succeeded; only what it left held its output
		}
		close(p.done)
	}()
	return p, nil
}

// commandInput creates a pipe whose child end can be closed directly after starting.
func commandInput(cmd *exec.Cmd) (reader, writer *os.File, err error) {
	reader, writer, err = os.Pipe()
	if err == nil {
		cmd.Stdin = reader
	}
	return
}

// startWithOutput pipes stdout so the caller can drain buffered lines after Wait returns.
func startWithOutput(ctx context.Context, cmd *exec.Cmd) (*process, *os.File, error) {
	out, writer, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	defer writer.Close()
	cmd.Stdout = writer
	p, err := startProcess(ctx, cmd)
	if err != nil {
		_ = out.Close()
		return nil, nil, err
	}
	return p, out, nil
}

// watch terminates the process group if ctx cancels before the returned cleanup runs.
func (p *process) watch(ctx context.Context) func() {
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-ctx.Done():
			p.stop()
		case <-stop:
		}
	}()
	return func() {
		close(stop)
		<-done
	}
}

const terminationGrace = 250 * time.Millisecond

func (p *process) stop() {
	if p.group.terminate() {
		timer := time.NewTimer(terminationGrace)
		select {
		case <-p.done:
			timer.Stop()
		case <-timer.C:
		}
	}
	p.group.kill()
}

func (p *process) wait(ctx context.Context) (int, error) {
	<-p.done
	if err := ctx.Err(); err != nil {
		return p.code, err
	}
	return p.code, p.err
}

// RunCommandResult holds the captured output and exit code of a detached subprocess.
type RunCommandResult struct {
	Stdout    string
	Stderr    string
	ExitCode  int
	Duration  time.Duration
	TimeLimit time.Duration
}

// RunDetachedCommand feeds stdinBytes to a detached subprocess and kills its process group on cancellation.
func RunDetachedCommand(ctx context.Context, dir string, env []string, stdinBytes []byte, maxOutputBytes int, name string, args ...string) (RunCommandResult, error) {
	return runDetachedCommand(ctx, dir, env, stdinBytes, maxOutputBytes, nil, false, name, args...)
}

// ErrShellUnsupported reports that the shell required for a command check is missing.
var ErrShellUnsupported = errors.New("install Git for Windows to run shell checks")

// ShellPath finds the shell used for checks in the node environment.
func ShellPath() (string, error) { return shellPath(nil) }

func runDetachedCommand(ctx context.Context, dir string, env []string, stdinBytes []byte, maxOutputBytes int, onOutput func(), keepGoOutput bool, name string, args ...string) (RunCommandResult, error) {
	if err := ctx.Err(); err != nil {
		return RunCommandResult{ExitCode: -1}, err
	}
	if maxOutputBytes <= 0 {
		maxOutputBytes = 4 << 20
	}
	cmd := detachedCommand(dir, slices.Concat(env, merge.CommandEnv(ctx)), name, args...)
	stdout, stderr := boundedBuffer{limit: maxOutputBytes, onOutput: onOutput}, boundedBuffer{limit: maxOutputBytes, onOutput: onOutput}
	if keepGoOutput {
		stdout.goOutput, stderr.goOutput = &goOutput{}, &goOutput{}
	}
	if line, ok := ctx.Value(checkOutputKey{}).(func(string)); ok {
		stdout.check, stderr.check = &checkOutput{line: line}, &checkOutput{line: line}
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(stdinBytes), &stdout, &stderr
	start := time.Now()
	p, err := startProcess(ctx, cmd)
	if err != nil {
		return RunCommandResult{ExitCode: -1}, err
	}
	defer p.watch(ctx)()
	code, err := p.wait(ctx)
	if stdout.check != nil {
		stdout.check.flush()
		stdout.check.emit()
		stderr.check.flush()
		stderr.check.emit()
	}
	result := RunCommandResult{Stdout: commandOutput(stdout.String()), Stderr: commandOutput(stderr.String()),
		ExitCode: code, Duration: time.Since(start)}
	if deadline, ok := ctx.Deadline(); ok && errors.Is(err, context.DeadlineExceeded) {
		result.TimeLimit = max(time.Nanosecond, deadline.Sub(start))
	}
	return result, err
}

// ExchangeDetachedCommand supports request/reply protocols that interleave writes and
// reads. It kills and reaps the process on completion or cancellation.
func ExchangeDetachedCommand(ctx context.Context, dir string, env []string, exchange func(io.WriteCloser, io.Reader) error, name string, args ...string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cmd := detachedCommand(dir, slices.Concat(env, merge.CommandEnv(ctx)), name, args...)
	in, stdin, err := commandInput(cmd)
	if err != nil {
		return err
	}
	defer in.Close()
	defer stdin.Close()
	p, stdout, err := startWithOutput(ctx, cmd)
	if err != nil {
		return err
	}
	_ = in.Close()
	defer stdout.Close()

	ctx, cancel := context.WithCancel(ctx)
	stopped := make(chan struct{})
	context.AfterFunc(ctx, func() {
		p.group.abortExchange(stdin)
		_ = stdout.Close()
		close(stopped)
	})
	defer func() {
		cancel()
		<-stopped
		<-p.done
	}()
	err = exchange(stdin, stdout)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// StreamDetachedCommand passes nonempty stdout lines to onLine and captures stderr.
// On Windows it retries silent DLL initialization failures twice.
func StreamDetachedCommand(ctx context.Context, dir string, env []string, stdinBytes []byte, onLine func([]byte) error, name string, args ...string) (stderr string, exitCode int, err error) {
	return streamDetachedCommand(ctx, runtime.GOOS, func(cmd *exec.Cmd) (*process, *os.File, error) { return startWithOutput(ctx, cmd) }, dir, env, stdinBytes, onLine, name, args...)
}

func streamDetachedCommand(ctx context.Context, goos string, start func(*exec.Cmd) (*process, *os.File, error), dir string, env []string, stdinBytes []byte, onLine func([]byte) error, name string, args ...string) (stderr string, exitCode int, err error) {
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", -1, err
		}
		cmd := detachedCommand(dir, slices.Concat(env, merge.CommandEnv(ctx)), name, args...)
		stderr, code, err, silent := streamDetachedAttempt(ctx, cmd, start, stdinBytes, onLine)
		if attempt == 2 || !silent || ctx.Err() != nil || !merge.IsWindowsDLLInitFailure(goos, code) {
			return stderr, code, err
		}
		if pauseErr := merge.WindowsDLLInitRetryPause(ctx, attempt); pauseErr != nil {
			return stderr, code, pauseErr
		}
	}
}

func streamDetachedAttempt(ctx context.Context, cmd *exec.Cmd, start func(*exec.Cmd) (*process, *os.File, error), stdinBytes []byte, onLine func([]byte) error) (stderr string, code int, err error, silent bool) {
	buf := boundedBuffer{limit: 1 << 20}
	cmd.Stdin, cmd.Stderr = bytes.NewReader(stdinBytes), &buf
	p, stdout, err := start(cmd)
	if err != nil {
		return "", -1, err, false
	}
	defer stdout.Close()
	defer p.watch(ctx)()
	output := outputReader{Reader: stdout}
	readErr := readLines(&output, onLine)
	if readErr != nil {
		p.group.kill()
	}
	code, err = p.wait(ctx)
	if ctx.Err() == nil && readErr != nil {
		err = readErr
	}
	return commandOutput(buf.String()), code, err, readErr == nil && !output.seen && len(buf.buf) == 0
}

type outputReader struct {
	io.Reader
	seen bool
}

func (r *outputReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.seen = r.seen || n > 0
	return n, err
}

func readLines(src io.Reader, onLine func([]byte) error) error {
	sc := bufio.NewScanner(src)
	sc.Buffer(make([]byte, 64<<10), maxLineBytes)
	for sc.Scan() {
		if line := bytes.TrimSpace(sc.Bytes()); len(line) > 0 && onLine != nil {
			if err := onLine(bytes.Clone(line)); err != nil {
				return err
			}
		}
	}
	return sc.Err()
}
