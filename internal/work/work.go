// Package work implements L0 observation intake and claiming (SPEC §4.7–§4.8).
package work

import (
	"context"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/observer"
	"github.com/teuet/teuet/internal/store"
)

// UnclaimedTTL is the default time from ledger first sighting to expiry (SPEC §4.8, Appendix A).
const UnclaimedTTL = 7 * 24 * time.Hour

// RegisterRequest configures repository registration and its retro-registration window (SPEC §4.7–§4.8).
// With Since, SinceDuration, and All all zero/false, L0 defaults to a window of UnclaimedTTL (7d)
// before the registration timestamp.
type RegisterRequest struct {
	Root          string
	Since         *time.Time
	SinceDuration *time.Duration
	All           bool
	Targets       []domain.PublicationTarget // set by the kernel: nil keeps the list, empty clears it
}

// BindRequest authorizes post-anchor commits on a ref to attach to the dossier's current intent.
// Root and Git anchor discovery use the Observer boundary (SPEC §4.7–§4.8).
type BindRequest struct {
	RepoID    domain.ID
	RepoRev   domain.Revision
	Ref       string
	BaseOID   string
	DossierID domain.ID
	BaseRev   domain.Revision
}

// ClaimRequest selects exactly one target. BaseRev is required with DossierID.
// A new dossier is created as light, with planning and ownership from NewDossier.
// IdempotencyKey is an optional actor-scoped replay key (SPEC §3.2 T1, §4.8).
type ClaimRequest struct {
	ItemID         domain.ID
	DossierID      *domain.ID
	BaseRev        *domain.Revision
	NewDossier     *domain.DossierDraft
	IdempotencyKey string `json:",omitempty"`
}

// ClaimResult returns the final work item and destination dossier of an atomic claim (SPEC §4.8).
type ClaimResult struct {
	Item    domain.UnclaimedWork `json:"item"`
	Dossier domain.Dossier       `json:"dossier"`
}

// ClaimRefRequest claims all currently open, unexpired unclaimed items observed on Ref into one
// existing dossier or one newly created light dossier in a single L0 transaction (SPEC §4.8).
// RepoID is optional when only one registered repository has matching open items on Ref.
type ClaimRefRequest struct {
	RepoID         *domain.ID
	Ref            string
	DossierID      *domain.ID
	BaseRev        *domain.Revision
	NewDossier     *domain.DossierDraft
	IdempotencyKey string `json:",omitempty"`
}

// ClaimRefResult returns all claimed items and the destination dossier of an atomic ref claim (SPEC §4.8).
type ClaimRefResult struct {
	Ref     string
	Items   []domain.UnclaimedWork
	Dossier domain.Dossier
}

// Lifecycle runs shared dossier rules inside the caller's transaction (SPEC §1.3 K3, §3.2).
// TryDeliverObserved leaves valid but currently ineligible evidence linked for later reconciliation.
type Lifecycle interface {
	CreateObservedDossier(context.Context, store.Tx, domain.Principal, domain.DossierDraft, time.Time) (domain.Dossier, error)
	TryDeliverObserved(context.Context, store.Tx, domain.Principal, domain.ArtifactLink, time.Time) error
}

// Processor is called by L0 within its command transaction. The caller supplies a single
// timestamp and rolls back on error. Expire performs the seven-day sweep (SPEC §4.8).
type Processor interface {
	RegisterWithOptions(context.Context, store.Tx, domain.Principal, RegisterRequest, time.Time) (domain.Repository, error)
	Bind(context.Context, store.Tx, domain.Principal, BindRequest, time.Time) (domain.Repository, error)
	Ingest(context.Context, store.Tx, Lifecycle, observer.Scan, time.Time) error
	Claim(context.Context, store.Tx, Lifecycle, domain.Principal, ClaimRequest, time.Time) (ClaimResult, error)
	ClaimRef(context.Context, store.Tx, Lifecycle, domain.Principal, ClaimRefRequest, time.Time) (ClaimRefResult, error)
	Expire(context.Context, store.Tx, time.Time) error
}

// New constructs the deterministic L0 intake processor (SPEC §1.3 K2, §4.8).
func New(ids domain.IDGenerator) Processor {
	return processor{ids: ids}
}
