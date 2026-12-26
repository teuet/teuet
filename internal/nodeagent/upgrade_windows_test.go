package nodeagent

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func previousUpgradeBinary(bin string) string { return filepath.Join(bin+".prev", releaseBinaryName) }

func seedPreviousUpgrade(t *testing.T, bin string) {
	t.Helper()
	if err := os.Mkdir(bin+".prev", 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{releaseBinaryName: "previous", "changed": ""} {
		if err := os.WriteFile(filepath.Join(bin+".prev", name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWindowsUpgradeRunningImages(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "espace été")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	target := UpgradeTarget{BinaryPath: filepath.Join(dir, releaseBinaryName), AdapterDir: dir}
	adapter := "teuet-runtime-alice.exe"
	added := "teuet-runtime-bob.exe"
	original, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{target.BinaryPath, filepath.Join(dir, adapter)} {
		if err := os.WriteFile(path, original, 0o700); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), path, "-test.run=^TestWindowsUpgradeImageHelper$")
		cmd.Env = append(os.Environ(), "TEUET_TEST_UPGRADE_IMAGE=1")
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			in.Close()
			_ = cmd.Wait()
		})
		var ready string
		if _, err := fmt.Fscan(out, &ready); err != nil || ready != "ready" {
			t.Fatalf("start %s: %q, %v", path, ready, err)
		}
	}

	// The candidate is the same real PE image with a different checksum.
	candidate := append(append([]byte(nil), original...), []byte("candidate")...)
	asset := target.assetName(upgradeVersion)
	srv, _ := fakeReleaseServerFiles(t, upgradeVersion, asset, map[string][]byte{
		releaseBinaryName: candidate, adapter: candidate, added: candidate,
	})
	u := &Upgrader{Target: target, Fetcher: ReleaseFetcher{ReleaseURL: srv.URL},
		Args: []string{"-test.run=^$"}}
	if upgraded, err := u.Upgrade(t.Context(), "v0.1.0", upgradeVersion); !upgraded || err != nil {
		t.Fatalf("upgrade running images: upgraded=%v, err=%v", upgraded, err)
	}
	if err := Rollback(target); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{target.BinaryPath, filepath.Join(dir, adapter)} {
		got, err := os.Stat(path)
		if err != nil || got.Size() != int64(len(original)) {
			t.Fatalf("rollback %s: %v, %v", path, got, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, added)); !os.IsNotExist(err) {
		t.Fatalf("rollback left a new adapter: %v", err)
	}
}

func TestWindowsUpgradeImageHelper(t *testing.T) {
	if os.Getenv("TEUET_TEST_UPGRADE_IMAGE") == "1" {
		fmt.Println("ready")
		_, _ = io.Copy(io.Discard, os.Stdin)
	}
}
