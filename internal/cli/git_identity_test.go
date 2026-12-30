package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
)

func doctorRuntimesJSON(t *testing.T, runtimes []nodeagent.RuntimeSpec) string {
	t.Helper()
	raw, err := json.Marshal(struct {
		Runtimes []nodeagent.RuntimeSpec `json:"runtimes"`
	}{Runtimes: runtimes})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func unsetCLIEnvForTest(t *testing.T, keys ...string) {
	t.Helper()
	for _, key := range keys {
		prev, had := os.LookupEnv(key)
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if had {
				_ = os.Setenv(key, prev)
			} else {
				_ = os.Unsetenv(key)
			}
		})
	}
}

func setEmptyGitHome(t *testing.T) string {
	t.Helper()
	emptyHome := t.TempDir()
	t.Setenv("HOME", emptyHome)
	unsetCLIEnvForTest(t,
		"XDG_CONFIG_HOME", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM",
		"GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS",
		"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL", "EMAIL",
	)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	return emptyHome
}

func TestGitIdentityReportedBeforeRuntimeTrial(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("empty-home Linux test")
	}

	const wantNameCmd = `git config --global user.name "..."`
	const wantEmailCmd = `git config --global user.email "..."`

	t.Run("join stops before runtime trial in an empty home", func(t *testing.T) {
		setEmptyGitHome(t)
		home := t.TempDir()
		tokenFile := filepath.Join(t.TempDir(), "invite.token")
		if err := os.WriteFile(tokenFile, []byte("invite-secret\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		discoverCalled := false
		discover := func(context.Context, plugin.Host, []nodeagent.RuntimeSpec) ([]nodeagent.DiscoveredRuntime, error) {
			discoverCalled = true
			return nil, nil
		}
		cfg := joinConfig{
			profile:   remoteProfile{Server: "https://example.invalid", MemberID: "alice"},
			tokenFile: tokenFile,
			runtimes: []nodeagent.RuntimeSpec{
				{Name: "agy", Command: "teuet-runtime-agy"},
				{Name: "claude", Command: "teuet-runtime-claude"},
			},
			request: kernel.JoinRequest{
				MemberID: "alice",
				Timezone: "UTC",
				Node:     &kernel.RegisterNodeRequest{Owner: "alice", AcceptFrom: []domain.ID{"alice"}},
			},
		}
		var stdout, stderr bytes.Buffer
		err := runJoin(t.Context(), home, cfg, &stdout, &stderr, false, nil, discover)
		if err == nil {
			t.Fatalf("expected runJoin to fail when Git identity is unset")
		}
		if discoverCalled {
			t.Fatalf("runtime trial started before reporting missing Git identity")
		}
		msg := err.Error()
		if !strings.Contains(msg, wantNameCmd) || !strings.Contains(msg, wantEmailCmd) {
			t.Fatalf("error = %q, want both %q and %q", msg, wantNameCmd, wantEmailCmd)
		}
		if strings.Count(msg, wantNameCmd) != 1 || strings.Contains(msg, "\n") {
			t.Fatalf("expected one single-sentence check for all runtimes, got %q", msg)
		}
	})

	t.Run("first join uses the current checkout identity", func(t *testing.T) {
		setEmptyGitHome(t)
		repo := t.TempDir()
		runGit(t, repo, "init")
		runGit(t, repo, "config", "user.name", "Alice")
		runGit(t, repo, "config", "user.email", "alice@example.invalid")
		cfg, err := parseJoinArgs([]string{"https://example.invalid", "--member", "alice",
			"--token-file", joinTokenFile(t, "invite-fixture"), "--runtime", "agy=teuet-runtime-agy"}, runtime.GOOS)
		if err != nil {
			t.Fatal(err)
		}
		t.Chdir(repo)
		trial := errors.New("reached runtime discovery")
		discover := func(context.Context, plugin.Host, []nodeagent.RuntimeSpec) ([]nodeagent.DiscoveredRuntime, error) {
			return nil, trial
		}
		var stdout, stderr bytes.Buffer
		if err := runJoin(t.Context(), t.TempDir(), cfg, &stdout, &stderr, false, nil, discover); !errors.Is(err, trial) {
			t.Fatalf("join with checkout identity: %v", err)
		}
	})

	t.Run("node doctor reports missing Git identity once and skips runtime trial", func(t *testing.T) {
		setEmptyGitHome(t)
		runtimes := []nodeagent.RuntimeSpec{
			{Name: "agy", Command: testExecutable(t), Args: []string{"agy"}, PoolID: "pool-agy", Models: []string{"gemini-4-hydrogen"}},
			{Name: "claude", Command: testExecutable(t), Args: []string{"claude"}, PoolID: "pool-claude", Models: []string{"claude-sonnet"}},
		}
		home, cfg := nodeConfigFixture(t, doctorRuntimesJSON(t, runtimes))
		host := &configHost{}
		checks, err := runNodeDoctor(t.Context(), home, nodeDoctorConfig{nodeRunConfig: cfg}, configNodeDeps(host, &configNodeClient{}))
		if err != nil {
			t.Fatalf("runNodeDoctor: %v", err)
		}
		if len(host.started) > 0 {
			t.Fatalf("runtime qualification ran %d times before reporting missing Git identity", len(host.started))
		}
		for _, spec := range runtimes {
			check := findDoctorCheck(t, checks, "runtime "+spec.Name)
			if check.OK || !strings.Contains(check.Detail, "qualification skipped") {
				t.Errorf("want skipped qualification for %s, got %+v", spec.Name, check)
			}
		}
		var matches []doctorCheck
		for _, c := range checks {
			if c.Name == "git identity" {
				matches = append(matches, c)
			}
		}
		if len(matches) != 1 || matches[0].OK {
			t.Fatalf("want one failed git identity check, got %+v", matches)
		}
		if !strings.Contains(matches[0].Hint, wantNameCmd) || !strings.Contains(matches[0].Hint, wantEmailCmd) {
			t.Fatalf("hint = %q, want both %q and %q", matches[0].Hint, wantNameCmd, wantEmailCmd)
		}
	})

	t.Run("nothing is said when identity comes from environment", func(t *testing.T) {
		setEmptyGitHome(t)
		t.Setenv("GIT_AUTHOR_NAME", "Alice")
		t.Setenv("GIT_AUTHOR_EMAIL", "alice@example.invalid")
		t.Setenv("GIT_COMMITTER_NAME", "Alice")
		t.Setenv("GIT_COMMITTER_EMAIL", "alice@example.invalid")

		runtimes := []nodeagent.RuntimeSpec{
			{Name: "agy", Command: testExecutable(t), Args: []string{"agy"}, PoolID: "pool-agy", Models: []string{"gemini-4-hydrogen"}},
		}
		home, cfg := nodeConfigFixture(t, doctorRuntimesJSON(t, runtimes))
		host := &configHost{}
		checks, err := runNodeDoctor(t.Context(), home, nodeDoctorConfig{nodeRunConfig: cfg}, configNodeDeps(host, &configNodeClient{}))
		if err != nil {
			t.Fatalf("runNodeDoctor: %v", err)
		}
		for _, c := range checks {
			if c.Name == "git identity" || strings.Contains(c.Hint, "user.name") {
				t.Fatalf("unexpected git identity check when set via env: %+v", c)
			}
		}
		if len(host.started) != 1 {
			t.Fatalf("expected runtime qualification to run once, got %d", len(host.started))
		}
	})

	t.Run("nothing is said when identity comes from another Git config file", func(t *testing.T) {
		setEmptyGitHome(t)
		cfgFile := filepath.Join(t.TempDir(), "other.gitconfig")
		if err := os.WriteFile(cfgFile, []byte("[user]\n\tname = Alice\n\temail = alice@example.invalid\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GIT_CONFIG_GLOBAL", cfgFile)

		runtimes := []nodeagent.RuntimeSpec{
			{Name: "agy", Command: testExecutable(t), Args: []string{"agy"}, PoolID: "pool-agy", Models: []string{"gemini-4-hydrogen"}},
		}
		home, cfg := nodeConfigFixture(t, doctorRuntimesJSON(t, runtimes))
		host := &configHost{}
		checks, err := runNodeDoctor(t.Context(), home, nodeDoctorConfig{nodeRunConfig: cfg}, configNodeDeps(host, &configNodeClient{}))
		if err != nil {
			t.Fatalf("runNodeDoctor: %v", err)
		}
		for _, c := range checks {
			if c.Name == "git identity" || strings.Contains(c.Hint, "user.name") {
				t.Fatalf("unexpected git identity check when set via GIT_CONFIG_GLOBAL: %+v", c)
			}
		}
		if len(host.started) != 1 {
			t.Fatalf("expected runtime qualification to run once, got %d", len(host.started))
		}
	})

	t.Run("teuet never writes user.name or user.email to the user's own repository", func(t *testing.T) {
		setEmptyGitHome(t)
		repo := t.TempDir()
		runGit(t, repo, "init")
		before, err := os.ReadFile(filepath.Join(repo, ".git", "config"))
		if err != nil {
			t.Fatal(err)
		}
		runtimes := []nodeagent.RuntimeSpec{
			{Name: "agy", Command: testExecutable(t), Args: []string{"agy"}, PoolID: "pool-agy", Models: []string{"gemini-4-hydrogen"}},
		}
		home, cfg := nodeConfigFixture(t, doctorRuntimesJSON(t, runtimes))
		host := &configHost{}
		cfg.RepoRoots = map[domain.ID]string{"repo-1": repo}
		_, err = runNodeDoctor(t.Context(), home, nodeDoctorConfig{nodeRunConfig: cfg}, configNodeDeps(host, &configNodeClient{}))
		if err != nil {
			t.Fatalf("runNodeDoctor: %v", err)
		}
		after, err := os.ReadFile(filepath.Join(repo, ".git", "config"))
		if err != nil {
			t.Fatal(err)
		}
		if string(before) != string(after) {
			t.Fatalf("repo .git/config was modified:\nbefore:\n%s\nafter:\n%s", before, after)
		}
	})
}

func TestMainProvidesGitIdentityWithGlobalConfig(t *testing.T) {
	if os.Getenv("TEUET_TEST_MAIN_IDENTITY_HELPER") == "1" {
		if check, failed := checkGitIdentity(t.Context(), nil); failed {
			t.Fatalf("unexpected missing git identity: %+v", check)
		}
		out, err := exec.CommandContext(t.Context(), "git", "config", "--get", "core.hooksPath").Output()
		if err != nil {
			t.Fatalf("git config --get core.hooksPath: %v", err)
		}
		if got := strings.TrimSpace(string(out)); got != ".husky" {
			t.Fatalf("core.hooksPath = %q, want %q", got, ".husky")
		}
		return
	}

	setEmptyGitHome(t)
	globalCfg := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(globalCfg, []byte("[core]\n\thooksPath = .husky\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)
	t.Setenv("TEUET_TEST_MAIN_IDENTITY_HELPER", "1")
	cmd := exec.CommandContext(t.Context(), testExecutable(t), "-test.run=^TestMainProvidesGitIdentityWithGlobalConfig$")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("test binary with global core.hooksPath failed: %v\n%s", err, out)
	}
}
