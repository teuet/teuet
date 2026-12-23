package kernel

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestBoardPipelineAuditFlagged(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ended := at.Add(time.Hour)
	failed := domain.RunFailed
	auditor := func(outcome *domain.RunOutcome) []domain.Run {
		return []domain.Run{{ID: "a1", Role: domain.RunAuditor, QueuedAt: at, EndedAt: &ended, Outcome: outcome}}
	}
	finding := func(s domain.FindingState) domain.AuditFinding {
		return domain.AuditFinding{AuditorRunID: "a1", State: s, Severity: domain.SeverityP0}
	}
	for _, tc := range []struct {
		name     string
		runs     []domain.Run
		findings []domain.AuditFinding
		want     domain.PipelineStatus
		tally    map[domain.FindingState]int
	}{
		{"failed run without findings", auditor(&failed), nil, domain.PipelineFailed, nil},
		{"failed run that raised findings", auditor(&failed), []domain.AuditFinding{finding(domain.FindingActed), finding(domain.FindingDismissed)},
			domain.PipelineFlagged, map[domain.FindingState]int{domain.FindingActed: 1, domain.FindingDismissed: 1}},
		{"open P0 finding still waits on the owner", auditor(&failed), []domain.AuditFinding{finding(domain.FindingOpen)},
			domain.PipelineWaitingHuman, map[domain.FindingState]int{domain.FindingOpen: 1}},
	} {
		st := auditStep(&dossierFacts{runs: tc.runs, findings: tc.findings})
		if st.Status != tc.want || len(st.Findings) != len(tc.tally) {
			t.Errorf("%s: %s %v, want %s %v", tc.name, st.Status, st.Findings, tc.want, tc.tally)
		}
		for k, n := range tc.tally {
			if st.Findings[k] != n {
				t.Errorf("%s: findings[%s] = %d, want %d", tc.name, k, st.Findings[k], n)
			}
		}
	}
}
