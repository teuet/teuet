package integration

import (
	"fmt"
	"testing"
)

func serverTestPlatform() bool {
	fmt.Println("Skipping integration suite: the teuet server does not run on Windows.")
	return false
}

func waitWriterLock(t *testing.T, _ string) {
	t.Helper()
	t.Skip("The teuet server does not run on Windows.")
}
