package integration

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestLocalJournalFileRoundTrip(t *testing.T) {
	f := startLocalJournal(t)
	draft := "Status: café\nNext: 確認 <plan>\n"
	f.setJournal(draft, "", "--expected-version", "0")
	f.checkJournal(draft, 1, false)

	ready := draft + "Decision: 继续 ✓\n"
	f.setJournal(ready, "", "--expected-version", "1", "--ready")
	f.checkJournal(ready, 2, true)
}

func TestLocalJournalLimitsAndVersion(t *testing.T) {
	f := startLocalJournal(t)
	const initial = "Initial notes\n"
	f.setJournal(initial, "", "--expected-version", "0")
	f.checkJournal(initial, 1, false)

	f.setJournal("Stale notes\n", "current version is 1", "--expected-version", "0", "--ready")
	f.checkJournal(initial, 1, false)
	f.setJournal("Unversioned notes\n", "--expected-version is required", "--ready")
	f.checkJournal(initial, 1, false)

	// Both HTML characters and JSON control characters can expand on the wire.
	const limit = 256 * 1024
	bounded := strings.Repeat("<<\x01\x02\x03\x04\x05\x06", limit/8)
	f.setJournal(bounded, "", "--expected-version", "1", "--ready")
	f.checkJournal(bounded, 2, true)
	f.setJournal(bounded+"<", "content exceeds 262144 bytes", "--expected-version", "2")
	f.checkJournal(bounded, 2, true)
}

func startLocalJournal(t *testing.T) *cliFixture {
	t.Helper()
	f := newCLI(t)
	// The shared fixture inherits its environment. Restore it at test cleanup.
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		t.Setenv(name, "")
		check(t, os.Unsetenv(name))
	}
	t.Setenv("HOME", f.home)
	t.Setenv("TMPDIR", f.home)
	t.Chdir(f.home)
	f.start("1h") // The watcher has no stdin.
	return f
}

func (f *cliFixture) setJournal(content, wantError string, flags ...string) {
	f.t.Helper()
	input, err := os.CreateTemp(f.home, "journal-")
	check(f.t, err)
	defer input.Close()
	_, err = input.WriteString(content)
	check(f.t, err)
	_, err = input.Seek(0, 0)
	check(f.t, err)
	args := append([]string{"--home", f.home, "l3", "journal", "set"}, flags...)
	cmd := exec.CommandContext(f.t.Context(), f.bin, args...)
	cmd.Stdin = input
	out, err := cmd.CombinedOutput()
	if (err == nil) != (wantError == "") || !strings.Contains(string(out), wantError) {
		f.t.Fatalf("set %v: exit %v, output %q, want error %q", flags, err, out, wantError)
	}
}

func (f *cliFixture) checkJournal(content string, version int, ready bool) {
	f.t.Helper()
	got := cliJSON[domain.L3Journal](f, "--json", "l3", "journal", "show")
	if got.MemberID != owner.ID || got.Version != version || got.Ready != ready || got.Content != content {
		f.t.Fatalf("show: member %q, version %d, ready %t, content %d bytes, exact match %t",
			got.MemberID, got.Version, got.Ready, len(got.Content), got.Content == content)
	}
}
