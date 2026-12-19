package coord

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestHotShardBucketCount(t *testing.T) {
	start := epoch
	tests := []struct {
		name             string
		current, active  int
		want             int
		under, wantWrite bool
	}{
		{name: "three buckets", current: 1, active: 31, want: 3, wantWrite: true},
		{name: "hot size unchanged", current: 2, active: 16, want: 2},
		{name: "hot shrinks with the formula", current: 3, active: 20, want: 2, wantWrite: true},
		{name: "fifteen keeps an existing split", current: 3, active: 15, want: 3},
		{name: "hot again clears the hold", current: 2, active: 16, want: 2, under: true, wantWrite: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			h := newHarness(t)
			dossiers := make([]domain.Dossier, test.active)
			for i := range dossiers {
				dossiers[i] = testDossier(fmt.Sprintf("d-%02d", i), "kr")
			}
			h.save(dossiers...)
			lock := domain.ShardLock{ShardKey: "KR:kr", Buckets: test.current, UpdatedAt: start}
			if test.under {
				lock.UnderMergeSince = &start
			}
			h.do(func(tx *ledgerTx) error {
				return tx.UpsertShardLock(t.Context(), 0, lock, domain.AuditRow{
					EventID: "seed-lock", Kind: domain.EventShardLocked, EntityKind: domain.EntityShardLock,
					EntityID: "KR:kr", Actor: domain.Principal{ID: domain.L0ActorID, Kind: domain.PrincipalKernel}, At: start,
				})
			})
			h.note(dossiers[0].ID, domain.WakeCoordination, "", start.Add(time.Hour))
			got, found := h.lock("KR:kr")
			if !found || got.Buckets != test.want || got.UnderMergeSince != nil ||
				got.UpdatedAt.After(start) != test.wantWrite {
				t.Fatalf("shard lock = %+v, found = %t", got, found)
			}
		})
	}
}

func TestHotShardBucketAssignment(t *testing.T) {
	h := newHarness(t)
	dossiers := make([]domain.Dossier, 3*HotShardActiveLimit+1)
	for i := range dossiers {
		dossiers[i] = testDossier(fmt.Sprintf("d-%02d", i), "kr")
	}
	h.save(dossiers...)
	seen := map[int]bool{}
	for _, dossier := range dossiers[:32] {
		first := h.note(dossier.ID, domain.WakeCoordination, "", epoch)
		again := h.note(dossier.ID, domain.WakeCoordination, "", epoch)
		suffix, found := strings.CutPrefix(first.ShardKey, "KR:kr#")
		bucket, err := strconv.Atoi(suffix)
		if !found || err != nil || bucket < 0 || bucket > 3 || again.ShardKey != first.ShardKey {
			t.Fatalf("unstable or invalid shard keys for %s: %q, %q", dossier.ID, first.ShardKey, again.ShardKey)
		}
		seen[bucket] = true
	}
	if len(seen) < 2 {
		t.Fatalf("buckets used = %d, want at least 2", len(seen))
	}
}
