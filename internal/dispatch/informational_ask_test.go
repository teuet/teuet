package dispatch

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// An informational ask -- a relayed spot check, an intent-consolidation notice, or a
// rework-cap notice -- loops a human in without needing an answer before work continues.
// Before domain.AskRule.Informs, hasOpenAsk treated every open ask as blocking, so a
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

	ask := openInformationalAsk(domain.AboutVerdictCheck.Key("verdict-1"), d.ID, now)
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

	ask := openInformationalAsk(domain.AboutReworkCap.Key(string(d.ID)), d.ID, now)
	tx.asks[ask.ID] = ask

	pull, err := s.Pull(t.Context(), tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
	if err != nil {
		t.Fatalf("Pull error: %v", err)
	}
	if !pull.Leased {
		t.Fatalf("Pull with only a rework_cap ask open = %+v, want leased", pull)
	}
}

func TestQuestionHoldAgreesWithDispatch(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name       string
		state      domain.AskState
		timeout    domain.AskTimeout
		topic      domain.AskTopic
		resolution domain.AskState
		verifying  bool
		holds      bool
	}{
		{name: "open", state: domain.AskOpen, holds: true},
		{name: "keep waiting", state: domain.AskTimedOut, timeout: domain.TimeoutKeepWaiting, holds: true},
		{name: "park", state: domain.AskTimedOut, timeout: domain.TimeoutPark},
		{name: "deputy", state: domain.AskTimedOut, timeout: domain.TimeoutRouteToDeputy},
		{name: "legacy fallback", state: domain.AskTimedOut, timeout: domain.TimeoutTakeFallback},
		{name: "expired work request", state: domain.AskTimedOut, timeout: domain.TimeoutKeepWaiting, topic: domain.AboutWorkRequest},
		{name: "superseded by answer", state: domain.AskTimedOut, timeout: domain.TimeoutKeepWaiting, resolution: domain.AskAnswered},
		{name: "superseded by withdrawal", state: domain.AskTimedOut, timeout: domain.TimeoutKeepWaiting, resolution: domain.AskWithdrawn},
		{name: "informing", state: domain.AskOpen, topic: domain.AboutVerdictCheck},
		{name: "authorization permits verifier", state: domain.AskOpen, topic: domain.AboutAuthorization, verifying: true},
		{name: "expired authorization permits verifier", state: domain.AskTimedOut, timeout: domain.TimeoutKeepWaiting, topic: domain.AboutAuthorization, verifying: true},
		{name: "other question holds verifier", state: domain.AskTimedOut, timeout: domain.TimeoutKeepWaiting, verifying: true, holds: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, d, node, pool := seedBasicFixture(now)
			role := domain.RunWorker
			if tc.verifying {
				role = domain.RunVerifier
				tx, d, node, pool, _ = queueDeliveredRun(t, now, role)
				delete(tx.runs, "queued-verifier")
				delete(tx.runs, "done-merge")
				tx.sideEffects, tx.probes = nil, nil
			}
			ask := domain.Ask{ID: "ask", Kind: domain.AskFieldAcceptance, DossierIDs: []domain.ID{d.ID},
				RootCauseKey: tc.topic.Key("question"), Question: "Proceed?", State: tc.state, TimeoutDefault: tc.timeout,
				OpenedAt: now.Add(-time.Hour), Deadline: now}
			if tc.state == domain.AskTimedOut {
				ask.ClosedAt = &now
			}
			if tc.resolution != "" {
				next := ask
				next.ID, next.State, next.OpenedAt = "replacement", tc.resolution, now
				tx.asks[next.ID] = next
			}
			tx.asks[ask.ID] = ask
			asks, err := tx.Asks(t.Context(), &d.ID)
			if err != nil {
				t.Fatal(err)
			}
			wait := d.Wait(domain.WaitFacts{Asks: asks, Role: role})
			if got := wait.Ask != nil; got != tc.holds {
				t.Errorf("view named a holding question = %v, want %v", got, tc.holds)
			}

			s := New(&seqIDs{prefix: "t"})
			enq := EnqueueRequest{DossierID: d.ID, Role: role, Pools: []domain.PoolSnapshot{pool}, Now: now}
			res, err := s.Enqueue(t.Context(), tx, enq)
			if err != nil || res.Queued == tc.holds || (res.WaitReason == domain.WaitHuman) != tc.holds {
				t.Errorf("enqueue = %+v, %v, want question hold = %v", res, err, tc.holds)
			}
			if !res.Queued {
				// Queue before the question is raised, then restore it for the lease gate.
				saved := tx.asks
				tx.asks = nil
				res, err = s.Enqueue(t.Context(), tx, enq)
				tx.asks = saved
				if err != nil || !res.Queued {
					t.Fatalf("enqueue before question = %+v, %v", res, err)
				}
			}
			pull, err := s.Pull(t.Context(), tx, PullRequest{NodeID: node.ID, Pools: enq.Pools, Now: now})
			if err != nil || pull.Leased == tc.holds {
				t.Errorf("lease = %v, %v, want question hold = %v", pull.Leased, err, tc.holds)
			}
		})
	}
}
