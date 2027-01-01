package nodeagent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

// DefaultRunWall bounds one run when the dossier sets no wall cap, so a wedged
// run cannot hold its lease (and be heartbeated) forever.
const DefaultRunWall = 2 * time.Hour

// drainGrace is the margin past a run's wall limit for it to end, deliver, and
// report its receipt before a draining node cancels it.
const drainGrace = 5 * time.Minute

// DefaultDrainTimeout is how long a draining node waits for runs under the default
// wall limit: one run limit plus margin to end, deliver, and report.
const DefaultDrainTimeout = DefaultRunWall + drainGrace

// defaultRunWall is DefaultRunWall; a var so tests can shorten it without a runtime knob.
var defaultRunWall = DefaultRunWall

// ErrInterrupted stops foreground work while leaving its session available for resume.
var ErrInterrupted = errors.New("interrupted by the person running teuet do")

const interruptedReceiptTimeout = 5 * time.Second

var errRunEnded = errors.New("run ended in the ledger")

type activeRuntime struct {
	stop context.CancelCauseFunc
	done chan struct{}
	wall time.Duration
}

func (a *agent) runClaimedLease(ctx context.Context, pull kernel.PullLeaseResult) error {
	run := pull.Run.Classified()
	runCtx, stop := context.WithCancelCause(ctx)
	active := activeRuntime{stop: stop, done: make(chan struct{}), wall: runWallLimit(run, pull)}
	a.mu.Lock()
	if a.activeRuntimes == nil {
		a.activeRuntimes = make(map[domain.ID]activeRuntime)
	}
	a.activeRuntimes[run.ID] = active
	a.mu.Unlock()
	if a.drainUpdate != nil {
		select {
		case a.drainUpdate <- struct{}{}:
		default:
		}
	}
	defer func() {
		stop(nil)
		a.mu.Lock()
		delete(a.activeRuntimes, run.ID)
		close(active.done)
		a.mu.Unlock()
	}()

	stopHB := a.maybeStartRunHeartbeat(ctx)
	defer stopHB()
	defer a.trackLease(run)()

	receipt := a.executeRun(runCtx, run, pull)
	defer a.store.forget(receipt.Artifacts)
	if receipt.ProcessUsage == nil {
		receipt.ProcessUsage = &domain.ProcessUsage{CPUUnavailable: "process did not start", PeakUnavailable: "process did not start"}
	}
	err := a.deliverRunReceipt(runCtx, run, receipt)
	if err != nil && (errors.Is(err, kernel.ErrStaleEpoch) || context.Cause(runCtx) == errRunEnded) {
		// L0 ended the run. Only the usage of the previous epoch can still be recorded.
		usage := interruptedRunReceipt(run, receipt)
		usage.Artifacts = nil
		usage.RunID, usage.LeaseEpoch = run.ID, run.LeaseEpoch
		lateCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), interruptedReceiptTimeout)
		defer cancel()
		_ = retryTransient(lateCtx, func() error {
			_, err := a.client.RecordReceipt(lateCtx, usage)
			return err
		})
		return nil
	}
	_, _ = a.reportReserved(ctx, run.Runtime)
	return err
}

func (a *agent) deliverRunReceipt(runCtx context.Context, run domain.Run, receipt kernel.RunReceipt) error {
	receipt.Artifacts = slices.Clone(receipt.Artifacts)
	err := a.sendRunReceipt(runCtx, run, receipt, false)
	cause := context.Cause(runCtx)
	if err == nil || (cause != ErrInterrupted && cause != context.Canceled) {
		return err
	}
	// A stop can arrive during execution, upload or submission. Give the short
	// receipt its own deadline, even when the node's parent context is cancelled.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(runCtx), interruptedReceiptTimeout)
	defer cancel()
	short := interruptedRunReceipt(run, receipt)
	if cause == context.Canceled {
		short.ErrorMessage = "interrupted by node shutdown"
	}
	return a.sendRunReceipt(ctx, run, short, true)
}

func (a *agent) sendRunReceipt(receiptCtx context.Context, run domain.Run, receipt kernel.RunReceipt, interrupted bool) error {
	if err := receiptCtx.Err(); err != nil {
		return err
	}
	if a.cfg.CASPresigner != nil && len(receipt.Artifacts) != 0 {
		if err := a.uploadReceiptArtifacts(receiptCtx, &receipt); err != nil {
			switch {
			case interrupted:
				receipt.Artifacts = nil
			case receiptCtx.Err() != nil:
				return receiptCtx.Err()
			default:
				message, _ := domain.RedactText(err.Error())
				var withheld *evidenceWithheldError
				if errors.As(err, &withheld) && (run.Role == domain.RunVerifier || withheld.checkID != "") {
					receipt.Outcome = domain.RunFailed
					receipt.ErrorClass = string(domain.FailureVerificationDefect)
					receipt.ErrorMessage = message
				} else {
					failReceipt(&receipt, plugin.ErrorEnvironment, "upload receipt artifacts: %s", message)
				}
				receipt.Artifacts, receipt.Probes = nil, nil
				receipt.DeliverySHA256, receipt.RepoDeliveries, receipt.RetryAt = nil, nil, nil
				receipt.UnchangedDelivery = ""
				receipt.PatchIdentity, receipt.PatchWithheld, receipt.Review = "", "", nil
				receipt.FileStats, receipt.ChangedPaths, receipt.BundleFiles = nil, nil, nil
			}
		}
	}
	receipt.RunID, receipt.LeaseEpoch = run.ID, run.LeaseEpoch
	if receipt.InstructionSurfaceDigest == "" {
		receipt.InstructionSurfaceDigest = a.runtimeInstructionSurfaceDigest(run.Runtime)
	}
	return a.recordReceipt(receiptCtx, receipt)
}

func runWall(limit *time.Duration) time.Duration {
	if limit != nil && *limit > 0 {
		return *limit
	}
	return defaultRunWall
}

func runWallLimit(run domain.Run, pull kernel.PullLeaseResult) time.Duration {
	wall := runWall(pull.WallCap)
	if run.Role == domain.RunWorker && !pull.DesignRun && len(pull.PathClaims) > 1 {
		return wall * time.Duration(len(pull.PathClaims))
	}
	return wall
}

func (a *agent) drainWait() time.Duration {
	if a.cfg.DrainTimeout > 0 {
		return a.cfg.DrainTimeout
	}
	wall := defaultRunWall
	a.mu.Lock()
	for _, active := range a.activeRuntimes {
		if active.wall > wall {
			wall = active.wall
		}
	}
	a.mu.Unlock()
	return wall + drainGrace
}

// executeRun does the work of a run of any role in a temporary directory of its own. When it
// returns, the processes of the run have ended and the directory is gone (SPEC §9.11).
func (a *agent) executeRun(ctx context.Context, run domain.Run, pull kernel.PullLeaseResult) (receipt kernel.RunReceipt) {
	dir, err := makeRunDir(run)
	if run.Role == domain.RunVerifier {
		if disk := a.verifierDiskDir(run.ID); disk != "" {
			if merge.CheckoutOutOfSpace(err) {
				dir, err = disk, makeVerifierDiskDir(disk, run.ID)
			} else if err == nil {
				ctx = merge.WithCheckoutFallback(ctx, sync.OnceValues(func() (string, error) {
					err := makeVerifierDiskDir(disk, run.ID)
					return runTempDir(disk), err
				}))
			}
		}
	}
	if err != nil {
		receipt = environmentFailure("prepare the temporary directory of the run: %v", err)
		setZeroCost(&receipt)
		return receipt
	}
	entry, mark := plugin.NewMark(os.Environ())
	a.markRunMemory(run.ID, mark)
	var cpu runCPU
	ctx = merge.WithProcessUsage(ctx, cpu.observe)
	if run.Role == domain.RunMerge {
		ctx = merge.WithProcessStart(ctx, func() { a.sampleShortMerge(run.ID) })
	}
	defer func() { receipt.ProcessUsage = a.processUsage(run.ID, &cpu) }()
	defer a.recordActiveRun(run, dir, mark)()
	defer func() { receipt.WorktreePath = filepath.ToSlash(receipt.WorktreePath) }()
	tmpDir := runTempDir(dir)
	env := []string{entry}
	if a.cfg.ConfigFile != "" {
		env = append(env, "TEUET_RUN_ID="+string(run.ID))
		receipts := filepath.Join(tmpDir, "named-resources-"+mark)
		env = append(env, ResourceReceiptsEnv+"="+receipts)
		defer func() { receipt.NamedResourceUsage = readResourceReceipts(receipts) }()
		if data, err := a.readConfigFile(); err == nil {
			if cfg, err := ParseNodeConfig(data); err == nil && len(cfg.Resources) > 0 {
				env = append(env, "TEUET_HOME="+filepath.Dir(a.cfg.ConfigFile))
			}
		}
	}
	ctx = merge.WithCommandEnv(merge.WithTempDir(ctx, tmpDir), env...)
	if run.Role == domain.RunMerge {
		// A finished publication can still be reported after the work deadline.
		ctx = context.WithValue(ctx, reportContextKey{}, ctx)
	}
	if run.Role == domain.RunVerifier || run.Role == domain.RunMerge {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, runWall(pull.WallCap))
		defer cancel()
	}
	switch run.Role {
	case domain.RunWorker:
		return a.executeWorkerRun(ctx, run, pull)
	case domain.RunReviewer, domain.RunCoordinator, domain.RunAuditor, domain.RunProposer:
		return a.executeRuntimeRun(ctx, run, pull, a.repoRoots())
	case domain.RunVerifier:
		receipt = a.verifyDelivery(ctx, run, pull.Brief, pull.PathClaims, pull.SharedTargets)
	case domain.RunMerge:
		receipt = a.executeMergeRun(WithLeaseNonce(ctx, pull.LeaseNonce), run, pull.Brief, mark)
	default:
		return environmentFailure("unsupported run role %q", run.Role)
	}
	setZeroCost(&receipt)
	return receipt
}

// Keep the session and transcript. Any commit stays in the worktree for resume.
func interruptedRunReceipt(run domain.Run, receipt kernel.RunReceipt) kernel.RunReceipt {
	return kernel.RunReceipt{
		Outcome: domain.RunCancelled, ErrorMessage: ErrInterrupted.Error(), ProcessUsage: receipt.ProcessUsage,
		NamedResourceUsage: receipt.NamedResourceUsage,
		SessionID:          cmp.Or(receipt.SessionID, run.SessionID), WorktreePath: cmp.Or(receipt.WorktreePath, run.WorktreePath), ContextTokens: receipt.ContextTokens,
		UsageScope: receipt.UsageScope, Tokens: receipt.Tokens, TokenParts: receipt.TokenParts,
		TokensBeforeFirstWrite: receipt.TokensBeforeFirstWrite, StepUsage: receipt.StepUsage, Cost: receipt.Cost, CostBasis: receipt.CostBasis,
		Artifacts: slices.DeleteFunc(receipt.Artifacts, func(a domain.Artifact) bool { return a.Type != domain.ArtifactLog }),
	}
}

// runtimeInstructionSurfaceDigest reports the qualified adapter's own handshake digest for
// name's user-level instruction surface, carried onto the run's receipt next to
// policy_pack_ver (SPEC §12.2; dossier id-CL3YPEOZX3ADR7KV5NA67HHPIN). An unqualified or
// unknown runtime reports no digest rather than guessing.
func (a *agent) runtimeInstructionSurfaceDigest(name string) string {
	a.mu.Lock()
	rt := a.runtimes[name]
	a.mu.Unlock()
	if rt == nil {
		return ""
	}
	return rt.Handshake().InstructionSurfaceDigest
}

func setZeroCost(receipt *kernel.RunReceipt) {
	if receipt.Cost == nil {
		zero := 0.0
		basis := domain.BasisMeasured
		receipt.Cost = &zero
		receipt.CostBasis = &basis
	}
	if receipt.Tokens == nil {
		receipt.Tokens = new(int64)
	}
}

// recordReceipt resubmits until the watcher accepts the receipt. A dropped
// connection (watcher restart) must not abandon a finished lease: the same
// receipt is idempotent, and the lease stays heartbeated while we retry.
// A receipt L0 refuses as invalid would be refused again, so a failed receipt with
// the reason ends the run instead of its lease.
func (a *agent) recordReceipt(ctx context.Context, receipt kernel.RunReceipt) error {
	submit := func(receipt kernel.RunReceipt) error {
		err := retryTransient(ctx, func() error {
			_, err := a.client.RecordReceipt(ctx, receipt)
			return err
		})
		if errors.Is(err, kernel.ErrInvalid) {
			fmt.Fprintf(a.stderr(), "receipt of run %s refused: %v\n", receipt.RunID, err)
		}
		return err
	}
	err := submit(receipt)
	if !errors.Is(err, kernel.ErrInvalid) {
		return err
	}
	failed := kernel.RunReceipt{
		RunID: receipt.RunID, LeaseEpoch: receipt.LeaseEpoch, SessionID: receipt.SessionID, WorktreePath: receipt.WorktreePath, ContextTokens: receipt.ContextTokens,
		UsageScope: receipt.UsageScope, TokenParts: receipt.TokenParts, Tokens: receipt.Tokens,
		TokensBeforeFirstWrite: receipt.TokensBeforeFirstWrite, StepUsage: receipt.StepUsage, Cost: receipt.Cost, CostBasis: receipt.CostBasis,
		InstructionSurfaceDigest: receipt.InstructionSurfaceDigest, ProcessUsage: receipt.ProcessUsage,
		NamedResourceUsage: receipt.NamedResourceUsage,
	}
	failReceipt(&failed, plugin.ErrorFailure, "L0 refused the receipt: %v", err)
	return submit(failed)
}

func retryTransient(ctx context.Context, call func() error) error {
	for delay := 20 * time.Millisecond; ; delay = min(delay*2, time.Second) {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := call()
		if !transientNetworkError(err) {
			return err
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// transientNetworkError identifies transport failures and HTTP responses worth
// retrying on idempotent calls.
func transientNetworkError(err error) bool {
	if err == nil || errors.Is(err, kernel.ErrInvalid) || errors.Is(err, kernel.ErrForbidden) || errors.Is(err, kernel.ErrStaleEpoch) {
		return false
	}
	var status interface{ HTTPStatus() int }
	if errors.As(err, &status) {
		code := status.HTTPStatus()
		return code == http.StatusTooManyRequests || code >= 500 && code < 600
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	var netErr net.Error
	if errors.As(err, &netErr) && (netErr.Timeout() || netErr.Temporary()) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "watcher is unavailable") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "broken pipe")
}

func environmentFailure(format string, args ...any) kernel.RunReceipt {
	return kernel.RunReceipt{Outcome: domain.RunFailed, ErrorClass: string(plugin.ErrorEnvironment), ErrorMessage: fmt.Sprintf(format, args...)}
}

// refusedRuntime ends a lease the node was granted for a runtime it does not
// actually serve. This is distinct from an environment failure: it carries no
// error class, so the kernel neither appends an attempt nor opens a circuit for
// it, and the run simply returns to the queue for re-routing (SPEC §4.3, §8.3).
// A node's live qualified set can lag the kernel's routing view (a reconfigured
// node, a race with the next heartbeat); this is the last-resort backstop.
func refusedRuntime(runtime string, nodeID domain.ID) kernel.RunReceipt {
	return kernel.RunReceipt{
		Outcome:      domain.RunCancelled,
		ErrorMessage: fmt.Sprintf("runtime %q is not qualified on node %s; returning to queue", runtime, nodeID),
	}
}

func failReceipt(receipt *kernel.RunReceipt, class plugin.ErrorClass, format string, args ...any) {
	receipt.Outcome = domain.RunFailed
	receipt.ErrorClass = string(class)
	receipt.ErrorMessage = fmt.Sprintf(format, args...)
}

// boundApproachText redacts secrets from the runtime's "Approach:" extraction, the same
// treatment every other receipt text field is given (K5), and caps it at
// domain.MaxApproachBytes so a runaway worker message cannot inflate the receipt or the
// ledger (K7: the text is still carried, just truncated, never dropped to "").
func boundApproachText(s string) string {
	redacted, _ := domain.RedactText(s)
	if len(redacted) <= domain.MaxApproachBytes {
		return redacted
	}
	truncated := redacted[:domain.MaxApproachBytes]
	for len(truncated) > 0 && !utf8.ValidString(truncated) {
		truncated = truncated[:len(truncated)-1]
	}
	return truncated
}
