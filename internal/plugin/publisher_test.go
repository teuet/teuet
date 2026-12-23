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
type pubRepo struct {
	path, base string
	commits    map[string]string
}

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
	r.commits = map[string]string{"first": commit("first"), "second": commit("second")}
	return r
}

// pubBackend runs one publisher: the fake with its controls, or an external command.
type pubBackend struct {
	t      *testing.T
	bin    string
	dir    string // fake state directory; empty for an external publisher
	form   string // DeliveryCommit or DeliveryFiles
	target string // one per form: the state of an external publisher outlives a case
	repo   pubRepo
	client *CommandPublisher
}

func newPubBackend(t *testing.T, external bool, form string, repo pubRepo) *pubBackend {
	t.Helper()
	b := &pubBackend{t: t, form: form, target: pubTarget, repo: repo}
	if form == DeliveryFiles {
		b.target = pubSite
	}
	if external {
		b.bin = os.Getenv("TEUET_TEST_PUBLISHER")
		b.client = NewCommandPublisher(b.bin)
		return b
	}
	b.bin, b.dir = fakePublisherBinary(t), t.TempDir()
	b.client = NewCommandPublisher("env", b.fakeDir(), b.bin) // t.Setenv would rule out parallel cases
	return b
}

func (b *pubBackend) fakeDir() string { return "TEUET_FAKE_PUBLISHER_DIR=" + b.dir }

// delivery is finished work in the form under test. Another text is other content.
func (b *pubBackend) delivery(text string) *PublisherDelivery {
	b.t.Helper()
	sum := sha256.Sum256([]byte(text))
	d := &PublisherDelivery{SHA256: hex.EncodeToString(sum[:])}
	if b.form == DeliveryCommit {
		d.Commit = &PublisherCommit{Repository: b.repo.path, ID: b.repo.commits[text], Base: b.repo.base}
		return d
	}
	d.Files = &PublisherFiles{Path: b.t.TempDir()}
	for name, content := range map[string]string{"index.txt": text, "sub/bob.txt": "bob"} {
		file := filepath.Join(d.Files.Path, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o755), os.WriteFile(file, []byte(content), 0o444)); err != nil {
			b.t.Fatal(err)
		}
	}
	return d
}

func (b *pubBackend) publishReq(op, text string) PublisherRequest {
	return PublisherRequest{Op: PublisherPublish, OpID: op, Target: b.target, Delivery: b.delivery(text)}
}

func (b *pubBackend) queryReq(op string) PublisherRequest {
	req := PublisherRequest{Op: PublisherQuery, OpID: op, Target: b.target}
	if b.form == DeliveryCommit {
		req.Repository = b.repo.path
	} else {
		req.ObservePath = b.t.TempDir()
	}
	return req
}

// observe queries a files change and returns the reply and what the target holds now.
func (b *pubBackend) observe(op string) (PublisherReply, map[string]string) {
	b.t.Helper()
	req := b.queryReq(op)
	reply, err := b.client.Query(b.t.Context(), req)
	if err != nil {
		b.t.Fatalf("query: %v", err)
	}
	held := map[string]string{}
	for _, name := range []string{"index.txt", "sub/bob.txt"} {
		raw, err := os.ReadFile(filepath.Join(req.ObservePath, name))
		if err != nil {
			b.t.Fatal(err)
		}
		held[name] = string(raw)
	}
	return reply, held
}

func (b *pubBackend) handshake() Handshake {
	b.t.Helper()
	out, _ := b.raw(b.queryReq("op-alice-hs"))
	first, _, _ := strings.Cut(out, "\n")
	var hs Handshake
	if err := json.Unmarshal([]byte(first), &hs); err != nil {
		b.t.Fatalf("handshake %q: %v", first, err)
	}
	return hs
}

func (b *pubBackend) publish(op, text string) PublisherReply {
	b.t.Helper()
	r, err := b.client.Publish(b.t.Context(), b.publishReq(op, text))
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
	cmd := exec.Command(b.bin, args...)
	cmd.Env = append(os.Environ(), b.fakeDir())
	if raw, err := cmd.CombinedOutput(); err != nil {
		b.t.Fatalf("control %v: %v: %s", args, err, raw)
	}
}

// raw runs one call with a credential in the environment and returns stdout and stderr.
func (b *pubBackend) raw(req PublisherRequest) (string, string) {
	b.t.Helper()
	payload, _ := json.Marshal(req)
	cmd := exec.Command(b.bin)
	cmd.Env = append(os.Environ(), "TEUET_FAKE_PUBLISHER_TOKEN=token-alice-secret")
	if b.dir != "" {
		cmd.Env = append(cmd.Env, b.fakeDir())
	}
	cmd.Stdin = bytes.NewReader(append(payload, '\n'))
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	_ = cmd.Run()
	return out.String(), errOut.String()
}

func (b *pubBackend) changeRecord(op string) map[string]any {
	b.t.Helper()
	raw, err := os.ReadFile(filepath.Join(b.dir, "changes", refFor(b.target, op)+".json"))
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
		form     string // empty for both
		fakeOnly bool   // needs controls only the fake has
		run      func(t *testing.T, b *pubBackend)
	}{
		{"handshake lists operations", "", false, func(t *testing.T, b *pubBackend) {
			hs := b.handshake()
			if err := ValidateHandshake(hs, KindPublisher); err != nil {
				t.Fatal(err)
			}
			for _, op := range []string{PublisherPublish, PublisherQuery} {
				if !slices.Contains(hs.Capabilities, op) {
					t.Fatalf("capabilities %v lack %s", hs.Capabilities, op)
				}
			}
		}},
		{"same op_id and content takes effect once", "", false, func(t *testing.T, b *pubBackend) {
			first, second := b.publish("op-alice-1", "first"), b.publish("op-alice-1", "first")
			if first.State != PublisherSubmitted || first.ExternalRef == "" || first.ExternalRef != second.ExternalRef {
				t.Fatalf("replies %+v then %+v", first, second)
			}
			if b.dir != "" && b.changeRecord("op-alice-1")["updates"] != float64(1) {
				t.Fatalf("record %v, want one effect", b.changeRecord("op-alice-1"))
			}
		}},
		{"same op_id with other content updates the same change", "", false, func(t *testing.T, b *pubBackend) {
			first, second := b.publish("op-alice-2", "first"), b.publish("op-alice-2", "second")
			if first.ExternalRef == "" || first.ExternalRef != second.ExternalRef || second.State != PublisherSubmitted {
				t.Fatalf("replies %+v then %+v", first, second)
			}
			if b.dir != "" {
				rec := b.changeRecord("op-alice-2")
				if rec["delivery"].(map[string]any)["sha256"] != b.delivery("second").SHA256 || rec["updates"] != float64(2) {
					t.Fatalf("record %v, want the second content applied once", rec)
				}
			}
		}},
		{"query finds the change from op_id and target alone", "", false, func(t *testing.T, b *pubBackend) {
			if b.dir != "" { // The first publish takes effect and its reply is lost.
				b.control("arm", "lose-reply")
				if _, err := b.client.Publish(t.Context(), b.publishReq("op-alice-3", "first")); !errors.Is(err, ErrBadPublisherReply) {
					t.Fatalf("lost reply error = %v", err)
				}
			} else {
				b.publish("op-alice-3", "first")
			}
			got := b.query("op-alice-3")
			if got.State != PublisherSubmitted || got.ExternalRef == "" {
				t.Fatalf("query = %+v", got)
			}
			if again := b.publish("op-alice-3", "first"); again.ExternalRef != got.ExternalRef {
				t.Fatalf("retry made another change: %+v vs %+v", again, got)
			}
		}},
		{"unknown is not a rejection", "", false, func(t *testing.T, b *pubBackend) {
			if got := b.query("op-bob-never"); got.State != PublisherUnknown || got.Reason == "" {
				t.Fatalf("query of an unpublished op = %+v", got)
			}
			if b.dir == "" {
				return
			}
			b.publish("op-bob-4", "first")
			b.control("unknown", b.target, "op-bob-4")
			if got := b.query("op-bob-4"); got.State != PublisherUnknown || got.Reason == "" {
				t.Fatalf("query = %+v", got)
			}
		}},
		{"committed unchanged is already in the repository", DeliveryCommit, true, func(t *testing.T, b *pubBackend) {
			b.publish("op-alice-5", "first")
			b.control("merge", "unchanged", b.target, "op-alice-5")
			got := b.query("op-alice-5")
			if got.State != PublisherCommitted || got.ObservedCommit != b.repo.commits["first"] || got.ResultRef == "" {
				t.Fatalf("query = %+v", got)
			}
			gitIn(t, b.repo.path, "cat-file", "-e", got.ObservedCommit+"^{commit}")
		}},
		{"committed squashed is fetched into the repository", DeliveryCommit, true, func(t *testing.T, b *pubBackend) {
			b.publish("op-alice-6", "first")
			b.control("merge", "squash", b.target, "op-alice-6")
			got := b.query("op-alice-6")
			if got.State != PublisherCommitted || got.ObservedCommit == b.repo.commits["first"] {
				t.Fatalf("query = %+v, want a rewritten commit", got)
			}
			gitIn(t, b.repo.path, "cat-file", "-e", got.ObservedCommit+"^{commit}")
			if a, c := gitIn(t, b.repo.path, "rev-parse", got.ObservedCommit+"^{tree}"), gitIn(t, b.repo.path, "rev-parse", b.repo.commits["first"]+"^{tree}"); a != c {
				t.Fatalf("tree %s, want %s", a, c)
			}
		}},
		{"committed files are written into observe_path", DeliveryFiles, true, func(t *testing.T, b *pubBackend) {
			b.publish("op-alice-11", "first")
			b.publish("op-alice-11", "second")
			b.control("merge", "unchanged", b.target, "op-alice-11")
			got, held := b.observe("op-alice-11")
			if got.State != PublisherCommitted || got.ResultRef == "" || held["index.txt"] != "second" || held["sub/bob.txt"] != "bob" {
				t.Fatalf("query = %+v, target holds %v", got, held)
			}
			b.control("edit", "index.txt", b.target, "op-alice-11")
			edited, held := b.observe("op-alice-11")
			if edited.State != PublisherCommitted || edited.ResultRef == got.ResultRef || held["index.txt"] != "edited outside\n" || held["sub/bob.txt"] != "bob" {
				t.Fatalf("query after an outside edit = %+v, target holds %v", edited, held)
			}
		}},
		{"rejected carries untrusted bounded reason", "", true, func(t *testing.T, b *pubBackend) {
			b.publish("op-bob-7", "first")
			b.control("reject", strings.Repeat("no ", 2000), b.target, "op-bob-7")
			got := b.query("op-bob-7")
			if got.State != PublisherRejected || got.Reason == "" || len(got.Reason) > 1024 {
				t.Fatalf("query = state %q, %d reason bytes", got.State, len(got.Reason))
			}
		}},
		{"withdraw closes an open change", "", false, func(t *testing.T, b *pubBackend) {
			pub := b.publish("op-bob-8", "first")
			req := PublisherRequest{OpID: "op-bob-8", Target: b.target, ExternalRef: pub.ExternalRef}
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
		{"an error reply is never a state", "", true, func(t *testing.T, b *pubBackend) {
			b.control("arm", "rate-limit")
			got, err := b.client.Publish(t.Context(), b.publishReq("op-alice-9", "first"))
			var pe *PublisherError
			if !errors.As(err, &pe) || pe.Class != "transient" || pe.RetryAfterSeconds != 30 || got.State != "" {
				t.Fatalf("publish = %+v, %v", got, err)
			}
			if q := b.query("op-alice-9"); q.State != PublisherUnknown {
				t.Fatalf("rate limited call took effect: %+v", q)
			}
		}},
		{"credentials are never printed", "", false, func(t *testing.T, b *pubBackend) {
			out, errOut := b.raw(b.publishReq("op-alice-10", "first"))
			if strings.Contains(out+errOut, "token-alice-secret") {
				t.Fatal("publisher printed its credential")
			}
		}},
	}
	repo := newPubRepo(t)
	for _, tc := range cases {
		for _, form := range []string{DeliveryCommit, DeliveryFiles} {
			if tc.form != "" && tc.form != form {
				continue
			}
			t.Run(tc.rule+"/"+form+"/fake", func(t *testing.T) {
				t.Parallel()
				tc.run(t, newPubBackend(t, false, form, repo))
			})
			t.Run(tc.rule+"/"+form+"/external", func(t *testing.T) {
				if os.Getenv("TEUET_TEST_PUBLISHER") == "" || tc.fakeOnly {
					t.Skip("set TEUET_TEST_PUBLISHER to run this rule against another publisher")
				}
				b := newPubBackend(t, true, form, repo)
				if !slices.Contains(b.handshake().Deliveries, form) {
					t.Skip("the publisher does not list " + form)
				}
				tc.run(t, b)
			})
		}
	}
	t.Run("a delivery that is not listed is refused before the call", func(t *testing.T) {
		for listed, form := range map[string]string{DeliveryCommit: DeliveryFiles, DeliveryFiles: DeliveryCommit} {
			got := filepath.Join(t.TempDir(), "request")
			client := NewCommandPublisher("sh", "-c", `printf '%s\n' "$1"; read -r line && printf '%s' "$line" >"$2"; printf '{"state":"unknown"}\n'`,
				"publisher", `{"kind":"publisher","contract_version":"1.0","capabilities":["publish","query"],"deliveries":["`+listed+`"]}`, got)
			b := &pubBackend{t: t, form: form, target: pubTarget, repo: repo}
			_, publishErr := client.Publish(t.Context(), b.publishReq("op-alice-12", "first"))
			_, queryErr := client.Query(t.Context(), b.queryReq("op-alice-12"))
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
				replayPublisherTranscript(t, file, newPubBackend(t, false, DeliveryCommit, repo), true)
				if os.Getenv("TEUET_TEST_PUBLISHER") == "" {
					return
				}
				if b := newPubBackend(t, true, DeliveryCommit, repo); slices.Contains(b.handshake().Deliveries, DeliveryCommit) {
					replayPublisherTranscript(t, file, b, false)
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
	subst := strings.NewReplacer("$REPO", b.repo.path, "$COMMIT", b.repo.commits["first"], "$BASE", b.repo.base)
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
	good := `{"kind":"publisher","contract_version":"1.0","capabilities":["publish","query"],"deliveries":["commit","files"]}`
	commit := strings.Repeat("a", 40)
	req := PublisherRequest{OpID: "op-alice-1", Target: pubTarget, Delivery: &PublisherDelivery{
		SHA256: pubDigest, Commit: &PublisherCommit{Repository: t.TempDir(), ID: commit, Base: commit}}}
	script := func(stdout string) *CommandPublisher {
		return NewCommandPublisher("sh", "-c", `printf '%s' "$1"; cat >/dev/null`, "publisher", stdout)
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
			got, err := script(tc.stdout).Publish(t.Context(), req)
			if !errors.Is(err, tc.want) || got.State != "" {
				t.Fatalf("Publish = (%+v, %v), want %v", got, err, tc.want)
			}
		})
	}
	t.Run("timeout", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		_, err := NewCommandPublisher("sh", "-c", "exec sleep 60").Publish(ctx, req)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Publish error = %v, want deadline exceeded", err)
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
		if _, err := script(good+"\n"+reply+"}\n").Query(t.Context(), query); err != nil {
			t.Fatal(err)
		}
		if _, err := script(good+"\n"+reply+`,"observed_commit":"`+commit+`"}`+"\n").Query(t.Context(), query); !errors.Is(err, ErrBadPublisherReply) {
			t.Fatalf("error = %v", err)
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
