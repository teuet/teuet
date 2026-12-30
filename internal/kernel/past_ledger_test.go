package kernel

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// pastLedger is a SQLite ledger with an item in each stage and as many finished items as a test asks for.
type pastLedger struct {
	t     *testing.T
	db    store.Store
	files cas.Store
	tx    store.Tx // of the running write
	clock *manualClock
	ids   *sequentialIDs
	kr    domain.ID
	n     int
}

var alicePerson = domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}

func newPastLedger(t *testing.T, path string) *pastLedger {
	t.Helper()
	db := unwrap(store.OpenSQLite(t.Context(), path))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	files := unwrap(cas.NewLocal(cas.LocalConfig{Root: t.TempDir()}))(t)
	l := &pastLedger{t: t, db: db, files: files, ids: &sequentialIDs{}, clock: &manualClock{at: time.Date(2030, 1, 15, 12, 0, 0, 0, time.UTC)}}
	svc := l.service(db)
	o := unwrap(svc.CreateObjective(t.Context(), alicePerson, "Objective", 1))(t)
	l.kr = unwrap(svc.CreateKeyResult(t.Context(), alicePerson, o.ID, "Result"))(t).ID
	l.write(func() {
		l.fleet()
		l.rules()
		l.stages()
	})
	unwrap(svc.L3JournalSet(t.Context(), domain.Principal{ID: "alice", Kind: domain.PrincipalL3}, L3JournalRequest{ExpectedVersion: new(0), Content: strings.Repeat("What is true. ", 180)}))(t)
	return l
}

func (l *pastLedger) service(db store.Store) *service {
	return New(db, l.clock, l.ids, Config{CAS: l.files}, testSteer{ids: l.ids}, nil).(*service)
}

func (l *pastLedger) write(fn func()) {
	l.t.Helper()
	check(l.t, l.db.Update(l.t.Context(), func(tx store.Tx) error {
		l.tx = tx
		fn()
		return nil
	}))
}

func (l *pastLedger) event(kind domain.EventKind, entity domain.EntityKind, id domain.ID, item domain.ID, at time.Time) domain.AuditRow {
	l.n++
	ev := domain.AuditRow{EventID: domain.ID(fmt.Sprintf("past-ev-%07d", l.n)), Kind: kind, EntityKind: entity, EntityID: id, Actor: l0, At: at}
	if item != "" {
		ev.DossierID = &item
	}
	return ev
}

func (l *pastLedger) hash(text string) domain.Hash { return domain.SHA256Hex([]byte(text)) }

func (l *pastLedger) fleet() {
	ctx, at := l.t.Context(), l.clock.at.Add(-48*time.Hour)
	for _, m := range []domain.ID{"alice", "bob"} {
		check(l.t, l.tx.UpsertTeamMember(ctx, domain.TeamMember{ID: m, JoinedAt: at, UpdatedAt: at}, l.event(domain.EventMemberJoined, domain.EntityMember, m, "", at)))
	}
	node := domain.Node{ID: "node", Rev: 1, Owner: "alice", TokenHash: l.hash("node"), Repos: []domain.ID{"*"}, Runtimes: []string{"fake", "spare"}, QuotaSharing: domain.QuotaTeamPool, AcceptFrom: []domain.ID{"*"}, RegisteredAt: at}
	check(l.t, l.tx.InsertNode(ctx, node, l.event(domain.EventNodeRegistered, domain.EntityNode, node.ID, "", at)))
	for _, runtime := range []string{"fake", "spare"} {
		half := 0.5
		check(l.t, l.tx.UpsertPool(ctx, domain.PoolSnapshot{ID: domain.ID("pool-" + runtime), NodeID: "node", Runtime: runtime, Vendor: runtime, Models: []string{"alpha", "beta"},
			ModelCapabilities: []domain.ModelCapability{{Name: "alpha", Tier: domain.TierMid, Price: &domain.ModelPrice{Input: 1}}, {Name: "beta", Tier: domain.TierHigh, Price: &domain.ModelPrice{Input: 4}}},
			RemainingFraction: domain.Reading[float64]{Value: &half, Freshness: &at}, Circuit: domain.CircuitClosed, UpdatedAt: at,
		}, l.event(domain.EventPoolAvailable, domain.EntityPool, domain.ID("pool-"+runtime), "", at)))
	}
	check(l.t, l.tx.UpsertBudgetPolicy(ctx, domain.BudgetPolicy{Scope: "team", DailyCapUSD: 1000, UpdatedBy: alicePerson, UpdatedAt: at}, l.event(domain.EventBudgetSet, domain.EntityBudget, "team", "", at)))
}

// rules puts a set of rules in force whose advice is too long for a brief that also has a journal.
func (l *pastLedger) rules() {
	payload := string(unwrap(json.Marshal(domain.PolicyPackPayload{BriefTemplates: map[domain.RunRole]string{domain.RunCoordinator: strings.Repeat("Advice. ", 500)}}))(l.t))
	v := domain.GenomeVersion{Track: domain.TrackPolicyPack, Version: 1, Label: "policy-v1", SHA256: l.hash(payload), CreatedBy: l0, Active: true, DiffJSON: "{}", PayloadJSON: payload, CreatedAt: l.clock.at.Add(-48 * time.Hour)}
	check(l.t, l.tx.InsertGenomeVersion(l.t.Context(), v, l.event(domain.EventPolicyPromoted, domain.EntityGenome, domain.ID(v.Label), "", v.CreatedAt)))
}

// item files an item and moves it to the state that change sets.
func (l *pastLedger) item(id domain.ID, created time.Time, change func(*domain.Dossier)) domain.Dossier {
	ctx := l.t.Context()
	l.n++
	goal := "Goal of " + string(id)
	d := domain.Dossier{ID: id, KRID: l.kr, Owner: "alice", Rev: 1, State: domain.DossierOpen, WaitingOn: domain.WaitNone,
		PolicyPackVer: "policy-v1",
		Handle:        domain.Handle{Handle: fmt.Sprintf("O1.KR1.W%d", l.n), Ordinal: l.n}, ComplexityTier: new(domain.ComplexityS),
		Intent:    domain.Intent{Rev: 1, Goal: goal, SHA256: l.hash(goal), Acceptance: []domain.Check{{ID: "check", Kind: domain.CheckProbe, Spec: "true", Required: true}}},
		CreatedBy: alicePerson, CreatedAt: created, LastEventAt: created}
	ev := l.event(domain.EventDossierCreated, domain.EntityDossier, id, id, created)
	ev.DossierRev = new(d.Rev)
	check(l.t, l.tx.InsertDossier(ctx, d, ev))
	if change != nil {
		before := d
		change(&d)
		d = l.move(before, d, domain.EventDossierStateChanged, d.LastEventAt)
	}
	return d
}

func (l *pastLedger) move(before, d domain.Dossier, kind domain.EventKind, at time.Time) domain.Dossier {
	d.Rev++
	ev := l.event(kind, domain.EntityDossier, d.ID, d.ID, at)
	ev.DossierRev = new(d.Rev)
	changes := unwrap(fieldChange[any](nil, "state", before.State, d.State))(l.t)
	ev.Detail.Changes = unwrap(fieldChange[any](changes, "waiting_on", before.WaitingOn, d.WaitingOn))(l.t)
	check(l.t, l.tx.UpdateDossier(l.t.Context(), d.Rev-1, d, ev))
	return d
}

func (l *pastLedger) artifact(text string, kind domain.ArtifactType) domain.Hash {
	content := string(kind) + "\x001\x00" + text // as cas.Store keeps it
	h := l.hash(content)
	check(l.t, l.tx.InsertArtifact(l.t.Context(), domain.Artifact{SHA256: h, CASRef: "cas:sha256:" + string(h), Size: int64(len(content)), Type: kind, SchemaVer: 1, SecretScan: domain.ScanClean},
		l.event(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(h), "", l.clock.at)))
	return h
}

func (l *pastLedger) link(d domain.Dossier, run *domain.ID, text string, kind domain.ArtifactType, at time.Time) domain.Hash {
	h := l.artifact(text, kind)
	id := domain.ID("link-" + text)
	check(l.t, l.tx.InsertArtifactLink(l.t.Context(), domain.ArtifactLink{ID: id, ArtifactSHA256: h, DossierID: d.ID, IntentRev: d.Intent.Rev, RunID: run, LinkedAt: at},
		l.event(domain.EventArtifactLinked, domain.EntityLink, id, d.ID, at)))
	return h
}

// deliver sets a delivery that run made.
func (l *pastLedger) deliver(d domain.Dossier, run domain.ID, at time.Time) domain.Dossier {
	before := d
	h := l.link(d, &run, "delivery-"+string(run), domain.ArtifactCommit, at)
	d.State, d.WaitingOn, d.LastEventAt = domain.DossierDelivered, domain.WaitNone, at
	d.Delivery = &domain.Delivery{ArtifactSHA256: h, IntentRev: d.Intent.Rev, DeliveredAt: at}
	d.Rev++
	ev := l.event(domain.EventDossierStateChanged, domain.EntityDossier, d.ID, d.ID, at)
	ev.DossierRev = new(d.Rev)
	ev.Detail = domain.EventDetail{ReasonCode: "run_receipt", RelatedIDs: []domain.ID{run}, ArtifactHashes: []domain.Hash{h},
		Changes: unwrap(fieldChange[any](nil, "state", before.State, d.State))(l.t)}
	check(l.t, l.tx.UpdateDossier(l.t.Context(), d.Rev-1, d, ev))
	return d
}

// run records a run of d, active while outcome is empty and queued while the pool is empty too.
func (l *pastLedger) run(id domain.ID, d domain.Dossier, role domain.RunRole, outcome domain.RunOutcome, pool string, at time.Time) domain.Run {
	ctx := l.t.Context()
	r := domain.Run{ID: id, DossierID: &d.ID, Role: role, Runtime: pool, IntentRev: d.Intent.Rev, QueuedAt: at, RouterStateVer: "router-v1", PolicyPackVer: "policy-v1",
		ShardKey: "KR:" + string(l.kr)}
	kind := domain.EventRunQueued
	if pool != "" {
		kind = domain.EventRunLeased
		r.PoolID, r.NodeID, r.LeaseEpoch, r.LeasedAt, r.LastEventAt = domain.ID("pool-"+pool), "node", 1, &at, &at
		r.LeaseExpiresAt, r.LeaseNonceHash = new(l.clock.at.Add(time.Minute)), l.hash("lease-"+string(id))
		if role != domain.RunVerifier && role != domain.RunMerge {
			r.Model, r.Effort = new([]string{"alpha", "beta"}[l.hash(string(d.ID))[0]%2]), "medium"
		}
	}
	check(l.t, l.tx.InsertRun(ctx, r, l.event(kind, domain.EntityRun, id, d.ID, at)))
	if outcome != "" {
		end := at.Add(10 * time.Minute)
		tokens := int64(1000 * (l.n%7 + 1))
		r.EndedAt, r.Outcome, r.Tokens, r.Input = &end, &outcome, &tokens, &tokens
		ev := l.event(domain.EventRunCompleted, domain.EntityRun, id, d.ID, end)
		ev.Detail.ReasonCode = string(outcome)
		ev.Detail.Changes = []domain.FieldChange{{Field: domain.ReceiptErrorMessageField, After: unwrap(json.Marshal("stopped " + string(id)))(l.t)}}
		check(l.t, l.tx.UpdateRun(ctx, 1, r, ev))
	}
	return r
}

func (l *pastLedger) probe(d domain.Dossier, run domain.ID, result domain.VerificationResult, at time.Time) {
	id := domain.ID("probe-" + string(run))
	text := "FAIL: evidence-" + string(run)
	evidence := l.artifact(text, domain.ArtifactTestReceipt)
	if result == domain.VerificationFail {
		stored := unwrap(l.files.Put(l.t.Context(), domain.ArtifactTestReceipt, 1, "", []byte(text)))(l.t)
		equal(l.t, "evidence", stored.SHA256, evidence)
	}
	check(l.t, l.tx.InsertProbeResult(l.t.Context(), domain.ProbeResult{ID: id, DossierID: d.ID, IntentRev: d.Intent.Rev, DeliverySHA256: d.Delivery.ArtifactSHA256,
		CheckID: "check", RunID: run, EvidenceSHA256: evidence, Result: result, RecordedAt: at}, l.event(domain.EventProbeRecorded, domain.EntityProbe, id, d.ID, at)))
}

func (l *pastLedger) verdict(d domain.Dossier, run domain.ID, decision domain.Decision, at time.Time) {
	id := domain.ID("verdict-" + string(run))
	check(l.t, l.tx.InsertVerdict(l.t.Context(), domain.Verdict{ID: id, ArtifactSHA256: d.Delivery.ArtifactSHA256, DossierID: d.ID, IntentRev: d.Intent.Rev,
		Decision: decision, Reason: "because of " + string(run), Provenance: domain.VerdictAgent, Principal: domain.Principal{ID: run, Kind: domain.PrincipalRun},
		IdempotencyKey: string(id), CreatedAt: at}, l.event(domain.EventVerdictRecorded, domain.EntityVerdict, id, d.ID, at)))
}

// relayed records a rejection that alice's supervisor passed on.
func (l *pastLedger) relayed(d domain.Dossier, at time.Time) {
	id := "relayed-" + d.ID
	check(l.t, l.tx.InsertVerdict(l.t.Context(), domain.Verdict{ID: id, ArtifactSHA256: d.Delivery.ArtifactSHA256, DossierID: d.ID, IntentRev: d.Intent.Rev,
		Decision: domain.DecisionReject, Reason: "not yet", Provenance: domain.VerdictHumanRelayed, Principal: domain.Principal{ID: "alice", Kind: domain.PrincipalL3},
		OnBehalfOf: &alicePerson.ID, SourceMsgID: "message", Quote: "not yet", IdempotencyKey: string(id), CreatedAt: at}, l.event(domain.EventVerdictRecorded, domain.EntityVerdict, id, d.ID, at)))
}

func (l *pastLedger) finding(d domain.Dossier, run domain.ID, state domain.FindingState, at time.Time) {
	id := domain.ID("finding-" + string(run))
	f := domain.AuditFinding{ID: id, DossierID: d.ID, Category: domain.AuditOverBuilding, Severity: domain.SeverityP1, EvidenceRefs: []string{"evidence"},
		EvidenceHash: l.hash("evidence"), DedupeKey: string(id), RecommendedAction: "Trim " + string(d.ID), Addressee: d.Owner, ShardKey: "KR:" + string(l.kr),
		AuditorRunID: run, PolicyPackVer: "policy-v1", State: state, CreatedAt: at}
	switch state {
	case domain.FindingActed:
		f.DecisionBy, f.DecidedAt = &alicePerson, &at
	case domain.FindingAcknowledged:
		f.DecisionBy = &l0
	}
	check(l.t, l.tx.InsertAuditFinding(l.t.Context(), f, l.event(domain.EventFindingOpened, domain.EntityFinding, id, d.ID, at)))
}

func (l *pastLedger) effect(d domain.Dossier, run domain.ID, state domain.SideEffectState, at time.Time) {
	op := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, "refs/heads/main")
	check(l.t, l.tx.InsertSideEffect(l.t.Context(), domain.SideEffect{OpID: op, DossierID: d.ID, RunID: run, LeaseEpoch: 1, IntentRev: d.Intent.Rev,
		Action: domain.ActionMerge, Target: "refs/heads/main", State: state, ResultRef: string(l.hash(string(op)))[:40], RequestedAt: at, UpdatedAt: at},
		l.event(domain.EventSideEffectCommitted, domain.EntitySideEffect, domain.ID(op), d.ID, at)))
}

func (l *pastLedger) ask(id domain.ID, root string, state domain.AskState, items []domain.ID, at time.Time) {
	a := domain.Ask{ID: id, Kind: domain.AskProductTradeoff, Addressee: "alice", DossierIDs: items, RootCauseKey: root, Question: "Which way for " + root + "?",
		Options: []string{"left", "right"}, Deadline: at.Add(time.Hour), TimeoutDefault: domain.TimeoutKeepWaiting, Tier: domain.InboxP1, State: state, OpenedAt: at}
	if state != domain.AskOpen {
		a.ClosedAt = new(at.Add(time.Hour))
	}
	if state == domain.AskAnswered {
		a.AnswerOption = new("left")
	}
	var item domain.ID
	if len(items) > 0 {
		item = items[0]
	}
	ev := l.event(domain.EventAskOpened, domain.EntityAsk, id, item, at)
	if domain.WorkRequestAsk(a) {
		ev.Detail.Changes = []domain.FieldChange{{Field: workRequestField, After: unwrap(json.Marshal(domain.WorkRequest{Requester: "bob", Goal: "help"}))(l.t)}}
	}
	check(l.t, l.tx.InsertAsk(l.t.Context(), a, ev))
}

func (l *pastLedger) alert(id domain.ID, kind domain.AlertKind, at time.Time, items ...domain.ID) {
	check(l.t, l.tx.InsertAlert(l.t.Context(), domain.Alert{ID: id, Kind: kind, RootCauseKey: string(kind) + ":" + string(id), Addressee: "alice", Tier: domain.InboxP1,
		Message: "Look at " + string(id), DossierIDs: items, State: domain.AlertOpen, OpenedAt: at}, l.event(domain.EventAlertOpened, domain.EntityAlert, id, "", at)))
}

// landed files a confirmed item with its whole history.
func (l *pastLedger) landed(id domain.ID, at time.Time, deps ...domain.ID) domain.Dossier {
	d := l.item(id, at, func(d *domain.Dossier) { d.State, d.DependsOn, d.LastEventAt = domain.DossierRunning, deps, at })
	pool := "fake"
	first := l.run(id+"-work-1", d, domain.RunWorker, domain.RunSucceeded, pool, at)
	d = l.deliver(d, first.ID, at.Add(11*time.Minute))
	v := l.run(id+"-verify-1", d, domain.RunVerifier, domain.RunSucceeded, pool, at.Add(12*time.Minute))
	l.probe(d, v.ID, domain.VerificationPass, at.Add(20*time.Minute))
	r := l.run(id+"-review-1", d, domain.RunReviewer, domain.RunSucceeded, pool, at.Add(12*time.Minute))
	l.verdict(d, r.ID, domain.DecisionReject, at.Add(21*time.Minute))
	again := l.run(id+"-work-2", d, domain.RunWorker, domain.RunSucceeded, pool, at.Add(22*time.Minute))
	d = l.deliver(d, again.ID, at.Add(33*time.Minute))
	v = l.run(id+"-verify-2", d, domain.RunVerifier, domain.RunSucceeded, pool, at.Add(34*time.Minute))
	l.probe(d, v.ID, domain.VerificationPass, at.Add(40*time.Minute))
	r = l.run(id+"-review-2", d, domain.RunReviewer, domain.RunSucceeded, pool, at.Add(34*time.Minute))
	l.verdict(d, r.ID, domain.DecisionApprove, at.Add(45*time.Minute))
	l.link(d, &again.ID, "plan-"+string(id), domain.ArtifactPlan, at)
	m := l.run(id+"-merge", d, domain.RunMerge, domain.RunSucceeded, pool, at.Add(46*time.Minute))
	l.effect(d, m.ID, domain.SideEffectCommitted, at.Add(50*time.Minute))
	a := l.run(id+"-audit", d, domain.RunAuditor, domain.RunSucceeded, pool, at.Add(51*time.Minute))
	l.finding(d, a.ID, domain.FindingActed, at.Add(55*time.Minute))
	l.ask("ask-"+id, "old:"+string(id), domain.AskAnswered, []domain.ID{id}, at)
	return l.confirm(d, at.Add(time.Hour))
}

func (l *pastLedger) confirm(d domain.Dossier, at time.Time) domain.Dossier {
	before := d
	d.State, d.WaitingOn, d.ConfirmedAt, d.ConfirmBasis, d.LastEventAt = domain.DossierConfirmed, domain.WaitNone, &at, new(domain.ConfirmProbe), at
	return l.move(before, d, domain.EventDossierStateChanged, at)
}

// finish adds count finished items older than any time window; every tenth is cancelled. Each has
// noise more events.
func (l *pastLedger) finish(count, noise int) {
	for start := 0; start < count; start += 100 {
		l.write(func() {
			for i := start; i < min(start+100, count); i++ {
				id, at := domain.ID(fmt.Sprintf("past-%05d", i)), l.clock.at.Add(-time.Duration(200+i)*time.Hour)
				var d domain.Dossier
				if i%10 == 9 {
					d = l.item(id, at, func(d *domain.Dossier) { d.State, d.LastEventAt = domain.DossierCancelled, at.Add(time.Hour) })
					l.run(id+"-work-1", d, domain.RunWorker, domain.RunFailed, "fake", at)
				} else if i > 0 && i%10 != 0 {
					d = l.landed(id, at, domain.ID(fmt.Sprintf("past-%05d", i-1)))
				} else {
					d = l.landed(id, at)
				}
				for range noise {
					check(l.t, l.tx.AppendEvent(l.t.Context(), l.event(domain.EventDossierTouched, domain.EntityDossier, id, id, at)))
				}
			}
		})
	}
}

// stages files one item in each stage, and the finished ones that a view still shows something of.
func (l *pastLedger) stages() {
	ctx, at := l.t.Context(), l.clock.at.Add(-3*time.Hour)
	set := func(state domain.DossierState, on domain.WaitingOn, deps ...domain.ID) func(*domain.Dossier) {
		return func(d *domain.Dossier) {
			d.State, d.WaitingOn, d.DependsOn, d.LastEventAt = state, on, deps, at
			if state == domain.DossierParked {
				d.ParkReason = &domain.ParkReason{Kind: domain.ParkSteer, Text: "Later."}
			}
		}
	}
	delivered := func(id domain.ID, on domain.WaitingOn) domain.Dossier {
		d := l.item(id, at, set(domain.DossierRunning, domain.WaitNone))
		r := l.run(id+"-work", d, domain.RunWorker, domain.RunSucceeded, "fake", at)
		d = l.deliver(d, r.ID, at.Add(11*time.Minute))
		if on != domain.WaitNone {
			before := d
			d.WaitingOn = on
			d = l.move(before, d, domain.EventDossierWaitingChanged, at.Add(12*time.Minute))
		}
		return d
	}

	l.item("open", at, nil)
	l.run("queued-work", l.item("queued", at, nil), domain.RunWorker, "", "", at)
	l.run("running-work", l.item("running", at, set(domain.DossierRunning, domain.WaitNone)), domain.RunWorker, "", "fake", at)
	l.run("failed-work", l.item("failed", at, set(domain.DossierRunning, domain.WaitNone)), domain.RunWorker, domain.RunFailed, "fake", at)
	l.item("parked", at, set(domain.DossierParked, domain.WaitNone))
	l.item("coordinated", at, set(domain.DossierRunning, domain.WaitL2))
	l.item("bobs", at, func(d *domain.Dossier) { set(domain.DossierRunning, domain.WaitHuman)(d); d.Owner = "bob" })

	d := delivered("verified-red", domain.WaitNone)
	v := l.run("verified-red-verify", d, domain.RunVerifier, domain.RunSucceeded, "fake", at.Add(20*time.Minute))
	l.probe(d, v.ID, domain.VerificationFail, at.Add(30*time.Minute))
	at = at.Add(-time.Hour) // the first that waits for alice
	d = delivered("red-for-alice", domain.WaitHuman)
	v = l.run("red-for-alice-verify", d, domain.RunVerifier, domain.RunSucceeded, "fake", at.Add(20*time.Minute))
	l.probe(d, v.ID, domain.VerificationFail, at.Add(30*time.Minute))
	at = at.Add(time.Hour)
	d = delivered("rejected", domain.WaitL2)
	r := l.run("rejected-review", d, domain.RunReviewer, domain.RunSucceeded, "fake", at.Add(20*time.Minute))
	l.verdict(d, r.ID, domain.DecisionReject, at.Add(30*time.Minute))
	d = delivered("sent-back", domain.WaitNone)
	l.relayed(d, at.Add(30*time.Minute))
	before := d
	d.State = domain.DossierRunning
	l.run("sent-back-again", l.move(before, d, domain.EventDossierStateChanged, at.Add(31*time.Minute)), domain.RunWorker, "", "", at.Add(31*time.Minute))
	d = delivered("approved", domain.WaitHuman)
	r = l.run("approved-review", d, domain.RunReviewer, domain.RunSucceeded, "fake", at.Add(20*time.Minute))
	l.verdict(d, r.ID, domain.DecisionApprove, at.Add(30*time.Minute))
	d = delivered("merging", domain.WaitNone)
	l.run("merging-merge", d, domain.RunMerge, "", "", at.Add(40*time.Minute))
	for _, next := range []domain.RunRole{domain.RunVerifier, domain.RunMerge, domain.RunReviewer, domain.RunAuditor, domain.RunWorker} {
		id := domain.ID("checked-" + next)
		d = delivered(id, domain.WaitNone)
		v = l.run(id+"-verify", d, domain.RunVerifier, domain.RunSucceeded, "fake", at.Add(12*time.Minute))
		l.probe(d, v.ID, domain.VerificationPass, at.Add(22*time.Minute))
		r = l.run(id+"-review", d, domain.RunReviewer, domain.RunSucceeded, "fake", at.Add(12*time.Minute))
		l.verdict(d, r.ID, domain.DecisionApprove, at.Add(23*time.Minute))
		l.run(id+"-next", d, next, "", "", at.Add(24*time.Minute))
	}
	d = delivered("audited", domain.WaitNone)
	a := l.run("audited-audit", d, domain.RunAuditor, domain.RunSucceeded, "fake", at.Add(20*time.Minute))
	l.finding(d, a.ID, domain.FindingOpen, at.Add(30*time.Minute))

	// Finished ones: with a note that an unfinished one follows, a finding, a question, an alert, a run.
	old := at.Add(-300 * time.Hour)
	need := l.item("needed", old, func(d *domain.Dossier) { set(domain.DossierRunning, domain.WaitNone)(d); d.TaskType = "requirement" })
	w := l.run("needed-work", need, domain.RunWorker, domain.RunSucceeded, "spare", old)
	l.link(need, &w.ID, "needed-plan", domain.ArtifactPlan, old)
	l.confirm(l.deliver(need, w.ID, old.Add(11*time.Minute)), old.Add(time.Hour))
	l.item("follows", at, set(domain.DossierOpen, domain.WaitNone, "needed", "failed"))
	l.item("dropped", old, set(domain.DossierCancelled, domain.WaitNone))
	l.item("orphan", at, set(domain.DossierOpen, domain.WaitDeps, "dropped"))
	found := l.landed("found", old)
	l.finding(found, l.run("found-late", found, domain.RunAuditor, domain.RunSucceeded, "fake", old.Add(2*time.Hour)).ID, domain.FindingOpen, old.Add(3*time.Hour))
	passed := l.landed("passed-on", old)
	l.finding(passed, l.run("passed-late", passed, domain.RunAuditor, domain.RunSucceeded, "fake", old.Add(2*time.Hour)).ID, domain.FindingAcknowledged, old.Add(3*time.Hour))
	l.landed("changed-below", old)
	l.alert("alert-below", domain.AlertUpstreamChanged, at, "changed-below")
	l.landed("asked", old)
	l.ask("asked-still", "still", domain.AskTimedOut, []domain.ID{"asked"}, old)
	l.ask("asked-settled", "settled", domain.AskTimedOut, []domain.ID{"asked"}, old)
	l.ask("asked-settled-again", "settled", domain.AskAnswered, []domain.ID{"asked"}, old.Add(2*time.Hour))
	l.ask("work-request", domain.AboutWorkRequest.Key("asked"), domain.AskOpen, []domain.ID{"asked"}, at)
	l.ask("ask-running", "", domain.AskOpen, []domain.ID{"running"}, at)
	sampled := l.landed("sampled", old)
	l.run("sampled-again", sampled, domain.RunAuditor, "", "fake", at)
	l.relayed(l.landed("just-now", at.Add(-time.Hour)), at)

	// A repository item whose confirmed dependency has not merged, so it still holds.
	repo := domain.Repository{ID: "repo", Root: filepath.Join(l.t.TempDir(), "repo"), Rev: 1, RegisteredAt: old}
	check(l.t, l.tx.InsertRepository(ctx, repo, l.event(domain.EventRepoRegistered, domain.EntityRepository, repo.ID, "", old)))
	inRepo := func(change func(*domain.Dossier)) func(*domain.Dossier) {
		return func(d *domain.Dossier) {
			change(d)
			d.RepoTargets = []domain.RepoTarget{{RepoID: "repo", PathsHint: []string{"**"}}}
		}
	}
	unmerged := func(id domain.ID, owner domain.ID, deps ...domain.ID) {
		d := l.item(id, old, func(d *domain.Dossier) {
			inRepo(set(domain.DossierRunning, domain.WaitNone, deps...))(d)
			d.MergeAfter, d.Owner = deps, owner
		})
		w := l.run(id+"-work", d, domain.RunWorker, domain.RunSucceeded, "fake", old)
		l.confirm(l.deliver(d, w.ID, old.Add(11*time.Minute)), old.Add(time.Hour))
	}
	unmerged("unmerged-first", "bob")
	unmerged("unmerged", "bob", "unmerged-first")
	l.item("held", at, inRepo(func(d *domain.Dossier) {
		set(domain.DossierOpen, domain.WaitDeps, "unmerged")(d)
		d.MergeAfter = []domain.ID{"unmerged"}
	}))

	// One that came back after it had landed.
	d = l.landed("reopened", old)
	before = d
	d.State, d.ConfirmedAt, d.ConfirmBasis, d.LastEventAt = domain.DossierRunning, nil, nil, at
	d.Intent.Rev++
	d = l.move(before, d, domain.EventDossierReopened, at)
	l.run("reopened-work", d, domain.RunWorker, "", "fake", at.Add(time.Minute))
}
