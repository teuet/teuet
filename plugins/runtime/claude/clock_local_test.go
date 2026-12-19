package main

import (
	"testing"
	"time"
)

// A vendor's bare "try again at 7:14 PM" is the node's wall clock, so the production clock must
// be node-local; a UTC default parks a pool for the node's UTC offset after the window resets.
func TestDefaultClockIsNodeLocal(t *testing.T) {
	a, ok := newAdapter().(*claudeAdapter)
	if !ok {
		t.Fatalf("newAdapter() = %T", newAdapter())
	}
	if got := a.currentTime().Location(); got != time.Local {
		t.Fatalf("currentTime location = %v, want time.Local", got)
	}
}
