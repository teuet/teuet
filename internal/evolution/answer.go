package evolution

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
)

var (
	// ErrRuleAnswer refuses a proposal for a repeated rule that leaves out a rung without a reason or says nothing new.
	ErrRuleAnswer = errors.New("proposal does not answer the repeated rule")
	// ErrNotApprover means that somebody else puts this proposal into effect.
	ErrNotApprover = errors.New("proposal waits for somebody else")
)

var rungNames = map[domain.LadderRung]string{
	domain.LadderProbe: "a script or check", domain.LadderRouting: "routing", domain.LadderAntiPattern: "a hint for matching items",
}

// prepareAnswer checks the proposal for a repeated rule against the ladder (SPEC §6.9) and fills in
// what L0 knows. Other words always replace the rule for the same readers.
func prepareAnswer(draft *ProposalDraft, pack domain.PolicyPackPayload) error {
	if draft.ReplaceRuleID == nil && draft.DeletesRuleID == nil && genome.OnlyStricter(pack, draft.Diff) {
		return nil
	}
	rungs := genome.Rungs(draft.Diff)
	draft.LadderRung = rungs[len(rungs)-1]
	var reasons []string
	for rung := domain.LadderProbe; rung < draft.LadderRung; rung++ {
		reason := strings.TrimSpace(draft.SkipReasons[rung])
		if slices.Contains(rungs, rung) {
			continue
		}
		if reason == "" {
			return fmt.Errorf("%w: skip_reasons lacks why rung %d (%s) cannot help", ErrRuleAnswer, rung, rungNames[rung])
		}
		reasons = append(reasons, fmt.Sprintf("%d: %s", rung, reason))
	}
	draft.SkipJustification = cmp.Or(strings.Join(reasons, "; "), draft.Title)

	old := ruleText(pack, *draft.Diff.RuleID)
	var texts []string
	for _, r := range draft.Diff.AddGlobalRules {
		texts = append(texts, r.Text)
	}
	for _, ap := range draft.Diff.AddAntiPatterns {
		texts = append(texts, ap.Text)
	}
	for _, l := range draft.Diff.UpsertLenses {
		texts = append(texts, l.Prompt)
	}
	if slices.ContainsFunc(texts, func(text string) bool { return saysNothingNew(old, text) }) {
		return fmt.Errorf("%w: it only repeats or stresses the words that were not followed", ErrRuleAnswer)
	}
	for _, r := range pack.GlobalRules {
		if r.ID == *draft.Diff.RuleID && len(draft.Diff.AddGlobalRules) > 0 {
			if len(draft.Diff.AddGlobalRules) > 1 {
				return fmt.Errorf("%w: give one new wording", ErrRuleAnswer)
			}
			draft.Diff.AddGlobalRules = []domain.GlobalRule{{Text: draft.Diff.AddGlobalRules[0].Text, Role: r.Role}}
			draft.ReplaceRuleID = &r.ID
		}
	}
	return nil
}

func ruleText(pack domain.PolicyPackPayload, id domain.ID) string {
	for _, r := range pack.GlobalRules {
		if r.ID == id {
			return r.Text
		}
	}
	for _, ap := range pack.AntiPatterns {
		if ap.ID == id {
			return ap.Text
		}
	}
	for _, l := range slices.Concat(pack.ReviewLenses, pack.AuditLenses) {
		if l.ID == id {
			return l.Prompt
		}
	}
	return ""
}

// emphasis are words that stress an instruction without adding to it.
var emphasis = strings.Fields(`a absolutely again all always an and any are attention be careful carefully critical critically
	do don ensure essential ever every exception exceptions explicitly forget important is it mandatory make must need needs never
	no not note of only please really remember require required should strictly sure t the this to under very warning will without you`)

// saysNothingNew reports whether text has no word beyond those of old and words of emphasis.
func saysNothingNew(old, text string) bool {
	known := append(ruleWords(old), emphasis...)
	return !slices.ContainsFunc(ruleWords(text), func(w string) bool { return !slices.Contains(known, w) })
}

func ruleWords(text string) []string {
	var spaced strings.Builder
	for _, r := range strings.ToLower(text) {
		if unicode.Is(unicode.Han, r) { // written without spaces
			spaced.WriteString(" " + string(r) + " ")
		} else {
			spaced.WriteRune(r)
		}
	}
	return strings.FieldsFunc(spaced.String(), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

// Approver says who puts a proposal into effect: the supervisor when it only makes work stricter,
// the person whose rule it concerns, or any person.
func Approver(pack domain.PolicyPackPayload, p domain.Proposal) (person domain.ID, supervisor bool) {
	if p.Diff.RuleID != nil && p.ReplaceRuleID == nil && p.DeletesRuleID == nil && genome.OnlyStricter(pack, p.Diff) {
		return "", true
	}
	for _, r := range pack.GlobalRules {
		for _, id := range []*domain.ID{p.Diff.RuleID, p.ReplaceRuleID, p.DeletesRuleID} {
			if id != nil && *id == r.ID && r.Person() != "" {
				return r.Person(), false
			}
		}
	}
	return "", false
}

// waitsForApproval reports a proposal that no comparison starts by itself: one for the supervisor,
// or one about a rule of a person that is more than a hint of the system beside it.
func waitsForApproval(pack domain.PolicyPackPayload, p domain.Proposal) bool {
	person, supervisor := Approver(pack, p)
	return supervisor || person != "" && !slices.Equal(genome.Rungs(p.Diff), []domain.LadderRung{domain.LadderAntiPattern})
}

// secondWording turns the approved new words for a person's rule into a comparison of both
// wordings, and reports whether it did. Items get one of the two and supervisors keep the older. A
// rule for supervisors only has no halves, so its words change at once.
func (e *engine) secondWording(pack domain.PolicyPackPayload, req *genome.PromotePolicyRequest) bool {
	if req.ReplaceRuleID == nil || len(req.Diff.AddGlobalRules) != 1 {
		return false
	}
	for _, old := range pack.GlobalRules {
		if old.ID != *req.ReplaceRuleID || old.Person() == "" {
			continue
		}
		next := domain.GlobalRule{ID: old.ID, Text: req.Diff.AddGlobalRules[0].Text, Role: old.Role, State: domain.RuleActive, Reason: req.Diff.Reason}
		compared := old.Role != domain.ReaderSupervisor
		if compared {
			next.ID, next.State, next.ReplacesRuleID = e.ids.NewID(), domain.RuleComparing, &old.ID
			req.ReplaceRuleID = nil
		}
		req.Diff.AddGlobalRules = []domain.GlobalRule{next}
		return compared
	}
	return false
}
