package cli

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
	"golang.org/x/sys/windows"
)

func platformToolChecks(ctx context.Context, cfg nodeRunConfig) []doctorCheck {
	git := checkPathTool("git")
	if !git.OK {
		git.Hint = "winget install --id Git.Git -e"
	}
	checks := []doctorCheck{git}
	if git.OK {
		sh, err := plugin.ShellPath()
		check := doctorCheck{Name: "Git for Windows sh", OK: err == nil, Detail: sh}
		if err != nil {
			check.Detail = err.Error()
			check.Hint = "winget install --id Git.Git -e --force"
		}
		checks = append(checks, check)
		if len(cfg.RepoRoots) == 0 {
			checks = append(checks, checkGitLongPaths(ctx, ""))
		}
		for _, id := range slices.Sorted(maps.Keys(cfg.RepoRoots)) {
			if root := cfg.RepoRoots[id]; root != "" {
				checks = append(checks, checkGitLongPaths(ctx, root))
			}
		}
	}
	// A custom adapter can qualify without a separate bundled vendor CLI.
	if len(cfg.Runtimes) == 0 {
		specs, _ := detectRuntimes()
		check := doctorCheck{Name: "agent CLI", OK: len(specs) > 0}
		if check.OK {
			check.Detail = specs[0].Name
		} else {
			check.Hint = "winget install --id Anthropic.ClaudeCode -e"
		}
		checks = append(checks, check)
	}
	return checks
}

func checkGitLongPaths(ctx context.Context, root string) doctorCheck {
	check := doctorCheck{Name: "Git long paths", Detail: root}
	args := []string{"config"}
	scope := "--local"
	if root == "" {
		// An unbound worker needs the global setting regardless of its current directory.
		scope = "--global"
		args = append(args, scope)
	}
	value, err := merge.RunGitOutput(ctx, func() *exec.Cmd {
		cmd := exec.CommandContext(ctx, "git", append(args, "--type=bool", "--get", "core.longpaths")...)
		cmd.Dir = root
		return cmd
	})
	check.OK = err == nil && strings.TrimSpace(string(value)) == "true"
	if !check.OK {
		prefix := "git"
		if root != "" {
			prefix += " -C " + windows.ComposeCommandLine([]string{root})
		}
		check.Hint = prefix + " config " + scope + " core.longpaths true"
	}
	return check
}

func platformWriteChecks(home string, cfg nodeRunConfig) []doctorCheck {
	checks := []doctorCheck{checkWriteAccess(home), checkWriteAccess(os.TempDir())}
	for _, id := range slices.Sorted(maps.Keys(cfg.RepoRoots)) {
		if root := cfg.RepoRoots[id]; root != "" {
			checks = append(checks, checkWriteAccess(root))
		}
	}
	return checks
}

func checkWriteAccess(path string) doctorCheck {
	check := doctorCheck{Name: "write access", Detail: path}
	f, err := os.CreateTemp(path, ".teuet-doctor-")
	if err == nil {
		closeErr := f.Close()
		err = os.Remove(f.Name())
		if closeErr != nil {
			err = closeErr
		}
	}
	check.OK = err == nil
	if err != nil {
		check.Detail = fmt.Sprintf("%s (%s)", path, err)
		if user, tokenErr := windows.GetCurrentProcessToken().GetTokenUser(); tokenErr == nil {
			check.Hint = fmt.Sprintf(`icacls "%s" /grant "*%s:(OI)(CI)M"`, filepath.Clean(path), user.User.Sid.String())
		}
	}
	return check
}
