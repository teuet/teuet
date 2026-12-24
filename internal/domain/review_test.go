package domain

import "testing"

func TestJudgeReview(t *testing.T) {
	finding := func(reach FindingReach, effect FindingEffect) ReviewFinding {
		return ReviewFinding{Location: "note.go:3", Reach: reach, Effect: effect, FixLines: new(2), Scenario: "alice saves a note"}
	}
	for _, effect := range []FindingEffect{EffectGoalUnmet, EffectFails, EffectDataOrSecurity, EffectOther} {
		for _, reach := range []FindingReach{ReachOrdinary, ReachUnusual} {
			blocks := reach == ReachOrdinary && effect != EffectOther
			want := DecisionApprove
			if blocks {
				want = DecisionReject
			}
			for _, stated := range []Decision{DecisionApprove, DecisionReject} {
				got, judged, ok := JudgeReview(stated, []ReviewFinding{finding(ReachUnusual, EffectOther), finding(reach, effect)})
				if !ok || got != want || judged[0].Blocks || judged[1].Blocks != blocks {
					t.Errorf("%s with %s %s = (%s, %+v, %t), want %s", stated, reach, effect, got, judged, ok, want)
				}
			}
		}
	}
	if got, _, ok := JudgeReview(DecisionApprove, nil); !ok || got != DecisionApprove {
		t.Errorf("approval without findings = (%s, %t)", got, ok)
	}
	if _, _, ok := JudgeReview(DecisionReject, nil); ok {
		t.Error("changes requested without a finding have a conclusion")
	}
	for name, change := range map[string]func(*ReviewFinding){
		"reach": func(f *ReviewFinding) { f.Reach = "often" }, "effect": func(f *ReviewFinding) { f.Effect = "P1" },
		"no fix_lines": func(f *ReviewFinding) { f.FixLines = nil }, "negative fix_lines": func(f *ReviewFinding) { f.FixLines = new(-1) },
		"location": func(f *ReviewFinding) { f.Location = " " }, "scenario": func(f *ReviewFinding) { f.Scenario = "" },
	} {
		f := finding(ReachOrdinary, EffectFails)
		change(&f)
		if _, _, ok := JudgeReview(DecisionReject, []ReviewFinding{finding(ReachOrdinary, EffectFails), f}); ok {
			t.Errorf("a review with a bad %s has a conclusion", name)
		}
	}
}

func TestRepairLimits(t *testing.T) {
	finding := func(effect FindingEffect, lines int, blocks bool) ReviewFinding {
		return ReviewFinding{Location: "note.go:3", Reach: ReachOrdinary, Effect: effect, FixLines: new(lines), Scenario: "alice saves a note", Blocks: blocks}
	}
	fails, goal := finding(EffectFails, 25, true), finding(EffectGoalUnmet, 25, true)
	for _, tc := range []struct {
		name  string
		found []ReviewFinding
		want  bool
	}{
		{"nothing blocks", []ReviewFinding{finding(EffectOther, 1, false)}, false},
		{"50 lines together, a note does not count", []ReviewFinding{fails, goal, finding(EffectOther, 90, false)}, true},
		{"51 lines together", []ReviewFinding{fails, finding(EffectFails, 26, true)}, false},
	} {
		if got := SmallEnoughToRepair(tc.found); got != tc.want {
			t.Errorf("%s: small enough = %t", tc.name, got)
		}
	}
	test := FileStat{Path: "note_test.go", Added: 200}
	for _, tc := range []struct {
		name  string
		found ReviewFinding
		files []FileStat
		want  string
	}{
		{"50 lines and a test", fails, []FileStat{{Path: "note.go", Added: 30, Deleted: 20}, test}, ""},
		{"51 lines", fails, []FileStat{{Path: "note.go", Added: 30, Deleted: 21}, test}, "the repair changes more than 50 lines outside tests"},
		{"a behaviour without a test", fails, []FileStat{{Path: "note.go", Added: 1}}, "the repair adds no test for a wrong behaviour"},
		{"a deleted test proves nothing", fails, []FileStat{{Path: "note.go", Added: 1}, {Path: "note_test.go", Deleted: 3}}, "the repair adds no test for a wrong behaviour"},
		{"a part of the goal without a test", goal, []FileStat{{Path: "docs/note.md", Added: 1}}, ""},
		{"a binary file", goal, []FileStat{{Path: "note.png", Binary: true}}, "the repair changes a binary file"},
		{"nothing changed", goal, nil, "the repair changes nothing"},
	} {
		if got := RepairRefusal([]ReviewFinding{tc.found}, tc.files); got != tc.want {
			t.Errorf("%s: refusal = %q", tc.name, got)
		}
	}
}
