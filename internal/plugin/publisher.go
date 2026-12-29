package plugin

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// Publisher operations and states (SPEC §12.3).
const (
	PublisherPublish  = "publish"
	PublisherQuery    = "query"
	PublisherWithdraw = "withdraw"

	// DeliveryCommit and DeliveryFiles are the entries of Handshake.Deliveries.
	DeliveryCommit = "commit"
	DeliveryFiles  = "files"

	PublisherSubmitted PublisherState = "submitted"
	PublisherCommitted PublisherState = "committed"
	PublisherRejected  PublisherState = "rejected"
	PublisherUnknown   PublisherState = "unknown"

	publisherReplyLimit = 64 << 10
	publisherDeadline   = 2 * time.Minute // applies only when the caller sets none
)

// ErrBadPublisherReply marks a reply that breaks the contract. Nothing was learned.
var ErrBadPublisherReply = errors.New("invalid publisher reply")

// errPublisherOutput marks an answer that is too long.
var errPublisherOutput = fmt.Errorf("%w: output exceeds %d bytes", ErrBadPublisherReply, publisherReplyLimit)

// ErrPublisherUnsupported marks an operation the publisher does not list.
var ErrPublisherUnsupported = fmt.Errorf("%w: operation is not listed", ErrBadHandshake)

var (
	commitIDPattern = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
	sha256Pattern   = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// PublisherState is what the external system says about a change.
type PublisherState string

// PublisherRequest is the one request line. Which fields apply depends on Op. A query names
// Repository for a commit, or ObservePath, an empty directory the publisher fills, for files.
type PublisherRequest struct {
	Answers     []domain.CommentAnswer `json:"answers,omitempty"`
	Op          string                 `json:"op"`
	OpID        string                 `json:"op_id"`
	Target      string                 `json:"target"`
	Delivery    *PublisherDelivery     `json:"delivery,omitempty"`
	Repository  string                 `json:"repository,omitempty"`
	ObservePath string                 `json:"observe_path,omitempty"`
	ExternalRef string                 `json:"external_ref,omitempty"`
}

// PublisherDelivery is the finished work: exactly one of Commit and Files.
type PublisherDelivery struct {
	SHA256 string           `json:"sha256"`
	Commit *PublisherCommit `json:"commit,omitempty"`
	Files  *PublisherFiles  `json:"files,omitempty"`
}

// PublisherCommit is a commit in a local repository the node owns.
type PublisherCommit struct {
	Repository string `json:"repository"`
	ID         string `json:"id"`
	Base       string `json:"base"`
}

// PublisherFiles is a directory with the delivered files, read-only for the publisher.
type PublisherFiles struct {
	Path string `json:"path"`
}

// form is the delivery form the request needs, or "" when it names none.
func (r PublisherRequest) form() string {
	switch {
	case r.ObservePath != "" || r.Delivery != nil && r.Delivery.Files != nil:
		return DeliveryFiles
	case r.Repository != "" || r.Delivery != nil && r.Delivery.Commit != nil:
		return DeliveryCommit
	}
	return ""
}

// PublisherReply is the one reply line: a state, or an Error and nothing else.
type PublisherReply struct {
	FailedChecks      []domain.PublicationCheckFailure `json:"failed_checks,omitempty"`
	Comments          *[]domain.PublicationComment     `json:"comments,omitempty"`
	State             PublisherState                   `json:"state,omitempty"`
	ExternalRef       string                           `json:"external_ref,omitempty"`
	ObservedCommit    string                           `json:"observed_commit,omitempty"`
	ResultRef         string                           `json:"result_ref,omitempty"`
	Reason            string                           `json:"reason,omitempty"`
	Error             *PublisherError                  `json:"error,omitempty"`
	RetryAfterSeconds int                              `json:"retry_after_seconds,omitempty"`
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
	return p.exchange(ctx, req)
}

// exchange sends a request as it is; the publisher check also sends one that is not valid.
func (p *CommandPublisher) exchange(ctx context.Context, req PublisherRequest) (PublisherReply, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, publisherDeadline)
		defer cancel()
	}
	env := MergeEnv(nil, nil)
	mark, _ := NewMark(env) // a query comes without a run
	var reply PublisherReply
	err := ExchangeDetachedCommand(ctx, "", append(env, mark), func(stdin io.WriteCloser, stdout io.Reader) error {
		limit := publisherReplyLimit
		bounded := &io.LimitedReader{R: stdout, N: int64(limit + 1)}
		out := bufio.NewReader(bounded)
		handshake, _ := out.ReadString('\n')
		hs, err := checkPublisherHandshake(req, handshake)
		if err != nil {
			return err
		}
		reports := slices.Contains(hs.Capabilities, "comments")
		if reports && req.Op == PublisherQuery {
			bounded.N += 7 * publisherReplyLimit
			limit *= 8
		}
		if !reports {
			req.Answers = nil
		}
		payload, err := json.Marshal(req)
		if err != nil {
			return err
		}
		// A failed write shows as a missing reply.
		_, _ = stdin.Write(append(payload, '\n'))
		_ = stdin.Close()
		rest, err := io.ReadAll(out)
		if err != nil {
			return err
		}
		if len(handshake)+len(rest) > limit {
			return errPublisherOutput
		}
		reply, err = parsePublisherReply(req, string(rest))
		if !reports || req.Op != "query" || reply.Error != nil {
			reply.Comments = nil
		} else if reply.Comments == nil {
			empty := []domain.PublicationComment{}
			reply.Comments = &empty
		}
		return err
	}, p.command, p.args...)
	if err != nil {
		return PublisherReply{}, fmt.Errorf("publisher %s: %w", req.Op, err)
	}
	return reply, nil
}

func validatePublisherRequest(req PublisherRequest) error {
	bad := func(msg string) error { return fmt.Errorf("publisher %s request: %s", req.Op, msg) }
	if req.OpID == "" || req.Target == "" {
		return bad("op_id and target are required")
	}
	switch req.Op {
	case PublisherPublish:
		d := req.Delivery
		if d == nil || !sha256Pattern.MatchString(d.SHA256) || (d.Commit == nil) == (d.Files == nil) {
			return bad("delivery needs a sha256 and exactly one of commit and files")
		}
		if c := d.Commit; c != nil && (c.Repository == "" || !commitIDPattern.MatchString(c.ID) || !commitIDPattern.MatchString(c.Base)) {
			return bad("commit repository, id and base must be valid")
		}
		if d.Files != nil && d.Files.Path == "" {
			return bad("files path is required")
		}
	case PublisherQuery:
		if (req.Repository == "") == (req.ObservePath == "") {
			return bad("exactly one of repository and observe_path is required")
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

// checkPublisherHandshake refuses a request the publisher does not list, before it is sent.
func checkPublisherHandshake(req PublisherRequest, line string) (Handshake, error) {
	var hs Handshake
	if err := json.Unmarshal([]byte(line), &hs); err != nil {
		return hs, fmt.Errorf("%w: %v", ErrBadHandshake, err)
	}
	if err := ValidateHandshake(hs, KindPublisher); err != nil {
		return hs, err
	}
	if !slices.Contains(hs.Capabilities, req.Op) {
		return hs, fmt.Errorf("%w: %s", ErrPublisherUnsupported, req.Op)
	}
	if form := req.form(); form != "" && !slices.Contains(hs.Deliveries, form) {
		return hs, &PublisherError{Class: "invalid", Message: "publisher does not take " + form + " deliveries"}
	}
	return hs, nil
}

func parsePublisherReply(req PublisherRequest, line string) (PublisherReply, error) {
	var reply PublisherReply
	if err := json.Unmarshal([]byte(line), &reply); err != nil {
		return PublisherReply{}, fmt.Errorf("%w: want one reply line: %v", ErrBadPublisherReply, err)
	}
	if len(reply.FailedChecks) > 0 && (req.Op != PublisherQuery || req.form() == DeliveryFiles || reply.State != PublisherSubmitted || reply.Error != nil) {
		return PublisherReply{}, fmt.Errorf("%w: failed_checks requires a submitted commit query", ErrBadPublisherReply)
	}
	return checkPublisherReply(req.form(), reply)
}

func checkPublisherReply(form string, r PublisherReply) (PublisherReply, error) {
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
	if r.State == PublisherCommitted && r.ResultRef == "" {
		return bad("committed without result_ref")
	}
	if r.State == PublisherCommitted && form == DeliveryCommit && r.ObservedCommit == "" {
		return bad("committed without observed_commit")
	}
	if form == DeliveryFiles && r.ObservedCommit != "" {
		return bad("observed_commit for files")
	}
	if r.ObservedCommit != "" && !commitIDPattern.MatchString(r.ObservedCommit) {
		return bad("observed_commit is not a commit ID")
	}
	for _, check := range r.FailedChecks {
		if !domain.ValidOID(check.Commit) || check.Commit != r.FailedChecks[0].Commit ||
			strings.TrimSpace(check.Name) == "" || strings.TrimSpace(check.Summary) == "" {
			return bad("failed_checks requires a name and summary for each check of one commit")
		}
	}
	r.Reason = compactMessage(r.Reason)
	return r, nil
}
