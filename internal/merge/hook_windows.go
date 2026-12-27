package merge

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/teuet/teuet/internal/powershell"
)

// Git for Windows uses MSYS sh for its hooks. The shell's PPID is 1
// when its parent is native Git, so query the shell's native parent PID.
var verifyHookParent = `        read -r native <"/proc/$$/winpid" || reject "$ref"
        reply=$(TEUET_HOOK_PID="$native" powershell.exe ` + strings.Join(powershell.QueryArgs(`
$native = [int]$env:TEUET_HOOK_PID
$result = (Get-CimInstance Win32_Process -Filter "ProcessId=$native").ParentProcessId
`), " ") + `) || reject "$ref"
        parent=$(printf '%s\n' "$reply" | sed -n 's/^` + powershell.ResultPrefix + `//p' | tr -d '\r')
        [ -n "$parent" ] && [ "$pid" = "$parent" ] || reject "$ref"`

// Git for Windows puts a launcher in PATH. Start the actual Git executable so
// the PID written in the permit is the PID the reference hook will see.
func usePermitGit(ctx context.Context, cmd *exec.Cmd) error {
	if cmd.Err != nil {
		return cmd.Err
	}
	out, _, err := runCommand(ctx, func() *exec.Cmd {
		probe := exec.CommandContext(ctx, cmd.Path, "--exec-path")
		probe.Env = cmd.Env
		return probe
	}, false)
	if err != nil {
		return fmt.Errorf("locate Git for Windows: %w", err)
	}
	execPath := strings.TrimSpace(string(out))
	native := filepath.Join(execPath, "..", "..", "bin", "git.exe")
	if _, err := os.Stat(native); err != nil {
		return fmt.Errorf("locate native Git for Windows: %w", err)
	}
	cmd.Path = native
	return nil
}

const hookAbsolutePattern = "/*|[a-zA-Z]:/*"
const normalizeHookDirectory = `case "$dir" in
    *\\*) dir=$(printf '%s' "$dir" | tr '\\' '/') || exit 1 ;;
esac
`

func samePath(a, b string) bool       { return strings.EqualFold(filepath.Clean(a), filepath.Clean(b)) }
func hookExecutable(os.FileInfo) bool { return true }
func tempEnv(dir string) []string {
	return []string{"TMPDIR=" + dir, "GOTMPDIR=" + dir, "TMP=" + dir, "TEMP=" + dir}
}

func gitDirectoryArgs(dir string) []string {
	return []string{"--no-pager", "-c", "core.longpaths=true", "-C", filepath.ToSlash(dir)}
}
