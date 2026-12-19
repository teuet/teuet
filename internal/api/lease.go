package api

import (
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

// leaseResponse keeps node RPCs compatible with watchers and nodes that use
// Go field names. Fields that differ only in case already decode on old nodes.
type leaseResponse kernel.PullLeaseResult

type leaseRun struct {
	domain.Run
	DossierID, FailoverFrom, ShadowProposalID, ShadowOfRunID                      *domain.ID
	NodeID, PoolID                                                                domain.ID
	LeaseEpoch                                                                    int64
	IntentRev                                                                     domain.Revision
	ModelTier                                                                     *string
	LeaseExpiresAt, EndedAt                                                       *time.Time
	StartedAt                                                                     time.Time
	SessionID, ShardKey, WorktreePath, RouterStateVer, PolicyPackVer, TriggerKind string
	ReviewerIndependence                                                          domain.ReviewerIndependence
	ReservedCost                                                                  float64
	CostBasis                                                                     *domain.Basis
}

type leasePathClaim struct {
	domain.PathClaim
	RepoID, DossierID, RunID domain.ID
	ClaimedAt                time.Time
	ReleasedAt               *time.Time
}

func (res leaseResponse) MarshalJSON() ([]byte, error) {
	var run *leaseRun
	if r := res.Run; r != nil {
		run = &leaseRun{
			Run: *r, DossierID: r.DossierID, NodeID: r.NodeID, LeaseEpoch: r.LeaseEpoch, LeaseExpiresAt: r.LeaseExpiresAt,
			ModelTier: r.ModelTier, PoolID: r.PoolID, SessionID: r.SessionID, ShardKey: r.ShardKey, WorktreePath: r.WorktreePath,
			ReviewerIndependence: r.ReviewerIndependence, RouterStateVer: r.RouterStateVer, PolicyPackVer: r.PolicyPackVer,
			IntentRev: r.IntentRev, ReservedCost: r.ReservedCost, CostBasis: r.CostBasis, StartedAt: r.StartedAt, EndedAt: r.EndedAt,
			FailoverFrom: r.FailoverFrom, ShadowProposalID: r.ShadowProposalID, ShadowOfRunID: r.ShadowOfRunID, TriggerKind: r.TriggerKind,
		}
	}
	var claims []leasePathClaim
	if res.PathClaims != nil {
		claims = make([]leasePathClaim, 0, len(res.PathClaims))
	}
	for _, claim := range res.PathClaims {
		claims = append(claims, leasePathClaim{
			PathClaim: claim, RepoID: claim.RepoID, DossierID: claim.DossierID, RunID: claim.RunID,
			ClaimedAt: claim.ClaimedAt, ReleasedAt: claim.ReleasedAt,
		})
	}
	type result leaseResponse
	return json.Marshal(struct {
		result
		Run        *leaseRun
		PathClaims []leasePathClaim
	}{result(res), run, claims})
}

func (res *leaseResponse) UnmarshalJSON(data []byte) error {
	// Older watchers emit the Go field names. New watchers send both spellings for renamed
	// fields, which resolve to the same destination under case-insensitive matching.
	return jsonv2.Unmarshal(data, (*kernel.PullLeaseResult)(res),
		jsonv2.MatchCaseInsensitiveNames(true), jsontext.AllowDuplicateNames(true))
}
