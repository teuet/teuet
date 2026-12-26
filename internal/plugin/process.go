package plugin

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/merge"
)

type boundedBuffer struct {
	buf      bytes.Buffer
	limit    int
	onOutput func()
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if len(p) > 0 && b.onOutput != nil {
		b.onOutput()
	}
	if rem := b.limit - b.buf.Len(); rem > 0 {
		_, _ = b.buf.Write(p[:min(len(p), rem)])
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string { return b.buf.String() }

type process struct {
	cmd  *exec.Cmd
	done chan struct{}
	err  error
}

// detachedCommand prepares a command in a process group of its own. When env carries the mark of a
// run, the command gets its own part of it for endLeft.
func detachedCommand(dir string, env []string, name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	if len(marksIn(env)) > 0 {
		entry, _ := NewMark(env)
		env = append(slices.Clip(env), entry)
		cmd.WaitDelay = outputGrace
	}
	cmd.Dir, cmd.Env = dir, env
	configureDetachedProcess(cmd)
	return cmd
}

func startProcess(cmd *exec.Cmd) (*process, error) {
	if err := startDetachedProcess(cmd); err != nil {
		return nil, err
	}
	deprioritizeProcess(cmd)
	p := &process{cmd: cmd, done: make(chan struct{})}
	go func() {
		if p.err = cmd.Wait(); errors.Is(p.err, exec.ErrWaitDelay) {
			p.err = nil // the command succeeded; only what it left held its output
		}
		endLeft(cmd)
		close(p.done)
	}()
	return p, nil
}

// startWithOutput pipes stdout so the caller can drain buffered lines after Wait returns.
func startWithOutput(cmd *exec.Cmd) (*process, *os.File, error) {
	out, writer, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	defer writer.Close()
	cmd.Stdout = writer
	p, err := startProcess(cmd)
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
			if terminateProcessGroup(p.cmd) {
				time.Sleep(250 * time.Millisecond)
			}
			killProcessGroup(p.cmd)
		case <-stop:
		}
	}()
	return func() {
		close(stop)
		<-done
	}
}

func (p *process) wait(ctx context.Context) (int, error) {
	<-p.done
	code := -1
	if p.cmd.ProcessState != nil {
		code = p.cmd.ProcessState.ExitCode()
	}
	if err := ctx.Err(); err != nil {
		return code, err
	}
	return code, p.err
}

// RunCommandResult holds the captured output and exit code of a detached subprocess.
type RunCommandResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// RunDetachedCommand feeds stdinBytes to a detached subprocess and kills its process group on cancellation.
func RunDetachedCommand(ctx context.Context, dir string, env []string, stdinBytes []byte, maxOutputBytes int, name string, args ...string) (RunCommandResult, error) {
	return runDetachedCommand(ctx, dir, env, stdinBytes, maxOutputBytes, nil, name, args...)
}

// ErrShellUnsupported is returned before any command check is started on Windows.
var ErrShellUnsupported = errors.New("shell checks are not yet supported on Windows")

// RunShellCommand runs a check specification through the platform shell.
func RunShellCommand(ctx context.Context, dir string, env []string, maxOutputBytes int, spec string) (RunCommandResult, error) {
	return runShellCommand(ctx, dir, env, maxOutputBytes, nil, spec)
}

func runDetachedCommand(ctx context.Context, dir string, env []string, stdinBytes []byte, maxOutputBytes int, onOutput func(), name string, args ...string) (RunCommandResult, error) {
	if err := ctx.Err(); err != nil {
		return RunCommandResult{ExitCode: -1}, err
	}
	if maxOutputBytes <= 0 {
		maxOutputBytes = 4 << 20
	}
	cmd := detachedCommand(dir, slices.Concat(env, merge.CommandEnv(ctx)), name, args...)
	stdout, stderr := boundedBuffer{limit: maxOutputBytes, onOutput: onOutput}, boundedBuffer{limit: maxOutputBytes, onOutput: onOutput}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(stdinBytes), &stdout, &stderr
	p, err := startProcess(cmd)
	if err != nil {
		return RunCommandResult{ExitCode: -1}, err
	}
	defer p.watch(ctx)()
	code, err := p.wait(ctx)
	return RunCommandResult{Stdout: stdout.String(), Stderr: stderr.String(), ExitCode: code}, err
}

// ExchangeDetachedCommand supports request/reply protocols that interleave writes and
// reads. It kills and reaps the process on completion or cancellation.
func ExchangeDetachedCommand(ctx context.Context, dir string, env []string, exchange func(io.WriteCloser, io.Reader) error, name string, args ...string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cmd := detachedCommand(dir, slices.Concat(env, merge.CommandEnv(ctx)), name, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	defer stdout.Close()
	if err := startDetachedProcess(cmd); err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(ctx)
	stopped := make(chan struct{})
	context.AfterFunc(ctx, func() {
		killProcessGroup(cmd)
		_ = stdin.Close()
		_ = stdout.Close()
		close(stopped)
	})
	defer func() {
		cancel()
		<-stopped
		_ = cmd.Wait()
		endLeft(cmd)
	}()
	err = exchange(stdin, stdout)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// StreamDetachedCommand passes nonempty stdout lines to onLine and captures stderr.
func StreamDetachedCommand(ctx context.Context, dir string, env []string, stdinBytes []byte, onLine func([]byte) error, name string, args ...string) (stderr string, exitCode int, err error) {
	if err := ctx.Err(); err != nil {
		return "", -1, err
	}
	cmd := detachedCommand(dir, slices.Concat(env, merge.CommandEnv(ctx)), name, args...)
	buf := boundedBuffer{limit: 1 << 20}
	cmd.Stdin, cmd.Stderr = bytes.NewReader(stdinBytes), &buf
	p, stdout, err := startWithOutput(cmd)
	if err != nil {
		return "", -1, err
	}
	defer stdout.Close()
	defer p.watch(ctx)()
	readErr := readLines(stdout, onLine)
	if readErr != nil {
		killProcessGroup(p.cmd)
	}
	code, err := p.wait(ctx)
	if ctx.Err() == nil && readErr != nil {
		err = readErr
	}
	return buf.String(), code, err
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
