package dispatch

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// TestSessionGoesOn: one rule for both roles says when a round goes on in the session of the round
// before. A new session keeps the predecessor, and so its directory (SPEC §8.7).
func TestSessionGoesOn(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name       string
		change     func(prev *domain.Run)
		size       int64 // 0: not reported
		ends       string
		says       string
		goesOn     bool
		workerOnly bool
	}{
		{name: "delivered", size: 200_000, goesOn: true},
		{name: "stopped", size: 1, ends: "failure", says: "which flag?", goesOn: true},
		{name: "out of quota", size: 1, ends: "quota", goesOn: true},
		{name: "just in time", size: 1, change: func(r *domain.Run) { r.EndedAt = new(now.Add(time.Second - time.Hour)) }, goesOn: true},
		{name: "model changed", size: 1, change: func(r *domain.Run) { r.Model = new("codex-high") }},
		{name: "runtime changed", size: 1, change: func(r *domain.Run) { r.Runtime = "claude" }},
		{name: "too large", size: 200_001},
		{name: "too old", size: 1, change: func(r *domain.Run) { r.EndedAt = new(now.Add(-time.Hour)) }},
		{name: "size unknown"},
		{name: "silence", size: 1, ends: "environment", says: domain.RunSilentPrefix + ": quiet", workerOnly: true},
		{name: "silence over limit", size: 200_001, ends: "environment", says: domain.RunSilentPrefix + ": quiet"},
		{name: "refusal", size: 1, ends: "refused"},
	} {
		for _, role := range []domain.RunRole{domain.RunWorker, domain.RunReviewer} {
			t.Run(tc.name+"/"+string(role), func(t *testing.T) {
				tx, d, node, _ := seedBasicFixture(now)
				done := domain.RunSucceeded
				prev := domain.Run{ID: "prev", DossierID: &d.ID, NodeID: node.ID, Role: role, Runtime: "codex", Model: new("codex-mid"),
					IntentRev: d.Intent.Rev, SessionID: "session", QueuedAt: now.Add(-2 * time.Hour), EndedAt: &now, Outcome: &done, ErrorClass: tc.ends}
				if tc.change != nil {
					tc.change(&prev)
				}
				tx.runs[prev.ID] = prev
				tx.endsWith(prev, tc.size)
				end := &tx.audit[len(tx.audit)-1].Detail
				if tc.size == 0 {
					end.Changes = nil
				}
				if tc.says != "" {
					raw, _ := json.Marshal(tc.says)
					end.Changes = append(end.Changes, domain.FieldChange{Field: domain.ReceiptErrorMessageField, After: raw})
				}
				leased := domain.Run{ID: "next", DossierID: &d.ID, NodeID: node.ID, Role: role, Runtime: "codex", Model: new("codex-mid"), IntentRev: d.Intent.Rev, ResumeRunID: prev.ID}
				if err := continueSession(t.Context(), tx, d, prev, &leased, now); err != nil {
					t.Fatal(err)
				}
				want := tc.goesOn || tc.workerOnly && role == domain.RunWorker
				if goesOn := leased.SessionID == "session"; goesOn != want || !goesOn && leased.SessionID != "" {
					t.Fatalf("session = %q, want it to go on: %v", leased.SessionID, want)
				}
				if says := leased.ResumeBriefDelta; (says != "") != (want && role == domain.RunWorker) || says != "" && !strings.Contains(says, tc.says) {
					t.Fatalf("delta = %q", says)
				}
				if kept, err := predecessor(t.Context(), tx, d, role, []domain.Run{prev}, nil); err != nil || kept == nil {
					t.Fatalf("predecessor = %v, %v; want the same directory", kept, err)
				}
			})
		}
	}
}

// TestFreshEyesStartNew: whatever needs fresh eyes names no predecessor, and a review never goes on
// from a run that had them.
func TestFreshEyesStartNew(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	const sample = string(domain.TriggerRandomSample)
	for _, tc := range []struct {
		name string
		req  EnqueueRequest
		prev func(*domain.Run)
		goes bool
	}{
		{name: "second review", req: EnqueueRequest{Role: domain.RunReviewer}, goes: true},
		{name: "review after the goal changed", req: EnqueueRequest{Role: domain.RunReviewer}, prev: func(r *domain.Run) { r.IntentRev-- }},
		{name: "review after a blind check", req: EnqueueRequest{Role: domain.RunReviewer}, prev: func(r *domain.Run) { r.TriggerKind = sample }},
		{name: "blind check", req: EnqueueRequest{Role: domain.RunReviewer, TriggerKind: sample}},
		{name: "audit", req: EnqueueRequest{Role: domain.RunAuditor}},
		{name: "shadow run", req: EnqueueRequest{Role: domain.RunWorker, ShadowProposalID: new(domain.ID("proposal"))}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newChoiceFleet(t)
			f.review("run-1")
			delete(f.tx.runs, "run-1")
			d := f.tx.dossiers["item-run-1"]
			if tc.req.TriggerKind == sample {
				d.State = domain.DossierConfirmed
				repo := domain.Repository{ID: d.RepoTargets[0].RepoID}
				f.tx.repos[repo.ID] = repo
			}
			d.Intent.Rev++
			d.Delivery.IntentRev = d.Intent.Rev
			f.tx.dossiers[d.ID] = d
			f.ended("prev", d.ID, "bob", "claude")
			prev := f.tx.runs["prev"]
			prev.Role, prev.IntentRev, prev.QueuedAt = tc.req.Role, d.Intent.Rev, f.now
			if tc.prev != nil {
				tc.prev(&prev)
			}
			f.tx.runs[prev.ID] = prev
			tc.req.DossierID, tc.req.Now = d.ID, now.AddDate(1, 0, 0)
			res, err := f.s.Enqueue(t.Context(), f.tx, tc.req)
			if err != nil || !res.Queued {
				t.Fatalf("Enqueue = %+v, %v", res, err)
			}
			if kind := res.Run.Classified().Kind; res.Run.Kind != kind {
				t.Fatalf("queued run has kind %q, want %q", res.Run.Kind, kind)
			}
			if (res.Run.ResumeRunID == prev.ID) != tc.goes || (res.Run.ResumeNodeID == "bob") != tc.goes || res.Run.SessionID != "" {
				t.Fatalf("queued run = %+v, want a predecessor: %v", res.Run, tc.goes)
			}
		})
	}
}
