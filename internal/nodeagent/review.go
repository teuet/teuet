package nodeagent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

// reviewCheckout is what a reviewer needs of one repository of the delivery. dir is its
// directory in the workspace, empty when the delivery has one repository.
type reviewCheckout struct {
	repoID               domain.ID
	root, dir, oid       string
	targetRef, targetOID string
	reviewed             domain.Hash // the commit of the delivery reviewed before, if any
	conflictReview       bool        // true when judging only changes since an approved patch
}

// reviewCheckouts resolves every repository of a reviewer lease before anything is prepared.
func (a *agent) reviewCheckouts(ctx context.Context, pull kernel.PullLeaseResult, roots map[domain.ID]string) ([]reviewCheckout, error) {
	several := len(pull.RepoDirs) > 0
	if pull.ReviewArtifact == "" || len(pull.DeliverySHA256s) != max(1, len(pull.RepoDirs)) || len(pull.RepoIDs) > len(pull.DeliverySHA256s) {
		return nil, errors.New("reviewer lease requires one delivered commit for each repository")
	}
	var out []reviewCheckout
	for _, id := range slices.Sorted(maps.Keys(pull.DeliverySHA256s)) {
		digest := pull.DeliverySHA256s[id]
		r := reviewCheckout{repoID: id, root: roots[id], dir: pull.RepoDirs[id], reviewed: pull.ReviewedSHA256s[id], conflictReview: pull.ConflictReview}
		if !several && digest != pull.ReviewArtifact || several && r.dir == "" ||
			len(pull.RepoIDs) > 0 && !slices.Contains(pull.RepoIDs, id) {
			return nil, errors.New("reviewer delivery does not match the leased artifact and repository")
		}
		if a.worktrees == nil || r.root == "" {
			return nil, fmt.Errorf("reviewer checkout unavailable for repository %s", id)
		}
		var err error
		if r.oid, err = a.readCommit(ctx, digest); err != nil {
			return nil, fmt.Errorf("read reviewer delivery commit: %w", err)
		}
		if ref := strings.TrimSpace(pull.BaseRefs[id]); ref != "" {
			if raw, ok := pull.SharedTargets[id]; ok {
				if url, branch, ok := domain.ParseSharedGit(raw); ok {
					oid, _, err := merge.FetchSharedBranch(ctx, r.root, url, branch, ref)
					if err != nil {
						return nil, fmt.Errorf("fetch shared branch: %w", err)
					}
					r.targetRef, r.targetOID = ref, oid
				}
			}
			if r.targetOID == "" {
				if r.targetRef, r.targetOID, err = resolveMergeTarget(ctx, r.root, ref); err != nil {
					return nil, fmt.Errorf("resolve merge target %q: %w", ref, err)
				}
			}
		}
		// The review compares with the commit the delivery was written on: the target may hold the
		// delivery already.
		if base := pull.DeliveryBases[id]; base != "" && r.targetRef != "" {
			if r.targetOID, err = resolveLocalRef(ctx, r.root, base+"^{commit}"); err != nil {
				return nil, fmt.Errorf("resolve delivery base: %w", err)
			}
		}
		out = append(out, r)
	}
	return out, nil
}

// prepareReview clones each repository at its delivered commit. Several clones share one
// workspace. note is for the prompt: the commit each delivery starts from, and what changed since an
// earlier review.
func (a *agent) prepareReview(ctx context.Context, run domain.Run, reviews []reviewCheckout) (wt Worktree, note string, err error) {
	var workspace, bases, changed string
	if len(reviews) > 1 {
		if workspace, err = a.workspace(run); err != nil {
			return Worktree{}, "", fmt.Errorf("prepare workspace: %w", err)
		}
		bases = "\nBase commit of each directory:\n"
	}
	for _, r := range reviews {
		if wt, err = a.worktrees.Prepare(ctx, r.root, worktreeOwner(run), run.ID, true, r.oid); err != nil {
			return Worktree{}, "", fmt.Errorf("prepare worktree: %w", err)
		}
		if wt.Path == "" {
			return Worktree{}, "", errors.New("prepared reviewer checkout has no path")
		}
		if workspace != "" {
			dir := filepath.Join(workspace, r.dir)
			if err := cas.RetrySharing(func() error { return os.Rename(wt.Path, dir) }); err != nil {
				return Worktree{}, "", fmt.Errorf("prepare workspace: %w", err)
			}
			wt.Path = dir
		}
		if r.targetRef != "" {
			if _, err := merge.RunGit(ctx, wt.Path, "update-ref", r.targetRef, r.targetOID); err != nil {
				return Worktree{}, "", fmt.Errorf("create merge target ref %q: %w", r.targetRef, err)
			}
		}
		head, err := merge.RunGit(ctx, wt.Path, "rev-parse", "--verify", "HEAD")
		if err != nil || strings.TrimSpace(head) != r.oid {
			return Worktree{}, "", errors.New("reviewer checkout is not at the leased delivery commit")
		}
		if workspace != "" {
			base := "unavailable: no common commit with the merge target"
			if out, err := merge.RunGit(ctx, wt.Path, "merge-base", "HEAD", r.targetOID); err == nil {
				base = strings.TrimSpace(out)
			}
			if base == r.oid {
				base = "landed: the merge target already contains this commit, so take its changes from its history"
			}
			bases += "- " + r.dir + ": " + base + "\n"
		}
		if r.reviewed != "" {
			if r.conflictReview {
				changed += "- " + cmp.Or(r.dir, "the repository") + ":\n" + a.patchDiffSince(ctx, wt.Path, r) + "\n"
			} else {
				changed += "- " + cmp.Or(r.dir, "the repository") + ": " + a.changedSince(ctx, wt.Path, r) + "\n"
			}
		}
	}
	if workspace != "" {
		wt = Worktree{Path: workspace}
	}
	if changed != "" {
		if len(reviews) > 0 && reviews[0].conflictReview {
			changed = "\nDifference between the approved patch and the new patch (excluding changes brought by the target branch):\n" + changed
		} else {
			changed = "\nWhat changed since the earlier review (a new base brings changes that are not of this delivery):\n" + changed
		}
	}
	return wt, bases + changed, nil
}

const maxConflictPatchDiffBytes = 32 << 10

// patchDiffSince compares the approved delivery's patch against the new delivery's patch
// (excluding changes brought by the target branch and line-number shifts) so the
// reviewer sees only what changed since approval (SPEC §4.4).
func (a *agent) patchDiffSince(ctx context.Context, clone string, r reviewCheckout) string {
	oid, err := a.readCommit(ctx, r.reviewed)
	if err == nil {
		err = ensureCommit(ctx, clone, r.root, oid)
	}
	if err != nil {
		return "unavailable, the commit reviewed then is not on this machine"
	}
	if oid == r.oid {
		return "no difference between the two patches"
	}
	baseOf := func(commit string) (string, error) {
		if r.targetOID != "" {
			if base, err := gitLine(ctx, clone, "merge-base", commit, r.targetOID); err == nil && base != "" && base != commit {
				return base, nil
			}
		}
		return gitLine(ctx, clone, "rev-parse", "--verify", commit+"^")
	}
	oldBase, err := baseOf(oid)
	if err != nil {
		return "unavailable, base commit of the approved delivery is not on this machine"
	}
	newBase, err := baseOf(r.oid)
	if err != nil {
		return "unavailable, base commit of the new delivery is not on this machine"
	}
	oldPatch, err := merge.RunGit(ctx, clone, "--no-replace-objects", "diff", "--no-renames", "--no-ext-diff",
		"--no-relative", "--ignore-submodules=none", "--unified=0", oldBase, oid, "--")
	if err != nil {
		return "unavailable, could not read the approved patch"
	}
	newPatch, err := merge.RunGit(ctx, clone, "--no-replace-objects", "diff", "--no-renames", "--no-ext-diff",
		"--no-relative", "--ignore-submodules=none", "--unified=0", newBase, r.oid, "--")
	if err != nil {
		return "unavailable, could not read the new patch"
	}
	return diffNormalizedPatches(ctx, oldPatch, newPatch)
}

func diffNormalizedPatches(ctx context.Context, oldPatch, newPatch string) string {
	oldFiles := splitAndNormalizePatch(oldPatch)
	newFiles := splitAndNormalizePatch(newPatch)
	keys := make(map[string]struct{}, len(oldFiles)+len(newFiles))
	for k := range oldFiles {
		keys[k] = struct{}{}
	}
	for k := range newFiles {
		keys[k] = struct{}{}
	}
	var b strings.Builder
	for _, header := range slices.Sorted(maps.Keys(keys)) {
		before, after := oldFiles[header], newFiles[header]
		if before == after {
			continue
		}
		delta, err := diffText(ctx, before, after)
		if err != nil || delta == "" {
			continue
		}
		if b.Len() == 0 {
			b.WriteString("--- approved.patch\n+++ new.patch\n")
		}
		b.WriteString(header)
		b.WriteByte('\n')
		b.WriteString(delta)
		if !strings.HasSuffix(delta, "\n") {
			b.WriteByte('\n')
		}
		if b.Len() >= maxConflictPatchDiffBytes {
			out := b.String()[:maxConflictPatchDiffBytes]
			return out + "\n[patch difference truncated; inspect in the worktree]"
		}
	}
	if b.Len() == 0 {
		return "no difference between the two patches"
	}
	return strings.TrimRight(b.String(), "\n")
}

// splitAndNormalizePatch splits a zero-context diff by file. It drops index lines and replaces
// hunk headings with a separator so neither line shifts nor nearby text from the target branch
// appear in the comparison.
func splitAndNormalizePatch(raw string) map[string]string {
	if raw == "" {
		return nil
	}
	out := make(map[string]string)
	var header string
	var cur strings.Builder
	inHeader := false
	flush := func() {
		if header != "" {
			out[header] = cur.String()
		}
	}
	for line := range strings.SplitSeq(raw, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			flush()
			header = line
			cur.Reset()
			inHeader = true
			continue
		}
		if header == "" {
			continue
		}
		switch {
		case inHeader && strings.HasPrefix(line, "index "):
			continue
		case strings.HasPrefix(line, "@@ "):
			inHeader = false
			line = "@@"
		case inHeader && line == "GIT binary patch":
			inHeader = false
		}
		cur.WriteString(line)
		cur.WriteByte('\n')
	}
	flush()
	return out
}

func diffText(ctx context.Context, before, after string) (string, error) {
	dir, err := os.MkdirTemp("", "teuet-patch-diff-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	p1 := filepath.Join(dir, "approved.patch")
	p2 := filepath.Join(dir, "new.patch")
	if err := os.WriteFile(p1, []byte(before), 0o600); err != nil {
		return "", err
	}
	if err := os.WriteFile(p2, []byte(after), 0o600); err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "git", "diff", "--no-index", "--no-color", "--", p1, p2)
	cmd.Env = append(cmd.Environ(), merge.CommandEnv(ctx)...)
	raw, err := cmd.Output()
	merge.ObserveProcess(ctx, cmd.ProcessState, ctx.Err() != nil)
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			return "", err
		}
	}
	// Drop the 4-line temporary-file header ("diff --git", "index", "---", "+++").
	lines := strings.Split(string(raw), "\n")
	start := 0
	for start < len(lines) && !strings.HasPrefix(lines[start], "@@ ") {
		start++
	}
	return strings.Join(lines[start:], "\n"), nil
}

// changedSince tells a reviewer how to see what a repository changed since the earlier review.
func (a *agent) changedSince(ctx context.Context, clone string, r reviewCheckout) string {
	oid, err := a.readCommit(ctx, r.reviewed)
	if err == nil {
		err = ensureCommit(ctx, clone, r.root, oid)
	}
	switch {
	case err != nil:
		return "unavailable, the commit reviewed then is not on this machine"
	case oid == r.oid:
		return "nothing"
	}
	return "git diff " + oid + " " + r.oid
}

const continuedReview = "This is the session of your last review of this item. Its directory has the same path, clean, at the present delivery. " +
	"Do not read again what you know. Judge what you have not judged yet; of the rest check only what you found and what changed since.\n\n"

const repairPrompt = "Your review is recorded. Now repair what blocks yourself, in this worktree, as one new commit on top of HEAD.\n" +
	"Change only what the findings below name, at most %d changed lines outside tests, and no binary file outside tests. " +
	"For each one that is a wrong behaviour add a test, and see it fail before your change and pass after it. " +
	"Follow the instructions of the repository. The commit lands on top of the author's, so give it a message as the repository asks. Do not amend, push or change branches. " +
	"If it needs more than that, commit nothing: the author then gets the findings.\n%s"

// takeRepair makes the one commit a reviewer put on top of the delivery the delivery of its
// receipt. It stays a commit of its own, because the author's may have landed already.
// L0 decides whether the commit counts (SPEC §4.4).
func (a *agent) takeRepair(ctx context.Context, run domain.Run, clone string, r reviewCheckout, receipt *kernel.RunReceipt) error {
	manager, ok := a.worktrees.(*gitWorktreeManager)
	if !ok {
		return errors.New("no worktree to take it from")
	}
	parents, err := gitLine(ctx, clone, "rev-parse", "HEAD^@")
	if err != nil {
		return err
	}
	if parents != r.oid {
		return errors.New("the reviewer left no single commit on top of the delivery")
	}
	tree, err := gitLine(ctx, clone, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return err
	}
	meta, err := readCommitMetadata(ctx, clone, "HEAD")
	if err != nil {
		return err
	}
	if meta.message, err = merge.RunGitInput(ctx, clone, strings.NewReader(meta.message+"\n"), "interpret-trailers", "--no-divider",
		"--where=end", "--if-exists=addIfDifferent", "--if-missing=add", "--trailer", "Co-Authored-By: "+run.ModelName()+" <teuet@example.invalid>"); err != nil {
		return err
	}
	tip, err := commitWithTree(ctx, clone, tree, meta)
	if err != nil {
		return err
	}
	if _, err := merge.RunGit(ctx, clone, "update-ref", "--no-deref", "HEAD", tip); err != nil {
		return err
	}
	changed, err := merge.RunGit(ctx, clone, "diff", "--numstat", "-z", "--no-renames", r.oid+".."+tip, "--")
	if err != nil {
		return err
	}
	files := domain.ParseGitNumstat(changed)
	if len(files) == 0 {
		return errors.New("the commit of the reviewer changes nothing")
	}
	if err := manager.publishWorker(ctx, r.root, Worktree{Path: clone, Branch: domain.FleetBranch(worktreeOwner(run), run.ID)}); err != nil {
		return err
	}
	commit, err := a.putCommit(tip)
	if err != nil {
		return err
	}
	receipt.Artifacts = append(receipt.Artifacts, commit)
	receipt.DeliverySHA256, receipt.Review.Repair = &commit.SHA256, files
	// The rest describes the whole delivery, as the receipt of its author did.
	if base, err := gitLine(ctx, clone, "merge-base", tip, r.targetOID); err == nil {
		receipt.DeliveryBases = map[domain.ID]string{r.repoID: base}
		receipt.PatchIdentity = merge.PatchIdentity(ctx, clone, base, tip)
		a.describeChange(ctx, clone, tip, base, commit.SHA256, receipt)
		for _, f := range receipt.FileStats {
			receipt.ChangedPaths = append(receipt.ChangedPaths, f.Path)
		}
	}
	return nil
}

// worktreeOwner is the item whose worktrees a run belongs to, or the run itself without one.
func worktreeOwner(run domain.Run) domain.ID {
	if run.DossierID != nil {
		return *run.DossierID
	}
	return run.ID
}

// commitWithTree writes a commit over tree with the parents, author, committer and message of
// meta.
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

// commitMetadata is a commit's parent list, author, committer, and full raw message
// (subject and body, trailers included), read so a replacement commit over another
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

const reviewReasonLimit = 4000

var reviewOutputSchema = json.RawMessage(`{"type":"object","additionalProperties":false,"required":["disposition","findings","conclusion"],"properties":{"disposition":{"type":"string","enum":["approve","request_changes"]},"findings":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["location","reach","effect","fix_lines","scenario"],"properties":{"location":{"type":"string"},"reach":{"type":"string","enum":["ordinary","unusual"]},"effect":{"type":"string","enum":["goal_unmet","fails","data_or_security","other"]},"fix_lines":{"type":"integer"},"scenario":{"type":"string"}}}},"conclusion":{"type":"string"}}}`)

// ParseReview extracts a reviewer's conclusion from one source: structured JSON output
// when present (without scanning text for markers), or the Finding and Review-Disposition
// lines otherwise. Long reasons and conclusions are cut from the middle after reading the result.
func ParseReview(output string, structured json.RawMessage, allowGoalWrong ...bool) *kernel.ReviewDisposition {
	if raw := strings.TrimSpace(string(structured)); raw != "" {
		return parseStructuredReview([]byte(raw), allowGoalWrong...)
	}
	if trimmed := stripJSONFence(strings.TrimSpace(output)); strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") {
		if parsed := parseStructuredReview([]byte(trimmed), allowGoalWrong...); parsed != nil {
			return parsed
		}
	}
	decision, reason := reviewDecision(output, allowGoalWrong...)
	if decision == "" {
		return nil
	}
	review := &kernel.ReviewDisposition{Decision: decision, Findings: findingLines(reason), FindingAnswers: answers(output, "Finding-Answer")}
	if decision != domain.DecisionApprove {
		review.Reason = plugin.CutMiddle(reason, reviewReasonLimit)
	}
	return review
}

// findingLines reads the lines "Finding: reach | effect | fix_lines | location | scenario" of a
// review. A line that lacks some of them gives a finding that lacks them too.
func findingLines(text string) []domain.ReviewFinding {
	var out []domain.ReviewFinding
	for _, line := range strings.Split(text, "\n") {
		value, ok := strings.CutPrefix(strings.TrimLeft(line, "-*` \t"), "Finding:")
		if !ok {
			continue
		}
		parts := strings.SplitN(value, "|", 5)
		parts = append(parts, make([]string, 5-len(parts))...)
		for i := range parts {
			parts[i] = strings.Trim(parts[i], "*` \t\r")
		}
		f := domain.ReviewFinding{
			Reach: domain.FindingReach(parts[0]), Effect: domain.FindingEffect(parts[1]), Location: parts[3], Scenario: parts[4],
		}
		if n, err := strconv.Atoi(parts[2]); err == nil {
			f.FixLines = &n
		}
		out = append(out, f)
	}
	return out
}

func stripJSONFence(s string) string {
	if nl := strings.IndexByte(s, '\n'); strings.HasPrefix(s, "```") && strings.HasSuffix(s, "```") && nl >= 0 {
		return strings.TrimSpace(s[nl+1 : len(s)-3])
	}
	return s
}

func parseStructuredReview(raw []byte, allowGoalWrong ...bool) *kernel.ReviewDisposition {
	var payload struct {
		Disposition string                 `json:"disposition"`
		Findings    []domain.ReviewFinding `json:"findings"`
		Conclusion  string                 `json:"conclusion"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return nil
	}
	goalWrong := len(allowGoalWrong) > 0 && allowGoalWrong[0]
	var decision domain.Decision
	switch strings.TrimSpace(payload.Disposition) {
	case "approve":
		decision = domain.DecisionApprove
	case "request_changes":
		decision = domain.DecisionReject
	case "goal_wrong":
		if goalWrong {
			decision = domain.DecisionModify
		}
	}
	if decision == "" {
		return nil
	}
	conclusion, _ := domain.RedactText(strings.TrimSpace(payload.Conclusion))
	conclusion = plugin.CutMiddle(conclusion, reviewReasonLimit)
	findings := make([]domain.ReviewFinding, 0, len(payload.Findings))
	var reasonLines []string
	for _, f := range payload.Findings {
		f.Location, _ = domain.RedactText(strings.TrimSpace(f.Location))
		f.Scenario, _ = domain.RedactText(strings.TrimSpace(f.Scenario))
		findings = append(findings, f)
		reasonLines = append(reasonLines, f.Text())
	}
	out := &kernel.ReviewDisposition{Decision: decision, Conclusion: conclusion, Findings: findings, FindingAnswers: answers(payload.Conclusion, "Finding-Answer")}
	if decision == domain.DecisionReject || decision == domain.DecisionModify {
		if conclusion != "" {
			reasonLines = append(reasonLines, conclusion)
		}
		out.Reason = plugin.CutMiddle(strings.Join(reasonLines, "\n"), reviewReasonLimit)
	}
	return out
}

// reviewDecision accepts matching dispositions ending the reviewer output, and returns the redacted
// text before the last one.
func reviewDecision(output string, allowGoalWrong ...bool) (domain.Decision, string) {
	goalWrong := len(allowGoalWrong) > 0 && allowGoalWrong[0]
	lines := strings.Split(strings.TrimSpace(output), "\n")
	last := len(lines) - 1
	final := strings.TrimSpace(lines[last])
	start := 0
	for i, line := range lines[:last] {
		switch disposition := strings.TrimSpace(line); disposition {
		case "Review-Disposition: approve", "Review-Disposition: request_changes", "Review-Disposition: goal_wrong":
			if disposition == "Review-Disposition: goal_wrong" && !goalWrong {
				continue
			}
			if disposition != final {
				return "", ""
			}
			start = i + 1
		}
	}
	text, _ := domain.RedactText(strings.TrimSpace(strings.Join(lines[start:last], "\n")))
	switch {
	case final == "Review-Disposition: approve":
		return domain.DecisionApprove, text
	case final == "Review-Disposition: request_changes":
		return domain.DecisionReject, text
	case final == "Review-Disposition: goal_wrong" && goalWrong:
		return domain.DecisionModify, text
	}
	return "", ""
}

// reviewCitationPattern matches a file:line or file#Lline location (with optional range)
// such as internal/nodeagent/agent.go:123 or file:///work/checkout/data/table.json#L1-L433,
// the deterministic citation shapes the reviewer brief or runtime may emit (SPEC; dossier
// id-BLHZTHEIH3VLZMVIAUEE6OS37D).
var reviewCitationPattern = regexp.MustCompile(`([\w./%-]+\.[A-Za-z0-9_]+)(?::\d+(?:-\d+)?|#L\d+(?:-L?\d+)?)`)

// reviewCitesChangedFile reports whether output names at least one file:line or file#Lline
// location in a file the delivery changed: the deterministic evidence check a reviewer's receipt
// must pass before it is recorded as a success, rather than trusting that a model that never
// saw the diff happened to review it anyway (dossier id-BLHZTHEIH3VLZMVIAUEE6OS37D). An empty
// changed list means the delivery's own changed-path record is unavailable, so the check cannot
// be applied; it never fails a review on data it did not cause to go missing. Likewise, an
// adapter that reported no review text at all is unchanged by this check: this is a check on
// the evidence a review's own prose cites, not a requirement that a reviewer say anything.
// dirs are the directories of a workspace with several repositories: a path that leaves its
// directory out could name a file of any of them, so it cites none.
func reviewCitesChangedFile(output string, changed []string, dirs ...string) bool {
	if len(changed) == 0 || strings.TrimSpace(output) == "" {
		return true
	}
	for _, m := range reviewCitationPattern.FindAllStringSubmatch(output, -1) {
		path := m[1]
		if unescaped, err := url.PathUnescape(path); err == nil {
			path = unescaped
		}
		for _, c := range changed {
			if path == c || strings.HasSuffix(path, "/"+c) || len(dirs) == 0 && strings.HasSuffix(c, "/"+path) {
				return true
			}
		}
	}
	// A clean review has no defect line to point at; naming a changed file it read (as a whole
	// path token, e.g. `docs/SETUP.md`) is still evidence the delivery was in front of it.
	for _, c := range changed {
		if changedPathToken(c).MatchString(output) {
			return true
		}
	}
	return false
}

// changedPathToken matches path c as a whole token: not as a suffix of a longer path or name.
func changedPathToken(c string) *regexp.Regexp {
	return regexp.MustCompile(`(^|[^\w./-])` + regexp.QuoteMeta(c) + `($|[^\w/-])`)
}

// reviewerReportsNoDelivery reports whether a reviewer's own output says its checkout never
// carried the delivery it was leased to review: this node's environment failed to hand it a
// real checkout, not a finding about the change itself (dossier id-BLHZTHEIH3VLZMVIAUEE6OS37D).
func reviewerReportsNoDelivery(output string) bool {
	lower := strings.ToLower(output)
	for _, phrase := range [...]string{
		"no delivery diff",
		"no delivery to inspect",
		"could not see the delivery",
		"cannot see the delivery",
		"does not contain this delivery",
		"no delivery diff to inspect",
	} {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

// resolveMergeTarget resolves a brief's merge target ref in the source repository so the
// reviewer's isolated clone can expose that ref without adding a remote or fetching again.
func resolveMergeTarget(ctx context.Context, repoRoot, targetRef string) (refName, oid string, err error) {
	oid, err = merge.RunGit(ctx, repoRoot, "rev-parse", "--verify", "--end-of-options", targetRef+"^{commit}")
	if err != nil {
		return "", "", err
	}
	fullRef, err := merge.RunGit(ctx, repoRoot, "rev-parse", "--symbolic-full-name", "--verify", "--end-of-options", targetRef)
	if err != nil {
		return "", "", err
	}
	fullRef = strings.TrimSpace(fullRef)
	if !strings.HasPrefix(fullRef, "refs/") {
		return "", strings.TrimSpace(oid), nil
	}
	return fullRef, strings.TrimSpace(oid), nil
}

func readCommentReview(output string, review *kernel.ReviewDisposition) {
	for _, line := range strings.Split(output, "\n") {
		switch key, value, _ := strings.Cut(strings.TrimSpace(line), ": "); key {
		case "Comment-Assessment":
			review.Assessment = value
		case "Correction":
			review.Correction = value
		}
	}
	review.CommentAnswers = answers(output, "Comment-Decision")
}

// answers reads the lines "key: <ID> | <decision> | <reason>" of a review.
func answers(text, key string) []domain.CommentAnswer {
	var out []domain.CommentAnswer
	for _, line := range strings.Split(text, "\n") {
		value, ok := strings.CutPrefix(strings.TrimSpace(line), key+": ")
		if parts := strings.SplitN(value, " | ", 3); ok && len(parts) == 3 {
			out = append(out, domain.CommentAnswer{ID: parts[0], Decision: parts[1], Reason: parts[2]})
		}
	}
	return out
}
