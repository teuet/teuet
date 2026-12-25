package kernel

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func changes(row domain.AuditRow) map[string]domain.FieldChange {
	out := map[string]domain.FieldChange{}
	for _, ch := range row.Detail.Changes {
		out[ch.Field] = ch
	}
	return out
}

func TestAttemptEventsHoldOnlyWhatChanged(t *testing.T) {
	f := newFixture(t)
	c := command{s: f.svc.(*service), ctx: t.Context(), tx: &f.db.tx, actor: owner, at: f.clock.at}
	d := unwrap(f.svc.CreateDossier(t.Context(), owner, f.draft()))(t)
	var hash domain.Hash
	for i := range 6 {
		hash = domain.Hash(strings.Repeat(string(rune('a'+i)), 64))
		d = unwrap(c.appendAttempt(d, domain.Attempt{Approach: strings.Repeat("Changed: x. ", 100), ArtifactHashes: []domain.Hash{hash},
			Verification: domain.Verification{Result: domain.VerificationInconclusive}}, "worker_succeeded"))(t)
	}
	d = unwrap(c.refreshAttemptVerifications(d, []domain.ProbeResult{{ID: "probe", CheckID: domain.ScopedCheckID, IntentRev: d.Intent.Rev,
		DeliverySHA256: hash, Result: domain.VerificationFail}}, "probe_recorded"))(t)
	rows := unwrap(c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventAttemptRecorded}}))(t)
	equal(t, "events", len(rows), 7)
	total := 0
	for i, row := range rows {
		total += len(unwrap(json.Marshal(row.Detail))(t))
		var got []domain.Attempt
		check(t, json.Unmarshal(changes(row)["attempts"].After, &got))
		equal(t, "attempts of the event", len(got), 1)
		equal(t, "number", got[0].AttemptNo, min(i+1, 6))
		if i == 6 {
			equal(t, "verification", got[0].Verification.Result, domain.VerificationFail)
		}
	}
	equal(t, "attempts of the item", len(d.Attempts), 6)
	t.Logf("attempt.recorded: %d events, %d bytes each on average", len(rows), total/len(rows))
}

func TestRetitledEventHoldsOnlyTheTitle(t *testing.T) {
	f := newFixture(t)
	d := unwrap(f.svc.CreateDossier(t.Context(), owner, f.draft()))(t)
	unwrap(f.svc.RetitleDossier(t.Context(), owner, d.ID, "Short"))(t)
	rows := unwrap(f.svc.Audit(t.Context(), store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDossierRetitled}}))(t)
	equal(t, "events", len(rows), 1)
	t.Logf("dossier.retitled: %d bytes", len(unwrap(json.Marshal(rows[0].Detail))(t)))
	got := changes(rows[0])
	equal(t, "title", string(got["title"].After), `"Short"`)
	equal(t, "changes", len(got), 1)
}

func TestManualLeaseRenewalIsAudited(t *testing.T) {
	f := newRuleFixture(t)
	ctx := f.superviseWith(f.l3.ID, domain.L3Manual, "fake")
	events := func() int {
		return len(unwrap(f.svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventHostL3Leased}}))(t))
	}
	before := events()
	f.clock.at = f.clock.at.Add(time.Minute)
	lease := unwrap(f.svc.RenewL3(ctx, f.l3))(t)
	equal(t, "events", events(), before+1)
	equal(t, "lease reaches further", lease.ExpiresAt.After(f.clock.at), true)
	check(t, f.db.View(ctx, func(r store.Reader) error {
		row, err := r.HostedL3Lease(ctx, f.l3.ID)
		equal(t, "stored expiry", row.ExpiresAt, lease.ExpiresAt)
		equal(t, "stored renewal", row.UpdatedAt, f.clock.at)
		return err
	}))
}

func TestLeasedBriefComesFromTheArtifact(t *testing.T) {
	f := newRuleFixture(t)
	f.svc.(*service).cfg.CAS = unwrap(cas.NewLocal(cas.LocalConfig{Root: t.TempDir()}))(t)
	session := f.superviseWith(f.l3.ID, domain.L3Manual, "fake")
	f.probe("other", "")
	rule := f.addReviewerRule(session, f.l3, "missed twice")
	lease := f.pullLease()
	equal(t, "review of the rule", lease.Run.RuleReview(), rule.ID)
	equal(t, "brief names the rule", strings.Contains(lease.Brief, rule.Text), true)
	rows := unwrap(f.svc.Audit(t.Context(), store.AuditFilter{EntityID: &lease.Run.ID, Kinds: []domain.EventKind{domain.EventRunQueued}}))(t)
	equal(t, "changes of the queued event", len(rows[0].Detail.Changes), 0)
	_, body, err := f.svc.ArtifactContent(t.Context(), rows[0].Detail.ArtifactHashes[0])
	check(t, err)
	equal(t, "artifact holds the brief", strings.HasSuffix(lease.Brief, string(body)), true)
}

func TestHostedLeaseRenewalWritesNoEvent(t *testing.T) {
	f := newHostL3Fixture(t)
	node := f.registerNode("node-a")
	first := unwrap(f.requestHostL3(node.ID, owner.ID))(t)
	events := func() int {
		return len(unwrap(f.svc.Audit(t.Context(), store.AuditFilter{Kinds: []domain.EventKind{domain.EventHostL3Leased}}))(t))
	}
	before := events()
	f.clock.at = f.clock.at.Add(time.Minute)
	second := unwrap(f.requestHostL3(node.ID, owner.ID))(t)
	equal(t, "same epoch", second.Epoch, first.Epoch)
	equal(t, "new expiry", second.ExpiresAt, first.ExpiresAt.Add(time.Minute))
	equal(t, "events", events(), before)
}

func TestAuditBriefIsTheSameAfterQuotaFailover(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ledger.sqlite")
	f := newRuleFixtureAt(t, path)
	objects := unwrap(cas.NewLocal(cas.LocalConfig{Root: t.TempDir()}))(t)
	f.svc.(*service).cfg.CAS = objects

	d := f.createItem("Keep the parser's diagnostic messages consistent across input formats")
	check(t, f.db.Update(ctx, func(tx store.Tx) error {
		c := command{s: f.svc.(*service), ctx: ctx, tx: tx, actor: l0, at: f.clock.at}
		for _, approach := range []string{
			"Normalize diagnostics at the parser boundary.",
			"Keep source positions while normalizing diagnostic codes.",
			"Use the existing location formatter for errors spanning multiple lines.",
			"Preserve the source excerpt in the compact output format.",
		} {
			var err error
			d, err = c.appendAttempt(d, domain.Attempt{
				Approach: approach, CountsAgainstBudget: true,
				Verification: domain.Verification{Result: domain.VerificationFail},
			}, "review_rejected")
			if err != nil {
				return err
			}
		}
		art := domain.Artifact{
			SHA256: domain.SHA256Hex([]byte("delivery-" + string(d.ID))), Type: domain.ArtifactCommit,
			SchemaVer: 1, CASRef: "cas://delivery-" + string(d.ID), Size: 16, RetentionClass: "standard",
			SecretScan: domain.ScanClean,
		}
		if err := tx.InsertArtifact(ctx, art, c.event(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(art.SHA256), &d.ID)); err != nil {
			return err
		}
		prevRev := d.Rev
		d.Rev++
		d.State = domain.DossierDelivered
		d.Delivery = &domain.Delivery{ArtifactSHA256: art.SHA256, IntentRev: d.Intent.Rev, DeliveredAt: f.clock.at}
		ev := c.event(domain.EventDossierStateChanged, domain.EntityDossier, d.ID, &d.ID)
		ev.DossierRev = &d.Rev
		return tx.UpdateDossier(ctx, prevRev, d, ev)
	}))
	check(t, f.svc.Sweep(ctx))
	pullAuditor := func(node domain.Principal) PullLeaseResult {
		t.Helper()
		for range 8 {
			got := unwrap(f.svc.PullLease(ctx, node, PullLeaseRequest{NodeID: node.ID}))(t)
			if !got.Leased || got.Run.Role == domain.RunAuditor {
				return got
			}
		}
		t.Fatal("auditor never reached the front of the queue")
		return PullLeaseResult{}
	}
	first := pullAuditor(f.node)
	if !first.Leased || !strings.Contains(first.Brief, d.Intent.Goal) {
		t.Fatalf("first audit lease = %+v", first)
	}
	queued := unwrap(f.svc.Audit(ctx, store.AuditFilter{EntityID: &first.Run.ID, Kinds: []domain.EventKind{domain.EventRunQueued}}))(t)
	equal(t, "queued events", len(queued), 1)
	equal(t, "brief hashes", len(queued[0].Detail.ArtifactHashes), 1)
	hash := queued[0].Detail.ArtifactHashes[0]
	_, body, err := f.svc.ArtifactContent(ctx, hash)
	check(t, err)
	reportLedgerDetailSizes(t, f, path, d, queued[0], string(body))

	other := domain.Principal{Kind: domain.PrincipalNode, ID: "node-b"}
	unwrap(f.svc.RegisterNode(ctx, f.owner, RegisterNodeRequest{
		ID: other.ID, Owner: f.owner.ID, TokenHash: domain.SHA256Hex([]byte("second-node-token")),
		AcceptFrom: []domain.ID{f.owner.ID}, Runtimes: []string{"other"},
	}))(t)
	unwrap(f.svc.ReportProbe(ctx, other, ReportProbeRequest{
		PoolID: "pool-b", NodeID: other.ID, Runtime: "other", Vendor: "other", OK: true,
		ModelCapabilities: []domain.ModelCapability{{Name: "strong", Tier: domain.TierStrong}},
	}))(t)
	unwrap(f.svc.RecordReceipt(ctx, f.node, RunReceipt{
		RunID: first.Run.ID, LeaseEpoch: first.Run.LeaseEpoch, Outcome: domain.RunFailed,
		ErrorClass: "quota", RetryAt: ptr(f.clock.at.Add(time.Hour)),
	}))(t)
	f.clock.at = f.clock.at.Add(time.Minute)
	second := pullAuditor(other)
	if !second.Leased || second.Run.FailoverFrom == nil || *second.Run.FailoverFrom != first.Run.ID {
		t.Fatalf("replacement audit lease = %+v", second)
	}
	equal(t, "same brief", second.Brief, first.Brief)
	equal(t, "same trigger", second.Run.TriggerKind, first.Run.TriggerKind)
	failover := unwrap(f.svc.Audit(ctx, store.AuditFilter{EntityID: &second.Run.ID, Kinds: []domain.EventKind{domain.EventRunFailover}}))(t)
	equal(t, "failover events", len(failover), 1)
	equal(t, "failover brief hashes", len(failover[0].Detail.ArtifactHashes), 1)
	equal(t, "same brief hash", failover[0].Detail.ArtifactHashes[0], hash)
}

// Use the stored detail lengths and reconstruct the former JSON fields from the same facts.
func reportLedgerDetailSizes(t *testing.T, f *ruleTestFixture, path string, d domain.Dossier, queued domain.AuditRow, brief string) {
	t.Helper()
	ctx := t.Context()
	sqlite := unwrap(sql.Open("sqlite", path))(t)
	t.Cleanup(func() { check(t, sqlite.Close()) })
	detailBytes := func(id domain.ID) int {
		var n int
		check(t, sqlite.QueryRowContext(ctx, "SELECT length(CAST(detail_json AS BLOB)) FROM audit_events WHERE event_id = ?", id).Scan(&n))
		return n
	}
	attempts := unwrap(f.svc.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventAttemptRecorded}}))(t)
	var before, after int
	for i, row := range attempts {
		legacy := row.Detail
		legacy.Changes = slices.Clone(legacy.Changes)
		for j, change := range legacy.Changes {
			if change.Field == "attempts" {
				legacy.Changes[j].Before = unwrap(json.Marshal(append([]domain.Attempt{}, d.Attempts[:i]...)))(t)
				legacy.Changes[j].After = unwrap(json.Marshal(d.Attempts[:i+1]))(t)
			}
		}
		before += len(unwrap(json.Marshal(legacy))(t))
		after += detailBytes(row.EventID)
	}
	t.Logf("attempt.recorded (%d events), mean detail bytes: %.1f before, %.1f after",
		len(attempts), float64(before)/float64(len(attempts)), float64(after)/float64(len(attempts)))

	registration := unwrap(f.svc.Audit(ctx, store.AuditFilter{
		EntityID: ptr(domain.ID(queued.Detail.ArtifactHashes[0])), Kinds: []domain.EventKind{domain.EventArtifactRecorded},
	}))(t)
	equal(t, "artifact registration count", len(registration), 1)
	before = len(unwrap(json.Marshal(domain.EventDetail{
		Changes: []domain.FieldChange{{Field: "brief", After: unwrap(json.Marshal(brief))(t)}},
	}))(t))
	queueBytes, artifactBytes := detailBytes(queued.EventID), detailBytes(registration[0].EventID)
	t.Logf("run.queued detail bytes: %d before, %d after, plus %d for artifact.recorded (%d total)",
		before, queueBytes, artifactBytes, queueBytes+artifactBytes)
}
