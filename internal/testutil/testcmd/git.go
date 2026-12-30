package testcmd

import (
	"os"
	"strconv"
	"testing"
)

var disabledMaintenanceConfig = [][2]string{
	{"maintenance.auto", "false"},
	{"gc.auto", "0"},
}

// GitMaintenanceConfigCommands returns commands to disable automatic
// maintenance in repository-local config for runners that discard the test environment.
func GitMaintenanceConfigCommands() [][]string {
	var commands [][]string
	for _, kv := range disabledMaintenanceConfig {
		commands = append(commands, []string{"config", "--local", kv[0], kv[1]})
	}
	return commands
}

// IsolateGitConfig excludes machine Git settings from tests and disables
// background maintenance. An explicit GIT_CONFIG_GLOBAL lets the hooksPath CI
// job supply its own fixture.
func IsolateGitConfig() {
	if os.Getenv("GIT_CONFIG_GLOBAL") == "" {
		if err := os.Setenv("GIT_CONFIG_GLOBAL", os.DevNull); err != nil {
			panic(err)
		}
	}
	if err := os.Setenv("GIT_CONFIG_NOSYSTEM", "1"); err != nil {
		panic(err)
	}
	count := 0
	if raw := os.Getenv("GIT_CONFIG_COUNT"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			count = n
		}
	}
	for i, kv := range disabledMaintenanceConfig {
		idx := strconv.Itoa(count + i)
		if err := os.Setenv("GIT_CONFIG_KEY_"+idx, kv[0]); err != nil {
			panic(err)
		}
		if err := os.Setenv("GIT_CONFIG_VALUE_"+idx, kv[1]); err != nil {
			panic(err)
		}
	}
	if err := os.Setenv("GIT_CONFIG_COUNT", strconv.Itoa(count+len(disabledMaintenanceConfig))); err != nil {
		panic(err)
	}
}

// GitConfigEnv returns the GIT_CONFIG_* environment entries for tests that
// clear ambient GIT_* variables before invoking git.
func GitConfigEnv() []string {
	env := []string{
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_CONFIG_COUNT=" + strconv.Itoa(len(disabledMaintenanceConfig)),
	}
	for i, kv := range disabledMaintenanceConfig {
		idx := strconv.Itoa(i)
		env = append(env, "GIT_CONFIG_KEY_"+idx+"="+kv[0], "GIT_CONFIG_VALUE_"+idx+"="+kv[1])
	}
	return env
}

// EmptyGitHome isolates Git identity tests from the user's configuration and environment.
func EmptyGitHome(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, key := range []string{
		"XDG_CONFIG_HOME", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM",
		"GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS",
		"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL", "EMAIL",
	} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
}
