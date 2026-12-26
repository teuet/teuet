package plugin

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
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
		// Windows file modes do not expose Unix owner-only permissions.
		if runtime.GOOS != "windows" {
			info, err := os.Stat(filepath.Join(out, name))
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode() != 0o600 {
				t.Fatalf("%s has mode %v, want 0600", name, info.Mode())
			}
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

// TestBundleKeepsAddressesAndPaths: what a log hides may be part of a delivery, a secret may not.
func TestBundleKeepsAddressesAndPaths(t *testing.T) {
	for name, tc := range map[string]struct {
		text   string
		secret string // empty when the text passes
	}{
		"web address":      {"see https://example.invalid/home/report?page=2", ""},
		"email":            {"write to alice@example.invalid", ""},
		"IP address":       {"listens on 192.0.2.7:8080", ""},
		"internal host":    {"runs on build.internal", ""},
		"local path":       {"kept in /home/alice/notes", ""},
		"user in address":  {"clone ssh://git@example.invalid/notes", ""},
		"port and at sign": {"https://example.invalid:8080/@alice", ""},
		"private key":      {"-----BEGIN PRIVATE KEY-----\nabc", "a private key"},
		"token":            {"Authorization: Bearer sample-token", "a token"},
		"service key":      {"ghp_abcdefghijklmnopqrstuvwxyz", "a key of a known service"},
		"password":         {"password=hunter22", "a password-like value"},
		"login":            {"https://alice:hunter22@example.invalid/notes", "an address with a user name and password"},
		"database login":   {"mysql://alice:hunter22@db.example.invalid", "an address with a user name and password"},
	} {
		t.Run(name, func(t *testing.T) {
			casRoot := t.TempDir()
			manifest, files, _, err := PutBundle(casRoot, bundleDir(t, map[string]string{"notes.md": "Dear bob\n" + tc.text}))
			if tc.secret != "" {
				if !errors.Is(err, cas.ErrSecretBlocked) || !strings.HasSuffix(err.Error(), ": notes.md:2 "+tc.secret) {
					t.Fatalf("err = %v, want notes.md:2 %s", err, tc.secret)
				}
				// The upload and the ledger refuse the same content from a node that did not look.
				framed, hash := cas.Envelope(domain.ArtifactOther, 1, []byte(tc.text))
				store, _ := cas.NewLocal(cas.LocalConfig{Root: casRoot})
				if err := store.PutRaw(t.Context(), hash, framed); !errors.Is(err, cas.ErrSecretBlocked) {
					t.Fatalf("upload = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, a := range append(files, manifest) {
				if err := VerifyCASArtifact(casRoot, a); err != nil {
					t.Fatal(err)
				}
			}
			if strings.Contains(name, "at sign") || strings.Contains(name, "user in") {
				return
			}
			store, _ := cas.NewLocal(cas.LocalConfig{Root: casRoot})
			log, err := store.Put(t.Context(), domain.ArtifactLog, 1, "", []byte(tc.text))
			if err != nil || log.SecretScan != domain.ScanRedacted {
				t.Fatalf("log = %+v, %v, want it redacted", log, err)
			}
		})
	}
	if _, _, _, err := PutBundle(t.TempDir(), bundleDir(t, map[string]string{"alice@example.invalid/192.0.2.7": "ok"})); err != nil {
		t.Fatalf("addresses in the path list: %v", err)
	}
}

func TestBundleRefusalNamesEveryHit(t *testing.T) {
	refusal := func(files map[string]string) string {
		t.Helper()
		_, _, _, err := PutBundle(t.TempDir(), bundleDir(t, files))
		if !errors.Is(err, cas.ErrSecretBlocked) || strings.Contains(err.Error(), "hunter") {
			t.Fatalf("err = %v", err)
		}
		return strings.TrimPrefix(err.Error(), cas.ErrSecretBlocked.Error()+": ")
	}
	got := refusal(map[string]string{
		"b.env": "ok\npassword=hunter22\nhttps://bob:hunter22@example.invalid\npassword=hunter33",
		"a.txt": "\n\nBearer hunter-token\n", "my notes": "secret=hunter22", "password=hunter22": "token=hunter22",
	})
	want := "a.txt:3 a token; b.env:2 a password-like value; b.env:3 an address with a user name and password; " +
		"b.env:4 a password-like value; \"my notes\":1 a password-like value; name-of-file-4 a password-like value; file-4:1 a password-like value"
	if got != want {
		t.Fatalf("refusal =\n%s\nwant\n%s", got, want)
	}

	many := strings.Repeat("password=hunter22\n", 60)
	got = refusal(map[string]string{"a": many})
	if places := strings.Split(got, "; "); len(places) != domain.MaxHits+1 || places[49] != "a:50 a password-like value" || places[50] != "and 10 more" {
		t.Fatalf("refusal = %s", got)
	}
	got = refusal(map[string]string{strings.Repeat("long", 40): many})
	places := strings.Split(got, "; ")
	last := len(places) - 1
	if len(got) > domain.MaxErrorDetailBytes || last < 5 || places[last] != fmt.Sprintf("and %d more", 60-last) || !strings.HasSuffix(places[last-1], " a password-like value") {
		t.Fatalf("refusal of %d bytes = %s", len(got), got)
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
	refuse("secret", bundleDir(t, map[string]string{"a.txt": "ok", "z/bob.env": "password=hunter22"}), "z/bob.env:1 a password-like value")
	refuse("secret in a path", bundleDir(t, map[string]string{"password=hunter22": "ok"}), "name-of-file-1 a password-like value")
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

func TestBundleJSONCredentialLocations(t *testing.T) {
	ordinary := `{"password":"Password","properties":{"password":{"type":"string"}},"token":null}`
	_, _, _, err := PutBundle(t.TempDir(), bundleDir(t, map[string]string{"locale.json": ordinary}))
	if err != nil {
		t.Fatalf("ordinary bundle JSON: %v", err)
	}
	value := strings.Repeat("sample", 3)
	_, _, _, err = PutBundle(t.TempDir(), bundleDir(t, map[string]string{
		"config.json": "{\n  " + `"password":"` + value + `"` + "\n}\n",
	}))
	if !errors.Is(err, cas.ErrSecretBlocked) || !strings.Contains(err.Error(), "config.json:2 a password-like value") ||
		strings.Contains(err.Error(), value) {
		t.Fatalf("expected bundle refusal with file, line and kind")
	}
}
