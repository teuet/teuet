package testutil

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// Bundle returns the artifacts of a bundle with one file, its manifest first, and its file list.
func Bundle(t testing.TB, content string) ([]domain.Artifact, []domain.BundleFile) {
	t.Helper()
	artifact := func(kind domain.ArtifactType, framed []byte) domain.Artifact {
		hash := domain.SHA256Hex(framed)
		return domain.Artifact{SHA256: hash, CASRef: "cas:sha256:" + string(hash), Type: kind, SchemaVer: 1,
			Size: int64(len(framed)), RetentionClass: "evidence", SecretScan: domain.ScanClean}
	}
	file := artifact(domain.ArtifactOther, []byte("other\x001\x00"+content))
	list := []domain.BundleFile{{Path: "result.txt", Size: int64(len(content)), SHA256: domain.SHA256Hex([]byte(content)), ArtifactSHA256: file.SHA256}}
	manifest, err := domain.BundleManifest(list)
	if err != nil {
		t.Fatal(err)
	}
	return []domain.Artifact{artifact(domain.ArtifactBundle, manifest), file}, list
}
