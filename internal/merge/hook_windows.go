package merge

import "errors"

func repositoryProtectionSupported() error {
	return errors.New("Git worktree protection is not yet supported on Windows")
}
