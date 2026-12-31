package kernel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
)

// commitLedger is what the ledger holds about the commits of one item.
type commitLedger struct {
	links     []domain.ArtifactLink
	artifacts map[domain.Hash]domain.Artifact
	recorded  map[domain.ID][]domain.DeliveryCommit // by run
}

// CommitText renders a commit artifact of the item the way git shows a commit: object ID,
// indented message and diff. A delivery over several repositories renders each of its commits.
// What was not recorded is said in a line of its own, so the text never holds only the ID.
func (s *service) CommitText(ctx context.Context, dossierID domain.ID, sha256 domain.Hash) (string, []byte, error) {
	if !validHash(sha256) {
		return "", nil, invalid("invalid artifact hash")
	}
	if s.cfg.CAS == nil {
		return "", nil, fmt.Errorf("%w: CAS is unavailable", cas.ErrNotFound)
	}
	ledger, err := read(ctx, s.cfg.ReadDB, func(r store.Reader) (commitLedger, error) {
		return loadCommitLedger(ctx, r, dossierID)
	})
	if err != nil {
		return "", nil, err
	}
	if ledger.artifacts[sha256].Type != domain.ArtifactCommit {
		return "", nil, store.ErrNotFound
	}
	content, err := s.cfg.CAS.Get(ctx, sha256)
	if err != nil {
		return "", nil, err
	}
	commits := []domain.Hash{sha256}
	if manifest, ok := bytes.CutPrefix(content, []byte("commit-set\x001\x00")); ok {
		var repos []domain.RepositoryDelivery
		if domain.SHA256Hex(content) != sha256 || json.Unmarshal(manifest, &repos) != nil {
			return "", nil, cas.ErrDigestMismatch
		}
		commits = commits[:0]
		for _, repo := range repos {
			commits = append(commits, repo.CommitSHA256)
		}
	}
	var name string
	var text strings.Builder
	for _, commit := range commits {
		if commit != sha256 {
			if content, err = s.cfg.CAS.Get(ctx, commit); err != nil {
				return "", nil, err
			}
		}
		oid, err := plugin.ParseCommit(commit, content)
		if err != nil {
			return "", nil, cas.ErrDigestMismatch
		}
		record := ledger.record(commit)
		var patch []byte
		if artifact, ok := ledger.artifacts[record.PatchSHA256]; ok && validateArtifact(artifact) == nil {
			if patch, err = storedBody(ctx, s.cfg.CAS, artifact); err != nil {
				return "", nil, err
			}
		}
		if name == "" {
			name = oid[:7] + ".patch"
		} else {
			text.WriteString("\n")
		}
		writeCommit(&text, oid, redact(record.Message), redact(string(patch)))
	}
	return name, []byte(text.String()), nil
}

func loadCommitLedger(ctx context.Context, r store.Reader, dossierID domain.ID) (commitLedger, error) {
	links, err := r.ArtifactLinks(ctx, dossierID)
	if err != nil {
		return commitLedger{}, err
	}
	ledger := commitLedger{links: links, artifacts: map[domain.Hash]domain.Artifact{}, recorded: map[domain.ID][]domain.DeliveryCommit{}}
	for _, link := range links {
		if _, seen := ledger.artifacts[link.ArtifactSHA256]; seen {
			continue
		}
		if ledger.artifacts[link.ArtifactSHA256], err = r.Artifact(ctx, link.ArtifactSHA256); err != nil {
			return commitLedger{}, err
		}
	}
	rows, err := r.Audit(ctx, store.AuditFilter{DossierID: &dossierID, Kinds: []domain.EventKind{domain.EventRunCompleted}})
	if err != nil {
		return commitLedger{}, err
	}
	for _, row := range rows {
		for _, change := range row.Detail.Changes {
			var commits []domain.DeliveryCommit
			if change.Field == domain.DeliveryCommitsField && json.Unmarshal(change.After, &commits) == nil {
				ledger.recorded[row.EntityID] = commits
			}
		}
	}
	return ledger, nil
}

// record answers which patch and message belong to a commit: what the newest run that linked
// it handed over, else the patch of the newest run that linked one commit and one patch, which
// is how a delivery to one repository looked before nodes handed the pair over.
func (l commitLedger) record(commit domain.Hash) domain.DeliveryCommit {
	paired := domain.DeliveryCommit{CommitSHA256: commit}
	for _, link := range slices.Backward(l.links) {
		if link.RunID == nil || link.ArtifactSHA256 != commit {
			continue
		}
		for _, record := range l.recorded[*link.RunID] {
			if record.CommitSHA256 == commit {
				return record
			}
		}
		if paired.PatchSHA256 == "" {
			paired.PatchSHA256 = l.onlyPatch(*link.RunID)
		}
	}
	return paired
}

// onlyPatch is the patch of a run that linked exactly one commit and one patch.
func (l commitLedger) onlyPatch(run domain.ID) domain.Hash {
	var patch domain.Hash
	count := map[domain.ArtifactType]int{}
	seen := map[domain.Hash]bool{}
	for _, link := range l.links {
		if link.RunID == nil || *link.RunID != run || seen[link.ArtifactSHA256] {
			continue
		}
		seen[link.ArtifactSHA256] = true
		kind := l.artifacts[link.ArtifactSHA256].Type
		count[kind]++
		if kind == domain.ArtifactPatch {
			patch = link.ArtifactSHA256
		}
	}
	if count[domain.ArtifactCommit] != 1 || count[domain.ArtifactPatch] != 1 {
		return ""
	}
	return patch
}

func writeCommit(text *strings.Builder, oid, message, patch string) {
	text.WriteString("commit " + oid + "\n\n")
	if message == "" {
		text.WriteString("The commit message was not recorded.\n")
	}
	for line := range strings.Lines(message) {
		text.WriteString(strings.TrimRight("    "+line, " \t\r\n") + "\n")
	}
	text.WriteString("\n")
	if patch == "" {
		text.WriteString("No patch was recorded for this commit.\n")
		return
	}
	text.WriteString(strings.TrimRight(patch, "\n") + "\n")
}
