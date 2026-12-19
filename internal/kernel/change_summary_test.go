package kernel

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
)

// TestApproachCloseoutParsedIntoFields verifies Requirement 1:
// the kernel parses structured one-sentence closeout lines (Changed, Decision, Evidence, Risk)
// from the attempt's approach text into DossierView.Change.Closeout, leaving missing fields
// absent (omitted from JSON) and never inventing fields for unstructured or unreported text.
func TestApproachCloseoutParsedIntoFields(t *testing.T) {
	t.Run("all four structured fields parsed from worker receipt", func(t *testing.T) {
		ff := newFleetFixture(t)
		ctx := ff.t.Context()
		draft := ff.draft()
		draft.Weight = domain.WeightLight
		d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
		check(t, ff.svc.Sweep(ctx))
		worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)

		commit := artifact(domain.ArtifactCommit, "closeout-full-work")
		req := receipt(*worker.Run, commit)
		req.Approach = strings.Join([]string{
			"Changed: Added structured delivery change summaries to dossier detail.",
			"Decision: Computed summaries in L0 from receipt numstat instead of running git in L0.",
			"Evidence: TestApproachCloseoutParsedIntoFields, TestDeliveryChangeSummaryGroupsByComponent.",
			"Risk: none",
		}, "\n")
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)

		view := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
		if view.Change == nil || view.Change.Closeout == nil {
			t.Fatalf("expected Change.Closeout on DossierView, got %+v", view.Change)
		}
		got := view.Change.Closeout
		equal(t, "changed", got.Changed, "Added structured delivery change summaries to dossier detail.")
		equal(t, "decision", got.Decision, "Computed summaries in L0 from receipt numstat instead of running git in L0.")
		equal(t, "evidence", got.Evidence, "TestApproachCloseoutParsedIntoFields, TestDeliveryChangeSummaryGroupsByComponent.")
		equal(t, "risk", got.Risk, "none")
	})

	t.Run("missing fields stay absent and omitted from JSON", func(t *testing.T) {
		ff := newFleetFixture(t)
		ctx := ff.t.Context()
		draft := ff.draft()
		draft.Weight = domain.WeightLight
		d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
		check(t, ff.svc.Sweep(ctx))
		worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)

		commit := artifact(domain.ArtifactCommit, "closeout-partial-work")
		req := receipt(*worker.Run, commit)
		req.Approach = "- **Changed:** Wired patch upload on delivery.\n- **Evidence:** TestDeliveryChangeSummaryGroupsByComponent.\nDecision:   "
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)

		view := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
		if view.Change == nil || view.Change.Closeout == nil {
			t.Fatalf("expected partial Change.Closeout, got %+v", view.Change)
		}
		equal(t, "changed", view.Change.Closeout.Changed, "Wired patch upload on delivery.")
		equal(t, "evidence", view.Change.Closeout.Evidence, "TestDeliveryChangeSummaryGroupsByComponent.")
		equal(t, "decision absent", view.Change.Closeout.Decision, "")
		equal(t, "risk absent", view.Change.Closeout.Risk, "")

		raw, err := json.Marshal(view.Change.Closeout)
		check(t, err)
		if strings.Contains(string(raw), `"decision"`) || strings.Contains(string(raw), `"risk"`) {
			t.Fatalf("missing closeout fields must be omitted from JSON, got %s", raw)
		}
	})

	t.Run("unstructured approach produces no invented closeout", func(t *testing.T) {
		ff := newFleetFixture(t)
		ctx := ff.t.Context()
		draft := ff.draft()
		draft.Weight = domain.WeightLight
		d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
		check(t, ff.svc.Sweep(ctx))
		worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)

		commit := artifact(domain.ArtifactCommit, "closeout-prose-work")
		req := receipt(*worker.Run, commit)
		req.Approach = "Mapped requirement 1 by editing scheduler.go and ran go test."
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)

		view := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
		if view.Change != nil && view.Change.Closeout != nil {
			t.Fatalf("expected nil Closeout for unstructured prose, got %+v", view.Change.Closeout)
		}
	})
}

// TestDeliveryChangeSummaryGroupsByComponent verifies Requirement 2:
// L0 derives a change summary from a delivery's per-file numstat and patch CAS artifact,
// grouping changed areas by component (top-level dir / Go package), computing file/line
// totals, listing changed test files and added/modified test names, and identifying changed
// docs/design Markdown files (*.md under docs/, designs/, or the repo root).
func TestDeliveryChangeSummaryGroupsByComponent(t *testing.T) {
	blob, err := cas.NewLocal(cas.LocalConfig{Root: t.TempDir()})
	check(t, err)

	ff := newFleetFixture(t)
	ff.svc.(*service).cfg.CAS = blob
	ctx := ff.t.Context()
	draft := ff.draft()
	draft.Weight = domain.WeightLight
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	check(t, ff.svc.Sweep(ctx))
	worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)

	commitArt, err := blob.Put(ctx, domain.ArtifactCommit, 1, "evidence", []byte("0123456789abcdef0123456789abcdef01234567\n"))
	check(t, err)

	patchBody := strings.Join([]string{
		"diff --git a/internal/dispatch/scheduler.go b/internal/dispatch/scheduler.go",
		"--- a/internal/dispatch/scheduler.go",
		"+++ b/internal/dispatch/scheduler.go",
		"@@ -1785,1 +1785,4 @@ func renderLeaseBrief() {",
		"+Changed: ...",
		"diff --git a/internal/dispatch/brief_approach_test.go b/internal/dispatch/brief_approach_test.go",
		"--- a/internal/dispatch/brief_approach_test.go",
		"+++ b/internal/dispatch/brief_approach_test.go",
		"@@ -17,3 +17,10 @@ func TestWorkerBriefAsksForApproachSection(t *testing.T) {",
		"+func TestApproachCloseoutParsedIntoFields(t *testing.T) {",
		"diff --git a/internal/kernel/change_summary_test.go b/internal/kernel/change_summary_test.go",
		"--- /dev/null",
		"+++ b/internal/kernel/change_summary_test.go",
		"@@ -0,0 +1,20 @@",
		"+func TestDeliveryChangeSummaryGroupsByComponent(t *testing.T) {",
		"diff --git a/assets/logo.png b/assets/logo.png",
		"Binary files a/assets/logo.png and b/assets/logo.png differ",
	}, "\n") + "\n"
	patchArt, err := blob.Put(ctx, domain.ArtifactPatch, 1, "evidence", []byte(patchBody))
	check(t, err)

	req := RunReceipt{
		RunID:          worker.Run.ID,
		LeaseEpoch:     worker.Run.LeaseEpoch,
		Outcome:        domain.RunSucceeded,
		Artifacts:      []domain.Artifact{commitArt, patchArt},
		DeliverySHA256: &commitArt.SHA256,
		FileStats: []domain.FileStat{
			{Path: "internal/dispatch/scheduler.go", Added: 81, Deleted: 12},
			{Path: "internal/dispatch/brief_approach_test.go", Added: 19, Deleted: 3},
			{Path: "internal/kernel/queries.go", Added: 40, Deleted: 5},
			{Path: "internal/kernel/change_summary_test.go", Added: 20, Deleted: 0},
			{Path: "internal/kernel/README.md", Added: 2, Deleted: 0},
			{Path: "docs/SPEC.md", Added: 12, Deleted: 2},
			{Path: "designs/whitebox.md", Added: 30, Deleted: 0},
			{Path: "README.md", Added: 4, Deleted: 1},
			{Path: "assets/logo.png", Binary: true},
		},
	}
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)

	view := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
	if view.Change == nil {
		t.Fatal("expected non-nil DossierView.Change")
	}
	if view.Change.Totals == nil {
		t.Fatal("expected non-nil Change.Totals")
	}
	equal(t, "total files", view.Change.Totals.Files, 9)
	equal(t, "total added", view.Change.Totals.Added, 208)
	equal(t, "total deleted", view.Change.Totals.Deleted, 23)
	equal(t, "patch ref", view.Change.PatchRef, patchArt.SHA256)

	wantAreas := []domain.ChangeArea{
		{Component: "internal/dispatch", Files: 2, Added: 100, Deleted: 15},
		{Component: "internal/kernel", Files: 3, Added: 62, Deleted: 5},
		{Component: "designs", Files: 1, Added: 30, Deleted: 0},
		{Component: "docs", Files: 1, Added: 12, Deleted: 2},
		{Component: ".", Files: 1, Added: 4, Deleted: 1},
		{Component: "assets", Files: 1, Added: 0, Deleted: 0},
	}
	if !slices.Equal(view.Change.Areas, wantAreas) {
		t.Fatalf("Change.Areas = %+v, want %+v", view.Change.Areas, wantAreas)
	}

	wantTestFiles := []string{"internal/dispatch/brief_approach_test.go", "internal/kernel/change_summary_test.go"}
	if !slices.Equal(view.Change.TestFiles, wantTestFiles) {
		t.Fatalf("Change.TestFiles = %v, want %v", view.Change.TestFiles, wantTestFiles)
	}
	wantTests := []string{
		"TestApproachCloseoutParsedIntoFields",
		"TestDeliveryChangeSummaryGroupsByComponent",
		"TestWorkerBriefAsksForApproachSection",
	}
	if !slices.Equal(view.Change.TestsAdded, wantTests) {
		t.Fatalf("Change.TestsAdded = %v, want %v", view.Change.TestsAdded, wantTests)
	}

	// Only *.md under docs/, designs/, or repo root count; internal/kernel/README.md is excluded.
	wantDocs := []string{"README.md", "designs/whitebox.md", "docs/SPEC.md"}
	if !slices.Equal(view.Change.DocsChanged, wantDocs) {
		t.Fatalf("Change.DocsChanged = %v, want %v", view.Change.DocsChanged, wantDocs)
	}
}

func TestDeliveryChangeSummaryPatchWithheld(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := ff.t.Context()
	draft := ff.draft()
	draft.Weight = domain.WeightLight
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	check(t, ff.svc.Sweep(ctx))
	worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)

	commit := artifact(domain.ArtifactCommit, "withheld-patch-work")
	bad := receipt(*worker.Run, commit)
	bad.PatchWithheld = "arbitrary_reason"
	if _, err := ff.svc.RecordReceipt(ctx, ff.nodeAct, bad); err == nil {
		t.Fatal("expected unknown patch_withheld reason to be rejected")
	}

	req := receipt(*worker.Run, commit)
	req.PatchWithheld = domain.PatchWithheldSecretScan
	req.Approach = "Changed: Added redaction fixture test.\nEvidence: TestBlockedPatchWithholdsPatchButDelivers."
	req.FileStats = []domain.FileStat{
		{Path: "internal/security/redact_test.go", Added: 15, Deleted: 0, Tests: []string{"TestRedactionFixture"}},
	}
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)

	view := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
	if view.Change == nil {
		t.Fatal("expected non-nil DossierView.Change")
	}
	equal(t, "patch ref", view.Change.PatchRef, "")
	equal(t, "patch withheld", view.Change.PatchWithheld, domain.PatchWithheldSecretScan)
	if view.Change.Closeout == nil || view.Change.Closeout.Changed != "Added redaction fixture test." {
		t.Fatalf("Change.Closeout = %+v", view.Change.Closeout)
	}
	if view.Change.Totals == nil || view.Change.Totals.Files != 1 || view.Change.Totals.Added != 15 {
		t.Fatalf("Change.Totals = %+v", view.Change.Totals)
	}
	if len(view.Change.Areas) != 1 || view.Change.Areas[0].Component != "internal/security" {
		t.Fatalf("Change.Areas = %+v", view.Change.Areas)
	}
	raw, err := json.Marshal(view.Change)
	check(t, err)
	if !strings.Contains(string(raw), `"patch_withheld":"secret_scan"`) || strings.Contains(string(raw), `"patch_ref"`) {
		t.Fatalf("Change JSON = %s", raw)
	}
}
