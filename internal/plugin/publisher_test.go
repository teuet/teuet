package plugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	pubTarget = "example.invalid/alice/project:main"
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
		fakePubBin = filepath.Join(dir, "fake-publisher")
		if raw, err := exec.Command("go", "build", "-o", fakePubBin, "../../plugins/publisher/fake").CombinedOutput(); err != nil {
			fakePubErr = fmt.Errorf("go build fake publisher: %w: %s", err, raw)
		}
	})
	if fakePubErr != nil {
		t.Fatal(fakePubErr)
	}
	return fakePubBin
}

// pubRepo is a local repository with a base commit and two candidate commits.
type pubRepo struct{ path, base, commit, commit2 string }

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=bob", "GIT_AUTHOR_EMAIL=bob@example.invalid",
		"GIT_COMMITTER_NAME=bob", "GIT_COMMITTER_EMAIL=bob@example.invalid")
	raw, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, raw)
	}
	return strings.TrimSpace(string(raw))
}

func newPubRepo(t *testing.T) pubRepo {
	t.Helper()
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q")
	commit := func(name string) string {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
		gitIn(t, dir, "add", name)
		gitIn(t, dir, "commit", "-q", "-m", name)
		return gitIn(t, dir, "rev-parse", "HEAD")
	}
	r := pubRepo{path: dir, base: commit("base")}
	r.commit = commit("first")
	r.commit2 = commit("second")
	return r
}

// pubBackend runs one publisher: the fake with its controls, or an external command.
type pubBackend struct {
	t      *testing.T
	bin    string
	dir    string // fake state directory; empty for an external publisher
	repo   pubRepo
	client *CommandPublisher
}

func newPubBackend(t *testing.T, external bool) *pubBackend {
	t.Helper()
	b := &pubBackend{t: t, repo: newPubRepo(t)}
	if external {
		b.bin = os.Getenv("TEUET_TEST_PUBLISHER")
	} else {
		b.bin, b.dir = fakePublisherBinary(t), t.TempDir()
		t.Setenv("TEUET_FAKE_PUBLISHER_DIR", b.dir)
	}
	b.client = NewCommandPublisher(b.bin)
	return b
}

func (b *pubBackend) publishReq(op, commit string) PublisherRequest {
	return PublisherRequest{OpID: op, Target: pubTarget, Repository: b.repo.path, Commit: commit, Base: b.repo.base, DeliverySHA256: pubDigest}
}

func (b *pubBackend) queryReq(op string) PublisherRequest {
	return PublisherRequest{OpID: op, Target: pubTarget, Repository: b.repo.path}
}

func (b *pubBackend) publish(op, commit string) PublisherReply {
	b.t.Helper()
	r, err := b.client.Publish(b.t.Context(), b.publishReq(op, commit))
	if err != nil {
		b.t.Fatalf("publish: %v", err)
	}
	return r
}

func (b *pubBackend) query(op string) PublisherReply {
	b.t.Helper()
	r, err := b.client.Query(b.t.Context(), b.queryReq(op))
	if err != nil {
		b.t.Fatalf("query: %v", err)
	}
	return r
}

func (b *pubBackend) control(args ...string) {
	b.t.Helper()
	if raw, err := exec.Command(b.bin, args...).CombinedOutput(); err != nil {
		b.t.Fatalf("control %v: %v: %s", args, err, raw)
	}
}

// raw runs one call with the process environment and returns stdout and stderr.
func (b *pubBackend) raw(req PublisherRequest) (string, string) {
	b.t.Helper()
	payload, _ := json.Marshal(req)
	cmd := exec.Command(b.bin)
	cmd.Stdin = bytes.NewReader(append(payload, '\n'))
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	_ = cmd.Run()
	return out.String(), errOut.String()
}

func (b *pubBackend) changeRecord(op string) map[string]any {
	b.t.Helper()
	raw, err := os.ReadFile(filepath.Join(b.dir, "changes", refFor(pubTarget, op)+".json"))
	if err != nil {
		b.t.Fatal(err)
	}
	var rec map[string]any
	if err := json.Unmarshal(raw, &rec); err != nil {
		b.t.Fatal(err)
	}
	return rec
}

// refFor mirrors the fake's external reference so a test can find its state file.
func refFor(target, op string) string {
	sum := sha256.Sum256([]byte(target + "\x00" + op))
	return "change-" + hex.EncodeToString(sum[:6])
}

func TestPublisherContract(t *testing.T) {
	cases := []struct {
		rule     string
		fakeOnly bool // needs controls only the fake has
		run      func(t *testing.T, b *pubBackend)
	}{
		{"handshake lists operations", false, func(t *testing.T, b *pubBackend) {
			out, _ := b.raw(b.queryReq("op-alice-hs"))
			first, _, _ := strings.Cut(out, "\n")
			var hs Handshake
			if err := json.Unmarshal([]byte(first), &hs); err != nil {
				t.Fatalf("handshake %q: %v", first, err)
			}
			if err := ValidateHandshake(hs, KindPublisher); err != nil {
				t.Fatal(err)
			}
			for _, op := range []string{PublisherPublish, PublisherQuery} {
				if !slices.Contains(hs.Capabilities, op) {
					t.Fatalf("capabilities %v lack %s", hs.Capabilities, op)
				}
			}
		}},
		{"same op_id and commit takes effect once", false, func(t *testing.T, b *pubBackend) {
			first, second := b.publish("op-alice-1", b.repo.commit), b.publish("op-alice-1", b.repo.commit)
			if first.State != PublisherSubmitted || first.ExternalRef == "" || first.ExternalRef != second.ExternalRef {
				t.Fatalf("replies %+v then %+v", first, second)
			}
			if b.dir != "" && b.changeRecord("op-alice-1")["updates"] != float64(1) {
				t.Fatalf("record %v, want one effect", b.changeRecord("op-alice-1"))
			}
		}},
		{"same op_id with another commit updates the same change", false, func(t *testing.T, b *pubBackend) {
			first, second := b.publish("op-alice-2", b.repo.commit), b.publish("op-alice-2", b.repo.commit2)
			if first.ExternalRef == "" || first.ExternalRef != second.ExternalRef || second.State != PublisherSubmitted {
				t.Fatalf("replies %+v then %+v", first, second)
			}
			if b.dir != "" {
				if rec := b.changeRecord("op-alice-2"); rec["commit"] != b.repo.commit2 || rec["updates"] != float64(2) {
					t.Fatalf("record %v, want the second commit applied once", rec)
				}
			}
		}},
		{"query finds the change from op_id and target alone", false, func(t *testing.T, b *pubBackend) {
			if b.dir != "" { // The first publish takes effect and its reply is lost.
				b.control("arm", "lose-reply")
				if _, err := b.client.Publish(t.Context(), b.publishReq("op-alice-3", b.repo.commit)); !errors.Is(err, ErrBadPublisherReply) {
					t.Fatalf("lost reply error = %v", err)
				}
			} else {
				b.publish("op-alice-3", b.repo.commit)
			}
			got := b.query("op-alice-3")
			if got.State != PublisherSubmitted || got.ExternalRef == "" {
				t.Fatalf("query = %+v", got)
			}
			if again := b.publish("op-alice-3", b.repo.commit); again.ExternalRef != got.ExternalRef {
				t.Fatalf("retry made another change: %+v vs %+v", again, got)
			}
		}},
		{"unknown is not a rejection", false, func(t *testing.T, b *pubBackend) {
			if got := b.query("op-bob-never"); got.State != PublisherUnknown || got.Reason == "" {
				t.Fatalf("query of an unpublished op = %+v", got)
			}
			if b.dir == "" {
				return
			}
			b.publish("op-bob-4", b.repo.commit)
			b.control("unknown", pubTarget, "op-bob-4")
			if got := b.query("op-bob-4"); got.State != PublisherUnknown || got.Reason == "" {
				t.Fatalf("query = %+v", got)
			}
		}},
		{"committed unchanged is already in the repository", true, func(t *testing.T, b *pubBackend) {
			b.publish("op-alice-5", b.repo.commit)
			b.control("merge", "unchanged", pubTarget, "op-alice-5")
			got := b.query("op-alice-5")
			if got.State != PublisherCommitted || got.ObservedCommit != b.repo.commit || got.ResultRef == "" {
				t.Fatalf("query = %+v", got)
			}
			gitIn(t, b.repo.path, "cat-file", "-e", got.ObservedCommit+"^{commit}")
		}},
		{"committed squashed is fetched into the repository", true, func(t *testing.T, b *pubBackend) {
			b.publish("op-alice-6", b.repo.commit)
			b.control("merge", "squash", pubTarget, "op-alice-6")
			got := b.query("op-alice-6")
			if got.State != PublisherCommitted || got.ObservedCommit == b.repo.commit {
				t.Fatalf("query = %+v, want a rewritten commit", got)
			}
			gitIn(t, b.repo.path, "cat-file", "-e", got.ObservedCommit+"^{commit}")
			if a, c := gitIn(t, b.repo.path, "rev-parse", got.ObservedCommit+"^{tree}"), gitIn(t, b.repo.path, "rev-parse", b.repo.commit+"^{tree}"); a != c {
				t.Fatalf("tree %s, want %s", a, c)
			}
		}},
		{"rejected carries untrusted bounded reason", true, func(t *testing.T, b *pubBackend) {
			b.publish("op-bob-7", b.repo.commit)
			b.control("reject", strings.Repeat("no ", 2000), pubTarget, "op-bob-7")
			got := b.query("op-bob-7")
			if got.State != PublisherRejected || got.Reason == "" || len(got.Reason) > 1024 {
				t.Fatalf("query = state %q, %d reason bytes", got.State, len(got.Reason))
			}
		}},
		{"withdraw closes an open change", false, func(t *testing.T, b *pubBackend) {
			pub := b.publish("op-bob-8", b.repo.commit)
			req := PublisherRequest{OpID: "op-bob-8", Target: pubTarget, ExternalRef: pub.ExternalRef}
			got, err := b.client.Withdraw(t.Context(), req)
			if errors.Is(err, ErrBadHandshake) {
				t.Skip("withdraw is optional and not listed")
			}
			if err != nil || got.State != PublisherRejected {
				t.Fatalf("withdraw = %+v, %v", got, err)
			}
			if q := b.query("op-bob-8"); q.State != PublisherRejected {
				t.Fatalf("query after withdraw = %+v", q)
			}
		}},
		{"an error reply is never a state", true, func(t *testing.T, b *pubBackend) {
			b.control("arm", "rate-limit")
			got, err := b.client.Publish(t.Context(), b.publishReq("op-alice-9", b.repo.commit))
			var pe *PublisherError
			if !errors.As(err, &pe) || pe.Class != "transient" || pe.RetryAfterSeconds != 30 || got.State != "" {
				t.Fatalf("publish = %+v, %v", got, err)
			}
			if q := b.query("op-alice-9"); q.State != PublisherUnknown {
				t.Fatalf("rate limited call took effect: %+v", q)
			}
		}},
		{"credentials are never printed", false, func(t *testing.T, b *pubBackend) {
			t.Setenv("TEUET_FAKE_PUBLISHER_TOKEN", "token-alice-secret")
			out, errOut := b.raw(b.publishReq("op-alice-10", b.repo.commit))
			if strings.Contains(out+errOut, "token-alice-secret") {
				t.Fatal("publisher printed its credential")
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.rule, func(t *testing.T) {
			t.Run("fake", func(t *testing.T) { tc.run(t, newPubBackend(t, false)) })
			t.Run("external", func(t *testing.T) {
				if os.Getenv("TEUET_TEST_PUBLISHER") == "" || tc.fakeOnly {
					t.Skip("set TEUET_TEST_PUBLISHER to run this rule against another publisher")
				}
				tc.run(t, newPubBackend(t, true))
			})
		})
	}
	t.Run("client strips teuet credentials from publisher environment", func(t *testing.T) {
		t.Setenv("TEUET_NODE_TOKEN", "token-alice-node-secret")
		t.Setenv("PUBLISHER_ORDINARY_VAR", "alice-ordinary")
		envFile := filepath.Join(t.TempDir(), "env")
		pub := NewCommandPublisher("sh", "-c",
			`cat >/dev/null; printf 'token=%s\nordinary=%s\nprompt=%s\n' "$TEUET_NODE_TOKEN" "$PUBLISHER_ORDINARY_VAR" "$GIT_TERMINAL_PROMPT" >"$1"; printf '%s\n%s\n' '{"kind":"publisher","contract_version":"1.0","capabilities":["query"]}' '{"state":"unknown","reason":"env check"}'`,
			"publisher", envFile)
		if _, err := pub.Query(t.Context(), PublisherRequest{OpID: "op-alice-env", Target: pubTarget, Repository: t.TempDir()}); err != nil {
			t.Fatalf("query: %v", err)
		}
		raw, err := os.ReadFile(envFile)
		if err != nil {
			t.Fatal(err)
		}
		want := "token=\nordinary=alice-ordinary\nprompt=0\n"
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
				replayPublisherTranscript(t, file, newPubBackend(t, false), true)
				if ext := os.Getenv("TEUET_TEST_PUBLISHER"); ext != "" {
					replayPublisherTranscript(t, file, newPubBackend(t, true), false)
				}
			})
		}
	})
}

// replayPublisherTranscript sends each recorded request and compares the reply line.
// An external publisher cannot be driven by controls, so it is only held to the state.
func replayPublisherTranscript(t *testing.T, file string, b *pubBackend, exact bool) {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	subst := strings.NewReplacer("$REPO", b.repo.path, "$COMMIT", b.repo.commit, "$BASE", b.repo.base)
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
			if !exact {
				t.Skip("transcript needs fake controls")
			}
			b.control(step.Control...)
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
		if !exact {
			got, want = map[string]any{"state": got["state"]}, map[string]any{"state": want["state"]}
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("reply %v, want %v", got, want)
		}
	}
}

func TestPublisherClientRejectsBadReplies(t *testing.T) {
	good := `{"kind":"publisher","contract_version":"1.0","capabilities":["publish","query"]}`
	commit := strings.Repeat("a", 40)
	req := PublisherRequest{OpID: "op-alice-1", Target: pubTarget, Repository: t.TempDir(), Commit: commit, Base: commit, DeliverySHA256: pubDigest}
	script := func(stdout string) *CommandPublisher {
		return NewCommandPublisher("sh", "-c", `cat >/dev/null; printf '%s' "$1"`, "publisher", stdout)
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
		{"committed without observed commit", good + "\n" + `{"state":"committed","external_ref":"r"}` + "\n", ErrBadPublisherReply},
		{"missing reply", good + "\n", ErrBadPublisherReply},
		{"malformed commit ID", good + "\n" + `{"state":"committed","external_ref":"r","observed_commit":"abc123"}` + "\n", ErrBadPublisherReply},
		{"uppercase commit ID", good + "\n" + `{"state":"committed","external_ref":"r","observed_commit":"` + strings.ToUpper(commit) + `"}` + "\n", ErrBadPublisherReply},
		{"unknown error class", good + "\n" + `{"error":{"class":"fatal","message":"x"}}` + "\n", ErrBadPublisherReply},
		{"state beside error", good + "\n" + `{"state":"submitted","external_ref":"r","error":{"class":"auth","message":"x"}}` + "\n", ErrBadPublisherReply},
		{"oversized reply", good + "\n" + `{"state":"rejected","reason":"` + strings.Repeat("a", publisherReplyLimit) + `"}` + "\n", ErrBadPublisherReply},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := script(tc.stdout).Publish(t.Context(), req)
			if !errors.Is(err, tc.want) || got.State != "" {
				t.Fatalf("Publish = (%+v, %v), want %v", got, err, tc.want)
			}
		})
	}
	t.Run("timeout", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		_, err := NewCommandPublisher("sh", "-c", "cat >/dev/null; exec sleep 60").Publish(ctx, req)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Publish error = %v, want deadline exceeded", err)
		}
	})
	t.Run("invalid request", func(t *testing.T) {
		bad := req
		bad.Commit = "main"
		if _, err := script(good).Publish(t.Context(), bad); err == nil {
			t.Fatal("a branch name is not a commit ID")
		}
	})
	t.Run("error reply is an error", func(t *testing.T) {
		_, err := script(good+"\n"+`{"error":{"class":"auth","message":"no credentials"},"retry_after_seconds":5}`+"\n").Publish(t.Context(), req)
		var pe *PublisherError
		if !errors.As(err, &pe) || pe.Class != "auth" || pe.RetryAfterSeconds != 5 {
			t.Fatalf("error = %v", err)
		}
	})
}
