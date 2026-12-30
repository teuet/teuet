package kernel

import (
	"context"
	"errors"
	"fmt"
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
	open := deliver(shared)
	confirmed := deliver(judged)
	verdictOnly := deliver()
	proposalDossier := deliver(keptByProposal)
	keptByRun := put(domain.ArtifactLog, "proposal run evidence")
	keptByDiff := put(domain.ArtifactLog, "proposal diff evidence")
	keptByFinding := put(domain.ArtifactLog, "finding event reference")
	keptBySample := put(domain.ArtifactLog, "sample evidence")
	keptByAttempt := put(domain.ArtifactLog, "attempt evidence")
	keptByDelivery := put(domain.ArtifactLog, "delivery evidence")
	proposer := f.start(f.create(), domain.RunWorker)
	unwrap(f.svc.AddEvalCase(ctx, owner, AddEvalCaseRequest{
		DossierID: cancelled.ID, Category: domain.EvalCategoryExecutionDefect, Source: domain.EvalSourceEscapedDefect,
		Description: "Retain the evaluation trace", EvidenceRefs: []string{keptByEval.CASRef},
	}))(t)
	check(t, db.Update(ctx, func(tx store.Tx) error {
		p := domain.Proposal{ID: "prior-proposal", Track: domain.TrackPolicyPack, Layer: domain.LayerPolicy,
			LadderRung: domain.LadderProbe, Title: "Prior proposal", NamedFailures: []domain.ID{proposalDossier.ID},
			CreatedBy: owner, State: domain.ProposalExpired, CreatedAt: start, UpdatedAt: start, ExpiresAt: start.Add(time.Hour),
			ProposerRunID: &proposer.ID, Diff: domain.PolicyDiff{Reason: keptByDiff.CASRef}}
		if err := tx.InsertProposal(ctx, p, domain.AuditRow{EventID: "prior-proposal-created", Kind: domain.EventProposalCreated,
			EntityKind: domain.EntityProposal, EntityID: p.ID, Actor: owner, At: start}); err != nil {
			return err
		}
		v := domain.GenomeVersion{Track: domain.TrackPolicyPack, Version: 2, Label: "prior-pack",
			SHA256: domain.SHA256Hex([]byte("prior-pack")), CreatedBy: owner, CreatedAt: start, DiffJSON: `"` + keptByGenome.CASRef + `"`, PayloadJSON: `{}`}
		return tx.InsertGenomeVersion(ctx, v, domain.AuditRow{EventID: "prior-pack-promoted", Kind: domain.EventPolicyPromoted,
			EntityKind: domain.EntityGenome, EntityID: domain.ID(v.Label), Actor: owner, At: start})
	}))
	check(t, db.Update(ctx, func(tx store.Tx) error {
		c := command{s: f.svc.(*service), ctx: ctx, tx: tx, actor: l0, at: start}
		for _, a := range []domain.Artifact{keptByRun, keptByDiff, keptByFinding, keptBySample, keptByAttempt, keptByDelivery} {
			if err := tx.InsertArtifact(ctx, a, c.event(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(a.SHA256), nil)); err != nil {
				return err
			}
		}
		runRef := c.event(domain.EventRunCompleted, domain.EntityRun, proposer.ID, nil)
		runRef.Detail.ArtifactHashes = []domain.Hash{keptByRun.SHA256}
		if err := tx.AppendEvent(ctx, runRef); err != nil {
			return err
		}
		findingRef := c.event(domain.EventDefectReported, domain.EntityDossier, cancelled.ID, nil)
		findingRef.Detail.ArtifactHashes = []domain.Hash{keptByFinding.SHA256}
		if err := tx.AppendEvent(ctx, findingRef); err != nil {
			return err
		}
		finding := claimOn(open, "retention-finding", proposer.ID, domain.SeverityP2, start)
		finding.EvidenceRefs = []string{string(findingRef.EventID)}
		finding.EvidenceHash = domain.EvidenceSetHash(finding.EvidenceRefs)
		finding.DedupeKey = domain.FindingDedupeKey(open.ID, finding.Category, finding.EvidenceHash)
		if err := tx.InsertAuditFinding(ctx, finding, c.event(domain.EventFindingOpened, domain.EntityFinding, finding.ID, &open.ID)); err != nil {
			return err
		}
		sample := domain.BlindSample{ID: "retention-sample", WeekKey: "2030-W01", DossierID: open.ID,
			State: domain.BlindSampleOpen, SelectedAt: start, EvidenceRefs: []string{keptBySample.CASRef}}
		if err := tx.InsertBlindSample(ctx, sample, c.event(domain.EventBlindSampleSelected, domain.EntityBlindSample, sample.ID, &open.ID)); err != nil {
			return err
		}
		next := open
		delivery := *open.Delivery
		delivery.ArtifactSHA256 = keptByDelivery.SHA256
		next.Delivery = &delivery
		next.Attempts = append(append([]domain.Attempt(nil), open.Attempts...), domain.Attempt{RootCauseRef: keptByAttempt.CASRef})
		_, err := c.save(open, next, domain.EventDossierStateChanged, domain.EventDetail{})
		return err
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
	for _, a := range []domain.Artifact{shared, unjudged, keptByEval, keptByProposal, keptByGenome,
		keptByRun, keptByDiff, keptByFinding, keptBySample, keptByAttempt, keptByDelivery} {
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
		row.Event.Position = audit[len(aged)+i].Position // an outbox row has a cursor instead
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
	afterWrite  int
}

func (db *retentionCommitHook) Update(ctx context.Context, apply func(store.Tx) error) error {
	err := db.Store.Update(ctx, apply)
	if err == nil && db.afterCommit != nil {
		db.afterWrite--
		if db.afterWrite > 0 {
			return nil
		}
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
	db.afterWrite = 3 // Housekeeping, outbox pruning, then the durable expiry request.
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

func (tx *testTx) ArtifactAuditCursor(context.Context) (int64, error) {
	return int64(len(tx.events)), nil
}

func (tx *testTx) ArtifactAudit(_ context.Context, after *int64) ([]store.ArtifactAuditRow, error) {
	var rows []store.ArtifactAuditRow
	start := int64(0)
	if after != nil {
		start = *after
	}
	for i, ev := range tx.events[start:] {
		row := store.ArtifactAuditRow{
			Cursor: start + int64(i) + 1, EventID: ev.EventID, Kind: ev.Kind, EntityKind: ev.EntityKind,
			EntityID: ev.EntityID, DossierID: ev.DossierID, DossierRev: ev.DossierRev, At: ev.At, Hashes: ev.Detail.ArtifactHashes,
		}
		if ev.DossierRev != nil {
			for _, change := range ev.Detail.Changes {
				row.Terminal = row.Terminal || (change.Field == "state" && (string(change.After) == `"cancelled"` || string(change.After) == `"confirmed"`))
			}
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func (tx *testTx) GenomeVersionByLabel(_ context.Context, label string) (domain.GenomeVersion, error) {
	for _, v := range tx.genomes {
		if v.Label == label {
			return v, nil
		}
	}
	return domain.GenomeVersion{}, store.ErrNotFound
}

func (tx *testTx) Proposal(_ context.Context, id domain.ID) (domain.Proposal, error) {
	for _, v := range tx.proposals {
		if v.ID == id {
			return v, nil
		}
	}
	return domain.Proposal{}, store.ErrNotFound
}

func (tx *testTx) EvalCase(_ context.Context, id domain.ID) (domain.EvalCase, error) {
	for _, v := range tx.evalCases {
		if v.ID == id {
			return v, nil
		}
	}
	return domain.EvalCase{}, store.ErrNotFound
}

func (tx *testTx) BlindSample(_ context.Context, id domain.ID) (domain.BlindSample, error) {
	for _, v := range tx.blindSamples {
		if v.ID == id {
			return v, nil
		}
	}
	return domain.BlindSample{}, store.ErrNotFound
}

type retentionReadHook struct {
	store.Store
	afterRead                   func()
	fullReads                   int
	lockedRows, lockedArtifacts int
}

type retentionReader struct {
	store.Reader
	hook   *retentionReadHook
	locked bool
}

func (r retentionReader) ArtifactAudit(ctx context.Context, after *int64) ([]store.ArtifactAuditRow, error) {
	rows, err := r.Reader.ArtifactAudit(ctx, after)
	if after == nil {
		r.hook.fullReads++
		if err == nil && r.hook.afterRead != nil {
			if r.locked {
				return nil, errors.New("full expiry read reserved the writer")
			}
			r.hook.afterRead()
		}
	}
	if r.locked {
		r.hook.lockedRows += len(rows)
	}
	return rows, err
}

type retentionWriter struct {
	store.Tx
	reader      retentionReader
	readingTail bool
}

func (tx *retentionWriter) ArtifactAudit(ctx context.Context, after *int64) ([]store.ArtifactAuditRow, error) {
	tx.readingTail = true
	return tx.reader.ArtifactAudit(ctx, after)
}

func (tx *retentionWriter) Artifact(ctx context.Context, hash domain.Hash) (domain.Artifact, error) {
	if tx.readingTail {
		tx.reader.hook.lockedArtifacts++
	}
	return tx.Tx.Artifact(ctx, hash)
}

func (db *retentionReadHook) View(ctx context.Context, read func(store.Reader) error) error {
	return db.Store.View(ctx, func(r store.Reader) error {
		return read(retentionReader{Reader: r, hook: db})
	})
}

func (db *retentionReadHook) Update(ctx context.Context, write func(store.Tx) error) error {
	return db.Store.Update(ctx, func(tx store.Tx) error {
		return write(&retentionWriter{Tx: tx, reader: retentionReader{Reader: tx, hook: db, locked: true}})
	})
}

func TestSweepArtifactExpiryReadsOnlyAuditTail(t *testing.T) {
	for _, history := range []int{32, 64} {
		t.Run(fmt.Sprint(history), func(t *testing.T) {
			ctx := t.Context()
			db := &retentionReadHook{Store: retentionLedger(t)}
			objects := unwrap(cas.NewLocal(cas.LocalConfig{Root: t.TempDir()}))(t)
			f := casFixture(t, db, objects)
			aged := f.create()
			open := f.create()
			run := f.start(aged, domain.RunWorker)
			kept := unwrap(objects.Put(ctx, domain.ArtifactLog, 1, "", []byte("kept by the audit tail")))(t)
			expired := unwrap(objects.Put(ctx, domain.ArtifactLog, 1, "", []byte("expires this round")))(t)
			req := receipt(run, kept)
			req.Artifacts = append(req.Artifacts, expired)
			req.DeliverySHA256 = nil
			unwrap(f.svc.RecordReceipt(ctx, actorFor(run), req))(t)
			f.steer(f.dossier(aged.ID), domain.SteerCancel, domain.SteerPayload{})
			appendAudit := func(n int, dossier *domain.ID, hashes ...domain.Hash) {
				t.Helper()
				check(t, db.Store.Update(ctx, func(tx store.Tx) error {
					for range n {
						row := domain.AuditRow{EventID: f.ids.NewID(), Kind: domain.EventDefectReported,
							EntityKind: domain.EntityDossier, EntityID: open.ID, DossierID: dossier, Actor: owner, At: f.clock.at}
						row.Detail.ArtifactHashes = hashes
						if err := tx.AppendEvent(ctx, row); err != nil {
							return err
						}
					}
					return nil
				}))
			}
			appendAudit(history, nil)
			f.clock.at = f.clock.at.Add(cas.RetentionLogs)
			db.afterRead = func() {
				// A writer commits after every full read. A restart on any new
				// audit row would keep reading and never reach deletion.
				if db.fullReads > 1 {
					t.Fatal("expiry restarted its full read")
				}
				appendAudit(1, &open.ID, kept.SHA256)
			}
			check(t, sweepRetention(ctx, f))
			check(t, f.svc.Sweep(ctx))
			equal(t, "full reads this hour", db.fullReads, 1)
			equal(t, "locked audit rows (new reference and expiry request)", db.lockedRows, 2)
			equal(t, "locked artifact rows", db.lockedArtifacts, 0)
			unwrap(objects.Stat(ctx, kept.SHA256))(t)
			if _, err := objects.Stat(ctx, expired.SHA256); !errors.Is(err, cas.ErrNotFound) {
				t.Fatalf("expiry result: %v", err)
			}
		})
	}
}
