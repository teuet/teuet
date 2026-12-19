// Package observer acquires evidence from registered repositories (SPEC §4.7, §9.8, §12.2).
package observer

import (
	"context"

	"github.com/teuet/teuet/internal/domain"
)

// Commit is an observed Git object and its scan-accepted, content-addressed envelope.
// Ref names a local ref that reaches the commit. A fleet ref is used only if no
// ordinary branch or detached primary HEAD reaches the commit.
// CandidateRefs contains sorted registered refs whose post-binding ranges contain the commit (SPEC §4.7–§4.8).
// Baseline marks a pre-registration commit whose committer timestamp precedes Repository.RetroSince
// on the repository's initial scan.
type Commit struct {
	OID           string
	Ref           string
	Artifact      domain.Artifact
	CandidateRefs []string
	Baseline      bool `json:",omitempty"`
}

// BindingAncestry reports the observer's ancestry check for one configured RefBinding
// in the scanned repository revision (SPEC §4.7–§4.8).
type BindingAncestry struct {
	Ref              string
	BaseOID          string
	TipOID           string
	AnchorIsAncestor bool
}

// Scan is the complete result of scanning a single repository revision. The checkpoint
// is eligible to advance only after every commit here is ingested (SPEC §4.7, §11.2).
type Scan struct {
	RepoID   domain.ID
	BaseRev  domain.Revision
	Tips     []domain.GitTip
	Commits  []Commit
	Bindings []BindingAncestry
}

// Observer scans a registered local Git repository and reports evidence without writing the ledger (SPEC §4.7, §12.2).
type Observer interface {
	Discover(ctx context.Context, path string) (root string, err error)
	// ResolveRef accepts HEAD or a full refs/heads/ name and returns an empty OID for an unborn local ref.
	ResolveRef(ctx context.Context, root, ref string) (oid string, err error)
	Scan(ctx context.Context, repo domain.Repository) (Scan, error)
}

// NewGit creates a local Git observer with a filesystem CAS for sanitized commit envelopes (SPEC §9.5, §11.3).
func NewGit(casRoot string) Observer {
	return &gitObserver{casRoot: casRoot}
}
