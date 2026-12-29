package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestWindowsProcessHelper(t *testing.T) {
	i := slices.Index(os.Args, "--")
	if i < 0 || i+1 == len(os.Args) {
		return
	}
	args := os.Args[i+1:]
	switch args[0] {
	case "grandchild":
		time.Sleep(time.Minute)
	case "exit", "wait", "adapter":
		child := exec.Command(os.Args[0], "-test.run=^TestWindowsProcessHelper$", "--", "grandchild")
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		if args[0] == "adapter" {
			fmt.Fprintln(os.Stdout, `{"kind":"runtime","contract_version":"1.0","capabilities":["test"]}`)
		}
		fmt.Printf("%d\r\n", child.Process.Pid)
		if args[0] != "exit" {
			time.Sleep(time.Minute)
		}
	case "owner":
		_, _, err := StreamDetachedCommand(t.Context(), "", nil, nil, func(line []byte) error {
			fmt.Println(string(line))
			return nil
		}, os.Args[0], "-test.run=^TestWindowsProcessHelper$", "--", "wait")
		if err != nil {
			t.Fatal(err)
		}
	case "eof":
		fmt.Fprintln(os.Stdout, "ready")
		raw, err := io.ReadAll(os.Stdin)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(args[1], raw, 0600); err != nil {
			t.Fatal(err)
		}
	case "argv":
		_ = json.NewEncoder(os.Stdout).Encode(args[1:])
	case "env":
		fmt.Printf("%s\r\n%s\r\n%s\r\n%s\r\n", os.Getenv("Temp"), os.Getenv("tmp"), os.Getenv("Mixed_Case"), os.Getenv("GOMAXPROCS"))
	default:
		t.Fatalf("unknown helper %q", args[0])
	}
	os.Exit(0)
}

func TestWindowsJobTree(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"exit", "wait", "owner", "adapter"} {
		t.Run(mode, func(t *testing.T) {
			open := func(line []byte) windows.Handle {
				t.Helper()
				pid, err := strconv.Atoi(strings.TrimSpace(string(line)))
				if err != nil {
					t.Fatalf("expected a PID, got %q", line)
				}
				h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
				if err != nil && !(mode == "exit" && errors.Is(err, windows.ERROR_INVALID_PARAMETER)) {
					t.Fatal(err)
				}
				return h
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var handle windows.Handle
			switch mode {
			case "owner":
				// This process models a node dying without running its cleanup.
				cmd := exec.Command(self, "-test.run=^TestWindowsProcessHelper$", "--", mode)
				out, err := cmd.StdoutPipe()
				if err != nil {
					t.Fatal(err)
				}
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				defer cmd.Wait()
				defer cmd.Process.Kill()
				var pid int
				if _, err := fmt.Fscan(out, &pid); err != nil {
					t.Fatal(err)
				}
				handle = open([]byte(strconv.Itoa(pid)))
				if err := cmd.Process.Kill(); err != nil {
					t.Fatal(err)
				}
			case "adapter":
				h := &host{}
				runtime, err := h.StartRuntime(ctx, self, "-test.run=^TestWindowsProcessHelper$", "--", mode)
				if err != nil {
					t.Fatal(err)
				}
				defer runtime.Close()
				handle = open((<-runtime.(*hostRuntime).lines).line)
				if err := runtime.Close(); err != nil {
					t.Fatal(err)
				}
			default:
				var input []byte
				if mode == "wait" {
					// The leader never reads stdin. Cancellation must also
					// release the blocked writer for a large prompt.
					input = make([]byte, 1<<20)
				}
				_, code, err := StreamDetachedCommand(ctx, "", nil, input, func(line []byte) error {
					handle = open(line)
					if mode == "wait" {
						cancel()
					}
					return nil
				}, self, "-test.run=^TestWindowsProcessHelper$", "--", mode)
				if mode == "wait" && !errors.Is(err, context.Canceled) || mode == "exit" && (code != 0 || err != nil) {
					t.Fatalf("exit %d: %v", code, err)
				}
			}
			if handle != 0 {
				defer windows.CloseHandle(handle)
				if status, err := windows.WaitForSingleObject(handle, 5000); err != nil || status != windows.WAIT_OBJECT_0 {
					t.Fatalf("descendant survived, wait status %d: %v", status, err)
				}
			}
		})
	}
}

func TestWindowsCommandEnvironmentAndArgv(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	env := MergeEnv([]string{"MIXED_CASE=old", "TEMP=old", "TMP=old"}, map[string]string{
		"Mixed_Case": "new", "tmpdir": dir, "gomaxprocs": "3",
	})
	res, err := RunDetachedCommand(t.Context(), "", env, nil, 0, self, "-test.run=^TestWindowsProcessHelper$", "--", "env")
	if want := dir + "\n" + dir + "\nnew\n3\n"; err != nil || res.Stdout != want {
		t.Fatalf("environment output %q, want %q: %v", res.Stdout, want, err)
	}

	// A cmd-shim targeting an executable exercises the same %* resolution
	// without requiring Node.js or an installed vendor CLI on the test host.
	shim := filepath.Join(dir, "agent.cmd")
	target := filepath.Join(dir, "agent cli.exe")
	in, err := os.Open(self)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.Create(target)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(out, in)
	closeErr := out.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("copy executable: %v, %v", err, closeErr)
	}
	if err := os.WriteFile(shim, []byte("\"%dp0%\\agent cli.exe\" %*\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"", "quotes \"and\" \\", "line1\nline2", "你好 & %literal% !"}
	argv := append([]string{"-test.run=^TestWindowsProcessHelper$", "--", "argv"}, args...)
	env = MergeEnv(nil, map[string]string{"path": dir})
	res, err = RunDetachedCommand(t.Context(), "", env, nil, 0, "agent", argv...)
	var got []string
	if decodeErr := json.Unmarshal([]byte(res.Stdout), &got); err != nil || decodeErr != nil || !slices.Equal(got, args) {
		t.Fatalf("argv %q, stdout %q: %v, %v", got, res.Stdout, err, decodeErr)
	}
}

func TestWindowsNpmCmdShim(t *testing.T) {
	dir := t.TempDir()
	node := filepath.Join(dir, "node.exe")
	if err := os.WriteFile(node, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		rel    string
		target string
	}{
		{"js", `node_modules\@scope\agent\cli.js`, filepath.Join(dir, "node_modules", "@scope", "agent", "cli.js")},
		{"extensionless", `node_modules\agent\bin\cli`, filepath.Join(dir, "node_modules", "agent", "bin", "cli")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shim := filepath.Join(dir, tc.name+".cmd")
			body := "@ECHO off\r\nGOTO start\r\n:find_dp0\r\nSET dp0=%~dp0\r\nEXIT /b\r\n:start\r\nSETLOCAL\r\nCALL :find_dp0\r\n" +
				"endLocal & goto #_undefined_# 2>NUL || title %COMSPEC% & \"%_prog%\"  \"%dp0%\\" + tc.rel + "\" %*\r\n"
			if err := os.WriteFile(shim, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			gotTarget, gotNode, err := npmCommand(nil, shim)
			if err != nil {
				t.Fatalf("npmCommand: %v", err)
			}
			if gotTarget != tc.target || gotNode != node {
				t.Fatalf("got (%q, %q), want (%q, %q)", gotTarget, gotNode, tc.target, node)
			}
		})
	}
}

func TestWindowsGitShell(t *testing.T) {
	dir := t.TempDir()
	if _, err := runShellCommand(t.Context(), dir, MergeEnv(nil, map[string]string{"PATH": dir}), 0, nil, ":"); !errors.Is(err, ErrShellUnsupported) {
		t.Fatalf("missing Git error: %v", err)
	}
	git, err := exec.LookPath("git.exe")
	if err != nil {
		t.Skip("Git for Windows is not installed on PATH")
	}
	env := MergeEnv(nil, map[string]string{"PATH": filepath.Dir(git)})
	result, err := runShellCommand(t.Context(), dir, env, 0, nil, "part='check \"quote\"'\nprintf '%s\\r\\n' \"$part\" | grep check")
	if err != nil || result.Stdout != "check \"quote\"\n" {
		t.Fatalf("output %+v: %v", result, err)
	}
	result, err = RunDetachedCommand(t.Context(), dir, env, []byte("stdin\n"), 0, "sh", "-c", "cat | grep stdin")
	if err != nil || result.Stdout != "stdin\n" {
		t.Fatalf("sh with only Git on PATH: %+v: %v", result, err)
	}
}

func TestWindowsExchangeClosesInput(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(t.TempDir(), "after-eof")
	err = ExchangeDetachedCommand(t.Context(), "", nil, func(stdin io.WriteCloser, stdout io.Reader) error {
		var ready string
		if _, err := fmt.Fscanln(stdout, &ready); err != nil {
			return fmt.Errorf("wait for child readiness: %w", err)
		}
		if ready != "ready" {
			return fmt.Errorf("unexpected child readiness message %q", ready)
		}
		_, err := io.WriteString(stdin, "request")
		return err
	}, self, "-test.run=^TestWindowsProcessHelper$", "--", "eof", output)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(output)
	if err != nil || string(raw) != "request" {
		t.Fatalf("child did not receive EOF: %q, %v", raw, err)
	}
}
