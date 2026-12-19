package domain

import "testing"

func TestFailureClassTaxonomy(t *testing.T) {
	budgetConsuming := []FailureClass{
		FailureIntentUnclear,
		FailureWrongApproach,
		FailureCapability,
		FailureVerificationDefect,
		FailureDependency,
		FailureOther,
	}
	nonConsuming := []FailureClass{
		FailureEnvironment,
		FailureQuota,
	}
	for _, c := range budgetConsuming {
		if !c.Valid() || !c.ConsumesBudget() {
			t.Fatalf("class %q: valid=%v consumes=%v, want true/true", c, c.Valid(), c.ConsumesBudget())
		}
	}
	for _, c := range nonConsuming {
		if !c.Valid() || c.ConsumesBudget() {
			t.Fatalf("class %q: valid=%v consumes=%v, want true/false", c, c.Valid(), c.ConsumesBudget())
		}
	}
	if FailureClass("custom").Valid() || FailureClass("custom").ConsumesBudget() {
		t.Fatal("unknown failure class accepted")
	}
}

func TestSideEffectOpIDCanonicalAndDistinct(t *testing.T) {
	id1 := SideEffectOpID("d-1", 1, ActionMerge, "refs/heads/main")
	id2 := SideEffectOpID("d-1", 1, ActionMerge, "refs/heads/main")
	if id1 != id2 || len(id1) != 64 {
		t.Fatalf("op_id = %q vs %q (len %d)", id1, id2, len(id1))
	}
	// Length-prefixing prevents boundary-shift collisions.
	a := SideEffectOpID("ab", 1, ActionPush, "cd")
	b := SideEffectOpID("a", 1, ActionPush, "bcd")
	if a == b {
		t.Fatalf("distinct tuples collided on op_id %q", a)
	}
	rev2 := SideEffectOpID("d-1", 2, ActionMerge, "refs/heads/main")
	if rev2 == id1 {
		t.Fatalf("different intent_rev collided on op_id %q", id1)
	}
}
