package kernel

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestBoardPipelineCancelledRunIsSkipped(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ended := at.Add(time.Hour)
	run := func(id domain.ID, role domain.RunRole, start time.Time, o domain.RunOutcome) domain.Run {
		return domain.Run{ID: id, Role: role, StartedAt: start, EndedAt: &ended, Outcome: &o}
	}
	for _, tc := range []struct {
		name string
		runs []domain.Run
		want domain.PipelineStatus
	}{
		{"cancelled", []domain.Run{run("a1", domain.RunAuditor, at, domain.RunCancelled)}, domain.PipelineSkipped},
		{"failed", []domain.Run{run("a1", domain.RunAuditor, at, domain.RunFailed)}, domain.PipelineFailed},
		{"lease lost", []domain.Run{run("a1", domain.RunAuditor, at, domain.RunLeaseLost)}, domain.PipelineFailed},
		{"later run wins", []domain.Run{run("a1", domain.RunAuditor, at, domain.RunCancelled), run("a2", domain.RunAuditor, at.Add(time.Minute), domain.RunSucceeded)}, domain.PipelinePassed},
	} {
		if got := auditStep(&dossierFacts{runs: tc.runs}).Status; got != tc.want {
			t.Errorf("%s: audit %s, want %s", tc.name, got, tc.want)
		}
	}
	w := []domain.Run{run("w1", domain.RunWorker, at, domain.RunCancelled)}
	if got := workStep(domain.DossierOpen, &dossierFacts{runs: w}).Status; got != domain.PipelineSkipped {
		t.Errorf("work: %s, want skipped", got)
	}
}
