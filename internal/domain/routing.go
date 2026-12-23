package domain

import (
	"fmt"
	"slices"
	"strings"
)

const routingNot = "not:"

// RoutingEntry is one parsed entry of required_capabilities (SPEC §2.1). A plain name
// (Runtime only, Not unset) is a runtime name or a node capability; the caller knows
// which, because only the fleet does.
type RoutingEntry struct {
	Not     bool
	Prefer  bool
	Machine ID
	Runtime string
	Model   string
}

// Plain reports a bare name: a runtime name or a node capability.
func (e RoutingEntry) Plain() bool { return !e.Not && !e.Prefer && e.Machine == "" && e.Model == "" }

// Covers reports whether the entry's runtime, and model when it names one, match.
func (e RoutingEntry) Covers(runtime, model string) bool {
	return e.Runtime == runtime && (e.Model == "" || e.Model == model)
}

func (e RoutingEntry) String() string {
	if e.Machine != "" {
		return "machine:" + string(e.Machine)
	}
	s := e.Runtime
	if e.Model != "" {
		s += "/" + e.Model
	}
	if e.Not {
		s = routingNot + s
	} else if e.Prefer {
		s = "prefer:" + s
	}
	return s
}

// RoutingEntries parses required_capabilities. It refuses an empty part and a list that
// contradicts itself, such as codex together with not:codex.
func RoutingEntries(list []string) ([]RoutingEntry, error) {
	entries := make([]RoutingEntry, 0, len(list))
	for _, raw := range list {
		s := strings.TrimSpace(raw)
		e := RoutingEntry{}
		if machine, ok := strings.CutPrefix(s, "machine:"); ok && machine != "" {
			entries = append(entries, RoutingEntry{Machine: ID(machine)})
			continue
		}
		if rest, ok := strings.CutPrefix(s, "prefer:"); ok {
			e.Prefer, s = true, rest
		}
		if rest, ok := strings.CutPrefix(s, routingNot); ok {
			e.Not, s = true, strings.TrimSpace(rest)
		}
		runtime, model, hasModel := strings.Cut(s, "/")
		e.Runtime, e.Model = strings.TrimSpace(runtime), strings.TrimSpace(model)
		if e.Runtime == "" || (hasModel && e.Model == "") {
			return nil, fmt.Errorf("required capability %q has an empty part", raw)
		}
		entries = append(entries, e)
	}
	for _, no := range entries {
		for _, yes := range entries {
			if no.Not && !yes.Not && !yes.Prefer && no.Covers(yes.Runtime, yes.Model) {
				return nil, fmt.Errorf("required capabilities contradict themselves: %s and %s", yes, no)
			}
		}
	}
	return entries, nil
}

// RoutingWords states the entries in words, for example "worker: codex/gpt-6.2-sol, never: agy".
func RoutingWords(list []string) string {
	entries, err := RoutingEntries(list)
	if err != nil {
		return strings.Join(list, ", ")
	}
	parts := make([]string, 0, len(entries))
	for _, e := range entries {
		label := "needs"
		switch {
		case e.Machine != "":
			parts = append(parts, "on "+string(e.Machine))
			continue
		case e.Prefer:
			label, e.Prefer = "prefers", false
		case e.Not:
			label, e.Not = "never", false
		case e.Model != "":
			label = "worker"
		}
		parts = append(parts, label+": "+e.String())
	}
	return strings.Join(parts, ", ")
}

// ExcludesRuntime reports whether the list has a not: entry, which keeps model runs off a
// runtime or model.
func ExcludesRuntime(list []string) bool {
	entries, _ := RoutingEntries(list)
	return slices.ContainsFunc(entries, func(e RoutingEntry) bool { return e.Not })
}
