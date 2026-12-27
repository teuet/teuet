package merge

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestClassifyPushErrorOlderAndNewerGit(t *testing.T) {
	dummy := errors.New("exit status 1")
	cases := []struct {
		name    string
		stdout  string
		stderr  string
		wantIs  error
		wantSub string
	}{
		{
			name:   "older git fetch first porcelain",
			stdout: "To /tmp/bare.git\n!\trefs/teuet-tmp/abc:refs/heads/main\t[rejected] (fetch first)\nDone\n",
			stderr: "error: failed to push some refs to '/tmp/bare.git'\n",
			wantIs: ErrStaleBase,
		},
		{
			name:   "newer git non-fast-forward stderr",
			stdout: "To /tmp/bare.git\n!\trefs/teuet-tmp/abc:refs/heads/main\t[rejected] (non-fast-forward)\nDone\n",
			stderr: "hint: Updates were rejected because the tip of your current branch is behind\n",
			wantIs: ErrStaleBase,
		},
		{
			name:    "remote pre-receive hook declined",
			stdout:  "To /tmp/bare.git\n!\trefs/teuet-tmp/abc:refs/heads/main\t[remote rejected] (pre-receive hook declined)\nDone\n",
			stderr:  "remote: protected branch: signed commits required\nerror: failed to push some refs to '/tmp/bare.git'\n",
			wantIs:  ErrRemoteRefused,
			wantSub: "protected branch: signed commits required",
		},
		{
			name:    "permission denied 403",
			stdout:  "",
			stderr:  "remote: Permission to alice/project.git denied to bob.\nfatal: unable to access 'https://example.invalid/alice/project.git/': The requested URL returned error: 403\n",
			wantIs:  ErrRemoteRefused,
			wantSub: "Permission to alice/project.git denied to bob.",
		},
		{
			name:   "cannot lock ref when fetch failed is outcome unknown",
			stdout: "To /tmp/bare.git\n!\t0123456789abcdef0123456789abcdef01234567:refs/heads/main\t[remote rejected] (cannot lock ref 'refs/heads/main': is at aaa but expected bbb)\nDone\n",
			stderr: "error: failed to push some refs to '/tmp/bare.git'\n",
			wantIs: ErrOutcomeUnknown,
		},
		{
			name:   "unreachable remote is outcome unknown",
			stdout: "",
			stderr: "fatal: '/tmp/missing.git' does not appear to be a git repository\nfatal: Could not read from remote repository.\n",
			wantIs: ErrOutcomeUnknown,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := classifyPushError(tc.stdout, tc.stderr, dummy, false)
			if !errors.Is(err, tc.wantIs) {
				t.Fatalf("classifyPushError() = %v, want errors.Is(%v)", err, tc.wantIs)
			}
			if tc.wantSub != "" && !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("classifyPushError() = %q, want substring %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestFetchSharedBranchUsesUserInsteadOfAndRespectsDivergedLocalMain(t *testing.T) {
	dir := t.TempDir()
	bare := filepath.Join(dir, "remote.git")
	checkout := filepath.Join(dir, "alice")
	runTestGit(t, dir, "init", "--bare", "-b", "main", bare)
	runTestGit(t, dir, "clone", bare, checkout)
	runTestGit(t, checkout, "checkout", "-B", "main")
	writeFile(t, filepath.Join(checkout, "a.txt"), "base\n")
	runTestGit(t, checkout, "add", "a.txt")
	runTestGit(t, checkout, "-c", "user.name=alice", "-c", "user.email=alice@example.invalid", "commit", "-m", "base")
	runTestGit(t, checkout, "push", "-u", "origin", "main")
	baseOID := strings.TrimSpace(runTestGit(t, checkout, "rev-parse", "HEAD"))

	// Advance remote via a second clone.
	other := filepath.Join(dir, "bob")
	runTestGit(t, dir, "clone", bare, other)
	writeFile(t, filepath.Join(other, "b.txt"), "from bob\n")
	runTestGit(t, other, "add", "b.txt")
	runTestGit(t, other, "-c", "user.name=bob", "-c", "user.email=bob@example.invalid", "commit", "-m", "bob change")
	runTestGit(t, other, "push", "origin", "main")
	remoteOID := strings.TrimSpace(runTestGit(t, other, "rev-parse", "HEAD"))

	// Make a diverged local commit on alice's local main.
	writeFile(t, filepath.Join(checkout, "local.txt"), "alice local\n")
	runTestGit(t, checkout, "add", "local.txt")
	runTestGit(t, checkout, "-c", "user.name=alice", "-c", "user.email=alice@example.invalid", "commit", "-m", "alice local")
	localOID := strings.TrimSpace(runTestGit(t, checkout, "rev-parse", "HEAD"))

	// Configure url.<bare>.insteadOf in a global Git config to verify user Git config applies.
	globalCfg := filepath.Join(dir, "gitconfig")
	runTestGit(t, dir, "config", "--file", globalCfg, "url."+filepath.ToSlash(bare)+".insteadOf", "https://example.invalid/alice/project.git")
	t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	head, err := sharedBranchHead(t.Context(), checkout, SharedTarget{URL: "https://example.invalid/alice/project.git", Branch: "main"})
	if err != nil || head != remoteOID {
		t.Fatalf("shared head = %s, error %v, want %s", head, err, remoteOID)
	}
	if _, err := resolveRef(t.Context(), checkout, "refs/teuet-remote/main"); err == nil {
		t.Fatal("reading the shared head created a tracking ref")
	}

	gotOID, _, err := FetchSharedBranch(t.Context(), checkout, "https://example.invalid/alice/project.git", "main", "refs/heads/main")
	if err != nil {
		t.Fatalf("FetchSharedBranch() error = %v", err)
	}
	if gotOID != remoteOID {
		t.Fatalf("fetched OID = %s, want remote %s (base=%s)", gotOID, remoteOID, baseOID)
	}
	// Local main had commits of its own so it must be left alone.
	if after := strings.TrimSpace(runTestGit(t, checkout, "rev-parse", "refs/heads/main")); after != localOID {
		t.Fatalf("diverged local main changed to %s, want %s", after, localOID)
	}
	contains, known, _, err := SharedBranchContains(t.Context(), checkout, "https://example.invalid/alice/project.git", "main", "refs/heads/main", remoteOID)
	if err != nil || !known || !contains {
		t.Fatalf("SharedBranchContains(remoteOID) = (%v, %v, %v), want (true, true, nil)", contains, known, err)
	}
	contains, known, _, err = SharedBranchContains(t.Context(), checkout, "https://example.invalid/alice/project.git", "main", "refs/heads/main", localOID)
	if err != nil || !known || contains {
		t.Fatalf("SharedBranchContains(localOID) = (%v, %v, %v), want (false, true, nil)", contains, known, err)
	}
}

func TestPushInsteadOfDivergenceStopsAsEnvironmentError(t *testing.T) {
	dir := t.TempDir()
	bare1 := filepath.Join(dir, "remote1.git")
	bare2 := filepath.Join(dir, "remote2.git")
	checkout := filepath.Join(dir, "alice")
	runTestGit(t, dir, "init", "--bare", bare1)
	runTestGit(t, dir, "init", "--bare", bare2)
	runTestGit(t, dir, "clone", bare1, checkout)
	runTestGit(t, checkout, "checkout", "-B", "main")
	writeFile(t, filepath.Join(checkout, "a.txt"), "base\n")
	runTestGit(t, checkout, "add", "a.txt")
	runTestGit(t, checkout, "-c", "user.name=alice", "-c", "user.email=alice@example.invalid", "commit", "-m", "base")
	runTestGit(t, checkout, "push", "-u", "origin", "main")
	baseOID := strings.TrimSpace(runTestGit(t, checkout, "rev-parse", "HEAD"))
	runTestGit(t, checkout, "push", bare2, baseOID+":refs/heads/main")

	writeFile(t, filepath.Join(checkout, "b.txt"), "change\n")
	runTestGit(t, checkout, "add", "b.txt")
	runTestGit(t, checkout, "-c", "user.name=alice", "-c", "user.email=alice@example.invalid", "commit", "-m", "change")
	newOID := strings.TrimSpace(runTestGit(t, checkout, "rev-parse", "HEAD"))

	globalCfg := filepath.Join(dir, "gitconfig")
	runTestGit(t, dir, "config", "--file", globalCfg, "url."+filepath.ToSlash(bare2)+".pushInsteadOf", bare1)
	t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	if _, _, err := FetchSharedBranch(t.Context(), checkout, bare1, "main", "refs/heads/main"); !errors.Is(err, ErrEnvironment) || !strings.Contains(err.Error(), "pushInsteadOf") {
		t.Fatalf("FetchSharedBranch() err = %v, want ErrEnvironment mentioning pushInsteadOf", err)
	}
	if err := PushSharedBranch(t.Context(), checkout, bare1, "main", baseOID, newOID, "refs/heads/main"); !errors.Is(err, ErrEnvironment) || !strings.Contains(err.Error(), "pushInsteadOf") {
		t.Fatalf("PushSharedBranch() err = %v, want ErrEnvironment mentioning pushInsteadOf", err)
	}
	if tip := strings.TrimSpace(runTestGit(t, bare1, "rev-parse", "refs/heads/main")); tip != baseOID {
		t.Fatalf("bare1 moved despite pushInsteadOf: %s != %s", tip, baseOID)
	}
	if tip := strings.TrimSpace(runTestGit(t, bare2, "rev-parse", "refs/heads/main")); tip != baseOID {
		t.Fatalf("bare2 moved despite pushInsteadOf: %s != %s", tip, baseOID)
	}

	// Empty prefix in pushInsteadOf matches every URL, as in Git.
	writeFile(t, globalCfg, "[url \"prefix-\"]\n\tpushInsteadOf =\n")
	if _, _, err := FetchSharedBranch(t.Context(), checkout, bare1, "main", "refs/heads/main"); !errors.Is(err, ErrEnvironment) || !strings.Contains(err.Error(), "pushInsteadOf") {
		t.Fatalf("FetchSharedBranch(empty pushInsteadOf) err = %v, want ErrEnvironment mentioning pushInsteadOf", err)
	}
	if err := PushSharedBranch(t.Context(), checkout, bare1, "main", baseOID, newOID, "refs/heads/main"); !errors.Is(err, ErrEnvironment) || !strings.Contains(err.Error(), "pushInsteadOf") {
		t.Fatalf("PushSharedBranch(empty pushInsteadOf) err = %v, want ErrEnvironment mentioning pushInsteadOf", err)
	}
	if tip := strings.TrimSpace(runTestGit(t, bare1, "rev-parse", "refs/heads/main")); tip != baseOID {
		t.Fatalf("bare1 moved despite empty pushInsteadOf: %s != %s", tip, baseOID)
	}
}

func TestRemoteGitSSHBatchModeAndNoPrompt(t *testing.T) {
	dir := t.TempDir()
	checkout := filepath.Join(dir, "alice")
	runTestGit(t, dir, "init", checkout)
	emptyCfg := filepath.Join(dir, "empty-gitconfig")
	writeFile(t, emptyCfg, "")
	t.Setenv("GIT_CONFIG_GLOBAL", emptyCfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	// Default: closed stdin, no terminal prompt, no askpass, BatchMode=yes.
	t.Setenv("GIT_SSH_COMMAND", "")
	t.Setenv("GIT_SSH", "")
	t.Setenv("GIT_ASKPASS", "/bin/echo")
	t.Setenv("SSH_ASKPASS", "/bin/echo")
	t.Setenv("SSH_ASKPASS_REQUIRE", "force")
	askpassCfg := filepath.Join(dir, "askpass-gitconfig")
	writeFile(t, askpassCfg, "[core]\n\taskPass = /bin/echo\n")
	t.Setenv("GIT_CONFIG_GLOBAL", askpassCfg)
	cmd := remoteGitCommand(t.Context(), checkout, "fetch")
	if cmd.Stdin != nil {
		t.Fatalf("cmd.Stdin = %v, want nil (closed)", cmd.Stdin)
	}
	envMap := map[string]string{}
	for _, entry := range cmd.Env {
		k, v, _ := strings.Cut(entry, "=")
		envMap[k] = v
	}
	if envMap["GIT_TERMINAL_PROMPT"] != "0" || envMap["GCM_INTERACTIVE"] != "never" {
		t.Fatalf("non-interactive env = (%q, %q), want (0, never)", envMap["GIT_TERMINAL_PROMPT"], envMap["GCM_INTERACTIVE"])
	}
	for _, forbidden := range []string{"GIT_ASKPASS", "SSH_ASKPASS", "SSH_ASKPASS_REQUIRE"} {
		if _, ok := envMap[forbidden]; ok {
			t.Fatalf("remoteGitCommand env unexpectedly includes %s", forbidden)
		}
	}
	if envMap["GIT_SSH_COMMAND"] != "ssh -o BatchMode=yes -o ControlMaster=no" {
		t.Fatalf("default GIT_SSH_COMMAND = %q, want %q", envMap["GIT_SSH_COMMAND"], "ssh -o BatchMode=yes -o ControlMaster=no")
	}
	out, err := RunGitOutput(t.Context(), func() *exec.Cmd {
		return remoteGitCommand(t.Context(), checkout, "config", "--get", "core.askPass")
	})
	if err != nil {
		t.Fatalf("remoteGitCommand(config --get core.askPass) err = %v", err)
	}
	if strings.TrimSpace(string(out)) != "" {
		t.Fatalf("effective core.askPass = %q, want empty", string(out))
	}
	t.Setenv("GIT_CONFIG_GLOBAL", emptyCfg)

	// Custom GIT_SSH_COMMAND: BatchMode=yes is placed directly after the SSH program, before user options.
	argsFile := filepath.Join(dir, "ssh-args")
	fakeSSH := filepath.Join(dir, "fake ssh")
	writeFile(t, fakeSSH, "#!/bin/sh\necho \"$@\" > "+hookQuote(filepath.ToSlash(argsFile))+"\nexit 1\n")
	if err := os.Chmod(fakeSSH, 0o755); err != nil {
		t.Fatal(err)
	}
	sshProgram := hookQuote(filepath.ToSlash(fakeSSH))
	t.Setenv("GIT_SSH_COMMAND", sshProgram+" -o BatchMode=no -i /tmp/alice-key")
	_, _, err = FetchSharedBranch(t.Context(), checkout, "ssh://example.invalid/alice/project.git", "main", "refs/heads/main")
	if !errors.Is(err, ErrEnvironment) {
		t.Fatalf("FetchSharedBranch(ssh) err = %v, want ErrEnvironment", err)
	}
	rawArgs, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(rawArgs)); !strings.HasPrefix(got, "-o BatchMode=yes -o ControlMaster=no -o BatchMode=no -i /tmp/alice-key ") {
		t.Fatalf("fake-ssh args = %q, want prefix '-o BatchMode=yes -o ControlMaster=no -o BatchMode=no -i /tmp/alice-key '", got)
	}

	// User core.sshCommand in gitconfig: BatchMode=yes comes before user options when GIT_SSH_COMMAND is unset.
	t.Setenv("GIT_SSH_COMMAND", "")
	if err := os.Remove(argsFile); err != nil {
		t.Fatal(err)
	}
	sshCfg := filepath.Join(dir, "ssh-gitconfig")
	runTestGit(t, dir, "config", "--file", sshCfg, "core.sshCommand", sshProgram+" -o BatchMode=no -p 2222")
	t.Setenv("GIT_CONFIG_GLOBAL", sshCfg)
	_, _, err = FetchSharedBranch(t.Context(), checkout, "ssh://example.invalid/alice/project.git", "main", "refs/heads/main")
	if !errors.Is(err, ErrEnvironment) {
		t.Fatalf("FetchSharedBranch(core.sshCommand) err = %v, want ErrEnvironment", err)
	}
	rawArgs, err = os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(rawArgs)); !strings.HasPrefix(got, "-o BatchMode=yes -o ControlMaster=no -o BatchMode=no -p 2222 ") {
		t.Fatalf("fake-ssh args from core.sshCommand = %q, want prefix '-o BatchMode=yes -o ControlMaster=no -o BatchMode=no -p 2222 '", got)
	}

	// Quoted program path and leading env assignment.
	for _, tc := range []struct {
		in, want string
	}{
		{"ssh", "ssh -o BatchMode=yes -o ControlMaster=no"},
		{"'/tmp/my ssh' -o BatchMode=no", "'/tmp/my ssh' -o BatchMode=yes -o ControlMaster=no -o BatchMode=no"},
		{`"/tmp/my ssh" -p 2222`, `"/tmp/my ssh" -o BatchMode=yes -o ControlMaster=no -p 2222`},
		{`/tmp/my\ ssh -p 2222`, `/tmp/my\ ssh -o BatchMode=yes -o ControlMaster=no -p 2222`},
		{"SSH_AUTH_SOCK=/tmp/sock ssh -p 2222", "SSH_AUTH_SOCK=/tmp/sock ssh -o BatchMode=yes -o ControlMaster=no -p 2222"},
	} {
		if got := insertSSHBatchMode(tc.in); got != tc.want {
			t.Fatalf("insertSSHBatchMode(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := RunGitCombined(t.Context(), func() *exec.Cmd {
		return exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	})
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
