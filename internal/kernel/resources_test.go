package kernel

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

func TestResourceWaitsThroughStatusBriefAndEfficiency(t *testing.T) {
	start := time.Date(2030, 2, 1, 0, 0, 0, 0, time.UTC)
	svc, db, kr, _, node := newSteerReachFixture(t, start)
	clock := svc.(*service).clock.(*manualClock)
	ctx := t.Context()

	beat := func(checkPlaces int) {
		t.Helper()
		unwrap(svc.Heartbeat(ctx, node, HeartbeatRequest{NodeID: node.ID,
			Capacity: &domain.NodeCapacity{More: 2, Verifiers: checkPlaces, Reason: "given limit"}}))(t)
	}
	probe := func(units int) {
		t.Helper()
		unwrap(svc.ReportProbe(ctx, node, ReportProbeRequest{
			NodeID: node.ID, PoolID: "pool", Runtime: "test", Models: []string{"test-model"},
			OK: true, RemainingUnits: &units, CapacityUnits: new(10),
			QuotaWindow: domain.QuotaWindow{ResetsAt: new(start.Add(10 * time.Minute))},
		}))(t)
	}
	status := func(cause string, d domain.Dossier) {
		t.Helper()
		now := unwrap(svc.Now(ctx, owner.ID))(t)
		brief := unwrap(svc.L3Brief(ctx, owner, owner.ID))(t)
		for _, shortage := range []*domain.CapacityShortages{now.Shortages, brief.Shortages} {
			if cause == "" {
				if shortage != nil {
					t.Fatalf("shortage remains after admission: %+v", shortage)
				}
				continue
			}
			if shortage == nil || len(shortage.Waiting) != 1 || shortage.Waiting[0].Cause != cause ||
				shortage.Waiting[0].Items != 1 || shortage.Waiting[0].Longest != domain.ID(d.Handle.Handle) {
				t.Fatalf("shortage = %+v, want one %s wait for %s", shortage, cause, d.Handle.Handle)
			}
			if cause == domain.WaitCheckPlace && !slices.Equal(shortage.Fits, []domain.RunRole{domain.RunWorker, domain.RunReviewer}) {
				t.Fatalf("roles with room = %v", shortage.Fits)
			}
		}
	}
	finish := func(role domain.RunRole, target *dispatch.AcceptanceTarget, usage *domain.ProcessUsage) domain.ID {
		t.Helper()
		pull := unwrap(svc.PullLease(ctx, node, PullLeaseRequest{NodeID: node.ID, Target: target}))(t)
		if !pull.Leased || pull.Run.Role != role {
			t.Fatalf("pull = %+v, want %s", pull, role)
		}
		var named map[string]domain.NamedResourceUsage
		if role == domain.RunWorker {
			named = map[string]domain.NamedResourceUsage{"compile": {WaitSeconds: 3.25, HeldSeconds: 8.5}}
			clock.at = clock.at.Add(time.Minute)
			probe(8)
			unwrap(svc.Heartbeat(ctx, node, HeartbeatRequest{NodeID: node.ID, Capacity: &domain.NodeCapacity{
				More: 2, Verifiers: 1, NamedResources: map[string]domain.NamedResourceStatus{
					"compile": {Total: 2, Held: 2, Waiting: []domain.ID{pull.Run.ID}},
				},
			}}))(t)
			item := unwrap(svc.DossierView(ctx, *pull.Run.DossierID))(t)
			got := item.NamedResources[node.ID]["compile"]
			if got.Held != 2 || got.Total != 2 || !slices.Equal(got.Waiting, []domain.ID{pull.Run.ID}) {
				t.Fatalf("show named resources = %+v", item.NamedResources)
			}
			now := unwrap(svc.Now(ctx, owner.ID))(t)
			if now.Shortages == nil || !reflect.DeepEqual(now.Shortages.NamedResources, item.NamedResources) {
				t.Fatalf("status shortages = %+v, want named resources %+v", now.Shortages, item.NamedResources)
			}
			i := slices.IndexFunc(now.Status, func(line domain.StatusLine) bool { return line.Group == domain.StatusQuota && line.Ref == "pool" })
			if i < 0 || now.Status[i].PoolRunway == nil {
				t.Fatal("status has no pool runway")
			}
			runway := now.Status[i].PoolRunway
			if runway.Running != 1 || runway.Writers.Value == nil || *runway.Writers.Value != 1 ||
				runway.Writers.Basis == nil || *runway.Writers.Basis != domain.BasisEstimated {
				t.Fatalf("pool runway = %+v, want 1 writer against 1 running", runway)
			}
		}
		clock.at = clock.at.Add(time.Second)
		unwrap(svc.RecordReceipt(ctx, node, RunReceipt{
			RunID: pull.Run.ID, LeaseEpoch: pull.Run.LeaseEpoch, Outcome: domain.RunFailed, ProcessUsage: usage, NamedResourceUsage: named,
		}))(t)
		return pull.Run.ID
	}
	checkItem := unwrap(svc.CreateDossier(ctx, owner, domain.DossierDraft{
		KRID: kr.ID, Owner: owner.ID, TaskType: "maintenance", Intent: domain.IntentDraft{Goal: "Check the change",
			Acceptance: []domain.Check{{ID: "smoke", Kind: domain.CheckProbe, Required: true, Spec: "go test"}}},
	}))(t)
	checkItem = DeliverForTest(t, db, svc, checkItem, clock.at)
	beat(0)
	check(t, svc.Sweep(ctx))
	status(domain.WaitCheckPlace, checkItem)
	clock.at = clock.at.Add(time.Minute)
	beat(1)
	checkRun := finish(domain.RunVerifier, &dispatch.AcceptanceTarget{
		Role: domain.RunVerifier, DossierID: checkItem.ID, IntentRev: checkItem.Intent.Rev, ArtifactSHA256: checkItem.Delivery.ArtifactSHA256,
	}, nil)
	status("", checkItem)
	checkView := unwrap(svc.DossierView(ctx, checkItem.ID))(t)
	at := slices.IndexFunc(checkView.Runs, func(r domain.Run) bool { return r.ID == checkRun })
	if at < 0 {
		t.Fatal("finished check missing from dossier view")
	}
	resources := checkView.Runs[at].Resources
	if resources == nil || resources.Wait == nil || resources.Wait.ByCause[domain.WaitCheckPlace] != 1 ||
		resources.Process == nil || resources.Process.CPUSeconds != nil || resources.Process.PeakBytes != nil ||
		resources.Process.CPUUnavailable == "" || resources.Process.PeakUnavailable == "" {
		t.Fatalf("check resources = %+v", resources)
	}

	latest := unwrap(svc.Dossier(ctx, checkItem.ID))(t)
	unwrap(svc.ApplySteer(ctx, owner, steer.Request{
		DossierID: latest.ID, BaseRev: &latest.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerCancel,
	}))(t)
	probe(0)
	quotaItem := unwrap(svc.CreateDossier(ctx, owner, domain.DossierDraft{
		KRID: kr.ID, Owner: owner.ID, TaskType: "fix", Intent: domain.IntentDraft{Goal: "Fix the change"},
	}))(t)
	check(t, svc.Sweep(ctx))
	status(domain.WaitPoolQuota, quotaItem)
	waitStart := clock.at
	clock.at = clock.at.Add(time.Minute)
	live := unwrap(svc.EfficiencyView(ctx, domain.TimeRange{From: waitStart, To: clock.at}))(t).TokenReport.Resources
	equal(t, "quota minutes before a run exists", live.WaitMinutes[domain.WaitPoolQuota], 1.0)
	clock.at = clock.at.Add(time.Minute)
	probe(9)
	beat(1)
	check(t, svc.Sweep(ctx))
	workerRun := finish(domain.RunWorker, nil, &domain.ProcessUsage{CPUSeconds: new(2.5), PeakBytes: new(uint64(64 << 20))})
	item := unwrap(svc.DossierView(ctx, quotaItem.ID))(t)
	i := slices.IndexFunc(item.Runs, func(run domain.Run) bool { return run.ID == workerRun })
	if i < 0 || item.Runs[i].Resources == nil || item.Runs[i].Resources.Named["compile"] != (domain.NamedResourceUsage{WaitSeconds: 3.25, HeldSeconds: 8.5}) {
		t.Fatalf("finished worker missing named resource usage: %+v", item.Runs)
	}
	if len(item.NamedResources) != 0 {
		t.Fatalf("finished item still shows live named resources: %+v", item.NamedResources)
	}
	beat(1)
	status("", quotaItem)

	// Let the minute-aligned report include the last receipt.
	clock.at = clock.at.Add(time.Minute)
	report := unwrap(svc.EfficiencyView(ctx, domain.TimeRange{From: start.Add(-23 * time.Hour), To: clock.at}))(t).TokenReport
	if report == nil || report.Resources == nil || report.Resources.WaitMinutes[domain.WaitPoolQuota] != 2 ||
		report.Resources.WaitMinutes[domain.WaitCheckPlace] != 1 {
		t.Fatalf("resource report = %+v", report)
	}
	worker := slices.IndexFunc(report.Resources.Groups, func(g domain.ResourceGroup) bool {
		return g.Role == domain.RunWorker && g.TaskType == "fix"
	})
	if worker < 0 || report.Resources.Groups[worker].CPUSeconds.Median == nil ||
		*report.Resources.Groups[worker].CPUSeconds.Median != 2.5 || report.Resources.Groups[worker].PeakBytes.High == nil ||
		*report.Resources.Groups[worker].PeakBytes.High != 64<<20 {
		t.Fatalf("resource groups = %+v", report.Resources.Groups)
	}
	end := waitStart.Add(90 * time.Second)
	clipped := unwrap(svc.EfficiencyView(ctx, domain.TimeRange{From: end.Add(-24 * time.Hour), To: end}))(t).TokenReport.Resources
	equal(t, "clipped quota minutes in 24 hours", clipped.WaitMinutes[domain.WaitPoolQuota], 1.5)
	equal(t, "check minutes in the same 24 hours", clipped.WaitMinutes[domain.WaitCheckPlace], 1.0)
}

func TestQueuedRunWaitCauses(t *testing.T) {
	start := time.Date(2030, 2, 1, 0, 0, 0, 0, time.UTC)
	svc, db, kr, node, actor := newSteerReachFixture(t, start)
	s := svc.(*service)
	clock := s.clock.(*manualClock)
	ctx := t.Context()
	var leases []domain.LeaseHeartbeat
	beat := func(capacity domain.NodeCapacity) {
		t.Helper()
		unwrap(svc.Heartbeat(ctx, actor, HeartbeatRequest{NodeID: node.ID, Capacity: &capacity, Leases: leases}))(t)
	}
	deliver := func(goal string, checks ...domain.Check) domain.Dossier {
		t.Helper()
		d := unwrap(svc.CreateDossier(ctx, owner, domain.DossierDraft{KRID: kr.ID, Owner: owner.ID,
			Intent: domain.IntentDraft{Goal: goal, Acceptance: checks}}))(t)
		return DeliverForTest(t, db, svc, d, clock.at)
	}
	pull := func(d domain.Dossier, role domain.RunRole) {
		t.Helper()
		got := unwrap(svc.PullLease(ctx, actor, acceptancePull(node.ID, d, role)))(t)
		equal(t, "lease "+string(role), got.Leased, true)
		leases = append(leases, domain.LeaseHeartbeat{RunID: got.Run.ID, LeaseEpoch: got.Run.LeaseEpoch})
	}
	beat(domain.NodeCapacity{More: 1, Verifiers: 1})
	probe := domain.Check{ID: "smoke", Kind: domain.CheckProbe, Required: true, Spec: "go test"}
	checking := deliver("Check the first change", probe)
	waiting := deliver("Check the second change", probe)
	reviewing := deliver("Review the third change")
	pull(checking, domain.RunVerifier)
	pull(reviewing, domain.RunReviewer)
	check(t, s.update(ctx, l0, func(c command) error {
		_, err := s.cfg.Dispatch.Enqueue(ctx, c.tx, dispatch.EnqueueRequest{
			DossierID: reviewing.ID, Role: domain.RunAuditor, Now: c.at,
		})
		return err
	}))
	clock.at = start.Add(time.Minute)
	beat(domain.NodeCapacity{Active: 1, Verifying: 1})
	check(t, svc.Sweep(ctx))
	clock.at = start.Add(2 * time.Minute)
	check(t, svc.Sweep(ctx))
	report := unwrap(svc.EfficiencyView(ctx, domain.TimeRange{From: start, To: clock.at}))(t).TokenReport.Resources
	for cause, minutes := range map[string]float64{domain.WaitEarlierRun: 3, domain.WaitCheckPlace: 1} {
		if got := report.WaitMinutes[cause]; got != minutes {
			t.Errorf("%s minutes = %g, want %g", cause, got, minutes)
		}
	}
	for _, want := range []struct {
		item  domain.ID
		role  domain.RunRole
		cause string
	}{
		{checking.ID, domain.RunReviewer, domain.WaitEarlierRun},
		{reviewing.ID, domain.RunAuditor, domain.WaitEarlierRun},
		{waiting.ID, domain.RunVerifier, domain.WaitCheckPlace},
	} {
		runs := runsFor(t, db, want.item)
		i := slices.IndexFunc(runs, func(r domain.Run) bool { return r.Role == want.role && r.LeaseEpoch == 0 && r.EndedAt == nil })
		if i < 0 {
			t.Errorf("no queued %s for %s", want.role, want.item)
			continue
		}
		r := runs[i]
		if r.Resources == nil || r.Resources.Cause != want.cause {
			t.Errorf("%s resources = %+v, want %q", want.role, r.Resources, want.cause)
			continue
		}
		if r.Resources.Wait == nil || r.Resources.Wait.ByCause[domain.WaitUnobserved] != 1 {
			t.Errorf("%s resources = %+v, want one unobserved minute before the first sweep", want.role, r.Resources)
		}
	}
	later := deliver("Check the fourth change", probe)
	beat(domain.NodeCapacity{Active: 1, Verifying: 1, Verifiers: 1})
	check(t, svc.Sweep(ctx))
	clock.at = clock.at.Add(time.Minute)
	report = unwrap(svc.EfficiencyView(ctx, domain.TimeRange{From: start.Add(2 * time.Minute), To: clock.at}))(t).TokenReport.Resources
	equal(t, "queue turn minutes", report.WaitMinutes[domain.WaitQueueTurn], 1.0)
	equal(t, "reasonless minutes", report.WaitMinutes[domain.WaitUnobserved], 1.0)
	for _, item := range []domain.Dossier{waiting, later} {
		runs := runsFor(t, db, item.ID)
		i := slices.IndexFunc(runs, func(r domain.Run) bool { return r.Role == domain.RunVerifier && r.LeaseEpoch == 0 && r.EndedAt == nil })
		if i < 0 {
			t.Fatalf("no queued verifier for %s", item.Intent.Goal)
		}
		cause := domain.WaitUnobserved
		if item.ID == later.ID {
			cause = domain.WaitQueueTurn
		}
		if resources := runs[i].Resources; resources == nil || resources.Cause != cause {
			t.Errorf("verifier for %s resources = %+v, want %q", item.Intent.Goal, resources, cause)
		}
	}
}

func TestPoolRunwaySharesUseWithOtherRoles(t *testing.T) {
	start := time.Date(2030, 2, 1, 0, 0, 0, 0, time.UTC)
	now := start.Add(2 * time.Hour)
	pool := func(percent float64) domain.PoolSnapshot {
		var p domain.PoolSnapshot
		p.ActualRemainingPercent, p.LastProbeAt = &percent, &now
		p.Window, p.ResetsAt = "5h", new(now.Add(2*time.Hour))
		return p
	}
	before, _ := quotaReading(pool(80))
	raw, err := json.Marshal(before)
	check(t, err)
	probes := []domain.AuditRow{{At: start, Detail: domain.EventDetail{
		Changes: []domain.FieldChange{{Field: quotaReadingField, After: raw}}}}}
	writer := domain.Run{Role: domain.RunWorker, LeasedAt: &start}
	review := domain.Run{Role: domain.RunReviewer, LeasedAt: &start}

	alone := estimatePoolRunway(pool(61), probes, []domain.Run{writer}, now)
	if alone.Value == nil || *alone.Value != 3 {
		t.Fatalf("writer alone = %+v, want 3", alone)
	}
	// Half of the run time, and so half of the use, belongs to the review.
	shared := estimatePoolRunway(pool(61), probes, []domain.Run{writer, review}, now)
	if shared.Value == nil || *shared.Value != 6 {
		t.Fatalf("writer beside a review = %+v, want 6", shared)
	}
	if none := estimatePoolRunway(pool(61), probes, []domain.Run{review}, now); none.Value != nil || none.Unavailable == "" {
		t.Fatalf("without a writer = %+v, want unavailable", none)
	}
}

func TestHeartbeatReturnsLedgerMemory(t *testing.T) {
	at := time.Date(2030, 2, 1, 0, 0, 0, 0, time.UTC)
	svc, db, _, node, actor := newSteerReachFixture(t, at)
	ctx := t.Context()
	repos := []domain.ID{"repo-a", "repo-b", "repo-c"}
	check(t, db.Update(ctx, func(tx store.Tx) error {
		for _, id := range repos {
			repo := domain.Repository{ID: id, Root: t.TempDir(), Rev: 1, RegisteredAt: at}
			if err := tx.InsertRepository(ctx, repo, domain.AuditRow{EventID: "event-" + id, Kind: domain.EventRepoRegistered,
				EntityKind: domain.EntityRepository, EntityID: id, Actor: l0, At: at}); err != nil {
				return err
			}
		}
		insert := func(repo domain.ID, peak *uint64, unavailable string, i int) error {
			id := domain.ID(fmt.Sprintf("run-%02d", i))
			ended := at.Add(time.Duration(i) * time.Second)
			run := domain.Run{ID: id, NodeID: node.ID, MemoryRepo: repo, Role: domain.RunVerifier,
				Runtime: "test", QueuedAt: at, LeaseEpoch: 1, EndedAt: &ended, Outcome: new(domain.RunSucceeded),
				Resources: &domain.RunResources{Process: &domain.ProcessUsage{PeakBytes: peak, PeakUnavailable: unavailable}}}
			return tx.InsertRun(ctx, run, domain.AuditRow{EventID: "event-" + id, Kind: domain.EventRunLeased,
				EntityKind: domain.EntityRun, EntityID: id, Actor: l0, At: at})
		}
		for i := range 17 {
			peak := uint64(i)
			if i == 0 {
				peak = 99 // the oldest measured run is outside the window
			}
			if err := insert("repo-a", &peak, "", i); err != nil {
				return err
			}
		}
		if err := insert("repo-a", nil, "missing", 17); err != nil {
			return err
		}
		if err := insert("repo-a", new(uint64(999)), "incomplete", 18); err != nil {
			return err
		}
		return insert("repo-b", new(uint64(100)), "", 19)
	}))
	unwrap(svc.SyncNodeDeclaration(ctx, actor, SyncNodeDeclarationRequest{NodeID: node.ID, Runtimes: node.Runtimes, Repos: repos}))(t)
	pull := unwrap(svc.PullLease(ctx, actor, PullLeaseRequest{NodeID: node.ID, WantMemory: true}))(t)
	equal(t, "memory request grants no lease", pull.Leased, false)
	result := unwrap(svc.Heartbeat(ctx, actor, HeartbeatRequest{NodeID: node.ID, WantMemory: true}))(t)
	if !reflect.DeepEqual(pull.Memory, result.Memory) {
		t.Fatalf("lease pull estimates %v differ from heartbeat estimates %v", pull.Memory, result.Memory)
	}
	equal(t, "repo upper quartile", result.Memory["repo-a"][domain.RunVerifier], uint64(12))
	equal(t, "repo with one peak", result.Memory["repo-b"][domain.RunVerifier], uint64(100))
	equal(t, "machine upper quartile", result.Memory[""][domain.RunVerifier], uint64(13))
	equal(t, "repo without peaks", len(result.Memory["repo-c"]), 0)
	equal(t, "role without peaks", len(result.Memory["repo-a"]), 1)
}

func TestPoolShortageBeforeARunIsQueued(t *testing.T) {
	start := time.Date(2030, 2, 1, 0, 0, 0, 0, time.UTC)
	svc, db, kr, node, actor := newSteerReachFixture(t, start)
	s := svc.(*service)
	ctx := t.Context()
	check(t, s.update(ctx, l0, func(c command) error { return c.markPoolUnavailable("pool", domain.PoolUnavailableAwaitingProbe, "") }))
	d := unwrap(svc.CreateDossier(ctx, owner, domain.DossierDraft{KRID: kr.ID, Owner: owner.ID,
		Intent: domain.IntentDraft{Goal: "Wait for a pool"}}))(t)
	check(t, svc.Sweep(ctx))
	equal(t, "runs without a pool", len(runsFor(t, db, d.ID)), 0)
	now := unwrap(svc.Now(ctx, owner.ID))(t)
	brief := unwrap(svc.L3Brief(ctx, owner, owner.ID))(t)
	for _, shortage := range []*domain.CapacityShortages{now.Shortages, brief.Shortages} {
		if shortage == nil || len(shortage.Waiting) != 1 || shortage.Waiting[0].Cause != domain.WaitPool ||
			shortage.Waiting[0].Longest != domain.ID(d.Handle.Handle) {
			t.Errorf("shortage = %+v, want one pool wait for %s", shortage, d.Handle.Handle)
		}
	}
	s.clock.(*manualClock).at = start.Add(time.Minute)
	unwrap(svc.ReportProbe(ctx, actor, ReportProbeRequest{NodeID: node.ID, PoolID: "pool", Runtime: "test", OK: true, Models: []string{"strong"}}))(t)
	check(t, svc.Sweep(ctx))
	runs := runsFor(t, db, d.ID)
	if len(runs) != 1 || runs[0].Resources == nil || runs[0].Resources.Wait == nil || runs[0].Resources.Wait.ByCause[domain.WaitPool] != 1 {
		t.Fatalf("runs after the pool returned = %+v, want one with a pool minute", runs)
	}
}
