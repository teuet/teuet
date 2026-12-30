package dispatch

import (
	"context"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestQueueOrder(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	const older, newer = -time.Minute, time.Duration(0)
	item := domain.ID("item")
	shadow := domain.ID("proposal")
	type entry struct {
		run       domain.Run
		priority  *int
		objective int
		started   bool
		weekly    bool
	}
	entryOf := func(role domain.RunRole, objective int, queued time.Duration, mutate ...func(*entry)) entry {
		e := entry{run: domain.Run{ID: "run-m", Role: role, DossierID: &item, QueuedAt: now.Add(queued)}, objective: objective}
		if role == domain.RunCoordinator || role == domain.RunProposer {
			e.run.DossierID = nil
		}
		for _, m := range mutate {
			m(&e)
		}
		e.run = e.run.Classified()
		return e
	}
	priority := func(p int) func(*entry) { return func(e *entry) { e.priority = &p } }
	started := func(e *entry) { e.started = true }
	shadowed := func(e *entry) { e.run.ShadowProposalID = &shadow }
	noItem := func(e *entry) { e.run.DossierID = nil }
	sampled := func(e *entry) { e.run.TriggerKind = string(domain.TriggerRandomSample) }
	weekly := func(e *entry) { sampled(e); e.weekly = true }
	id := func(id domain.ID) func(*entry) { return func(e *entry) { e.run.ID = id } }

	for _, tc := range []struct {
		name         string
		first, later entry
	}{
		{"Objective priority before coordinator", entryOf(domain.RunWorker, 0, newer), entryOf(domain.RunCoordinator, 1, older)},
		{"Objective priority before item priority", entryOf(domain.RunWorker, 1, newer), entryOf(domain.RunWorker, 2, older, priority(0))},
		{"no Objective last", entryOf(domain.RunWorker, 9, newer), entryOf(domain.RunReviewer, math.MaxInt, older)},
		{"coordinator before item priority zero", entryOf(domain.RunCoordinator, 1, newer), entryOf(domain.RunReviewer, 1, older, priority(0))},
		{"item priority zero before a positive rank", entryOf(domain.RunWorker, 1, newer, priority(0)), entryOf(domain.RunWorker, 1, older, priority(1))},
		{"lower item priority number", entryOf(domain.RunWorker, 1, newer, priority(1)), entryOf(domain.RunReviewer, 1, older, priority(2))},
		{"item without priority last", entryOf(domain.RunWorker, 1, newer, priority(5)), entryOf(domain.RunReviewer, 1, older)},
		{"review before first worker run", entryOf(domain.RunReviewer, 1, newer), entryOf(domain.RunWorker, 1, older)},
		{"merge before first worker run", entryOf(domain.RunMerge, 1, newer), entryOf(domain.RunWorker, 1, older)},
		{"verifier before first worker run", entryOf(domain.RunVerifier, 1, newer), entryOf(domain.RunWorker, 1, older)},
		{"review of open work before a recheck", entryOf(domain.RunReviewer, 1, newer), entryOf(domain.RunReviewer, 1, older, sampled)},
		{"recheck before first worker run", entryOf(domain.RunReviewer, 1, newer, sampled), entryOf(domain.RunWorker, 1, older)},
		{"weekly draw behind all other work", entryOf(domain.RunProposer, 2, newer), entryOf(domain.RunReviewer, 1, older, weekly)},
		{"item audit before first worker run", entryOf(domain.RunAuditor, 1, newer), entryOf(domain.RunWorker, 1, older)},
		{"continued worker before first worker run", entryOf(domain.RunWorker, 1, newer, started), entryOf(domain.RunWorker, 1, older)},
		{"first worker run before audit without an item", entryOf(domain.RunWorker, 1, newer), entryOf(domain.RunAuditor, 1, older, noItem)},
		{"first worker run before proposal", entryOf(domain.RunWorker, 1, newer), entryOf(domain.RunProposer, 1, older)},
		{"first worker run before shadow run", entryOf(domain.RunWorker, 1, newer), entryOf(domain.RunReviewer, 1, older, shadowed)},
		{"older run of one rank", entryOf(domain.RunReviewer, 1, older, id("run-z")), entryOf(domain.RunMerge, 1, newer, id("run-a"))},
		{"run ID last", entryOf(domain.RunReviewer, 1, newer, id("run-a")), entryOf(domain.RunReviewer, 1, newer, id("run-b"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := func(e entry) queueKey {
				return newQueueKey(e.run, domain.Dossier{Priority: e.priority}, e.objective, e.started, e.weekly)
			}
			if a, b := key(tc.first), key(tc.later); a.compare(b) >= 0 || b.compare(a) <= 0 {
				t.Fatalf("%+v does not sort before %+v", a, b)
			}
		})
	}

	t.Run("repair of a landed branch before all other work", func(t *testing.T) {
		repair := newQueueKey(domain.Run{Role: domain.RunWorker, QueuedAt: now}, domain.Dossier{
			First: &domain.Setting{By: domain.Principal{ID: "l0", Kind: domain.PrincipalKernel}, At: now}}, math.MaxInt, true, false)
		coordinator := newQueueKey(domain.Run{Role: domain.RunCoordinator, QueuedAt: now.Add(older)}, domain.Dossier{}, 0, false, false)
		if repair.compare(coordinator) >= 0 {
			t.Fatalf("%+v does not sort before %+v", repair, coordinator)
		}
	})

	// Pull derives each key from the ledger as it is at that moment.
	t.Run("pull", func(t *testing.T) {
		tx, base, node, pool := seedBasicFixture(now)
		pool.RemainingUnits = intReading(100)
		tx.pools[pool.ID] = pool
		tx.objectives["obj-1"] = domain.Objective{ID: "obj-1", Priority: 1}
		tx.objectives["obj-0"] = domain.Objective{ID: "obj-0", Priority: 0}
		tx.krs["kr-0"] = domain.KeyResult{ID: "kr-0", ObjectiveID: "obj-0"}
		tx.proposals[shadow] = domain.Proposal{ID: shadow, State: domain.ProposalDraft, ExpiresAt: now.Add(time.Hour)}
		add := func(id domain.ID, mutate func(*domain.Dossier, *domain.Run)) {
			d := base
			d.ID = "item-" + id
			run := domain.Run{ID: id, DossierID: &d.ID, Role: domain.RunWorker, IntentRev: d.Intent.Rev, QueuedAt: now}
			mutate(&d, &run)
			tx.dossiers[d.ID] = d
			tx.runs[id] = run
		}
		add("a-first", func(*domain.Dossier, *domain.Run) {})
		add("b-shadow", func(_ *domain.Dossier, r *domain.Run) { r.ShadowProposalID = &shadow })
		add("c-continued", func(d *domain.Dossier, r *domain.Run) {
			prev := *r
			prev.ID, prev.LeaseEpoch, prev.EndedAt = "c-previous", 1, &now
			tx.runs[prev.ID] = prev
		})
		add("d-priority", func(d *domain.Dossier, _ *domain.Run) { d.Priority = new(3) })
		add("e-first-objective", func(d *domain.Dossier, _ *domain.Run) { d.KRID = "kr-0" })
		tx.runs["f-coordinator"] = domain.Run{ID: "f-coordinator", Role: domain.RunCoordinator, ShardKey: "KR:kr-1#2", QueuedAt: now}
		tx.runs["g-split-objective"] = domain.Run{ID: "g-split-objective", Role: domain.RunCoordinator, ShardKey: "O:obj-1#2", QueuedAt: now}

		s := New(&seqIDs{prefix: "order"})
		var got []domain.ID
		pull := func() {
			res, err := s.Pull(context.Background(), tx, PullRequest{NodeID: node.ID, Now: now})
			if err != nil || !res.Leased {
				t.Fatalf("pull after %v: leased=%v err=%v", got, res.Leased, err)
			}
			got = append(got, res.Run.ID)
		}
		for range 4 {
			pull()
		}
		// A changed priority counts at the next pull.
		d := tx.dossiers["item-a-first"]
		d.Priority = new(0)
		tx.dossiers[d.ID] = d
		for range 3 {
			pull()
		}
		want := []domain.ID{"f-coordinator", "g-split-objective", "c-continued", "e-first-objective", "a-first", "d-priority", "b-shadow"}
		if !slices.Equal(got, want) {
			t.Fatalf("order = %v, want %v", got, want)
		}
	})
}

func TestBatchRunWaitsAmongItemChecksByAge(t *testing.T) {
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	tx, base, _, _ := seedBasicFixture(now)
	add := func(id domain.ID, role domain.RunRole, priority, second int) {
		d := base
		d.ID, d.Priority = id, &priority
		tx.dossiers[id] = d
		tx.runs[id] = domain.Run{ID: id, Role: role, DossierID: &id, IntentRev: d.Intent.Rev, QueuedAt: now.Add(time.Duration(second) * time.Second)}
	}
	add("repair", domain.RunWorker, 0, 0)
	add("newer-first", domain.RunVerifier, 1, 3)
	add("review", domain.RunReviewer, 2, 0)
	add("newer-second", domain.RunVerifier, 3, 2)
	add("older-first", domain.RunVerifier, 4, 1)
	add("older-second", domain.RunVerifier, 5, 0)
	tx.runs["batch"] = domain.Run{ID: "batch", Role: domain.RunVerifier, QueuedAt: now.Add(time.Second),
		TriggerKind: domain.BatchSuiteKind(domain.RepoBranch{RepoID: "repo-1", Branch: "refs/heads/main"})}

	q := leaseQueue{reader: tx}
	_, queued, _, err := q.loadQueue(t.Context(), PullRequest{Now: now.Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	var got []domain.ID
	for _, run := range queued {
		got = append(got, run.ID)
	}
	want := []domain.ID{"repair", "older-first", "review", "older-second", "batch", "newer-first", "newer-second"}
	if !slices.Equal(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
}
