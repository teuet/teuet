package domain

import (
	"fmt"
	"regexp"
)

// Handle is the human-readable name of an Objective, Key Result, or Dossier. L0 derives it once,
// at creation, from creation ordinals: O{n}, O{n}.KR{m}, O{n}.KR{m}.W{k}. An ordinal is monotonic
// within its parent scope and never reused, so a handle never changes and reordering priority only
// changes display order. Alias is an optional owner-set alternate name; the raw ID stays the key.
type Handle struct {
	Ordinal int    `json:"ordinal"`
	Handle  string `json:"handle"`
	Alias   string `json:"alias,omitempty"`
}

// NewHandle derives the handle of the ordinal-th child of parent ("" for an Objective).
// marker is "O", "KR", or "W".
func NewHandle(parent, marker string, ordinal int) Handle {
	h := fmt.Sprintf("%s%d", marker, ordinal)
	if parent != "" {
		h = parent + "." + h
	}
	return Handle{Ordinal: ordinal, Handle: h}
}

// FormerHandle is a handle an entity held before a move. It keeps resolving to the entity, and
// its ordinal stays taken under ParentID so a handle is never reissued.
type FormerHandle struct {
	Handle   string     `json:"handle"`
	Kind     EntityKind `json:"kind"`
	ID       ID         `json:"id"`
	ParentID ID         `json:"parent_id"`
	Ordinal  int        `json:"ordinal"`
}

var aliasPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{1,31}$`)

// ValidAlias reports whether s is an acceptable alias: lowercase, so it cannot collide with a
// handle, and not shaped like a generated ID.
func ValidAlias(s string) bool {
	return aliasPattern.MatchString(s) && s[:3] != "id-"
}
