package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

const (
	pubTarget = "example.invalid/alice/project:main"
	pubSite   = "example.invalid/bob/site"
	pubDigest = "b4af39d5b65a14849e885a9d65f0efe4f4e689989689c28c16cfcb3a6e78db5a"
)

var (
	fakePubOnce sync.Once
	fakePubBin  string
	fakePubErr  error
	fakePubDir  string
)

// fakePublisherBinary builds the fake next to the fake adapter; TestMain removes both.
func fakePublisherBinary(t *testing.T) string {
	t.Helper()
	fakePubOnce.Do(func() {
		dir, err := os.MkdirTemp("", "teuet-fake-publisher-*")
		if err != nil {
			fakePubErr = err
			return
		}
		fakePubDir = dir
		fakePubBin, fakePubErr = testcmd.Build(dir, "fake-publisher", "../../plugins/publisher/fake")
	})
	if fakePubErr != nil {
		t.Fatal(fakePubErr)
	}
	return fakePubBin
}

// newPubRepo is a local checkout with one commit.
func newPubRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q")
	gitIn(t, dir, "-c", "user.name=bob", "-c", "user.email=bob@example.invalid", "commit", "-q", "--allow-empty", "-m", "base")
	return dir
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := merge.RunGit(t.Context(), dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out)
}

// pubBackend is a check of the fake in one form, with the fake's controls.
type pubBackend struct {
	*publisherRun
	t        *testing.T
	bin, env string
	state    string // the fake's directory
}

func newPubBackend(t *testing.T, form, repo string) *pubBackend {
	t.Helper()
	b := &pubBackend{t: t, bin: fakePublisherBinary(t), state: t.TempDir()}
	b.env = "TEUET_FAKE_PUBLISHER_DIR=" + b.state
	target := pubTarget
	if form == DeliveryFiles {
		target = pubSite
	}
	check := PublisherCheck{Client: NewCommandPublisher("sh", "-c", `export "$1"; exec "$2"`, "publisher", b.env, b.bin), Target: target, Repository: repo, OpID: "op-alice", Publish: true}
	run, err := check.prepare(t.Context(), t.TempDir(), form)
	if err != nil {
		t.Fatal(err)
	}
	b.publisherRun = run
	return b
}

func (b *pubBackend) mustPublish(content int) PublisherReply {
	b.t.Helper()
	reply, err := b.publish(b.t.Context(), content)
	if err != nil {
		b.t.Fatal(err)
	}
	return reply
}

func (b *pubBackend) mustQuery(want PublisherState) (PublisherReply, PublisherRequest) {
	b.t.Helper()
	reply, req, err := b.query(b.t.Context())
	if err != nil || reply.State != want {
		b.t.Fatalf("query = %+v, %v, want state %s", reply, err, want)
	}
	return reply, req
}

// control plays the external side for the change of this run.
func (b *pubBackend) control(args ...string) { b.controlRaw(append(args, b.target, b.opID)...) }

func (b *pubBackend) controlRaw(args ...string) {
	b.t.Helper()
	cmd := exec.Command(b.bin, args...)
	cmd.Env = append(os.Environ(), b.env)
	if raw, err := cmd.CombinedOutput(); err != nil {
		b.t.Fatalf("control %v: %v: %s", args, err, raw)
	}
}

// raw runs one call with a credential in the environment and returns stdout and stderr.
func (b *pubBackend) raw(req PublisherRequest) (string, string) {
	b.t.Helper()
	payload, _ := json.Marshal(req)
	cmd := exec.Command(b.bin)
	cmd.Env = append(os.Environ(), "TEUET_FAKE_PUBLISHER_TOKEN=token-alice-secret", b.env)
	cmd.Stdin = bytes.NewReader(append(payload, '\n'))
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	_ = cmd.Run()
	return out.String(), errOut.String()
}

// wantEffects compares the fake's record: how often content took effect and what it holds.
func (b *pubBackend) wantEffects(updates, content int) {
	b.t.Helper()
	files, _ := filepath.Glob(filepath.Join(b.state, "changes", "*.json"))
	if len(files) != 1 {
		b.t.Fatalf("changes %v, want one", files)
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		b.t.Fatal(err)
	}
	var record struct {
		Updates  int               `json:"updates"`
		Delivery PublisherDelivery `json:"delivery"`
	}
	if err := json.Unmarshal(raw, &record); err != nil || record.Updates != updates || record.Delivery.SHA256 != b.deliveries[content].SHA256 {
		b.t.Fatalf("record %s, want %d updates and content %d", raw, updates, content)
	}
}

// publisherOutsideCases show each rule of publisherOutsideRules with the fake's controls.
var publisherOutsideCases = map[string]func(t *testing.T, b *pubBackend){
	"a commit merged unchanged is in the repository": func(t *testing.T, b *pubBackend) {
		b.mustPublish(0)
		b.control("merge", "unchanged")
		got, _ := b.mustQuery(PublisherCommitted)
		if got.ObservedCommit != b.deliveries[0].Commit.ID || got.ResultRef == "" {
			t.Fatalf("query = %+v", got)
		}
		gitIn(t, b.repository, "cat-file", "-e", got.ObservedCommit+"^{commit}")
	},
	"a commit merged with changes is fetched into the repository": func(t *testing.T, b *pubBackend) {
		b.mustPublish(0)
		b.control("merge", "squash")
		got, _ := b.mustQuery(PublisherCommitted)
		sent := b.deliveries[0].Commit.ID
		if got.ObservedCommit == sent {
			t.Fatalf("query = %+v, want a rewritten commit", got)
		}
		if a, c := gitIn(t, b.repository, "rev-parse", got.ObservedCommit+"^{tree}"), gitIn(t, b.repository, "rev-parse", sent+"^{tree}"); a != c {
			t.Fatalf("tree %s, want %s", a, c)
		}
	},
	"a commit others added to an open change is reported": func(t *testing.T, b *pubBackend) {
		b.mustPublish(0)
		added := b.deliveries[1].Commit.ID
		b.control("push", added)
		if got, _ := b.mustQuery(PublisherSubmitted); got.ObservedCommit != added {
			t.Fatalf("query = %+v, want observed_commit %s", got, added)
		}
	},
	"published files and later edits are written into observe_path": func(t *testing.T, b *pubBackend) {
		nested := filepath.Join(b.deliveries[1].Files.Path, "sub", "bob.txt")
		if err := errors.Join(os.Mkdir(filepath.Dir(nested), 0o755), os.WriteFile(nested, []byte("bob"), 0o444)); err != nil {
			t.Fatal(err)
		}
		sent, _, err := HashDir(b.deliveries[1].Files.Path)
		if err != nil {
			t.Fatal(err)
		}
		b.mustPublish(0)
		b.mustPublish(1)
		b.control("merge", "unchanged")
		released, req := b.mustQuery(PublisherCommitted)
		if held, _, err := HashDir(req.ObservePath); err != nil || held != sent || released.ResultRef == "" {
			t.Fatalf("query = %+v, target holds %s, %v, want %s", released, held, err, sent)
		}
		b.control("edit", publisherCheckFile)
		edited, req := b.mustQuery(PublisherCommitted)
		text, err := os.ReadFile(filepath.Join(req.ObservePath, publisherCheckFile))
		if err != nil || string(text) != "edited outside\n" || edited.ResultRef == released.ResultRef {
			t.Fatalf("query after an outside edit = %+v, target holds %q, %v", edited, text, err)
		}
	},
	"a change closed outside is rejected with a bounded reason": func(t *testing.T, b *pubBackend) {
		b.mustPublish(0)
		b.control("reject", strings.Repeat("no ", 2000))
		if got, _ := b.mustQuery(PublisherRejected); got.Reason == "" || len(got.Reason) > 1024 {
			t.Fatalf("%d reason bytes", len(got.Reason))
		}
	},
	"a fate that cannot be determined is unknown": func(t *testing.T, b *pubBackend) {
		b.mustPublish(0)
		b.control("unknown")
		if got, _ := b.mustQuery(PublisherUnknown); got.Reason == "" {
			t.Fatal("unknown without a reason")
		}
	},
	"a change whose reply was lost is found again": func(t *testing.T, b *pubBackend) {
		b.controlRaw("arm", "lose-reply")
		if _, err := b.publish(t.Context(), 0); !errors.Is(err, ErrBadPublisherReply) {
			t.Fatalf("lost reply error = %v", err)
		}
		if len(b.left()) != 1 {
			t.Fatalf("left %q, want the possible change", b.left())
		}
		got, _ := b.mustQuery(PublisherSubmitted)
		if again := b.mustPublish(0); again.ExternalRef != got.ExternalRef {
			t.Fatalf("retry made another change: %+v vs %+v", again, got)
		}
	},
	"a rate limit is an error and never a state": func(t *testing.T, b *pubBackend) {
		b.controlRaw("arm", "rate-limit")
		got, err := b.publish(t.Context(), 0)
		var pe *PublisherError
		if !errors.As(err, &pe) || pe.Class != "transient" || pe.RetryAfterSeconds != 30 || got.State != "" {
			t.Fatalf("publish = %+v, %v", got, err)
		}
		b.mustQuery(PublisherUnknown)
	},
	"credentials are never printed": func(t *testing.T, b *pubBackend) {
		out, errOut := b.raw(PublisherRequest{Op: PublisherPublish, OpID: b.opID, Target: b.target, Delivery: &b.deliveries[0]})
		if !strings.Contains(out, `"submitted"`) || strings.Contains(out+errOut, "token-alice-secret") {
			t.Fatalf("publisher printed %s%s", out, errOut)
		}
	},
}

func TestPublisherContract(t *testing.T) {
	repo := newPubRepo(t)
	pass := func(t *testing.T, r *publisherRun, rule publisherRule) {
		t.Helper()
		var report CheckReport
		if got := report.Check(rule.name, r.form, func() error { return rule.run(r, t.Context()) }); got.Status != RulePassed {
			t.Fatalf("%s: %s: %s", rule.name, got.Status, got.Detail)
		}
	}
	for _, form := range []string{DeliveryCommit, DeliveryFiles} {
		t.Run(form, func(t *testing.T) {
			t.Parallel()
			b := newPubBackend(t, form, repo)
			pass(t, b.publisherRun, publisherHandshakeRules[0])
			pass(t, b.publisherRun, publisherHandshakeRules[1])
			for _, rule := range publisherFormRules {
				pass(t, b.publisherRun, rule)
				switch rule.name {
				case "the same op_id and content keeps the change":
					b.wantEffects(1, 0)
				case "the same op_id with other content updates the change":
					b.wantEffects(2, 1)
				}
			}
			if left := b.left(); len(left) != 0 {
				t.Fatalf("left %q", left)
			}
		})
		for _, rule := range publisherOutsideRules {
			if rule.form != "" && rule.form != form {
				continue
			}
			t.Run(rule.name+"/"+form, func(t *testing.T) {
				t.Parallel()
				show, ok := publisherOutsideCases[rule.name]
				if !ok {
					t.Fatal("no case shows this rule with the fake")
				}
				show(t, newPubBackend(t, form, repo))
			})
		}
	}
	t.Run("a delivery that is not listed is refused before the call", func(t *testing.T) {
		for listed, form := range map[string]string{DeliveryCommit: DeliveryFiles, DeliveryFiles: DeliveryCommit} {
			got := filepath.Join(t.TempDir(), "request")
			client := NewCommandPublisher("sh", "-c", `printf '%s\n' "$1"; read -r line && printf '%s' "$line" >"$2"; printf '{"state":"unknown"}\n'`,
				"publisher", `{"kind":"publisher","contract_version":"1.0","capabilities":["publish","query"],"deliveries":["`+listed+`"]}`, got)
			run, err := PublisherCheck{Client: client, Target: pubTarget, Repository: repo, OpID: "op-alice"}.prepare(t.Context(), t.TempDir(), form)
			if err != nil {
				t.Fatal(err)
			}
			_, publishErr := run.publish(t.Context(), 0)
			_, _, queryErr := run.query(t.Context())
			for _, err := range []error{publishErr, queryErr} {
				var pe *PublisherError
				if !errors.As(err, &pe) || pe.Class != "invalid" {
					t.Fatalf("%s to a publisher of %s: %v", form, listed, err)
				}
			}
			if _, err := os.Stat(got); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the request reached the publisher: %v", err)
			}
		}
	})
	t.Run("client keeps the environment and never prompts", func(t *testing.T) {
		t.Setenv("PUBLISHER_ORDINARY_VAR", "alice-ordinary")
		envFile := filepath.Join(t.TempDir(), "env")
		pub := NewCommandPublisher("sh", "-c",
			`printf '%s\n' '{"kind":"publisher","contract_version":"1.0","capabilities":["query"],"deliveries":["commit"]}'; cat >/dev/null; printf 'ordinary=%s\nprompt=%s\n' "$PUBLISHER_ORDINARY_VAR" "$GIT_TERMINAL_PROMPT" >"$1"; printf '%s\n' '{"state":"unknown","reason":"env check"}'`,
			"publisher", envFile)
		if _, err := pub.Query(t.Context(), PublisherRequest{OpID: "op-alice-env", Target: pubTarget, Repository: t.TempDir()}); err != nil {
			t.Fatalf("query: %v", err)
		}
		raw, err := os.ReadFile(envFile)
		if err != nil {
			t.Fatal(err)
		}
		want := "ordinary=alice-ordinary\nprompt=0\n"
		if string(raw) != want {
			t.Fatalf("publisher saw env:\n%s\nwant:\n%s", raw, want)
		}
	})
	t.Run("transcripts", func(t *testing.T) {
		files, _ := filepath.Glob(filepath.Join(transcriptDir, "publisher-*.jsonl"))
		if len(files) == 0 {
			t.Fatal("no publisher transcripts")
		}
		for _, file := range files {
			t.Run(strings.TrimSuffix(filepath.Base(file), ".jsonl"), func(t *testing.T) {
				replayPublisherTranscript(t, file, newPubBackend(t, DeliveryCommit, repo))
			})
		}
	})
}

// replayPublisherTranscript sends each recorded request and compares the reply line.
func replayPublisherTranscript(t *testing.T, file string, b *pubBackend) {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	repo, err := json.Marshal(b.repository)
	if err != nil {
		t.Fatal(err)
	}
	subst := strings.NewReplacer(`"$REPO"`, string(repo), "$COMMIT", b.deliveries[0].Commit.ID, "$BASE", b.deliveries[0].Commit.Base)
	for _, line := range lines {
		var step struct {
			Control []string        `json:"control"`
			In      json.RawMessage `json:"in"`
			Out     map[string]any  `json:"out"`
		}
		if err := json.Unmarshal([]byte(subst.Replace(line)), &step); err != nil {
			t.Fatal(err)
		}
		if step.Control != nil {
			b.controlRaw(step.Control...)
			continue
		}
		var req PublisherRequest
		_ = json.Unmarshal(step.In, &req)
		out, _ := b.raw(req)
		_, reply, _ := strings.Cut(strings.TrimSpace(out), "\n")
		var got map[string]any
		if err := json.Unmarshal([]byte(reply), &got); err != nil {
			t.Fatalf("reply %q: %v", reply, err)
		}
		want := step.Out
		if want["observed_commit"] == "$OBSERVED" {
			if !commitIDPattern.MatchString(fmt.Sprint(got["observed_commit"])) {
				t.Fatalf("observed_commit %v is not a commit ID", got["observed_commit"])
			}
			want["observed_commit"] = got["observed_commit"]
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("reply %v, want %v", got, want)
		}
	}
}

func TestPublisherClientRejectsBadReplies(t *testing.T) {
	good := `{"kind":"publisher","contract_version":"1.0","capabilities":["publish","query"],"deliveries":["commit","files"]}`
	commit := strings.Repeat("a", 40)
	req := PublisherRequest{OpID: "op-alice-1", Target: pubTarget, Delivery: &PublisherDelivery{
		SHA256: pubDigest, Commit: &PublisherCommit{Repository: t.TempDir(), ID: commit, Base: commit}}}

	script := func(t *testing.T, stdout string) *CommandPublisher {
		t.Helper()
		reply := filepath.Join(t.TempDir(), "reply")
		if err := os.WriteFile(reply, []byte(stdout), 0o600); err != nil {
			t.Fatal(err)
		}
		return NewCommandPublisher("sh", "-c", `cat "$1"; cat >/dev/null`, "publisher", reply)
	}

	for _, tc := range []struct {
		name   string
		stdout string
		want   error
	}{
		{"wrong version", `{"kind":"publisher","contract_version":"99.0","capabilities":["publish"]}` + "\n" + `{"state":"submitted","external_ref":"r"}` + "\n", ErrUnsupportedVersion},
		{"wrong kind", `{"kind":"notifier","contract_version":"1.0","capabilities":["publish"]}` + "\n" + `{"state":"submitted","external_ref":"r"}` + "\n", ErrBadHandshake},
		{"operation not listed", `{"kind":"publisher","contract_version":"1.0","capabilities":["query"]}` + "\n" + `{"state":"submitted","external_ref":"r"}` + "\n", ErrBadHandshake},
		{"unknown state", good + "\n" + `{"state":"merged","external_ref":"r"}` + "\n", ErrBadPublisherReply},
		{"missing state", good + "\n" + `{"external_ref":"r"}` + "\n", ErrBadPublisherReply},
		{"missing external_ref", good + "\n" + `{"state":"submitted"}` + "\n", ErrBadPublisherReply},
		{"committed without observed commit", good + "\n" + `{"state":"committed","external_ref":"r","result_ref":"v1"}` + "\n", ErrBadPublisherReply},
		{"committed without result_ref", good + "\n" + `{"state":"committed","external_ref":"r","observed_commit":"` + commit + `"}` + "\n", ErrBadPublisherReply},
		{"missing reply", good + "\n", ErrBadPublisherReply},
		{"malformed commit ID", good + "\n" + `{"state":"committed","external_ref":"r","result_ref":"v1","observed_commit":"abc123"}` + "\n", ErrBadPublisherReply},
		{"uppercase commit ID", good + "\n" + `{"state":"committed","external_ref":"r","result_ref":"v1","observed_commit":"` + strings.ToUpper(commit) + `"}` + "\n", ErrBadPublisherReply},
		{"unknown error class", good + "\n" + `{"error":{"class":"fatal","message":"x"}}` + "\n", ErrBadPublisherReply},
		{"state beside error", good + "\n" + `{"state":"submitted","external_ref":"r","error":{"class":"auth","message":"x"}}` + "\n", ErrBadPublisherReply},
		{"oversized reply", good + "\n" + `{"state":"rejected","reason":"` + strings.Repeat("a", publisherReplyLimit) + `"}` + "\n", ErrBadPublisherReply},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := script(t, tc.stdout).Publish(t.Context(), req)
			if !errors.Is(err, tc.want) || got.State != "" {
				t.Fatalf("Publish = (%+v, %v), want %v", got, err, tc.want)
			}
		})
	}
	t.Run("cancel after request", func(t *testing.T) {
		watchdog, stop := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
		defer stop()
		ctx, cancel := context.WithCancel(watchdog)
		ready := filepath.Join(t.TempDir(), "ready")
		publisher := NewCommandPublisher("sh", "-c", `printf '%s\n' "$1"
IFS= read -r request || exit 1
touch "$2"
exec sleep 60`, "publisher", good, ready)
		done := make(chan error, 1)
		go func() {
			defer close(done)
			_, err := publisher.Publish(ctx, req)
			done <- err
		}()
		defer func() { cancel(); <-done }()
		if err := testcmd.WaitFor(watchdog, func() bool {
			_, err := os.Stat(ready)
			return err == nil
		}); err != nil {
			t.Fatalf("publisher did not read the request: %v", err)
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("Publish error = %v, want Canceled", err)
		}
	})
	t.Run("invalid request", func(t *testing.T) {
		commit, files := req.Delivery.Commit, &PublisherFiles{Path: t.TempDir()}
		for name, d := range map[string]*PublisherDelivery{
			"no delivery":   nil,
			"neither form":  {SHA256: pubDigest},
			"both forms":    {SHA256: pubDigest, Commit: commit, Files: files},
			"no sha256":     {Files: files},
			"no files path": {SHA256: pubDigest, Files: &PublisherFiles{}},
			"branch name":   {SHA256: pubDigest, Commit: &PublisherCommit{Repository: commit.Repository, ID: "main", Base: commit.Base}},
		} {
			if err := validatePublisherRequest(PublisherRequest{Op: PublisherPublish, OpID: "op-alice-1", Target: pubTarget, Delivery: d}); err == nil {
				t.Errorf("%s was accepted", name)
			}
		}
	})
	t.Run("files carry no observed commit", func(t *testing.T) {
		query := PublisherRequest{OpID: "op-alice-1", Target: pubTarget, ObservePath: t.TempDir()}
		reply := `{"state":"committed","external_ref":"r","result_ref":"v1"`
		if _, err := script(t, good+"\n"+reply+"}\n").Query(t.Context(), query); err != nil {
			t.Fatal(err)
		}
		if _, err := script(t, good+"\n"+reply+`,"observed_commit":"`+commit+`"}`+"\n").Query(t.Context(), query); !errors.Is(err, ErrBadPublisherReply) {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("error reply is an error", func(t *testing.T) {
		_, err := script(t, good+"\n"+`{"error":{"class":"auth","message":"no credentials"},"retry_after_seconds":5}`+"\n").Publish(t.Context(), req)
		var pe *PublisherError
		if !errors.As(err, &pe) || pe.Class != "auth" || pe.RetryAfterSeconds != 5 {
			t.Fatalf("error = %v", err)
		}
	})
}
