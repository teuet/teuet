package cli

import (
	"bytes"
	"strings"
	"testing"
)

// TestVersionCommandPrintsStampedVersion covers the release requirement that
// `teuet version` prints the version stamped at build time via
// `-ldflags -X .../internal/cli.Version=...` (see Makefile), and falls back
// to "dev" when the binary was built without that flag.
func TestVersionCommandPrintsStampedVersion(t *testing.T) {
	t.Run("stamped", func(t *testing.T) {
		old := Version
		Version = "v1.2.3"
		defer func() { Version = old }()

		var stdout, stderr bytes.Buffer
		if status := runCLI(t.Context(), []string{"version"}, &stdout, &stderr, nil, watchDeps{}, nil); status != 0 {
			t.Fatalf("status = %d, stderr = %s", status, stderr.String())
		}
		if got := strings.TrimSpace(stdout.String()); got != "v1.2.3" {
			t.Fatalf("stdout = %q, want %q", got, "v1.2.3")
		}
	})

	t.Run("unstamped falls back to dev", func(t *testing.T) {
		old := Version
		Version = "dev"
		defer func() { Version = old }()

		var stdout, stderr bytes.Buffer
		if status := runCLI(t.Context(), []string{"version"}, &stdout, &stderr, nil, watchDeps{}, nil); status != 0 {
			t.Fatalf("status = %d, stderr = %s", status, stderr.String())
		}
		if got := strings.TrimSpace(stdout.String()); got != "dev" {
			t.Fatalf("stdout = %q, want %q", got, "dev")
		}
	})
}
