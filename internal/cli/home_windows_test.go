package cli

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestWindowsTokenDefaultOwner(t *testing.T) {
	token := windows.GetCurrentProcessToken()
	var size uint32
	if err := windows.GetTokenInformation(token, windows.TokenOwner, nil, 0, &size); !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) {
		t.Fatal(err)
	}
	buffer := make([]byte, size)
	if err := windows.GetTokenInformation(token, windows.TokenOwner, &buffer[0], size, &size); err != nil {
		t.Fatal(err)
	}
	want := (*(**windows.SID)(unsafe.Pointer(&buffer[0]))).String()
	runtime.KeepAlive(buffer)
	if want == "" {
		t.Fatal("token returned an invalid default owner")
	}

	owner, err := tokenDefaultOwner(token)
	if err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	if got := owner.String(); got != want {
		t.Fatal("returned SID does not match the token's default owner")
	}
}

func TestWindowsFileLock(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := ensurePrivateDir(home); err != nil {
		t.Fatal(err)
	}
	first, err := acquireWriter(home)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	path := filepath.Join(home, lockName)
	if other, err := lockFile(path, false); !errors.Is(err, errWriterActive) {
		if other != nil {
			other.Close()
		}
		t.Fatalf("shared lock against writer: got %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		reader, err := lockFile(path, false)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
	}
	if writer, err := acquireWriter(home); !errors.Is(err, errWriterActive) {
		if writer != nil {
			writer.Close()
		}
		t.Fatalf("writer lock against readers: got %v", err)
	}
}

func TestWindowsPrivatePathsRejectJunction(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "junction")
	if out, err := exec.Command("cmd.exe", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Fatalf("create junction: %v: %s", err, out)
	}
	if err := privateDirectory(link); err == nil || !strings.Contains(err.Error(), "reparse point") {
		t.Fatalf("private directory: got %v, want reparse point refusal", err)
	}
	file, err := openPrivate(link, os.O_RDONLY)
	if file != nil {
		file.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "reparse point") {
		t.Fatalf("private file: got %v, want reparse point refusal", err)
	}
}

func TestWindowsServerCommandUnavailable(t *testing.T) {
	for _, args := range [][]string{{"init", "--owner", "alice"}, {"watch"}, {"serve"}} {
		t.Run(args[0], func(t *testing.T) {
			var stderr strings.Builder
			code := Run(t.Context(), args, nil, io.Discard, &stderr)
			if code != 1 || !strings.Contains(stderr.String(), "The teuet server does not run on Windows.") {
				t.Fatalf("exit %d: %s", code, stderr.String())
			}
		})
	}
}

func TestWindowsNodeTokenACL(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	path := filepath.Join(home, "node.token")
	if err := writePrivateLine(path, "test-token"); err != nil {
		t.Fatal(err)
	}
	if err := checkPrivateFile(path, os.O_RDONLY); err != nil {
		t.Fatal(err)
	}
	loose := filepath.Join(t.TempDir(), "node.token")
	if err := os.WriteFile(loose, []byte("test-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkPrivateFile(loose, os.O_RDONLY); err == nil {
		t.Fatal("accepted a token that inherits the broader temp-directory ACL")
	}
}
