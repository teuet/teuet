package cli

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

func TestWindowsNodeRejectsUnsupportedOptionsBeforeHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "espace été", ".teuet")
	for _, args := range [][]string{
		{"serve"}, {"watch"}, {"node", "run", "--host-l3"},
		{"node", "service", "install", "--host-l3"},
		{"node", "attach", "--all", "--tmux"}, {"node", "attach", "--all"}, {"node", "attach", "run-alice", "--tmux"},
	} {
		var out, stderr bytes.Buffer
		code := Run(t.Context(), append([]string{"--home", home}, args...), nil, &out, &stderr)
		if code == 0 || strings.Count(stderr.String(), "\n") != 1 || !strings.Contains(stderr.String(), "run on Windows.") {
			t.Errorf("%v: status %d, stderr %q", args, code, stderr.String())
		}
		if _, err := os.Stat(home); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%v touched home: %v", args, err)
		}
	}
}

func TestWindowsNodeHomeAndAttachLock(t *testing.T) {
	profile := filepath.Join(t.TempDir(), "espace été")
	t.Setenv("USERPROFILE", profile)
	home, err := homePath("")
	if want := filepath.Join(profile, ".teuet"); err != nil || home != want {
		t.Fatalf("homePath = %q, %v, want %q", home, err, want)
	}
	state := filepath.Join(home, stateName)
	if err := ensurePrivateDir(state); err != nil {
		t.Fatal(err)
	}
	if check := checkWriteAccess(state); !check.OK {
		t.Fatalf("write access: %+v", check)
	}
	if check := checkWriteAccess(filepath.Join(state, "missing")); check.OK || !strings.HasPrefix(check.Hint, "icacls ") {
		t.Fatalf("missing write access: %+v", check)
	}
	const runID domain.ID = "run-alice"
	lock, holder, err := acquireAttachInput(state, runID)
	if err != nil || lock == nil || holder != "" {
		t.Fatalf("first lock: %v, %q, %v", lock, holder, err)
	}
	next, holder, err := acquireAttachInput(state, runID)
	lock.Close()
	if err != nil || next != nil || holder == "" {
		t.Fatalf("second lock: %v, %q, %v", next, holder, err)
	}
	next, _, err = acquireAttachInput(state, runID)
	if err != nil || next == nil {
		t.Fatalf("reattach: %v, %v", next, err)
	}
	next.Close()
}

func TestWindowsNodeServiceDefinition(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "espace été & amis")
	spec, err := buildServiceSpec(nodeServiceConfig{}, filepath.Join(dir, "teuet.exe"), dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	const sid = "S-1-5-21-123-456-789-1000"
	raw := renderWindowsTask(spec, sid, filepath.Join(dir, "task.vbs"), `C:\Windows\System32\wscript.exe`)
	if header, _, _ := strings.Cut(raw, "\n"); header != `<?xml version="1.0"?>` {
		t.Errorf("task XML passed as a COM string must leave its encoding unspecified, got %q", header)
	}
	dec := xml.NewDecoder(strings.NewReader(raw))
	for {
		if _, err := dec.Token(); err != nil {
			if err != io.EOF {
				t.Fatal(err)
			}
			break
		}
	}
	for _, want := range []string{
		"<LogonTrigger>", "<UserId>" + sid + "</UserId>", "InteractiveToken", "LeastPrivilege",
		"<AllowHardTerminate>false", "<ExecutionTimeLimit>PT0S", "<DisallowStartIfOnBatteries>false",
		"<StopIfGoingOnBatteries>false", "<RestartOnFailure>", "espace été &amp; amis",
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("task lacks %q", want)
		}
	}
}

func TestWindowsNodeServiceStopDrains(t *testing.T) {
	stopFile := filepath.Join(t.TempDir(), "worker.stop")
	t.Setenv(serviceStopEnv, stopFile)
	claims, runs, closeDrain, err := nodeDrainContexts(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer closeDrain()
	if err := os.WriteFile(stopFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	<-claims.Done()
	if runs.Err() != nil {
		t.Fatalf("service stop canceled a run: %v", runs.Err())
	}
}

func TestWindowsScheduledTaskLifecycle(t *testing.T) {
	if os.Getenv("TEUET_CI_WINDOWS_TASK") != "1" {
		t.Skip("changes Task Scheduler only on the Windows CI machine")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(t.TempDir(), "espace été")
	spec, err := buildServiceSpec(nodeServiceConfig{}, exe, os.Getenv("PATH"), home)
	if err != nil {
		t.Fatal(err)
	}
	spec.Args = []string{exe, "-test.run=^TestWindowsTaskWorkerHelper$"}
	var out bytes.Buffer
	run := func(action string) string {
		t.Helper()
		out.Reset()
		if err := runPlatformService(nodeServiceConfig{Action: action}, spec, &out); err != nil {
			t.Fatalf("task %s: %v (%s)", action, err, &out)
		}
		return out.String()
	}
	t.Cleanup(func() { run("uninstall") })
	if got := run("status"); !strings.Contains(got, ": not installed") {
		t.Fatalf("initial status: %s", got)
	}
	run("install")
	waitForTaskMarker(t, spec.LogPath+".stop.started")
	if got := run("status"); !strings.Contains(got, ": running") {
		t.Fatalf("started status: %s", got)
	}
	run("uninstall")
	if _, err := os.Stat(spec.LogPath + ".stop.finished"); err != nil {
		t.Fatalf("uninstall did not drain the scheduled worker: %v", err)
	}
	if got := run("status"); !strings.Contains(got, ": not installed") {
		t.Fatalf("uninstalled status: %s", got)
	}
}

func waitForTaskMarker(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(testcmd.WaitTimeout)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("scheduled worker did not create %s", path)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func TestWindowsTaskWorkerHelper(t *testing.T) {
	path := os.Getenv(serviceStopEnv)
	if path == "" {
		return
	}
	claim, runs, stop, err := nodeDrainContexts(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if err := os.WriteFile(path+".started", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	<-claim.Done()
	if err := runs.Err(); err != nil {
		t.Fatalf("service canceled active work: %v", err)
	}
	if err := os.WriteFile(path+".finished", nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestWindowsNodeRunsAndRemoteRetire(t *testing.T) {
	home := filepath.Join(t.TempDir(), "espace été")
	token := filepath.Join(home, "human.token")
	if err := writePrivateLine(token, "fixture-token"); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(api.AuthMeResponse{
			Auth: domain.AuthenticatedPrincipal{Principal: testActor},
		})
	})
	mux.HandleFunc("POST /api/v1/nodes/retire", func(w http.ResponseWriter, r *http.Request) {
		var req kernel.RetireNodeRequest
		if r.Header.Get("Authorization") != "Bearer fixture-token" ||
			json.NewDecoder(r.Body).Decode(&req) != nil || req.NodeID != "node-alice" {
			http.Error(w, "unexpected retirement request", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"--text", "node", "runs"}, "no active runs"},
		{[]string{"--text", "--server", server.URL, "--token-file", token, "node", "retire", "node-alice"}, "retired"},
	} {
		var out, stderr bytes.Buffer
		code := Run(t.Context(), append([]string{"--home", home}, test.args...), nil, &out, &stderr)
		if code != 0 || !strings.Contains(out.String(), test.want) {
			t.Fatalf("%v: status %d, stdout %q, stderr %q", test.args, code, out.String(), stderr.String())
		}
	}
}
