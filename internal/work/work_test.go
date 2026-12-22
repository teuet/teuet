package work

import (
	"crypto/sha256"
	"encoding/json"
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

func (f *fixture) dossier() domain.Dossier {
	f.t.Helper()
	var d domain.Dossier
	f.write(func(tx sqliteTx) error {
		var err error
		d, err = f.lifecycle.CreateObservedDossier(f.t.Context(), tx, testHuman, domain.DossierDraft{
			KRID: "kr", Owner: testHuman.ID, Weight: domain.WeightStandard, Intent: domain.IntentDraft{Goal: "Example goal"},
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

func (f *fixture) unclaimed() []domain.UnclaimedWork {
	f.t.Helper()
	var items []domain.UnclaimedWork
	f.write(func(tx sqliteTx) error {
		var err error
		items, err = tx.Unclaimed(f.t.Context(), nil)
		return err
	})
	return items
}

func (f *fixture) claim(actor domain.Principal, req ClaimRequest, at time.Time) (ClaimResult, error) {
	var result ClaimResult
	err := f.update(func(tx sqliteTx) error {
		var err error
		result, err = f.processor.Claim(f.t.Context(), tx, f.lifecycle, actor, req, at)
		return err
	})
	return result, err
}

func TestRegisterAndBind(t *testing.T) {
	f := newFixture(t)
	initial := f.register()
	d := f.dossier()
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
			first, second := f.dossier(), f.dossier()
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
				f.assertCounts(map[string]int{"artifacts": 1, "observations": 1, "artifact_links": 1, "unclaimed_work": 0})
				if got := f.count(`SELECT count(*) FROM artifact_links l JOIN observations o ON l.observation_id = o.id
					JOIN dossiers d ON d.id = l.dossier_id WHERE o.auto_linked_dossier_id = ? AND l.intent_rev = 1
					AND l.run_id IS NULL AND d.state = 'delivered' AND d.rev = 3 AND d.delivery_sha256 = ?`, target.ID, commit.Artifact.SHA256); got != 1 {
					t.Fatal("auto-link did not deliver on the bound intent")
				}
			} else {
				f.assertCounts(map[string]int{"artifacts": 1, "observations": 1, "artifact_links": 0, "unclaimed_work": 1})
				if got := f.count("SELECT count(*) FROM dossiers WHERE rev = 1"); got != 2 {
					t.Fatal("unclaimed observation changed a dossier revision")
				}
				item := f.unclaimed()[0]
				if item.State != domain.UnclaimedOpen || item.ExpiresAt != domain.UTC(now).Add(UnclaimedTTL) {
					t.Fatalf("item = %+v", item)
				}
			}
			if got := f.count("SELECT count(*) FROM audit_events WHERE actor_id = 'l0' AND actor_kind = 'kernel'"); got == 0 {
				t.Fatal("scan did not record the internal actor")
			}
		})
	}
}

func TestFleetBranchUnclaimedIntake(t *testing.T) {
	const fleetRef = "refs/heads/fleet/d-1/r-1"
	for _, tc := range []struct {
		name      string
		ref       string
		unclaimed int
	}{
		{"observer established fleet-only reachability", fleetRef, 0},
		{"fleet tip and binding candidate alone", "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			repo := f.register()
			oid := strings.Repeat("a", 40)
			commit := commitWithOID(oid, fleetRef)
			commit.Ref = tc.ref
			f.ingest(repo, f.clock.Now().Add(time.Minute), []domain.GitTip{{Ref: fleetRef, OID: oid}}, commit)
			f.assertCounts(map[string]int{"artifacts": 1, "observations": 1, "artifact_links": 0, "unclaimed_work": tc.unclaimed})
		})
	}
}

func TestRepeatScanAndClaimExisting(t *testing.T) {
	f := newFixture(t)
	repo, d := f.register(), f.dossier()
	f.exec("UPDATE dossiers SET state = 'running' WHERE id = ?", d.ID)
	seen := f.clock.Now().Add(time.Minute)
	commit := commitWithOID(strings.Repeat("a", 64))
	tips := []domain.GitTip{{Ref: "HEAD", OID: commit.OID}}
	f.ingest(repo, seen, tips, commit, commit)
	first := f.unclaimed()[0]
	repo = f.repository(repo.ID)

	audit := f.count("SELECT count(*) FROM audit_events")
	f.ingest(repo, seen, tips, commit)
	f.assertCounts(map[string]int{"audit_events": audit, "outbox": audit, "unclaimed_work": 1})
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
	if item := f.unclaimed()[0]; !reflect.DeepEqual(item, first) {
		t.Fatalf("re-scan changed unclaimed item: %+v vs %+v", item, first)
	}
	if got := f.count("SELECT count(*) FROM observations WHERE observed_at = ?", domain.UTC(seen).UnixMicro()); got != 1 {
		t.Fatalf("re-scan changed first sighting")
	}
	for _, tc := range []struct {
		name  string
		actor domain.Principal
		base  *domain.Revision
	}{
		{"stale revision", testHuman, ptr(d.Rev + 1)},
		{"missing revision", testHuman, nil},
		{"unauthorized", domain.Principal{ID: "node", Kind: domain.PrincipalNode}, &d.Rev},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := f.claim(tc.actor, ClaimRequest{ItemID: first.ID, DossierID: &d.ID, BaseRev: tc.base}, seen); err == nil {
				t.Fatal("invalid claim accepted")
			}
			f.assertCounts(map[string]int{"unclaimed_work": 1, "artifact_links": 0, "dossiers": 1})
		})
	}

	req := ClaimRequest{ItemID: first.ID, DossierID: &d.ID, BaseRev: &d.Rev}
	result, err := f.claim(testHuman, req, seen.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if result.Item.State != domain.UnclaimedClaimed || result.Dossier.State != domain.DossierDelivered ||
		result.Dossier.Rev != d.Rev+1 || result.Dossier.Delivery == nil ||
		result.Dossier.Delivery.ArtifactSHA256 != commit.Artifact.SHA256 {
		t.Fatalf("claim = %+v", result)
	}
	audit = f.count("SELECT count(*) FROM audit_events")
	repeated, err := f.claim(testHuman, req, seen.Add(UnclaimedTTL))
	if err != nil || !reflect.DeepEqual(result, repeated) {
		t.Fatalf("claim replay = %+v, %v", repeated, err)
	}
	changed := req
	changed.BaseRev = &result.Dossier.Rev
	if _, err := f.claim(testHuman, changed, seen); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("changed request error = %v", err)
	}
	f.assertCounts(map[string]int{"audit_events": audit, "outbox": audit})
	f.ingest(f.repository(repo.ID), seen.Add(3*time.Hour), tips, commit)
	f.assertCounts(map[string]int{"artifacts": 1, "observations": 1, "unclaimed_work": 1, "artifact_links": 1, "dossiers": 1})
	if got := f.count(`SELECT count(*) FROM observations o JOIN artifact_links l ON o.id = l.observation_id
		WHERE o.auto_linked_dossier_id IS NULL AND l.run_id IS NULL AND l.intent_rev = 1 AND l.dossier_id = ?`, d.ID); got != 1 {
		t.Fatal("claim lost the original observation or its linkage")
	}
}

func TestClaimNewDossier(t *testing.T) {
	for _, tc := range []struct {
		name  string
		deps  []domain.ID
		state domain.DossierState
		rev   domain.Revision
	}{
		{"eligible", nil, domain.DossierDelivered, 3},
		{"blocked by an unknown dependency", []domain.ID{"future-dossier"}, domain.DossierOpen, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			repo := f.register()
			f.ingest(repo, f.clock.Now(), nil, commitWithOID(strings.Repeat("a", 40)))
			item := f.unclaimed()[0]
			draft := domain.DossierDraft{
				KRID: "kr", Owner: testHuman.ID, Weight: domain.WeightStandard, DependsOn: tc.deps,
				Intent: domain.IntentDraft{Goal: "Example claim"},
			}
			req := ClaimRequest{ItemID: item.ID, NewDossier: &draft}
			at := f.clock.Now().Add(time.Second)
			result, err := f.claim(testHuman, req, at)
			if err != nil {
				t.Fatal(err)
			}
			d := result.Dossier
			if d.Weight != domain.WeightLight || d.KRID != draft.KRID || d.Owner != draft.Owner || d.CreatedBy != testHuman ||
				d.State != tc.state || d.Rev != tc.rev || d.Intent.Rev != 1 || d.PolicyPackVer != "phase0-v1" ||
				result.Item.ClaimedDossierID == nil || *result.Item.ClaimedDossierID != d.ID {
				t.Fatalf("new claim = %+v", result)
			}
			if len(d.RepoTargets) != 1 || d.RepoTargets[0].RepoID != repo.ID {
				t.Fatalf("claim without targets = %+v, want the repository of its commit", d.RepoTargets)
			}
			if len(tc.deps) != 0 && (d.WaitingOn != domain.WaitDeps || d.Delivery != nil) {
				t.Fatalf("blocked dossier = %+v", d)
			}
			repeated, err := f.claim(testHuman, req, at.Add(time.Second))
			if err != nil || !reflect.DeepEqual(result, repeated) {
				t.Fatalf("new claim replay = %+v, %v", repeated, err)
			}
			draft.Intent.Goal = "Different goal"
			if _, err := f.claim(testHuman, req, at); !errors.Is(err, store.ErrConflict) {
				t.Fatalf("new claim with changed draft error = %v", err)
			}
			f.assertCounts(map[string]int{
				"dossiers": 1, "artifact_links": 1, "runs": 0, "dossier_dependencies": len(tc.deps),
			})
		})
	}
}

func TestParallelClaims(t *testing.T) {
	f := newFixture(t)
	repo := f.register()
	f.ingest(repo, f.clock.Now(), nil, commitWithOID(strings.Repeat("a", 40)))
	item := f.unclaimed()[0]

	start := make(chan struct{})
	errs := make(chan error, 2)
	for _, goal := range []string{"First draft", "Second draft"} {
		go func() {
			<-start
			_, err := f.claim(testHuman, ClaimRequest{
				ItemID: item.ID, NewDossier: &domain.DossierDraft{KRID: "kr", Owner: testHuman.ID, Intent: domain.IntentDraft{Goal: goal}},
			}, f.clock.Now())
			errs <- err
		}()
	}
	close(start)
	var wins, conflicts int
	for range 2 {
		switch err := <-errs; {
		case err == nil:
			wins++
		case errors.Is(err, store.ErrConflict):
			conflicts++
		default:
			t.Errorf("unexpected claim error: %v", err)
		}
	}
	if wins != 1 || conflicts != 1 {
		t.Fatalf("parallel claims: wins = %d, conflicts = %d", wins, conflicts)
	}
	f.assertCounts(map[string]int{"dossiers": 1, "artifact_links": 1, "unclaimed_work": 1})
}

func TestClaimRollback(t *testing.T) {
	for _, tc := range []struct {
		name  string
		kr    domain.ID
		fault string
	}{
		{"unknown KR", "unknown", ""},
		{"creation outbox failure", "kr", `CREATE TRIGGER fail BEFORE INSERT ON outbox
			WHEN (SELECT kind FROM audit_events WHERE event_id = NEW.event_id) = 'dossier.created'
			BEGIN SELECT RAISE(ABORT, 'injected dossier outbox failure'); END`},
		{"link failure after creation and resolution", "kr", `CREATE TRIGGER fail BEFORE INSERT ON artifact_links
			BEGIN SELECT RAISE(ABORT, 'injected link failure'); END`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			repo := f.register()
			f.ingest(repo, f.clock.Now(), nil, commitWithOID(strings.Repeat("a", 40)))
			before := f.unclaimed()[0]
			events := f.count("SELECT count(*) FROM audit_events")
			if tc.fault != "" {
				f.exec(tc.fault)
			}
			req := ClaimRequest{ItemID: before.ID, NewDossier: &domain.DossierDraft{
				KRID: tc.kr, Owner: testHuman.ID, Intent: domain.IntentDraft{Goal: "Rollback example"},
			}}
			if _, err := f.claim(testHuman, req, f.clock.Now()); err == nil {
				t.Fatal("claim unexpectedly succeeded")
			}
			if got := f.unclaimed()[0]; !reflect.DeepEqual(got, before) {
				t.Fatalf("failed claim changed item: %+v", got)
			}
			f.assertCounts(map[string]int{
				"dossiers": 0, "artifact_links": 0, "artifacts": 1, "observations": 1, "audit_events": events, "outbox": events,
			})
			if tc.fault != "" {
				f.exec("DROP TRIGGER fail")
			}
			req.NewDossier.KRID = "kr"
			if _, err := f.claim(testHuman, req, f.clock.Now()); err != nil {
				t.Fatalf("retry after rollback: %v", err)
			}
		})
	}
}

func TestExpiryBoundary(t *testing.T) {
	f := newFixture(t)
	repo := f.register()
	seen := f.clock.Now()
	old := commitWithOID(strings.Repeat("a", 40))
	recent := commitWithOID(strings.Repeat("b", 40))
	f.ingest(repo, seen, nil, old)
	f.ingest(f.repository(repo.ID), seen.Add(time.Hour), nil, recent)
	d := f.dossier()
	before := f.unclaimed()
	expires := before[0].ExpiresAt
	expire := func(at time.Time) {
		f.write(func(tx sqliteTx) error { return f.processor.Expire(t.Context(), tx, at) })
	}
	expire(expires.Add(-time.Microsecond))
	if got := f.unclaimed(); !reflect.DeepEqual(got, before) {
		t.Fatalf("early sweep changed items: %+v", got)
	}
	req := ClaimRequest{ItemID: before[0].ID, DossierID: &d.ID, BaseRev: &d.Rev}
	if _, err := f.claim(testHuman, req, expires); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("unswept item at expiry: %v", err)
	}
	expire(expires)
	expire(expires.Add(time.Minute))
	got := f.unclaimed()
	if got[0].State != domain.UnclaimedExpired || got[0].ResolvedAt == nil || *got[0].ResolvedAt != expires ||
		got[0].ClaimedDossierID != nil || !reflect.DeepEqual(got[1], before[1]) {
		t.Fatalf("items after expiry = %+v", got)
	}
	if _, err := f.claim(testHuman, req, expires.Add(time.Minute)); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("expired claim error = %v", err)
	}
	if count := f.count("SELECT count(*) FROM audit_events WHERE kind = 'unclaimed.expired' AND actor_id = 'l0'"); count != 1 {
		t.Fatalf("expiry events = %d", count)
	}
	f.assertCounts(map[string]int{"observations": 2, "artifacts": 2, "artifact_links": 0, "dossiers": 1})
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
			repo, d := f.register(), f.dossier()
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
				"unclaimed_work": 0, "audit_events": events, "outbox": events})
			if tc.fault != "" {
				f.exec("DROP TRIGGER fail")
			}
			f.ingest(repo, now, scan.Tips, good, first)
			f.assertCounts(map[string]int{"artifacts": 2, "observations": 2, "artifact_links": 1, "unclaimed_work": 1})
		})
	}
}

func TestCommitContentSpansRepositories(t *testing.T) {
	f := newFixture(t)
	a, b := f.register(), f.register()
	commit := commitWithOID(strings.Repeat("a", 40))
	f.ingest(a, f.clock.Now(), nil, commit)
	f.ingest(b, f.clock.Now(), nil, commit)
	f.assertCounts(map[string]int{"artifacts": 1, "observations": 2, "unclaimed_work": 2})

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
	repo, d := f.register(), f.dossier()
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
	f.assertCounts(map[string]int{"artifact_links": 0, "unclaimed_work": 1})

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
	f.assertCounts(map[string]int{"artifact_links": 1, "unclaimed_work": 1})
}

func TestClaimTypedRequestIdentityAndReplayKey(t *testing.T) {
	f := newFixture(t)
	repo := f.register()
	firstCommit := commitWithOID(strings.Repeat("a", 40))
	secondCommit := commitWithOID(strings.Repeat("b", 40))
	f.ingest(repo, f.clock.Now(), nil, firstCommit, secondCommit)

	items := f.unclaimed()
	if len(items) != 2 {
		t.Fatalf("unclaimed items = %+v", items)
	}
	draft := domain.DossierDraft{
		KRID: "kr", Owner: testHuman.ID, Weight: domain.WeightLight,
		Intent: domain.IntentDraft{Goal: "Claim with typed key"},
	}
	req := ClaimRequest{ItemID: items[0].ID, NewDossier: &draft, IdempotencyKey: "claim-key-1"}
	result, err := f.claim(testHuman, req, f.clock.Now().Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if result.Item.ClaimRequest == nil || result.Item.ClaimRequest.Actor != testHuman ||
		result.Item.ClaimRequest.IdempotencyKey != "claim-key-1" || len(result.Item.ClaimRequest.RequestSHA256) != 64 {
		t.Fatalf("typed claim request identity missing: %+v", result.Item.ClaimRequest)
	}

	// Exact replay with same key succeeds without adding audit rows.
	auditCount := f.count("SELECT count(*) FROM audit_events")
	replayed, err := f.claim(testHuman, req, f.clock.Now().Add(2*time.Second))
	if err != nil || !reflect.DeepEqual(result, replayed) {
		t.Fatalf("keyed replay = %+v, %v", replayed, err)
	}
	f.assertCounts(map[string]int{"audit_events": auditCount, "outbox": auditCount, "dossiers": 1})

	// Reusing the same key by the same actor for a different item conflicts and leaves the second item open.
	otherReq := ClaimRequest{ItemID: items[1].ID, NewDossier: &draft, IdempotencyKey: "claim-key-1"}
	if _, err := f.claim(testHuman, otherReq, f.clock.Now().Add(3*time.Second)); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("reused key on different item returned %v, want conflict", err)
	}
	// Reusing the same key with a different draft conflicts.
	changedDraft := draft
	changedDraft.Intent.Goal = "Changed goal"
	if _, err := f.claim(testHuman, ClaimRequest{ItemID: items[0].ID, NewDossier: &changedDraft, IdempotencyKey: "claim-key-1"}, f.clock.Now().Add(3*time.Second)); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("reused key with different draft returned %v, want conflict", err)
	}
	// Replaying the same item without the key conflicts.
	if _, err := f.claim(testHuman, ClaimRequest{ItemID: items[0].ID, NewDossier: &draft}, f.clock.Now().Add(3*time.Second)); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("replay without key returned %v, want conflict", err)
	}
	// Whitespace-only key is rejected.
	if _, err := f.claim(testHuman, ClaimRequest{ItemID: items[1].ID, NewDossier: &draft, IdempotencyKey: "   "}, f.clock.Now().Add(3*time.Second)); err == nil {
		t.Fatal("whitespace-only idempotency key accepted")
	}
	f.assertCounts(map[string]int{"audit_events": auditCount, "outbox": auditCount, "dossiers": 1})

	// A different actor may use the same idempotency key string on another item.
	otherHuman := domain.Principal{ID: "second-operator", Kind: domain.PrincipalHuman}
	secondResult, err := f.claim(otherHuman, otherReq, f.clock.Now().Add(4*time.Second))
	if err != nil {
		t.Fatalf("other actor with same key failed: %v", err)
	}
	if secondResult.Item.ClaimRequest == nil || secondResult.Item.ClaimRequest.Actor != otherHuman ||
		secondResult.Item.ClaimRequest.IdempotencyKey != "claim-key-1" {
		t.Fatalf("second actor claim identity = %+v", secondResult.Item.ClaimRequest)
	}
	f.assertCounts(map[string]int{"dossiers": 2, "artifact_links": 2})
}

func TestRetroRegistrationWindowAndBaselineIntake(t *testing.T) {
	f := newFixture(t)
	now := domain.UTC(f.clock.Now())

	// Default Register sets RetroSince to now - UnclaimedTTL (7d).
	defaultRepo := f.register()
	if defaultRepo.RetroSince == nil || !defaultRepo.RetroSince.Equal(now.Add(-UnclaimedTTL)) {
		t.Fatalf("default RetroSince = %v, want %v", defaultRepo.RetroSince, now.Add(-UnclaimedTTL))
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

	// Initial scan ingests baseline commits as observations without creating unclaimed_work items.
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
	items := f.unclaimed()
	if len(items) != 1 {
		t.Fatalf("unclaimed items = %+v, want 1 (only recent commit)", items)
	}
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

func TestClaimRefAtomicExistingAndNewDossier(t *testing.T) {
	f := newFixture(t)
	now := domain.UTC(f.clock.Now())
	repo := f.register()

	c1 := commitWithOID(strings.Repeat("a", 40))
	c1.Ref = sideRef
	c2 := commitWithOID(strings.Repeat("b", 40))
	c3 := commitWithOID(strings.Repeat("c", 40))
	c3.Ref = mainRef
	tips := []domain.GitTip{{Ref: "HEAD", OID: c2.OID}, {Ref: mainRef, OID: c3.OID}, {Ref: sideRef, OID: c2.OID}}
	f.ingest(repo, now, tips, c1, c2, c3)
	f.write(func(tx sqliteTx) error {
		for _, commit := range []observer.Commit{c1, c2} {
			observed, err := tx.ObservationByKey(t.Context(), repo.ID, commit.OID)
			if err != nil || observed.Ref != sideRef {
				t.Fatalf("observation for %s = %+v, %v, want ref %s", commit.OID, observed, err, sideRef)
			}
		}
		return nil
	})

	// Claim all open items on sideRef into a new light dossier atomically.
	draft := domain.DossierDraft{
		KRID: "kr", Owner: testHuman.ID, Weight: domain.WeightStandard,
		Intent: domain.IntentDraft{Goal: "Claim feature branch"},
	}
	var res ClaimRefResult
	f.write(func(tx sqliteTx) error {
		var err error
		res, err = f.processor.ClaimRef(t.Context(), tx, &f.lifecycle, testHuman, ClaimRefRequest{
			Ref: sideRef, NewDossier: &draft, IdempotencyKey: "ref-claim-1",
		}, now.Add(time.Minute))
		return err
	})
	if res.Ref != sideRef || len(res.Items) != 2 {
		t.Fatalf("ClaimRef result = %+v, want 2 items on %s", res, sideRef)
	}
	if res.Dossier.Weight != domain.WeightLight || res.Dossier.State != domain.DossierDelivered {
		t.Fatalf("ClaimRef dossier = %+v, want light delivered", res.Dossier)
	}
	// Only the mainRef item remains open.
	var open []domain.UnclaimedWork
	f.write(func(tx sqliteTx) error {
		st := domain.UnclaimedOpen
		var err error
		open, err = tx.Unclaimed(t.Context(), &st)
		return err
	})
	if len(open) != 1 {
		t.Fatalf("remaining open items = %+v, want 1", open)
	}
	f.assertCounts(map[string]int{"dossiers": 1, "artifact_links": 2})

	// Exact replay with same IdempotencyKey returns identical result without extra writes.
	beforeAudit := f.count("SELECT count(*) FROM audit_events")
	var replayed ClaimRefResult
	f.write(func(tx sqliteTx) error {
		var err error
		replayed, err = f.processor.ClaimRef(t.Context(), tx, &f.lifecycle, testHuman, ClaimRefRequest{
			Ref: sideRef, NewDossier: &draft, IdempotencyKey: "ref-claim-1",
		}, now.Add(2*time.Minute))
		return err
	})
	if len(replayed.Items) != 2 || replayed.Dossier.ID != res.Dossier.ID {
		t.Fatalf("replayed ClaimRef = %+v", replayed)
	}
	f.assertCounts(map[string]int{"audit_events": beforeAudit, "outbox": beforeAudit})

	// Claiming ref with no remaining open items returns ErrNotFound and creates nothing.
	err := f.update(func(tx sqliteTx) error {
		_, err := f.processor.ClaimRef(t.Context(), tx, &f.lifecycle, testHuman, ClaimRefRequest{
			Ref: sideRef, NewDossier: &draft,
		}, now.Add(2*time.Minute))
		return err
	})
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("empty ref claim returned %v, want ErrNotFound", err)
	}

	// Claim mainRef into existing dossier: stale base_rev fails atomically.
	staleRev := domain.Revision(999)
	err = f.update(func(tx sqliteTx) error {
		_, err := f.processor.ClaimRef(t.Context(), tx, &f.lifecycle, testHuman, ClaimRefRequest{
			Ref: mainRef, DossierID: &res.Dossier.ID, BaseRev: &staleRev,
		}, now.Add(3*time.Minute))
		return err
	})
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("stale base_rev ref claim returned %v, want ErrConflict", err)
	}
	// Current base_rev succeeds.
	curRev := res.Dossier.Rev
	f.write(func(tx sqliteTx) error {
		res, err = f.processor.ClaimRef(t.Context(), tx, &f.lifecycle, testHuman, ClaimRefRequest{
			Ref: mainRef, DossierID: &res.Dossier.ID, BaseRev: &curRev,
		}, now.Add(3*time.Minute))
		return err
	})
	if len(res.Items) != 1 || res.Dossier.State != domain.DossierDelivered {
		t.Fatalf("existing dossier ClaimRef = %+v", res)
	}
	f.assertCounts(map[string]int{"dossiers": 1, "artifact_links": 3})

	// Ambiguity across two repositories on the same ref requires --repo.
	repo2 := f.register()
	c4 := commitWithOID(strings.Repeat("d", 40))
	c4.Ref = mainRef
	c5 := commitWithOID(strings.Repeat("e", 40))
	c5.Ref = mainRef
	var latestRepo domain.Repository
	f.write(func(tx sqliteTx) error {
		latestRepo, err = tx.Repository(t.Context(), repo.ID)
		return err
	})
	f.ingest(latestRepo, now.Add(4*time.Minute), []domain.GitTip{{Ref: mainRef, OID: c4.OID}, {Ref: sideRef, OID: c2.OID}}, c4)
	f.ingest(repo2, now.Add(4*time.Minute), []domain.GitTip{{Ref: mainRef, OID: c5.OID}}, c5)

	err = f.update(func(tx sqliteTx) error {
		_, err := f.processor.ClaimRef(t.Context(), tx, &f.lifecycle, testHuman, ClaimRefRequest{
			Ref: mainRef, NewDossier: &draft,
		}, now.Add(5*time.Minute))
		return err
	})
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("multi-repo ref claim without RepoID returned %v, want ErrConflict", err)
	}
	// Passing RepoID disambiguates and claims only that repository's items.
	f.write(func(tx sqliteTx) error {
		res, err = f.processor.ClaimRef(t.Context(), tx, &f.lifecycle, testHuman, ClaimRefRequest{
			RepoID: &repo2.ID, Ref: mainRef, NewDossier: &draft,
		}, now.Add(5*time.Minute))
		return err
	})
	if len(res.Items) != 1 {
		t.Fatalf("repo-scoped ClaimRef = %+v, want 1 item", res)
	}
}

// TestExpireClosesStaleFleetBranchUnclaimed covers M10: fleet-only exclusion runs at intake,
// so unclaimed items created before that fix stayed open. Expire closes an open item whose
// observation is an unlinked fleet commit, reusing the expiry transition instead of waiting
// out its TTL.
func TestExpireClosesStaleFleetBranchUnclaimed(t *testing.T) {
	f := newFixture(t)
	repo := f.register()
	now := f.clock.Now()

	stale := commitWithOID(strings.Repeat("a", 40))
	f.ingest(repo, now, nil, stale)
	normal := commitWithOID(strings.Repeat("b", 40))
	f.ingest(f.repository(repo.ID), now, nil, normal)

	items := f.unclaimed()
	if len(items) != 2 {
		t.Fatalf("items = %+v", items)
	}

	// Simulate a leftover item from before intake excluded fleet/* branches: its
	// observation's ref is a worker branch teuet itself created.
	f.exec("UPDATE observations SET ref = ? WHERE id = ?", "refs/heads/fleet/d1/r1", items[0].ObservationID)

	// Expiry runs well before either item's TTL.
	expire := func(at time.Time) {
		f.write(func(tx sqliteTx) error { return f.processor.Expire(t.Context(), tx, at) })
	}
	expire(now)

	got := f.unclaimed()
	byID := make(map[domain.ID]domain.UnclaimedWork, len(got))
	for _, item := range got {
		byID[item.ID] = item
	}
	fleet := byID[items[0].ID]
	if fleet.State != domain.UnclaimedExpired || fleet.ResolvedAt == nil {
		t.Fatalf("stale fleet-branch item not closed: %+v", fleet)
	}
	other := byID[items[1].ID]
	if other.State != domain.UnclaimedOpen || other.ResolvedAt != nil {
		t.Fatalf("non-fleet item closed before its TTL: %+v", other)
	}

	// A later sweep is a no-op: the item is already closed, and the still-open one is
	// still short of its own TTL.
	expire(now.Add(time.Minute))
	if got2 := f.unclaimed(); !reflect.DeepEqual(got2, got) {
		t.Fatalf("later sweep changed items: %+v", got2)
	}
}

func TestClaimResultJSONKeysAreSnakeCase(t *testing.T) {
	b, err := json.Marshal(ClaimResult{})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m["item"]; !ok {
		t.Fatalf("keys = %s", b)
	}
	if _, ok := m["dossier"]; !ok {
		t.Fatalf("keys = %s", b)
	}
}
