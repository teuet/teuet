package domain

import "regexp"

type redactionRule struct {
	re          *regexp.Regexp
	replacement string
}

// Ordered from most specific (private keys, credentials, URLs) to generic (paths, IPs, emails).
var redactionRules = []redactionRule{
	{re: regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`), replacement: "[REDACTED_KEY]"},
	{re: regexp.MustCompile(`(?i)\b(?:authorization:\s*bearer|bearer)\s+[A-Za-z0-9._\-+/=]{8,}`), replacement: "[REDACTED_TOKEN]"},
	{re: regexp.MustCompile(`\b(?:sk-ant-[A-Za-z0-9_\-]{12,}|sk-[A-Za-z0-9_\-]{16,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|xox[baprs]-[A-Za-z0-9\-]{10,}|AKIA[0-9A-Z]{16})\b`), replacement: "[REDACTED_SECRET]"},
	{re: regexp.MustCompile(`(?i)\b(?:postgres(?:ql)?|https?|s3|ssh)://[^\s"'<>]+`), replacement: "[REDACTED_URL]"},
	{re: regexp.MustCompile(`(?i)\b(?:api[_-]?key|token|secret|password|passwd)\s*[:=]\s*["']?[^\s"',;]{6,}["']?`), replacement: "[REDACTED_CREDENTIAL]"},
	{re: regexp.MustCompile(`\b[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}\b`), replacement: "[REDACTED_EMAIL]"},
	{re: regexp.MustCompile(`(^|[\s"'(\[=])/(?:home|Users|root|var|tmp|etc|opt|srv|mnt|private)/[^\s"'<>)\],;]+`), replacement: "${1}[REDACTED_PATH]"},
	{re: regexp.MustCompile(`[A-Za-z]:\\(?:Users|Windows|ProgramData|Temp)\\[^\s"'<>)\],;]+`), replacement: "[REDACTED_PATH]"},
	{re: regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}(?::\d{1,5})?\b`), replacement: "[REDACTED_HOST]"},
	{re: regexp.MustCompile(`\b[a-zA-Z0-9-]+(?:\.[a-zA-Z0-9-]+)*\.(?:internal|local|lan|corp|home\.arpa)(?::\d{1,5})?\b`), replacement: "[REDACTED_HOST]"},
}

// RedactText replaces secrets, tokens, URLs, hostnames, emails, and local filesystem paths
// in text destined for team-visible views or external snapshots (SPEC §9.5, §9.9, §14.3).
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
