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

// IsolatedCodexHome creates a private, project-only CODEX_HOME directory carrying a copy of
// realHome's auth.json, so isolate_user_config excludes the node owner's AGENTS.md,
// config.toml, prompts, and skills without losing credentials ("don't cripple the worker";
// dossier id-CL3YPEOZX3ADR7KV5NA67HHPIN). realHome missing an auth.json (not yet
// authenticated) is not an error: the private home is simply unauthenticated too. The
// returned cleanup removes the private directory; call it once the command using it exits.
func IsolatedCodexHome(realHome string) (home string, cleanup func(), err error) {
	dir, err := os.MkdirTemp("", "teuet-codex-isolated-*")
	if err != nil {
		return "", func() {}, err
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	if realHome != "" {
		if err := copyFile(filepath.Join(realHome, "auth.json"), filepath.Join(dir, "auth.json")); err != nil && !os.IsNotExist(err) {
			cleanup()
			return "", func() {}, err
		}
	}
	return dir, cleanup, nil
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
