package cli

import (
	"os"
	"testing"
)

func setTestUmask() {}

func setTestHome(home string) error {
	if err := os.Setenv("HOME", home); err != nil {
		return err
	}
	return os.Setenv("USERPROFILE", home)
}

func requirePOSIXUpgradeCandidate(t *testing.T) {
	t.Helper()
	t.Skip("the candidate fixture is a POSIX shell executable")
}
