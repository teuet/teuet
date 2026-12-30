package merge

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

type checkoutFallbackKey struct{}
type checkoutFallback func() (string, error)

// WithCheckoutFallback supplies a disk temporary directory if checkout preparation runs out of space.
func WithCheckoutFallback(ctx context.Context, diskTemp func() (string, error)) context.Context {
	return context.WithValue(ctx, checkoutFallbackKey{}, checkoutFallback(diskTemp))
}

// PrepareCheckout retries preparation on disk after the failed attempt has cleaned up.
func PrepareCheckout(ctx context.Context, prepare func(context.Context) error) error {
	err := prepare(ctx)
	fallback, ok := ctx.Value(checkoutFallbackKey{}).(checkoutFallback)
	if !ok || fallback == nil || ctx.Err() != nil || !CheckoutOutOfSpace(err) {
		return err
	}
	dir, diskErr := fallback()
	if diskErr != nil {
		return errors.Join(err, diskErr)
	}
	return prepare(WithTempDir(context.WithValue(ctx, checkoutFallbackKey{}, checkoutFallback(nil)), dir))
}

// CheckoutOutOfSpace also recognizes space errors reported by Git subprocesses.
func CheckoutOutOfSpace(err error) bool {
	if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) || runtime.GOOS == "windows" &&
		(errors.Is(err, syscall.Errno(112)) || errors.Is(err, syscall.Errno(39))) {
		return true
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		msg := strings.ToLower(string(exit.Stderr))
		return strings.Contains(msg, "no space left on device") || strings.Contains(msg, "not enough space on the disk") ||
			strings.Contains(msg, "disk quota exceeded") ||
			// Git omits the system error when it writes checkout files or the index.
			strings.Contains(msg, "unable to write file") || strings.Contains(msg, "out of diskspace")
	}
	return false
}

// CheckoutCommit fetches a private pack of the selected commits and visible branches and tags.
// Local clone would copy unreachable objects as well when it cannot hard link.
func CheckoutCommit(ctx context.Context, source, path, head, base string, extra ...string) error {
	source, err := filepath.Abs(source)
	if err != nil {
		return err
	}
	if !domain.ValidOID(head) || base != "" && !domain.ValidOID(base) {
		return errors.New("invalid verifier commit")
	}
	format := "sha1"
	if len(head) == 64 {
		format = "sha256"
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		return err
	}
	var config []string
	if runtime.GOOS == "windows" {
		config = []string{"-c", "core.longpaths=true"}
	}
	if _, err := RunGit(ctx, path, append(config, "init", "--object-format="+format)...); err != nil {
		return err
	}
	if len(config) > 0 {
		if _, err := RunGit(ctx, path, "config", "core.longpaths", "true"); err != nil {
			return err
		}
	}
	refs := []string{head, "refs/heads/*:refs/heads/*", "refs/tags/*:refs/tags/*"}
	if base != "" && base != head {
		refs = append(refs, base)
	}
	for _, oid := range extra {
		if oid != "" && oid != head && oid != base {
			refs = append(refs, oid)
		}
	}
	if _, err := RunGit(ctx, path, append([]string{"-c", "fetch.unpackLimit=1", "fetch", "--update-head-ok", "--update-shallow", "--no-tags", "--no-write-fetch-head", "--", source}, refs...)...); err != nil {
		return err
	}
	_, err = RunGit(ctx, path, "checkout", "--detach", head, "--")
	return err
}

// CheckoutScratch shares the verifier's objects for a comparison. A retry on
// disk needs private metadata because the source's filesystem may be full.
func CheckoutScratch(ctx context.Context, source, oid, prefix string, extra ...string) (scratchCtx context.Context, path string, cleanup func(), err error) {
	primary := TempDir(ctx)
	err = PrepareCheckout(ctx, func(ctx context.Context) error {
		scratchCtx = ctx
		root, err := os.MkdirTemp(TempDir(ctx), prefix)
		if err != nil {
			return err
		}
		// Go reports test paths with symlinks resolved, including the short TMPDIR alias.
		realRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			_ = os.RemoveAll(root)
			return err
		}
		path = filepath.Join(realRoot, "checkout")
		cleanup = func() { _ = os.RemoveAll(root) }
		if TempDir(ctx) != primary {
			err = CheckoutCommit(ctx, source, path, oid, "", extra...)
		} else {
			remove := cleanup
			cleanup = func() {
				c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				defer cancel()
				_, _ = RunGit(c, source, "worktree", "remove", "--force", path)
				remove()
			}
			_, err = RunGit(ctx, source, "-c", "core.hooksPath="+os.DevNull, "worktree", "add", "--detach", path, oid)
		}
		if err != nil {
			cleanup()
		}
		return err
	})
	return scratchCtx, path, cleanup, err
}
