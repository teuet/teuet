// Package cas implements content-addressed artifact storage with secret scanning in a
// directory of the L0 server or in an S3 bucket, and signed URLs by which remote nodes reach it
// (SPEC §2.3, §9.5, §11.1, §11.3, §12.2).
package cas

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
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
	Method    string    `json:"method"`
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expires_at"`
}

// Store is the content-addressed store that L0 and nodes use (SPEC §11.3).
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

// LocalConfig configures the directory store and the HTTP address at which nodes reach it (SPEC §11.1, §11.3).
type LocalConfig struct {
	Root          string
	BaseURL       string // optional HTTP base URL (e.g. "http://127.0.0.1:8080") for signed upload URLs
	SigningSecret []byte // HMAC-SHA256 secret used when BaseURL is set
	Clock         domain.Clock
}

// S3Config configures a bucket of an S3-compatible store, reached with AWS Signature V4 (SPEC §11.1, §11.3).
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
	prefix := envelopePrefix(artifactType, schemaVer)
	framed := make([]byte, 0, len(prefix)+len(body))
	framed = append(framed, prefix...)
	framed = append(framed, body...)
	sum := sha256.Sum256(framed)
	return framed, domain.Hash(hex.EncodeToString(sum[:]))
}

// CommitEnvelope frames a Git object ID in the canonical commit artifact format.
func CommitEnvelope(oid string) ([]byte, domain.Hash) {
	return Envelope(domain.ArtifactCommit, 1, []byte(oid+"\n"))
}

func envelopePrefix(artifactType domain.ArtifactType, schemaVer int) string {
	return fmt.Sprintf("%s\x00%d\x00", artifactType, schemaVer)
}

var privateKeyHeaderRe = domain.PrivateKeyHeader

// ScanContent scans artifact bytes for credentials and returns sanitized bytes plus the scan classification (SPEC §9.5).
// The files of a bundle and its path list are never changed: a real secret blocks them and
// everything else passes. Other artifacts have JSON credential fields redacted before the raw
// text scan. When raw redaction invalidates JSON, it falls back to decoded strings and keys.
func ScanContent(artifactType domain.ArtifactType, body []byte) ([]byte, domain.SecretScan) {
	if artifactType == domain.ArtifactOther || artifactType == domain.ArtifactBundle {
		if len(domain.SecretHits("", body)) > 0 {
			return nil, domain.ScanBlocked
		}
		return bytes.Clone(body), domain.ScanClean
	}
	if privateKeyHeaderRe.Match(body) {
		return nil, domain.ScanBlocked
	}
	status := domain.ScanClean
	if sanitized := domain.RedactJSONCredentials(body); sanitized != nil {
		body = sanitized
		status = domain.ScanRedacted
	}
	redacted, count := domain.RedactText(string(body))
	if count == 0 {
		return bytes.Clone(body), status
	}
	out := []byte(redacted)
	if !json.Valid(body) || json.Valid(out) {
		return out, domain.ScanRedacted
	}
	encoded, ok := redactJSON(body)
	if !ok {
		return nil, domain.ScanBlocked
	}
	return encoded, domain.ScanRedacted
}

// SecretRuleKind returns the kind of secret-scan rule that matches body, or "" when none matches.
// It never returns matched text.
func SecretRuleKind(body []byte) string {
	if privateKeyHeaderRe.Match(body) {
		return "private_key"
	}
	if kind := domain.RedactionRuleKind(string(body)); kind != "" {
		return kind
	}
	if domain.RedactJSONCredentials(body) != nil {
		return "credential"
	}
	if json.Valid(body) {
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.UseNumber()
		var doc any
		if dec.Decode(&doc) == nil {
			return jsonRuleKind(doc)
		}
	}
	return ""
}

func redactJSON(body []byte) ([]byte, bool) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil, false
	}
	redacted, ok := redactJSONValue(doc)
	if !ok {
		return nil, false
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(redacted); err != nil {
		return nil, false
	}
	encoded := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	if privateKeyHeaderRe.Match(encoded) {
		return nil, false
	}
	if raw, count := domain.RedactText(string(encoded)); count > 0 {
		encoded = []byte(raw)
	}
	if !json.Valid(encoded) || privateKeyHeaderRe.Match(encoded) {
		return nil, false
	}
	if _, remaining := domain.RedactText(string(encoded)); remaining > 0 {
		return nil, false
	}
	return encoded, true
}

func redactJSONValue(v any) (any, bool) {
	switch x := v.(type) {
	case string:
		if privateKeyHeaderRe.MatchString(x) {
			return nil, false
		}
		out, _ := domain.RedactText(x)
		return out, true
	case []any:
		out := make([]any, len(x))
		for i, elem := range x {
			redacted, ok := redactJSONValue(elem)
			if !ok {
				return nil, false
			}
			out[i] = redacted
		}
		return out, true
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		out := make(map[string]any, len(x))
		for _, k := range keys {
			if privateKeyHeaderRe.MatchString(k) {
				return nil, false
			}
			rk, _ := domain.RedactText(k)
			if _, exists := out[rk]; exists {
				for n := 2; ; n++ {
					candidate := fmt.Sprintf("%s#%d", rk, n)
					if _, taken := out[candidate]; !taken {
						rk = candidate
						break
					}
				}
			}
			rv, ok := redactJSONValue(x[k])
			if !ok {
				return nil, false
			}
			out[rk] = rv
		}
		return out, true
	default:
		return v, true
	}
}

func jsonRuleKind(v any) string {
	switch x := v.(type) {
	case string:
		if privateKeyHeaderRe.MatchString(x) {
			return "private_key"
		}
		return domain.RedactionRuleKind(x)
	case []any:
		for _, elem := range x {
			if kind := jsonRuleKind(elem); kind != "" {
				return kind
			}
		}
	case map[string]any:
		for k, val := range x {
			if kind := jsonRuleKind(k); kind != "" {
				return kind
			}
			if kind := jsonRuleKind(val); kind != "" {
				return kind
			}
		}
	}
	return ""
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
	frameType, _, _ := bytes.Cut(content, []byte{0})
	if _, scan := ScanContent(domain.ArtifactType(frameType), content); scan != domain.ScanClean {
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
	sanitized, scan := ScanContent(artifactType, body)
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
	body, ok := bytes.CutPrefix(data, []byte(envelopePrefix(artifact.Type, artifact.SchemaVer)))
	if !ok && artifact.Type == domain.ArtifactCommit && artifact.SchemaVer == 1 {
		// The canonical multi-repository delivery uses its own version 1 frame.
		body, ok = bytes.CutPrefix(data, []byte(envelopePrefix("commit-set", 1)))
	}
	if !ok {
		return ErrDigestMismatch
	}
	if _, scan := ScanContent(artifact.Type, body); scan != domain.ScanClean {
		return fmt.Errorf("%w: stored object contains unredacted secrets (%s)", ErrSecretBlocked, scan)
	}
	if artifact.SecretScan == domain.ScanRedacted && !bytes.Contains(data, []byte("[REDACTED")) {
		return fmt.Errorf("%w: redacted artifact lacks redaction marker", ErrInvalidRef)
	}
	return nil
}
