package cli

import (
	"os"
)

func setTestUmask() {}

func setTestHome(home string) error {
	if err := os.Setenv("HOME", home); err != nil {
		return err
	}
	return os.Setenv("USERPROFILE", home)
}
