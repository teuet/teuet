package nodeagent

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/teuet/teuet/internal/domain"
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

func workerGitMessages(ctx context.Context, worktree string, refs ...string) []string {
	var messages []string
	for _, ref := range refs {
		if worktree == "" || ref == "" {
			continue
		}
		message, err := merge.RunGit(ctx, worktree, "show", "-s", "--format=%B", ref, "--")
		if err == nil {
			messages = append(messages, strings.TrimSuffix(message, "\n"))
		}
	}
	return messages
}

func usableWorkerMessage(message string) bool {
	subject, _, _ := strings.Cut(strings.TrimSpace(message), "\n")
	return subject != "" && !strings.HasSuffix(strings.TrimSpace(subject), ":") &&
		!strings.ContainsRune(message, 0) && !merge.ForbiddenCommitMessage(message)
}

func workerCommitMessage(ctx context.Context, worktree, tree, parent, title, answer string, messages []string) string {
	for _, message := range messages {
		if usableWorkerMessage(message) {
			return message
		}
	}
	if usableWorkerMessage(title) {
		return title
	}
	for _, message := range append(messages, answer) {
		for line := range strings.SplitSeq(message, "\n") {
			line = strings.TrimSpace(line)
			if usableWorkerMessage(line) && len(domain.SecretHits("", []byte(line))) == 0 {
				return line
			}
		}
	}

	files, _ := changedFiles(ctx, worktree, parent, tree)
	for _, file := range files {
		area := path.Dir(file)
		if area == "." {
			area = file
		}
		message := fmt.Sprintf("Update %q.", area)
		if usableWorkerMessage(message) && len(domain.SecretHits(area, []byte(area))) == 0 {
			return message
		}
	}
	return "Update the repository files."
}

func writeWorkerCommit(ctx context.Context, worktree, tree, parent string, identity []string, title, answer string, messages []string) (string, error) {
	message := workerCommitMessage(ctx, worktree, tree, parent, title, answer, messages)
	if !strings.HasSuffix(message, "\n") {
		message += "\n"
	}
	args := append(identity, "commit-tree", "--no-gpg-sign", tree, "-p", parent, "-F", "-")
	oid, err := merge.RunGitInput(ctx, worktree, strings.NewReader(message), args...)
	return strings.TrimSpace(oid), err
}
