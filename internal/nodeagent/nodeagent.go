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
	// §8.3, requirement 2), called once at `node run --host-l3` startup and
	// again on each heartbeat cadence to renew it.
	RequestHostL3(ctx context.Context, req kernel.HostL3Request) (domain.HostedL3Lease, error)
	Heartbeat(ctx context.Context, req kernel.HeartbeatRequest) (kernel.HeartbeatResult, error)
	// LiveMessages pulls pending `teuet say` notes for the node's active leases and
	// reports delivery for ones it already handed to a runtime (SPEC §2.7). Called on the same cadence as Heartbeat.
	LiveMessages(ctx context.Context, req kernel.LiveMessagesRequest) (kernel.LiveMessagesResult, error)
	// SyncNodeRuntimes keeps the node's own declaration's runtimes field current with the
	// runtimes it was started with (SPEC §9.3).
	SyncNodeRuntimes(ctx context.Context, req kernel.SyncNodeRuntimesRequest) (domain.Node, error)
	ReportProbe(ctx context.Context, req kernel.ReportProbeRequest) (domain.PoolSnapshot, error)
	// ReportLoginChallenge hands L0 a device-login challenge an adapter returned after its own
	// non-interactive login attempt could not complete without a human (SPEC §8.1). The URL
	// travels only on this one call; the node never persists it either.
	ReportLoginChallenge(ctx context.Context, req kernel.ReportLoginChallengeRequest) (domain.Ask, error)
	RecordReceipt(ctx context.Context, req kernel.RunReceipt) (domain.Run, error)
	CheckSideEffect(ctx context.Context, req kernel.CheckSideEffectRequest) (kernel.CheckSideEffectResult, error)
	RecordSideEffect(ctx context.Context, req kernel.RecordSideEffectRequest) (domain.SideEffect, error)
	// ResolveSideEffect reports what a publisher said about an open external change (SPEC §4.10).
	ResolveSideEffect(ctx context.Context, req kernel.ResolveSideEffectRequest) (domain.SideEffect, error)
	ApplyCoordinatorDecision(ctx context.Context, req kernel.ApplyCoordinatorDecisionRequest) (kernel.ApplyCoordinatorDecisionResult, error)
	SubmitAuditFindings(ctx context.Context, req kernel.SubmitAuditFindingsRequest) ([]domain.AuditFinding, error)
	SubmitProposal(ctx context.Context, req kernel.SubmitProposalRequest) (domain.Proposal, error)
	RecordShadowResult(ctx context.Context, req kernel.RecordShadowResultRequest) (domain.ShadowObservation, error)
	// RepositoryIDs lets `node run --repo` validate repository registrations.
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
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*s = RuntimeSpec(raw.runtimeSpecFields)
	s.declarations = &raw
	if s.Reserve != nil && (*s.Reserve < 0 || *s.Reserve >= 100) {
		return errors.New("reserve must be at least 0 and below 100")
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
	NodeID            domain.ID
	CASRoot           string
	CASPresigner      CASPresigner // optional team-mode presigned direct-upload client (SPEC §4.1, §11.3)
	HTTPClient        *http.Client // optional HTTP client used for presigned CAS PUT uploads
	HeartbeatInterval time.Duration
	ProbeInterval     time.Duration
	PollInterval      time.Duration
	Concurrency       int // worker slots in Run; values below 1 mean 1, except 0 with HostL3 (L3-only host)
	// VerifierConcurrency caps how many verifier (heavy probe/suite) runs this node
	// executes at once, independent of Concurrency's worker slots (SPEC §4,
	// requirement 4: verification that scales). Values below 1 default to
	// max(1, runtime.NumCPU()/8): a node that let every slot run a full suite at once
	// is the load problem this cap exists to bound.
	VerifierConcurrency int
	// MergeConcurrency is the number of slots Run keeps dedicated to merge leases, on
	// top of Concurrency's worker slots (SPEC §4, requirement 6): merge runs are
	// short and deterministic and must never wait for a model slot. 0 (the default)
	// adds none -- merge leases are claimed through the ordinary worker slots, same
	// as before this existed; `node run` sets it for a real deployment.
	MergeConcurrency int
	Runtimes         []RuntimeSpec
	RepoRoots        map[domain.ID]string
	// DrainTimeout bounds how long Run waits, once claimCtx is cancelled, for
	// in-flight runs to finish on their own before cancelling them too (the
	// lease_lost path). Values at or below zero use a 20-minute default.
	DrainTimeout time.Duration
	// StateDir holds the node-local 0600 adapter process registry (SPEC §9.11): one
	// row per run currently executing through an adapter, so a node restarted after a
	// crash can find and reap any adapter process group it left running. Empty disables
	// the registry and the startup reap; L0 never kills anything, and the node touches
	// only processes it recorded itself (K1).
	StateDir string
	// IsolateUserConfig makes every runtime adapter run with project-only settings
	// (`node run --isolate-user-config`): the node owner's global instructions, memory,
	// skills, hooks, and MCP servers are excluded, while credentials and tools stay
	// available (SPEC §9.3, §12.2; dossier id-CL3YPEOZX3ADR7KV5NA67HHPIN).
	IsolateUserConfig bool
	// HostL3 makes `node run` keep one L3 agent session alive for the named member, in a
	// tmux window (or a plain child process when tmux is absent from PATH), started with
	// the L3 brief and instructed to loop on `teuet l3 wait` (SPEC §8.3,
	// requirement 1). nil (the default) hosts nothing.
	HostL3 *HostL3Spec
	// Stderr receives operator-facing warnings (such as hosted-L3 startup errors); defaults to os.Stderr.
	Stderr io.Writer
	// Version is this node's own currently running release version (SPEC requirement 1-4),
	// e.g. "v0.2.0", wired from the same build stamp `teuet version` reports. Empty skips
	// every self-upgrade check below: a node built without a release version only ever
	// upgrades manually, via `teuet node upgrade`.
	Version string
	// UpgradePolicy is this node's self-upgrade posture (SPEC requirement 2); the zero
	// value behaves as UpgradeModeNotify, matching ParseUpgradePolicy's own default.
	UpgradePolicy UpgradePolicy
	// Upgrader drives an auto-policy node's actual upgrade attempt (SPEC requirement 2-3).
	// Nil makes an auto policy a no-op (there is nothing configured to upgrade with), the
	// same as if it were notify.
	Upgrader *Upgrader
	// UpgradeCheckInterval is how often this node checks the target version its last
	// heartbeat advertised against its own policy (SPEC requirement 2); defaults to 10
	// minutes, jittered. Independent of HeartbeatInterval: checking a locally-held target
	// version costs nothing, but an auto policy's check can download a release tarball, so
	// it runs far less often than the heartbeat that merely learns the target.
	UpgradeCheckInterval time.Duration
	// ConfigFile is the node home config file (node.json) watched on every heartbeat for
	// live runtime and concurrency changes without restarting (SPEC §9.3). Empty disables reload.
	ConfigFile string
	// FixedRuntimes, FixedConcurrency, and FixedVerifierConcurrency mark settings supplied
	// by CLI flags so they stay fixed until the next start even when ConfigFile changes.
	FixedRuntimes            bool
	FixedConcurrency         bool
	FixedVerifierConcurrency bool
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
	// runCtx itself is cancelled or Config.DrainTimeout elapses. Run returns nil once
	// draining is complete (SPEC §8.1, §8.3).
	Run(claimCtx, runCtx context.Context) error
	// Draining reports whether the node has entered the drain state above.
	Draining() bool
}
