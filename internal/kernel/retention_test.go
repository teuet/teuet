package kernel

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

func casFixture(t *testing.T, db store.Store, artifacts cas.Store) *fixture {
	t.Helper()
	clock := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	svc := New(db, clock, ids, Config{CAS: artifacts}, steer.New(ids), nil)
	o := unwrap(svc.CreateObjective(t.Context(), owner, "Objective", 2))(t)
	kr := unwrap(svc.CreateKeyResult(t.Context(), owner, o.ID, "Result"))(t)
	return &fixture{t: t, store: db, clock: clock, ids: ids, svc: svc, kr: kr}
}

func retentionLedger(t *testing.T) store.Database {
	t.Helper()
	db := unwrap(store.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "ledger.sqlite")))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	return db
}

func TestSweepArtifactRetention(t *testing.T) {
	ctx := t.Context()
	objects := unwrap(cas.NewLocal(cas.LocalConfig{Root: t.TempDir()}))(t)
	db := retentionLedger(t)
	f := casFixture(t, db, objects)
	put := func(typ domain.ArtifactType, text string) domain.Artifact {
		return unwrap(objects.Put(ctx, typ, 1, "", []byte(text)))(t)
	}
	checkContent := func(a domain.Artifact, wantPresent bool) {
		t.Helper()
		_, _, err := f.svc.ArtifactContent(ctx, a.SHA256)
		if (!wantPresent && !errors.Is(err, cas.ErrNotFound)) || (wantPresent && err != nil) {
			t.Fatalf("artifact %s (%s), present want %t: %v", a.SHA256, a.Type, wantPresent, err)
		}
	}
	start := f.clock.at
	deliver := func(evidence ...domain.Artifact) domain.Dossier {
		d := f.create()
		run := f.start(d, domain.RunWorker)
		req := bundleReceipt(t, run, string(run.ID))
		put(domain.ArtifactOther, string(run.ID))
		manifest := unwrap(domain.BundleManifest(req.BundleFiles))(t)
		put(domain.ArtifactBundle, strings.TrimPrefix(string(manifest), "bundle\x001\x00"))
		req.Artifacts = append(req.Artifacts, evidence...)
		unwrap(f.svc.RecordReceipt(ctx, actorFor(run), req))(t)
		return f.dossier(d.ID)
	}
	log := put(domain.ArtifactLog, "short-lived logs")
	shared := put(domain.ArtifactLog, "shared logs")
	judged := put(domain.ArtifactLog, "logs cited by a verdict")
	keptByAsk := put(domain.ArtifactLog, "question evidence")
	keptByEval := put(domain.ArtifactLog, "evaluation evidence")
	keptByProposal := put(domain.ArtifactLog, "proposal evidence")
	keptByGenome := put(domain.ArtifactLog, "genome evidence")
	unjudged := put(domain.ArtifactPatch, "no verdict")
	cancelled := deliver(log, shared, keptByAsk, keptByEval, keptByGenome, unjudged)
	deliver(shared)
	confirmed := deliver(judged)
	verdictOnly := deliver()
	proposalDossier := deliver(keptByProposal)
	unwrap(f.svc.AddEvalCase(ctx, owner, AddEvalCaseRequest{
		DossierID: cancelled.ID, Category: domain.EvalCategoryExecutionDefect, Source: domain.EvalSourceEscapedDefect,
		Description: "Retain the evaluation trace", EvidenceRefs: []string{keptByEval.CASRef},
	}))(t)
	check(t, db.Update(ctx, func(tx store.Tx) error {
		p := domain.Proposal{ID: "prior-proposal", Track: domain.TrackPolicyPack, Layer: domain.LayerPolicy,
			LadderRung: domain.LadderProbe, Title: "Prior proposal", NamedFailures: []domain.ID{proposalDossier.ID},
			CreatedBy: owner, State: domain.ProposalExpired, CreatedAt: start, UpdatedAt: start, ExpiresAt: start.Add(time.Hour)}
		if err := tx.InsertProposal(ctx, p, domain.AuditRow{EventID: "prior-proposal-created", Kind: domain.EventProposalCreated,
			EntityKind: domain.EntityProposal, EntityID: p.ID, Actor: owner, At: start}); err != nil {
			return err
		}
		v := domain.GenomeVersion{Track: domain.TrackPolicyPack, Version: 2, Label: "prior-pack",
			SHA256: domain.SHA256Hex([]byte("prior-pack")), CreatedBy: owner, CreatedAt: start, DiffJSON: `"` + keptByGenome.CASRef + `"`, PayloadJSON: `{}`}
		return tx.InsertGenomeVersion(ctx, v, domain.AuditRow{EventID: "prior-pack-promoted", Kind: domain.EventPolicyPromoted,
			EntityKind: domain.EntityGenome, EntityID: domain.ID(v.Label), Actor: owner, At: start})
	}))
	for _, d := range []domain.Dossier{cancelled, proposalDossier} {
		f.steer(f.dossier(d.ID), domain.SteerCancel, domain.SteerPayload{})
	}
	unrelated := f.create()
	ask := unwrap(f.svc.OpenAsk(ctx, owner, AskRequest{Kind: domain.AskProductTradeoff,
		DossierIDs: []domain.ID{unrelated.ID}, Question: "Review " + keptByAsk.CASRef,
		Deadline: new(start.Add(2 * cas.RetentionEvidence)),
	}))(t)
	f.clock.at = start.Add(48 * time.Hour)
	reviewer := f.start(confirmed, domain.RunReviewer)
	review := approveReceipt(reviewer, domain.Artifact{SHA256: confirmed.Delivery.ArtifactSHA256})
	review.Artifacts = []domain.Artifact{put(domain.ArtifactLog, "pkg/example.go:1 reviewed")}
	unwrap(f.svc.RecordReceipt(ctx, actorFor(reviewer), review))(t)
	unwrap(f.svc.RecordVerdict(ctx, owner, verdict(confirmed, "confirm", domain.DecisionApprove)))(t)
	unwrap(f.svc.RecordVerdict(ctx, owner, verdict(verdictOnly, "revise", domain.DecisionModify)))(t)
	f.steer(f.dossier(verdictOnly.ID), domain.SteerCancel, domain.SteerPayload{})
	delivery, _, err := f.svc.ArtifactContent(ctx, confirmed.Delivery.ArtifactSHA256)
	check(t, err)
	verdictEvidence, _, err := f.svc.ArtifactContent(ctx, verdictOnly.Delivery.ArtifactSHA256)
	check(t, err)

	f.clock.at = start.Add(cas.RetentionLogs - time.Microsecond)
	check(t, sweepRetention(ctx, f))
	checkContent(log, true)
	f.clock.at = start.Add(cas.RetentionLogs)
	check(t, sweepRetention(ctx, f))
	checkContent(log, false)
	checkContent(keptByAsk, true)
	unwrap(f.svc.WithdrawAsk(ctx, owner, ask.ID))(t)
	check(t, sweepRetention(ctx, f))
	checkContent(keptByAsk, false)

	f.clock.at = start.Add(48*time.Hour + cas.RetentionEvidence - time.Microsecond)
	check(t, sweepRetention(ctx, f))
	checkContent(judged, true)
	checkContent(delivery, true)
	checkContent(verdictEvidence, true)
	f.clock.at = f.clock.at.Add(time.Microsecond)
	check(t, sweepRetention(ctx, f))
	checkContent(judged, false)
	checkContent(delivery, false)
	checkContent(verdictEvidence, false)
	for _, a := range []domain.Artifact{shared, unjudged, keptByEval, keptByProposal, keptByGenome} {
		checkContent(a, true)
	}
}

// The hourly retention sweep prunes aged outbox rows, with or without CAS, and keeps audit history.
func TestSweepPrunesAgedOutboxRows(t *testing.T) {
	ctx := t.Context()
	f := casFixture(t, retentionLedger(t), nil)
	f.create()
	aged := unwrap(f.svc.Audit(ctx, store.AuditFilter{}))(t)
	f.clock.at = f.clock.at.Add(outboxRetention + time.Hour)
	f.create()
	check(t, sweepRetention(ctx, f))
	audit := unwrap(f.svc.Audit(ctx, store.AuditFilter{}))(t)
	outbox := unwrap(f.svc.Outbox(ctx, 0, len(audit)))(t)
	if !reflect.DeepEqual(audit[:len(aged)], aged) || len(outbox) != len(audit)-len(aged) {
		t.Fatalf("%d of %d audit rows kept an outbox row, want all but the %d aged ones", len(outbox), len(audit), len(aged))
	}
	for i, row := range outbox {
		if !reflect.DeepEqual(row.Event, audit[len(aged)+i]) {
			t.Fatalf("outbox row %d = %+v, want %+v", i, row.Event, audit[len(aged)+i])
		}
	}
}

func TestReceiptAuditsCASScanRejection(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	objects := unwrap(cas.NewLocal(cas.LocalConfig{Root: root}))(t)
	f := casFixture(t, retentionLedger(t), objects)
	d := f.create()
	run := f.start(d, domain.RunWorker)
	body := "-----BEGIN PRIVATE KEY-----\nfixture"
	framed, digest := cas.Envelope(domain.ArtifactLog, 1, []byte(body))
	check(t, os.WriteFile(filepath.Join(root, string(digest)), framed, 0o600))
	a := artifact(domain.ArtifactLog, body)
	a.Size = int64(len(framed))
	req := receipt(run, a)
	req.DeliverySHA256 = nil
	bad := req
	bad.LeaseEpoch++
	if _, err := f.svc.RecordReceipt(ctx, actorFor(run), bad); !errors.Is(err, ErrStaleEpoch) {
		t.Fatalf("stale receipt: %v", err)
	}
	if _, err := f.svc.RecordReceipt(ctx, actorFor(run), req); !errors.Is(err, cas.ErrSecretBlocked) {
		t.Fatalf("blocked receipt: %v", err)
	}
	rows := unwrap(f.svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventArtifactScanBlocked}}))(t)
	if len(rows) != 1 || rows[0].EntityID != domain.ID(digest) || rows[0].Actor != actorFor(run) || *rows[0].DossierID != d.ID {
		t.Fatalf("scan events: %+v", rows)
	}
	outbox := unwrap(f.svc.Outbox(ctx, 0, 100))(t)
	equal(t, "paired event", outbox[len(outbox)-1].Event.EventID, rows[0].EventID)
	req.Artifacts = nil
	unwrap(f.svc.RecordReceipt(ctx, actorFor(run), req))(t)
}

type expiryTestCAS struct {
	cas.Store
	deleteAfter func() error
}

func (s *expiryTestCAS) Delete(ctx context.Context, hash domain.Hash) error {
	if err := s.Store.Delete(ctx, hash); err != nil {
		return err
	}
	if s.deleteAfter != nil {
		return s.deleteAfter()
	}
	return nil
}

func TestSweepRetriesUncertainArtifactDeletion(t *testing.T) {
	ctx := t.Context()
	objects := &expiryTestCAS{Store: unwrap(cas.NewLocal(cas.LocalConfig{Root: t.TempDir()}))(t)}
	f := casFixture(t, retentionLedger(t), objects)
	a := unwrap(objects.Put(ctx, domain.ArtifactLog, 1, "", []byte("retry")))(t)
	d := f.create()
	run := f.start(d, domain.RunWorker)
	req := receipt(run, a)
	req.DeliverySHA256 = nil
	unwrap(f.svc.RecordReceipt(ctx, actorFor(run), req))(t)
	f.steer(f.dossier(d.ID), domain.SteerCancel, domain.SteerPayload{})
	f.clock.at = f.clock.at.Add(cas.RetentionLogs)
	failed := errors.New("lost deletion reply")
	objects.deleteAfter = func() error { return failed }
	if err := sweepRetention(ctx, f); !errors.Is(err, failed) {
		t.Fatalf("sweep error = %v", err)
	}
	objects.deleteAfter = nil
	// A failed sweep leaves the hourly gate open: the plain sweep retries.
	check(t, f.svc.Sweep(ctx))
	check(t, sweepRetention(ctx, f))
	rows := unwrap(f.svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{
		domain.EventArtifactExpiryRequested, domain.EventArtifactExpired,
	}}))(t)
	if len(rows) != 2 || rows[0].Kind != domain.EventArtifactExpiryRequested || rows[1].Kind != domain.EventArtifactExpired {
		t.Fatalf("expiry events = %+v", rows)
	}
	_, _, err := f.svc.ArtifactContent(ctx, a.SHA256)
	if !errors.Is(err, cas.ErrNotFound) {
		t.Fatalf("expired artifact: %v", err)
	}
}

type retentionCommitHook struct {
	store.Store
	afterCommit func()
}

func (db *retentionCommitHook) Update(ctx context.Context, apply func(store.Tx) error) error {
	err := db.Store.Update(ctx, apply)
	if err == nil && db.afterCommit != nil {
		after := db.afterCommit
		db.afterCommit = nil
		after()
	}
	return err
}

func TestSweepRechecksReferencesAfterExpiryRequest(t *testing.T) {
	ctx := t.Context()
	objects := unwrap(cas.NewLocal(cas.LocalConfig{Root: t.TempDir()}))(t)
	db := &retentionCommitHook{Store: retentionLedger(t)}
	f := casFixture(t, db, objects)
	a := unwrap(objects.Put(ctx, domain.ArtifactLog, 1, "", []byte("late Ask")))(t)
	d := f.create()
	run := f.start(d, domain.RunWorker)
	req := receipt(run, a)
	req.DeliverySHA256 = nil
	unwrap(f.svc.RecordReceipt(ctx, actorFor(run), req))(t)
	f.steer(f.dossier(d.ID), domain.SteerCancel, domain.SteerPayload{})
	other := f.create()
	f.clock.at = f.clock.at.Add(cas.RetentionLogs)
	var ask domain.Ask
	db.afterCommit = func() {
		ask = unwrap(f.svc.OpenAsk(ctx, owner, AskRequest{Kind: domain.AskProductTradeoff,
			DossierIDs: []domain.ID{other.ID}, Question: "Review " + a.CASRef,
		}))(t)
	}
	check(t, sweepRetention(ctx, f))
	unwrap(objects.Stat(ctx, a.SHA256))(t)
	unwrap(f.svc.WithdrawAsk(ctx, owner, ask.ID))(t)
	check(t, sweepRetention(ctx, f))
	if _, err := objects.Stat(ctx, a.SHA256); !errors.Is(err, cas.ErrNotFound) {
		t.Fatalf("expiry after Ask is withdrawn: %v", err)
	}
}

// sweepRetention runs a sweep with the hourly retention gate open, so tests can
// probe exact expiry boundaries within one hour.
func sweepRetention(ctx context.Context, f *fixture) error {
	f.svc.(*service).retentionHour.Store(-1)
	return f.svc.Sweep(ctx)
}
