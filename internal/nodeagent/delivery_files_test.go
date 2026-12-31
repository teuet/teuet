package nodeagent

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

func TestFilesBesideACommit(t *testing.T) {
	a := &agent{cfg: Config{CASRoot: t.TempDir()}, worktrees: NewGitWorktreeManager(t.TempDir())}
	commit, err := a.putCommit(strings.Repeat("a", 40))
	if err != nil {
		t.Fatal(err)
	}
	pull := kernel.PullLeaseResult{PathClaims: []domain.PathClaim{{RepoID: "repo"}}}
	delivered := func() kernel.RunReceipt {
		return kernel.RunReceipt{Outcome: domain.RunSucceeded, DeliverySHA256: &commit.SHA256, Artifacts: []domain.Artifact{commit}}
	}
	run := func(files map[string]string, previous domain.Hash, receipt kernel.RunReceipt) kernel.RunReceipt {
		t.Helper()
		one := domain.Run{ID: uniqueRunID(t), Role: domain.RunWorker}
		dir, err := a.outputDir(t.Context(), one, "", "")
		if err != nil {
			t.Fatal(err)
		}
		for name, content := range files {
			writeOutput(t, dir, name, content)
		}
		p := pull
		p.DeliveryFiles = previous
		a.deliverFiles(t.Context(), one, p, &receipt)
		return receipt
	}

	if got := run(nil, "", delivered()); !reflect.DeepEqual(got, delivered()) {
		t.Fatalf("an empty directory changed the delivery: %+v", got)
	}

	report := map[string]string{"report.md": "done"}
	with := run(report, "", delivered())
	files, err := domain.BundleHash(with.BundleFiles)
	if err != nil || with.DeliverySHA256 == nil {
		t.Fatalf("receipt = %+v, %v", with, err)
	}
	repos := []domain.RepositoryDelivery{{RepoID: "repo", CommitSHA256: commit.SHA256}}
	if *with.DeliverySHA256 != domain.SHA256Hex(plugin.DeliveryManifest(repos, files)) || !reflect.DeepEqual(with.RepoDeliveries, repos) {
		t.Fatalf("delivery with files = %+v", with)
	}
	if oid, err := a.readCommit(t.Context(), *with.DeliverySHA256); err != nil || oid != strings.Repeat("a", 40) {
		t.Fatalf("commit of the delivery = %q, %v", oid, err)
	}

	// The worker made no commit. Only other files are another delivery.
	stopped := kernel.RunReceipt{Outcome: domain.RunFailed, ErrorClass: string(plugin.ErrorFailure), UnchangedDelivery: *with.DeliverySHA256}
	if got := run(report, files, stopped); !reflect.DeepEqual(got, stopped) {
		t.Fatalf("nothing changed, receipt = %+v", got)
	}
	rework := run(map[string]string{"report.md": "done again"}, files, stopped)
	if rework.Outcome != domain.RunSucceeded || rework.UnchangedDelivery != "" || rework.DeliverySHA256 == nil ||
		*rework.DeliverySHA256 == *with.DeliverySHA256 || !reflect.DeepEqual(rework.RepoDeliveries, repos) {
		t.Fatalf("rework of the report = %+v", rework)
	}

	// A worker that stops after committing leaves the list of its commit and files to L0.
	left := func() kernel.RunReceipt {
		return kernel.RunReceipt{Outcome: domain.RunFailed, ErrorClass: string(plugin.ErrorFailure), ErrorMessage: "ran out of time", Artifacts: []domain.Artifact{commit}}
	}
	got := run(report, "", left())
	if got.DeliverySHA256 != nil || got.ErrorMessage != "ran out of time" || !reflect.DeepEqual(got.RepoDeliveries, repos) ||
		!slices.ContainsFunc(got.Artifacts, func(a domain.Artifact) bool { return a.SHA256 == *with.DeliverySHA256 }) {
		t.Fatalf("stopped with a report = %+v", got)
	}

	for name, refused := range map[string]struct{ content, reason string }{
		"secret":    {"-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEAtestfixturesecret\n-----END RSA PRIVATE KEY-----\n", cas.ErrSecretBlocked.Error()},
		"too large": {strings.Repeat("x", int(domain.MaxBundleBytes)+1), plugin.ErrBundleLimits.Error()},
	} {
		for _, receipt := range []kernel.RunReceipt{delivered(), left()} {
			got := run(map[string]string{"report.md": refused.content}, "", receipt)
			if slices.ContainsFunc(got.Artifacts, func(a domain.Artifact) bool { return a.Type == domain.ArtifactCommit }) {
				t.Fatalf("%s: a refused bundle leaves a commit to deliver: %+v", name, got)
			}
			if got.Outcome != domain.RunFailed || got.ErrorClass != string(plugin.ErrorFailure) || got.DeliverySHA256 != nil ||
				!strings.Contains(got.ErrorMessage, refused.reason) {
				t.Fatalf("%s: receipt = %+v", name, got)
			}
		}
	}
}
