package testutil

import (
	"context"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/store"
)

// QuietAudit is the audit engine without its draws of auditor runs. They depend on a hash of the
// item ID, so a test that leases runs in order would meet them by chance.
type QuietAudit struct{ audit.Engine }

func (QuietAudit) SelectTriggers(context.Context, store.Reader, time.Time) ([]audit.AuditTrigger, error) {
	return nil, nil
}
