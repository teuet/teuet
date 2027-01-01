package nodeagent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/teuet/teuet/internal/domain"
)

// newsHost hosts a fake session whose member has the outbox events, one wait answer for each.
type newsHost struct {
	*hostL3Supervisor
	t       *testing.T
	clock   *movingClock
	events  []domain.WaitInboxResult
	open    []domain.WaitNotice
	journal string
	status  string
	wakeErr error
	askErr  error // of what the host asks L0 before it sends
	wakes   []string
}

func newNewsHost(t *testing.T) *newsHost {
	h := &newsHost{t: t, clock: &movingClock{at: baseTime}, status: sessionIdle}
	h.start(t.TempDir())
	return h
}

// start replaces the hosting process; the events, the session and the state directory stay.
func (h *newsHost) start(stateDir string) {
	h.t.Helper()
	pct := 80.0
	sup := newTestHostL3SupervisorWithClock(h.t, h.clock,
		func(context.Context) (*float64, bool, string) { return &pct, h.status == sessionIdle, "" },
		func(context.Context) (domain.L3Journal, error) { return domain.L3Journal{Content: h.journal}, nil }, "")
	sup.cfg.StateDir = stateDir
	sup.cfg.FormatL3News = func(res domain.WaitInboxResult) string {
		var b strings.Builder
		for _, line := range res.Status {
			fmt.Fprintf(&b, "  %s: %s %s", line.Title, line.Why, line.Question)
			if line.Return != nil {
				if line.Return.By.Kind == domain.PrincipalHuman && line.Return.By.ID != "" {
					fmt.Fprintf(&b, " by %s: %s", line.Return.By, line.Return.Reason)
				} else {
					fmt.Fprintf(&b, " %s", line.Return.Reason)
				}
			}
			if line.Ask != nil {
				fmt.Fprintf(&b, "  teuet ask answer --ask %s --option OPTION", line.Ref)
			}
			b.WriteByte('\n')
		}
		for _, line := range res.Summary {
			fmt.Fprintf(&b, "  %s\n", line)
		}
		for _, n := range res.Notices {
			fmt.Fprintf(&b, "  %s %s: %s\n", n.Kind, n.Handle, n.Text)
		}
		if len(res.Open) > 0 {
			fmt.Fprintf(&b, "  open: %d\n", len(res.Open))
		}
		return b.String()
	}
	sup.brief = func(context.Context) (string, error) {
		data, err := json.Marshal(domain.L3Brief{Cursor: int64(100 + len(h.events)), Words: h.open})
		return string(data), cmp.Or(h.askErr, err)
	}
	sup.statusLines = func(context.Context) ([]domain.StatusLine, error) {
		if len(h.events) == 0 {
			return nil, h.askErr
		}
		return h.events[len(h.events)-1].Open, h.askErr
	}
	sup.sessionStatus = func(context.Context) string { return h.status }
	sup.waitNews = func(_ context.Context, cursor int64) (domain.WaitInboxResult, error) {
		if next := int(cursor - 100); next < len(h.events) {
			res := h.events[next]
			res.Cursor = cursor + 1
			return res, nil
		}
		return domain.WaitInboxResult{Cursor: cursor, TimedOut: true}, nil
	}
	sup.wakeOverride = func(_ context.Context, message string) error {
		if h.wakeErr != nil {
			return h.wakeErr
		}
		h.wakes = append(h.wakes, message)
		return nil
	}
	if _, err := os.Stat(sup.newsPath()); os.IsNotExist(err) {
		if _, err := sup.writeBrief(h.t.Context()); err != nil {
			h.t.Fatal(err)
		}
	}
	h.hostL3Supervisor = sup
	h.tick()
}

func (h *newsHost) say(handle, text string) {
	n := domain.WaitNotice{Kind: "word", Handle: handle, Text: text}
	h.open = append(h.open, n)
	h.events = append(h.events, domain.WaitInboxResult{Count: 1, Notices: []domain.WaitNotice{n}})
}

// tick is one heartbeat; the wait it opened has answered when it returns.
func (h *newsHost) tick() error {
	h.t.Helper()
	h.clock.at = h.clock.at.Add(30 * time.Second)
	_, _, _, err := h.hostL3Supervisor.tick(h.t.Context())
	if h.waitAnswer != nil {
		answer := <-h.waitAnswer
		h.waitAnswer <- answer
	}
	return err
}

func (h *newsHost) ticks(d time.Duration) {
	h.t.Helper()
	for range d / (30 * time.Second) {
		if err := h.tick(); err != nil {
			h.t.Fatal(err)
		}
	}
}

// woken checks the wakes since the last call by what each must contain.
func (h *newsHost) woken(want ...[]string) {
	h.t.Helper()
	if len(h.wakes) != len(want) {
		h.t.Fatalf("wakes = %q, want %d", h.wakes, len(want))
	}
	for i, texts := range want {
		for _, text := range texts {
			if strings.Count(h.wakes[i], text) != 1 {
				h.t.Fatalf("wake = %q, want %q once", h.wakes[i], text)
			}
		}
	}
	h.wakes = nil
}

func TestIdleHostedSessionIsWokenOnce(t *testing.T) {
	h := newNewsHost(t)
	h.ticks(2 * time.Minute)
	h.woken()
	h.say("say-1", "Hold the release")
	h.ticks(5 * time.Minute)
	h.woken([]string{"word say-1: Hold the release"})
}

// A supervisor reads what was said to it as said, also when it is said again; other news is redacted.
func TestHostedWakeKeepsPathsInWords(t *testing.T) {
	const said, other = "  Read /home/alice/notes/plan.md first \n\n", "/home/alice/other.md"
	h := newNewsHost(t)
	h.status = "busy"
	h.say("say-1", said)
	h.events = append(h.events, domain.WaitInboxResult{Count: 1, Summary: []string{"Landed " + other},
		Notices: []domain.WaitNotice{{Kind: "remark", DossierID: "item", Handle: "item-a", Text: "See " + other}}})
	h.ticks(time.Minute)
	h.status = sessionIdle
	h.ticks(2 * time.Minute)
	h.woken([]string{"word say-1: " + said, "Landed [REDACTED_PATH]", "See [REDACTED_PATH]"})
	h.ticks(l3OpenWordDelay + time.Minute)
	h.woken([]string{l3OpenWordAgain, "word say-1: " + said})
}

func TestBusyHostedSessionGetsAllNewsTogether(t *testing.T) {
	h := newNewsHost(t)
	h.status = "busy"
	h.say("say-1", "First")
	h.events = append(h.events, domain.WaitInboxResult{Count: 1, Summary: []string{"Second landed"}})
	h.say("say-2", "Third")
	h.ticks(time.Hour)
	h.woken()
	h.status = sessionIdle
	h.ticks(2 * time.Minute)
	h.woken([]string{"First", "Second landed", "Third"})
}

func TestHostedWakeKeepsWordsPastItsLimit(t *testing.T) {
	h := newNewsHost(t)
	h.status = "busy"
	h.say("say-1", "First part. "+strings.Repeat("界", l3NewsMaxBytes)+" Last part.")
	h.say("say-2", "Second word.")
	h.ticks(3 * time.Minute)
	h.status = sessionIdle
	h.ticks(30 * time.Second)
	if len(h.wakes) != 1 || !strings.Contains(h.wakes[0], "First part.") || !strings.Contains(h.wakes[0], "more lines") {
		t.Fatal("the first wake did not reach the message limit")
	}
	first := h.wakes[0]
	h.wakes = nil

	h.start(h.cfg.StateDir)
	h.ticks(5 * time.Minute)
	joined := strings.Join(h.wakes, "\n")
	if strings.Contains(joined, "First part.") || !strings.Contains(joined, "Last part.") || !strings.Contains(joined, "Second word.") {
		t.Fatal("the host did not resume the first word and deliver the second after restart")
	}
	if got := strings.Count(first+joined, "界"); got != l3NewsMaxBytes {
		t.Errorf("the first delivery sent %d of %d runes", got, l3NewsMaxBytes)
	}
	h.wakes = nil
	h.ticks(time.Hour)
	joined = strings.Join(h.wakes, "\n")
	for _, phrase := range []string{"First part.", "Last part.", "Second word."} {
		if strings.Count(joined, phrase) != 1 {
			t.Errorf("the repeat did not deliver %q exactly once", phrase)
		}
	}
	if got := strings.Count(joined, "界"); got != l3NewsMaxBytes {
		t.Errorf("the repeat delivered %d of %d runes", got, l3NewsMaxBytes)
	}
	for _, wake := range h.wakes {
		if len(wake) > l3NewsMaxBytes || !utf8.ValidString(wake) {
			t.Errorf("repeat was %d bytes or broke a UTF-8 character", len(wake))
		}
	}
}

func alertLine(item domain.ID, text string) domain.StatusLine {
	return domain.StatusLine{DossierID: item, Group: domain.StatusNeedsYou, Title: "Item " + string(item), Why: "alert", Question: text}
}

func (h *newsHost) lacks(texts ...string) {
	h.t.Helper()
	for _, text := range texts {
		if strings.Contains(strings.Join(h.wakes, "\n"), text) {
			h.t.Fatalf("wakes = %q, want no %q", h.wakes, text)
		}
	}
}

func TestNewsRefreshKeepsOnlyUntoldReasons(t *testing.T) {
	h := newNewsHost(t)
	old, fresh := alertLine("a", "new question"), alertLine("b", "new rejection")
	fresh.Return = &domain.RoundReturn{Kind: "sent_back", Reason: "Missing guard"}
	lines := []domain.StatusLine{old, fresh}
	h.events = append(h.events, domain.WaitInboxResult{Count: 2, Status: lines, Open: lines})
	h.statusLines = func(context.Context) ([]domain.StatusLine, error) {
		old.Return = &domain.RoundReturn{Kind: "reopened", Reason: "Old finding"}
		return []domain.StatusLine{old, fresh}, nil
	}
	h.ticks(time.Minute)
	h.woken([]string{"new question", "new rejection", "Missing guard"})
	h.lacks("Old finding")
}

func TestHumanReturnReachesSupervisorAfterRework(t *testing.T) {
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	reviewer := domain.Principal{ID: "run-review", Kind: domain.PrincipalRun}
	rejected := func(item domain.ID, group domain.StatusGroup, why string, by domain.Principal, reason string) domain.StatusLine {
		return domain.StatusLine{
			DossierID: item, Group: group, Title: "Item " + string(item), Why: why,
			Return: &domain.RoundReturn{Kind: "sent_back", Reason: reason, By: by, At: baseTime},
		}
	}
	reworked := func(item domain.ID, group domain.StatusGroup, why string) domain.StatusLine {
		return domain.StatusLine{DossierID: item, Group: group, Title: "Item " + string(item), Why: why}
	}

	t.Run("busy_supervisor_and_host_restart", func(t *testing.T) {
		h := newNewsHost(t)
		h.status = "busy"
		sentBack := rejected("a", domain.StatusNeedsYou, "decision", alice, "Missing nil guard")
		h.events = append(h.events, domain.WaitInboxResult{
			Count: 1, Status: []domain.StatusLine{sentBack}, Open: []domain.StatusLine{sentBack}, Events: []domain.ID{"a"},
		})
		h.ticks(time.Minute)
		// Rework is delivered and verified while the supervisor is still busy, and the host restarts.
		delivered := reworked("a", domain.StatusRunning, "running")
		h.events = append(h.events, domain.WaitInboxResult{
			Count: 1, Status: []domain.StatusLine{delivered}, Open: nil,
		})
		h.ticks(time.Minute)
		h.start(h.cfg.StateDir)
		ready := reworked("a", domain.StatusNeedsYou, "decision")
		ready.Question = "Ready to approve"
		h.statusLines = func(context.Context) ([]domain.StatusLine, error) { return []domain.StatusLine{ready}, nil }
		h.woken()

		h.status = sessionIdle
		h.ticks(time.Minute)
		h.woken([]string{"Item a: decision Ready to approve", "by alice: Missing nil guard"})
		h.ticks(5 * time.Minute)
		h.woken()
	})

	t.Run("busy_supervisor_running_item_refreshes_to_present_state", func(t *testing.T) {
		h := newNewsHost(t)
		h.status = "busy"
		sentBack := rejected("a", domain.StatusRunning, "running", alice, "Handle empty input")
		h.events = append(h.events, domain.WaitInboxResult{
			Count: 1, Status: []domain.StatusLine{sentBack}, Events: []domain.ID{"a"},
		})
		h.ticks(time.Minute)
		ready := reworked("a", domain.StatusNeedsYou, "decision")
		ready.Question = "Rework delivered"
		h.statusLines = func(context.Context) ([]domain.StatusLine, error) { return []domain.StatusLine{ready}, nil }
		h.status = sessionIdle
		h.ticks(time.Minute)
		h.woken([]string{"Item a: decision Rework delivered", "by alice: Handle empty input"})
		h.ticks(5 * time.Minute)
		h.woken()
	})

	t.Run("across_compaction", func(t *testing.T) {
		c := newCompactRuntimeHarness(t, "claude")
		h := &newsHost{t: t, clock: c.clock, status: sessionIdle}
		h.start(c.stateDir)
		h.spec.ContextPolicy = HostL3ContextCompact
		h.spec.ContextWindow = 400_000
		h.spec.Runtime = "claude"
		h.loadCacheRatio = c.sup.loadCacheRatio
		h.probe = func(ctx context.Context) (*float64, bool, string) {
			r := readClaudeTranscript(c.path)
			r.file = sessionFile{c.path, "claude", readClaudeTranscript}
			r.usage.Session = "claude-s1"
			r.idle = c.claudeIdle
			h.observeUsage(r)
			pct, reason := r.contextLeft(400_000)
			return pct, r.idle, reason
		}
		h.hostL3Supervisor.journal = func(context.Context) (domain.L3Journal, error) { return c.journal, nil }

		// Trigger compaction.
		if err := h.tick(); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(h.wakes, []string{compactCommand}) {
			t.Fatalf("expected /compact, got wakes=%q", h.wakes)
		}
		h.wakes = nil

		// While compacting, person rejects with a reason and rework is delivered.
		sentBack := rejected("a", domain.StatusNeedsYou, "decision", alice, "Title is truncated")
		h.events = append(h.events, domain.WaitInboxResult{
			Count: 1, Status: []domain.StatusLine{sentBack}, Open: []domain.StatusLine{sentBack}, Events: []domain.ID{"a"},
		})
		if err := h.tick(); err != nil {
			t.Fatal(err)
		}
		h.woken()
		delivered := reworked("a", domain.StatusRunning, "running")
		h.statusLines = func(context.Context) ([]domain.StatusLine, error) { return []domain.StatusLine{delivered}, nil }

		// Compaction finishes: supervisor gets the post-compaction reread and then the person's rejection beside the present state.
		c.compact("boundary-1")
		h.ticks(time.Minute)
		h.woken([]string{"Reread the project guidance"}, []string{"Item a: running", "by alice: Title is truncated"})
		h.ticks(5 * time.Minute)
		h.woken()
	})

	t.Run("second_rejection_and_agent_rejection", func(t *testing.T) {
		h := newNewsHost(t)
		h.status = "busy"
		first := rejected("a", domain.StatusRunning, "running", alice, "First human reason")
		agent := rejected("a", domain.StatusRunning, "running", reviewer, "Agent lint reason")
		h.events = append(h.events,
			domain.WaitInboxResult{Count: 1, Status: []domain.StatusLine{first}, Events: []domain.ID{"a"}},
			domain.WaitInboxResult{Count: 1, Status: []domain.StatusLine{agent}, Events: []domain.ID{"a"}},
		)
		h.ticks(2 * time.Minute)
		h.statusLines = func(context.Context) ([]domain.StatusLine, error) {
			return []domain.StatusLine{reworked("a", domain.StatusRunning, "running")}, nil
		}
		h.status = sessionIdle
		h.ticks(time.Minute)
		h.lacks("Agent lint reason")
		h.woken([]string{"Item a: running", "by alice: First human reason"})

		// A second human rejection while busy replaces the earlier untold one.
		h.status = "busy"
		secondA := rejected("a", domain.StatusRunning, "running", alice, "Earlier still untold")
		secondB := rejected("a", domain.StatusRunning, "running", alice, "Latest open reason")
		h.events = append(h.events,
			domain.WaitInboxResult{Count: 1, Status: []domain.StatusLine{secondA}, Events: []domain.ID{"a"}},
			domain.WaitInboxResult{Count: 1, Status: []domain.StatusLine{secondB}, Events: []domain.ID{"a"}},
		)
		h.ticks(2 * time.Minute)
		h.status = sessionIdle
		h.ticks(time.Minute)
		h.lacks("Earlier still untold")
		h.woken([]string{"Item a: running", "by alice: Latest open reason"})
	})

	t.Run("settled_non_human_return_is_dropped", func(t *testing.T) {
		h := newNewsHost(t)
		h.status = "busy"
		agent := rejected("b", domain.StatusNeedsYou, "decision", reviewer, "Agent lint error")
		h.events = append(h.events, domain.WaitInboxResult{
			Count: 1, Status: []domain.StatusLine{agent}, Open: []domain.StatusLine{agent},
		})
		h.ticks(time.Minute)
		h.statusLines = func(context.Context) ([]domain.StatusLine, error) {
			return []domain.StatusLine{reworked("b", domain.StatusRunning, "running")}, nil
		}
		h.status = sessionIdle
		h.ticks(2 * time.Minute)
		h.woken()
	})
}

func TestCollectedNewsStatesEachThingOnce(t *testing.T) {
	h := newNewsHost(t)
	h.status = "busy"
	a, b, c := alertLine("a", "slow"), alertLine("b", "failed 3 times"), alertLine("c", "answered meanwhile")
	later := alertLine("b", "failed 4 times")
	word := domain.WaitNotice{Kind: "word", Handle: "say-1", Text: "Hold"}
	h.open = []domain.WaitNotice{word}
	h.events = append(h.events,
		domain.WaitInboxResult{Count: 3, Status: []domain.StatusLine{b, c}, Open: []domain.StatusLine{a, b, c},
			Notices: []domain.WaitNotice{word}, Summary: []string{"One landed", "Two landed"}},
		domain.WaitInboxResult{Count: 2, Open: []domain.StatusLine{a, later},
			Notices: []domain.WaitNotice{word}, Summary: []string{"Two landed", "Three landed"}})
	h.ticks(5 * time.Minute)
	h.status = sessionIdle
	h.ticks(time.Minute)
	h.lacks("failed 3 times", "Item c")
	h.woken([]string{"word say-1: Hold", "Item a: alert slow", "Item b: alert failed 4 times",
		"One landed", "Two landed", "Three landed"})
}

// TestSettledNewsIsNotSent covers what the supervisor deals with in the turn that the news waits for.
func TestSettledNewsIsNotSent(t *testing.T) {
	a, b := alertLine("a", "slow"), alertLine("b", "failed")
	unreachable := errors.New("no answer")
	for _, tc := range []struct {
		name  string
		words []string // still open after the turn
		lines []domain.StatusLine
		err   error
		want  [][]string
		lacks []string
	}{
		{"all settled", nil, nil, nil, nil, nil},
		{"one word open", []string{"say-2"}, nil, nil, [][]string{{"word say-2: Second"}}, []string{"say-1", "Item"}},
		{"one question open", nil, []domain.StatusLine{b}, nil, [][]string{{"Item b: alert failed"}}, []string{"say-", "Item a"}},
		{"question goes on by itself", nil, []domain.StatusLine{{DossierID: "a", Group: domain.StatusRunning, Title: "Item a", Why: "running"}}, nil, nil, nil},
		{"L0 unreachable", nil, nil, unreachable, [][]string{{"say-1: First", "say-2: Second", "Item a: alert slow", "Item b: alert failed"}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newNewsHost(t)
			h.status = "busy"
			h.say("say-1", "First")
			h.say("say-2", "Second")
			lines := []domain.StatusLine{a, b}
			h.events = append(h.events, domain.WaitInboxResult{Count: 2, Status: lines, Open: lines})
			h.ticks(5 * time.Minute)

			h.open = slices.DeleteFunc(h.open, func(w domain.WaitNotice) bool { return !slices.Contains(tc.words, w.Handle) })
			h.statusLines = func(context.Context) ([]domain.StatusLine, error) { return tc.lines, tc.err }
			h.askErr, h.status = tc.err, sessionIdle
			if err := h.tick(); !errors.Is(err, tc.err) {
				t.Fatalf("tick: %v", err)
			}
			h.lacks(tc.lacks...)
			h.woken(tc.want...)
			h.ticks(5 * time.Minute)
			h.woken()
		})
	}
}

// TestAnsweredQuestionLeavesTheOtherEventOfItsItem covers an event that shares the line of an open question.
func TestAnsweredQuestionLeavesTheOtherEventOfItsItem(t *testing.T) {
	question := domain.StatusLine{DossierID: "a", Ref: "ask-a", Group: domain.StatusNeedsYou, Title: "Item a", Why: "ask", Question: "Which route?"}
	running := domain.StatusLine{DossierID: "a", Group: domain.StatusRunning, Title: "Item a", Why: "running"}
	asked := domain.WaitInboxResult{Count: 1, Asks: []domain.Ask{{ID: "ask-a", DossierIDs: []domain.ID{"a"}}},
		Status: []domain.StatusLine{question}, Open: []domain.StatusLine{question}}
	happened := domain.WaitInboxResult{Count: 1, Status: asked.Status, Open: asked.Open, Events: []domain.ID{"a"}}
	both := asked
	both.Events = happened.Events
	gone := domain.WaitInboxResult{Count: 1, Summary: []string{"One landed"}}
	for _, tc := range []struct {
		name   string
		events []domain.WaitInboxResult
		lines  []domain.StatusLine
		want   [][]string
	}{
		{"only the question", []domain.WaitInboxResult{asked}, []domain.StatusLine{running}, nil},
		{"an event in the same answer", []domain.WaitInboxResult{both}, []domain.StatusLine{running}, [][]string{{"Item a: running"}}},
		{"an event after it", []domain.WaitInboxResult{asked, happened}, []domain.StatusLine{running}, [][]string{{"Item a: running"}}},
		{"an event before it", []domain.WaitInboxResult{happened, asked}, []domain.StatusLine{running}, [][]string{{"Item a: running"}}},
		{"the item is closed", []domain.WaitInboxResult{asked, happened}, nil, [][]string{{"Item a: question_settled"}}},
		{"answered before later news", []domain.WaitInboxResult{asked, happened, gone}, []domain.StatusLine{running}, [][]string{{"Item a: running", "One landed"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newNewsHost(t)
			h.status, h.events = "busy", tc.events
			h.ticks(5 * time.Minute)
			h.start(h.cfg.StateDir) // what happened outlives the host
			h.statusLines = func(context.Context) ([]domain.StatusLine, error) { return tc.lines, nil }
			h.status = sessionIdle
			h.ticks(time.Minute)
			h.lacks(question.Question)
			h.woken(tc.want...)
			h.ticks(5 * time.Minute)
			h.woken()
		})
	}
}

// TestSettledFindingLeavesTheOthersOfItsGroup covers the line of a group, which its first finding names.
func TestSettledFindingLeavesTheOthersOfItsGroup(t *testing.T) {
	group := func(ref, item domain.ID, title string) domain.StatusLine {
		return domain.StatusLine{Root: "alice:closed_findings:KR:1", Ref: ref, DossierID: item, Group: domain.StatusNeedsYou, Title: title, Why: "finding", Next: "decide"}
	}
	other := group("finding-9", "item-9", "Item 9")
	other.Root = "bob:closed_findings:KR:1"
	// Only the finding that changed is in the answer; the others of its line stood before.
	findings := []domain.AuditFinding{{ID: "finding-1", DossierID: "item-1"}}
	three := []domain.StatusLine{group("finding-1", "", "3 findings")}
	two := []domain.StatusLine{group("finding-2", "", "2 findings")}
	for _, tc := range []struct {
		name  string
		later []domain.WaitInboxResult
		lines []domain.StatusLine
		want  [][]string
	}{
		{"two left", nil, two, [][]string{{"2 findings"}}},
		{"one left, named by its item", nil, []domain.StatusLine{group("finding-3", "item-3", "Item 3")}, [][]string{{"Item 3"}}},
		{"settled before later news", []domain.WaitInboxResult{{Count: 1, Summary: []string{"One landed"}, Open: two}}, two, [][]string{{"2 findings", "One landed"}}},
		{"none left", nil, nil, nil},
		{"only another member's left", nil, []domain.StatusLine{other}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newNewsHost(t)
			h.status = "busy"
			h.events = append([]domain.WaitInboxResult{{Count: 1, Findings: findings, Status: three, Open: three}}, tc.later...)
			h.ticks(5 * time.Minute)
			h.statusLines = func(context.Context) ([]domain.StatusLine, error) { return tc.lines, nil }
			h.status = sessionIdle
			h.ticks(time.Minute)
			h.lacks("3 findings")
			h.woken(tc.want...)
			h.ticks(5 * time.Minute)
			h.woken()
		})
	}
}

func TestOpenDecisionComesAgainOnlyWhenItChanged(t *testing.T) {
	h := newNewsHost(t)
	a, b := alertLine("a", "slow"), alertLine("b", "failed 3 times")
	wake := func(event string, open ...domain.StatusLine) {
		h.events = append(h.events, domain.WaitInboxResult{Count: 1, Summary: []string{event}, Open: open})
		h.ticks(time.Minute)
	}
	wake("One landed", a, b)
	h.woken([]string{"One landed", "Item a", "Item b"})

	h.start(h.cfg.StateDir) // what was shown outlives the host
	b.Since = b.Since.Add(time.Hour)
	wake("Two landed", a, b)
	h.lacks("Item", "One landed")
	h.woken([]string{"Two landed", "open: 2"})

	b.Question = "failed 4 times"
	wake("Three landed", a, b)
	h.lacks("Item a")
	h.woken([]string{"Three landed", "Item b: alert failed 4 times"})

	wake("Four landed", b)
	h.lacks("Item")
	h.woken([]string{"Four landed"})
	wake("Five landed", a, b) // it was gone and is open again
	h.lacks("Item b")
	h.woken([]string{"Five landed", "Item a"})

	// An event of an item is told although its decision stays the same.
	h.events = append(h.events, domain.WaitInboxResult{Count: 1, Status: []domain.StatusLine{a}, Open: []domain.StatusLine{a, b}, Events: []domain.ID{"a"}})
	h.ticks(time.Minute)
	h.lacks("Item b")
	h.woken([]string{"Item a: alert slow"})
}

func TestOpenDecisionIgnoresAgesAndOrderButWakesOnRealChanges(t *testing.T) {
	h := newNewsHost(t)
	deadline := baseTime.Add(2 * time.Hour)
	askLine := func(since time.Time, opts []string) domain.StatusLine {
		return domain.StatusLine{
			DossierID: "item-a", Ref: "ask-1", Group: domain.StatusNeedsYou,
			Title: "Item A", Why: "ask", Question: "Ship now?", Next: "answer",
			Since: since,
			Ask: &domain.Ask{
				ID: "ask-1", Question: "Ship now?", Options: opts,
				Deadline: deadline, State: domain.AskOpen,
			},
		}
	}
	other := alertLine("item-b", "slow")
	line := askLine(baseTime, []string{"keep", "drop"})
	h.events = append(h.events, domain.WaitInboxResult{Count: 1, Status: []domain.StatusLine{line}, Open: []domain.StatusLine{line, other}})
	h.ticks(time.Minute)
	h.woken([]string{"Item A: ask Ship now?", "Item item-b: alert slow"})

	// Moving ages and reordering Open or Options do not wake.
	for _, age := range []time.Duration{5 * time.Minute, 15 * time.Minute} {
		moved := askLine(baseTime.Add(age), []string{"drop", "keep"})
		h.events = append(h.events, domain.WaitInboxResult{Count: 1, Status: []domain.StatusLine{moved}, Open: []domain.StatusLine{other, moved}})
		h.ticks(time.Minute)
		h.woken()
	}

	// New options wake once.
	withOption := askLine(baseTime.Add(20*time.Minute), []string{"keep", "drop", "defer"})
	h.events = append(h.events, domain.WaitInboxResult{Count: 1, Status: []domain.StatusLine{withOption}, Open: []domain.StatusLine{withOption, other}})
	h.ticks(time.Minute)
	h.woken([]string{"Item A: ask Ship now?"})

	// Another Ask on the item wakes once.
	secondAsk := withOption
	secondAsk.More = 1
	h.events = append(h.events, domain.WaitInboxResult{Count: 1, Status: []domain.StatusLine{secondAsk}, Open: []domain.StatusLine{secondAsk, other}})
	h.ticks(time.Minute)
	h.woken([]string{"Item A: ask Ship now?"})

	// Passing the deadline wakes once, not again afterwards.
	h.clock.at = deadline.Add(time.Minute)
	h.events = append(h.events, domain.WaitInboxResult{Count: 1, Status: []domain.StatusLine{secondAsk}, Open: []domain.StatusLine{secondAsk, other}})
	h.ticks(time.Minute)
	h.woken([]string{"Item A: ask Ship now?"})
	h.events = append(h.events, domain.WaitInboxResult{Count: 1, Status: []domain.StatusLine{secondAsk}, Open: []domain.StatusLine{secondAsk, other}})
	h.ticks(time.Minute)
	h.woken()
}

func TestRemarkDoesNotRepeatAnUnchangedQuestion(t *testing.T) {
	h := newNewsHost(t)
	question := domain.StatusLine{
		DossierID: "item-a", Ref: "ask-a", Group: domain.StatusNeedsYou,
		Title: "Item A", Why: "ask", Question: "Which route should we take?",
	}
	h.events = append(h.events, domain.WaitInboxResult{
		Count: 1, Status: []domain.StatusLine{question}, Open: []domain.StatusLine{question},
	})
	h.ticks(time.Minute)
	h.woken([]string{question.Question})

	remark := domain.WaitNotice{Kind: "remark", DossierID: question.DossierID, Handle: "item-a", Text: "The prototype is ready for a walkthrough."}
	h.events = append(h.events, domain.WaitInboxResult{
		Count: 1, Status: []domain.StatusLine{question}, Open: []domain.StatusLine{question}, Notices: []domain.WaitNotice{remark},
	})
	h.ticks(time.Minute)
	h.lacks(question.Question)
	h.woken([]string{remark.Text, "open: 1"})
}

func TestOpenDecisionThatWasCutComesAgain(t *testing.T) {
	h := newNewsHost(t)
	var open []domain.StatusLine
	for i := range 70 {
		open = append(open, alertLine(domain.ID(fmt.Sprintf("%02d", i)), "slow"))
	}
	for _, want := range [][]string{{"landed", "Item 00:", "Item 56:"}, {"landed", "Item 57:", "Item 69:"}} {
		h.events = append(h.events, domain.WaitInboxResult{Count: 1, Summary: []string{"landed"}, Open: open})
		h.ticks(time.Minute)
		h.woken(want)
	}
}

func TestFailedNewsWakeIsTriedAgain(t *testing.T) {
	h := newNewsHost(t)
	h.wakeErr = errors.New("no session")
	h.say("say-1", "Hold")
	h.ticks(30 * time.Second)
	for range 2 {
		if err := h.tick(); !errors.Is(err, h.wakeErr) {
			t.Fatalf("tick: %v", err)
		}
	}
	h.wakeErr = nil
	h.ticks(2 * time.Minute)
	h.woken([]string{"Hold"})
}

func TestRestartedHostKeepsTheNews(t *testing.T) {
	h := newNewsHost(t)
	h.status = "busy"
	h.say("say-1", "Before the restart")
	h.ticks(time.Minute)
	h.events = append(h.events, domain.WaitInboxResult{Count: 1, Summary: []string{"closed: Last item — confirmed"}})
	h.start(h.cfg.StateDir)
	h.ticks(time.Minute)
	h.woken()
	h.status = sessionIdle
	h.ticks(time.Minute)
	h.woken([]string{"Before the restart", "closed: Last item — confirmed"})
	h.start(h.cfg.StateDir)
	if want := int64(100 + len(h.events)); h.news.Cursor != want {
		t.Fatalf("reloaded cursor = %d, want %d after both answers", h.news.Cursor, want)
	}
	h.ticks(5 * time.Minute)
	h.woken()

	h.events = append(h.events, domain.WaitInboxResult{Count: 1, Summary: []string{"closed: Next item — confirmed"}})
	h.ticks(time.Minute)
	h.woken([]string{"closed: Next item — confirmed"})
}

func TestOpenWordIsSaidOnceMore(t *testing.T) {
	for _, tc := range []struct {
		name  string
		after func(*newsHost)
		want  [][]string
	}{
		{"open", func(*newsHost) {}, [][]string{{"word say-1: Hold", "still open"}}},
		{"closed", func(h *newsHost) { h.open = nil }, nil},
		{"in the journal", func(h *newsHost) { h.journal = "Release: see say-1." }, nil},
		{"no journal yet", func(h *newsHost) {
			program := fakeTeuet(h.t, `echo "teuet: not found: no journal for alice (current version is 0)" >&2; exit 1`)
			h.hostL3Supervisor.journal = l3CLI{program: program, member: "alice"}.journal
		}, [][]string{{"word say-1: Hold", "still open"}}},
		{"another in the journal", func(h *newsHost) { h.journal = "see say-10" }, [][]string{{"say-1: Hold"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newNewsHost(t)
			h.say("say-1", "Hold")
			h.ticks(time.Minute)
			h.woken([]string{"Hold"})
			tc.after(h)
			h.ticks(9 * time.Minute)
			h.status = "busy" // a turn starts the ten minutes again
			h.ticks(time.Minute)
			h.status = sessionIdle
			h.ticks(9 * time.Minute)
			h.woken()
			h.ticks(2 * time.Minute)
			h.woken(tc.want...)
			h.ticks(time.Hour)
			h.woken()
		})
	}
}

func TestHostedBlockingQuestionsComeAgainWhenIdle(t *testing.T) {
	h := newNewsHost(t)
	question := func(item, ask domain.ID, text string) domain.StatusLine {
		at := h.clock.at
		a := &domain.Ask{ID: ask, Addressee: h.spec.Member, State: domain.AskOpen,
			DossierIDs: []domain.ID{item}, SupervisorSince: &at, Question: text}
		return domain.StatusLine{DossierID: item, Ref: ask, Title: string(item), Why: "ask", Next: "answer",
			Group: domain.StatusNeedsYou, Question: text, Ask: a, WaitingOn: domain.WaitHuman,
			Detail: &domain.WaitDetail{Ref: ask}}
	}
	add := func(lines ...domain.StatusLine) {
		h.events = append(h.events, domain.WaitInboxResult{Count: 1, Open: lines})
	}
	a := question("Import", "ask-import", "Retry the import?")
	b := question("Export", "ask-export", "Retry the export?")
	owner := question("Release", "ask-release", "Approve the release?")
	owner.Ask.SupervisorSince, owner.Ask.OwnerReason = nil, "Waiting for the owner."
	info := question("Report", "ask-report", "Check the report?")
	info.Detail = nil
	add(a, b, owner, info)
	h.events[0].Status = h.events[0].Open
	h.ticks(time.Minute)
	both := []string{"Import: ask Retry the import?", "Export: ask Retry the export?",
		"teuet ask answer --ask ask-import --option OPTION", "teuet ask answer --ask ask-export --option OPTION"}
	h.woken(append(slices.Clone(both), owner.Question, info.Question))
	h.news.Shown[a.Key()] = decisionText(a, h.clock.at) // remembered by a host from before reminders

	h.ticks(9*time.Minute + 30*time.Second)
	h.woken()
	h.say("say-1", "New information")
	h.events[len(h.events)-1].Open = []domain.StatusLine{a, b, owner, info}
	h.ticks(time.Minute)
	h.woken(append(slices.Clone(both), "New information"))

	h.journal = "Handled say-1."
	h.ticks(time.Hour)
	h.woken()
	h.ticks(30 * time.Second)
	h.woken(both)

	h.journal = "Waiting for the provider on ask-export."
	h.ticks(time.Hour + 30*time.Second)
	h.lacks(b.Question, owner.Question, info.Question)
	h.woken([]string{both[0], both[2]})
	h.journal = ""
	h.ticks(time.Hour + 30*time.Second)
	h.woken(both)

	h.status = "busy"
	h.ticks(2 * time.Hour)
	h.woken()
	b.Ask.SupervisorSince, b.Ask.OwnerReason = nil, "Waiting for the owner."
	add(b, owner, info) // one answered, the other passed to the owner while still open
	h.status = sessionIdle
	h.ticks(time.Hour + 30*time.Second)
	h.woken()
}

func TestNewsWithUnknownStatusWaitsButNeverIntoACompaction(t *testing.T) {
	h := newNewsHost(t)
	h.status = ""
	h.ticks(5 * time.Minute)
	h.say("say-1", "First")
	h.ticks(2 * time.Minute)
	h.woken()
	h.ticks(time.Minute)
	h.woken([]string{"First"})

	h.say("say-2", "Second")
	if err := h.sendWake(t.Context(), compactCommand); err != nil {
		t.Fatal(err)
	}
	h.wakes = nil
	h.ticks(3 * time.Minute)
	h.woken()
	h.ticks(90 * time.Second)
	h.woken([]string{"Second"})

	h.attentionProbe = func(context.Context) domain.L3AttentionKind { return domain.L3AttentionAwaitingApproval }
	h.say("say-3", "Third")
	h.ticks(time.Hour)
	h.woken() // the text would answer the prompt
}

func TestHostedNewsWaitsForVendorInput(t *testing.T) {
	h := newNewsHost(t)
	h.attentionProbe = func(context.Context) domain.L3AttentionKind { return domain.L3AttentionAwaitingInput }
	h.say("say-1", "My goal")
	h.ticks(5 * time.Minute)
	h.woken()

	h.attentionProbe = func(context.Context) domain.L3AttentionKind { return "" }
	h.ticks(2 * time.Minute)
	h.woken([]string{"My goal"})
}

func TestNewsMessageLimits(t *testing.T) {
	var lines []string
	for i := range 100 {
		lines = append(lines, fmt.Sprintf("  line %d.", i))
	}
	text, kept := newsMessage(l3NewsHeader, lines, "")
	got := strings.Split(text, "\n")
	if len(got) != l3NewsMaxLines || kept != 58 || !strings.Contains(got[59], "42 more lines") || got[58] != "  line 57." {
		t.Fatalf("%d lines, end %q", len(got), got[len(got)-2:])
	}
	text, kept = newsMessage(l3NewsHeader, lines[:59], "")
	if got := strings.Split(text, "\n"); len(got) != 60 || kept != 59 || got[59] != "  line 58." {
		t.Fatalf("59 lines are cut: %q", got[len(got)-1])
	}
	long, _ := newsMessage(l3NewsHeader, []string{strings.Repeat("ü", 20_000), "next"}, "")
	if len(long) > l3NewsMaxBytes+100 || !strings.Contains(long, "…") {
		t.Fatalf("long line gives %d bytes", len(long))
	}
	text, kept = newsMessage(l3NewsHeader, lines, "\n"+contextPayHintMessage)
	if strings.Count(text, "\n") != l3NewsMaxLines-1 || kept != 57 || !strings.HasSuffix(text, contextPayHintMessage) {
		t.Fatal("the wake did not leave a line for the context hint")
	}
}

// fakeTeuet returns the path of a shell script that stands in for the program of the host.
func fakeTeuet(t *testing.T, script string) string {
	t.Helper()
	skipOnWindows(t, "the hosted supervisor fixture uses a Unix shell")
	path := filepath.Join(t.TempDir(), "teuet")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestHostRunsTheWaitOfTheLedger covers the command line and both ways the wait ends.
func TestHostRunsTheWaitOfTheLedger(t *testing.T) {
	program := fakeTeuet(t, `
[ "$*" = "--home /host l3 wait --after 7 --json --owner alice" ] && echo '{"cursor":8,"count":1}' && exit 0
[ "$*" = "--home /host l3 wait --after 8 --json --owner alice" ] && echo '{"cursor":9,"timed_out":true}' && exit 3
echo refused >&2; exit 1`)
	l3 := l3CLI{program: program, target: []string{"--home", "/host"}, member: "alice"}
	var cursors []int64
	for cursor := int64(7); cursor < 9; {
		res, err := l3.wait(t.Context(), cursor)
		if err != nil {
			t.Fatal(err)
		}
		cursor = res.Cursor
		cursors = append(cursors, cursor)
	}
	if !slices.Equal(cursors, []int64{8, 9}) {
		t.Fatalf("cursors = %v", cursors)
	}
	if _, err := l3.wait(t.Context(), 9); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("failed wait: %v", err)
	}
}

func TestHostReadsTheStatusOfTheLedger(t *testing.T) {
	program := fakeTeuet(t, `[ "$*" = "--home /host status --json" ] && echo '{
  "status":[{"group":"needs_you","dossier_id":"a","ref":"owner-ask","detail":{"ref":"blocking-ask"}}],
  "inbox":{"value":[{"asks":[
    {"id":"blocking-ask","addressee":"alice","state":"open","dossier_ids":["a"],"supervisor_since":"2026-01-01T00:00:00Z"},
    {"id":"other-ask","addressee":"alice","state":"open","dossier_ids":["a"],"supervisor_since":"2026-01-01T00:00:00Z"}
  ]}]}
}' && exit 0
echo refused >&2; exit 1`)
	l3 := l3CLI{program: program, target: []string{"--home", "/host"}, member: "alice"}
	lines, err := l3.statusLines(t.Context())
	if err != nil || len(lines) != 2 || lines[0].Key() != "a" || lines[0].Ref != "owner-ask" ||
		lines[1].Ref != "blocking-ask" || blockingItem(lines[1].Ask, lines, l3.member, baseTime) != &lines[0] {
		t.Fatalf("status = %+v, %v", lines, err)
	}
	l3.target = nil
	if _, err := l3.statusLines(t.Context()); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("failed status: %v", err)
	}
}

func TestHostReportsAnUnreadableJournal(t *testing.T) {
	program := fakeTeuet(t, "echo refused >&2; exit 1")
	if _, err := (l3CLI{program: program, member: "alice"}).journal(t.Context()); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("journal: %v", err)
	}
}
