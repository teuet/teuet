package cli

import (
	"bytes"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/testutil"
)

// Windows doctor checks for a vendor CLI and the user's Git long-path setting.
func setDoctorTestTools(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "windows" {
		return
	}
	path := os.Getenv("PATH")
	putFakeExecutables(t, "claude")
	t.Setenv("PATH", os.Getenv("PATH")+string(os.PathListSeparator)+path)
	config := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(config, []byte("[core]\nlongpaths = true\n[user]\nname = alice\nemail = alice@example.invalid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", config)
}

func findDoctorCheck(t *testing.T, checks []doctorCheck, name string) doctorCheck {
	t.Helper()
	for _, check := range checks {
		if check.Name == name {
			return check
		}
	}
	t.Fatalf("no %q check among %+v", name, checks)
	return doctorCheck{}
}

// TestNodeDoctorReportsMissingGoAndLongTmpdir reproduces the two environment traps a joining
// machine hit on 2026-12-15 (go not on PATH, a TMPDIR too long for a Unix socket): both must
// surface as a failed check with a fix hint, and a healthy environment must report all ok.
func TestNodeDoctorReportsMissingGoAndLongTmpdir(t *testing.T) {
	t.Run("go missing from PATH is reported as fail with a hint when a bound repo is a Go module", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())

		goRepo := t.TempDir()
		if err := os.WriteFile(filepath.Join(goRepo, "go.mod"), []byte("module example.invalid\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg := nodeRunConfig{RepoRoots: map[domain.ID]string{"repo-go": goRepo}}
		check := findDoctorCheck(t, nodeDoctorChecks(t.Context(), cfg, nil, nil), "tool go")
		if check.OK {
			t.Fatalf("want go reported as fail with go absent from PATH, got %+v", check)
		}
		if strings.TrimSpace(check.Hint) == "" {
			t.Fatalf("want a fix hint for the missing go tool, got %+v", check)
		}
	})

	t.Run("tool go is not checked when no bound repo is a Go module", func(t *testing.T) {
		for _, check := range nodeDoctorChecks(t.Context(), nodeRunConfig{}, nil, nil) {
			if check.Name == "tool go" {
				t.Fatalf("tool go must not run without a bound Go module repo, got %+v", check)
			}
		}
	})

	t.Run("a 120-byte TMPDIR is reported as fail with a hint", func(t *testing.T) {
		skipOnWindows(t, "native Windows workers do not use a Unix socket")
		t.Setenv("TMPDIR", strings.Repeat("a", 120))

		check := checkTmpdir()
		if check.OK {
			t.Fatalf("want tmpdir reported as fail at 120 bytes, got %+v", check)
		}
		if strings.TrimSpace(check.Hint) == "" {
			t.Fatalf("want a fix hint for the long tmpdir, got %+v", check)
		}
	})

	t.Run("a healthy environment reports every check ok", func(t *testing.T) {
		setDoctorTestTools(t)
		for _, check := range nodeDoctorChecks(t.Context(), nodeRunConfig{}, nil, nil) {
			if !check.OK {
				t.Fatalf("check %q unexpectedly failed: %+v", check.Name, check)
			}
		}
	})
}

// TestDoctorGoOnlyForGoRepos: `go` is only required when a bound repo is itself a Go
// module, and a checkout with no origin remote is a warning, never a blocking failure.
func TestDoctorGoOnlyForGoRepos(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found on this machine's PATH")
	}

	nonGoRepo := t.TempDir()
	if out, err := exec.Command(git, "-C", nonGoRepo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}

	cfg := nodeRunConfig{RepoRoots: map[domain.ID]string{"repo-plain": nonGoRepo}}
	for _, check := range nodeDoctorChecks(t.Context(), cfg, []domain.ID{"repo-plain"}, nil) {
		if check.Name == "tool go" {
			t.Fatalf("a non-Go bound repo must not require tool go, got %+v", check)
		}
		if check.Name == "repo repo-plain" && !check.OK {
			t.Fatalf("a checkout with no origin remote must warn, not fail: %+v", check)
		}
	}
}

func TestNodeDoctorSaysFailedRuntimeIsRetried(t *testing.T) {
	cfg := nodeRunConfig{
		Runtimes: []nodeagent.RuntimeSpec{
			{Name: "codex", Command: "definitely-not-on-path-teuet-runtime"},
		},
	}
	checks := nodeDoctorChecks(t.Context(), cfg, nil, nil)
	check := findDoctorCheck(t, checks, "runtime codex")
	if check.OK {
		t.Fatalf("want missing runtime reported as fail, got %+v", check)
	}
	var out bytes.Buffer
	if err := writeDoctorOutput(&out, checks, false); err == nil {
		t.Fatal("want writeDoctorOutput to report an error when a runtime check fails")
	}
	got := out.String()
	for _, want := range []string{"other runtimes", "retry", "background", "circuit", "backoff"} {
		if !strings.Contains(strings.ToLower(got), want) {
			t.Errorf("doctor output %q missing %q", got, want)
		}
	}
}

func TestDoctorReportsModelTiers(t *testing.T) {
	home, cfg := nodeConfigFixture(t, `{"isolate_user_config":true,"runtimes":[{
		"name":"test","command":"sh","args":["test"],"source":"Owner benchmark","date":"2025-12-01",
		"tier_lines":{"low":10,"mid":20,"high":30,"strong":40},
		"models":[{"name":"alice","cost":2,"efforts":[
			{"name":"low","score":10},{"name":"medium","tier":"mid"},"high"
		]},{"name":"bob","efforts":[{"name":"high","score":30,"cost":2}]}]
	}]}`)
	deps := configNodeDeps(&configHost{}, &configNodeClient{})
	deps.clock = fixedClock{}
	checks, err := runNodeDoctor(t.Context(), home, nodeDoctorConfig{nodeRunConfig: cfg}, deps)
	if err != nil {
		t.Fatal(err)
	}
	var profiles []doctorCheck
	for _, c := range checks {
		if strings.HasPrefix(c.Name, "test ") {
			profiles = append(profiles, c)
		}
	}
	var out bytes.Buffer
	if err := writeDoctorOutput(&out, profiles, false); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	want := [][]string{
		{"alice@low", "score=10 cost=2 tier=low (derived)", "dominated by bob@high"},
		{"alice@medium", "score=missing cost=2 tier=mid (hand-set)"},
		{"alice@high", "score=missing cost=2 tier=low (missing)"},
		{"bob@high", "score=30 cost=2 tier=high (derived)"},
	}
	if len(lines) != len(want) {
		t.Fatalf("doctor output = %s", &out)
	}
	for i, parts := range want {
		for _, part := range append(parts, "older than 30 days", "date=2025-12-01", `source="Owner benchmark"`) {
			if !strings.Contains(lines[i], part) {
				t.Errorf("line %q missing %q", lines[i], part)
			}
		}
	}
	if strings.Contains(lines[3], "dominated") {
		t.Errorf("best profile marked dominated: %s", lines[3])
	}
}

// The connection flags are global, so doctor checks the server and credential node run would use.
func TestGlobalTargetReachesNodeDoctor(t *testing.T) {
	setDoctorTestTools(t)
	var authorization string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			testCompatibleHealth(w, r)
			return
		}
		if r.URL.Path == "/node/repositories" {
			authorization = r.Header.Get("Authorization")
		}
		_, _ = w.Write([]byte(`{"result":[]}`))
	}))
	defer server.Close()
	home, cfg := nodeConfigFixture(t, "{}")
	readMachine := nodeagent.CurrentMachine
	t.Cleanup(func() { nodeagent.CurrentMachine = readMachine })
	for _, machine := range []nodeagent.Machine{
		{},
		{MemoryPressureUnavailable: "cannot read /proc/pressure/memory"},
		{CPUPressureUnavailable: "cannot read /proc/pressure/cpu"},
	} {
		nodeagent.CurrentMachine = func() nodeagent.Machine { return machine }
		var out bytes.Buffer
		if code := Run(t.Context(), []string{"--home", home, "--server", server.URL, "--token-file", cfg.Target.tokenFile, "node", "doctor", "--node", "alice-node", "--text"},
			nil, &out, &out); code != 0 || !strings.Contains(out.String(), "reachable") || authorization != "Bearer fixture-token" {
			t.Fatalf("doctor = %d with %q: %s", code, authorization, &out)
		}
		for name, missing := range map[string]string{
			"memory pressure": machine.MemoryPressureUnavailable,
			"CPU pressure":    machine.CPUPressureUnavailable,
		} {
			if warned := strings.Contains(out.String(), name); warned != (missing != "") || !strings.Contains(out.String(), missing) {
				t.Fatalf("doctor with %s error %q: %s", name, missing, &out)
			}
		}
	}
}

func TestNodeDoctorShowsRuntimeVendor(t *testing.T) {
	cfg := nodeRunConfig{
		Runtimes: []nodeagent.RuntimeSpec{
			{Name: "alice", Vendor: "example", Command: "sh", PoolID: "alice-pool", Models: []string{"fast"}},
			{Name: "bob", Command: "sh", PoolID: "bob-pool", Models: []string{"fast"}},
		},
	}
	checks := nodeDoctorChecks(t.Context(), cfg, nil, nil)
	alice := findDoctorCheck(t, checks, "runtime alice")
	if !alice.OK || !strings.Contains(alice.Detail, "(vendor example)") {
		t.Fatalf("runtime alice check = %+v, want ok with (vendor example)", alice)
	}
	bob := findDoctorCheck(t, checks, "runtime bob")
	if !bob.OK || !strings.Contains(bob.Detail, "(vendor bob)") {
		t.Fatalf("runtime bob check = %+v, want ok with (vendor bob)", bob)
	}
}

func TestDoctorReportsLearnedRouting(t *testing.T) {
	setDoctorTestTools(t)
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		withAuth bool
		want     []string
		absent   []string
	}{
		{
			name:     "recording only",
			status:   http.StatusOK,
			body:     fmt.Sprintf(`{"contract_version":%d,"learned_routing":false,"cold_start_active":true,"cold_start_until":"2026-06-15T12:00:00Z"}`, domain.ReadContractVersion),
			withAuth: true,
			want:     []string{"learned routing", "ok", "recording only", "teuet autonomy set --learned-routing on"},
			absent:   []string{"cold start until"},
		},
		{
			name:     "on after cold start",
			status:   http.StatusOK,
			body:     fmt.Sprintf(`{"contract_version":%d,"learned_routing":true,"cold_start_active":false}`, domain.ReadContractVersion),
			withAuth: true,
			want:     []string{"learned routing", "ok", " on"},
			absent:   []string{"recording only", "cold start until"},
		},
		{
			name:     "on during cold start",
			status:   http.StatusOK,
			body:     fmt.Sprintf(`{"contract_version":%d,"learned_routing":true,"cold_start_active":true,"cold_start_until":"2026-06-15T12:00:00Z"}`, domain.ReadContractVersion),
			withAuth: true,
			want:     []string{"learned routing", "ok", "on (cold start until 2026-06-15 12:00 UTC)"},
			absent:   []string{"recording only"},
		},
		{
			name:     "view unavailable",
			status:   http.StatusInternalServerError,
			body:     `{"error":"unavailable"}`,
			withAuth: true,
			want:     []string{"learned routing", "ok", "state unavailable"},
		},
		{
			name:     "no viewer token",
			status:   http.StatusOK,
			body:     `{}`,
			withAuth: false,
			want:     []string{"learned routing", "ok", "state unavailable"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/health":
					testCompatibleHealth(w, r)
				case "/node/repositories":
					fmt.Fprint(w, `{"result":[]}`)
				case "/api/v1/views/evolution":
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.body)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			home, base := nodeConfigFixture(t, `{"isolate_user_config":true}`)
			args := []string{"--home", home, "--server", server.URL, "--token-file", base.Target.tokenFile, "node", "doctor", "--node", "alice-node", "--text"}
			if tc.withAuth {
				args = append(args, "--viewer-token-file", base.Target.tokenFile)
			}
			var out bytes.Buffer
			if code := Run(t.Context(), args, nil, &out, &out); code != 0 {
				t.Fatalf("node doctor exit %d: %s", code, &out)
			}
			got := out.String()
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("doctor output missing %q:\n%s", w, got)
				}
			}
			for _, a := range tc.absent {
				if strings.Contains(got, a) {
					t.Errorf("doctor output unexpectedly contains %q:\n%s", a, got)
				}
			}
		})
	}
}

func TestNodeDoctorChecksOutageReport(t *testing.T) {
	executable := testExecutable(t)
	for _, tc := range []struct {
		file string
		ok   bool
		want []string
	}{
		{file: `{}`, ok: true, want: []string{" warn ", "no notify command is set", "tells nobody when the server stops", `"deadman_notifier": "/path/to/command"`, "node.json"}},
		{file: fmt.Sprintf(`{"deadman_notifier":%q}`, executable), ok: true, want: []string{" ok ", "reported once", executable}},
		{file: `{"deadman_notifier":"/no/such/command"}`, want: []string{" fail ", "/no/such/command", "nobody is told"}},
	} {
		home, cfg := nodeConfigFixture(t, tc.file)
		checks, err := runNodeDoctor(t.Context(), home, nodeDoctorConfig{nodeRunConfig: cfg}, configNodeDeps(&configHost{}, &configNodeClient{}))
		if err != nil {
			t.Fatal(err)
		}
		check := findDoctorCheck(t, checks, "server outage")
		if check.OK != tc.ok {
			t.Errorf("%s: %+v", tc.file, check)
		}
		for _, want := range tc.want {
			if !strings.Contains(check.line(), want) {
				t.Errorf("%s: %q misses %q", tc.file, check.line(), want)
			}
		}
	}
}

func TestNodeDoctorChecksDiskOfWorkingCopies(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links need a privilege on Windows")
	}
	home, cfg := nodeConfigFixture(t, `{}`)
	disk := filepath.Join(t.TempDir(), "disk")
	if err := os.Symlink(disk, filepath.Join(home, worktreeDir)); err != nil {
		t.Fatal(err)
	}
	checks, err := runNodeDoctor(t.Context(), home, nodeDoctorConfig{nodeRunConfig: cfg}, configNodeDeps(&configHost{}, &configNodeClient{}))
	if err != nil {
		t.Fatal(err)
	}
	if check := findDoctorCheck(t, checks, "working copies"); check.OK || !strings.Contains(check.Detail, disk) {
		t.Errorf("check = %+v, want a failure that names %s", check, disk)
	}

	if err := os.Mkdir(disk, 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(disk)
	if err != nil {
		t.Fatal(err)
	}
	for _, free := range []uint64{minFreeRepoDisk - 1, minFreeRepoDisk} {
		check := checkWorkingCopies(filepath.Join(home, worktreeDir), func(path string) (uint64, error) {
			if path != root {
				t.Errorf("free space read at %s, want %s", path, root)
			}
			return free, nil
		})
		if !check.OK || check.Warning != (free < minFreeRepoDisk) || !strings.Contains(check.Detail, root) {
			t.Errorf("check with %d bytes free = %+v", free, check)
		}
	}
}

func TestNodeDoctorNotesUnconfiguredNotifier(t *testing.T) {
	setDoctorTestTools(t)
	run := func(t *testing.T, configured bool) (int, string) {
		t.Helper()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/health" {
				testCompatibleHealth(w, r)
				return
			}
			if r.URL.Path == "/deadman/notifier-status" {
				if configured {
					_, _ = w.Write([]byte(`{"result":{"configured":true}}`))
				} else {
					_, _ = w.Write([]byte(`{"result":{"configured":false}}`))
				}
				return
			}
			_, _ = w.Write([]byte(`{"result":[]}`))
		}))
		defer server.Close()
		home, cfg := nodeConfigFixture(t, "{}")
		var out bytes.Buffer
		code := Run(t.Context(), []string{"--home", home, "--server", server.URL, "--token-file", cfg.Target.tokenFile, "node", "doctor", "--node", "alice-node", "--text"},
			nil, &out, &out)
		return code, out.String()
	}

	t.Run("unconfigured notifier is a one-line note, not a failure", func(t *testing.T) {
		code, out := run(t, false)
		if code != 0 {
			t.Fatalf("doctor exited %d, want 0:\n%s", code, out)
		}
		var matches []string
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			if strings.HasPrefix(line, "notifier ") {
				matches = append(matches, line)
			}
		}
		if len(matches) != 1 {
			t.Fatalf("want one notifier line, got %d:\n%s", len(matches), out)
		}
		for _, want := range []string{"no notify command", "page", "supervisor", "--notifier"} {
			if !strings.Contains(matches[0], want) {
				t.Errorf("notifier line %q missing %q", matches[0], want)
			}
		}
	})

	t.Run("configured notifier omits the note", func(t *testing.T) {
		code, out := run(t, true)
		if code != 0 {
			t.Fatalf("doctor exited %d, want 0:\n%s", code, out)
		}
		if strings.Contains(out, "no notify command is set up") {
			t.Fatalf("unexpected notifier note when configured:\n%s", out)
		}
	})

	t.Run("local unix-socket watcher through defaultNodeRunDeps", func(t *testing.T) {
		requireTestServer(t)
		runSocket := func(t *testing.T, handler http.HandlerFunc) (int, string) {
			t.Helper()
			home := testutil.SocketDir(t)
			if err := os.WriteFile(filepath.Join(home, "node.json"), []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
			tokenPath := defaultNodeTokenPath(home, "alice-node")
			if err := os.MkdirAll(filepath.Dir(tokenPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(tokenPath, []byte("node-token\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			ln, err := net.Listen("unix", filepath.Join(home, socketName))
			if err != nil {
				t.Fatal(err)
			}
			mux := http.NewServeMux()
			mux.HandleFunc("GET /api/v1/health", testCompatibleHealth)
			mux.HandleFunc("/", handler)
			srv := &http.Server{Handler: mux}
			go func() { _ = srv.Serve(ln) }()
			t.Cleanup(func() { _ = srv.Close() })

			var out bytes.Buffer
			code := Run(t.Context(), []string{"--home", home, "node", "doctor", "--node", "alice-node", "--text"}, nil, &out, &out)
			return code, out.String()
		}

		t.Run("unconfigured notifier prints one-line note", func(t *testing.T) {
			code, out := runSocket(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/deadman/notifier-status" {
					_, _ = w.Write([]byte(`{"result":{"configured":false}}`))
					return
				}
				_, _ = w.Write([]byte(`{"result":[]}`))
			})
			if code != 0 {
				t.Fatalf("doctor exited %d, want 0:\n%s", code, out)
			}
			var matches []string
			for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
				if strings.HasPrefix(line, "notifier ") {
					matches = append(matches, line)
				}
			}
			if len(matches) != 1 {
				t.Fatalf("want one notifier line, got %d:\n%s", len(matches), out)
			}
			for _, want := range []string{"no notify command", "page", "supervisor", "--notifier"} {
				if !strings.Contains(matches[0], want) {
					t.Errorf("notifier line %q missing %q", matches[0], want)
				}
			}
		})

		t.Run("configured notifier omits the note", func(t *testing.T) {
			code, out := runSocket(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/deadman/notifier-status" {
					_, _ = w.Write([]byte(`{"result":{"configured":true}}`))
					return
				}
				_, _ = w.Write([]byte(`{"result":[]}`))
			})
			if code != 0 {
				t.Fatalf("doctor exited %d, want 0:\n%s", code, out)
			}
			if strings.Contains(out, "notifier ") {
				t.Fatalf("unexpected notifier line when configured:\n%s", out)
			}
		})

		t.Run("unreadable status is reported instead of treated as configured", func(t *testing.T) {
			code, out := runSocket(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/deadman/notifier-status" {
					http.Error(w, `{"error":"boom"}`, http.StatusInternalServerError)
					return
				}
				_, _ = w.Write([]byte(`{"result":[]}`))
			})
			if code != 0 {
				t.Fatalf("doctor exited %d, want 0:\n%s", code, out)
			}
			if !strings.Contains(out, "notifier status unavailable") {
				t.Fatalf("expected unavailable notifier status note, got:\n%s", out)
			}
		})
	})
}

func TestNodeDoctorWarnsOnVersionMismatch(t *testing.T) {
	setDoctorTestTools(t)
	savedVersion := Version
	t.Cleanup(func() { Version = savedVersion })

	for _, tc := range []struct {
		name          string
		clientVersion string
		serverVersion string
		wantWarn      string
	}{
		{name: "same version", clientVersion: "v0.14.0", serverVersion: "v0.14.0"},
		{name: "ahead", clientVersion: "v0.14.0", serverVersion: "v0.13.0", wantWarn: "v0.14.0 · teuet node upgrade --to v0.13.0"},
		{name: "behind", clientVersion: "v0.13.0", serverVersion: "v0.14.0", wantWarn: "v0.13.0 · teuet node upgrade --to v0.14.0"},
		{name: "unknown dev build", clientVersion: "dev", serverVersion: "v0.14.0"},
		{name: "unknown server version", clientVersion: "v0.14.0", serverVersion: ""},
		{name: "unknown dev server", clientVersion: "v0.14.0", serverVersion: "dev"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			Version = tc.clientVersion
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/health":
					testCompatibleHealth(w, r)
				case "/node/repositories":
					fmt.Fprint(w, `{"result":[]}`)
				case "/deadman/notifier-status":
					fmt.Fprint(w, `{"result":{"configured":true}}`)
				case "/api/v1/views/now":
					fmt.Fprintf(w, `{"contract_version":%d,"target_version":%q,"nodes":{"value":[]}}`, domain.ReadContractVersion, tc.serverVersion)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			home, cfg := nodeConfigFixture(t, `{"isolate_user_config":true}`)
			args := []string{"--home", home, "--server", server.URL, "--token-file", cfg.Target.tokenFile,
				"node", "doctor", "--node", "alice-node", "--viewer-token-file", cfg.Target.tokenFile, "--text"}
			var out bytes.Buffer
			if code := Run(t.Context(), args, nil, &out, &out); code != 0 {
				t.Fatalf("doctor exited %d, want 0:\n%s", code, out.String())
			}
			var versionLine string
			for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
				if strings.HasPrefix(line, "version ") {
					versionLine = line
				}
			}
			if tc.wantWarn == "" {
				if versionLine != "" {
					t.Fatalf("unexpected version warning %q:\n%s", versionLine, out.String())
				}
				return
			}
			if versionLine == "" {
				t.Fatalf("expected version warning %q, got:\n%s", tc.wantWarn, out.String())
			}
			if !strings.Contains(versionLine, " warn ") || !strings.Contains(versionLine, tc.wantWarn) {
				t.Fatalf("version line = %q, want warn with %q", versionLine, tc.wantWarn)
			}
		})
	}
}
