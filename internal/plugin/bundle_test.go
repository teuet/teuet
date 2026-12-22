package plugin

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
)

func bundleDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		full := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestBundleRoundTrip(t *testing.T) {
	files := map[string]string{"report.txt": "written by alice\n", "report/data.bin": "\x00\x01\xff", "report/empty": ""}
	dir, casRoot := bundleDir(t, files), t.TempDir()
	manifest, stored, list, err := PutBundle(casRoot, dir)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Type != domain.ArtifactBundle || len(stored) != len(files) || len(list) != len(files) {
		t.Fatalf("PutBundle = %+v, %d artifacts, %d files", manifest, len(stored), len(list))
	}
	for i, a := range append(slices.Clone(stored), manifest) {
		if err := VerifyCASArtifact(casRoot, a); err != nil {
			t.Fatalf("artifact %d: %v", i, err)
		}
		if i < len(list) && (a.Type != domain.ArtifactOther || a.SHA256 != list[i].ArtifactSHA256) {
			t.Fatalf("artifact %+v does not store %+v", a, list[i])
		}
	}
	if read, err := ReadBundle(casRoot, manifest.SHA256); err != nil || !slices.Equal(read, list) {
		t.Fatalf("ReadBundle = %+v, %v, want %+v", read, err, list)
	}

	out := filepath.Join(t.TempDir(), "out")
	if err := UnpackBundle(casRoot, manifest.SHA256, out); err != nil {
		t.Fatal(err)
	}
	for name, want := range files {
		body, err := os.ReadFile(filepath.Join(out, name))
		if err != nil || string(body) != want {
			t.Fatalf("%s = %q, %v, want %q", name, body, err, want)
		}
		if info, err := os.Stat(filepath.Join(out, name)); err != nil || info.Mode() != 0o600 {
			t.Fatalf("%s has mode %v, %v", name, info.Mode(), err)
		}
	}
	hashDir := func() domain.Hash {
		t.Helper()
		hash, _, err := HashDir(out)
		if err != nil {
			t.Fatal(err)
		}
		return hash
	}
	if hash := hashDir(); hash != manifest.SHA256 {
		t.Fatalf("HashDir = %s, want %s", hash, manifest.SHA256)
	}
	if err := os.Rename(filepath.Join(out, "report.txt"), filepath.Join(out, "renamed.txt")); err != nil {
		t.Fatal(err)
	}
	if hashDir() == manifest.SHA256 {
		t.Fatal("a renamed file kept the hash")
	}
	if err := os.Rename(filepath.Join(out, "renamed.txt"), filepath.Join(out, "report.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out, "report.txt"), []byte("written by Alice\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if hashDir() == manifest.SHA256 {
		t.Fatal("a changed byte kept the hash")
	}
}

func TestBundleRefusals(t *testing.T) {
	refuse := func(name, dir string, wants ...string) {
		t.Run(name, func(t *testing.T) {
			casRoot := t.TempDir()
			_, _, _, err := PutBundle(casRoot, dir)
			if err == nil {
				t.Fatal("PutBundle accepted the directory")
			}
			for _, want := range wants {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
			}
			if strings.Contains(err.Error(), "hunter") {
				t.Errorf("error %q repeats the secret", err)
			}
			if left, err := os.ReadDir(casRoot); err != nil || len(left) != 0 {
				t.Errorf("a refused bundle stored %d objects, %v", len(left), err)
			}
		})
	}
	refuse("secret", bundleDir(t, map[string]string{"a.txt": "ok", "z/bob.env": "password=hunter22"}), "z/bob.env", "credential")
	refuse("secret in a path", bundleDir(t, map[string]string{"password=hunter22": "ok"}), "list of paths", "credential")
	refuse("empty", bundleDir(t, nil), "at least one file")

	linked := bundleDir(t, map[string]string{"a.txt": "ok"})
	if err := os.Symlink("a.txt", filepath.Join(linked, "link")); err != nil {
		t.Fatal(err)
	}
	refuse("symlink", linked, `"link"`, "not a regular file")
	escaping := bundleDir(t, map[string]string{"a.txt": "ok"})
	if err := os.Symlink(t.TempDir(), filepath.Join(escaping, "outside")); err != nil {
		t.Fatal(err)
	}
	refuse("symlink to a directory outside", escaping, `"outside"`, "not a regular file")

	many := map[string]string{}
	for i := range domain.MaxBundleFiles + 1 {
		many[fmt.Sprint(i)] = ""
	}
	refuse("too many files", bundleDir(t, many), "place, size and sha256")
	large := bundleDir(t, map[string]string{"large": ""})
	if err := os.Truncate(filepath.Join(large, "large"), domain.MaxBundleBytes+1); err != nil {
		t.Fatal(err)
	}
	refuse("too large", large, "place, size and sha256")

	// Manifests that PutBundle would never write.
	casRoot := t.TempDir()
	store, err := cas.NewLocal(cas.LocalConfig{Root: casRoot})
	if err != nil {
		t.Fatal(err)
	}
	put := func(kind domain.ArtifactType, body string) domain.Artifact {
		t.Helper()
		a, err := store.Put(t.Context(), kind, 1, "", []byte(body))
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	file := put(domain.ArtifactOther, "ok").SHA256
	entry := func(path string, plain domain.Hash) string {
		return fmt.Sprintf(`{"path":%q,"size":2,"sha256":"%s","artifact_sha256":"%s"}`, path, plain, file)
	}
	good := entry("a", domain.SHA256Hex([]byte("ok")))
	unpack := func(kind domain.ArtifactType, body, dir string) error {
		return UnpackBundle(casRoot, put(kind, body).SHA256, dir)
	}
	out := t.TempDir()
	if err := unpack(domain.ArtifactBundle, "["+good+"]", out); err != nil {
		t.Fatalf("the well-formed manifest: %v", err)
	}
	if err := unpack(domain.ArtifactBundle, "["+good+"]", out); err == nil {
		t.Error("UnpackBundle overwrote a file")
	}
	for name, err := range map[string]error{
		"path escape":     unpack(domain.ArtifactBundle, "["+entry("../a", domain.SHA256Hex([]byte("ok")))+"]", t.TempDir()),
		"not canonical":   unpack(domain.ArtifactBundle, "[ "+good+"]", t.TempDir()),
		"other frame":     unpack(domain.ArtifactOther, "["+good+"]", t.TempDir()),
		"other content":   unpack(domain.ArtifactBundle, "["+entry("a", file)+"]", t.TempDir()),
		"unknown address": UnpackBundle(casRoot, domain.SHA256Hex(nil), t.TempDir()),
	} {
		if err == nil {
			t.Errorf("UnpackBundle accepted %s", name)
		}
	}
	linkedOut, outside := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(linkedOut, "sub")); err != nil {
		t.Fatal(err)
	}
	if unpack(domain.ArtifactBundle, "["+entry("sub/a", domain.SHA256Hex([]byte("ok")))+"]", linkedOut) == nil {
		t.Error("UnpackBundle wrote through a symlink to the outside")
	}
}
