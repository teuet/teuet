package nodeagent

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// RootProcess identifies a process holding a node-owned path.
type RootProcess struct {
	PID  int    `json:"pid"`
	Path string `json:"path"`
}

// RootReport describes node-owned disk usage and processes. Unavailable fields carry a reason.
type RootReport struct {
	Bytes       map[string]int64 `json:"bytes"`
	Processes   []RootProcess    `json:"processes"`
	Unavailable string           `json:"unavailable,omitempty"`
}

// InspectRoots reports apparent file bytes and processes under roots. A root may be a link; links
// below it are not followed.
func InspectRoots(roots ...string) RootReport {
	r := inspectRootUsage(context.Background(), roots...)
	var err error
	r.Processes, err = rootProcesses(roots)
	if err != nil {
		r.Unavailable = err.Error()
	}
	return r
}

func inspectRootUsage(ctx context.Context, roots ...string) RootReport {
	r := RootReport{Bytes: make(map[string]int64)}
	for _, root := range roots {
		if ctx.Err() != nil {
			return r
		}
		if root == "" {
			continue
		}
		size, err := rootBytes(ctx, root)
		if err != nil && !os.IsNotExist(err) {
			r.Unavailable = err.Error()
		} else {
			r.Bytes[root] = size
		}
	}
	return r
}

// Read directory entries in batches so cancellation is checked even in a large directory.
func rootBytes(ctx context.Context, root string) (int64, error) {
	root = realPath(root)
	info, err := os.Lstat(root)
	if err != nil {
		return 0, err
	}
	if !info.IsDir() {
		if info.Mode().IsRegular() {
			return info.Size(), nil
		}
		return 0, nil
	}
	var size int64
	pending := []string{root}
	for len(pending) > 0 {
		if err := ctx.Err(); err != nil {
			return size, err
		}
		dir := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		f, err := os.Open(dir)
		if err != nil {
			return size, err
		}
		err = walkRootDir(ctx, f, func(entry os.DirEntry) error {
			if entry.IsDir() {
				pending = append(pending, filepath.Join(dir, entry.Name()))
			} else if entry.Type().IsRegular() {
				info, err := entry.Info()
				if err != nil {
					return err
				}
				if info.Mode().IsRegular() {
					size += info.Size()
				}
			}
			return nil
		})
		_ = f.Close()
		if err != nil {
			return size, err
		}
	}
	return size, nil
}

// realPath resolves links in path, or returns it as it is when it does not exist.
func realPath(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	return path
}

func walkRootDir(ctx context.Context, f *os.File, visit func(os.DirEntry) error) error {
	for ctx.Err() == nil {
		entries, err := f.ReadDir(128)
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := visit(entry); err != nil {
				return err
			}
		}
		switch err {
		case io.EOF:
			return nil
		case nil:
		default:
			return err
		}
	}
	return ctx.Err()
}

// Allow a full interval after a scan finishes, even if it took longer than the interval.
const rootReportInterval = 5 * time.Minute

func (a *agent) runRootReports(ctx context.Context) {
	var worktrees, runs string
	if m, ok := a.worktrees.(*gitWorktreeManager); ok {
		worktrees = m.baseDir
	}
	if a.cfg.StateDir != "" {
		runs = filepath.Join(a.cfg.StateDir, "runs")
	}
	inspect := a.inspectRootUsage
	if inspect == nil {
		inspect = inspectRootUsage
	}
	for ctx.Err() == nil {
		if a.rootScan.TryLock() {
			report := inspect(ctx, worktrees, runs, a.cfg.CASRoot)
			if ctx.Err() == nil {
				a.roots.Store(&report)
			}
			a.rootScan.Unlock()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(rootReportInterval):
		}
	}
}

// resolveRepo returns the first configured repository the run names, or none.
func resolveRepo(roots map[domain.ID]string, claims []domain.PathClaim, repoIDs []domain.ID) (domain.ID, string) {
	for _, claim := range claims {
		if root, ok := roots[claim.RepoID]; ok && root != "" {
			return claim.RepoID, root
		}
	}
	for _, id := range repoIDs {
		if root := roots[id]; root != "" {
			return id, root
		}
	}
	return "", ""
}
