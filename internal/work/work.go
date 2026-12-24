// Package work implements L0 observation intake (SPEC §4.7).
package work

import (
	"context"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/observer"
	"github.com/teuet/teuet/internal/store"
)

// retroWindow is how far before its registration a repository's history counts by default (SPEC §4.7).
const retroWindow = 7 * 24 * time.Hour

// RegisterRequest configures repository registration and its retro-registration window (SPEC §4.7).
// With Since, SinceDuration, and All all zero/false, L0 defaults to a window of retroWindow (7d)
// before the registration timestamp.
type RegisterRequest struct {
	Root          string
	Since         *time.Time
	SinceDuration *time.Duration
	All           bool
	Targets       []domain.PublicationTarget // set by the kernel: nil keeps the list, empty clears it
}

// BindRequest authorizes post-anchor commits on a ref to attach to the dossier's current intent.
// Root and Git anchor discovery use the Observer boundary (SPEC §4.7).
type BindRequest struct {
	RepoID    domain.ID
	RepoRev   domain.Revision
	Ref       string
	BaseOID   string
	DossierID domain.ID
	BaseRev   domain.Revision
}

// Lifecycle runs shared dossier rules inside the caller's transaction (SPEC §1.3 K3, §3.2).
// TryDeliverObserved leaves valid but currently ineligible evidence linked for later reconciliation.
type Lifecycle interface {
	TryDeliverObserved(context.Context, store.Tx, domain.Principal, domain.ArtifactLink, time.Time) error
}

// Processor is called by L0 within its command transaction. The caller supplies a single
// timestamp and rolls back on error (SPEC §4.7).
type Processor interface {
	RegisterWithOptions(context.Context, store.Tx, domain.Principal, RegisterRequest, time.Time) (domain.Repository, error)
	Bind(context.Context, store.Tx, domain.Principal, BindRequest, time.Time) (domain.Repository, error)
	Ingest(context.Context, store.Tx, Lifecycle, observer.Scan, time.Time) error
}

// New constructs the deterministic L0 intake processor (SPEC §1.3 K2, §4.7).
func New(ids domain.IDGenerator) Processor {
	return processor{ids: ids}
}
