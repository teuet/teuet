package kernel

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

// TestL3BriefWithin10KBWithJournal covers SPEC §7.8's requirement 2: `l3 brief` folds in the
// owner's latest journal and stays within its 10 KB rendered cap even when the underlying
// lists and the journal's own content are both large enough to blow past it unbounded.
func TestL3BriefWithin10KBWithJournal(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	for i := 0; i < briefLimit+10; i++ { // the fixture already holds one objective
		unwrap(f.svc.CreateObjective(ctx, owner, "Extra objective with a longer title to pad the brief", 1))(t)
	}
	longContent := strings.Repeat("status line, todo item, decision, and a lesson learned. ", 400) // well over l3BriefJournalContentCap
	journal := unwrap(f.svc.L3JournalSet(ctx, owner, L3JournalRequest{Owner: owner.ID, ExpectedVersion: ptr(0), Content: longContent, Ready: true}))(t)

	brief := unwrap(f.svc.L3Brief(ctx, owner, owner.ID))(t)
	if brief.Journal == nil {
		t.Fatal("brief.Journal = nil, want the latest journal folded in")
	}
	equal(t, "brief journal version", brief.Journal.Version, journal.Version)
	equal(t, "brief journal ready", brief.Journal.Ready, true)

	data, err := json.Marshal(brief)
	if err != nil {
		t.Fatalf("marshal brief: %v", err)
	}
	if len(data) > l3BriefRenderedCap {
		t.Fatalf("rendered brief = %d bytes, want at most %d", len(data), l3BriefRenderedCap)
	}
	equal(t, "objectives still capped at the brief's own top limit", len(brief.Objectives), l3BriefTopLimit)
}

// TestL3BriefJournalShowsStaleness covers SPEC §7.8's requirement 3: a brief built after a
// hard rotation (an unready or long-stale journal) still carries the journal, with its Ready
// flag and age available for a reader or a freshly rotated session to see the staleness.
func TestL3BriefJournalShowsStaleness(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	unwrap(f.svc.L3JournalSet(ctx, owner, L3JournalRequest{Owner: owner.ID, ExpectedVersion: ptr(0), Content: "half-finished notes", Ready: false}))(t)

	brief := unwrap(f.svc.L3Brief(ctx, owner, owner.ID))(t)
	if brief.Journal == nil {
		t.Fatal("brief.Journal = nil, want the unready journal folded in anyway")
	}
	equal(t, "stale journal reported as not ready", brief.Journal.Ready, false)
	if brief.Journal.At.After(brief.AsOf) {
		t.Fatalf("journal At %v is after the brief's own AsOf %v", brief.Journal.At, brief.AsOf)
	}
}

func TestL3BriefSaysWhereTheFullJournalIsWhenCut(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	notice := "Full text: `teuet l3 journal show --owner " + string(owner.ID) + "`]"
	for i, tc := range []struct {
		content string
		cut     bool
	}{
		{strings.Repeat("j", l3BriefJournalBodyCap), false},
		{strings.Repeat("日", l3BriefJournalBodyCap/3+1), true},
	} {
		unwrap(f.svc.L3JournalSet(ctx, owner, L3JournalRequest{Owner: owner.ID, ExpectedVersion: ptr(i), Content: tc.content}))(t)
		journal := unwrap(f.svc.L3Brief(ctx, owner, owner.ID))(t).Journal
		equal(t, "journal cut", journal.Truncated, tc.cut)
		equal(t, "cut notice with the command", strings.HasSuffix(journal.Body, notice), tc.cut)
		if len(journal.Body) > l3BriefJournalBodyCap || !utf8.ValidString(journal.Body) {
			t.Fatalf("journal body = %d bytes, valid UTF-8 %t", len(journal.Body), utf8.ValidString(journal.Body))
		}
		if !tc.cut {
			equal(t, "uncut journal", journal.Body, tc.content)
		}
	}
}
