package cli

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const serviceStopEnv = "TEUET_SERVICE_STOP"

func nodeDrainContexts(ctx context.Context, _ string) (context.Context, context.Context, func(), error) {
	claim, cancelClaim := context.WithCancel(ctx)
	runs, cancelRuns := context.WithCancel(ctx)
	done := make(chan struct{})
	signals := make(chan os.Signal, 2)
	// CREATE_NEW_PROCESS_GROUP disables Ctrl+C for an upgrade successor.
	windows.NewLazySystemDLL("kernel32.dll").NewProc("SetConsoleCtrlHandler").Call(0, 0)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	stopSession, err := watchWindowsSession(cancelClaim, cancelRuns, done)
	if err != nil {
		signal.Stop(signals)
		cancelClaim()
		cancelRuns()
		return nil, nil, nil, err
	}

	stop := func() {
		close(done)
		stopSession()
		signal.Stop(signals)
		cancelClaim()
		cancelRuns()
	}
	go func() {
		for first := true; ; {
			select {
			case sig := <-signals:
				if sig == syscall.SIGTERM {
					cancelClaim()
					cancelRuns()
				} else if first {
					cancelClaim()
					first = false
				} else {
					cancelRuns()
				}
			case <-done:
				return
			}
		}
	}()
	if path := os.Getenv(serviceStopEnv); path != "" {
		go watchServiceStop(done, path, cancelClaim)
	}
	return claim, runs, stop, nil
}

func watchServiceStop(done <-chan struct{}, path string, drain func()) {
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		if _, err := os.Stat(path); err == nil {
			drain()
			return
		}
		select {
		case <-done:
			return
		case <-tick.C:
		}
	}
}

const (
	wmClose           = 0x0010
	wmQueryEndSession = 0x0011
	wmEndSession      = 0x0016
)

var (
	user32          = windows.NewLazySystemDLL("user32.dll")
	createWindow    = user32.NewProc("CreateWindowExW")
	registerClass   = user32.NewProc("RegisterClassExW")
	unregisterClass = user32.NewProc("UnregisterClassW")
	getMessage      = user32.NewProc("GetMessageW")
	dispatchMessage = user32.NewProc("DispatchMessageW")
	postMessage     = user32.NewProc("PostMessageW")
	defWindowProc   = user32.NewProc("DefWindowProcW")
	quitMessage     = user32.NewProc("PostQuitMessage")
	destroyWindow   = user32.NewProc("DestroyWindow")
)

type windowClass struct {
	size, style                        uint32
	callback                           uintptr
	classExtra, windowExtra            int32
	instance, icon, cursor, background uintptr
	menuName, className                *uint16
	iconSmall                          uintptr
}

type windowMessage struct {
	window         uintptr
	message        uint32
	wparam, lparam uintptr
	time           uint32
	x, y           int32
	private        uint32
}

// The hidden top-level window receives logoff even for a task with no console.
// Windows gives applications a short shutdown budget, so cancel in-flight work
// on WM_ENDSESSION and let the normal lease and process cleanup run immediately.
func watchWindowsSession(drain, cancel func(), done <-chan struct{}) (func(), error) {
	type result struct {
		window uintptr
		err    error
	}
	ready := make(chan result, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		name, _ := windows.UTF16PtrFromString("teuet-node-" + strconv.FormatUint(uint64(windows.GetCurrentThreadId()), 10))
		class := windowClass{className: name}
		class.size = uint32(unsafe.Sizeof(class))
		class.callback = syscall.NewCallback(func(hwnd uintptr, message uint32, wparam, lparam uintptr) uintptr {
			switch message {
			case wmQueryEndSession:
				return 1
			case wmEndSession:
				if wparam != 0 {
					drain()
					cancel()
					<-done
				}
				return 0
			case wmClose:
				quitMessage.Call(0)
				return 0
			}
			value, _, _ := defWindowProc.Call(hwnd, uintptr(message), wparam, lparam)
			return value
		})
		atom, _, err := registerClass.Call(uintptr(unsafe.Pointer(&class)))
		if atom == 0 {
			ready <- result{err: err}
			return
		}
		defer unregisterClass.Call(uintptr(unsafe.Pointer(name)), 0)
		hwnd, _, err := createWindow.Call(0, uintptr(unsafe.Pointer(name)), 0, 0, 0, 0, 0, 0, 0, 0, 0, 0)
		if hwnd == 0 {
			ready <- result{err: err}
			return
		}
		defer destroyWindow.Call(hwnd)
		ready <- result{window: hwnd}
		var message windowMessage
		for {
			n, _, _ := getMessage.Call(uintptr(unsafe.Pointer(&message)), 0, 0, 0)
			if int32(n) <= 0 {
				return
			}
			dispatchMessage.Call(uintptr(unsafe.Pointer(&message)))
		}
	}()
	res := <-ready
	if res.err != nil {
		return nil, errors.New("cannot receive Windows logoff notifications: " + res.err.Error())
	}
	return func() {
		postMessage.Call(res.window, wmClose, 0, 0)
		<-finished
	}, nil
}

func nodeRunLifecycle(ctx context.Context, home string, foreground context.Context, run func(context.Context, context.Context) error) error {
	if foreground != nil {
		return run(ctx, foreground)
	}
	return runNodeWithDrain(ctx, home, run)
}
