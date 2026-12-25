package runtimecli

import (
	"io"
	"os"
	"path/filepath"
	"strings"
)

// IsolateUserConfigEnv carries `isolate_user_config in node.json` (SPEC §9.3, §12.2; dossier
// id-CL3YPEOZX3ADR7KV5NA67HHPIN) to an adapter as a Start/Resume request env entry: the
// plugin protocol has no bespoke StartRequest field for it, and Env already exists for
// exactly this purpose. "1" means isolate; any other value (including absent) means not.
const IsolateUserConfigEnv = "TEUET_ISOLATE_USER_CONFIG"

// IsolateUserConfig reports whether req's env asks this adapter to run with project-only
// settings.
func IsolateUserConfig(env map[string]string) bool {
	return env[IsolateUserConfigEnv] == "1"
}

// SetEnv overrides key in a "KEY=VALUE" env slice (as returned by plugin.MergeEnv), or
// appends it when absent.
func SetEnv(env []string, key, value string) []string {
	prefix := key + "="
	for i, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			env[i] = prefix + value
			return env
		}
	}
	return append(env, prefix+value)
}

// CodexHome resolves the CODEX_HOME codex would use for this request's env: the request's
// own CODEX_HOME, else the adapter process's, else ~/.codex.
func CodexHome(env map[string]string) string {
	if v := strings.TrimSpace(env["CODEX_HOME"]); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("CODEX_HOME")); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".codex")
}

// IsolatedCodexHome creates a private, project-only CODEX_HOME directory in tempDir (the system's
// own when empty) carrying a copy of realHome's auth.json, so isolate_user_config excludes the node owner's AGENTS.md,
// config.toml, prompts, and skills without losing credentials ("don't cripple the worker";
// dossier id-CL3YPEOZX3ADR7KV5NA67HHPIN). realHome missing an auth.json (not yet
// authenticated) is not an error: the private home is simply unauthenticated too. Its
// sessions directory outlives it under realHome, so a later call can resume sessionID. The
// returned cleanup removes the private directory; call it once the command using it exits.
func IsolatedCodexHome(tempDir, realHome, sessionID string) (home string, cleanup func(), err error) {
	dir, err := os.MkdirTemp(tempDir, "teuet-codex-isolated-*")
	if err != nil {
		return "", func() {}, err
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	if realHome == "" {
		return dir, cleanup, nil
	}
	if err := copyFile(filepath.Join(realHome, "auth.json"), filepath.Join(dir, "auth.json")); err != nil && !os.IsNotExist(err) {
		cleanup()
		return "", func() {}, err
	}
	sessions, err := codexSessions(realHome, sessionID)
	if err == nil {
		err = os.Symlink(sessions, filepath.Join(dir, "sessions"))
	}
	if err != nil {
		cleanup()
		return "", func() {}, err
	}
	return dir, func() {
		_ = os.RemoveAll(dir)
		_ = os.Remove(sessions) // succeeds only when codex saved no session
	}, nil
}

// codexSessions returns the directory under realHome that holds sessionID, or a new one. Each
// session has its own: codex indexes every session it finds into a new home, which takes half
// a minute for a few thousand, so the owner's whole sessions directory must not be linked.
func codexSessions(realHome, sessionID string) (string, error) {
	store := filepath.Join(realHome, "teuet-sessions")
	if sessionID = strings.TrimSpace(sessionID); sessionID != "" {
		if found := codexSessionFile(filepath.Join(store, "*"), sessionID); found != "" {
			return filepath.Join(found, "..", "..", "..", ".."), nil
		}
	}
	if err := os.MkdirAll(store, 0o700); err != nil {
		return "", err
	}
	return os.MkdirTemp(store, "")
}

// CodexSessionFile returns the file codex keeps for sessionID, or none.
func CodexSessionFile(env map[string]string, sessionID string) string {
	dir := "sessions"
	if IsolateUserConfig(env) {
		dir = "teuet-sessions/*"
	}
	return codexSessionFile(filepath.Join(CodexHome(env), dir), sessionID)
}

// codexSessionFile knows that codex writes <year>/<month>/<day>/rollout-<time>-<session id>.jsonl.
func codexSessionFile(sessions, sessionID string) string {
	found, _ := filepath.Glob(filepath.Join(sessions, "*", "*", "*", "rollout-*"+sessionID+"*"))
	if sessionID == "" || len(found) == 0 {
		return ""
	}
	return found[0]
}

// IsolatedAgyDir creates a private user directory for agy in tempDir (the system's own when
// empty) in place of ~/.gemini of userHome. It holds copies of the sign-in and of the settings
// that name the provider and the project, and links to the saved sessions with their index
// (agy reads every session again without it) and to the time of the last update check. The
// owner's instructions, skills, extensions and MCP servers are not in it. The returned cleanup
// removes the directory; call it once the command using it exits.
func IsolatedAgyDir(tempDir, userHome string) (dir string, cleanup func(), err error) {
	dir, err = os.MkdirTemp(tempDir, "teuet-agy-isolated-*")
	if err != nil {
		return "", func() {}, err
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	if err := fillAgyDir(filepath.Join(dir, "antigravity-cli"), filepath.Join(userHome, ".gemini", "antigravity-cli")); err != nil {
		cleanup()
		return "", func() {}, err
	}
	return dir, cleanup, nil
}

func fillAgyDir(private, owner string) error {
	if err := os.Mkdir(private, 0o700); err != nil {
		return err
	}
	for _, name := range []string{"antigravity-oauth-token", "settings.json"} {
		// Without the token file agy uses the system's keyring.
		if err := copyFile(filepath.Join(owner, name), filepath.Join(private, name)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	sessions := []string{"conversations", "brain", "media_cas"}
	for _, name := range sessions {
		if err := os.MkdirAll(filepath.Join(owner, name), 0o700); err != nil {
			return err
		}
	}
	for _, name := range append(sessions, "conversation_summaries.db", "last_check.timestamp") {
		if err := os.Symlink(filepath.Join(owner, name), filepath.Join(private, name)); err != nil {
			return err
		}
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}
