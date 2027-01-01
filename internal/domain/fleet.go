package domain

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ModelTier names a coarse model capability tier used by routing and budget downgrades (SPEC §4.3, §10.3).
type ModelTier string

const (
	TierLow    ModelTier = "low"
	TierMid    ModelTier = "mid"
	TierHigh   ModelTier = "high"
	TierStrong ModelTier = "strong"
)

// RoutingTiers returns the four tier floors, from lowest to highest.
func RoutingTiers() [4]ModelTier {
	return [...]ModelTier{TierLow, TierMid, TierHigh, TierStrong}
}

func (t ModelTier) Valid() bool {
	tiers := RoutingTiers()
	return slices.Contains(tiers[:], t)
}

// EffortProfile declares a named effort with its own tier and optional cost.
type EffortProfile struct {
	Name string    `json:"name"`
	Tier ModelTier `json:"tier,omitempty"`
	Cost *float64  `json:"cost,omitempty"`
}

// MarshalJSON renders a profile with no Tier or Cost override as a plain string, so a
// declaration that never uses per-effort overrides round-trips exactly as it did before this
// type existed.
func (p EffortProfile) MarshalJSON() ([]byte, error) {
	if p.Tier == "" && p.Cost == nil {
		return json.Marshal(p.Name)
	}
	type alias EffortProfile
	return json.Marshal(alias(p))
}

// UnmarshalJSON accepts either a plain effort name (today's meaning) or an object carrying its
// own Tier and/or Cost override (SPEC §4.3 requirement 1).
func (p *EffortProfile) UnmarshalJSON(data []byte) error {
	var name string
	if err := json.Unmarshal(data, &name); err == nil {
		*p = EffortProfile{Name: name}
		return nil
	}
	type alias EffortProfile
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*p = EffortProfile(a)
	return nil
}

// ModelCapability declares the routing capabilities of one model served by a pool (SPEC §4.3, §8.1).
// Fields other than Name are optional: an empty Tier defaults to mid. Cost is
// the owner's own relative scale for this model — a subscription drain multiplier or an API
// price, the owner's choice — carried through to L0 unchanged; the harness never looks up or
// compares it against any built-in price (SPEC §4.3).
type ModelCapability struct {
	Name    string          `json:"name"`
	Tier    ModelTier       `json:"tier,omitempty"`
	Efforts []EffortProfile `json:"efforts,omitempty"`
	Tags    []string        `json:"tags,omitempty"`
	Cost    *float64        `json:"cost,omitempty"`
	Price   *ModelPrice     `json:"price,omitempty"`
}

// ModelPrice is the public list price in US dollars per million tokens. Without CacheWrite,
// an estimate prices cache writes as input and says so.
type ModelPrice struct {
	Input      float64  `json:"input"`
	CacheWrite *float64 `json:"cache_write,omitempty"`
	CacheRead  float64  `json:"cache_read"`
	Output     float64  `json:"output"`
}

func (p ModelPrice) Equal(q ModelPrice) bool {
	sameWrite := p.CacheWrite == q.CacheWrite || p.CacheWrite != nil && q.CacheWrite != nil && *p.CacheWrite == *q.CacheWrite
	return sameWrite && p.Input == q.Input && p.CacheRead == q.CacheRead && p.Output == q.Output
}

func (p *ModelPrice) UnmarshalJSON(data []byte) error {
	var raw struct {
		Input      *float64 `json:"input"`
		CacheWrite *float64 `json:"cache_write"`
		CacheRead  *float64 `json:"cache_read"`
		Output     *float64 `json:"output"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw.Input == nil || raw.CacheRead == nil || raw.Output == nil {
		return fmt.Errorf("model price requires input, cache_read and output")
	}
	*p = ModelPrice{Input: *raw.Input, CacheWrite: raw.CacheWrite, CacheRead: *raw.CacheRead, Output: *raw.Output}
	return nil
}

// EffortTierCost resolves the effort tier and falls back to the model's cost.
func (c ModelCapability) EffortTierCost(p EffortProfile) (ModelTier, *float64) {
	cost := p.Cost
	if cost == nil {
		cost = c.Cost
	}
	if p.Tier == "" {
		return TierLow, cost
	}
	return p.Tier, cost
}

// CloneModelCapabilities returns a deep copy of caps.
func CloneModelCapabilities(caps []ModelCapability) []ModelCapability {
	if len(caps) == 0 {
		return nil
	}
	out := make([]ModelCapability, len(caps))
	for i, c := range caps {
		var efforts []EffortProfile
		if len(c.Efforts) > 0 {
			efforts = make([]EffortProfile, len(c.Efforts))
			for j, e := range c.Efforts {
				cost := e.Cost
				if cost != nil {
					v := *cost
					cost = &v
				}
				efforts[j] = EffortProfile{Name: e.Name, Tier: e.Tier, Cost: cost}
			}
		}
		c.Efforts = efforts
		c.Tags = slices.Clone(c.Tags)
		if c.Cost != nil {
			c.Cost = new(*c.Cost)
		}
		if c.Price != nil {
			c.Price = new(*c.Price)
			if c.Price.CacheWrite != nil {
				c.Price.CacheWrite = new(*c.Price.CacheWrite)
			}
		}
		out[i] = c
	}
	return out
}

// NormalizeModelCapability trims and validates one declared model capability.
func NormalizeModelCapability(c ModelCapability) (ModelCapability, error) {
	c.Name = strings.TrimSpace(c.Name)
	if c.Name == "" {
		return ModelCapability{}, fmt.Errorf("model capability requires a non-empty name")
	}
	c.Tier = ModelTier(strings.ToLower(strings.TrimSpace(string(c.Tier))))
	if c.Tier != "" && !c.Tier.Valid() {
		return ModelCapability{}, fmt.Errorf("model %q has unknown tier %q", c.Name, c.Tier)
	}
	if c.Cost != nil && *c.Cost < 0 {
		return ModelCapability{}, fmt.Errorf("model %q has negative cost %v", c.Name, *c.Cost)
	}
	if p := c.Price; p != nil {
		amounts := []float64{p.Input, p.CacheRead, p.Output}
		if p.CacheWrite != nil {
			amounts = append(amounts, *p.CacheWrite)
		}
		for _, amount := range amounts {
			if !(amount >= 0) || math.IsInf(amount, 0) {
				return ModelCapability{}, fmt.Errorf("model %q requires finite non-negative prices", c.Name)
			}
		}
	}
	if len(c.Efforts) > 0 {
		seen := make(map[string]struct{}, len(c.Efforts))
		efforts := make([]EffortProfile, 0, len(c.Efforts))
		for _, raw := range c.Efforts {
			e := raw
			e.Name = strings.ToLower(strings.TrimSpace(e.Name))
			if e.Name == "" {
				return ModelCapability{}, fmt.Errorf("model %q has empty effort", c.Name)
			}
			e.Tier = ModelTier(strings.ToLower(strings.TrimSpace(string(e.Tier))))
			if e.Tier != "" && !e.Tier.Valid() {
				return ModelCapability{}, fmt.Errorf("model %q effort %q has unknown tier %q", c.Name, e.Name, e.Tier)
			}
			if e.Cost != nil && *e.Cost < 0 {
				return ModelCapability{}, fmt.Errorf("model %q effort %q has negative cost %v", c.Name, e.Name, *e.Cost)
			}
			if _, dup := seen[e.Name]; dup {
				continue
			}
			seen[e.Name] = struct{}{}
			efforts = append(efforts, e)
		}
		c.Efforts = efforts
	} else {
		c.Efforts = nil
	}
	if len(c.Tags) > 0 {
		tags := make([]string, 0, len(c.Tags))
		for _, raw := range c.Tags {
			tag := strings.ToLower(strings.TrimSpace(raw))
			if tag == "" {
				return ModelCapability{}, fmt.Errorf("model %q has empty tag", c.Name)
			}
			tags = append(tags, tag)
		}
		slices.Sort(tags)
		c.Tags = slices.Compact(tags)
	} else {
		c.Tags = nil
	}
	return c, nil
}

// QuotaSharing declares whether a node's credentials serve only its owner or a shared team pool (SPEC §9.3).
type QuotaSharing string

const (
	QuotaOwnOnly  QuotaSharing = "own_only"
	QuotaTeamPool QuotaSharing = "team_pool"
)

// Node is a pull-only execution host and its capability declarations (SPEC §8.3, §9.2–§9.3).
// Heartbeats are stored outside this audited row. TokenHash holds only a one-way SHA-256 digest (SPEC §1.3 K5).
type Node struct {
	ID           ID           `json:"id"`
	Rev          Revision     `json:"rev"`
	Owner        ID           `json:"owner"`
	TokenHash    Hash         `json:"-"`
	AcceptFrom   []ID         `json:"accept_from,omitempty"`
	Repos        []ID         `json:"repos,omitempty"`
	Runtimes     []string     `json:"runtimes,omitempty"`
	Capabilities []string     `json:"capabilities,omitempty"`
	QuotaSharing QuotaSharing `json:"quota_sharing"`
	RegisteredAt time.Time    `json:"registered_at"`
	LostAt       *time.Time   `json:"lost_at,omitempty"`
}

// Keep role-specific reasons in the capacity string understood by older servers.
const (
	ReviewCapacitySeparator = " · reviews: "
	CheckCapacitySeparator  = " · checks: "
)

// NodeCapacity reports room beyond the runs the process already counts.
type NodeCapacity struct {
	NamedResources     map[string]NamedResourceStatus `json:"named_resources,omitempty"`
	Active             int                            `json:"active"`
	More               int                            `json:"more"`
	ReviewMore         *int                           `json:"review_more,omitempty"` // review room when it differs from worker room
	Verifying          int                            `json:"verifying"`
	Verifiers          int                            `json:"verifiers"`
	CheckMemoryLimited bool                           `json:"check_memory_limited,omitempty"`
	Reason             string                         `json:"reason"`
	Memory             string                         `json:"memory,omitempty"`

	ByRepo map[ID]NodeCapacity `json:"by_repo,omitempty"`
	ByRole map[RunRole]int     `json:"by_role,omitempty"`
	// Checking names the runtimes whose first check has not ended.
	Checking []string `json:"checking,omitempty"`
}

// ModelRoom reports room for another model run of the given role.
func (c NodeCapacity) ModelRoom(role RunRole) int {
	if more, ok := c.ByRole[role]; ok {
		return more
	}
	if role != RunWorker && role != "" && c.ReviewMore != nil {
		return *c.ReviewMore
	}
	return c.More
}

// NodeHeartbeat records the latest kernel-clock heartbeat for one node outside the audit log (SPEC §8.3).
type NodeHeartbeat struct {
	Capacity   *NodeCapacity `json:"capacity,omitempty"`
	NodeID     ID            `json:"node_id"`
	LastSeenAt time.Time     `json:"last_seen_at"`
	// Build is the build the node last reported; BuildChangedAt is when it last differed (nil when unreported).
	Build          string     `json:"build,omitempty"`
	BuildChangedAt *time.Time `json:"build_changed_at,omitempty"`
	// Instance is a random id generated once per `node run` process (SPEC §8.3, §9.3): it changes
	// across a restart (including a rolling drain -> exit -> new instance) but not across the
	// heartbeats of one running process. Draining is that instance's current drain state
	// (nodeagent Draining()); a node's final heartbeat before going quiet sets it true, which is
	// how the kernel tells an orderly shutdown's node.lost from a crash's (§5.1 node_lost), and how
	// it tells a normal upgrade overlap (one draining instance alongside a fresh one) from two live
	// instances racing the same node ID (§5.1 node_duplicate).
	Instance string `json:"instance,omitempty"`
	Draining bool   `json:"draining,omitempty"`
	// A separate hosted service can share the worker's node ID.
	HostInstance string    `json:"-"`
	HostSeenAt   time.Time `json:"-"`
	// SupersededInstance is the Instance this row's current Instance most recently replaced
	// without that prior instance draining (SPEC §5.1 node_duplicate): a plain restart's best
	// guess at "the instance that might still be alive". It clears to "" on a draining transfer
	// (the normal upgrade overlap, never a duplicate) but otherwise persists across resolution,
	// so the same two instances alternating again is still recognized as one. SupersededSince
	// records when that non-draining overlap first began and stays fixed while the same two
	// instances alternate, so node_duplicate counts from the start of the overlap.
	// InstanceChangedAt is when Instance last differed from the previous heartbeat's.
	SupersededInstance string    `json:"superseded_instance,omitempty"`
	SupersededSince    time.Time `json:"superseded_since,omitempty"`
	InstanceChangedAt  time.Time `json:"instance_changed_at,omitempty"`
	// Version is the node's own self-reported release version (e.g. "v0.2.0"), distinct from
	// Build (its VCS revision): the one a self-upgrade target compares against (SPEC
	// requirement 1, 3). Empty on a node too old to report it.
	Version string `json:"version,omitempty"`
	// UpgradePolicy is this node's self-upgrade posture, in the form nodeagent.UpgradePolicy
	// renders ("auto", "notify", or "pinned <ver>"), as last reported (SPEC requirement 2, 3).
	UpgradePolicy string `json:"upgrade_policy,omitempty"`
}

// NodeUpgradeTarget returns the advertised release when both builds have known,
// different versions. The node's policy governs automatic action separately.
func NodeUpgradeTarget(running, target string) string {
	if running == "" || running == "dev" || target == "dev" || running == target {
		return ""
	}
	return target
}

// NodeUpgradeCommand returns the manual upgrade command when both builds have known,
// different versions, or empty otherwise.
func NodeUpgradeCommand(running, target string) string {
	target = NodeUpgradeTarget(running, target)
	if target == "" {
		return ""
	}
	return "teuet node upgrade --to " + target
}

// NodeUpgradeReport carries one heartbeat's self-upgrade facts for a node (SPEC requirement
// 1-4): its own running version and policy, and, at most once per event, that an upgrade is
// available under a notify policy or that an attempted auto-upgrade failed.
type NodeUpgradeReport struct {
	// Version is this node's own currently running release version.
	Version string `json:"version"`
	// Policy is this node's self-upgrade posture, rendered the same way
	// nodeagent.UpgradePolicy.String() does.
	Policy string `json:"policy"`
	// Available is set to the target version when, under a notify policy, this node is
	// behind it this heartbeat (requirement 2): L0 raises an owner-facing attention item.
	Available string `json:"available,omitempty"`
	// RollbackReason carries a safe failure reason for the existing owner attention item.
	RollbackReason string `json:"rollback_reason,omitempty"`
	// A host running without tmux requires a manual upgrade and restart.
	HostWithoutTmux bool `json:"host_without_tmux,omitempty"`
}

// L3Heartbeat records when a member's supervisor last made an authenticated API call, including
// `l3 wait`, on the kernel clock and outside the audit log (SPEC §7.4, §7.6, §7.8).
type L3Heartbeat struct {
	MemberID   ID
	LastSeenAt time.Time
}

// LeaseHeartbeat identifies one active run lease renewed by a node heartbeat (SPEC §8.3).
// LastEventAt is the node-clock time of the last observed activity for this lease
// (adapter events, verifier output, or worker process CPU activity), or zero if none.
// L0 normalizes it to the kernel clock offset before storing it on the run (SPEC §8.3, §5.1 run_silent).
type LeaseHeartbeat struct {
	RunID       ID        `json:"run_id"`
	LeaseEpoch  int64     `json:"lease_epoch"`
	LastEventAt time.Time `json:"last_event_at,omitempty"`
	// SessionID is the adapter's runtime session id for this lease, once the node has seen
	// it (empty until then). L0 records it on the run's first heartbeat that carries it,
	// even though the run may later be revoked or crash before any receipt arrives, so a
	// steer, rework, or wall/lease-loss resume hint can still copy it forward (SPEC §8.3).
	SessionID string `json:"session_id,omitempty"`
	// ProcessGone reports that the runtime process of a worker run no longer lives.
	ProcessGone bool            `json:"process_gone,omitempty"`
	Checks      []CheckProgress `json:"checks,omitempty"`
}

// CheckProgress describes a command still running under a verifier or merge lease.
type CheckProgress struct {
	ID       ID        `json:"id"`
	Since    time.Time `json:"since"`
	LastLine string    `json:"last_line,omitempty"`
}

const (
	L3Hosted = "hosted"
	L3Manual = "manual"
	L3Paused = "paused"
)

// HostedL3Lease is the sole selection and writer fence for a member (SPEC §7.8).
// A hosted selection has no node until a host pulls it. ProofHash stays in the store.
type HostedL3Lease struct {
	Mode      string    `json:"mode"`
	Runtime   string    `json:"runtime"`
	Instance  string    `json:"-"`
	ProofHash Hash      `json:"-"`
	MemberID  ID        `json:"member_id"`
	NodeID    ID        `json:"node_id"`
	Epoch     int64     `json:"epoch"`
	ExpiresAt time.Time `json:"expires_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// Problem is what the live host reports in HostedL3Heartbeat. Only the status sets it.
	Problem string `json:"problem,omitempty"`
	// Waiting says since when a live session waits for a person. Only the status sets it.
	Waiting string `json:"waiting,omitempty"`
}

// L3AttentionKind names why a hosted L3 session is paused waiting for a human (SPEC §7.8, attention signal). Only two kinds exist: a permission/tool approval prompt or a
// direct input prompt.
type L3AttentionKind string

const (
	L3AttentionAwaitingApproval L3AttentionKind = "awaiting_approval"
	L3AttentionAwaitingInput    L3AttentionKind = "awaiting_input"
)

// Valid reports whether k is one of the declared hosted-L3 attention kinds.
func (k L3AttentionKind) Valid() bool {
	return k == L3AttentionAwaitingApproval || k == L3AttentionAwaitingInput
}

// HostedL3Heartbeat records the hosting node's liveness facts for one member's hosted L3
// session outside the audit log, the same unaudited shape as NodeHeartbeat (SPEC §7.8).
// It is the only bookkeeping the restart/backoff/P0 behavior needs beyond HostedL3Lease:
// no new top-level entity. SessionID is the hosting tmux session name (`teuet-l3-<member>`)
// once started and is preserved across reports carrying none. RestartCount is consecutive
// failed restart attempts since the session last came up clean; NextRestartAt is the
// earliest time the node may try the next restart (5 min, doubling, capped at 60 min).
// Unavailable carries a reason when liveness cannot be shown as current (K7), e.g.
// "exited" or "restart_failed".
// AttentionKind and AttentionSince record when the session began waiting on a permission or
// input prompt so L0 can open a single P1 authorization Ask after 5 min and close it once
// activity resumes. The session's own last wake is not duplicated here: the hosted L3
// authenticates `teuet l3 wait` as that member's L3 principal exactly like any L3 session, so
// L3Heartbeat already has it.
type HostedL3Heartbeat struct {
	MemberID       ID              `json:"member_id"`
	NodeID         ID              `json:"node_id"`
	Epoch          int64           `json:"epoch"`
	SessionID      string          `json:"session_id,omitempty"`
	StartedAt      time.Time       `json:"started_at,omitempty"`
	LastSeenAt     time.Time       `json:"last_seen_at"` // stands still while the host is deaf
	RestartCount   int             `json:"restart_count"`
	NextRestartAt  time.Time       `json:"next_restart_at,omitempty"`
	Unavailable    string          `json:"unavailable,omitempty"`
	AttentionKind  L3AttentionKind `json:"attention_kind,omitempty"`
	AttentionSince time.Time       `json:"attention_since,omitempty"`
	// LastRotatedAt is the kernel-clock time of this session's most recent orderly context
	// rotation (soft or hard), zero until the first one (SPEC §7.8, requirement 3).
	LastRotatedAt time.Time `json:"last_rotated_at,omitempty"`
	// ContextLeftPct is the hosting node's latest self-reported context-left percentage
	// (0-100) for this session, nil when unavailable (SPEC §7.8, requirement 4; K7: unavailable
	// is carried with a reason, never guessed).
	ContextLeftPct *float64 `json:"context_left_pct,omitempty"`
	// ContextUnavailableReason names why ContextLeftPct is nil (e.g. "transcript_unavailable",
	// "unknown_context_window"), empty whenever a percentage is available (SPEC §7.8, requirement 4).
	ContextUnavailableReason string `json:"context_unavailable_reason,omitempty"`
	// Problem is why no session is up, came up without its brief or hears nothing, in the words of its host.
	Problem string `json:"problem,omitempty"`
	// Usage holds the last token reading of each reported session, the start of the next increase.
	Usage []HostedUsageReading `json:"usage,omitempty"`
}

// HostedUsageReading is a measured token reading and when L0 last got it.
type HostedUsageReading struct {
	HostedTokenUsage
	At time.Time `json:"at"`
}

// HostedL3Report is a node's per-heartbeat fact about the member's L3 session it is
// currently hosting (SPEC §7.8). SessionID is the tmux/process session the
// node is tracking, once known. Exited is the node's own OS-level observation that the
// session's process/tmux window is gone since its last heartbeat. RestartAttempted and
// RestartOK report a fresh restart attempt the node made this heartbeat and whether it came
// back alive; the node decides when to attempt one on its own local backoff clock
// (pull-only, K1: L0 never pushes a restart command to a node) and simply reports the
// outcome so the restart counter, next backoff deadline, and the P0 after repeated failures
// stay centrally recorded by L0.
//
// Rotated reports that the node, this heartbeat, ended an idle session whose context-left
// percentage had fallen to or below the rotation threshold and started a fresh one in its
// place (SPEC §7.8, context rotation). The node reads context-left from the
// adapter's own usage report mapped against the model's context window; an unknown window
// reports unavailable rather than a guess (K7), and the node never rotates mid-turn, only
// while idle in `teuet l3 wait`. A rotation is an orderly hosting-lease event under the same
// epoch, not a crash: unlike RestartAttempted, it never advances the restart counter or
// counts toward the repeated-failure P0.
//
// AttentionKind, when non-empty, forwards the session's attention signal (from its
// notification hook or recent pane-tail classification) to L0 without answering the prompt.
// An alive report with empty AttentionKind signals activity, clearing any pending wait.
type HostedTokenUsage struct {
	TokenParts
	Session     string `json:"session"`
	Model       string `json:"model,omitempty"`
	Tokens      *int64 `json:"tokens,omitempty"`
	Final       bool   `json:"final,omitempty"`
	Unavailable string `json:"unavailable,omitempty"`
	// StartedWhileHosted compares the transcript's start with the host's start.
	// Nil means the host could not establish the order.
	StartedWhileHosted *bool `json:"started_while_hosted,omitempty"`
	// Item is set by L0 on a recorded increase whose ground is one item (SPEC §7.8).
	Item ID `json:"item,omitempty"`
}

type HostedL3Report struct {
	Usage            []HostedTokenUsage `json:"usage,omitempty"`
	MemberID         ID                 `json:"member_id"`
	Epoch            int64              `json:"epoch"`
	SessionID        string             `json:"session_id,omitempty"`
	Exited           bool               `json:"exited,omitempty"`
	RestartAttempted bool               `json:"restart_attempted,omitempty"`
	RestartOK        bool               `json:"restart_ok,omitempty"`
	Rotated          bool               `json:"rotated,omitempty"`
	AttentionKind    L3AttentionKind    `json:"attention_kind,omitempty"`
	// ContextLeftPct and ContextUnavailableReason forward this heartbeat's context-left
	// reading from the hosting node's runtime adapter, or why none is available (SPEC §7.8,
	// requirement 4; K7).
	ContextLeftPct           *float64 `json:"context_left_pct,omitempty"`
	ContextUnavailableReason string   `json:"context_unavailable_reason,omitempty"`
	// Problem is why no session is up, came up without its brief or hears nothing; empty once repaired.
	Problem string `json:"problem,omitempty"`
}

// HostL3Deaf begins the Problem of a host whose program cannot read the server's newer contract.
const HostL3Deaf = "the host cannot read the server"

// Deaf reports whether no news reaches the hosted session.
func (r HostedL3Report) Deaf() bool { return strings.HasPrefix(r.Problem, HostL3Deaf) }

// L3Journal is one versioned journal artifact a member's L3 records for its own successor
// session (SPEC §7.8, requirement 1): status against goals, ordered todos, decisions and
// owner directions, and lessons, carried as the author's own structured text. L0 only stores
// and versions it — one more per-member fact alongside HostedL3Lease/HostedL3Heartbeat, not a
// new domain entity. Versions are append-only per member (the next version is always the
// prior latest's + 1, never edited in place); Ready marks it fit to rotate onto, the gate the
// soft-rotation handshake waits for (requirement 3).
type L3Journal struct {
	MemberID  ID        `json:"member_id"`
	Version   int       `json:"version"`
	Content   string    `json:"content"`
	Ready     bool      `json:"ready"`
	CreatedAt time.Time `json:"created_at"`
	CreatedBy Principal `json:"created_by"`
}

// CircuitState is the breaker state of a credential pool (SPEC §8.1, §8.5).
type CircuitState string

const (
	CircuitClosed CircuitState = "closed"
	CircuitOpen   CircuitState = "open"
)

// QuotaReading describes one named window as measured by the vendor.
type QuotaReading struct {
	Name             string     `json:"name"`
	RemainingPercent *float64   `json:"remaining_percent,omitempty"`
	ResetsAt         *time.Time `json:"resets_at,omitempty"`
	Informational    bool       `json:"informational,omitempty"`
	Governing        bool       `json:"governing,omitempty"`
}

type QuotaWindow struct {
	Windows     []QuotaReading `json:"windows,omitempty"`
	Window      string         `json:"window,omitempty"`
	ResetsAt    *time.Time     `json:"resets_at,omitempty"`
	QuotaFamily string         `json:"quota_family,omitempty"`
	// Display metadata. Routing uses the adjusted readings on PoolSnapshot.
	ActualRemainingPercent *float64 `json:"actual_remaining_percent,omitempty"`
	ReservePercent         *float64 `json:"reserve_percent,omitempty"`
}

// PoolSnapshot is the kernel-stored health and quota posture of one credential pool (SPEC §8.1, §8.5, §9.1).
type PoolSnapshot struct {
	QuotaWindow
	ID                ID                `json:"id"`
	NodeID            ID                `json:"node_id"`
	Runtime           string            `json:"runtime"`
	Vendor            string            `json:"vendor,omitempty"`
	Models            []string          `json:"models"`
	ModelCapabilities []ModelCapability `json:"model_capabilities,omitempty"`
	AllowedRepos      []ID              `json:"allowed_repos"`
	Circuit           CircuitState      `json:"circuit"`
	IncidentID        ID                `json:"incident_id,omitempty"`
	RetryAt           *time.Time        `json:"retry_at,omitempty"`
	RemainingUnits    Reading[int]      `json:"remaining_units"`
	RemainingFraction Reading[float64]  `json:"remaining_fraction"`
	LastProbeAt       *time.Time        `json:"last_probe_at,omitempty"`
	ProbeOK           *bool             `json:"probe_ok,omitempty"`
	UpdatedAt         time.Time         `json:"updated_at"`
	// Unavailable is a reason code set when the node no longer serves this pool's
	// runtime (e.g. "runtime_not_served"). Routing never selects a pool while this is
	// set, independent of the node's own declared Runtimes, which a restart can leave
	// stale (SPEC §4.3, §8.3, §9.3).
	Unavailable string `json:"unavailable,omitempty"`
	// InstructionSurfaceDigest is the probed adapter's own reported digest (plugin.Handshake)
	// of the node owner's user-level instruction surface (global instructions, memory,
	// skills, hooks, MCP servers) it would load outside the project, so a team-pool node's
	// personal config drift is visible next to the pool's other reported facts without the
	// node ever uploading file contents (SPEC §8.1, §9.1, §12.2; dossier
	// id-CL3YPEOZX3ADR7KV5NA67HHPIN). Empty means the adapter reported none.
	InstructionSurfaceDigest string     `json:"instruction_surface_digest,omitempty"`
	EffortInModel            bool       `json:"effort_in_model,omitempty"`
	DeclarationsAt           *time.Time `json:"declarations_at,omitempty"`
}

// ModelCostsIncomplete reports whether any model lacks a declared cost.
func (p PoolSnapshot) ModelCostsIncomplete() bool {
	names := make(map[string]struct{}, len(p.Models))
	for _, m := range p.Models {
		if name := strings.TrimSpace(m); name != "" {
			names[name] = struct{}{}
		}
	}
	costed := make(map[string]struct{}, len(p.ModelCapabilities))
	for _, c := range p.ModelCapabilities {
		name := strings.TrimSpace(c.Name)
		if name == "" {
			continue
		}
		names[name] = struct{}{}
		if c.Cost != nil {
			costed[name] = struct{}{}
		}
	}
	return len(costed) < len(names)
}

// PoolUnavailableRuntimeNotServed marks a pool whose node heartbeated a live runtime
// set that no longer includes this pool's runtime (SPEC §4.3, §8.3).
const PoolUnavailableRuntimeNotServed = "runtime_not_served"

// PoolUnavailableRepeatedLeaseLoss marks a pool that kept losing a dossier's lease
// without the run ever starting, past the circuit-breaker threshold (SPEC §4.5,
// §8.4). A fresh successful probe on the pool clears it (SPEC §8.1): it is not a
// credential/quota incident, so it does not use the pool's Circuit field.
const PoolUnavailableRepeatedLeaseLoss = "repeated_lease_loss"

// PoolUnavailableAwaitingProbe marks a pool its node serves again but has not probed
// since it was retired. The next probe report clears it.
const PoolUnavailableAwaitingProbe = "awaiting_probe"

// PathClaim records soft file-path ownership for an active run in one repository (SPEC §4.9).
// An empty Paths slice claims the whole repository.
type PathClaim struct {
	ID         ID         `json:"id"`
	RepoID     ID         `json:"repo_id"`
	DossierID  ID         `json:"dossier_id"`
	RunID      ID         `json:"run_id"`
	Paths      []string   `json:"paths,omitempty"`
	ClaimedAt  time.Time  `json:"claimed_at"`
	ReleasedAt *time.Time `json:"released_at,omitempty"`
}

// SideEffectAction names an external side effect gated by lease fencing (SPEC §4.10, §9.7).
type SideEffectAction string

const (
	ActionPush    SideEffectAction = "push"
	ActionMerge   SideEffectAction = "merge"
	ActionDeploy  SideEffectAction = "deploy"
	ActionPublish SideEffectAction = "publish"
	ActionDelete  SideEffectAction = "delete"
	ActionMessage SideEffectAction = "message"
)

// SideEffectState tracks a fenced external action through outcome resolution (SPEC §4.10, §8.6).
type SideEffectState string

const (
	SideEffectRequested      SideEffectState = "requested"
	SideEffectFenceRejected  SideEffectState = "fence_rejected"
	SideEffectCommitted      SideEffectState = "committed"
	SideEffectOutcomeUnknown SideEffectState = "outcome_unknown"
	// SideEffectSubmitted is an external change that waits for people. ResultRef holds its reference.
	SideEffectSubmitted SideEffectState = "submitted"
)

// SideEffect is a fenced external operation keyed by its deterministic OpID (SPEC §4.10, §8.6, §9.7).
type SideEffect struct {
	OpID         Hash             `json:"op_id"`
	DossierID    ID               `json:"dossier_id"`
	RunID        ID               `json:"run_id"`
	LeaseEpoch   int64            `json:"lease_epoch"`
	IntentRev    Revision         `json:"intent_rev"`
	Action       SideEffectAction `json:"action"`
	Target       string           `json:"target"`
	Irreversible bool             `json:"irreversible"`
	State        SideEffectState  `json:"state"`
	ResultRef    string           `json:"result_ref,omitempty"`
	Reason       string           `json:"reason,omitempty"`
	// HeldPredicate is the unmet condition that releases the effect, set only while the fence
	// rejection is a policy Hold (SPEC §9.10). It projects into the dossier's held-predicate wait.
	HeldPredicate string    `json:"held_predicate,omitempty"`
	RequestedAt   time.Time `json:"requested_at"`
	UpdatedAt     time.Time `json:"updated_at"`

	LeaseNonceHash Hash `json:"lease_nonce_hash,omitempty"`
	NodeID         ID   `json:"node_id,omitempty"`
}

// SideEffectOpID computes sha256(dossier_id, intent_rev, action, target) over canonical
// decimal-length-prefixed fields so distinct tuples never collide (SPEC §4.10).
func SideEffectOpID(dossierID ID, intentRev Revision, action SideEffectAction, target string) Hash {
	h := sha256.New()
	writeField := func(s string) {
		fmt.Fprintf(h, "%d:%s\x00", len(s), s)
	}
	writeField(string(dossierID))
	writeField(strconv.FormatInt(int64(intentRev), 10))
	writeField(string(action))
	writeField(target)
	return Hash(hex.EncodeToString(h.Sum(nil)))
}

// AlertKind names the deterministic detector and operational alerts routed through the unified inbox (SPEC §5.1, §7.4, §8.1, §8.5, §10.1).
type AlertKind string

// SignInNoticeTopic heads a notice key followed by the pool ID and link expiry in Unix seconds.
const SignInNoticeTopic = "sign_in"

const (
	AlertOverdue AlertKind = "overdue"
	// AlertTokenWaste tells a supervisor of tokens spent without a matching result (SPEC §5.1).
	AlertTokenWaste AlertKind = "token_waste"
)

const (
	AlertCredentialInvalid AlertKind = "credential_invalid"
	AlertBudgetWarning     AlertKind = "budget_warning"
	AlertFailover          AlertKind = "failover"
	AlertDeadman           AlertKind = "deadman"
	AlertDispatchStall     AlertKind = "dispatch_stall"
	AlertReadyUnrunnable   AlertKind = "ready_unrunnable"
	AlertIdleWait          AlertKind = "idle_wait"
	AlertLoop              AlertKind = "loop"
	// Nothing opens these two any more; the detector sweep resolves those an older ledger holds.
	AlertDeliveredUnconfirmed AlertKind = "delivered_unconfirmed"
	AlertZombie               AlertKind = "zombie"
	// AlertRunSilent fires on a leased, heartbeating run whose lease has had no reported
	// activity for RunSilentAfter, unless its pool sits in an accepted RetryAt/backoff
	// window (SPEC §5.1, §8.3).
	AlertRunSilent      AlertKind = "run_silent"
	AlertMergeCheckSlow AlertKind = "merge_check_slow"
	// AlertL3Absent fires when a team member's L3 has not been seen for
	// L3AbsentAfter while an open P0/P1 Ask or an open P0 finding waits for that member's L3.
	// See SPEC §5.1, §7.6.
	AlertL3Absent AlertKind = "l3_absent"
	// AlertNodeLost fires after NodeLostGrace when a node goes quiet without draining
	// or its hosted supervisor's grant expires without being released.
	AlertNodeLost AlertKind = "node_lost"
	// AlertNodeFlapping fires when a node has gone node.lost three or more times within
	// NodeFlappingWindow: repeated short-lived loss/recovery cycles, not one grace-period
	// wait (SPEC §5.1, §8.3).
	AlertNodeFlapping AlertKind = "node_flapping"
	// AlertNodeDuplicate fires the instant two non-draining instances of the same node ID
	// heartbeat within one lease TTL of each other: both may claim leases for that node, which
	// the kernel never intends (SPEC §8.3, §9.3). A draining old instance alongside a fresh one
	// is the normal upgrade overlap and never raises this.
	AlertNodeDuplicate AlertKind = "node_duplicate"
	// AlertHostedL3Failed fires after HostL3RestartP0Threshold consecutive failed restart
	// attempts on a hosted L3 session: the node could not bring a fresh session back up
	// (SPEC §7.8). Resolves once a restart succeeds or the session reports alive again.
	AlertHostedL3Failed AlertKind = "hosted_l3_failed"
	// AlertBaseBroken fires per repository while a verifier receipt of the last 24 hours
	// reported packages that fail on the base commit, or per test and repository while the
	// same named Go test fails required checks of at least three single-repository items
	// within 24 hours (SPEC §5.1, §4.11). Informational.
	AlertBaseBroken AlertKind = "base_broken"

	// AlertUpstreamChanged notifies an owner's supervisor when an upstream change touches unfinished dependents.
	AlertUpstreamChanged AlertKind = "upstream_changed"

	// AlertBudgetStop is no longer raised: cost is observe-only and token/wall caps only
	// warn (SPEC §10.1). The kind stays so alerts opened before that are still recognized
	// and resolved by the detector sweep.
	AlertBudgetStop AlertKind = "budget_stop"

	// AlertNotice tells a member what they have to know and nobody has to choose (SPEC §7.4). Its
	// root cause key says what it is about.
	AlertNotice AlertKind = "notice"

	// AlertRuleComparison notifies the supervisor when a rule comparison stops a worse rule or needs a decision.
	AlertRuleComparison AlertKind = "rule_comparison"
)

// AlertState tracks an operational inbox alert (SPEC §7.4).
type AlertState string

const (
	AlertOpen     AlertState = "open"
	AlertResolved AlertState = "resolved"
)

// Alert is a durable Phase 1 operational alert routed through the unified inbox (SPEC §7.4, §8.1, §8.5, §10.1).
type Alert struct {
	ID           ID           `json:"id"`
	Kind         AlertKind    `json:"kind"`
	RootCauseKey string       `json:"root_cause_key"`
	Addressee    ID           `json:"addressee"`
	Tier         InboxTier    `json:"tier"`
	Message      string       `json:"message"`
	DossierIDs   []ID         `json:"dossier_ids"`
	PoolID       *ID          `json:"pool_id,omitempty"`
	State        AlertState   `json:"state"`
	OpenedAt     time.Time    `json:"opened_at"`
	ResolvedAt   *time.Time   `json:"resolved_at,omitempty"`
	Answer       *AlertAnswer `json:"answer,omitempty"`
}

// NeedsPerson reports whether only the person can settle the alert: it is about their machine,
// session or credentials (SPEC §7.4), or about their supervisor itself.
func (a Alert) NeedsPerson() bool {
	switch a.Kind {
	case AlertCredentialInvalid, AlertHostedL3Failed, AlertL3Absent:
		return true
	}
	return a.Kind == AlertNotice && len(a.DossierIDs) == 0
}

// AlertAnswer records the addressee's decision and the measurement it answered.
type AlertAnswer struct {
	Option       string              `json:"option"`
	Reason       string              `json:"reason"`
	By           Principal           `json:"by"`
	At           time.Time           `json:"at"`
	BaselineUnit WasteUnit           `json:"baseline_unit,omitempty"`
	ResultReason string              `json:"result_reason,omitempty"`
	Baseline     *float64            `json:"baseline,omitempty"`
	Cause        string              `json:"cause,omitempty"`
	ImprovedAt   *time.Time          `json:"improved_at,omitempty"`
	ChangeItem   ID                  `json:"change_item,omitempty"`
	LandedAt     *time.Time          `json:"landed_at,omitempty"`
	Before       *TokenWasteMeasures `json:"before,omitempty"`
	After        *TokenWasteMeasures `json:"after,omitempty"`
	Result       string              `json:"result,omitempty"`
}

func (a AlertAnswer) ResultText() string {
	if a.ResultReason != "" {
		return a.Result + " (" + a.ResultReason + ")"
	}
	return a.Result
}

// Digest records a daily or P1 batched inbox digest emitted by L0 (SPEC §7.4, §8.2).
type Digest struct {
	ID          ID        `json:"id"`
	Kind        string    `json:"kind"`
	Addressee   ID        `json:"addressee"`
	PeriodKey   string    `json:"period_key"`
	ItemCount   int       `json:"item_count"`
	Delivered   bool      `json:"delivered"`
	Unavailable string    `json:"unavailable,omitempty"`
	SentAt      time.Time `json:"sent_at"`
}

// WakeCause names the condition that triggers an L0 rule, an L2 wake, a supervisor wake, or a summary entry (SPEC §4.2, §7.4).
type WakeCause string

const (
	WakeAcceptanceFailure WakeCause = "acceptance_failure"
	WakeInconclusive      WakeCause = "inconclusive"
	WakeCoordination      WakeCause = "coordination"
	WakeReviewBlock       WakeCause = "review_block"
	WakeL3Request         WakeCause = "l3_request"
	WakeWorkerStopped     WakeCause = "worker_stopped"
	WakeRunSilent         WakeCause = "run_silent"
	WakeMergeConflict     WakeCause = "merge_conflict"
	WakePostMergeFailure  WakeCause = "post_merge_failure" // only in ledgers from before 0.11
	WakeUpstreamChanged   WakeCause = "upstream_changed"
	WakeClosedFindings    WakeCause = "closed_findings"
	WakeL2Transfer        WakeCause = "l2_transfer"
	WakeItemStopped       WakeCause = "item_stopped"
	WakeRefusedTwice      WakeCause = "refused_twice"
	WakeAwaited           WakeCause = "awaited"
	WakeKRClosed          WakeCause = "kr_closed"
	WakeHumanWord         WakeCause = "human_word"
	WakeInbox             WakeCause = "inbox"
	WakeItemClosed        WakeCause = "item_closed"
	WakeRuntimeChanged    WakeCause = "runtime_changed"
	WakeCheckFailed       WakeCause = "check_failed"
	WakeReviewUnfinished  WakeCause = "review_unfinished"
	WakeCombinedFailure   WakeCause = "combined_failure"
	WakeEnvironment       WakeCause = "environment_failure"
	WakeNoSession         WakeCause = "no_session"
)

// NoCommitMessage starts the error of a worker run that ended cleanly without a new commit.
const NoCommitMessage = "worker run exited cleanly but produced no new commit"

// WakeRule is what L0 does about an event and who is woken (SPEC §4.2, §7.4).
type WakeRule struct {
	Rule  string // what L0 does by itself
	Times int    // how often it tries again before the failure is final
	Who   string // who hears of it: "l2", "l3", "owner" by a question or alert, "summary", or ""
	Wakes string // what wakes Who, empty if nothing does
}

// WakeRules holds every cause: what L0 does itself, how often, and who is woken. Where L2
// is off, or its limit is spent, the supervisor hears of the event instead. Tries count per goal
// revision, those of a check or review per delivery, and environment failures in a row.
var WakeRules = map[WakeCause]WakeRule{
	WakeWorkerStopped:     {"check the commit left behind, otherwise resume the session", 1, "l2", "the second stop, or a commit whose node is gone"},
	WakeRunSilent:         {"end and requeue a run whose process is gone", 0, "l2", "a process that lives"},
	WakeMergeConflict:     {"send the item back to its worker with the conflicting files, however often the branch moves", 0, "l3", "a second conflict on the same tip, or a worker that cannot keep both sides"},
	WakeUpstreamChanged:   {"record the change on each direct dependent", 0, "l2", "an upstream item changed"},
	WakeClosedFindings:    {"collect the open findings of closed items by key result", 0, "l2", "ten are open or the oldest is a day old"},
	WakeAcceptanceFailure: {"patch the first failed check or rejecting review", 2, "l2", "a later failure or the writer disputes the first; the supervisor when the reworks are used up"},
	WakeReviewBlock:       {"queue the rework L2 decides", 2, "l2", "a review ends without approval; the supervisor when the reworks are used up"},
	WakeInconclusive:      {"", 0, "l2", "the evidence does not decide"},
	WakeCoordination:      {"", 0, "l2", "several items need one order"},
	WakeL3Request:         {"", 0, "l2", "the supervisor asks for it"},
	WakeL2Transfer:        {"", 0, "l3", "L2 transfers an item or spends its wake limit"},
	WakeItemStopped:       {"", 0, "l3", "an item stops or is parked"},
	WakeRefusedTwice:      {"", 0, "l3", "a delivery is refused for the second time in a goal revision"},
	WakeAwaited:           {"", 0, "l3", "an item marked with teuet await is closed, together with other news within a minute"},
	WakeKRClosed:          {"", 0, "l3", "all items of a key result are closed, together with other news within a minute"},
	WakeHumanWord:         {"", 0, "l3", "a person writes a note, steer, verdict, or answer"},
	WakeInbox:             {"", 0, "l3", "an alert, finding, question, remark, or transfer addressed to the supervisor"},
	WakeItemClosed:        {"include title and result in the next summary", 0, "summary", "with the next wake or after 30 minutes"},
	WakeRuntimeChanged:    {"include runtime change in the next summary", 0, "summary", "with the next wake or after 30 minutes"},
	WakeCheckFailed:       {"repeat a check that failed; then it is an acceptance_failure", 1, "", ""},
	WakeReviewUnfinished:  {"repeat a review without a conclusion; a delivery review then becomes review_block", 1, "owner", "a second failed design review in the goal revision holds on L3 and opens an escalate_intent Ask"},
	WakeCombinedFailure:   {"send back a delivery that was turned down outside", 2, "owner", "the reworks are used up"},
	WakeEnvironment:       {"retry a reported environment failure or reroute a lost lease from the third failure", 2, "owner", "the third failure in a row if it cannot reroute; parks with a backoff"},
	WakeNoSession:         {"retry a sessionless worker lease loss, switching pools from the third loss, with backoff on ordinary enqueues", 4, "owner", "no eligible reroute from the third loss, or the fifth loss in a row; parks with a backoff"},
}

// Final reports whether the given number of failures, the present one included, uses up the tries
// that WakeRules allows for c.
func (c WakeCause) Final(failures int) bool { return failures > WakeRules[c].Times }

// CountFailures adds the qualifying ledger records to any failures already counted.
func (c WakeCause) CountFailures(recorded []ID, prior int) (int, bool) {
	n := len(recorded) + prior
	return n, c.Final(n)
}

// WakeTrigger records one pending or consumed L2 wake signal (SPEC §4.2).
type WakeTrigger struct {
	ID              ID         `json:"id"`
	ShardKey        string     `json:"shard_key"`
	DossierID       ID         `json:"dossier_id"`
	IntentRev       Revision   `json:"intent_rev"`
	Cause           WakeCause  `json:"cause"`
	Detail          string     `json:"detail,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	ConsumedByRunID *ID        `json:"consumed_by_run_id,omitempty"`
	ConsumedAt      *time.Time `json:"consumed_at,omitempty"`
}

// ShardLock provides per-shard mutual exclusion with epoch CAS and hot-shard bucketing (SPEC §4.2, §11.5).
type ShardLock struct {
	ShardKey        string     `json:"shard_key"`
	Epoch           int64      `json:"epoch"`
	HolderRunID     *ID        `json:"holder_run_id,omitempty"`
	LeaseExpiresAt  *time.Time `json:"lease_expires_at,omitempty"`
	Buckets         int        `json:"buckets"`
	UnderMergeSince *time.Time `json:"under_merge_since,omitempty"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

// CoordinatorAction is what an L2 run may decide about an item (SPEC §4.2, §4.5).
type CoordinatorAction string

const (
	CoordPatch          CoordinatorAction = "patch"
	CoordRedesign       CoordinatorAction = "redesign"
	CoordEscalateIntent CoordinatorAction = "escalate_intent"
	CoordStop           CoordinatorAction = "stop"
	CoordSay            CoordinatorAction = "say"            // add a line to the running worker
	CoordRestart        CoordinatorAction = "restart"        // end the worker run and start it again
	CoordRoute          CoordinatorAction = "route"          // another allowed runtime or tier
	CoordOrder          CoordinatorAction = "order"          // what the item waits for, in its key result
	CoordLimit          CoordinatorAction = "limit"          // the worker runs of its key result
	CoordNoAction       CoordinatorAction = "no_action"      // clearly not affected by upstream_changed
	CoordCloseAsRight   CoordinatorAction = "close_as_right" // close a reopened item as already right
)

// CoordinatorActions lists every decision L0 accepts from L2.
func CoordinatorActions() []CoordinatorAction {
	return []CoordinatorAction{CoordPatch, CoordRedesign, CoordEscalateIntent, CoordStop,
		CoordSay, CoordRestart, CoordRoute, CoordOrder, CoordLimit, CoordNoAction, CoordCloseAsRight}
}

func (a CoordinatorAction) Valid() bool { return a.In(CoordinatorActions()...) }

func (a CoordinatorAction) In(actions ...CoordinatorAction) bool { return slices.Contains(actions, a) }

// CoordinatorDecision is a validated L2 output applied with dossier CAS (SPEC §4.2, §4.5).
//
// Tagged snake_case like every other wire type; internal/nodeagent's L2 coordinator
// prompt asks the model for these exact snake_case field names and parses its output
// with this type.
type CoordinatorDecision struct {
	DossierID    ID                `json:"dossier_id"`
	Decision     CoordinatorAction `json:"decision"`
	Brief        string            `json:"brief,omitempty"`
	Evidence     []string          `json:"evidence,omitempty"`
	BaseRev      Revision          `json:"base_rev"`
	FailureClass FailureClass      `json:"failure_class,omitempty"`
	Hypothesis   string            `json:"hypothesis,omitempty"`
	Runtime      string            `json:"runtime,omitempty"`  // route: runtime or runtime/model
	Tier         ModelTier         `json:"tier,omitempty"`     // route
	After        []ID              `json:"after,omitempty"`    // order: replaces the present one
	AtMerge      bool              `json:"at_merge,omitempty"` // order
	Limit        *int              `json:"limit,omitempty"`    // limit
	Findings     []CommentAnswer   `json:"findings,omitempty"` // closed_findings: act, dismiss or unsure for each
}

// Reason is why L2 decided as it did, in its own words.
func (d CoordinatorDecision) Reason() string { return cmp.Or(d.Brief, d.Hypothesis) }

// BudgetPolicy stores the human-configured rolling cap and cold-start execution defaults (SPEC §6.10, §10.1–§10.2).
// Scope is "team" or "kr:<id>".
type BudgetPolicy struct {
	Scope             string    `json:"scope"`
	DailyCapUSD       float64   `json:"daily_cap_usd"`
	DefaultRunCap     *float64  `json:"default_run_cap,omitempty"`
	DefaultDossierCap *float64  `json:"default_dossier_cap,omitempty"`
	UpdatedBy         Principal `json:"updated_by"`
	UpdatedAt         time.Time `json:"updated_at"`
}
