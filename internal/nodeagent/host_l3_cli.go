package nodeagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
)

// runtimeCacheWriteReadRatio reads the vendor's cache write-to-read cost ratios (default/5m and
// optional 1h) from the vendor's runtime adapter handshake, returning nils when unavailable (SPEC §7.8).
func runtimeCacheWriteReadRatio(ctx context.Context, host plugin.Host, vendor string) (*float64, *float64) {
	if host == nil || strings.TrimSpace(vendor) == "" {
		return nil, nil
	}
	name := "teuet-runtime-" + vendor
	var cmd string
	if exe, err := os.Executable(); err == nil {
		cand := filepath.Join(filepath.Dir(exe), name)
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			cmd = cand
		}
	}
	if cmd == "" {
		var err error
		if cmd, err = exec.LookPath(name); err != nil {
			return nil, nil
		}
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rt, err := host.StartRuntime(probeCtx, cmd)
	if err != nil {
		return nil, nil
	}
	hs := rt.Handshake()
	_ = rt.Close()
	return hs.CacheWriteReadRatio, hs.CacheWriteReadRatio1h
}

// l3CLI runs this node's own `teuet` commands for the hosted member (SPEC §7.8) rather than
// duplicating them here. The process may use another home than its environment selects, so
// target names the home and the server, and L0 refuses a wait for anybody but the member.
type l3CLI struct {
	program string
	target  []string
	member  domain.ID
}

// ownProgram names the program that this process runs, whatever PATH holds, also after an
// upgrade replaced or removed its file. The link of the Linux kernel still reaches it then;
// elsewhere the host keeps a copy from its start.
func ownProgram(cfg Config) string {
	if runtime.GOOS == "linux" {
		return "/proc/self/exe"
	}
	exe, err := os.Executable()
	kept := filepath.Join(cfg.StateDir, "l3-program-"+string(cfg.HostL3.Member))
	if err == nil {
		err = copyFile(exe, kept)
	}
	if err != nil {
		if cfg.Stderr != nil {
			fmt.Fprintf(cfg.Stderr, "keep a copy of the host's program: %v\n", err)
		}
		return exe // it works until the file changes
	}
	return kept
}

// ownTeuetBin returns a private directory holding only this node's executable as
// "teuet" (or "teuet.exe" on Windows), so a run finds the node's own CLI before any
// older installation on PATH without reordering other tools.
func ownTeuetBin(tmpDir string) string {
	if tmpDir == "" {
		return ""
	}
	exe, err := os.Executable()
	if err != nil || exe == "" {
		return ""
	}
	info, err := os.Stat(exe)
	if err != nil || info.IsDir() {
		return ""
	}
	binDir := filepath.Join(tmpDir, "teuet-bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		return ""
	}
	dst := filepath.Join(binDir, releaseBinaryName)
	if _, err := os.Lstat(dst); err == nil {
		return binDir
	}
	if runtime.GOOS != "windows" {
		err = os.Symlink(exe, dst)
	} else {
		err = os.Link(exe, dst)
	}
	if err != nil {
		if err := copyFile(exe, dst); err != nil {
			return ""
		}
	}
	return binDir
}

// errServerNewer is a read that failed because the server has a newer contract than this program.
var errServerNewer = errors.New("the server is newer")

func (l l3CLI) run(ctx context.Context, args ...string) ([]byte, error) {
	args = slices.Concat(l.target, args)
	out, err := exec.CommandContext(ctx, l.program, args...).Output()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		if bytes.Contains(exit.Stderr, []byte(domain.UpgradeClientAction)) {
			err = errServerNewer
		}
		err = fmt.Errorf("%w: %s", err, bytes.TrimSpace(exit.Stderr))
	}
	return out, err
}

// runL3 runs a `teuet l3` command for the member.
func (l l3CLI) runL3(ctx context.Context, args ...string) ([]byte, error) {
	return l.run(ctx, slices.Concat([]string{"l3"}, args, []string{"--json", "--owner", string(l.member)})...)
}

// brief returns the JSON that the brief file of the hosted session holds.
func (l l3CLI) brief(ctx context.Context) (string, error) {
	out, err := l.runL3(ctx, "brief")
	return string(out), err
}

// journal reads the whole latest journal: the brief carries only its beginning. A member who
// never saved one has an empty journal at version 0.
func (l l3CLI) journal(ctx context.Context) (domain.L3Journal, error) {
	var journal domain.L3Journal
	out, err := l.runL3(ctx, "journal", "show")
	if err != nil {
		if strings.Contains(err.Error(), "(current version is 0)") {
			err = nil
		}
		return journal, err
	}
	return journal, json.Unmarshal(out, &journal)
}

// statusLines returns the lines of `teuet status`.
func (l l3CLI) statusLines(ctx context.Context) ([]domain.StatusLine, error) {
	var view struct {
		Status []domain.StatusLine                 `json:"status"`
		Inbox  domain.Reading[[]domain.InboxGroup] `json:"inbox"`
	}
	out, err := l.run(ctx, "status", "--json")
	if err == nil {
		err = json.Unmarshal(out, &view)
	}
	if err != nil {
		return nil, fmt.Errorf("teuet status: %w", err)
	}
	if view.Inbox.Value != nil {
		// Status shows one inbox entry per item. Include any supervisor question
		// that holds an item but is hidden behind the entry shown there.
		named, waiting := map[domain.ID]bool{}, map[domain.ID]bool{}
		for _, line := range view.Status {
			if line.Ask != nil {
				named[line.Ask.ID] = true
			}
			if line.DossierID != "" && line.Detail != nil {
				waiting[line.Detail.Ref] = true
			}
		}
		for _, group := range *view.Inbox.Value {
			for _, ask := range group.Asks {
				if ask.Addressee != l.member || ask.SupervisorSince == nil || named[ask.ID] || !waiting[ask.ID] {
					continue
				}
				view.Status = append(view.Status, domain.StatusLine{Group: domain.StatusSupervisor, Member: l.member,
					Ref: ask.ID, Why: "ask", Next: "answer", Since: ask.OpenedAt, Ask: &ask,
					SupervisorSince: ask.SupervisorSince, Until: &ask.Deadline})
				named[ask.ID] = true
			}
		}
	}
	return view.Status, nil
}

// wait runs one `teuet l3 wait` after cursor. Its own time limit is no error.
func (l l3CLI) wait(ctx context.Context, cursor int64) (domain.WaitInboxResult, error) {
	var result domain.WaitInboxResult
	out, err := l.runL3(ctx, "wait", "--after", strconv.FormatInt(cursor, 10))
	if json.Unmarshal(out, &result) == nil && result.TimedOut {
		return result, nil
	}
	if err != nil {
		return result, fmt.Errorf("teuet l3 wait: %w", err)
	}
	return result, json.Unmarshal(out, &result)
}
