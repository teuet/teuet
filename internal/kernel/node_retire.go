package kernel

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

type RetireNodeRequest struct {
	NodeID domain.ID `json:"node_id"`
	Reason string    `json:"reason,omitempty"`
}

func (s *service) RetireNode(ctx context.Context, actor domain.Principal, req RetireNodeRequest) error {
	if actor.Kind != domain.PrincipalHuman {
		return ErrForbidden
	}
	if !hasText(string(req.NodeID)) {
		return invalid("retirement requires a node ID")
	}
	return s.update(ctx, actor, func(c command) error {
		node, err := c.tx.Node(ctx, req.NodeID)
		if err != nil {
			return err
		}
		if actor.ID != node.Owner {
			lost, err := c.nodeLost(node)
			if err != nil {
				return err
			}
			teamOwner, err := c.teamOwnerID()
			if err != nil {
				return err
			}
			if !lost || actor.ID != teamOwner || c.bySupervisor() {
				return ErrForbidden
			}
		}
		retired, err := c.retiredNodes()
		if err != nil || retired[node.ID] != nil {
			return err
		}
		if err := c.trackLegacyNodeToken(node); err != nil {
			return err
		}
		ev := c.event(domain.EventNodeRetired, domain.EntityNode, node.ID, nil)
		ev.Detail.ReasonCode = redact(strings.TrimSpace(req.Reason))
		if err := c.tx.AppendEvent(ctx, ev); err != nil {
			return err
		}
		if actor.ID != node.Owner {
			if err := c.tell(noticeRevoked+":"+string(node.ID), node.Owner, fmt.Sprintf(
				"%s retired your node %s; its credential is revoked once no run is left there.", actor, node.ID)); err != nil {
				return err
			}
		}
		open := domain.AlertOpen
		alerts, err := c.tx.Alerts(ctx, &open)
		if err != nil {
			return err
		}
		for _, a := range alerts {
			switch a.RootCauseKey {
			case "node_lost:" + string(node.ID), noticeNodeConfig + ":" + string(node.ID),
				noticeUpgrade + ":" + string(node.ID), noticeUpgradeRollback + ":" + string(node.ID),
				noticeHostUpgrade + ":" + string(node.ID), noticeHostUpgradeRollback + ":" + string(node.ID):
				if err := audit.ResolveAlert(ctx, c.tx, c.s.ids, c.actor, a, c.at, "retired"); err != nil {
					return err
				}
			}
		}
		// The retirement just appended isn't in the cache this transaction already loaded above;
		// drop it so revokeDrainedNodeTokens' own retiredNodes() read sees this node retired.
		if c.retired != nil {
			c.retired.loaded = false
		}
		return c.revokeDrainedNodeTokens(node.ID)
	})
}

// nodeLost reports whether a node is currently lost (lost_at set) or has never sent
// a heartbeat: the two conditions under which the team owner may retire another
// member's node (SPEC §8.3).
func (c command) nodeLost(node domain.Node) (bool, error) {
	if node.LostAt != nil {
		return true, nil
	}
	if _, err := c.tx.NodeHeartbeat(c.ctx, node.ID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return true, nil
		}
		return false, err
	}
	return false, nil
}

func (c command) teamOwnerID() (domain.ID, error) { return spaceOwner(c.ctx, c.tx) }

// spaceOwner is the human who authored the ledger's first audit events: the one
// principal `teuet init --owner` designates (SPEC §8.3). The kernel carries no
// separate owner role or table; a fresh ledger's only human able to write before
// any invite exists is that principal, and every later invite is itself issued by
// a human already able to write, so the earliest human actor on record is stable.
func spaceOwner(ctx context.Context, r store.Reader) (domain.ID, error) {
	// One row at a time: the first is nearly always that human, and views read this.
	for after := int64(0); ; {
		events, err := r.Audit(ctx, store.AuditFilter{Limit: 1, AfterPosition: after})
		if err != nil || len(events) == 0 {
			return "", err
		}
		if events[0].Actor.Kind == domain.PrincipalHuman {
			return events[0].Actor.ID, nil
		}
		after = events[0].Position
	}
}

// Keep the registration hash reserved and revoke it through the token ledger.
// Token authentication already checks this ledger before falling back to the node row.
func (c command) trackLegacyNodeToken(node domain.Node) error {
	if _, err := c.tx.TokenByHash(c.ctx, node.TokenHash); !errors.Is(err, store.ErrNotFound) {
		return err
	}
	_, err := c.issueToken(IssueTokenRequest{
		Principal: domain.Principal{ID: node.ID, Kind: domain.PrincipalNode},
		Owner:     node.Owner,
		TokenHash: node.TokenHash,
	})
	return err
}

// The terminal event is the durable retirement record. Node rows and their
// heartbeat, run, and pool history retain their original identities.
func retiredNodes(ctx context.Context, r store.Reader) (map[domain.ID]*time.Time, error) {
	rows, err := r.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventNodeRetired}})
	if err != nil {
		return nil, err
	}
	retired := make(map[domain.ID]*time.Time, len(rows))
	for _, row := range rows {
		retired[row.EntityID] = &row.At
	}
	return retired, nil
}

// retiredNodesCache memoizes retiredNodes for one transaction: PullLease and other
// commands check node retirement from several call sites, and the underlying query
// is a kind-filtered audit scan that otherwise runs again at each one.
type retiredNodesCache struct {
	nodes  map[domain.ID]*time.Time
	loaded bool
}

func (c command) retiredNodes() (map[domain.ID]*time.Time, error) {
	if c.retired == nil {
		// A command built outside s.update (lifecycle adapters, tests) has no shared
		// cache to memoize into; read directly rather than panic on the nil pointer.
		return retiredNodes(c.ctx, c.tx)
	}
	if c.retired.loaded {
		return c.retired.nodes, nil
	}
	nodes, err := retiredNodes(c.ctx, c.tx)
	if err != nil {
		return nil, err
	}
	c.retired.nodes = nodes
	c.retired.loaded = true
	return nodes, nil
}

func (c command) requireActiveNode(id domain.ID) error {
	retired, err := c.retiredNodes()
	if err == nil && retired[id] != nil {
		return ErrForbidden
	}
	return err
}

// A blank node ID checks every retirement during maintenance.
func (c command) revokeDrainedNodeTokens(nodeID domain.ID) error {
	retired, err := c.retiredNodes()
	if err != nil || len(retired) == 0 || (nodeID != "" && retired[nodeID] == nil) {
		return err
	}
	tokens, err := c.tx.Tokens(c.ctx, nil)
	if err != nil {
		return err
	}
	tokens = slices.DeleteFunc(tokens, func(token domain.PrincipalToken) bool {
		id := token.Principal.ID
		return token.Principal.Kind != domain.PrincipalNode || token.RevokedAt != nil ||
			retired[id] == nil || (nodeID != "" && id != nodeID)
	})
	if len(tokens) == 0 {
		return nil
	}
	runs, err := c.tx.Runs(c.ctx, nil)
	if err != nil {
		return err
	}
	live := make(map[domain.ID]bool)
	for _, run := range runs {
		// Let the normal reclaimer settle expired runs before revoking credentials.
		if run.LeaseEpoch > 0 && run.EndedAt == nil {
			live[run.NodeID] = true
		}
	}
	c.actor = l0
	for _, token := range tokens {
		if !live[token.Principal.ID] {
			if err := c.revokeToken(token.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

func activeNodePools(pools []domain.PoolSnapshot, retired map[domain.ID]*time.Time) []domain.PoolSnapshot {
	return slices.DeleteFunc(slices.Clone(pools), func(pool domain.PoolSnapshot) bool {
		return pool.Unavailable == poolRetired || retired[pool.NodeID] != nil
	})
}

func (c command) activeNodePools() ([]domain.PoolSnapshot, error) {
	pools, err := c.tx.Pools(c.ctx, nil)
	if err != nil || len(pools) == 0 {
		return pools, err
	}
	retired, err := c.retiredNodes()
	return activeNodePools(pools, retired), err
}

func (s *service) readNodeHealth(ctx context.Context, r store.Reader, asOf time.Time, retired map[domain.ID]*time.Time, all bool) ([]domain.NodeStatus, domain.Reading[int], error) {
	nodes, err := r.Nodes(ctx)
	if err != nil {
		return nil, domain.Reading[int]{}, err
	}
	heartbeats, err := r.NodeHeartbeats(ctx)
	if err != nil {
		return nil, domain.Reading[int]{}, err
	}
	limits, err := r.RunLimits(ctx)
	if err != nil {
		return nil, domain.Reading[int]{}, err
	}
	for _, l := range limits {
		for i, hb := range heartbeats {
			if l.Scope == "node/"+hb.NodeID && (hb.Capacity == nil || l.Max <= hb.Capacity.Active+max(hb.Capacity.More, hb.Capacity.ModelRoom(domain.RunReviewer))) {
				capacity := domain.NodeCapacity{Reason: fmt.Sprintf("limit of %d runs at once set by %s", l.Max, l.By)}
				if hb.Capacity != nil {
					capacity.Memory = hb.Capacity.Memory
				}
				heartbeats[i].Capacity = &capacity
			}
		}
	}
	statuses, health := buildNodeHealth(nodes, heartbeats, asOf, retired, all, s.targetVersion())
	return statuses, health, nil
}

func (s *service) teamNodes(ctx context.Context, r store.Reader, at time.Time, filter TeamFilter, dossiers []domain.Dossier, runs []domain.Run) ([]domain.NodeStatus, error) {
	retired, err := retiredNodes(ctx, r)
	if err != nil {
		return nil, err
	}
	nodes, _, err := s.readNodeHealth(ctx, r, at, retired, filter.All)
	if filter.MemberID != nil {
		nodes = slices.DeleteFunc(nodes, func(n domain.NodeStatus) bool { return n.Owner != *filter.MemberID })
	}
	attachCurrentRuns(nodes, dossiers, runs)
	return nodes, err
}

// attachCurrentRuns names each node's active, non-shadow run by dossier handle and pipeline stage (SPEC §14.1);
// a node with no such run stays idle (CurrentRun nil). The earliest-started active run speaks for a node, matching
// the one real run a lease permits at a time.
func attachCurrentRuns(nodes []domain.NodeStatus, dossiers []domain.Dossier, runs []domain.Run) {
	byID := make(map[domain.ID]domain.Dossier, len(dossiers))
	for _, d := range dossiers {
		byID[d.ID] = d
	}
	active := activeRuns(runs)
	slices.SortFunc(active, func(a, b domain.Run) int { return cmp.Or(a.QueuedAt.Compare(b.QueuedAt), cmp.Compare(a.ID, b.ID)) })
	byNode := make(map[domain.ID]domain.Run, len(active))
	for _, run := range active {
		if run.Kind == domain.KindShadow || run.DossierID == nil {
			continue
		}
		if _, ok := byNode[run.NodeID]; !ok {
			byNode[run.NodeID] = run
		}
	}
	for i := range nodes {
		run, ok := byNode[nodes[i].ID]
		if !ok {
			continue
		}
		d := byID[*run.DossierID]
		nodes[i].CurrentRun = &domain.NodeCurrentRun{
			DossierID: d.ID, Handle: d.Handle.Handle, Stage: runStage(run.Role), Runtime: run.Runtime, Model: run.Model,
		}
	}
}

// runStage maps an execution's role to the board's six-stage pipeline (SPEC §2.2, §14.1); roles outside the
// per-dossier pipeline (coordinator, proposer) default to work, the stage every dossier starts in.
func runStage(role domain.RunRole) domain.PipelineStage {
	switch role {
	case domain.RunVerifier:
		return domain.StageVerify
	case domain.RunReviewer:
		return domain.StageReview
	case domain.RunAuditor:
		return domain.StageAudit
	case domain.RunMerge:
		return domain.StageMerge
	default:
		return domain.StageWork
	}
}
