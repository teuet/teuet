package plugin

import (
	"fmt"
	"maps"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
)

// MergeEnv overlays extra entries onto baseEnv (os.Environ() when nil),
// forces GIT_TERMINAL_PROMPT=0, and returns a deterministically sorted slice.
func MergeEnv(baseEnv []string, extra map[string]string) []string {
	if baseEnv == nil {
		baseEnv = os.Environ()
	}
	return mergeEnv(baseEnv, extra)
}

func mergeEnv(baseEnv []string, extra map[string]string) []string {
	merged := make(map[string]string, len(baseEnv)+len(extra)+1)
	for _, entry := range baseEnv {
		if k, v, ok := strings.Cut(entry, "="); ok {
			merged[envKey(k)] = v
		}
	}
	for _, k := range slices.Sorted(maps.Keys(extra)) {
		merged[envKey(k)] = extra[k]
	}
	merged["GIT_TERMINAL_PROMPT"] = "0"
	out := make([]string, 0, len(merged))
	for _, k := range slices.Sorted(maps.Keys(merged)) {
		out = append(out, k+"="+merged[k])
	}
	return out
}

var (
	reRFC3339      = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})`)
	reOrdinalDay   = regexp.MustCompile(`(?i)\b(\d{1,2})(?:st|nd|rd|th)\b`)
	reTryAt        = regexp.MustCompile(`(?i)(?:try again at|retry at|resets? at|available at)\s+([^.\n;]+?)(?:[.\n;]|$)`)
	reTryIn        = regexp.MustCompile(`(?i)(?:try again in|retry in|retry[- ]after[:\s]+)\s*(\d+\s*(?:h(?:ours?|rs?)?|m(?:in(?:ute)?s?)?|s(?:ec(?:ond)?s?)?)(?:\s*\d+\s*(?:m(?:in(?:ute)?s?)?|s(?:ec(?:ond)?s?)?))?|\d+(?:\.\d+)?\b)`)
	reDurToken     = regexp.MustCompile(`(?i)(\d+)\s*(h(?:ours?|rs?)?|m(?:in(?:ute)?s?)?|s(?:ec(?:ond)?s?)?)`)
	reQuotaHTTP    = regexp.MustCompile(`(?i)(?:http[/\d.\s]*|status[\s:=]*|code[\s:=]*|error[\s:=]*|\()(402|429)\b|\b(429\s+(?:too many|rate|quota|error)|402\s+payment)`)
	reQuotaText    = regexp.MustCompile(`(?i)usage limit|rate[\s_-]?limit|too many requests|payment required|insufficient_quota|quota exceeded|credit balance is too low|\bcapacity\b|overloaded|try again (?:at|in)\b`)
	reAuthHTTP     = regexp.MustCompile(`(?i)(?:http[/\d.\s]*|status[\s:=]*|code[\s:=]*|error[\s:=]*|\()(401|403)\b`)
	reAuthText     = regexp.MustCompile(`(?i)unauthorized|unauthenticated|not authenticated|not logged in|login required|authentication failed|auth(?:entication)? error|invalid[\s_-]?api[\s_-]?key|invalid token|token expired|expired token|credentials? invalid|please log in|api key.*(?:missing|invalid|required)`)
	reUnknownModel = regexp.MustCompile(`(?i)\bmodel_not_found\b|\b(?:unknown|invalid|unsupported|unrecognized)\s+model\b|\bmodel\b[^\n]{0,60}\b(?:not found|does not exist|is not supported|is not available|unavailable)\b|\bnot_found_error\b[^\n]{0,40}\bmodel\b|\bissue with the selected model\b|\bmodels/[^\s"']+[^\n]{0,40}\bnot found\b`)
	reEnvText      = regexp.MustCompile(`(?i)read-only file system|readonly file system|index\.lock|permission denied|no space left on device|enoent|executable file not found|command not found|\bsandbox\b|econnrefused|dial tcp|network is unreachable|temporary failure in name resolution|tls handshake timeout|/dev/tty|approval prompt|interactive terminal`)

	fullTimeLayouts = []string{
		time.RFC3339Nano, time.RFC3339, time.RFC1123, time.RFC1123Z,
		"2006-01-02 15:04:05 MST", "2006-01-02 15:04 MST", "2006-01-02 15:04:05", "2006-01-02 15:04",
		"Jan 2, 2006 3:04 PM MST", "Jan 2, 2006 3:04:05 PM MST", "Jan 2, 2006 3:04PM MST",
		"Jan 2, 2006 15:04 MST", "Jan 2, 2006 3:04 PM", "Jan 2, 2006 15:04",
		"January 2, 2006 3:04 PM MST", "January 2, 2006 3:04 PM",
	}
	todLayouts = []string{
		"3:04:05 PM MST", "3:04 PM MST", "3:04PM MST", "15:04:05 MST", "15:04 MST",
		"3:04:05 PM", "3:04 PM", "3:04PM", "15:04:05", "15:04",
	}
	durUnits = map[byte]time.Duration{'h': time.Hour, 'm': time.Minute, 's': time.Second}
)

// ParseRetryAt extracts a UTC retry timestamp from vendor quota/auth messages using now
// for relative durations or time-of-day expressions (SPEC §1.3 K2, §8.5, §12.2). A
// timestamp without a zone ("9:05 AM", "Dec 20th, 2026 9:05 AM") is the vendor CLI's
// local wall-clock time, so it is read in now's Location: callers inject the node's
// local clock, and the parser never consults time.Local itself.
func ParseRetryAt(text string, now time.Time) *time.Time {
	if m := reRFC3339.FindString(text); m != "" {
		if t, err := time.Parse(time.RFC3339Nano, m); err == nil {
			return new(t.UTC())
		}
	}
	if m := reTryAt.FindStringSubmatch(text); len(m) == 2 {
		if t, ok := parseHumanTimestamp(strings.TrimSpace(m[1]), now); ok {
			return new(t.UTC())
		}
	}
	if m := reTryIn.FindStringSubmatch(text); len(m) == 2 {
		if dur, ok := parseRelativeDuration(strings.TrimSpace(m[1])); ok && dur >= 0 {
			return new(now.Add(dur).UTC())
		}
	}
	return nil
}

func parseHumanTimestamp(s string, now time.Time) (time.Time, bool) {
	s = strings.TrimRight(strings.TrimSpace(s), ".,;)")
	s = reOrdinalDay.ReplaceAllString(s, "$1")
	loc := now.Location()
	for _, layout := range fullTimeLayouts {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			return t.UTC(), true
		}
	}
	upper := strings.ToUpper(s)
	for _, layout := range todLayouts {
		if t, err := time.ParseInLocation(layout, upper, loc); err == nil {
			// The next occurrence of that wall-clock time after now, in the zone it names
			// (or now's zone when it names none); AddDate keeps the wall clock across DST.
			local := now.In(t.Location())
			candidate := time.Date(local.Year(), local.Month(), local.Day(), t.Hour(), t.Minute(), t.Second(), 0, t.Location())
			if !candidate.After(now) {
				candidate = candidate.AddDate(0, 0, 1)
			}
			return candidate.UTC(), true
		}
	}
	return time.Time{}, false
}

func parseRelativeDuration(s string) (time.Duration, bool) {
	if secs, err := strconv.ParseFloat(s, 64); err == nil && secs >= 0 {
		return time.Duration(secs * float64(time.Second)), true
	}
	matches := reDurToken.FindAllStringSubmatch(s, -1)
	if len(matches) == 0 {
		return 0, false
	}
	var total time.Duration
	for _, m := range matches {
		n, err := strconv.Atoi(m[1])
		if err != nil {
			return 0, false
		}
		total += time.Duration(n) * durUnits[strings.ToLower(m[2])[0]]
	}
	return total, true
}

// ClassifyRuntimeError maps CLI exit code and output text into the fixed adapter ErrorClass
// and extracts retry_at when present (SPEC §4.5, §8.5, §12.2).
// It returns nil when exitCode == 0 and no auth/quota failure text is present.
func ClassifyRuntimeError(exitCode int, text string, now time.Time) *RuntimeError {
	msg := strings.TrimSpace(text)
	var class ErrorClass
	var fallback string
	switch {
	case merge.IsWindowsDLLInitFailure(runtime.GOOS, exitCode):
		return &RuntimeError{Class: ErrorEnvironment, Message: "Windows could not start the program (0xC0000142)"}
	case exitCode == 4 || reQuotaHTTP.MatchString(msg) || reQuotaText.MatchString(msg):
		class, fallback = ErrorQuota, "rate limited (exit %d)"
	case reUnknownModel.MatchString(msg):
		class, fallback = ErrorUnknownModel, "unknown model (exit %d)"
	case reAuthHTTP.MatchString(msg) || reAuthText.MatchString(msg):
		class, fallback = ErrorAuth, "authentication failed (exit %d)"
	case exitCode == 0:
		return nil
	case exitCode == 126 || exitCode == 127 || reEnvText.MatchString(msg):
		class, fallback = ErrorEnvironment, "environment error (exit %d)"
	default:
		class, fallback = ErrorFailure, "runtime exited with code %d"
	}
	if msg == "" {
		msg = fmt.Sprintf(fallback, exitCode)
	}
	result := &RuntimeError{Class: class, Message: compactMessage(msg)}
	if class == ErrorQuota || class == ErrorAuth {
		result.RetryAt = ParseRetryAt(msg, now)
	}
	return result
}

func compactMessage(s string) string {
	s = strings.TrimSpace(s)
	redacted, changed := scanAndRedactSecrets([]byte(s))
	if changed {
		s = string(redacted)
	}
	if len(s) > 1024 {
		return s[:1024]
	}
	return s
}

var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----`),
	regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}\b`),
	regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}\b`),
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`),
	regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`),
	regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}\b`),
	regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{30,}\b`),
	regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=-]{16,}`),
}

// scanAndRedactSecrets scans content for common credential patterns and redacts matches (SPEC §9.5).
func scanAndRedactSecrets(content []byte) ([]byte, bool) {
	redacted := false
	out := content
	if sanitized := domain.RedactJSONCredentials(content); sanitized != nil {
		out, redacted = sanitized, true
	}
	for _, re := range secretPatterns {
		if re.Match(out) {
			redacted = true
			out = re.ReplaceAll(out, []byte("[REDACTED]"))
		}
	}
	return out, redacted
}
