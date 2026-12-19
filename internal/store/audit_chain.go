package store

import (
	"context"
	"fmt"

	"github.com/teuet/teuet/internal/domain"
)

// AuditChainReport is the result of replaying a ledger's audit-chain invariants (`teuet ledger
// verify`; SPEC §1.3 K3, K6, §11.2). HighWaterMark is the greatest outbox cursor observed, 0 for
// an empty ledger.
type AuditChainReport struct {
	HighWaterMark int64
}

const auditChainPage = 2000

// VerifyAuditChain replays the outbox and per-dossier revision sequences a healthy ledger
// preserves and reports the first broken invariant, or the ledger's audit high-water mark when
// every invariant holds:
//   - PruneOutbox only ever drops a contiguous prefix (SPEC §11.2), so the outbox cursors
//     remaining at any time form a gapless, strictly increasing-by-one tail.
//   - Each dossier's recorded revisions (K6's base_rev, written one per audit row; §1.3) are
//     contiguous starting at 1, with no gap or repeat.
func VerifyAuditChain(ctx context.Context, r Reader) (AuditChainReport, error) {
	var report AuditChainReport
	for after := int64(0); ; {
		rows, err := r.Outbox(ctx, after, auditChainPage)
		if err != nil {
			return report, fmt.Errorf("replay outbox: %w", err)
		}
		for _, row := range rows {
			if report.HighWaterMark != 0 && row.Cursor != report.HighWaterMark+1 {
				return report, fmt.Errorf("audit chain broken: outbox cursor %d does not follow %d", row.Cursor, report.HighWaterMark)
			}
			report.HighWaterMark = row.Cursor
		}
		if len(rows) < auditChainPage {
			break
		}
		after = report.HighWaterMark
	}

	audit, err := r.Audit(ctx, AuditFilter{})
	if err != nil {
		return report, fmt.Errorf("replay audit log: %w", err)
	}
	last := map[domain.ID]domain.Revision{}
	for _, row := range audit {
		if row.DossierID == nil || row.DossierRev == nil {
			continue
		}
		id := *row.DossierID
		want := last[id] + 1
		if *row.DossierRev != want {
			return report, fmt.Errorf("audit chain broken: dossier %s revision %d is not contiguous after %d", id, *row.DossierRev, last[id])
		}
		last[id] = *row.DossierRev
	}
	return report, nil
}
