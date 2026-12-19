// Package cas implements content-addressed artifact storage with secret scanning and
// pre-signed upload/download URLs for local filesystem and S3-compatible object storage
// (SPEC §2.3, §9.5, §11.1, §11.3, §12.2).
package cas

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

var (
	// ErrNotFound means the content-addressed object does not exist.
	ErrNotFound = errors.New("cas object not found")
	// ErrDigestMismatch means stored or uploaded bytes do not match their declared SHA-256 digest.
	ErrDigestMismatch = errors.New("cas digest mismatch")
	// ErrSecretBlocked means secret scanning blocked artifact storage (SPEC §9.5).
	ErrSecretBlocked = errors.New("artifact blocked by secret scan")
	// ErrInvalidRef means a digest or CAS URI is malformed.
	ErrInvalidRef = errors.New("invalid cas reference")
)

// Retention defaults from SPEC §11.3 and Appendix A.
const (
	RetentionLogs     = 30 * 24 * time.Hour
	RetentionEvidence = 365 * 24 * time.Hour
	DefaultPresignTTL = 15 * time.Minute
)

// PresignedURL is a short-lived direct upload or download URL issued to a node or client (SPEC §4.1, §11.3).
type PresignedURL struct {
	Method    string            `json:"method"`
	URL       string            `json:"url"`
	Headers   map[string]string `json:"headers,omitempty"`
	ExpiresAt time.Time         `json:"expires_at"`
}

// Store is the built-in CAS backend boundary shared by solo local storage and team S3-compatible storage (SPEC §11.3, §12.2).
type Store interface {
	Put(ctx context.Context, artifactType domain.ArtifactType, schemaVer int, retentionClass string, body []byte) (domain.Artifact, error)
	PutRaw(ctx context.Context, expected domain.Hash, content []byte) error
	Get(ctx context.Context, digest domain.Hash) ([]byte, error)
	Stat(ctx context.Context, digest domain.Hash) (int64, error)
	Verify(ctx context.Context, artifact domain.Artifact) error
	// Delete removes a digest and succeeds if it is already missing.
	Delete(ctx context.Context, digest domain.Hash) error
	PresignUpload(ctx context.Context, digest domain.Hash, size int64, ttl time.Duration) (PresignedURL, error)
	PresignDownload(ctx context.Context, digest domain.Hash, ttl time.Duration) (PresignedURL, error)
}

// LocalConfig configures the single-user or local-HTTP filesystem CAS backend (SPEC §11.1, §11.3).
type LocalConfig struct {
	Root          string
	BaseURL       string // optional HTTP base URL (e.g. "http://127.0.0.1:8080") for signed upload URLs
	SigningSecret []byte // HMAC-SHA256 secret used when BaseURL is set
	Clock         domain.Clock
}

// S3Config configures an S3-compatible object storage CAS backend using AWS Signature V4 (SPEC §11.1, §11.3).
type S3Config struct {
	Endpoint        string // e.g. "https://s3.us-east-1.amazonaws.com" or "http://127.0.0.1:9000"
	Bucket          string
	Prefix          string
	Region          string
	AccessKeyID     string
	SecretAccessKey string
	UsePathStyle    bool
	HTTPClient      *http.Client
	Clock           domain.Clock
}

// Envelope builds the canonical framed CAS content "<type>\x00<schema_ver>\x00<body>" and its lowercase SHA-256 digest (SPEC §2.3).
func Envelope(artifactType domain.ArtifactType, schemaVer int, body []byte) ([]byte, domain.Hash) {
	prefix := fmt.Sprintf("%s\x00%d\x00", artifactType, schemaVer)
	framed := make([]byte, 0, len(prefix)+len(body))
	framed = append(framed, prefix...)
	framed = append(framed, body...)
	sum := sha256.Sum256(framed)
	return framed, domain.Hash(hex.EncodeToString(sum[:]))
}

var privateKeyHeaderRe = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)

// ScanContent scans artifact bytes for credentials and returns sanitized bytes plus the scan classification (SPEC §9.5).
func ScanContent(body []byte) ([]byte, domain.SecretScan) {
	if privateKeyHeaderRe.Match(body) {
		return nil, domain.ScanBlocked
	}
	redacted, count := domain.RedactText(string(body))
	if count > 0 {
		return []byte(redacted), domain.ScanRedacted
	}
	return bytes.Clone(body), domain.ScanClean
}

func casRef(digest domain.Hash) string {
	return "cas:sha256:" + string(digest)
}

func nowUTC(clock domain.Clock) time.Time {
	if clock != nil {
		return clock.Now().UTC()
	}
	return time.Now().UTC()
}

func defaultRetentionClass(artifactType domain.ArtifactType, retentionClass string) string {
	if retentionClass != "" {
		return retentionClass
	}
	if artifactType == domain.ArtifactLog {
		return "log"
	}
	return "evidence"
}

func hmacSHA256(key, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(data)
	return mac.Sum(nil)
}

func checkRawContent(expected domain.Hash, content []byte) error {
	if !domain.ValidDigest(expected) {
		return fmt.Errorf("%w: %q", ErrInvalidRef, expected)
	}
	if domain.SHA256Hex(content) != expected {
		return ErrDigestMismatch
	}
	if _, scan := ScanContent(content); scan != domain.ScanClean {
		return fmt.Errorf("%w: unredacted secret (%s)", ErrSecretBlocked, scan)
	}
	return nil
}

func putObject(ctx context.Context, s Store, artifactType domain.ArtifactType, schemaVer int, retentionClass string, body []byte) (domain.Artifact, error) {
	if err := ctx.Err(); err != nil {
		return domain.Artifact{}, err
	}
	if artifactType == "" {
		return domain.Artifact{}, fmt.Errorf("%w: empty artifact type", ErrInvalidRef)
	}
	if schemaVer <= 0 {
		schemaVer = 1
	}
	sanitized, scan := ScanContent(body)
	if scan == domain.ScanBlocked {
		return domain.Artifact{}, ErrSecretBlocked
	}
	framed, digest := Envelope(artifactType, schemaVer, sanitized)
	if err := s.PutRaw(ctx, digest, framed); err != nil {
		return domain.Artifact{}, err
	}
	return domain.Artifact{
		SHA256:         digest,
		Type:           artifactType,
		SchemaVer:      schemaVer,
		CASRef:         casRef(digest),
		Size:           int64(len(framed)),
		RetentionClass: defaultRetentionClass(artifactType, retentionClass),
		SecretScan:     scan,
	}, nil
}

func verifyObject(ctx context.Context, s Store, artifact domain.Artifact) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !domain.ValidDigest(artifact.SHA256) || artifact.CASRef != casRef(artifact.SHA256) || artifact.Size < 0 {
		return fmt.Errorf("%w: invalid artifact digest, ref, or size", ErrInvalidRef)
	}
	if artifact.SecretScan != domain.ScanClean && artifact.SecretScan != domain.ScanRedacted {
		return fmt.Errorf("%w: unsafe secret scan status %q", ErrSecretBlocked, artifact.SecretScan)
	}
	data, err := s.Get(ctx, artifact.SHA256)
	if err != nil {
		return err
	}
	if int64(len(data)) != artifact.Size {
		return fmt.Errorf("%w: size %d does not match declared %d", ErrDigestMismatch, len(data), artifact.Size)
	}
	if _, scan := ScanContent(data); scan != domain.ScanClean {
		return fmt.Errorf("%w: stored object contains unredacted secrets (%s)", ErrSecretBlocked, scan)
	}
	if artifact.SecretScan == domain.ScanRedacted && !bytes.Contains(data, []byte("[REDACTED")) {
		return fmt.Errorf("%w: redacted artifact lacks redaction marker", ErrInvalidRef)
	}
	return nil
}
