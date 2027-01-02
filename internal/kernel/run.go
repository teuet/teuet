package kernel

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/broker"
	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
)

// noteDecision records a deterministic pipeline-latency policy decision on the dossier's audit
// trail, keyed by reasonCode, reusing the existing activity-recorded event kind rather than
// adding a new one (K2: the decision itself is already deterministic; this only makes it
// visible). Appended directly, like noteFlakyChecks's own passive record, rather than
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
	var art domain.Hash
	if d.Delivery != nil {
		art = d.Delivery.ArtifactSHA256
	}
	if slices.ContainsFunc(rows, func(row domain.AuditRow) bool {
		if row.Detail.ReasonCode != reasonCode {
			return false
		}
		if art == "" {
			return len(row.Detail.ArtifactHashes) == 0
		}
		return slices.Contains(row.Detail.ArtifactHashes, art)
	}) {
		return nil
	}
	ev := c.event(domain.EventDossierTouched, domain.EntityDossier, d.ID, &d.ID)
	ev.Detail.ReasonCode = reasonCode
	if art != "" {
		ev.Detail.ArtifactHashes = []domain.Hash{art}
	}
	return c.tx.AppendEvent(c.ctx, ev)
}

func validCost(cost float64) bool {
	return cost >= 0 && !math.IsInf(cost, 0)
}

// budgetBlocked names the token or wall-time cap that the dossier's execution runs have
// exhausted, or "" (SPEC §10.1). Cost is observed only and never blocks.
func (c command) budgetBlocked(d domain.Dossier) (string, error) {
	if d.Budget.TokensCap == nil && d.Budget.WallCap == nil {
		return "", nil
	}
	runs, err := c.tx.Runs(c.ctx, &d.ID)
	if err != nil {
		return "", err
	}
	facts := dispatch.NewBudgetFacts([]domain.Dossier{d}, runs, c.at, "")
	return facts.Dossier(d).CapReached(d.Budget), nil
}

func deliveryClass(kind domain.ArtifactType) bool {
	return kind == domain.ArtifactCommit || kind == domain.ArtifactBundle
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
		domain.ArtifactTestReceipt, domain.ArtifactBundle, domain.ArtifactAcceptanceReceipt,
		domain.ArtifactReview, domain.ArtifactLog, domain.ArtifactContract, domain.ArtifactOther:
		return nil
	default:
		return invalid("unknown artifact type")
	}
}

type receiptEvidence struct {
	delivery      *domain.Hash
	files         dispatch.Files // of a delivery whose files go beside its commits
	stoppedList   domain.Hash    // the list of a stopped worker's commit and files
	artifacts     map[domain.Hash]domain.Artifact
	hashes        []domain.Hash
	paths         []string
	fileStats     []domain.FileStat
	commits       []domain.DeliveryCommit
	fingerprint   domain.Hash
	batchFailures []batchFailureRecord
	batchPasses   map[domain.ID][]string
	stopped       domain.Hash // the commit of a worker that ended without a delivery
	// repairRefusal is why L0 did not take the reviewer's repair, empty when it did.
	repairRefusal string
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
	case "", "quota", "auth", "environment", "failure", string(plugin.ErrorRefused), string(plugin.ErrorUnknownModel), string(domain.FailureVerificationDefect):
	default:
		return receiptEvidence{}, invalid("unknown receipt error class")
	}
	switch req.PatchWithheld {
	case "", domain.PatchWithheldSecretScan:
	default:
		return receiptEvidence{}, invalid("unknown receipt patch_withheld reason")
	}
	if conflict := req.ScopedConflict; conflict != nil {
		if run.Role != domain.RunVerifier || run.Kind != domain.KindItem || req.Outcome != domain.RunSucceeded || req.ErrorClass != "" ||
			!domain.ValidOID(conflict.BaseOID) || len(conflict.Paths) == 0 || len(conflict.Paths) > merge.MaxConflictPaths+1 ||
			len(req.Probes) != 0 || req.DeliverySHA256 != nil {
			return receiptEvidence{}, invalid("invalid scoped merge conflict")
		}
	}
	paths, err := orderedStrings(req.ChangedPaths)
	if err != nil {
		return receiptEvidence{}, err
	}
	fileStats, err := normalizeFileStats(req.FileStats)
	if err != nil {
		return receiptEvidence{}, err
	}
	if req.ProcessUsage != nil && !req.ProcessUsage.Valid() || !req.TokenParts.Valid() || !req.StepUsage.Valid() || (req.Tokens != nil && *req.Tokens < 0) || (req.TokensBeforeFirstWrite != nil && *req.TokensBeforeFirstWrite < 0) ||
		(req.ContextTokens != nil && *req.ContextTokens < 0) ||
		(req.Cost == nil) != (req.CostBasis == nil) ||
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
	repairs := run.Role == domain.RunReviewer && req.Review != nil && len(req.Review.Repair) > 0 && req.ErrorClass == ""
	if req.DeliverySHA256 != nil && (run.Role != domain.RunWorker && !repairs || req.Outcome != domain.RunSucceeded ||
		!deliveryClass(evidence.artifacts[*req.DeliverySHA256].Type) ||
		repairs && evidence.artifacts[*req.DeliverySHA256].Type != domain.ArtifactCommit) {
		return receiptEvidence{}, invalid("delivery requires a successful worker, or a reviewer's repair commit, and a delivery-class artifact")
	}
	if req.UnchangedDelivery != "" {
		stopped := req.DeliverySHA256 == nil && req.Outcome == domain.RunFailed && req.ErrorClass == string(plugin.ErrorFailure)
		replayed := req.DeliverySHA256 != nil && *req.DeliverySHA256 != req.UnchangedDelivery && req.PatchIdentity != "" &&
			run.Cause == domain.RunCauseFailedCheck && req.ErrorClass == ""
		if !domain.ValidDigest(req.UnchangedDelivery) || run.Role != domain.RunWorker || !stopped && !replayed {
			return receiptEvidence{}, invalid("unchanged delivery requires a clean worker exit or a replay after a failed check")
		}
	}
	if repairs {
		if _, err := normalizeFileStats(req.Review.Repair); err != nil {
			return receiptEvidence{}, err
		}
	}
	if err := validateBundle(req, &evidence); err != nil {
		return receiptEvidence{}, err
	}
	if req.PatchIdentity != "" && (req.DeliverySHA256 == nil || run.Kind == domain.KindShadow ||
		!domain.ValidDigest(req.PatchIdentity) || evidence.artifacts[*req.DeliverySHA256].Type != domain.ArtifactCommit) {
		return receiptEvidence{}, invalid("patch identity requires a worker commit or delivery manifest")
	}
	if len(req.RepoPatchIdentities) > 0 {
		if req.DeliverySHA256 == nil || run.Kind == domain.KindShadow || len(req.RepoDeliveries) == 0 {
			return receiptEvidence{}, invalid("repository patch identities require a multi-repository delivery")
		}
		for repoID, patch := range req.RepoPatchIdentities {
			if !domain.ValidDigest(patch) || !slices.ContainsFunc(req.RepoDeliveries, func(entry domain.RepositoryDelivery) bool { return entry.RepoID == repoID }) {
				return receiptEvidence{}, invalid("repository patch identity must match a valid digest for a delivered repository")
			}
		}
	}
	broken := len(req.PackagesBrokenOnBase)
	for _, packages := range req.RepoPackagesBrokenOnBase {
		broken += len(packages)
	}
	if broken > domain.MaxPackagesBrokenOnBase || (broken > 0 && run.Role != domain.RunVerifier) {
		return receiptEvidence{}, invalid("packages broken on base need a verifier receipt of at most 20 packages")
	}
	if len(req.Probes) > 0 && (run.Role != domain.RunVerifier && run.Role != domain.RunMerge || req.Outcome != domain.RunSucceeded) {
		return receiptEvidence{}, invalid("probe evidence requires a completed verifier or merge run")
	}
	if err := validateBatchEvidence(run, req.Probes, evidence.artifacts); err != nil {
		return receiptEvidence{}, err
	}
	if req.DeliverySHA256 == nil && len(req.RepoDeliveries) > 0 {
		if req.Outcome != domain.RunFailed {
			return receiptEvidence{}, invalid("repository commits require a delivery manifest")
		}
		seen := make(map[domain.ID]bool, len(req.RepoDeliveries))
		for _, repo := range req.RepoDeliveries {
			if seen[repo.RepoID] || evidence.artifacts[repo.CommitSHA256].Type != domain.ArtifactCommit {
				return receiptEvidence{}, invalid("stopped repository commits must pin distinct commit artifacts")
			}
			seen[repo.RepoID] = true
		}
	}
	for _, commit := range req.Commits {
		if _, scan := cas.ScanContent(domain.ArtifactPatch, []byte(commit.Message)); scan != domain.ScanClean || len(commit.Message) > domain.MaxCommitMessageBytes {
			return receiptEvidence{}, invalid("a commit message must pass the secret scan of a patch and stay within 16 KiB")
		}
		// A receipt that lost artifacts on its way keeps no word about them.
		if evidence.artifacts[commit.CommitSHA256].Type == domain.ArtifactCommit &&
			(commit.PatchSHA256 == "" || evidence.artifacts[commit.PatchSHA256].Type == domain.ArtifactPatch) {
			evidence.commits = append(evidence.commits, commit)
		}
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
	evidence.fingerprint, err = fingerprintReceipt(req)
	if err != nil {
		return receiptEvidence{}, err
	}
	return evidence, nil
}

func leaseExpired(run domain.Run, at time.Time) bool {
	return run.LeaseExpiresAt != nil && !at.Before(*run.LeaseExpiresAt)
}

// A queued receipt or side-effect check can reach the writer before a timely
// heartbeat. Apply the same arrival-time fence as the sweep.
func (c command) leaseExpired(run domain.Run) bool {
	return leaseExpired(run, c.at) && !c.at.Before(c.s.pendingLeaseExpiry(run))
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
	if !currentEpoch(run, epoch) || c.leaseExpired(run) {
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
	var notice string
	result, err := write(ctx, s, actor, func(c command) (domain.Run, error) {
		blocked = nil
		notice = ""
		run, err := c.submissionRun(req.RunID)
		if err != nil {
			return domain.Run{}, err
		}
		// An interrupted run's node may report the usage observed before interruption once
		// (exact prior epoch, cancelled outcome, no prior usage, no delivery or artifacts).
		if run.EndedAt != nil && run.Outcome != nil && isInterruptedOutcome(*run.Outcome) &&
			req.Outcome == domain.RunCancelled && req.LeaseEpoch > 0 && run.LeaseEpoch == req.LeaseEpoch+1 &&
			run.Tokens == nil && run.SessionUsage == nil && run.TokenParts == (domain.TokenParts{}) && run.Cost == nil &&
			len(req.Artifacts) == 0 && req.DeliverySHA256 == nil {
			if _, err := validateReceipt(run, req); err != nil {
				return domain.Run{}, err
			}
			return c.recordInterruptedUsage(run, req)
		}
		// A completed receipt may replay after expiry, provided its epoch is still current.
		if !currentEpoch(run, req.LeaseEpoch) || (run.EndedAt == nil && c.leaseExpired(run)) {
			return domain.Run{}, ErrStaleEpoch
		}
		evidence, err := validateReceipt(run, req)
		if err != nil {
			return domain.Run{}, err
		}
		if run.EndedAt != nil {
			completion, err := c.receiptCompletion(run)
			if err != nil {
				return domain.Run{}, err
			}
			return run, matchReceiptFingerprint(completion, evidence.fingerprint)
		}
		var d domain.Dossier
		dossierless := run.DossierID == nil || run.Kind == domain.KindShadow
		isolated := dossierless || run.Kind.In(domain.KindAudit, domain.KindSample)
		// batchSuite is the one dossierless run that does carry probes: the full suite
		// against main, with no dossier delivery to tie them to (SPEC §4, requirement 3).
		batchSuite := run.Kind == domain.KindBatchSuite
		if dossierless {
			if run.DossierID == nil && run.Role != domain.RunCoordinator && run.Role != domain.RunMerge && run.Role != domain.RunProposer && run.Kind != domain.KindRuleReview && !batchSuite {
				return domain.Run{}, invalid("local run lacks a dossier")
			}
			if !batchSuite && (len(req.Probes) > 0 || evidence.delivery != nil ||
				(run.Kind == domain.KindShadow && (len(evidence.hashes) > 0 || len(evidence.paths) > 0 || len(evidence.fileStats) > 0 || req.PatchWithheld != ""))) {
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
			outdatedWorker := !isolated && run.Role == domain.RunWorker && d.Intent.Rev > run.IntentRev
			if !isolated && !outdatedWorker && d.Intent.Rev != run.IntentRev {
				return domain.Run{}, store.ErrConflict
			}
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
			if batchSuite {
				notice, err = c.batchSuiteResult(run, req, &evidence)
				if err != nil {
					return domain.Run{}, err
				}
			}
			saved, err := c.completeIsolatedRun(run, req, evidence)
			if err != nil {
				return saved, err
			}
			if batchSuite {
				return saved, c.scheduleBatchSuites(run.BatchSuite())
			}
			if dossierless {
				return saved, c.recordRuleReview(saved, req)
			}
			if saved.Kind == domain.KindSample {
				if err := c.recordSampleReview(saved, req); err != nil {
					return domain.Run{}, err
				}
			}
			if err := c.observeReceipt(d, saved, req.ErrorClass); err != nil {
				return domain.Run{}, err
			}
			if (req.ErrorClass == "quota" || req.ErrorClass == "auth") && saved.PoolID != "" {
				if err := c.openPoolCircuitForError(saved.PoolID, req.ErrorClass, req.RetryAt, d); err != nil {
					return domain.Run{}, err
				}
				if saved.Role == domain.RunAuditor && req.Outcome == domain.RunFailed &&
					saved.IntentRev == d.Intent.Rev {
					pools, err := c.currentPools()
					if err != nil {
						return domain.Run{}, err
					}
					if _, err := s.cfg.Dispatch.ClassifyKernelFailure(ctx, c.tx, dispatch.KernelFailureRequest{
						Run: saved, Dossier: d, ErrorClass: req.ErrorClass, Pools: pools, Now: c.at,
					}); err != nil {
						return domain.Run{}, err
					}
				}
			}
			return saved, nil
		}
		if (domain.TerminalState(d.State) && !(d.State == domain.DossierConfirmed && run.Role == domain.RunVerifier && len(req.Probes) > 0)) || d.State == domain.DossierParked {
			return domain.Run{}, invalid("dossier cannot accept receipts")
		}
		if d.Intent.Rev != run.IntentRev {
			saved, err := c.completeIsolatedRun(run, req, evidence)
			if err == nil && run.PoolID != "" && (req.ErrorClass == "quota" || req.ErrorClass == "auth") {
				err = c.openPoolCircuitForError(run.PoolID, req.ErrorClass, req.RetryAt, d)
			}
			return saved, err
		}
		if evidence.delivery != nil && run.Role == domain.RunWorker {
			if err := validateRepositoryDelivery(d, req.RepoDeliveries, evidence, nil); err != nil {
				return domain.Run{}, err
			}
			if err := c.refuseRepeatedBundle(d, evidence); err != nil {
				return domain.Run{}, err
			}
			ready, err := c.readyForDelivery(d)
			if err != nil {
				return domain.Run{}, err
			}
			if !ready || (d.State != domain.DossierRunning && d.State != domain.DossierDelivered) {
				return domain.Run{}, invalid("dossier cannot accept delivery")
			}
			if run.Kind != domain.KindShadow {
				design, err := dispatch.DesignState(ctx, c.tx, d)
				if err != nil {
					return domain.Run{}, err
				}
				if design.AwaitingDesign() || design.AwaitingReview() || design.GoalWrong() {
					return domain.Run{}, invalid("design review is required before code delivery")
				}
			}
		}
		if err := validateProbes(d, run, req.Probes, evidence); err != nil {
			return domain.Run{}, err
		}
		if conflict := req.ScopedConflict; conflict != nil {
			if d.State != domain.DossierDelivered || d.SingleRepo() == "" || d.Delivery == nil ||
				d.Delivery.IntentRev != d.Intent.Rev || conflict.DeliverySHA256 != d.Delivery.ArtifactSHA256 {
				return domain.Run{}, store.ErrConflict
			}
		}
		if len(req.Probes) > 0 || req.ScopedConflict != nil {
			matches, err := dispatch.DeliveryRuns(ctx, c.tx, d)
			if err != nil {
				return domain.Run{}, err
			}
			if (run.LeaseExpiresAt != nil || req.ScopedConflict != nil) && !matches[run.ID] {
				return domain.Run{}, store.ErrConflict
			}
			if waves := c.waveringChecks(req.Probes, &evidence); waves != "" {
				notice = fmt.Sprintf("item %s: %s", d.ID, waves)
			}
		}
		return c.completeRun(d, run, req, evidence)
	})
	if err != nil {
		return domain.Run{}, err
	}
	if blocked == nil && notice != "" && s.cfg.Notifier != nil {
		_, _, _ = s.cfg.Notifier(ctx, domain.InboxP1, notice)
	}
	return result, blocked
}

func validateProbes(d domain.Dossier, run domain.Run, probes []ProbeEvidence, evidence receiptEvidence) error {
	seen := make(map[domain.ID]bool)
	for _, p := range probes {
		if (d.State != domain.DossierDelivered && d.State != domain.DossierConfirmed) || d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev ||
			d.Delivery.ArtifactSHA256 != p.DeliverySHA256 || seen[p.CheckID] {
			return invalid("probe must identify a distinct check on the current delivery")
		}
		if _, ok := evidence.artifacts[p.EvidenceSHA256]; !ok {
			return invalid("probe evidence is missing from the receipt")
		}
		declared := slices.ContainsFunc(d.Intent.Acceptance, func(check domain.Check) bool {
			return check.ID == p.CheckID && check.Kind.IsCommand() && (run.Role != domain.RunMerge || check.BeforeLanding)
		})
		if run.Role == domain.RunMerge && (!declared || !domain.ValidOID(p.TestedCommit) || p.ReusedFrom != "") {
			return invalid("merge probes require a before-landing check on the candidate commit")
		}
		if p.ScopedTimeout != nil && (p.CheckID != domain.ScopedCheckID || p.Result != domain.VerificationInconclusive || p.ReusedFrom != "") {
			return invalid("scoped timeout requires an inconclusive scoped Go check")
		}
		if !declared && p.CheckID != domain.ScopedCheckID {
			return invalid("probe check is absent from the current intent")
		}
		switch p.Result {
		case domain.VerificationPass, domain.VerificationFail, domain.VerificationInconclusive:
		default:
			return invalid("invalid probe result")
		}
		if p.TestedCommit != "" && !domain.ValidOID(p.TestedCommit) {
			return invalid("probe tested commit is not a commit ID")
		}
		if p.ScopedBase != "" && (p.CheckID != domain.ScopedCheckID || !domain.ValidOID(p.ScopedBase)) {
			return invalid("probe scoped base is not valid for the check")
		}
		if p.DurationMs != nil && *p.DurationMs < 0 {
			return invalid("probe duration must be non-negative")
		}
		for _, ms := range p.PackageDurations {
			if ms < 0 {
				return invalid("probe package duration must be non-negative")
			}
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

// linkRunArtifact links hash to the item through runID; related names more of its origin.
func (c command) linkRunArtifact(id, runID domain.ID, rev domain.Revision, hash domain.Hash, related ...domain.ID) error {
	link := domain.ArtifactLink{
		ID: c.s.ids.NewID(), ArtifactSHA256: hash, DossierID: id, IntentRev: rev, RunID: &runID, LinkedAt: c.at,
	}
	ev := c.event(domain.EventArtifactLinked, domain.EntityLink, link.ID, &id)
	ev.Detail.RelatedIDs = append([]domain.ID{runID}, related...)
	ev.Detail.ArtifactHashes = []domain.Hash{hash}
	return c.tx.InsertArtifactLink(c.ctx, link, ev)
}

func (c command) completeRun(d domain.Dossier, run domain.Run, req RunReceipt, evidence receiptEvidence) (domain.Run, error) {
	var designHash domain.Hash
	if run.Role == domain.RunWorker && req.Outcome == domain.RunSucceeded && evidence.delivery == nil {
		for _, hash := range evidence.hashes {
			if evidence.artifacts[hash].Type == domain.ArtifactDesign {
				designHash = hash
				break
			}
		}
	}
	var priorDesign dispatch.DesignStatus
	if run.Role == domain.RunWorker || (run.Role == domain.RunReviewer && d.State == domain.DossierRunning) {
		var err error
		if priorDesign, err = dispatch.DesignState(c.ctx, c.tx, d); err != nil {
			return domain.Run{}, err
		}
	}
	isDesignRun := designHash != "" && (priorDesign.AwaitingDesign() || priorDesign.CanWorkerChooseDesign())
	isLateDesign := designHash != "" && !isDesignRun
	for _, hash := range evidence.hashes {
		if err := c.recordReceiptArtifact(evidence.artifacts[hash], &d.ID); err != nil {
			return domain.Run{}, err
		}
		if err := c.linkRunArtifact(d.ID, run.ID, run.IntentRev, hash); err != nil {
			return domain.Run{}, err
		}
	}
	checkFailed := false
	for _, input := range req.Probes {
		p := domain.ProbeResult{
			ID: c.s.ids.NewID(), DossierID: d.ID, IntentRev: run.IntentRev, DeliverySHA256: input.DeliverySHA256,
			CheckID: input.CheckID, RunID: run.ID, EvidenceSHA256: input.EvidenceSHA256,
			Result: input.Result, RecordedAt: c.at, ScopedTimeout: input.ScopedTimeout,
			DurationMs: input.DurationMs, PackageDurations: input.PackageDurations,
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
		if input.TestedCommit != "" && input.ReusedFrom == "" {
			// Like reused_from, the commit is a diagnostic of this result, kept on its audit event.
			raw, _ := json.Marshal(input.TestedCommit)
			ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: domain.TestedCommitField, After: raw})
		}
		if input.ScopedBase != "" {
			raw, _ := json.Marshal(input.ScopedBase)
			ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: domain.ScopedBaseField, After: raw})
		}
		if p.ScopedTimeout != nil {
			ev.Detail.ReasonCode = domain.ReasonScopedTimeout
			previous, err := c.previousScopedTimeout(d)
			if err != nil {
				return domain.Run{}, err
			}
			hang := sharedTimedOutTests(previous, p.ScopedTimeout)
			if err := c.tellScopedTimeout(d, previous, p.ScopedTimeout, hang, "verifier"); err != nil {
				return domain.Run{}, err
			}
			if len(hang) > 0 {
				p.Result = domain.VerificationFail
				ev.Detail.ReasonCode = domain.ReasonScopedHang
				raw, _ := json.Marshal("Likely hung Go tests: " + strings.Join(hang, ", "))
				ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: domain.ProbeFailureField, After: raw})
			}
		} else if (p.Result == domain.VerificationFail || p.CheckID == domain.ScopedCheckID) && c.s.cfg.CAS != nil {
			// Without its evidence the failure still counts; the briefs then say that it is missing.
			if body, err := storedBody(c.ctx, c.s.cfg.CAS, evidence.artifacts[p.EvidenceSHA256]); err == nil {
				text := ""
				if p.Result == domain.VerificationFail {
					text = failedOutput(body)
				} else {
					out, _, _ := readEvidence(body)
					text, _ = capBytes(briefLines(out.scopedReason()), failedOutputMax)
					if p.Result == domain.VerificationInconclusive && input.ScopedBase != "" {
						if out.Error == domain.ScopedMoveUnavailable {
							text = out.Error
						}
						if out.onlyRedBase() || out.Error == domain.ScopedMoveUnavailable {
							ev.Detail.ReasonCode = domain.ScopedBaseRed
						}
					}
				}
				if text != "" {
					raw, _ := json.Marshal(text)
					ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: domain.ProbeFailureField, After: raw})
				}
			}
		}
		if err := c.tx.InsertProbeResult(c.ctx, p, ev); err != nil {
			return domain.Run{}, err
		}

		checkFailed = checkFailed || p.Result == domain.VerificationFail && d.Delivery != nil &&
			p.DeliverySHA256 == d.Delivery.ArtifactSHA256 && slices.ContainsFunc(d.Intent.Acceptance, func(check domain.Check) bool {
			return check.ID == p.CheckID && check.Required
		})
	}
	if checkFailed && run.Role == domain.RunVerifier {
		if err := c.revokeRunsWhere(d.ID, "required_check_failed", func(r domain.Run) bool {
			return !dispatch.ReviewsDelivery(r, d)
		}); err != nil {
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
	var isDesignReview bool
	if run.Role == domain.RunReviewer && req.Outcome == domain.RunSucceeded && (req.Review != nil || run.CommentReview()) {
		recorded := false
		if req.ErrorClass == "" && req.Review != nil {
			recorded, isDesignReview, err = c.recordReviewDisposition(d, run, *req.Review, &evidence)
			if err != nil && !errors.Is(err, errReviewFacts) {
				return domain.Run{}, err
			}
		}
		if err != nil {
			// The delivery did nothing wrong: another review runs, and none of these counts against it.
			req.Outcome, req.ErrorClass, req.ErrorMessage = domain.RunFailed, string(plugin.ErrorEnvironment), err.Error()
		} else if !recorded {
			req.Outcome, req.ErrorClass = domain.RunFailed, "failure"
		}
	}
	restated, repeated, err := c.unchangedAnswer(d, run, req, priorDesign)
	if err != nil {
		return domain.Run{}, err
	}
	noCommit := run.Role == domain.RunWorker && req.Outcome == domain.RunSucceeded &&
		req.DeliverySHA256 == nil && strings.HasPrefix(req.ErrorMessage, domain.NoCommitMessage)
	withdrawn := false
	var previous *domain.Delivery
	if noCommit {
		if previous, withdrawn, err = c.withdrawnAnswer(d, run, req); err != nil {
			return domain.Run{}, err
		}
	}
	publicationHeld := false
	if restated || withdrawn {
		publicationHeld, err = c.holdUnchangedPublication(d, run, req.ErrorMessage)
		if err != nil {
			return domain.Run{}, err
		}
		if publicationHeld {
			d, err = c.tx.Dossier(c.ctx, d.ID)
			if err != nil {
				return domain.Run{}, err
			}
			restated, withdrawn = false, false
		}
	}
	if noCommit && !withdrawn {
		req.Outcome, req.ErrorClass = domain.RunFailed, string(plugin.ErrorFailure)
	}
	if restated {
		req.Outcome, req.ErrorClass = domain.RunSucceeded, ""
		if err := c.linkRunArtifact(d.ID, run.ID, run.IntentRev, req.UnchangedDelivery); err != nil {
			return domain.Run{}, err
		}
	}
	stopped := run.Role == domain.RunWorker && d.Operation() == "" &&
		req.Outcome == domain.RunFailed && qualityReceipt(req.ErrorClass)
	if stopped && !priorDesign.AwaitingDesign() && !priorDesign.AwaitingReview() && !priorDesign.GoalWrong() {
		if evidence.stopped, err = c.stoppedCommit(d, evidence); err != nil {
			return domain.Run{}, err
		}
	}
	operationUnknown := false
	if run.Role == domain.RunWorker && d.Operation() != "" {
		if operationUnknown, err = c.settleOperation(d, run, req); err != nil {
			return domain.Run{}, err
		}
		if operationUnknown {
			req.Outcome = domain.RunOutcomeUnknown
		}
		if d, err = c.tx.Dossier(c.ctx, d.ID); err != nil {
			return domain.Run{}, err
		}
	}
	if len(d.RepoTargets) != 1 {
		req.PackagesBrokenOnBase = nil // nothing says which of several repositories they belong to
	}
	for id := range req.RepoPackagesBrokenOnBase {
		if !slices.ContainsFunc(d.RepoTargets, func(t domain.RepoTarget) bool { return t.RepoID == id }) {
			return domain.Run{}, invalid(fmt.Sprintf("packages broken on base name repository %q, which the item does not change", id))
		}
	}
	run, err = c.settleReceipt(run, req, evidence)
	if err != nil {
		return domain.Run{}, err
	}
	// A worker with delivery evidence is scored when that delivery is judged;
	// a design-only or late-design note run is not a code delivery and does not count in first-pass rate.
	if run.Role == domain.RunReviewer || evidence.delivery == nil && evidence.stopped == "" && !restated && !withdrawn && !isDesignRun && !isLateDesign {
		if err := c.observeReceipt(d, run, req.ErrorClass); err != nil {
			return domain.Run{}, err
		}
	}
	if err := c.releaseRunPathClaims(run.ID, "run_completed"); err != nil {
		return domain.Run{}, err
	}
	if conflict := req.ScopedConflict; conflict != nil {
		repo, err := c.tx.Repository(c.ctx, d.SingleRepo())
		if err != nil {
			return run, err
		}
		branch, _ := dispatch.ItemBranch(repo, d)
		_, err = c.reworkMergeConflict(d, domain.SideEffect{
			RunID: run.ID, IntentRev: run.IntentRev, Action: domain.ActionMerge,
			Target: branch, ResultRef: conflict.BaseOID, Reason: merge.ReasonRebaseConflict,
		}, conflict.Paths, publicationRework{})
		return run, err
	}
	if len(evidence.paths) > 0 && len(d.RepoTargets) == 1 && !d.Bundled() {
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
	if run.CommentReview() && (req.ErrorClass == "" || req.ErrorClass == "failure") {
		return run, c.finishCommentReview(d, run, req)
	}
	if isDesignRun {
		pools, err := c.currentPools()
		if err != nil {
			return domain.Run{}, err
		}
		if _, err := c.tryEnqueue(d, domain.RunReviewer, nil, domain.RunFromScheduled, pools); err != nil {
			return domain.Run{}, err
		}
		d, err = c.tx.Dossier(c.ctx, d.ID)
		if err != nil {
			return domain.Run{}, err
		}
		return run, c.touch(d)
	}
	if isLateDesign {
		d, err = c.refreshWait(d)
		if err != nil {
			return domain.Run{}, err
		}
		return run, c.touch(d)
	}
	if isDesignReview && req.Outcome == domain.RunSucceeded && req.Review != nil {
		if req.Review.Decision == domain.DecisionModify {
			if err := c.escalateDesignGoalWrong(d, redact(req.Review.Reason)); err != nil {
				return domain.Run{}, err
			}
		} else {
			if err := c.continueAfterDesignReview(d); err != nil {
				return domain.Run{}, err
			}
		}
		d, err = c.tx.Dossier(c.ctx, d.ID)
		if err != nil {
			return domain.Run{}, err
		}
		return run, c.touch(d)
	}
	if run.Role == domain.RunReviewer && req.Outcome == domain.RunFailed && (req.ErrorClass == "" || req.ErrorClass == "failure") {
		if priorDesign.AwaitingReview() {
			if err := c.retryOrEscalateDesignReview(d); err != nil {
				return domain.Run{}, err
			}
			d, err = c.tx.Dossier(c.ctx, d.ID)
			if err != nil {
				return domain.Run{}, err
			}
			return run, c.touch(d)
		}
		d, err = c.settle(d, "", nil, false)
		if err != nil {
			return domain.Run{}, err
		}
		return run, c.touch(d)
	}
	if run.Role == domain.RunMerge && req.Outcome != domain.RunSucceeded {
		if req.Outcome == domain.RunFailed && strings.Contains(req.ErrorMessage, "credential scope rejected") {
			return run, c.holdForMerge(d, domain.AboutMergeScope, "The broker rejected the credential scope. Fix the repository, action, or branch grant, then retry.")
		}
		effects, err := c.tx.SideEffects(c.ctx, store.SideEffectFilter{DossierID: &d.ID})
		if err != nil {
			return run, err
		}
		if slices.ContainsFunc(effects, func(se domain.SideEffect) bool {
			return se.RunID == run.ID && awaitingSideEffectAuthorization(se, d)
		}) {
			_, err = c.refreshWait(d)
			return run, err
		}
		// A rejection may have arrived while the merge held its permit.
		if req.Outcome == domain.RunFailed && d.State == domain.DossierDelivered &&
			!slices.ContainsFunc(effects, func(se domain.SideEffect) bool {
				return se.RunID == run.ID && (se.State == domain.SideEffectOutcomeUnknown ||
					se.State == domain.SideEffectCommitted || se.State == domain.SideEffectSubmitted ||
					strings.HasPrefix(se.Reason, merge.ReasonRemoteRefused))
			}) {
			d, err = c.settle(d, "", nil, false)
		} else {
			d, err = c.reconcileDelivery(d, nil)
		}
		if err != nil {
			return run, err
		}
		return run, c.touch(d)
	}
	if operationUnknown {
		return run, c.touch(d) // no worker or coordinator can act until the outcome is settled
	}
	if run.Role == domain.RunWorker && d.Operation() == "" && req.Outcome == domain.RunCancelled &&
		evidence.delivery == nil && (req.SessionID != "" || req.WorktreePath != "") {
		d, err := c.continueStopped(d, run)
		if err != nil {
			return run, err
		}
		return run, c.touch(d)
	}
	if stopped {
		approach := attemptApproachOrNotReported(req.Approach)
		unchanged := evidence.stopped == "" && d.Delivery != nil &&
			req.UnchangedDelivery == d.Delivery.ArtifactSHA256
		if unchanged {
			if answer, ok := strings.CutPrefix(req.ErrorMessage, domain.NoCommitMessage+": "); ok {
				approach = redact(answer)
			}
		}
		if unchanged || approach != domain.AttemptApproachNotReported {
			var err error
			d, err = c.appendAttempt(d, domain.Attempt{
				IntentRev:           run.IntentRev,
				Approach:            approach,
				RunIDs:              []domain.ID{run.ID},
				ArtifactHashes:      slices.Clone(evidence.hashes),
				Verification:        domain.Verification{Result: domain.VerificationInconclusive},
				CountsAgainstBudget: false,
				RouterStateVer:      run.RouterStateVer,
				PolicyPackVer:       run.PolicyPackVer,
				DecidedBy:           l0,
			}, "worker_stopped")
			if err != nil {
				return domain.Run{}, err
			}
		}
		if publicationHeld {
			return run, nil
		}
		if evidence.stopped == "" && strings.HasPrefix(req.ErrorMessage, domain.NoCommitMessage) {
			held, err := c.holdReportedConflict(d, run, req.ErrorMessage)
			if err != nil || held {
				return run, err
			}
			held, err = c.holdUnchangedPublication(d, run, req.ErrorMessage)
			if err != nil || held {
				return run, err
			}
		}
		if unchanged {
			if err := c.tell(unchangedDeliveryNotice(d), d.Owner, unchangedDeliveryNoticeMessage(d, req.ErrorMessage), d.ID); err != nil {
				return run, err
			}
		}
		if repeated {
			ev := ruleEvent{domain.WakeWorkerStopped, run.ID, "The worker left the delivery unchanged. Its last message: " + redact(req.ErrorMessage)}
			d, err := c.applyRule(d, ev, nil)
			if err != nil {
				return run, err
			}
			return run, c.touch(d)
		}
		d, err := c.workerStopped(d, run, evidence.stopped)
		if err != nil {
			return domain.Run{}, err
		}
		return run, c.touch(d)
	}
	if req.ErrorClass != "" {
		d, err := c.handleFleetReceiptError(d, run, req, evidence)
		if err != nil {
			return domain.Run{}, err
		}
		return run, c.touch(d)
	}
	if run.Role == domain.RunWorker && req.Outcome == domain.RunFailed {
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
		approach := attemptApproachOrNotReported(req.Approach)
		hashes := slices.Clone(evidence.hashes)
		if restated {
			hashes = []domain.Hash{req.UnchangedDelivery}
		}
		if restated || withdrawn {
			if answer, ok := strings.CutPrefix(req.ErrorMessage, domain.NoCommitMessage+": "); ok {
				approach = redact(answer)
			}
		}
		// A worker's own success receipt and artifact hashes are never sufficient evidence
		// by themselves (SPEC K7): verification is derived only from the probe results
		// recorded against this delivery's artifacts, so a required suite probe that fails
		// later is never masked by an earlier "worker_succeeded" pass.
		d, err = c.appendAttempt(d, domain.Attempt{
			IntentRev:           run.IntentRev,
			Approach:            approach,
			RunIDs:              []domain.ID{run.ID},
			ArtifactHashes:      hashes,
			Verification:        deriveAttemptVerification(d.Intent.Acceptance, probes, run.IntentRev, hashes),
			CountsAgainstBudget: false,
			RouterStateVer:      run.RouterStateVer,
			PolicyPackVer:       run.PolicyPackVer,
			DecidedBy:           l0,
		}, "worker_succeeded")
		if err != nil {
			return domain.Run{}, err
		}
	}
	if restated || withdrawn || evidence.delivery != nil {
		if err := c.resolveOperationalAlert(domain.AlertNotice, unchangedDeliveryNotice(d), "delivery_changed"); err != nil {
			return domain.Run{}, err
		}
	}
	if restated {
		d, err = c.returnToDelivered(d, dispatch.DeliveryRestatedCode, nil, run.ID)
		if err == nil {
			d, err = c.continueMessageRework(d)
		}
	} else if withdrawn {
		d, err = c.withdrawDelivery(d, run, req.ErrorMessage, previous)
	} else if evidence.delivery != nil {
		if run.Role == domain.RunReviewer {
			// The author's delivery was rejected, and its checks prove nothing about the repair.
			if err := c.observeAcceptance(d, false); err != nil {
				return domain.Run{}, err
			}
			if err := c.revokeRuns(d.ID, "reviewer_repair"); err != nil {
				return domain.Run{}, err
			}
		}
		if d.WaitingOn == domain.WaitL2 {
			// L2 was woken for this run, for example because it was silent; it has delivered since.
			if err := c.endWakes(d, []domain.ID{run.ID}); err != nil {
				return domain.Run{}, err
			}
		}
		detail := domain.EventDetail{ReasonCode: "run_receipt", ArtifactHashes: []domain.Hash{*evidence.delivery}, RelatedIDs: []domain.ID{run.ID}}
		if d.Delivery != nil && d.Delivery.IntentRev == d.Intent.Rev && req.UnchangedDelivery == d.Delivery.ArtifactSHA256 {
			raw, _ := json.Marshal(req.UnchangedDelivery)
			detail.Changes = []domain.FieldChange{{Field: dispatch.ChecksRepeatedCode, After: raw}}
		}
		d, err = c.recordDelivery(d, *evidence.delivery, detail)
	} else {
		d, err = c.refreshWait(d)
	}
	if err != nil {
		return domain.Run{}, err
	}
	if req.Outcome == domain.RunSucceeded {
		d, err = c.settle(d, "", nil, run.Role == domain.RunMerge)
		if err != nil {
			return domain.Run{}, err
		}
	}
	return run, c.touch(d)
}

// unchangedAnswer admits one clean answer for a delivery and goal. An answer to L0's patch goes
// straight to L2, unless the branch went on after the landing. The receipt names the delivery the
// worker compared.
func (c command) unchangedAnswer(d domain.Dossier, run domain.Run, req RunReceipt, design dispatch.DesignStatus) (restated, repeated bool, err error) {
	if _, conflict := conflictStands(req.ErrorMessage); conflict {
		return false, false, nil // the delivery cannot land as it is
	}
	if run.Kind != domain.KindItem || d.Operation() != "" || d.State != domain.DossierRunning || d.Delivery == nil ||
		req.DeliverySHA256 != nil || req.UnchangedDelivery != d.Delivery.ArtifactSHA256 || d.WaitingOn == domain.WaitL3 ||
		design.AwaitingDesign() || design.AwaitingReview() || design.GoalWrong() {
		return false, false, nil
	}
	ready, err := c.readyForDelivery(d)
	if err != nil || !ready {
		return false, false, err
	}
	if d.Delivery.IntentRev != d.Intent.Rev {
		return true, false, nil
	}
	acc, err := c.acceptance(d)
	if err != nil || acc.human.Decision == domain.DecisionReject {
		return false, false, err
	}
	if acc.directPatch && (acc.probeFailed || acc.review.ExplicitRejection) {
		if acc.review.ExplicitRejection || acc.restated || acc.scopedRegression || acc.baseCheckFailed {
			return false, true, nil
		}
		followed, err := c.landingFollowed(d) // then the check runs once on the branch tip
		return followed, !followed, err
	}
	if acc.review.ExplicitRejection {
		return false, false, nil
	}
	return !acc.restated, acc.restated, nil
}

// withdrawnAnswer reports whether a worker that took the current delivery off its branch withdraws
// it. What is landing or has landed in part cannot be withdrawn, and a conflict round has a line
// of its own to say that the delivery cannot stay.
func (c command) withdrawnAnswer(d domain.Dossier, run domain.Run, req RunReceipt) (*domain.Delivery, bool, error) {
	if _, conflict := conflictStands(req.ErrorMessage); conflict || run.Cause == domain.RunCauseConflict ||
		run.Kind != domain.KindItem || d.Operation() != "" || d.State != domain.DossierRunning || d.Delivery == nil {
		return nil, false, nil
	}
	if landing, err := c.landing(d); err != nil || landing {
		return nil, false, err
	}
	return dispatch.WithdrawalBase(c.ctx, c.tx, d)
}

// withdrawDelivery takes back what the item holds: it stands on the delivery that landed before,
// or without one L2 decides on the worker's answer.
func (c command) withdrawDelivery(d domain.Dossier, run domain.Run, message string, landed *domain.Delivery) (domain.Dossier, error) {
	if err := c.revokeRuns(d.ID, dispatch.DeliveryWithdrawnCode); err != nil {
		return d, err
	}
	var err error
	next := d
	next.Delivery = landed
	detail := domain.EventDetail{ReasonCode: dispatch.DeliveryWithdrawnCode, RelatedIDs: []domain.ID{run.ID}}
	if landed == nil {
		if d, err = c.save(d, next, domain.EventDossierStateChanged, detail); err != nil {
			return d, err
		}
		return c.applyRule(d, ruleEvent{domain.WakeWorkerStopped, run.ID, "The worker withdrew its delivery. Its last message: " + redact(message)}, nil)
	}
	if err := c.endWakes(d, detail.RelatedIDs); err != nil {
		return d, err
	}
	if err := c.closeHoldAsks(d.ID, nil); err != nil {
		return d, err
	}
	next.State, next.WaitingOn = domain.DossierDelivered, domain.WaitNone
	detail.ArtifactHashes = []domain.Hash{landed.ArtifactSHA256}
	if d, err = c.save(d, next, domain.EventDossierStateChanged, detail); err != nil {
		return d, err
	}
	return c.continueMessageRework(d)
}

// validateBundle rebuilds the manifest of a bundle from its files. The delivery hash pins it, alone
// or in the list beside the commits, so the receipt fingerprint needs no field for the files.
func validateBundle(req RunReceipt, evidence *receiptEvidence) error {
	bundle := req.DeliverySHA256 != nil && evidence.artifacts[*req.DeliverySHA256].Type == domain.ArtifactBundle
	if !bundle && len(req.BundleFiles) == 0 {
		return nil
	}
	// The files a stopped worker left beside its commit come without a delivery.
	stopped := req.DeliverySHA256 == nil && req.Outcome == domain.RunFailed && len(req.RepoDeliveries) == 1
	if req.DeliverySHA256 == nil && !stopped {
		return invalid("bundle files require a delivery")
	}
	hash, err := domain.BundleHash(req.BundleFiles)
	if err != nil {
		return invalid(err.Error())
	}
	switch {
	case bundle && hash != *req.DeliverySHA256:
		return invalid("bundle files do not match the delivered manifest")
	case !bundle && evidence.artifacts[hash].Type != domain.ArtifactBundle:
		return invalid("files beside a commit need their bundle in the receipt artifacts")
	case !bundle:
		evidence.files.SHA256 = hash
		for _, file := range req.BundleFiles {
			evidence.files.Paths = append(evidence.files.Paths, file.Path)
		}
	}
	if stopped {
		list := domain.SHA256Hex(plugin.DeliveryManifest(req.RepoDeliveries, hash))
		if evidence.artifacts[list].Type != domain.ArtifactCommit {
			return invalid("files beside a stopped commit need their list in the receipt artifacts")
		}
		evidence.stoppedList = list
	}
	for _, file := range req.BundleFiles {
		if evidence.artifacts[file.ArtifactSHA256].Type != domain.ArtifactOther {
			return invalid(fmt.Sprintf("bundle file %q is missing from the receipt artifacts", file.Path))
		}
	}
	return nil
}

// refuseRepeatedBundle keeps the verdicts and check results of an earlier delivery of this
// goal revision from counting again for the same bundle. An approval belongs to the content, so
// an approved bundle may return after another delivery replaced it.
func (c command) refuseRepeatedBundle(d domain.Dossier, evidence receiptEvidence) error {
	if evidence.artifacts[*evidence.delivery].Type != domain.ArtifactBundle {
		return nil
	}
	links, err := c.tx.ArtifactLinks(c.ctx, d.ID)
	if err != nil {
		return err
	}
	for _, link := range links {
		if link.ArtifactSHA256 != *evidence.delivery || link.IntentRev != d.Intent.Rev || link.RunID == nil {
			continue
		}
		run, err := c.tx.Run(c.ctx, *link.RunID)
		if err != nil {
			return err
		}
		if run.Role == domain.RunWorker && run.Outcome != nil && *run.Outcome == domain.RunSucceeded {
			restored, err := c.restoresApproved(d, link.ArtifactSHA256)
			if err != nil || restored {
				return err
			}
			return invalid("this bundle was already delivered for the current goal; change its files or the goal")
		}
	}
	return nil
}

// restoresApproved reports whether bundle was approved and never rejected on this goal revision,
// and another delivery has replaced it since.
func (c command) restoresApproved(d domain.Dossier, bundle domain.Hash) (bool, error) {
	if d.Delivery == nil || d.Delivery.ArtifactSHA256 == bundle {
		return false, nil
	}
	verdicts, err := c.tx.Verdicts(c.ctx, d.ID)
	if err != nil {
		return false, err
	}
	approved := false
	for _, v := range verdicts {
		if v.ArtifactSHA256 != bundle || v.IntentRev != d.Intent.Rev || v.DeniedAt != nil {
			continue
		}
		advisory := v.Provenance == domain.VerdictAgent &&
			!strings.HasPrefix(v.IdempotencyKey, dispatch.ReviewDispositionCode+":")
		if advisory {
			continue
		}
		if v.Decision != domain.DecisionApprove {
			return false, nil
		}
		approved = true
	}
	return approved, nil
}

// validateRepositoryDelivery checks a delivery against the targets of d. A repository in fixed keeps
// its entry; the commit of any other comes with the receipt or is the one already delivered.
func validateRepositoryDelivery(d domain.Dossier, repos []domain.RepositoryDelivery, evidence receiptEvidence, fixed map[domain.ID]domain.Hash) error {
	bundle := evidence.artifacts[*evidence.delivery].Type == domain.ArtifactBundle
	switch {
	case d.Bundled() && !bundle:
		return invalid("an item without a repository delivers a bundle, not a commit")
	case !d.Bundled() && bundle:
		return invalid("an item with a repository delivers a commit, not a bundle")
	}
	if len(d.RepoTargets) <= 1 && len(repos) == 0 && evidence.files.SHA256 == "" {
		return nil
	}
	if len(repos) != len(d.RepoTargets) || *evidence.delivery != domain.SHA256Hex(plugin.DeliveryManifest(repos, evidence.files.SHA256)) {
		return invalid("delivery requires a manifest covering every repository target")
	}
	for i, repo := range repos {
		if want, ok := fixed[repo.RepoID]; ok && repo.RepoID == d.RepoTargets[i].RepoID {
			if repo.CommitSHA256 != want {
				return invalid(fmt.Sprintf("delivery manifest changes the entry of repository %s, which is final", repo.RepoID))
			}
			continue
		}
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
	req.PackagesBrokenOnBase, req.RepoPackagesBrokenOnBase = nil, nil // no current item to report for
	run, err := c.settleReceipt(run, req, evidence)
	if err != nil {
		return domain.Run{}, err
	}
	if run.Role == domain.RunCoordinator && run.ShardKey != "" {
		if err := c.finishCoordinator(run, "coordinator_completed"); err != nil {
			return domain.Run{}, err
		}
	}
	return run, nil
}

// runReceipts reads the completion events for the selected runs, in commit order.
func (c command) runReceipts(runs []domain.Run) ([]domain.AuditRow, error) {
	filter := store.AuditFilter{Kinds: []domain.EventKind{domain.EventRunCompleted}}
	exact := true
	for _, run := range runs {
		if run.EndedAt == nil {
			continue
		}
		filter.EntityIDs = append(filter.EntityIDs, run.ID)
		filter.At = append(filter.At, run.EndedAt.UnixMicro())
		// A receipt may clamp its recorded end to the queue time after a clock correction.
		exact = exact && run.EndedAt.After(run.QueuedAt)
	}
	if len(filter.EntityIDs) == 0 {
		return nil, nil
	}
	if !exact {
		filter.At = nil
	}
	return c.tx.Audit(c.ctx, filter)
}

func (c command) settleReceipt(run domain.Run, req RunReceipt, evidence receiptEvidence) (domain.Run, error) {
	ended := later(c.at, run.QueuedAt)
	run.EndedAt, run.Outcome = &ended, &req.Outcome
	if req.SessionID != "" {
		run.SessionID = req.SessionID
	}
	if err := c.applyReceiptUsage(&run, req); err != nil {
		return domain.Run{}, err
	}
	if req.WorktreePath != "" {
		run.WorktreePath = req.WorktreePath
	}
	run.InstructionSurfaceDigest = strings.TrimSpace(req.InstructionSurfaceDigest)
	ev := c.event(domain.EventRunCompleted, domain.EntityRun, run.ID, run.DossierID)
	ev.Detail.ReasonCode = req.ErrorClass
	raw, _ := json.Marshal(evidence.fingerprint)
	version, _ := json.Marshal(receiptFingerprintVersion)
	ev.Detail.Changes = []domain.FieldChange{
		{Field: receiptFingerprintField, After: raw},
		{Field: receiptFingerprintVersionField, After: version},
	}
	ev.Detail.Changes = append(ev.Detail.Changes, contextChange(req)...)
	if req.ErrorMessage != "" {
		message, _ := domain.RedactText(req.ErrorMessage)
		raw, _ := json.Marshal(message)
		ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: domain.ReceiptErrorMessageField, After: raw})
	}
	if req.UnchangedDelivery != "" && evidence.delivery == nil {
		raw, _ := json.Marshal(req.UnchangedDelivery)
		ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: unchangedDeliveryField, After: raw})
	}
	if shortcuts := receiptShortcuts(run, req, evidence); len(shortcuts) > 0 {
		raw, _ := json.Marshal(shortcuts)
		ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: domain.ReceiptShortcutsField, After: raw})
	}
	if run.DossierID == nil || run.Kind.In(domain.KindAudit, domain.KindSample) {
		ev.Detail.ArtifactHashes = evidence.hashes
	} else if evidence.delivery != nil {
		ev.Detail.ArtifactHashes = []domain.Hash{*evidence.delivery}
	} else if evidence.stopped != "" {
		ev.Detail.ArtifactHashes = []domain.Hash{evidence.stopped}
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
	if len(req.RepoPatchIdentities) > 0 {
		raw, err := json.Marshal(req.RepoPatchIdentities)
		if err != nil {
			return domain.Run{}, err
		}
		ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: dispatch.RepoPatchIdentitiesField, After: raw})
	}
	if len(req.DeliveryBases) > 0 {
		raw, _ := json.Marshal(req.DeliveryBases)
		ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: dispatch.DeliveryBasesField, After: raw})
	}
	if req.PatchWithheld != "" {
		raw, err := json.Marshal(req.PatchWithheld)
		if err != nil {
			return domain.Run{}, err
		}
		ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: patchWithheldField, After: raw})
	}
	if len(req.PackagesBrokenOnBase) > 0 {
		raw, _ := json.Marshal(req.PackagesBrokenOnBase)
		ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: domain.PackagesBrokenOnBaseField, After: raw})
	}
	if len(req.RepoPackagesBrokenOnBase) > 0 {
		raw, _ := json.Marshal(req.RepoPackagesBrokenOnBase)
		ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: domain.RepoPackagesBrokenOnBaseField, After: raw})
	}
	if run.Kind == domain.KindBatchSuite {
		if head := batchHead(req.Probes); head != "" {
			raw, _ := json.Marshal(head)
			ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: batchHeadField, After: raw})
		}
		if failed := failedChecks(req.Probes); len(failed) > 0 {
			raw, _ := json.Marshal(failed)
			ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: failedChecksField, After: raw})
		}
		if len(evidence.batchPasses) > 0 {
			raw, _ := json.Marshal(evidence.batchPasses)
			ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: batchPassesField, After: raw})
		}
		if len(evidence.batchFailures) > 0 {
			raw, _ := json.Marshal(evidence.batchFailures)
			ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: batchFailuresField, After: raw})
		}
	}
	if len(req.RepoDeliveries) > 0 {
		raw, err := json.Marshal(req.RepoDeliveries)
		if err != nil {
			return domain.Run{}, err
		}
		ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: dispatch.RepoDeliveriesField, After: raw})
	}
	if evidence.files.SHA256 != "" {
		raw, err := json.Marshal(evidence.files)
		if err != nil {
			return domain.Run{}, err
		}
		ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: dispatch.DeliveryFilesField, After: raw})
	}
	if len(evidence.commits) > 0 {
		raw, _ := json.Marshal(evidence.commits)
		ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: domain.DeliveryCommitsField, After: raw})
	}
	if err := c.tx.UpdateRun(c.ctx, run.LeaseEpoch, run, ev); err != nil {
		return domain.Run{}, err
	}
	return run, c.revokeDrainedNodeTokens(run.NodeID)
}

func contextChange(req RunReceipt) []domain.FieldChange {
	if req.ContextTokens == nil {
		return nil
	}
	raw, _ := json.Marshal(req.ContextTokens)
	return []domain.FieldChange{{Field: domain.ReceiptContextField, After: raw}}
}

// receiptShortcuts is what the run tried to save tokens. A repair also fails when L0 did not take it.
func receiptShortcuts(run domain.Run, req RunReceipt, evidence receiptEvidence) map[domain.Shortcut]string {
	out := map[domain.Shortcut]string{}
	for _, s := range domain.Shortcuts {
		if cause, tried := req.Shortcuts[s]; tried {
			out[s] = reasonText(cause)
		}
	}
	if run.Role == domain.RunReviewer && req.DeliverySHA256 != nil {
		out[domain.ShortcutRepair] = evidence.repairRefusal
	}
	return out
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
	if req.ErrorClass == string(domain.FailureVerificationDefect) {
		detail := "verification defect"
		if msg := strings.TrimSpace(req.ErrorMessage); msg != "" {
			redacted, _ := domain.RedactText(msg)
			detail = redacted
		}
		fc := domain.FailureVerificationDefect
		saved, err := c.appendAttempt(d, domain.Attempt{
			IntentRev:           run.IntentRev,
			Approach:            d.Approach,
			RunIDs:              []domain.ID{run.ID},
			ArtifactHashes:      slices.Clone(evidence.hashes),
			Verification:        domain.Verification{Result: domain.VerificationFail},
			FailureClass:        &fc,
			RootCauseRef:        string(run.ID),
			LearnedHypothesis:   detail,
			CountsAgainstBudget: fc.ConsumesBudget(),
			RouterStateVer:      run.RouterStateVer,
			PolicyPackVer:       run.PolicyPackVer,
			DecidedBy:           l0,
		}, req.ErrorClass)
		if err != nil {
			return domain.Dossier{}, err
		}
		if err := c.noteWakeTrigger(saved, domain.WakeAcceptanceFailure, detail); err != nil {
			return domain.Dossier{}, err
		}
		return c.tx.Dossier(c.ctx, saved.ID)
	}
	if req.ErrorClass == string(plugin.ErrorUnknownModel) {
		if !c.matchesNamedRoute(d, run) {
			if !domain.TerminalState(d.State) && d.State != domain.DossierParked {
				pools, err := c.currentPools()
				if err != nil {
					return domain.Dossier{}, err
				}
				if _, err := c.tryEnqueue(d, run.Role, nil, domain.RunFromSteer, pools); err != nil {
					return domain.Dossier{}, err
				}
			}
			return c.tx.Dossier(c.ctx, d.ID)
		}
		if err := c.holdForUnknownModel(d, run, req.ErrorMessage); err != nil {
			return domain.Dossier{}, err
		}
		return c.tx.Dossier(c.ctx, d.ID)
	}
	if req.ErrorClass == "failure" {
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
	// quota, environment, auth and refused failures are kernel-classified without consuming rework budget.
	pools, err := c.currentPools()
	if err != nil {
		return domain.Dossier{}, err
	}
	evidenceRefs := make([]string, 0, len(evidence.hashes))
	for _, h := range evidence.hashes {
		evidenceRefs = append(evidenceRefs, string(h))
	}
	class := plugin.ErrorClass(req.ErrorClass)
	res, err := c.s.cfg.Dispatch.ClassifyKernelFailure(c.ctx, c.tx, dispatch.KernelFailureRequest{
		Run:        run,
		Dossier:    d,
		ErrorClass: req.ErrorClass,
		Evidence:   evidenceRefs,
		Pools:      pools,
		Now:        c.at,
		Silent: run.Role == domain.RunWorker && class == plugin.ErrorEnvironment &&
			strings.HasPrefix(req.ErrorMessage, domain.RunSilentPrefix),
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

	// Enforce SPEC §4.5–§4.6: quota/environment/auth/refused never consume
	// rework budget.
	res.Attempt.CountsAgainstBudget = false
	saved, err := c.appendAttempt(d, res.Attempt, req.ErrorClass)
	if err != nil {
		return domain.Dossier{}, err
	}
	switch {
	case res.PlatformRefused:
		if err := c.holdForRefusal(saved, run.Role); err != nil {
			return domain.Dossier{}, err
		}
		return c.tx.Dossier(c.ctx, saved.ID)
	case res.EnvironmentStop != "":
		if err := c.stopForEnvironment(saved, res.EnvironmentStop); err != nil {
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
	if pool.Unavailable == dispatch.PoolRetired {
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
	addressee := d.Owner
	if snap.NodeID != "" {
		node, err := c.tx.Node(c.ctx, snap.NodeID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if err == nil && node.Owner != "" {
			addressee = node.Owner
		}
	}
	tier, key, msg := poolAlertSpec(alertKind, snap.ID)
	pid := snap.ID
	_, err = c.upsertOperationalAlert(alertKind, key, addressee, tier, msg, []domain.ID{d.ID}, &pid)
	return err
}

// reconcileDelivery stages the outstanding follow-ups for the current delivery.
func (c command) reconcileDelivery(d domain.Dossier, pools []domain.PoolSnapshot) (domain.Dossier, error) {
	return c.reconcileDeliveryOn(d, pools, "")
}

func (c command) reconcileDeliveryOn(d domain.Dossier, pools []domain.PoolSnapshot, observedTip string) (domain.Dossier, error) {
	if d.State != domain.DossierDelivered || d.Delivery == nil {
		return d, nil
	}
	hold, err := dispatch.WorkerHold(c.ctx, c.tx, d)
	if err != nil || hold.WaitingOn != domain.WaitNone {
		return d, err
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDossierStateChanged}})
	if err != nil {
		return d, err
	}
	if !slices.ContainsFunc(rows, func(row domain.AuditRow) bool {
		return dispatch.DeliveryEvent(row) && row.Detail.ArtifactHashes[0] == d.Delivery.ArtifactSHA256
	}) {
		return d, nil
	}
	progress, err := dispatch.DeliveryProgress(c.ctx, c.tx, d)
	if err != nil {
		return d, err
	}
	if progress.Failed {
		return d, nil
	}
	if d, err = c.continueMessageRework(d); err != nil || d.State != domain.DossierDelivered {
		return d, err
	}
	effects, err := c.tx.SideEffects(c.ctx, store.SideEffectFilter{DossierID: &d.ID})
	if err != nil {
		return d, err
	}
	asks, err := c.tx.Asks(c.ctx, &d.ID)
	if err != nil {
		return d, err
	}
	released := false
	for i, se := range effects {
		cleared, err := c.settlePolicyHold(d, se, asks)
		if err != nil {
			return d, err
		}
		if cleared {
			effects[i].HeldPredicate, effects[i].Reason = "", policyHoldEnded
			released = true
		}
	}
	if released {
		d, err = c.tx.Dossier(c.ctx, d.ID)
		if err != nil {
			return d, err
		}
		asks, err = c.tx.Asks(c.ctx, &d.ID)
		if err != nil {
			return d, err
		}
	}
	if ask := d.BlockingAsk(domain.RunWorker, asks); ask != nil {
		if ask.Is(domain.AboutInconclusive) {
			return c.releaseNodeHold(d, ask)
		}
		return d, nil
	}
	if slices.ContainsFunc(effects, func(se domain.SideEffect) bool {
		// An unknown external change of an earlier goal holds the publication, not the review.
		return se.State == domain.SideEffectOutcomeUnknown && (!merge.IsExternal(se) || se.IntentRev == d.Intent.Rev)
	}) {
		return d, err
	}
	runs, matches := progress.Runs, progress.Matches
	for _, se := range effects {
		if matches[se.RunID] && awaitingSideEffectAuthorization(se, d) && !approvedSideEffect(asks, d.Owner, se.OpID) {
			if needsReplacementAuthorization(asks, d.Owner, se.OpID) {
				if err := c.openAuthorizationAsk(d, se.OpID, mergeQuestion(se.Target, se.HeldPredicate)); err != nil {
					return d, err
				}
				return c.tx.Dossier(c.ctx, d.ID)
			}
			return d, nil
		}
	}
	inconclusive, err := inconclusiveVerifiers(c.ctx, c.tx, d)
	if err != nil {
		return d, err
	}
	active := make(map[domain.RunRole]bool)
	for _, run := range runs {
		if run.Kind == domain.KindShadow || run.IntentRev != d.Intent.Rev {
			continue
		}
		active[run.Role] = active[run.Role] || run.EndedAt == nil
	}
	// The observer can see a worker commit before its receipt arrives.
	if active[domain.RunWorker] {
		return d, nil
	}
	trial, err := dispatch.OnTrial(c.ctx, c.tx, d)
	if err != nil {
		return d, err
	}
	if progress.SmallReason != "" {
		if err := c.noteDecision(d, progress.SmallReason); err != nil {
			return d, err
		}
	}

	var roles []domain.RunRole
	// The landing comes first: a check that has to wait does not hold it.
	if !progress.Published && !externalHoldsMerge(effects, matches) {
		if hold, err := dispatch.LandingHold(c.ctx, c.tx, d, progress); err != nil {
			return d, err
		} else if hold == "" {
			roles = append(roles, domain.RunMerge)
		}
	}
	// Queue the outstanding review beside the checks.
	// A small delivery awaiting proof that can replace review needs no review run yet.
	if progress.ReviewOwed() && trial == nil {
		roles = append(roles, domain.RunReviewer)
	}
	if progress.ChecksOwed {
		roles = append(roles, domain.RunVerifier)
	}
	if d.HasMerge() && progress.ChecksPassed && !progress.ChecksOwed {
		for _, run := range runs {
			if run.Role == domain.RunVerifier && run.Kind == domain.KindItem &&
				run.EndedAt == nil && run.LeasedAt == nil && run.IntentRev == d.Intent.Rev {
				if err := c.revokeRun(run, "delivery_checks_passed"); err != nil {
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
			_, failing, err := dispatch.MergeRetryAt(c.ctx, c.tx, d, progress.DeliveryReviewStatus)
			if err != nil {
				return d, err
			}
			if failing != nil {
				if err := c.tell(mergeRetryNotice(d), d.Owner, mergeRetryMessage(*failing), d.ID); err != nil {
					return d, err
				}
			}
		}
		if active[role] {
			continue
		}
		req := dispatch.EnqueueRequest{DossierID: d.ID, Role: role, Provenance: domain.RunFromScheduled, Pools: pools}
		if role == domain.RunVerifier || role == domain.RunMerge && len(inconclusive) > 0 {
			hold, tip, failoverFrom, err := c.environmentRetry(d, runs, role, inconclusive, observedTip, asks)
			if err != nil {
				return d, err
			}
			if hold {
				d, err = c.tx.Dossier(c.ctx, d.ID)
				if err == nil && trial != nil && d.WaitingOn == domain.WaitNode {
					return c.leaveTrial(d, *trial, false) // the one node with the commit cannot check it
				}
				return d, err
			}
			req.BriefOverride, req.FailoverFrom = tip, failoverFrom
		}
		if _, err := c.enqueueRun(&d, req); err != nil {
			return d, err
		}
		d, err = c.tx.Dossier(c.ctx, d.ID)
		if err != nil || d.State != domain.DossierDelivered {
			return d, err
		}
	}
	return d, nil
}

// scheduleProbeRetry leases one fresh verifier to re-run a required probe check that just failed
// for the first time on this delivery: a flake check, not rework,
// so it never counts against the §4.5 rework budget. A verifier already in flight for this intent
// covers the retry, so this is a no-op then. Enqueueing is itself a no-op without a configured
// Dispatch.
func (c command) scheduleProbeRetry(d domain.Dossier) error {
	runs, err := c.tx.Runs(c.ctx, &d.ID)
	if err != nil {
		return err
	}
	if checksRunning(runs, d, domain.RunVerifier) {
		return nil
	}
	pools, err := c.currentPools()
	if err != nil {
		return err
	}
	_, err = c.tryEnqueue(d, domain.RunVerifier, nil, domain.RunFromScheduled, pools)
	return err
}

func checksRunning(runs []domain.Run, d domain.Dossier, role domain.RunRole) bool {
	return slices.ContainsFunc(runs, func(run domain.Run) bool {
		return run.Role == role && run.IntentRev == d.Intent.Rev && run.Kind != domain.KindShadow && run.EndedAt == nil
	})
}

// environmentRetryBackoff spaces the fresh verifier runs that follow an environment-inconclusive
// probe round; after len(environmentRetryBackoff) consecutive rounds the dossier is held on its node.
const environmentProbeInconclusive = "environment_probe_inconclusive"

var environmentRetryBackoff = []time.Duration{2 * time.Minute, 5 * time.Minute, 15 * time.Minute}

type inconclusiveProbe struct {
	at     time.Time
	scoped domain.ProbeResult
	checks []domain.ProbeResult
}

// inconclusiveVerifiers identifies runs that must be retried.
func inconclusiveVerifiers(ctx context.Context, r store.Reader, d domain.Dossier) (map[domain.ID]inconclusiveProbe, error) {
	probes, err := r.ProbeResults(ctx, d.ID)
	if err != nil {
		return nil, err
	}
	return inconclusiveProbes(d, probes), nil
}

func inconclusiveProbes(d domain.Dossier, probes []domain.ProbeResult) map[domain.ID]inconclusiveProbe {
	required := make(map[domain.ID]bool, len(d.Intent.Acceptance))
	for _, check := range d.Intent.Acceptance {
		if check.Required && check.Kind.IsCommand() {
			required[check.ID] = true
		}
	}
	out := make(map[domain.ID]inconclusiveProbe)
	for _, p := range probes {
		if p.Result == domain.VerificationInconclusive && p.IntentRev == d.Intent.Rev &&
			p.DeliverySHA256 == d.Delivery.ArtifactSHA256 && (required[p.CheckID] || p.CheckID == domain.ScopedCheckID) {
			probe := out[p.RunID]
			probe.at = p.RecordedAt
			if p.CheckID == domain.ScopedCheckID {
				probe.scoped = p
			}
			probe.checks = append(probe.checks, p)
			out[p.RunID] = probe
		}
	}
	return out
}

func finishedChecks(d domain.Dossier, runs []domain.Run, role domain.RunRole) []domain.Run {
	var verifiers []domain.Run
	for _, run := range runs {
		if run.Role == role && run.Kind != domain.KindShadow && run.IntentRev == d.Intent.Rev && run.EndedAt != nil {
			verifiers = append(verifiers, run)
		}
	}
	slices.SortStableFunc(verifiers, func(a, b domain.Run) int { return a.QueuedAt.Compare(b.QueuedAt) })
	return verifiers
}

func environmentRetryAt(probe inconclusiveProbe, consecutive int, held bool) time.Time {
	if held && probe.scoped.ScopedTimeout == nil {
		return probe.at.Add(nodeHoldRetry)
	}
	return probe.at.Add(environmentRetryBackoff[min(consecutive, len(environmentRetryBackoff))-1])
}

// checkRetryWait reads the timer used by reconciliation for each kind of lease.
func checkRetryWait(ctx context.Context, r store.Reader, d domain.Dossier, runs []domain.Run, role domain.RunRole, at time.Time) (domain.DossierWait, error) {
	if d.WaitingOn != domain.WaitNone && d.WaitingOn != domain.WaitNode || checksRunning(runs, d, role) {
		return domain.DossierWait{}, nil
	}
	verifiers := finishedChecks(d, runs, role)
	if len(verifiers) == 0 || !at.Before(verifiers[len(verifiers)-1].EndedAt.Add(nodeHoldRetry)) {
		return domain.DossierWait{}, nil
	}
	inconclusive, err := inconclusiveVerifiers(ctx, r, d)
	if err != nil {
		return domain.DossierWait{}, err
	}
	n := 0
	for _, run := range slices.Backward(verifiers) {
		if _, ok := inconclusive[run.ID]; !ok {
			break
		}
		n++
	}
	if n == 0 {
		return domain.DossierWait{}, nil
	}
	probe := inconclusive[verifiers[len(verifiers)-1].ID]
	until := environmentRetryAt(probe, n, n >= len(environmentRetryBackoff) && d.WaitingOn == domain.WaitNode)
	if !at.Before(until) {
		return domain.DossierWait{}, nil
	}
	token := "waiting to retry the verifier"
	if role == domain.RunMerge {
		token = "waiting to retry the check before landing"
	}
	return domain.DossierWait{WaitingOn: d.WaitingOn, Since: probe.at, Until: &until,
		Detail: &domain.WaitDetail{Token: token}}, nil
}

// environmentRetry decides whether a verifier may be leased now. Consecutive environment-
// inconclusive runs are retried after a backoff on a different node when one exists (failoverFrom);
// the third holds the dossier with waiting_on=node. Scoped timeouts keep backing off and retrying,
// while a check blocked solely by a red base waits for the target branch to move.
func (c command) environmentRetry(d domain.Dossier, runs []domain.Run, role domain.RunRole, inconclusive map[domain.ID]inconclusiveProbe, observedTip string, asks []domain.Ask) (hold bool, tip string, failoverFrom *domain.ID, err error) {
	verifiers := finishedChecks(d, runs, role)
	n := 0
	for i := len(verifiers) - 1; i >= 0; i-- {
		probe, ok := inconclusive[verifiers[i].ID]
		if !ok {
			break
		}
		if len(probe.checks) == 1 && len(d.RepoTargets) == 1 {
			base, err := dispatch.RedScopedBase(c.ctx, c.tx, probe.scoped)
			if err != nil {
				return false, "", nil, err
			}
			if base != "" {
				if n > 0 {
					break
				}
				repo, err := c.tx.Repository(c.ctx, d.SingleRepo())
				if err != nil {
					return false, "", nil, err
				}
				ref, _ := dispatch.ItemBranch(repo, d)
				run := verifiers[i]
				tried, err := dispatch.ScopedRetryTip(c.ctx, c.tx, run)
				if err != nil {
					return false, "", nil, err
				}
				event := domain.EventRunQueued
				if tried != "" && run.LeasedAt != nil {
					event = domain.EventRunLeased
				}
				tip, err := c.scopedLandingAfter(domain.RepoBranch{RepoID: repo.ID, Branch: ref}, run, event)
				if err != nil {
					return false, "", nil, err
				}
				if tip != "" && tip != base && tip != tried {
					return false, tip, nil, nil
				}
				if observedTip != "" && observedTip != base && observedTip != tried {
					return false, observedTip, nil, nil
				}
				if d.WaitingOn != domain.WaitExternal {
					_, err = c.setWaiting(d, domain.WaitExternal, domain.ScopedBaseRed)
				}
				return true, "", nil, err
			}
		}
		n++
	}
	if n == 0 {
		return false, "", nil, nil
	}
	last := verifiers[len(verifiers)-1]
	probe := inconclusive[last.ID]
	if probe.scoped.ScopedTimeout != nil {
		return c.at.Before(environmentRetryAt(probe, n, false)), "", &last.ID, nil
	}
	key := domain.AboutInconclusive.Key(string(last.ID))
	for _, ask := range asks {
		if ask.RootCauseKey != key {
			continue
		}
		if ask.State == domain.AskAnswered && ask.AnswerOption != nil && *ask.AnswerOption == domain.RerunCheckOption {
			return false, "", &last.ID, nil
		}
		if ask.State == domain.AskWithdrawn {
			changed, err := c.nodeBuildChangedSince(probe.at)
			if changed || err != nil {
				return false, "", &last.ID, err
			}
		}
	}
	if n >= 2 {
		previous := inconclusive[verifiers[len(verifiers)-2].ID]
		if asked, err := c.askAboutInconclusive(d, key, probe, previous, n > len(environmentRetryBackoff)); asked || err != nil {
			return asked, "", nil, err
		}
	}
	if n >= len(environmentRetryBackoff) {
		if d.WaitingOn != domain.WaitNode {
			_, err = c.setWaiting(d, domain.WaitNode, environmentProbeInconclusive)
			return true, "", nil, err
		}
		if !c.at.Before(environmentRetryAt(probe, n, true)) {
			return false, "", &last.ID, nil
		}
		changed, err := c.nodeBuildChangedSince(probe.at)
		return !changed, "", &last.ID, err
	}
	return c.at.Before(environmentRetryAt(probe, n, false)), "", &last.ID, nil
}

func sameOptional[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func (c command) revokeRuns(id domain.ID, reason string) error {
	return c.revokeRunsWhere(id, reason, func(domain.Run) bool { return false })
}

func (c command) revokeRunsExcept(id domain.ID, reason string, skipRunID domain.ID) error {
	return c.revokeRunsWhere(id, reason, func(run domain.Run) bool { return run.ID == skipRunID })
}

// revocableRuns returns every active run of the dossier that skip does not exempt,
// and the active runs behind its requested side effects.
func (c command) revocableRuns(id domain.ID, reason string, skip func(domain.Run) bool) ([]domain.Run, error) {
	runs, err := c.tx.Runs(c.ctx, &id)
	if err != nil {
		return nil, err
	}
	preserveShadow := reason == "confirmed" || reason == "acceptance_failed" || reason == "audit_rework"
	seen := make(map[domain.ID]bool)
	var out []domain.Run
	add := func(run domain.Run) {
		if run.EndedAt != nil || skip(run) || seen[run.ID] || (preserveShadow && run.Kind == domain.KindShadow) {
			return
		}
		seen[run.ID] = true
		out = append(out, run)
	}
	for _, run := range runs {
		add(run)
	}
	effects, err := c.tx.SideEffects(c.ctx, store.SideEffectFilter{DossierID: &id})
	if err != nil {
		return nil, err
	}
	for _, se := range effects {
		if se.State != domain.SideEffectRequested || seen[se.RunID] {
			continue
		}
		run, err := c.tx.Run(c.ctx, se.RunID)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		add(run)
	}
	return out, nil
}

// revokeRunsWhere revokes (K6: bumps the lease epoch of) every active run of the dossier that skip
// does not exempt, and the runs behind its requested side effects.
func (c command) revokeRunsWhere(id domain.ID, reason string, skip func(domain.Run) bool) error {
	runs, err := c.revocableRuns(id, reason, skip)
	if err != nil {
		return err
	}
	return c.revokeRunList(runs, reason)
}

func (c command) revokeRunList(runs []domain.Run, reason string) error {
	for _, run := range runs {
		if err := c.revokeRun(run, reason); err != nil {
			return err
		}
	}
	return nil
}

// revokeRun cancels one live run (K6: bumps its lease epoch) with reason, zeroing the
// reservation of a run that was never leased.
func (c command) revokeRun(run domain.Run, reason string, related ...domain.ID) error {
	epoch := run.LeaseEpoch
	run.LeaseEpoch++
	outcome := domain.RunCancelled
	ended := later(c.at, run.QueuedAt)
	run.EndedAt, run.Outcome = &ended, &outcome
	if run.Tokens == nil && run.TokensUnavailable == "" && epoch > 0 {
		run.TokensUnavailable = domain.TokensUnavailableInterrupted
	}
	if run.Cost == nil && epoch == 0 && run.NodeID == "" {
		run.ReservedCost = 0
		run.Cost = new(0.0)
		run.CostBasis = new(domain.BasisMeasured)
	}
	ev := c.event(domain.EventRunRevoked, domain.EntityRun, run.ID, run.DossierID)
	if run.LeasedAt == nil {
		run.CloseWait(ended, &ev.Detail)
	}
	ev.Detail.ReasonCode = reason
	ev.Detail.RelatedIDs = related
	if err := c.tx.UpdateRun(c.ctx, epoch, run, ev); err != nil {
		return err
	}
	return c.releaseRunPathClaims(run.ID, reason)
}

func (c command) recordInterruptedUsage(run domain.Run, req RunReceipt) (domain.Run, error) {
	if req.SessionID != "" {
		run.SessionID = req.SessionID
	}
	if req.WorktreePath != "" {
		run.WorktreePath = req.WorktreePath
	}
	if err := c.applyReceiptUsage(&run, req); err != nil {
		return domain.Run{}, err
	}
	ev := c.event(domain.EventRunCompleted, domain.EntityRun, run.ID, run.DossierID)
	ev.Detail.ReasonCode = domain.InterruptedUsageCode
	ev.Detail.Changes = contextChange(req)
	if err := c.tx.UpdateRun(c.ctx, run.LeaseEpoch, run, ev); err != nil {
		return domain.Run{}, err
	}
	return run, nil
}

// applyReceiptUsage records per-run usage, subtracting the prior session total once
// when the runtime adapter reports cumulative session totals (SPEC §2.2, §12.2).
func (c command) applyReceiptUsage(run *domain.Run, req RunReceipt) error {
	run.TokensBeforeFirstWrite = req.TokensBeforeFirstWrite
	run.StepUsage = req.StepUsage
	if req.ProcessUsage != nil {
		usage := *req.ProcessUsage
		if usage.CPUSeconds == nil {
			usage.CPUUnavailable = cmp.Or(redact(usage.CPUUnavailable), "process CPU was not reported")
		} else {
			usage.CPUUnavailable = ""
		}
		if usage.PeakBytes == nil {
			usage.PeakUnavailable = cmp.Or(redact(usage.PeakUnavailable), "process memory was not reported")
		} else {
			usage.PeakUnavailable = ""
		}
		if run.Resources == nil {
			run.Resources = &domain.RunResources{}
		}
		run.Resources.Process = &usage
	}
	for name, usage := range req.NamedResourceUsage {
		if !domain.ValidResourceName(name) || !usage.Valid() {
			continue
		}
		if run.Resources == nil {
			run.Resources = &domain.RunResources{}
		}
		if run.Resources.Named == nil {
			run.Resources.Named = make(map[string]domain.NamedResourceUsage)
		}
		run.Resources.Named[name] = usage
	}
	if req.UsageScope == domain.UsageScopeSession && run.SessionID != "" {
		runs, err := c.tx.Runs(c.ctx, run.DossierID)
		if err != nil {
			return err
		}
		var prior *domain.Run
		alreadyCounted := false
		for i := range runs {
			r := &runs[i]
			if r.ID == run.ID || r.SessionID != run.SessionID || r.EndedAt == nil {
				continue
			}
			if r.QueuedAt.After(run.QueuedAt) {
				// A later receipt can already have charged this part of the session.
				if req.Tokens != nil && r.Tokens != nil && r.SessionUsage != nil && r.SessionUsage.Tokens != nil {
					total := *r.SessionUsage.Tokens
					alreadyCounted = alreadyCounted || total-*r.Tokens < *req.Tokens && *req.Tokens <= total
				}
				continue
			}
			if prior == nil || r.EndedAt.After(*prior.EndedAt) ||
				(r.EndedAt.Equal(*prior.EndedAt) && (r.QueuedAt.After(prior.QueuedAt) || (r.QueuedAt.Equal(prior.QueuedAt) && r.ID > prior.ID))) {
				prior = r
			}
		}
		if req.Tokens != nil || req.Cost != nil || req.TokenParts != (domain.TokenParts{}) {
			run.SessionUsage = &domain.SessionUsage{TokenParts: req.TokenParts, Tokens: req.Tokens, Cost: req.Cost}
		}
		if alreadyCounted {
			subtractSessionUsage(run, req, run.SessionUsage)
		} else if prior == nil {
			run.Tokens, run.TokenParts = req.Tokens, req.TokenParts
			run.Cost, run.CostBasis = req.Cost, req.CostBasis
			run.TokensUnavailable = ""
		} else {
			var earlier *domain.SessionUsage
			if prior.SessionUsage != nil {
				earlier = prior.SessionUsage
			} else if prior.Tokens != nil || prior.Cost != nil || prior.TokenParts != (domain.TokenParts{}) {
				earlier = &domain.SessionUsage{TokenParts: prior.TokenParts, Tokens: prior.Tokens, Cost: prior.Cost}
			}
			subtractSessionUsage(run, req, earlier)
		}
	} else {
		run.Tokens, run.TokenParts = req.Tokens, req.TokenParts
		run.Cost, run.CostBasis = req.Cost, req.CostBasis
		run.TokensUnavailable = ""
	}
	if run.Tokens == nil && run.TokensUnavailable == "" && run.Outcome != nil && isInterruptedOutcome(*run.Outcome) {
		run.TokensUnavailable = domain.TokensUnavailableInterrupted
	}
	return nil
}

func isInterruptedOutcome(o domain.RunOutcome) bool {
	return o == domain.RunCancelled || o == domain.RunLeaseLost || o == domain.RunOutcomeUnknown
}

func subtractSessionUsage(run *domain.Run, req RunReceipt, earlier *domain.SessionUsage) {
	if earlier != nil && req.Tokens != nil && earlier.Tokens != nil && *req.Tokens < *earlier.Tokens {
		run.Tokens, run.TokenParts = req.Tokens, req.TokenParts
		run.Cost, run.CostBasis = req.Cost, req.CostBasis
		run.TokensUnavailable = ""
		return
	}
	subInt := func(cur, prev *int64) (*int64, bool) {
		if cur == nil {
			return nil, false
		}
		if prev == nil {
			return nil, true
		}
		if *cur < *prev {
			return new(*cur), false
		}
		return new(*cur - *prev), false
	}
	var prevTokens *int64
	var previous domain.TokenParts
	var prevCost *float64
	if earlier != nil {
		prevTokens, previous, prevCost = earlier.Tokens, earlier.TokenParts, earlier.Cost
	}
	current, previous := domain.AlignWrites(req.TokenParts, previous)
	var unknownTotal bool
	run.Tokens, unknownTotal = subInt(req.Tokens, prevTokens)
	if unknownTotal {
		run.TokensUnavailable = domain.TokensUnavailableUnknownPrior
	} else {
		run.TokensUnavailable = ""
	}
	run.Input, _ = subInt(current.Input, previous.Input)
	run.CacheWrite, _ = subInt(current.CacheWrite, previous.CacheWrite)
	run.CacheRead, _ = subInt(current.CacheRead, previous.CacheRead)
	run.Output, _ = subInt(current.Output, previous.Output)
	run.Turns, _ = subInt(current.Turns, previous.Turns)
	if req.PeakStepTokens != nil {
		run.Turns = req.Turns // Measured steps describe the current run even when spend is cumulative.
	}
	if req.Cost != nil && req.CostBasis != nil && prevCost != nil {
		if *req.Cost < *prevCost {
			run.Cost = new(*req.Cost)
		} else {
			run.Cost = new(*req.Cost - *prevCost)
		}
		run.CostBasis = new(*req.CostBasis)
	} else {
		run.Cost, run.CostBasis = nil, nil
	}
}
