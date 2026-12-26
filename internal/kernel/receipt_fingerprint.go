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

// V1 freezes the hash payload across RPC changes.
type receiptFingerprintPayload struct {
	Review         *ReviewDisposition `json:",omitempty"`
	RunID          domain.ID
	LeaseEpoch     int64
	Outcome        domain.RunOutcome
	Artifacts      []receiptFingerprintArtifact
	DeliverySHA256 *domain.Hash
	RepoDeliveries []receiptFingerprintDelivery `json:",omitempty"`
	Probes         []receiptFingerprintProbe
	ReplayConflict *ReplayConflict `json:",omitempty"`
	BatchChecked   bool            `json:",omitempty"`
	domain.TokenParts
	Tokens              *int64
	Cost                *float64
	CostBasis           *domain.Basis
	SessionID           string
	WorktreePath        string
	ChangedPaths        []string
	FileStats           []domain.FileStat         `json:",omitempty"`
	PatchIdentity       domain.Hash               `json:",omitempty"`
	RepoPatchIdentities map[domain.ID]domain.Hash `json:",omitempty"`
	PatchWithheld       string                    `json:",omitempty"`
	ErrorClass          string
	ErrorMessage        string
	RetryAt             *time.Time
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

type receiptFingerprintDelivery struct {
	RepoID       domain.ID
	CommitSHA256 domain.Hash
}

type receiptFingerprintProbe struct {
	DeliverySHA256   domain.Hash
	CheckID          domain.ID
	EvidenceSHA256   domain.Hash
	Result           domain.VerificationResult
	ReusedFrom       domain.Hash
	TestedCommit     string                           `json:",omitempty"`
	TargetCommit     string                           `json:",omitempty"`
	Merge            *domain.ProbeMerge               `json:",omitempty"`
	TestedTree       string                           `json:",omitempty"`
	ScopedBase       string                           `json:",omitempty"`
	DurationMs       *int64                           `json:"duration_ms,omitempty"`
	PackageDurations map[string]int64                 `json:"package_durations,omitempty"`
	ScopedTimeout    *domain.ScopedTimeout            `json:"scoped_timeout,omitempty"`
	ReplayBasis      map[domain.ID]domain.ReplayBasis `json:",omitempty"`
	CheckReplay      *domain.CheckReplay              `json:",omitempty"`
	BatchFailure     *BatchFailure                    `json:"batch_failure,omitempty"`
}

// fingerprintReceipt receives the validated, normalized receipt.
func fingerprintReceipt(req RunReceipt) (domain.Hash, error) {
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
		DeliverySHA256: req.DeliverySHA256, RepoDeliveries: deliveries, Probes: probes, ReplayConflict: req.ReplayConflict, BatchChecked: req.BatchChecked,
		TokenParts: req.TokenParts, Tokens: req.Tokens, Cost: req.Cost, CostBasis: req.CostBasis, SessionID: req.SessionID,
		WorktreePath: req.WorktreePath, ChangedPaths: req.ChangedPaths, FileStats: req.FileStats,
		PatchIdentity: req.PatchIdentity, RepoPatchIdentities: req.RepoPatchIdentities, PatchWithheld: req.PatchWithheld, ErrorClass: req.ErrorClass,
		ErrorMessage: req.ErrorMessage, RetryAt: req.RetryAt,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", invalid("receipt cannot be encoded")
	}
	return domain.SHA256Hex(raw), nil
}

func matchReceiptFingerprint(completion domain.AuditRow, fingerprint domain.Hash) error {
	var prior domain.Hash
	var found, versioned bool
	for _, change := range completion.Detail.Changes {
		switch change.Field {
		case receiptFingerprintVersionField:
			var version int
			if err := json.Unmarshal(change.After, &version); err != nil || version != receiptFingerprintVersion {
				return store.ErrConflict
			}
			versioned = true
		case receiptFingerprintField:
			if err := json.Unmarshal(change.After, &prior); err != nil {
				return store.ErrConflict
			}
			found = true
		}
	}
	if versioned && found && prior == fingerprint {
		return nil
	}
	return store.ErrConflict
}
