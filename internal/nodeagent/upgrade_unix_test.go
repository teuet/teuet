//go:build !windows

package nodeagent

import (
	"os"
	"testing"
)

func previousUpgradeBinary(bin string) string { return bin + ".prev" }

func seedPreviousUpgrade(t *testing.T, bin string) {
	t.Helper()
	if err := os.WriteFile(previousUpgradeBinary(bin), []byte("previous"), 0o755); err != nil {
		t.Fatal(err)
	}
}
