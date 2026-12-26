package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/broker"
	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
)

// --- Deterministic in-test fakes for sibling lane interfaces ---

type recordingBroker struct {
	broker.Broker
	calls *[]string
}

func (b recordingBroker) Snapshot(pools []domain.PoolSnapshot, now time.Time) []domain.PoolSnapshot {
	*b.calls = append(*b.calls, "probes")
	return b.Broker.Snapshot(pools, now)
}

type fakeDispatch struct {
	ids       domain.IDGenerator
	calls     *[]string
	enqueued  []domain.ID
	enqueueFn func(context.Context, store.Tx, dispatch.EnqueueRequest) (dispatch.EnqueueResult, error)
	pullFn    func(context.Context, store.Tx, dispatch.PullRequest) (dispatch.PullResult, error)
}

func TestEnqueuePassesAssignedRunKind(t *testing.T) {
	f := newFleetFixture(t)
	d := unwrap(f.svc.CreateDossier(t.Context(), owner, f.draft()))(t)
	f.dispatch.enqueueFn = func(_ context.Context, _ store.Tx, req dispatch.EnqueueRequest) (dispatch.EnqueueResult, error) {
		if got := req.Kind; got != domain.KindItem {
			t.Fatalf("dispatch request has kind %v, want %q", got, domain.KindItem)
		}
		return dispatch.EnqueueResult{Queued: true}, nil
	}
	c := command{s: f.svc.(*service), ctx: t.Context(), tx: &f.db.tx, actor: l0, at: f.clock.at}
	if queued, err := c.tryEnqueue(d, domain.RunWorker, nil, domain.RunFromScheduled, nil); err != nil || !queued {
		t.Fatalf("worker enqueue = %v, %v", queued, err)
	}
}

func processorEvent(ids domain.IDGenerator, kind domain.EventKind, entity domain.EntityKind, id domain.ID, dossierID *domain.ID, at time.Time) domain.AuditRow {
	return domain.AuditRow{
		EventID: ids.NewID(), Kind: kind, EntityKind: entity, EntityID: id, DossierID: dossierID, Actor: l0, At: at,
	}
}

func (d *fakeDispatch) insertRun(ctx context.Context, tx store.Tx, run domain.Run) error {
	ev := processorEvent(d.ids, domain.EventRunQueued, domain.EntityRun, run.ID, run.DossierID, run.QueuedAt)
	if run.FailoverFrom != nil {
		ev.Kind = domain.EventRunFailover
		ev.Detail.RelatedIDs = []domain.ID{*run.FailoverFrom}
		ev.Detail.ReasonCode = "failover"
	}
	return tx.InsertRun(ctx, run, ev)
}

func (d *fakeDispatch) Enqueue(ctx context.Context, tx store.Tx, req dispatch.EnqueueRequest) (dispatch.EnqueueResult, error) {
	if d.calls != nil {
		*d.calls = append(*d.calls, "enqueue")
	}
	d.enqueued = append(d.enqueued, req.DossierID)
	if d.enqueueFn != nil {
		return d.enqueueFn(ctx, tx, req)
	}
	dos, err := tx.Dossier(ctx, req.DossierID)
	if err != nil {
		return dispatch.EnqueueResult{}, err
	}
	runs, err := tx.Runs(ctx, &dos.ID)
	if err != nil {
		return dispatch.EnqueueResult{}, err
	}
	for _, run := range runs {
		if run.Role == req.Role && run.IntentRev == dos.Intent.Rev &&
			run.EndedAt == nil {
			return dispatch.EnqueueResult{}, nil
		}
	}
	prov := req.Provenance
	run := domain.Run{
		ID:             d.ids.NewID(),
		DossierID:      &dos.ID,
		Role:           req.Role,
		Runtime:        "fake",
		LeaseEpoch:     0,
		RouterStateVer: dispatch.RouterStateVer,
		PolicyPackVer:  dos.PolicyPackVer,
		IntentRev:      dos.Intent.Rev,
		ReservedCost:   1.0,
		LowestEffort:   req.LowestEffort,
		QueuedAt:       req.Now,
		FailoverFrom:   req.FailoverFrom,
		Provenance:     &prov,
	}
	if err := d.insertRun(ctx, tx, run); err != nil {
		return dispatch.EnqueueResult{}, err
	}
	return dispatch.EnqueueResult{Queued: true, Run: &run}, nil
}

func (d *fakeDispatch) Waits(ctx context.Context, r store.Reader, req dispatch.PullRequest) (map[domain.ID]domain.DossierWait, error) {
	return dispatch.New(d.ids).Waits(ctx, r, req)
}

func (d *fakeDispatch) Pull(ctx context.Context, tx store.Tx, req dispatch.PullRequest) (dispatch.PullResult, error) {
	if d.pullFn != nil {
		return d.pullFn(ctx, tx, req)
	}
	runs, err := tx.Runs(ctx, nil)
	if err != nil {
		return dispatch.PullResult{}, err
	}
	for _, r := range runs {
		if r.EndedAt == nil && r.LeaseEpoch == 0 && r.NodeID == "" {
			leased := r
			leased.NodeID = req.NodeID
			leased.LeaseEpoch = 1
			nonce := string(d.ids.NewID())
			leased.LeaseNonceHash = dispatch.LeaseNonceHash(nonce)
			exp := req.Now.Add(dispatch.LeaseTTL)
			leased.LeaseExpiresAt = &exp
			ev := processorEvent(d.ids, domain.EventRunLeased, domain.EntityRun, leased.ID, leased.DossierID, req.Now)
			ev.Detail.RelatedIDs = []domain.ID{req.NodeID}
			var reviewArtifact domain.Hash
			if r.DossierID != nil {
				dos, err := tx.Dossier(ctx, *r.DossierID)
				if err != nil {
					return dispatch.PullResult{}, err
				}
				if dos.Delivery != nil {
					ev.Detail.ArtifactHashes = []domain.Hash{dos.Delivery.ArtifactSHA256}
					if r.Role == domain.RunReviewer {
						reviewArtifact = dos.Delivery.ArtifactSHA256
					}
				}
			}
			if err := tx.UpdateRun(ctx, r.LeaseEpoch, leased, ev); err != nil {
				return dispatch.PullResult{}, err
			}
			var claims []domain.PathClaim
			if r.DossierID != nil {
				dos, err := tx.Dossier(ctx, *r.DossierID)
				if err != nil {
					return dispatch.PullResult{}, err
				}
				for _, target := range dos.RepoTargets {
					claim := domain.PathClaim{
						ID:        d.ids.NewID(),
						RepoID:    target.RepoID,
						DossierID: dos.ID,
						RunID:     r.ID,
						Paths:     slices.Clone(target.PathsHint),
						ClaimedAt: req.Now,
					}
					ev := processorEvent(d.ids, domain.EventPathClaimed, domain.EntityPathClaim, claim.ID, &dos.ID, req.Now)
					ev.Detail.RelatedIDs = []domain.ID{claim.RepoID, claim.RunID}
					if err := tx.InsertPathClaim(ctx, claim, ev); err != nil {
						return dispatch.PullResult{}, err
					}
					claims = append(claims, claim)
				}
			}
			return dispatch.PullResult{Leased: true, Run: &leased, LeaseNonce: nonce, Brief: "default deterministic brief", PathClaims: claims, ReviewArtifact: reviewArtifact}, nil
		}
	}
	return dispatch.PullResult{Leased: false}, nil
}

func (d *fakeDispatch) HeartbeatExpiry(ctx context.Context, tx store.Tx, pools []domain.PoolSnapshot, now time.Time) ([]dispatch.ExpiryResult, error) {
	if d.calls != nil {
		*d.calls = append(*d.calls, "expiry")
	}
	runs, err := tx.Runs(ctx, nil)
	if err != nil {
		return nil, err
	}
	var out []dispatch.ExpiryResult
	for _, r := range runs {
		if r.EndedAt != nil || r.LeaseExpiresAt == nil || now.Before(*r.LeaseExpiresAt) {
			continue
		}
		lost := r
		lost.LeaseEpoch++
		outcome := domain.RunLeaseLost
		lost.Outcome = &outcome
		ended := now
		lost.EndedAt = &ended
		ev := processorEvent(d.ids, domain.EventRunLeaseLost, domain.EntityRun, lost.ID, lost.DossierID, now)
		ev.Detail.RelatedIDs = []domain.ID{r.NodeID}
		if err := tx.UpdateRun(ctx, r.LeaseEpoch, lost, ev); err != nil {
			return nil, err
		}
		claims, err := tx.PathClaims(ctx, nil)
		if err != nil {
			return nil, err
		}
		for _, claim := range claims {
			if claim.RunID == lost.ID && claim.ReleasedAt == nil {
				ev := processorEvent(d.ids, domain.EventPathReleased, domain.EntityPathClaim, claim.ID, &claim.DossierID, now)
				ev.Detail.ReasonCode = "lease_lost"
				if err := tx.ReleasePathClaim(ctx, claim.ID, now, ev); err != nil {
					return nil, err
				}
			}
		}
		fc := domain.FailureEnvironment
		attempt := domain.Attempt{
			IntentRev:           r.IntentRev,
			RunIDs:              []domain.ID{r.ID},
			Verification:        domain.Verification{Result: domain.VerificationFail, EvidenceRefs: []string{}},
			FailureClass:        &fc,
			LearnedHypothesis:   "lease expired",
			CountsAgainstBudget: false,
			RouterStateVer:      r.RouterStateVer,
			PolicyPackVer:       r.PolicyPackVer,
			DecidedBy:           l0,
		}
		var requeued *domain.Run
		if r.DossierID != nil {
			prov := domain.RunFromScheduled
			nr := domain.Run{
				ID:             d.ids.NewID(),
				DossierID:      r.DossierID,
				Role:           r.Role,
				Runtime:        r.Runtime,
				LeaseEpoch:     0,
				RouterStateVer: dispatch.RouterStateVer,
				PolicyPackVer:  r.PolicyPackVer,
				IntentRev:      r.IntentRev,
				ReservedCost:   r.ReservedCost,
				QueuedAt:       now,
				Provenance:     &prov,
			}
			if err := d.insertRun(ctx, tx, nr); err != nil {
				return nil, err
			}
			requeued = &nr
		}
		out = append(out, dispatch.ExpiryResult{LostRun: lost, Attempt: attempt, RequeuedRun: requeued})
	}
	return out, nil
}

func (d *fakeDispatch) ReapUnleasableQueuedRuns(context.Context, store.Tx, []domain.PoolSnapshot, time.Time) ([]dispatch.Unleasable, error) {
	return nil, nil
}

func (d *fakeDispatch) ClassifyKernelFailure(ctx context.Context, tx store.Tx, req dispatch.KernelFailureRequest) (dispatch.KernelFailureResult, error) {
	fc := domain.FailureEnvironment
	var openPool *domain.ID
	if req.ErrorClass == "quota" || req.ErrorClass == "auth" {
		fc = domain.FailureQuota
		if req.Run.PoolID != "" {
			pid := req.Run.PoolID
			openPool = &pid
		}
	}
	prov := domain.RunFromScheduled
	from := req.Run.ID
	requeued := domain.Run{
		ID:             d.ids.NewID(),
		DossierID:      &req.Dossier.ID,
		Role:           req.Run.Role,
		Runtime:        req.Run.Runtime,
		LeaseEpoch:     0,
		RouterStateVer: dispatch.RouterStateVer,
		PolicyPackVer:  req.Dossier.PolicyPackVer,
		IntentRev:      req.Dossier.Intent.Rev,
		ReservedCost:   req.Run.ReservedCost,
		QueuedAt:       req.Now,
		FailoverFrom:   &from,
		Provenance:     &prov,
	}
	if err := d.insertRun(ctx, tx, requeued); err != nil {
		return dispatch.KernelFailureResult{}, err
	}
	return dispatch.KernelFailureResult{
		Attempt: domain.Attempt{
			AttemptNo:           len(req.Dossier.Attempts) + 1,
			IntentRev:           req.Dossier.Intent.Rev,
			RunIDs:              []domain.ID{req.Run.ID},
			Verification:        domain.Verification{Result: domain.VerificationFail, EvidenceRefs: req.Evidence},
			FailureClass:        &fc,
			LearnedHypothesis:   req.Reason,
			CountsAgainstBudget: false,
			RouterStateVer:      req.Run.RouterStateVer,
			PolicyPackVer:       req.Dossier.PolicyPackVer,
			DecidedBy:           l0,
		},
		RequeuedRun: &requeued,
		OpenPoolID:  openPool,
	}, nil
}

type fakeCoord struct {
	coord.Waker
	calls         *[]string
	closeWindowFn func(context.Context, store.Tx, string, time.Time) (coord.CloseWindowResult, error)
}

func (c *fakeCoord) CloseWindow(ctx context.Context, tx store.Tx, _ cas.Store, shardKey string, now time.Time, _ func(...[]string) bool) (coord.CloseWindowResult, error) {
	if c.calls != nil {
		*c.calls = append(*c.calls, "coalesce")
	}
	if c.closeWindowFn != nil {
		return c.closeWindowFn(ctx, tx, shardKey, now)
	}
	return coord.CloseWindowResult{Deferred: true}, nil
}

func (c *fakeCoord) ApplyDecision(ctx context.Context, tx store.Tx, lifecycle coord.Lifecycle, run domain.Run, decision domain.CoordinatorDecision, now time.Time) (coord.ApplyResult, error) {
	d, err := tx.Dossier(ctx, decision.DossierID)
	if err != nil {
		return coord.ApplyResult{}, err
	}
	if d.Rev != decision.BaseRev {
		return coord.ApplyResult{Applied: false, StaleBaseRev: true, CurrentRev: d.Rev}, nil
	}
	saved, attempt, err := lifecycle.ApplyCoordinatorEffect(ctx, tx, run, d, decision, now)
	if err != nil {
		return coord.ApplyResult{}, err
	}
	return coord.ApplyResult{
		Applied:       true,
		CurrentRev:    saved.Rev,
		EscalatedToL3: decision.Decision == domain.CoordEscalateIntent,
		Attempt:       attempt,
	}, nil
}

type recordingInbox struct {
	inbox.Router
	calls *[]string
}

func (i recordingInbox) Timeouts(ctx context.Context, tx store.Tx, lifecycle inbox.Lifecycle, now time.Time) (inbox.TimeoutResult, error) {
	*i.calls = append(*i.calls, "timeouts")
	return i.Router.Timeouts(ctx, tx, lifecycle, now)
}

func (i recordingInbox) Digest(ctx context.Context, tx store.Tx, req inbox.DigestRequest) (inbox.DigestResult, error) {
	*i.calls = append(*i.calls, "digests")
	return i.Router.Digest(ctx, tx, req)
}

// --- Fleet test fixture ---

type fleetFixture struct {
	*fixture
	ids      *sequentialIDs
	dispatch *fakeDispatch
	coord    *fakeCoord
	calls    []string
	node     domain.Node
	nodeAct  domain.Principal
}

func newFleetFixture(t *testing.T) *fleetFixture {
	t.Helper()
	clock := &manualClock{at: time.Date(2030, 6, 1, 10, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	db := &testStore{}
	ff := &fleetFixture{ids: ids}
	ff.dispatch = &fakeDispatch{ids: ids, calls: &ff.calls}
	ff.coord = &fakeCoord{Waker: coord.New(ids), calls: &ff.calls}
	svc := New(db, clock, ids, Config{
		Broker:   recordingBroker{broker.New(ids), &ff.calls},
		Dispatch: ff.dispatch,
		Coord:    ff.coord,
		Inbox:    recordingInbox{inbox.New(ids), &ff.calls},
		Audit:    testutil.QuietAudit{Engine: audit.New(ids)},
	}, testSteer{ids: ids}, nil)
	ctx := t.Context()
	o := unwrap(svc.CreateObjective(ctx, owner, "Fleet Objective", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, o.ID, "Fleet KR"))(t)
	ff.fixture = &fixture{t: t, db: db, clock: clock, svc: svc, kr: kr}
	tokenHash := domain.SHA256Hex([]byte("secret-node-token-1"))
	ff.node = unwrap(svc.RegisterNode(ctx, owner, RegisterNodeRequest{
		ID:           "node-1",
		Owner:        owner.ID,
		TokenHash:    tokenHash,
		AcceptFrom:   []domain.ID{owner.ID},
		Repos:        []domain.ID{"repo-1"},
		Runtimes:     []string{"fake"},
		Capabilities: []string{"git"},
	}))(t)
	ff.nodeAct = domain.Principal{ID: ff.node.ID, Kind: domain.PrincipalNode}
	// The pinned pack: detail classes proceed, direction classes hold, irreversible effects are budgeted.
	pack := domain.PolicyPackPayload{Autonomy: domain.AutonomyPolicy{
		Envelope: domain.DelegatedEnvelope{IrreversibleActionBudget: domain.IrreversibleBudget{MaxActions: 50, WindowSeconds: 86400}},
		Taxonomy: map[domain.UncertaintyClass]bool{domain.UncertaintyDetailNaming: true, domain.UncertaintyDetailParameter: true},
	}}
	db.tx.genomes = map[domain.GenomeTrack]domain.GenomeVersion{
		domain.TrackPolicyPack: {Track: domain.TrackPolicyPack, Version: 1, Label: "phase1-v1", PayloadJSON: string(unwrap(json.Marshal(pack))(t))},
	}
	return ff
}

// deliver leaves the delivery to the reviewer that the test leases or replaces.
func (ff *fleetFixture) deliver(d domain.Dossier) domain.Dossier {
	ff.t.Helper()
	return DeliverForTest(ff.t, ff.backingStore(), ff.svc, d, ff.clock.at)
}

// smallDelivery stores the delivered d as a change small enough to need no reviewer, with its fail_on_base check passed.
func (ff *fleetFixture) smallDelivery(d domain.Dossier) domain.Dossier {
	ff.t.Helper()
	d.ComplexityTier = ptr(domain.ComplexityS)
	d.Intent.Acceptance = append(d.Intent.Acceptance, domain.Check{ID: "check-1", Kind: domain.CheckProbe, Required: true, Spec: "go test ./...", FailOnBase: true})
	put(&ff.db.tx.dossiers, d.ID, d)
	done := processorEvent(ff.ids, domain.EventRunCompleted, domain.EntityRun, "worker", &d.ID, ff.clock.at)
	done.Detail.ArtifactHashes = []domain.Hash{d.Delivery.ArtifactSHA256}
	done.Detail.Changes = []domain.FieldChange{{Field: dispatch.FileStatsField, After: json.RawMessage(`[{"path":"a.go","added":1}]`)}}
	check(ff.t, ff.db.tx.AppendEvent(ff.t.Context(), done))
	probe := domain.ProbeResult{
		ID: ff.ids.NewID(), DossierID: d.ID, IntentRev: d.Intent.Rev, DeliverySHA256: d.Delivery.ArtifactSHA256,
		CheckID: "check-1", RunID: "run-1", Result: domain.VerificationPass, RecordedAt: ff.clock.at,
	}
	ff.db.tx.probes = append(ff.db.tx.probes, probe)
	check(ff.t, ff.db.tx.AppendEvent(ff.t.Context(), processorEvent(ff.ids, domain.EventProbeRecorded, domain.EntityProbe, probe.ID, &d.ID, ff.clock.at)))
	return d
}

// repoDraft is a draft for an item that delivers commits to repo-1.
func (ff *fleetFixture) repoDraft() domain.DossierDraft {
	ff.t.Helper()
	ff.db.tx.repositories = []domain.Repository{{ID: "repo-1"}}
	draft := ff.draft()
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	return draft
}

// passReview leases the queued reviewer and approves its delivery.
func (ff *fleetFixture) passReview() {
	ff.t.Helper()
	pull := pullReviewFixtureRole(ff.t, ff, domain.RunReviewer)
	req := dispositionReceipt(ff.t, *pull.Run, pull.ReviewArtifact, domain.DecisionApprove)
	req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 "+string(pull.Run.ID))}
	unwrap(ff.svc.RecordReceipt(ff.t.Context(), ff.nodeAct, req))(ff.t)
}

// --- Tests ---

func TestFleetConfigDefaultsAndDossierCapabilities(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	draft := ff.draft()
	draft.MinModelTier = ptr(domain.TierHigh)
	draft.RequiredCapabilities = []string{"sandbox", "git", "git"}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	equal(t, "fleet policy pack default", d.PolicyPackVer, dispatch.PolicyPackVer)
	equal(t, "min model tier", *d.MinModelTier, domain.TierHigh)
	if !slices.Equal(d.RequiredCapabilities, []string{"git", "sandbox"}) {
		t.Fatalf("required capabilities = %v", d.RequiredCapabilities)
	}

	badTier := ff.draft()
	badTier.MinModelTier = ptr(domain.ModelTier("ultra"))
	_, err := ff.svc.CreateDossier(ctx, owner, badTier)
	equal(t, "invalid model tier rejected", errors.Is(err, ErrInvalid), true)

	badCap := ff.draft()
	badCap.RequiredCapabilities = []string{"git", "  "}
	_, err = ff.svc.CreateDossier(ctx, owner, badCap)
	equal(t, "blank capability rejected", errors.Is(err, ErrInvalid), true)
}

func TestSetRollingCapValidationAndAudit(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	l3 := domain.Principal{ID: "l3-1", Kind: domain.PrincipalL3}

	for _, tc := range []struct {
		name  string
		actor domain.Principal
		req   SetRollingCapRequest
		want  error
	}{
		{"non-human l3 forbidden", l3, SetRollingCapRequest{Scope: "team", DailyCapUSD: 50}, ErrForbidden},
		{"non-human node forbidden", ff.nodeAct, SetRollingCapRequest{Scope: "team", DailyCapUSD: 50}, ErrForbidden},
		{"zero cap invalid", owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: 0}, ErrInvalid},
		{"negative cap invalid", owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: -10}, ErrInvalid},
		{"NaN cap invalid", owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: math.NaN()}, ErrInvalid},
		{"Inf cap invalid", owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: math.Inf(1)}, ErrInvalid},
		{"negative run cap invalid", owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: 50, DefaultRunCap: ptr(-1.0)}, ErrInvalid},
		{"negative dossier cap invalid", owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: 50, DefaultDossierCap: ptr(-1.0)}, ErrInvalid},
		{"bad scope invalid", owner, SetRollingCapRequest{Scope: "org:1", DailyCapUSD: 50}, ErrInvalid},
		{"empty kr scope invalid", owner, SetRollingCapRequest{Scope: "kr:", DailyCapUSD: 50}, ErrInvalid},
		{"missing kr not found", owner, SetRollingCapRequest{Scope: "kr:missing", DailyCapUSD: 50}, store.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ff.svc.SetRollingCap(ctx, tc.actor, tc.req)
			equal(t, "error match", errors.Is(err, tc.want), true)
		})
	}

	// Default empty scope becomes "team".
	p1 := unwrap(ff.svc.SetRollingCap(ctx, owner, SetRollingCapRequest{
		DailyCapUSD: 100, DefaultRunCap: ptr(5.0), DefaultDossierCap: ptr(20.0),
	}))(t)
	equal(t, "default scope", p1.Scope, "team")
	equal(t, "daily cap", p1.DailyCapUSD, 100.0)
	equal(t, "run cap", *p1.DefaultRunCap, 5.0)
	equal(t, "dossier cap", *p1.DefaultDossierCap, 20.0)

	// KR-scoped cap succeeds for existing KR.
	p2 := unwrap(ff.svc.SetRollingCap(ctx, owner, SetRollingCapRequest{
		Scope: "kr:" + string(ff.kr.ID), DailyCapUSD: 40,
	}))(t)
	equal(t, "kr scope", p2.Scope, "kr:"+string(ff.kr.ID))
	rows := unwrap(ff.svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventBudgetSet}}))(t)
	equal(t, "two budget.set events", len(rows), 2)
}

func TestNodeRegistrationAuthentication(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()

	equal(t, "default quota sharing", ff.node.QuotaSharing, domain.QuotaOwnOnly)
	authed := unwrap(ff.svc.AuthenticateToken(ctx, ff.node.TokenHash))(t)
	equal(t, "authenticated node ID", authed.Principal.ID, ff.node.ID)

	_, err := ff.svc.AuthenticateToken(ctx, domain.Hash("not-a-sha256"))
	equal(t, "malformed hash rejected", errors.Is(err, ErrForbidden), true)

	_, err = ff.svc.AuthenticateToken(ctx, domain.SHA256Hex([]byte("unknown")))
	equal(t, "unknown hash rejected", errors.Is(err, ErrForbidden), true)

	// Duplicate token hash rejected.
	_, err = ff.svc.RegisterNode(ctx, owner, RegisterNodeRequest{
		ID: "node-dup", Owner: owner.ID, TokenHash: ff.node.TokenHash,
	})
	equal(t, "duplicate token hash conflict", errors.Is(err, store.ErrConflict), true)
}

func TestReportProbeCircuitAndAlertLifecycle(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	var pushed []string
	ff.svc.(*service).cfg.Notifier = func(_ context.Context, tier domain.InboxTier, text string) (bool, string, error) {
		pushed = append(pushed, string(tier)+":"+text)
		return true, "", nil
	}

	// Wrong node principal is forbidden.
	wrongNode := domain.Principal{ID: "node-other", Kind: domain.PrincipalNode}
	_, err := ff.svc.ReportProbe(ctx, wrongNode, ReportProbeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", OK: true,
	})
	equal(t, "wrong node forbidden", errors.Is(err, ErrForbidden), true)

	// The pool of another node is refused by name.
	bob := unwrap(ff.svc.RegisterNode(ctx, owner, RegisterNodeRequest{ID: "bob-node", TokenHash: domain.SHA256Hex([]byte("bob"))}))(t)
	bobPool := ReportProbeRequest{PoolID: "bob-pool", NodeID: bob.ID, Runtime: "fake", OK: true}
	unwrap(ff.svc.ReportProbe(ctx, domain.Principal{ID: bob.ID, Kind: domain.PrincipalNode}, bobPool))(t)
	bobPool.NodeID = ff.node.ID
	_, err = ff.svc.ReportProbe(ctx, ff.nodeAct, bobPool)
	if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), `pool "bob-pool" belongs to another node; use another home or pool_id`) {
		t.Errorf("pool of another node = %v", err)
	}

	// Healthy initial probe.
	snap := unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"m-mid"},
		OK: true, RemainingUnits: ptr(8), CapacityUnits: ptr(10),
	}))(t)
	equal(t, "pool closed", snap.Circuit, domain.CircuitClosed)
	equal(t, "remaining fraction", *snap.RemainingFraction.Value, 0.8)

	// Auth failure opens circuit ONCE and raises ONE P0 credential_invalid alert.
	snap = unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", OK: false, ErrorClass: "auth",
	}))(t)
	equal(t, "pool opened", snap.Circuit, domain.CircuitOpen)
	equal(t, "P0 notified", len(pushed), 1)

	// Repeated auth failure does not open a second circuit or duplicate alert.
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", OK: false, ErrorClass: "auth",
	}))(t)
	openedEvents := unwrap(ff.svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventPoolCircuitOpened}}))(t)
	equal(t, "single circuit opened event", len(openedEvents), 1)
	openAlerts := unwrap(ff.db.tx.Alerts(ctx, ptr(domain.AlertOpen)))(t)
	equal(t, "single open alert", len(openAlerts), 1)
	equal(t, "alert kind", openAlerts[0].Kind, domain.AlertCredentialInvalid)

	// Recovery probe closes circuit and resolves the alert.
	ff.clock.at = ff.clock.at.Add(10 * time.Minute)
	snap = unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", OK: true, RemainingUnits: ptr(10), CapacityUnits: ptr(10),
	}))(t)
	equal(t, "pool closed on recovery", snap.Circuit, domain.CircuitClosed)
	openAlerts = unwrap(ff.db.tx.Alerts(ctx, ptr(domain.AlertOpen)))(t)
	equal(t, "alert resolved", len(openAlerts), 0)
	closedEvents := unwrap(ff.svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventPoolCircuitClosed}}))(t)
	equal(t, "circuit closed event", len(closedEvents), 1)
}

func TestNotifierSeesOnlyCommittedAlerts(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	var sawCommitted bool
	var deliveries []domain.ID
	ff.svc.(*service).cfg.Notifier = func(delivery context.Context, _ domain.InboxTier, _ string) (bool, string, error) {
		alerts, err := ff.db.tx.Alerts(ctx, ptr(domain.AlertOpen))
		check(t, err)
		sawCommitted = len(alerts) == 1
		deliveries = append(deliveries, inbox.DeliveryID(delivery))
		return true, "", nil
	}
	ff.db.failOn = domain.EventInboxPushed
	_, err := ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", OK: false, ErrorClass: "auth",
	})
	check(t, err)
	equal(t, "notifier received committed alert", sawCommitted, true)
	ff.db.failOn = ""
	_, err = ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", OK: false, ErrorClass: "auth",
	})
	check(t, err)
	if len(deliveries) != 2 || deliveries[0] == "" || deliveries[0] != deliveries[1] {
		t.Fatalf("acknowledgement retry changed the delivery ID: %v", deliveries)
	}
}

func TestPullLeaseHeartbeatNonAuditAndRollback(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()

	draft := ff.repoDraft()
	draft.RepoTargets[0].PathsHint = []string{"internal/foo.go"}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)

	// Sweep enqueues a run.
	check(t, ff.svc.Sweep(ctx))

	// Inject outbox/event failure on EventRunLeased -> PullLease rolls back atomically (K3).
	ff.db.failOn = domain.EventRunLeased
	_, err := ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID})
	if err == nil {
		t.Fatal("expected injected lease grant failure")
	}
	equal(t, "dossier stays open on rollback", ff.dossier(d.ID).State, domain.DossierOpen)
	equal(t, "no path claims on rollback", len(ff.db.tx.pathClaims), 0)
	ff.db.failOn = ""

	// PullLease succeeds.
	pulled := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	equal(t, "leased", pulled.Leased, true)
	equal(t, "epoch granted", pulled.Run.LeaseEpoch, int64(1))
	equal(t, "lease ttl 120s", pulled.Run.LeaseExpiresAt.Sub(ff.clock.at), dispatch.LeaseTTL)
	equal(t, "path claim stored", len(pulled.PathClaims), 1)
	equal(t, "dossier transitioned to running", ff.dossier(d.ID).State, domain.DossierRunning)

	// Heartbeat extends lease on kernel clock without writing any audit or outbox rows (SPEC §8.3).
	beforeEvents := len(ff.db.tx.events)
	ff.clock.at = ff.clock.at.Add(30 * time.Second)
	unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{
		NodeID: ff.node.ID,
		Leases: []domain.LeaseHeartbeat{{RunID: pulled.Run.ID, LeaseEpoch: pulled.Run.LeaseEpoch}},
	}))(t)
	equal(t, "heartbeat writes zero audit rows", len(ff.db.tx.events), beforeEvents)
	gotRun := ff.db.tx.runs[pulled.Run.ID]
	equal(t, "lease extended by 120s on kernel clock", *gotRun.LeaseExpiresAt, utc(ff.clock.at).Add(dispatch.LeaseTTL))
	hb := ff.db.tx.heartbeats[ff.node.ID]
	equal(t, "node heartbeat recorded", hb.LastSeenAt, utc(ff.clock.at))

	// Non-matching node cannot heartbeat for another node.
	_, err = ff.svc.Heartbeat(ctx, owner, HeartbeatRequest{NodeID: ff.node.ID})
	equal(t, "human cannot send node heartbeat", errors.Is(err, ErrForbidden), true)
}

// TestPullLeaseReadsRetiredNodesOnce pins the per-transaction retiredNodes cache (requireActiveNode
// and currentPools -> activeNodePools both need it): on a 2-core host serving 10 polling node slots,
// PullLease's kind-filtered audit scan was the dominant CPU cost, run twice per pull before this cache.
func TestPullLeaseReadsRetiredNodesOnce(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()

	// A registered pool makes currentPools -> activeNodePools reach its own retiredNodes
	// read too, alongside requireActiveNode's, so the test actually exercises both call sites.
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-mid"}, OK: true,
	}))(t)

	draft := ff.draft()
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	check(t, ff.svc.Sweep(ctx))

	ff.db.tx.auditCalls = 0
	pulled := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	equal(t, "leased", pulled.Leased, true)
	equal(t, "dossier transitioned to running", ff.dossier(d.ID).State, domain.DossierRunning)
	equal(t, "retiredNodes read once per PullLease transaction", ff.db.tx.auditCalls, 1)
}

// TestNodeHeartbeatFreshToStale shows the K7 fresh -> stale transition on an injected clock
// (SPEC §1.3 K2, K7): a heartbeat within the lease TTL bound renders as current, the same
// heartbeat read again once the TTL has elapsed renders as measured but stale, not current.
func TestNodeHeartbeatFreshToStale(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID}))(t)
	heartbeatAt := utc(ff.clock.at)

	fresh := unwrap(ff.svc.Now(ctx, owner.ID))(t)
	node := (*fresh.Nodes.Value)[0]
	equal(t, "fresh heartbeat value present", *node.LastHeartbeat.Value, heartbeatAt)
	equal(t, "fresh heartbeat basis measured", *node.LastHeartbeat.Basis, domain.BasisMeasured)
	equal(t, "fresh heartbeat not stale", node.LastHeartbeat.Stale, false)
	equal(t, "fresh node healthy", node.Healthy, true)

	// Advance the kernel clock past the lease TTL (Appendix A: heartbeat 30s / lease TTL 120s)
	// without renewing the heartbeat: the same measurement is now older than its freshness bound.
	ff.clock.at = ff.clock.at.Add(dispatch.LeaseTTL + time.Second)

	stale := unwrap(ff.svc.Now(ctx, owner.ID))(t)
	node = (*stale.Nodes.Value)[0]
	equal(t, "stale heartbeat value still present", *node.LastHeartbeat.Value, heartbeatAt)
	equal(t, "stale heartbeat basis stays measured", *node.LastHeartbeat.Basis, domain.BasisMeasured)
	equal(t, "stale heartbeat flagged stale", node.LastHeartbeat.Stale, true)
	equal(t, "stale node unhealthy", node.Healthy, false)
}

// TestRepositoryScanStaleness shows a repo-scan reading goes stale once older than
// ScanStaleIntervals of the configured scan interval, and never goes stale without one.
func TestRepositoryScanStaleness(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	interval := time.Minute
	bounded := New(f.db, f.clock, &sequentialIDs{}, Config{ScanInterval: interval}, nil, nil)
	scannedAt := utc(f.clock.at)
	binding := domain.RefBinding{Ref: "refs/heads/main", SuspendedAt: &scannedAt, SuspendReason: "anchor changed"}
	f.db.tx.repositories = []domain.Repository{
		{ID: "repo-1", LastScanAt: &scannedAt, Bindings: []domain.RefBinding{binding}},
		{ID: "repo-2"},
	}
	stale := func(svc Service) bool {
		return unwrap(svc.Now(ctx, owner.ID))(t).Repositories.Value != nil && (*unwrap(svc.Now(ctx, owner.ID))(t).Repositories.Value)[0].LastSuccess.Stale
	}

	f.clock.at = scannedAt.Add(domain.ScanStaleIntervals * interval)
	equal(t, "at the bound is fresh", stale(bounded), false)
	f.clock.at = f.clock.at.Add(time.Second)
	equal(t, "past the bound is stale", stale(bounded), true)
	equal(t, "no interval never stale", stale(f.svc), false)

	now := unwrap(bounded.Now(ctx, owner.ID))(t)
	statuses := *now.Repositories.Value
	equal(t, "old scan value still present", *statuses[0].LastSuccess.Value, scannedAt)
	if !reflect.DeepEqual(statuses[0].SuspendedBindings, []domain.RefBinding{binding}) {
		t.Fatalf("suspended bindings = %+v, want %+v", statuses[0].SuspendedBindings, binding)
	}
	equal(t, "unscanned repository", statuses[1].LastSuccess.Unavailable, "no successful repository scan")
	efficiency := unwrap(bounded.EfficiencyView(ctx, domain.TimeRange{}))(t)
	if !reflect.DeepEqual(statuses, efficiency.Repositories) {
		t.Fatalf("Now repository statuses = %+v, Efficiency = %+v", statuses, efficiency.Repositories)
	}
}

func TestReceiptExpiresBeforeReclaim(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	d := unwrap(ff.svc.CreateDossier(ctx, owner, ff.draft()))(t)
	check(t, ff.svc.Sweep(ctx))
	pulled := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	ff.clock.at = *pulled.Run.LeaseExpiresAt
	commit := artifact(domain.ArtifactCommit, "expired work")
	_, err := ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: pulled.Run.ID, LeaseEpoch: pulled.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{commit}, DeliverySHA256: &commit.SHA256,
	})
	if !errors.Is(err, ErrStaleEpoch) {
		t.Fatalf("receipt at lease expiry = %v, want ErrStaleEpoch", err)
	}
	equal(t, "dossier state", ff.dossier(d.ID).State, domain.DossierRunning)
}

func TestCheckSideEffectAllGuardsAndFaultDrills(t *testing.T) {
	setupMerge := func(t *testing.T, batchRun bool) (*fleetFixture, domain.Dossier, domain.Run, CheckSideEffectRequest) {
		t.Helper()
		ff := newFleetFixture(t)
		ctx := t.Context()
		draft := ff.repoDraft()
		d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
		// Deliver via worker run so dossier is delivered.
		check(t, ff.svc.Sweep(ctx))
		pulled := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		req := receipt(*pulled.Run, artifact(domain.ArtifactCommit, "work"))
		req.Cost = ptr(1.0)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)
		d = ff.dossier(d.ID)
		reviewer := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t).Run
		equal(t, "reviewer role", reviewer.Role, domain.RunReviewer)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: reviewer.ID, LeaseEpoch: reviewer.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 reviewed")},
			Review:    &ReviewDisposition{ArtifactSHA256: d.Delivery.ArtifactSHA256, Decision: domain.DecisionApprove},
			Cost:      ptr(0.49), CostBasis: ptr(domain.BasisMeasured),
		}))(t)
		d = ff.dossier(d.ID)
		// Merge is reversible, so only a declared key decision (a required human check) holds it.
		d.Intent.Acceptance = append(d.Intent.Acceptance, domain.Check{ID: "human", Kind: domain.CheckHuman, Spec: "Approve the merge", Required: true})
		ff.db.tx.dossiers[d.ID] = d
		// Insert a leased merge run directly into store.
		exp := ff.clock.at.Add(dispatch.LeaseTTL)
		nonce := string(ff.ids.NewID())
		mergeRun := domain.Run{
			ID: ff.ids.NewID(), Role: domain.RunMerge, Runtime: "merge",
			NodeID: ff.node.ID, LeaseEpoch: 1, LeaseExpiresAt: &exp,
			LeaseNonceHash: dispatch.LeaseNonceHash(nonce),
			RouterStateVer: dispatch.RouterStateVer, PolicyPackVer: d.PolicyPackVer,
			IntentRev: d.Intent.Rev, QueuedAt: ff.clock.at,
		}
		if !batchRun {
			mergeRun.DossierID = &d.ID
		}
		put(&ff.db.tx.runs, mergeRun.ID, mergeRun)
		ev := processorEvent(ff.ids, domain.EventRunLeased, domain.EntityRun, mergeRun.ID, &d.ID, ff.clock.at)
		ev.Detail.ArtifactHashes = []domain.Hash{d.Delivery.ArtifactSHA256}
		check(t, ff.db.tx.AppendEvent(ctx, ev))
		check := CheckSideEffectRequest{
			OpID:       domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, "refs/heads/main"),
			DossierID:  d.ID,
			RunID:      mergeRun.ID,
			LeaseEpoch: mergeRun.LeaseEpoch,
			LeaseNonce: nonce,
			IntentRev:  d.Intent.Rev,
			Action:     domain.ActionMerge,
			Target:     "refs/heads/main",
		}
		return ff, d, mergeRun, check
	}

	t.Run("invalid merge target does not open authorization asks", func(t *testing.T) {
		ff, d, _, req := setupMerge(t, true)
		ctx := t.Context()
		ff.db.tx.repositories = []domain.Repository{{ID: "repo-1", Root: t.TempDir()}}
		for _, target := range []string{"refs/heads/unconfigured", "refs/heads/fleet/worker"} {
			req.Target = target
			req.OpID = domain.SideEffectOpID(d.ID, req.IntentRev, req.Action, target)
			res := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, req))(t)
			equal(t, "invalid target rejected", res.Allowed, false)
		}
		equal(t, "invalid targets opened no asks", len(unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)), 0)
	})

	workerDeploys := func(ff *fleetFixture, run domain.Run, req *CheckSideEffectRequest) {
		run.Role = domain.RunWorker
		ff.db.tx.runs[run.ID] = run
		req.Action, req.Target, req.Publish = domain.ActionDeploy, "release", nil
		req.OpID = domain.SideEffectOpID(req.DossierID, req.IntentRev, req.Action, req.Target)
	}

	// Table-driven guard rejections.
	for _, tc := range []struct {
		name    string
		prepare func(*fleetFixture, domain.Dossier, domain.Run, *CheckSideEffectRequest)
		reason  string
	}{
		{
			name: "stale lease epoch",
			prepare: func(_ *fleetFixture, _ domain.Dossier, _ domain.Run, req *CheckSideEffectRequest) {
				req.LeaseEpoch = 99
			},
			reason: "stale_lease_epoch",
		},
		{
			name: "run ended",
			prepare: func(ff *fleetFixture, _ domain.Dossier, run domain.Run, _ *CheckSideEffectRequest) {
				run.EndedAt = ptr(ff.clock.at)
				run.Outcome = ptr(domain.RunSucceeded)
				ff.db.tx.runs[run.ID] = run
			},
			reason: "run_ended",
		},
		{
			name: "lease expired",
			prepare: func(ff *fleetFixture, _ domain.Dossier, _ domain.Run, _ *CheckSideEffectRequest) {
				ff.clock.at = ff.clock.at.Add(dispatch.LeaseTTL)
			},
			reason: "lease_expired",
		},
		{
			name: "dossier parked",
			prepare: func(ff *fleetFixture, d domain.Dossier, run domain.Run, _ *CheckSideEffectRequest) {
				ff.steer(d, domain.SteerPark, domain.SteerPayload{Park: &domain.ParkReason{Text: "Hold"}})
				// Restore merge run active to isolate dossier_parked guard.
				ff.db.tx.runs[run.ID] = run
			},
			reason: "dossier_parked",
		},
		{
			name: "dossier cancelled",
			prepare: func(ff *fleetFixture, d domain.Dossier, run domain.Run, _ *CheckSideEffectRequest) {
				ff.steer(d, domain.SteerCancel, domain.SteerPayload{})
				ff.db.tx.runs[run.ID] = run
			},
			reason: "dossier_cancelled",
		},
		{
			name: "stale intent rev",
			prepare: func(_ *fleetFixture, d domain.Dossier, _ domain.Run, req *CheckSideEffectRequest) {
				req.IntentRev = d.Intent.Rev + 1
				req.OpID = domain.SideEffectOpID(d.ID, req.IntentRev, req.Action, req.Target)
			},
			reason: "stale_intent_rev",
		},
		{
			name: "paused KR shard",
			prepare: func(ff *fleetFixture, _ domain.Dossier, _ domain.Run, _ *CheckSideEffectRequest) {
				kr := ff.db.tx.krs[ff.kr.ID]
				kr.Paused = true
				ff.db.tx.krs[ff.kr.ID] = kr
			},
			reason: "shard_paused",
		},
		{
			name: "budget stopped when the dossier token cap is spent",
			prepare: func(ff *fleetFixture, d domain.Dossier, run domain.Run, req *CheckSideEffectRequest) {
				workerDeploys(ff, run, req) // a cap never holds a merge
				d.Budget.TokensCap = ptr(int64(0))
				ff.db.tx.dossiers[d.ID] = d
			},
			reason: "dossier_cap_reached",
		},
		{
			name: "budget stopped when the dossier wall-time cap is spent",
			prepare: func(ff *fleetFixture, d domain.Dossier, run domain.Run, req *CheckSideEffectRequest) {
				workerDeploys(ff, run, req) // a cap never holds a merge
				d.Budget.WallCap = ptr(time.Duration(0))
				ff.db.tx.dossiers[d.ID] = d
			},
			reason: "dossier_cap_reached",
		},
		{
			name: "irreversible without authorization",
			prepare: func(_ *fleetFixture, _ domain.Dossier, _ domain.Run, req *CheckSideEffectRequest) {
				req.Uncertainties = []domain.UncertaintyClass{domain.UncertaintyDirectionIntent}
			},
			reason: "authorization_required",
		},
		{
			name: "irreversible with denied authorization Ask",
			prepare: func(ff *fleetFixture, d domain.Dossier, _ domain.Run, req *CheckSideEffectRequest) {
				req.Uncertainties = []domain.UncertaintyClass{domain.UncertaintyDirectionIntent}
				ask := unwrap(ff.svc.OpenAsk(t.Context(), owner, AskRequest{
					Kind: domain.AskAuthorization, Addressee: owner.ID, DossierIDs: []domain.ID{d.ID},
					RootCauseKey: domain.AboutAuthorization.Key(string(req.OpID)),
					Question:     "Authorize deploy?", Options: []string{"approve", "deny"},
				}))(t)
				unwrap(ff.svc.AnswerAsk(t.Context(), owner, AskAnswer{AskID: ask.ID, Option: "deny"}))(t)
			},
			reason: "authorization_required",
		},
	} {
		// One gate guards a local and an external publication.
		for _, publishTo := range []string{"", "fake=example.invalid/alice/project:main"} {
			t.Run(tc.name+" "+publishTo, func(t *testing.T) {
				ff, d, run, req := setupMerge(t, false)
				if publishTo != "" {
					ff.db.tx.repositories = []domain.Repository{{ID: "repo-1", Targets: []domain.PublicationTarget{{Branch: "refs/heads/main", PublishTo: publishTo}}}}
					req.Target = "example.invalid/alice/project:main"
					req.OpID = domain.SideEffectOpID(d.ID, req.IntentRev, req.Action, req.Target)
				}
				tc.prepare(ff, d, run, &req)
				res := unwrap(ff.svc.CheckSideEffect(t.Context(), ff.nodeAct, req))(t)
				equal(t, "allowed", res.Allowed, false)
				equal(t, "reason", res.Reason, tc.reason)
				equal(t, "persisted state", res.SideEffect.State, domain.SideEffectFenceRejected)
				rows := unwrap(ff.svc.Audit(t.Context(), store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventSideEffectFenceRejected}}))(t)
				equal(t, "fence_rejected audit row", len(rows), 1)
				if tc.reason == authorizationRequired {
					w, _ := nowWait(t, ff.fixture, d.ID)
					if w.Detail == nil || w.Detail.Token == "" || w.Detail.Token != w.Detail.HeldPredicate {
						t.Fatalf("held wait detail = %+v", w.Detail)
					}
				}
			})
		}
	}

	t.Run("a bound repository refuses its local branch, also beside another repository", func(t *testing.T) {
		ff, d, _, req := setupMerge(t, false)
		ctx := t.Context()
		const external = "example.invalid/alice/project:main"
		ff.db.tx.repositories = []domain.Repository{{ID: "repo-1", Targets: []domain.PublicationTarget{{Branch: "refs/heads/main", PublishTo: "fake=" + external}}}, {ID: "repo-2"}}
		refused := func(target string) bool {
			req.Target, req.OpID = target, domain.SideEffectOpID(d.ID, req.IntentRev, req.Action, target)
			return unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, req))(t).Reason == "invalid_merge_target"
		}
		equal(t, "local branch refused", refused("refs/heads/main"), true)
		equal(t, "external target refused", refused(external), false)
		d.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}, {RepoID: "repo-2"}}
		put(&ff.db.tx.dossiers, d.ID, d)
		permit := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, req))(t)
		equal(t, "several repositories without a verifier run", permit.Reason, "delivery_checks_not_cleared")
		verifier := ff.insertVerifierRun(d)
		verifier.EndedAt, verifier.Outcome = &ff.clock.at, ptr(domain.RunSucceeded)
		put(&ff.db.tx.runs, verifier.ID, verifier)
		leased := processorEvent(ff.ids, domain.EventRunLeased, domain.EntityRun, verifier.ID, &d.ID, ff.clock.at)
		leased.Detail.ArtifactHashes = []domain.Hash{d.Delivery.ArtifactSHA256}
		check(t, ff.db.tx.AppendEvent(ctx, leased))
		equal(t, "external target of the first of several refused", refused(external), false)
		for _, target := range []string{"repo-1:refs/heads/main", "repo-1:" + external} {
			equal(t, "several repositories refuse "+target, refused(target), true)
		}
	})

	// Cost is observed, never a fence (SPEC §10.1): recorded spend past the dossier
	// cost cap and the team rolling cap does not block an authorized merge.
	t.Run("approved merge proceeds with spend past every dollar cap", func(t *testing.T) {
		ff, d, _, req := setupMerge(t, false)
		ctx := t.Context()
		d = ff.dossier(d.ID)
		d.Budget.CostCap = ptr(0.10)
		ff.db.tx.dossiers[d.ID] = d
		unwrap(ff.svc.SetRollingCap(ctx, owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: 0.10}))(t)
		ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
		ask := unwrap(ff.svc.OpenAsk(ctx, owner, AskRequest{
			Kind: domain.AskAuthorization, Addressee: owner.ID, DossierIDs: []domain.ID{d.ID},
			RootCauseKey: domain.AboutAuthorization.Key(string(req.OpID)),
			Question:     "Authorize merge?", Options: []string{"approve", "deny"},
		}))(t)
		unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: ask.ID, Option: "approve"}))(t)
		res := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, req))(t)
		if !res.Allowed {
			t.Fatalf("approved merge blocked: %s", res.Reason)
		}
	})

	t.Run("a required human check does not hold the reversible merge", func(t *testing.T) {
		ff, _, _, req := setupMerge(t, false)
		res := unwrap(ff.svc.CheckSideEffect(t.Context(), ff.nodeAct, req))(t)
		equal(t, "merge lands; the human verdict gates confirmation", res.Allowed, true)
	})

	t.Run("detail uncertainty proceeds, direction uncertainty holds and stays held", func(t *testing.T) {
		ff, _, _, req := setupMerge(t, false)
		req.Uncertainties = []domain.UncertaintyClass{domain.UncertaintyDetailNaming}
		equal(t, "accepted detail class", unwrap(ff.svc.CheckSideEffect(t.Context(), ff.nodeAct, req))(t).Allowed, true)
		ff, _, _, req = setupMerge(t, false)
		req.Uncertainties = []domain.UncertaintyClass{domain.UncertaintyDetailNaming, domain.UncertaintyDirectionScope}
		equal(t, "direction class holds", unwrap(ff.svc.CheckSideEffect(t.Context(), ff.nodeAct, req))(t).Reason, authorizationRequired)
		req.Uncertainties = nil
		equal(t, "declaration is recorded, not per-call", unwrap(ff.svc.CheckSideEffect(t.Context(), ff.nodeAct, req))(t).Reason, authorizationRequired)
		req.Uncertainties = []domain.UncertaintyClass{"bogus"}
		if _, err := ff.svc.CheckSideEffect(t.Context(), ff.nodeAct, req); err == nil {
			t.Fatal("unknown class accepted")
		}
	})

	t.Run("merge requires operation authorization regardless of client flag", func(t *testing.T) {
		ff, d, _, req := setupMerge(t, false)
		req.Uncertainties = []domain.UncertaintyClass{domain.UncertaintyDirectionIntent}
		ctx := t.Context()
		ask := unwrap(ff.svc.OpenAsk(ctx, owner, AskRequest{
			Kind: domain.AskAuthorization, Addressee: owner.ID, DossierIDs: []domain.ID{d.ID},
			Question: "Resume work?", Options: []string{"resume", "keep_parked"},
		}))(t)
		unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: ask.ID, Option: "resume"}))(t)
		res := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, req))(t)
		equal(t, "merge requires specific authorization", res.Reason, "authorization_required")
		equal(t, "merge denied", res.Allowed, false)
	})

	t.Run("merge authorization uses options and recovers verdict-only answers", func(t *testing.T) {
		ff, d, _, req := setupMerge(t, false)
		d.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
		ff.db.tx.dossiers[d.ID] = d
		ff.db.tx.repositories = []domain.Repository{{ID: "repo-1"}}
		req.Uncertainties = []domain.UncertaintyClass{domain.UncertaintyDirectionIntent}
		ctx := t.Context()
		asks := func() []domain.Ask { return unwrap(ff.db.tx.Asks(ctx, &d.ID))(t) }
		requestAuthorization := func() {
			res := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, req))(t)
			equal(t, "merge needs authorization", res.Reason, authorizationRequired)
		}
		requestAuthorization()
		requestAuthorization()
		equal(t, "one ask while open", len(asks()), 1)
		logged := unwrap(ff.db.tx.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventSideEffectFenceRejected}}))(t)
		last := logged[len(logged)-1].Detail.Decision
		if last == nil || last.Disposition.Kind != domain.DispositionHold || last.Facts.Reversibility == "" {
			t.Fatalf("held check must log its decision with the effect: %+v", last)
		}
		ask := asks()[0]
		v := verdict(d, "approve-authorization", domain.DecisionApprove)
		v.AskID = &ask.ID
		_, err := ff.svc.RecordVerdict(ctx, owner, v)
		wantCommand := "teuet ask answer --ask " + string(ask.ID) + " --option approve"
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), wantCommand) {
			t.Fatalf("verdict on authorization Ask = %v, want invalid with %q", err, wantCommand)
		}
		equal(t, "invalid verdict writes nothing beside the review", len(unwrap(ff.db.tx.Verdicts(ctx, d.ID))(t)), 1)
		equal(t, "ask remains open", asks()[0].State, domain.AskOpen)

		// Seed the answer stored by the old verdict path.
		v.AskID = nil
		vote := unwrap(ff.svc.RecordVerdict(ctx, owner, v))(t)
		_, err = ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: ask.ID, Option: "approve", VerdictID: &vote.ID})
		equal(t, "authorization answer cannot attach a verdict", errors.Is(err, ErrInvalid), true)
		ask.State, ask.AnswerVerdict, ask.ClosedAt = domain.AskAnswered, &vote.ID, ptr(ff.clock.at)
		ff.db.tx.asks[ask.ID] = ask
		ff.clock.at = ff.clock.at.Add(time.Second)
		check(t, ff.svc.Sweep(ctx))
		equal(t, "verdict-only answer gets a replacement", len(asks()), 2)
		replacement := asks()[1]
		equal(t, "replacement is open", replacement.State, domain.AskOpen)
		equal(t, "same operation", replacement.RootCauseKey, ask.RootCauseKey)

		unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: replacement.ID, Option: "deny"}))(t)
		check(t, ff.svc.Sweep(ctx))
		equal(t, "sweep respects explicit denial", len(asks()), 2)
		requestAuthorization()
		requestAuthorization()
		equal(t, "new fence attempt creates one fresh ask", len(asks()), 3)
		ff.clock.at = ff.clock.at.Add(time.Second)
		unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: asks()[2].ID, Option: "approve"}))(t)
		allowed := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, req))(t)
		equal(t, "option approval authorizes the merge", allowed.Allowed, true)
		equal(t, "effective approval needs no new ask", len(asks()), 3)
	})

	t.Run("timed-out merge authorization can be replaced", func(t *testing.T) {
		ff, d, _, req := setupMerge(t, false)
		req.Uncertainties = []domain.UncertaintyClass{domain.UncertaintyDirectionIntent}
		ctx := t.Context()
		deadline := ff.clock.at.Add(time.Second)
		ask := unwrap(ff.svc.OpenAsk(ctx, owner, AskRequest{
			Kind: domain.AskAuthorization, DossierIDs: []domain.ID{d.ID}, Deadline: &deadline,
			RootCauseKey: domain.AboutAuthorization.Key(string(req.OpID)),
			Question:     "Approve this merge?", Options: []string{"approve", "deny"},
		}))(t)
		ff.clock.at = deadline
		res := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, req))(t)
		equal(t, "expired ask gives no authorization", res.Reason, authorizationRequired)
		asks := func() []domain.Ask { return unwrap(ff.db.tx.Asks(ctx, &d.ID))(t) }
		equal(t, "still one ask before timeout sweep", len(asks()), 1)
		check(t, ff.svc.Sweep(ctx))
		equal(t, "original ask timed out", unwrap(ff.svc.Ask(ctx, ask.ID))(t).State, domain.AskTimedOut)
		unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, req))(t)
		equal(t, "new attempt opens a replacement", len(asks()), 2)
		unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: asks()[1].ID, Option: "approve"}))(t)
		equal(t, "only the owed human check remains", ff.dossier(d.ID).WaitingOn, domain.WaitHuman)
	})

	t.Run("stale check preserves the granted operation", func(t *testing.T) {
		ff, _, run, req := setupMerge(t, false)
		ctx := t.Context()
		first := unwrap(ff.svc.CheckSideEffect(ctx, owner, req))(t)
		equal(t, "human grants fence", first.Allowed, true)
		stale := req
		stale.LeaseEpoch++
		denied := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, stale))(t)
		equal(t, "stale fence denied", denied.Allowed, false)
		committed := unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, RecordSideEffectRequest{
			OpID: req.OpID, RunID: run.ID, LeaseEpoch: run.LeaseEpoch, LeaseNonce: req.LeaseNonce,
			State: domain.SideEffectCommitted,
		}))(t)
		equal(t, "valid grant can still commit", committed.State, domain.SideEffectCommitted)
	})

	t.Run("T5 prevents a leased merge from publishing rejected delivery", func(t *testing.T) {
		ff, d, _, req := setupMerge(t, false)
		ctx := t.Context()
		unwrap(ff.svc.RecordVerdict(ctx, owner, verdict(d, "reject-merge", domain.DecisionReject)))(t)
		equal(t, "T5 moved to running", ff.dossier(d.ID).State, domain.DossierRunning)
		res := unwrap(ff.svc.CheckSideEffect(ctx, owner, req))(t)
		equal(t, "rejected delivery cannot publish", res.Allowed, false)
	})

	t.Run("new dependency holds an existing merge lease", func(t *testing.T) {
		ff, d, _, req := setupMerge(t, false)
		ctx := t.Context()
		upstream := unwrap(ff.svc.CreateDossier(ctx, owner, ff.draft()))(t)
		waiting := unwrap(ff.svc.SetDependencies(ctx, owner, d.ID, d.Rev, domain.Order{After: []domain.ID{upstream.ID}}))(t)
		equal(t, "dependency holds delivery", waiting.WaitingOn, domain.WaitDeps)
		res := unwrap(ff.svc.CheckSideEffect(ctx, owner, req))(t)
		equal(t, "dependent merge denied", res.Allowed, false)
	})

	t.Run("fault drill stale-epoch side-effect block", func(t *testing.T) {
		ff, d, mergeRun, req := setupMerge(t, true)
		ctx := t.Context()
		// First check passes.
		first := unwrap(ff.svc.CheckSideEffect(ctx, owner, req))(t)
		equal(t, "initial check allowed", first.Allowed, true)
		equal(t, "state requested", first.SideEffect.State, domain.SideEffectRequested)

		// Second client parks dossier -> increments merge run epoch even though mergeRun.DossierID == nil.
		ff.steer(d, domain.SteerPark, domain.SteerPayload{Park: &domain.ParkReason{Text: "Stop merge"}})
		equal(t, "merge run epoch incremented", ff.db.tx.runs[mergeRun.ID].LeaseEpoch, mergeRun.LeaseEpoch+1)

		// Runner's pre-publish CheckSideEffect with old epoch is rejected and persisted durably.
		second := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, req))(t)
		equal(t, "second check blocked", second.Allowed, false)
		equal(t, "reason stale_lease_epoch", second.Reason, "stale_lease_epoch")
		equal(t, "granted operation retained for recovery", second.SideEffect.State, domain.SideEffectRequested)

		// Receipt with old epoch returns ErrStaleEpoch.
		_, err := ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: mergeRun.ID, LeaseEpoch: mergeRun.LeaseEpoch, Outcome: domain.RunSucceeded,
		})
		equal(t, "stale merge receipt rejected", errors.Is(err, ErrStaleEpoch), true)
	})

	// An answered irreversible authorization Ask allows the check (SPEC §4.4).
	t.Run("irreversible authorized", func(t *testing.T) {
		ff, d, _, req := setupMerge(t, false)
		ctx := t.Context()
		req.Action, req.Target = domain.ActionDeploy, "release"
		req.OpID = domain.SideEffectOpID(d.ID, d.Intent.Rev, req.Action, req.Target)

		req.Uncertainties = []domain.UncertaintyClass{domain.UncertaintyDirectionIntent}
		ask := unwrap(ff.svc.OpenAsk(ctx, owner, AskRequest{
			Kind: domain.AskAuthorization, Addressee: owner.ID, DossierIDs: []domain.ID{d.ID},
			RootCauseKey: domain.AboutAuthorization.Key(string(req.OpID)),
			Question:     "Authorize publish?", Options: []string{"approve", "deny"},
		}))(t)
		unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: ask.ID, Option: "approve"}))(t)

		res := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, req))(t)
		equal(t, "authorized irreversible allowed", res.Allowed, true)
	})

	// Outcome unknown opens irreversible_risk Ask, blocks further irreversible checks, and resolves cleanly.
	t.Run("record outcome_unknown and resolve", func(t *testing.T) {
		ff, d, mergeRun, req := setupMerge(t, false)
		ctx := t.Context()
		unwrap(ff.svc.CheckSideEffect(ctx, owner, req))(t)

		unknown := unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, RecordSideEffectRequest{
			OpID: req.OpID, RunID: mergeRun.ID, LeaseEpoch: mergeRun.LeaseEpoch, LeaseNonce: req.LeaseNonce,
			State: domain.SideEffectOutcomeUnknown, Reason: "push_timeout",
		}))(t)
		equal(t, "outcome_unknown state", unknown.State, domain.SideEffectOutcomeUnknown)
		asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
		equal(t, "irreversible_risk Ask opened", len(asks), 1)
		equal(t, "Ask kind", asks[0].Kind, domain.AskIrreversibleRisk)
		equal(t, "Ask timeout safe default", asks[0].TimeoutDefault, domain.TimeoutKeepWaiting)

		// Blind retry of same OpID is rejected.
		retry := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, req))(t)
		equal(t, "blind retry blocked", retry.Allowed, false)
		equal(t, "reason outcome_unknown", retry.Reason, "outcome_unknown")

		// Another irreversible side effect on the same dossier is also blocked (SPEC §8.6).
		otherReq := req
		otherReq.Action = domain.ActionDeploy
		otherReq.Target = "prod"
		otherReq.Uncertainties = []domain.UncertaintyClass{domain.UncertaintyDirectionIntent}
		otherReq.OpID = domain.SideEffectOpID(d.ID, d.Intent.Rev, otherReq.Action, otherReq.Target)
		blockedOther := unwrap(ff.svc.CheckSideEffect(ctx, owner, otherReq))(t)
		equal(t, "further irreversible blocked", blockedOther.Allowed, false)
		equal(t, "reason prior_outcome_unknown", blockedOther.Reason, "prior_outcome_unknown")

		_, err := ff.svc.ResolveSideEffect(ctx, domain.Principal{ID: "other-node", Kind: domain.PrincipalNode}, ResolveSideEffectRequest{
			OpID: req.OpID, State: domain.SideEffectFenceRejected,
		})
		if !errors.Is(err, ErrForbidden) {
			t.Fatalf("resolution by unrelated node = %v, want ErrForbidden", err)
		}

		// Resolve after querying target by OpID.
		resolved := unwrap(ff.svc.ResolveSideEffect(ctx, owner, ResolveSideEffectRequest{
			OpID: req.OpID, State: domain.SideEffectCommitted, ResultRef: "sha-published", Reason: "verified_on_target",
		}))(t)
		equal(t, "resolved committed", resolved.State, domain.SideEffectCommitted)
		equal(t, "result ref", resolved.ResultRef, "sha-published")
		equal(t, "outcome_unknown Ask withdrawn", unwrap(ff.svc.Ask(ctx, asks[0].ID))(t).State, domain.AskWithdrawn)
	})

	// N5: answering the irreversible_risk Ask directly must resolve the side effect too
	// (same path as `side-effect resolve`), not just record the answer and leave retry stuck.
	t.Run("answering the irreversible_risk ask resolves the side effect and allows retry", func(t *testing.T) {
		ff, d, mergeRun, req := setupMerge(t, false)
		ctx := t.Context()
		unwrap(ff.svc.CheckSideEffect(ctx, owner, req))(t)
		unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, RecordSideEffectRequest{
			OpID: req.OpID, RunID: mergeRun.ID, LeaseEpoch: mergeRun.LeaseEpoch, LeaseNonce: req.LeaseNonce,
			State: domain.SideEffectOutcomeUnknown, Reason: "push_timeout",
		}))(t)
		asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
		equal(t, "irreversible_risk Ask opened", len(asks), 1)

		answered := unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: asks[0].ID, Option: "resolved_not_applied"}))(t)
		equal(t, "ask recorded as answered", answered.State, domain.AskAnswered)
		equal(t, "answer option recorded", *answered.AnswerOption, "resolved_not_applied")

		se := unwrap(ff.db.tx.SideEffect(ctx, req.OpID))(t)
		equal(t, "side effect resolved fence_rejected", se.State, domain.SideEffectFenceRejected)

		retry := unwrap(ff.svc.CheckSideEffect(ctx, owner, req))(t)
		equal(t, "retry now allowed", retry.Allowed, true)
	})

	// M1: a deterministic, local merge-target resolution failure (no bound ref, no known
	// main branch) is a clean, readable rejection — not a raw error that nodeagent's
	// PushFastForward would otherwise have to guess is a lost receipt.
	t.Run("M1 unresolved merge target is a readable rejection, not a raw error", func(t *testing.T) {
		ff, d, mergeRun, req := setupMerge(t, true)
		req.Uncertainties = []domain.UncertaintyClass{domain.UncertaintyDirectionIntent}
		ctx := t.Context()
		root := t.TempDir()
		resolved, err := filepath.EvalSymlinks(root)
		if err != nil {
			t.Fatal(err)
		}
		ff.db.tx.repositories = []domain.Repository{{
			ID: "repo-1", Root: resolved, RefTips: []domain.GitTip{{Ref: "refs/heads/other", OID: strings.Repeat("a", 40)}},
		}}
		req.Publish = &MergeRefUpdate{RepoID: "repo-1", Root: root, OldOID: strings.Repeat("a", 40), NewOID: strings.Repeat("b", 40)}

		c := command{s: ff.svc.(*service), ctx: ctx, tx: &ff.db.tx, actor: owner, at: ff.clock.at}
		err = c.authorizePublish(d, mergeRun, req)
		if !errors.Is(err, merge.ErrPushRejected) {
			t.Fatalf("authorizePublish err = %v, want merge.ErrPushRejected", err)
		}

		authed := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, req))(t)
		equal(t, "authorize before attempting publication", authed.Reason, authorizationRequired)
		asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
		unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: asks[0].ID, Option: "approve"}))(t)
		res := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, req))(t)
		equal(t, "cleanly rejected, not allowed", res.Allowed, false)
		equal(t, "side effect fence_rejected, not stuck requested or outcome_unknown",
			res.SideEffect.State, domain.SideEffectFenceRejected)
		if res.Reason == "" || res.Reason == "outcome_unknown" {
			t.Fatalf("reason = %q, want a readable rejection", res.Reason)
		}
		asks = unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
		equal(t, "only the authorization Ask was opened", len(asks), 1)
	})

	// M1: when a merge run dies mid-flight and the retrying run's query confirms the op id
	// is genuinely absent from the target, the grant is released for a fresh attempt — it
	// must not be misclassified as outcome_unknown (which would force a needless human Ask
	// and starve every subsequent retry, since the same confirmed-absent result recurs).
	t.Run("publish authorizes by repo identity without reading the checkout", func(t *testing.T) {
		ff, d, mergeRun, req := setupMerge(t, true)
		req.Uncertainties = []domain.UncertaintyClass{domain.UncertaintyDirectionIntent}
		ctx := t.Context()
		// The merging node is remote: its checkout path does not exist on L0. L0 must
		// still authorize by repo identity and must never apply the ref itself.
		const remoteRoot = "/teuet-nonexistent-remote-checkout"
		ff.db.tx.repositories = []domain.Repository{{
			ID: "repo-1", Root: remoteRoot,
			RefTips: []domain.GitTip{{Ref: "refs/heads/main", OID: strings.Repeat("a", 40)}},
		}}
		d.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
		put(&ff.db.tx.dossiers, d.ID, d)
		req.Publish = &MergeRefUpdate{RepoID: "repo-1", Root: remoteRoot, OldOID: strings.Repeat("a", 40), NewOID: strings.Repeat("b", 40)}

		c := command{s: ff.svc.(*service), ctx: ctx, tx: &ff.db.tx, actor: owner, at: ff.clock.at}
		if err := c.authorizePublish(d, mergeRun, req); err != nil {
			t.Fatalf("authorizePublish by identity = %v, want nil (no filesystem access)", err)
		}

		authed := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, req))(t)
		equal(t, "authorization requested first", authed.Reason, authorizationRequired)
		asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
		unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: asks[0].ID, Option: "approve"}))(t)
		res := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, req))(t)
		equal(t, "publish authorized by identity", res.Allowed, true)
		equal(t, "L0 did not apply or commit; the node does", res.SideEffect.State, domain.SideEffectRequested)
	})

	t.Run("unreachable publication repository leaves orphaned grant unknown", func(t *testing.T) {
		ff, d, run, req := setupMerge(t, true)
		ctx := t.Context()
		root, unrelated := t.TempDir(), t.TempDir()
		mustGit(t, root, "init", "-q", "--initial-branch=main")
		mustGit(t, unrelated, "init", "-q", "--initial-branch=main")
		ff.db.tx.repositories = []domain.Repository{{ID: "repo-1", Root: root}, {ID: "repo-2", Root: unrelated}}
		se := unwrap(ff.svc.CheckSideEffect(ctx, owner, req))(t).SideEffect
		equal(t, "merge grant issued", se.State, domain.SideEffectRequested)
		se.ResultRef = strings.Repeat("b", 40) // the final fence request was granted
		put(&ff.db.tx.sideEffects, se.OpID, se)
		base := commitTree(t, root, "", "base")
		tip := commitTree(t, root, base, "delivery")
		mustGit(t, root, "update-ref", "refs/heads/main", base)
		check(t, merge.UpdateProtectedRef(ctx, root, "refs/heads/main", base, tip, req.OpID, nil, func() error { return nil }))
		check(t, os.Rename(root, filepath.Join(t.TempDir(), "offline")))
		run.EndedAt = &ff.clock.at
		ff.db.tx.runs[run.ID] = run
		c := command{s: ff.svc.(*service), ctx: ctx, tx: &ff.db.tx, actor: owner, at: ff.clock.at}
		next := unwrap(c.reconcileIrreversibleGrant(se))(t)
		equal(t, "other repository cannot prove absence", next.State, domain.SideEffectOutcomeUnknown)
		asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
		equal(t, "irreversible risk ask", asks[0].Kind, domain.AskIrreversibleRisk)
	})
}

func TestQuotaReceiptReroutesQueuedRun(t *testing.T) {
	for _, tc := range []struct {
		name     string
		class    plugin.ErrorClass
		fallback bool
		cause    string
	}{
		{"single pool waits on quota", plugin.ErrorQuota, false, "quota_exhausted:pool-a"},
		{"qualified fallback leases the queued run", plugin.ErrorQuota, true, "quota_exhausted:pool-a"},
		{"auth also opens the pool circuit", plugin.ErrorAuth, false, "credential_invalid:pool-a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff := newFleetFixture(t)
			ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
			ctx := t.Context()
			unwrap(ff.svc.SetRollingCap(ctx, owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: 100}))(t)
			probe := ReportProbeRequest{
				PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-mid"},
				OK: true, RemainingUnits: ptr(5), CapacityUnits: ptr(10),
			}
			unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, probe))(t)
			ff.create()
			check(t, ff.svc.Sweep(ctx))
			first := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
			if !first.Leased {
				t.Fatal("expected a run on pool A")
			}
			d := ff.create()
			check(t, ff.svc.Sweep(ctx))
			runs := unwrap(ff.db.tx.Runs(ctx, &d.ID))(t)
			equal(t, "one queued run", len(runs), 1)
			queued := runs[0]
			equal(t, "queued epoch", queued.LeaseEpoch, int64(0))

			var alt domain.Principal
			if tc.fallback {
				node := unwrap(ff.svc.RegisterNode(ctx, owner, RegisterNodeRequest{
					ID: "node-2", Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("node-2-token")),
					AcceptFrom: []domain.ID{owner.ID}, Runtimes: []string{"fake"}, Capabilities: []string{"git"},
				}))(t)
				alt = domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}
				next := probe
				next.PoolID, next.NodeID, next.RemainingUnits = "pool-b", node.ID, ptr(1)
				unwrap(ff.svc.ReportProbe(ctx, alt, next))(t)
			}

			ff.clock.at = ff.clock.at.Add(time.Second)
			receipt := RunReceipt{
				RunID: first.Run.ID, LeaseEpoch: first.Run.LeaseEpoch, Outcome: domain.RunFailed,
				ErrorClass: string(tc.class), RetryAt: ptr(ff.clock.at.Add(2 * time.Hour)),
			}
			stale := receipt
			stale.LeaseEpoch++
			_, err := ff.svc.RecordReceipt(ctx, ff.nodeAct, stale)
			equal(t, "stale receipt fenced", errors.Is(err, ErrStaleEpoch), true)
			equal(t, "stale receipt leaves circuit closed", unwrap(ff.db.tx.Pool(ctx, probe.PoolID))(t).Circuit, domain.CircuitClosed)
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt))(t)
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt))(t)
			pool := unwrap(ff.db.tx.Pool(ctx, probe.PoolID))(t)
			equal(t, "receipt opens circuit", pool.Circuit, domain.CircuitOpen)
			equal(t, "receipt retry time", *pool.RetryAt, *receipt.RetryAt)
			opened := unwrap(ff.svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventPoolCircuitOpened}}))(t)
			equal(t, "one incident after receipt replay", len(opened), 1)
			equal(t, "source pool cannot lease", unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t).Leased, false)

			if tc.fallback {
				for range 2 {
					lease := unwrap(ff.svc.PullLease(ctx, alt, PullLeaseRequest{NodeID: alt.ID}))(t)
					if !lease.Leased {
						t.Fatal("expected a fallback lease")
					}
					equal(t, "fallback pool", lease.Run.PoolID, domain.ID("pool-b"))
					if lease.Run.ID == queued.ID {
						return
					}
					// Free the only available fallback unit if the replacement was leased first.
					unwrap(ff.svc.RecordReceipt(ctx, alt, RunReceipt{
						RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
					}))(t)
				}
				t.Fatal("fallback pool did not lease the original queued run")
			}
			stillQueued := unwrap(ff.db.tx.Run(ctx, queued.ID))(t)
			equal(t, "queued run stays unleased", stillQueued.LeaseEpoch, int64(0))
			equal(t, "queued run stays active", stillQueued.EndedAt == nil, true)
			now := unwrap(ff.svc.Now(ctx, owner.ID))(t)
			if !slices.ContainsFunc(*now.Inbox.Value, func(group domain.InboxGroup) bool {
				return group.RootCauseKey == tc.cause
			}) {
				t.Fatalf("Now does not show the pool incident %q: %+v", tc.cause, *now.Inbox.Value)
			}
		})
	}
}

func TestPoolCircuitAlertAddressedToNodeOwner(t *testing.T) {
	ctx := t.Context()
	hasInboxCause := func(ff *fleetFixture, member domain.ID, cause string) bool {
		t.Helper()
		now := unwrap(ff.svc.Now(ctx, member))(t)
		return slices.ContainsFunc(*now.Inbox.Value, func(group domain.InboxGroup) bool {
			return group.Addressee == member && group.RootCauseKey == cause
		})
	}

	t.Run("node owner receives auth alert instead of item owner", func(t *testing.T) {
		ff := newFleetFixture(t)
		ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
		bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
		unwrap(ff.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: owner.ID, Timezone: "UTC"}))(t)
		unwrap(ff.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: bob.ID, Timezone: "UTC"}))(t)

		bobNode := unwrap(ff.svc.RegisterNode(ctx, bob, RegisterNodeRequest{
			ID: "node-bob", Owner: bob.ID, TokenHash: domain.SHA256Hex([]byte("node-bob-token")),
			QuotaSharing: domain.QuotaTeamPool, AcceptFrom: []domain.ID{owner.ID, bob.ID}, Runtimes: []string{"fake"}, Capabilities: []string{"git"},
		}))(t)
		bobNodeAct := domain.Principal{ID: bobNode.ID, Kind: domain.PrincipalNode}
		unwrap(ff.svc.ReportProbe(ctx, bobNodeAct, ReportProbeRequest{
			PoolID: "pool-bob", NodeID: bobNode.ID, Runtime: "fake", Models: []string{"fake-mid"},
			OK: true, RemainingUnits: ptr(5), CapacityUnits: ptr(10),
		}))(t)

		ff.create()
		check(t, ff.svc.Sweep(ctx))
		lease := unwrap(ff.svc.PullLease(ctx, bobNodeAct, PullLeaseRequest{NodeID: bobNode.ID}))(t)
		if !lease.Leased {
			t.Fatal("expected a run on bob's node")
		}

		ff.clock.at = ff.clock.at.Add(time.Second)
		unwrap(ff.svc.RecordReceipt(ctx, bobNodeAct, RunReceipt{
			RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch, Outcome: domain.RunFailed,
			ErrorClass: string(plugin.ErrorAuth),
		}))(t)

		open := domain.AlertOpen
		alerts := unwrap(ff.db.tx.Alerts(ctx, &open))(t)
		equal(t, "one open alert", len(alerts), 1)
		equal(t, "alert kind", alerts[0].Kind, domain.AlertCredentialInvalid)
		equal(t, "alert root cause", alerts[0].RootCauseKey, "credential_invalid:pool-bob")
		equal(t, "alert addressee is node owner", alerts[0].Addressee, bob.ID)
		equal(t, "node owner sees alert", hasInboxCause(ff, bob.ID, "credential_invalid:pool-bob"), true)
		equal(t, "item owner does not see alert", hasInboxCause(ff, owner.ID, "credential_invalid:pool-bob"), false)
	})

	t.Run("falls back to item owner when node has no owner", func(t *testing.T) {
		ff := newFleetFixture(t)
		ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
		unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
			PoolID: "pool-unowned", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-mid"},
			OK: true, RemainingUnits: ptr(5), CapacityUnits: ptr(10),
		}))(t)

		ff.create()
		check(t, ff.svc.Sweep(ctx))
		lease := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		if !lease.Leased {
			t.Fatal("expected a run")
		}

		node := ff.db.tx.nodes[ff.node.ID]
		node.Owner = ""
		ff.db.tx.nodes[ff.node.ID] = node

		ff.clock.at = ff.clock.at.Add(time.Second)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch, Outcome: domain.RunFailed,
			ErrorClass: string(plugin.ErrorAuth),
		}))(t)

		open := domain.AlertOpen
		alerts := unwrap(ff.db.tx.Alerts(ctx, &open))(t)
		equal(t, "one open alert", len(alerts), 1)
		equal(t, "fallback addressee is item owner", alerts[0].Addressee, owner.ID)
	})

	t.Run("same owner keeps one alert per account", func(t *testing.T) {
		ff := newFleetFixture(t)
		ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
		unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
			PoolID: "pool-same", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-mid"},
			OK: true, RemainingUnits: ptr(5), CapacityUnits: ptr(10),
		}))(t)

		ff.create()
		check(t, ff.svc.Sweep(ctx))
		lease := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		if !lease.Leased {
			t.Fatal("expected a run")
		}

		ff.clock.at = ff.clock.at.Add(time.Second)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch, Outcome: domain.RunFailed,
			ErrorClass: string(plugin.ErrorAuth),
		}))(t)
		unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
			PoolID: "pool-same", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-mid"},
			OK: false, ErrorClass: string(plugin.ErrorAuth),
		}))(t)

		open := domain.AlertOpen
		alerts := unwrap(ff.db.tx.Alerts(ctx, &open))(t)
		equal(t, "still one open alert", len(alerts), 1)
		equal(t, "alert addressee", alerts[0].Addressee, owner.ID)
	})
}

// Live regression: codex hit its usage limit, yet the next periodic pool probe (codex's
// probe is a login check that cannot read quota) closed the circuit, so L0 kept routing
// worker and auditor runs to the exhausted pool for an hour. The circuit must hold until
// the vendor's stated reset time for every role while another qualified pool exists.
func TestCodexUsageLimitHoldsPoolCircuitAcrossProbes(t *testing.T) {
	ff := newFleetFixture(t)
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
	ctx := t.Context()
	unwrap(ff.svc.SetRollingCap(ctx, owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: 100}))(t)
	register := func(id domain.ID, rt string) domain.Principal {
		n := unwrap(ff.svc.RegisterNode(ctx, owner, RegisterNodeRequest{
			ID: id, Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte(string(id) + "-token")),
			AcceptFrom: []domain.ID{owner.ID}, Repos: []domain.ID{"repo-1"}, Runtimes: []string{rt}, Capabilities: []string{"git"},
		}))(t)
		return domain.Principal{ID: n.ID, Kind: domain.PrincipalNode}
	}
	codexNode, otherNode := register("node-codex", "codex"), register("node-other", "fake")
	codexProbe := ReportProbeRequest{
		PoolID: "pool-codex", NodeID: codexNode.ID, Runtime: "codex", Models: []string{"fake-mid"},
		OK: true, RemainingUnits: ptr(5), CapacityUnits: ptr(10),
	}
	unwrap(ff.svc.ReportProbe(ctx, codexNode, codexProbe))(t)
	unwrap(ff.svc.ReportProbe(ctx, otherNode, ReportProbeRequest{
		PoolID: "pool-other", NodeID: otherNode.ID, Runtime: "fake", Models: []string{"fake-mid"},
		OK: true, RemainingUnits: ptr(5), CapacityUnits: ptr(10),
	}))(t)

	d := ff.create()
	check(t, ff.svc.Sweep(ctx))
	first := unwrap(ff.svc.PullLease(ctx, codexNode, PullLeaseRequest{NodeID: codexNode.ID}))(t)
	if !first.Leased || first.Run.PoolID != codexProbe.PoolID {
		t.Fatalf("expected the worker on the codex pool, got %+v", first)
	}

	// The codex adapter classifies the CLI's own stderr with this classifier.
	const stderr = "You've hit your usage limit. Upgrade to Pro (https://openai.com/chatgpt/pricing) or try again at 9:05 AM."
	rtErr := plugin.ClassifyRuntimeError(1, stderr, ff.clock.at)
	if rtErr == nil || rtErr.Class != plugin.ErrorQuota || rtErr.RetryAt == nil {
		t.Fatalf("usage-limit stderr classified as %+v", rtErr)
	}
	unwrap(ff.svc.RecordReceipt(ctx, codexNode, RunReceipt{
		RunID: first.Run.ID, LeaseEpoch: first.Run.LeaseEpoch, Outcome: domain.RunFailed,
		ErrorClass: string(rtErr.Class), ErrorMessage: rtErr.Message, RetryAt: rtErr.RetryAt,
	}))(t)
	pool := unwrap(ff.db.tx.Pool(ctx, codexProbe.PoolID))(t)
	equal(t, "usage limit opens circuit", pool.Circuit, domain.CircuitOpen)
	equal(t, "circuit retry is the vendor reset", *pool.RetryAt, *rtErr.RetryAt)

	// The next periodic codex probe passes its login check but reports no quota reading.
	ff.clock.at = ff.clock.at.Add(10 * time.Minute)
	codexProbe.RemainingUnits, codexProbe.CapacityUnits = nil, nil
	unwrap(ff.svc.ReportProbe(ctx, codexNode, codexProbe))(t)
	pool = unwrap(ff.db.tx.Pool(ctx, codexProbe.PoolID))(t)
	equal(t, "login-only probe keeps circuit open", pool.Circuit, domain.CircuitOpen)
	if pool.RetryAt == nil || !pool.RetryAt.Equal(*rtErr.RetryAt) {
		t.Fatalf("retry after probe = %v, want %v", pool.RetryAt, *rtErr.RetryAt)
	}

	// Measured exhaustion preserves the incident and the vendor window.
	codexProbe.RemainingPercent = ptr(0.0)
	codexProbe.QuotaWindow = domain.QuotaWindow{Window: "90m", ResetsAt: rtErr.RetryAt}
	zero := unwrap(ff.svc.ReportProbe(ctx, codexNode, codexProbe))(t)
	equal(t, "measured exhaustion keeps circuit open", zero.Circuit, domain.CircuitOpen)
	equal(t, "same quota incident", zero.IncidentID, pool.IncidentID)
	now := unwrap(ff.svc.Now(ctx, owner.ID))(t)
	index := slices.IndexFunc(*now.Pools.Value, func(p domain.PoolSnapshot) bool { return p.ID == codexProbe.PoolID })
	if index < 0 {
		t.Fatal("Now omitted the exhausted pool")
	}
	snapshot := (*now.Pools.Value)[index]
	equal(t, "remaining fraction", *snapshot.RemainingFraction.Value, 0)
	equal(t, "observed window", snapshot.Window, "90m")
	equal(t, "observed reset", *snapshot.ResetsAt, *rtErr.RetryAt)

	// Worker: the failover run and a fresh dossier's worker never go to the codex pool.
	ff.create()
	check(t, ff.svc.Sweep(ctx))
	// Auditor: a meta-role run scheduled now never goes to the codex pool either.
	c := command{s: ff.svc.(*service), ctx: ctx, tx: &ff.db.tx, actor: owner, at: ff.clock.at}
	dv := ff.dossier(d.ID)
	audit := unwrap(c.enqueueRun(&dv, dispatch.EnqueueRequest{
		DossierID: d.ID, Role: domain.RunAuditor, Provenance: domain.RunFromScheduled, Pools: unwrap(c.currentPools())(t),
	}))(t)
	equal(t, "auditor queued", audit.Queued, true)

	equal(t, "codex pool leases nothing", unwrap(ff.svc.PullLease(ctx, codexNode, PullLeaseRequest{NodeID: codexNode.ID}))(t).Leased, false)
	roles := map[domain.RunRole]int{}
	for {
		lease := unwrap(ff.svc.PullLease(ctx, otherNode, PullLeaseRequest{NodeID: otherNode.ID}))(t)
		if !lease.Leased {
			break
		}
		equal(t, "fallback pool", lease.Run.PoolID, domain.ID("pool-other"))
		roles[lease.Run.Role]++
	}
	if roles[domain.RunWorker] < 2 || roles[domain.RunAuditor] != 1 {
		t.Fatalf("fallback pool leased %v, want >=2 workers and 1 auditor", roles)
	}
}

func TestFleetReceipts(t *testing.T) {
	// Fault drill (M1 §289): Provider rate-limit failover across two dossiers on pool A.
	t.Run("fault drill provider rate-limit failover", func(t *testing.T) {
		ff := newFleetFixture(t)
		ctx := t.Context()
		unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
			PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", OK: true, RemainingUnits: ptr(5), CapacityUnits: ptr(10),
		}))(t)
		d1, d2 := ff.create(), ff.create()
		check(t, ff.svc.Sweep(ctx))
		r1 := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t).Run
		r2 := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t).Run
		// Tag both runs with pool-a.
		r1Val := ff.db.tx.runs[r1.ID]
		r1Val.PoolID = "pool-a"
		ff.db.tx.runs[r1.ID] = r1Val
		r2Val := ff.db.tx.runs[r2.ID]
		r2Val.PoolID = "pool-a"
		ff.db.tx.runs[r2.ID] = r2Val

		retryAt := ff.clock.at.Add(5 * time.Minute)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: r1.ID, LeaseEpoch: r1.LeaseEpoch, Outcome: domain.RunFailed,
			ErrorClass: "quota", ErrorMessage: "usage limit reached", RetryAt: &retryAt,
		}))(t)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: r2.ID, LeaseEpoch: r2.LeaseEpoch, Outcome: domain.RunFailed,
			ErrorClass: "quota", ErrorMessage: "usage limit reached", RetryAt: &retryAt,
		}))(t)

		// One pool.circuit_opened event, one alert group covering both dossiers, zero rework increment, two failover runs.
		opened := unwrap(ff.svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventPoolCircuitOpened}}))(t)
		equal(t, "single circuit opened", len(opened), 1)
		alerts := unwrap(ff.db.tx.Alerts(ctx, ptr(domain.AlertOpen)))(t)
		equal(t, "single aggregated failover alert", len(alerts), 1)
		equal(t, "alert root cause key", alerts[0].RootCauseKey, "quota_exhausted:pool-a")
		if !slices.Equal(alerts[0].DossierIDs, domain.OrderedIDs([]domain.ID{d1.ID, d2.ID})) {
			t.Fatalf("alert dossiers = %v", alerts[0].DossierIDs)
		}
		equal(t, "d1 rework unchanged", ff.dossier(d1.ID).ReworkCount, 0)
		equal(t, "d2 rework unchanged", ff.dossier(d2.ID).ReworkCount, 0)
		equal(t, "d1 quota attempt recorded", *ff.dossier(d1.ID).Attempts[0].FailureClass, domain.FailureQuota)
		if ff.dossier(d1.ID).Attempts[0].LearnedHypothesis == "usage limit reached" {
			t.Fatal("untrusted adapter diagnostic was persisted verbatim as a hypothesis")
		}
		failovers := unwrap(ff.svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventRunFailover}}))(t)
		equal(t, "two failover runs", len(failovers), 2)
	})

	t.Run("records session worktree and changed paths", func(t *testing.T) {
		ff := newFleetFixture(t)
		ctx := t.Context()
		draft := ff.repoDraft()
		draft.RepoTargets[0].PathsHint = []string{"a.go"}
		d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
		check(t, ff.svc.Sweep(ctx))
		pulled := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)

		req := receipt(*pulled.Run, artifact(domain.ArtifactCommit, "worker-commit"))
		req.SessionID, req.WorktreePath = "sess-1", "/wt/1"
		req.ChangedPaths = []string{"b.go"}
		done := unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)
		equal(t, "session id stored", done.SessionID, "sess-1")
		equal(t, "worktree path stored", done.WorktreePath, "/wt/1")
		view := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
		if !slices.Equal(view.Dossier.RepoTargets[0].PathsHint, []string{"a.go", "b.go"}) {
			t.Fatalf("merged path hints = %v", view.Dossier.RepoTargets[0].PathsHint)
		}
		equal(t, "one attempt on worker success", len(view.Attempts), 1)
		releases := unwrap(ff.svc.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventPathReleased}}))(t)
		equal(t, "one path claim released", len(releases), 1)
		equal(t, "released claim", releases[0].EntityID, pulled.PathClaims[0].ID)
	})

	// A worker success receipt's own artifacts are never sufficient evidence by themselves
	// (dossier goal id-7E2LOZQJHTTUQ7ZBD2ZVNSK4TA): verification is derived only from probe
	// results recorded against the delivery, so attaching an artifact with no acceptance
	// check behind it still leaves the attempt inconclusive, not a false pass.
	t.Run("worker success with artifacts attached still waits on probe evidence", func(t *testing.T) {
		ff := newFleetFixture(t)
		ctx := t.Context()
		d := ff.create()
		check(t, ff.svc.Sweep(ctx))
		pulled := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		evidence := artifact(domain.ArtifactLog, "self-verify output")
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: pulled.Run.ID, LeaseEpoch: pulled.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{evidence},
		}))(t)
		attempts := ff.dossier(d.ID).Attempts
		equal(t, "one attempt on worker success", len(attempts), 1)
		equal(t, "not accepted as pass without a probe result", attempts[0].Verification.Result, domain.VerificationInconclusive)
		equal(t, "no evidence refs without a probe result", len(attempts[0].Verification.EvidenceRefs), 0)
	})

	// A worker success receipt with no artifacts attached is recorded the same way: pending
	// (inconclusive) until a probe result confirms an acceptance check, never a pass from the
	// receipt alone.
	t.Run("worker success without artifacts is recorded pending needs-evidence", func(t *testing.T) {
		ff := newFleetFixture(t)
		ctx := t.Context()
		d := ff.create()
		check(t, ff.svc.Sweep(ctx))
		pulled := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: pulled.Run.ID, LeaseEpoch: pulled.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		}))(t)
		attempts := ff.dossier(d.ID).Attempts
		equal(t, "one attempt recorded even without evidence", len(attempts), 1)
		equal(t, "not accepted as pass", attempts[0].Verification.Result, domain.VerificationInconclusive)
		equal(t, "no evidence refs", len(attempts[0].Verification.EvidenceRefs), 0)
		recorded := unwrap(ff.svc.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventAttemptRecorded}}))(t)
		equal(t, "one attempt-recorded event", len(recorded), 1)
		equal(t, "worker_succeeded reason", recorded[0].Detail.ReasonCode, "worker_succeeded")
	})
}

func TestApplyCoordinatorDecisionAndShardRelease(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	draft := ff.draft()
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)

	// Create a leased coordinator run holding a shard lock.
	shardKey := "KR:" + string(ff.kr.ID)
	exp := ff.clock.at.Add(dispatch.LeaseTTL)
	coordRun := domain.Run{
		ID: ff.ids.NewID(), Role: domain.RunCoordinator, Runtime: "fake",
		NodeID: ff.node.ID, LeaseEpoch: 1, LeaseExpiresAt: &exp,
		ShardKey: shardKey, RouterStateVer: dispatch.RouterStateVer,
		PolicyPackVer: dispatch.PolicyPackVer, QueuedAt: ff.clock.at,
	}
	put(&ff.db.tx.runs, coordRun.ID, coordRun)
	put(&ff.db.tx.shardLocks, shardKey, domain.ShardLock{
		ShardKey: shardKey, Epoch: 1, HolderRunID: &coordRun.ID, LeaseExpiresAt: &exp, Buckets: 1, UpdatedAt: ff.clock.at,
	})

	// Stale epoch rejected.
	_, err := ff.svc.ApplyCoordinatorDecision(ctx, ff.nodeAct, ApplyCoordinatorDecisionRequest{
		RunID: coordRun.ID, LeaseEpoch: 99,
		Decision: domain.CoordinatorDecision{
			DossierID: d.ID, Decision: domain.CoordPatch, Brief: "Try patch", BaseRev: d.Rev, FailureClass: domain.FailureCapability,
		},
	})
	equal(t, "stale coord epoch", errors.Is(err, ErrStaleEpoch), true)

	beforeExpiry := ff.clock.at
	ff.clock.at = exp
	_, err = ff.svc.ApplyCoordinatorDecision(ctx, ff.nodeAct, ApplyCoordinatorDecisionRequest{
		RunID: coordRun.ID, LeaseEpoch: coordRun.LeaseEpoch,
		Decision: domain.CoordinatorDecision{DossierID: d.ID, Decision: domain.CoordPatch, BaseRev: d.Rev},
	})
	equal(t, "expired coord lease", errors.Is(err, ErrStaleEpoch), true)
	ff.clock.at = beforeExpiry

	// Stale base_rev returns StaleBaseRev without error.
	stale := unwrap(ff.svc.ApplyCoordinatorDecision(ctx, ff.nodeAct, ApplyCoordinatorDecisionRequest{
		RunID: coordRun.ID, LeaseEpoch: 1,
		Decision: domain.CoordinatorDecision{
			DossierID: d.ID, Decision: domain.CoordPatch, Brief: "Stale", BaseRev: d.Rev + 5, FailureClass: domain.FailureCapability,
		},
	}))(t)
	equal(t, "stale base rev flag", stale.StaleBaseRev, true)
	equal(t, "not applied", stale.Applied, false)

	// First patch consumes rework budget.
	res1 := unwrap(ff.svc.ApplyCoordinatorDecision(ctx, ff.nodeAct, ApplyCoordinatorDecisionRequest{
		RunID: coordRun.ID, LeaseEpoch: 1,
		Decision: domain.CoordinatorDecision{
			DossierID: d.ID, Decision: domain.CoordPatch, Brief: "Patch v1", BaseRev: d.Rev,
			FailureClass: domain.FailureCapability, Hypothesis: "Need stronger model",
		},
	}))(t)
	equal(t, "first patch applied", res1.Applied, true)
	d = ff.dossier(d.ID)
	equal(t, "rework incremented", d.ReworkCount, 1)
	equal(t, "approach updated", d.Approach, "Patch v1")

	// The second failure consumes rework budget too.
	res2 := unwrap(ff.svc.ApplyCoordinatorDecision(ctx, ff.nodeAct, ApplyCoordinatorDecisionRequest{
		RunID: coordRun.ID, LeaseEpoch: 1,
		Decision: domain.CoordinatorDecision{
			DossierID: d.ID, Decision: domain.CoordRedesign, Brief: "Redesign v2", BaseRev: d.Rev,
			FailureClass: domain.FailureCapability, Hypothesis: "Still insufficient",
		},
	}))(t)
	equal(t, "second decision applied", res2.Applied, true)
	d = ff.dossier(d.ID)
	equal(t, "rework count 2", d.ReworkCount, 2)

	// escalate_intent does NOT consume rework budget and sets WaitL3.
	res3 := unwrap(ff.svc.ApplyCoordinatorDecision(ctx, ff.nodeAct, ApplyCoordinatorDecisionRequest{
		RunID: coordRun.ID, LeaseEpoch: 1,
		Decision: domain.CoordinatorDecision{
			DossierID: d.ID, Decision: domain.CoordEscalateIntent, BaseRev: d.Rev,
			FailureClass: domain.FailureIntentUnclear, Hypothesis: "Ambiguous acceptance",
		},
	}))(t)
	equal(t, "escalated flag", res3.EscalatedToL3, true)
	d = ff.dossier(d.ID)
	equal(t, "rework unchanged on escalate_intent", d.ReworkCount, 2)
	equal(t, "waiting on L3", d.WaitingOn, domain.WaitL3)

	// Completing coordinator run (DossierID == nil) releases the shard lock.
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: coordRun.ID, LeaseEpoch: 1, Outcome: domain.RunSucceeded,
		Cost: ptr(0.5), CostBasis: ptr(domain.BasisMeasured),
	}))(t)
	lock := ff.db.tx.shardLocks[shardKey]
	equal(t, "shard lock released", lock.HolderRunID == nil, true)
	equal(t, "shard epoch retained until next acquisition", lock.Epoch, int64(1))
}

// A retained delivery is re-judged on reactivation without leasing another run.
func TestRetainedDeliveryConfirmsOnReactivate(t *testing.T) {
	parked := func(t *testing.T) (*fleetFixture, domain.Dossier) {
		t.Helper()
		ff := newFleetFixture(t)
		ctx := t.Context()
		draft := ff.draft()
		d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
		check(t, ff.svc.Sweep(ctx))
		worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		// A bundle does not need a merge, so acceptance can be re-read without another run.
		notes, files := testutil.Bundle(t, "retained-notes")
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: worker.Run.ID, LeaseEpoch: worker.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: notes, BundleFiles: files, DeliverySHA256: &notes[0].SHA256,
		}))(t)
		ff.passReview()
		d = ff.dossier(d.ID)
		equal(t, "delivered before the park", d.State, domain.DossierDelivered)
		d.State = domain.DossierParked
		d.ParkReason = &domain.ParkReason{Kind: domain.ParkSteer, Text: "held"}
		ff.db.tx.dossiers[d.ID] = d
		unwrap(ff.svc.RecordVerdict(ctx, owner, VerdictRequest{
			DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: notes[0].SHA256,
			Decision: domain.DecisionApprove, Provenance: domain.VerdictHuman, IdempotencyKey: "approve-retained",
		}))(t)
		equal(t, "approval while parked does not confirm", ff.dossier(d.ID).State, domain.DossierParked)
		return ff, ff.dossier(d.ID)
	}
	ff, d := parked(t)
	before := len(unwrap(ff.db.tx.Runs(t.Context(), &d.ID))(t))
	ff.steer(d, domain.SteerReactivate, domain.SteerPayload{})
	got := ff.dossier(d.ID)
	equal(t, "retained delivery confirms without a new run", got.State, domain.DossierConfirmed)
	equal(t, "no run leased to re-judge the delivery", len(unwrap(ff.db.tx.Runs(t.Context(), &d.ID))(t)), before)
}

func TestSweepOrderNodeDropAndDigests(t *testing.T) {
	// 1. Verify exact M1 sweep order: expiry -> probes -> coalesce -> timeouts -> digests -> enqueue.
	t.Run("exact sweep order", func(t *testing.T) {
		ff := newFleetFixture(t)
		ctx := t.Context()
		ff.svc.(*service).cfg.Notifier = func(context.Context, domain.InboxTier, string) (bool, string, error) {
			return true, "", nil
		}
		ff.create()
		unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
			PoolID: "pool-1", NodeID: ff.node.ID, Runtime: "fake", OK: true,
		}))(t)
		ff.calls = nil
		check(t, ff.svc.Sweep(ctx))

		// Extract first occurrence of each phase in ff.calls (note: probes is called by expiry & enqueue via currentPools too).
		// Check relative order of the six sweep phases: expiry, coalesce, timeouts, digests, enqueue,
		// and ensure sweepProbes ran between expiry and coalesce.
		idx := func(name string, after int) int {
			for i := after + 1; i < len(ff.calls); i++ {
				if ff.calls[i] == name {
					return i
				}
			}
			return -1
		}
		iExpiry := idx("expiry", -1)
		iProbes := idx("probes", iExpiry)
		iCoalesce := idx("coalesce", iProbes)
		iTimeouts := idx("timeouts", iCoalesce)
		iDigests := idx("digests", iTimeouts)
		iEnqueue := idx("enqueue", iDigests)
		if iExpiry < 0 || iProbes < 0 || iCoalesce < 0 || iTimeouts < 0 || iDigests < 0 || iEnqueue < 0 {
			t.Fatalf("sweep phase order mismatch: calls = %v", ff.calls)
		}
	})

	// 2. Fault drill (M1 §285): Node drop -> 120s expiry -> lease_lost + environment attempt + requeue + stale receipt rejected.
	t.Run("fault drill node drop", func(t *testing.T) {
		ff := newFleetFixture(t)
		ctx := t.Context()
		d := ff.create()
		check(t, ff.svc.Sweep(ctx))
		pulled := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{
			NodeID: ff.node.ID,
			Leases: []domain.LeaseHeartbeat{{RunID: pulled.Run.ID, LeaseEpoch: pulled.Run.LeaseEpoch}},
		}))(t)

		// Advance past 120s TTL without heartbeat.
		ff.clock.at = ff.clock.at.Add(dispatch.LeaseTTL + time.Second)
		check(t, ff.svc.Sweep(ctx))

		lost := ff.db.tx.runs[pulled.Run.ID]
		equal(t, "lost outcome", *lost.Outcome, domain.RunLeaseLost)
		equal(t, "epoch incremented", lost.LeaseEpoch, pulled.Run.LeaseEpoch+1)
		gotD := ff.dossier(d.ID)
		equal(t, "rework unchanged", gotD.ReworkCount, 0)
		equal(t, "environment attempt recorded", *gotD.Attempts[0].FailureClass, domain.FailureEnvironment)
		equal(t, "attempt does not consume budget", gotD.Attempts[0].CountsAgainstBudget, false)
		equal(t, "node marked lost", ff.db.tx.nodes[ff.node.ID].LostAt != nil, true)

		// Replacement queued run exists.
		runs := unwrap(ff.db.tx.Runs(ctx, &d.ID))(t)
		equal(t, "replacement run queued", len(runs), 2)

		// Restarted dead node submitting stale receipt gets ErrStaleEpoch.
		commit := artifact(domain.ArtifactCommit, "stale-work")
		_, err := ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: pulled.Run.ID, LeaseEpoch: pulled.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{commit}, DeliverySHA256: &commit.SHA256,
		})
		equal(t, "stale receipt rejected", errors.Is(err, ErrStaleEpoch), true)
		equal(t, "no artifact linked from stale receipt", len(ff.db.tx.links), 0)
	})

	// 2b. N3: a node that drops and later resumes heartbeating must recover (LostAt cleared),
	// or its single pool starves every queued run forever (SPEC §8.3; real scheduler, not the fake).
	t.Run("node recovers after heartbeat resumes and leases its queued run", func(t *testing.T) {
		ff := newFleetFixture(t)
		ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
		ctx := t.Context()
		unwrap(ff.svc.SetRollingCap(ctx, owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: 100}))(t)
		unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
			PoolID: "pool-1", NodeID: ff.node.ID, Runtime: "fake", OK: true, Models: []string{"fake-model"},
		}))(t)
		unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID}))(t)
		d := ff.create()
		check(t, ff.svc.Sweep(ctx))
		runs := unwrap(ff.db.tx.Runs(ctx, &d.ID))(t)
		equal(t, "worker run queued", len(runs), 1)

		// Node goes silent past the lease TTL: sweepLostNodes marks it lost.
		ff.clock.at = ff.clock.at.Add(dispatch.LeaseTTL + time.Second)
		check(t, ff.svc.Sweep(ctx))
		equal(t, "node marked lost", ff.db.tx.nodes[ff.node.ID].LostAt != nil, true)

		// Node resumes heartbeating normally; the next sweep must clear LostAt.
		unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID}))(t)
		check(t, ff.svc.Sweep(ctx))
		equal(t, "node recovered", ff.db.tx.nodes[ff.node.ID].LostAt == nil, true)

		pulled := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		equal(t, "recovered node leases the still-queued run", pulled.Leased, true)
	})

	// 4. Digests.
	t.Run("digests", func(t *testing.T) {
		ff := newFleetFixture(t)
		ff.svc.(*service).cfg.Notifier = func(context.Context, domain.InboxTier, string) (bool, string, error) {
			return true, "", nil
		}
		ctx := t.Context()
		check(t, ff.svc.Sweep(ctx))
		daily := unwrap(ff.svc.Digests(ctx, "daily"))(t)
		equal(t, "daily digest recorded", len(daily), 1)
		equal(t, "daily period key", daily[0].PeriodKey, "2030-06-01")
		p1 := unwrap(ff.svc.Digests(ctx, "p1_batch"))(t)
		equal(t, "p1 digest recorded", len(p1), 1)
		_, err := ff.svc.Digests(ctx, "invalid")
		equal(t, "unknown digest kind invalid", errors.Is(err, ErrInvalid), true)
	})

	// 5. A missing digest is one alert, which ends when a digest gets through again.
	t.Run("deadman alert", func(t *testing.T) {
		ff := newFleetFixture(t)
		ctx := t.Context()
		unwrap(ff.svc.UpsertMember(ctx, owner, UpsertMemberRequest{
			MemberID: owner.ID, Timezone: "UTC", DeputyID: ptr(domain.ID("bob")),
		}))(t)
		var pushed []string
		ff.svc.(*service).cfg.Notifier = func(ctx context.Context, tier domain.InboxTier, message string) (bool, string, error) {
			pushed = append(pushed, fmt.Sprintf("%s %s %s", inbox.Recipient(ctx), tier, message))
			return true, "", nil
		}
		openAlerts := func() (n int) {
			open := domain.AlertOpen
			for _, a := range unwrap(ff.db.tx.Alerts(ctx, &open))(t) {
				if a.Kind == domain.AlertDeadman {
					n++
				}
			}
			return n
		}
		req := DeadmanAlertRequest{PeriodKey: "2030-06-02", Addressee: owner.ID, Message: "no digest"}
		first := unwrap(ff.svc.RecordDeadmanAlert(ctx, owner, req))(t)
		equal(t, "same period, same alert", unwrap(ff.svc.RecordDeadmanAlert(ctx, owner, req))(t).ID, first.ID)
		equal(t, "tier", first.Tier, domain.InboxP0)
		wantPushes := []string{
			string(owner.ID) + " P0 no digest",
			"bob P0 no digest (deputy copy for " + string(owner.ID) + ")",
		}
		if !slices.Equal(pushed, wantPushes) {
			t.Fatalf("immediate pushes = %q, want %q", pushed, wantPushes)
		}
		equal(t, "open", openAlerts(), 1)
		_, err := ff.svc.RecordDeadmanAlert(ctx, domain.Principal{ID: "alice", Kind: domain.PrincipalL3}, req)
		equal(t, "refused to a supervisor", errors.Is(err, ErrForbidden), true)
		check(t, ff.svc.Sweep(ctx))
		check(t, ff.svc.Sweep(ctx))
		equal(t, "open after a delivered digest", openAlerts(), 0)
	})
}

func TestNotifierStatusCountsFailedAskPushes(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	d := ff.create()
	accepted := false
	ff.svc.(*service).cfg.Notifier = func(context.Context, domain.InboxTier, string) (bool, string, error) {
		if accepted {
			return true, "", nil
		}
		return false, "offline", nil
	}
	req := AskRequest{
		Kind: domain.AskIrreversibleRisk, Addressee: owner.ID, DossierIDs: []domain.ID{d.ID},
		Question: "Proceed with the release?", Tier: domain.InboxP0,
		Deadline: ptr(ff.clock.at.Add(30 * time.Minute)),
	}
	for i := range 3 {
		req.RootCauseKey = fmt.Sprintf("release-risk-%d", i)
		unwrap(ff.svc.OpenAsk(ctx, owner, req))(t)
	}
	status := unwrap(ff.svc.NotifierStatus(ctx))(t)
	equal(t, "configured", status.Configured, true)
	equal(t, "consecutive failures", status.ConsecutiveFailures, 3)

	accepted = true
	req.RootCauseKey = "next-release-risk"
	unwrap(ff.svc.OpenAsk(ctx, owner, req))(t)
	status = unwrap(ff.svc.NotifierStatus(ctx))(t)
	equal(t, "consecutive failures after delivery", status.ConsecutiveFailures, 0)
}

func TestQuotaReadingNeedsAllClosedPools(t *testing.T) {
	at := time.Unix(0, 0)
	pools := []domain.PoolSnapshot{
		{Circuit: domain.CircuitClosed, RemainingFraction: domain.Measured(0.4, at)},
		{Circuit: domain.CircuitClosed, RemainingFraction: domain.Unavailable[float64]("provider omitted quota", at)},
	}
	reading := buildQuotaReading(pools, at)
	if reading.Value != nil || reading.Unavailable == "" {
		t.Fatalf("tightest quota with a missing pool measurement = %+v", reading)
	}
}

func TestStaleQuotaSurvivesSweep(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	probe := ReportProbeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", OK: true,
		RemainingUnits: ptr(8), CapacityUnits: ptr(10),
	}
	probed := unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, probe))(t)
	ff.clock.at = ff.clock.at.Add(broker.ProbeInterval)
	check(t, ff.svc.Sweep(ctx))
	stored := unwrap(ff.db.tx.Pool(ctx, probe.PoolID))(t)
	if stored.RemainingFraction.Value == nil || *stored.RemainingFraction.Value != 0.8 {
		t.Fatalf("sweep discarded quota: %+v", stored.RemainingFraction)
	}
	view := unwrap(ff.svc.Now(ctx, owner.ID))(t)
	for _, reading := range []domain.Reading[float64]{(*view.Pools.Value)[0].RemainingFraction, view.Quota} {
		if reading.Value == nil || *reading.Value != 0.8 || !reading.Stale ||
			reading.Freshness == nil || !reading.Freshness.Equal(*probed.LastProbeAt) {
			t.Errorf("want stale quota of 0.8 from %s, got %+v", probed.LastProbeAt, reading)
		}
	}
}

// TestCostIsObserveOnlyWhileWallCapStillStops is the SPEC §10.1 acceptance: spend far
// past every former dollar cap (team rolling cap, default run and dossier caps, the
// dossier's own cost cap) never parks the dossier and the next run still leases,
// while cost stays recorded and shown. The dossier's wall-time cap still holds it.
func TestCostIsObserveOnlyWhileWallCapStillStops(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
	unwrap(ff.svc.SetRollingCap(ctx, owner, SetRollingCapRequest{
		Scope: "team", DailyCapUSD: 1, DefaultRunCap: ptr(0.0), DefaultDossierCap: ptr(1.0),
	}))(t)
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", OK: true,
		Models: []string{"fake-mid"}, RemainingUnits: ptr(8), CapacityUnits: ptr(10),
	}))(t)
	draft := ff.draft()
	draft.Budget.CostCap, draft.Budget.WallCap = ptr(1.0), ptr(time.Minute)
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	equal(t, "no budget wait without spend", d.WaitingOn, domain.WaitNone)
	check(t, ff.svc.Sweep(ctx))
	fail := func(run *domain.Run) {
		t.Helper()
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunFailed,
			ErrorClass: string(plugin.ErrorEnvironment), Cost: ptr(500.0), CostBasis: ptr(domain.BasisMeasured),
		}))(t)
		check(t, ff.svc.Sweep(ctx))
	}

	fail(unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t).Run)
	got := ff.dossier(d.ID)
	if got.State == domain.DossierParked || got.WaitingOn == domain.WaitBudget {
		t.Fatalf("$500 spent against $1 caps held the dossier: state=%s waiting_on=%s", got.State, got.WaitingOn)
	}
	next := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	equal(t, "keeps dispatching past every dollar cap", next.Leased, true)

	// The second run spends the dossier's one-minute wall-time cap.
	ff.clock.at = ff.clock.at.Add(time.Minute)
	fail(next.Run)
	got = ff.dossier(d.ID)
	equal(t, "wall cap holds the dossier without parking it", got.State, domain.DossierRunning)
	equal(t, "wall cap waits on budget", got.WaitingOn, domain.WaitBudget)
	equal(t, "nothing leases past the wall cap",
		unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t).Leased, false)

	view := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
	if view.Cost.Value == nil || *view.Cost.Value != 1000 {
		t.Fatalf("dossier cost = %+v, want the recorded $1000", view.Cost)
	}
	for _, a := range unwrap(ff.db.tx.Alerts(ctx, ptr(domain.AlertOpen)))(t) {
		if a.Kind == domain.AlertBudgetStop {
			t.Fatalf("observe-only cost raised a budget_stop alert: %+v", a)
		}
	}
}

// A broker scope rejection used to be labeled auth, mapped to quota, and requeued
// on every sweep. Ninety-six sweeps after one such merge receipt must leave a
// single merge run, one notice, and a closed pool circuit.
func TestMergeRetryEscalation(t *testing.T) {
	for _, tt := range []struct {
		name     string
		messages []string
		class    string
		rootKey  string
	}{
		{"credential scope", []string{"mint merge credentials: credential scope rejected: repository and action are required"}, "auth", dispatch.MergeScopeRejected},
		{"varying failures", []string{"scratch disk unavailable", "worktree metadata unavailable"}, "environment", dispatch.MergeRetryLimit},
	} {
		t.Run(tt.name, func(t *testing.T) { testMergeRetryEscalation(t, tt.messages, tt.class, tt.rootKey) })
	}
}

// failMerges drives a fresh item to its merge and fails one merge run per message.
func failMerges(t *testing.T, messages []string, class string) (*fleetFixture, domain.Dossier) {
	t.Helper()
	ff := newFleetFixture(t)
	ctx := t.Context()
	// The fixture scheduler leases the merge. The receipt and the sweeps use the
	// real scheduler, which is what retried the dogfood storm.
	ff.db.tx.repositories = []domain.Repository{{ID: "repo-1"}}
	draft := ff.draft()
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	if len(d.RepoTargets) != 1 || d.RepoTargets[0].RepoID != "repo-1" {
		t.Fatalf("expected the sole repository, got %+v", d.RepoTargets)
	}
	check(t, ff.svc.Sweep(ctx))
	worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	if worker.Run == nil || worker.Run.Role != domain.RunWorker {
		t.Fatalf("worker lease = %+v", worker.Run)
	}
	commit := artifact(domain.ArtifactCommit, "scope-storm")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: worker.Run.ID, LeaseEpoch: worker.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{commit}, DeliverySHA256: &commit.SHA256,
	}))(t)
	check(t, ff.svc.Sweep(ctx))
	review := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	if review.Run == nil || review.Run.Role != domain.RunReviewer {
		t.Fatalf("reviewer lease = %+v", review.Run)
	}
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: review.Run.ID, LeaseEpoch: review.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 reviewed")},
		Review:    &ReviewDisposition{ArtifactSHA256: commit.SHA256, Decision: domain.DecisionApprove},
	}))(t)
	check(t, ff.svc.Sweep(ctx))
	mergeLease := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	if mergeLease.Run == nil || mergeLease.Run.Role != domain.RunMerge {
		t.Fatalf("merge lease = %+v", mergeLease.Run)
	}
	unwrap(ff.svc.SetRollingCap(ctx, owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: 100}))(t)
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-mid"},
		AllowedRepos: []domain.ID{"repo-1"}, OK: true, RemainingUnits: ptr(8), CapacityUnits: ptr(10),
	}))(t)
	stored := ff.db.tx.runs[mergeLease.Run.ID]
	stored.PoolID = "pool-a"
	ff.db.tx.runs[stored.ID] = stored
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
	for i, message := range messages {
		if i != 0 {
			mergeLease = unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
			if mergeLease.Run == nil || mergeLease.Run.Role != domain.RunMerge {
				t.Fatalf("merge retry lease = %+v", mergeLease.Run)
			}
		}
		receipt := RunReceipt{
			RunID: mergeLease.Run.ID, LeaseEpoch: mergeLease.Run.LeaseEpoch, Outcome: domain.RunFailed,
			ErrorClass: class, ErrorMessage: message,
		}
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt))(t)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt))(t)
	}
	return ff, d
}

func testMergeRetryEscalation(t *testing.T, messages []string, class, rootKey string) {
	t.Helper()
	ff, d := failMerges(t, messages, class)
	ctx := t.Context()
	countRole := func(role domain.RunRole) int {
		t.Helper()
		n := 0
		for _, run := range unwrap(ff.db.tx.Runs(ctx, &d.ID))(t) {
			if run.Role == role {
				n++
			}
		}
		return n
	}
	equal(t, "only allowed merge attempts", countRole(domain.RunMerge), len(messages))
	got := ff.dossier(d.ID)
	last := got.Attempts[len(got.Attempts)-1]
	if last.FailureClass == nil || *last.FailureClass != domain.FailureEnvironment || last.CountsAgainstBudget {
		t.Fatalf("last attempt = %+v, want environment and no rework charge", last)
	}
	told := openNotices(t, ff.fixture, rootKey)
	if len(told) != 1 || told[0].Addressee != d.Owner || !slices.Equal(told[0].DossierIDs, []domain.ID{d.ID}) {
		t.Fatalf("notices = %+v", told)
	}
	equal(t, "held", got.WaitingOn, domain.WaitL3)
	for _, alert := range unwrap(ff.db.tx.Alerts(ctx, ptr(domain.AlertOpen)))(t) {
		if alert.Kind == domain.AlertCredentialInvalid {
			t.Fatalf("scope rejection raised %s", alert.Kind)
		}
	}
	for range 96 {
		check(t, ff.svc.Sweep(ctx))
	}
	equal(t, "sweeps do not queue another merge", countRole(domain.RunMerge), len(messages))
	lease := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	equal(t, "no further lease", lease.Leased, false)
	equal(t, "still held", ff.dossier(d.ID).WaitingOn, domain.WaitL3)
	again := openNotices(t, ff.fixture, rootKey)
	equal(t, "told once", len(again) == 1 && again[0].ID == told[0].ID, true)
	equal(t, "questions", len(unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)), 0)
	pool := unwrap(ff.db.tx.Pool(ctx, "pool-a"))(t)
	equal(t, "pool circuit stays closed", pool.Circuit, domain.CircuitClosed)

	ff.steer(ff.dossier(d.ID), domain.SteerGoalAcceptance, domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "Another goal for alice"}})
	equal(t, "held after a new goal", ff.dossier(d.ID).WaitingOn == domain.WaitL3, false)
	check(t, ff.svc.Sweep(ctx))
	equal(t, "told after a new goal", len(openNotices(t, ff.fixture, rootKey)), 0)
}

// A question about a stopped merge that an older version left open still holds the item. Once it is
// acknowledged the item is held and told as today, not let go.
func TestStoredMergeQuestionStaysAnswerable(t *testing.T) {
	ff, d := failMerges(t, []string{"scratch disk unavailable", "worktree metadata unavailable"}, "environment")
	d = ff.dossier(d.ID)
	d.WaitingOn = domain.WaitHuman
	put(&ff.db.tx.dossiers, d.ID, d)
	clear(ff.db.tx.alerts)
	put(&ff.db.tx.asks, "old", domain.Ask{ID: "old", Kind: domain.AskProductTradeoff, Addressee: d.Owner, DossierIDs: []domain.ID{d.ID},
		RootCauseKey: fmt.Sprintf("merge_retry_limit:%s:%d", d.ID, d.Intent.Rev), Question: "Merge retries are exhausted.", Options: []string{"acknowledge"},
		OpenedAt: ff.clock.at, Deadline: ff.clock.at.Add(48 * time.Hour), TimeoutDefault: domain.TimeoutKeepWaiting, Tier: domain.InboxP1, State: domain.AskOpen})
	check(t, ff.svc.Sweep(t.Context()))
	equal(t, "held by the question", ff.dossier(d.ID).WaitingOn, domain.WaitHuman)
	unwrap(ff.svc.AnswerAsk(t.Context(), owner, AskAnswer{AskID: "old", Option: "acknowledge"}))(t)
	check(t, ff.svc.Sweep(t.Context()))
	equal(t, "held after the answer", ff.dossier(d.ID).WaitingOn, domain.WaitL3)
	equal(t, "told after the answer", len(openNotices(t, ff.fixture, dispatch.MergeRetryLimit)), 1)
}

// A question an older version opened about an external change holds no work, is still shown to the
// person and takes its answer.
func TestStoredAcknowledgeQuestionsStayAnswerable(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	d := unwrap(ff.svc.CreateDossier(ctx, owner, ff.draft()))(t)
	const id = domain.ID("external_change:op-1:close")
	put(&ff.db.tx.asks, id, domain.Ask{ID: id, Kind: domain.AskAuthorization, Addressee: owner.ID, DossierIDs: []domain.ID{d.ID},
		RootCauseKey: string(id), Question: "The change was closed.", Options: []string{"acknowledge"}, OpenedAt: ff.clock.at,
		Deadline: ff.clock.at.Add(24 * time.Hour), TimeoutDefault: domain.TimeoutKeepWaiting, Tier: domain.InboxP1, State: domain.AskOpen})
	check(t, ff.svc.Sweep(ctx))
	equal(t, "holds the item", domain.BlockingAsk([]domain.Ask{ff.db.tx.asks[id]}, d.ID) != nil, false)
	view := unwrap(ff.svc.AttentionView(ctx, owner, ""))(t)
	equal(t, "is with the person", slices.ContainsFunc(view.Owner, func(l domain.StatusLine) bool { return l.Ref == id }), true)
	answered := unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: id, Option: "acknowledge"}))(t)
	equal(t, "state", answered.State, domain.AskAnswered)
}

func TestNowBudgetCountsRecentSettlementsAndLiveReservations(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	unwrap(ff.svc.SetRollingCap(ctx, owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: 100}))(t)
	at := ff.clock.at
	old := at.Add(-48 * time.Hour)
	put(&ff.db.tx.runs, "settled", domain.Run{ID: "settled", Role: domain.RunWorker, QueuedAt: old,
		EndedAt: &at, Outcome: ptr(domain.RunSucceeded), Cost: ptr(20.0), CostBasis: ptr(domain.BasisMeasured)})
	put(&ff.db.tx.runs, "pending", domain.Run{ID: "pending", Role: domain.RunWorker, QueuedAt: old, ReservedCost: 5})
	reading := unwrap(ff.svc.Now(ctx, owner.ID))(t).Budget
	if reading.Value == nil || *reading.Value != 75 {
		t.Fatalf("remaining USD = %+v, want 75", reading)
	}
}

func TestNowV2AndDossierView(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()

	// Initially: no heartbeats, no pools, no rolling cap -> unavailable readings with reasons (K7).
	v0 := unwrap(ff.svc.Now(ctx, owner.ID))(t)
	equal(t, "contract v2", v0.ContractVersion, domain.ReadContractVersion)
	equal(t, "no detector alerts", *v0.DetectorAlerts.Value, 0)
	equal(t, "node health unavailable before heartbeat", v0.NodeHealth.Value == nil && v0.NodeHealth.Unavailable != "", true)
	equal(t, "quota unavailable before probes", v0.Quota.Value == nil && v0.Quota.Unavailable != "", true)
	equal(t, "budget unavailable before cap", v0.Budget.Value == nil && v0.Budget.Unavailable != "", true)

	// Record heartbeat, two pools (tightest closed fraction = 0.25), and rolling cap ($100).
	unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID}))(t)
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", OK: true, RemainingUnits: ptr(8), CapacityUnits: ptr(10),
	}))(t)
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-b", NodeID: ff.node.ID, Runtime: "fake", OK: true, RemainingUnits: ptr(1), CapacityUnits: ptr(4),
	}))(t)
	unwrap(ff.svc.SetRollingCap(ctx, owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: 100}))(t)

	// Create dossier, revise intent once, run worker with $20 settled cost, confirm by human.
	d := ff.create()
	ff.steer(d, domain.SteerGoalAcceptance, domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "Revised goal"}})
	d = ff.dossier(d.ID)
	check(t, ff.svc.Sweep(ctx))
	pulled := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	work, files := testutil.Bundle(t, "final work")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: pulled.Run.ID, LeaseEpoch: pulled.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: work, BundleFiles: files, DeliverySHA256: &work[0].SHA256,
		Cost: ptr(20.0), CostBasis: ptr(domain.BasisMeasured),
	}))(t)
	// Also insert an active meta coordinator run ($10) — MUST NOT reduce execution rolling budget!
	put(&ff.db.tx.runs, "meta-1", domain.Run{
		ID: "meta-1", Role: domain.RunCoordinator, Runtime: "fake", LeaseEpoch: 1, NodeID: ff.node.ID,
		RouterStateVer: dispatch.RouterStateVer, PolicyPackVer: dispatch.PolicyPackVer,
		ReservedCost: 10.0, Cost: ptr(10.0), CostBasis: ptr(domain.BasisMeasured), QueuedAt: ff.clock.at,
	})

	// Remove the auto-queued reviewer run reservation so we check exact $80 remaining execution budget.
	for id, r := range ff.db.tx.runs {
		if r.Role == domain.RunReviewer {
			delete(ff.db.tx.runs, id)
		}
	}

	v1 := unwrap(ff.svc.Now(ctx, owner.ID))(t)
	equal(t, "healthy node count", *v1.NodeHealth.Value, 1)
	equal(t, "nodes list length", len(*v1.Nodes.Value), 1)
	equal(t, "node healthy flag", (*v1.Nodes.Value)[0].Healthy, true)
	equal(t, "tightest closed pool quota", *v1.Quota.Value, 0.25)
	equal(t, "rolling budget remaining USD", *v1.Budget.Value, 80.0)
	equal(t, "budget basis measured", *v1.Budget.Basis, domain.BasisMeasured)

	// DossierView projects intent history with PrevSHA256, attempts, runs, artifacts, cost, and evidence.
	dv := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
	equal(t, "dossier view contract", dv.ContractVersion, domain.ReadContractVersion)
	equal(t, "intent history length", len(dv.IntentHistory), 2)
	equal(t, "rev 1 has nil prev", dv.IntentHistory[0].PrevSHA256 == nil, true)
	equal(t, "rev 2 prev matches rev 1 hash", *dv.IntentHistory[1].PrevSHA256, dv.IntentHistory[0].Intent.SHA256)
	equal(t, "rev 2 goal", dv.IntentHistory[1].Intent.Goal, "Revised goal")
	equal(t, "attempts projected", len(dv.Attempts), 1)
	equal(t, "runs projected", len(dv.Runs), 1)
	equal(t, "artifacts projected", len(dv.Artifacts), 2)
	equal(t, "settled cost", *dv.Cost.Value, 20.0)
	equal(t, "settled cost basis", *dv.Cost.Basis, domain.BasisMeasured)
	if len(dv.Evidence.EventIDs) == 0 || !slices.Contains(dv.Evidence.ArtifactHashes, work[0].SHA256) {
		t.Fatalf("dossier view evidence incomplete: %+v", dv.Evidence)
	}

	// K7: an ended run with missing cost marks DossierView.Cost unavailable.
	endedMissing := ff.clock.at
	put(&ff.db.tx.runs, "run-nocost", domain.Run{
		ID: "run-nocost", DossierID: &d.ID, Role: domain.RunReviewer, Runtime: "fake",
		NodeID: ff.node.ID, LeaseEpoch: 1, RouterStateVer: dispatch.RouterStateVer,
		PolicyPackVer: d.PolicyPackVer, IntentRev: d.Intent.Rev, QueuedAt: ff.clock.at,
		EndedAt: &endedMissing, Outcome: ptr(domain.RunSucceeded),
	})
	dvNoCost := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
	equal(t, "missing settled cost is unavailable", dvNoCost.Cost.Value == nil && dvNoCost.Cost.Unavailable == "run_cost_unavailable", true)
}

// Cost is observe-only (SPEC §10.1): a fleet with no team cap dispatches its work.
func TestDispatchNeedsNoRollingCap(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-mid"}, OK: true,
	}))(t)
	d := ff.create()
	equal(t, "create waits on nothing", d.WaitingOn, domain.WaitNone)
	check(t, ff.svc.Sweep(ctx))
	equal(t, "worker leases with no team cap",
		unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t).Leased, true)
}

// Meta work is never gated by dollars either (SPEC §10.1): with no team cap and a large
// meta spend already settled, an L2 wake still leases its coordinator.
func TestCoordinatorWakeIgnoresMetaSpend(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	svc := ff.svc.(*service)
	svc.cfg.Dispatch = dispatch.New(ff.ids)
	svc.cfg.Coord = coord.New(ff.ids)
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-strong", NodeID: ff.node.ID, Runtime: "fake", ModelCapabilities: []domain.ModelCapability{{Name: "strong", Tier: domain.TierStrong}}, OK: true,
	}))(t)
	d := ff.create()
	pull := func() PullLeaseResult {
		return unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	}
	check(t, ff.svc.Sweep(ctx))
	for range 2 { // the first stop resumes, the second wakes L2
		worker := pull()
		if !worker.Leased || worker.Run.Role != domain.RunWorker {
			t.Fatalf("expected worker lease, got %+v", worker)
		}
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: worker.Run.ID, LeaseEpoch: worker.Run.LeaseEpoch, Outcome: domain.RunFailed,
			Cost: ptr(0.1), CostBasis: ptr(domain.BasisMeasured),
		}))(t)
	}
	equal(t, "dossier is waiting on a wake", ff.dossier(d.ID).WaitingOn, domain.WaitL2)
	ff.clock.at = ff.clock.at.Add(coord.CoalesceWindow)
	check(t, ff.dispatch.insertRun(ctx, &ff.db.tx, domain.Run{
		ID: ff.ids.NewID(), Role: domain.RunProposer, QueuedAt: ff.clock.at, EndedAt: ptr(ff.clock.at),
		Outcome: ptr(domain.RunSucceeded), Cost: ptr(1000.0), CostBasis: ptr(domain.BasisMeasured),
	}))
	check(t, ff.svc.Sweep(ctx))
	leased := pull()
	if !leased.Leased || leased.Run.Role != domain.RunCoordinator || leased.Run.ReservedCost <= 0 {
		t.Fatalf("expected coordinator lease and reservation, got %+v", leased)
	}
}

// failAcceptance reports an acceptance failure of the item, which wakes L2 or meets the rework cap.
func (ff *fleetFixture) failAcceptance(id domain.ID) {
	ff.t.Helper()
	check(ff.t, ff.svc.(*service).update(ff.t.Context(), l0, func(c command) error {
		d, err := c.tx.Dossier(c.ctx, id)
		if err != nil {
			return err
		}
		return c.noteWakeTrigger(d, domain.WakeAcceptanceFailure, "acceptance failed")
	}))
}

func TestReworkCapEscalatesAcceptanceFailure(t *testing.T) {
	for _, tc := range []struct {
		name   string
		rework int
		wait   domain.WaitingOn
	}{
		{name: "under cap wakes L2", rework: domain.WakeRules[domain.WakeAcceptanceFailure].Times - 1, wait: domain.WaitL2},
		{name: "at cap escalates to L3", rework: domain.WakeRules[domain.WakeAcceptanceFailure].Times, wait: domain.WaitL3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff := newFleetFixture(t)
			ctx := t.Context()
			unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
				PoolID: "pool-strong", NodeID: ff.node.ID, Runtime: "fake", ModelCapabilities: []domain.ModelCapability{{Name: "strong", Tier: domain.TierStrong}}, OK: true,
			}))(t)
			d := ff.create()
			stored := ff.db.tx.dossiers[d.ID]
			stored.ReworkCount = tc.rework
			stored.Attempts = countedAttempts(stored, tc.rework)
			ff.db.tx.dossiers[d.ID] = stored
			ff.failAcceptance(d.ID)
			got := ff.dossier(d.ID)
			equal(t, "waiting", got.WaitingOn, tc.wait)
			equal(t, "rework unchanged", got.ReworkCount, tc.rework)
			equal(t, "no new attempt", len(got.Attempts), tc.rework)
			triggers := unwrap(ff.db.tx.WakeTriggers(ctx, "", true))(t)
			events := unwrap(ff.svc.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventL3Escalated}}))(t)
			if tc.wait == domain.WaitL2 {
				equal(t, "one acceptance wake", len(triggers), 1)
				equal(t, "wake cause", triggers[0].Cause, domain.WakeAcceptanceFailure)
				equal(t, "no rework escalation", len(events), 0)
				return
			}
			equal(t, "no L2 wake", len(triggers), 0)
			if len(events) != 1 || events[0].Detail.ReasonCode != "rework_cap" || events[0].Actor != l0 {
				t.Fatalf("expected one kernel l3.escalated rework_cap, got %+v", events)
			}
			ff.failAcceptance(d.ID)
			again := ff.dossier(d.ID)
			equal(t, "still waiting on L3", again.WaitingOn, domain.WaitL3)
			equal(t, "rework still unchanged", again.ReworkCount, tc.rework)
			events = unwrap(ff.svc.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventL3Escalated}}))(t)
			equal(t, "escalation not repeated", len(events), 1)
			equal(t, "still no L2 wake", len(unwrap(ff.db.tx.WakeTriggers(ctx, "", true))(t)), 0)
		})
	}
}

func TestCoalescePreservesCoordWakeEpoch(t *testing.T) {
	coordRun := func(ff *fleetFixture, id domain.ID, shard string) domain.Run {
		return domain.Run{
			ID: id, Role: domain.RunCoordinator, ShardKey: shard,
			RouterStateVer: dispatch.RouterStateVer, PolicyPackVer: dispatch.PolicyPackVer,
			QueuedAt: ff.clock.at,
		}
	}
	countWakes := func(ff *fleetFixture, id domain.ID) (int, string) {
		n := 0
		reason := ""
		for _, ev := range ff.db.tx.events {
			if ev.Kind == domain.EventL2Woken && ev.EntityID == id {
				n++
				reason = ev.Detail.ReasonCode
			}
		}
		return n, reason
	}

	ff := newFleetFixture(t)
	ctx := t.Context()
	shard := "KR:" + string(ff.kr.ID)
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-strong", NodeID: ff.node.ID, Runtime: "fake", ModelCapabilities: []domain.ModelCapability{{Name: "strong", Tier: domain.TierStrong}}, OK: true,
	}))(t)
	runA := coordRun(ff, ff.ids.NewID(), shard)
	runB := coordRun(ff, ff.ids.NewID(), shard)
	ff.coord.closeWindowFn = func(ctx context.Context, tx store.Tx, _ string, at time.Time) (coord.CloseWindowResult, error) {
		for _, run := range []domain.Run{runA, runB} {
			queued := domain.AuditRow{
				EventID: ff.ids.NewID(), Kind: domain.EventRunQueued, EntityKind: domain.EntityRun, EntityID: run.ID, Actor: l0, At: at,
			}
			if err := tx.InsertRun(ctx, run, queued); err != nil {
				return coord.CloseWindowResult{}, err
			}
			woken := domain.AuditRow{
				EventID: ff.ids.NewID(), Kind: domain.EventL2Woken, EntityKind: domain.EntityRun, EntityID: run.ID, Actor: l0, At: at,
			}
			woken.Detail.ReasonCode = "epoch=3 from=0 through=1"
			if err := tx.AppendEvent(ctx, woken); err != nil {
				return coord.CloseWindowResult{}, err
			}
		}
		holder := runB.ID
		exp := at.Add(dispatch.LeaseTTL)
		lock := domain.ShardLock{
			ShardKey: shard, Epoch: 3, HolderRunID: &holder, LeaseExpiresAt: &exp, Buckets: 1, UpdatedAt: at,
		}
		lockEv := domain.AuditRow{
			EventID: ff.ids.NewID(), Kind: domain.EventShardLocked, EntityKind: domain.EntityShardLock, EntityID: domain.ID(shard), Actor: l0, At: at,
		}
		if err := tx.UpsertShardLock(ctx, 0, lock, lockEv); err != nil {
			return coord.CloseWindowResult{}, err
		}
		return coord.CloseWindowResult{
			ShardKey: shard, ShardEpoch: 3, QueuedRuns: []domain.Run{runA, runB},
			Packs: []coord.ContextPack{
				{ShardKey: shard, ShardEpoch: 3, FromCursor: 0, ThroughCursor: 1},
				{ShardKey: shard, ShardEpoch: 3, FromCursor: 0, ThroughCursor: 1},
			},
		}, nil
	}
	check(t, ff.svc.Sweep(ctx))
	lock := unwrap(ff.db.tx.ShardLock(ctx, shard))(t)
	equal(t, "epoch stays at coord wake", lock.Epoch, int64(3))
	equal(t, "last run keeps the lock", *lock.HolderRunID, runB.ID)
	nA, reasonA := countWakes(ff, runA.ID)
	nB, reasonB := countWakes(ff, runB.ID)
	equal(t, "first run keeps one wake", nA, 1)
	equal(t, "last run keeps one wake", nB, 1)
	equal(t, "first wake reason", reasonA, "epoch=3 from=0 through=1")
	equal(t, "last wake reason", reasonB, "epoch=3 from=0 through=1")
}

func TestDeliverySchedulesFollowupRuns(t *testing.T) {
	for _, tc := range []struct {
		name             string
		observed         bool
		observationFirst bool
	}{
		{"receipt", false, false},
		{"observed after receipt", true, false},
		{"observed before receipt", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff := newFleetFixture(t)
			ctx := t.Context()
			draft := ff.repoDraft()
			draft.Intent.Acceptance = []domain.Check{{
				ID: "probe-1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true,
			}}
			d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
			check(t, ff.svc.Sweep(ctx))
			worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
			commit := artifact(domain.ArtifactCommit, "reviewed-work")
			req := receipt(*worker.Run, commit)

			roles := func() map[domain.RunRole]int {
				view := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
				counts := make(map[domain.RunRole]int)
				for _, run := range view.Runs {
					counts[run.Role]++
				}
				return counts
			}
			if tc.observed {
				req.Artifacts, req.DeliverySHA256 = nil, nil
			}
			if tc.observationFirst {
				ff.observeCommit(d, commit)
				equal(t, "only worker before its receipt", len(roles()), 1)
			}
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)
			if tc.observed && !tc.observationFirst {
				equal(t, "only worker before observation", len(roles()), 1)
				ff.observeCommit(d, commit)
			}
			equal(t, "delivery hash", ff.dossier(d.ID).Delivery.ArtifactSHA256, commit.SHA256)
			runs := roles()
			equal(t, "one verifier beside the review", runs[domain.RunVerifier], 1)
			equal(t, "merge waits for review and checks", runs[domain.RunMerge], 0)
			equal(t, "one reviewer before merge", runs[domain.RunReviewer], 1)

			review := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
			equal(t, "next lease is the reviewer", review.Run.Role, domain.RunReviewer)
			reviewReceipt := dispositionReceipt(t, *review.Run, commit.SHA256, domain.DecisionApprove)
			reviewReceipt.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 reviewed")}
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, reviewReceipt))(t)
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, reviewReceipt))(t)
			runs = roles()
			equal(t, "merge still waits for the checks", runs[domain.RunMerge], 0)
			equal(t, "still one verifier", runs[domain.RunVerifier], 1)
			equal(t, "no question", len(unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)), 0)
		})
	}
}

// --- M9: stale-base merge rejection auto-recovers without a human steer ---

const emptyTreeOID = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

func mustGit(t *testing.T, root string, args ...string) string {
	t.Helper()
	out, err := merge.RunGit(t.Context(), root, args...)
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(out)
}

func commitTree(t *testing.T, root, parent, message string) string {
	t.Helper()
	args := []string{"-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit-tree", emptyTreeOID, "-m", message}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	return mustGit(t, root, args...)
}

// M9: two dossiers both target refs/heads/main. A merges first. B's delivered commit was
// built on the old tip, so its push is rejected with a reason distinct from a dead grant
// owner's "grant_owner_lost". Reported as an environment failure, dispatch requeues a
// fresh merge run with no rework charge and no new Ask; it rebuilds onto A's tip and lands
// using the authorization already granted to the first attempt.
func TestEnvironmentCircuitBreakerParks(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	d := unwrap(ff.svc.CreateDossier(ctx, owner, ff.draft()))(t)
	d.State = domain.DossierRunning
	put(&ff.db.tx.dossiers, d.ID, d)

	c := command{s: ff.svc.(*service), ctx: ctx, tx: &ff.db.tx, actor: owner, at: ff.clock.at}
	if err := c.stopForEnvironment(d, "3 consecutive environment failures"); err != nil {
		t.Fatal(err)
	}

	got := ff.dossier(d.ID)
	equal(t, "parked on environment", got.State, domain.DossierParked)
	if got.ParkReason == nil || got.ParkReason.Kind != domain.ParkEnvironment {
		t.Fatalf("park reason = %+v, want environment", got.ParkReason)
	}
	if got.ParkReason.ReactivateWhen == nil || !got.ParkReason.ReactivateWhen.Equal(utc(ff.clock.at.Add(environmentParkBackoff))) {
		t.Fatalf("reactivate backoff = %v, want a %s backoff", got.ParkReason.ReactivateWhen, environmentParkBackoff)
	}
	alerts := unwrap(ff.db.tx.Alerts(ctx, ptr(domain.AlertOpen)))(t)
	found := false
	for _, a := range alerts {
		if a.Kind == domain.AlertLoop && a.RootCauseKey == "loop:environment:"+string(d.ID) {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected an open loop alert for the environment stall, got %+v", alerts)
	}
}

func TestQuotaReportResolvesCredentialAlert(t *testing.T) {
	for _, class := range []string{"quota", ""} {
		t.Run("report_"+class, func(t *testing.T) {
			ff := newFleetFixture(t)
			ctx := t.Context()
			req := ReportProbeRequest{PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", ErrorClass: "auth"}
			unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, req))(t)
			alerts := unwrap(ff.db.tx.Alerts(ctx, ptr(domain.AlertOpen)))(t)
			equal(t, "open alerts before report", len(alerts), 1)
			equal(t, "initial alert kind", alerts[0].Kind, domain.AlertCredentialInvalid)

			ff.clock.at = ff.clock.at.Add(time.Second)
			req.ErrorClass, req.OK = class, class == ""
			if !req.OK {
				req.RemainingPercent = ptr(0.0)
				req.ResetsAt = ptr(ff.clock.at.Add(time.Hour))
			}
			snap := unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, req))(t)
			check(t, ff.svc.Sweep(ctx))
			alerts = unwrap(ff.db.tx.Alerts(ctx, ptr(domain.AlertOpen)))(t)
			if req.OK {
				equal(t, "open alerts after recovery", len(alerts), 0)
				return
			}
			equal(t, "quota circuit open", snap.Circuit, domain.CircuitOpen)
			equal(t, "vendor reset used for retry", snap.RetryAt != nil && snap.RetryAt.Equal(*req.ResetsAt), true)
			equal(t, "open alerts after quota report", len(alerts), 1)
			equal(t, "quota alert kind", alerts[0].Kind, domain.AlertFailover)
		})
	}
}
