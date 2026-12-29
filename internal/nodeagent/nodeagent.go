// Package nodeagent implements the pull-only execution host process that qualifies runtimes,
// probes credential pools, pulls run leases, prepares sandboxed worktrees, supervises adapters
// and merge/verifier runs, heartbeats, and submits fenced receipts (SPEC §4.1, §8.1, §8.3, §9.1–§9.4, §12.2).
// It never opens SQLite or imports internal/store (SPEC §1.3 K1).
package nodeagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

// CASPresigner requests short-lived pre-signed CAS upload URLs from L0 in team mode (SPEC §4.1, §11.3).
// The agent uses Config.CASPresigner or the kernel client's implementation. Without either, artifacts stay in CASRoot.
type CASPresigner interface {
	PresignCASUpload(ctx context.Context, sha256 domain.Hash, size int64) (cas.PresignedURL, error)
}

// TerminalDossierLister lets the node learn which of its dossiers have left the active lifecycle,
// so their worktrees can be reclaimed. Without it, worktrees are never reclaimed.
type TerminalDossierLister interface {
	TerminalDossiers(ctx context.Context, ids []domain.ID) ([]domain.ID, error)
}

// DiscoveredRuntime reports one runtime adapter discovered and keyless-probed during `teuet join` (SPEC §7.7, §12.2).
type DiscoveredRuntime struct {
	Spec        RuntimeSpec             `json:"spec"`
	Qualified   bool                    `json:"qualified"`
	ProbeResult plugin.ProbeSuiteResult `json:"probe_result"`
	Error       string                  `json:"error,omitempty"`
}

// KernelClient is the node-authenticated transport to the L0 watcher socket (SPEC §8.3, §9.2).
// Authentication tokens live strictly in the transport layer and never appear in request payloads.
type KernelClient interface {
	PullLease(ctx context.Context, req kernel.PullLeaseRequest) (kernel.PullLeaseResult, error)
	// RequestHostL3 asks L0 for the epoch-fenced lease to host a member's L3 (SPEC
	// §7.8), renews it on the heartbeat cadence and releases it after an orderly stop.
	RequestHostL3(ctx context.Context, req kernel.HostL3Request) (domain.HostedL3Lease, error)
	Heartbeat(ctx context.Context, req kernel.HeartbeatRequest) (kernel.HeartbeatResult, error)
	// LiveMessages pulls pending `teuet say` notes for the node's active leases and
	// reports delivery for ones it already handed to a runtime (SPEC §2.7). Called on the same cadence as Heartbeat.
	LiveMessages(ctx context.Context, req kernel.LiveMessagesRequest) (kernel.LiveMessagesResult, error)
	// SyncNodeDeclaration keeps the runtimes and repositories of the node's own declaration
	// current with its configuration (SPEC §9.3).
	SyncNodeDeclaration(ctx context.Context, req kernel.SyncNodeDeclarationRequest) (domain.Node, error)
	ReportProbe(ctx context.Context, req kernel.ReportProbeRequest) (domain.PoolSnapshot, error)
	// ReportLoginChallenge hands L0 a device-login challenge an adapter returned after its own
	// non-interactive login attempt could not complete without a human (SPEC §8.1). The URL
	// travels only on this one call; the node never persists it either.
	ReportLoginChallenge(ctx context.Context, req kernel.ReportLoginChallengeRequest) (domain.Alert, error)
	RecordReceipt(ctx context.Context, req kernel.RunReceipt) (domain.Run, error)
	CheckSideEffect(ctx context.Context, req kernel.CheckSideEffectRequest) (kernel.CheckSideEffectResult, error)
	RecordSideEffect(ctx context.Context, req kernel.RecordSideEffectRequest) (domain.SideEffect, error)
	// ResolveSideEffect reports what a publisher said about an open external change (SPEC §12.4).
	ResolveSideEffect(ctx context.Context, req kernel.ResolveSideEffectRequest) (domain.SideEffect, error)
	ApplyCoordinatorDecision(ctx context.Context, req kernel.ApplyCoordinatorDecisionRequest) (kernel.ApplyCoordinatorDecisionResult, error)
	SubmitAuditFindings(ctx context.Context, req kernel.SubmitAuditFindingsRequest) ([]domain.AuditFinding, error)
	SubmitProposal(ctx context.Context, req kernel.SubmitProposalRequest) (domain.Proposal, error)
	RecordShadowResult(ctx context.Context, req kernel.RecordShadowResultRequest) (domain.ShadowObservation, error)
	// RepositoryIDs lets `node run` validate repository registrations.
	RepositoryIDs(ctx context.Context) ([]domain.ID, error)
}

// Worktree describes a prepared sandbox worktree and its external common Git directory (SPEC §9.4).
type Worktree struct {
	Path         string
	CommonGitDir string
	Branch       string
}

// WorktreeManager prepares isolated worker/reviewer worktrees without contacting any remote (SPEC §9.4, §9.6).
// An empty baseRef uses the primary checkout's HEAD.
type WorktreeManager interface {
	Prepare(ctx context.Context, repoRoot string, dossierID, runID domain.ID, readOnly bool, baseRef string) (Worktree, error)
	ChangedPaths(ctx context.Context, worktreePath string) ([]string, error)
}

// RuntimeSpec binds an adapter command to a pool and its resolved model capabilities.
type RuntimeSpec struct {
	Name              string                       `json:"name"`
	Vendor            string                       `json:"vendor,omitempty"`
	Command           string                       `json:"command"`
	Args              []string                     `json:"args"`
	PoolID            domain.ID                    `json:"pool_id"`
	Models            []string                     `json:"models"`
	ModelCapabilities []domain.ModelCapability     `json:"model_capabilities,omitempty"`
	TierLines         map[domain.ModelTier]float64 `json:"tier_lines,omitempty"`
	Source            string                       `json:"source,omitempty"`
	Reserve           *float64                     `json:"reserve,omitempty"`
	Date              string                       `json:"date,omitempty"`

	declarations *runtimeJSON
	profiles     []ModelProfile
}

// fullyReserved reports that the fleet uses nothing of this account through this runtime.
func (s RuntimeSpec) fullyReserved() bool { return s.Reserve != nil && *s.Reserve == 100 }

type runtimeSpecFields RuntimeSpec

type runtimeJSON struct {
	runtimeSpecFields
	Models       []json.RawMessage `json:"models"`
	Capabilities []json.RawMessage `json:"model_capabilities,omitempty"`
}

// Keep the owner's facts when saving a joined profile.
func (s RuntimeSpec) MarshalJSON() ([]byte, error) {
	if s.declarations == nil {
		return json.Marshal(runtimeSpecFields(s))
	}
	raw := *s.declarations
	raw.runtimeSpecFields = runtimeSpecFields(s)
	return json.Marshal(raw)
}

func (s *RuntimeSpec) UnmarshalJSON(data []byte) error {
	var raw runtimeJSON
	if err := domain.DecodeJSON(data, &raw, json.DefaultOptionsV1(), domain.RejectUnknownFields); err != nil {
		return err
	}
	*s = RuntimeSpec(raw.runtimeSpecFields)
	s.declarations = &raw
	if s.Reserve != nil && (*s.Reserve < 0 || *s.Reserve > 100) {
		return errors.New("reserve must be at least 0 and at most 100")
	}
	if s.Date != "" {
		if _, err := time.Parse(time.DateOnly, s.Date); err != nil {
			return fmt.Errorf("invalid declaration date %q: %w", s.Date, err)
		}
	}
	tiers := domain.RoutingTiers()
	if s.TierLines != nil {
		for i, tier := range tiers {
			line, ok := s.TierLines[tier]
			if !ok || len(s.TierLines) != len(tiers) || (i > 0 && line <= s.TierLines[tiers[i-1]]) {
				return errors.New("tier_lines requires increasing low, mid, high and strong scores")
			}
		}
	}

	type modelDeclaration struct {
		capability domain.ModelCapability
		profiles   []ModelProfile
	}
	declared := make(map[string]modelDeclaration)
	for _, elem := range slices.Concat(raw.Models, raw.Capabilities) {
		if bytes.HasPrefix(bytes.TrimSpace(elem), []byte{'"'}) {
			var name string
			if err := json.Unmarshal(elem, &name); err != nil {
				return fmt.Errorf("invalid model name: %w", err)
			}
			name = strings.TrimSpace(name)
			if name == "" {
				return errors.New("model name must not be empty")
			}
			if !slices.Contains(s.Models, name) {
				s.Models = append(s.Models, name)
			}
			continue
		}
		cap, profiles, err := s.resolveModel(elem)
		if err != nil {
			return err
		}
		if !slices.Contains(s.Models, cap.Name) {
			s.Models = append(s.Models, cap.Name)
		}
		declared[cap.Name] = modelDeclaration{cap, profiles}
	}
	for _, name := range s.Models {
		if model, ok := declared[name]; ok {
			s.ModelCapabilities = append(s.ModelCapabilities, model.capability)
			s.profiles = append(s.profiles, model.profiles...)
		}
	}
	s.Name, s.Vendor, s.Command = strings.TrimSpace(s.Name), strings.TrimSpace(s.Vendor), strings.TrimSpace(s.Command)
	if s.Name == "" || s.Command == "" {
		return errors.New("runtime JSON requires name and command")
	}
	return nil
}

// ModelProfile describes the local facts and resolved tier displayed by node doctor.
type ModelProfile struct {
	Model, Effort, Basis string
	Tier                 domain.ModelTier
	Score, Cost          *float64
}

func (s RuntimeSpec) ModelProfiles() []ModelProfile { return s.profiles }

func (s RuntimeSpec) resolveModel(data []byte) (domain.ModelCapability, []ModelProfile, error) {
	var raw struct {
		domain.ModelCapability
		Efforts []json.RawMessage `json:"efforts"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return domain.ModelCapability{}, nil, fmt.Errorf("invalid model capability: %w", err)
	}
	var profiles []ModelProfile
	seen := map[string]bool{}
	tiers := domain.RoutingTiers()
	ceiling := -1
	for _, elem := range raw.Efforts {
		var effort domain.EffortProfile
		if err := json.Unmarshal(elem, &effort); err != nil {
			return domain.ModelCapability{}, nil, err
		}
		var facts struct {
			Score *float64 `json:"score"`
		}
		if bytes.HasPrefix(bytes.TrimSpace(elem), []byte{'{'}) {
			if err := json.Unmarshal(elem, &facts); err != nil {
				return domain.ModelCapability{}, nil, fmt.Errorf("model %q effort %q: %w", raw.Name, effort.Name, err)
			}
		}
		if facts.Score != nil && effort.Tier != "" {
			return domain.ModelCapability{}, nil, fmt.Errorf("model %q effort %q declares both score and tier", raw.Name, effort.Name)
		}
		effort.Name = strings.ToLower(strings.TrimSpace(effort.Name))
		effort.Tier = domain.ModelTier(strings.ToLower(strings.TrimSpace(string(effort.Tier))))
		basis := "hand-set"
		switch {
		case facts.Score != nil:
			if s.TierLines == nil {
				return domain.ModelCapability{}, nil, fmt.Errorf("model %q effort %q has a score without tier_lines", raw.Name, effort.Name)
			}
			basis = "derived"
			for _, tier := range tiers {
				if *facts.Score >= s.TierLines[tier] {
					effort.Tier = tier
				}
			}
		case effort.Tier == "":
			basis, effort.Tier = "missing", domain.TierLow
		case !effort.Tier.Valid():
			return domain.ModelCapability{}, nil, fmt.Errorf("model %q effort %q has unknown tier %q", raw.Name, effort.Name, effort.Tier)
		}
		if seen[effort.Name] {
			continue
		}
		seen[effort.Name] = true
		ceiling = max(ceiling, slices.Index(tiers[:], effort.Tier))
		if effort.Name == "" || (effort.Cost != nil && *effort.Cost < 0) {
			return domain.ModelCapability{}, nil, fmt.Errorf("model %q has invalid effort %q", raw.Name, effort.Name)
		}
		if effort.Tier != "" {
			raw.ModelCapability.Efforts = append(raw.ModelCapability.Efforts, effort)
		}
		_, cost := raw.ModelCapability.EffortTierCost(effort)
		profiles = append(profiles, ModelProfile{strings.TrimSpace(raw.Name), effort.Name, basis, effort.Tier, facts.Score, cost})
	}
	cap, err := domain.NormalizeModelCapability(raw.ModelCapability)
	if ceiling >= 0 {
		cap.Tier = tiers[ceiling]
	} else if len(profiles) != 0 {
		cap.Tier, cap.Tags = domain.TierLow, []string{"rebase"}
	}
	return cap, profiles, err
}

// Config configures one pull-only node agent process (SPEC §4.1, §8.1, §8.3, §9.3–§9.4).
type Config struct {
	NodeConfig        // what the process started with, except the live settings a reload replaces under agent.mu
	NodeID            domain.ID
	CASRoot           string
	CASPresigner      CASPresigner // optional team-mode presigned direct-upload client (SPEC §4.1, §11.3)
	HTTPClient        *http.Client // optional HTTP client used for presigned CAS PUT uploads
	HeartbeatInterval time.Duration
	ProbeInterval     time.Duration
	PollInterval      time.Duration
	// DrainTimeout bounds how long Run waits, once claimCtx is cancelled, for
	// in-flight runs to finish on their own before cancelling them too (the
	// lease_lost path). Values at or below zero derive the wait from the active
	// runs' wall limits (at least DefaultRunWall) plus margin to end, deliver,
	// and report (DefaultDrainTimeout under the default wall limit).
	DrainTimeout time.Duration
	// StateDir holds the node-local 0600 adapter process registry (SPEC §9.11): one
	// row per run currently executing through an adapter, so a node restarted after a
	// crash can find and reap any adapter process group it left running. Empty disables
	// the registry and the startup reap; L0 never kills anything, and the node touches
	// only processes it recorded itself (K1).
	StateDir string
	// Stderr receives operator-facing warnings (such as hosted-L3 startup errors); defaults to os.Stderr.
	Stderr io.Writer
	// CLITarget holds the global `teuet` flags that select the home and server of this process,
	// for the commands the host of an L3 runs.
	CLITarget []string
	// FormatL3News renders the lines `teuet l3 wait` prints, for the wake of a hosted L3 (SPEC §7.8).
	FormatL3News func(domain.WaitInboxResult) string
	// Version is this node's own currently running release version (SPEC requirement 1-4),
	// e.g. "v0.2.0", wired from the same build stamp `teuet version` reports. Empty skips
	// every self-upgrade check below: a node built without a release version only ever
	// upgrades manually, via `teuet node upgrade`.
	Version string
	// Upgrader drives an auto-policy node's actual upgrade attempt (SPEC requirement 2-3).
	// Nil makes an auto policy a no-op (there is nothing configured to upgrade with), the
	// same as if it were notify.
	Upgrader *Upgrader
	// HostHandover is what the process that this one replaced gave to ExecHost, so
	// the hosted L3 continues under the same lease. It carries no secret.
	HostHandover string
	// UpgradeCheckInterval is how often this node checks the target version its last
	// heartbeat advertised against its own policy (SPEC requirement 2); defaults to 10
	// minutes, jittered. Independent of HeartbeatInterval: checking a locally-held target
	// version costs nothing, but an auto policy's check can download a release tarball, so
	// it runs far less often than the heartbeat that merely learns the target.
	UpgradeCheckInterval time.Duration
	// ConfigFile is the node home config file (node.json) watched on every heartbeat for
	// live changes without restarting (SPEC §9.3). Empty disables reload.
	ConfigFile string
	// ReadNamedResources samples local resource activity for worker heartbeats.
	ReadNamedResources func() map[string]domain.NamedResourceStatus
	// PrepareRepoRoots resolves and checks the repo_roots of a changed ConfigFile exactly as the
	// start of the process did with its own. Nil takes them as they are.
	PrepareRepoRoots func(context.Context, map[domain.ID]string) (map[domain.ID]string, error)
	// Machine returns live host CPU set and memory readings. Nil uses CurrentMachine.
	Machine func() Machine
}

// Agent runs the pull-only node execution lifecycle (SPEC §4.1, §8.1, §8.3, §9.4, §12.2).
type Agent interface {
	// Qualify runs the runtime qualification probe suite before any runtime is reported routable
	// (SPEC §12.2). A runtime that fails qualification does not stop the others: its failure is
	// reported through ReportProbe and it is retried in the background (SPEC §4.3, §8.1, §8.3).
	// The returned error joins every runtime's failure for logging; check QualifiedRuntimes to
	// decide whether to abort.
	Qualify(ctx context.Context) error
	// QualifiedRuntimes reports the runtime names this node can actually execute right now: what
	// Qualify (and any later background requalification) started successfully (SPEC §4.3, §8.3).
	QualifiedRuntimes() []string
	// RunOnce pulls and executes at most one leased run for deterministic tests (SPEC §4.1).
	RunOnce(ctx context.Context) (worked bool, err error)
	// RunUntilLeased polls at PollInterval for up to timeout for `node run --once` (SPEC §4.1).
	RunUntilLeased(ctx context.Context, timeout time.Duration, target *dispatch.AcceptanceTarget) (worked bool, err error)
	// Run executes the steady-state poll, probe, and heartbeat loops. When claimCtx is
	// cancelled (SIGTERM/SIGINT), the node drains: it stops claiming new leases
	// immediately but keeps heartbeating and lets runs already leased finish and
	// report normally. A run is cancelled, exactly as today (lease_lost), only once
	// runCtx itself is cancelled or the drain limit elapses. Run returns nil once
	// draining is complete (SPEC §8.1, §8.3).
	Run(claimCtx, runCtx context.Context) error
	// Draining reports whether the node has entered the drain state above.
	Draining() bool
}
