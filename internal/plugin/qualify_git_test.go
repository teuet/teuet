package plugin

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type plainCommitRuntime struct {
	failCommit bool
}

func (r plainCommitRuntime) Handshake() Handshake {
	return Handshake{Kind: KindRuntime, ContractVersion: ContractVersion}
}

func (r plainCommitRuntime) Probe(context.Context, ProbeRequest) (ProbeResponse, error) {
	return ProbeResponse{OK: true}, nil
}

func (r plainCommitRuntime) Start(ctx context.Context, req StartRequest, emit func(Event) error) error {
	if err := emit(Event{SessionID: "sess-plain-commit"}); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(req.CWD, QualifyWorkspaceFile), []byte(QualifyWorkspaceContent), 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(req.CWD, QualifyCompoundFile), []byte(QualifyCompoundContent), 0o600); err != nil {
		return err
	}
	if !r.failCommit {
		env := MergeEnv(nil, req.Env)
		for _, args := range [][]string{
			{"add", "--", QualifyWorkspaceFile, QualifyCompoundFile},
			{"commit", "-m", QualifyCommitMessage},
		} {
			cmd := exec.CommandContext(ctx, "git", args...)
			cmd.Dir = req.CWD
			cmd.Env = env
			if _, err := cmd.CombinedOutput(); err != nil {
				// Simulate a runtime that finishes its turn without surfacing tool stderr.
				break
			}
		}
	}
	return emit(Event{Exit: &ExitEvent{Code: 0}})
}

func (r plainCommitRuntime) Resume(context.Context, StartRequest, func(Event) error) error {
	return nil
}

func (r plainCommitRuntime) Cancel(context.Context, string) error { return nil }
func (r plainCommitRuntime) Pgid() (int, bool)                    { return 0, false }
func (r plainCommitRuntime) Close() error                         { return nil }

func TestQualifyRuntimeEmptyHomeAndCommitFailureDetail(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("empty-home Linux qualification test")
	}

	emptyHome := t.TempDir()
	env := map[string]string{
		"HOME":                emptyHome,
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_CONFIG_GLOBAL":   os.DevNull,
	}

	t.Run("trial repo commits in an empty home without global git identity", func(t *testing.T) {
		h := NewHost()
		res, err := h.QualifyRuntime(t.Context(), plainCommitRuntime{}, ProbeRequest{Env: env})
		if err != nil || !res.Passed || !res.GitCommit {
			t.Fatalf("QualifyRuntime in empty home = %+v, %v", res, err)
		}
	})

	t.Run("failing trial commit reports the last line from git", func(t *testing.T) {
		hooksDir := t.TempDir()
		hookPath := filepath.Join(hooksDir, "pre-commit")
		hookBody := "#!/bin/sh\necho 'hook line one' >&2\necho 'custom-hook-final-line' >&2\nexit 1\n"
		if err := os.WriteFile(hookPath, []byte(hookBody), 0o700); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(t.TempDir(), "gitconfig")
		if err := os.WriteFile(cfgPath, []byte("[core]\n\thooksPath = "+hooksDir+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		failEnv := map[string]string{
			"HOME":                emptyHome,
			"GIT_CONFIG_NOSYSTEM": "1",
			"GIT_CONFIG_GLOBAL":   cfgPath,
		}
		h := NewHost()
		res, err := h.QualifyRuntime(t.Context(), plainCommitRuntime{}, ProbeRequest{Env: failEnv})
		if !errors.Is(err, ErrProbeFailed) || res.Passed || res.GitCommit {
			t.Fatalf("want git commit failure, got %+v, %v", res, err)
		}
		if !strings.Contains(res.FailureReason, "git commit failed: custom-hook-final-line") {
			t.Fatalf("FailureReason = %q, want last git line %q", res.FailureReason, "git commit failed: custom-hook-final-line")
		}
		if strings.Contains(res.FailureReason, "hook line one") {
			t.Fatalf("FailureReason = %q, want only the last line of git output", res.FailureReason)
		}
	})
}
