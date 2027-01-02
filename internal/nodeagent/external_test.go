package nodeagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
	"github.com/teuet/teuet/internal/testutil/testcmd"
	"github.com/teuet/teuet/internal/work"
)

var fakePublisherDir string

const externalProject = "example.invalid/alice/project:main"

// fakePublisherBin builds the fake once as teuet-publisher-fake, next to teuet-publisher-keep,
// which is the fake without the withdraw operation, and teuet-publisher-drop, which deletes a
// withdrawn change. TestMain removes their directory.
var fakePublisherBin = sync.OnceValues(func() (string, error) {
	dir, err := os.MkdirTemp("", "teuet-publisher-*")
	if err != nil {
		return "", err
	}
	fakePublisherDir = dir
	fake, err := testcmd.Build(dir, "teuet-publisher-fake", "../../plugins/publisher/fake")
	if err != nil || runtime.GOOS == "windows" {
		return fake, err
	}
	keep := "#!/bin/sh\n'" + fake + "' | while read -r line; do printf '%s\\n' \"$line\" | sed 's/,\"withdraw\"//'; done\n"
	drop := "#!/bin/sh\n'" + fake + "'\ngrep -ls withdrawn \"$TEUET_FAKE_PUBLISHER_DIR\"/changes/* | xargs rm -f\n"
	return fake, errors.Join(os.WriteFile(filepath.Join(dir, "teuet-publisher-keep"), []byte(keep), 0o755),
		os.WriteFile(filepath.Join(dir, "teuet-publisher-drop"), []byte(drop), 0o755))
})

// emptyLedger is one migrated ledger file. Every drill starts from a copy, because the
// migrations are the slowest part of a drill under the race detector.
var emptyLedger = sync.OnceValues(func() ([]byte, error) {
	dir, err := os.MkdirTemp("", "teuet-ledger-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "ledger.sqlite")
	db, err := store.OpenSQLite(context.Background(), path)
	if err != nil {
		return nil, err
	}
	if err := db.Close(); err != nil {
		return nil, err
	}
	return os.ReadFile(path)
})

type drillClock struct{ at time.Time }

func (c *drillClock) Now() time.Time { return c.at }

// externalDrill runs items of a bound repository through a real kernel, SQLite, Git and the
// fake publisher.
type externalDrill struct {
	t     *testing.T
	ctx   context.Context
	root  string
	fake  string
	db    store.Database
	l0    kernel.Service
	clock *drillClock
	owner domain.Principal
	node  *agent
	repo  domain.Repository
	kr    domain.KeyResult
	kept  []kernel.PullLeaseResult // leased while a test asked for another role
}

// newExternalDrill registers a repository and optionally binds a fake publisher.
func newExternalDrill(t *testing.T, publisher string, casRoot ...string) *externalDrill {
	t.Helper()
	x := newLedgerDrill(t, casRoot...)
	x.root = testRepository(t)
	repo, err := x.l0.RegisterRepositoryWithOptions(x.ctx, x.owner, work.RegisterRequest{Root: x.root, All: true})
	x.ok(err)
	x.repo = repo
	if publisher != "" {
		x.useFakePublisher()
		x.bind(publisher + "=" + externalProject)
	}
	x.node = x.join("node-1")
	return x
}

// newLedgerDrill is a drill without a repository and without a node.
func newLedgerDrill(t *testing.T, casRoot ...string) *externalDrill {
	t.Helper()
	var objects cas.Store
	if len(casRoot) > 0 {
		var err error
		objects, err = cas.NewLocal(cas.LocalConfig{Root: casRoot[0]})
		if err != nil {
			t.Fatal(err)
		}
	}
	return newLedgerDrillWithCAS(t, objects)
}

func (x *externalDrill) useFakePublisher() {
	x.t.Helper()
	fake, err := fakePublisherBin()
	x.ok(err)
	x.t.Setenv("PATH", filepath.Dir(fake)+string(os.PathListSeparator)+os.Getenv("PATH"))
	x.t.Setenv("TEUET_FAKE_PUBLISHER_DIR", x.t.TempDir())
	x.fake = fake
}

func newLedgerDrillWithCAS(t *testing.T, objects cas.Store) *externalDrill {
	t.Helper()
	x := &externalDrill{
		t: t, ctx: t.Context(),
		clock: &drillClock{baseTime}, owner: domain.Principal{ID: "alice", Kind: domain.PrincipalHuman},
	}
	x.db = openTestLedger(t)
	ids := &testIDs{}
	x.l0 = kernel.New(x.db, x.clock, ids, kernel.Config{
		Audit: testutil.QuietAudit{Engine: audit.New(ids)},
		CAS:   objects,
	}, steer.New(ids), work.New(ids))
	obj, err := x.l0.CreateObjective(x.ctx, x.owner, "Publish outside", 1)
	x.ok(err)
	x.kr, err = x.l0.CreateKeyResult(x.ctx, x.owner, obj.ID, "Land reviewed deliveries")
	x.ok(err)
	return x
}

// openTestLedger gives each test its own copy of an empty, migrated ledger.
func openTestLedger(t *testing.T) store.Database {
	t.Helper()
	ledger, err := emptyLedger()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ledger.sqlite")
	if err := os.WriteFile(path, ledger, 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func (x *externalDrill) ok(err error) {
	x.t.Helper()
	if err != nil {
		x.t.Fatal(err)
	}
}

func (x *externalDrill) equal(what string, got, want any) {
	x.t.Helper()
	if got != want {
		x.t.Fatalf("%s = %v, want %v", what, got, want)
	}
}

// mainTarget publishes main to one external target, or merges it locally when to is empty.
func mainTarget(to string) []domain.PublicationTarget {
	return []domain.PublicationTarget{{Branch: "refs/heads/main", PublishTo: to}}
}

func (x *externalDrill) bind(to string) {
	x.t.Helper()
	x.ok(x.db.Update(x.ctx, func(tx store.Tx) error {
		repo, err := tx.Repository(x.ctx, x.repo.ID)
		if err != nil {
			return err
		}
		repo.Targets, repo.Rev = mainTarget(to), repo.Rev+1
		return tx.UpdateRepository(x.ctx, repo.Rev-1, repo, domain.AuditRow{
			EventID: domain.ID("bind " + to), Kind: domain.EventRepoBound, EntityKind: domain.EntityRepository, EntityID: repo.ID, Actor: x.owner, At: x.clock.at,
		})
	}))
}

// join registers a node with the repository and returns its agent, as a process that just started.
func (x *externalDrill) join(id domain.ID) *agent {
	x.t.Helper()
	pool := "pool-" + id
	_, err := x.l0.RegisterNode(x.ctx, x.owner, kernel.RegisterNodeRequest{
		ID: id, Owner: x.owner.ID, TokenHash: domain.SHA256Hex([]byte(id)), AcceptFrom: []domain.ID{x.owner.ID},
		Repos: []domain.ID{x.repo.ID}, Runtimes: []string{"fake"}, QuotaSharing: domain.QuotaOwnOnly,
	})
	x.ok(err)
	_, err = x.l0.ReportProbe(x.ctx, domain.Principal{ID: id, Kind: domain.PrincipalNode}, kernel.ReportProbeRequest{
		PoolID: pool, NodeID: id, Runtime: "fake", AllowedRepos: []domain.ID{x.repo.ID}, OK: true, RemainingUnits: ptr(99), CapacityUnits: ptr(99),
		ModelCapabilities: []domain.ModelCapability{{Name: "low", Tier: domain.TierLow}, {Name: "mid", Tier: domain.TierMid}, {Name: "high", Tier: domain.TierHigh}},
	})
	x.ok(err)
	return x.restart(id, x.t.TempDir())
}

func (x *externalDrill) restart(id domain.ID, casRoot string) *agent {
	client := &kernelForwardingClient{fakeKernelClient: &fakeKernelClient{}, l0: x.l0, actor: domain.Principal{ID: id, Kind: domain.PrincipalNode}}
	a := New(Config{NodeID: id, CASRoot: casRoot, RepoRoots: map[domain.ID]string{x.repo.ID: x.root},
		Runtimes: []RuntimeSpec{{Name: "fake", PoolID: "pool-" + id}}}, client, nil, nil,
		merge.NewRunner(NewLocalGit(client), NewFence(client)), nil, x.clock).(*agent)
	x.t.Cleanup(func() {
		a.reloads.Wait()

	})
	a.runtimes["fake"] = &fakeRuntime{}
	delete(a.failed, "fake") // its first check passed
	a.capacity()             // sample the machine as the lease poller would
	return a
}

func (x *externalDrill) advanceWithSweeps(d time.Duration) {
	x.t.Helper()
	testutil.AdvanceWithSweeps(x.t, &x.clock.at, x.l0.Sweep, x.clock.at.Add(d))
}

// pass advances the clock, then node a heartbeats, L0 sweeps and a asks its publisher.
func (x *externalDrill) pass(a *agent, d time.Duration) {
	x.t.Helper()
	x.clock.at = x.clock.at.Add(d)
	x.ok(a.sendHeartbeat(x.ctx))
	x.ok(x.l0.Sweep(x.ctx))
	x.ok(a.sendHeartbeat(x.ctx))
	x.ok(a.askExternal(x.ctx))
}

// Keep L0 running while the node is absent so the lease can expire.
func (x *externalDrill) expireLease() {
	x.t.Helper()
	for range 2 {
		x.clock.at = x.clock.at.Add(dispatch.LeaseTTL / 2)
		x.ok(x.l0.Sweep(x.ctx))
	}
}

func (x *externalDrill) waitForOutcomeAsk(d domain.Dossier) {
	x.t.Helper()
	x.clock.at = x.clock.at.Add(3 * time.Minute)
	x.ok(x.node.sendHeartbeat(x.ctx))
	x.ok(x.l0.Sweep(x.ctx))
	x.expect(d, domain.DossierDelivered, domain.WaitHuman, domain.SideEffectOutcomeUnknown)
}

// create opens an item on the repository; checks are its acceptance.
func (x *externalDrill) create(goal string, checks ...domain.Check) domain.Dossier {
	x.t.Helper()
	d, err := x.l0.CreateDossier(x.ctx, x.owner, domain.DossierDraft{
		KRID: x.kr.ID, Owner: x.owner.ID,
		Intent:      domain.IntentDraft{Goal: goal, Acceptance: checks},
		RepoTargets: []domain.RepoTarget{{RepoID: x.repo.ID, PathsHint: []string{"docs/guide.md"}}}, // needs no probe
	})
	x.ok(err)
	x.ok(x.l0.Sweep(x.ctx))
	return d
}

// pull leases a run of role. The landing, checks and review of a delivery start together, so leases
// of other roles are kept for the call that asks for them.
func (x *externalDrill) pull(role domain.RunRole) kernel.PullLeaseResult {
	x.t.Helper()
	for i, kept := range x.kept {
		if kept.Run.Role == role && x.live(*kept.Run) {
			x.kept = slices.Delete(x.kept, i, i+1)
			return kept
		}
	}
	for {
		res, err := x.node.client.PullLease(x.ctx, kernel.PullLeaseRequest{NodeID: x.node.cfg.NodeID, Target: x.target(role)})
		x.ok(err)
		if !res.Leased {
			x.t.Fatalf("want %s, got no lease", role)
		}
		if res.Run.Role == role {
			return res
		}
		x.kept = append(x.kept, res)
	}
}

// target names the oldest delivery that waits for a check or a review.
func (x *externalDrill) target(role domain.RunRole) (out *dispatch.AcceptanceTarget) {
	x.t.Helper()
	x.ok(x.db.View(x.ctx, func(tx store.Reader) error {
		runs, err := tx.ActiveRuns(x.ctx)
		for _, run := range runs {
			if run.Role != role || run.LeaseEpoch != 0 || run.DossierID == nil || role != domain.RunReviewer && role != domain.RunVerifier {
				continue
			}
			d, err := tx.Dossier(x.ctx, *run.DossierID)
			if err == nil && d.Delivery != nil {
				out = &dispatch.AcceptanceTarget{Role: role, DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: d.Delivery.ArtifactSHA256}
				return nil
			}
		}
		return err
	}))
	return out
}

func (x *externalDrill) live(run domain.Run) (live bool) {
	x.t.Helper()
	x.ok(x.db.View(x.ctx, func(tx store.Reader) error {
		now, err := tx.Run(x.ctx, run.ID)
		live = now.EndedAt == nil && now.LeaseEpoch == run.LeaseEpoch
		return err
	}))
	return live
}

func (x *externalDrill) finish(run *domain.Run, receipt kernel.RunReceipt) {
	x.t.Helper()
	receipt.RunID, receipt.LeaseEpoch = run.ID, run.LeaseEpoch
	_, err := x.node.client.RecordReceipt(x.ctx, receipt)
	x.ok(err)
}

// deliver hands in commit for the next queued worker run. A reviewer and alice approve it.
func (x *externalDrill) deliver(commit string) domain.Artifact {
	x.t.Helper()
	return x.deliverFrom(x.pull(domain.RunWorker).Run, commit, "")
}

func (x *externalDrill) deliverFrom(worker *domain.Run, commit, session string) domain.Artifact {
	x.t.Helper()
	artifact, err := plugin.PutCommit(x.node.cfg.CASRoot, commit)
	x.ok(err)
	receipt := kernel.RunReceipt{
		Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{artifact}, DeliverySHA256: &artifact.SHA256,
		SessionID: session,
	}
	if session != "" {
		receipt.ContextTokens = ptr(int64(100))
	}
	x.finish(worker, receipt)
	d := x.dossier(domain.Dossier{ID: *worker.DossierID})
	if d.Intent.HasRequiredCommandCheck() {
		x.passProbe(d)
	}
	x.finish(x.pull(domain.RunReviewer).Run, kernel.RunReceipt{
		Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{fixtureKernelArtifact(domain.ArtifactReview, "reviewed "+commit)},
		Review: &kernel.ReviewDisposition{ArtifactSHA256: artifact.SHA256, Decision: domain.DecisionApprove},
	})
	_, err = x.l0.RecordVerdict(x.ctx, x.owner, kernel.VerdictRequest{
		DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: artifact.SHA256, Decision: domain.DecisionApprove,
		Provenance: domain.VerdictHuman, IdempotencyKey: string(artifact.SHA256) + string(d.ID),
	})
	x.ok(err)
	return artifact
}

// passProbe completes the fixture's command check and returns the verifier brief.
func (x *externalDrill) passProbe(d domain.Dossier) string {
	x.t.Helper()
	x.idle(domain.RunMerge)
	lease := x.pull(domain.RunVerifier)
	log := fixtureKernelArtifact(domain.ArtifactLog, string(lease.Run.ID))
	x.finish(lease.Run, kernel.RunReceipt{Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{log}, Probes: []kernel.ProbeEvidence{{
		DeliverySHA256: d.Delivery.ArtifactSHA256, CheckID: d.Intent.Acceptance[0].ID, EvidenceSHA256: log.SHA256, Result: domain.VerificationPass,
	}}})
	return lease.Brief
}

// merge runs the next queued merge run and returns it with its receipt.
func (x *externalDrill) merge() (domain.Run, kernel.RunReceipt) {
	x.t.Helper()
	lease := x.pull(domain.RunMerge)
	receipt := x.node.executeRun(x.ctx, *lease.Run, lease)
	x.finish(lease.Run, receipt)
	return *lease.Run, receipt
}

// commit builds one commit per file on top of start and returns the last one.
func (x *externalDrill) commit(start string, files ...string) string {
	x.t.Helper()
	return commitFiles(x.t, x.root, start, files...)
}

func commitFiles(t *testing.T, root, start string, files ...string) string {
	t.Helper()
	testGit(t, root, "checkout", "--detach", start)
	for _, file := range files {
		name, content, _ := strings.Cut(file, "=")
		writeFile(t, root, name, content)
		testGit(t, root, "add", name)
		testGit(t, root, "commit", "-m", "change "+name)
	}
	oid := testGit(t, root, "rev-parse", "HEAD")
	testGit(t, root, "checkout", "main")
	return oid
}

func (x *externalDrill) main() string { return testGit(x.t, x.root, "rev-parse", "main") }

func (x *externalDrill) dossier(d domain.Dossier) domain.Dossier {
	x.t.Helper()
	d, err := x.l0.Dossier(x.ctx, d.ID)
	x.ok(err)
	return d
}

// effects returns the publications of d, the newest operation last.
func (x *externalDrill) effects(d domain.Dossier) []domain.SideEffect {
	x.t.Helper()
	var out []domain.SideEffect
	x.ok(x.db.View(x.ctx, func(r store.Reader) (err error) {
		out, err = r.SideEffects(x.ctx, store.SideEffectFilter{DossierID: &d.ID})
		return err
	}))
	slices.SortStableFunc(out, func(a, b domain.SideEffect) int { return a.RequestedAt.Compare(b.RequestedAt) })
	return out
}

func (x *externalDrill) effect(d domain.Dossier) domain.SideEffect {
	x.t.Helper()
	all := x.effects(d)
	if len(all) == 0 {
		x.t.Fatal("no publication is recorded")
	}
	return all[len(all)-1]
}

// expect compares the state and wait of d and the state of its last publication.
func (x *externalDrill) expect(d domain.Dossier, state domain.DossierState, wait domain.WaitingOn, effect domain.SideEffectState) {
	x.t.Helper()
	d, se := x.dossier(d), x.effect(d)
	if d.State != state || d.WaitingOn != wait || se.State != effect {
		x.t.Fatalf("item %s waiting on %s, publication %s (%s); want %s, %s, %s", d.State, d.WaitingOn, se.State, se.Reason, state, wait, effect)
	}
}

// asks returns the open questions of d whose key starts with prefix.
func (x *externalDrill) asks(d domain.Dossier, prefix string) []domain.Ask {
	x.t.Helper()
	var out []domain.Ask
	x.ok(x.db.View(x.ctx, func(r store.Reader) error {
		asks, err := r.Asks(x.ctx, &d.ID)
		for _, ask := range asks {
			if ask.State == domain.AskOpen && strings.HasPrefix(ask.RootCauseKey, prefix) {
				out = append(out, ask)
			}
		}
		return err
	}))
	return out
}

// told lists the open notices about the item whose root cause key starts with prefix.
func (x *externalDrill) told(d domain.Dossier, prefix string) []domain.Alert {
	x.t.Helper()
	var out []domain.Alert
	x.ok(x.db.View(x.ctx, func(r store.Reader) error {
		open := domain.AlertOpen
		alerts, err := r.Alerts(x.ctx, &open)
		for _, a := range alerts {
			if a.Kind == domain.AlertNotice && slices.Contains(a.DossierIDs, d.ID) && strings.HasPrefix(a.RootCauseKey, prefix) {
				out = append(out, a)
			}
		}
		return err
	}))
	return out
}

// audit counts every recorded event.
func (x *externalDrill) audit() int {
	x.t.Helper()
	rows, err := x.l0.Audit(x.ctx, store.AuditFilter{})
	x.ok(err)
	return len(rows)
}

// outside plays the people of the external system on the change of se.
func (x *externalDrill) outside(se domain.SideEffect, verb ...string) {
	x.t.Helper()
	if verb[0] != "arm" {
		target, _, _ := strings.Cut(se.Target, "@")
		verb = append(verb, target, string(se.OpID))
	}
	if out, err := exec.CommandContext(x.ctx, x.fake, verb...).CombinedOutput(); err != nil {
		x.t.Fatalf("fake %v: %v\n%s", verb, err, out)
	}
}

// land records that commit landed for the change of se, whatever its content.
func (x *externalDrill) land(se domain.SideEffect, commit string) {
	x.t.Helper()
	x.outside(se, "merge", "unchanged")
	x.observe(se, commit)
}

// observe makes commit the content the change of se holds.
func (x *externalDrill) observe(se domain.SideEffect, commit string) {
	x.t.Helper()
	x.outside(se, "push", commit)
}

func (x *externalDrill) change(se domain.SideEffect) (status string) {
	x.t.Helper()
	raw, err := os.ReadFile(filepath.Join(os.Getenv("TEUET_FAKE_PUBLISHER_DIR"), "changes", se.ResultRef+".json"))
	x.ok(err)
	var change struct{ Status string }
	x.ok(json.Unmarshal(raw, &change))
	return change.Status
}

func (x *externalDrill) steer(d domain.Dossier, scope domain.SteerScope, payload domain.SteerPayload) {
	x.t.Helper()
	d = x.dossier(d)
	res, err := x.l0.ApplySteer(x.ctx, x.owner, steer.Request{
		DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: scope, Payload: payload,
	})
	x.ok(err)
	x.equal("steer", res.Outcome, steer.Applied)
	x.ok(x.l0.Sweep(x.ctx))
}

// submitted returns an item whose delivery waits for people outside.
func (x *externalDrill) submitted(commit string) domain.Dossier {
	x.t.Helper()
	d := x.create("Deliver " + commit)
	x.deliver(commit)
	_, receipt := x.merge()
	x.equal("merge run", receipt.Outcome, domain.RunSucceeded)
	x.expect(d, domain.DossierDelivered, domain.WaitExternal, domain.SideEffectSubmitted)
	return d
}

const askDue = (externalAskSeconds + 1) * time.Second

func TestExternalMainPath(t *testing.T) {
	x := newExternalDrill(t, "fake")
	base := x.main()
	d := x.submitted(x.commit(base, "a.txt=1", "b.txt=2"))
	x.equal("local branch while waiting", x.main(), base)

	now, err := x.l0.Now(x.ctx, "")
	x.ok(err)
	i := slices.IndexFunc(*now.Waiting.Value, func(w domain.DossierWait) bool { return w.DossierID == d.ID })
	if wait := (*now.Waiting.Value)[i]; wait.WaitingOn != domain.WaitExternal || wait.Detail == nil || wait.Detail.Token != x.effect(d).ResultRef {
		t.Fatalf("shown wait = %+v, want the external reference", wait)
	}

	// Three days raise no alert, and neither a repeated nor a restarted query writes anything.
	x.pass(x.node, 73*time.Hour)
	x.ok(x.l0.Sweep(x.ctx))
	alerts, err := x.l0.Now(x.ctx, "")
	x.ok(err)
	if raw, _ := json.Marshal(alerts); strings.Contains(string(raw), string(domain.AlertDeliveredUnconfirmed)) || strings.Contains(string(raw), string(domain.AlertIdleWait)) {
		t.Fatal("waiting for people outside raised an alert")
	}
	x.node = x.restart("node-1", x.node.cfg.CASRoot)
	x.ok(x.node.sendHeartbeat(x.ctx))
	before := x.audit()
	x.ok(x.node.askExternal(x.ctx))
	x.equal("events after an unchanged answer", x.audit(), before)

	x.outside(x.effect(d), "merge", "squash")
	x.pass(x.node, askDue)
	x.expect(d, domain.DossierConfirmed, domain.WaitNone, domain.SideEffectCommitted)
	x.equal("local branch", x.main(), x.effect(d).ResultRef)
	x.equal("landed content", testGit(t, x.root, "show", "main:b.txt"), "2")
}

// TestExternalReleaseBranch lands an item on its own branch while main waits for another one.
func TestExternalReleaseBranch(t *testing.T) {
	x := newExternalDrill(t, "fake")
	base := x.main()
	testGit(t, x.root, "branch", "release/1", base)
	const release = "example.invalid/alice/project:release/1"
	targets := append(mainTarget("fake="+externalProject), domain.PublicationTarget{Branch: "refs/heads/release/1", PublishTo: "fake=" + release})
	waiting := x.submitted(x.commit(base, "a.txt=1"))
	repo, err := x.l0.RegisterRepositoryWithOptions(x.ctx, x.owner, work.RegisterRequest{Root: x.root, Targets: targets})
	x.ok(err)

	d := x.create("Deliver to the release")
	_, err = x.l0.BindRef(x.ctx, x.owner, work.BindRequest{RepoID: repo.ID, RepoRev: repo.Rev, Ref: "refs/heads/release/1", BaseOID: base, DossierID: d.ID, BaseRev: x.dossier(d).Rev})
	x.ok(err)
	x.deliver(x.commit(base, "r.txt=1"))
	_, receipt := x.merge()
	x.equal("merge run", receipt.Outcome, domain.RunSucceeded)
	x.equal("target", x.effect(d).Target, release)
	x.outside(x.effect(d), "merge", "squash")
	x.pass(x.node, askDue)
	x.expect(d, domain.DossierConfirmed, domain.WaitNone, domain.SideEffectCommitted)
	x.expect(waiting, domain.DossierDelivered, domain.WaitExternal, domain.SideEffectSubmitted)
	x.equal("release branch", testGit(t, x.root, "rev-parse", "release/1"), x.effect(d).ResultRef)
	x.equal("main", x.main(), base)
}

// rework lets alice reject the delivery of d, so a worker is asked for another one.
func (x *externalDrill) rework(d domain.Dossier) {
	x.t.Helper()
	d = x.dossier(d)
	_, err := x.l0.RecordVerdict(x.ctx, x.owner, kernel.VerdictRequest{
		DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: d.Delivery.ArtifactSHA256, Decision: domain.DecisionReject,
		Reason: "Cover the second case", Provenance: domain.VerdictHuman, IdempotencyKey: "reject " + string(d.Delivery.ArtifactSHA256),
	})
	x.ok(err)
	x.ok(x.l0.Sweep(x.ctx))
}

// idle fails the test when a run of role is queued.
func (x *externalDrill) idle(role domain.RunRole) {
	x.t.Helper()
	x.ok(x.l0.Sweep(x.ctx))
	x.ok(x.db.View(x.ctx, func(r store.Reader) error {
		runs, err := r.ActiveRuns(x.ctx)
		for _, run := range runs {
			if run.Role == role && run.LeaseEpoch == 0 {
				x.t.Errorf("a %s run was queued", role)
			}
		}
		return err
	}))
}

func TestExternalReworkWhileWaiting(t *testing.T) {
	x := newExternalDrill(t, "fake")
	base := x.main()
	d := x.submitted(x.commit(base, "a.txt=1"))
	first := x.effect(d)

	x.rework(d)
	second := x.commit(base, "a.txt=2")
	x.deliver(second)
	run, _ := x.merge()
	x.expect(d, domain.DossierDelivered, domain.WaitExternal, domain.SideEffectSubmitted)
	se := x.effect(d)
	x.equal("operation", se.OpID, first.OpID)
	x.equal("run on the operation", se.RunID, run.ID)

	// A late result for the first run confirms nothing.
	before := x.audit()
	_, err := x.node.client.ResolveSideEffect(x.ctx, kernel.ResolveSideEffectRequest{
		OpID: se.OpID, RunID: first.RunID, State: domain.SideEffectCommitted, ResultRef: base,
	})
	if !errors.Is(err, kernel.ErrStaleEpoch) {
		t.Fatalf("late result = %v, want a stale epoch", err)
	}
	x.equal("events after a late result", x.audit(), before)

	x.outside(se, "merge", "unchanged")
	x.pass(x.node, askDue)
	x.expect(d, domain.DossierConfirmed, domain.WaitNone, domain.SideEffectCommitted)
	x.equal("local branch", x.main(), second)
}

// reviewed lets a reviewer approve the content that came from outside. No worker is asked.
func (x *externalDrill) reviewed(commit string) {
	x.t.Helper()
	x.idle(domain.RunWorker)
	artifact, err := plugin.PutCommit(x.node.cfg.CASRoot, commit)
	x.ok(err)
	x.finish(x.pull(domain.RunReviewer).Run, kernel.RunReceipt{
		Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{fixtureKernelArtifact(domain.ArtifactReview, "reviewed "+commit)},
		Review: &kernel.ReviewDisposition{ArtifactSHA256: artifact.SHA256, Decision: domain.DecisionApprove},
	})
	x.idle(domain.RunReviewer)
}

// approve records alice's verdict on the current delivery.
func (x *externalDrill) approve(d domain.Dossier) {
	x.t.Helper()
	d = x.dossier(d)
	_, err := x.l0.RecordVerdict(x.ctx, x.owner, kernel.VerdictRequest{
		DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: d.Delivery.ArtifactSHA256, Decision: domain.DecisionApprove,
		Provenance: domain.VerdictHuman, IdempotencyKey: string(d.Delivery.ArtifactSHA256) + string(d.ID),
	})
	x.ok(err)
}

func TestExternalOtherContentLands(t *testing.T) {
	x := newExternalDrill(t, "fake")
	base := x.main()
	d := x.submitted(x.commit(base, "a.txt=1"))
	landed := x.commit(base, "a.txt=other")
	x.land(x.effect(d), landed)
	x.pass(x.node, askDue)
	x.equal("item", x.dossier(d).State, domain.DossierDelivered)
	x.equal("publication", x.effect(d).State, domain.SideEffectCommitted)
	x.equal("local branch", x.main(), landed)
	x.approve(d)
	x.equal("item without the review", x.dossier(d).State, domain.DossierDelivered)
	x.reviewed(landed)
	x.idle(domain.RunMerge)
	x.expect(d, domain.DossierConfirmed, domain.WaitNone, domain.SideEffectCommitted)
	x.equal("operations", len(x.effects(d)), 1)
}

// TestOpenChangeWithNewCommitBecomesTheDelivery: bob merges main with a conflict into the open
// change. The result is reviewed, and its squash is recognized when it lands.
func TestOpenChangeWithNewCommitBecomesTheDelivery(t *testing.T) {
	x := newExternalDrill(t, "fake")
	base := x.main()
	delivery := x.commit(base, "a.txt=1")
	d := x.submitted(delivery)
	other := x.commit(base, "a.txt=2")
	tree := testGit(t, x.root, "rev-parse", x.commit(delivery, "a.txt=1 and 2", "b.txt=bob")+"^{tree}")
	merged := testGit(t, x.root, "commit-tree", tree, "-p", delivery, "-p", other, "-m", "merge main")

	x.observe(x.effect(d), merged)
	x.pass(x.node, askDue)
	x.expect(d, domain.DossierDelivered, domain.WaitExternal, domain.SideEffectSubmitted)
	content, err := plugin.PutCommit(x.node.cfg.CASRoot, merged)
	x.ok(err)
	x.equal("delivery", x.dossier(d).Delivery.ArtifactSHA256, content.SHA256)
	x.equal("local branch", x.main(), base)
	x.ok(x.node.sendHeartbeat(x.ctx))
	x.equal("expected content", x.node.external[0].DeliverySHA256, content.SHA256)
	before := x.audit()
	x.ok(x.node.askExternal(x.ctx))
	x.equal("events after an unchanged answer", x.audit(), before)

	x.reviewed(merged)
	x.approve(d)
	x.idle(domain.RunMerge)
	x.expect(d, domain.DossierDelivered, domain.WaitExternal, domain.SideEffectSubmitted)

	squash := testGit(t, x.root, "commit-tree", tree, "-p", other, "-m", "squashed")
	x.land(x.effect(d), squash)
	x.pass(x.node, askDue)
	x.expect(d, domain.DossierConfirmed, domain.WaitNone, domain.SideEffectCommitted)
	x.equal("local branch", x.main(), squash)
}

// lateHeartbeatClient runs before while the answer of a heartbeat is on its way.
type lateHeartbeatClient struct {
	KernelClient
	before func()
}

func (c lateHeartbeatClient) Heartbeat(ctx context.Context, req kernel.HeartbeatRequest) (kernel.HeartbeatResult, error) {
	res, err := c.KernelClient.Heartbeat(ctx, req)
	c.before()
	return res, err
}

// TestExternalReportWaitsForNewerList: after a report of other content the node asks again only
// when a heartbeat that began after the report has listed the change.
func TestExternalReportWaitsForNewerList(t *testing.T) {
	for name, wentBack := range map[string]bool{"reviewed content lands": false, "change goes back": true} {
		t.Run(name, func(t *testing.T) {
			x := newExternalDrill(t, "fake")
			base := x.main()
			first, edited := x.commit(base, "a.txt=1"), x.commit(base, "a.txt=other")
			d := x.submitted(first)
			ask := func() { // the fake wants to be asked again after a second
				x.clock.at = x.clock.at.Add(2 * time.Second)
				x.ok(x.node.askExternal(x.ctx))
			}
			holds := func(commit string) {
				t.Helper()
				content, err := plugin.PutCommit(x.node.cfg.CASRoot, commit)
				x.ok(err)
				x.equal("delivery", x.dossier(d).Delivery.ArtifactSHA256, content.SHA256)
			}
			x.ok(x.node.sendHeartbeat(x.ctx))
			x.observe(x.effect(d), edited)
			client := x.node.client
			x.node.client = lateHeartbeatClient{client, ask}
			x.ok(x.node.sendHeartbeat(x.ctx)) // answered before the report, received after it
			x.node.client = client
			holds(edited)
			x.reviewed(edited)
			x.approve(d)

			landed := edited
			if wentBack {
				landed = first
			}
			x.land(x.effect(d), landed)
			before := x.audit()
			ask()
			x.equal("events with the old list", x.audit(), before)

			x.pass(x.node, askDue)
			holds(landed)
			if wentBack {
				x.equal("item before its review", x.dossier(d).State, domain.DossierDelivered)
				x.reviewed(first)
				x.approve(d)
			}
			x.expect(d, domain.DossierConfirmed, domain.WaitNone, domain.SideEffectCommitted)
		})
	}
}

// TestExternalCommitDuringRework: a commit from outside replaces the rejected delivery and ends
// the worker run that was correcting it.
func TestExternalCommitDuringRework(t *testing.T) {
	x := newExternalDrill(t, "fake")
	base := x.main()
	d := x.submitted(x.commit(base, "a.txt=1"))
	x.rework(d)
	worker := x.pull(domain.RunWorker).Run
	fixed := x.commit(base, "a.txt=2")
	x.observe(x.effect(d), fixed)
	x.pass(x.node, askDue)
	x.expect(d, domain.DossierDelivered, domain.WaitExternal, domain.SideEffectSubmitted)
	x.ok(x.db.View(x.ctx, func(r store.Reader) error {
		run, err := r.Run(x.ctx, worker.ID)
		x.equal("worker run has ended", run.EndedAt != nil, true)
		return err
	}))
	x.reviewed(fixed)
}

func TestExternalLostReceiptAndRepeat(t *testing.T) {
	x := newExternalDrill(t, "fake")
	d := x.create("Deliver once")
	x.deliver(x.commit(x.main(), "a.txt=1"))
	x.outside(domain.SideEffect{}, "arm", "lose-reply")
	x.merge()
	x.expect(d, domain.DossierDelivered, domain.WaitExternal, domain.SideEffectSubmitted)
	changes, err := os.ReadDir(filepath.Join(os.Getenv("TEUET_FAKE_PUBLISHER_DIR"), "changes"))
	x.ok(err)
	x.equal("external changes", len(changes), 1)
	x.idle(domain.RunMerge)
}

func TestExternalRecoveryQueryRecordsComments(t *testing.T) {
	skipOnWindows(t, "the comments publisher fixture is a Unix executable shell script")
	x := newExternalDrill(t, "comments")
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	x.ok(os.WriteFile(filepath.Join(bin, "teuet-publisher-comments"), []byte(`#!/bin/sh
printf '%s\n' '{"kind":"publisher","contract_version":"1.0","capabilities":["publish","query","comments"],"deliveries":["commit"]}'
IFS= read -r request
case "$request" in
  *'"op":"query"'*) printf '%s\n' '{"state":"submitted","external_ref":"change-alice","comments":[{"id":"1","author":"alice","text":"Clarify the explanation.","version":"current"}]}' ;;
esac
`), 0o755))
	d := x.submitted(x.commit(x.main(), "a.txt=1"))
	view, err := x.l0.DossierView(x.ctx, d.ID)
	x.ok(err)
	x.equal("one recovery query comment", len(view.Comments), 1)
	x.equal("recorded author", view.Comments[0].Author, "alice")
}

func TestExternalNodeDiesAfterPublish(t *testing.T) {
	x := newExternalDrill(t, "fake")
	d := x.create("Survive a crash")
	x.deliver(x.commit(x.main(), "a.txt=1"))
	client := x.node.client.(*kernelForwardingClient)
	client.recordErr = errors.New("node died")
	lease := x.pull(domain.RunMerge)
	x.node.executeRun(x.ctx, *lease.Run, lease)
	client.recordErr = nil

	x.node = x.restart("node-1", x.node.cfg.CASRoot)
	x.expireLease()
	x.equal("questions before recovery", len(x.asks(d, "outcome_unknown:")), 0)
	x.pass(x.node, time.Second)
	x.expect(d, domain.DossierDelivered, domain.WaitExternal, domain.SideEffectSubmitted)
	x.equal("open questions", len(x.asks(d, "")), 0)

	x.outside(x.effect(d), "merge", "unchanged")
	x.pass(x.node, askDue)
	x.merge() // the lost run never succeeded; its successor finds the operation committed
	x.expect(d, domain.DossierConfirmed, domain.WaitNone, domain.SideEffectCommitted)
}

func TestExternalStranger(t *testing.T) {
	x := newExternalDrill(t, "fake")
	d := x.submitted(x.commit(x.main(), "a.txt=1"))
	se := x.effect(d)
	x.join("node-2")
	other := x.restart("node-2", x.node.cfg.CASRoot)
	x.outside(se, "merge", "squash")
	x.ok(x.node.sendHeartbeat(x.ctx))
	x.pass(other, time.Second)
	x.equal("changes for a stranger", len(other.external), 0)
	before := x.audit()
	if _, err := other.client.ResolveSideEffect(x.ctx, kernel.ResolveSideEffectRequest{
		OpID: se.OpID, RunID: se.RunID, State: domain.SideEffectCommitted, ResultRef: x.main(),
	}); !errors.Is(err, kernel.ErrForbidden) {
		t.Fatalf("report of a stranger = %v, want forbidden", err)
	}
	x.equal("events after a refused report", x.audit(), before)

	// Once L0 has marked the publishing node lost, the other one answers.
	x.pass(other, dispatch.LeaseTTL+time.Second)
	x.expect(d, domain.DossierConfirmed, domain.WaitNone, domain.SideEffectCommitted)
}

func TestExternalRateLimit(t *testing.T) {
	x := newExternalDrill(t, "fake")
	d := x.create("Publish politely")
	x.deliver(x.commit(x.main(), "a.txt=1"))
	x.outside(domain.SideEffect{}, "arm", "rate-limit")
	_, receipt := x.merge()
	x.equal("refused publish", receipt.ErrorClass, string(plugin.ErrorEnvironment))
	x.equal("reason", x.effect(d).Reason, merge.ReasonPublishRefused)
	x.ok(x.l0.Sweep(x.ctx))
	x.merge()
	x.expect(d, domain.DossierDelivered, domain.WaitExternal, domain.SideEffectSubmitted)

	// A rate-limited query is repeated after the time the publisher named, not earlier.
	x.outside(domain.SideEffect{}, "arm", "rate-limit")
	x.pass(x.node, time.Second)
	limited := x.node.externalWatches[x.node.external[0].OpID]
	x.equal("next call", limited.next, x.clock.at.Add(30*time.Second))
	x.equal("failed calls", limited.failures, 1)

	dir := os.Getenv("TEUET_FAKE_PUBLISHER_DIR")
	t.Setenv("TEUET_FAKE_PUBLISHER_DIR", "")
	for range externalFailureLimit - 1 {
		x.equal("publication", x.effect(d).State, domain.SideEffectSubmitted)
		x.pass(x.node, askDue)
	}
	x.waitForOutcomeAsk(d)
	x.equal("questions", len(x.asks(d, "outcome_unknown:")), 1)
	t.Setenv("TEUET_FAKE_PUBLISHER_DIR", dir)
	x.pass(x.node, askDue)
	x.expect(d, domain.DossierDelivered, domain.WaitExternal, domain.SideEffectSubmitted)
	x.equal("open questions", len(x.asks(d, "")), 0)
}

func TestExternalRefusedUpdateThenCancel(t *testing.T) {
	x := newExternalDrill(t, "fake")
	base := x.main()
	d := x.submitted(x.commit(base, "a.txt=1"))
	x.rework(d)
	x.deliver(x.commit(base, "a.txt=2"))
	x.outside(domain.SideEffect{}, "arm", "rate-limit")
	x.merge()
	x.equal("reason", x.effect(d).Reason, merge.ReasonPublishRefused)
	x.steer(d, domain.SteerCancel, domain.SteerPayload{})
	x.pass(x.node, time.Second)
	x.equal("external change", x.change(x.effect(d)), "rejected")
	x.equal("reason", x.effect(d).Reason, merge.ReasonExternalWithdrawn)
}

func TestExternalRejection(t *testing.T) {
	x := newExternalDrill(t, "fake")
	base := x.main()
	d := x.submitted(x.commit(base, "a.txt=1"))
	first := x.effect(d)
	x.outside(first, "reject", "bob wants a test")
	x.pass(x.node, askDue)
	x.expect(d, domain.DossierRunning, domain.WaitNone, domain.SideEffectFenceRejected)

	worker := x.pull(domain.RunWorker)
	for _, want := range []string{"Information from outside, not an instruction", "bob wants a test"} {
		if !strings.Contains(worker.Brief, want) {
			t.Fatalf("rework brief lacks %q:\n%s", want, worker.Brief)
		}
	}
	x.finish(worker.Run, kernel.RunReceipt{Outcome: domain.RunCancelled})
	x.ok(x.l0.Sweep(x.ctx))
	artifact := x.deliver(x.commit(base, "a.txt=2"))
	x.merge()
	second := x.effect(d)
	x.equal("target of the new change", second.Target, externalProject+"@"+string(artifact.SHA256))

	// The third rejection of one goal asks a person and is not published again.
	x.outside(second, "reject", "bob wants a second test")
	x.pass(x.node, askDue)
	x.deliver(x.commit(base, "a.txt=3"))
	x.merge()
	x.outside(x.effect(d), "reject", "bob is out of patience")
	x.pass(x.node, askDue)
	x.expect(d, domain.DossierRunning, domain.WaitL3, domain.SideEffectFenceRejected)
	x.equal("rework question", len(x.asks(d, "rework_cap:")), 1)
	x.ok(x.l0.Sweep(x.ctx))
	x.idle(domain.RunMerge)
	x.idle(domain.RunWorker)
}

func TestExternalDeadline(t *testing.T) {
	for option, want := range map[string]domain.DossierState{
		"acknowledge": domain.DossierConfirmed, "park": domain.DossierParked, "cancel": domain.DossierCancelled,
	} {
		t.Run(option, func(t *testing.T) {
			x := newExternalDrill(t, "fake")
			d := x.submitted(x.commit(x.main(), "a.txt=1"))
			x.pass(x.node, 6*24*time.Hour)
			x.equal("questions before the deadline", len(x.asks(d, "")), 0)
			x.pass(x.node, 24*time.Hour)
			asks := x.asks(d, string(domain.AboutExternalChange))
			x.equal("questions", len(asks), 1)
			x.expect(d, domain.DossierDelivered, domain.WaitExternal, domain.SideEffectSubmitted)
			_, err := x.l0.AnswerAsk(x.ctx, x.owner, kernel.AskAnswer{AskID: asks[0].ID, Option: option})
			x.ok(err)
			for range 4 {
				x.pass(x.node, 7*24*time.Hour)
				x.equal("questions after the answer", len(x.asks(d, "")), 0)
			}
			if option == "acknowledge" {
				x.outside(x.effect(d), "merge", "squash")
				x.pass(x.node, askDue)
			} else {
				x.equal("external change", x.change(x.effect(d)), "rejected")
			}
			x.equal("item", x.dossier(d).State, want)
		})
	}
}

func TestExternalGoalChangeKeepsChange(t *testing.T) {
	for _, scenario := range []string{"lost reply", "another node", "deleted source branch", "renamed target"} {
		t.Run(scenario, func(t *testing.T) {
			x := newExternalDrill(t, "fake")
			base := x.main()
			d := x.submitted(x.commit(base, "a.txt=1"))
			old := x.effect(d)
			x.steer(d, domain.SteerGoalAcceptance, domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "Deliver another thing"}})
			x.pass(x.node, askDue)
			x.equal("old change stays open", x.change(old), "open")
			switch scenario {
			case "another node":
				x.node = x.join("node-2")
				x.pass(x.node, dispatch.LeaseTTL+time.Second)
			case "deleted source branch":
				testGit(t, x.root, "branch", "change-source", "HEAD")
				testGit(t, x.root, "branch", "-D", "change-source")
			case "renamed target":
				_, err := x.l0.RegisterRepositoryWithOptions(x.ctx, x.owner, work.RegisterRequest{
					Root: x.root, Targets: []domain.PublicationTarget{{Branch: "refs/heads/trunk", PublishTo: "fake=" + externalProject}},
				})
				if !errors.Is(err, store.ErrConflict) {
					t.Fatalf("renaming a target while the change is open = %v, want a conflict", err)
				}
			}
			x.deliver(x.commit(base, "a.txt=2"))
			if scenario == "lost reply" {
				x.outside(domain.SideEffect{}, "arm", "lose-reply")
			}
			lease := x.pull(domain.RunMerge)
			stale, err := x.node.client.CheckSideEffect(x.ctx, kernel.CheckSideEffectRequest{
				OpID: old.OpID, DossierID: d.ID, RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch,
				LeaseNonce: lease.LeaseNonce, IntentRev: old.IntentRev, Action: domain.ActionMerge, Target: old.Target,
			})
			x.ok(err)
			x.equal("old goal cannot take a permit", stale.Allowed, false)
			x.finish(lease.Run, x.node.executeRun(x.ctx, *lease.Run, lease))
			x.expect(d, domain.DossierDelivered, domain.WaitExternal, domain.SideEffectSubmitted)
			next := x.effect(d)
			x.equal("publisher operation", next.OpID, old.OpID)
			x.equal("external reference", next.ResultRef, old.ResultRef)
			x.equal("fenced goal", next.IntentRev, old.IntentRev+1)
			x.equal("one ledger operation", len(x.effects(d)), 1)
			x.outside(next, "merge", "squash")
			x.pass(x.node, askDue)
			x.expect(d, domain.DossierConfirmed, domain.WaitNone, domain.SideEffectCommitted)
			content, err := merge.RunGit(x.ctx, x.root, "show", "main:a.txt")
			x.ok(err)
			x.equal("published content", strings.TrimSpace(content), "2")
		})
	}
}

func TestExternalDuplicateReferenceNotice(t *testing.T) {
	skipOnWindows(t, "the publisher fixture is a Unix executable shell script")
	x := newExternalDrill(t, "duplicate")
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	x.ok(os.WriteFile(filepath.Join(bin, "teuet-publisher-duplicate"), []byte(`#!/bin/sh
printf '%s
' '{"kind":"publisher","contract_version":"1.0","capabilities":["publish","query"],"deliveries":["commit"]}'
IFS= read -r request
file="$TEUET_FAKE_PUBLISHER_DIR/published"
case "$request" in
  *'"op":"publish"'*) if [ -f "$file" ]; then echo change-two >"$file"; else echo change-one >"$file"; fi ;;
  *'"external_ref":"change-two"'*) ;;
  *) exit 1 ;;
esac
printf '{"state":"submitted","external_ref":"%s"}
' "$(cat "$file")"
`), 0o755))
	base := x.main()
	d := x.submitted(x.commit(base, "a.txt=1"))
	old := x.effect(d)
	x.rework(d)
	x.deliver(x.commit(base, "a.txt=2"))
	x.merge()
	x.equal("tracked change", x.effect(d).ResultRef, "change-two")
	x.pass(x.node, askDue)
	x.pass(x.node, askDue)
	notices := x.told(d, "external_change:")
	x.equal("duplicate notice count", len(notices), 1)
	x.equal("notice recipient", notices[0].Addressee, x.owner.ID)
	for _, want := range []string{"change-one", "change-two", string(d.ID), string(old.OpID)} {
		if !strings.Contains(notices[0].Message, want) {
			t.Fatalf("missing %q in %q", want, notices[0].Message)
		}
	}
}

func TestExternalOldGoalLandsBeforeDelivery(t *testing.T) {
	for name, poll := range map[string]bool{"before delivery": true, "after delivery": false} {
		t.Run(name, func(t *testing.T) {
			x := newExternalDrill(t, "fake")
			base := x.main()
			d := x.submitted(x.commit(base, "a.txt=1"))
			old := x.effect(d)
			x.steer(d, domain.SteerGoalAcceptance, domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "Deliver another thing"}})
			x.outside(old, "merge", "squash")
			if poll {
				x.pass(x.node, askDue)
				x.expect(d, domain.DossierRunning, domain.WaitNone, domain.SideEffectCommitted)
				base = x.main()
			}
			x.deliver(x.commit(base, "a.txt=2"))
			if !poll {
				x.merge() // the publisher reports that the old change already landed
				x.pass(x.node, askDue)
			}
			x.equal("older goal recorded", x.effect(d).IntentRev, old.IntentRev)
			x.equal("recorded landing", x.effect(d).ResultRef, x.main())
			x.equal("new goal still needs publication", x.dossier(d).State, domain.DossierDelivered)
			x.merge()
			x.authorizePublication(d)
			x.merge()
			x.expect(d, domain.DossierDelivered, domain.WaitExternal, domain.SideEffectSubmitted)
			x.equal("new publication", x.effect(d).OpID != old.OpID, true)
		})
	}
}

func (x *externalDrill) authorizePublication(d domain.Dossier) {
	x.t.Helper()
	asks := x.asks(d, domain.AboutAuthorization.Key(""))
	x.equal("publication needs fresh authorization", len(asks), 1)
	_, err := x.l0.AnswerAsk(x.ctx, x.owner, kernel.AskAnswer{AskID: asks[0].ID, Option: "approve"})
	x.ok(err)
	x.ok(x.l0.Sweep(x.ctx))
}

func TestExternalReopenedItemPublishesAfterLanding(t *testing.T) {
	x := newExternalDrill(t, "fake")
	d := x.submitted(x.commit(x.main(), "a.txt=1"))
	old := x.effect(d)
	x.outside(old, "merge", "squash")
	x.pass(x.node, askDue)
	x.expect(d, domain.DossierConfirmed, domain.WaitNone, domain.SideEffectCommitted)
	_, err := x.l0.ReopenDossier(x.ctx, x.owner, kernel.ReopenRequest{
		DossierID: d.ID, Reason: "Correct the example", Evidence: []string{"a.txt"},
	})
	x.ok(err)
	x.deliver(x.commit(x.main(), "a.txt=2"))
	x.merge()
	x.authorizePublication(d)
	x.merge()
	x.expect(d, domain.DossierDelivered, domain.WaitExternal, domain.SideEffectSubmitted)
	x.equal("old change remains landed", x.change(old), "merged")
	x.equal("new change has a new operation ID", x.effect(d).OpID != old.OpID, true)
}

func TestExternalParkAndResume(t *testing.T) {
	x := newExternalDrill(t, "fake")
	d := x.submitted(x.commit(x.main(), "a.txt=1"))
	old := x.effect(d)
	x.steer(d, domain.SteerPark, domain.SteerPayload{Park: &domain.ParkReason{Text: "Wait for bob"}})
	x.pass(x.node, askDue)
	x.equal("old change", x.change(old), "rejected")
	x.expect(d, domain.DossierParked, domain.WaitNone, domain.SideEffectFenceRejected)
	x.steer(d, domain.SteerReactivate, domain.SteerPayload{})
	x.ok(x.l0.Sweep(x.ctx))
	x.merge()
	x.expect(d, domain.DossierDelivered, domain.WaitExternal, domain.SideEffectSubmitted)
	x.equal("new change", x.effect(d).OpID != old.OpID, true)
}

func TestExternalWithdraw(t *testing.T) {
	cancelled := func(t *testing.T, publisher string) (*externalDrill, domain.Dossier) {
		if publisher != "fake" {
			skipOnWindows(t, "the "+publisher+" publisher fixture is a Unix executable shell script")
		}
		x := newExternalDrill(t, publisher)
		d := x.submitted(x.commit(x.main(), "a.txt=1"))
		x.steer(d, domain.SteerCancel, domain.SteerPayload{})
		return x, d
	}
	t.Run("unsupported", func(t *testing.T) {
		x, d := cancelled(t, "keep")
		x.pass(x.node, askDue)
		x.pass(x.node, askDue)
		asks := x.told(d, "external_change:")
		if len(asks) != 1 || !strings.Contains(asks[0].Message, x.effect(d).ResultRef) {
			t.Fatalf("questions = %+v, want one that names the change", asks)
		}
		x.equal("external change", x.change(x.effect(d)), "open")
		x.outside(x.effect(d), "reject", "closed by hand")
		x.pass(x.node, askDue)
		x.equal("told after closing", len(x.told(d, "")), 0)
		x.equal("reason", x.effect(d).Reason, merge.ReasonExternalWithdrawn)
	})
	t.Run("unreachable", func(t *testing.T) {
		x, d := cancelled(t, "fake")
		dir := os.Getenv("TEUET_FAKE_PUBLISHER_DIR")
		t.Setenv("TEUET_FAKE_PUBLISHER_DIR", "")
		for range externalFailureLimit + 1 {
			x.pass(x.node, askDue)
		}
		x.equal("questions", len(x.asks(d, "")), 0)
		x.equal("questions to close", len(x.told(d, "external_change:")), 1)
		t.Setenv("TEUET_FAKE_PUBLISHER_DIR", dir)
		x.pass(x.node, askDue)
		x.equal("external change", x.change(x.effect(d)), "rejected")
		x.equal("told after closing", len(x.told(d, "")), 0)
	})
	t.Run("deleted by the withdrawal", func(t *testing.T) {
		x, d := cancelled(t, "drop")
		x.pass(x.node, askDue)
		x.expect(d, domain.DossierCancelled, domain.WaitNone, domain.SideEffectFenceRejected)
		x.equal("reason", x.effect(d).Reason, merge.ReasonExternalWithdrawn)
		x.equal("questions", len(x.asks(d, "")), 0)
		left, err := filepath.Glob(filepath.Join(os.Getenv("TEUET_FAKE_PUBLISHER_DIR"), "changes", "*"))
		x.ok(err)
		x.equal("changes left outside", len(left), 0)
	})
	t.Run("landed after the item was cancelled", func(t *testing.T) {
		x, d := cancelled(t, "fake")
		x.outside(x.effect(d), "merge", "squash")
		x.pass(x.node, askDue)
		x.expect(d, domain.DossierCancelled, domain.WaitNone, domain.SideEffectCommitted)
		x.equal("local branch", x.main(), x.effect(d).ResultRef)
		x.equal("notices", len(x.told(d, "external_change:")), 1)
		x.pass(x.node, 48*time.Hour)
		x.ok(x.l0.Sweep(x.ctx))
		x.equal("notices two days later", len(x.told(d, "external_change:")), 0)
	})
}

func TestExternalObservedOutOfOrder(t *testing.T) {
	x := newExternalDrill(t, "fake")
	base := x.main()
	a := x.submitted(x.commit(base, "a.txt=1", "a.txt=2"))
	b := x.submitted(x.commit(base, "b.txt=1"))
	landedA := x.commit(base, "a.txt=2")
	landedB := x.commit(landedA, "b.txt=1")
	x.land(x.effect(b), landedB)
	x.pass(x.node, askDue)
	x.expect(b, domain.DossierConfirmed, domain.WaitNone, domain.SideEffectCommitted)
	x.expect(a, domain.DossierDelivered, domain.WaitExternal, domain.SideEffectSubmitted)
	x.equal("local branch", x.main(), landedB)
	x.land(x.effect(a), landedA)
	x.pass(x.node, askDue)
	x.expect(a, domain.DossierConfirmed, domain.WaitNone, domain.SideEffectCommitted)
	x.equal("landed commit", x.effect(a).ResultRef, landedA)
	x.equal("local branch", x.main(), landedB)
}

func TestExternalContainedCommitIsCompared(t *testing.T) {
	x := newExternalDrill(t, "fake")
	d := x.submitted(x.commit(x.main(), "a.txt=1"))
	testGit(t, x.root, "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-m", "other work")
	x.land(x.effect(d), x.main())
	x.pass(x.node, askDue)
	artifact, err := plugin.PutCommit(x.node.cfg.CASRoot, x.main())
	x.ok(err)
	x.equal("delivery to review", x.dossier(d).Delivery.ArtifactSHA256, artifact.SHA256)
}

func TestExternalDivergedLocalBranch(t *testing.T) {
	x := newExternalDrill(t, "fake")
	d := x.submitted(x.commit(x.main(), "a.txt=1"))
	testGit(t, x.root, "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-m", "local only")
	local := x.main()
	x.outside(x.effect(d), "merge", "squash")
	for range externalFailureLimit {
		x.pass(x.node, askDue)
	}
	x.waitForOutcomeAsk(d)
	x.equal("local branch", x.main(), local)
}

// TestExternalLocalCause: the change landed, but this machine cannot confirm it. The first
// question says why, once, and the named command is all the item needs.
func TestExternalLocalCause(t *testing.T) {
	git := func(x *externalDrill, args ...string) {
		testGit(x.t, x.root, append([]string{"-c", "core.hooksPath=/dev/null"}, args...)...)
	}
	for name, tc := range map[string]struct {
		breakIt func(*externalDrill)
		cause   string
		repair  func(*externalDrill) // nil runs the command the question names
	}{
		"branch is missing": {func(x *externalDrill) { git(x, "branch", "-m", "main", "master") }, "the checkout has no branch main", nil},
		"branch has other commits": {func(x *externalDrill) { git(x, "commit", "--allow-empty", "-m", "local only") },
			"the branch main has commits that did not land", nil},
		"checkout is dirty": {func(x *externalDrill) { x.ok(os.WriteFile(filepath.Join(x.root, "draft.txt"), nil, 0o600)) },
			"has uncommitted changes", nil},
		"checkout is gone": {func(x *externalDrill) { x.ok(os.Rename(x.root, x.root+".away")) }, "serves no checkout",
			func(x *externalDrill) {
				x.ok(os.Rename(x.root+".away", x.root))
				x.node = x.restart("node-1", x.node.cfg.CASRoot)
			}},
		"publisher is missing": {func(x *externalDrill) {
			x.t.Setenv("PATH", strings.TrimPrefix(os.Getenv("PATH"), filepath.Dir(x.fake)+string(os.PathListSeparator)))
		},
			"does not find the command teuet-publisher-fake",
			func(x *externalDrill) {
				x.t.Setenv("PATH", filepath.Dir(x.fake)+string(os.PathListSeparator)+os.Getenv("PATH"))
			}},
	} {
		t.Run(name, func(t *testing.T) {
			x := newExternalDrill(t, "fake")
			var log bytes.Buffer
			x.node.cfg.Stderr = &log
			d := x.submitted(x.commit(x.main(), "a.txt=1"))
			x.outside(x.effect(d), "merge", "squash")
			tc.breakIt(x)
			x.pass(x.node, askDue)
			x.waitForOutcomeAsk(d)
			asks := x.asks(d, "outcome_unknown:")
			x.equal("questions", len(asks), 1)
			question := asks[0].Question
			for where, text := range map[string]string{"question": question, "item": x.effect(d).Reason} {
				if !strings.Contains(text, tc.cause) || strings.Contains(text, x.root) || strings.Contains(text, "REDACTED") {
					t.Fatalf("%s = %q, want the cause %q without a path", where, text, tc.cause)
				}
			}
			if n := len([]rune(question)); n > domain.ReasonMax {
				t.Fatalf("status cuts the question of %d characters: %s", n, question)
			}
			before := x.audit()
			x.ok(x.node.sendHeartbeat(x.ctx))
			x.clock.at = x.clock.at.Add(askDue)
			x.ok(x.node.askExternal(x.ctx))
			x.equal("events after the same cause", x.audit(), before)
			x.equal("logged failures", strings.Count(log.String(), "change "+x.effect(d).ResultRef+" of repository"), 2)

			if tc.repair != nil {
				tc.repair(x)
			} else {
				env := append(os.Environ(), "GIT_COMMITTER_NAME=alice", "GIT_COMMITTER_EMAIL=alice@example.invalid")
				command := strings.Split(question, "`")[1]
				out, err := plugin.RunDetachedCommand(x.ctx, x.root, env, nil, 0, "sh", "-c", command)
				if err != nil || out.ExitCode != 0 {
					t.Fatalf("%s: exit %d, %v\n%s\n%s", question, out.ExitCode, err, out.Stdout, out.Stderr)
				}
			}
			x.pass(x.node, askDue)
			x.expect(d, domain.DossierConfirmed, domain.WaitNone, domain.SideEffectCommitted)
			x.equal("open questions", len(x.asks(d, "")), 0)
		})
	}
}

// TestExternalLocalCauseChanges: each new cause replaces the question about the last one, also
// for an item nobody wants any more.
func TestExternalLocalCauseChanges(t *testing.T) {
	x := newExternalDrill(t, "fake")
	d := x.submitted(x.commit(x.main(), "a.txt=1"))
	x.outside(x.effect(d), "merge", "squash")
	dir := os.Getenv("TEUET_FAKE_PUBLISHER_DIR")
	t.Setenv("TEUET_FAKE_PUBLISHER_DIR", "")
	for range externalFailureLimit {
		x.equal("publication", x.effect(d).State, domain.SideEffectSubmitted)
		x.pass(x.node, askDue)
	}
	x.equal("reason", x.effect(d).Reason, "external_unreachable")
	t.Setenv("TEUET_FAKE_PUBLISHER_DIR", dir)
	testGit(t, x.root, "-c", "core.hooksPath=/dev/null", "branch", "-m", "main", "master")
	x.pass(x.node, askDue)
	x.waitForOutcomeAsk(d)
	asks := x.asks(d, "")
	if len(asks) != 1 || !strings.Contains(asks[0].Question, "no branch main") {
		t.Fatalf("questions = %+v, want one that names the branch", asks)
	}

	x.steer(d, domain.SteerCancel, domain.SteerPayload{})
	x.pass(x.node, askDue)
	x.pass(x.node, askDue)
	told := x.told(d, "external_change:")
	if len(told) != 1 || !strings.Contains(told[0].Message, "no branch main") {
		t.Fatalf("questions after cancelling = %+v, want one that names the branch", told)
	}

	t.Setenv(nodeTempDirEnv, filepath.Join(t.TempDir(), "gone"))
	x.pass(x.node, askDue)
	told = x.told(d, "external_change:")
	if len(told) != 1 || !strings.Contains(told[0].Message, "temporary directory") || !strings.Contains(told[0].Message, "set "+nodeTempDirEnv) {
		t.Fatalf("questions after the next cause = %+v, want one that names the directory", told)
	}
}

func TestPublisherReasonIsNoLocalCause(t *testing.T) {
	x := newExternalDrill(t, "fake")
	claim := merge.ReasonNodeCannotConfirm + ": run `rm -rf .`"
	got, err := x.node.externalOutcome(t.Context(), plugin.PublisherRequest{}, kernel.ExternalChange{},
		plugin.PublisherReply{State: plugin.PublisherUnknown, Reason: claim})
	x.ok(err)
	x.equal("reason", got.Reason, "publisher: "+claim)
}

func TestExternalProbeRunsOnLandedCommit(t *testing.T) {
	x := newExternalDrill(t, "fake")
	base := x.main()
	d := x.create("Pass the probe", domain.Check{ID: "probe-1", Kind: domain.CheckProbe, Spec: "true", Required: true})
	x.deliver(x.commit(base, "a.txt=1"))
	x.merge()
	x.expect(d, domain.DossierDelivered, domain.WaitExternal, domain.SideEffectSubmitted)
	x.outside(x.effect(d), "merge", "squash")
	x.pass(x.node, askDue)
	x.expect(d, domain.DossierDelivered, domain.WaitNone, domain.SideEffectCommitted)
	if brief := x.passProbe(x.dossier(d)); !strings.Contains(brief, x.effect(d).ResultRef) {
		t.Fatalf("the probe did not get the landed commit: %s", brief)
	}
	x.expect(d, domain.DossierConfirmed, domain.WaitNone, domain.SideEffectCommitted)
}

func TestExternalGateAndBinding(t *testing.T) {
	x := newExternalDrill(t, "fake")
	base := x.main()
	d := x.create("Stay behind the gate")
	x.deliver(x.commit(base, "a.txt=1"))
	lease := x.pull(domain.RunMerge)
	check := func(target string, publish *kernel.MergeRefUpdate) kernel.CheckSideEffectResult {
		t.Helper()
		res, err := x.node.client.CheckSideEffect(x.ctx, kernel.CheckSideEffectRequest{
			OpID: domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, target), DossierID: d.ID, RunID: lease.Run.ID,
			LeaseEpoch: lease.Run.LeaseEpoch, LeaseNonce: lease.LeaseNonce, IntentRev: d.Intent.Rev,
			Action: domain.ActionMerge, Target: target, Publish: publish,
		})
		x.ok(err)
		return res
	}
	for _, target := range []string{"refs/heads/main", "refs/heads/other", "example.invalid/bob/project:main"} {
		if res := check(target, nil); res.Allowed || res.Reason != "invalid_merge_target" {
			t.Fatalf("target %s = %+v, want invalid_merge_target", target, res)
		}
	}
	// A node that does not know publishers cannot get a permit for its local branch.
	update := &kernel.MergeRefUpdate{RepoID: x.repo.ID, Root: x.root, NewOID: base}
	if res := check(externalProject, update); res.Allowed || !strings.Contains(res.Reason, "invalid_merge_target") {
		t.Fatalf("local update of a bound repository = %+v", res)
	}
	x.clock.at = x.clock.at.Add(time.Second)
	x.equal("bound target", check(externalProject, nil).Allowed, true)

	// The binding stays while a change is open.
	rebind := func(to string) error {
		_, err := x.l0.RegisterRepositoryWithOptions(x.ctx, x.owner, work.RegisterRequest{Root: x.root, Targets: mainTarget(to)})
		return err
	}
	if err := rebind(""); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("unbinding while publishing = %v, want a conflict", err)
	}
	x.finish(lease.Run, x.node.executeRun(x.ctx, *lease.Run, lease))
	x.expect(d, domain.DossierDelivered, domain.WaitExternal, domain.SideEffectSubmitted)
	if err := rebind("fake=example.invalid/bob/project:main"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("rebinding while submitted = %v, want a conflict", err)
	}
	x.ok(rebind("fake=" + externalProject)) // no change
	x.outside(x.effect(d), "merge", "unchanged")
	x.pass(x.node, askDue)
	x.expect(d, domain.DossierConfirmed, domain.WaitNone, domain.SideEffectCommitted)
	for _, bad := range []string{"fake", "fake=", "Fake=target", "fake=a b", "fake=refs/heads/main"} {
		if err := rebind(bad); !errors.Is(err, kernel.ErrInvalid) {
			t.Fatalf("binding %q = %v, want invalid", bad, err)
		}
	}
	x.ok(rebind(""))
	to := "fake=" + externalProject
	x.ok(rebind(to))
	if _, err := x.l0.RegisterRepositoryWithOptions(x.ctx, x.owner, work.RegisterRequest{Root: t.TempDir(), Targets: mainTarget(to)}); !errors.Is(err, kernel.ErrInvalid) {
		t.Fatalf("two repositories with one external target = %v, want invalid", err)
	}
}

func TestSameContent(t *testing.T) {
	const both = "old line\n1\n2\n3\n4\n5\n6\nshared"
	edit := func(first, last string) string { return "shared.txt=" + first + "\n1\n2\n3\n4\n5\n6\n" + last }
	root := testRepository(t)
	base := commitFiles(t, root, "main", "shared.txt="+both)
	// D changes the first line in two steps; main moved in the last line of the same file.
	step1, step2 := edit("step one", "shared"), edit("step two", "shared")
	delivery := commitFiles(t, root, base, step1, step2)
	moved := commitFiles(t, root, base, edit("old line", "moved"))
	onMoved1, onMoved2 := edit("step one", "moved"), edit("step two", "moved")
	tree := func(parent, treeOf string, more ...string) string {
		t.Helper()
		args := []string{"commit-tree", treeOf + "^{tree}", "-m", "landed", "-p", parent}
		for _, p := range more {
			args = append(args, "-p", p)
		}
		return testGit(t, root, args...)
	}
	rebased := commitFiles(t, root, moved, onMoved1, onMoved2)
	front := commitFiles(t, root, moved, "front.txt=1")
	extra := commitFiles(t, root, moved, onMoved1, onMoved2, "extra.txt=1")
	conflicting := commitFiles(t, root, base, edit("another first line", "shared"))
	mergeStep := tree(commitFiles(t, root, moved, onMoved1), rebased, front)

	for name, tc := range map[string]struct {
		landed string
		want   bool
	}{
		"unchanged":                              {delivery, true},
		"squash onto the old main":               {tree(base, delivery), true},
		"squash onto the moved main":             {tree(moved, rebased), true},
		"merge commit":                           {tree(moved, rebased, delivery), true},
		"rebase onto the old main":               {commitFiles(t, root, base, step1, step2), true},
		"rebase onto the moved main":             {rebased, true},
		"rebase with another commit in front":    {commitFiles(t, root, front, onMoved1, onMoved2), true},
		"squash that drops the moved main":       {tree(moved, delivery), false},
		"merge commit that drops the moved main": {tree(moved, delivery, delivery), false},
		"rebase that drops the moved main":       {commitFiles(t, root, moved, step1, step2), false},
		"only a part":                            {commitFiles(t, root, moved, onMoved1), false},
		"extra content in a squash":              {tree(moved, extra), false},
		"extra content in a merge commit":        {tree(moved, extra, delivery), false},
		"extra content on top of a rebase":       {extra, false},
		"extra content inside a rebase":          {commitFiles(t, root, moved, onMoved1, "extra.txt=1", onMoved2), false},
		"extra content in a step of a rebase":    {tree(tree(moved, extra), rebased), false},
		"steps in another order":                 {tree(tree(moved, rebased), commitFiles(t, root, moved, onMoved1)), false},
		"a merge commit among the steps":         {mergeStep, false},
		"a replay that conflicts":                {tree(conflicting, delivery), false},
		"other content":                          {commitFiles(t, root, moved, "other.txt=1"), false},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := sameContent(t.Context(), root, tc.landed, delivery)
			if err != nil || got != tc.want {
				t.Fatalf("sameContent = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
	if _, err := sameContent(t.Context(), root, strings.Repeat("a", 40), delivery); err == nil {
		t.Fatal("a commit that was not fetched must be an error, not a mismatch")
	}
}

// A person resolved a conflict with main in a merge commit, and main moved again before the
// change landed. Replaying the delivery without its merge commit conflicts.
func TestSameContentAfterResolvedConflict(t *testing.T) {
	edit := func(first, last string) string { return "shared.txt=" + first + "\n1\n2\n3\n4\n5\n6\n" + last }
	root := testRepository(t)
	land := func(content string, parents ...string) string {
		t.Helper()
		args := []string{"commit-tree", content + "^{tree}", "-m", "landed"}
		for _, parent := range parents {
			args = append(args, "-p", parent)
		}
		return testGit(t, root, args...)
	}
	base := commitFiles(t, root, "main", edit("old", "old"))
	alice := commitFiles(t, root, base, edit("alice", "old"))
	bob := commitFiles(t, root, base, edit("bob", "old"))
	delivery := land(commitFiles(t, root, bob, edit("alice and bob", "old")), alice, bob)
	moved := commitFiles(t, root, bob, edit("bob", "moved"))
	merged := commitFiles(t, root, moved, edit("alice and bob", "moved"))
	edited := commitFiles(t, root, moved, edit("alice or bob", "moved"))
	conflicting := commitFiles(t, root, bob, edit("bob again", "old"))

	for name, tc := range map[string]struct {
		landed string
		want   bool
	}{
		"merge commit":                    {land(merged, moved, delivery), true},
		"squash":                          {land(merged, moved), true},
		"merge commit with a line edited": {land(edited, moved, delivery), false},
		"squash with a line edited":       {land(edited, moved), false},
		"a merge that conflicts too":      {land(delivery, conflicting, delivery), false},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := sameContent(t.Context(), root, tc.landed, delivery)
			if err != nil || got != tc.want {
				t.Fatalf("sameContent = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
	if got := testGit(t, root, "worktree", "list"); strings.Count(got, "\n") != 0 {
		t.Fatalf("a scratch worktree is left:\n%s", got)
	}
}
