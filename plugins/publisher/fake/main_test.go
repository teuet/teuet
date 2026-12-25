package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func call(t *testing.T, dir, request string) []string {
	t.Helper()
	t.Setenv(dirEnv, dir)
	var out, errOut bytes.Buffer
	if code := run(nil, strings.NewReader(request+"\n"), &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	return strings.Split(strings.TrimSpace(out.String()), "\n")
}

func TestFakeServesHandshakeAndOneReply(t *testing.T) {
	dir := t.TempDir()
	publish := `{"op":"publish","op_id":"op-alice-1","target":"example.invalid/alice/project:main","delivery":{"sha256":"` + strings.Repeat("c", 64) + `","commit":{"repository":"/nowhere","id":"` + strings.Repeat("a", 40) + `","base":"` + strings.Repeat("b", 40) + `"}}}`
	lines := call(t, dir, publish)
	if len(lines) != 2 || !strings.Contains(lines[0], `"kind":"publisher"`) || !strings.Contains(lines[1], `"state":"submitted"`) {
		t.Fatalf("lines %q", lines)
	}
	if again := call(t, dir, publish); again[1] != lines[1] {
		t.Fatalf("repeat reply %q, want %q", again[1], lines[1])
	}
}

func TestFakeRequiresStateDirectory(t *testing.T) {
	t.Setenv(dirEnv, "")
	if code := run(nil, strings.NewReader("{}\n"), &bytes.Buffer{}, &bytes.Buffer{}); code == 0 {
		t.Fatal("run without a state directory succeeded")
	}
}

func TestFakeControlReportsReasonOnStderr(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(dirEnv, dir)
	target, opID := "example.invalid/alice/project:main", "op-missing"

	var errOut bytes.Buffer
	if code := run([]string{"merge", "unchanged", target, opID}, nil, &bytes.Buffer{}, &errOut); code != 1 {
		t.Fatalf("missing change exit = %d, want 1", code)
	}
	if !strings.Contains(errOut.String(), "no change") {
		t.Fatalf("missing change stderr = %q, want reason naming missing change", errOut.String())
	}

	ref := refFor(target, opID)
	if err := os.MkdirAll(filepath.Join(dir, "changes"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "changes", ref+".json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	errOut.Reset()
	if code := run([]string{"merge", "unchanged", target, opID}, nil, &bytes.Buffer{}, &errOut); code != 1 {
		t.Fatalf("corrupt change exit = %d, want 1", code)
	}
	if !strings.Contains(errOut.String(), "load change") {
		t.Fatalf("corrupt change stderr = %q, want reason naming load failure", errOut.String())
	}
}

func TestFakeConcurrentQueryAndMerge(t *testing.T) {
	dir := t.TempDir()
	target, opID := "example.invalid/alice/project:main", "op-alice-1"
	publish := `{"op":"publish","op_id":"` + opID + `","target":"` + target + `","delivery":{"sha256":"` + strings.Repeat("c", 64) + `","commit":{"repository":"/nowhere","id":"` + strings.Repeat("a", 40) + `","base":"` + strings.Repeat("b", 40) + `"}}}`
	query := `{"op":"query","op_id":"` + opID + `","target":"` + target + `","repository":"/nowhere"}`
	call(t, dir, publish)

	var wg sync.WaitGroup
	errs := make(chan string, 16)
	for range 4 {
		wg.Go(func() {
			for range 10 {
				var out, errOut bytes.Buffer
				if code := run(nil, strings.NewReader(query+"\n"), &out, &errOut); code != 0 {
					errs <- "query: " + errOut.String()
					return
				}
			}
		})
	}
	wg.Go(func() {
		var out, errOut bytes.Buffer
		if code := run([]string{"merge", "unchanged", target, opID}, nil, &out, &errOut); code != 0 {
			errs <- "merge: " + errOut.String()
		}
	})
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatal(msg)
	}

	if lines := call(t, dir, query); !strings.Contains(lines[1], `"state":"committed"`) {
		t.Fatalf("post-merge query = %q, want committed", lines[1])
	}
	entries, err := os.ReadDir(filepath.Join(dir, "changes"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != refFor(target, opID)+".json" {
		t.Fatalf("changes entries = %v, want only the change file", entries)
	}
}
