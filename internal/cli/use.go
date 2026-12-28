package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

const (
	resourceHolderArg = "--internal-resource-holder"
	useHelp           = "Usage: teuet use <name>[:<count>] -- <command> [args...]\n"
)

func (c *invocation) useResource(args []string) int {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Fprint(c.stdout, useHelp)
		return 0
	}
	if len(args) < 3 || args[1] != "--" || args[2] == "" {
		fmt.Fprint(c.stderr, useHelp)
		return 2
	}
	home, err := homePath(c.home)
	if err != nil {
		return printError(c.stderr, err, 1)
	}
	exe, err := os.Executable()
	if err != nil {
		return printError(c.stderr, err, 1)
	}
	control, lifetime, err := os.Pipe()
	if err != nil {
		return printError(c.stderr, err, 1)
	}
	defer control.Close()
	defer lifetime.Close()
	cmd := exec.Command(exe, append([]string{resourceHolderArg, "", home, strconv.Itoa(os.Getpid())}, args...)...)
	if err := inheritResourcePipe(cmd, control); err != nil {
		return printError(c.stderr, err, 1)
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = c.stdin, c.stdout, c.stderr
	signals := make(chan os.Signal, 8)
	signal.Notify(signals, resourceSignals...)
	defer signal.Stop(signals)
	if err := cmd.Start(); err != nil {
		return printError(c.stderr, err, 1)
	}
	control.Close()
	return superviseResourceCommand(c.ctx, cmd, signals, func() { _ = lifetime.Close() }, c.stderr)
}

// This child owns the locks. The invoking process is the only writer on the
// lifetime pipe, so even its forced termination stops the command before the
// locks are released. The pipe is never passed to the command.
func resourceHolder(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) < 6 || args[4] != "--" {
		return 2
	}
	control, err := openResourcePipe(args[0])
	if err != nil {
		return printError(stderr, err, 1)
	}
	defer control.Close()
	signals := make(chan os.Signal, 8)
	signal.Notify(signals, resourceSignals...)
	defer signal.Stop(signals)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_, _ = io.Copy(io.Discard, control)
		cancel()
	}()

	home, owner, spec := args[1], args[2], args[3]
	if pid, err := strconv.Atoi(owner); err != nil || pid < 1 {
		return 2
	}
	name, rawCount, specified := strings.Cut(spec, ":")
	count := 1
	if specified {
		var err error
		count, err = strconv.Atoi(rawCount)
		if err != nil {
			count = 0
		}
	}
	total, err := resourceTotal(home, name, count)
	if err != nil {
		return printError(stderr, err, 1)
	}
	cmd := exec.Command(args[5], args[6:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	if cmd.Err != nil {
		return printError(stderr, cmd.Err, 1)
	}
	dir := resourceDir(home, name)
	if err := ensurePrivateDir(dir); err != nil {
		return printError(stderr, err, 1)
	}
	run := domain.ID(os.Getenv("TEUET_RUN_ID"))
	receipt := resourceReceiptPath()
	start := time.Now()
	var usage domain.NamedResourceUsage
	var endWait func()
	files, status := waitResourcePlaces(ctx, signals, dir, home, name, owner, count, total, stderr, func() {
		endActivity := func() {}
		if run != "" {
			endActivity = recordResourceActivity(dir, resourceActivity{Run: run})
		}
		endReceipt := keepResourceReceipt(receipt, name, func() domain.NamedResourceUsage {
			usage.WaitSeconds = time.Since(start).Seconds()
			return usage
		})
		endWait = func() { endActivity(); endReceipt() }
	})
	acquired := time.Now()
	if endWait != nil {
		endWait()
	}
	if status != 0 {
		return status
	}
	endHold := recordResourceActivity(dir, resourceActivity{Run: run, Held: count})
	endReceipt := keepResourceReceipt(receipt, name, func() domain.NamedResourceUsage {
		usage.HeldSeconds = time.Since(acquired).Seconds()
		return usage
	})
	defer func() {
		closeResourceFiles(files)
		endHold()
		endReceipt()
	}()
	select {
	case <-ctx.Done():
		return 1
	case sig := <-signals:
		return resourceSignalStatus(sig)
	default:
	}
	if err := cmd.Start(); err != nil {
		return printError(stderr, err, 1)
	}
	return superviseResourceCommand(ctx, cmd, signals, func() { _ = cmd.Process.Kill() }, stderr)
}

func superviseResourceCommand(ctx context.Context, cmd *exec.Cmd, signals <-chan os.Signal, cancel func(), stderr io.Writer) int {
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	ctxDone := ctx.Done()
	for {
		select {
		case err := <-done:
			return resourceExitCode(cmd, err, stderr)
		case sig := <-signals:
			forwardResourceSignal(cmd, sig)
		case <-ctxDone:
			ctxDone = nil
			cancel()
		}
	}
}

func resourceExitCode(cmd *exec.Cmd, err error, stderr io.Writer) int {
	if cmd.ProcessState != nil {
		return resourceProcessStatus(cmd.ProcessState)
	}
	return printError(stderr, err, 1)
}

func resourceTotal(home, name string, count int) (int, error) {
	cfg, err := readNodeConfig(home)
	total, known := cfg.Resources[name]
	switch {
	case err != nil:
	case !known:
		err = fmt.Errorf("unknown resource %q", name)
	case count < 1:
		err = fmt.Errorf("resource %q needs a positive count", name)
	case count > total:
		err = fmt.Errorf("resource %q has %d places, fewer than the requested %d", name, total, count)
	default:
		return total, nil
	}
	return 0, fmt.Errorf("%w. Known resources: %s.", err, cmp.Or(cfg.ResourceList(), "none available"))
}

func waitResourcePlaces(ctx context.Context, signals <-chan os.Signal, dir, home, name, owner string, count, total int, stderr io.Writer, waiting func()) ([]*os.File, int) {
	announced := false
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		files, holders, err := tryResourcePlaces(dir, owner, count, total)
		if err != nil {
			return nil, printError(stderr, err, 1)
		}
		if len(files) != 0 {
			return files, 0
		}
		if waiting != nil {
			waiting()
			waiting = nil
		}
		if len(holders) != 0 && !announced {
			fmt.Fprintf(stderr, "Waiting for resource %q, held by PID(s) %s.\n", name, strings.Join(holders, ", "))
			announced = true
		}
		select {
		case <-ctx.Done():
			return nil, 1
		case sig := <-signals:
			return nil, resourceSignalStatus(sig)
		case <-tick.C:
			total, err = resourceTotal(home, name, count)
			if err != nil {
				return nil, printError(stderr, err, 1)
			}
		}
	}
}

func tryResourcePlaces(dir, owner string, count, total int) (files []*os.File, holders []string, err error) {
	gate, err := openPrivate(filepath.Join(dir, "acquire.lock"), os.O_CREATE|os.O_RDWR)
	if err != nil {
		return nil, nil, err
	}
	defer gate.Close()
	ok, err := tryFileLock(gate)
	if !ok {
		return nil, nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}

	// One allocator at a time counts holders and takes a complete set. Count
	// existing high-numbered slots too, in case node.json lowered the total.
	var free []*os.File
	defer func() {
		if len(files) == 0 {
			closeResourceFiles(free)
		}
	}()
	used := 0
	existing := make(map[int]bool, len(entries))
	for _, entry := range entries {
		suffix, slot := strings.CutPrefix(entry.Name(), "place-")
		number, err := strconv.Atoi(suffix)
		if !slot || err != nil {
			continue
		}
		existing[number] = true
		file, pid, err := openResourcePlace(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, nil, err
		}
		switch {
		case file == nil:
			used++
			holders = append(holders, pid)
		case len(free) < count:
			free = append(free, file)
		default:
			file.Close()
		}
	}
	if used > total-count {
		slices.Sort(holders)
		return nil, slices.Compact(holders), nil
	}
	for number := 1; len(free) < count; number++ {
		if existing[number] {
			continue
		}
		file, _, err := openResourcePlace(filepath.Join(dir, fmt.Sprintf("place-%d", number)))
		if err != nil {
			return nil, nil, err
		}
		if file == nil {
			return nil, nil, errors.New("a new resource place is already locked")
		}
		free = append(free, file)
	}
	// Publish the invoking PID, so stopping the reported holder also stops
	// its command. Windows locks byte zero, so store the PID after it.
	pid := []byte(fmt.Sprintf("%20s", owner))
	for _, file := range free {
		if _, err := file.WriteAt(pid, 1); err != nil {
			return nil, nil, err
		}
	}
	return free, nil, nil
}

func openResourcePlace(path string) (*os.File, string, error) {
	file, err := openPrivate(path, os.O_CREATE|os.O_RDWR)
	if err != nil {
		return nil, "", err
	}
	ok, err := tryFileLock(file)
	if ok {
		return file, "", nil
	}
	defer file.Close()
	if err != nil {
		return nil, "", err
	}
	var data [20]byte
	if _, err := file.ReadAt(data[:], 1); err != nil {
		return nil, "unknown", nil
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data[:])))
	if err != nil || pid < 1 {
		return nil, "unknown", nil
	}
	return nil, strconv.Itoa(pid), nil
}

func closeResourceFiles(files []*os.File) {
	for _, file := range files {
		_ = file.Close()
	}
}
