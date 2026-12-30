package nodeagent

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

// A pass of the declared scoped check serves a later verifier of the same tree as long as that
// run tested every package that is due; one more package, or a failure, runs the tests.
func TestDeclaredScopedCheckReusesPassThatCoversItsPackages(t *testing.T) {
	t.Parallel()
	m := newScopedTestModule(t)
	root := testGit(t, m.repo, "rev-parse", "HEAD")
	afterC := m.commit(t, "touch c", map[string]string{"c/c.go": "package c\n\nfunc One() int { return 2 - 1 }\n"})
	head := m.commit(t, "touch b", map[string]string{"b/b.go": "package b\n\nimport \"example.invalid/m/a\"\n\nfunc Double() int { return a.Limit() * 2 }\n"})
	broken := m.commit(t, "break b", map[string]string{"b/b.go": "package b\n\nfunc Double() int { return 0 }\n"})

	casRoot := t.TempDir()
	ag := New(Config{NodeID: "node-1", RepoRoots: map[domain.ID]string{"repo-1": m.repo}, CASRoot: casRoot},
		&fakeKernelClient{}, nil, NewGitWorktreeManager(t.TempDir()), nil, plugin.NewCommandVerifier(casRoot), fixedClock{baseTime}).(*agent)
	runs := 0
	verify := func(commit, base, itemBase string) kernel.ProbeEvidence {
		t.Helper()
		runs++
		hash := storeCommitEnvelope(t, casRoot, commit)
		brief, err := json.Marshal(verifyBriefPayload{
			DeliverySHA256: hash, CommitSHA256: hash, RepoID: "repo-1", BaseRef: base, ItemBase: itemBase,
			Checks: []domain.Check{{ID: domain.ScopedCheckID, Kind: domain.CheckProbe, Required: true, Spec: domain.ScopedCheckSpec}},
		})
		if err != nil {
			t.Fatal(err)
		}
		run := domain.Run{ID: domain.ID(fmt.Sprintf("run-%d", runs)), Role: domain.RunVerifier, DossierID: ptr(domain.ID("d-alice")), IntentRev: 1, LeaseEpoch: 1}
		receipt := ag.executeRun(t.Context(), run, kernel.PullLeaseResult{Brief: string(brief)})
		if len(receipt.Probes) != 1 {
			t.Fatalf("receipt = %+v, want one probe", receipt)
		}
		return receipt.Probes[0]
	}

	onlyB := verify(head, afterC, root)
	if onlyB.Result != domain.VerificationPass || onlyB.ReusedFrom != "" {
		t.Fatalf("first run = %+v, want a fresh pass", onlyB)
	}
	if again := verify(head, afterC, root); again.Result != domain.VerificationPass || again.ReusedFrom != onlyB.EvidenceSHA256 {
		t.Fatalf("same packages = %+v, want a reuse of %s", again, onlyB.EvidenceSHA256)
	}
	if other := verify(head, afterC, afterC); other.Result != domain.VerificationPass || other.ReusedFrom != "" {
		t.Fatalf("different item base = %+v, want a fresh pass", other)
	}
	both := verify(head, root, root)
	if both.Result != domain.VerificationPass || both.ReusedFrom != "" {
		t.Fatalf("one more package = %+v, want a fresh pass", both)
	}
	if again := verify(head, root, root); again.ReusedFrom != both.EvidenceSHA256 {
		t.Fatalf("both packages again = %+v, want a reuse of %s", again, both.EvidenceSHA256)
	}
	if fewer := verify(head, afterC, root); fewer.ReusedFrom == "" {
		t.Fatalf("fewer packages = %+v, want a reuse", fewer)
	}
	for range 2 {
		if failed := verify(broken, head, root); failed.Result != domain.VerificationFail || failed.ReusedFrom != "" {
			t.Fatalf("broken tree = %+v, want a fresh failure", failed)
		}
	}
}
