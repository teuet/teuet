package dispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// SeenByL3Code marks the recorded approval of a supervisor that replaces the review of a report
// (SPEC §4.4), and is the reason the Review stage shows for it.
const SeenByL3Code = "seen_by_l3"

// SeenByL3 returns the approval in verdicts that replaces the review of d's current delivery, or
// nil. rows holds the verdict events of the item; a later delivery or goal ends the approval.
func SeenByL3(d domain.Dossier, rows []domain.AuditRow, verdicts []domain.Verdict) *domain.Verdict {
	if d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev {
		return nil
	}
	i := slices.IndexFunc(verdicts, func(v domain.Verdict) bool {
		return v.IntentRev == d.Intent.Rev && v.ArtifactSHA256 == d.Delivery.ArtifactSHA256 && v.DeniedAt == nil &&
			!v.CreatedAt.Before(d.Delivery.DeliveredAt) && slices.ContainsFunc(rows, func(row domain.AuditRow) bool {
			return row.Kind == domain.EventVerdictRecorded && row.EntityID == v.ID && row.Detail.ReasonCode == SeenByL3Code
		})
	})
	if i < 0 {
		return nil
	}
	return &verdicts[i]
}

// TaskReport is the task type of an item whose paths_hint names its report, not code it changes.
const TaskReport = "report"

// NotOnlyReport says why the current delivery of d may hold more than a report, or "" when it is a
// bundle or changes only the report paths that the item named when it was filed.
func NotOnlyReport(ctx context.Context, tx store.Reader, d domain.Dossier) (string, error) {
	if d.Bundled() {
		return "", nil
	}
	if !strings.EqualFold(strings.TrimSpace(d.TaskType), TaskReport) {
		return "it changes a repository and was not filed with task type " + TaskReport + ", which makes its paths_hint the paths of a report", nil
	}
	report, err := filedPaths(ctx, tx, d)
	if err != nil {
		return "", err
	}
	if len(report) == 0 {
		return "the item did not name the paths of its report in every repository when it was filed", nil
	}
	raw, err := deliveryChange(ctx, tx, d, FileStatsField)
	if err != nil {
		return "", err
	}
	var files []domain.FileStat
	if raw != nil {
		if err := json.Unmarshal(raw, &files); err != nil {
			return "", err
		}
	}
	if len(files) == 0 {
		return "the files it changed are not known", nil
	}
	for _, file := range files {
		if !slices.Contains(report, normalizePath(file.Path)) {
			return fmt.Sprintf("it changes %s, which the item did not name as its report when it was filed", file.Path), nil
		}
	}
	return "", nil
}

// filedPaths returns the paths_hint of the item as it was filed, as its delivery names them, or nil
// unless every repository has some. L0 adds each delivered path to the present paths_hint, so the
// first recorded change of the targets tells what stood there before.
func filedPaths(ctx context.Context, tx store.Reader, d domain.Dossier) ([]string, error) {
	rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID})
	if err != nil {
		return nil, err
	}
	targets := d.RepoTargets
filed:
	for _, row := range rows {
		for _, change := range row.Detail.Changes {
			if change.Field == "repo_targets" {
				targets = nil
				if err := json.Unmarshal(change.Before, &targets); err != nil {
					return nil, err
				}
				break filed
			}
		}
	}
	dirs, err := repoDirs(ctx, tx, d)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, target := range d.RepoTargets {
		i := slices.IndexFunc(targets, func(t domain.RepoTarget) bool { return t.RepoID == target.RepoID })
		if i < 0 {
			return nil, nil
		}
		paths := normalizePaths(targets[i].PathsHint)
		if len(paths) == 0 {
			return nil, nil
		}
		for _, p := range paths {
			if dir := dirs[target.RepoID]; dir != "" {
				p = dir + "/" + p
			}
			out = append(out, p)
		}
	}
	return out, nil
}
