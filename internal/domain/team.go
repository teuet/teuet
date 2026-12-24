package domain

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// DigestRelayedDaily is the ledger digest kind for the daily relayed/delegated-verdict summary (SPEC §7.5).
const DigestRelayedDaily = "relayed_daily"

// RelayedDenyWindow is the period within which a human may deny a relayed or delegated verdict (SPEC §7.5, Appendix A).
const RelayedDenyWindow = 7 * 24 * time.Hour

// SnapshotVersion identifies the allowlisted, redacted external export schema (SPEC §14.3).
const SnapshotVersion = 1

// TokenScope constrains a PrincipalToken when bound to one run lease, a restricted headless L3,
// or a single-use onboarding invite (SPEC §7.6–§7.7, §9.2).
type TokenScope struct {
	DossierID  *ID    `json:"dossier_id,omitempty"`
	RunID      *ID    `json:"run_id,omitempty"`
	LeaseEpoch *int64 `json:"lease_epoch,omitempty"`
	HeadlessL3 bool   `json:"headless_l3,omitempty"`
	InviteOnly bool   `json:"invite_only,omitempty"`
}

// PrincipalToken is a hashed authentication credential bound to one SPEC §9.2 principal.
// TokenHash holds only a one-way SHA-256 digest; raw secrets never enter the ledger (SPEC §1.3 K5).
type PrincipalToken struct {
	ID        ID         `json:"id"`
	Principal Principal  `json:"principal"`
	Owner     ID         `json:"owner"`
	TokenHash Hash       `json:"-"`
	Scope     TokenScope `json:"scope"`
	Label     string     `json:"label,omitempty"`
	CreatedBy Principal  `json:"created_by"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
}

// AuthenticatedPrincipal is the resolved caller identity returned after token verification (SPEC §9.2).
type AuthenticatedPrincipal struct {
	Principal Principal  `json:"principal"`
	Owner     ID         `json:"owner"`
	TokenID   ID         `json:"token_id,omitempty"`
	Scope     TokenScope `json:"scope"`
}

// DefaultJSONObject returns raw when non-empty, otherwise an empty JSON object.
func DefaultJSONObject(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage("{}")
	}
	return raw
}

// TeamMember records a teammate's offline continuity settings and personal preference overrides
// (SPEC §6.1, §7.6–§7.7). Individuals may override only notification and authorization preferences;
// the team shares one genome lineage.
type TeamMember struct {
	ID                 ID              `json:"id"`
	Timezone           string          `json:"timezone"`
	DeputyID           *ID             `json:"deputy_id,omitempty"`
	HeadlessL3         bool            `json:"headless_l3"`
	NotificationPrefs  json.RawMessage `json:"notification_prefs,omitempty"`
	AuthorizationPrefs json.RawMessage `json:"authorization_prefs,omitempty"`
	JoinedAt           time.Time       `json:"joined_at"`
	UpdatedAt          time.Time       `json:"updated_at"`
}

// AutoWhenGreenMerge reports whether the member's authorization_prefs opt a held protected merge
// into L0 auto-authorization once its delivery is green (SPEC §9.10): {"protected_merge":"auto_when_green"}.
func (m TeamMember) AutoWhenGreenMerge() bool {
	var prefs struct {
		ProtectedMerge string `json:"protected_merge"`
	}
	if err := json.Unmarshal(m.AuthorizationPrefs, &prefs); err != nil {
		return false
	}
	return prefs.ProtectedMerge == "auto_when_green"
}

// AuthorizationGrant is a human-authored pre-authorization enabling l3-delegated verdicts or
// pre-authorized irreversible actions within a bounded scope (SPEC §2.4, §9.7).
type AuthorizationGrant struct {
	ID        ID         `json:"id"`
	HumanID   ID         `json:"human_id"`
	GranteeID ID         `json:"grantee_id"`
	Scope     string     `json:"scope"`
	Repos     []ID       `json:"repos"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
}

// ParseAcceptanceGrantScope parses an authorization grant scope for the "acceptance" family
// (SPEC §2.4): either "acceptance" or "acceptance except <name>,<name>". Non-acceptance scopes
// return (false, nil, nil). Malformed acceptance scopes (empty or malformed exclusion list)
// return an error.
func ParseAcceptanceGrantScope(scope string) (bool, []string, error) {
	s := strings.TrimSpace(scope)
	if s == "acceptance" {
		return true, nil, nil
	}
	if !strings.HasPrefix(s, "acceptance") {
		return false, nil, nil
	}
	rest, ok := strings.CutPrefix(s, "acceptance ")
	if !ok {
		return false, nil, fmt.Errorf("malformed acceptance grant scope %q", scope)
	}
	rest = strings.TrimSpace(rest)
	afterExcept, ok := strings.CutPrefix(rest, "except")
	if !ok || (afterExcept != "" && !strings.HasPrefix(afterExcept, " ") && !strings.HasPrefix(afterExcept, "\t")) {
		return false, nil, fmt.Errorf("malformed acceptance grant scope %q", scope)
	}
	list := strings.TrimSpace(afterExcept)
	if list == "" {
		return false, nil, fmt.Errorf("acceptance grant exclusion list cannot be empty")
	}
	parts := strings.Split(list, ",")
	excluded := make([]string, 0, len(parts))
	for _, part := range parts {
		name := strings.ToLower(strings.TrimSpace(part))
		if name == "" || strings.ContainsAny(name, " \t\n\r") {
			return false, nil, fmt.Errorf("malformed acceptance grant exclusion list in %q", scope)
		}
		if !slices.Contains(excluded, name) {
			excluded = append(excluded, name)
		}
	}
	return true, excluded, nil
}

// AcceptanceGrantExcludes reports whether d's task type or any of its tags matches an excluded
// name from an "acceptance except ..." grant scope (SPEC §2.4).
func AcceptanceGrantExcludes(excluded []string, d Dossier) bool {
	if len(excluded) == 0 {
		return false
	}
	if taskType := strings.ToLower(strings.TrimSpace(d.TaskType)); taskType != "" && slices.Contains(excluded, taskType) {
		return true
	}
	for _, tag := range d.Tags {
		if norm := strings.ToLower(strings.TrimSpace(tag)); norm != "" && slices.Contains(excluded, norm) {
			return true
		}
	}
	return false
}

// TeamMemberStatus summarizes one teammate's profile and active fleet footprint in TeamView (SPEC §7.6, §14.1).
// LastActivityAt is the latest LastEventAt among the member's items, nil when the member owns none.
// L3LastSeen is the member's L3 presence (SPEC §7.6, §8.3, §1.3 K7): Value set and not Stale means present;
// Value set and Stale (older than audit.L3AbsentAfter) means idle, with its own age; Unavailable set means
// this member's L3 has never authenticated a call. It aggregates every L3 and headless-L3 principal the
// member owns, so a covering headless L3 keeps the member present even while their own L3 session is down.
type TeamMemberStatus struct {
	Member         TeamMember         `json:"member"`
	OnlineNodes    int                `json:"online_nodes"`
	ActiveL3Count  int                `json:"active_l3_count"`
	LastActivityAt *time.Time         `json:"last_activity_at,omitempty"`
	L3LastSeen     Reading[time.Time] `json:"l3_last_seen"`
	// HostedL3 is this member's teuet-hosted L3 session, nil when nobody is hosting one for
	// them right now (SPEC §8.3, requirement 5).
	HostedL3 *HostedL3Status `json:"hosted_l3,omitempty"`
}

// HostedL3Status is one member's teuet-hosted L3 session as shown in the Fleet/Team view
// (SPEC §8.3, requirement 5): hosted on which node, up since when, how many
// restarts, and the last wake. LastWake reads the member's own L3LastSeen (the hosted
// session's `teuet l3 wait` loop authenticates as that L3 principal exactly like any L3), so
// it is not duplicated here.
type HostedL3Status struct {
	NodeID    ID        `json:"node_id"`
	SessionID string    `json:"session_id,omitempty"`
	StartedAt time.Time `json:"started_at,omitempty"`
	Restarts  int       `json:"restarts"`
	// ContextLeftPct and ContextUnavailable mirror the session's last reported context-left
	// reading from its runtime adapter (SPEC §8.3, requirement 4): nil/empty
	// when the adapter has never reported one, non-empty when the last report was
	// unavailable with a reason (K7).
	ContextLeftPct     *float64 `json:"context_left_pct,omitempty"`
	ContextUnavailable string   `json:"context_unavailable,omitempty"`
}

// TeamSteerRow projects one redacted steer event for the Team view (SPEC §7.1, §9.9, §14.1).
type TeamSteerRow struct {
	ID           ID               `json:"id"`
	DossierID    ID               `json:"dossier_id"`
	DossierGoal  string           `json:"dossier_goal"`
	DossierTitle string           `json:"dossier_title"`
	Author       Principal        `json:"author"`
	OnBehalfOf   *ID              `json:"on_behalf_of,omitempty"`
	SourceMsgID  string           `json:"source_msg_id,omitempty"`
	Kind         SteerKind        `json:"kind"`
	Scope        SteerScope       `json:"scope"`
	BaseRev      *Revision        `json:"base_rev,omitempty"`
	AppliedRev   *Revision        `json:"applied_rev,omitempty"`
	Summary      string           `json:"summary"`
	Disposition  SteerDisposition `json:"disposition"`
	Unsolicited  bool             `json:"unsolicited"`
	CreatedAt    time.Time        `json:"created_at"`
	EventIDs     []ID             `json:"event_ids,omitempty"` // audit events recorded for this steer
}

// TeamDecisionItem names what one decision acted on: a dossier (linkable) or an Objective/KR (handle only).
// Title is the dossier's own DisplayTitle, set once by L0 (K4) so every view that renders this item — the
// Activity feed and the Now strip alike — shows the same title it would read off the Board, never the
// steer's own rationale text (Text) standing in for a title it never was.
type TeamDecisionItem struct {
	DossierID ID     `json:"dossier_id,omitempty"`
	Handle    string `json:"handle"`
	Title     string `json:"title,omitempty"`
	Text      string `json:"text,omitempty"`
}

// TeamDecision is one line of the Activity feed: a delivery that landed or what one human decided, newest first. L0 merges runs of the
// same kind and reason by the same person within 10 minutes into one line and drops identical repeats (K4).
type TeamDecision struct {
	ID       ID                 `json:"id"`
	Actor    ID                 `json:"actor"`
	Kind     string             `json:"kind"` // landed, a steer scope, a verdict decision, finding_acted|finding_dismissed, close|reopen|renumber|move
	At       time.Time          `json:"at"`
	Items    []TeamDecisionItem `json:"items"`
	Total    int                `json:"total"` // how many items the line covers, so a bulk line prints "+126" without counting
	EventIDs []ID               `json:"event_ids"`
}

// TeamVerdictRow projects one relayed or delegated verdict and its 7-day deny posture (SPEC §7.5, §9.9, §14.1).
type TeamVerdictRow struct {
	ID             ID                `json:"id"`
	DossierID      ID                `json:"dossier_id"`
	DossierGoal    string            `json:"dossier_goal"`
	DossierTitle   string            `json:"dossier_title"`
	ArtifactSHA256 Hash              `json:"artifact_sha256"`
	Decision       Decision          `json:"decision"`
	Provenance     VerdictProvenance `json:"provenance"`
	Principal      Principal         `json:"principal"`
	OnBehalfOf     *ID               `json:"on_behalf_of,omitempty"`
	SourceMsgID    string            `json:"source_msg_id,omitempty"`
	Quote          string            `json:"quote,omitempty"`
	GrantRef       string            `json:"grant_ref,omitempty"`
	SpotChecked    bool              `json:"spot_checked"`
	DeniedAt       *time.Time        `json:"denied_at,omitempty"`
	DenyEligible   bool              `json:"deny_eligible"`
	DenyDeadline   *time.Time        `json:"deny_deadline,omitempty"`
	CreatedAt      time.Time         `json:"created_at"`
}

// TeamRelayedGoalRow projects one goal created or changed by a supervisor on a person's behalf (SPEC §7.5).
type TeamRelayedGoalRow struct {
	EventID     ID         `json:"event_id"`
	Kind        EventKind  `json:"kind"`
	EntityKind  EntityKind `json:"entity_kind"`
	EntityID    ID         `json:"entity_id"`
	Handle      string     `json:"handle"`
	Title       string     `json:"title,omitempty"`
	Actor       Principal  `json:"actor"`
	OnBehalfOf  ID         `json:"on_behalf_of"`
	SourceMsgID string     `json:"source_msg_id"`
	Quote       string     `json:"quote"`
	At          time.Time  `json:"at"`
	RevertedAt  *time.Time `json:"reverted_at,omitempty"`
	Superseded  bool       `json:"superseded,omitempty"`
}

// TeamPage bounds one TeamView history list to its most recent page, newest first (SPEC §14.1):
// Items holds only this page, Total is the true row count before paging, and NextCursor — set only
// when more rows follow — is the opaque cursor a "Show more" request echoes back (as that list's
// entry in TeamFilter.Cursors) to fetch the next page.
type TeamPage[T any] struct {
	Items      []T    `json:"items"`
	Total      int    `json:"total"`
	NextCursor string `json:"next_cursor,omitempty"`
}

// TeamView is the L0-computed sixth visibility view answering "What each person and L3 did in whose name"
// (SPEC §1.3 K4, §7.1–§7.6, §9.9, §14.1–§14.2).
type TeamView struct {
	ContractVersion int                `json:"contract_version"`
	AsOf            time.Time          `json:"as_of"`
	Members         []TeamMemberStatus `json:"members"`
	Nodes           []NodeStatus       `json:"nodes"`
	// Steers, Decisions and RelayedVerdicts are history lists capped to their most recent page
	// (SPEC §14.1): the client's "Show more" fetches the next page with the TeamFilter.Cursors
	// entry TeamPage.NextCursor gave it. Members, Nodes and the cost headline below are complete.
	Steers          TeamPage[TeamSteerRow]   `json:"steers"`
	Decisions       TeamPage[TeamDecision]   `json:"decisions"`
	RelayedVerdicts TeamPage[TeamVerdictRow] `json:"relayed_verdicts"`
	RelayedGoals    []TeamRelayedGoalRow     `json:"relayed_goals,omitempty"`
	Evidence        Evidence                 `json:"evidence"`
	// CostPerConfirmedItem is the same confirmed-item cost metric Insights' own verdict strip
	// reports (metrics.CostPerConfirmed), measured over the trailing CostWindowDays. It is carried
	// here, not only on the Efficiency view, so Fleet's headline can show it without ever
	// requesting that view itself (SPEC §5.2 item 6).
	CostPerConfirmedItem Reading[float64] `json:"cost_per_confirmed_item"`
	// CostWindowDays is the window the reading actually answers from, never the headline's own
	// 28d request when the ledger's recorded history is younger than that: CostWindowAllHistory
	// then names it as the ledger's whole history, and the client states that in visible text,
	// never only a tooltip (SPEC §5.2 item 7).
	CostWindowDays       int  `json:"cost_window_days"`
	CostWindowAllHistory bool `json:"cost_window_all_history,omitempty"`
}

// ListCount makes a capped list honest: Total is the true row count before the cap and
// HasMore says whether rows were dropped. A complete list has HasMore false and Total == len.
type ListCount struct {
	Total   int  `json:"total"`
	HasMore bool `json:"has_more"`
}

// BriefTotals carries the ListCount of every list the L3 brief caps at its top level.
type BriefTotals struct {
	Objectives    ListCount `json:"objectives"`
	Escalations   ListCount `json:"escalations"`
	OpenAsks      ListCount `json:"open_asks"`
	OpenFindings  ListCount `json:"open_findings"`
	RecentRelayed ListCount `json:"recent_relayed"`
}

// L3Brief is the deterministic kernel-generated summary allowing a human to resume their L3
// in a fresh session without replaying raw events (SPEC §1.4, §7.6).
type L3Brief struct {
	ContractVersion int              `json:"contract_version"`
	AsOf            time.Time        `json:"as_of"`
	Owner           ID               `json:"owner"`
	Cursor          int64            `json:"cursor"` // the outbox position it was read at; news after it is not in it
	Objectives      []BriefObjective `json:"objectives"`
	Escalations     []DossierWait    `json:"escalations"`
	OpenAsks        []Ask            `json:"open_asks"`
	OpenFindings    []BriefFinding   `json:"open_findings"`
	RecentRelayed   []TeamVerdictRow `json:"recent_relayed"`
	Totals          BriefTotals      `json:"totals"`
	ActiveRouterVer string           `json:"active_router_ver,omitempty"`
	IntentGuidance  string           `json:"intent_guidance,omitempty"`
	ActivePolicyVer string           `json:"active_policy_ver,omitempty"`
	Evidence        Evidence         `json:"evidence"`
	// Words holds everything said to this supervisor that is not closed, oldest first, never cut.
	Words []WaitNotice `json:"words,omitempty"`
	// Rules holds the rules for supervisors, the most repeated first.
	Rules []BriefRule `json:"rules,omitempty"`
	// Journal is the owner's latest stored journal artifact, nil when none has ever been set
	// (SPEC §8.3, requirement 1-2).
	Journal *L3JournalBrief `json:"journal,omitempty"`
	// Known is the space's current "what holds now" page, nil when empty.
	Known *KnownPage `json:"known,omitempty"`
	// RecentKnownChanges lists recent space-context changes made by other members or supervisors.
	RecentKnownChanges []KnownChange `json:"recent_known_changes,omitempty"`
	// KnownChangesTruncated is true when the brief size backstop reduced or dropped RecentKnownChanges.
	KnownChangesTruncated bool `json:"known_changes_truncated,omitempty"`
}

// BriefRule is one rule for supervisors in the L3 brief.
type BriefRule struct {
	ID   ID     `json:"id"`
	Text string `json:"text"`
	From ID     `json:"from,omitempty"`
	RuleRepeats
}

// BriefObjective is one Objective in the L3 brief: its title and Key Results with counts only
// (SPEC §8.3, requirement 2), never a Key Result's dossier id list.
type BriefObjective struct {
	ID         ID               `json:"id"`
	Title      string           `json:"title"`
	Status     ObjectiveStatus  `json:"status"`
	KeyResults []BriefKeyResult `json:"key_results"`
}

// BriefKeyResult is one Key Result in the L3 brief: its title and dossier state counts.
type BriefKeyResult struct {
	ID             ID     `json:"id"`
	Title          string `json:"title"`
	TotalDossiers  int    `json:"total_dossiers"`
	OpenCount      int    `json:"open_count"`
	RunningCount   int    `json:"running_count"`
	DeliveredCount int    `json:"delivered_count"`
	ConfirmedCount int    `json:"confirmed_count"`
	ParkedCount    int    `json:"parked_count"`
	CancelledCount int    `json:"cancelled_count"`
	Remaining      int    `json:"remaining"`

	Checks ClosedChecks `json:"checks,omitzero"`
}

// BriefFinding is an open audit finding in the L3 brief: its id, severity, category and one
// line of recommended action (SPEC §8.3, requirement 2), not its evidence.
type BriefFinding struct {
	ID       ID            `json:"id"`
	Severity Severity      `json:"severity"`
	Category AuditCategory `json:"category"`
	Action   string        `json:"action"`
}

// L3JournalBrief is the latest stored journal artifact folded into the L3 brief (SPEC §8.3,
// requirement 1-2). Body is capped so the whole brief stays within its own rendered size cap;
// the full, untruncated journal is always available from `teuet l3 journal show`. Ready and At,
// read against the brief's own AsOf, show a reader or a freshly rotated session the journal's
// staleness: a hard rotation may have had to proceed on one that was never marked ready, or
// one written long before now (requirement 3).
type L3JournalBrief struct {
	Version   int       `json:"version"`
	Ready     bool      `json:"ready"`
	Author    ID        `json:"author"`
	At        time.Time `json:"at"`
	Body      string    `json:"body"`
	Truncated bool      `json:"truncated,omitempty"`
}

// SnapshotKeyResult is an allowlisted Key Result progress summary inside ExternalSnapshot (SPEC §14.3).
type SnapshotKeyResult struct {
	ID             ID               `json:"id"`
	Title          string           `json:"title"`
	TotalDossiers  int              `json:"total_dossiers"`
	ConfirmedCount int              `json:"confirmed_count"`
	ConfirmedRatio Reading[float64] `json:"confirmed_ratio"`
}

// SnapshotObjective is an allowlisted Objective summary inside ExternalSnapshot (SPEC §14.3).
type SnapshotObjective struct {
	ID         ID                  `json:"id"`
	Title      string              `json:"title"`
	Priority   int                 `json:"priority"`
	KeyResults []SnapshotKeyResult `json:"key_results"`
}

// SnapshotDossierSummary is an allowlisted dossier status row inside ExternalSnapshot (SPEC §14.3).
type SnapshotDossierSummary struct {
	ID             ID              `json:"id"`
	KRID           ID              `json:"kr_id"`
	State          DossierState    `json:"state"`
	WaitingOn      WaitingOn       `json:"waiting_on"`
	ComplexityTier *ComplexityTier `json:"complexity_tier,omitempty"`
	PolicyPackVer  string          `json:"policy_pack_ver"`
	ReworkCount    int             `json:"rework_count"`
}

// ExternalSnapshot is the strictly allowlisted, redacted static export for sharing outside the team
// (SPEC §9.9, §14.3). It intentionally excludes filesystem paths, hostnames, tokens, credentials,
// quotes, raw transcripts, and personal profiles.
type ExternalSnapshot struct {
	SnapshotVersion  int                      `json:"snapshot_version"`
	ContractVersion  int                      `json:"contract_version"`
	MetricDefVer     int                      `json:"metric_def_ver"`
	GeneratedAt      time.Time                `json:"generated_at"`
	RedactionsMade   int                      `json:"redactions_made"`
	Window           TimeRange                `json:"window"`
	ConfirmedByBasis map[ConfirmBasis]int     `json:"confirmed_by_basis"`
	Objectives       []SnapshotObjective      `json:"objectives"`
	Dossiers         []SnapshotDossierSummary `json:"dossiers"`
	Primary          []MetricReading          `json:"primary"`
	Diagnostic       []MetricReading          `json:"diagnostic"`
	Weight           []MetricReading          `json:"weight"`
	AuditHealth      AuditHealthReading       `json:"audit_health"`
	ActiveRouterVer  string                   `json:"active_router_ver,omitempty"`
	ActivePolicyVer  string                   `json:"active_policy_ver,omitempty"`
	ActiveRuleCount  int                      `json:"active_rule_count"`
	NodeHealth       Reading[int]             `json:"node_health"`
	Quota            Reading[float64]         `json:"quota"`
	Budget           Reading[float64]         `json:"budget_remaining_usd"`
}
