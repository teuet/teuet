package integration

import (
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

func TestItemsBehindOneBusyPlaceGetOneQuestion(t *testing.T) {
	for name, tc := range map[string]struct {
		limited, continued bool
		cause              string
	}{
		"full node":                      {cause: "node:node-bob"},
		"full node with continued items": {continued: true, cause: "node:node-bob"},
		"key result limit":               {limited: true, cause: "limit:"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFleet(t)
			f.setCap(1000)
			node := f.registerNode("node-bob", nil).ID
			f.reportProbe(node, "pool-bob", 8, true, "", nil)
			beat := func(more int, leases ...domain.LeaseHeartbeat) {
				t.Helper()
				_, err := f.l0.Heartbeat(f.ctx(), nodePrincipal(node), kernel.HeartbeatRequest{
					NodeID: node, Leases: leases, Capacity: &domain.NodeCapacity{Active: len(leases), More: more},
				})
				check(t, err)
			}
			room, cause := 0, tc.cause
			if tc.limited {
				room, cause = 5, cause+string(f.kr())+":1"
				check(t, f.l0.SetRunLimit(f.ctx(), owner, f.kr(), new(1), domain.Setting{Reason: "quota"}))
			}
			for _, goal := range []string{"Write part one", "Write part two", "Write part three", "Write part four"} {
				f.openDossier(goal, nil, []domain.RepoTarget{}, nil)
			}
			beat(room + 1)
			f.sweep()
			if tc.continued {
				beat(3) // one place is kept for continued work
				for _, run := range []*domain.Run{f.pull(node).Run, f.pull(node).Run} {
					f.receipt(node, *run, kernel.RunReceipt{Outcome: domain.RunFailed, ErrorClass: "environment", ErrorMessage: "node restarted"})
				}
				f.advance(3 * time.Minute)
				beat(room + 1)
				f.reportProbe(node, "pool-bob", 8, true, "", nil)
				f.sweep()
			}
			res := f.pull(node)
			if !res.Leased {
				t.Fatal("the free place was not leased")
			}
			questions := func(minutes int) []domain.Ask {
				t.Helper()
				for range minutes {
					f.advance(time.Minute)
					beat(room, domain.LeaseHeartbeat{RunID: res.Run.ID, LeaseEpoch: res.Run.LeaseEpoch, LastEventAt: f.clock.at})
					f.reportProbe(node, "pool-bob", 8, true, "", nil)
					f.sweep()
				}
				return f.asks(nil)
			}
			equal(t, "questions before the limit", len(questions(50)), 0)
			held := slices.ContainsFunc(f.now().Status, func(l domain.StatusLine) bool { return dispatch.WorkerCapacityHold(l.Detail) })
			equal(t, "a continued item waits for a holder", held, tc.continued)
			asks := questions(20)
			equal(t, "questions after the limit", len(asks), 1)
			equal(t, "root cause", asks[0].RootCauseKey, domain.AboutEscalation.Key(cause))
		})
	}
}
