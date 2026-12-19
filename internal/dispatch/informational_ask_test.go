package dispatch

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// An informational ask -- a relayed spot check, an intent-consolidation notice, or a
// rework-cap notice -- loops a human in without needing an answer before work continues.
// Before domain.AskBlocksWork existed, hasOpenAsk treated every open ask as blocking, so a
// sampled relayed verdict left a dossier with nothing queued (TestRelayedSpotCheckAskDoesNotBlockWorkerEnqueue)
// or leased (TestPullIgnoresInformationalAsks) until the ask's own deadline passed.

func openInformationalAsk(rootCauseKey string, dossierID domain.ID, now time.Time) domain.Ask {
	return domain.Ask{
		ID:           domain.ID("ask-" + rootCauseKey),
		Kind:         domain.AskFieldAcceptance,
		DossierIDs:   []domain.ID{dossierID},
		RootCauseKey: rootCauseKey,
		Question:     "informational only",
		State:        domain.AskOpen,
		OpenedAt:     now,
	}
}

func TestRelayedSpotCheckAskDoesNotBlockWorkerEnqueue(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	tx, d, _, pool := seedBasicFixture(now)

	ask := openInformationalAsk(domain.RelayedSpotCheckAskPrefix+"verdict-1", d.ID, now)
	tx.asks[ask.ID] = ask

	s := New(&seqIDs{prefix: "t"})
	res, err := s.Enqueue(t.Context(), tx, EnqueueRequest{
		DossierID: d.ID,
		Role:      domain.RunWorker,
		Pools:     []domain.PoolSnapshot{pool},
		Now:       now,
	})
	if err != nil {
		t.Fatalf("Enqueue error: %v", err)
	}
	if !res.Queued || res.WaitReason != domain.WaitNone {
		t.Fatalf("Enqueue with only a relayed_spot_check ask open = %+v, want queued with WaitNone", res)
	}
}

func TestPullIgnoresInformationalAsks(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	tx, d, node, pool := seedBasicFixture(now)

	s := New(&seqIDs{prefix: "t"})
	enq, err := s.Enqueue(t.Context(), tx, EnqueueRequest{
		DossierID: d.ID,
		Role:      domain.RunWorker,
		Pools:     []domain.PoolSnapshot{pool},
		Now:       now,
	})
	if err != nil || !enq.Queued {
		t.Fatalf("Enqueue = %+v, %v", enq, err)
	}

	ask := openInformationalAsk(domain.ReworkCapAskPrefix+string(d.ID), d.ID, now)
	tx.asks[ask.ID] = ask

	pull, err := s.Pull(t.Context(), tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
	if err != nil {
		t.Fatalf("Pull error: %v", err)
	}
	if !pull.Leased {
		t.Fatalf("Pull with only a rework_cap ask open = %+v, want leased", pull)
	}
}
