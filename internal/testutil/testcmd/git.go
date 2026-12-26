package testcmd

import "os"

// IsolateGitConfig excludes machine Git settings from tests. An explicit
// GIT_CONFIG_GLOBAL lets the hooksPath CI job supply its own fixture.
func IsolateGitConfig() {
	if os.Getenv("GIT_CONFIG_GLOBAL") == "" {
		if err := os.Setenv("GIT_CONFIG_GLOBAL", os.DevNull); err != nil {
			panic(err)
		}
	}
	if err := os.Setenv("GIT_CONFIG_NOSYSTEM", "1"); err != nil {
		panic(err)
	}
}
