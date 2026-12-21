package kernel

import (
	"encoding/json"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

const (
	receiptFingerprintField        = "receipt_sha256"
	receiptFingerprintVersionField = "receipt_fingerprint_version"
	receiptFingerprintVersion      = 1
)

type receiptFingerprint struct {
	v1     domain.Hash
	legacy domain.Hash
}

// V1 freezes the hash payload across RPC changes. Unversioned receipts may use
// PascalCase artifact keys. Keep that encoding for replay while an unversioned
// run.completed fingerprint with artifacts can still be retried at its current
// lease epoch. Completion preserves the epoch, and replay leaves the audit row intact.
type receiptFingerprintPayload struct {
	Review         *ReviewDisposition `json:",omitempty"`
	RunID          domain.ID
	LeaseEpoch     int64
	Outcome        domain.RunOutcome
	Artifacts      any // []receiptFingerprintArtifact or []legacyReceiptArtifact
	DeliverySHA256 *domain.Hash
	RepoDeliveries []receiptFingerprintDelivery `json:",omitempty"`
	Probes         []receiptFingerprintProbe
	Tokens         *int64
	Cost           *float64
	CostBasis      *domain.Basis
	SessionID      string
	WorktreePath   string
	ChangedPaths   []string
	FileStats      []domain.FileStat `json:",omitempty"`
	PatchIdentity  domain.Hash       `json:",omitempty"`
	PatchWithheld  string            `json:",omitempty"`
	ErrorClass     string
	ErrorMessage   string
	RetryAt        *time.Time
}

type receiptFingerprintArtifact struct {
	SHA256         domain.Hash         `json:"sha256"`
	Type           domain.ArtifactType `json:"type"`
	SchemaVer      int                 `json:"schema_ver"`
	CASRef         string              `json:"cas_ref"`
	Size           int64               `json:"size"`
	RetentionClass string              `json:"retention_class"`
	SecretScan     domain.SecretScan   `json:"secret_scan"`
}

type legacyReceiptArtifact struct {
	SHA256         domain.Hash
	Type           domain.ArtifactType
	SchemaVer      int
	CASRef         string
	Size           int64
	RetentionClass string
	SecretScan     domain.SecretScan
}

type receiptFingerprintDelivery struct {
	RepoID       domain.ID
	CommitSHA256 domain.Hash
}

type receiptFingerprintProbe struct {
	DeliverySHA256 domain.Hash
	CheckID        domain.ID
	EvidenceSHA256 domain.Hash
	Result         domain.VerificationResult
	ReusedFrom     domain.Hash
}

// fingerprintReceipt receives the validated, normalized receipt.
func fingerprintReceipt(req RunReceipt, replay bool) (receiptFingerprint, error) {
	artifacts := make([]receiptFingerprintArtifact, len(req.Artifacts))
	for i, artifact := range req.Artifacts {
		artifacts[i] = receiptFingerprintArtifact(artifact)
	}
	deliveries := make([]receiptFingerprintDelivery, len(req.RepoDeliveries))
	for i, delivery := range req.RepoDeliveries {
		deliveries[i] = receiptFingerprintDelivery(delivery)
	}
	probes := make([]receiptFingerprintProbe, len(req.Probes))
	for i, probe := range req.Probes {
		probes[i] = receiptFingerprintProbe(probe)
	}
	payload := receiptFingerprintPayload{
		Review: req.Review, RunID: req.RunID, LeaseEpoch: req.LeaseEpoch, Outcome: req.Outcome, Artifacts: artifacts,
		DeliverySHA256: req.DeliverySHA256, RepoDeliveries: deliveries, Probes: probes,
		Tokens: req.Tokens, Cost: req.Cost, CostBasis: req.CostBasis, SessionID: req.SessionID,
		WorktreePath: req.WorktreePath, ChangedPaths: req.ChangedPaths, FileStats: req.FileStats,
		PatchIdentity: req.PatchIdentity, PatchWithheld: req.PatchWithheld, ErrorClass: req.ErrorClass,
		ErrorMessage: req.ErrorMessage, RetryAt: req.RetryAt,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return receiptFingerprint{}, invalid("receipt cannot be encoded")
	}
	fingerprint := receiptFingerprint{v1: domain.SHA256Hex(raw)}
	if replay && len(artifacts) > 0 {
		legacy := make([]legacyReceiptArtifact, len(artifacts))
		for i, artifact := range artifacts {
			legacy[i] = legacyReceiptArtifact(artifact)
		}
		payload.Artifacts = legacy
		raw, err = json.Marshal(payload)
		if err != nil {
			return receiptFingerprint{}, invalid("receipt cannot be encoded")
		}
		fingerprint.legacy = domain.SHA256Hex(raw)
	}
	return fingerprint, nil
}

func matchReceiptFingerprint(completion domain.AuditRow, fingerprint receiptFingerprint) (bool, error) {
	var prior domain.Hash
	found, unversioned := false, true
	for _, change := range completion.Detail.Changes {
		switch change.Field {
		case receiptFingerprintVersionField:
			var version int
			if err := json.Unmarshal(change.After, &version); err != nil || version != receiptFingerprintVersion {
				return true, store.ErrConflict
			}
			unversioned = false
		case receiptFingerprintField:
			if err := json.Unmarshal(change.After, &prior); err != nil {
				return true, store.ErrConflict
			}
			found = true
		}
	}
	if !found && unversioned {
		// Receipts from before fingerprints existed use the earlier replay checks.
		return false, nil
	}
	if found && (prior == fingerprint.v1 || (unversioned && fingerprint.legacy != "" && prior == fingerprint.legacy)) {
		return true, nil
	}
	return true, store.ErrConflict
}
