package merge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

const workspaceLinksFile = "teuet-linked-objects"

// CloneWorkspace creates a standalone local clone at a new path, with no checkout or
// remote. Keep Git's local clone path even when copying: a round can need objects
// named by a local tracking ref or a delivery ID, outside the advertised branches.
func CloneWorkspace(ctx context.Context, source, path string, linkObjects bool, cloneConfig ...string) error {
	source, err := filepath.Abs(source)
	if err != nil {
		return err
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return err
	}
	objects, err := RunGit(ctx, source, "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return err
	}
	packs := filepath.Join(strings.TrimSpace(objects), "pack")
	packNames := func() ([]string, error) {
		entries, err := os.ReadDir(packs)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		var names []string
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".pack") {
				names = append(names, entry.Name())
			}
		}
		return names, err
	}

	// Git for Windows (or Go's removal of read-only files there) can change the
	// attributes of an object through its other link. Use private files on Windows.
	linkObjects = linkObjects && runtime.GOOS != "windows"
	var lastErr error
	for _, link := range []bool{linkObjects, false} {
		before, err := packNames()
		if err != nil {
			return err
		}
		if err := os.Mkdir(path, 0o700); err != nil {
			return err
		}
		args := []string{"clone", "--no-checkout", "--dissociate"}
		if !link {
			args = append(args, "--no-hardlinks")
		}
		_, err = RunGit(ctx, source, slices.Concat(args, cloneConfig, []string{"--", source, path})...)
		if err == nil {
			after, listErr := packNames()
			err = listErr
			if err == nil && !slices.Equal(before, after) {
				// A local clone can miss objects when repack replaces loose files or
				// packs during its directory walk, even if Git reports success.
				err = errors.New("source packs changed during workspace clone")
			}
			if err == nil {
				_, err = RunGit(ctx, path, "remote", "remove", "origin")
			}
			if err == nil && link {
				err = os.WriteFile(filepath.Join(path, ".git", workspaceLinksFile), []byte(source), 0o600)
			}
		}
		if err == nil {
			return nil
		}
		if cleanupErr := os.RemoveAll(path); cleanupErr != nil || ctx.Err() != nil {
			return errors.Join(err, cleanupErr, ctx.Err())
		}
		// Retry a failed local clone, including a race with source maintenance.
		lastErr = err
	}
	return fmt.Errorf("clone workspace: %w", lastErr)
}

// PrivatizeWorkspace breaks any hard links from CloneWorkspace before a
// runtime with narrower filesystem access resumes it, preserving its session.
// Links to the objects of the repository own stay.
func PrivatizeWorkspace(ctx context.Context, gitDir, own string) error {
	marker := filepath.Join(gitDir, workspaceLinksFile)
	source, err := os.ReadFile(marker)
	if errors.Is(err, os.ErrNotExist) || err == nil && string(source) == own {
		return nil
	}
	if err != nil {
		return err
	}
	err = filepath.WalkDir(filepath.Join(gitDir, "objects"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil || entry.IsDir() {
			return err
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("unexpected file in workspace objects: %s", path)
		}
		return replaceWithCopy(gitDir, path)
	})
	if err != nil {
		return err
	}
	return os.Remove(marker)
}

// Replace each file atomically so an interrupted copy leaves every object readable.
func replaceWithCopy(gitDir, path string) error {
	src, err := os.Open(path)
	if err != nil {
		return err
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(gitDir, ".teuet-object-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, copyErr := io.Copy(tmp, src)
	if err := errors.Join(copyErr, tmp.Chmod(info.Mode().Perm()), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
