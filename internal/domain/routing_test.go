package domain

import (
	"reflect"
	"testing"
)

func TestRoutingEntries(t *testing.T) {
	got, err := RoutingEntries([]string{"gpu", "codex", "agy/m1", "not:claude", "not:codex-x/m2", " not: opus "})
	if err != nil {
		t.Fatal(err)
	}
	want := []RoutingEntry{
		{Runtime: "gpu"}, {Runtime: "codex"}, {Runtime: "agy", Model: "m1"},
		{Not: true, Runtime: "claude"}, {Not: true, Runtime: "codex-x", Model: "m2"}, {Not: true, Runtime: "opus"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("entries = %+v, want %+v", got, want)
	}
	if got[0].Plain() != true || got[2].Plain() || got[3].Plain() {
		t.Fatal("Plain must hold only for bare names")
	}
	if !got[3].Covers("claude", "any") || got[4].Covers("codex-x", "other") || !got[4].Covers("codex-x", "m2") {
		t.Fatal("Covers mismatch")
	}
	if _, err := RoutingEntries([]string{"codex/m", "not:codex/other", "not:agy"}); err != nil {
		t.Fatalf("a model exclusion beside another model is consistent: %v", err)
	}
	for _, bad := range [][]string{
		{""}, {"not:"}, {"codex/"}, {"/m"}, {"not:/m"}, {"gpu", " "},
		{"codex", "not:codex"}, {"codex/m", "not:codex"}, {"codex/m", "not:codex/m"},
	} {
		if _, err := RoutingEntries(bad); err == nil {
			t.Errorf("RoutingEntries(%q) accepted", bad)
		}
	}
	if words := RoutingWords([]string{"not:agy", "codex/gpt-6.2-sol", "gpu"}); words != "never: agy, worker: codex/gpt-6.2-sol, needs: gpu" {
		t.Fatalf("words = %q", words)
	}
}
