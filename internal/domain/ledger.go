package domain

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// SteerKind distinguishes contextual notes from CAS mutations (SPEC §2.7, §7.1).
type SteerKind string

const (
	SteerAppendOnly    SteerKind = "append_only"
	SteerStateMutating SteerKind = "state_mutating"
)

// SteerScope selects the effect of a steer (SPEC §2.7).
type SteerScope string

const (
	SteerInfo           SteerScope = "info"
	SteerGoalAcceptance SteerScope = "goal_acceptance"
	SteerApproach       SteerScope = "approach"
	SteerPriority       SteerScope = "priority"
	SteerPark           SteerScope = "park"
	SteerCancel         SteerScope = "cancel"
	SteerReactivate     SteerScope = "reactivate"
)

// SteerPayload is selected by scope. Cancel and reactivate take an empty payload (SPEC §2.7).
type SteerPayload struct {
	Note *string `json:"note,omitempty"`
	// Rework asks L0 to take back a delivery and pass the note to the worker.
	Rework bool `json:"rework,omitempty"`
	// Intent names what a goal_acceptance steer changes: an empty goal or title and nil checks stay.
	Intent   *IntentDraft `json:"intent,omitempty"`
	Approach *string      `json:"approach,omitempty"`
	Priority *int         `json:"priority,omitempty"`
	Park     *ParkReason  `json:"park,omitempty"`
	// Invalidates names the in-flight runs an approach correction makes stale. Only those runs are
	// revoked (K6); every other run of the dossier keeps going. Empty means no run is invalidated.
	Invalidates []ID `json:"invalidates,omitempty"`
	// RepoTargets replaces the repository targets on a goal_acceptance steer. Nil keeps them, and
	// a nil PathsHint keeps the paths of a target the item already has (SPEC §2.1, §2.7).
	RepoTargets *[]RepoTarget `json:"repo_targets,omitempty"`
	// MinModelTier is optional on a goal_acceptance steer. "none" clears the floor.
	MinModelTier *ModelTier `json:"min_model_tier,omitempty"`
	// RequiredCapabilities replaces required capabilities on a goal_acceptance steer. An empty list clears them.
	RequiredCapabilities *[]string `json:"required_capabilities,omitempty"`
	// DependsOn replaces dependencies on a goal_acceptance steer. An empty list clears them.
	DependsOn *[]ID `json:"depends_on,omitempty"`
	// TokensCap and WallCap change the caps of the item on a goal_acceptance steer of a person. 0 removes one.
	TokensCap *int64         `json:"tokens_cap,omitempty"`
	WallCap   *time.Duration `json:"wall_cap,omitempty"`
	Decision  bool           `json:"decision,omitempty"`
	Replaces  *ID            `json:"replaces,omitempty"`
	// Remark marks an info note from someone other than the owner or their supervisor.
	// It stays with the item and never enters a brief or reaches a running worker.
	Remark bool `json:"remark,omitempty"`
}

// ForReviewer reports whether a note is addressed to a reviewer (SPEC §2.7).
func (p SteerPayload) ForReviewer() bool {
	return !p.Rework && p.Note != nil && strings.HasPrefix(strings.ToLower(strings.TrimSpace(*p.Note)), "for the reviewer")
}

// RecordedDecision is a valid (non-replaced) decision note on an item (SPEC §2.7).
type RecordedDecision struct {
	ID        ID        `json:"id"`
	DossierID ID        `json:"dossier_id"`
	KRID      ID        `json:"kr_id"`
	Author    Principal `json:"author"`
	Text      string    `json:"text"`
	Replaces  *ID       `json:"replaces,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// ValidDecisions returns non-replaced decision steers sorted by creation time, then ID.
func ValidDecisions(steers []Steer) []Steer {
	replaced := map[ID]bool{}
	for _, s := range steers {
		if s.Scope == SteerInfo && s.Payload.Decision && s.Payload.Replaces != nil {
			replaced[*s.Payload.Replaces] = true
		}
	}
	var out []Steer
	for _, s := range steers {
		if s.Scope == SteerInfo && s.Payload.Decision && s.Payload.Note != nil && strings.TrimSpace(*s.Payload.Note) != "" && !replaced[s.ID] {
			out = append(out, s)
		}
	}
	slices.SortFunc(out, func(a, b Steer) int { return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID)) })
	return out
}

const SteerClearModelTier ModelTier = "none"

// ModelTierAfter returns the floor after applying the optional steer field.
func (p SteerPayload) ModelTierAfter(current *ModelTier) *ModelTier {
	if p.MinModelTier == nil {
		return current
	}
	if *p.MinModelTier == SteerClearModelTier {
		return nil
	}
	return p.MinModelTier
}

// BudgetAfter returns the caps after applying the optional steer fields.
func (p SteerPayload) BudgetAfter(b Budget) Budget {
	if p.TokensCap != nil {
		b.TokensCap = p.TokensCap
		if *p.TokensCap == 0 {
			b.TokensCap = nil
		}
	}
	if p.WallCap != nil {
		b.WallCap = p.WallCap
		if *p.WallCap == 0 {
			b.WallCap = nil
		}
	}
	return b
}

// SteerDisposition records whether a submitted position took effect (SPEC §7.1).
type SteerDisposition string

const (
	SteerApplied SteerDisposition = "applied"
)

// Steer is an event. A revision is required only for state-mutating steers (SPEC §2.7, §7.1).
type Steer struct {
	ID          ID               `json:"id"`
	DossierID   ID               `json:"dossier_id"`
	Author      Principal        `json:"author"`
	OnBehalfOf  *ID              `json:"on_behalf_of,omitempty"`
	SourceMsgID string           `json:"source_msg_id,omitempty"`
	Kind        SteerKind        `json:"kind"`
	Scope       SteerScope       `json:"scope"`
	BaseRev     *Revision        `json:"base_rev,omitempty"`
	AppliedRev  *Revision        `json:"applied_rev,omitempty"`
	Payload     SteerPayload     `json:"payload"`
	Unsolicited bool             `json:"unsolicited,omitempty"`
	AskID       *ID              `json:"ask_id,omitempty"`
	Disposition SteerDisposition `json:"disposition"`
	CreatedAt   time.Time        `json:"created_at"`
	// Live marks an append-only info steer sent by `teuet say` for live delivery to a
	// running node rather than history only (SPEC §2.7). TargetRunID
	// names the run it is aimed at: the dossier's active worker run when sent, or nil when
	// none was active (the message then waits for the dossier's next run). DeliveredAt is
	// set once the node acknowledges live injection or the message is folded into a run's
	// brief, whichever comes first, and cleared when the run whose brief carried it ends
	// without success; none of these writes its own audit row (unaudited, like LeaseExpiresAt).
	// Reply and RepliedAt carry the running adapter's response text, when
	// the node reports one, for display beside the message.
	Live        bool        `json:"live,omitempty"`
	TargetRunID *ID         `json:"target_run_id,omitempty"`
	DeliveredAt *time.Time  `json:"delivered_at,omitempty"`
	Reply       string      `json:"reply,omitempty"`
	RepliedAt   *time.Time  `json:"replied_at,omitempty"`
	Mark        *ActionMark `json:"-"`
}

// GitTip is a Git ref name and object ID in a successfully scanned snapshot (SPEC §4.7).
type GitTip struct {
	Ref string `json:"ref"`
	OID string `json:"oid"`
}

// RefBinding gives a registered ref authority to link work after BaseOID (SPEC §4.7).
// An empty BaseOID represents an unborn ref. IntentRev pins the binding to the brief it was set for.
// SuspendedAt and SuspendReason record sticky suspension after an anchor stops being an ancestor;
// only an explicit rebind clears them.
//
// Tagged snake_case like every other wire type; it is persisted in repositories.bindings_json,
// the live binding state loaded on every repository read, and a one-time migration rewrote its
// keys in repositories registered before that change so decoding stays a single path.
type RefBinding struct {
	Ref           string     `json:"ref"`
	BaseOID       string     `json:"base_oid"`
	DossierID     ID         `json:"dossier_id"`
	IntentRev     Revision   `json:"intent_rev"`
	BoundAt       time.Time  `json:"bound_at"`
	SuspendedAt   *time.Time `json:"suspended_at,omitempty"`
	SuspendReason string     `json:"suspend_reason,omitempty"`
}

// Suspended reports whether the binding is durably suspended pending an explicit rebind.
func (b RefBinding) Suspended() bool {
	return b.SuspendedAt != nil
}

// Repository is a registered Git source and its optimistic scan checkpoint (SPEC §4.7, §13.3).
// RetroSince bounds the pre-registration history that counts as observed work on the first scan;
// nil means unbounded history (--all).
type Repository struct {
	ID           ID           `json:"id"`
	Root         string       `json:"root"`
	Rev          Revision     `json:"rev"`
	RefTips      []GitTip     `json:"ref_tips,omitempty"`
	Bindings     []RefBinding `json:"bindings,omitempty"`
	RegisteredAt time.Time    `json:"registered_at"`
	LastScanAt   *time.Time   `json:"last_scan_at,omitempty"`
	RetroSince   *time.Time   `json:"retro_since,omitempty"`
	// Targets is the complete list of branches deliveries may land on; empty means every branch
	// merges locally (SPEC §4.10).
	Targets []PublicationTarget `json:"targets,omitempty"`
}

// ExternalRootPrefix starts the Root of a repository that is an external place without a checkout.
const ExternalRootPrefix = "external:"

// SharedGitPrefix starts PublishTo for a branch that lands on a shared Git remote ("git=<URL>#<branch>").
const SharedGitPrefix = "git="

// External reports whether r is a place without a checkout and Git refs.
func (r Repository) External() bool { return strings.HasPrefix(r.Root, ExternalRootPrefix) }

// PublicationTarget says how deliveries for one branch land. Branch is a full ref, or "" for an
// external place. PublishTo is "<publisher>=<external target>", "git=<URL>#<branch>", or "" for a local merge.
type PublicationTarget struct {
	Branch    string `json:"branch"`
	PublishTo string `json:"publish_to,omitempty"`
}

// ParseSharedGit splits a "git=<URL>#<branch>" target into its URL and remote branch name.
func ParseSharedGit(raw string) (url, branch string, ok bool) {
	rest, ok := strings.CutPrefix(raw, SharedGitPrefix)
	if !ok {
		return "", "", false
	}
	i := strings.LastIndex(rest, "#")
	if i <= 0 || i == len(rest)-1 {
		return "", "", false
	}
	return rest[:i], rest[i+1:], true
}

// SharedGit returns the remote URL and branch when t lands on a shared Git branch.
func (t PublicationTarget) SharedGit() (url, branch string, ok bool) {
	return ParseSharedGit(t.PublishTo)
}

// External is the external publisher target of t, or "" when t merges locally or to a shared Git branch.
func (t PublicationTarget) External() string {
	if strings.HasPrefix(t.PublishTo, SharedGitPrefix) {
		return ""
	}
	_, external, _ := strings.Cut(t.PublishTo, "=")
	return external
}

// PublishesTo reports whether target is the external target of t or that target for one delivery.
func (t PublicationTarget) PublishesTo(target string) bool {
	external := t.External()
	return external != "" && (target == external || strings.HasPrefix(target, external+"@"))
}

// Target returns the setting for branch, "" for an external place. A branch missing from a
// non-empty list is an error.
func (r Repository) Target(branch string) (PublicationTarget, error) {
	if r.External() {
		if branch == "" && len(r.Targets) == 1 {
			return r.Targets[0], nil
		}
		if branch == "" {
			name := strings.TrimPrefix(r.Root, ExternalRootPrefix)
			return PublicationTarget{}, fmt.Errorf("external place %s has no target; set it with: teuet repo add --external %s --target \"<publisher>=<external target>\"", name, name)
		}
		return PublicationTarget{}, fmt.Errorf("repository %s (%s) is an external place and has no branch %s", r.ID, r.Root, branch)
	}
	if len(r.Targets) == 0 {
		return PublicationTarget{Branch: branch}, nil
	}
	command := "teuet repo add --path " + strconv.Quote(r.Root)
	for _, t := range r.Targets {
		if t.Branch == branch {
			return t, nil
		}
		command += fmt.Sprintf(" --target %q", t.Branch+":"+cmp.Or(t.PublishTo, "local"))
	}
	return PublicationTarget{}, fmt.Errorf("repository %s does not list branch %s; add it with: %s --target %q", r.ID, branch, command, branch+":local")
}

// Lacks reports that r was scanned and has no such ref. Before the first scan nothing is known.
func (r Repository) Lacks(ref string) bool {
	return len(r.RefTips) > 0 && !slices.ContainsFunc(r.RefTips, func(t GitTip) bool { return t.Ref == ref })
}

// ExternalTarget returns the entry of r that publishes to target.
func (r Repository) ExternalTarget(target string) (PublicationTarget, bool) {
	for _, t := range r.Targets {
		if t.PublishesTo(target) {
			return t, true
		}
	}
	return PublicationTarget{}, false
}

// Observation is one distinct Git commit in a registered repository (SPEC §4.7, §13.3).
// Ref records the local ref where the commit was observed when available.
// AutoLinkedDossierID is set only at first sighting.
// Baseline marks a pre-registration commit older than Repository.RetroSince; baseline commits
// are observed for deduplication but do not count in the linkage rate.
type Observation struct {
	ID                  ID        `json:"id"`
	RepoID              ID        `json:"repo_id"`
	Ref                 string    `json:"ref"`
	GitOID              string    `json:"git_oid"`
	ArtifactSHA256      Hash      `json:"artifact_sha256"`
	AutoLinkedDossierID *ID       `json:"auto_linked_dossier_id,omitempty"`
	ObservedAt          time.Time `json:"observed_at"`
	Baseline            bool      `json:"baseline,omitempty"`
}

// IsUnlinkedFleetCommit identifies worker evidence excluded from the linkage rate.
// The observer records a fleet ref only when no ordinary ref reaches the commit.
func (o Observation) IsUnlinkedFleetCommit() bool {
	return o.AutoLinkedDossierID == nil && IsFleetBranch(o.Ref)
}

// EntityKind identifies a ledger record in an audit or evidence reference (SPEC §1.3 K3, §14.2).
type EntityKind string

const (
	EntityObjective   EntityKind = "objective"
	EntityKeyResult   EntityKind = "key_result"
	EntityDossier     EntityKind = "dossier"
	EntityRun         EntityKind = "run"
	EntityArtifact    EntityKind = "artifact"
	EntityLink        EntityKind = "artifact_link"
	EntityProbe       EntityKind = "probe_result"
	EntityVerdict     EntityKind = "verdict"
	EntityAsk         EntityKind = "ask"
	EntitySteer       EntityKind = "steer"
	EntityRepository  EntityKind = "repository"
	EntityObservation EntityKind = "observation"
	EntityNode        EntityKind = "node"
	EntityPool        EntityKind = "pool"
	EntityPathClaim   EntityKind = "path_claim"
	EntitySideEffect  EntityKind = "side_effect"
	EntityAlert       EntityKind = "alert"
	EntityWakeTrigger EntityKind = "wake_trigger"
	EntityShardLock   EntityKind = "shard_lock"
	EntityBudget      EntityKind = "budget"
	EntityDigest      EntityKind = "digest"
	EntityLimit       EntityKind = "run_limit"
	// EntityHostL3Lease is the per-member hosting lease a node holds to run a member's L3
	// agent session (SPEC §7.8; keyed by MemberID, like EntityShardLock's
	// ShardKey).
	EntityHostL3Lease EntityKind = "host_l3_lease"
	// EntityL3Journal is the per-member versioned journal artifact a member's L3 records for
	// its own successor session (SPEC §7.8, requirement 1; keyed by MemberID,
	// like EntityHostL3Lease).
	EntityL3Journal EntityKind = "l3_journal"

	// Self-review and evolution entities (SPEC §5, §6; records and config, not core objects).
	EntityFinding     EntityKind = "audit_finding"
	EntityBlindSample EntityKind = "blind_sample"
	EntityEvalCase    EntityKind = "eval_case"
	EntityGenome      EntityKind = "genome_version"
	EntityProposal    EntityKind = "proposal"
	EntityShadow      EntityKind = "shadow_observation"

	// Team entities (SPEC §7.5–§7.7, §9.2, §9.7; auth/config records, not core objects).
	EntityToken  EntityKind = "token"
	EntityMember EntityKind = "team_member"
	EntityGrant  EntityKind = "authorization_grant"
)

// EventKind names durable changes and audited protocol decisions (SPEC Appendix B, §11.2).
type EventKind string

const (
	EventOKREntered     EventKind = "okr.entered"
	EventOKRPrioritySet EventKind = "okr.priority_set"
	EventOKREdited      EventKind = "okr.edited"
	EventOKRClosed      EventKind = "okr.closed"
	EventOKRReopened    EventKind = "okr.reopened"
	EventOKRMoved       EventKind = "okr.moved"
	// EventOKRPruned records `teuet okr prune` removing a closed Objective or Key Result no
	// dossier has ever referenced; Changes carries its handle and title (SPEC §2.6).
	EventOKRPruned             EventKind = "okr.pruned"
	EventDossierMoved          EventKind = "dossier.moved"
	EventDossierCreated        EventKind = "dossier.created"
	EventDossierAwaited        EventKind = "dossier.awaited"
	EventDependencyChanged     EventKind = "dossier.dependency_changed"
	EventDossierFirstSet       EventKind = "dossier.first_set"
	EventLimitSet              EventKind = "limit.set"
	EventDossierBudgetRaised   EventKind = "dossier.budget_raised"
	EventDossierRetitled       EventKind = "dossier.retitled"
	EventIntentRevised         EventKind = "dossier.intent_revised"
	EventDossierReopened       EventKind = "dossier.reopened"
	EventDossierStateChanged   EventKind = "dossier.state_changed"
	EventDossierWaitingChanged EventKind = "dossier.waiting_changed"
	EventDossierAutoParked     EventKind = "dossier.auto_parked"
	EventDossierSteered        EventKind = "dossier.steered"
	EventDossierTouched        EventKind = "dossier.activity_recorded"
	EventDossierFolded         EventKind = "dossier.folded"
	EventDossierTransferred    EventKind = "dossier.transferred"
	EventRunStarted            EventKind = "run.started"
	EventRunCompleted          EventKind = "run.completed"
	EventBatchCulprit          EventKind = "batch.culprit"
	EventRunRevoked            EventKind = "run.revoked"
	EventArtifactRecorded      EventKind = "artifact.recorded"
	EventArtifactLinked        EventKind = "artifact.linked"
	EventProbeRecorded         EventKind = "probe.result"
	EventVerdictRecorded       EventKind = "verdict.recorded"
	EventAskOpened             EventKind = "ask.opened"
	EventAskRoutedToOwner      EventKind = "ask.routed_to_owner"
	EventAskAnswered           EventKind = "ask.answered"
	EventAskTimedOut           EventKind = "ask.timed_out"
	EventAskWithdrawn          EventKind = "ask.withdrawn"
	EventSteerApplied          EventKind = "steer.applied"
	EventSteerRejectedStale    EventKind = "steer.rejected_stale"
	EventSteerOverrideNotified EventKind = "steer.override_notified"
	EventSteerRateLimited      EventKind = "steer.rate_limited"
	EventRepoRegistered        EventKind = "repository.registered"
	EventRepoBound             EventKind = "repository.ref_bound"
	EventRepoScanned           EventKind = "repository.scanned"
	EventObservationRecorded   EventKind = "observation.recorded"
	EventDefectReported        EventKind = "defect.reported"
	EventUncertaintyDeclared   EventKind = "uncertainty.declared"

	// Fleet execution events (SPEC Appendix B, §4, §7.4, §8, §10).
	// EventProbeRecorded ("probe.result") remains the acceptance-check event.
	EventRunQueued       EventKind = "run.queued"
	EventRunLeased       EventKind = "run.leased"
	EventRunReceipt      EventKind = "run.receipt"
	EventRunLeaseLost    EventKind = "run.lease_lost"
	EventRunFailover     EventKind = "run.failover"
	EventAttemptRecorded EventKind = "attempt.recorded"
	EventReworkDecided   EventKind = "rework.decided"
	// EventProbeFlakyNoted marks a required pre-merge probe check as flaky after it failed once
	// on a delivery and then passed on L0's one re-run (SPEC §4.5): a passive record
	// for L3, not an Ask, so it never gates waitingForAsk or reaches the owner's Needs-you list.
	EventProbeFlakyNoted EventKind = "probe.flaky_noted"
	// EventPostMergeRegressionDisposed records the owner's no_action answer to a post_merge_regression
	// Ask (SPEC §4.5), disposing of
	// the failed post-merge evidence so acceptance stops treating it as pending and the merged
	// delivery can reach confirmed on its other evidence.
	EventPostMergeRegressionDisposed EventKind = "probe.post_merge_regression_disposed"
	EventArtifactScanBlocked         EventKind = "artifact.scan_blocked"
	EventArtifactExpiryRequested     EventKind = "artifact.expiry_requested"
	EventArtifactExpired             EventKind = "artifact.expired"
	EventArtifactQuarantined         EventKind = "artifact.quarantined"
	EventArtifactRestored            EventKind = "artifact.restored"
	EventArtifactPurged              EventKind = "artifact.purged"
	EventL2WakeRequested             EventKind = "l2.wake_requested"
	// EventRuleApplied records on the item which event of WakeRules L0 handled and what it did.
	EventRuleApplied       EventKind = "rule.applied"
	EventL2Woken           EventKind = "l2.woken"
	EventL2Decision        EventKind = "l2.decision"
	EventL2BudgetExhausted EventKind = "l2.budget_exhausted"
	// EventL2Switched turns L2 off or on, as its reason code says, for an item, key result or objective.
	EventL2Switched               EventKind = "l2.switched"
	EventL3Escalated              EventKind = "l3.escalated"
	EventSideEffectRequested      EventKind = "side_effect.requested"
	EventSideEffectFenceRejected  EventKind = "side_effect.fence_rejected"
	EventSideEffectCommitted      EventKind = "side_effect.committed"
	EventSideEffectOutcomeUnknown EventKind = "side_effect.outcome_unknown"
	EventSideEffectSubmitted      EventKind = "side_effect.submitted"
	EventPathClaimed              EventKind = "path_claim.claimed"
	EventPathReleased             EventKind = "path_claim.released"
	EventShardLocked              EventKind = "shard.locked"
	EventShardReleased            EventKind = "shard.released"
	// EventHostL3Leased records a new lease epoch or a manual renewal (SPEC §7.8): same epoch-fenced CAS pattern as shard.locked.
	EventHostL3Leased EventKind = "host_l3.leased"
	// EventL3JournalSet records a member's L3 storing a new versioned journal artifact (SPEC
	// §7.8, requirement 1).
	EventL3JournalSet           EventKind = "l3_journal.set"
	EventAlertOpened            EventKind = "alert.opened"
	EventAlertResolved          EventKind = "alert.resolved"
	EventInboxAggregated        EventKind = "inbox.aggregated"
	EventInboxPushed            EventKind = "inbox.pushed"
	EventInboxPushRequested     EventKind = "inbox.push_requested"
	EventInboxPushFailed        EventKind = "inbox.push_failed"
	EventDigestSent             EventKind = "digest.sent"
	EventBudgetSet              EventKind = "budget.set"
	EventNodeRegistered         EventKind = "node.registered"
	EventNodeRetired            EventKind = "node.retired"
	EventNodeDeclarationChanged EventKind = "node.declaration_changed"
	EventNodeLost               EventKind = "node.lost"
	EventNodeRecovered          EventKind = "node.recovered"
	EventPoolProbeRecorded      EventKind = "pool.probe_recorded"
	EventPoolCircuitOpened      EventKind = "pool.circuit_opened"
	EventPoolCircuitClosed      EventKind = "pool.circuit_closed"
	EventPoolUnavailable        EventKind = "pool.unavailable"
	EventPoolAvailable          EventKind = "pool.available"
	EventDeadmanAlert           EventKind = "deadman.alert"

	// Self-review and evolution events (SPEC Appendix B, §5, §6).
	EventDetectorAlert       EventKind = "detector.alert"
	EventDetectorStarted     EventKind = "detector.started" // a rule took effect; it ignores what was before
	EventFindingOpened       EventKind = "finding.opened"
	EventFindingAcknowledged EventKind = "finding.acknowledged"
	EventFindingActed        EventKind = "finding.acted"
	EventFindingDismissed    EventKind = "finding.dismissed"
	EventFindingExpired      EventKind = "finding.expired"
	// EventFindingNoted records an auditor draft L0 kept out of the finding lifecycle entirely
	// (SPEC §5.3, §5.5): today, only report-format/traceability drafts about the delivery's own
	// "Approach:" close-out. A note is not a finding: it never opens, is never decided, and never
	// enters the precision denominator, so it cannot be dismissed, acted, or expired, and never
	// needs back-filling.
	EventFindingNoted         EventKind = "finding.noted"
	EventCorrectionRecorded   EventKind = "correction.recorded"
	EventBlindSampleSelected  EventKind = "blindsample.selected"
	EventBlindSampleReviewed  EventKind = "blindsample.reviewed"
	EventEvalCaseRecorded     EventKind = "eval_case.recorded"
	EventRouterUpdated        EventKind = "router.updated"
	EventRouterRolledBack     EventKind = "router.rolled_back"
	EventProposalCreated      EventKind = "proposal.created"
	EventProposalStageChanged EventKind = "proposal.stage_changed"
	EventProposalExpired      EventKind = "proposal.expired"
	EventPolicyPromoted       EventKind = "policy.promoted"
	EventPolicyRolledBack     EventKind = "policy.rolled_back"
	EventRuleRepeated         EventKind = "rule.repeated"
	EventShadowRecorded       EventKind = "shadow.recorded"
	EventForbiddenZoneBlocked EventKind = "forbidden_zone.blocked"

	// Team and relayed verification events (SPEC Appendix B, §7.5–§7.7, §9.2).
	EventVerdictRejectedProvenance EventKind = "verdict.rejected_provenance"
	EventVerdictDenied             EventKind = "verdict.denied"
	EventDigestRelayedSent         EventKind = "digest.relayed_sent"
	// EventL3BriefGenerated records the version of the rules a supervisor's brief carried, once per version.
	EventL3BriefGenerated EventKind = "l3.brief_generated"
	// EventSupervisorTold and EventSupervisorWordClosed record words said to a member's supervisor
	// and where they went (SPEC §7.8). ReasonCode is the handle, the change "text" the words.
	EventSupervisorTold       EventKind = "supervisor.told"
	EventSupervisorWordClosed EventKind = "supervisor.word_closed"
	// EventSupervisorReadItem records that a supervisor ran `teuet show` on the item in RelatedIDs.
	EventSupervisorReadItem EventKind = "supervisor.read_item"

	EventTokenIssued   EventKind = "token.issued"
	EventTokenRevoked  EventKind = "token.revoked"
	EventMemberUpdated EventKind = "member.updated"
	EventMemberJoined  EventKind = "member.joined"
	EventGrantCreated  EventKind = "grant.created"
	EventGrantRevoked  EventKind = "grant.revoked"
)

// FieldChange is an allowlisted, canonical JSON before/after value in a dossier delta (SPEC §7.1).
type FieldChange struct {
	Field  string          `json:"field"`
	Before json.RawMessage `json:"before"`
	After  json.RawMessage `json:"after"`
}

const (
	// RunSilentPrefix starts the receipt message of a worker run the node ended for silence (SPEC §8.3).
	RunSilentPrefix                 = "run_silent"
	ReceiptErrorMessageField        = "error_message"
	ReceiptShortcutsField           = "shortcuts" // Run.Shortcuts
	ReceiptContextField             = "context_tokens"
	InterruptedUsageCode            = "interrupted_usage" // the late receipt of a run that had ended
	SideEffectAuthorizationRequired = "authorization_required"
)

// EventDetail is the version 1 payload shared by audit, outbox and metrics (SPEC §7.1, §11.2, §13).
// PackagesBrokenOnBaseField names the run.completed change that records the packages a
// verifier receipt reported as failing on the base commit (SPEC §4.11, requirement 1).
const PackagesBrokenOnBaseField = "packages_broken_on_base"

// RepoPackagesBrokenOnBaseField names the same change of an item with several repositories, with
// a list for each repository.
const RepoPackagesBrokenOnBaseField = "repo_packages_broken_on_base"

// MaxPackagesBrokenOnBase bounds the packages of one receipt.
const MaxPackagesBrokenOnBase = 20

// TestedCommitField names the audit change that records the commit a probe ran on.
const TestedCommitField = "tested_commit"

// ProbeMergeField records the branch and merge evidence of a repeated post-merge check.
const ProbeMergeField = "probe_merge"

// ProbeMerge names the merge and the branch head seen when its check was repeated.
type ProbeMerge struct {
	Commit     string `json:"commit"`
	BranchHead string `json:"branch_head"`
}

// TestedTreeField identifies the tree checked by a verifier replaying a held merge.
const TestedTreeField = "tested_tree"

// EventHeldMergeChecked records the checked trees and the search for a failing delivery.
const EventHeldMergeChecked EventKind = "merge.held_batch_checked"

// HeldMergeBatchField pins the ordered deliveries at lease and records their check results.
const HeldMergeBatchField = "held_merge_batch"

const (
	HeldMergeCheckAlone       = "held_merge_check_alone"
	HeldMergeInheritedFailure = "held_merge_inherited_failure"
)

// BatchPublishedCommitField names the commit authorized by the batch check.
const BatchPublishedCommitField = "batch_published_commit"

// DefectMergeHold identifies the defect in the breaker's human-readable predicate.
const DefectMergeHold = " had a defect found at "

// ReplayBasis identifies a checked tree and the target branch commit it was built on.
type ReplayBasis struct {
	Tree string
	Base string
}

const ReplayBasisField = "replay_basis"
const CheckReplayField = "check_replay"

// CheckReplay records the checked snapshot and the moves over which its proof applies.
type CheckReplay struct {
	Checked ReplayBasis
	Commits []string
	Reason  string
}

func (p CheckReplay) ValidFor(tip string) bool {
	return ValidOID(p.Checked.Tree) && ValidOID(p.Checked.Base) && p.Checked.Base != tip &&
		len(p.Commits) > 0 && p.Commits[len(p.Commits)-1] == tip &&
		!slices.ContainsFunc(p.Commits, func(oid string) bool { return !ValidOID(oid) }) && p.Reason != ""
}

// TargetCommitField names the audit change that records the target branch commit a pre-merge
// probe replayed the delivery onto (SPEC §8.7, §9.10).
const TargetCommitField = "target_commit"

// ProbeFailureField names the audit change that records what failed in a failed check, from its
// evidence. The briefs of whoever decides about the check carry it (SPEC §4.1, §4.2).
const ProbeFailureField = "failure"

// ScopedBaseField names the base snapshot used to select the affected Go packages.
const ScopedBaseField = "scoped_base"

// NodeProcessField names the run.leased change that records that the node process whose heartbeat
// L0 holds pulled the run, not another holder of the node's token (SPEC §4.4).
const NodeProcessField = "node_process"

const EventHostedTokenUsage EventKind = "hosted_l3.token_usage"

type EventDetail struct {
	HostedTokenUsage  *HostedTokenUsage  `json:"hosted_token_usage,omitempty"`
	TokenIncrease     *HostedTokenUsage  `json:"token_increase,omitempty"`
	Changes           []FieldChange      `json:"changes,omitempty"`
	RelatedIDs        []ID               `json:"related_ids,omitempty"`
	ArtifactHashes    []Hash             `json:"artifact_hashes,omitempty"`
	ActiveCorrection  bool               `json:"active_correction,omitempty"`
	HumanIntervention bool               `json:"human_intervention,omitempty"`
	BySupervisor      bool               `json:"by_supervisor,omitempty"` // a person's credential with a proven supervisor session
	ReasonCode        string             `json:"reason_code,omitempty"`
	AuditCategory     AuditCategory      `json:"audit_category,omitempty"`
	BlindSampleID     *ID                `json:"blind_sample_id,omitempty"`
	Uncertainties     []UncertaintyClass `json:"uncertainties,omitempty"`
	Reclaim           *ReclaimReceipt    `json:"reclaim,omitempty"`
	Action            *ActionMark        `json:"action,omitempty"`
	Relay             *MessageRelay      `json:"relay,omitempty"`

	Decision *DecisionLog `json:"decision,omitempty"`
}

// The changes of an l2.decision that hold what woke L2 and what it decided.
const (
	L2CauseField    = "cause"
	L2DecisionField = "decision"
)

// L2DecisionOf returns the decision an l2.decision event holds, or nil.
func L2DecisionOf(row AuditRow) *CoordinatorDecision {
	for _, change := range row.Detail.Changes {
		var decision CoordinatorDecision
		if row.Kind == EventL2Decision && change.Field == L2DecisionField && json.Unmarshal(change.After, &decision) == nil {
			return &decision
		}
	}
	return nil
}

// ItemAction is one thing L0, L2 or a planner did about an item, with its cause and reason.
type ItemAction struct {
	At     time.Time `json:"at"`
	By     Principal `json:"by"`
	Did    string    `json:"did"`
	Cause  string    `json:"cause,omitempty"`
	Reason string    `json:"reason,omitempty"`
}

const lastActions = 10

// ItemActions returns the last actions on an item from its events, oldest first.
func ItemActions(rows []AuditRow) []ItemAction {
	var actions []ItemAction
	for _, row := range rows {
		action := ItemAction{At: row.At, By: row.Actor, Did: row.Detail.ReasonCode}
		for _, change := range row.Detail.Changes {
			switch change.Field {
			case L2CauseField:
				_ = json.Unmarshal(change.After, &action.Cause)
			case "reason", "detail":
				_ = json.Unmarshal(change.After, &action.Reason)
			}
		}
		switch row.Kind {
		case EventRuleApplied:
			action.Cause, action.Did, _ = strings.Cut(action.Did, ":")
		case EventL2Decision:
			decision := L2DecisionOf(row)
			if decision == nil {
				continue
			}
			action.Reason = decision.Reason()
		case EventL2Switched:
			action.Did = "l2_" + action.Did
		case EventDependencyChanged:
			action.Did = "order"
		case EventDossierSteered:
		default:
			continue
		}
		actions = append(actions, action)
	}
	return actions[max(0, len(actions)-lastActions):]
}

// ActionMark ties the one event an operator action wrote to its client-minted token and request
// digest. (actor, token) is the replay key: the same digest replays the original result, a
// different digest conflicts. The token's client prefix (for example "portal:") records origin.
type ActionMark struct {
	Token  string `json:"token"`
	Digest string `json:"digest"`
}

// AuditRow records a semantic mutation or protocol decision. DossierRev denotes a revision written
// by this event, so only one row per dossier revision has DossierRev set (SPEC §1.3 K3, §7.1).
//
// Tagged snake_case like every other wire type, along with OutboxRow below: internal/cli's
// `events --json` output and internal/webui's SSE fixtures use this shape
// (cli/watch_test.go, webui/webui_test.go).
type AuditRow struct {
	EventID    ID          `json:"event_id"`
	Kind       EventKind   `json:"kind"`
	EntityKind EntityKind  `json:"entity_kind"`
	EntityID   ID          `json:"entity_id"`
	DossierID  *ID         `json:"dossier_id,omitempty"`
	DossierRev *Revision   `json:"dossier_rev,omitempty"`
	Actor      Principal   `json:"actor"`
	At         time.Time   `json:"at"`
	Detail     EventDetail `json:"detail"`
}

// OutboxRow joins a monotonic delivery cursor with its unique audit event (SPEC §11.2).
type OutboxRow struct {
	Cursor int64    `json:"cursor"`
	Event  AuditRow `json:"event"`
}

// DefectRepair returns the item named as the repair in a defect report.
func DefectRepair(row AuditRow) ID {
	if row.Kind != EventDefectReported || row.Detail.ReasonCode != "" || len(row.Detail.RelatedIDs) == 0 {
		return ""
	}
	return row.Detail.RelatedIDs[0]
}
