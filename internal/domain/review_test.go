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
