package dispatch

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

// recordMergeBase appends the audit row a committed merge side effect carries once it
// records the pre-publish target tip it was built on (see MergeBaseOIDField).
func recordMergeBase(tx *fakeTx, dossierID domain.ID, base string) {
	raw, _ := json.Marshal(base)
	tx.audit = append(tx.audit, domain.AuditRow{
		Kind: domain.EventSideEffectCommitted, EntityID: "merge-op", DossierID: &dossierID,
		Detail: domain.EventDetail{Changes: []domain.FieldChange{{Field: MergeBaseOIDField, After: raw}}},
	})
}

// verifierBaseRef extracts base_ref from a rendered verifier lease brief.
func verifierBaseRef(t *testing.T, brief string) string {
	t.Helper()
	var payload struct {
		BaseRef string `json:"base_ref"`
	}
	if err := json.Unmarshal([]byte(brief), &payload); err != nil {
		t.Fatalf("verifier brief is not JSON: %v\n%s", err, brief)
	}
	return payload.BaseRef
}

// TestRenderLeaseBriefPostMergeVerifierCarriesMergeBase covers renderLeaseBrief post-merge
// (published is non-empty, so beforeMerge is false): the verifier brief's base_ref must be
// the pre-publish target tip recorded on the dossier's committed merge side effect, since the
// protected ref itself has already moved to (or past) the delivery by then.
func TestRenderLeaseBriefPostMergeVerifierCarriesMergeBase(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	tx, d, _, _, run := queueDeliveredRun(t, now, domain.RunVerifier)
	base := strings.Repeat("b", 40)
	recordMergeBase(tx, d.ID, base)

	brief, err := (&scheduler{}).renderLeaseBrief(context.Background(), tx, &d, run, nil,
		map[domain.ID]string{"repo-1": "refs/heads/release"}, nil)
	if err != nil {
		t.Fatalf("renderLeaseBrief: %v", err)
	}
	if got := verifierBaseRef(t, brief); got != base {
		t.Fatalf("base_ref = %q, want %q (brief: %s)", got, base, brief)
	}
}

// TestRenderLeaseBriefPostMergeVerifierOmitsBaseWhenUnrecorded covers the same post-merge
// path when no merge has recorded a base yet: base_ref must stay empty, never a guess.
func TestRenderLeaseBriefPostMergeVerifierOmitsBaseWhenUnrecorded(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	tx, d, _, _, run := queueDeliveredRun(t, now, domain.RunVerifier)

	brief, err := (&scheduler{}).renderLeaseBrief(context.Background(), tx, &d, run, nil,
		map[domain.ID]string{"repo-1": "refs/heads/release"}, nil)
	if err != nil {
		t.Fatalf("renderLeaseBrief: %v", err)
	}
	if got := verifierBaseRef(t, brief); got != "" {
		t.Fatalf("base_ref = %q, want empty (brief: %s)", got, brief)
	}
}

// TestVerifyFailOnBaseMultiCommitDeliveryUsesRecordedBase covers the end-to-end bug: a
// multi-commit delivery replayed onto the target so HEAD is the tail of several commits, the
// middle one of which already carries the fix. Guessing HEAD^1 as the base (the old behavior)
// would use that already-fixed commit, pass the probe on "base", and falsely report no
// regression. Using the recorded pre-publish tip instead correctly fails on base and passes
// on delivery.
func TestVerifyFailOnBaseMultiCommitDeliveryUsesRecordedBase(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	tx, d, _, _, run := queueDeliveredRun(t, now, domain.RunVerifier)

	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		out, err := merge.RunGit(t.Context(), repo, args...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out)
	}
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, path), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(message string) string {
		git("add", "-A")
		git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", message)
		return git("rev-parse", "HEAD")
	}
	git("init", "-b", "main")
	write("README.md", "base\n")
	base := commit("base")
	write("fixed.txt", "fixed\n")
	commit("adds the fix") // the delivery's first commit; HEAD^1 of the final tip
	write("note.txt", "note\n")
	commit("delivery tail") // the delivery's second commit; HEAD

	recordMergeBase(tx, d.ID, base)
	brief, err := (&scheduler{}).renderLeaseBrief(context.Background(), tx, &d, run, nil,
		map[domain.ID]string{"repo-1": "refs/heads/release"}, nil)
	if err != nil {
		t.Fatalf("renderLeaseBrief: %v", err)
	}
	recordedBase := verifierBaseRef(t, brief)
	if recordedBase != base {
		t.Fatalf("base_ref = %q, want recorded base %q (brief: %s)", recordedBase, base, brief)
	}

	casRoot := t.TempDir()
	probe := domain.Check{Kind: domain.CheckProbe, Required: true, Spec: `test -f fixed.txt`, FailOnBase: true}

	result, err := plugin.NewCommandVerifier(casRoot).Verify(t.Context(), plugin.VerifyRequest{
		Check: probe, Worktree: repo, BaseOID: recordedBase,
	})
	if err != nil || result.Result != domain.VerificationPass {
		t.Fatalf("verify with recorded base: result %+v, error %v", result, err)
	}

	// Sanity check: guessing HEAD^1 (the old, buggy behavior this fix removes) would have
	// used the already-fixed middle commit and reported a false non-regression.
	guessedBase := git("rev-parse", "HEAD^1")
	if guessedBase == base {
		t.Fatalf("test fixture is not a multi-commit delivery: HEAD^1 == recorded base")
	}
	guessResult, err := plugin.NewCommandVerifier(casRoot).Verify(t.Context(), plugin.VerifyRequest{
		Check: probe, Worktree: repo, BaseOID: guessedBase,
	})
	if err != nil || guessResult.Result != domain.VerificationFail {
		t.Fatalf("sanity check on guessed base: result %+v, error %v, want Fail", guessResult, err)
	}
}
