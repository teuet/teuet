// Package domain defines the ledger records, event vocabulary, and read models (SPEC §2, §14.2).
package domain

import "time"

// ID is an opaque identifier (SPEC §0.2).
type ID string

// Revision is a monotonic counter used for optimistic updates (SPEC §2.1, §7.1).
type Revision int64

// Hash is a lowercase hexadecimal SHA-256 digest (SPEC §0.2, §2.3).
type Hash string

// PrincipalKind identifies an authenticated capability or an internal L0 actor (SPEC §9.2).
type PrincipalKind string

const (
	PrincipalHuman  PrincipalKind = "human"
	PrincipalL3     PrincipalKind = "l3"
	PrincipalRun    PrincipalKind = "run"
	PrincipalNode   PrincipalKind = "node"
	PrincipalKernel PrincipalKind = "kernel"
	// PrincipalViewer is a read-only demo credential (SPEC §9.2): it can authenticate
	// and read the allowlisted view routes but holds no write or export capability.
	PrincipalViewer PrincipalKind = "viewer"
)

// Principal identifies the actor after authentication. It contains no credentials (SPEC §9.1–§9.2).
// A supervisor has the ID of its member, so only Kind tells the two apart.
type Principal struct {
	ID   ID            `json:"id"`
	Kind PrincipalKind `json:"kind"`
}

// String names p in a text, where a supervisor must not read like its member.
func (p Principal) String() string {
	if p.Kind == PrincipalL3 {
		return string(p.ID) + " (supervisor)"
	}
	return string(p.ID)
}

// Clock supplies UTC command time for reproducible decisions (SPEC §1.3 K2).
type Clock interface {
	Now() time.Time
}

// IDGenerator supplies unique opaque ledger IDs (SPEC §0.2 and §1.3 K2).
type IDGenerator interface {
	NewID() ID
}

// TimeRange selects a half-open UTC interval [From, To). A zero bound is unbounded (SPEC §13.1).
type TimeRange struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}
