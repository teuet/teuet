// Package plugin defines the out-of-process JSON-line plugin contract and host supervisor (SPEC §12).
package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// ContractVersion is the only supported plugin handshake version (SPEC §12.2).
const ContractVersion = "1.0"

// CapabilityStructuredOutput marks a runtime adapter that accepts OutputSchema and returns StructuredOutput.
const CapabilityStructuredOutput = "structured_output"

// CutMiddle bounds s to at most limit runes by cutting from the middle, preserving both opening and conclusion.
func CutMiddle(s string, limit int) string {
	runes := []rune(s)
	if limit <= 0 || len(runes) <= limit {
		if limit <= 0 {
			return ""
		}
		return s
	}
	const marker = "\n... [truncated] ...\n"
	if limit <= len(marker)+2 {
		return string(runes[len(runes)-limit:])
	}
	head := (limit - len(marker)) / 3
	tail := limit - len(marker) - head
	return strings.TrimRight(string(runes[:head]), "\r\n") + marker + strings.TrimLeft(string(runes[len(runes)-tail:]), "\r\n")
}

var (
	ErrBadHandshake       = errors.New("invalid plugin handshake")
	ErrUnsupportedVersion = errors.New("unsupported plugin contract version")
	ErrMissingSessionID   = errors.New("missing runtime session id")
	ErrProbeFailed        = errors.New("runtime probe suite failed")
)

// Kind identifies one of the five out-of-process plugin categories (SPEC §12.1).
type Kind string

const (
	KindRuntime  Kind = "runtime"
	KindObserver Kind = "observer"
	KindNotifier Kind = "notifier"
	KindVerifier Kind = "verifier"
	// KindPublisher hands finished work to an external system (SPEC §12.3).
	KindPublisher Kind = "publisher"
)

// DefaultModel declares one adapter-provided default model profile for a tier
// (low, mid, or strong) used when the node configuration omits models (SPEC §12.2).
type DefaultModel struct {
	Model  string           `json:"model"`
	Effort string           `json:"effort,omitempty"`
	Tier   domain.ModelTier `json:"tier"`
	Cost   *float64         `json:"cost,omitempty"`
}

// Handshake is the opening JSON line emitted by a plugin on stdout over stdio (SPEC §12.2).
type Handshake struct {
	DefaultModels   []DefaultModel `json:"default_models,omitempty"`
	Kind            Kind           `json:"kind"`
	ContractVersion string         `json:"contract_version"`
	Capabilities    []string       `json:"capabilities"`
	// Deliveries lists the forms of finished work a publisher takes: commit, files or both.
	Deliveries []string `json:"deliveries,omitempty"`
	// UsageScope declares whether a runtime adapter reports per-run or cumulative session totals.
	UsageScope domain.UsageScope `json:"usage_scope,omitempty"`
	// CacheWriteReadRatio is how many times dearer writing to the prompt cache is than reading
	// from it for this vendor (default/5-minute write); omitted when unknown.
	CacheWriteReadRatio *float64 `json:"cache_write_read_ratio,omitempty"`
	// CacheWriteReadRatio1h is the ratio for 1-hour ephemeral cache writes when the vendor
	// distinguishes them from the default write tier; omitted when unused or unknown.
	CacheWriteReadRatio1h *float64 `json:"cache_write_read_ratio_1h,omitempty"`
	// InstructionSurfaceDigest and InstructionSurfaceFiles are an optional report, computed
	// once at adapter startup from local process state only (never a request field), of the
	// digest and file list — never contents — of the node owner's user-level instructions,
	// memory, skills, hooks, and MCP config this adapter would load outside the current
	// project (dossier id-CL3YPEOZX3ADR7KV5NA67HHPIN). A runtime adapter that does not
	// implement this check leaves both empty, same as one that found no such surface.
	InstructionSurfaceDigest string   `json:"instruction_surface_digest,omitempty"`
	InstructionSurfaceFiles  []string `json:"instruction_surface_files,omitempty"`
}

// ErrorClass maps vendor-specific CLI errors into kernel-actionable classes (SPEC §4.5, §12.2).
type ErrorClass string

const (
	ErrorQuota       ErrorClass = "quota"
	ErrorAuth        ErrorClass = "auth"
	ErrorEnvironment ErrorClass = "environment"
	ErrorFailure     ErrorClass = "failure"
	// ErrorRefused is a run that ended without a result because the model platform stopped it
	// for safety reasons.
	ErrorRefused ErrorClass = "refused"
	// ErrorUnknownModel is a run that ended because the vendor does not know the named model.
	ErrorUnknownModel ErrorClass = "unknown_model"
)

// Sandbox defines writable roots (including external git common dir) and network policy (SPEC §9.4, §9.6).
type Sandbox struct {
	Worktree      string   `json:"worktree"`
	ExtraWritable []string `json:"extra_writable,omitempty"`
	Network       bool     `json:"network"`
}

// StartRequest carries structured stdin-JSON parameters and env for Start/Resume (SPEC §9.1, §12.2).
type StartRequest struct {
	RunID        domain.ID         `json:"run_id"`
	LeaseEpoch   int64             `json:"lease_epoch"`
	SessionID    string            `json:"session_id,omitempty"`
	CWD          string            `json:"cwd"`
	Prompt       string            `json:"prompt"`
	Model        string            `json:"model"`
	NamedModel   bool              `json:"named_model,omitempty"`
	Tier         domain.ModelTier  `json:"tier"`
	Effort       string            `json:"effort,omitempty"`
	OutputSchema json.RawMessage   `json:"output_schema,omitempty"`
	Sandbox      Sandbox           `json:"sandbox"`
	Env          map[string]string `json:"env,omitempty"`
}

// Usage reports runtime-observed token and cost values; absent means unavailable (SPEC §1.3 K7, §12.2).
type Usage struct {
	domain.TokenParts
	domain.StepUsage
	Tokens           *int64        `json:"tokens,omitempty"`
	BeforeFirstWrite *int64        `json:"before_first_write,omitempty"`
	Context          *int64        `json:"context,omitempty"` // the last step alone: what the session holds
	Cost             *float64      `json:"cost,omitempty"`
	Basis            *domain.Basis `json:"basis,omitempty"`
}

// RuntimeError is a vendor failure mapped by an adapter into the fixed error classes (SPEC §8.5, §12.2).
type RuntimeError struct {
	Class        ErrorClass `json:"class"`
	Message      string     `json:"message"`
	RetryAt      *time.Time `json:"retry_at,omitempty"`
	LoginCommand string     `json:"login_command,omitempty"`
}

// ExitEvent reports child process termination status (SPEC §12.2).
type ExitEvent struct {
	Code int `json:"code"`
}

// Event is one streamed JSON line from a runtime adapter; exactly one field is set, except that
// Approach rides alongside its own Output event (SPEC §12.2). Output carries the final answer
// (including structured text or JSON emitted by read-only roles: auditor, proposer, coordinator,
// reviewer). Progress carries optional non-final status or streamed text fragments shown in the
// live stream and counted as activity for silent-run detection, but excluded from the final
// output and parsed answer. Approach carries a worker runtime's extraction of the final message's
// "Approach:" section (or, absent one, a fallback summary) for the receipt's approach field
// (dossier id-MO45L7P5UABACWUV4ACVYRRDRT). Attention is an optional signal emitted when a hosted
// session pauses awaiting human approval or input (SPEC §7.8, attention signal).
type Event struct {
	SessionID        string                 `json:"session_id,omitempty"`
	Output           string                 `json:"output,omitempty"`
	StructuredOutput json.RawMessage        `json:"structured_output,omitempty"`
	Progress         string                 `json:"progress,omitempty"`
	Approach         string                 `json:"approach,omitempty"`
	Usage            *Usage                 `json:"usage,omitempty"`
	Exit             *ExitEvent             `json:"exit,omitempty"`
	Error            *RuntimeError          `json:"error,omitempty"`
	Attention        domain.L3AttentionKind `json:"attention,omitempty"`
}

// ProbeRequest asks an adapter for one cheap live auth check without touching the ledger (SPEC §8.1, §12.2).
type ProbeRequest struct {
	Models []string          `json:"models,omitempty"` // Models served by this pool. Model is the qualification target.
	Model  string            `json:"model,omitempty"`
	Effort string            `json:"effort,omitempty"`
	Env    map[string]string `json:"env,omitempty"`
}

// QuotaModels returns the declared pool models, falling back to the probe target.
func (r ProbeRequest) QuotaModels() []string {
	if len(r.Models) > 0 {
		return r.Models
	}
	return []string{r.Model}
}

// ProbeResponse reports the outcome of a live credential pool probe (SPEC §8.1, §12.2).
type ProbeResponse struct {
	OK             bool `json:"ok"`
	RemainingUnits *int `json:"remaining_units,omitempty"`
	CapacityUnits  *int `json:"capacity_units,omitempty"`
	// Windows lists measured quota windows. Informational windows are shown but
	// cannot govern this pool. The node chooses and marks the governing window.
	Windows []domain.QuotaReading `json:"windows,omitempty"`
	// The single fields describe the governing reading when reporting without Windows.
	RemainingPercent *float64   `json:"remaining_percent,omitempty"`
	Window           string     `json:"window,omitempty"`
	ResetsAt         *time.Time `json:"resets_at,omitempty"`
	QuotaFamily      string     `json:"quota_family,omitempty"`
	// QuotaUnavailable is a reason code set when the adapter's auth probe succeeded but
	// its vendor quota source could not be read or returned a shape the adapter did not
	// recognize (K7: report unavailable with a reason, never guess a value). Empty with
	// RemainingPercent also unset means the adapter does not implement a quota reading at
	// all, same as before this field existed.
	QuotaUnavailable string        `json:"quota_unavailable,omitempty"`
	Error            *RuntimeError `json:"error,omitempty"`
}

// QuotaUnavailable reason codes an adapter sets on ProbeResponse.QuotaUnavailable (SPEC §1.3 K7, §8.1).
const (
	// QuotaSourceUnavailable means the adapter's vendor quota source (a CLI
	// subcommand, app-server channel, or local usage report) could not be
	// reached or run at all.
	QuotaSourceUnavailable = "quota_source_unavailable"
	// QuotaUnexpectedShape means the source ran and returned data, but not in
	// a shape the adapter recognizes, so it reports unavailable rather than guess.
	QuotaUnexpectedShape = "quota_unexpected_shape"
)

// CapabilityLogin names the handshake capability an adapter declares when it implements the
// optional non-interactive login operation (SPEC §8.1, §12.2). A node checks for it before ever
// calling Login; an adapter that never declares it is not asked.
const CapabilityLogin = "login"

// CapabilityEffortInModel names the handshake capability an adapter declares when it encodes
// effort in the model name and therefore ignores separate effort on a named model.
const CapabilityEffortInModel = "effort_in_model"

// LoginRequest asks an adapter to attempt a non-interactive credential refresh for its pool,
// with no human present (SPEC §8.1, §12.2). Only sent to an adapter that declared CapabilityLogin.
type LoginRequest struct {
	Env map[string]string `json:"env,omitempty"`
}

// LoginResponse reports whether non-interactive login completed. When it could not without a
// human, the adapter returns a device-login URL and its expiry instead of any credential
// material: secrets never leave the node (K5), and the URL is the only thing that crosses the
// node/kernel boundary for this flow, never a token (SPEC §8.1, §12.2).
type LoginResponse struct {
	OK        bool          `json:"ok"`
	DeviceURL string        `json:"device_url,omitempty"`
	ExpiresAt *time.Time    `json:"expires_at,omitempty"`
	Error     *RuntimeError `json:"error,omitempty"`
}

// LoginCapable is implemented by a host Runtime handle for an adapter that declared
// CapabilityLogin in its handshake (SPEC §8.1, §12.2). A caller checks the handshake capability
// before asserting this interface.
type LoginCapable interface {
	Login(ctx context.Context, req LoginRequest) (LoginResponse, error)
}

// LoginHandler is implemented by an adapter binary (RuntimeHandler) that supports
// CapabilityLogin (SPEC §12.2).
type LoginHandler interface {
	Login(ctx context.Context, req LoginRequest) (LoginResponse, error)
}

// CapabilityInject names the handshake capability an adapter declares when it can accept
// a live turn into an in-progress run (SPEC §2.7, §12.2). A node
// checks for it before ever calling Inject; an adapter that never declares it is simply
// never asked, and the message waits for the run's next brief instead.
const CapabilityInject = "inject"

// InjectRequest asks a running adapter to accept one more human/L3 turn into the run it
// is currently executing (`teuet say`, SPEC §2.7). It targets the
// adapter's one active run by lease, since an adapter process runs at most one at a time.
type InjectRequest struct {
	RunID      domain.ID `json:"run_id"`
	LeaseEpoch int64     `json:"lease_epoch"`
	Text       string    `json:"text"`
}

// InjectCapable is implemented by a host Runtime handle for an adapter that declared
// CapabilityInject in its handshake. A caller checks the handshake capability before
// asserting this interface. Fire-and-forget: Inject does not wait for the adapter's
// reply, which (if any) arrives as an ordinary Output event on the run already in
// progress (SPEC §2.7).
type InjectCapable interface {
	Inject(ctx context.Context, req InjectRequest) error
}

// InjectHandler is implemented by an adapter binary (RuntimeHandler) that supports
// CapabilityInject.
type InjectHandler interface {
	Inject(ctx context.Context, req InjectRequest) error
}

// Receipt is the common plugin output envelope; plugins never write state tables directly (SPEC §1.3 K1, §12.2).
type Receipt struct {
	RunID      *domain.ID        `json:"run_id,omitempty"`
	LeaseEpoch *int64            `json:"lease_epoch,omitempty"`
	OpID       *domain.Hash      `json:"op_id,omitempty"`
	Artifacts  []domain.Artifact `json:"artifacts,omitempty"`
	Usage      *Usage            `json:"usage,omitempty"`
}

// Runtime is the host-side handle to one supervised out-of-process CLI runtime adapter (SPEC §12.1–§12.2).
type Runtime interface {
	Handshake() Handshake
	Probe(ctx context.Context, req ProbeRequest) (ProbeResponse, error)
	Start(ctx context.Context, req StartRequest, onEvent func(Event) error) error
	Resume(ctx context.Context, req StartRequest, onEvent func(Event) error) error
	Close() error
	// Pgid reports the adapter leader's process group ID — equal to its own PID, since
	// it is started as the leader of a new group (SPEC §9.11) — and whether it is known.
	// A caller that records it for orphan reaping also needs the leader's start time to
	// guard against pid reuse; read that separately, from the OS, at the same moment.
	Pgid() (pgid int, ok bool)
}

// RuntimeHandler is implemented by each out-of-process runtime adapter binary (SPEC §12.2).
type RuntimeHandler interface {
	Probe(ctx context.Context, req ProbeRequest) (ProbeResponse, error)
	Start(ctx context.Context, req StartRequest, emit func(Event) error) error
	Resume(ctx context.Context, req StartRequest, emit func(Event) error) error
}

// ProbeSuiteResult records each check of the runtime qualification probe suite (SPEC §12.2).
type ProbeSuiteResult struct {
	Passed          bool
	WorkspaceWrite  bool
	CompoundCommand bool
	GitCommit       bool
	ReceiptDelivery bool
	SessionCaptured bool
	FailureReason   string
	RuntimeError    *RuntimeError
}

// Host supervises out-of-process plugins over stdio JSON lines and runs the runtime probe suite (SPEC §12.2).
type Host interface {
	StartRuntime(ctx context.Context, command string, args ...string) (Runtime, error)
	QualifyRuntime(ctx context.Context, rt Runtime, req ProbeRequest) (ProbeSuiteResult, error)
}

// NewHost constructs a stdio plugin supervisor (SPEC §12.2).
func NewHost() Host {
	return &host{cancelGrace: defaultCancelGrace}
}

// VerifyRequest asks a verifier plugin to evaluate one acceptance check on a delivered artifact (SPEC §12.1–§12.2).
type VerifyRequest struct {
	RunID          domain.ID       `json:"run_id"`
	LeaseEpoch     int64           `json:"lease_epoch"`
	DossierID      domain.ID       `json:"dossier_id"`
	IntentRev      domain.Revision `json:"intent_rev"`
	DeliverySHA256 domain.Hash     `json:"delivery_sha256"`
	Check          domain.Check    `json:"check"`
	// ReuseScoped says that the item declares the scoped check, so a pass of it may be reused.
	ReuseScoped bool `json:"reuse_scoped,omitempty"`
	// Fresh runs the check without reading or recording a cached pass.
	Fresh    bool   `json:"fresh,omitempty"`
	Worktree string `json:"worktree"`
	BaseOID  string `json:"base_oid,omitempty"`
	// ItemBase is the recorded base of the item's first delivery, across rounds.
	ItemBase string `json:"item_base,omitempty"`
	// Commit names what Worktree has checked out, for the evidence only.
	Commit string `json:"commit,omitempty"`
	// Bundle says that Worktree holds an unpacked bundle, not a Git checkout.
	Bundle bool `json:"bundle,omitempty"`
	// Unavailable, when set, says why the check could not be run at all: the result is
	// inconclusive and the command never starts.
	Unavailable string `json:"unavailable,omitempty"`
	// Env carries the node's per-run environment (CPU cap) onto the check's process.
	Env map[string]string `json:"env,omitempty"`
	// CoveredBy maps scoped Go packages already passed on this tree by plain
	// declared go test checks to the covering check ID.
	CoveredBy map[string]domain.ID `json:"covered_by,omitempty"`
	// OnOutput reports child stdout or stderr activity. It may be called concurrently.
	OnOutput func() `json:"-"`
}

// VerifyResult reports a deterministic check outcome and its evidence artifacts (SPEC §12.2).
type VerifyResult struct {
	Result    domain.VerificationResult `json:"result"`
	Execution *domain.CheckExecution    `json:"execution,omitempty"`
	Evidence  []domain.Artifact         `json:"evidence"`
	// ReusedFrom is the evidence artifact hash of a prior probe run this result reuses
	// instead of re-running the command (SPEC §4, requirement 2: verification that
	// scales). Set only when a recorded pass on the same tree covers the check;
	// empty means the command actually ran this time.
	ReusedFrom domain.Hash `json:"reused_from,omitempty"`
	// Regression is set only on the scoped Go check, when a failure repeated on the
	// delivery and was absent on the base (SPEC §4.11, requirement 1).
	Regression bool `json:"regression,omitempty"`
	// BrokenOnBase lists compared packages that also fail on the base (SPEC §4.11, requirement 1).
	BrokenOnBase     []string              `json:"broken_on_base,omitempty"`
	ScopedTimeout    *domain.ScopedTimeout `json:"scoped_timeout,omitempty"`
	DurationMs       *int64                `json:"duration_ms,omitempty"`
	PackageDurations map[string]int64      `json:"package_durations,omitempty"`
	// FailedTests carries failing Go packages and any named tests for the node's batch retry.
	FailedTests         map[string][]string `json:"-"`
	CompilerDiagnostics []string            `json:"-"`
	// MissingTestPackage names a Go test target that does not exist in this checkout.
	MissingTestPackage string `json:"-"`
}

// Verifier runs one deterministic acceptance check out of process (SPEC §12.1–§12.2).
type Verifier interface {
	Verify(ctx context.Context, req VerifyRequest) (VerifyResult, error)
}

// NotifyRequest sends an inbox notification to a secondary channel (SPEC §7.4, §8.2, §12.1).
type NotifyRequest struct {
	DeliveryID domain.ID        `json:"delivery_id,omitempty"`
	Link       string           `json:"link,omitempty"`      // portal hash route of the pushed item; append to the portal URL
	Recipient  domain.ID        `json:"recipient,omitempty"` // member ID for this delivery
	Tier       domain.InboxTier `json:"tier"`
	Text       string           `json:"text"`
}

// NotifyResult reports whether the secondary channel accepted delivery (SPEC §12.1).
type NotifyResult struct {
	Accepted bool   `json:"accepted"`
	Reason   string `json:"reason,omitempty"`
}

// Notifier delivers P0 alerts and digests to a secondary channel (SPEC §7.4, §8.2, §12.1).
type Notifier interface {
	Notify(ctx context.Context, req NotifyRequest) (NotifyResult, error)
}
