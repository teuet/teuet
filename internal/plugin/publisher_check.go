package plugin

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
)

// Outcomes of one publisher rule.
const (
	RulePassed     = "passed"
	RuleFailed     = "failed"
	RuleNotChecked = "not_checked"
)

// publisherHandshakeWait is how long the check waits for a handshake before it concludes
// that the publisher reads its input first.
const publisherHandshakeWait = 10 * time.Second

// PublisherCheck runs the rules of the publisher contract that an outside command can show.
type PublisherCheck struct {
	Client     *CommandPublisher
	Target     string
	Form       string // the one delivery form to check; empty checks every listed one
	Repository string // local checkout whose HEAD is the base of published commits
	OpID       string // each delivery form appends its name
	Publish    bool   // creates changes at Target
}

// PublisherRuleResult is one line of the report. Detail says what was expected and what came,
// or why the rule was not checked.
type PublisherRuleResult struct {
	Rule   string `json:"rule"`
	Form   string `json:"form,omitempty"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

// PublisherReport is the result of a check. Left names what is still at the target.
type PublisherReport struct {
	OpID  string                `json:"op_id"`
	Rules []PublisherRuleResult `json:"rules"`
	Left  []string              `json:"left"`
}

// notChecked is the reason a rule could not be shown.
type notChecked string

func (n notChecked) Error() string { return string(n) }

type publisherRule struct {
	name      string
	publishes bool
	run       func(*publisherRun, context.Context) error
}

var publisherHandshakeRules = []publisherRule{
	{"the handshake comes before stdin is read", false, (*publisherRun).handshakeFirst},
	{"the handshake names kind, version, operations and deliveries", false, (*publisherRun).handshakeComplete},
	{"an unlisted form or operation is not sent", false, (*publisherRun).unlistedNotSent},
}

// publisherFormRules run in this order for each listed form. Later rules use the change the
// first publish made.
var publisherFormRules = []publisherRule{
	{"an operation that was never published is unknown, with a reason", false, (*publisherRun).neverPublished},
	{"an empty target is refused with class invalid", false, (*publisherRun).malformedTarget},
	{"publish creates a change", true, (*publisherRun).publishCreates},
	{"the same op_id and content keeps the change", true, func(r *publisherRun, ctx context.Context) error { return r.publishAgain(ctx, 0) }},
	{"the same op_id with other content updates the change", true, func(r *publisherRun, ctx context.Context) error { return r.publishAgain(ctx, 1) }},
	{"query finds the change from op_id and target alone", true, (*publisherRun).queryFinds},
	{"withdraw closes the open change", true, (*publisherRun).withdrawCloses},
	{"a query after withdraw answers rejected or unknown", true, (*publisherRun).queryWithdrawn},
	{"answers stay within the limits", false, func(r *publisherRun, _ context.Context) error { return r.overLimit }},
}

// publisherOutsideRules need a person or control over the external system. An empty form
// means both.
var publisherOutsideRules = []struct{ name, form, reason string }{
	{"a commit merged unchanged is in the repository", DeliveryCommit, "a person has to merge the change"},
	{"a commit merged with changes is fetched into the repository", DeliveryCommit, "a person has to merge the change with changes"},
	{"a commit others added to an open change is reported", DeliveryCommit, "a person has to add a commit to the change"},
	{"published files and later edits are written into observe_path", DeliveryFiles, "a person has to release the files and edit them"},
	{"a change closed outside is rejected with a bounded reason", "", "a person has to close the change"},
	{"a fate that cannot be determined is unknown", "", "the external system has to lose the change"},
	{"a change whose reply was lost is found again", "", "a reply has to get lost after it took effect"},
	{"a rate limit is an error and never a state", "", "the external system has to refuse a call"},
	{"credentials are never printed", "", "only the author knows the credentials"},
}

// publisherRun is the state of a check for one delivery form.
type publisherRun struct {
	client             *CommandPublisher // nil when the rules of the form are only listed
	target, opID, form string
	dir                string // scratch
	handshake          string // first line, as printed
	listed             Handshake
	repository         string
	deliveries         []PublisherDelivery // two contents for the same operation
	skip               string              // why nothing more is published
	ref                string              // the change the first publish made
	earlier            []string            // changes named before the first publish, not made here
	refs               []string            // every change named since
	withdrawn          []string            // those of refs that were withdrawn
	lost               bool                // a publish failed in a way that may have taken effect
	landed             bool
	overLimit          error
}

// Run reports every rule. It returns an error only when the check could not be prepared, which
// is before anything is published.
func (c PublisherCheck) Run(ctx context.Context) (PublisherReport, error) {
	report := PublisherReport{OpID: c.OpID, Rules: []PublisherRuleResult{}, Left: []string{}}
	dir, err := os.MkdirTemp("", "teuet-publisher-check-*")
	if err != nil {
		return report, err
	}
	defer os.RemoveAll(dir)

	first := &publisherRun{client: c.Client, target: c.Target, opID: c.OpID, dir: dir}
	for _, rule := range publisherHandshakeRules {
		result := first.check(ctx, rule)
		report.Rules = append(report.Rules, result)
		if result.Status == RuleFailed {
			first.skip = "the handshake failed"
		}
	}
	runs := []*publisherRun{{skip: first.skip}}
	if first.skip == "" {
		if c.Form != "" && !slices.Contains(first.listed.Deliveries, c.Form) {
			return report, fmt.Errorf("the publisher does not list the form %s", c.Form)
		}
		runs = nil
		for _, form := range first.listed.Deliveries {
			if c.Form != "" && form != c.Form {
				runs = append(runs, &publisherRun{form: form, skip: "left out by --form " + c.Form})
				continue
			}
			run, err := c.prepare(ctx, dir, form)
			if err != nil {
				return report, fmt.Errorf("prepare a %s delivery: %w", form, err)
			}
			runs = append(runs, run)
		}
	}
	for _, run := range runs {
		for _, rule := range publisherFormRules {
			if run.client == nil || rule.publishes && run.skip != "" {
				report.Rules = append(report.Rules, PublisherRuleResult{rule.name, run.form, RuleNotChecked, run.skip})
				continue
			}
			report.Rules = append(report.Rules, run.check(ctx, rule))
		}
		report.Left = append(report.Left, run.left()...)
	}
	for _, rule := range publisherOutsideRules {
		if rule.form == "" || first.skip != "" || slices.Contains(first.listed.Deliveries, rule.form) {
			report.Rules = append(report.Rules, PublisherRuleResult{rule.name, rule.form, RuleNotChecked, rule.reason})
		}
	}
	return report, nil
}

// prepare creates the deliveries of one form below dir.
func (c PublisherCheck) prepare(ctx context.Context, dir, form string) (*publisherRun, error) {
	r := &publisherRun{client: c.Client, target: c.Target, opID: c.OpID + "-" + form, form: form, dir: dir}
	if !c.Publish {
		r.skip = "needs --publish"
	}
	contents := []string{"first", "second"}
	for i, text := range contents {
		contents[i] = fmt.Sprintf("teuet publisher check %s: %s\n", r.opID, text)
	}
	if form == DeliveryFiles {
		return r, r.prepareFiles(contents)
	}
	r.repository = filepath.Join(dir, "repository")
	if c.Repository == "" {
		if r.skip == "" {
			r.skip = "needs --repository"
		}
		_, err := merge.RunGit(ctx, dir, "init", "-q", r.repository)
		return r, err
	}
	return r, r.prepareCommits(ctx, c.Repository, contents)
}

const publisherCheckFile = "teuet-publisher-check.txt"

func (r *publisherRun) prepareFiles(contents []string) error {
	for _, text := range contents {
		path, err := os.MkdirTemp(r.dir, "files-*")
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(path, publisherCheckFile), []byte(text), 0o444); err != nil {
			return err
		}
		hash, _, err := HashDir(path)
		if err != nil {
			return err
		}
		r.deliveries = append(r.deliveries, PublisherDelivery{SHA256: string(hash), Files: &PublisherFiles{Path: path}})
	}
	return nil
}

// prepareCommits puts one commit per content on top of HEAD in a clone. The clone has no
// remote, so a publisher that ignores the target cannot reach the source checkout.
func (r *publisherRun) prepareCommits(ctx context.Context, source string, contents []string) error {
	source, err := filepath.Abs(source)
	if err != nil {
		return err
	}
	if _, err := merge.RunGit(ctx, r.dir, "clone", "-q", "--no-checkout", source, r.repository); err != nil {
		return err
	}
	git := func(args ...string) (string, error) {
		out, err := merge.RunGit(ctx, r.repository, args...)
		return strings.TrimSpace(out), err
	}
	base, err := git("rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return err
	}
	for _, args := range [][]string{
		{"remote", "remove", "origin"},
		{"config", "user.name", "teuet publisher check"},
		{"config", "user.email", "check@example.invalid"},
		{"read-tree", "HEAD"},
	} {
		if _, err := git(args...); err != nil {
			return err
		}
	}
	for _, text := range contents {
		if err := os.WriteFile(filepath.Join(r.repository, publisherCheckFile), []byte(text), 0o644); err != nil {
			return err
		}
		if _, err := git("add", "-f", publisherCheckFile); err != nil {
			return err
		}
		if _, err := git("commit", "-q", "-m", "Check a teuet publisher"); err != nil {
			return err
		}
		id, err := git("rev-parse", "HEAD")
		if err != nil {
			return err
		}
		r.deliveries = append(r.deliveries, PublisherDelivery{SHA256: string(domain.SHA256Hex([]byte(id))),
			Commit: &PublisherCommit{Repository: r.repository, ID: id, Base: base}})
	}
	return nil
}

func (r *publisherRun) check(ctx context.Context, rule publisherRule) PublisherRuleResult {
	result := PublisherRuleResult{Rule: rule.name, Form: r.form, Status: RulePassed}
	if err := rule.run(r, ctx); err != nil {
		result.Status, result.Detail = RuleFailed, oneLine(err.Error())
		var skipped notChecked
		if errors.As(err, &skipped) {
			result.Status = RuleNotChecked
		}
	}
	return result
}

// oneLine makes text from outside safe to print as part of a line.
func oneLine(s string) string {
	s = strings.Map(func(c rune) rune {
		if unicode.IsPrint(c) {
			return c
		}
		return ' '
	}, compactMessage(s))
	return strings.Join(strings.Fields(s), " ")
}

func (r *publisherRun) left() []string {
	if r.ref == "" {
		if r.lost {
			return []string{oneLine(fmt.Sprintf("possibly a change at %s (operation %s): publish gave no usable answer", r.target, r.opID))}
		}
		return nil
	}
	var left []string
	for _, ref := range r.refs {
		if !slices.Contains(r.withdrawn, ref) {
			left = append(left, oneLine(fmt.Sprintf("change %s at %s (operation %s)", ref, r.target, r.opID)))
		}
	}
	return left
}

func (r *publisherRun) handshakeFirst(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, publisherHandshakeWait)
	defer cancel()
	err := ExchangeDetachedCommand(ctx, "", MergeEnv(nil, nil), func(_ io.WriteCloser, stdout io.Reader) (err error) {
		r.handshake, err = bufio.NewReader(io.LimitReader(stdout, publisherReplyLimit)).ReadString('\n')
		return err
	}, r.client.command, r.client.args...)
	if err != nil {
		return fmt.Errorf("expected the handshake line before any input, got %q within %s: %w", r.handshake, publisherHandshakeWait, err)
	}
	return nil
}

func (r *publisherRun) handshakeComplete(context.Context) error {
	if r.skip != "" {
		return notChecked("there is no handshake")
	}
	if err := json.Unmarshal([]byte(r.handshake), &r.listed); err != nil {
		return fmt.Errorf("expected a JSON handshake, got %q", r.handshake)
	}
	if err := ValidateHandshake(r.listed, KindPublisher); err != nil {
		return err
	}
	for _, op := range []string{PublisherPublish, PublisherQuery} {
		if !slices.Contains(r.listed.Capabilities, op) {
			return fmt.Errorf("expected publish and query in capabilities, got %q", r.listed.Capabilities)
		}
	}
	forms := slices.Compact(slices.Sorted(slices.Values(r.listed.Deliveries)))
	known := !slices.ContainsFunc(forms, func(form string) bool { return form != DeliveryCommit && form != DeliveryFiles })
	if len(forms) == 0 || len(forms) != len(r.listed.Deliveries) || !known {
		return fmt.Errorf("expected commit, files or both in deliveries, got %q", r.listed.Deliveries)
	}
	return nil
}

// unlistedNotSent asks the client for what the handshake leaves out.
func (r *publisherRun) unlistedNotSent(ctx context.Context) error {
	if r.skip != "" {
		return notChecked(r.skip)
	}
	refused := 0
	for form, req := range map[string]PublisherRequest{DeliveryCommit: {Repository: r.dir}, DeliveryFiles: {ObservePath: r.dir}} {
		if slices.Contains(r.listed.Deliveries, form) {
			continue
		}
		req.OpID, req.Target = r.opID, r.target
		if _, err := r.client.Query(ctx, req); !isInvalid(err) {
			return fmt.Errorf("expected class invalid for %s, got %v", form, err)
		}
		refused++
	}
	if !slices.Contains(r.listed.Capabilities, PublisherWithdraw) {
		_, err := r.client.Withdraw(ctx, PublisherRequest{OpID: r.opID, Target: r.target, ExternalRef: "none"})
		if !errors.Is(err, ErrPublisherUnsupported) {
			return fmt.Errorf("expected a refused withdraw, got %v", err)
		}
		refused++
	}
	if refused == 0 {
		return notChecked("the publisher lists every form and operation")
	}
	return nil
}

func isInvalid(err error) bool {
	var refused *PublisherError
	return errors.As(err, &refused) && refused.Class == "invalid"
}

// request fills in what a query and a withdraw have in common.
func (r *publisherRun) request() (PublisherRequest, error) {
	req := PublisherRequest{Op: PublisherQuery, OpID: r.opID, Target: r.target, Repository: r.repository}
	var err error
	if r.form == DeliveryFiles {
		req.ObservePath, err = os.MkdirTemp(r.dir, "observe-*")
	}
	return req, err
}

// answered keeps what the other rules need to know about any answer.
func (r *publisherRun) answered(reply PublisherReply, err error) {
	if errors.Is(err, errPublisherOutput) || errors.Is(err, context.DeadlineExceeded) {
		r.overLimit = err
	}
	r.landed = r.landed || reply.State == PublisherCommitted
	if reply.State != PublisherRejected && !slices.Contains(r.earlier, reply.ExternalRef) {
		r.keep(reply.ExternalRef)
	}
}

func (r *publisherRun) keep(ref string) {
	if ref != "" && !slices.Contains(r.refs, ref) {
		r.refs = append(r.refs, ref)
	}
}

func (r *publisherRun) query(ctx context.Context) (PublisherReply, PublisherRequest, error) {
	req, err := r.request()
	if err != nil {
		return PublisherReply{}, req, err
	}
	reply, err := r.client.Query(ctx, req)
	r.answered(reply, err)
	return reply, req, err
}

func (r *publisherRun) neverPublished(ctx context.Context) error {
	reply, _, err := r.query(ctx)
	if err != nil {
		return fmt.Errorf("expected state unknown, got %w", err)
	}
	if reply.State != PublisherUnknown || reply.Reason == "" {
		return fmt.Errorf("expected state unknown with a reason, got state %s with reason %q", reply.State, reply.Reason)
	}
	return nil
}

func (r *publisherRun) malformedTarget(ctx context.Context) error {
	req, err := r.request()
	if err != nil {
		return err
	}
	req.Target = ""
	reply, err := r.client.exchange(ctx, req)
	r.answered(reply, err)
	if err == nil {
		return fmt.Errorf("expected an error with class invalid, got state %s", reply.State)
	}
	if !isInvalid(err) {
		return fmt.Errorf("expected an error with class invalid, got %w", err)
	}
	return nil
}

// publish sends one of the two contents and remembers every change it is told about.
func (r *publisherRun) publish(ctx context.Context, content int) (PublisherReply, error) {
	reply, err := r.client.Publish(ctx, PublisherRequest{OpID: r.opID, Target: r.target, Delivery: &r.deliveries[content]})
	r.answered(reply, err)
	r.keep(reply.ExternalRef)
	var refused *PublisherError
	if reply.ExternalRef == "" && (!errors.As(err, &refused) || refused.Class == "transient") {
		r.lost = true
	}
	if err != nil {
		return reply, fmt.Errorf("expected state submitted or committed, got %w", err)
	}
	return reply, wantLive(reply)
}

func wantLive(reply PublisherReply) error {
	if reply.State != PublisherSubmitted && reply.State != PublisherCommitted {
		return fmt.Errorf("expected state submitted or committed, got %s with reason %q", reply.State, reply.Reason)
	}
	return nil
}

func (r *publisherRun) publishCreates(ctx context.Context) error {
	r.earlier, r.refs = r.refs, nil
	reply, err := r.publish(ctx, 0)
	if r.ref = reply.ExternalRef; r.ref == "" {
		r.skip = "the first publish made no known change"
	}
	return err
}

func (r *publisherRun) publishAgain(ctx context.Context, content int) error {
	reply, err := r.publish(ctx, content)
	if err != nil {
		return err
	}
	return r.wantRef(reply)
}

func (r *publisherRun) wantRef(reply PublisherReply) error {
	if reply.ExternalRef != r.ref {
		return fmt.Errorf("expected external_ref %q, got %q", r.ref, reply.ExternalRef)
	}
	return nil
}

func (r *publisherRun) queryFinds(ctx context.Context) error {
	reply, req, err := r.query(ctx)
	if err != nil {
		return fmt.Errorf("expected state submitted or committed, got %w", err)
	}
	if err := errors.Join(wantLive(reply), r.wantRef(reply)); err != nil {
		return err
	}
	last := r.deliveries[1]
	switch {
	case r.form == DeliveryFiles && reply.State == PublisherCommitted:
		hash, _, err := HashDir(req.ObservePath)
		if err != nil || string(hash) != last.SHA256 {
			return fmt.Errorf("expected exactly the published files in observe_path, got hash %q, error %v", hash, err)
		}
	case reply.State == PublisherSubmitted && reply.ObservedCommit != "" && reply.ObservedCommit != last.Commit.ID:
		return fmt.Errorf("expected observed_commit %s, the last one published, got %s", last.Commit.ID, reply.ObservedCommit)
	case reply.ObservedCommit != "":
		if _, err := merge.RunGit(ctx, r.repository, "cat-file", "-e", reply.ObservedCommit+"^{commit}"); err != nil {
			return fmt.Errorf("expected observed_commit %s in the repository: %w", reply.ObservedCommit, err)
		}
	}
	return nil
}

// withdrawCloses also cleans up, so it runs after an interrupt and covers every change named.
func (r *publisherRun) withdrawCloses(ctx context.Context) error {
	if r.landed {
		return notChecked("the change landed at once and is no longer open")
	}
	ctx = context.WithoutCancel(ctx)
	var failed []error
	for i := 0; i < len(r.refs); i++ { // an answer may name one more
		ref := r.refs[i]
		if slices.Contains(r.withdrawn, ref) {
			continue
		}
		req, err := r.request()
		if err != nil {
			return err
		}
		req.ExternalRef = ref
		reply, err := r.client.Withdraw(ctx, req)
		r.answered(reply, err)
		switch {
		case errors.Is(err, ErrPublisherUnsupported):
			return notChecked("the publisher does not list withdraw")
		case err != nil:
			failed = append(failed, fmt.Errorf("expected state rejected, got %w", err))
		case reply.State != PublisherRejected:
			failed = append(failed, fmt.Errorf("expected state rejected, got %s", reply.State))
		case reply.ExternalRef != "" && reply.ExternalRef != ref:
			failed = append(failed, fmt.Errorf("expected external_ref %q, got %q", ref, reply.ExternalRef))
		default:
			r.withdrawn = append(r.withdrawn, ref)
		}
	}
	return errors.Join(failed...)
}

func (r *publisherRun) queryWithdrawn(ctx context.Context) error {
	if len(r.left()) > 0 {
		return notChecked("the change was not withdrawn")
	}
	reply, _, err := r.query(ctx)
	if err != nil {
		return fmt.Errorf("expected state rejected or unknown, got %w", err)
	}
	live := reply.State != PublisherRejected && reply.State != PublisherUnknown
	if i := slices.Index(r.withdrawn, reply.ExternalRef); live && i >= 0 {
		r.withdrawn = slices.Delete(r.withdrawn, i, i+1)
	} else {
		err = r.withdrawCloses(ctx) // the answer may name one more change
	}
	if live {
		return fmt.Errorf("expected state rejected or unknown, got %s for %s", reply.State, reply.ExternalRef)
	}
	return err
}
