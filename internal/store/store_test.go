package store

import (
	"errors"
	"strings"
	"testing"
)

func TestStaleRevisionNamesCurrentRevisionAndRemedy(t *testing.T) {
	err := StaleRevision("d-1", 7)
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("not a conflict: %v", err)
	}
	for _, want := range []string{"stale", "rev 7", "teuet dossier show d-1"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("%q missing %q", err, want)
		}
	}
}
