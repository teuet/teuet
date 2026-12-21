package kernel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/broker"
	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
)

// Reason codes recorded on a noteDecision audit row for each deterministic, lighter-pipeline
// policy decision the dossier goal asks for: running the reviewer and the pre-merge verifier
// concurrently, skipping the post-merge verifier on a same-tree fast-forward, and skipping the
// LLM reviewer for a small complexity-S delivery.
const (
	reasonReviewerVerifierConcurrent       = "reviewer_verifier_concurrent"
	reasonPostMergeVerifierSkippedSameTree = "postmerge_verifier_skipped_same_tree"
	reasonSmallDeliverySkipsReviewer       = "small_delivery_skips_reviewer"
)

// noteDecision records a deterministic pipeline-latency policy decision on the dossier's audit
// trail, keyed by reasonCode, reusing the existing activity-recorded event kind rather than
// adding a new one (K2: the decision itself is already deterministic; this only makes it
// visible). Appended directly, like notePreMergeFlakes's own passive record, rather than
// through TouchDossier: that helper only advances the dossier's last-event-at marker, and
// no-ops silently whenever another event in the same command already has (exactly the common
// case here, since the decision is noted alongside the run it concerns being queued or the
// delivery it concerns being confirmed). A no-op once the same reason is already on file for
// this dossier, so a decision that recurs every sweep tick (the dossier has not yet moved past
// the state that keeps re-deriving it) is recorded once, not once per tick.
func (c command) noteDecision(d domain.Dossier, reasonCode string) error {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDossierTouched}})
	if err != nil {
		return err
	}
	if slices.ContainsFunc(rows, func(row domain.AuditRow) bool { return row.Detail.ReasonCode == reasonCode }) {
		return nil
	}
	ev := c.event(domain.EventDossierTouched, domain.EntityDossier, d.ID, &d.ID)
	ev.Detail.ReasonCode = reasonCode
	return c.tx.AppendEvent(c.ctx, ev)
}

func validCost(cost float64) bool {
	return cost >= 0 && !math.IsInf(cost, 0)
}

func validExecutor(e *LocalExecutor) bool {
	return e != nil && strings.TrimSpace(string(e.NodeID)) != "" && e.NodeID != l0.ID &&
		strings.TrimSpace(e.Runtime) != "" && validCost(e.CostCap)
}

func accountedCost(runs []domain.Run) (total float64, basis domain.Basis) {
	basis = domain.BasisMeasured
	for _, run := range runs {
		if run.ShadowProposalID != nil {
			continue
		}
		if run.Cost == nil {
			total += run.ReservedCost
			basis = domain.BasisEstimated
		} else {
			total += *run.Cost
			if run.CostBasis == nil || *run.CostBasis != domain.BasisMeasured {
				basis = domain.BasisEstimated
			}
		}
	}
	return total, basis
}

// budgetBlocked reports whether the dossier's execution runs have exhausted its own token
// or wall-time cap (SPEC §10.1). Cost is observed only and never blocks.
func (c command) budgetBlocked(d domain.Dossier) (bool, error) {
	if d.Budget.TokensCap == nil && d.Budget.WallCap == nil {
		return false, nil
	}
	runs, err := c.tx.Runs(c.ctx, &d.ID)
	if err != nil {
		return false, err
	}
	facts := dispatch.NewBudgetFacts([]domain.Dossier{d}, runs, c.at, "")
	return facts.Dossier(d).CapReached(d.Budget) != "", nil
}

func (s *service) StartRun(ctx context.Context, actor domain.Principal, req StartRunRequest) (domain.Run, error) {
	executor := s.cfg.LocalExecutor
	if actor != l0 && actor.Kind != domain.PrincipalHuman &&
		(executor == nil || actor.Kind != domain.PrincipalNode || actor.ID != executor.NodeID) {
		return domain.Run{}, ErrForbidden
	}
	if !validExecutor(executor) || !validCost(req.ReservedCost) {
		return domain.Run{}, invalid("eligible local executor and valid reservation required")
	}
	return plannerWrite(ctx, s, actor, func(c command) (domain.Run, error) {
		if err := c.requireActiveNode(executor.NodeID); err != nil {
			return domain.Run{}, err
		}
		d, err := c.tx.Dossier(ctx, req.DossierID)
		if err != nil {
			return domain.Run{}, err
		}
		if actor.Kind == domain.PrincipalHuman && actor.ID != d.Owner {
			return domain.Run{}, ErrForbidden
		}
		if d.Rev != req.BaseRev {
			return domain.Run{}, store.StaleRevision(d.ID, d.Rev)
		}
		if dispatch.UnsupportedReview(d, req.Role) {
			return domain.Run{}, invalid(dispatch.MultiRepoReviewUnsupported)
		}
		if !eligibleRole(req.Role, d.State) {
			return domain.Run{}, invalid("run role is ineligible for the dossier state")
		}
		ready, err := c.readyForDelivery(d)
		if err != nil {
			return domain.Run{}, err
		}
		asks, err := c.tx.Asks(ctx, &d.ID)
		if err != nil {
			return domain.Run{}, err
		}
		// An owed human check holds only confirmation; the probes and reviews behind it still run.
		if !ready || waitingForAsk(asks) {
			return domain.Run{}, invalid("dossier prerequisites are unresolved")
		}
		blocked, err := c.budgetBlocked(d)
		if err != nil {
			return domain.Run{}, err
		}
		if blocked {
			return domain.Run{}, invalid("dossier budget exhausted")
		}
		if d.State == domain.DossierOpen {
			d, err = c.setState(d, domain.DossierRunning, "dispatch")
			if err != nil {
				return domain.Run{}, err
			}
		}
		provenance := domain.RunFromScheduled
		run := domain.Run{
			ID: s.ids.NewID(), DossierID: &d.ID, Role: req.Role, Runtime: executor.Runtime,
			NodeID: executor.NodeID, LeaseEpoch: 1, RouterStateVer: "phase0-local",
			PolicyPackVer: d.PolicyPackVer, IntentRev: d.Intent.Rev, ReservedCost: req.ReservedCost,
			StartedAt: c.at, Provenance: &provenance,
		}
		if err := c.tx.InsertRun(ctx, run, c.event(domain.EventRunStarted, domain.EntityRun, run.ID, &d.ID)); err != nil {
			return domain.Run{}, err
		}
		return run, c.touch(d)
	})
}

func eligibleRole(role domain.RunRole, state domain.DossierState) bool {
	switch role {
	case domain.RunWorker:
		return state == domain.DossierOpen || state == domain.DossierRunning
	case domain.RunReviewer:
		return state == domain.DossierRunning || state == domain.DossierDelivered
	case domain.RunVerifier:
		return state == domain.DossierDelivered
	default:
		return false
	}
}

func deliveryClass(kind domain.ArtifactType) bool {
	return kind == domain.ArtifactCommit || kind == domain.ArtifactDeployReceipt
}

func validHash(hash domain.Hash) bool {
	return len(hash) == 64 && strings.Trim(string(hash), "0123456789abcdef") == ""
}

func validateArtifact(a domain.Artifact) error {
	if !validHash(a.SHA256) || a.CASRef != "cas:sha256:"+string(a.SHA256) || a.SchemaVer <= 0 || a.Size < 0 {
		return invalid("invalid artifact content address or metadata")
	}
	if a.SecretScan != domain.ScanClean && a.SecretScan != domain.ScanRedacted {
		return invalid("artifact lacks a clean or redacted scan")
	}
	switch a.Type {
	case domain.ArtifactPlan, domain.ArtifactDesign, domain.ArtifactPatch, domain.ArtifactCommit,
		domain.ArtifactTestReceipt, domain.ArtifactDeployReceipt, domain.ArtifactAcceptanceReceipt,
		domain.ArtifactReview, domain.ArtifactLog, domain.ArtifactContract, domain.ArtifactOther:
		return nil
	default:
		return invalid("unknown artifact type")
	}
}

type receiptEvidence struct {
	delivery    *domain.Hash
	artifacts   map[domain.Hash]domain.Artifact
	hashes      []domain.Hash
	paths       []string
	fileStats   []domain.FileStat
	fingerprint receiptFingerprint
}

func normalizeFileStats(raw []domain.FileStat) ([]domain.FileStat, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]domain.FileStat, 0, len(raw))
	for _, st := range raw {
		p := domain.NormalizeChangePath(st.Path)
		if p == "" || st.Added < 0 || st.Deleted < 0 {
			return nil, invalid("invalid receipt file stat")
		}
		var tests []string
		for _, name := range st.Tests {
			if trimmed := strings.TrimSpace(name); trimmed != "" {
				tests = append(tests, trimmed)
			}
		}
		if len(tests) > 0 {
			slices.Sort(tests)
			tests = slices.Compact(tests)
		}
		out = append(out, domain.FileStat{
			Path:    p,
			Added:   st.Added,
			Deleted: st.Deleted,
			Binary:  st.Binary,
			Tests:   tests,
		})
	}
	slices.SortFunc(out, func(a, b domain.FileStat) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

// enrichFileStatTests fills missing test names on test-file numstat entries by reading
// the verified patch artifact from CAS when available.
func enrichFileStatTests(ctx context.Context, blob cas.Store, evidence *receiptEvidence) {
	if blob == nil || len(evidence.fileStats) == 0 {
		return
	}
	needTests := false
	for _, st := range evidence.fileStats {
		if domain.IsTestFile(st.Path) && len(st.Tests) == 0 {
			needTests = true
			break
		}
	}
	if !needTests {
		return
	}
	var patch domain.Artifact
	for _, h := range evidence.hashes {
		if a := evidence.artifacts[h]; a.Type == domain.ArtifactPatch {
			patch = a
			break
		}
	}
	if patch.SHA256 == "" {
		return
	}
	content, err := blob.Get(ctx, patch.SHA256)
	if err != nil {
		return
	}
	header := []byte(string(patch.Type) + "\x00" + strconv.Itoa(patch.SchemaVer) + "\x00")
	body, ok := bytes.CutPrefix(content, header)
	if !ok {
		return
	}
	testsByFile := domain.ExtractDiffTests(body)
	if len(testsByFile) == 0 {
		return
	}
	for i := range evidence.fileStats {
		if len(evidence.fileStats[i].Tests) == 0 {
			if names := testsByFile[evidence.fileStats[i].Path]; len(names) > 0 {
				evidence.fileStats[i].Tests = names
			}
		}
	}
}

const patchWithheldField = "patch_withheld"

func validateReceipt(run domain.Run, req RunReceipt) (receiptEvidence, error) {
	switch req.Outcome {
	case domain.RunSucceeded, domain.RunFailed, domain.RunCancelled, domain.RunLeaseLost, domain.RunOutcomeUnknown:
	default:
		return receiptEvidence{}, invalid("unknown receipt outcome")
	}
	switch req.ErrorClass {
	case "", "quota", "auth", "environment", "failure", "cost_cap":
	default:
		return receiptEvidence{}, invalid("unknown receipt error class")
	}
	switch req.PatchWithheld {
	case "", domain.PatchWithheldSecretScan:
	default:
		return receiptEvidence{}, invalid("unknown receipt patch_withheld reason")
	}
	paths, err := orderedStrings(req.ChangedPaths)
	if err != nil {
		return receiptEvidence{}, err
	}
	fileStats, err := normalizeFileStats(req.FileStats)
	if err != nil {
		return receiptEvidence{}, err
	}
	if (req.Tokens != nil && *req.Tokens < 0) || (req.Cost == nil) != (req.CostBasis == nil) ||
		(req.Cost != nil && (!validCost(*req.Cost) || (*req.CostBasis != domain.BasisMeasured && *req.CostBasis != domain.BasisEstimated))) {
		return receiptEvidence{}, invalid("invalid receipt usage")
	}
	evidence := receiptEvidence{
		delivery: req.DeliverySHA256, artifacts: make(map[domain.Hash]domain.Artifact),
		hashes: []domain.Hash{}, paths: paths, fileStats: fileStats,
	}
	for _, a := range req.Artifacts {
		if err := validateArtifact(a); err != nil {
			return receiptEvidence{}, err
		}
		if previous, exists := evidence.artifacts[a.SHA256]; exists {
			if previous != a {
				return receiptEvidence{}, store.ErrConflict
			}
			continue
		}
		evidence.artifacts[a.SHA256] = a
		evidence.hashes = append(evidence.hashes, a.SHA256)
	}
	slices.Sort(evidence.hashes)
	if req.DeliverySHA256 != nil && (run.Role != domain.RunWorker || req.Outcome != domain.RunSucceeded ||
		!deliveryClass(evidence.artifacts[*req.DeliverySHA256].Type)) {
		return receiptEvidence{}, invalid("delivery requires a successful worker and a delivery-class artifact")
	}
	if req.PatchIdentity != "" && (req.DeliverySHA256 == nil || run.ShadowProposalID != nil ||
		!domain.ValidDigest(req.PatchIdentity) || evidence.artifacts[*req.DeliverySHA256].Type != domain.ArtifactCommit || len(req.RepoDeliveries) > 0) {
		return receiptEvidence{}, invalid("patch identity requires a single worker commit")
	}
	if len(req.Probes) > 0 && (run.Role != domain.RunVerifier || req.Outcome != domain.RunSucceeded) {
		return receiptEvidence{}, invalid("probe evidence requires a completed verifier")
	}
	if req.DeliverySHA256 == nil && len(req.RepoDeliveries) > 0 {
		return receiptEvidence{}, invalid("repository commits require a delivery manifest")
	}
	req.ChangedPaths = paths
	req.FileStats = fileStats
	req.Artifacts = make([]domain.Artifact, 0, len(evidence.hashes))
	for _, hash := range evidence.hashes {
		req.Artifacts = append(req.Artifacts, evidence.artifacts[hash])
	}
	req.Probes = append([]ProbeEvidence{}, req.Probes...)
	slices.SortFunc(req.Probes, func(a, b ProbeEvidence) int { return strings.Compare(string(a.CheckID), string(b.CheckID)) })
	if req.RetryAt != nil {
		req.RetryAt = new(req.RetryAt.UTC())
	}
	evidence.fingerprint, err = fingerprintReceipt(req, run.EndedAt != nil)
	if err != nil {
		return receiptEvidence{}, err
	}
	return evidence, nil
}

func leaseExpired(run domain.Run, at time.Time) bool {
	return run.LeaseExpiresAt != nil && !at.Before(*run.LeaseExpiresAt)
}

func canSubmitRun(actor domain.Principal, id domain.ID) bool {
	return actor.Kind == domain.PrincipalNode || (actor.Kind == domain.PrincipalRun && actor.ID == id)
}

// submissionRun loads the lease after the command has authorized the principal kind.
func (c command) submissionRun(id domain.ID) (domain.Run, error) {
	run, err := c.tx.Run(c.ctx, id)
	if err == nil && c.actor.Kind == domain.PrincipalNode && run.NodeID != c.actor.ID {
		return domain.Run{}, ErrForbidden
	}
	return run, err
}

func currentEpoch(run domain.Run, epoch int64) bool {
	return epoch > 0 && epoch == run.LeaseEpoch
}

func (c command) requireLiveSubmission(run domain.Run, epoch int64, kind string) error {
	if !currentEpoch(run, epoch) || leaseExpired(run, c.at) {
		return ErrStaleEpoch
	}
	if run.EndedAt != nil {
		return invalid(kind + " run has already ended")
	}
	return nil
}

func (s *service) RecordReceipt(ctx context.Context, actor domain.Principal, req RunReceipt) (domain.Run, error) {
	if !canSubmitRun(actor, req.RunID) {
		return domain.Run{}, ErrForbidden
	}
	var blocked error
	result, err := write(ctx, s, actor, func(c command) (domain.Run, error) {
		blocked = nil
		run, err := c.submissionRun(req.RunID)
		if err != nil {
			return domain.Run{}, err
		}
		// A completed receipt may replay after expiry, provided its epoch is still current.
		if !currentEpoch(run, req.LeaseEpoch) || (run.EndedAt == nil && leaseExpired(run, c.at)) {
			return domain.Run{}, ErrStaleEpoch
		}
		evidence, err := validateReceipt(run, req)
		if err != nil {
			return domain.Run{}, err
		}
		var completion domain.AuditRow
		if run.EndedAt != nil {
			completion, err = c.receiptCompletion(run)
			if err != nil {
				return domain.Run{}, err
			}
			if found, err := matchReceiptFingerprint(completion, evidence.fingerprint); found {
				return run, err
			}
		}
		var d domain.Dossier
		dossierless := run.DossierID == nil || run.ShadowProposalID != nil
		isolated := dossierless || run.Role == domain.RunAuditor
		// batchSuite is the one dossierless run that does carry probes: the full suite
		// against main, with no dossier delivery to tie them to (SPEC §4, requirement 3).
		batchSuite := run.DossierID == nil && run.ShadowProposalID == nil && run.Role == domain.RunVerifier
		if dossierless {
			if run.DossierID == nil && run.Role != domain.RunCoordinator && run.Role != domain.RunMerge && run.Role != domain.RunProposer && !batchSuite {
				return domain.Run{}, invalid("local run lacks a dossier")
			}
			if !batchSuite && (len(req.Probes) > 0 || evidence.delivery != nil ||
				(run.ShadowProposalID != nil && (len(evidence.hashes) > 0 || len(evidence.paths) > 0 || len(evidence.fileStats) > 0 || req.PatchWithheld != ""))) {
				return domain.Run{}, invalid("isolated run cannot carry dossier delivery, probes or live changes")
			}
			if batchSuite && evidence.delivery != nil {
				return domain.Run{}, invalid("batch-suite run cannot carry a dossier delivery")
			}
		} else {
			d, err = c.tx.Dossier(ctx, *run.DossierID)
			if err != nil {
				return domain.Run{}, err
			}
			if isolated && (len(req.Probes) > 0 || evidence.delivery != nil || len(evidence.paths) > 0 || len(evidence.fileStats) > 0 || req.PatchWithheld != "") {
				return domain.Run{}, invalid("auditor run cannot carry dossier delivery, probes or live changes")
			}
			if !isolated && d.Intent.Rev != run.IntentRev {
				return domain.Run{}, store.ErrConflict
			}
		}
		if run.EndedAt != nil {
			if req.Review != nil || req.PatchIdentity != "" {
				return run, store.ErrConflict
			}
			return run, c.replayLegacyReceipt(run, req, evidence, completion, isolated)
		}
		if s.cfg.CAS != nil {
			for _, artifact := range req.Artifacts {
				if err := s.cfg.CAS.Verify(ctx, artifact); err != nil {
					if errors.Is(err, cas.ErrSecretBlocked) {
						blocked = err
						return domain.Run{}, c.artifactEvent(domain.EventArtifactScanBlocked, artifact.SHA256, run.DossierID)
					}
					return domain.Run{}, err
				}
			}
			enrichFileStatTests(ctx, s.cfg.CAS, &evidence)
		}
		if isolated {
			saved, err := c.completeIsolatedRun(run, req, evidence)
			if err != nil {
				return saved, err
			}
			if batchSuite {
				c.s.notifyBatchSuiteResult(ctx, req.Probes)
			}
			if dossierless {
				return saved, nil
			}
			if err := c.observeReceipt(d, saved, req.ErrorClass); err != nil {
				return domain.Run{}, err
			}
			if c.s.fleetMode() && (req.ErrorClass == "quota" || req.ErrorClass == "auth") && saved.PoolID != "" {
				if err := c.openPoolCircuitForError(saved.PoolID, req.ErrorClass, req.RetryAt, d); err != nil {
					return domain.Run{}, err
				}
			}
			return saved, nil
		}
		if domain.TerminalState(d.State) || d.State == domain.DossierParked {
			return domain.Run{}, invalid("dossier cannot accept receipts")
		}
		if dispatch.UnsupportedReview(d, run.Role) && req.Outcome == domain.RunSucceeded {
			return domain.Run{}, invalid(dispatch.MultiRepoReviewUnsupported)
		}
		if evidence.delivery != nil {
			if err := validateRepositoryDelivery(d, req.RepoDeliveries, evidence); err != nil {
				return domain.Run{}, err
			}
			ready, err := c.readyForDelivery(d)
			if err != nil {
				return domain.Run{}, err
			}
			if !ready || (d.State != domain.DossierRunning && d.State != domain.DossierDelivered) {
				return domain.Run{}, invalid("dossier cannot accept delivery")
			}
		}
		if err := validateProbes(d, req.Probes, evidence); err != nil {
			return domain.Run{}, err
		}
		if s.cfg.Dispatch != nil && len(req.Probes) > 0 {
			// The pre-merge verifier runs concurrently with review, not after it (dossier
			// goal: run the reviewer and the pre-merge verifier concurrently), so its probe
			// receipt no longer needs `reviewed` -- only that something actually gates
			// verification: either a required check pending pre-merge, or a commit already
			// published that a post-merge verifier is checking.
			matches, err := dispatch.DeliveryRuns(ctx, c.tx, d)
			if err != nil {
				return domain.Run{}, err
			}
			if !dispatch.VerifierBeforeMerge(d) {
				runs, err := c.tx.Runs(ctx, &d.ID)
				if err != nil {
					return domain.Run{}, err
				}
				published, err := dispatch.DeliveryPublished(ctx, c.tx, d, dispatch.DeliveryReviewStatus{Runs: runs, Matches: matches})
				if err != nil {
					return domain.Run{}, err
				}
				if !published {
					return domain.Run{}, invalid("check requires completed delivery prerequisites")
				}
			}
			if run.LeaseExpiresAt != nil && !matches[run.ID] {
				return domain.Run{}, store.ErrConflict
			}
		}
		return c.completeRun(d, run, req, evidence)
	})
	if err != nil {
		return domain.Run{}, err
	}
	return result, blocked
}

func validateProbes(d domain.Dossier, probes []ProbeEvidence, evidence receiptEvidence) error {
	seen := make(map[domain.ID]bool)
	for _, p := range probes {
		if d.State != domain.DossierDelivered || d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev ||
			d.Delivery.ArtifactSHA256 != p.DeliverySHA256 || seen[p.CheckID] {
			return invalid("probe must identify a distinct check on the current delivery")
		}
		if _, ok := evidence.artifacts[p.EvidenceSHA256]; !ok {
			return invalid("probe evidence is missing from the receipt")
		}
		if !slices.ContainsFunc(d.Intent.Acceptance, func(check domain.Check) bool {
			return check.ID == p.CheckID && check.Kind.IsCommand()
		}) {
			return invalid("probe check is absent from the current intent")
		}
		switch p.Result {
		case domain.VerificationPass, domain.VerificationFail, domain.VerificationInconclusive:
		default:
			return invalid("invalid probe result")
		}
		seen[p.CheckID] = true
	}
	return nil
}

func (c command) recordReceiptArtifact(a domain.Artifact, dossierID *domain.ID) error {
	existing, err := c.tx.Artifact(c.ctx, a.SHA256)
	switch {
	case errors.Is(err, store.ErrNotFound):
		ev := c.event(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(a.SHA256), dossierID)
		ev.Detail.ArtifactHashes = []domain.Hash{a.SHA256}
		return c.tx.InsertArtifact(c.ctx, a, ev)
	case err != nil:
		return err
	case existing != a:
		return store.ErrConflict
	}
	return nil
}

func (c command) completeRun(d domain.Dossier, run domain.Run, req RunReceipt, evidence receiptEvidence) (domain.Run, error) {
	for _, hash := range evidence.hashes {
		if err := c.recordReceiptArtifact(evidence.artifacts[hash], &d.ID); err != nil {
			return domain.Run{}, err
		}
		link := domain.ArtifactLink{
			ID: c.s.ids.NewID(), ArtifactSHA256: hash, DossierID: d.ID,
			IntentRev: run.IntentRev, RunID: &run.ID, LinkedAt: c.at,
		}
		ev := c.event(domain.EventArtifactLinked, domain.EntityLink, link.ID, &d.ID)
		ev.Detail.RelatedIDs = []domain.ID{run.ID}
		ev.Detail.ArtifactHashes = []domain.Hash{hash}
		if err := c.tx.InsertArtifactLink(c.ctx, link, ev); err != nil {
			return domain.Run{}, err
		}
	}
	for _, input := range req.Probes {
		p := domain.ProbeResult{
			ID: c.s.ids.NewID(), DossierID: d.ID, IntentRev: run.IntentRev, DeliverySHA256: input.DeliverySHA256,
			CheckID: input.CheckID, RunID: run.ID, EvidenceSHA256: input.EvidenceSHA256,
			Result: input.Result, RecordedAt: c.at,
		}
		ev := c.event(domain.EventProbeRecorded, domain.EntityProbe, p.ID, &d.ID)
		ev.Detail.RelatedIDs = []domain.ID{run.ID, p.CheckID}
		ev.Detail.ArtifactHashes = []domain.Hash{p.DeliverySHA256, p.EvidenceSHA256}
		if input.ReusedFrom != "" {
			// The probe table has no reused_from column (it is a diagnostic of this
			// attempt, not part of the stored result), so the reuse is recorded on the
			// audit event instead (SPEC §4, requirement 2): the receipt still shows it.
			ev.Detail.ReasonCode = "reused_from:" + string(input.ReusedFrom)
		}
		if err := c.tx.InsertProbeResult(c.ctx, p, ev); err != nil {
			return domain.Run{}, err
		}
	}
	probes, err := c.tx.ProbeResults(c.ctx, d.ID)
	if err != nil {
		return domain.Run{}, err
	}
	if len(req.Probes) > 0 {
		// A probe result updates any attempt waiting on it in the same transaction it is
		// recorded in (K3): an attempt appended before the suite probe returned must not
		// keep a stale verification once the probe lands.
		d, err = c.refreshAttemptVerifications(d, probes, "probe_result_recorded")
		if err != nil {
			return domain.Run{}, err
		}
	}
	if err := c.recordReviewDisposition(d, run, req, evidence); err != nil {
		return domain.Run{}, err
	}
	run, err = c.settleReceipt(run, req, evidence)
	if err != nil {
		return domain.Run{}, err
	}
	// A worker with delivery evidence is scored when that delivery is judged.
	if evidence.delivery == nil {
		if err := c.observeReceipt(d, run, req.ErrorClass); err != nil {
			return domain.Run{}, err
		}
	}
	if c.s.fleetMode() {
		if err := c.releaseRunPathClaims(run.ID, "run_completed"); err != nil {
			return domain.Run{}, err
		}
		if len(evidence.paths) > 0 && len(d.RepoTargets) == 1 {
			merged := append(slices.Clone(d.RepoTargets[0].PathsHint), evidence.paths...)
			slices.Sort(merged)
			merged = slices.Compact(merged)
			if !slices.Equal(d.RepoTargets[0].PathsHint, merged) {
				next := d
				next.RepoTargets = slices.Clone(d.RepoTargets)
				next.RepoTargets[0].PathsHint = merged
				d, err = c.save(d, next, domain.EventRunReceipt, domain.EventDetail{
					ReasonCode: "changed_paths",
					RelatedIDs: []domain.ID{run.ID},
				})
				if err != nil {
					return domain.Run{}, err
				}
			}
		}
		if run.Role == domain.RunReviewer && req.Outcome == domain.RunFailed && (req.ErrorClass == "" || req.ErrorClass == "failure") {
			d, err = c.evaluateAcceptance(d)
			if err != nil {
				return domain.Run{}, err
			}
			return run, c.touch(d)
		}
		if run.Role == domain.RunMerge && req.Outcome == domain.RunFailed &&
			(req.ErrorClass == "" || req.ErrorClass == "failure") {
			runs, err := c.tx.Runs(c.ctx, &d.ID)
			if err != nil {
				return domain.Run{}, err
			}
			stop, err := dispatch.MergeRetryStopReason(c.ctx, c.tx, d, runs)
			if err != nil {
				return domain.Run{}, err
			}
			if stop != "" {
				return run, c.openMergeStopAsk(d, stop)
			}
			// A failed merge that does not trip the retry limit -- most often a speculative
			// rejection, which MergeRetryStopReason never counts -- is requeued here instead
			// of waiting on the maintenance sweep's own reconcileDelivery pass: the fresh merge
			// run re-fetches the target tip and auto-rebases onto it, so the dossier never
			// idles delivered with no queued run (dossier goal: a speculative rejection must
			// requeue the merge, not stall). A speculative rejection streak is throttled with
			// an exponential backoff, and once it runs long enough to trip
			// dispatch.SpeculativeMergeRunsPerHourLimit the kernel stops trusting the node's
			// race guess and routes the delivery to the existing merge-conflict rebase rework
			// instead of requeuing again (dossier goal, requirements 1-3). tryEnqueue is a
			// no-op once a worker rework or another merge run has already made this dossier
			// (or role) ineligible.
			hold, conflict, err := dispatch.SpeculativeMergeRequeueBackoff(c.ctx, c.tx, d, runs, c.at)
			if err != nil {
				return domain.Run{}, err
			}
			switch {
			case conflict:
				effects, err := c.tx.SideEffects(c.ctx, &d.ID)
				if err != nil {
					return domain.Run{}, err
				}
				idx := slices.IndexFunc(effects, func(se domain.SideEffect) bool { return se.RunID == run.ID })
				if idx < 0 {
					break
				}
				if d, err = c.reworkMergeConflict(d, effects[idx]); err != nil {
					return domain.Run{}, err
				}
			case hold:
				// The backoff has not elapsed; the maintenance sweep's reconcileDelivery
				// pass requeues the merge once it has, the same path a speculative rejection
				// used before this inline requeue existed.
			default:
				pools, err := c.currentPools()
				if err != nil {
					return domain.Run{}, err
				}
				if _, err := c.tryEnqueue(d, domain.RunMerge, nil, domain.RunFromScheduled, pools); err != nil {
					return domain.Run{}, err
				}
				d, err = c.tx.Dossier(c.ctx, d.ID)
				if err != nil {
					return domain.Run{}, err
				}
			}
		}
		if req.ErrorClass != "" {
			d, err := c.handleFleetReceiptError(d, run, req, evidence)
			if err != nil {
				return domain.Run{}, err
			}
			return run, c.touch(d)
		}
		if run.Role == domain.RunWorker && req.Outcome == domain.RunFailed && c.s.cfg.Coord != nil {
			if err := c.noteWakeTrigger(d, domain.WakeAcceptanceFailure, "worker failed"); err != nil {
				return domain.Run{}, err
			}
			d, err := c.tx.Dossier(c.ctx, d.ID)
			if err != nil {
				return domain.Run{}, err
			}
			return run, c.touch(d)
		}
		if run.Role == domain.RunWorker && req.Outcome == domain.RunSucceeded {
			var err error
			// A worker's own success receipt and artifact hashes are never sufficient evidence
			// by themselves (SPEC K7): verification is derived only from the probe results
			// recorded against this delivery's artifacts, so a required suite probe that fails
			// later is never masked by an earlier "worker_succeeded" pass.
			d, err = c.appendAttempt(d, domain.Attempt{
				IntentRev:           run.IntentRev,
				Approach:            attemptApproachOrNotReported(req.Approach),
				RunIDs:              []domain.ID{run.ID},
				ArtifactHashes:      slices.Clone(evidence.hashes),
				Verification:        deriveAttemptVerification(d.Intent.Acceptance, probes, run.IntentRev, evidence.hashes),
				CountsAgainstBudget: false,
				RouterStateVer:      run.RouterStateVer,
				PolicyPackVer:       run.PolicyPackVer,
				DecidedBy:           l0,
			}, "worker_succeeded")
			if err != nil {
				return domain.Run{}, err
			}
		}
	}
	if evidence.delivery != nil {
		d, err = c.deliver(d, *evidence.delivery, "run_receipt", run.ID)
	} else {
		d, err = c.refreshWait(d)
		if err == nil && len(req.Probes) > 0 {
			d, err = c.evaluateAcceptance(d)
		}
	}
	if err != nil {
		return domain.Run{}, err
	}
	if req.Outcome == domain.RunSucceeded {
		if run.Role == domain.RunReviewer || run.Role == domain.RunMerge {
			d, err = c.evaluateAcceptance(d)
			if err != nil {
				return domain.Run{}, err
			}
		}
		if run.Role == domain.RunMerge {
			// Counts toward the batch-suite trigger (SPEC §4, requirement 3): a soft,
			// in-process throttle, not a ledger mutation, so it is bumped outside the
			// transaction's own K3 guarantees.
			c.s.recordMergeCompletion(c.at)
		}
		d, err = c.reconcileDelivery(d, nil)
		if err != nil {
			return domain.Run{}, err
		}
	}
	return run, c.touch(d)
}

func validateRepositoryDelivery(d domain.Dossier, repos []domain.RepositoryDelivery, evidence receiptEvidence) error {
	if len(d.RepoTargets) <= 1 && len(repos) == 0 {
		return nil
	}
	if len(repos) != len(d.RepoTargets) || *evidence.delivery != domain.SHA256Hex(plugin.DeliveryManifest(repos)) {
		return invalid("delivery requires a manifest covering every repository target")
	}
	for i, repo := range repos {
		if repo.RepoID != d.RepoTargets[i].RepoID || evidence.artifacts[repo.CommitSHA256].Type != domain.ArtifactCommit {
			return invalid("delivery manifest must pin each target's commit in publication order")
		}
	}
	return nil
}

func (c command) completeIsolatedRun(run domain.Run, req RunReceipt, evidence receiptEvidence) (domain.Run, error) {
	for _, hash := range evidence.hashes {
		if err := c.recordReceiptArtifact(evidence.artifacts[hash], nil); err != nil {
			return domain.Run{}, err
		}
	}
	run, err := c.settleReceipt(run, req, evidence)
	if err != nil {
		return domain.Run{}, err
	}
	if c.s.fleetMode() && run.Role == domain.RunCoordinator && run.ShardKey != "" {
		if err := c.finishCoordinator(run, "coordinator_completed"); err != nil {
			return domain.Run{}, err
		}
	}
	return run, nil
}

func (c command) settleReceipt(run domain.Run, req RunReceipt, evidence receiptEvidence) (domain.Run, error) {
	ended := later(c.at, run.StartedAt)
	run.EndedAt, run.Outcome = &ended, &req.Outcome
	run.Tokens, run.Cost, run.CostBasis = req.Tokens, req.Cost, req.CostBasis
	if req.SessionID != "" {
		run.SessionID = req.SessionID
	}
	if req.WorktreePath != "" {
		run.WorktreePath = req.WorktreePath
	}
	run.InstructionSurfaceDigest = strings.TrimSpace(req.InstructionSurfaceDigest)
	deviation, _ := json.Marshal(evolution.InstructionPinDeviation(run.PinnedInstructionSurfaceDigest, run.InstructionSurfaceDigest, c.at))
	ev := c.event(domain.EventRunCompleted, domain.EntityRun, run.ID, run.DossierID)
	ev.Detail.ReasonCode = req.ErrorClass
	raw, _ := json.Marshal(evidence.fingerprint.v1)
	version, _ := json.Marshal(receiptFingerprintVersion)
	ev.Detail.Changes = []domain.FieldChange{
		{Field: receiptFingerprintField, After: raw},
		{Field: receiptFingerprintVersionField, After: version},
		{Field: "instruction_pin_deviation", After: deviation},
	}
	if req.ErrorMessage != "" {
		message, _ := domain.RedactText(req.ErrorMessage)
		raw, _ := json.Marshal(message)
		ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: domain.ReceiptErrorMessageField, After: raw})
	}
	if run.DossierID == nil || run.Role == domain.RunAuditor {
		ev.Detail.ArtifactHashes = evidence.hashes
	} else if evidence.delivery != nil {
		ev.Detail.ArtifactHashes = []domain.Hash{*evidence.delivery}
	}
	if len(req.ChangedPaths) > 0 {
		raw, _ := json.Marshal(req.ChangedPaths)
		ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: dispatch.ChangedPathsField, After: raw})
	}
	if len(evidence.fileStats) > 0 {
		raw, err := json.Marshal(evidence.fileStats)
		if err != nil {
			return domain.Run{}, err
		}
		ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: dispatch.FileStatsField, After: raw})
	}
	if req.PatchIdentity != "" {
		raw, _ := json.Marshal(req.PatchIdentity)
		ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: dispatch.PatchIdentityField, After: raw})
	}
	if req.PatchWithheld != "" {
		raw, err := json.Marshal(req.PatchWithheld)
		if err != nil {
			return domain.Run{}, err
		}
		ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: patchWithheldField, After: raw})
	}
	if len(req.RepoDeliveries) > 0 {
		raw, err := json.Marshal(req.RepoDeliveries)
		if err != nil {
			return domain.Run{}, err
		}
		ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: "repo_deliveries", After: raw})
	}
	if err := c.tx.UpdateRun(c.ctx, run.LeaseEpoch, run, ev); err != nil {
		return domain.Run{}, err
	}
	return run, c.revokeDrainedNodeTokens(run.NodeID)
}

func (c command) receiptCompletion(run domain.Run) (domain.AuditRow, error) {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: run.DossierID, Kinds: []domain.EventKind{domain.EventRunCompleted}})
	if err != nil {
		return domain.AuditRow{}, err
	}
	for _, row := range rows {
		if row.EntityID == run.ID {
			return row, nil
		}
	}
	return domain.AuditRow{}, nil
}

func (c command) handleFleetReceiptError(d domain.Dossier, run domain.Run, req RunReceipt, evidence receiptEvidence) (domain.Dossier, error) {
	// The broker's scope check is configuration. A node that still labels it auth
	// must not open the credential circuit or take the quota retry path.
	scopeRejected := dispatch.ScopeRejectedText(req.ErrorMessage)
	if scopeRejected && req.ErrorClass != "failure" {
		req.ErrorClass = string(plugin.ErrorEnvironment)
	}
	if req.ErrorClass == "failure" {
		if run.Role == domain.RunMerge {
			effects, err := c.tx.SideEffects(c.ctx, &d.ID)
			if err != nil {
				return domain.Dossier{}, err
			}
			if slices.ContainsFunc(effects, func(se domain.SideEffect) bool {
				return se.RunID == run.ID && awaitingSideEffectAuthorization(se, d)
			}) {
				return c.refreshWait(d)
			}
			// A rejection L0 already handled mechanically -- a conflict sent to rebase-only
			// rework (reworkMergeConflict) or a transient one whose merge is requeued with
			// backoff -- is not an acceptance failure, so it does not wake L2.
			if slices.ContainsFunc(effects, func(se domain.SideEffect) bool {
				return se.RunID == run.ID && se.Action == domain.ActionMerge && se.State == domain.SideEffectFenceRejected &&
					(se.Reason == merge.ReasonRebaseConflict || se.Reason == merge.ReasonSpeculativeRejected)
			}) {
				return c.tx.Dossier(c.ctx, d.ID)
			}
		}
		detail := "runtime failure"
		if msg := strings.TrimSpace(req.ErrorMessage); msg != "" {
			redacted, _ := domain.RedactText(msg)
			detail = redacted
		}
		if err := c.noteWakeTrigger(d, domain.WakeAcceptanceFailure, detail); err != nil {
			return domain.Dossier{}, err
		}
		return c.tx.Dossier(c.ctx, d.ID)
	}
	// quota, environment, and auth failures are kernel-classified without consuming rework budget.
	pools, err := c.currentPools()
	if err != nil {
		return domain.Dossier{}, err
	}
	if c.s.cfg.Dispatch == nil {
		return domain.Dossier{}, invalid("fleet dispatch scheduler is unavailable")
	}
	evidenceRefs := make([]string, 0, len(evidence.hashes))
	for _, h := range evidence.hashes {
		evidenceRefs = append(evidenceRefs, string(h))
	}
	// Only a merge environment failure needs its cause on the attempt. Other classes
	// keep the class name: an adapter diagnostic is not a hypothesis (K5).
	class := plugin.ErrorClass(req.ErrorClass)
	var reason string
	if scopeRejected || (run.Role == domain.RunMerge && class == plugin.ErrorEnvironment) {
		reason, _ = domain.RedactText(strings.TrimSpace(req.ErrorMessage))
	}
	res, err := c.s.cfg.Dispatch.ClassifyKernelFailure(c.ctx, c.tx, dispatch.KernelFailureRequest{
		Run:        run,
		Dossier:    d,
		ErrorClass: req.ErrorClass,
		Reason:     reason,
		Evidence:   evidenceRefs,
		Pools:      pools,
		Now:        c.at,
	})
	if err != nil {
		return domain.Dossier{}, err
	}
	var poolToOpen domain.ID
	switch {
	case res.OpenPoolID != nil && *res.OpenPoolID != "":
		poolToOpen = *res.OpenPoolID
	case class == plugin.ErrorQuota || class == plugin.ErrorAuth:
		poolToOpen = run.PoolID
	}

	if poolToOpen != "" {
		if err := c.openPoolCircuitForError(poolToOpen, req.ErrorClass, req.RetryAt, d); err != nil {
			return domain.Dossier{}, err
		}
	}

	// Enforce SPEC §4.5–§4.6: quota/environment/auth (and a legacy cost_cap) never
	// consume rework budget.
	res.Attempt.CountsAgainstBudget = false
	saved, err := c.appendAttempt(d, res.Attempt, req.ErrorClass)
	if err != nil {
		return domain.Dossier{}, err
	}
	switch {
	case res.EnvironmentStop != "":
		if err := c.stopForEnvironment(saved, res.EnvironmentStop); err != nil {
			return domain.Dossier{}, err
		}
		return c.tx.Dossier(c.ctx, saved.ID)
	case scopeRejected || res.MergeRetryStop != "":
		if err := c.openMergeStopAsk(saved, res.MergeRetryStop); err != nil {
			return domain.Dossier{}, err
		}
		return c.tx.Dossier(c.ctx, saved.ID)
	}
	return saved, nil
}

func (c command) openPoolCircuitForError(poolID domain.ID, errClass string, retryAt *time.Time, d domain.Dossier) error {
	pool, err := c.tx.Pool(c.ctx, poolID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if pool.Unavailable == poolRetired {
		return nil
	}
	wasOpen := pool.Circuit == domain.CircuitOpen
	decision := c.classifyProbe(pool, broker.ProbeInput{
		PoolID:     pool.ID,
		OK:         false,
		ErrorClass: errClass,
		RetryAt:    cloneTimePtr(retryAt),
		At:         c.at,
	})
	snap := normalizePoolSnapshot(decision.Snapshot, pool, c.at)
	if wasOpen && pool.IncidentID != "" {
		// Keep one incident per open circuit (SPEC §8.5).
		snap.IncidentID = pool.IncidentID
		decision.CircuitOpened = false
	}
	if poolSnapshotChanged(pool, snap) {
		ev := c.event(domain.EventPoolProbeRecorded, domain.EntityPool, snap.ID, &d.ID)
		ev.Detail.ReasonCode = errClass
		if err := c.tx.UpsertPool(c.ctx, snap, ev); err != nil {
			return err
		}
	}
	if decision.CircuitOpened && !wasOpen {
		openEv := c.event(domain.EventPoolCircuitOpened, domain.EntityPool, snap.ID, &d.ID)
		openEv.Detail.ReasonCode = errClass
		if snap.IncidentID != "" {
			openEv.Detail.RelatedIDs = []domain.ID{snap.IncidentID}
		}
		if err := c.tx.AppendEvent(c.ctx, openEv); err != nil {
			return err
		}
	}
	alertKind := domain.AlertFailover
	if errClass == "auth" {
		alertKind = domain.AlertCredentialInvalid
	}
	if decision.RaiseAlertKind != nil {
		alertKind = *decision.RaiseAlertKind
	}
	tier, key, msg := poolAlertSpec(alertKind, snap.ID)
	pid := snap.ID
	_, err = c.upsertOperationalAlert(alertKind, key, d.Owner, tier, msg, []domain.ID{d.ID}, &pid)
	return err
}

// reconcileDelivery stages the outstanding follow-ups for the current delivery.
func (c command) reconcileDelivery(d domain.Dossier, pools []domain.PoolSnapshot) (domain.Dossier, error) {
	if c.s.cfg.Dispatch == nil || d.State != domain.DossierDelivered || d.Delivery == nil ||
		d.WaitingOn == domain.WaitL2 || d.WaitingOn == domain.WaitL3 {
		return d, nil
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDossierStateChanged}})
	if err != nil {
		return d, err
	}
	if !slices.ContainsFunc(rows, func(row domain.AuditRow) bool {
		return (row.Detail.ReasonCode == "run_receipt" || row.Detail.ReasonCode == "observed_commit") &&
			slices.Contains(row.Detail.ArtifactHashes, d.Delivery.ArtifactSHA256)
	}) {
		return d, nil
	}
	review, err := dispatch.DeliveryReview(c.ctx, c.tx, d)
	if err != nil {
		return d, err
	}
	if review.Failed {
		result, err := c.acceptanceWithReview(d, review)
		if err != nil {
			return domain.Dossier{}, err
		}
		return c.applyAcceptance(d, result)
	}
	asks, err := c.tx.Asks(c.ctx, &d.ID)
	if err != nil || waitingForAsk(asks) {
		return d, err
	}
	effects, err := c.tx.SideEffects(c.ctx, &d.ID)
	if err != nil || slices.ContainsFunc(effects, func(se domain.SideEffect) bool {
		return se.State == domain.SideEffectOutcomeUnknown
	}) {
		return d, err
	}
	runs, matches := review.Runs, review.Matches
	for _, se := range effects {
		if matches[se.RunID] && awaitingSideEffectAuthorization(se, d) && !approvedSideEffect(asks, d.Owner, se.OpID) {
			if needsReplacementAuthorization(asks, d.Owner, se.OpID) {
				if err := c.openMergeAuthorizationAsk(d, se.OpID, se.Target); err != nil {
					return d, err
				}
				return c.tx.Dossier(c.ctx, d.ID)
			}
			return d, nil
		}
	}
	inconclusive, err := c.inconclusiveVerifiers(d)
	if err != nil {
		return d, err
	}
	active, succeeded := make(map[domain.RunRole]bool), make(map[domain.RunRole]bool)
	var worked bool
	for _, run := range runs {
		if run.ShadowProposalID != nil || run.IntentRev != d.Intent.Rev {
			continue
		}
		active[run.Role] = active[run.Role] || run.EndedAt == nil
		worked = worked || (run.Role == domain.RunWorker && run.LeaseExpiresAt != nil &&
			run.Outcome != nil && *run.Outcome == domain.RunSucceeded)
		// Verifier completeness is judged per required check from its latest result
		// (dispatch.RequiredCommandChecksPass), not from whether some one matching run as a
		// whole completed: only Merge and Reviewer stay OR-over-runs here.
		succeeded[run.Role] = succeeded[run.Role] ||
			(matches[run.ID] && run.Outcome != nil && *run.Outcome == domain.RunSucceeded)
	}
	// The observer can see a worker commit before its receipt arrives.
	if active[domain.RunWorker] || (len(d.RepoTargets) == 0 && !worked) {
		return d, nil
	}
	reviewed := review.Cleared
	published, err := dispatch.DeliveryPublished(c.ctx, c.tx, d, review)
	if err != nil {
		return d, err
	}
	if review.Small {
		if err := c.noteDecision(d, reasonSmallDeliverySkipsReviewer); err != nil {
			return d, err
		}
	}

	beforeMerge := dispatch.VerifierBeforeMerge(d)
	var roles []domain.RunRole
	var escalateMergeScope bool
	// Review is queued unconditionally whenever it is still outstanding, whatever else is
	// (dossier goal: run the reviewer and the pre-merge verifier concurrently -- the switch
	// below decides the verifier/merge side independently, never gating this on it).
	unsupported := !reviewed && dispatch.UnsupportedReview(d, domain.RunReviewer)
	if !reviewed && !unsupported {
		roles = append(roles, domain.RunReviewer)
	}
	switch {
	case !published:
		// MutationAllowsMerge judges every required command check from its latest result on
		// this delivery's pre-merge (worker) leg, including "no result yet" (SPEC K7): not
		// ready covers both no verifier having run at all and a required check's latest
		// result -- Fail or Inconclusive alike -- falling short, so either way a fresh
		// verifier is still owed instead of merge silently never being retried.
		ready, err := dispatch.MutationAllowsMerge(c.ctx, c.tx, d)
		if err != nil {
			return d, err
		}
		if !ready {
			// Not ready can only mean VerifierBeforeMerge(d): the function returns true
			// immediately otherwise. Queuing it here, alongside the reviewer queued above
			// when review is also outstanding, is what makes the two run concurrently.
			roles = append(roles, domain.RunVerifier)
		} else if reviewed {
			roles = append(roles, domain.RunMerge)
		}
		if len(roles) > 1 {
			if err := c.noteDecision(d, reasonReviewerVerifierConcurrent); err != nil {
				return d, err
			}
		}
	case reviewed:
		// Both review and publication are settled: the only work left is the post-merge leg.
		// No repository target means a merge lease would carry an empty RepoID
		// and the broker would reject it on every retry. A commit still needs a
		// repository: ask once and do not lease. Design deliveries do not.
		if !succeeded[domain.RunMerge] && len(d.RepoTargets) == 0 {
			needs, err := c.deliveryNeedsMerge(d)
			if err != nil {
				return d, err
			}
			escalateMergeScope = needs
		}
		if slices.ContainsFunc(d.Intent.Acceptance, func(check domain.Check) bool {
			return (check.Kind == domain.CheckMutation && !beforeMerge) ||
				(check.Required && (check.Kind == domain.CheckProbe || check.Kind == ""))
		}) {
			eligible := matches
			sameTree := false
			if beforeMerge {
				sameTree, err = dispatch.SamePublishedTree(c.ctx, c.tx, d, matches)
				if err != nil {
					return d, err
				}
				if !sameTree {
					publishedRuns, err := dispatch.PublishedVerifierRuns(c.ctx, c.tx, d)
					if err != nil {
						return d, err
					}
					eligible = publishedRuns
				}
			}
			verified, err := dispatch.RequiredCommandChecksPass(c.ctx, c.tx, d, eligible)
			if err != nil {
				return d, err
			}
			if !verified {
				roles = append(roles, domain.RunVerifier)
			} else if sameTree {
				// The merge fast-forwarded to the exact tree the pre-merge verifier already
				// passed (SPEC §4.9): no rebase, no combined batch, so the post-merge verifier
				// this branch would otherwise queue is skipped (dossier goal #2).
				if err := c.noteDecision(d, reasonPostMergeVerifierSkippedSameTree); err != nil {
					return d, err
				}
			}
		}
	}
	if len(roles) > 0 && pools == nil {
		pools, err = c.currentPools()
		if err != nil {
			return d, err
		}
	}
	for _, role := range roles {
		if role == domain.RunMerge {
			stop, err := dispatch.MergeRetryStopReason(c.ctx, c.tx, d, runs)
			if err != nil {
				return d, err
			}
			if stop != "" {
				if err := c.openMergeStopAsk(d, stop); err != nil {
					return d, err
				}
				return c.tx.Dossier(c.ctx, d.ID)
			}
		}
		if active[role] {
			continue
		}
		var failoverFrom *domain.ID
		if role == domain.RunVerifier {
			var hold bool
			if hold, failoverFrom, err = c.environmentRetry(d, runs, inconclusive); err != nil || hold {
				if err != nil {
					return d, err
				}
				return c.tx.Dossier(c.ctx, d.ID)
			}
		}
		if _, err := c.tryEnqueue(d, role, failoverFrom, domain.RunFromScheduled, pools); err != nil {
			return d, err
		}
		d, err = c.tx.Dossier(c.ctx, d.ID)
		if err != nil || d.State != domain.DossierDelivered {
			return d, err
		}
	}
	// Keep independent probes runnable, and expose the hold once on the normal wait view.
	if unsupported && d.WaitingOn == domain.WaitNone {
		return c.setWaiting(d, domain.WaitNode, dispatch.MultiRepoReviewUnsupported)
	}
	if escalateMergeScope {
		if err := c.openMergeScopeAsk(d); err != nil {
			return d, err
		}
		d, err = c.tx.Dossier(c.ctx, d.ID)
		if err != nil {
			return d, err
		}
	}
	return d, nil
}

// scheduleProbeRetry leases one fresh verifier to re-run a required probe check that just failed
// for the first time on this delivery, pre-merge or post-merge alike: a flake check, not rework,
// so it never counts against the §4.5 rework budget. A verifier already in flight for this intent
// covers the retry, so this is a no-op then. Enqueueing is itself a no-op without a configured
// Dispatch.
func (c command) scheduleProbeRetry(d domain.Dossier) error {
	runs, err := c.tx.Runs(c.ctx, &d.ID)
	if err != nil {
		return err
	}
	for _, run := range runs {
		if run.Role == domain.RunVerifier && run.IntentRev == d.Intent.Rev &&
			run.ShadowProposalID == nil && run.EndedAt == nil {
			return nil
		}
	}
	pools, err := c.currentPools()
	if err != nil {
		return err
	}
	_, err = c.tryEnqueue(d, domain.RunVerifier, nil, domain.RunFromScheduled, pools)
	return err
}

// environmentRetryBackoff spaces the fresh verifier runs that follow an environment-inconclusive
// probe round; after len(environmentRetryBackoff) consecutive rounds the dossier is held on its node.
var environmentRetryBackoff = []time.Duration{2 * time.Minute, 5 * time.Minute, 15 * time.Minute}

// inconclusiveVerifiers maps each verifier run with an inconclusive probe on a required check of
// the current delivery to when it was recorded. A probe is inconclusive only when its command
// could not run (exit 126/127, no checkout), so these runs say something about the node, not
// about the delivery. An optional (required:false) check's result never decides completion (SPEC
// K7): it must not affect a verifier's completeness or its eligibility for an environment retry,
// so an inconclusive result tied to one is excluded here.
func (c command) inconclusiveVerifiers(d domain.Dossier) (map[domain.ID]time.Time, error) {
	required := make(map[domain.ID]bool, len(d.Intent.Acceptance))
	for _, check := range d.Intent.Acceptance {
		if check.Required && check.Kind.IsCommand() {
			required[check.ID] = true
		}
	}
	probes, err := c.tx.ProbeResults(c.ctx, d.ID)
	if err != nil {
		return nil, err
	}
	out := make(map[domain.ID]time.Time)
	for _, p := range probes {
		if p.Result == domain.VerificationInconclusive && p.IntentRev == d.Intent.Rev &&
			p.DeliverySHA256 == d.Delivery.ArtifactSHA256 && required[p.CheckID] {
			out[p.RunID] = p.RecordedAt
		}
	}
	return out, nil
}

// environmentRetry decides whether a verifier may be leased now. Consecutive environment-
// inconclusive runs are retried after a backoff on a different node when one exists (failoverFrom);
// the third holds the dossier with waiting_on=node instead of escalating (K7: the reason is recorded).
func (c command) environmentRetry(d domain.Dossier, runs []domain.Run, inconclusive map[domain.ID]time.Time) (hold bool, failoverFrom *domain.ID, err error) {
	var verifiers []domain.Run
	for _, run := range runs {
		if run.Role == domain.RunVerifier && run.ShadowProposalID == nil && run.IntentRev == d.Intent.Rev && run.EndedAt != nil {
			verifiers = append(verifiers, run)
		}
	}
	slices.SortStableFunc(verifiers, func(a, b domain.Run) int { return a.StartedAt.Compare(b.StartedAt) })
	n := 0
	for i := len(verifiers) - 1; i >= 0; i-- {
		if _, ok := inconclusive[verifiers[i].ID]; !ok {
			break
		}
		n++
	}
	if n == 0 {
		return false, nil, nil
	}
	last := verifiers[len(verifiers)-1]
	if n >= len(environmentRetryBackoff) {
		if missingBase, err := c.failOnBaseMissingMergeBase(d, last.ID); err != nil {
			return false, nil, err
		} else if missingBase {
			// Never hold on a fail_on_base check with no recorded merge base: its post-merge
			// leg can only be Inconclusive from the delivery leg itself, never from the base it
			// no longer runs (SPEC §3.4, K7), so retrying it every sweep is never an environment
			// problem worth parking the dossier for.
			return false, nil, nil
		}
		if d.WaitingOn != domain.WaitNode {
			_, err = c.setWaiting(d, domain.WaitNode, "environment_probe_inconclusive")
		}
		return true, nil, err
	}
	return c.at.Before(inconclusive[last.ID].Add(environmentRetryBackoff[n-1])), &last.ID, nil
}

func (c command) deliveryNeedsMerge(d domain.Dossier) (bool, error) {
	if d.Delivery == nil || d.Delivery.ArtifactSHA256 == "" {
		return false, nil
	}
	art, err := c.tx.Artifact(c.ctx, d.Delivery.ArtifactSHA256)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return art.Type == domain.ArtifactCommit, nil
}

func sameOptional[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func (c command) replayLegacyReceipt(run domain.Run, req RunReceipt, evidence receiptEvidence, completion domain.AuditRow, isolated bool) error {
	if !sameOptional(run.Outcome, &req.Outcome) || !sameOptional(run.Tokens, req.Tokens) ||
		!sameOptional(run.Cost, req.Cost) || !sameOptional(run.CostBasis, req.CostBasis) ||
		(req.SessionID != "" && run.SessionID != req.SessionID) ||
		(req.WorktreePath != "" && run.WorktreePath != req.WorktreePath) {
		return store.ErrConflict
	}
	if !isolated {
		var delivery []domain.Hash
		if evidence.delivery != nil {
			delivery = []domain.Hash{*evidence.delivery}
		}
		if completion.EventID == "" || !slices.Equal(completion.Detail.ArtifactHashes, delivery) {
			return store.ErrConflict
		}
		links, err := c.tx.ArtifactLinks(c.ctx, *run.DossierID)
		if err != nil {
			return err
		}
		var hashes []domain.Hash
		for _, link := range links {
			if link.RunID != nil && *link.RunID == run.ID {
				hashes = append(hashes, link.ArtifactSHA256)
			}
		}
		slices.Sort(hashes)
		if !slices.Equal(hashes, evidence.hashes) {
			return store.ErrConflict
		}
	}
	for _, hash := range evidence.hashes {
		a, err := c.tx.Artifact(c.ctx, hash)
		if err != nil {
			return err
		}
		if a != evidence.artifacts[hash] {
			return store.ErrConflict
		}
	}
	if isolated {
		return nil
	}
	probes, err := c.tx.ProbeResults(c.ctx, *run.DossierID)
	if err != nil {
		return err
	}
	byCheck := make(map[domain.ID]ProbeEvidence)
	for _, p := range probes {
		if p.RunID == run.ID {
			byCheck[p.CheckID] = ProbeEvidence{
				DeliverySHA256: p.DeliverySHA256, CheckID: p.CheckID,
				EvidenceSHA256: p.EvidenceSHA256, Result: p.Result,
			}
		}
	}
	for _, p := range req.Probes {
		// ReusedFrom is never persisted (it is a diagnostic of how this attempt at the
		// probe obtained its result, not the result itself), so it is not part of the
		// stored comparison: a replay that recomputes the same result by reuse where the
		// original run executed the command, or the reverse, is still the same receipt.
		p.ReusedFrom = ""
		if prior, ok := byCheck[p.CheckID]; !ok || prior != p {
			return store.ErrConflict
		}
		delete(byCheck, p.CheckID)
	}
	if len(byCheck) > 0 {
		return store.ErrConflict
	}
	return nil
}

func (c command) revokeRuns(id domain.ID, reason string) error {
	return c.revokeRunsWhere(id, reason, func(domain.Run) bool { return false })
}

func (c command) revokeRunsExcept(id domain.ID, reason string, skipRunID domain.ID) error {
	return c.revokeRunsWhere(id, reason, func(run domain.Run) bool { return run.ID == skipRunID })
}

// revokeRunsWhere revokes (K6: bumps the lease epoch of) every active run of the dossier that skip
// does not exempt, and the runs behind its requested side effects.
func (c command) revokeRunsWhere(id domain.ID, reason string, skip func(domain.Run) bool) error {
	runs, err := c.tx.Runs(c.ctx, &id)
	if err != nil {
		return err
	}
	preserveShadow := reason == "confirmed" || reason == "acceptance_failed" || reason == "audit_rework"
	revoked := make(map[domain.ID]bool)
	revokeOne := func(run domain.Run) error {
		if run.EndedAt != nil || skip(run) || revoked[run.ID] || (preserveShadow && run.ShadowProposalID != nil) {
			return nil
		}
		revoked[run.ID] = true
		return c.revokeRun(run, reason)
	}
	for _, run := range runs {
		if err := revokeOne(run); err != nil {
			return err
		}
	}
	if c.s.fleetMode() {
		effects, err := c.tx.SideEffects(c.ctx, &id)
		if err != nil {
			return err
		}
		for _, se := range effects {
			if se.State != domain.SideEffectRequested || revoked[se.RunID] {
				continue
			}
			run, err := c.tx.Run(c.ctx, se.RunID)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if err := revokeOne(run); err != nil {
				return err
			}
		}
	}
	return nil
}

// revokeRun cancels one live run (K6: bumps its lease epoch) with reason, zeroing the
// reservation of a run that was never leased.
func (c command) revokeRun(run domain.Run, reason string) error {
	epoch := run.LeaseEpoch
	run.LeaseEpoch++
	outcome := domain.RunCancelled
	ended := later(c.at, run.StartedAt)
	run.EndedAt, run.Outcome = &ended, &outcome
	if run.Cost == nil && epoch == 0 && run.NodeID == "" {
		run.ReservedCost = 0
		run.Cost = new(0.0)
		run.CostBasis = new(domain.BasisMeasured)
	}
	ev := c.event(domain.EventRunRevoked, domain.EntityRun, run.ID, run.DossierID)
	ev.Detail.ReasonCode = reason
	if err := c.tx.UpdateRun(c.ctx, epoch, run, ev); err != nil {
		return err
	}
	if c.s.fleetMode() {
		return c.releaseRunPathClaims(run.ID, reason)
	}
	return nil
}
