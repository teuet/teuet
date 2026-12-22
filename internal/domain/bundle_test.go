package domain

import (
	"slices"
	"strings"
	"testing"
)

func TestBundleManifestIsCanonical(t *testing.T) {
	a := BundleFile{Path: "a/b.txt", Size: 1, SHA256: Hash(strings.Repeat("1", 64)), ArtifactSHA256: Hash(strings.Repeat("2", 64))}
	b := BundleFile{Path: "a.txt", Size: 2, SHA256: Hash(strings.Repeat("3", 64)), ArtifactSHA256: Hash(strings.Repeat("4", 64))}
	want := "bundle\x001\x00" +
		`[{"path":"a.txt","size":2,"sha256":"` + string(b.SHA256) + `","artifact_sha256":"` + string(b.ArtifactSHA256) + `"},` +
		`{"path":"a/b.txt","size":1,"sha256":"` + string(a.SHA256) + `","artifact_sha256":"` + string(a.ArtifactSHA256) + `"}]`
	for _, files := range [][]BundleFile{{a, b}, {b, a}} {
		given := slices.Clone(files)
		got, err := BundleManifest(files)
		if err != nil || string(got) != want {
			t.Fatalf("BundleManifest = %q, %v, want %q", got, err, want)
		}
		if !slices.Equal(files, given) {
			t.Fatal("BundleManifest reordered its input")
		}
		if hash, err := BundleHash(files); err != nil || hash != SHA256Hex([]byte(want)) {
			t.Fatalf("BundleHash = %s, %v", hash, err)
		}
	}

	refused := map[string][]BundleFile{"empty": nil, "duplicate": {a, b, a}}
	for _, p := range []string{"", ".", "..", "../a", "a/../b", "/a", "./a", "a//b", "a/", `a\b`, "a\nb", "a\x00b", "a\x7f", "a\xff"} {
		refused[p] = []BundleFile{{Path: p}}
	}
	for name, files := range refused {
		if _, err := BundleManifest(files); err == nil {
			t.Errorf("BundleManifest accepted %q", name)
		}
		if _, err := BundleHash(files); err == nil {
			t.Errorf("BundleHash accepted %q", name)
		}
	}
}
