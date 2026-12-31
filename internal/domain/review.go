package domain

import (
	"fmt"
	"slices"
	"strings"
)

// FindingReach says who meets the problem of a review finding (SPEC §4.4).
type FindingReach string

const (
	ReachOrdinary FindingReach = "ordinary"
	ReachUnusual  FindingReach = "unusual"
)

// FindingEffect says what the problem of a review finding does (SPEC §4.4).
type FindingEffect string

const (
	EffectGoalUnmet      FindingEffect = "goal_unmet"
	EffectFails          FindingEffect = "fails"
	EffectDataOrSecurity FindingEffect = "data_or_security"
	EffectOther          FindingEffect = "other"
)

// ReviewFinding holds the facts a reviewer states about one problem. Blocks is what L0 derived
// from them; a reviewer never sets it.
type ReviewFinding struct {
	Location string        `json:"location"`
	Reach    FindingReach  `json:"reach"`
	Effect   FindingEffect `json:"effect"`
	FixLines *int          `json:"fix_lines"`
	Scenario string        `json:"scenario"`
	Blocks   bool          `json:"blocks,omitempty"`
}

func (f ReviewFinding) stated() bool {
	return slices.Contains([]FindingReach{ReachOrdinary, ReachUnusual}, f.Reach) &&
		slices.Contains([]FindingEffect{EffectGoalUnmet, EffectFails, EffectDataOrSecurity, EffectOther}, f.Effect) &&
		f.FixLines != nil && *f.FixLines >= 0 &&
		strings.TrimSpace(f.Location) != "" && strings.TrimSpace(f.Scenario) != ""
}

// Text is the finding in one line.
func (f ReviewFinding) Text() string {
	lines := "unknown"
	if f.FixLines != nil {
		lines = fmt.Sprint(*f.FixLines)
	}
	return fmt.Sprintf("%s (%s; %s, %s, fix_lines %s)", strings.Join(strings.Fields(f.Scenario), " "), f.Location, f.Reach, f.Effect, lines)
}

// ReviewFactsMissing is why a review without the facts of its findings has no conclusion.
const ReviewFactsMissing = "the review does not state reach, effect, fix_lines, location and scenario of what it found"

// JudgeReview derives the decision about a delivery from the facts of the findings: one that is
// ordinary and whose effect is not other blocks, and any that blocks rejects, whatever decision the
// reviewer stated. It reports false while facts are missing, also when changes are requested
// without a finding (SPEC §4.4).
func JudgeReview(stated Decision, findings []ReviewFinding) (Decision, []ReviewFinding, bool) {
	if stated != DecisionApprove && (stated != DecisionReject || len(findings) == 0) {
		return "", nil, false
	}
	decision, judged := DecisionApprove, slices.Clone(findings)
	for i, f := range judged {
		if !f.stated() {
			return "", nil, false
		}
		judged[i].Blocks = f.Reach == ReachOrdinary && f.Effect != EffectOther
		if judged[i].Blocks {
			decision = DecisionReject
		}
	}
	return decision, judged, true
}

// BlockingText lists the findings that block, one in a line.
func BlockingText(findings []ReviewFinding) string {
	var lines []string
	for _, f := range findings {
		if f.Blocks {
			lines = append(lines, f.Text())
		}
	}
	return strings.Join(lines, "\n")
}

// RepairMaxLines bounds what a reviewer repairs itself, in changed lines outside tests (SPEC §4.4).
const RepairMaxLines = 50

// ReviewerRepair is the delivery a reviewer made of the one it judged, with what it changed.
type ReviewerRepair struct {
	DeliverySHA256 Hash       `json:"delivery_sha256"`
	Model          string     `json:"model"`
	Files          []FileStat `json:"files"`
	// Unseen is derived for views and never stored: no other review has approved the item since.
	Unseen bool `json:"unseen,omitempty"`
}

// Repairs reports whether this verdict delivered the given repair.
func (v Verdict) Repairs(delivery Hash) bool {
	return delivery != "" && v.DeniedAt == nil && v.Repair != nil && v.Repair.DeliverySHA256 == delivery
}

// Text names the lines the reviewer wrote.
func (r ReviewerRepair) Text() string {
	var files []string
	for _, f := range r.Files {
		files = append(files, fmt.Sprintf("%s +%d -%d", f.Path, f.Added, f.Deleted))
	}
	text := r.Model + " wrote " + strings.Join(files, ", ")
	if r.Unseen {
		text += "; no second vendor has seen these lines"
	}
	return text
}

// SmallEnoughToRepair reports whether the findings that block need few enough lines together, by
// the reviewer's own estimate.
func SmallEnoughToRepair(findings []ReviewFinding) bool {
	lines := 0
	for _, f := range findings {
		if f.Blocks {
			if *f.FixLines > RepairMaxLines { // also keeps the sum from overflowing
				return false
			}
			lines += *f.FixLines
		}
	}
	return BlockingText(findings) != "" && lines <= RepairMaxLines
}

// RepairRefusal names the rule by which a commit with these changes may not repair the findings, or
// nothing when it may: it stays within the limit, and it holds a test when a finding that blocks is
// a wrong behaviour.
func RepairRefusal(findings []ReviewFinding, files []FileStat) string {
	lines, tested := 0, false
	for _, f := range files {
		switch {
		case IsTestFile(f.Path):
			tested = tested || f.Added > 0
		case f.Binary:
			return "the repair changes a binary file"
		default:
			lines += min(f.Added, RepairMaxLines+1) + min(f.Deleted, RepairMaxLines+1) // keeps the sum from overflowing
		}
	}
	switch {
	case len(files) == 0:
		return "the repair changes nothing"
	case lines > RepairMaxLines:
		return fmt.Sprintf("the repair changes more than %d lines outside tests", RepairMaxLines)
	case !tested && slices.ContainsFunc(findings, func(f ReviewFinding) bool {
		return f.Blocks && (f.Effect == EffectFails || f.Effect == EffectDataOrSecurity)
	}):
		return "the repair adds no test for a wrong behaviour"
	}
	return ""
}
