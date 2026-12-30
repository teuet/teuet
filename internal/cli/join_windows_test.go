package cli

import (
	"os"
	"testing"
	"time"
	"unsafe"

	"github.com/teuet/teuet/internal/testutil/testcmd"
	"golang.org/x/sys/windows"
)

// keyRecord is an INPUT_RECORD that holds a KEY_EVENT_RECORD.
type keyRecord struct {
	eventType, _               uint16
	down                       int32
	repeat, keyCode, scan, chr uint16
	controls                   uint32
}

func TestWindowsNodeInvitationPrompt(t *testing.T) {
	kernel32 := windows.NewLazySystemDLL("kernel32.dll")
	// A test process may start without a console. This fails harmlessly if it has one.
	if ok, _, _ := kernel32.NewProc("AllocConsole").Call(); ok != 0 {
		t.Cleanup(func() { kernel32.NewProc("FreeConsole").Call() })
	}
	console, err := os.OpenFile("CONIN$", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer console.Close()
	handle := windows.Handle(console.Fd())
	var before uint32
	if err := windows.GetConsoleMode(handle, &before); err != nil {
		t.Fatal(err)
	}
	defer windows.SetConsoleMode(handle, before)
	visible := before | windows.ENABLE_ECHO_INPUT | windows.ENABLE_LINE_INPUT | windows.ENABLE_PROCESSED_INPUT
	if err := windows.SetConsoleMode(handle, visible); err != nil {
		t.Fatal(err)
	}
	stdin := os.Stdin
	os.Stdin = console
	defer func() { os.Stdin = stdin }()

	type answer struct {
		line string
		err  error
	}
	done := make(chan answer, 1)
	go func() {
		line, err := readInvitation("")
		done <- answer{line, err}
	}()
	// Type only once the prompt hides what is typed.
	deadline := time.After(testcmd.WaitTimeout)
	var mode uint32
	for mode = visible; mode&windows.ENABLE_ECHO_INPUT != 0; {
		select {
		case got := <-done:
			t.Fatalf("prompt ended before it hid the input: %q, %v", got.line, got.err)
		case <-deadline:
			t.Fatal("prompt never hid typed input")
		case <-time.After(10 * time.Millisecond):
		}
		if err := windows.GetConsoleMode(handle, &mode); err != nil {
			t.Fatal(err)
		}
	}
	const link = "https://fleet.example.invalid/join#member=alice&token=fixture"
	var keys []keyRecord
	for _, c := range link + "\r" {
		keys = append(keys, keyRecord{eventType: 1, down: 1, repeat: 1, chr: uint16(c)})
	}
	var written uint32
	if ok, _, err := kernel32.NewProc("WriteConsoleInputW").Call(uintptr(handle), uintptr(unsafe.Pointer(&keys[0])), uintptr(len(keys)), uintptr(unsafe.Pointer(&written))); ok == 0 || int(written) != len(keys) {
		t.Fatalf("typed %d of %d keys: %v", written, len(keys), err)
	}
	got := <-done
	if server, member, token, err := inviteLink(got.line); got.err != nil || err != nil ||
		server != "https://fleet.example.invalid" || member != "alice" || token != "fixture" {
		t.Fatalf("prompt read %q, %v, %v", got.line, got.err, err)
	}
	if err := windows.GetConsoleMode(handle, &mode); err != nil || mode != visible {
		t.Fatalf("console mode after the prompt = %#x, %v, want %#x", mode, err, visible)
	}
}
