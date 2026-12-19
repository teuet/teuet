package nodeagent

import (
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/merge"
)

// TestRenumberLeavesSquashBaselineInPlace covers the migration squash case (dossier
// DQ65GU5L): a delivery deletes every old numbered migration and replaces them with a
// single renumbered baseline. The version those old files held must be free, not taken,
// because the delivery itself is the one that deletes them; renumbering the baseline
// onto a higher version would corrupt every fresh ledger that only ever applies it.
func TestRenumberLeavesSquashBaselineInPlace(t *testing.T) {
	root := testRepository(t)
	for _, name := range []string{"0001_init.sql", "0002_feature.sql", "0003_more.sql"} {
		writeFile(t, root, "internal/store/migrations/"+name, "-- "+name+"\n")
		testGit(t, root, "add", "internal/store/migrations/"+name)
	}
	testGit(t, root, "commit", "-m", "shared base")
	common := testGit(t, root, "rev-parse", "HEAD")

	// The squash delivery branches from common (so it descends directly from the tip,
	// no replay needed) and deletes 0001..0003, replacing them with a single baseline
	// that keeps every kind the deleted migrations ever added. Version 1 is free: no
	// surviving tip file holds it after the delivery's own deletions.
	testGit(t, root, "checkout", "-b", "fleet/squash", common)
	testGit(t, root, "rm", "internal/store/migrations/0002_feature.sql", "internal/store/migrations/0003_more.sql")
	writeFile(t, root, "internal/store/migrations/0001_init.sql", "-- baseline\n")
	testGit(t, root, "add", "internal/store/migrations/0001_init.sql")
	testGit(t, root, "mv", "internal/store/migrations/0001_init.sql", "internal/store/migrations/0001_baseline.sql")
	testGit(t, root, "commit", "-m", "deliver squash")
	tip := testGit(t, root, "rev-parse", "HEAD")

	testGit(t, root, "checkout", "main")

	git := NewLocalGit(nil)
	temp, err := git.CreateTempRef(t.Context(), root, common)
	if err != nil {
		t.Fatal(err)
	}
	newOID, err := git.ApplyCandidate(t.Context(), root, temp, merge.Candidate{DossierID: "squash", CommitOID: tip})
	if err != nil {
		t.Fatalf("ApplyCandidate: %v", err)
	}

	tree := testGit(t, root, "ls-tree", "-r", "--name-only", newOID, "--", "internal/store/migrations")
	if tree != "internal/store/migrations/0001_baseline.sql" {
		t.Fatalf("migrations tree = %q, want only the baseline left in place at version 1", tree)
	}
	// No fixup commit: the renumberer must not have touched anything.
	if log := testGit(t, root, "log", "--format=%s", tip+".."+newOID); log != "" {
		t.Fatalf("unexpected renumber fixup commit(s): %q", log)
	}
}

// TestRenumberFoldsIntoDeliveryCommit covers the merge-time renumbering itself: when a
// delivery's own migration collides and must be renamed, the rename must land folded
// into the delivery's own commit (same subject, body, and parent) rather than as a
// separate "merge: renumber colliding migration(s)" commit stacked on top of it
// (AGENTS.md "Commits and history": every change lands as exactly one commit).
func TestRenumberFoldsIntoDeliveryCommit(t *testing.T) {
	root := testRepository(t)
	writeFile(t, root, "internal/store/migrations/0001_init.sql", "-- init\n")
	testGit(t, root, "add", "internal/store/migrations/0001_init.sql")
	testGit(t, root, "commit", "-m", "shared base")
	common := testGit(t, root, "rev-parse", "HEAD")

	// Delivery A lands first and takes version 0002.
	testGit(t, root, "checkout", "-b", "fleet/a", common)
	writeFile(t, root, "internal/store/migrations/0002_feature_a.sql", "-- a\n")
	testGit(t, root, "add", "internal/store/migrations/0002_feature_a.sql")
	testGit(t, root, "commit", "-m", "deliver a")
	tipA := testGit(t, root, "rev-parse", "HEAD")

	// Delivery B branches from the same common ancestor and picks the same version for
	// an unrelated migration, with a body and trailer that must survive the rename.
	testGit(t, root, "checkout", "-b", "fleet/b", common)
	writeFile(t, root, "internal/store/migrations/0002_feature_b.sql", "-- b\n")
	testGit(t, root, "add", "internal/store/migrations/0002_feature_b.sql")
	testGit(t, root, "commit", "-m", "deliver b\n\nAdds the b feature.\n\nRefs: DQ65GU5L")
	tipB := testGit(t, root, "rev-parse", "HEAD")
	wantMessage := testGit(t, root, "log", "-1", "--format=%B", tipB)

	testGit(t, root, "checkout", "main")
	testGit(t, root, "merge", "--ff-only", "fleet/a")

	git := NewLocalGit(nil)
	temp, err := git.CreateTempRef(t.Context(), root, tipA)
	if err != nil {
		t.Fatal(err)
	}
	newOID, err := git.ApplyCandidate(t.Context(), root, temp, merge.Candidate{DossierID: "b", CommitOID: tipB})
	if err != nil {
		t.Fatalf("ApplyCandidate: %v", err)
	}

	// Exactly one commit landed onto tipA: the rename did not add a second commit.
	if log := testGit(t, root, "log", "--format=%H", tipA+".."+newOID); log != newOID {
		t.Fatalf("commits onto tipA = %q, want exactly one commit (%s)", log, newOID)
	}
	if parent := testGit(t, root, "rev-parse", newOID+"^"); parent != tipA {
		t.Fatalf("parent of %s = %s, want tipA %s", newOID, parent, tipA)
	}
	gotMessage := testGit(t, root, "log", "-1", "--format=%B", newOID)
	if gotMessage != wantMessage {
		t.Fatalf("message = %q, want B's own message %q unchanged", gotMessage, wantMessage)
	}
	wantAuthor := testGit(t, root, "log", "-1", "--format=%an <%ae>", tipB)
	if gotAuthor := testGit(t, root, "log", "-1", "--format=%an <%ae>", newOID); gotAuthor != wantAuthor {
		t.Fatalf("author = %q, want B's own author %q", gotAuthor, wantAuthor)
	}
}

// TestAlertsKindsParsesQuotedTableName covers the second DQ65GU5L bug: a squash
// baseline generated from a sqlite_master dump (e.g. via `sqlite3 .dump`) quotes every
// identifier, including the table name and the kind column itself. alertsKinds must
// still find the kind catalog rather than reporting it empty.
func TestAlertsKindsParsesQuotedTableName(t *testing.T) {
	content := `CREATE TABLE "alerts" (
    "id" TEXT PRIMARY KEY,
    "kind" TEXT NOT NULL CHECK("kind" IN ('credential_invalid', 'budget_warning', 'l3_absent')),
    "root_cause_key" TEXT NOT NULL
);
`
	kinds, ok := alertsKinds(content)
	if !ok {
		t.Fatalf("alertsKinds did not recognize the quoted alerts table definition")
	}
	want := []string{"credential_invalid", "budget_warning", "l3_absent"}
	if strings.Join(kinds, ",") != strings.Join(want, ",") {
		t.Fatalf("alertsKinds = %v, want %v", kinds, want)
	}
}
