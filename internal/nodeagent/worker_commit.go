package nodeagent

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/teuet/teuet/internal/merge"
)

var errWorkerCommitMetadata = errors.New("commit metadata")

func workerCommitIdentity(ctx context.Context, repoRoot string) ([]string, error) {
	var config []string
	for _, role := range []string{"author", "committer"} {
		ident, err := merge.ConfiguredGitIdent(ctx, repoRoot, "GIT_"+strings.ToUpper(role)+"_IDENT")
		name, rest, ok := strings.Cut(strings.TrimSpace(ident), " <")
		email, _, closed := strings.Cut(rest, ">")
		if err != nil || !ok || !closed || name == "" || email == "" || email == "teuet@example.invalid" {
			return nil, fmt.Errorf("%w: no configured Git identity for the repository's %s", errWorkerCommitMetadata, role)
		}
		config = append(config, "-c", role+".name="+name, "-c", role+".email="+email)
	}
	return config, nil
}

func cleanCommitDraft(ctx context.Context, worktree, draft string) string {
	if draft == "" {
		return ""
	}
	clean, _ := merge.RunGitInput(ctx, worktree, strings.NewReader(draft+"\n"), "stripspace", "--strip-comments")
	return clean
}

func workerCommitMessage(ctx context.Context, worktree string, refs ...string) string {
	for _, ref := range refs {
		if worktree == "" || ref == "" {
			continue
		}
		message, err := merge.RunGit(ctx, worktree, "show", "-s", "--format=%B", ref, "--")
		if err == nil && usableWorkerMessage(message) {
			return strings.TrimSuffix(message, "\n")
		}
	}
	return ""
}

func usableWorkerMessage(message string) bool {
	subject, _, _ := strings.Cut(strings.TrimSpace(message), "\n")
	return subject != "" && !strings.HasSuffix(strings.TrimSpace(subject), ":") && !merge.ForbiddenCommitMessage(message)
}

func writeWorkerCommit(ctx context.Context, worktree, tree, parent string, identity []string, messages ...string) (string, error) {
	for _, message := range messages {
		if usableWorkerMessage(message) {
			if !strings.HasSuffix(message, "\n") {
				message += "\n"
			}
			args := append(identity, "commit-tree", "--no-gpg-sign", tree, "-p", parent, "-F", "-")
			oid, err := merge.RunGitInput(ctx, worktree, strings.NewReader(message), args...)
			return strings.TrimSpace(oid), err
		}
	}
	return "", fmt.Errorf("%w: no usable commit message in Git or the item title", errWorkerCommitMetadata)
}
