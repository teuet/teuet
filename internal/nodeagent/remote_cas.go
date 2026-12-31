package nodeagent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

type evidenceWithheldError struct {
	checkID  domain.ID
	ruleKind string
	err      error
}

func (e *evidenceWithheldError) Error() string {
	kind := e.ruleKind
	if kind == "" {
		kind = "secret"
	}
	if e.checkID != "" {
		return fmt.Sprintf("evidence for check %s withheld by secret scan (%s)", e.checkID, kind)
	}
	return fmt.Sprintf("evidence withheld by secret scan (%s)", kind)
}

func (e *evidenceWithheldError) Unwrap() error { return e.err }

func (a *agent) uploadReceiptArtifacts(ctx context.Context, receipt *kernel.RunReceipt) error {
	checkByEvidence := make(map[domain.Hash]domain.ID, len(receipt.Probes))
	for _, p := range receipt.Probes {
		if p.EvidenceSHA256 != "" && checkByEvidence[p.EvidenceSHA256] == "" {
			checkByEvidence[p.EvidenceSHA256] = p.CheckID
		}
	}
	readdressed := make(map[domain.Hash]domain.Hash)
	for i, draft := range receipt.Artifacts {
		artifact, content, err := prepareUpload(ctx, &a.store, a.cfg.CASRoot, draft, a.scanContent)
		if err != nil {
			var withheld *evidenceWithheldError
			if errors.As(err, &withheld) {
				if checkID := checkByEvidence[draft.SHA256]; checkID != "" {
					withheld.checkID = checkID
				}
				return withheld
			}
			return fmt.Errorf("artifact %d: %w", i+1, err)
		}
		if err := putPresigned(ctx, a.cfg.CASPresigner, a.cfg.HTTPClient, artifact, content); err != nil {
			return fmt.Errorf("artifact %d: %w", i+1, err)
		}
		receipt.Artifacts[i] = artifact
		if draft.SHA256 != artifact.SHA256 {
			readdressed[draft.SHA256] = artifact.SHA256
		}
	}
	for i := range receipt.Probes {
		if hash, ok := readdressed[receipt.Probes[i].EvidenceSHA256]; ok {
			receipt.Probes[i].EvidenceSHA256 = hash
		}
	}
	for i := range receipt.Commits {
		if hash, ok := readdressed[receipt.Commits[i].PatchSHA256]; ok {
			receipt.Commits[i].PatchSHA256 = hash
		}
	}
	if receipt.DeliverySHA256 != nil {
		if hash, ok := readdressed[*receipt.DeliverySHA256]; ok {
			receipt.DeliverySHA256 = &hash
		}
	}
	return nil
}

func prepareUpload(ctx context.Context, store *nodeStore, root string, artifact domain.Artifact,
	scan func(domain.ArtifactType, []byte) ([]byte, domain.SecretScan),
) (domain.Artifact, []byte, error) {
	if err := ctx.Err(); err != nil {
		return domain.Artifact{}, nil, err
	}
	content, err := store.readStaged(root, artifact)
	if err != nil {
		return domain.Artifact{}, nil, err
	}
	// Commit artifacts also include the legacy multi-repo manifest whose hash the kernel checks.
	canReaddress := artifact.Type != domain.ArtifactCommit
	body := content
	if canReaddress {
		prefix, _ := cas.Envelope(artifact.Type, artifact.SchemaVer, nil)
		body, _ = bytes.CutPrefix(content, prefix)
	}
	isJSON := json.Valid(body)
	sanitized, status := scan(artifact.Type, body)
	if status != domain.ScanClean && (status != domain.ScanRedacted || !canReaddress) {
		if isJSON {
			return domain.Artifact{}, nil, &evidenceWithheldError{ruleKind: cas.SecretRuleKind(body), err: cas.ErrSecretBlocked}
		}
		return domain.Artifact{}, nil, cas.ErrSecretBlocked
	}
	if status == domain.ScanRedacted {
		if isJSON && !json.Valid(sanitized) {
			return domain.Artifact{}, nil, &evidenceWithheldError{ruleKind: cas.SecretRuleKind(body), err: cas.ErrSecretBlocked}
		}
		artifact.SecretScan = status
	} else if artifact.SecretScan == domain.ScanRedacted && !bytes.Contains(content, []byte("[REDACTED")) {
		return domain.Artifact{}, nil, fmt.Errorf("%w: redacted artifact lacks a redaction marker", cas.ErrInvalidRef)
	}
	if canReaddress {
		content, artifact.SHA256 = cas.Envelope(artifact.Type, artifact.SchemaVer, sanitized)
		artifact.Size = int64(len(content))
		artifact.CASRef = "cas:sha256:" + string(artifact.SHA256)
	}
	return artifact, content, nil
}

func readStagedArtifact(casRoot string, artifact domain.Artifact) ([]byte, error) {
	digest := string(artifact.SHA256)
	if casRoot == "" || len(digest) != 64 || !domain.ValidOID(digest) ||
		artifact.CASRef != "cas:sha256:"+digest || artifact.Size < 0 || artifact.Type == "" || artifact.SchemaVer <= 0 {
		return nil, cas.ErrInvalidRef
	}
	if artifact.SecretScan != domain.ScanClean && artifact.SecretScan != domain.ScanRedacted {
		return nil, cas.ErrSecretBlocked
	}
	root, err := os.OpenRoot(casRoot)
	if err != nil {
		return nil, fmt.Errorf("open CAS staging directory: %w", err)
	}
	defer root.Close()
	file, err := cas.OpenNoFollow(root, digest)
	if err != nil {
		return nil, fmt.Errorf("open staged object: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() != artifact.Size {
		return nil, cas.ErrDigestMismatch
	}
	data, err := io.ReadAll(io.LimitReader(file, artifact.Size))
	if err != nil {
		return nil, err
	}
	var extra [1]byte
	if n, err := file.Read(extra[:]); n != 0 || err != io.EOF {
		return nil, cas.ErrDigestMismatch
	}
	if int64(len(data)) != artifact.Size || fmt.Sprintf("%x", sha256.Sum256(data)) != digest {
		return nil, cas.ErrDigestMismatch
	}
	return data, nil
}

func putPresigned(ctx context.Context, presigner CASPresigner, client *http.Client, artifact domain.Artifact, content []byte) error {
	var signed cas.PresignedURL
	return retryTransient(ctx, func() error {
		if signed.URL == "" || uploadAddressExpired(signed) {
			var err error
			signed, err = presigner.PresignCASUpload(ctx, artifact.SHA256, artifact.Size)
			if err != nil {
				signed = cas.PresignedURL{}
				return fmt.Errorf("presign CAS upload: %w", err)
			}
			if uploadAddressExpired(signed) {
				return errUploadAddressExpired
			}
		}
		err := uploadPresigned(ctx, client, signed, content)
		if err == uploadStatusError(http.StatusForbidden) && uploadAddressExpired(signed) {
			return errUploadAddressExpired
		}
		return err
	})
}

var errUploadAddressExpired = errors.New("presigned CAS upload address expired")

func uploadAddressExpired(signed cas.PresignedURL) bool {
	return !signed.ExpiresAt.IsZero() && !time.Now().Before(signed.ExpiresAt)
}

type uploadStatusError int

func (e uploadStatusError) Error() string {
	return fmt.Sprintf("presigned CAS PUT failed with HTTP %d", int(e))
}
func (e uploadStatusError) HTTPStatus() int { return int(e) }

type uploadTransportError struct{ cause error }

func (e uploadTransportError) Error() string { return "presigned CAS PUT request failed" }
func (e uploadTransportError) Unwrap() error { return e.cause }

func uploadPresigned(ctx context.Context, client *http.Client, signed cas.PresignedURL, content []byte) error {
	if signed.Method != "" && signed.Method != http.MethodPut {
		return errors.New("presigner returned an unsupported upload method")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, signed.URL, bytes.NewReader(content))
	if err != nil || req.URL.Host == "" || req.URL.User != nil || (req.URL.Scheme != "http" && req.URL.Scheme != "https") {
		return errors.New("presigner returned an invalid HTTP upload URL")
	}
	if client == nil {
		client = http.DefaultClient
	}
	uploadClient := *client
	uploadClient.Jar = nil
	uploadClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if uploadClient.Timeout == 0 {
		uploadClient.Timeout = cas.DefaultPresignTTL
	}
	resp, err := uploadClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return uploadTransportError{cause: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return uploadStatusError(resp.StatusCode)
	}
	return nil
}
