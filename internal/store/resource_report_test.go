package store

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestResourceReportKeepsTotalsBeyondTheGroupLimit(t *testing.T) {
	onBothStores(t, func(t *testing.T, open func() *ledgerDB) {
		db := open()
		ctx := t.Context()
		ended := testTime.Add(time.Hour)
		for i := range 45 {
			id := domain.ID(fmt.Sprintf("work-%02d", i))
			d := makeDossier(id)
			d.TaskType = string(id)
			insertDossiers(t, db, d)
			must(t, db.Update(ctx, func(tx Tx) error {
				for j, cpu := range []float64{1, 5, 11} {
					runID := domain.ID(fmt.Sprintf("%s-run-%d", id, j))
					run := domain.Run{
						ID: runID, DossierID: &d.ID, Role: domain.RunWorker, Runtime: "fake", IntentRev: 1,
						QueuedAt: testTime, LeasedAt: new(testTime.Add(time.Minute)), EndedAt: &ended, LeaseEpoch: 1, Outcome: new(domain.RunSucceeded),
						Resources: &domain.RunResources{Process: &domain.ProcessUsage{CPUSeconds: &cpu}},
					}
					ev := event(runID, domain.EventRunLeased, domain.EntityRun, runID)
					ev.At = *run.LeasedAt
					run.Resources.AddWait(domain.WaitMemory, testTime, ev.At, &ev.Detail)
					if err := tx.InsertRun(ctx, run, ev); err != nil {
						return err
					}
				}
				return nil
			}))
		}

		view := readValue(t, db, func(r Reader) (*domain.ResourceReport, error) {
			return r.ResourceReport(ctx, domain.TimeRange{From: testTime, To: ended.Add(time.Minute)})
		})
		equal(t, len(view.Groups), 40)
		equal(t, view.Omitted, 5)
		equal(t, view.WaitMinutes[domain.WaitMemory], 135.0)
		first := view.Groups[0]
		equal(t, first.WaitMinutes[domain.WaitMemory], 3.0)
		equal(t, *first.CPUSeconds.Median, 5.0)
		equal(t, *first.CPUSeconds.High, 11.0)
		if first.PeakBytes.Median != nil || first.PeakBytes.Unavailable == "" {
			t.Fatalf("peak memory reading = %+v", first.PeakBytes)
		}
	})
}

func TestMemoryPeaksUseNodeRoleAndRepository(t *testing.T) {
	onBothStores(t, func(t *testing.T, open func() *ledgerDB) {
		db := open()
		ctx := t.Context()
		must(t, db.Update(ctx, func(tx Tx) error {
			for i, run := range []domain.Run{
				{NodeID: "node", MemoryRepo: "repo-a", Role: domain.RunVerifier},
				{NodeID: "node", MemoryRepo: "repo-b", Role: domain.RunVerifier},
				{NodeID: "node", MemoryRepo: "repo-a", Role: domain.RunWorker},
				{NodeID: "other", MemoryRepo: "repo-a", Role: domain.RunVerifier},
			} {
				run.ID = domain.ID(fmt.Sprintf("run-%d", i))
				run.Runtime, run.QueuedAt, run.LeaseEpoch = "fake", testTime, 1
				run.EndedAt, run.Outcome = new(testTime.Add(time.Duration(i)*time.Minute)), new(domain.RunSucceeded)
				run.Resources = &domain.RunResources{Process: &domain.ProcessUsage{PeakBytes: new(uint64(i + 1))}}
				if err := tx.InsertRun(ctx, run, event(run.ID, domain.EventRunLeased, domain.EntityRun, run.ID)); err != nil {
					return err
				}
			}
			return nil
		}))
		for repo, want := range map[domain.ID][]uint64{"": {2, 1}, "repo-a": {1}, "repo-b": {2}, "repo-c": {}} {
			got := readValue(t, db, func(r Reader) ([]uint64, error) {
				return r.MemoryPeaks(ctx, "node", repo, domain.RunVerifier)
			})
			if !slices.Equal(got, want) {
				t.Errorf("memory peaks for %q = %v, want %v", repo, got, want)
			}
		}
	})
}
