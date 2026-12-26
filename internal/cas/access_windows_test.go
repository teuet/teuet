package cas

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestWindowsLocalArtifactACLAndLongPath(t *testing.T) {
	root := filepath.Join(t.TempDir(), strings.Repeat("a", 200), strings.Repeat("b", 100))
	store, err := NewLocal(LocalConfig{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	body, digest := Envelope(domain.ArtifactLog, 1, []byte("private fixture\n"))
	if err := store.PutRaw(t.Context(), digest, body); err != nil {
		t.Fatal(err)
	}
	dir, err := os.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	if err := CheckPrivateACL(dir); err != nil {
		t.Fatal(err)
	}
	object, err := os.Open(filepath.Join(root, string(digest)))
	if err != nil {
		t.Fatal(err)
	}
	defer object.Close()
	if err := CheckPrivateACL(object); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Get(t.Context(), digest); err != nil || string(got) != string(body) {
		t.Fatalf("artifact = %q, %v", got, err)
	}
}
