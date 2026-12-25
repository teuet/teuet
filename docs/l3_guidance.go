package docs

import (
	_ "embed"
	"strings"
)

//go:embed L3.md
var l3Doc string

// L3Guidance is the "How to hand out work" section of docs/L3.md, embedded from
// the document itself so the guide and every supervisor brief share one source.
var L3Guidance = section(l3Doc, "## How to hand out work")

func section(doc, heading string) string {
	doc = strings.ReplaceAll(doc, "\r\n", "\n")
	_, rest, ok := strings.Cut(doc, "\n"+heading+"\n")
	if !ok {
		return ""
	}
	body, _, _ := strings.Cut(rest, "\n## ")
	return strings.TrimSpace(body)
}
