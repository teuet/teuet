package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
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

// fakeUpgradeBinary is a shell script standing in for a real teuet build: it answers `node
// doctor` (ok) and `version` (ok) so the default doctor check and this test's health check
// both pass without ever executing real teuet code.
const fakeUpgradeBinary = "#!/bin/sh\n" +
	"if [ \"$1\" = node ] && [ \"$2\" = doctor ]; then exit 0; fi\n" +
	"if [ \"$1\" = version ]; then echo fake; exit 0; fi\n" +
	"exit 1\n"

// fakeUpgradeServer serves a release tarball containing fakeUpgradeBinary as "teuet", plus
// its SHA256SUMS, at the path shape install.sh (and ReleaseFetcher) download from.
func fakeUpgradeServer(t *testing.T, version string) *httptest.Server {
	t.Helper()
	asset := fmt.Sprintf("teuet-%s-linux-amd64.tar.gz", version)
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	content := []byte(fakeUpgradeBinary)
	if err := tw.WriteHeader(&tar.Header{Name: "teuet", Mode: 0o755, Size: int64(len(content))}); err != nil {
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
	cfg, err := parseNodeUpgradeArgs([]string{"--to", "v0.2.0", "--node", "n1", "--server", "https://l0.example.invalid"})
	if err != nil {
		t.Fatalf("parseNodeUpgradeArgs: %v", err)
	}
	if cfg.To != "v0.2.0" || cfg.Rollback {
		t.Fatalf("unexpected cfg: %+v", cfg)
	}
	wantArgs := []string{"--node", "n1", "--server", "https://l0.example.invalid"}
	if len(cfg.Args) != len(wantArgs) {
		t.Fatalf("Args = %v, want %v", cfg.Args, wantArgs)
	}
	for i := range wantArgs {
		if cfg.Args[i] != wantArgs[i] {
			t.Fatalf("Args = %v, want %v", cfg.Args, wantArgs)
		}
	}
	if _, err := parseNodeUpgradeArgs([]string{"--rollback"}); err != nil {
		t.Fatalf("--rollback alone should be valid: %v", err)
	}
}

// TestNodeUpgradeVerifiesChecksumAndSwaps (CLI level) drives `teuet node upgrade --to`
// end-to-end against a fake release server and a fake installed binary, and checks the
// binary on disk is the downloaded one afterward (SPEC requirement 1, 3).
func TestNodeUpgradeVerifiesChecksumAndSwaps(t *testing.T) {
	const version = "v0.2.0"
	srv := fakeUpgradeServer(t, version)

	dir := t.TempDir()
	binPath := filepath.Join(dir, "teuet")
	if err := os.WriteFile(binPath, []byte("old fake binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := nodeUpgradeConfig{To: version, ReleaseURL: srv.URL}
	deps := nodeUpgradeDeps{executable: func() (string, error) { return binPath, nil }, launch: selfCheckLaunch}
	var out bytes.Buffer
	if err := runNodeUpgrade(t.Context(), cfg, deps, &out); err != nil {
		t.Fatalf("runNodeUpgrade: %v", err)
	}
	content, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatalf("read swapped binary: %v", err)
	}
	if string(content) != fakeUpgradeBinary {
		t.Fatalf("binary was not swapped, got %q", content)
	}
	if _, err := os.Stat(binPath + ".prev"); err != nil {
		t.Fatalf("expected a .prev backup: %v", err)
	}
}

// TestNodeUpgradeRollsBackOnFailedDoctor (CLI level) points `--to` at a release whose asset
// fails the default doctor check (it has no "node doctor" success path), and checks the
// binary on disk is untouched (SPEC requirement 3).
func TestNodeUpgradeRollsBackOnFailedDoctor(t *testing.T) {
	const version = "v0.2.0"
	asset := fmt.Sprintf("teuet-%s-linux-amd64.tar.gz", version)
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	// This candidate always exits non-zero, so `node doctor` against it fails.
	content := []byte("#!/bin/sh\nexit 1\n")
	if err := tw.WriteHeader(&tar.Header{Name: "teuet", Mode: 0o755, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	tw.Close()
	gz.Close()
	tarball := buf.Bytes()
	sum := sha256.Sum256(tarball)
	sums := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), asset)
	mux := http.NewServeMux()
	mux.HandleFunc("/"+version+"/"+asset, func(w http.ResponseWriter, r *http.Request) { w.Write(tarball) })
	mux.HandleFunc("/"+version+"/SHA256SUMS", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(sums)) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	binPath := filepath.Join(dir, "teuet")
	if err := os.WriteFile(binPath, []byte("old fake binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := nodeUpgradeConfig{To: version, ReleaseURL: srv.URL}
	deps := nodeUpgradeDeps{executable: func() (string, error) { return binPath, nil }, launch: selfCheckLaunch}
	var out bytes.Buffer
	if err := runNodeUpgrade(t.Context(), cfg, deps, &out); err == nil {
		t.Fatal("expected an error reporting the rollback")
	}
	after, err := os.ReadFile(binPath)
	if err != nil || string(after) != "old fake binary" {
		t.Fatalf("binary must be untouched after rollback, got %q, err %v", after, err)
	}
	if _, err := os.Stat(binPath + ".prev"); err == nil {
		t.Fatal("no swap happened, so there must be no .prev backup")
	}
}

func TestNodeUpgradeRollbackFlagRestoresPreviousBinary(t *testing.T) {
	dir := t.TempDir()
	binPath := filepath.Join(dir, "teuet")
	if err := os.WriteFile(binPath, []byte("current"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binPath+".prev", []byte("previous"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := nodeUpgradeConfig{Rollback: true}
	deps := nodeUpgradeDeps{executable: func() (string, error) { return binPath, nil }}
	var out bytes.Buffer
	if err := runNodeUpgrade(t.Context(), cfg, deps, &out); err != nil {
		t.Fatalf("runNodeUpgrade --rollback: %v", err)
	}
	content, err := os.ReadFile(binPath)
	if err != nil || string(content) != "previous" {
		t.Fatalf("expected the binary restored to its previous content, got %q, err %v", content, err)
	}
}
