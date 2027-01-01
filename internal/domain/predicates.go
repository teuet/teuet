package domain

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"time"
)

// L0ActorID is the id of the internal kernel principal (SPEC §9.2).
// Callers build Principal{ID: L0ActorID, Kind: PrincipalKernel}.
// The authorization check stays in the kernel.
const L0ActorID ID = "l0"

// IsFleetBranch reports whether a Git ref belongs to the worker namespace.
func IsFleetBranch(ref string) bool {
	return strings.HasPrefix(strings.TrimPrefix(ref, "refs/heads/"), "fleet/")
}

// FleetBranch names the branch holding a run's delivery.
func FleetBranch(dossierID, runID ID) string {
	return "fleet/" + FleetPathSegment(string(dossierID)) + "/" + FleetPathSegment(string(runID))
}

// FleetPathSegment makes an identifier safe for fleet branch and worktree paths.
func FleetPathSegment(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	s := strings.Trim(b.String(), ".")
	if s == "" {
		return "item"
	}
	return s
}

// PoolVendor returns the pool's declared vendor, or its runtime name when unset (SPEC §4.3).
func PoolVendor(p PoolSnapshot) string {
	if v := strings.TrimSpace(p.Vendor); v != "" {
		return v
	}
	return strings.TrimSpace(p.Runtime)
}

// SamePoolVendor reports whether two pools belong to the same vendor (SPEC §4.3).
func SamePoolVendor(a, b PoolSnapshot) bool {
	va, vb := PoolVendor(a), PoolVendor(b)
	return va != "" && va == vb
}

// UTC truncates t to UTC microseconds, the ledger clock (SPEC §1.3 K2).
func UTC(t time.Time) time.Time {
	return t.UTC().Truncate(time.Microsecond)
}

// Measured records a known value with basis "measured".
// asOf is stored as given; pass UTC when the clock must be canonical.
func Measured[T any](value T, asOf time.Time) Reading[T] {
	basis := BasisMeasured
	return Reading[T]{Value: &value, Freshness: &asOf, Basis: &basis}
}

// Unavailable records a missing measurement and why (SPEC §1.3 K7).
// asOf is stored as given; pass UTC when the clock must be canonical.
func Unavailable[T any](reason string, asOf time.Time) Reading[T] {
	return Reading[T]{Unavailable: reason, Freshness: &asOf}
}

// MeasuredAt records a value measured at measuredAt and flags it Stale when it is older than bound,
// as of the kernel clock asOf (SPEC §1.3 K2, K7): a measured value is not the same as a current one.
// A non-positive bound means the reading has no natural freshness bound and never goes stale.
func MeasuredAt[T any](value T, measuredAt, asOf time.Time, bound time.Duration) Reading[T] {
	r := Measured(value, measuredAt)
	r.Stale = bound > 0 && asOf.Sub(measuredAt) > bound
	return r
}

// EmptyEvidence is evidence with no audit rows and no artifact hashes.
// Both slices are non-nil.
func EmptyEvidence() Evidence {
	return Evidence{EventIDs: []ID{}, ArtifactHashes: []Hash{}}
}

// SummarizeEvidence bounds ev to a count and a digest, never the ids themselves (live-budget
// requirement 1): a first-screen view's Evidence field is always this shape. The ids stay
// available from a scoped evidence read (Queries.ViewEvidence), computed from the same ledger
// state (K4 unchanged). Digest is order-independent (sorted before hashing), so two reads of the
// same ledger state agree regardless of scan order (K2).
func SummarizeEvidence(ev Evidence) Evidence {
	events := OrderedIDs(ev.EventIDs)
	hashes := slices.Clone(ev.ArtifactHashes)
	slices.Sort(hashes)
	h := sha256.New()
	for _, id := range events {
		h.Write([]byte(id))
		h.Write([]byte{0})
	}
	for _, hash := range hashes {
		h.Write([]byte(hash))
		h.Write([]byte{0})
	}
	return Evidence{
		EventIDs:       []ID{},
		ArtifactHashes: []Hash{},
		EventCount:     len(events),
		ArtifactCount:  len(hashes),
		Digest:         Hash(hex.EncodeToString(h.Sum(nil))),
	}
}

// OrderedIDs returns a sorted copy of ids with duplicates removed.
// A nil or empty input returns a non-nil empty slice. The input is not modified.
func OrderedIDs(ids []ID) []ID {
	out := append([]ID{}, ids...)
	slices.Sort(out)
	return slices.Compact(out)
}

// ValidOID reports whether oid is a lowercase hexadecimal Git object id,
// SHA-1 (40 hex digits) or SHA-256 (64 hex digits).
func ValidOID(oid string) bool {
	if len(oid) != 40 && len(oid) != 64 {
		return false
	}
	for i := range len(oid) {
		b := oid[i]
		if (b < '0' || b > '9') && (b < 'a' || b > 'f') {
			return false
		}
	}
	return true
}

// TipRefForOID returns the ref in tips that points at oid.
// A non-HEAD ref wins over HEAD. The first non-HEAD match in tips is kept.
// The result is empty when no tip matches.
func TipRefForOID(tips []GitTip, oid string) string {
	var head bool
	for _, tip := range tips {
		if tip.OID != oid {
			continue
		}
		if tip.Ref == "HEAD" {
			head = true
			continue
		}
		return tip.Ref
	}
	if head {
		return "HEAD"
	}
	return ""
}

// MetaRole reports a coordinator, auditor, or proposer run (SPEC §6.10, §10.3).
func MetaRole(role RunRole) bool {
	return role == RunCoordinator || role == RunAuditor || role == RunProposer
}

// RunKind says what a run is for, whatever its role (SPEC §2.2).
type RunKind string

const (
	KindItem       RunKind = "item"        // works on its item; DossierID is set
	KindShadow     RunKind = "shadow"      // tries out a proposal; ShadowProposalID is set
	KindAudit      RunKind = "audit"       // audits an item or a random sample
	KindSample     RunKind = "sample"      // blind review of a closed item, outside its own review, budget and attempts
	KindRuleReview RunKind = "rule_review" // judges a rule, without an item
	KindBatchSuite RunKind = "batch_suite" // tests a branch after merges, without an item
	KindFleet      RunKind = "fleet"       // any other run without an item: coordinator, proposer
)

// Classified returns the run with its kind, which only this function tells from the other fields.
// It is called once, where a run is created, read from the store or received.
func (r Run) Classified() Run {
	r.Kind = KindFleet
	switch {
	case r.ShadowProposalID != nil:
		r.Kind = KindShadow
	case r.Role == RunAuditor:
		r.Kind = KindAudit
	case r.Role == RunReviewer && r.TriggerKind == string(TriggerRandomSample):
		r.Kind = KindSample
	case r.RuleReview() != "":
		r.Kind = KindRuleReview
	case r.DossierID != nil:
		r.Kind = KindItem
	case r.Role == RunVerifier:
		r.Kind = KindBatchSuite
	}
	return r
}

// In reports whether k is one of kinds.
func (k RunKind) In(kinds ...RunKind) bool { return slices.Contains(kinds, k) }

// RuleReviewKind is the trigger kind of the reviewer run that judges a rule (SPEC §6.5).
func RuleReviewKind(rule ID) string { return "rule_review:" + string(rule) }

// RuleReview returns the rule a reviewer run judges, or "". Such a run has no item.
func (r Run) RuleReview() ID {
	rule, ok := strings.CutPrefix(r.TriggerKind, RuleReviewKind(""))
	if !ok || r.Role != RunReviewer {
		return ""
	}
	return ID(rule)
}

// RepoBranch is one branch, a full ref, of one repository.
type RepoBranch struct {
	RepoID ID
	Branch string
}

// BatchSuiteKind is the trigger kind of the full suite on a branch (SPEC §4.11).
func BatchSuiteKind(b RepoBranch) string { return "batch_suite:" + string(b.RepoID) + ":" + b.Branch }

// ShortBatch marks a batch run that checks the combined Go changes.
func (r Run) ShortBatch() bool { return strings.HasPrefix(r.TriggerKind, "batch_suite:short:") }

func ShortBatchSuiteKind(b RepoBranch) string {
	return "batch_suite:short:" + string(b.RepoID) + ":" + b.Branch
}

// RepairBatch marks a batch run that repeats only the failed checks after their repair landed.
func (r Run) RepairBatch() bool { return strings.HasPrefix(r.TriggerKind, "batch_suite:repair:") }

func RepairBatchSuiteKind(b RepoBranch) string {
	return "batch_suite:repair:" + string(b.RepoID) + ":" + b.Branch
}

// BatchSuite returns the branch a batch run tests, or the zero value for any other run.
func (r Run) BatchSuite() RepoBranch {
	rest, ok := strings.CutPrefix(r.TriggerKind, "batch_suite:")
	rest = strings.TrimPrefix(strings.TrimPrefix(rest, "short:"), "repair:")
	id, ref, named := strings.Cut(rest, ":")
	if !ok || !named || r.Kind != KindBatchSuite {
		return RepoBranch{}
	}
	return RepoBranch{RepoID: ID(id), Branch: ref}
}

// SelfContained reports a run that gets only its brief: no checkout and no item budget.
func (r Run) SelfContained() bool { return MetaRole(r.Role) || r.Kind == KindRuleReview }

// Overhead reports a run whose cost is not the item's own work.
func (r Run) Overhead() bool { return r.SelfContained() || r.Kind.In(KindShadow, KindSample) }

// SuspendedBindings returns the suspended bindings, sorted by ref.
// Each result has its own SuspendedAt. The input is not modified.
// The result is a non-nil empty slice when none are suspended.
func SuspendedBindings(bindings []RefBinding) []RefBinding {
	suspended := []RefBinding{}
	for _, binding := range bindings {
		if !binding.Suspended() {
			continue
		}
		at := *binding.SuspendedAt
		binding.SuspendedAt = &at
		suspended = append(suspended, binding)
	}
	slices.SortFunc(suspended, func(a, b RefBinding) int { return strings.Compare(a.Ref, b.Ref) })
	return suspended
}

// TerminalState reports a dossier that has left the active lifecycle (SPEC §3).
// Confirmed and cancelled are terminal. Parked is not.
func TerminalState(state DossierState) bool {
	return state == DossierConfirmed || state == DossierCancelled
}

// EqualRepoTargets reports whether two repository target lists name the same
// repositories with the same path hints, in the same order. An item keeps its branch, so a
// branch is no difference.
func EqualRepoTargets(a, b []RepoTarget) bool {
	return slices.EqualFunc(a, b, func(x, y RepoTarget) bool {
		return x.RepoID == y.RepoID && slices.Equal(x.PathsHint, y.PathsHint)
	})
}

// SHA256Hex returns the lowercase hexadecimal SHA-256 digest of b.
func SHA256Hex(b []byte) Hash {
	sum := sha256.Sum256(b)
	return Hash(hex.EncodeToString(sum[:]))
}

// ValidDigest reports whether h is a 64-character lowercase hexadecimal SHA-256 digest.
func ValidDigest(h Hash) bool {
	return len(h) == 64 && ValidOID(string(h))
}

// JoinIDs formats ids as a comma-space separated list.
func JoinIDs(ids []ID) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = string(id)
	}
	return strings.Join(parts, ", ")
}

// FirstIDPtr returns a pointer to a copy of the first ID in ids, or nil if empty.
func FirstIDPtr(ids []ID) *ID {
	if len(ids) == 0 {
		return nil
	}
	id := ids[0]
	return &id
}

// ShellQuote wraps s in single quotes for POSIX sh, escaping embedded single quotes.
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

type recordedEventKey struct{}

// CaptureEventID attaches a receiver for the primary audit event ID recorded by a write.
func CaptureEventID(ctx context.Context, dst *ID) context.Context {
	if dst == nil {
		return ctx
	}
	return context.WithValue(ctx, recordedEventKey{}, dst)
}

// RecordEventID stores eventID into any receiver attached by CaptureEventID.
func RecordEventID(ctx context.Context, eventID ID) {
	if dst, ok := ctx.Value(recordedEventKey{}).(*ID); ok && dst != nil {
		*dst = eventID
	}
}

// NonNilSlice returns an empty slice for nil input and preserves any existing slice.
func NonNilSlice[T any](items []T) []T {
	if items == nil {
		return []T{}
	}
	return items
}
