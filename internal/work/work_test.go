package work

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/observer"
	"github.com/teuet/teuet/internal/store"
)

const (
	mainRef = "refs/heads/main"
	sideRef = "refs/heads/side"
)

func ptr[T any](value T) *T { return &value }

func commitWithOID(oid string, refs ...string) observer.Commit {
	content := []byte("commit\x001\x00" + oid + "\n")
	hash := fmt.Sprintf("%x", sha256.Sum256(content))
	return observer.Commit{
		OID: oid, CandidateRefs: refs,
		Artifact: domain.Artifact{
			SHA256: domain.Hash(hash), Type: domain.ArtifactCommit, SchemaVer: 1, CASRef: "cas:sha256:" + hash,
			Size: int64(len(content)), RetentionClass: "evidence", SecretScan: domain.ScanClean,
		},
	}
}

func (f *fixture) register() domain.Repository {
	f.t.Helper()
	var repo domain.Repository
	f.write(func(tx sqliteTx) error {
		var err error
		repo, err = f.processor.RegisterWithOptions(f.t.Context(), tx, testHuman, RegisterRequest{Root: f.t.TempDir()}, f.clock.Now())
		return err
	})
	return repo
}

func (f *fixture) repository(id domain.ID) domain.Repository {
	f.t.Helper()
	var repo domain.Repository
	f.write(func(tx sqliteTx) error {
		var err error
		repo, err = tx.Repository(f.t.Context(), id)
		return err
	})
	return repo
}

func (f *fixture) dossier(repoID domain.ID) domain.Dossier {
	f.t.Helper()
	var d domain.Dossier
	f.write(func(tx sqliteTx) error {
		var err error
		d, err = f.lifecycle.createDossier(f.t.Context(), tx, testHuman, domain.DossierDraft{
			KRID: "kr", Owner: testHuman.ID, Intent: domain.IntentDraft{Goal: "Example goal"},
			RepoTargets: []domain.RepoTarget{{RepoID: repoID}},
		}, domain.UTC(f.clock.Now()))
		return err
	})
	return d
}

func (f *fixture) bind(repo domain.Repository, d domain.Dossier, ref, anchor string) domain.Repository {
	f.t.Helper()
	f.write(func(tx sqliteTx) error {
		var err error
		repo, err = f.processor.Bind(f.t.Context(), tx, testHuman, BindRequest{
			RepoID: repo.ID, RepoRev: repo.Rev, Ref: ref, BaseOID: anchor, DossierID: d.ID, BaseRev: d.Rev,
		}, f.clock.Now())
		return err
	})
	return repo
}

func (f *fixture) ingest(repo domain.Repository, at time.Time, tips []domain.GitTip, commits ...observer.Commit) {
	f.t.Helper()
	f.write(func(tx sqliteTx) error {
		return f.processor.Ingest(f.t.Context(), tx, f.lifecycle, observer.Scan{
			RepoID: repo.ID, BaseRev: repo.Rev, Tips: tips, Commits: commits,
		}, at)
	})
}

func TestRegisterAndBind(t *testing.T) {
	f := newFixture(t)
	initial := f.register()
	d := f.dossier(initial.ID)
	f.write(func(tx sqliteTx) error {
		again, err := f.processor.RegisterWithOptions(t.Context(), tx, testHuman, RegisterRequest{Root: initial.Root}, f.clock.Now().Add(time.Hour))
		if !reflect.DeepEqual(initial, again) {
			t.Errorf("re-register = %+v, want %+v", again, initial)
		}
		return err
	})
	if initial.Rev != 1 || initial.LastScanAt != nil || initial.RegisteredAt != domain.UTC(f.clock.Now()) {
		t.Fatalf("initial repository = %+v", initial)
	}

	for _, tc := range []struct {
		name       string
		actor      domain.Principal
		repoRev    domain.Revision
		dossierRev domain.Revision
		ref        string
		anchor     string
		want       error
	}{
		{"agent", domain.Principal{ID: "worker", Kind: domain.PrincipalRun}, 1, 1, mainRef, "", nil},
		{"stale repository", testHuman, 2, 1, mainRef, "", store.ErrConflict},
		{"stale dossier", testHuman, 1, 2, mainRef, "", store.ErrConflict},
		{"remote ref", testHuman, 1, 1, "refs/remotes/origin/main", "", nil},
		{"bad anchor", testHuman, 1, 1, mainRef, "invalid", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := f.update(func(tx sqliteTx) error {
				_, err := f.processor.Bind(t.Context(), tx, tc.actor, BindRequest{
					RepoID: initial.ID, RepoRev: tc.repoRev, DossierID: d.ID, BaseRev: tc.dossierRev,
					Ref: tc.ref, BaseOID: tc.anchor,
				}, f.clock.Now())
				return err
			})
			if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Fatalf("binding error = %v, want %v", err, tc.want)
			}
		})
	}

	bound := f.bind(initial, d, mainRef, "")
	if bound.Rev != 2 || len(bound.Bindings) != 1 || bound.Bindings[0].IntentRev != d.Intent.Rev ||
		bound.Bindings[0].BaseOID != "" || bound.Bindings[0].DossierID != d.ID {
		t.Fatalf("first binding = %+v", bound)
	}
	if again := f.bind(bound, d, mainRef, ""); !reflect.DeepEqual(bound, again) {
		t.Fatalf("repeated binding changed repository: %+v", again)
	}
	anchor := strings.Repeat("a", 40)
	reset := f.bind(bound, d, mainRef, anchor)
	if len(reset.Bindings) != 1 || reset.Bindings[0].BaseOID != anchor || reset.Rev != 3 {
		t.Fatalf("reset binding = %+v", reset)
	}
	f.assertCounts(map[string]int{"repositories": 1, "audit_events": 4, "outbox": 4})
}

func TestIntakeBindingEligibility(t *testing.T) {
	for _, tc := range []struct {
		name       string
		refs       []string
		sameTarget bool
		stale      bool
		terminal   bool
		anchor     bool
		wantLink   bool
	}{
		{name: "one eligible binding", refs: []string{mainRef}, wantLink: true},
		{name: "two refs for the same dossier", refs: []string{mainRef, sideRef}, sameTarget: true, wantLink: true},
		{name: "ambiguous distinct dossiers", refs: []string{mainRef, sideRef}},
		{name: "moved intent", refs: []string{mainRef}, stale: true},
		{name: "terminal dossier", refs: []string{mainRef}, terminal: true},
		{name: "one eligible among two candidates", refs: []string{mainRef, sideRef}, stale: true, wantLink: true},
		{name: "commit is the anchor", refs: []string{mainRef}, anchor: true},
		{name: "rewritten ref with no ancestry candidate"},
		{name: "unregistered ref confers no authority", refs: []string{"refs/heads/scope=cancel"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			repo := f.register()
			first, second := f.dossier(repo.ID), f.dossier(repo.ID)
			if tc.sameTarget {
				second = first
			}
			oid := strings.Repeat("a", 40)
			anchor := strings.Repeat("b", 40)
			if tc.anchor {
				anchor = oid
			}
			repo = f.bind(repo, first, mainRef, anchor)
			repo = f.bind(repo, second, sideRef, "")
			if tc.stale {
				f.exec("UPDATE dossiers SET intent_rev = 2 WHERE id = ?", first.ID)
			}
			if tc.terminal {
				f.exec("UPDATE dossiers SET state = 'cancelled' WHERE id = ?", first.ID)
			}
			commit := commitWithOID(oid, tc.refs...)
			now := f.clock.Now().Add(time.Minute)
			tips := []domain.GitTip{{Ref: sideRef, OID: oid}, {Ref: mainRef, OID: oid}}
			f.ingest(repo, now, tips, commit)
			checkpoint := f.repository(repo.ID)
			if checkpoint.Rev != repo.Rev+1 || checkpoint.LastScanAt == nil ||
				*checkpoint.LastScanAt != domain.UTC(now) || len(checkpoint.RefTips) != 2 || checkpoint.RefTips[0].Ref != mainRef {
				t.Fatalf("checkpoint = %+v", checkpoint)
			}
			if tc.wantLink {
				target := first
				if tc.stale {
					target = second
				}
				f.assertCounts(map[string]int{"artifacts": 1, "observations": 1, "artifact_links": 1})
				if got := f.count(`SELECT count(*) FROM artifact_links l JOIN observations o ON l.observation_id = o.id
					JOIN dossiers d ON d.id = l.dossier_id WHERE o.auto_linked_dossier_id = ? AND l.intent_rev = 1
					AND l.run_id IS NULL AND d.state = 'delivered' AND d.rev = 3 AND d.delivery_sha256 = ?`, target.ID, commit.Artifact.SHA256); got != 1 {
					t.Fatal("auto-link did not deliver on the bound intent")
				}
			} else {
				f.assertCounts(map[string]int{"artifacts": 1, "observations": 1, "artifact_links": 0, "unclaimed_work": 0})
				if got := f.count("SELECT count(*) FROM dossiers WHERE rev = 1"); got != 2 {
					t.Fatal("unlinked observation changed a dossier revision")
				}
			}
			if got := f.count("SELECT count(*) FROM audit_events WHERE actor_id = 'l0' AND actor_kind = 'kernel'"); got == 0 {
				t.Fatal("scan did not record the internal actor")
			}
		})
	}
}

// TestObservedRef: a fleet branch counts as the ref only when the observer says nothing else reaches the commit.
func TestObservedRef(t *testing.T) {
	const fleetRef = "refs/heads/fleet/d-1/r-1"
	for _, tc := range []struct {
		name string
		ref  string
		tip  string
		want string
	}{
		{"observer established fleet-only reachability", fleetRef, fleetRef, fleetRef},
		{"fleet tip and binding candidate alone", "", fleetRef, ""},
		{"ordinary tip", "", sideRef, sideRef},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			repo := f.register()
			oid := strings.Repeat("a", 40)
			commit := commitWithOID(oid, fleetRef)
			commit.Ref = tc.ref
			f.ingest(repo, f.clock.Now().Add(time.Minute), []domain.GitTip{{Ref: tc.tip, OID: oid}}, commit)
			f.assertCounts(map[string]int{"artifacts": 1, "observations": 1, "artifact_links": 0})
			if got := f.count("SELECT count(*) FROM observations WHERE coalesce(ref, '') = ?", tc.want); got != 1 {
				t.Fatalf("observed ref is not %q", tc.want)
			}
		})
	}
}

func TestRepeatScan(t *testing.T) {
	f := newFixture(t)
	repo := f.register()
	seen := f.clock.Now().Add(time.Minute)
	commit := commitWithOID(strings.Repeat("a", 64))
	tips := []domain.GitTip{{Ref: "HEAD", OID: commit.OID}}
	f.ingest(repo, seen, tips, commit, commit)
	repo = f.repository(repo.ID)

	audit := f.count("SELECT count(*) FROM audit_events")
	f.ingest(repo, seen, tips, commit)
	f.assertCounts(map[string]int{"audit_events": audit, "outbox": audit})
	staleScan := observer.Scan{RepoID: repo.ID, BaseRev: repo.Rev - 1, Tips: tips, Commits: []observer.Commit{commit}}
	if err := f.update(func(tx sqliteTx) error {
		return f.processor.Ingest(t.Context(), tx, f.lifecycle, staleScan, seen)
	}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("stale scan error = %v", err)
	}

	f.ingest(repo, seen.Add(time.Hour), tips, commit)
	if after := f.repository(repo.ID); after.Rev != repo.Rev || !after.LastScanAt.Equal(domain.UTC(seen.Add(time.Hour))) {
		t.Fatalf("unchanged later scan checkpoint = %+v, want freshness only", after)
	}
	f.assertCounts(map[string]int{"audit_events": audit, "outbox": audit})
	if got := f.count("SELECT count(*) FROM observations WHERE observed_at = ?", domain.UTC(seen).UnixMicro()); got != 1 {
		t.Fatalf("re-scan changed first sighting")
	}
}

func TestIntakeRollsBackCheckpointAndEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*observer.Commit)
		fault  string
	}{
		{"blocked artifact", func(c *observer.Commit) { c.Artifact.SecretScan = domain.ScanBlocked }, ""},
		{"foreign CAS reference", func(c *observer.Commit) { c.Artifact.CASRef = "https://example.invalid/data" }, ""},
		{"invalid payload hash", func(c *observer.Commit) { c.Artifact.SHA256 = domain.Hash(strings.Repeat("f", 64)) }, ""},
		{"checkpoint outbox failure", nil, `CREATE TRIGGER fail BEFORE INSERT ON outbox
			WHEN (SELECT kind FROM audit_events WHERE event_id = NEW.event_id) = 'repository.scanned'
			BEGIN SELECT RAISE(ABORT, 'injected checkpoint outbox failure'); END`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			repo := f.register()
			d := f.dossier(repo.ID)
			repo = f.bind(repo, d, mainRef, "")
			first := commitWithOID(strings.Repeat("a", 40), mainRef)
			second := commitWithOID(strings.Repeat("b", 40))
			good := second
			if tc.change != nil {
				tc.change(&second)
			}
			if tc.fault != "" {
				f.exec(tc.fault)
			}
			events := f.count("SELECT count(*) FROM audit_events")
			scan := observer.Scan{RepoID: repo.ID, BaseRev: repo.Rev, Commits: []observer.Commit{second, first},
				Tips: []domain.GitTip{{Ref: mainRef, OID: first.OID}, {Ref: sideRef, OID: second.OID}}}
			now := f.clock.Now().Add(time.Second)
			err := f.update(func(tx sqliteTx) error { return f.processor.Ingest(t.Context(), tx, f.lifecycle, scan, now) })
			if err == nil {
				t.Fatal("scan unexpectedly succeeded")
			}
			if after := f.repository(repo.ID); !reflect.DeepEqual(after, repo) {
				t.Fatalf("failed scan changed repository: %+v", after)
			}
			if f.count("SELECT count(*) FROM dossiers WHERE state = 'open' AND rev = 1") != 1 {
				t.Fatal("failed scan changed lifecycle state")
			}
			f.assertCounts(map[string]int{"artifacts": 0, "observations": 0, "artifact_links": 0,
				"audit_events": events, "outbox": events})
			if tc.fault != "" {
				f.exec("DROP TRIGGER fail")
			}
			f.ingest(repo, now, scan.Tips, good, first)
			f.assertCounts(map[string]int{"artifacts": 2, "observations": 2, "artifact_links": 1})
		})
	}
}

func TestCommitContentSpansRepositories(t *testing.T) {
	f := newFixture(t)
	a, b := f.register(), f.register()
	commit := commitWithOID(strings.Repeat("a", 40))
	f.ingest(a, f.clock.Now(), nil, commit)
	f.ingest(b, f.clock.Now(), nil, commit)
	f.assertCounts(map[string]int{"artifacts": 1, "observations": 2})

	repo := f.repository(b.ID)
	changed := commit
	changed.Artifact.SecretScan = domain.ScanRedacted
	err := f.update(func(tx sqliteTx) error {
		return f.processor.Ingest(t.Context(), tx, f.lifecycle, observer.Scan{
			RepoID: b.ID, BaseRev: repo.Rev, Commits: []observer.Commit{changed},
		}, f.clock.Now().Add(time.Second))
	})
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("immutable metadata collision = %v", err)
	}
	if got := f.repository(b.ID); !reflect.DeepEqual(got, repo) {
		t.Fatalf("metadata collision advanced checkpoint: %+v", got)
	}
}

func TestBrokenAnchorRequiresRebinding(t *testing.T) {
	f := newFixture(t)
	repo := f.register()
	d := f.dossier(repo.ID)
	anchor := strings.Repeat("a", 40)
	repo = f.bind(repo, d, mainRef, anchor)

	// Zero-commit scan with explicit broken ancestry suspends the binding durably.
	earlier := strings.Repeat("9", 40)
	now := f.clock.Now().Add(time.Minute)
	f.write(func(tx sqliteTx) error {
		return f.processor.Ingest(t.Context(), tx, f.lifecycle, observer.Scan{
			RepoID:   repo.ID,
			BaseRev:  repo.Rev,
			Tips:     []domain.GitTip{{Ref: mainRef, OID: earlier}},
			Bindings: []observer.BindingAncestry{{Ref: mainRef, BaseOID: anchor, TipOID: earlier, AnchorIsAncestor: false}},
		}, now)
	})
	repo = f.repository(repo.ID)
	if len(repo.Bindings) != 1 || !repo.Bindings[0].Suspended() ||
		*repo.Bindings[0].SuspendedAt != domain.UTC(now) ||
		repo.Bindings[0].SuspendReason != "binding_anchor_unreachable" {
		t.Fatalf("broken anchor did not record sticky suspension: %+v", repo.Bindings)
	}
	if count := f.count(`SELECT count(*) FROM audit_events
		WHERE kind = 'repository.scanned' AND json_extract(detail_json, '$.reason_code') = 'binding_anchor_unreachable'
		AND json_extract(detail_json, '$.changes[0].before[0].base_oid') = ?
		AND json_extract(detail_json, '$.changes[0].after[0].suspend_reason') = 'binding_anchor_unreachable'`, anchor); count != 1 {
		t.Fatal("broken binding provenance missing from checkpoint audit")
	}

	// Even when ancestry later reports true again, suspension stays sticky until explicit rebind.
	restored := commitWithOID(strings.Repeat("c", 40), mainRef)
	restored.Ref = mainRef
	f.write(func(tx sqliteTx) error {
		return f.processor.Ingest(t.Context(), tx, f.lifecycle, observer.Scan{
			RepoID:   repo.ID,
			BaseRev:  repo.Rev,
			Tips:     []domain.GitTip{{Ref: mainRef, OID: restored.OID}},
			Commits:  []observer.Commit{restored},
			Bindings: []observer.BindingAncestry{{Ref: mainRef, BaseOID: anchor, TipOID: restored.OID, AnchorIsAncestor: true}},
		}, now.Add(time.Minute))
	})
	repo = f.repository(repo.ID)
	if len(repo.Bindings) != 1 || !repo.Bindings[0].Suspended() {
		t.Fatalf("sticky suspension was unexpectedly cleared without rebind: %+v", repo.Bindings)
	}
	f.assertCounts(map[string]int{"artifact_links": 0, "observations": 1})

	// Explicit rebind—even with the same anchor, dossier, and intent—clears suspension.
	repo = f.bind(repo, d, mainRef, anchor)
	if len(repo.Bindings) != 1 || repo.Bindings[0].Suspended() || repo.Bindings[0].SuspendReason != "" {
		t.Fatalf("explicit rebind did not clear suspension: %+v", repo.Bindings)
	}
	fresh := commitWithOID(strings.Repeat("d", 40), mainRef)
	fresh.Ref = mainRef
	f.write(func(tx sqliteTx) error {
		return f.processor.Ingest(t.Context(), tx, f.lifecycle, observer.Scan{
			RepoID:   repo.ID,
			BaseRev:  repo.Rev,
			Tips:     []domain.GitTip{{Ref: mainRef, OID: fresh.OID}},
			Commits:  []observer.Commit{fresh},
			Bindings: []observer.BindingAncestry{{Ref: mainRef, BaseOID: anchor, TipOID: fresh.OID, AnchorIsAncestor: true}},
		}, now.Add(2*time.Minute))
	})
	f.assertCounts(map[string]int{"artifact_links": 1, "observations": 2})
}

func TestRetroRegistrationWindowAndBaselineIntake(t *testing.T) {
	f := newFixture(t)
	now := domain.UTC(f.clock.Now())

	// Default Register sets RetroSince to now - retroWindow (7d).
	defaultRepo := f.register()
	if defaultRepo.RetroSince == nil || !defaultRepo.RetroSince.Equal(now.Add(-retroWindow)) {
		t.Fatalf("default RetroSince = %v, want %v", defaultRepo.RetroSince, now.Add(-retroWindow))
	}

	// RegisterWithOptions supports explicit duration, explicit timestamp, and --all (unbounded).
	dur := 48 * time.Hour
	var durRepo, dateRepo, allRepo domain.Repository
	explicitDate := now.Add(-10 * 24 * time.Hour)
	f.write(func(tx sqliteTx) error {
		var err error
		durRepo, err = f.processor.RegisterWithOptions(t.Context(), tx, testHuman, RegisterRequest{Root: f.t.TempDir(), SinceDuration: &dur}, now)
		if err != nil {
			return err
		}
		dateRepo, err = f.processor.RegisterWithOptions(t.Context(), tx, testHuman, RegisterRequest{Root: f.t.TempDir(), Since: &explicitDate}, now)
		if err != nil {
			return err
		}
		allRepo, err = f.processor.RegisterWithOptions(t.Context(), tx, testHuman, RegisterRequest{Root: f.t.TempDir(), All: true}, now)
		return err
	})
	if durRepo.RetroSince == nil || !durRepo.RetroSince.Equal(now.Add(-dur)) {
		t.Fatalf("duration RetroSince = %v, want %v", durRepo.RetroSince, now.Add(-dur))
	}
	if dateRepo.RetroSince == nil || !dateRepo.RetroSince.Equal(explicitDate) {
		t.Fatalf("date RetroSince = %v, want %v", dateRepo.RetroSince, explicitDate)
	}
	if allRepo.RetroSince != nil {
		t.Fatalf("--all RetroSince = %v, want nil", allRepo.RetroSince)
	}

	// Mutually exclusive or invalid options fail validation.
	neg := -time.Hour
	for _, bad := range []RegisterRequest{
		{Root: f.t.TempDir(), All: true, SinceDuration: &dur},
		{Root: f.t.TempDir(), All: true, Since: &explicitDate},
		{Root: f.t.TempDir(), Since: &explicitDate, SinceDuration: &dur},
		{Root: f.t.TempDir(), SinceDuration: &neg},
		{Root: f.t.TempDir(), Since: new(time.Time)},
	} {
		err := f.update(func(tx sqliteTx) error {
			_, err := f.processor.RegisterWithOptions(t.Context(), tx, testHuman, bad, now)
			return err
		})
		if err == nil {
			t.Fatalf("expected validation error for %+v", bad)
		}
	}

	// Initial scan ingests baseline commits as observations.
	oldCommit := commitWithOID(strings.Repeat("1", 40))
	oldCommit.Ref = mainRef
	oldCommit.Baseline = true
	recentCommit := commitWithOID(strings.Repeat("2", 40))
	recentCommit.Ref = mainRef
	f.ingest(defaultRepo, now, []domain.GitTip{{Ref: mainRef, OID: recentCommit.OID}}, oldCommit, recentCommit)

	f.write(func(tx sqliteTx) error {
		oldObs, err := tx.ObservationByKey(t.Context(), defaultRepo.ID, oldCommit.OID)
		if err != nil {
			return err
		}
		if !oldObs.Baseline || oldObs.AutoLinkedDossierID != nil {
			t.Fatalf("baseline observation = %+v", oldObs)
		}
		recentObs, err := tx.ObservationByKey(t.Context(), defaultRepo.ID, recentCommit.OID)
		if err != nil {
			return err
		}
		if recentObs.Baseline {
			t.Fatalf("recent observation marked baseline: %+v", recentObs)
		}
		return nil
	})
	// Audit event for baseline observation carries retro_baseline reason code.
	if reasonCount := f.count(`SELECT count(*) FROM audit_events WHERE kind = 'observation.recorded' AND detail_json LIKE '%"retro_baseline"%'`); reasonCount != 1 {
		t.Fatalf("retro_baseline audit rows = %d, want 1", reasonCount)
	}

	// Baseline commits are rejected on subsequent scans or unbounded (--all) repositories.
	var updatedDefault domain.Repository
	f.write(func(tx sqliteTx) error {
		var err error
		updatedDefault, err = tx.Repository(t.Context(), defaultRepo.ID)
		return err
	})
	badLater := commitWithOID(strings.Repeat("3", 40))
	badLater.Ref = mainRef
	badLater.Baseline = true
	err := f.update(func(tx sqliteTx) error {
		return f.processor.Ingest(t.Context(), tx, &f.lifecycle, observer.Scan{
			RepoID: updatedDefault.ID, BaseRev: updatedDefault.Rev,
			Tips: []domain.GitTip{{Ref: mainRef, OID: badLater.OID}}, Commits: []observer.Commit{badLater},
		}, now.Add(time.Minute))
	})
	if err == nil {
		t.Fatal("accepted baseline commit on subsequent scan")
	}
	err = f.update(func(tx sqliteTx) error {
		return f.processor.Ingest(t.Context(), tx, &f.lifecycle, observer.Scan{
			RepoID: allRepo.ID, BaseRev: allRepo.Rev,
			Tips: []domain.GitTip{{Ref: mainRef, OID: badLater.OID}}, Commits: []observer.Commit{badLater},
		}, now)
	})
	if err == nil {
		t.Fatal("accepted baseline commit on unbounded (--all) repository")
	}
}
