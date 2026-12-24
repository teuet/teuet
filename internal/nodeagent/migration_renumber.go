package nodeagent

import (
	"context"
	"fmt"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/teuet/teuet/internal/merge"
)

// migrationDirs are the embedded migration directories a delivery can add files under:
// internal/store/migrations for SQLite, internal/store/pgmigrations for Postgres.
// Parallel deliveries that branch from the same tip can pick the same next version
// number for each; the merge step below renumbers the collision mechanically rather
// than relying on human review to catch it (dossier: migration version collisions).
var migrationDirs = []string{"internal/store/migrations", "internal/store/pgmigrations"}

// migrationRename is one file a delivery added whose numeric version was already taken
// on the tip, renamed to the next free version in that directory.
type migrationRename struct {
	dir, from, to string
}

// renumberCollidingMigrations renames migration files the delivery adds under
// migrationDirs when their numeric version is already taken on baseOID, the tip the
// delivery is being combined with, in a single fixup commit on top of headOID. Relative
// order among a delivery's own added files, and each file's name suffix, are preserved.
// Only files the delivery adds are ever renamed; migrations already on the tip are
// untouched. It returns headOID unchanged when nothing collides.
//
// A renamed migration that rebuilds the alerts table (CREATE TABLE alerts_v<N> with a
// `kind` CHECK list) is refused with ErrMigrationKindsRegression, rather than renamed,
// when its CHECK list is missing a kind already present on the tip: mechanically
// renumbering a stale rebuild would silently drop that kind, which needs the worker to
// re-base the migration, not a rename.
func renumberCollidingMigrations(ctx context.Context, repoRoot, baseOID, headOID string) (string, error) {
	var renames []migrationRename
	for _, dir := range migrationDirs {
		added, err := addedMigrationFiles(ctx, repoRoot, baseOID, headOID, dir)
		if err != nil {
			return "", err
		}
		if len(added) == 0 {
			continue
		}
		baseFiles, err := migrationTreeFiles(ctx, repoRoot, baseOID, dir)
		if err != nil {
			return "", err
		}
		// A version is taken only by a tip file the delivery did NOT delete: a squash
		// delivery can delete every old numbered file on the tip and replace it with a
		// single renumbered baseline, which must not collide with the version it frees.
		// headOID already carries the delivery's own deletions (applied directly, or
		// replayed onto baseOID), so the files still present there, other than the ones
		// the delivery itself just added, are exactly the tip files that survived.
		headFiles, err := migrationTreeFiles(ctx, repoRoot, headOID, dir)
		if err != nil {
			return "", err
		}
		addedByDelivery := make(map[string]struct{}, len(added))
		for _, name := range added {
			addedByDelivery[name] = struct{}{}
		}
		taken := map[int]struct{}{}
		next := 0
		for _, name := range headFiles {
			if _, isNew := addedByDelivery[name]; isNew {
				continue
			}
			if version, _, ok := parseMigrationName(name); ok {
				taken[version] = struct{}{}
				if version > next {
					next = version
				}
			}
		}
		tipKinds, tipSource := latestAlertsKinds(ctx, repoRoot, baseOID, dir, baseFiles)

		for _, name := range added {
			version, suffix, ok := parseMigrationName(name)
			if !ok {
				continue
			}
			if _, collides := taken[version]; !collides {
				taken[version] = struct{}{}
				if version > next {
					next = version
				}
				continue
			}
			if tipKinds != nil {
				content, err := blobContent(ctx, repoRoot, headOID, dir+"/"+name)
				if err != nil {
					return "", err
				}
				if kinds, ok := alertsKinds(content); ok {
					if missing := missingKinds(tipKinds, kinds); len(missing) > 0 {
						return "", fmt.Errorf("%w: %s/%s would rebuild the alerts table without %s, present on the tip since %s",
							merge.ErrMigrationKindsRegression, dir, name, strings.Join(missing, ", "), tipSource)
					}
				}
			}
			next++
			for {
				if _, used := taken[next]; !used {
					break
				}
				next++
			}
			taken[next] = struct{}{}
			renames = append(renames, migrationRename{dir: dir, from: name, to: fmt.Sprintf("%04d_%s", next, suffix)})
		}
	}
	if len(renames) == 0 {
		return headOID, nil
	}
	return commitMigrationRenames(ctx, repoRoot, headOID, renames)
}

// parseMigrationName splits a migration file name into its 4-digit version prefix and
// the remaining name suffix, the same shape store.applyMigrations requires.
func parseMigrationName(name string) (version int, suffix string, ok bool) {
	prefix, rest, found := strings.Cut(name, "_")
	if !found || len(prefix) != 4 {
		return 0, "", false
	}
	v, err := strconv.Atoi(prefix)
	if err != nil {
		return 0, "", false
	}
	return v, rest, true
}

// addedMigrationFiles lists the base names of files the delivery adds under dir between
// baseOID and headOID, in path order (ascending by version for this naming scheme).
func addedMigrationFiles(ctx context.Context, repoRoot, baseOID, headOID, dir string) ([]string, error) {
	out, err := merge.RunGit(ctx, repoRoot, "diff", "--name-status", "--diff-filter=A", baseOID, headOID, "--", dir)
	if err != nil {
		return nil, fmt.Errorf("merge: list added migrations under %s: %w", dir, err)
	}
	var names []string
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if line == "" {
			continue
		}
		_, p, found := strings.Cut(line, "\t")
		if !found {
			continue
		}
		names = append(names, path.Base(p))
	}
	sort.Strings(names)
	return names, nil
}

// migrationTreeFiles lists the base names of files already under dir at commit.
func migrationTreeFiles(ctx context.Context, repoRoot, commit, dir string) ([]string, error) {
	out, err := merge.RunGit(ctx, repoRoot, "ls-tree", "-r", "--name-only", commit, "--", dir)
	if err != nil {
		return nil, fmt.Errorf("merge: list migrations under %s: %w", dir, err)
	}
	var names []string
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if line == "" {
			continue
		}
		names = append(names, path.Base(line))
	}
	sort.Strings(names)
	return names, nil
}

func blobContent(ctx context.Context, repoRoot, commit, path string) (string, error) {
	return merge.RunGit(ctx, repoRoot, "show", commit+":"+path)
}

// alertsCheckPattern matches a `kind` column's CHECK (kind IN (...)) list, the shape the
// alerts table rebuild migrations use to extend the catalog of alert kinds. The kind
// identifier may be quoted or not: a sqlite_master dump (e.g. `sqlite3 .dump`) quotes
// every identifier, including the table name (CREATE TABLE "alerts" (…) or
// "alerts_v<N>"), and this pattern must still find the kind column either way.
var alertsCheckPattern = regexp.MustCompile(`(?is)["']?\bkind\b["']?\s+TEXT\s+NOT\s+NULL\s+CHECK\s*\(\s*["']?\bkind\b["']?\s+IN\s*\(([^)]*)\)\s*\)`)

// alertsKinds extracts the kind catalog from a migration that rebuilds the alerts table.
func alertsKinds(content string) ([]string, bool) {
	m := alertsCheckPattern.FindStringSubmatch(content)
	if m == nil {
		return nil, false
	}
	var kinds []string
	for _, part := range strings.Split(m[1], ",") {
		part = strings.Trim(strings.TrimSpace(part), "'\"")
		if part != "" {
			kinds = append(kinds, part)
		}
	}
	if len(kinds) == 0 {
		return nil, false
	}
	return kinds, true
}

// latestAlertsKinds returns the kind catalog of the highest-versioned migration already
// on the tip (baseOID) that rebuilds the alerts table, and that file's name as evidence.
// It returns (nil, "") when the tip has no such rebuild in dir, meaning the regression
// check does not apply there.
func latestAlertsKinds(ctx context.Context, repoRoot, baseOID, dir string, baseFiles []string) ([]string, string) {
	for i := len(baseFiles) - 1; i >= 0; i-- {
		name := baseFiles[i]
		content, err := blobContent(ctx, repoRoot, baseOID, dir+"/"+name)
		if err != nil {
			continue
		}
		if kinds, ok := alertsKinds(content); ok {
			return kinds, dir + "/" + name
		}
	}
	return nil, ""
}

// missingKinds returns the entries of tip absent from file, in tip's order.
func missingKinds(tip, file []string) []string {
	have := make(map[string]struct{}, len(file))
	for _, k := range file {
		have[k] = struct{}{}
	}
	var missing []string
	for _, k := range tip {
		if _, ok := have[k]; !ok {
			missing = append(missing, k)
		}
	}
	return missing
}

// commitMigrationRenames builds headOID's tree with renames applied, in a scratch index
// that never touches the repository's own index or worktree, and replaces headOID with a
// commit over the renamed tree that keeps headOID's own parent, author, committer, and
// message byte for byte: the rename is folded into the delivery's own commit rather than
// landing as a separate "merge: renumber ..." commit on top of it (AGENTS.md "Commits and
// history": every change lands as exactly one commit).
func commitMigrationRenames(ctx context.Context, repoRoot, headOID string, renames []migrationRename) (string, error) {
	indexPath, err := scratchIndexPath()
	if err != nil {
		return "", fmt.Errorf("merge: reserve migration renumber index: %w", err)
	}
	defer os.Remove(indexPath)
	env := []string{"GIT_INDEX_FILE=" + indexPath}

	if _, err := merge.RunGitEnv(ctx, repoRoot, env, "read-tree", headOID); err != nil {
		return "", fmt.Errorf("merge: read tree for migration renumber: %w", err)
	}
	for _, r := range renames {
		from := r.dir + "/" + r.from
		info, err := merge.RunGit(ctx, repoRoot, "ls-tree", headOID, "--", from)
		if err != nil {
			return "", fmt.Errorf("merge: read %s for migration renumber: %w", from, err)
		}
		mode, _, sha, ok := parseLsTreeLine(info)
		if !ok {
			return "", fmt.Errorf("merge: %s is missing from %s for migration renumber", from, headOID)
		}
		to := r.dir + "/" + r.to
		if _, err := merge.RunGitEnv(ctx, repoRoot, env, "update-index", "--add", "--cacheinfo", mode+","+sha+","+to); err != nil {
			return "", fmt.Errorf("merge: add %s for migration renumber: %w", to, err)
		}
		if _, err := merge.RunGitEnv(ctx, repoRoot, env, "update-index", "--force-remove", from); err != nil {
			return "", fmt.Errorf("merge: remove %s for migration renumber: %w", from, err)
		}
	}
	tree, err := merge.RunGitEnv(ctx, repoRoot, env, "write-tree")
	if err != nil {
		return "", fmt.Errorf("merge: write migration renumber tree: %w", err)
	}
	meta, err := readCommitMetadata(ctx, repoRoot, headOID)
	if err != nil {
		return "", fmt.Errorf("merge: read %s for migration renumber: %w", headOID, err)
	}
	commit, err := commitWithTree(ctx, repoRoot, strings.TrimSpace(tree), meta)
	if err != nil {
		return "", fmt.Errorf("merge: commit migration renumber: %w", err)
	}
	return commit, nil
}

// commitWithTree writes a commit over tree with the parents, author, committer and message of
// meta, so a change is folded into the delivery's own commit and not landed on top of it.
func commitWithTree(ctx context.Context, repoRoot, tree string, meta commitMetadata) (string, error) {
	args := []string{"commit-tree", tree}
	for _, parent := range meta.parents {
		args = append(args, "-p", parent)
	}
	args = append(args, "-m", meta.message)
	env := []string{
		"GIT_AUTHOR_NAME=" + meta.authorName, "GIT_AUTHOR_EMAIL=" + meta.authorEmail, "GIT_AUTHOR_DATE=" + meta.authorDate,
		"GIT_COMMITTER_NAME=" + meta.committerName, "GIT_COMMITTER_EMAIL=" + meta.committerEmail, "GIT_COMMITTER_DATE=" + meta.committerDate,
	}
	commit, err := merge.RunGitEnv(ctx, repoRoot, env, args...)
	return strings.TrimSpace(commit), err
}

// commitMetadata is headOID's parent list, author, committer, and full raw message
// (subject and body, trailers included), read so a replacement commit over a renamed
// tree can reuse every field byte for byte except the tree itself.
type commitMetadata struct {
	parents                             []string
	authorName, authorEmail, authorDate string
	committerName, committerEmail       string
	committerDate                       string
	message                             string
}

// readCommitMetadata reads commit's parents, author, committer, and message in one call,
// splitting on a control byte Git never emits in these fields (NUL cannot be used: it
// would terminate the argv string before exec ever sees it) and keeping the message
// last since it is the only field that may itself contain newlines.
func readCommitMetadata(ctx context.Context, repoRoot, commit string) (commitMetadata, error) {
	const sep = "\x01"
	format := strings.Join([]string{"%P", "%an", "%ae", "%aI", "%cn", "%ce", "%cI", "%B"}, sep)
	out, err := merge.RunGit(ctx, repoRoot, "log", "-1", "--format="+format, commit)
	if err != nil {
		return commitMetadata{}, err
	}
	fields := strings.SplitN(out, sep, 8)
	if len(fields) != 8 {
		return commitMetadata{}, fmt.Errorf("unexpected commit metadata for %s", commit)
	}
	meta := commitMetadata{
		authorName: fields[1], authorEmail: fields[2], authorDate: fields[3],
		committerName: fields[4], committerEmail: fields[5], committerDate: fields[6],
		message: strings.TrimSuffix(fields[7], "\n"),
	}
	if p := strings.TrimSpace(fields[0]); p != "" {
		meta.parents = strings.Fields(p)
	}
	return meta, nil
}

// scratchIndexPath reserves a path for a temporary Git index that no process has opened
// yet, the same reserve-then-let-Git-create pattern replay uses for its scratch worktree.
func scratchIndexPath() (string, error) {
	f, err := os.CreateTemp("", "teuet-migration-index-*")
	if err != nil {
		return "", err
	}
	path := f.Name()
	if err := f.Close(); err != nil {
		return "", err
	}
	if err := os.Remove(path); err != nil {
		return "", err
	}
	return path, nil
}

// parseLsTreeLine parses one `git ls-tree` output line ("<mode> <type> <sha>\t<path>").
func parseLsTreeLine(line string) (mode, objType, sha string, ok bool) {
	meta, _, found := strings.Cut(strings.TrimRight(line, "\n"), "\t")
	if !found {
		return "", "", "", false
	}
	fields := strings.Fields(meta)
	if len(fields) != 3 {
		return "", "", "", false
	}
	return fields[0], fields[1], fields[2], true
}
