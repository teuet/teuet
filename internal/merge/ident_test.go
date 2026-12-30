package merge

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func unsetGitEnvForTest(t *testing.T, keys ...string) {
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

func TestConfiguredGitIdentFromEnvironmentAndConfig(t *testing.T) {
	emptyHome := t.TempDir()
	t.Setenv("HOME", emptyHome)
	unsetGitEnvForTest(t,
		"XDG_CONFIG_HOME", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM",
		"GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS",
		"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL", "EMAIL",
	)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	repo := t.TempDir()
	if _, err := RunGit(t.Context(), repo, "init"); err != nil {
		t.Fatal(err)
	}

	if _, err := ConfiguredGitIdent(t.Context(), repo, "GIT_AUTHOR_IDENT"); err == nil {
		t.Fatalf("expected error with empty home and no Git identity")
	}

	t.Run("environment variables", func(t *testing.T) {
		t.Setenv("GIT_AUTHOR_NAME", "Alice Example")
		t.Setenv("GIT_AUTHOR_EMAIL", "alice@example.invalid")
		t.Setenv("GIT_COMMITTER_NAME", "Bob Example")
		t.Setenv("GIT_COMMITTER_EMAIL", "bob@example.invalid")

		author, err := ConfiguredGitIdent(t.Context(), repo, "GIT_AUTHOR_IDENT")
		if err != nil {
			t.Fatalf("ConfiguredGitIdent(GIT_AUTHOR_IDENT) from env: %v", err)
		}
		if !strings.HasPrefix(strings.TrimSpace(author), "Alice Example <alice@example.invalid>") {
			t.Fatalf("author ident = %q", author)
		}
		committer, err := ConfiguredGitIdent(t.Context(), repo, "GIT_COMMITTER_IDENT")
		if err != nil {
			t.Fatalf("ConfiguredGitIdent(GIT_COMMITTER_IDENT) from env: %v", err)
		}
		if !strings.HasPrefix(strings.TrimSpace(committer), "Bob Example <bob@example.invalid>") {
			t.Fatalf("committer ident = %q", committer)
		}
	})

	t.Run("alternate global config file", func(t *testing.T) {
		cfg := filepath.Join(t.TempDir(), "custom.gitconfig")
		if err := os.WriteFile(cfg, []byte("[user]\n\tname = Alice File\n\temail = alice-file@example.invalid\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GIT_CONFIG_GLOBAL", cfg)

		author, err := ConfiguredGitIdent(t.Context(), repo, "GIT_AUTHOR_IDENT")
		if err != nil {
			t.Fatalf("ConfiguredGitIdent from GIT_CONFIG_GLOBAL: %v", err)
		}
		if !strings.HasPrefix(strings.TrimSpace(author), "Alice File <alice-file@example.invalid>") {
			t.Fatalf("author ident = %q", author)
		}
	})
}
