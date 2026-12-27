package kernel

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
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
		if role == domain.RunWorker {
			clock.at = clock.at.Add(time.Minute)
			probe(8)
			now := unwrap(svc.Now(ctx, owner.ID))(t)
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
			RunID: pull.Run.ID, LeaseEpoch: pull.Run.LeaseEpoch, Outcome: domain.RunFailed, ProcessUsage: usage,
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
	finish(domain.RunWorker, nil, &domain.ProcessUsage{CPUSeconds: new(2.5), PeakBytes: new(uint64(64 << 20))})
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
