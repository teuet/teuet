package merge

import (
	"context"
	"errors"
	"fmt"

	"github.com/teuet/teuet/internal/domain"
)

type trace struct {
	lines []string
}

func (tr *trace) add(format string, args ...any) {
	tr.lines = append(tr.lines, fmt.Sprintf(format, args...))
}

type outcomeRec struct {
	OpID       domain.Hash
	RunID      domain.ID
	LeaseEpoch int64
	State      domain.SideEffectState
	ResultRef  string
	Reason     string
}

type fenceFake struct {
	tr        *trace
	checks    []FenceCheckRequest
	outcomes  []outcomeRec
	checkErr  error
	recordErr error
	cancelOn  int
	cancel    func()
	decide    func(call int, req FenceCheckRequest) FenceCheckResult
	calls     int
}

func (f *fenceFake) Check(ctx context.Context, req FenceCheckRequest) (FenceCheckResult, error) {
	if err := ctx.Err(); err != nil {
		return FenceCheckResult{}, err
	}
	f.calls++
	f.checks = append(f.checks, req)
	if f.checkErr != nil {
		f.tr.add("check-err %s", req.DossierID)
		return FenceCheckResult{}, f.checkErr
	}
	if f.cancelOn > 0 && f.calls == f.cancelOn {
		if f.cancel != nil {
			f.cancel()
		}
		f.tr.add("check-cancel %s", req.DossierID)
		return FenceCheckResult{}, context.Canceled
	}
	res := FenceCheckResult{Allowed: true, State: domain.SideEffectRequested}
	if f.decide != nil {
		res = f.decide(f.calls, req)
	}
	f.tr.add("check %s %t %s", req.DossierID, res.Allowed, res.State)
	return res, nil
}

func (f *fenceFake) RecordOutcome(_ context.Context, opID domain.Hash, runID domain.ID, leaseEpoch int64, state domain.SideEffectState, resultRef, reason string) error {
	f.tr.add("record %s %s", state, dossierOf(f.checks, opID))
	f.outcomes = append(f.outcomes, outcomeRec{
		OpID: opID, RunID: runID, LeaseEpoch: leaseEpoch, State: state, ResultRef: resultRef, Reason: reason,
	})
	if f.recordErr != nil {
		return f.recordErr
	}
	return nil
}

func dossierOf(checks []FenceCheckRequest, opID domain.Hash) string {
	for i := len(checks) - 1; i >= 0; i-- {
		if checks[i].OpID == opID {
			return string(checks[i].DossierID)
		}
	}
	return "unknown"
}

type gitFake struct {
	tr               *trace
	tip              string
	ops              map[domain.Hash]string
	unknown          map[domain.Hash]bool
	failApply        map[domain.ID]bool
	failTogether     bool
	unknownPushes    int
	stampUnknown     bool
	unknownAfterPush bool
	rejectPush       bool
	genericPushErr   bool
	emptyOID         bool
	fetchErr         error
	queryErr         error
	badTemp          bool
	// staleBasePushes is the number of upcoming pushes that fail as ErrStaleBase, as if
	// the target advanced between the fetch that built temp and this push's CAS check.
	// Each one also moves the tip, so a rebuilt temp sees a genuinely different base.
	staleBasePushes int
	// failApplyFrom, keyed by dossier id, fails ApplyCandidate from that call number
	// (1-indexed) onward for that candidate, so a test can let the first build succeed
	// and only the rebuild after a stale-base push hit a real conflict.
	failApplyFrom map[domain.ID]int
	applyCalls    map[domain.ID]int
	// failVerifyFrom, keyed by dossier id, fails VerifyTempRef from that call number
	// (1-indexed) onward for a temp ref built for that candidate, so a test can let the
	// first build verify clean and only the rebuild after a stale-base push fail to verify.
	failVerifyFrom map[domain.ID]int
	verifyCalls    map[domain.ID]int
	pushes         []domain.Hash
	live           map[string]bool
	applied        map[string][]domain.ID
	seq            int
	// messages, keyed by dossier id, forces the commit message ApplyCandidate's oid
	// carries; a dossier not listed gets an ordinary publishable message.
	messages   map[domain.ID]string
	oidMessage map[string]string
	messageErr error
}

func newGitFake(tr *trace) *gitFake {
	return &gitFake{
		tr:             tr,
		tip:            oidN(1),
		ops:            map[domain.Hash]string{},
		unknown:        map[domain.Hash]bool{},
		failApply:      map[domain.ID]bool{},
		failApplyFrom:  map[domain.ID]int{},
		applyCalls:     map[domain.ID]int{},
		failVerifyFrom: map[domain.ID]int{},
		verifyCalls:    map[domain.ID]int{},
		live:           map[string]bool{},
		applied:        map[string][]domain.ID{},
		messages:       map[domain.ID]string{},
		oidMessage:     map[string]string{},
	}
}

func (g *gitFake) FetchRef(_ context.Context, _, ref string) (string, error) {
	g.tr.add("fetch %s", ref)
	if IsFleetBranch(ref) {
		return "", errors.New("refusing to fetch a fleet ref")
	}
	if g.fetchErr != nil {
		return "", g.fetchErr
	}
	if g.tip == "" {
		return "", nil
	}
	return g.tip, nil
}

func (g *gitFake) CreateTempRef(_ context.Context, _, baseOID string) (string, error) {
	g.seq++
	ref := fmt.Sprintf("refs/teuet/tmp/%d", g.seq)
	if g.badTemp {
		ref = "refs/heads/fleet/tmp"
	}
	g.tr.add("create %s", ref)
	g.live[ref] = true
	if baseOID == "" {
		return "", errors.New("empty base")
	}
	return ref, nil
}

func (g *gitFake) ApplyCandidate(_ context.Context, _, tempRef string, candidate Candidate) (string, error) {
	g.tr.add("apply %s", candidate.DossierID)
	g.applyCalls[candidate.DossierID]++
	if g.failApply[candidate.DossierID] {
		return "", ErrApplyFailed
	}
	if from, ok := g.failApplyFrom[candidate.DossierID]; ok && g.applyCalls[candidate.DossierID] >= from {
		return "", ErrApplyFailed
	}
	g.applied[tempRef] = append(g.applied[tempRef], candidate.DossierID)
	oid := oidN(20 + g.seq)
	msg, ok := g.messages[candidate.DossierID]
	if !ok {
		msg = "deliver " + string(candidate.DossierID)
	}
	g.oidMessage[oid] = msg
	return oid, nil
}

func (g *gitFake) CommitMessage(_ context.Context, _, oid string) (string, error) {
	g.tr.add("message %s", oid)
	if g.messageErr != nil {
		return "", g.messageErr
	}
	return g.oidMessage[oid], nil
}

func (g *gitFake) VerifyTempRef(_ context.Context, _, tempRef, _ string, _ Candidate) error {
	g.tr.add("verify %s", tempRef)
	if g.failTogether && len(g.applied[tempRef]) > 1 {
		return ErrVerifyFailed
	}
	if applied := g.applied[tempRef]; len(applied) > 0 {
		id := applied[0]
		g.verifyCalls[id]++
		if from, ok := g.failVerifyFrom[id]; ok && g.verifyCalls[id] >= from {
			return ErrVerifyFailed
		}
	}
	return nil
}

func (g *gitFake) PushFastForward(_ context.Context, _, _, targetRef string, opID domain.Hash) (string, error) {
	g.tr.add("push %s", targetRef)
	g.pushes = append(g.pushes, opID)
	if IsFleetBranch(targetRef) {
		return "", errors.New("refusing to push a fleet ref")
	}
	if g.staleBasePushes > 0 {
		g.staleBasePushes--
		// The target moved concurrently: a different tip than the one temp was built from.
		g.tip = oidN(60 + len(g.pushes))
		return "", ErrStaleBase
	}
	if g.unknownPushes > 0 {
		g.unknownPushes--
		if g.stampUnknown {
			g.tip = oidN(100 + len(g.pushes))
			g.ops[opID] = g.tip
		}
		if g.unknownAfterPush {
			g.unknown[opID] = true
		}
		return "", ErrOutcomeUnknown
	}
	if g.rejectPush {
		return "", ErrPushRejected
	}
	if g.genericPushErr {
		return "", errors.New("git transport down")
	}
	if g.emptyOID {
		return "", nil
	}
	g.tip = oidN(100 + len(g.pushes))
	g.ops[opID] = g.tip
	return g.tip, nil
}

func (g *gitFake) QueryOpID(_ context.Context, _, _ string, opID domain.Hash) (bool, bool, string, error) {
	if g.queryErr != nil {
		g.tr.add("query-err")
		return false, false, "", g.queryErr
	}
	if g.unknown[opID] {
		g.tr.add("query unknown")
		return false, false, "", nil
	}
	if oid, ok := g.ops[opID]; ok {
		g.tr.add("query committed")
		return true, true, oid, nil
	}
	g.tr.add("query absent")
	return false, true, "", nil
}

func (g *gitFake) DeleteTempRef(_ context.Context, _, tempRef string) error {
	g.tr.add("delete %s", tempRef)
	delete(g.live, tempRef)
	return nil
}

type harness struct {
	tr     *trace
	git    *gitFake
	fence  *fenceFake
	runner Runner
}

func newHarness() *harness {
	tr := &trace{}
	g := newGitFake(tr)
	f := &fenceFake{tr: tr}
	return &harness{
		tr:     tr,
		git:    g,
		fence:  f,
		runner: NewRunner(NewPlanner(), g, f),
	}
}

func (h *harness) run(ctx context.Context, batch Batch) (RunResult, error) {
	return h.runner.Execute(ctx, "/tmp/repo", "merge-run", 7, batch)
}

func oidN(n int) string {
	return fmt.Sprintf("%040x", n)
}

func cand(id string, n int) Candidate {
	return Candidate{
		DossierID: domain.ID(id),
		IntentRev: 1,
		RunID:     domain.ID("worker-" + id),
		Branch:    "refs/heads/fleet/" + id + "/run",
		CommitOID: oidN(n),
		TargetRef: "refs/heads/main",
	}
}

func ids(cs []Candidate) string {
	if len(cs) == 0 {
		return ""
	}
	out := string(cs[0].DossierID)
	for _, c := range cs[1:] {
		out += "," + string(c.DossierID)
	}
	return out
}

func batchOf(cs ...Candidate) Batch {
	return Batch{RepoID: "repo-1", TargetRef: "refs/heads/main", Candidates: cs}
}
