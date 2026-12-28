package plugin

import (
	"bytes"
	"strings"
)

const (
	outputCut         = "\n[output cut]\n"
	goFailuresOmitted = "[some Go test failures or package results were omitted]"
)

// goOutput retains diagnostics from the bytes displaced by the head and tail.
// Kept lines reuse part of the head's backing array, in stream order.
type goOutput struct {
	head      int
	kept      []byte
	pending   []byte
	scratch   []byte
	skip      bool
	long      bool
	detail    bool
	namesOnly bool
	omitted   bool
}

func (o *goOutput) start(head []byte) {
	// Leave room for the cut and omission markers even when the reserve fills.
	reserve := min(len(head)/2, 64<<10)
	if reserve <= len(goFailuresOmitted)+len(outputCut)+1 {
		return
	}
	o.head = bytes.LastIndexByte(head[:len(head)-reserve], '\n') + 1
	size := (reserve - len(outputCut) - len(goFailuresOmitted) - 1) / 2
	mid := o.head + size
	o.kept = head[o.head:o.head:mid]
	// The line at the cut may be a message for a failure already in the head.
	for before := head[:o.head]; len(before) > 0; {
		before = before[:len(before)-1]
		start := bytes.LastIndexByte(before, '\n') + 1
		line := before[start:]
		if goPriorityLine(line) {
			o.detail = !goResultLine(line)
			break
		}
		if !goDetailLine(line) {
			break
		}
		before = before[:start]
	}
	o.write(head[o.head:])
	o.scratch = head[mid : mid : mid+size]
	if o.active() {
		o.pending = append(o.scratch, o.pending...)
	}
}

// write also handles an evicted line split at a write or ring boundary.
func (o *goOutput) write(p []byte) {
	if cap(o.kept) == 0 {
		return
	}
	for len(p) > 0 {
		part, rest, complete := bytes.Cut(p, []byte{'\n'})
		p = rest
		if o.skip {
			o.skip = !complete
			continue
		}
		if complete && len(o.pending) == 0 && !o.long {
			o.keep(part, false)
			continue
		}
		if len(o.pending) == 0 && !o.long {
			if !o.detail && !possibleGoPriority(part) {
				o.skip = !complete
				continue
			}
			if o.active() && o.scratch != nil {
				o.pending = o.scratch
			}
		}
		n := min(len(part), cap(o.kept)-len(o.pending))
		o.pending = append(o.pending, part[:n]...)
		o.long = o.long || n < len(part)
		if complete {
			o.keep(o.pending, o.long)
			o.pending, o.long = o.pending[:0], false
		}
	}
}

func (o *goOutput) active() bool { return len(o.kept) > 0 || o.omitted }

func possibleGoPriority(part []byte) bool {
	if left := bytes.TrimLeft(part, " \t"); len(left) < len(part) {
		return bytes.HasPrefix([]byte("--- FAIL: "), left) || bytes.HasPrefix(left, []byte("--- FAIL: "))
	}
	for _, prefix := range []string{"--- FAIL: ", "FAIL\t", "ok  \t", "?   \t", "panic:"} {
		if bytes.HasPrefix([]byte(prefix), part) || bytes.HasPrefix(part, []byte(prefix)) {
			return true
		}
	}
	return false
}

func goResultLine(line []byte) bool {
	return bytes.HasPrefix(line, []byte("FAIL\t")) ||
		bytes.HasPrefix(line, []byte("ok  \t")) || bytes.HasPrefix(line, []byte("?   \t"))
}

func goPriorityLine(line []byte) bool {
	return bytes.HasPrefix(bytes.TrimLeft(line, " \t"), []byte("--- FAIL: ")) ||
		goResultLine(line) || bytes.HasPrefix(line, []byte("panic:"))
}

func goDetailLine(line []byte) bool {
	return len(line) > 0 && (line[0] == ' ' || line[0] == '\t')
}

func (o *goOutput) keep(line []byte, long bool) {
	priority := goPriorityLine(line) || long && possibleGoPriority(line)
	detail := o.detail && goDetailLine(line)
	o.detail = detail || priority && !goResultLine(line)
	if !priority && (!detail || o.namesOnly) {
		return
	}
	if priority && !long && len(line)+1 > cap(o.kept)-len(o.kept) && !o.namesOnly {
		// Reclaim space from messages before dropping any names or package results.
		kept := o.kept[:0]
		for lines := o.kept; len(lines) > 0; {
			var old []byte
			old, lines, _ = bytes.Cut(lines, []byte{'\n'})
			if goPriorityLine(old) {
				kept = append(append(kept, old...), '\n')
			}
		}
		o.kept, o.namesOnly = kept, true
	}
	if long || len(line)+1 > cap(o.kept)-len(o.kept) {
		o.omitted = o.omitted || priority
		return
	}
	o.kept = append(append(o.kept, line...), '\n')
}

func (o *goOutput) render(head, left, right []byte) (string, bool) {
	// Complete the line crossing into the tail, then leave the rest of the tail intact.
	if len(o.pending) > 0 || o.long || o.skip {
		for i, tail := range [][]byte{left, right} {
			if n := bytes.IndexByte(tail, '\n'); n >= 0 {
				o.write(tail[:n+1])
				if i == 0 {
					left = left[n+1:]
				} else {
					left, right = nil, right[n+1:]
				}
				break
			}
			o.write(tail)
			if i == 1 {
				o.keep(o.pending, o.long)
				left, right = nil, nil
			}
		}
	}
	if !o.active() {
		return "", false
	}
	var out strings.Builder
	size := o.head + len(outputCut) + len(o.kept) + len(left) + len(right)
	if o.omitted {
		size += len(goFailuresOmitted) + 1
	}
	out.Grow(size)
	out.Write(head[:o.head])
	out.WriteString(outputCut)
	out.Write(o.kept)
	if o.omitted {
		out.WriteString(goFailuresOmitted + "\n")
	}
	out.Write(left)
	out.Write(right)
	return out.String(), true
}

func incompleteGoOutput(stdout, stderr string) bool {
	return strings.Contains(stdout, "\n"+goFailuresOmitted+"\n") ||
		strings.Contains(stderr, "\n"+goFailuresOmitted+"\n")
}
