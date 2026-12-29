package docs

import (
	_ "embed"
	"strings"
)

//go:embed SPEC.md
var specDoc string

// AuditFindingRule is the opening paragraph of the finding lifecycle in SPEC §5.3.
var AuditFindingRule = strings.SplitN(section(specDoc, "### 5.3 Finding lifecycle"), "\n\n", 2)[0]
