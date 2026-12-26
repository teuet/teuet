package cas

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

func TestOpenNoFollowRejectsWindowsJunction(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "junction")
	if out, err := exec.Command("cmd.exe", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Fatalf("create junction: %v: %s", err, out)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	file, err := OpenNoFollow(root, "target")
	if err != nil {
		t.Fatalf("open ordinary entry: %v", err)
	}
	file.Close()
	file, err = OpenNoFollow(root, "junction")
	if file != nil {
		file.Close()
	}
	if !errors.Is(err, syscall.ELOOP) {
		t.Fatalf("open junction: got %v, want a no-follow error", err)
	}
}
