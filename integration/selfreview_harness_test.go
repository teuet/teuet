package integration

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
)

const auditRuntime = "fake-auditor"

var kernelActor = domain.Principal{ID: domain.L0ActorID, Kind: domain.PrincipalKernel}

type m2Fleet struct {
	*fleet
	objective         domain.ID
	keyResult         domain.ID
	auditEngine       audit.Engine
	genome            genome.Manager
	scheduler         dispatch.Scheduler
	instructionDigest string
}

func newM2Fleet(t *testing.T, root string) *m2Fleet {
	t.Helper()
	return newM2FleetWithConfig(t, root, kernel.Config{})
}

func newM2FleetWithConfig(t *testing.T, root string, cfg kernel.Config) *m2Fleet {
	t.Helper()
	setFixtureInstructionSurface(t)
	f := &m2Fleet{fleet: openFleet(t, root, "m2")}
	rt, err := plugin.NewHost().StartRuntime(f.ctx(), fakeBinary(t))
	check(t, err)
	f.instructionDigest = rt.Handshake().InstructionSurfaceDigest
	check(t, rt.Close())
	if f.instructionDigest == "" {
		t.Fatal("fake runtime did not report the fixture instruction surface")
	}
	f.auditEngine = audit.New(f.ids)
	f.genome = genome.New(f.ids)
	f.scheduler = dispatch.NewWithGenome(f.ids, f.genome)
	cfg.Dispatch, cfg.Audit, cfg.Genome = f.scheduler, f.auditEngine, f.genome
	cfg.Evolution, cfg.Metrics = evolution.New(f.ids, f.genome), metrics.New(f.db, f.clock, 0)
	f.configure(cfg)
	o, err := f.l0.CreateObjective(f.ctx(), owner, "Release a scoped change", 1)
	check(t, err)
	f.objective = o.ID
	f.keyResult = f.newKR("Ship only the acceptance criteria")
	f.setCap(1000)
	f.sweep()
	return f
}

func (f *m2Fleet) newKR(title string) domain.ID {
	f.t.Helper()
	kr, err := f.l0.CreateKeyResult(f.ctx(), owner, f.objective, title)
	check(f.t, err)
	return kr.ID
}

func (f *m2Fleet) create(draft domain.DossierDraft) domain.Dossier {
	f.t.Helper()
	if draft.KRID == "" {
		draft.KRID = f.keyResult
	}
	draft.Owner = owner.ID
	draft.Weight = domain.WeightStandard
	d, err := f.l0.CreateDossier(f.ctx(), owner, draft)
	check(f.t, err)
	return d
}

func (f *m2Fleet) update(write func(store.Tx) error) {
	f.t.Helper()
	check(f.t, f.db.Update(f.ctx(), write))
}

func (f *m2Fleet) event(kind domain.EventKind, entity domain.EntityKind, id domain.ID, dossier *domain.ID) domain.AuditRow {
	return domain.AuditRow{
		EventID: f.ids.NewID(), Kind: kind, EntityKind: entity, EntityID: id,
		DossierID: dossier, Actor: kernelActor, At: f.clock.Now(),
	}
}

// recordSnapshot supplies historical states without replaying unrelated M1
// transitions. The real store still enforces CAS and writes the event pair.
func (f *m2Fleet) recordSnapshot(d domain.Dossier) domain.Dossier {
	f.t.Helper()
	base := d.Rev
	d.Rev++
	d.LastEventAt = f.clock.Now()
	ev := f.event(domain.EventDossierStateChanged, domain.EntityDossier, d.ID, &d.ID)
	ev.DossierRev = &d.Rev
	f.update(func(tx store.Tx) error { return tx.UpdateDossier(f.ctx(), base, d, ev) })
	return f.dossier(d.ID)
}

func (f *m2Fleet) insertRun(run domain.Run) domain.Run {
	f.t.Helper()
	run.ID = f.ids.NewID()
	if run.StartedAt.IsZero() {
		run.StartedAt = f.clock.Now()
	}
	ev := f.event(domain.EventRunStarted, domain.EntityRun, run.ID, run.DossierID)
	f.update(func(tx store.Tx) error { return tx.InsertRun(f.ctx(), run, ev) })
	return run
}

func (f *m2Fleet) enqueue(req dispatch.EnqueueRequest) domain.Run {
	f.t.Helper()
	req.Now = f.clock.Now()
	var result dispatch.EnqueueResult
	f.update(func(tx store.Tx) (err error) {
		req.Pools, err = tx.Pools(f.ctx(), nil)
		if err != nil {
			return err
		}
		result, err = f.scheduler.Enqueue(f.ctx(), tx, req)
		return err
	})
	if !result.Queued || result.Run == nil {
		f.t.Fatalf("enqueue %s: %+v", req.Role, result)
	}
	return *result.Run
}

func (f *m2Fleet) agent(id domain.ID, runtime string, roots map[domain.ID]string, host plugin.Host) nodeagent.Agent {
	f.t.Helper()
	fake := fakeBinary(f.t)
	a := nodeagent.New(nodeagent.Config{
		NodeID: id, CASRoot: f.t.TempDir(), RepoRoots: roots,
		Runtimes: []nodeagent.RuntimeSpec{{Name: runtime, PoolID: id + "-pool", Command: fake, ModelCapabilities: []domain.ModelCapability{{Name: "strong", Tier: domain.TierStrong}}}},
	}, kernelClient{f: f.fleet, node: nodePrincipal(id)}, host, nil, nodeagent.NewGitWorktreeManager(f.t.TempDir()), nil, nil, f.clock)
	check(f.t, a.Qualify(f.ctx()))
	return a
}

func (f *m2Fleet) efficiency() domain.EfficiencyView {
	f.t.Helper()
	view, err := f.l0.EfficiencyView(f.ctx(), m2Window(f.clock.Now()))
	check(f.t, err)
	return view
}

func metricByName(t *testing.T, rows []domain.MetricReading, name metrics.Name) domain.MetricReading {
	t.Helper()
	for _, row := range rows {
		if row.Name == string(name) {
			return row
		}
	}
	t.Fatalf("metric %s missing", name)
	return domain.MetricReading{}
}

func expectError(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error = %v, want %v", err, want)
	}
}

func m2Window(at time.Time) domain.TimeRange {
	return domain.TimeRange{From: at.Add(-24 * time.Hour), To: at.Add(time.Hour)}
}

func (f *m2Fleet) delivered(d domain.Dossier, state domain.DossierState) domain.Dossier {
	f.t.Helper()
	art := fixtureArtifact(domain.ArtifactCommit, "delivery for "+string(d.ID))
	f.update(func(tx store.Tx) error {
		return tx.InsertArtifact(f.ctx(), art, f.event(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(art.SHA256), &d.ID))
	})
	d.Delivery = &domain.Delivery{ArtifactSHA256: art.SHA256, IntentRev: d.Intent.Rev, DeliveredAt: f.clock.Now()}
	d.State, d.WaitingOn = state, domain.WaitNone
	if state == domain.DossierConfirmed {
		d.ConfirmedAt = new(f.clock.Now())
		d.ConfirmBasis = new(domain.ConfirmHuman)
	}
	return f.recordSnapshot(d)
}

func (f *m2Fleet) findings(id domain.ID) []domain.AuditFinding {
	f.t.Helper()
	rows, err := f.l0.Findings(f.ctx(), &id)
	check(f.t, err)
	return rows
}

func (f *m2Fleet) seedFinding(d domain.Dossier, state domain.FindingState) domain.AuditFinding {
	f.t.Helper()
	run := f.insertRun(domain.Run{
		DossierID: &d.ID, IntentRev: d.Intent.Rev, Role: domain.RunAuditor, Runtime: auditRuntime,
		LeaseEpoch: 1, NodeID: "audit-node", RouterStateVer: "router-v1", PolicyPackVer: d.PolicyPackVer,
	})
	rows, err := f.l0.SubmitAuditFindings(f.ctx(), nodePrincipal(run.NodeID), kernel.SubmitAuditFindingsRequest{
		RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Findings: []audit.FindingDraft{{
			DossierID: d.ID, Category: domain.AuditOverBuilding, Severity: domain.SeverityP1,
			RecommendedAction: "Keep the change inside the acceptance criteria", EvidenceRefs: []string{"replay:scope"},
		}},
	})
	check(f.t, err)
	equal(f.t, "submitted finding count", len(rows), 1)
	finding := rows[0]
	if state != domain.FindingOpen {
		for _, action := range []domain.FindingState{domain.FindingAcknowledged, state} {
			finding, err = f.l0.DecideFinding(f.ctx(), owner, kernel.DecideFindingRequest{FindingID: finding.ID, Action: action})
			check(f.t, err)
		}
	}
	return finding
}

func (f *m2Fleet) queuedRun(dossier *domain.ID, role domain.RunRole, shadow bool) domain.Run {
	f.t.Helper()
	var rows []domain.Run
	f.view(func(r store.Reader) (err error) {
		rows, err = r.Runs(f.ctx(), dossier)
		return err
	})
	for _, run := range rows {
		if run.Role == role && (run.ShadowProposalID != nil) == shadow && run.EndedAt == nil && run.LeaseEpoch == 0 {
			return run
		}
	}
	f.t.Fatalf("missing queued %s run, shadow=%t: %+v", role, shadow, rows)
	return domain.Run{}
}

func setFixtureInstructionSurface(t *testing.T) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "instructions.md")
	check(t, os.WriteFile(path, []byte("Fixture instructions"), 0o600))
	t.Setenv("TEUET_FAKE_INSTRUCTION_SURFACE_FILES", path)
}
