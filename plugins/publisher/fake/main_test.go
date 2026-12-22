package main

import (
	"bytes"
	"strings"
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
