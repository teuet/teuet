package domain

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Objective is a human-entered planning record; lower ranks have higher priority (SPEC §1.2, §7.3).
type Objective struct {
	Owner     ID        `json:"owner,omitempty"`
	StartsOn  string    `json:"starts_on,omitempty"`
	DueOn     string    `json:"due_on,omitempty"`
	Expected  *Expected `json:"expected,omitempty"`
	Deadline  *Deadline `json:"deadline,omitempty"`
	Plan      *GoalPlan `json:"plan,omitempty"` // Derived for planning views.
	ID        ID        `json:"id"`
	Title     string    `json:"title"`
	Priority  int       `json:"priority"`
	Closed    bool      `json:"closed,omitempty"`
	CreatedBy Principal `json:"created_by"`
	CreatedAt time.Time `json:"created_at"`
	Handle
}

// KeyResult is a planning record under exactly one Objective (SPEC §2.6). A KR becomes ACHIEVED
// when a human closes it (`kr close`); ClosedAt records when. Achieved KRs stay visible, never hidden.
type KeyResult struct {
	Owner              ID         `json:"owner,omitempty"`
	StartsOn           string     `json:"starts_on,omitempty"`
	DueOn              string     `json:"due_on,omitempty"`
	Expected           *Expected  `json:"expected,omitempty"`
	Plan               *GoalPlan  `json:"plan,omitempty"` // Derived for planning views.
	TargetValue        string     `json:"target_value,omitempty"`
	CurrentValue       string     `json:"current_value,omitempty"`
	CurrentValueStatus string     `json:"current_value_status,omitempty"` // Derived for planning views.
	Recheck            string     `json:"recheck,omitempty"`              // percent of closing items checked again (SPEC §5.6), empty for the weekly draw
	Deadline           *Deadline  `json:"deadline,omitempty"`
	ID                 ID         `json:"id"`
	ObjectiveID        ID         `json:"objective_id"`
	Title              string     `json:"title"`
	Paused             bool       `json:"paused"`
	Closed             bool       `json:"closed,omitempty"`
	ClosedAt           *time.Time `json:"closed_at,omitempty"`
	CreatedBy          Principal  `json:"created_by"`
	CreatedAt          time.Time  `json:"created_at"`
	Handle
}

// PrunedDossier names one cancelled dossier removed with the Key Result that held it, so its id
// and title survive on the removal's audit event even though the dossier row itself is gone (K3).
type PrunedDossier struct {
	ID    ID     `json:"id"`
	Title string `json:"title"`
}

// OKRPruneRecord names a closed Objective or Key Result in the prune plan (SPEC §2.6).
// Removed records keep their history in the audit log (K3). Kept records give the reason.
type OKRPruneRecord struct {
	ID              ID              `json:"id"`
	Kind            EntityKind      `json:"kind"`
	Handle          string          `json:"handle"`
	Title           string          `json:"title"`
	MovedDossierIDs []ID            `json:"moved_dossier_ids,omitempty"`
	RemovedDossiers []PrunedDossier `json:"removed_dossiers,omitempty"`
	Reason          string          `json:"reason,omitempty"`
}

// OKRPruneReport lists the closed Objectives and Key Results that currently hold no dossier, or
// hold only unprotected, cancelled dossiers (SPEC §2.6), and which closed goals
// surviving dependencies keep. Applied is true when `--apply` ran the plan.
type OKRPruneReport struct {
	Removed []OKRPruneRecord `json:"removed"`
	Kept    []OKRPruneRecord `json:"kept,omitempty"`
	Applied bool             `json:"applied"`
}

// ObjectiveStatus is the L0-computed display status of an Objective (SPEC §2.6, §14.1). It is never
// stored: it is derived each read from Closed, KR achievement, and in-flight dossier work (K4).
type ObjectiveStatus string

const (
	// ObjectiveDone: open, has at least one Key Result, and every Key Result is achieved (closed).
	ObjectiveDone ObjectiveStatus = "done"
	// ObjectiveInProgress: open, not done, and has a dossier that is open, running, or delivered.
	ObjectiveInProgress ObjectiveStatus = "in_progress"
	// ObjectiveIdle: open, not done, nothing in flight, and at least one non-cancelled dossier
	// exists: work landed under this Objective but no Key Result has been closed yet (SPEC §2.6).
	ObjectiveIdle ObjectiveStatus = "idle"
	// ObjectiveNext: open, not done, nothing in flight, and no non-cancelled dossier exists.
	ObjectiveNext ObjectiveStatus = "next"
	// ObjectiveArchived: closed by a human with `objective close`; excluded from Goals/Board/Now by default.
	ObjectiveArchived ObjectiveStatus = "archived"
)

// DossierState is the six-state lifecycle (SPEC §3).
type DossierState string

const (
	DossierOpen      DossierState = "open"
	DossierRunning   DossierState = "running"
	DossierDelivered DossierState = "delivered"
	DossierConfirmed DossierState = "confirmed"
	DossierParked    DossierState = "parked"
	DossierCancelled DossierState = "cancelled"
)

// WaitingOn is computed by L0 for visibility (SPEC §2.1, §3.2).
type WaitingOn string

const (
	WaitNone     WaitingOn = "none"
	WaitDeps     WaitingOn = "deps"
	WaitNode     WaitingOn = "node"
	WaitQuota    WaitingOn = "quota"
	WaitBudget   WaitingOn = "budget"
	WaitL2       WaitingOn = "l2"
	WaitL3       WaitingOn = "l3"
	WaitHuman    WaitingOn = "human"
	WaitTime     WaitingOn = "time"
	WaitExternal WaitingOn = "external"
)

// ComplexityTier is the coarse task size used for routing and metrics (SPEC §2.1, §13.2).
type ComplexityTier string

const (
	ComplexityS ComplexityTier = "S"
	ComplexityM ComplexityTier = "M"
	ComplexityL ComplexityTier = "L"
)

// CheckKind identifies an acceptance check's evidence source (SPEC §2.1, §3.4).
type CheckKind string

const (
	CheckProbe    CheckKind = "probe"
	CheckMutation CheckKind = "mutation"
	CheckHuman    CheckKind = "human"
	CheckReview   CheckKind = "review"
)

// IsCommand reports whether the verifier runs this kind of check.
func (k CheckKind) IsCommand() bool {
	return k == CheckProbe || k == CheckMutation
}

// ScopedCheckID names the scoped go test check, which the verifier can add (SPEC §4.11).
const ScopedCheckID ID = "scoped-go-test"

// ScopedCheckSpec asks the verifier to select the affected Go packages at delivery time.
const ScopedCheckSpec = "scoped Go tests"

// ScopedMoveUnavailable retains the prior red-base wait when the node cannot prove a branch advance.
const ScopedMoveUnavailable = "the publication target has no available descendant of the previous scoped base"

// ScopedRetry tells a verifier to run a pending scoped check again.
type ScopedRetry struct {
	Implicit     bool   `json:"implicit,omitempty"`
	BaseOID      string `json:"base_oid,omitempty"`      // Target commit that released the wait.
	PreviousBase string `json:"previous_base,omitempty"` // Prior comparison base must be its ancestor.
}

// ItemBaseEnv names the variable that gives a check command the base of the item's first delivery.
const ItemBaseEnv = "TEUET_ITEM_BASE"

// ReadsBase reports whether the check compares the delivery with its base, so that it says nothing
// about a later commit of the branch.
func (c Check) ReadsBase() bool {
	return c.Kind == CheckMutation || c.FailOnBase || strings.Contains(c.Spec, ItemBaseEnv)
}

// Check is one acceptance criterion in an intent revision (SPEC §2.1).
type Check struct {
	ID       ID        `json:"id"`
	Kind     CheckKind `json:"kind"`
	Spec     string    `json:"spec"`
	Required bool      `json:"required"`
	// FailOnBase asks the verifier to prove the probe fails on the dossier's base commit
	// and passes on the delivery; valid only for kind=probe (SPEC §2.1, §3.4).
	FailOnBase bool `json:"fail_on_base,omitempty"`
	// Final skips the automatic retry after a command check reports a failure.
	Final bool `json:"final,omitempty"`
	// BeforeLanding requires a pass on the candidate commit before the branch moves.
	BeforeLanding bool `json:"before_landing,omitempty"`
	// RuleID names the rule L0 added the check for; it is empty on a check of the item's own.
	RuleID ID `json:"rule_id,omitempty"`
}

// Validate reports whether the check's fields are mutually consistent (SPEC §2.1).
func (c Check) Validate() error {
	if c.Kind == "spot_check" {
		return fmt.Errorf("acceptance check %q: the kind spot_check was removed; use kind human", c.ID)
	}
	if c.FailOnBase && c.Kind != CheckProbe {
		return fmt.Errorf("fail_on_base is only valid for probe checks, not kind %q", c.Kind)
	}
	if c.Final && !c.Kind.IsCommand() {
		return fmt.Errorf("final is only valid for command checks")
	}
	if c.BeforeLanding && (!c.Required || !c.Kind.IsCommand() || c.ID == ScopedCheckID) {
		return fmt.Errorf("before_landing requires a required command check other than scoped-go-test")
	}
	return nil
}

// MaxTitleRunes bounds an explicit dossier title.
const MaxTitleRunes = 80

// IntentDraft supplies the content of a new intent revision (SPEC §2.1).
//
// Title is an optional short name (at most MaxTitleRunes) set by whoever files the work. It is presentation, not
// acceptance: it is not part of the content hash and `dossier retitle` changes it without a new revision.
type IntentDraft struct {
	Goal        string  `json:"goal"`
	Title       string  `json:"title,omitempty"`
	Acceptance  []Check `json:"acceptance"`
	DesignFirst bool    `json:"design_first,omitempty"`
}

// ContentHash hashes the goal, acceptance and design flag in their original wire format.
func (d IntentDraft) ContentHash() (Hash, error) {
	canonical := struct {
		Goal        string  `json:"goal"`
		Acceptance  []Check `json:"acceptance"`
		DesignFirst bool    `json:"design_first,omitempty"`
	}{Goal: d.Goal, Acceptance: NonNilSlice(d.Acceptance), DesignFirst: d.DesignFirst}
	data, err := json.Marshal(canonical)
	if err != nil {
		return "", err
	}
	return SHA256Hex(data), nil
}

// HasMutationCheck reports whether the author opted in to mutation verification.
func (d IntentDraft) HasMutationCheck() bool {
	for _, check := range d.Acceptance {
		if check.Kind == CheckMutation {
			return true
		}
	}
	return false
}

// HasRequiredCommandCheck reports whether a required check is one the verifier runs (probe or mutation).
func (d IntentDraft) HasRequiredCommandCheck() bool {
	for _, check := range d.Acceptance {
		if check.Required && check.Kind.IsCommand() {
			return true
		}
	}
	return false
}

// HasRequiredFailOnBaseCheck reports whether a required command check declares fail_on_base.
func (d IntentDraft) HasRequiredFailOnBaseCheck() bool {
	for _, check := range d.Acceptance {
		if check.Required && check.Kind.IsCommand() && check.FailOnBase {
			return true
		}
	}
	return false
}

// Intent is a kernel-numbered, content-hashed goal and checklist (SPEC §2.1).
type Intent struct {
	IntentDraft
	Rev    Revision `json:"rev"`
	SHA256 Hash     `json:"sha256"`
}

// RepoTarget names a repository and optional path hints (SPEC §2.1).
//
// Tagged snake_case like every other wire type; a one-time migration rewrote the
// RepoID/PathsHint keys of ledgers written before that change so decoding stays a single path.
type RepoTarget struct {
	RepoID    ID       `json:"repo_id"`
	PathsHint []string `json:"paths_hint"`
	// Branch is the full ref the item lands on in this repository, set when the item gets the
	// repository. Empty leaves it to a ref binding, else refs/heads/main.
	Branch                string `json:"branch,omitempty"`
	PreserveDirtyCheckout bool   `json:"preserve_dirty_checkout,omitempty"`
	// Place is the name of the repository when it is an external place, and Publishes whether that
	// place had a publisher when L0 set both (SPEC §4.10).
	Place     string `json:"place,omitempty"`
	Publishes bool   `json:"publishes,omitempty"`
}

// SingleRepo returns the repository of a single-repository dossier.
func (d Dossier) SingleRepo() ID {
	if len(d.RepoTargets) == 1 {
		return d.RepoTargets[0].RepoID
	}
	return ""
}

// Place names the external place the item is for, or is empty.
func (d Dossier) Place() string {
	if len(d.RepoTargets) != 1 {
		return ""
	}
	return d.RepoTargets[0].Place
}

// Bundled reports whether the item delivers a bundle of files instead of a commit.
func (d Dossier) Bundled() bool { return len(d.RepoTargets) == 0 || d.Place() != "" }

// Operation names the place the item is one operation on, or is empty. A place with a publisher
// takes the reviewed bundle from a merge run instead.
func (d Dossier) Operation() string {
	if d.Place() == "" || d.RepoTargets[0].Publishes {
		return ""
	}
	return d.Place()
}

// HasMerge reports whether a merge run brings the reviewed delivery to its target.
func (d Dossier) HasMerge() bool { return len(d.RepoTargets) > 0 && d.Operation() == "" }

// After lists the dependencies that hold a run of role: all of them the merge, and every other
// role those that hold the start.
func (d Dossier) After(role RunRole) []ID {
	if role == RunMerge || len(d.MergeAfter) == 0 {
		return d.DependsOn
	}
	return slices.DeleteFunc(slices.Clone(d.DependsOn), func(id ID) bool { return slices.Contains(d.MergeAfter, id) })
}

// Holding lists the dependencies the item can wait for in its state.
func (d Dossier) Holding() []ID {
	if d.State == DossierDelivered {
		return d.After(RunMerge)
	}
	return d.After(RunWorker)
}

// MergeName is what clients call the merge stage when it is not a merge, or is empty.
func (d Dossier) MergeName() string {
	if d.HasMerge() && d.Bundled() {
		return StageNamePublish
	}
	return ""
}

// OperationID identifies the one operation the current goal allows on its place.
func (d Dossier) OperationID() Hash {
	return SideEffectOpID(d.ID, d.Intent.Rev, ActionDeploy, d.Place())
}

// RepositoryDelivery pins the commit artifact produced for one repository target.
//
// Deliberately untagged: it is marshaled into the dispatch delivery-manifest hash
// (internal/plugin/verifier.go) and replayed from audit history (internal/dispatch), so
// renaming its keys would invalidate manifests and history recorded before this change.
// It is not an external API surface: RunReceipt.RepoDeliveries (internal/kernel/kernel.go)
// is accepted only as node-agent input to RecordReceipt, and domain.Run, the only type the
// API returns for a run, carries no RepositoryDelivery field, so no client ever decodes one.
type RepositoryDelivery struct {
	RepoID       ID
	CommitSHA256 Hash
}

// DeliveryCommitsField names the change of a completed run that records its DeliveryCommits.
const DeliveryCommitsField = "delivery_commits"

// MaxCommitMessageBytes bounds the commit message a node hands over with a delivery.
const MaxCommitMessageBytes = 16 << 10

// DeliveryCommit is what a node says about one commit it delivers: the patch of the same
// repository that shows its diff, and its message after the secret scan of the patch.
type DeliveryCommit struct {
	CommitSHA256 Hash   `json:"commit_sha256"`
	PatchSHA256  Hash   `json:"patch_sha256,omitempty"`
	Message      string `json:"message,omitempty"`
}

// Budget holds optional dossier caps. Cost caps are in USD (SPEC §2.1, §10.1).
type Budget struct {
	TokensCap *int64         `json:"tokens_cap"`
	CostCap   *float64       `json:"cost_cap"`
	WallCap   *time.Duration `json:"wall_cap"`
}

// ParkKind records the trigger for T6 (SPEC §3.2–§3.3).
type ParkKind string

const (
	ParkSteer       ParkKind = "steer"
	ParkExternal    ParkKind = "external"
	ParkAskTimeout  ParkKind = "ask_timeout"
	ParkInactivity  ParkKind = "inactivity"
	ParkEnvironment ParkKind = "environment"
)

// ParkReason explains a park and optionally gives a UTC reactivation time (SPEC §2.1, §3.2).
type ParkReason struct {
	Kind           ParkKind   `json:"kind"`
	Text           string     `json:"text"`
	ReactivateWhen *time.Time `json:"reactivate_when,omitempty"`
}

// ConfirmBasis explains how T4 was satisfied (SPEC §3.4, §13.1).
type ConfirmBasis string

const (
	ConfirmProbe ConfirmBasis = "probe"
	ConfirmHuman ConfirmBasis = "human"
)

// Delivery identifies the evidence evaluated against the current intent (SPEC §3.2).
type Delivery struct {
	ArtifactSHA256 Hash      `json:"artifact_sha256"`
	IntentRev      Revision  `json:"intent_rev"`
	DeliveredAt    time.Time `json:"delivered_at"`
}

// WeightRemoved answers a request that names a weight.
const WeightRemoved = "the weight of an item was removed: every item is reviewed the same way; leave it out"

// DossierDraft supplies the business fields accepted by T1 (SPEC §2.1, §3.2, §10.3).
type DossierDraft struct {
	ActionToken string      `json:"action_token,omitempty"`
	Priority    *int        `json:"priority,omitempty"`
	DueOn       string      `json:"due_on,omitempty"`
	KRID        ID          `json:"kr_id"`
	Owner       ID          `json:"owner"`
	Intent      IntentDraft `json:"intent"`
	// Weight was removed. L0 refuses a draft that names one (WeightRemoved).
	Weight         string          `json:"weight,omitempty"`
	ComplexityTier *ComplexityTier `json:"complexity_tier,omitempty"`
	TaskType       string          `json:"task_type,omitempty"`
	Tags           []string        `json:"tags,omitempty"`
	DependsOn      []ID            `json:"depends_on,omitempty"`
	// RepoTargets nil means unstated (L0 fills in the only repository or refuses); an empty list
	// means the item has no outside target.
	RepoTargets          []RepoTarget `json:"repo_targets,omitzero"`
	Budget               Budget       `json:"budget"`
	MinModelTier         *ModelTier   `json:"min_model_tier,omitempty"`
	RequiredCapabilities []string     `json:"required_capabilities,omitempty"`
}

// TagDetached marks an item created with `teuet do --detach` for the creator's
// supervisor summary. The last item of a named key result still wakes L3 (SPEC §7.4).
const TagDetached = "detached"

// Setting says who set an order, a first place or a limit, when and why (SPEC §7.3).
type Setting struct {
	By     Principal `json:"by"`
	At     time.Time `json:"at"`
	Reason string    `json:"reason,omitempty"`
	Pin    bool      `json:"pin,omitempty"`
}

// Yields reports whether actor may replace s: only its author replaces what a person set, and
// only its author or a person what is pinned.
func (s *Setting) Yields(actor Principal) bool {
	return s == nil || s.By == actor || s.By.Kind != PrincipalHuman && (actor.Kind == PrincipalHuman || !s.Pin)
}

// Order is a request to replace what an item waits for. AtMerge holds only its merge.
type Order struct {
	After   []ID
	AtMerge bool
	Setting
}

// OrderResult includes the saved item and why any of its orders do not hold now.
type OrderResult struct {
	Dossier
	Released map[ID]string `json:"released,omitempty"`
}

// RunLimit caps model runs of a node or worker runs of one key result or runtime at the same time (SPEC §7.3).
type RunLimit struct {
	Scope ID  `json:"scope"` // key result ID, runtime name or node/<id>
	Max   int `json:"max"`
	Setting
}

// Dossier is the unit of work under one KR. Owner is a human principal ID (SPEC §2.1, §4.3, §6.6, §10.3).
type Dossier struct {
	DueOn                string          `json:"due_on,omitempty"`
	Deadline             *Deadline       `json:"deadline,omitempty"`
	ID                   ID              `json:"id"`
	KRID                 ID              `json:"kr_id"`
	Owner                ID              `json:"owner"`
	Rev                  Revision        `json:"rev"`
	Intent               Intent          `json:"intent"`
	ComplexityTier       *ComplexityTier `json:"complexity_tier,omitempty"`
	TaskType             string          `json:"task_type,omitempty"`
	Tags                 []string        `json:"tags,omitempty"`
	DependsOn            []ID            `json:"depends_on,omitempty"`
	MergeAfter           []ID            `json:"merge_after,omitempty"` // the DependsOn members that hold only the merge
	Order                *Setting        `json:"order,omitempty"`       // who set DependsOn
	First                *Setting        `json:"first,omitempty"`       // set: before the others of its rank
	RepoTargets          []RepoTarget    `json:"repo_targets,omitempty"`
	State                DossierState    `json:"state"`
	WaitingOn            WaitingOn       `json:"waiting_on"`
	Attempts             []Attempt       `json:"attempts"`
	ReworkCount          int             `json:"rework_count"`
	PolicyPackVer        string          `json:"policy_pack_ver,omitempty"`
	Budget               Budget          `json:"budget"`
	MinModelTier         *ModelTier      `json:"min_model_tier,omitempty"`
	RequiredCapabilities []string        `json:"required_capabilities,omitempty"`
	ParkReason           *ParkReason     `json:"park_reason,omitempty"`
	Approach             string          `json:"approach,omitempty"`
	Priority             *int            `json:"priority,omitempty"`
	Delivery             *Delivery       `json:"delivery,omitempty"`
	ConfirmedAt          *time.Time      `json:"confirmed_at,omitempty"`
	ConfirmBasis         *ConfirmBasis   `json:"confirm_basis,omitempty"`
	CreatedBy            Principal       `json:"created_by"`
	CreatedAt            time.Time       `json:"created_at"`
	LastEventAt          time.Time       `json:"last_event_at"`
	// FoldedInto names the dossier this one was folded into with `dossier fold` (SPEC §2.6): a
	// duplicate retry created by cancel + re-file, recorded as the target's earlier attempt
	// instead of a second work item. nil means this dossier stands on its own.
	FoldedInto *ID `json:"folded_into,omitempty"`
	Handle
}

// FailureClass is the fixed taxonomy for attempt failures (SPEC §4.6, §6.10).
type FailureClass string

const (
	FailureIntentUnclear      FailureClass = "intent_unclear"
	FailureWrongApproach      FailureClass = "wrong_approach"
	FailureCapability         FailureClass = "capability"
	FailureVerificationDefect FailureClass = "verification_defect"
	FailureDependency         FailureClass = "dependency"
	FailureEnvironment        FailureClass = "environment"
	FailureQuota              FailureClass = "quota"
	FailureOther              FailureClass = "other"
)

// FailureClasses returns the fixed failure taxonomy.
func FailureClasses() []FailureClass {
	return []FailureClass{FailureIntentUnclear, FailureWrongApproach, FailureCapability, FailureVerificationDefect,
		FailureDependency, FailureEnvironment, FailureQuota, FailureOther}
}

// Valid reports whether c belongs to the fixed eight-class failure taxonomy (SPEC §4.6, §6.10).
func (c FailureClass) Valid() bool { return slices.Contains(FailureClasses(), c) }

// ConsumesBudget reports whether a failure of class c increments rework_count (SPEC §4.5–§4.6).
func (c FailureClass) ConsumesBudget() bool {
	switch c {
	case FailureEnvironment, FailureQuota:
		return false
	default:
		return c.Valid()
	}
}

// VerificationResult is the result of an evidence-backed check (SPEC §4.6).
type VerificationResult string

const (
	VerificationPass         VerificationResult = "pass"
	VerificationFail         VerificationResult = "fail"
	VerificationInconclusive VerificationResult = "inconclusive"
)

// Verification records a result with its evidence references (SPEC §4.6).
//
// Tagged snake_case like every other wire type, along with Attempt below; both are persisted
// in dossiers.attempts_json, and a one-time migration rewrote their keys in ledgers written
// before that change so decoding stays a single path.
type Verification struct {
	Result       VerificationResult `json:"result"`
	EvidenceRefs []string           `json:"evidence_refs"`
}

// AttemptApproachNotReported marks an attempt whose worker receipt carried no approach text,
// distinct from a zero-value field: a missing measurement is unavailable, with a reason (K7).
const AttemptApproachNotReported = "not reported"

// MaxApproachBytes bounds the runtime's "Approach:" extraction as it is carried onto a worker
// run's receipt (SPEC §12.2): a runaway worker message must not inflate the receipt or the
// ledger, the same treatment every other receipt text field is given (K5).
const MaxApproachBytes = 4096

// Attempt captures the evidence and configuration for an attempted approach (SPEC §4.6).
type Attempt struct {
	AttemptNo           int           `json:"attempt_no"`
	IntentRev           Revision      `json:"intent_rev"`
	Approach            string        `json:"approach"`
	RunIDs              []ID          `json:"run_ids"`
	ArtifactHashes      []Hash        `json:"artifact_hashes"`
	Verification        Verification  `json:"verification"`
	FailureClass        *FailureClass `json:"failure_class,omitempty"`
	RootCauseRef        string        `json:"root_cause_ref,omitempty"`
	LearnedHypothesis   string        `json:"learned_hypothesis,omitempty"`
	CountsAgainstBudget bool          `json:"counts_against_budget"`
	RouterStateVer      string        `json:"router_state_ver"`
	PolicyPackVer       string        `json:"policy_pack_ver"`
	DecidedBy           Principal     `json:"decided_by"`
	// FoldedFrom is set only in a read view (never persisted on the dossier that recorded the
	// attempt): the handle of the folded dossier this attempt came from, for the detail panel's
	// "attempt N (folded from <handle>)" label (SPEC §2.6, §14.1).
	FoldedFrom string `json:"folded_from,omitempty"`
}

// RiskClass is the ordered risk of a dossier's change. L0 derives it from structured facts
// (side-effect reversibility, repo paths, task_type); no surface wording or goal text can lower it.
type RiskClass string

const (
	RiskDocsMechanical RiskClass = "docs_mechanical"
	RiskCodeConfig     RiskClass = "code_config"
	RiskIrreversible   RiskClass = "irreversible"
)

// Risk is the derived classification with its reason and the evidence floor it requires.
type Risk struct {
	Class    RiskClass `json:"class"`
	Why      string    `json:"why"`
	Requires string    `json:"requires"`
}

// irreversibleTaskTypes are structured task_type values that always reach outside the repository.
var irreversibleTaskTypes = map[string]bool{
	"deploy":    true,
	"migration": true,
	"release":   true,
	"publish":   true,
	"purchase":  true,
}

// DeriveRisk is a pure function of the dossier's facts. irreversibleEffect reports whether the
// side-effect ledger holds an irreversible effect that was not fence-rejected. The intent text is
// never consulted, so negative phrasing ("do not deploy") cannot lower the class.
func DeriveRisk(d Dossier, irreversibleEffect bool) Risk {
	taskType := strings.ToLower(strings.TrimSpace(d.TaskType))
	switch {
	case irreversibleEffect:
		return Risk{RiskIrreversible, "irreversible side effect recorded", "passing required probe; the policy authorizes the effect itself (SPEC §9.7, §9.10)"}
	case irreversibleTaskTypes[taskType]:
		return Risk{RiskIrreversible, "task_type " + taskType, "passing required probe; the policy authorizes the effect itself (SPEC §9.7, §9.10)"}
	case d.Bundled() || allDocsTargets(d.RepoTargets): // files without a checkout are no code
		return Risk{RiskDocsMechanical, "docs/test-only or no repo change", "build/vet + any declared check"}
	}
	return Risk{RiskCodeConfig, "code or config paths", "passing required probe"}
}

// allDocsTargets is true when every target names only docs/test paths.
func allDocsTargets(targets []RepoTarget) bool {
	for _, t := range targets {
		if len(t.PathsHint) == 0 {
			return false
		}
		for _, p := range t.PathsHint {
			p = strings.ToLower(p)
			docs := strings.HasPrefix(p, "docs/") || strings.HasSuffix(p, ".md") || strings.HasSuffix(p, "_test.go")
			if !docs {
				return false
			}
		}
	}
	return true
}

// UnfiledKR is the project-wide destination for items without a goal.
const UnfiledKR ID = "unfiled-kr"
