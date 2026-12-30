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

const deliveryLimit = 135 * time.Second
const parallelPackages = 4
const windowsCacheLimit = 2_000_000_000

type workerPackage struct {
	ImportPath, Dir, ForTest        string
	Deps, TestGoFiles, XTestGoFiles []string
	DepOnly, direct                 bool
	tests, priority                 []string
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
	ctx, cancel := context.WithTimeout(ctx, deliveryLimit)
	defer cancel()
	var result deliveryResult
	err := testDelivery(ctx, *base, *stage, &result)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		if ctx.Err() != nil && len(result.unfinished) == 0 {
			result.unfinished = append(result.unfinished, "delivery check")
		}
	}
	return result.finish(os.Stdout, err)
}

type deliveryResult struct {
	ran, passed, omitted int
	unavailable          bool
	unfinished           []string
}

func (r deliveryResult) finish(out io.Writer, err error) int {
	if r.omitted > 0 {
		fmt.Fprintf(out, "%d other top-level tests were not run.\n", r.omitted)
	}
	switch {
	case len(r.unfinished) > 0:
		slices.Sort(r.unfinished)
		fmt.Fprintf(out, "Windows tests not finished: %s.\n", strings.Join(slices.Compact(r.unfinished), ", "))
		return 1
	case err != nil:
		fmt.Fprintln(out, "Windows tests failed.")
		return 1
	case r.unavailable:
		fmt.Fprintln(out, "Windows not available.")
	case r.ran == 0:
		fmt.Fprintln(out, "Nothing to test on Windows.")
	default:
		fmt.Fprintf(out, "Windows passed %d tests and subtests.\n", r.passed)
	}
	return 0
}

func testDelivery(ctx context.Context, base, stage string, result *deliveryResult) (err error) {
	diff, err := localCommand(ctx, "git", "diff", "--no-renames", "--name-only", "-z", base, "HEAD", "--").Output()
	if err != nil {
		return fmt.Errorf("list changed files: %w", err)
	}
	var files []string
	for name := range strings.SplitSeq(string(diff), "\x00") {
		if strings.HasSuffix(name, ".go") || strings.Contains(name, "/testdata/") {
			files = append(files, name)
		}
	}
	if len(files) == 0 {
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
		result.unavailable = true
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
		result.unavailable = true
		return ctx.Err()
	}
	if !hasGo {
		result.unavailable = true
		return nil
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
	// Build and run the changed packages before spending time on importers.
	for len(packages) != 0 {
		n := 1
		for n < len(packages) && packages[n].direct == packages[0].direct {
			n++
		}
		group := packages[:n]
		packages = packages[n:]
		if !group[0].direct && result.ran > 0 && !hasTime(ctx) {
			result.omit(group)
			break
		}
		build := []string{"test", "-c", "-vet=off", "-o", bin + string(os.PathSeparator)}
		for _, pkg := range group {
			build = append(build, pkg.ImportPath)
		}
		buildErr := windowsGo(ctx, buildTemp, build...).Run()
		if buildErr == nil {
			buildErr = stageTestCommands(ctx, buildTemp, repo, bin, group)
		}
		if buildErr != nil {
			if ctx.Err() != nil {
				result.omit(packages)
				if !group[0].direct && result.ran > 0 {
					result.omit(group)
					return nil
				}
				for _, pkg := range group {
					result.unfinished = append(result.unfinished, pkg.ImportPath)
				}
			}
			return fmt.Errorf("build Windows test programs: %w", buildErr)
		}
		if err := result.runGroup(ctx, os.Stdout, group, repo, launcher, exceptions); err != nil {
			result.omit(packages)
			return err
		}
	}
	return nil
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

func (result *deliveryResult) omit(packages []*workerPackage) {
	for _, pkg := range packages {
		result.omitted += len(pkg.tests)
	}
}

func hasTime(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ctx.Err() == nil && (!ok || time.Until(deadline) > 8*time.Second)
}

// Spread long suites over the existing slots. Run changed and parallel tests
// together first so parallel tests do not wait behind an entire serial suite.
func testGroups(packages []*workerPackage) []*workerPackage {
	var groups []*workerPackage
	remainders := make([]*workerPackage, 0, len(packages))
	for _, pkg := range packages {
		if len(pkg.tests) < 100 {
			groups = append(groups, pkg)
			continue
		}
		if len(pkg.priority) == 0 {
			remainders = append(remainders, pkg)
			continue
		}
		first, rest := *pkg, *pkg
		first.tests = pkg.priority
		first.pattern = runPattern(first.tests)
		groups = append(groups, &first)
		rest.tests = slices.DeleteFunc(slices.Clone(pkg.tests), func(name string) bool {
			return slices.Contains(pkg.priority, name)
		})
		remainders = append(remainders, &rest)
	}
	for part := 1; part <= parallelPackages; part++ {
		for _, pkg := range remainders {
			group := *pkg
			group.tests = selectPart(pkg.tests, part, parallelPackages)
			if len(group.tests) != 0 {
				group.pattern = runPattern(group.tests)
				groups = append(groups, &group)
			}
		}
	}
	return groups
}

func (result *deliveryResult) runGroup(ctx context.Context, out io.Writer, packages []*workerPackage, repo, launcher string, exceptions map[string]int) error {
	packages = testGroups(packages)
	var wait sync.WaitGroup
	slots := make(chan struct{}, parallelPackages)
	runs := make([]deliveryRun, len(packages))
	for i, pkg := range packages {
		slots <- struct{}{}
		if !hasTime(ctx) {
			break
		}
		wait.Go(func() {
			defer func() { <-slots }()
			runs[i] = checkDeliveryPackage(ctx, pkg, repo, launcher, exceptions)
		})
	}
	wait.Wait()
	failed := false
	for i, pkg := range packages {
		run := &runs[i]
		if !run.started {
			if pkg.direct || result.ran == 0 {
				result.unfinished = append(result.unfinished, pkg.ImportPath)
			} else {
				result.omitted += len(pkg.tests)
			}
			continue
		}
		result.ran += run.ran
		result.passed += run.passed
		if !pkg.direct && len(run.unfinished) > 0 {
			result.omitted += max(0, len(pkg.tests)-run.topLevel)
		}
		result.unfinished = append(result.unfinished, run.unfinished...)
		_, _ = out.Write(run.log.Bytes())
		failed = failed || run.failed
	}
	if len(result.unfinished) != 0 {
		return errors.New("not finished")
	}
	if failed {
		return errors.New("scoped Windows tests failed")
	}
	return nil
}

func checkDeliveryPackage(ctx context.Context, pkg *workerPackage, repo, launcher string, exceptions map[string]int) deliveryRun {
	first := runDeliveryPackage(ctx, pkg, pkg.pattern, repo, launcher, exceptions)
	first.started = true
	out := &first.log
	fmt.Fprintf(out, "%s: %d tests and subtests ran, %d passed, %d skipped\n", pkg.ImportPath, first.ran, first.passed, first.skipped)
	first.failed = first.write(out)
	for _, name := range first.failedTests {
		if !hasTime(ctx) {
			first.unfinished = append(first.unfinished, pkg.ImportPath+" "+name)
			first.writeDiagnostics(out)
			break
		}
		parts := strings.Split(name, "/")
		for i, part := range parts {
			parts[i] = "^" + regexp.QuoteMeta(part) + "$"
		}
		retry := runDeliveryPackage(ctx, pkg, strings.Join(parts, "/"), repo, launcher, exceptions)
		first.unfinished = append(first.unfinished, retry.unfinished...)
		repeated := slices.Contains(retry.failedTests, name)
		if !repeated && retry.passed == 0 && len(retry.unfinished) == 0 {
			retry.fail("%s %s did not complete on retry", pkg.ImportPath, name)
		}
		if retry.write(out) {
			first.failed = true
		} else if repeated {
			fmt.Fprintf(out, "--- FAIL: %s\n%s %s failed again\n", name, pkg.ImportPath, name)
			retry.writeDiagnostics(out)
			first.failed = true
		} else if retry.passed > 0 {
			fmt.Fprintf(out, "%s %s: wavering (failure did not repeat)\n", pkg.ImportPath, name)
		}
	}
	return first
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
		case "internal/nodeagent":
			add(fakePublisher, pkg.Dir, "teuet-publisher-fake")
		case "internal/plugin":
			add(fakePublisher, pkg.Dir, "fake-publisher")
			add("plugins/runtime/fake", pkg.Dir, "fake-adapter")
		case "internal/cli":
			add(fakePublisher, pkg.Dir, "fake")
			fallthrough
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
	fields := "-json=ImportPath,Dir,ForTest,DepOnly,Deps,TestGoFiles,XTestGoFiles"
	data, err := windowsGo(ctx, buildTemp, append([]string{"list", "-buildvcs=false", fields, "-deps", "-test"}, workerPackages...)...).Output()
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
			if !strings.HasPrefix(pkg.Dir, "..") {
				byDir[pkg.Dir], byImport[pkg.ImportPath] = pkg, pkg
			}
		}
	}
	changed := map[string]bool{}
	production := map[string]bool{}
	for _, file := range files {
		dir, _, fixture := strings.Cut(path.Dir(file), "/testdata")
		if pkg := byDir[dir]; pkg != nil {
			changed[pkg.ImportPath] = true
			if !fixture && !strings.HasSuffix(file, "_test.go") {
				production[pkg.ImportPath] = true
			}
		}
	}

	var direct, others []*workerPackage
	for _, name := range slices.Sorted(maps.Keys(byImport)) {
		pkg := byImport[name]
		if pkg.DepOnly || len(pkg.TestGoFiles)+len(pkg.XTestGoFiles) == 0 {
			continue
		}
		pkg.direct = changed[name]
		affected := production[name]
		for _, dep := range slices.Concat(pkg.Deps, testDeps[name]) {
			importPath, _, _ := strings.Cut(dep, " ")
			affected = affected || production[importPath]
		}
		if !pkg.direct && !affected {
			continue
		}
		// A test-only edit to nodeagent stays scoped to those files.
		// A production dependency needs the entire suite, even in a mixed edit.
		var only []string
		if name == nodeagent && !affected {
			only = files
		}
		if err := pkg.discoverTests(files, only); err != nil {
			return nil, err
		}
		if len(pkg.tests) == 0 {
			continue
		}
		if only != nil {
			pkg.pattern = runPattern(pkg.tests)
		}
		if pkg.direct {
			direct = append(direct, pkg)
		} else {
			others = append(others, pkg)
		}
	}
	bySize := func(a, b *workerPackage) int { return len(a.tests) - len(b.tests) }
	slices.SortStableFunc(direct, bySize)
	slices.SortStableFunc(others, bySize)
	return append(direct, others...), nil
}

func (pkg *workerPackage) discoverTests(changed, only []string) error {
	for _, file := range slices.Concat(pkg.TestGoFiles, pkg.XTestGoFiles) {
		source := filepath.Join(pkg.Dir, file)
		if only != nil && !slices.Contains(only, source) {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), source, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		companion := strings.TrimSuffix(source, "_test.go") + ".go"
		touched := slices.Contains(changed, source) || slices.Contains(changed, companion)
		for _, decl := range parsed.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if ok && fn.Recv == nil && fn.Body != nil && ast.IsExported(fn.Name.Name) && testName.MatchString(fn.Name.Name) && fn.Name.Name != "TestMain" {
				pkg.tests = append(pkg.tests, fn.Name.Name)
				if touched || callsParallel(fn) {
					pkg.priority = append(pkg.priority, fn.Name.Name)
				}
			}
		}
	}
	return nil
}

func callsParallel(fn *ast.FuncDecl) bool {
	parallel := false
	ast.Inspect(fn.Body, func(node ast.Node) bool {
		if sel, ok := node.(*ast.SelectorExpr); ok && sel.Sel.Name == "Parallel" {
			parallel = true
		}
		return !parallel
	})
	return parallel
}

type deliveryRun struct {
	report
	started, failed bool
	log             bytes.Buffer
	failedTests     []string
	output          []byte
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
	testLimit := deliveryLimit - 5*time.Second
	if deadline, ok := ctx.Deadline(); ok {
		testLimit = time.Until(deadline) - 5*time.Second
	}
	if testLimit <= 0 {
		r.unfinished = append(r.unfinished, pkg.ImportPath)
		return
	}
	argv := []string{path.Base(pkg.ImportPath) + ".test.exe", "-test.v=test2json", "-test.count=1", "-test.timeout=" + testLimit.String()}
	if pattern != "" {
		argv = append(argv, "-test.run="+pattern)
	}
	cmd := windowsLauncher(ctx, launcher, argv...)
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
	if ctx.Err() != nil {
		r.unfinished = append(r.unfinished, pkg.ImportPath)
		return
	}
	if err := dec.Decode(&ready); err != nil || !ready {
		r.unfinished = append(r.unfinished, pkg.ImportPath)
		r.notes = append(r.notes, fmt.Sprintf("%s: Windows launcher did not start: %v %s", pkg.ImportPath, launchErr, strings.TrimSpace(stderr.String())))
		return
	}
	if err := dec.Decode(&result); err != nil {
		r.unfinished = append(r.unfinished, pkg.ImportPath)
		r.notes = append(r.notes, fmt.Sprintf("%s: Windows launcher ended early: %v %s", pkg.ImportPath, launchErr, strings.TrimSpace(stderr.String())))
		return
	}
	if result.Timeout > 0 {
		limit = result.Timeout
	}
	if limit == 0 && (result.ExitCode == -1 || uint32(result.ExitCode) == 0xc0000142) {
		r.unfinished = append(r.unfinished, pkg.ImportPath)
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
