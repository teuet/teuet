package cas

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestArtifactDigestVectors(t *testing.T) {
	data, err := os.ReadFile("testdata/artifact.json")
	if err != nil {
		t.Fatal(err)
	}
	var vector struct {
		Type      domain.ArtifactType `json:"type"`
		SchemaVer int                 `json:"schema_ver"`
		Body      string              `json:"body"`
		SHA256    domain.Hash         `json:"sha256"`
	}
	if err := json.Unmarshal(data, &vector); err != nil {
		t.Fatal(err)
	}
	canonical := []byte(fmt.Sprintf("%s\x00%d\x00%s", vector.Type, vector.SchemaVer, vector.Body))
	if got := fmt.Sprintf("%x", sha256.Sum256(canonical)); got != string(vector.SHA256) {
		t.Fatalf("canonical digest = %s, want %s", got, vector.SHA256)
	}
	framed, digest := Envelope(vector.Type, vector.SchemaVer, []byte(vector.Body))
	if !bytes.Equal(framed, canonical) || digest != vector.SHA256 {
		t.Fatalf("Envelope = (%q, %s), want (%q, %s)", framed, digest, canonical, vector.SHA256)
	}
	body := []byte(vector.Body)
	body[0] = '['
	_, changed := Envelope(vector.Type, vector.SchemaVer, body)
	if changed == digest {
		t.Fatal("one-byte edit preserved the digest")
	}
}
