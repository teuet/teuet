package domain

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

type redactionRule struct {
	kind        string
	re          *regexp.Regexp
	replacement string
}

const credentialName = `(?:api[_-]?key|token|secret|password|passwd)`

const redactedCredential = "[REDACTED_CREDENTIAL]"

var credentialField = regexp.MustCompile(`(?i)\b` + credentialName + `$`)

// The closing quote ends a JSON value, so no character inside it does.
var credentialValue = regexp.MustCompile(`(?s)^.{6,}$`)

// Match quoted pairs in plain output, and strings that may wrap escaped JSON.
const jsonStringChar = `(?:[^"\\\x00-\x1f]|\\.)`

var jsonCredentialCandidate = regexp.MustCompile(
	`("` + jsonStringChar + `*")[ \t\r\n]*:[ \t\r\n]*("` + jsonStringChar + `*")|"` +
		jsonStringChar + `*\\["u]` + jsonStringChar + `*"`)

// RedactJSONCredentials returns nil for unchanged content and preserves bytes
// outside matching values or their containing JSON strings.
func RedactJSONCredentials(content []byte) []byte {
	return redactJSONCredentials(content, nil)
}

func redactJSONCredentials(content []byte, hit func(int)) []byte {
	var out []byte
	copied := 0
	for _, match := range jsonCredentialCandidate.FindAllSubmatchIndex(content, -1) {
		start, end := match[0], match[1]
		var name string
		if match[2] >= 0 {
			if json.Unmarshal(content[match[2]:match[3]], &name) != nil {
				continue
			}
			start, end = match[4], match[5]
		}
		var value string
		if json.Unmarshal(content[start:end], &value) != nil {
			continue
		}
		var replacement []byte
		// An address as a name that ends in /token names no credential.
		if credentialField.MatchString(name) && !strings.Contains(name, "://") && credentialValue.MatchString(value) &&
			!strings.HasSuffix(strings.ToLower(name), strings.ToLower(value)) && value != redactedCredential {
			replacement = []byte(`"` + redactedCredential + `"`)
		} else if strings.Contains(value, `"`) {
			if nested := RedactJSONCredentials([]byte(value)); nested != nil {
				replacement, _ = json.Marshal(string(nested))
			}
		}
		if replacement != nil {
			if hit != nil {
				hit(start)
			}
			out = append(out, content[copied:start]...)
			out = append(out, replacement...)
			copied = end
		}
	}
	if out == nil {
		return nil
	}
	return append(out, content[copied:]...)
}

// Ordered from most specific (private keys, credentials, URLs) to generic (paths, IPs, emails).
var redactionRules = []redactionRule{
	{kind: "private_key", re: regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`), replacement: "[REDACTED_KEY]"},
	{kind: "token", re: regexp.MustCompile(`(?i)\b(?:authorization:\s*bearer|bearer)\s+[A-Za-z0-9._\-+/=]{8,}`), replacement: "[REDACTED_TOKEN]"},
	{kind: "secret", re: regexp.MustCompile(`\b(?:sk-ant-[A-Za-z0-9_\-]{12,}|sk-[A-Za-z0-9_\-]{16,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|xox[baprs]-[A-Za-z0-9\-]{10,}|AKIA[0-9A-Z]{16})\b`), replacement: "[REDACTED_SECRET]"},
	{kind: "url", re: regexp.MustCompile(`(?i)\b(?:postgres(?:ql)?|https?|s3|ssh)://[^\s"'<>]+`), replacement: "[REDACTED_URL]"},
	{kind: "credential", re: regexp.MustCompile(`(?i)\b` + credentialName + `\s*[:=]\s*["']?[^\s"',;]{6,}["']?`), replacement: redactedCredential},
	{kind: "email", re: regexp.MustCompile(`\b[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}\b`), replacement: "[REDACTED_EMAIL]"},
	{kind: "path", re: regexp.MustCompile(`(^|[\s"'(\[=])/(?:home|Users|root|var|tmp|etc|opt|srv|mnt|private)/[^\s"'<>)\],;]+`), replacement: "${1}[REDACTED_PATH]"},
	{kind: "path", re: regexp.MustCompile(`[A-Za-z]:\\(?:Users|Windows|ProgramData|Temp)\\[^\s"'<>)\],;]+`), replacement: "[REDACTED_PATH]"},
	{kind: "host", re: regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}(?::\d{1,5})?\b`), replacement: "[REDACTED_HOST]"},
	{kind: "host", re: regexp.MustCompile(`\b[a-zA-Z0-9-]+(?:\.[a-zA-Z0-9-]+)*\.(?:internal|local|lan|corp|home\.arpa)(?::\d{1,5})?\b`), replacement: "[REDACTED_HOST]"},
}

// PrivateKeyHeader matches the first line of a private key, also when the rest is missing.
var PrivateKeyHeader = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)

// secretRules refuse a file of a bundle. Every kind of redactionRules is in one of the two lists.
var secretRules = append([]redactionRule{
	{kind: "private_key", re: PrivateKeyHeader},
	{kind: "login", re: regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.\-]*://[^\s/?#:@"'<>]*:[^\s/?#@"'<>]+@`)},
}, rulesOf("token", "secret", "credential")...)

// exposureRules find what a reviewer judges before files leave for an outside place. The first
// one is wider than the rule for logs: it also finds a path in backticks or after "file://".
var exposureRules = append([]redactionRule{
	{kind: "path", re: regexp.MustCompile(`(?:^|[^\w./\-]|file://)/(?:home|Users|root|var|tmp|etc|opt|srv|mnt|private)/[^\s"'<>)\],;]`)},
}, rulesOf("email", "path", "host")...)

func rulesOf(kinds ...string) []redactionRule {
	return slices.DeleteFunc(slices.Clone(redactionRules), func(r redactionRule) bool { return !slices.Contains(kinds, r.kind) })
}

var plainKind = map[string]string{
	"private_key": "a private key",
	"login":       "an address with a user name and password",
	"token":       "a token",
	"secret":      "a key of a known service",
	"credential":  "a password-like value",
	"email":       "an email address",
	"path":        "an absolute local path",
	"host":        "an IP address or internal host name",
}

// Hit says where a file matches a rule and what it is in plain words, never the matched text.
type Hit struct{ Place, What string }

const (
	// MaxHits is how many places of a bundle one list names.
	MaxHits = 50
	// MaxErrorDetailBytes bounds the variable part of the error text of a receipt.
	MaxErrorDetailBytes = 1500
)

// SecretHits lists the real secrets in the content of file name, by line.
func SecretHits(name string, content []byte) []Hit {
	var offsets []int
	redactJSONCredentials(content, func(offset int) { offsets = append(offsets, offset) })
	return findHits(secretRules, name, content, offsets)
}

// ExposureHits lists the email addresses, IP addresses, internal host names and absolute local
// paths in the content of file name, by line.
func ExposureHits(name string, content []byte) []Hit {
	return findHits(exposureRules, name, content, nil)
}

func findHits(rules []redactionRule, name string, content []byte, credentialOffsets []int) []Hit {
	type found struct {
		line int
		what string
	}
	var all []found
	line, counted := 1, 0
	for _, start := range credentialOffsets {
		line += bytes.Count(content[counted:start], []byte("\n"))
		counted = start
		all = append(all, found{line, plainKind["credential"]})
	}
	for _, rule := range rules {
		line, counted := 1, 0
		for _, m := range rule.re.FindAllIndex(content, -1) {
			start := m[0]
			if content[start] == '\n' { // the path rules match the character before the path
				start++
			}
			line += bytes.Count(content[counted:start], []byte("\n"))
			counted = start
			all = append(all, found{line, plainKind[rule.kind]})
		}
	}
	slices.SortFunc(all, func(a, b found) int { return cmp.Or(cmp.Compare(a.line, b.line), cmp.Compare(a.what, b.what)) })
	all = slices.Compact(all)
	// A name with a space or a quote is quoted, so that a place is one unmistakable word.
	if strings.ContainsFunc(name, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("._-/", r)
	}) {
		name = strconv.Quote(name)
	}
	hits := make([]Hit, len(all))
	for i, f := range all {
		hits[i] = Hit{Place: fmt.Sprintf("%s:%d", name, f.line), What: f.what}
	}
	return hits
}

// HitList names at most MaxHits hits, and fewer when they would exceed MaxErrorDetailBytes.
func HitList(hits []Hit) string {
	var b strings.Builder
	for i, h := range hits {
		entry, rest := h.Place+" "+h.What+"; ", fmt.Sprintf("and %d more", len(hits)-i)
		if i == MaxHits || b.Len()+len(entry)+len(rest) > MaxErrorDetailBytes {
			return b.String() + rest
		}
		b.WriteString(entry)
	}
	return strings.TrimSuffix(b.String(), "; ")
}

// RedactionRuleKind returns the kind of the first redaction rule that matches input,
// or "" when no rule matches. It never returns matched text.
func RedactionRuleKind(input string) string {
	for _, rule := range redactionRules {
		if rule.re.MatchString(input) {
			return rule.kind
		}
	}
	return ""
}

// RedactText replaces secrets, tokens, URLs, hostnames, emails, and local filesystem paths
// in text destined for team-visible views or the read-only demo (SPEC §9.5, §9.9, §14.4).
// It returns the sanitized text and the count of matched spans replaced.
func RedactText(input string) (string, int) {
	if input == "" {
		return "", 0
	}
	out := input
	total := 0
	for _, rule := range redactionRules {
		matches := rule.re.FindAllStringIndex(out, -1)
		if len(matches) == 0 {
			continue
		}
		total += len(matches)
		out = rule.re.ReplaceAllString(out, rule.replacement)
	}
	return out, total
}
