package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func verifyKnownStoreRoundTrip(t *testing.T, db Store) {
	t.Helper()
	ctx := t.Context()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	must(t, db.Update(ctx, func(tx Tx) error {
		for _, v := range []struct {
			ver  int
			body string
		}{
			{1, `{"next_id":1,"entries":[{"id":"k1","text":"first","source":"person","whose":"alice","date":"2026-12-23"}],"action":"add","entry_id":"k1","summary":"added k1"}`},
			{2, `{"next_id":2,"entries":[{"id":"k1","text":"first","source":"person","whose":"alice","date":"2026-12-23"},{"id":"k2","text":"second","source":"supervisor","whose":"bob-l3","date":"2026-12-23"}],"action":"add","entry_id":"k2","summary":"added k2"}`},
		} {
			j := domain.L3Journal{
				MemberID:  domain.KnownMemberID,
				Version:   v.ver,
				Content:   v.body,
				Ready:     true,
				CreatedAt: now.Add(time.Duration(v.ver) * time.Minute),
				CreatedBy: domain.Principal{ID: "alice", Kind: domain.PrincipalHuman},
			}
			ev := event(domain.ID("ev-k-"+string(rune('0'+v.ver))), domain.EventL3JournalSet, domain.EntityL3Journal, domain.KnownMemberID)
			if err := tx.InsertL3Journal(ctx, j, ev); err != nil {
				return err
			}
		}
		run := domain.Run{
			ID: "run-known-1", Role: domain.RunCoordinator, Runtime: "claude", NodeID: "node-1",
			LeaseEpoch: 1, RouterStateVer: "r1", PolicyPackVer: "p1", KnownVersion: 2,
			IntentRev: 1, StartedAt: now,
		}
		return tx.InsertRun(ctx, run, event("ev-run-k1", domain.EventRunStarted, domain.EntityRun, run.ID))
	}))

	must(t, db.View(ctx, func(r Reader) error {
		versions, err := r.L3Journals(ctx, domain.KnownMemberID)
		if err != nil {
			return err
		}
		if len(versions) != 2 || versions[0].Version != 1 || versions[1].Version != 2 {
			t.Fatalf("L3Journals = %+v, want versions 1 and 2", versions)
		}
		latest, err := r.LatestL3Journal(ctx, domain.KnownMemberID)
		if err != nil {
			return err
		}
		if latest.Version != 2 {
			t.Fatalf("LatestL3Journal = v%d, want v2", latest.Version)
		}
		recent, err := r.RecentL3Journals(ctx, domain.KnownMemberID, 1)
		if err != nil {
			return err
		}
		if len(recent) != 1 || recent[0].Version != 2 {
			t.Fatalf("RecentL3Journals(limit=1) = %+v, want [v2]", recent)
		}
		gotRun, err := r.Run(ctx, "run-known-1")
		if err != nil {
			return err
		}
		if gotRun.KnownVersion != 2 {
			t.Fatalf("Run.KnownVersion = %d, want 2", gotRun.KnownVersion)
		}
		return nil
	}))
}

func TestKnownStoreSQLite(t *testing.T) {
	db, err := OpenSQLite(context.Background(), filepath.Join(t.TempDir(), "known.db"))
	must(t, err)
	t.Cleanup(func() { must(t, db.Close()) })
	verifyKnownStoreRoundTrip(t, db)
}

func TestKnownStorePostgres(t *testing.T) {
	cfg := testPostgresConfig(t)
	db := openTestPostgres(t, cfg)
	verifyKnownStoreRoundTrip(t, db)
}
