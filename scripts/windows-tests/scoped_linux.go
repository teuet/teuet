// Run from the delivered checkout with -base <commit> -stage <Windows-mounted directory>.
// If Go is absent from the Windows PATH, set TEUET_WINDOWS_TEST_GOROOT to its Windows path.
package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed launcher.go
var launcherSource []byte

const testLimit = 95 * time.Second
const windowsCacheLimit = 2_000_000_000

type workerPackage struct {
	ImportPath, Dir, ForTest        string
	Deps, TestGoFiles, XTestGoFiles []string
	files                           []string
	pattern                         string
}

func scopedWindows(args []string) int {
	flags := flag.NewFlagSet("windows-tests", flag.ContinueOnError)
	base := flags.String("base", "", "base Git revision")
	stage := flags.String("stage", "", "Windows-mounted staging directory")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || *base == "" || *stage == "" {
		fmt.Fprintln(os.Stderr, "Usage: windows-tests -base <revision> -stage <directory>")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	if err := testDelivery(ctx, *base, *stage); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func testDelivery(ctx context.Context, base, stage string) (err error) {
	diff, err := localCommand(ctx, "git", "diff", "--no-renames", "--name-only", "-z", base, "HEAD", "--").Output()
	if err != nil {
		return fmt.Errorf("list changed files: %w", err)
	}
	var files []string
	for name := range strings.SplitSeq(string(diff), "\x00") {
		for _, pattern := range workerPackages {
			dir := strings.TrimSuffix(strings.TrimPrefix(pattern, "./"), "/...")
			if strings.HasPrefix(name, dir+"/") {
				files = append(files, name)
				break
			}
		}
	}
	if len(files) == 0 {
		fmt.Println("No Windows worker packages changed.")
		return nil
	}

	buildTemp, err := os.MkdirTemp("", "windows-tests-go-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(buildTemp)
	packages, err := scopedPackages(ctx, buildTemp, files)
	if err != nil {
		return err
	}
	if len(packages) == 0 {
		fmt.Println("No Windows worker packages with selected tests.")
		return nil
	}
	exceptions, err := loadExceptions()
	if err != nil {
		return err
	}

	stage, err = filepath.Abs(stage)
	if err != nil {
		return err
	}
	root, err := os.MkdirTemp(stage, "windows-tests-")
	if os.IsNotExist(err) {
		fmt.Printf("Windows unavailable: %v\n", err)
		return nil
	}
	if err != nil {
		return err
	}
	defer func() {
		// Windows can briefly keep closed executables locked.
		for range 5 {
			if cleanup := os.RemoveAll(root); cleanup != nil {
				time.Sleep(200 * time.Millisecond)
			} else {
				return
			}
		}
		if cleanup := os.RemoveAll(root); cleanup != nil {
			err = fmt.Errorf("remove Windows stage: %v (check result: %v)", cleanup, err)
		}
	}()

	repo := filepath.Join(root, "checkout")
	if err := stageCheckout(ctx, root, repo); err != nil {
		return err
	}
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		return err
	}
	sourceDir, err := os.MkdirTemp(repo, ".launcher-")
	if err != nil {
		return err
	}
	source := filepath.Join(sourceDir, "launcher.go")
	if err := os.WriteFile(source, launcherSource, 0o600); err != nil {
		return err
	}
	launcher := filepath.Join(root, "launcher.exe")
	buildLauncher := windowsGo(ctx, buildTemp, "build", "-buildvcs=false", "-o", launcher, source)
	buildLauncher.Dir = repo
	if err := buildLauncher.Run(); err != nil {
		return fmt.Errorf("build Windows test launcher: %w", err)
	}
	probe := windowsLauncher(ctx, launcher)
	probe.Dir = repo
	raw, err := probe.Output()
	var hasGo bool
	if err == nil {
		err = json.Unmarshal(raw, &hasGo)
	}
	if err != nil {
		fmt.Printf("Windows unavailable: %v\n", err)
		return ctx.Err()
	}
	if !hasGo {
		fmt.Println("Windows Go is missing from PATH and TEUET_WINDOWS_TEST_GOROOT is unset.")
	}

	build := []string{"test", "-c", "-vet=off", "-o", bin + string(os.PathSeparator)}
	for _, pkg := range packages {
		build = append(build, pkg.ImportPath)
	}
	if err := windowsGo(ctx, buildTemp, build...).Run(); err != nil {
		return fmt.Errorf("build Windows test programs: %w", err)
	}
	if err := stageTestCommands(ctx, buildTemp, repo, bin, packages); err != nil {
		return err
	}

	cache, err := lockWindowsCache(ctx, filepath.Join(stage, "windows-tests-gocache"))
	if err != nil {
		return err
	}
	defer cache.Close()
	if err := trimWindowsCache(cache.Name(), windowsCacheLimit); err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, trimWindowsCache(cache.Name(), windowsCacheLimit))
	}()
	return runDeliveryPackages(ctx, os.Stdout, packages, repo, launcher, exceptions)
}

func lockWindowsCache(ctx context.Context, path string) (*os.File, error) {
	if err := os.MkdirAll(path, 0o755); err != nil {
		return nil, err
	}
	dir, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	// Hold the directory lock while tests use the cache so trimming cannot
	// delete files from a concurrent run.
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return dir, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			dir.Close()
			return nil, fmt.Errorf("lock Windows Go cache: %w", err)
		}
		select {
		case <-ctx.Done():
			dir.Close()
			return nil, ctx.Err()
		case <-tick.C:
		}
	}
}

func trimWindowsCache(cache string, limit int64) error {
	var size int64
	err := filepath.WalkDir(cache, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		size += info.Size()
		if size > limit {
			return fs.SkipAll
		}
		return nil
	})
	if err != nil || size <= limit {
		return err
	}
	entries, err := os.ReadDir(cache)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(cache, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func runDeliveryPackages(ctx context.Context, out io.Writer, packages []*workerPackage, repo, launcher string, exceptions map[string]int) error {
	var wait sync.WaitGroup
	slots := make(chan struct{}, 4)
	runs := make([]deliveryRun, len(packages))
	for i, pkg := range packages {
		wait.Go(func() {
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-slots }()

			runs[i] = runDeliveryPackage(ctx, pkg, pkg.pattern, repo, launcher, exceptions)
		})
	}
	wait.Wait()
	failed := false
	for i, pkg := range packages {
		first := runs[i]
		fmt.Fprintf(out, "%s: %d tests and subtests ran, %d passed, %d skipped\n", pkg.ImportPath, first.ran, first.passed, first.skipped)
		failed = first.write(out) || failed
		for _, name := range first.failedTests {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			parts := strings.Split(name, "/")
			for i, part := range parts {
				parts[i] = "^" + regexp.QuoteMeta(part) + "$"
			}
			retry := runDeliveryPackage(ctx, pkg, strings.Join(parts, "/"), repo, launcher, exceptions)
			repeated := slices.Contains(retry.failedTests, name)
			retryFailed := retry.write(out)
			failed = failed || retryFailed
			if repeated {
				fmt.Fprintf(out, "--- FAIL: %s\n%s %s failed again\n", name, pkg.ImportPath, name)
				if !retryFailed {
					retry.writeDiagnostics(out)
				}
				failed = true
			} else {
				fmt.Fprintf(out, "%s %s: wavering (failure did not repeat)\n", pkg.ImportPath, name)
			}
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if failed {
		return fmt.Errorf("scoped Windows tests failed")
	}
	return nil
}

func localCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	return cmd
}

func windowsGo(ctx context.Context, buildTemp string, args ...string) *exec.Cmd {
	cmd := localCommand(ctx, "go", args...)
	cmd.Env = append(os.Environ(), "GOOS=windows", "CGO_ENABLED=0", "GOTMPDIR="+buildTemp,
		"TEST_TELEMETRY_DIR="+filepath.Join(buildTemp, "telemetry"))
	return cmd
}

func stageCheckout(ctx context.Context, root, repo string) error {
	// An isolated index pins the staged files to HEAD. Git performs the same
	// text conversion as a Windows checkout, including per-path attributes.
	index := "GIT_INDEX_FILE=" + filepath.Join(root, "index")
	for _, args := range [][]string{
		{"read-tree", "HEAD"},
		{"-c", "core.autocrlf=true", "-c", "core.symlinks=false", "checkout-index", "--all", "--prefix=" + repo + "/"},
	} {
		cmd := localCommand(ctx, "git", args...)
		cmd.Env = append(os.Environ(), index)
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("stage Windows checkout: %w", err)
		}
	}
	return nil
}

// testcmd.Build looks for these commands in the calling package's testdata/bin.
func stageTestCommands(ctx context.Context, buildTemp, repo, bin string, packages []*workerPackage) error {
	const fakePublisher = "plugins/publisher/fake"
	fixtures := map[string][]string{}
	add := func(source, dir, name string) {
		fixtures[source] = append(fixtures[source], filepath.Join(repo, dir, "testdata", "bin", name+".exe"))
	}
	for _, pkg := range packages {
		switch pkg.Dir {
		case "internal/cli":
			add(fakePublisher, pkg.Dir, "fake")
		case "internal/nodeagent":
			add(fakePublisher, pkg.Dir, "teuet-publisher-fake")
		case "internal/plugin":
			add(fakePublisher, pkg.Dir, "fake-publisher")
			add("plugins/runtime/fake", pkg.Dir, "fake-adapter")
		case "plugins/runtime":
			for _, name := range []string{"agy", "claude", "codex", "grok"} {
				add("plugins/runtime/"+name, pkg.Dir, name+"-adapter")
			}
		case "plugins/runtime/agy", "plugins/runtime/claude", "plugins/runtime/codex", "plugins/runtime/fake", "plugins/runtime/grok":
			add(pkg.Dir, pkg.Dir, path.Base(pkg.Dir)+"-adapter")
		}
	}
	for _, source := range slices.Sorted(maps.Keys(fixtures)) {
		binary := filepath.Join(bin, "fixture.exe")
		if err := windowsGo(ctx, buildTemp, "build", "-o", binary, "./"+source).Run(); err != nil {
			return fmt.Errorf("build Windows test fixture %s: %w", source, err)
		}
		data, err := os.ReadFile(binary)
		if err != nil {
			return err
		}
		for _, target := range fixtures[source] {
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(target, data, 0o755); err != nil {
				return err
			}
		}
	}
	return nil
}

func scopedPackages(ctx context.Context, buildTemp string, files []string) ([]*workerPackage, error) {
	data, err := windowsGo(ctx, buildTemp, append([]string{"list", "-buildvcs=false", "-json", "-test"}, workerPackages...)...).Output()
	if err != nil {
		return nil, fmt.Errorf("list Windows worker packages: %w", err)
	}
	checkout, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	byDir, byImport := map[string]*workerPackage{}, map[string]*workerPackage{}
	testDeps := map[string][]string{}
	dec := json.NewDecoder(bytes.NewReader(data))
	for dec.More() {
		pkg := new(workerPackage)
		if err := dec.Decode(pkg); err != nil {
			return nil, err
		}
		if pkg.ForTest != "" {
			testDeps[pkg.ForTest] = append(testDeps[pkg.ForTest], pkg.Deps...)
		} else if !strings.HasSuffix(pkg.ImportPath, ".test") {
			pkg.Dir, err = filepath.Rel(checkout, pkg.Dir)
			if err != nil {
				return nil, err
			}
			byDir[pkg.Dir], byImport[pkg.ImportPath] = pkg, pkg
		}
	}
	shared := map[string]bool{}
	for _, file := range files {
		for dir := path.Dir(file); dir != "."; dir = path.Dir(dir) {
			if pkg := byDir[dir]; pkg != nil {
				pkg.files = append(pkg.files, file)
				if (dir == "internal/plugin" || dir == "plugins/runtime/internal") &&
					!strings.HasSuffix(file, "_test.go") && !strings.HasPrefix(file, dir+"/testdata/") {
					shared[pkg.ImportPath] = true
				}
				break
			}
		}
	}

	var selected []*workerPackage
	for _, name := range slices.Sorted(maps.Keys(byImport)) {
		pkg := byImport[name]
		wanted := len(pkg.files) != 0
		if pkg.Dir == "plugins/runtime" || strings.HasPrefix(pkg.Dir, "plugins/runtime/") {
			for _, dep := range slices.Concat(pkg.Deps, testDeps[name]) {
				importPath, _, _ := strings.Cut(dep, " ")
				wanted = wanted || shared[importPath]
			}
		}
		if !wanted {
			continue
		}
		if name == nodeagent {
			pkg.pattern, err = changedTestPattern(pkg)
			if err != nil {
				return nil, err
			}
			fmt.Println("internal/nodeagent: running only tests in changed Windows test files.")
			if pkg.pattern == "" {
				continue
			}
		}
		if len(pkg.TestGoFiles)+len(pkg.XTestGoFiles) != 0 {
			selected = append(selected, pkg)
		}
	}
	return selected, nil
}

func changedTestPattern(pkg *workerPackage) (string, error) {
	var names []string
	for _, file := range slices.Concat(pkg.TestGoFiles, pkg.XTestGoFiles) {
		source := filepath.Join(pkg.Dir, file)
		if !slices.Contains(pkg.files, source) {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), source, nil, parser.SkipObjectResolution)
		if err != nil {
			return "", err
		}
		for _, decl := range parsed.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if ok && fn.Recv == nil && ast.IsExported(fn.Name.Name) && testName.MatchString(fn.Name.Name) && fn.Name.Name != "TestMain" {
				names = append(names, fn.Name.Name)
			}
		}
	}
	return runPattern(names), nil
}

type deliveryRun struct {
	report
	failedTests []string
	output      []byte
}

func (r deliveryRun) write(out io.Writer) bool {
	for _, line := range slices.Concat(r.failures, r.notes) {
		fmt.Fprintln(out, line)
	}
	if len(r.failures) == 0 {
		return false
	}
	r.writeDiagnostics(out)
	return true
}

func (r deliveryRun) writeDiagnostics(out io.Writer) {
	dec := json.NewDecoder(bytes.NewReader(r.output))
	for dec.More() {
		var event struct{ Action, OutputType, Output string }
		if dec.Decode(&event) != nil {
			break
		}
		if event.Action == "output" && event.OutputType != "frame" {
			fmt.Fprint(out, event.Output)
		}
	}
}

func windowsLauncher(ctx context.Context, launcher string, argv ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, launcher, argv...)
	cmd.Env = append(os.Environ(), "WSLENV="+strings.TrimLeft(os.Getenv("WSLENV")+":GOMAXPROCS:GOFLAGS:TEUET_WINDOWS_TEST_GOROOT", ":"))
	return cmd
}

func runDeliveryPackage(ctx context.Context, pkg *workerPackage, pattern, repo, launcher string, exceptions map[string]int) (r deliveryRun) {
	// Closing the control pipe asks the Windows launcher to close its job,
	// even though signaling the Linux interop process cannot kill that job.
	launchCtx, cancel := context.WithTimeout(ctx, testLimit+15*time.Second)
	defer cancel()
	argv := []string{path.Base(pkg.ImportPath) + ".test.exe", "-test.v=test2json", "-test.count=1", "-test.timeout=" + testLimit.String()}
	if pattern != "" {
		argv = append(argv, "-test.run="+pattern)
	}
	cmd := windowsLauncher(launchCtx, launcher, argv...)
	cmd.Dir = filepath.Join(repo, pkg.Dir)
	reader, writer, err := os.Pipe()
	if err != nil {
		r.fail("%s: open launcher control pipe: %v", pkg.ImportPath, err)
		return
	}
	defer reader.Close()
	defer writer.Close()
	cmd.Stdin = reader
	cmd.Cancel = writer.Close
	cmd.WaitDelay = 5 * time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	raw, launchErr := cmd.Output()

	dec := json.NewDecoder(bytes.NewReader(raw))
	var ready bool
	var result struct {
		Stdout, Stderr, Error string
		ExitCode              int
		Timeout               time.Duration
	}
	var limit time.Duration
	if errors.Is(launchCtx.Err(), context.DeadlineExceeded) {
		limit = testLimit + 15*time.Second
	}
	if err := dec.Decode(&ready); (err != nil || !ready) && limit == 0 {
		r.notes = append(r.notes, fmt.Sprintf("%s: Windows unavailable: %v %s", pkg.ImportPath, launchErr, strings.TrimSpace(stderr.String())))
		return
	}
	if err := dec.Decode(&result); err != nil && limit == 0 {
		r.fail("%s: Windows launcher ended early: %v %s", pkg.ImportPath, launchErr, strings.TrimSpace(stderr.String()))
		return
	}
	if result.Timeout > 0 {
		limit = result.Timeout
	}
	if limit == 0 && (result.ExitCode == -1 || uint32(result.ExitCode) == 0xc0000142) {
		r.notes = append(r.notes, fmt.Sprintf("%s: Windows could not start the test program: %s", pkg.ImportPath, result.Error))
		return
	}
	events := localCommand(ctx, "go", "tool", "test2json", "-p", pkg.ImportPath)
	// The launcher captures the streams separately. Put stderr before the
	// test frames so unrelated diagnostics cannot follow a completed run.
	events.Stdin = io.MultiReader(strings.NewReader(result.Stderr), strings.NewReader("\n"+result.Stdout))
	r.output, err = events.Output()
	if err != nil {
		r.fail("%s: convert Windows test output: %v", pkg.ImportPath, err)
		return
	}
	r.failedTests = r.readPackage(pkg.ImportPath, bytes.NewReader(r.output), result.ExitCode, exceptions, true, limit)
	return
}
