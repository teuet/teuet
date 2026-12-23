package genome

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestPolicyPackDigestVectors(t *testing.T) {
	data, err := os.ReadFile("testdata/policy-pack.json")
	if err != nil {
		t.Fatal(err)
	}
	var vector struct {
		SHA256 string `json:"sha256"`
	}
	if err := json.Unmarshal(data, &vector); err != nil {
		t.Fatal(err)
	}
	// The archive hashes compact, HTML-escaped content in its original key order.
	canonical := []byte(`{"brief_templates":{"worker":"Review \u003calice\u003e"}}`)
	if got := fmt.Sprintf("%x", sha256.Sum256(canonical)); got != vector.SHA256 {
		t.Fatalf("canonical digest = %s, want %s", got, vector.SHA256)
	}
	archive, err := DecodePolicyPackArchive(data)
	if err != nil {
		t.Fatal(err)
	}
	if string(archive.SHA256) != vector.SHA256 {
		t.Fatalf("archive digest = %s, want %s", archive.SHA256, vector.SHA256)
	}

	mutated := bytes.Replace(data, []byte("Review <alice>"), []byte("review <alice>"), 1)
	changed := bytes.Replace(canonical, []byte("Review"), []byte("review"), 1)
	if fmt.Sprintf("%x", sha256.Sum256(changed)) == vector.SHA256 {
		t.Fatal("one-byte edit preserved the digest")
	}
	if _, err := DecodePolicyPackArchive(mutated); err == nil || err.Error() != "policy pack archive sha256 mismatch" {
		t.Fatalf("mutated archive error = %v, want sha256 mismatch", err)
	}
}

func TestPolicyPackForbiddenFieldRejected(t *testing.T) {
	data, err := os.ReadFile("testdata/policy-pack-forbidden.json")
	if err != nil {
		t.Fatal(err)
	}
	archive, err := DecodePolicyPackArchive(data)
	if err != nil {
		t.Fatalf("archive must pass digest verification: %v", err)
	}
	if _, err := archive.Delta(domain.PolicyPackPayload{}); !errors.Is(err, ErrForbiddenZone) {
		t.Fatalf("archive delta error = %v, want %v", err, ErrForbiddenZone)
	}
}

func TestOldPolicyPackWithSpotCheckRateImports(t *testing.T) {
	content := `{"thresholds":{"auto_park_days":9,"spot_check_rate":0.2}}`
	data := fmt.Appendf(nil, `{"format":%q,"track":"policy_pack","ver":1,"diff":{},"content":%s,"sha256":%q}`, policyPackFormat, content, domain.SHA256Hex([]byte(content)))
	archive, err := DecodePolicyPackArchive(data)
	if err != nil {
		t.Fatal(err)
	}
	diff, err := archive.Delta(domain.PolicyPackPayload{})
	if err != nil || diff.Thresholds == nil || diff.Thresholds.AutoParkDays != 9 {
		t.Fatalf("delta = %+v, %v; want auto_park_days 9", diff, err)
	}
}

func TestPolicyPackFormatMismatchRejected(t *testing.T) {
	for _, format := range []string{"teuet.policy_pack/v0", "teuet.policy_pack/v2", ""} {
		data := fmt.Appendf(nil, `{"format":%q,"track":"policy_pack","ver":1,"content":{},"sha256":%q}`, format, domain.SHA256Hex([]byte("{}")))
		_, err := DecodePolicyPackArchive(data)
		if err == nil || err.Error() != fmt.Sprintf("unsupported policy pack archive format: got %q, want %q", format, policyPackFormat) {
			t.Errorf("format %q: got %v, want explicit format mismatch", format, err)
		}
	}
}
