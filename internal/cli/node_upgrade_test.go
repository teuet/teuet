package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

// TestHelpHasNoBacktickPlaceholdersOrTestHooks covers requirement 5: --help must never
// render a backtick-quoted phrase from a flag's usage text as that flag's placeholder
// (e.g. a bool flag showing "-rollback node upgrade"), and a flag that exists only as a
// test hook (node upgrade --release-url) must not appear in --help at all.
func TestHelpHasNoBacktickPlaceholdersOrTestHooks(t *testing.T) {
	for _, args := range [][]string{
		{"node", "run", "--help"},
		{"node", "upgrade", "--help"},
		{"node", "doctor", "--help"},
		{"node", "service", "--help"},
		{"node", "register", "--help"},
		{"join", "--help"},
	} {
		var out bytes.Buffer
		if status := Run(t.Context(), args, nil, &out, io.Discard); status != 0 {
			t.Fatalf("%v exit = %d:\n%s", args, status, &out)
		}
		text := out.String()
		if strings.Contains(text, "`") {
			t.Fatalf("%v help leaks a backtick placeholder:\n%s", args, text)
		}
		if strings.Contains(text, "test hook") {
			t.Fatalf("%v help should hide its test-hook flag, got:\n%s", args, text)
		}
	}
}

const testUpgradeDoctor = "TEUET_TEST_UPGRADE_DOCTOR"

func doctorArgumentRelease(t *testing.T, version string) *httptest.Server {
	t.Helper()
	asset := fmt.Sprintf("teuet-%s-%s-%s.tar.gz", version, runtime.GOOS, runtime.GOARCH)
	var buf bytes.Buffer
	gz, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(gz)
	name := "teuet"
	content := []byte("#!/bin/sh\nprintf '%s\\n' \"$@\"\nexit 1\n")
	if runtime.GOOS == "windows" {
		t.Setenv(testUpgradeDoctor, "1")
		name += ".exe"
		content, err = os.ReadFile(testExecutable(t))
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(content))}); err != nil {
		t.Fatalf("tar header: %v", err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatalf("tar write: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	tarball := buf.Bytes()
	sum := sha256.Sum256(tarball)
	sums := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), asset)

	mux := http.NewServeMux()
	mux.HandleFunc("/"+version+"/"+asset, func(w http.ResponseWriter, r *http.Request) { w.Write(tarball) })
	mux.HandleFunc("/"+version+"/SHA256SUMS", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(sums)) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestParseNodeUpgradeArgs(t *testing.T) {
	if _, err := parseNodeUpgradeArgs(nil); err == nil {
		t.Fatal("expected an error when neither --to nor --rollback is given")
	}
	if _, err := parseNodeUpgradeArgs([]string{"--to", "v0.2.0", "--rollback"}); err == nil {
		t.Fatal("expected an error when --to and --rollback are combined")
	}
	cfg, err := parseNodeUpgradeArgs([]string{"--to", "v0.2.0", "--node", "bob"})
	if err != nil {
		t.Fatalf("parseNodeUpgradeArgs: %v", err)
	}
	if cfg.To != "v0.2.0" || cfg.Rollback {
		t.Fatalf("unexpected cfg: %+v", cfg)
	}
	if _, err := parseNodeUpgradeArgs([]string{"--rollback"}); err != nil {
		t.Fatalf("--rollback alone should be valid: %v", err)
	}
}

func TestNodeRollbackWithoutLedger(t *testing.T) {
	t.Setenv("TEUET_HOME", "")
	t.Setenv("HOME", t.TempDir())
	t.Chdir(t.TempDir())
	backup := testExecutable(t) + ".prev"
	if _, err := os.Stat(backup); !os.IsNotExist(err) {
		t.Fatalf("expected no backup at %s, got %v", backup, err)
	}
	var stderr bytes.Buffer
	status := Run(t.Context(), []string{"node", "upgrade", "--rollback"}, nil, io.Discard, &stderr)
	if status != 1 || !strings.Contains(stderr.String(), backup) {
		t.Fatalf("expected missing backup error, got status %d and %q", status, stderr.String())
	}
}

func TestNodeUpgradeDoctorArgumentsParse(t *testing.T) {
	const version = "v0.2.0"
	release := doctorArgumentRelease(t, version)
	home := t.TempDir()
	var stderr bytes.Buffer
	status := Run(t.Context(), []string{"--home", home, "--server", "https://example.invalid", "--token-file", "node.token",
		"node", "upgrade", "--to", version, "--release-url", release.URL, "--node", "bob"}, nil, io.Discard, &stderr)
	// The candidate prints its argv and deliberately fails so the test binary is never replaced.
	_, printed, ok := strings.Cut(strings.TrimSpace(stderr.String()), "exit status 1: ")
	if status == 0 || !ok {
		t.Fatalf("expected the candidate's argv in the doctor failure, got %s", &stderr)
	}
	root := flag.NewFlagSet("teuet", flag.ContinueOnError)
	doctorHome, server, token := root.String("home", "", ""), root.String("server", "", ""), root.String("token-file", "", "")
	if err := root.Parse(strings.Split(printed, "\n")); err != nil {
		t.Fatal(err)
	}
	args := root.Args()
	if *doctorHome != home || *server != "https://example.invalid" || *token != "node.token" || len(args) < 2 || !slices.Equal(args[:2], []string{"node", "doctor"}) {
		t.Fatalf("candidate command = %s", printed)
	}
	if cfg, _, err := parseNodeDoctorArgs(args[2:]); err != nil || cfg.NodeID != "bob" {
		t.Fatalf("candidate node = %q, %v", cfg.NodeID, err)
	}
}

func TestHostUpgradeProbeHeartbeatsWithoutTakingTheHostLock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("hosted supervisors require Unix")
	}
	for _, policy := range []string{"auto", "default", "notify", "pinned v1.2.3"} {
		t.Run(policy, func(t *testing.T) {
			config := `{"host_l3":{"member":"alice","runtime":"codex"}}`
			if policy != "default" {
				config = fmt.Sprintf(`{"upgrade_policy":%q,"host_l3":{"member":"alice","runtime":"codex"}}`, policy)
			}
			checkUpgradeProbe(t, config, true, policy == "pinned v1.2.3")
		})
	}
}

func TestNodeRunContractMismatch(t *testing.T) {
	for _, tc := range []struct {
		policy string
		server int
		start  bool
	}{
		{"auto", domain.ReadContractVersion + 1, true},
		{"notify", domain.ReadContractVersion + 1, false},
		{"pinned v1.2.3", domain.ReadContractVersion + 1, false},
		{"auto", domain.ReadContractVersion - 1, false},
	} {
		t.Run(fmt.Sprintf("%s/v%d", tc.policy, tc.server), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			heartbeat := make(chan struct{})
			received := sync.OnceFunc(func() { close(heartbeat); cancel() })
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/health":
					fmt.Fprintf(w, `{"ok":true,"contract_version":%d}`, tc.server)
				case "/node/repositories":
					fmt.Fprint(w, `{"result":["repo-alice"]}`)
				case "/node/heartbeat":
					writeResult(w, r, http.StatusOK, response{}, kernel.HeartbeatResult{}, "encode heartbeat")
					received()
				default:
					fmt.Fprint(w, `{"result":[]}`)
				}
			}))
			defer srv.Close()
			home, cfg := nodeConfigFixture(t, fmt.Sprintf(`{"upgrade_policy":%q,"repo_roots":{"repo-alice":""}}`, tc.policy))
			cfg.Target.server = srv.URL
			var stderr bytes.Buffer
			err := runNodeAgent(ctx, home, cfg, &stderr, defaultNodeRunDeps())
			select {
			case <-heartbeat:
				if !tc.start || strings.Count(stderr.String(), "waiting for automatic upgrade") != 1 {
					t.Fatalf("node started with stderr %q, error %v", stderr.String(), err)
				}
			default:
				if tc.start || err == nil || !strings.Contains(err.Error(), "unsupported view contract version") {
					t.Fatalf("node did not start: %v, stderr %q", err, stderr.String())
				}
			}
		})
	}
}

func TestWorkerUpgradeProbeHeartbeatsWithoutTakingWork(t *testing.T) {
	checkUpgradeProbe(t, `{"upgrade_policy":"auto"}`, false, false)
}

func checkUpgradeProbe(t *testing.T, config string, hosting, pinned bool) {
	t.Helper()
	home, cfg := nodeConfigFixture(t, config)
	var lock *os.File
	var err error
	if hosting {
		lock, err = lockNodeHost(home, "alice")
		t.Setenv("TEUET_HOST_UPGRADE_PROBE", "alice/codex")
	} else {
		lock, err = lockNodeWorker(home, cfg.NodeID, true)
		t.Setenv("TEUET_NODE_UPGRADE_PROBE", string(cfg.NodeID))
	}
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	requests := make(chan kernel.HeartbeatRequest, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			testCompatibleHealth(w, r)
			return
		case "/node/repositories":
			fmt.Fprint(w, `{"result":[]}`)
			return
		}
		var req kernel.HeartbeatRequest
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/node/heartbeat") ||
			json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "unexpected probe request", http.StatusBadRequest)
			return
		}
		requests <- req
		writeResult(w, r, http.StatusOK, response{}, kernel.HeartbeatResult{Instance: "active-worker"}, "encode heartbeat")
	}))
	defer srv.Close()
	cfg.Target.server, cfg.Hosting = srv.URL, hosting
	err = runNodeAgent(t.Context(), home, cfg, io.Discard, defaultNodeRunDeps())
	if pinned {
		if err == nil || len(requests) != 0 {
			t.Fatalf("pinned probe sent %d heartbeats, error %v", len(requests), err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	select {
	case req := <-requests:
		if req.Instance == "" || req.Hosting || req.HostedL3 != nil || len(req.Leases) > 0 || req.Capacity != nil || req.Runtimes != nil {
			t.Fatalf("probe advertised work: %+v", req)
		}
		if !hosting {
			if !req.Draining || req.HostRuntime != nil || req.Instance == "active-worker" {
				t.Fatalf("probe did not preserve the active worker: %+v", req)
			}
			return
		}
		if req.HostRuntime == nil || *req.HostRuntime != "codex" {
			t.Fatalf("probe claimed the supervisor or lacked its identity: %+v", req)
		}
	default:
		t.Fatal("probe sent no heartbeat")
	}
}

func TestVersionMismatchStopsNodeStartupAndGuidesDoctorAndStatus(t *testing.T) {
	for _, tc := range []struct {
		name          string
		serverVersion int
		action        string
	}{
		{"older server", domain.ReadContractVersion - 1, "Upgrade the server"},
		{"older client", domain.ReadContractVersion + 1, "Upgrade this teuet client"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, cfg := nodeConfigFixture(t, "{}")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/health", "/api/v1/views/now":
					fmt.Fprintf(w, `{"ok":true,"contract_version":%d}`, tc.serverVersion)
				case "/api/v1/auth/me":
					_ = json.NewEncoder(w).Encode(api.AuthMeResponse{Auth: domain.AuthenticatedPrincipal{
						Principal: domain.Principal{ID: "alice", Kind: domain.PrincipalHuman},
					}})
				case "/node/repositories":
					fmt.Fprint(w, `{"result":[]}`)
				default:
					t.Errorf("mismatched command tried %s %s", r.Method, r.URL.Path)
					http.Error(w, "unexpected request", http.StatusBadRequest)
				}
			}))
			defer server.Close()
			root := []string{"--home", home, "--server", server.URL, "--token-file", cfg.Target.tokenFile}
			var diagnostic string
			for _, command := range [][]string{
				{"status"},
				{"node", "doctor", "--node", string(cfg.NodeID), "--text"},
				{"node", "run", "--node", string(cfg.NodeID), "--once"},
			} {
				var out bytes.Buffer
				code := Run(t.Context(), append(slices.Clone(root), command...), nil, &out, &out)
				_, message, found := strings.Cut(out.String(), "unsupported view contract version")
				message, _, _ = strings.Cut(message, "\n")
				if code == 0 || !found || !strings.Contains(message, tc.action) {
					t.Errorf("%v exit %d, want %q: %s", command, code, tc.action, &out)
				}
				if diagnostic == "" {
					diagnostic = message
				}
				want := diagnostic
				if command[0] == "node" && command[1] == "run" && tc.serverVersion > domain.ReadContractVersion {
					want += ". Run teuet node upgrade --to <version>"
				}
				if message != want {
					t.Errorf("%v diagnostic = %q, want %q", command, message, want)
				}
			}
		})
	}
}
