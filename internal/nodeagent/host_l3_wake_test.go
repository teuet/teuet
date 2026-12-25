package nodeagent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil"
)

type wakeTUISubmission struct {
	Text      string `json:"text"`
	Bracketed bool   `json:"bracketed"`
}

// wakeTUIForTest is a stand-in interactive TUI for tmux wake tests. It enables bracketed
// paste mode, collects pasted text into an input box, treats Enter arriving together with a
// paste (or within a short paste-burst window) as a newline instead of submitting, and
// optionally ignores the first dropEnters standalone Enters to exercise retry and failure.
func wakeTUIForTest(args []string) int {
	if len(args) < 3 {
		return 2
	}
	outPath := args[0]
	dropEnters, err := strconv.Atoi(args[1])
	if err != nil {
		return 2
	}
	collapseLines, err := strconv.Atoi(args[2])
	if err != nil {
		return 2
	}

	const (
		pasteStart = "\x1b[200~"
		pasteEnd   = "\x1b[201~"
		burstGrace = 60 * time.Millisecond
	)

	var (
		buf         strings.Builder
		inPaste     bool
		sawPaste    bool
		lastPasteAt time.Time
		submitted   int
	)
	render := func() {
		var screen strings.Builder
		screen.WriteString("\x1b[2J\x1b[H")
		if submitted > 0 {
			fmt.Fprintf(&screen, "submitted #%d\r\n", submitted)
		}
		screen.WriteString("────────\r\n")
		text := buf.String()
		lines := strings.Split(text, "\n")
		if collapseLines > 0 && len(lines) > collapseLines {
			fmt.Fprintf(&screen, "❯ [Pasted text #1 +%d lines]\r\n", len(lines)-1)
		} else {
			screen.WriteString("❯ ")
			screen.WriteString(strings.ReplaceAll(text, "\n", "\r\n"))
			screen.WriteString("\r\n")
		}
		screen.WriteString("────────\r\n")
		screen.WriteString("  ready\r\n")
		_, _ = os.Stdout.WriteString(screen.String())
	}

	// Enable bracketed paste mode and draw initial empty prompt.
	_, _ = os.Stdout.WriteString("\x1b[?2004h")
	render()

	raw := make([]byte, 4096)
	var pending []byte
	for {
		n, err := os.Stdin.Read(raw)
		if n > 0 {
			now := time.Now()
			pending = append(pending, raw[:n]...)
			multi := len(pending) > 1
			for len(pending) > 0 {
				if bytes.HasPrefix(pending, []byte(pasteStart)) {
					inPaste = true
					sawPaste = true
					lastPasteAt = now
					pending = pending[len(pasteStart):]
					continue
				}
				if bytes.HasPrefix(pending, []byte(pasteEnd)) {
					inPaste = false
					lastPasteAt = now
					pending = pending[len(pasteEnd):]
					continue
				}
				// Wait for the rest of an incomplete bracketed-paste escape sequence.
				if pending[0] == 0x1b && (bytes.HasPrefix([]byte(pasteStart), pending) || bytes.HasPrefix([]byte(pasteEnd), pending)) {
					break
				}
				b := pending[0]
				pending = pending[1:]
				if inPaste {
					lastPasteAt = now
					if b == '\r' {
						buf.WriteByte('\n')
					} else {
						buf.WriteByte(b)
					}
					continue
				}
				switch b {
				case 0x15: // Ctrl-U
					buf.Reset()
					sawPaste = false
				case '\r', '\n':
					if multi || now.Sub(lastPasteAt) < burstGrace {
						// Enter arrived with or right after a paste: treat as a newline.
						buf.WriteByte('\n')
					} else if dropEnters > 0 {
						dropEnters--
						buf.WriteByte('\n')
					} else if buf.Len() > 0 {
						rec, _ := json.Marshal(wakeTUISubmission{Text: buf.String(), Bracketed: sawPaste})
						f, ferr := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
						if ferr == nil {
							_, _ = f.Write(append(rec, '\n'))
							_ = f.Close()
						}
						submitted++
						buf.Reset()
						sawPaste = false
					}
				default:
					buf.WriteByte(b)
				}
			}
			render()
		}
		if err != nil {
			return 0
		}
	}
}

func startWakeTUISession(t *testing.T, dropEnters, collapseLines int) (*hostL3Supervisor, string, func() []wakeTUISubmission) {
	t.Helper()
	if !hasTmux() {
		t.Skip("tmux not on PATH")
	}
	dir, err := os.MkdirTemp(testutil.ShortTempDir(), "teuet-tmux-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	prior := tmuxSocketArgs
	tmuxSocketArgs = func() []string { return []string{"-S", filepath.Join(dir, "s")} }
	t.Cleanup(func() {
		_ = tmuxCommand(context.Background(), "kill-server").Run()
		tmuxSocketArgs = prior
	})

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(t.TempDir(), "submitted.jsonl")
	sup := newTestHostL3Supervisor(t, nil)
	sup.useTmux = true
	name := tmuxWindowName(sup.spec.Member)
	cmdLine := fmt.Sprintf("stty raw -echo; exec %s wake-tui %s %d %d",
		domain.ShellQuote(exe), domain.ShellQuote(outPath), dropEnters, collapseLines)
	if out, err := tmuxCommand(t.Context(), "-f", "/dev/null", "new-session", "-d", "-s", name, "sh", "-c", cmdLine).CombinedOutput(); err != nil {
		t.Fatalf("tmux new-session: %v: %s", err, out)
	}
	waitFor(t, "stand-in TUI ready", func() bool {
		pane, err := capturePane(t.Context(), "="+name+":")
		return err == nil && strings.Contains(pane, "ready")
	})

	readSubmissions := func() []wakeTUISubmission {
		t.Helper()
		data, err := os.ReadFile(outPath)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		var out []wakeTUISubmission
		for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
			if line == "" {
				continue
			}
			var s wakeTUISubmission
			if err := json.Unmarshal([]byte(line), &s); err != nil {
				t.Fatalf("decode submission %q: %v", line, err)
			}
			out = append(out, s)
		}
		return out
	}
	return sup, "=" + name + ":", readSubmissions
}

func TestHostedTmuxWakeDelivery(t *testing.T) {
	multiline := strings.Join([]string{
		l3NewsHeader,
		"  item-1  Review ready",
		"  item-2  Check failed",
		"  item-3  Waiting for answer",
		"  item-4  Landed on main",
		"  item-5  New remark from alice",
		"  item-6  Budget warning",
		"  item-7  Hold lifted",
		"  item-8  Ready to dispatch",
		"  item-9  Summary line",
	}, "\n")

	t.Run("multiline message submitted once via bracketed paste", func(t *testing.T) {
		sup, _, read := startWakeTUISession(t, 0, 0)
		if err := sup.sendWake(t.Context(), multiline); err != nil {
			t.Fatalf("sendWake: %v", err)
		}
		got := read()
		if len(got) != 1 {
			t.Fatalf("submissions = %d, want 1", len(got))
		}
		if !got[0].Bracketed {
			t.Fatal("expected bracketed paste")
		}
		if got[0].Text != multiline {
			t.Fatalf("submitted text mismatch:\ngot:  %q\nwant: %q", got[0].Text, multiline)
		}
	})

	t.Run("collapsed multiline paste submitted once", func(t *testing.T) {
		sup, _, read := startWakeTUISession(t, 0, 4)
		if err := sup.sendWake(t.Context(), multiline); err != nil {
			t.Fatalf("sendWake: %v", err)
		}
		got := read()
		if len(got) != 1 || !got[0].Bracketed || got[0].Text != multiline {
			t.Fatalf("unexpected submissions: %+v", got)
		}
	})

	t.Run("one-line compact command works", func(t *testing.T) {
		sup, _, read := startWakeTUISession(t, 0, 4)
		if err := sup.sendWake(t.Context(), compactCommand); err != nil {
			t.Fatalf("sendWake: %v", err)
		}
		got := read()
		if len(got) != 1 || got[0].Text != compactCommand {
			t.Fatalf("unexpected submissions: %+v", got)
		}
	})

	t.Run("retries Enter when message stays in input line and submits once", func(t *testing.T) {
		sup, _, read := startWakeTUISession(t, 1, 4)
		if err := sup.sendWake(t.Context(), multiline); err != nil {
			t.Fatalf("sendWake: %v", err)
		}
		got := read()
		if len(got) != 1 {
			t.Fatalf("submissions = %d, want 1", len(got))
		}
		if !strings.HasPrefix(got[0].Text, multiline) {
			t.Fatalf("unexpected text: %q", got[0].Text)
		}
	})

	t.Run("reports failed wake when message stays in input line", func(t *testing.T) {
		sup, _, read := startWakeTUISession(t, 99, 4)
		if err := sup.sendWake(t.Context(), multiline); err == nil {
			t.Fatal("expected error when message stays in input line")
		}
		if got := read(); len(got) != 0 {
			t.Fatalf("expected no submission, got %+v", got)
		}
	})

	t.Run("enter together with paste is taken as newline by stand-in", func(t *testing.T) {
		_, target, read := startWakeTUISession(t, 0, 0)
		// Prove the stand-in reproduces the real bug: sending text and Enter together leaves
		// the message unsubmitted in the input box.
		if err := tmuxCommand(t.Context(), "send-keys", "-t", target, "C-u", ";", "send-keys", "-t", target, "-l", multiline, ";", "send-keys", "-t", target, "Enter").Run(); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "pasted text visible in stand-in", func() bool {
			pane, err := capturePane(t.Context(), target)
			return err == nil && strings.Contains(pane, "item-9")
		})
		if got := read(); len(got) != 0 {
			t.Fatalf("stand-in submitted text despite combined paste+Enter: %+v", got)
		}
	})
}

func TestFindPastedInputAndStillPresent(t *testing.T) {
	before := strings.Join([]string{
		"❯ previous message",
		"⏺ Done.",
		"────────",
		"❯ ",
		"────────",
		"  ? for shortcuts",
	}, "\n")

	t.Run("collapsed paste with changed footer hint", func(t *testing.T) {
		pasted := strings.Join([]string{
			"❯ previous message",
			"⏺ Done.",
			"────────",
			"❯ [Pasted text #1 +8 lines]",
			"────────",
			"  ctrl+g to edit",
		}, "\n")
		mark, ok := findPastedInput(before, pasted, l3NewsHeader+"\nline 2")
		if !ok {
			t.Fatal("expected mark")
		}
		if !inputStillPresent(pasted, mark) {
			t.Fatal("expected pasted input still present")
		}
		// Blank line inserted by Enter inside the input box: still present.
		withNewline := strings.Join([]string{
			"❯ previous message",
			"⏺ Done.",
			"────────",
			"❯ [Pasted text #1 +8 lines]",
			"",
			"────────",
			"  ctrl+g to edit",
		}, "\n")
		if !inputStillPresent(withNewline, mark) {
			t.Fatal("expected input still present after newline")
		}
		// Submitted: input box cleared and message moved up into transcript.
		submitted := strings.Join([]string{
			"❯ News for you, kept by your host until you were idle.",
			"⏺ Thinking...",
			"────────",
			"❯ ",
			"────────",
			"  ? for shortcuts",
		}, "\n")
		if inputStillPresent(submitted, mark) {
			t.Fatal("expected submitted input to be cleared")
		}
	})

	t.Run("verbatim paste with status bar tick while stuck", func(t *testing.T) {
		pasted := strings.Join([]string{
			"────────",
			"❯ /compact",
			"────────",
			"  12:01",
		}, "\n")
		mark, ok := findPastedInput(before, pasted, "/compact")
		if !ok {
			t.Fatal("expected mark")
		}
		ticked := strings.Join([]string{
			"────────",
			"❯ /compact",
			"────────",
			"  12:02",
		}, "\n")
		if !inputStillPresent(ticked, mark) {
			t.Fatal("expected input still present when only status bar changed")
		}
	})
}
