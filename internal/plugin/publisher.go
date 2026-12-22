package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Publisher operations and states (SPEC §12.3). The contract is experimental.
const (
	PublisherPublish  = "publish"
	PublisherQuery    = "query"
	PublisherWithdraw = "withdraw"

	PublisherSubmitted PublisherState = "submitted"
	PublisherCommitted PublisherState = "committed"
	PublisherRejected  PublisherState = "rejected"
	PublisherUnknown   PublisherState = "unknown"

	publisherReplyLimit = 64 << 10
	publisherDeadline   = 2 * time.Minute // applies only when the caller sets none
)

// ErrBadPublisherReply marks a reply that breaks the contract. Nothing was learned.
var ErrBadPublisherReply = errors.New("invalid publisher reply")

// ErrPublisherUnsupported marks an operation the publisher does not list.
var ErrPublisherUnsupported = fmt.Errorf("%w: operation is not listed", ErrBadHandshake)

var (
	commitIDPattern = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
	sha256Pattern   = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// PublisherState is what the external system says about a change.
type PublisherState string

// PublisherRequest is the one request line. Which fields apply depends on Op.
type PublisherRequest struct {
	Op             string `json:"op"`
	OpID           string `json:"op_id"`
	Target         string `json:"target"`
	Repository     string `json:"repository,omitempty"`
	Commit         string `json:"commit,omitempty"`
	Base           string `json:"base,omitempty"`
	DeliverySHA256 string `json:"delivery_sha256,omitempty"`
	ExternalRef    string `json:"external_ref,omitempty"`
}

// PublisherReply is the one reply line: a state, or an Error and nothing else.
type PublisherReply struct {
	State             PublisherState  `json:"state,omitempty"`
	ExternalRef       string          `json:"external_ref,omitempty"`
	ObservedCommit    string          `json:"observed_commit,omitempty"`
	ResultRef         string          `json:"result_ref,omitempty"`
	Reason            string          `json:"reason,omitempty"`
	Error             *PublisherError `json:"error,omitempty"`
	RetryAfterSeconds int             `json:"retry_after_seconds,omitempty"`
}

// PublisherError is a call that learned nothing: class is transient, auth or invalid.
// The client returns it as an error, never as a state.
type PublisherError struct {
	Class             string `json:"class"`
	Message           string `json:"message"`
	RetryAfterSeconds int    `json:"-"`
}

func (e *PublisherError) Error() string {
	return fmt.Sprintf("publisher %s error: %s", e.Class, e.Message)
}

// CommandPublisher starts the publisher command once per call.
type CommandPublisher struct {
	command string
	args    []string
}

// NewCommandPublisher constructs the local-command publisher client.
func NewCommandPublisher(command string, args ...string) *CommandPublisher {
	return &CommandPublisher{command: strings.TrimSpace(command), args: slices.Clone(args)}
}

func (p *CommandPublisher) Publish(ctx context.Context, req PublisherRequest) (PublisherReply, error) {
	req.Op = PublisherPublish
	return p.call(ctx, req)
}

func (p *CommandPublisher) Query(ctx context.Context, req PublisherRequest) (PublisherReply, error) {
	req.Op = PublisherQuery
	return p.call(ctx, req)
}

// Withdraw fails with ErrPublisherUnsupported when the publisher does not list the operation.
func (p *CommandPublisher) Withdraw(ctx context.Context, req PublisherRequest) (PublisherReply, error) {
	req.Op = PublisherWithdraw
	return p.call(ctx, req)
}

func (p *CommandPublisher) call(ctx context.Context, req PublisherRequest) (PublisherReply, error) {
	if p.command == "" {
		return PublisherReply{}, errors.New("publisher command is not configured")
	}
	if err := validatePublisherRequest(req); err != nil {
		return PublisherReply{}, err
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return PublisherReply{}, err
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, publisherDeadline)
		defer cancel()
	}
	res, runErr := RunDetachedCommand(ctx, "", MergeEnv(nil, nil), append(payload, '\n'), publisherReplyLimit+1, p.command, p.args...)
	if ctx.Err() != nil {
		return PublisherReply{}, fmt.Errorf("publisher %s: %w", req.Op, ctx.Err())
	}
	if runErr != nil && res.Stdout == "" {
		return PublisherReply{}, fmt.Errorf("publisher %s: %w", req.Op, runErr)
	}
	return parsePublisherOutput(req.Op, res.Stdout)
}

func validatePublisherRequest(req PublisherRequest) error {
	bad := func(msg string) error { return fmt.Errorf("publisher %s request: %s", req.Op, msg) }
	if req.OpID == "" || req.Target == "" {
		return bad("op_id and target are required")
	}
	switch req.Op {
	case PublisherPublish:
		if req.Repository == "" || !commitIDPattern.MatchString(req.Commit) || !commitIDPattern.MatchString(req.Base) || !sha256Pattern.MatchString(req.DeliverySHA256) {
			return bad("repository, commit, base and delivery_sha256 must be valid")
		}
	case PublisherQuery:
		if req.Repository == "" {
			return bad("repository is required")
		}
	case PublisherWithdraw:
		if req.ExternalRef == "" {
			return bad("external_ref is required")
		}
	default:
		return bad("unknown operation")
	}
	return nil
}

func parsePublisherOutput(op, stdout string) (PublisherReply, error) {
	if len(stdout) > publisherReplyLimit {
		return PublisherReply{}, fmt.Errorf("%w: output exceeds %d bytes", ErrBadPublisherReply, publisherReplyLimit)
	}
	var lines []string
	for line := range strings.SplitSeq(stdout, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		return PublisherReply{}, fmt.Errorf("%w: no handshake", ErrBadHandshake)
	}
	var hs Handshake
	if err := json.Unmarshal([]byte(lines[0]), &hs); err != nil {
		return PublisherReply{}, fmt.Errorf("%w: %v", ErrBadHandshake, err)
	}
	if err := ValidateHandshake(hs, KindPublisher); err != nil {
		return PublisherReply{}, err
	}
	if !slices.Contains(hs.Capabilities, op) {
		return PublisherReply{}, fmt.Errorf("%w: %s", ErrPublisherUnsupported, op)
	}
	if len(lines) != 2 {
		return PublisherReply{}, fmt.Errorf("%w: want one reply line, got %d", ErrBadPublisherReply, len(lines)-1)
	}
	var reply PublisherReply
	if err := json.Unmarshal([]byte(lines[1]), &reply); err != nil {
		return PublisherReply{}, fmt.Errorf("%w: %v", ErrBadPublisherReply, err)
	}
	return checkPublisherReply(reply)
}

func checkPublisherReply(r PublisherReply) (PublisherReply, error) {
	bad := func(msg string) (PublisherReply, error) {
		return PublisherReply{}, fmt.Errorf("%w: %s", ErrBadPublisherReply, msg)
	}
	if r.RetryAfterSeconds < 0 {
		return bad("negative retry_after_seconds")
	}
	if r.Error != nil {
		if r.State != "" || !slices.Contains([]string{"transient", "auth", "invalid"}, r.Error.Class) || strings.TrimSpace(r.Error.Message) == "" {
			return bad("malformed error reply")
		}
		return PublisherReply{}, &PublisherError{Class: r.Error.Class, Message: compactMessage(r.Error.Message), RetryAfterSeconds: r.RetryAfterSeconds}
	}
	if !slices.Contains([]PublisherState{PublisherSubmitted, PublisherCommitted, PublisherRejected, PublisherUnknown}, r.State) {
		return bad(fmt.Sprintf("unknown state %q", r.State))
	}
	if (r.State == PublisherSubmitted || r.State == PublisherCommitted) && r.ExternalRef == "" {
		return bad("missing external_ref")
	}
	if r.State == PublisherCommitted && r.ObservedCommit == "" {
		return bad("committed without observed_commit")
	}
	if r.ObservedCommit != "" && !commitIDPattern.MatchString(r.ObservedCommit) {
		return bad("observed_commit is not a commit ID")
	}
	r.Reason = compactMessage(r.Reason)
	return r, nil
}
