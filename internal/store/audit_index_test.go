package store

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// auditPlan runs EXPLAIN QUERY PLAN for the exact SQL Audit() builds for filter, against a freshly
// migrated SQLite ledger, and returns its plan detail text.
func auditPlan(t *testing.T, filter AuditFilter) string {
	t.Helper()
	ledger := openTestLedger(t, filepath.Join(t.TempDir(), "audit-plan.sqlite"))
	query, args := auditQuery(filter, false)
	rows, err := ledger.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	must(t, err)
	defer rows.Close()

	var plan strings.Builder
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		must(t, rows.Scan(&id, &parent, &notUsed, &detail))
		plan.WriteString(detail)
		plan.WriteByte('\n')
	}
	must(t, rows.Err())
	return plan.String()
}

// TestAuditKindFilterUsesIndex pins retiredNodes' and every other kind-only Audit() caller
// (DeliveryRuns, inbox/delivery, coord/decision, scheduler sweeps) to the audit_kind index
// (migrations/0027): on the 66k-row production ledger this read was a full `SCAN audit_events`
// run on every lease pull across every polling node slot and every sweep.
func TestAuditKindFilterUsesIndex(t *testing.T) {
	plan := auditPlan(t, AuditFilter{Kinds: []domain.EventKind{domain.EventNodeRetired}})
	if strings.Contains(plan, "SCAN audit_events") {
		t.Fatalf("kind-only Audit() filter falls back to a full table scan:\n%s", plan)
	}
}

// TestAuditDossierKindFilterUsesIndex pins the dossier_id+kind Audit() callers
// (DeliveryRuns, DeliveryProgress, scheduler.go) to the audit_dossier_kind index (migrations/0027).
func TestAuditDossierKindFilterUsesIndex(t *testing.T) {
	id := domain.ID("dossier-1")
	plan := auditPlan(t, AuditFilter{DossierID: &id, Kinds: []domain.EventKind{domain.EventRunLeased}})
	if strings.Contains(plan, "SCAN audit_events") {
		t.Fatalf("dossier_id+kind Audit() filter falls back to a full table scan:\n%s", plan)
	}
}

func TestAuditWindowUsesTimeIndexForCommonEvents(t *testing.T) {
	for _, filter := range []AuditFilter{
		{Kinds: []domain.EventKind{domain.EventProbeRecorded}, Window: domain.TimeRange{From: time.Unix(100, 0), To: time.Unix(200, 0)}},
		{Kinds: []domain.EventKind{domain.EventRunCompleted}, At: []int64{100, 200}},
	} {
		if plan := auditPlan(t, filter); !strings.Contains(plan, "audit_window (at") {
			t.Fatalf("expected indexed time lookup, got:\n%s", plan)
		}
	}
}

// TestAuditEntityFilterUsesIndex pins the look-up of the evidence of a few entities among the events
// of every item that ever was, which the brief and the inbox make on each read.
func TestAuditEntityFilterUsesIndex(t *testing.T) {
	plan := auditPlan(t, AuditFilter{EntityIDs: []domain.ID{"ask-1", "finding-1"}, Kinds: []domain.EventKind{domain.EventAskOpened, domain.EventFindingOpened}})
	if !strings.Contains(plan, "audit_entity (entity_id=? AND kind=?)") {
		t.Fatalf("expected an indexed entity look-up, got:\n%s", plan)
	}
}
