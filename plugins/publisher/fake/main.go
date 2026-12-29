// Command fake is the deterministic publisher for tests and fault drills (SPEC §12.3).
//
// It keeps its external state as files in $TEUET_FAKE_PUBLISHER_DIR and has no
// credentials. With no arguments it serves one call: it reads one request line and
// writes the handshake and one reply line. With arguments it plays the people and the
// network on the external side:
//
//	fake merge unchanged|squash <target> <op_id>    (squash changes a commit only)
//	fake land <commit> <target> <op_id>    (merged, and the branch outside holds this commit)
//	fake push <commit> <target> <op_id>    (the change holds this commit from now on)
//	fake edit <file> <target> <op_id>    (overwrites one published file)
//	fake fail-checks <json array> <target> <op_id>
//	fake reject <reason> <target> <op_id>
//	fake unknown <target> <op_id>
//	fake arm lose-reply|rate-limit    (applies to the next call only)
package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
)

const dirEnv = "TEUET_FAKE_PUBLISHER_DIR"

// change is one external change. Status is open, merged, rejected or unknown.
type change struct {
	FailedChecks []domain.PublicationCheckFailure `json:"failed_checks,omitempty"`
	Ref          string                           `json:"ref"`
	OpID         string                           `json:"op_id"`
	Target       string                           `json:"target"`
	Delivery     plugin.PublisherDelivery         `json:"delivery"`
	Status       string                           `json:"status"`
	Merge        string                           `json:"merge,omitempty"` // unchanged or squash
	Observed     string                           `json:"observed,omitempty"`
	Reason       string                           `json:"reason,omitempty"`
	Updates      int                              `json:"updates"`
	Edits        int                              `json:"edits,omitempty"` // changes made by other people
}

type store string

func (s store) path(parts ...string) string {
	return filepath.Join(append([]string{string(s)}, parts...)...)
}

// lock keeps concurrent calls from overwriting each other's changes.
func (s store) lock() (func(), error) {
	if err := os.MkdirAll(s.path(), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(s.path("lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := lockFile(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}

func refFor(target, opID string) string {
	sum := sha256.Sum256([]byte(target + "\x00" + opID))
	return "change-" + hex.EncodeToString(sum[:6])
}

func (s store) load(ref string) (*change, error) {
	raw, err := os.ReadFile(s.path("changes", ref+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var c change
	return &c, json.Unmarshal(raw, &c)
}

func (s store) save(c *change) error {
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return s.writeAtomic(s.path("changes", c.Ref+".json"), raw)
}

// writeAtomic replaces dst via a sibling-filesystem rename in s so a SIGKILL mid-write never
// leaves a truncated file behind and never drops temp files into changes/ or content/.
func (s store) writeAtomic(dst string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.path(), ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Chmod(name, 0o644); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, dst); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

func main() { os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)) }

func run(args []string, in io.Reader, out, errOut io.Writer) int {
	dir := os.Getenv(dirEnv)
	if dir == "" {
		fmt.Fprintln(errOut, dirEnv+" is required")
		return 2
	}
	s := store(dir)
	var err error
	if len(args) > 0 {
		err = s.control(args)
	} else {
		err = s.serve(in, out)
	}
	if err != nil {
		fmt.Fprintln(errOut, err)
		return 1
	}
	return 0
}

func (s store) serve(in io.Reader, out io.Writer) error {
	hs := plugin.Handshake{Kind: plugin.KindPublisher, ContractVersion: plugin.ContractVersion,
		Capabilities: []string{plugin.PublisherPublish, plugin.PublisherQuery, plugin.PublisherWithdraw},
		Deliveries:   []string{plugin.DeliveryCommit, plugin.DeliveryFiles}}
	emit := func(v any) { raw, _ := json.Marshal(v); fmt.Fprintf(out, "%s\n", raw) }
	emit(hs)
	line, err := bufio.NewReader(in).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return err
	}

	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	fault := s.takeFault()
	if fault == "rate-limit" {
		emit(plugin.PublisherReply{Error: &plugin.PublisherError{Class: "transient", Message: "rate limited"}, RetryAfterSeconds: 30})
		return nil
	}
	var req plugin.PublisherRequest
	reply := plugin.PublisherReply{}
	if err := json.Unmarshal(line, &req); err != nil {
		reply.Error = &plugin.PublisherError{Class: "invalid", Message: "malformed request"}
	} else if reply, err = s.handle(req); err != nil {
		reply = plugin.PublisherReply{Error: &plugin.PublisherError{Class: "invalid", Message: err.Error()}}
	}
	if fault == "lose-reply" {
		return errors.New("reply lost")
	}
	emit(reply)
	return nil
}

func (s store) takeFault() string {
	raw, err := os.ReadFile(s.path("fault"))
	if err != nil {
		return ""
	}
	_ = os.Remove(s.path("fault"))
	return strings.TrimSpace(string(raw))
}

func (s store) handle(req plugin.PublisherRequest) (plugin.PublisherReply, error) {
	if req.OpID == "" || req.Target == "" {
		return plugin.PublisherReply{}, errors.New("op_id and target are required")
	}
	ref := refFor(req.Target, req.OpID)
	c, err := s.load(ref)
	if err != nil {
		return plugin.PublisherReply{}, err
	}
	switch req.Op {
	case plugin.PublisherPublish:
		if req.Delivery == nil || (req.Delivery.Commit == nil) == (req.Delivery.Files == nil) {
			return plugin.PublisherReply{}, errors.New("delivery needs exactly one of commit and files")
		}
		if c == nil {
			c = &change{Ref: ref, OpID: req.OpID, Target: req.Target, Status: "open"}
		}
		if c.Status == "open" && (c.Updates == 0 || c.Delivery.SHA256 != req.Delivery.SHA256) {
			if req.Delivery.Files != nil {
				err := errors.Join(os.RemoveAll(s.path("content", ref)), os.CopyFS(s.path("content", ref), os.DirFS(req.Delivery.Files.Path)))
				if err != nil {
					return plugin.PublisherReply{}, err
				}
			}
			c.Delivery, c.Observed, c.FailedChecks = *req.Delivery, "", nil
			c.Updates++
		}
	case plugin.PublisherQuery:
		if c == nil {
			return plugin.PublisherReply{State: plugin.PublisherUnknown, Reason: "no change for this op_id and target"}, nil
		}
		if (req.ObservePath != "") != (c.Delivery.Files != nil) {
			return plugin.PublisherReply{}, errors.New("query does not match the published delivery")
		}
		if c.Delivery.Commit != nil {
			c.Delivery.Commit.Repository = req.Repository
		} else if c.Status == "merged" {
			if err := os.CopyFS(req.ObservePath, os.DirFS(s.path("content", ref))); err != nil {
				return plugin.PublisherReply{}, err
			}
		}
	case plugin.PublisherWithdraw:
		if c == nil || c.Ref != req.ExternalRef {
			return plugin.PublisherReply{}, errors.New("no such change")
		}
		if c.Status == "open" {
			c.Status, c.Reason = "rejected", "withdrawn"
		}
	default:
		return plugin.PublisherReply{}, fmt.Errorf("unknown operation %q", req.Op)
	}
	reply, err := s.describe(c)
	if err != nil {
		return plugin.PublisherReply{}, err
	}
	if req.Op == plugin.PublisherQuery && reply.State == plugin.PublisherSubmitted {
		reply.FailedChecks = c.FailedChecks
	}
	return reply, s.save(c)
}

// describe fetches a merged commit into the repository before it reports committed.
func (s store) describe(c *change) (plugin.PublisherReply, error) {
	switch c.Status {
	case "merged":
		commit := c.Delivery.Commit
		if commit == nil {
			return plugin.PublisherReply{State: plugin.PublisherCommitted, ExternalRef: c.Ref, ResultRef: fmt.Sprintf("version-%d", c.Updates+c.Edits)}, nil
		}
		if c.Observed == "" {
			c.Observed = commit.ID
			if c.Merge == "squash" {
				id, err := gitOut(commit.Repository, "commit-tree", commit.ID+"^{tree}", "-p", commit.Base, "-m", "squashed "+c.Ref)
				if err != nil {
					return plugin.PublisherReply{}, err
				}
				c.Observed = id
			}
		}
		return plugin.PublisherReply{State: plugin.PublisherCommitted, ExternalRef: c.Ref, ObservedCommit: c.Observed, ResultRef: "merged/" + c.Ref}, nil
	case "rejected":
		return plugin.PublisherReply{State: plugin.PublisherRejected, ExternalRef: c.Ref, Reason: c.Reason}, nil
	case "unknown":
		return plugin.PublisherReply{State: plugin.PublisherUnknown, ExternalRef: c.Ref, Reason: "fate cannot be determined"}, nil
	}
	// It costs nothing to ask this place again soon.
	return plugin.PublisherReply{State: plugin.PublisherSubmitted, ExternalRef: c.Ref, ObservedCommit: c.Observed, RetryAfterSeconds: 1}, nil
}

func gitOut(repo string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=alice", "GIT_AUTHOR_EMAIL=alice@example.invalid",
		"GIT_COMMITTER_NAME=alice", "GIT_COMMITTER_EMAIL=alice@example.invalid")
	raw, err := cmd.Output()
	return strings.TrimSpace(string(raw)), err
}

func (s store) control(args []string) error {
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	verb, rest := args[0], args[1:]
	if verb == "arm" && len(rest) == 1 {
		return s.writeAtomic(s.path("fault"), []byte(rest[0]))
	}
	if len(rest) < 2 {
		return fmt.Errorf("usage: %s [arg] <target> <op_id>", verb)
	}
	target, opID := rest[len(rest)-2], rest[len(rest)-1]
	ref := refFor(target, opID)
	c, err := s.load(ref)
	if err != nil {
		return fmt.Errorf("load change %s for %s %s: %w", ref, target, opID, err)
	}
	if c == nil {
		return fmt.Errorf("no change %s for %s %s", ref, target, opID)
	}
	switch {
	case verb == "merge" && len(rest) == 3 && (rest[0] == "unchanged" || rest[0] == "squash"):
		c.Status, c.Merge = "merged", rest[0]
	case verb == "land" && len(rest) == 3 && c.Delivery.Commit != nil:
		c.Status, c.Observed = "merged", rest[0]
	case verb == "push" && len(rest) == 3 && c.Delivery.Commit != nil:
		c.Observed = rest[0]
	case verb == "edit" && len(rest) == 3 && c.Delivery.Files != nil:
		c.Edits++
		if err := s.writeAtomic(s.path("content", c.Ref, rest[0]), []byte("edited outside\n")); err != nil {
			return err
		}
	case verb == "fail-checks" && len(rest) == 3 && c.Delivery.Commit != nil:
		if err := json.Unmarshal([]byte(rest[0]), &c.FailedChecks); err != nil {
			return err
		}
	case verb == "reject" && len(rest) == 3:
		c.Status, c.Reason = "rejected", rest[0]
	case verb == "unknown" && len(rest) == 2:
		c.Status = "unknown"
	default:
		return fmt.Errorf("bad control %q", strings.Join(args, " "))
	}
	return s.save(c)
}
