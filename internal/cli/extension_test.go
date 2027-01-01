package cli

import (
	"slices"
	"testing"
)

func TestPortalExtensionFlags(t *testing.T) {
	entries := []string{"checks=http://127.0.0.1:8000", "reports=https://example.invalid"}
	cfg, err := parseWatchArgs("serve", []string{"--portal-extension", entries[0], "--portal-extension", entries[1]})
	if err != nil || !slices.Equal(cfg.portalExtensions, entries) {
		t.Fatalf("registrations %v, error %v", cfg.portalExtensions, err)
	}
}
