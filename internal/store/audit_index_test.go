package store

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// auditPlan runs EXPLAIN QUERY PLAN for the exact SQL Audit() builds for filter, against a freshly
// migrated SQLite ledger, and returns its plan detail text.
func auditPlan(t *testing.T, filter AuditFilter) string {
	t.Helper()
	ledger := openTestLedger(t, filepath.Join(t.TempDir(), "audit-plan.sqlite"))
	query, args := auditQuery(ledgerSQL{dialect: sqliteDialect}, filter)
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
