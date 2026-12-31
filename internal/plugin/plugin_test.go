package plugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

func TestRuntimeErrorRedactsCredentialLikeOutput(t *testing.T) {
	const fixture = "sk-fixtureOnly0123456789abcdef"
	result := ClassifyRuntimeError(1, "request failed: "+fixture, time.Unix(0, 0))
	if result == nil || strings.Contains(result.Message, fixture) || !strings.Contains(result.Message, "[REDACTED]") {
		t.Fatal("runtime diagnostics did not redact the credential-shaped fixture")
	}
}

func TestValidateHandshake(t *testing.T) {
	tests := []struct {
		name         string
		hs           Handshake
		expectedKind Kind
		wantErr      error
	}{
		{
			name:         "valid runtime 1.0",
			hs:           Handshake{Kind: KindRuntime, ContractVersion: "1.0", Capabilities: []string{"fake"}},
			expectedKind: KindRuntime,
		},
		{
			name:         "valid notifier 1.0",
			hs:           Handshake{Kind: KindNotifier, ContractVersion: "1.0"},
			expectedKind: KindNotifier,
		},
		{
			name:         "valid wildcard expected kind",
			hs:           Handshake{Kind: KindVerifier, ContractVersion: "1.0"},
			expectedKind: "",
		},
		{
			name:         "wrong kind",
			hs:           Handshake{Kind: KindObserver, ContractVersion: "1.0"},
			expectedKind: KindRuntime,
			wantErr:      ErrBadHandshake,
		},
		{
			name:         "unknown kind",
			hs:           Handshake{Kind: Kind("bogus"), ContractVersion: "1.0"},
			expectedKind: KindRuntime,
			wantErr:      ErrBadHandshake,
		},
		{
			name:         "unsupported major 2.0",
			hs:           Handshake{Kind: KindRuntime, ContractVersion: "2.0"},
			expectedKind: KindRuntime,
			wantErr:      ErrUnsupportedVersion,
		},
		{
			name:         "unsupported major 0.9",
			hs:           Handshake{Kind: KindRuntime, ContractVersion: "0.9"},
			expectedKind: KindRuntime,
			wantErr:      ErrUnsupportedVersion,
		},
		{
			name:         "empty version",
			hs:           Handshake{Kind: KindRuntime, ContractVersion: ""},
			expectedKind: KindRuntime,
			wantErr:      ErrUnsupportedVersion,
		},
		{
			name:         "malformed version v1.0",
			hs:           Handshake{Kind: KindRuntime, ContractVersion: "v1.0"},
			expectedKind: KindRuntime,
			wantErr:      ErrUnsupportedVersion,
		},
		{
			name:         "malformed single segment",
			hs:           Handshake{Kind: KindRuntime, ContractVersion: "1"},
			expectedKind: KindRuntime,
			wantErr:      ErrUnsupportedVersion,
		},
		{
			name:         "malformed trailing dot",
			hs:           Handshake{Kind: KindRuntime, ContractVersion: "1."},
			expectedKind: KindRuntime,
			wantErr:      ErrUnsupportedVersion,
		},
		{
			name:         "malformed negative version",
			hs:           Handshake{Kind: KindRuntime, ContractVersion: "-1.0"},
			expectedKind: KindRuntime,
			wantErr:      ErrUnsupportedVersion,
		},
		{
			name:         "empty capability entry",
			hs:           Handshake{Kind: KindRuntime, ContractVersion: "1.0", Capabilities: []string{"ok", "  "}},
			expectedKind: KindRuntime,
			wantErr:      ErrBadHandshake,
		},
		{
			name: "valid default models",
			hs: Handshake{
				Kind: KindRuntime, ContractVersion: "1.0",
				DefaultModels: []DefaultModel{
					{Model: "m-low", Effort: "low", Tier: domain.TierLow, Cost: new(2.5)},
					{Model: "m-mid", Effort: "medium", Tier: domain.TierMid},
					{Model: "m-strong", Effort: "high", Tier: domain.TierStrong, Cost: new(90.0)},
				},
			},
			expectedKind: KindRuntime,
		},
		{
			name: "default model empty name",
			hs: Handshake{
				Kind: KindRuntime, ContractVersion: "1.0",
				DefaultModels: []DefaultModel{{Model: " ", Tier: domain.TierMid}},
			},
			expectedKind: KindRuntime,
			wantErr:      ErrBadHandshake,
		},
		{
			name: "default model invalid tier",
			hs: Handshake{
				Kind: KindRuntime, ContractVersion: "1.0",
				DefaultModels: []DefaultModel{{Model: "m-high", Tier: domain.TierHigh}},
			},
			expectedKind: KindRuntime,
			wantErr:      ErrBadHandshake,
		},
		{
			name: "default model duplicate tier",
			hs: Handshake{
				Kind: KindRuntime, ContractVersion: "1.0",
				DefaultModels: []DefaultModel{
					{Model: "m-a", Tier: domain.TierMid},
					{Model: "m-b", Tier: domain.TierMid},
				},
			},
			expectedKind: KindRuntime,
			wantErr:      ErrBadHandshake,
		},
		{
			name: "default model negative cost",
			hs: Handshake{
				Kind: KindRuntime, ContractVersion: "1.0",
				DefaultModels: []DefaultModel{{Model: "m-mid", Tier: domain.TierMid, Cost: new(-1.0)}},
			},
			expectedKind: KindRuntime,
			wantErr:      ErrBadHandshake,
		},
		{
			name: "cache write read ratio positive",
			hs: Handshake{
				Kind: KindRuntime, ContractVersion: "1.0",
				CacheWriteReadRatio:   new(12.5),
				CacheWriteReadRatio1h: new(20.0),
			},
			expectedKind: KindRuntime,
		},
		{
			name: "cache write read ratio non-positive",
			hs: Handshake{
				Kind: KindRuntime, ContractVersion: "1.0",
				CacheWriteReadRatio: new(0.0),
			},
			expectedKind: KindRuntime,
			wantErr:      ErrBadHandshake,
		},
		{
			name: "cache write read ratio 1h non-positive",
			hs: Handshake{
				Kind: KindRuntime, ContractVersion: "1.0",
				CacheWriteReadRatio1h: new(-1.0),
			},
			expectedKind: KindRuntime,
			wantErr:      ErrBadHandshake,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateHandshake(tc.hs, tc.expectedKind)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("ValidateHandshake() unexpected error: %v", err)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ValidateHandshake() error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestClassifyRuntimeErrorAndParseRetryAt(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name      string
		exitCode  int
		text      string
		wantNil   bool
		wantClass ErrorClass
		wantRetry *time.Time
	}{
		{
			name:     "clean exit",
			exitCode: 0,
			text:     "all done",
			wantNil:  true,
		},
		{
			name:      "quota usage limit with RFC3339",
			exitCode:  1,
			text:      "usage limit reached, try again at 2026-12-10T15:30:00Z",
			wantClass: ErrorQuota,
			wantRetry: ptrTime(time.Date(2026, 12, 10, 15, 30, 0, 0, time.UTC)),
		},
		{
			name:      "quota usage limit human timestamp",
			exitCode:  1,
			text:      "You hit your usage limit. Please try again at Dec 10, 2026 3:30 PM UTC.",
			wantClass: ErrorQuota,
			wantRetry: ptrTime(time.Date(2026, 12, 10, 15, 30, 0, 0, time.UTC)),
		},
		{
			name:      "quota time of day later today",
			exitCode:  4,
			text:      "usage limit reached; try again at 15:45 UTC",
			wantClass: ErrorQuota,
			wantRetry: ptrTime(time.Date(2026, 12, 10, 15, 45, 0, 0, time.UTC)),
		},
		{
			name:      "quota time of day already passed rolls to tomorrow",
			exitCode:  4,
			text:      "usage limit reached; try again at 11:00 UTC",
			wantClass: ErrorQuota,
			wantRetry: ptrTime(time.Date(2026, 12, 11, 11, 0, 0, 0, time.UTC)),
		},
		{
			name:      "http 429 retry-after seconds",
			exitCode:  1,
			text:      "HTTP 429 Too Many Requests; Retry-After: 120",
			wantClass: ErrorQuota,
			wantRetry: ptrTime(now.Add(120 * time.Second)),
		},
		{
			name:      "quota relative duration",
			exitCode:  1,
			text:      "rate limit exceeded, try again in 1h30m",
			wantClass: ErrorQuota,
			wantRetry: ptrTime(now.Add(90 * time.Minute)),
		},
		{
			name:      "http 402 payment required",
			exitCode:  1,
			text:      "HTTP 402 Payment Required",
			wantClass: ErrorQuota,
		},
		{
			name:      "exit code 4 with empty message",
			exitCode:  4,
			text:      "",
			wantClass: ErrorQuota,
		},
		{
			name:      "auth failure on exit 0",
			exitCode:  0,
			text:      "User is not authenticated. Please log in.",
			wantClass: ErrorAuth,
		},
		{
			name:      "auth failure 401",
			exitCode:  1,
			text:      "status 401 Unauthorized: invalid_api_key",
			wantClass: ErrorAuth,
		},
		{
			name:      "environment read-only git index.lock",
			exitCode:  128,
			text:      "fatal: Unable to create '/tmp/repo/.git/index.lock': Read-only file system",
			wantClass: ErrorEnvironment,
		},
		{
			name:      "environment exit 127",
			exitCode:  127,
			text:      "command not found",
			wantClass: ErrorEnvironment,
		},
		{
			name:      "ordinary failure containing line number 429 is not quota",
			exitCode:  1,
			text:      "main.go:429: undefined: foo",
			wantClass: ErrorFailure,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ClassifyRuntimeError(tc.exitCode, tc.text, now)
			if tc.wantNil {
				if got != nil {
					t.Fatalf("ClassifyRuntimeError() = %+v, want nil", got)
				}
				return
			}
			if got == nil {
				t.Fatalf("ClassifyRuntimeError() = nil, want class %q", tc.wantClass)
			}
			if got.Class != tc.wantClass {
				t.Fatalf("Class = %q, want %q (msg=%q)", got.Class, tc.wantClass, got.Message)
			}
			if tc.wantRetry == nil {
				if got.RetryAt != nil {
					t.Fatalf("RetryAt = %v, want nil", *got.RetryAt)
				}
			} else {
				if got.RetryAt == nil || !got.RetryAt.Equal(*tc.wantRetry) {
					t.Fatalf("RetryAt = %v, want %v", got.RetryAt, *tc.wantRetry)
				}
			}
		})
	}
}

func ptrTime(t time.Time) *time.Time { return &t }

type stubHandler struct {
	probeFn  func(context.Context, ProbeRequest) (ProbeResponse, error)
	startFn  func(context.Context, StartRequest, func(Event) error) error
	resumeFn func(context.Context, StartRequest, func(Event) error) error
}

func (s stubHandler) Probe(ctx context.Context, req ProbeRequest) (ProbeResponse, error) {
	return s.probeFn(ctx, req)
}
func (s stubHandler) Start(ctx context.Context, req StartRequest, emit func(Event) error) error {
	return s.startFn(ctx, req, emit)
}
func (s stubHandler) Resume(ctx context.Context, req StartRequest, emit func(Event) error) error {
	return s.resumeFn(ctx, req, emit)
}

func TestServeRuntimeStdioFramingAndResumeGuard(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	largePrompt := strings.Repeat("x", 128*1024) // > 64 KiB bufio.Scanner default
	var gotPromptLen int
	var resumeCalled bool

	handler := stubHandler{
		probeFn: func(_ context.Context, req ProbeRequest) (ProbeResponse, error) {
			units := 7
			return ProbeResponse{OK: true, RemainingUnits: &units}, nil
		},
		startFn: func(_ context.Context, req StartRequest, emit func(Event) error) error {
			gotPromptLen = len(req.Prompt)
			if err := emit(Event{SessionID: "sess-1"}); err != nil {
				return err
			}
			return emit(Event{Exit: &ExitEvent{Code: 0}})
		},
		resumeFn: func(_ context.Context, req StartRequest, emit func(Event) error) error {
			resumeCalled = true
			if err := emit(Event{SessionID: req.SessionID}); err != nil {
				return err
			}
			return emit(Event{Exit: &ExitEvent{Code: 0}})
		},
	}

	hs := Handshake{Kind: KindRuntime, ContractVersion: ContractVersion, Capabilities: []string{"test"}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- ServeRuntime(ctx, inR, outW, hs, handler)
		_ = outW.Close()
	}()

	reader := newTestLineReader(outR)

	// 1. Handshake line.
	var gotHS Handshake
	mustDecodeLine(t, reader, &gotHS)
	if err := ValidateHandshake(gotHS, KindRuntime); err != nil {
		t.Fatalf("invalid emitted handshake: %v", err)
	}

	// 2. Probe.
	mustWriteLine(t, inW, wireRequest{ID: "1", Op: "probe", Probe: &ProbeRequest{}})
	var probeResp wireResponse
	mustDecodeLine(t, reader, &probeResp)
	if probeResp.Type != "probe_result" || probeResp.Probe == nil || !probeResp.Probe.OK || *probeResp.Probe.RemainingUnits != 7 {
		t.Fatalf("unexpected probe response: %+v", probeResp)
	}

	// 3. Large prompt Start (> 64 KiB).
	mustWriteLine(t, inW, wireRequest{ID: "2", Op: "start", Start: &StartRequest{RunID: "r1", Prompt: largePrompt}})
	var ev1, ev2, doneResp wireResponse
	mustDecodeLine(t, reader, &ev1)
	mustDecodeLine(t, reader, &ev2)
	mustDecodeLine(t, reader, &doneResp)
	if ev1.Event == nil || ev1.Event.SessionID != "sess-1" {
		t.Fatalf("expected session event, got %+v", ev1)
	}
	if ev2.Event == nil || ev2.Event.Exit == nil || ev2.Event.Exit.Code != 0 {
		t.Fatalf("expected exit 0 event, got %+v", ev2)
	}
	if doneResp.Type != "done" || doneResp.Error != "" {
		t.Fatalf("expected clean done, got %+v", doneResp)
	}
	if gotPromptLen != len(largePrompt) {
		t.Fatalf("prompt length = %d, want %d", gotPromptLen, len(largePrompt))
	}

	// 4. Resume without session_id fails closed before calling handler.
	mustWriteLine(t, inW, wireRequest{ID: "3", Op: "resume", Start: &StartRequest{RunID: "r1", SessionID: ""}})
	var badResume wireResponse
	mustDecodeLine(t, reader, &badResume)
	if badResume.Type != "done" || badResume.Error != ErrMissingSessionID.Error() {
		t.Fatalf("expected missing session id error, got %+v", badResume)
	}
	if resumeCalled {
		t.Fatalf("handler.Resume must not be called when session_id is empty")
	}

	// 5. Resume with session_id succeeds.
	mustWriteLine(t, inW, wireRequest{ID: "4", Op: "resume", Start: &StartRequest{RunID: "r1", SessionID: "sess-1"}})
	mustDecodeLine(t, reader, &ev1)
	mustDecodeLine(t, reader, &ev2)
	mustDecodeLine(t, reader, &doneResp)
	if !resumeCalled || ev1.Event == nil || ev1.Event.SessionID != "sess-1" || doneResp.Error != "" {
		t.Fatalf("resume with session_id failed: called=%v ev1=%+v done=%+v", resumeCalled, ev1, doneResp)
	}

	_ = inW.Close()
	if err := <-done; err != nil {
		t.Fatalf("ServeRuntime returned unexpected error: %v", err)
	}
}

func TestHostHandshakeRejection(t *testing.T) {
	dir := t.TempDir()
	tests := []struct {
		name    string
		script  string
		wantErr error
		wantMsg string // substring naming the offending and expected versions
	}{
		{
			name:    "unsupported major version",
			script:  `#!/bin/sh` + "\n" + `echo '{"kind":"runtime","contract_version":"2.0","capabilities":[]}'` + "\n" + `sleep 5` + "\n",
			wantErr: ErrUnsupportedVersion,
			wantMsg: `contract_version "2.0" (want "1.0")`,
		},
		{
			name:    "unsupported major version 0",
			script:  `#!/bin/sh` + "\n" + `echo '{"kind":"runtime","contract_version":"0.9","capabilities":[]}'` + "\n" + `sleep 5` + "\n",
			wantErr: ErrUnsupportedVersion,
			wantMsg: `contract_version "0.9" (want "1.0")`,
		},
		{
			name:    "wrong plugin kind",
			script:  `#!/bin/sh` + "\n" + `echo '{"kind":"notifier","contract_version":"1.0","capabilities":[]}'` + "\n" + `sleep 5` + "\n",
			wantErr: ErrBadHandshake,
		},
		{
			name: "malformed handshake with queued output",
			script: `#!/bin/sh
echo 'not-json'
i=0
while [ "$i" -lt 64 ]; do
    echo 'queued output'
    i=$((i+1))
done
sleep 30
`,
			wantErr: ErrBadHandshake,
		},
		{
			name:    "exits before handshake",
			script:  `#!/bin/sh` + "\n" + `echo "boom" >&2; exit 2` + "\n",
			wantErr: ErrBadHandshake,
		},
	}

	h := NewHost()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bin := writeExecutable(t, dir, strings.ReplaceAll(tc.name, " ", "_")+".sh", tc.script)
			ctx, cancel := context.WithTimeout(context.Background(), testcmd.WaitTimeout)
			defer cancel()
			rt, err := h.StartRuntime(ctx, bin)
			if err == nil {
				_ = rt.Close()
				t.Fatalf("StartRuntime succeeded, want %v", tc.wantErr)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("StartRuntime error = %v, want %v", err, tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantMsg) {
				t.Fatalf("StartRuntime error = %q, want it to contain %q", err, tc.wantMsg)
			}
		})
	}
}

type qualifyRuntime struct {
	Runtime
	beforeStart func(context.Context, StartRequest) (context.Context, func())
}

func (rt qualifyRuntime) Start(ctx context.Context, req StartRequest, emit func(Event) error) error {
	ctx, cleanup := rt.beforeStart(ctx, req)
	defer cleanup()
	return rt.Runtime.Start(ctx, req, emit)
}

func TestQualifyRuntimeWithFakeBinaryAndFailureModes(t *testing.T) {
	fakeBin := buildFakeAdapterBinary(t)
	tests := []struct {
		name        string
		env         map[string]string
		beforeStart func(*testing.T, context.Context, StartRequest) (context.Context, func())
		check       func(*testing.T, ProbeSuiteResult, error)
	}{
		{
			name: "passes offline in a linked worktree",
			check: func(t *testing.T, res ProbeSuiteResult, err error) {
				if err != nil || !res.Passed || !res.WorkspaceWrite || !res.CompoundCommand ||
					!res.GitCommit || !res.ReceiptDelivery || !res.SessionCaptured {
					t.Fatalf("qualification = %+v, %v", res, err)
				}
			},
		},
		{
			name: "fails without a session id",
			env:  map[string]string{"TEUET_FAKE_MODE": "no_session"},
			check: func(t *testing.T, res ProbeSuiteResult, err error) {
				if !errors.Is(err, ErrProbeFailed) || res.Passed || res.SessionCaptured {
					t.Fatalf("qualification = %+v, %v", res, err)
				}
			},
		},
		{
			name: "rejects ledger writes",
			env:  map[string]string{"TEUET_FAKE_MODE": "write_ledger"},
			check: func(t *testing.T, res ProbeSuiteResult, err error) {
				if !errors.Is(err, ErrProbeFailed) || res.Passed || !strings.Contains(res.FailureReason, "ledger") {
					t.Fatalf("qualification = %+v, %v", res, err)
				}
			},
		},
		{
			name: "fails a live probe",
			env: map[string]string{
				"TEUET_FAKE_PROBE_OK": "false", "TEUET_FAKE_PROBE_ERROR_CLASS": "auth",
				"TEUET_FAKE_PROBE_ERROR_MSG": "token expired",
			},
			check: func(t *testing.T, res ProbeSuiteResult, err error) {
				if !errors.Is(err, ErrProbeFailed) || res.Passed || !strings.Contains(res.FailureReason, "token expired") {
					t.Fatalf("qualification = %+v, %v", res, err)
				}
			},
		},
		{
			name: "cancels a stalled approval",
			env:  map[string]string{"TEUET_FAKE_MODE": "approval_prompt"},
			beforeStart: func(_ *testing.T, ctx context.Context, _ StartRequest) (context.Context, func()) {
				return context.WithTimeout(ctx, 300*time.Millisecond)
			},
			check: func(t *testing.T, res ProbeSuiteResult, err error) {
				if !errors.Is(err, ErrProbeFailed) || res.Passed || !strings.Contains(res.FailureReason, "start error: context deadline exceeded") {
					t.Fatalf("qualification = %+v, %v", res, err)
				}
			},
		},
		{
			name: "fails when the common Git directory is read-only",
			beforeStart: func(t *testing.T, ctx context.Context, req StartRequest) (context.Context, func()) {
				if runtime.GOOS == "windows" {
					t.Skip("Windows chmod lacks Unix directory write permissions")
				}
				if os.Geteuid() == 0 {
					t.Skip("chmod read-only does not block root")
				}
				if len(req.Sandbox.ExtraWritable) != 1 {
					t.Fatalf("qualification writable directories = %v", req.Sandbox.ExtraWritable)
				}
				common := req.Sandbox.ExtraWritable[0]
				dirs := []string{common, filepath.Join(common, "worktrees", filepath.Base(req.CWD))}
				restore := func() {
					for _, dir := range dirs {
						_ = os.Chmod(dir, 0o700)
					}
				}
				for _, dir := range dirs {
					if err := os.Chmod(dir, 0o555); err != nil {
						restore()
						t.Fatal(err)
					}
				}
				return ctx, restore
			},
			check: func(t *testing.T, res ProbeSuiteResult, err error) {
				if !errors.Is(err, ErrProbeFailed) || res.Passed || res.GitCommit || !res.WorkspaceWrite || !res.CompoundCommand {
					t.Fatalf("qualification = %+v, %v", res, err)
				}
			},
		},
	}
	h := NewHost()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rt, err := h.StartRuntime(t.Context(), fakeBin)
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Close()
			if tc.beforeStart != nil {
				rt = qualifyRuntime{Runtime: rt, beforeStart: func(ctx context.Context, req StartRequest) (context.Context, func()) {
					return tc.beforeStart(t, ctx, req)
				}}
			}
			ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
			defer cancel()
			res, err := h.QualifyRuntime(ctx, rt, ProbeRequest{Env: tc.env})
			tc.check(t, res, err)
		})
	}
}

func TestCommandVerifier(t *testing.T) {
	casRoot := filepath.Join(t.TempDir(), "cas")
	workDir := t.TempDir()
	verifier := NewCommandVerifier(casRoot)

	baseReq := VerifyRequest{
		RunID:          "run-1",
		LeaseEpoch:     2,
		DossierID:      "dos-1",
		IntentRev:      1,
		DeliverySHA256: domain.Hash(strings.Repeat("a", 64)),
		Worktree:       workDir,
	}

	t.Run("pass writes clean immutable CAS artifact", func(t *testing.T) {
		req := baseReq
		req.Check = domain.Check{ID: "chk-pass", Kind: domain.CheckProbe, Spec: "printf 'ok-probe' && test \"$TEUET_DOSSIER_ID\" = 'dos-1'", Required: true}
		res, err := verifier.Verify(context.Background(), req)
		if err != nil {
			t.Fatalf("Verify pass error: %v", err)
		}
		if res.Result != domain.VerificationPass {
			t.Fatalf("Result = %q, want pass", res.Result)
		}
		if len(res.Evidence) != 1 {
			t.Fatalf("len(Evidence) = %d, want 1", len(res.Evidence))
		}
		art := res.Evidence[0]
		if art.Type != domain.ArtifactAcceptanceReceipt || art.SecretScan != domain.ScanClean || art.SchemaVer != 1 {
			t.Fatalf("unexpected artifact metadata: %+v", art)
		}
		if art.CASRef != "cas:sha256:"+string(art.SHA256) {
			t.Fatalf("CASRef = %q, want cas:sha256:%s", art.CASRef, art.SHA256)
		}
		data, err := os.ReadFile(filepath.Join(casRoot, string(art.SHA256)))
		if err != nil {
			t.Fatalf("read CAS file: %v", err)
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != string(art.SHA256) {
			t.Fatalf("CAS file sha256 mismatch")
		}
		// Re-running identical probe reuses immutable CAS object cleanly.
		res2, err := verifier.Verify(context.Background(), req)
		if err != nil || res2.Evidence[0].SHA256 != art.SHA256 {
			t.Fatalf("idempotent CAS verify failed: err=%v res2=%+v", err, res2)
		}
	})

	t.Run("fail writes evidence artifact", func(t *testing.T) {
		req := baseReq
		req.Check = domain.Check{ID: "chk-fail", Kind: domain.CheckProbe, Spec: "echo 'assertion failed' >&2; exit 1", Required: true}
		res, err := verifier.Verify(context.Background(), req)
		if err != nil {
			t.Fatalf("Verify fail error: %v", err)
		}
		if res.Result != domain.VerificationFail || len(res.Evidence) != 1 {
			t.Fatalf("unexpected fail result: %+v", res)
		}
		if res.Execution == nil || res.Execution.ExitCode != 1 {
			t.Fatalf("missing failed command execution: %+v", res.Execution)
		}
		again, err := verifier.Verify(context.Background(), req)
		if err != nil || len(again.Evidence) != 1 || again.Evidence[0].SHA256 != res.Evidence[0].SHA256 {
			t.Fatalf("repeated failure wrote different evidence: err=%v result=%+v", err, again)
		}
	})

	for _, tc := range []struct {
		name     string
		spec     string
		exitCode int
	}{
		{"cannot execute", "exit 126", 126},
		{"missing binary", "nonexistent_teuet_binary_xyz_12345", 127},
		{"terminated by signal", "kill -TERM $$", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.exitCode < 0 && runtime.GOOS == "windows" {
				t.Skip("signal termination yields a negative exit code on Unix")
			}
			req := baseReq
			req.Check = domain.Check{ID: "chk-inc", Kind: domain.CheckProbe, Spec: tc.spec, Required: true}
			res, err := verifier.Verify(t.Context(), req)
			if err != nil || res.Result != domain.VerificationInconclusive || len(res.Evidence) != 1 {
				t.Fatalf("verify result %+v, error %v", res, err)
			}
			receipt := readFlatCommandReceipt(t, casRoot, res.Evidence[0].SHA256)
			if receipt.ExitCode != tc.exitCode || receipt.FailureClass != domain.FailureEnvironment {
				t.Fatalf("unexpected receipt %+v, want exit %d and environment failure", receipt, tc.exitCode)
			}
		})
	}

	t.Run("secret in probe output is redacted before CAS storage", func(t *testing.T) {
		secret := "sk-fakeSecretToken1234567890abcd"
		req := baseReq
		req.Check = domain.Check{ID: "chk-secret", Kind: domain.CheckProbe, Spec: fmt.Sprintf("echo 'leaked=%s'", secret), Required: true}
		res, err := verifier.Verify(context.Background(), req)
		if err != nil {
			t.Fatalf("Verify secret error: %v", err)
		}
		art := res.Evidence[0]
		if art.SecretScan != domain.ScanRedacted {
			t.Fatalf("SecretScan = %q, want redacted", art.SecretScan)
		}
		data, err := os.ReadFile(filepath.Join(casRoot, string(art.SHA256)))
		if err != nil {
			t.Fatalf("read CAS file: %v", err)
		}
		if bytes.Contains(data, []byte(secret)) {
			t.Fatalf("raw secret leaked into CAS artifact")
		}
		if !bytes.Contains(data, []byte("[REDACTED]")) {
			t.Fatalf("expected [REDACTED] marker in CAS artifact")
		}
	})

	t.Run("cancel kills probe subprocess", func(t *testing.T) {
		watchdog, stop := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
		defer stop()
		ctx, cancel := context.WithCancel(watchdog)
		defer cancel()
		req := baseReq
		req.Check = domain.Check{ID: "chk-hang", Kind: domain.CheckProbe, Spec: "echo ready; exec sleep 60", Required: true}
		req.OnOutput = cancel
		_, err := verifier.Verify(ctx, req)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Verify error after child readiness = %v, want Canceled", err)
		}
	})

	t.Run("rejects non-probe check kind", func(t *testing.T) {
		req := baseReq
		req.Check = domain.Check{ID: "chk-human", Kind: domain.CheckHuman, Spec: "true"}
		if _, err := verifier.Verify(context.Background(), req); err == nil {
			t.Fatalf("expected error for non-probe check kind")
		}
	})
}

func TestCommandNotifier(t *testing.T) {
	dir := t.TempDir()

	t.Run("unconfigured returns unavailable reason", func(t *testing.T) {
		n := NewCommandNotifier("")
		res, err := n.Notify(context.Background(), NotifyRequest{Tier: domain.InboxP0, Text: "alert"})
		if err != nil {
			t.Fatalf("Notify error: %v", err)
		}
		if res.Accepted || res.Reason != "notifier_unconfigured" {
			t.Fatalf("got %+v, want accepted=false reason=notifier_unconfigured", res)
		}
	})

	t.Run("handshake protocol accepted", func(t *testing.T) {
		captured := filepath.Join(dir, "notify_in.json")
		script := fmt.Sprintf(`#!/bin/sh
cat > %q
echo '{"kind":"notifier","contract_version":"1.0","capabilities":["local"]}'
echo '{"accepted":true}'
`, captured)
		bin := writeExecutable(t, dir, "notify_ok.sh", script)
		n := NewCommandNotifier(bin)
		res, err := n.Notify(context.Background(), NotifyRequest{Tier: domain.InboxP0, Text: "pool circuit opened"})
		if err != nil {
			t.Fatalf("Notify error: %v", err)
		}
		if !res.Accepted {
			t.Fatalf("expected Accepted=true, got %+v", res)
		}
		raw, err := os.ReadFile(captured)
		if err != nil {
			t.Fatalf("read captured stdin: %v", err)
		}
		var gotReq NotifyRequest
		if err := json.Unmarshal(bytes.TrimSpace(raw), &gotReq); err != nil {
			t.Fatalf("unmarshal stdin request: %v", err)
		}
		if gotReq.Tier != domain.InboxP0 || gotReq.Text != "pool circuit opened" {
			t.Fatalf("unexpected stdin payload: %+v", gotReq)
		}
	})

	t.Run("handshake rejects wrong kind and unsupported major version", func(t *testing.T) {
		badKind := writeExecutable(t, dir, "notify_bad_kind.sh", "#!/bin/sh\necho '{\"kind\":\"runtime\",\"contract_version\":\"1.0\"}'\n")
		if _, err := NewCommandNotifier(badKind).Notify(context.Background(), NotifyRequest{Tier: domain.InboxP0, Text: "x"}); !errors.Is(err, ErrBadHandshake) {
			t.Fatalf("bad kind error = %v, want ErrBadHandshake", err)
		}
		badVer := writeExecutable(t, dir, "notify_bad_ver.sh", "#!/bin/sh\necho '{\"kind\":\"notifier\",\"contract_version\":\"2.0\"}'\n")
		if _, err := NewCommandNotifier(badVer).Notify(context.Background(), NotifyRequest{Tier: domain.InboxP0, Text: "x"}); !errors.Is(err, ErrUnsupportedVersion) {
			t.Fatalf("bad version error = %v, want ErrUnsupportedVersion", err)
		}
	})

	t.Run("simple command exit 0 and non-zero", func(t *testing.T) {
		okBin := writeExecutable(t, dir, "simple_ok.sh", "#!/bin/sh\ncat >/dev/null\nexit 0\n")
		res, err := NewCommandNotifier(okBin).Notify(context.Background(), NotifyRequest{Tier: domain.InboxP1, Text: "digest"})
		if err != nil || !res.Accepted {
			t.Fatalf("simple ok got (%+v, %v), want accepted", res, err)
		}
		failBin := writeExecutable(t, dir, "simple_fail.sh", "#!/bin/sh\necho 'channel down' >&2\nexit 1\n")
		res, err = NewCommandNotifier(failBin).Notify(context.Background(), NotifyRequest{Tier: domain.InboxP0, Text: "alarm"})
		if err != nil || res.Accepted || !strings.Contains(res.Reason, "channel down") {
			t.Fatalf("simple fail got (%+v, %v), want rejected with reason", res, err)
		}
	})
}

var (
	fakeBinOnce sync.Once
	fakeBinDir  string
	fakeBinPath string
	fakeBinErr  error
)

func TestMain(m *testing.M) {
	testcmd.IsolateGitConfig()
	code := m.Run()
	if fakeBinDir != "" {
		_ = os.RemoveAll(fakeBinDir)
	}
	if fakePubDir != "" {
		_ = os.RemoveAll(fakePubDir)
	}
	os.Exit(code)
}

func buildFakeAdapterBinary(t *testing.T) string {
	t.Helper()
	fakeBinOnce.Do(func() {
		dir, err := os.MkdirTemp("", "teuet-fake-bin-*")
		if err != nil {
			fakeBinErr = err
			return
		}
		fakeBinDir = dir
		fakeBinPath, fakeBinErr = testcmd.Build(dir, "fake-adapter", "../../plugins/runtime/fake")
	})
	if fakeBinErr != nil {
		t.Fatalf("%v", fakeBinErr)
	}
	return fakeBinPath
}

func writeExecutable(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o700); err != nil {
		t.Fatalf("write executable %s: %v", p, err)
	}
	return p
}

func newTestLineReader(r io.Reader) *testLineReader {
	return &testLineReader{dec: json.NewDecoder(r)}
}

type testLineReader struct {
	dec *json.Decoder
}

func mustDecodeLine(t *testing.T, r *testLineReader, dst any) {
	t.Helper()
	if err := r.dec.Decode(dst); err != nil {
		t.Fatalf("decode wire line: %v", err)
	}
}

func mustWriteLine(t *testing.T, w io.Writer, v any) {
	t.Helper()
	if err := writeJSONLine(w, v); err != nil {
		t.Fatalf("write wire line: %v", err)
	}
}

func TestEventOutputValidation(t *testing.T) {
	if err := validateEvent(Event{Output: `{"findings":[]}`}); err != nil {
		t.Fatalf("output-only event rejected: %v", err)
	}
	if err := validateEvent(Event{SessionID: "s1", Output: `{"findings":[]}`}); err == nil {
		t.Fatal("event setting both session_id and output was accepted")
	}
}

// A vendor's zoneless reset time is the node's wall clock: ParseRetryAt reads it in the
// injected now's Location and picks the next occurrence after now; ordinal days
// ("Dec 20th") are accepted.
func TestParseRetryAtLocalWallClockAndOrdinals(t *testing.T) {
	sydney := time.FixedZone("AEDT", 11*3600)
	at := func(y int, m time.Month, d, h, min int) time.Time {
		return time.Date(y, m, d, h, min, 0, 0, sydney).UTC()
	}
	for _, tc := range []struct {
		name string
		now  time.Time
		text string
		want time.Time
	}{
		{"bare time later today", time.Date(2026, 12, 19, 8, 0, 0, 0, sydney),
			"You've hit your usage limit. Upgrade to Pro (...) or try again at 9:05 AM.", at(2026, 12, 19, 9, 5)},
		{"bare time passed rolls to tomorrow", time.Date(2026, 12, 19, 10, 0, 0, 0, sydney),
			"usage limit; try again at 9:05 AM.", at(2026, 12, 20, 9, 5)},
		{"bare time local date differs from UTC date", time.Date(2026, 12, 19, 23, 30, 0, 0, sydney),
			"usage limit; try again at 11:45 PM.", at(2026, 12, 19, 23, 45)},
		{"ordinal th", time.Date(2026, 12, 19, 8, 0, 0, 0, sydney),
			"You've hit your usage limit. Upgrade to Pro (https://openai.com/chatgpt/pricing) or try again at Dec 20th, 2026 9:05 AM.", at(2026, 12, 20, 9, 5)},
		{"ordinal st", time.Date(2026, 12, 19, 8, 0, 0, 0, sydney), "usage limit; try again at Jan 1st, 2027 9:05 AM.", at(2027, 1, 1, 9, 5)},
		{"ordinal nd", time.Date(2026, 12, 19, 8, 0, 0, 0, sydney), "usage limit; try again at Jan 2nd, 2027 9:05 AM.", at(2027, 1, 2, 9, 5)},
		{"ordinal rd", time.Date(2026, 12, 19, 8, 0, 0, 0, sydney), "usage limit; try again at Jan 3rd, 2027 9:05 AM.", at(2027, 1, 3, 9, 5)},
		{"explicit zone still wins", time.Date(2026, 12, 19, 8, 0, 0, 0, sydney), "usage limit; try again at 15:45 UTC", time.Date(2026, 12, 19, 15, 45, 0, 0, time.UTC)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseRetryAt(tc.text, tc.now)
			if got == nil || !got.Equal(tc.want) || got.Location() != time.UTC {
				t.Fatalf("ParseRetryAt(%q) = %v, want %v (UTC)", tc.text, got, tc.want)
			}
		})
	}
}

func TestHandshakeVersionMismatchRefused(t *testing.T) {
	rt, err := NewHost().StartRuntime(t.Context(), "sh", "-c",
		`printf '%s\n' '{"kind":"runtime","contract_version":"1.1","capabilities":[]}'`)
	if rt != nil {
		defer rt.Close()
	}
	if !errors.Is(err, ErrUnsupportedVersion) {
		t.Errorf("runtime handshake error = %v, want %v", err, ErrUnsupportedVersion)
	}

	_, _, err = parseNotifyOutput("{\"kind\":\"notifier\",\"contract_version\":\"1.1\",\"capabilities\":[]}\n{\"accepted\":true}")
	if !errors.Is(err, ErrUnsupportedVersion) {
		t.Errorf("notifier handshake error = %v, want %v", err, ErrUnsupportedVersion)
	}
}

type cancelEventHandler struct {
	started chan struct{}
	session string
	tokens  int64
}

func (h *cancelEventHandler) Probe(context.Context, ProbeRequest) (ProbeResponse, error) {
	return ProbeResponse{OK: true}, nil
}

func (h *cancelEventHandler) Start(ctx context.Context, _ StartRequest, emit func(Event) error) error {
	close(h.started)
	<-ctx.Done()
	if err := emit(Event{SessionID: h.session}); err != nil {
		return err
	}
	if err := emit(Event{Usage: &Usage{Tokens: new(h.tokens)}}); err != nil {
		return err
	}
	return ctx.Err()
}

func (h *cancelEventHandler) Resume(context.Context, StartRequest, func(Event) error) error {
	return nil
}

func TestHostRuntimeCancelDeliversPendingEvents(t *testing.T) {
	t.Run("events emitted during cancel before done", func(t *testing.T) {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		handler := &cancelEventHandler{started: make(chan struct{}), session: "sess-on-cancel", tokens: 42}
		serveDone := make(chan error, 1)
		go func() {
			defer outW.Close()
			serveDone <- ServeRuntime(t.Context(), inR, outW, Handshake{
				Kind: KindRuntime, ContractVersion: ContractVersion, Capabilities: []string{"fake"},
			}, handler)
		}()
		rt := &hostRuntime{
			stdin: inW, stdout: outR, stderr: &boundedBuffer{limit: 1024},
			lines: make(chan lineMsg, 16), closed: make(chan struct{}), cancelGrace: time.Second,
		}
		go rt.readOutput()
		if err := rt.readHandshake(t.Context()); err != nil {
			t.Fatalf("readHandshake: %v", err)
		}
		defer func() {
			_ = inW.Close()
			<-serveDone
		}()

		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			<-handler.started
			cancel()
		}()
		var gotSession string
		var gotTokens int64
		err := rt.Start(ctx, StartRequest{RunID: "r-1", Prompt: "hello"}, func(ev Event) error {
			if ev.SessionID != "" {
				gotSession = ev.SessionID
			}
			if ev.Usage != nil && ev.Usage.Tokens != nil {
				gotTokens = *ev.Usage.Tokens
			}
			return nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Start err = %v, want context.Canceled", err)
		}
		if gotSession != "sess-on-cancel" || gotTokens != 42 {
			t.Fatalf("cancel dropped events: session=%q tokens=%d, want sess-on-cancel and 42", gotSession, gotTokens)
		}
	})

	t.Run("event already buffered when cancel grace expires", func(t *testing.T) {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		defer inR.Close()
		defer inW.Close()
		defer outR.Close()
		defer outW.Close()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		rt := &hostRuntime{
			stdin: inW, stdout: outR, stderr: &boundedBuffer{limit: 1024},
			lines: make(chan lineMsg, 16), closed: make(chan struct{}), cancelGrace: 50 * time.Millisecond,
			process: &process{group: &processGroup{}, done: make(chan struct{})},
		}
		close(rt.process.done)
		line, err := json.Marshal(wireResponse{ID: "1", Type: "event", Event: &Event{SessionID: "sess-buffered"}})
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			dec := json.NewDecoder(inR)
			var req wireRequest
			if dec.Decode(&req) == nil {
				cancel()
				if dec.Decode(&req) == nil && req.Op == "cancel" {
					rt.lines <- lineMsg{line: line}
				}
			}
			_, _ = io.Copy(io.Discard, inR)
		}()

		var gotSession string
		err = rt.Start(ctx, StartRequest{RunID: "r-2", Prompt: "hello"}, func(ev Event) error {
			gotSession = ev.SessionID
			return nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Start err = %v, want context.Canceled", err)
		}
		if gotSession != "sess-buffered" {
			t.Fatalf("buffered session = %q, want sess-buffered", gotSession)
		}
	})
}
