package domain

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// KnownMemberID is the reserved l3_journals member_id holding the space's shared
// "what holds now" page. memberID rejects it so no human or supervisor can collide with it.
const KnownMemberID ID = "space:known"

// KnownMaxBytes is the maximum rendered size of the space context page as an agent sees it.
const KnownMaxBytes = 3 * 1024

// KnownSource distinguishes a person's stated decision/limit from a supervisor's conclusion.
type KnownSource string

const (
	KnownSourcePerson     KnownSource = "person"
	KnownSourceSupervisor KnownSource = "supervisor"
)

// KnownEntry is one entry on the space's "what holds now" page.
type KnownEntry struct {
	ID          string      `json:"id"`
	Text        string      `json:"text"`
	Source      KnownSource `json:"source"`
	Whose       ID          `json:"whose"`
	Date        string      `json:"date"`
	DossierID   *ID         `json:"dossier_id,omitempty"`
	SourceMsgID string      `json:"source_msg_id,omitempty"`
	Quote       string      `json:"quote,omitempty"`
}

// KnownSnapshot is the JSON payload stored in l3_journals.content under KnownMemberID.
type KnownSnapshot struct {
	NextID  int          `json:"next_id"`
	Entries []KnownEntry `json:"entries"`
	Action  string       `json:"action"`
	EntryID string       `json:"entry_id,omitempty"`
	Reason  string       `json:"reason,omitempty"`
	Summary string       `json:"summary,omitempty"`
}

// KnownPage is the current space context page returned to callers and folded into views/briefs.
type KnownPage struct {
	Version   int          `json:"version"`
	UpdatedAt *time.Time   `json:"updated_at,omitempty"`
	UpdatedBy *Principal   `json:"updated_by,omitempty"`
	Entries   []KnownEntry `json:"entries"`
	Bytes     int          `json:"bytes"`
	MaxBytes  int          `json:"max_bytes"`
}

// KnownVersion is one historical version returned by `teuet known history`.
type KnownVersion struct {
	Version int       `json:"version"`
	At      time.Time `json:"at"`
	Author  Principal `json:"author"`
	Action  string    `json:"action"`
	EntryID string    `json:"entry_id,omitempty"`
	Reason  string    `json:"reason,omitempty"`
	Diff    string    `json:"diff"`
}

// KnownChange summarizes one space-context change for other supervisors' briefs.
type KnownChange struct {
	Version int       `json:"version"`
	At      time.Time `json:"at"`
	Author  Principal `json:"author"`
	What    string    `json:"what"`
	Reason  string    `json:"reason,omitempty"`
}

// DecodeKnownSnapshot parses the JSON content stored in an l3_journals row for KnownMemberID.
func DecodeKnownSnapshot(content string) (KnownSnapshot, error) {
	var snap KnownSnapshot
	if strings.TrimSpace(content) == "" {
		return snap, nil
	}
	err := json.Unmarshal([]byte(content), &snap)
	return snap, err
}

// KnownPageFromJournal builds a KnownPage from the latest KnownMemberID journal row.
func KnownPageFromJournal(j L3Journal) (KnownPage, error) {
	snap, err := DecodeKnownSnapshot(j.Content)
	if err != nil {
		return KnownPage{}, err
	}
	entries := snap.Entries
	if entries == nil {
		entries = []KnownEntry{}
	}
	at := j.CreatedAt
	by := j.CreatedBy
	page := KnownPage{
		Version:   j.Version,
		UpdatedAt: &at,
		UpdatedBy: &by,
		Entries:   entries,
		MaxBytes:  KnownMaxBytes,
	}
	page.Bytes = len(RenderKnown(page))
	return page, nil
}

// RenderKnownEntry formats one entry as "[id] text (meta)", including any relayed quote and message ID.
func RenderKnownEntry(e KnownEntry) string {
	verb := "concluded by"
	if e.Source == KnownSourcePerson {
		verb = "said by"
	}
	meta := fmt.Sprintf("%s %s, %s", verb, e.Whose, e.Date)
	if e.DossierID != nil && *e.DossierID != "" {
		meta += fmt.Sprintf(", item %s", *e.DossierID)
	}
	if e.SourceMsgID != "" {
		if e.Quote != "" {
			meta += fmt.Sprintf(", msg %s: %q", e.SourceMsgID, e.Quote)
		} else {
			meta += fmt.Sprintf(", msg %s", e.SourceMsgID)
		}
	}
	return fmt.Sprintf("[%s] %s (%s)", e.ID, e.Text, meta)
}

// RenderKnown renders the space context page exactly as agents see it.
// An empty page returns "" so it adds nothing to any brief.
func RenderKnown(page KnownPage) string {
	if len(page.Entries) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Space context (what holds now, v%d):\n", page.Version)
	for _, e := range page.Entries {
		fmt.Fprintf(&b, "- %s\n", RenderKnownEntry(e))
	}
	return b.String()
}
