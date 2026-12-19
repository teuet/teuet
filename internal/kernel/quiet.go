package kernel

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// Member digest periods and quiet hours are a pure function of the existing TeamMember fields
// (Timezone, NotificationPrefs.quiet): no new entity, no model call (SPEC §1.3 K2, §7.6-§7.7).
//
// quietWindow is a member's daily do-not-disturb window, in minutes since local midnight.
// endMinute <= startMinute means the window wraps past midnight (e.g. "22:00-07:30").
type quietWindow struct {
	startMinute int
	endMinute   int
}

func (w quietWindow) contains(minuteOfDay int) bool {
	if w.startMinute < w.endMinute {
		return minuteOfDay >= w.startMinute && minuteOfDay < w.endMinute
	}
	return minuteOfDay >= w.startMinute || minuteOfDay < w.endMinute
}

// parseQuietWindow reads notification_prefs.quiet ("HH:MM-HH:MM") out of a member's raw
// NotificationPrefs. It returns (nil, nil) when no quiet window is configured.
func parseQuietWindow(prefs json.RawMessage) (*quietWindow, error) {
	if len(prefs) == 0 {
		return nil, nil
	}
	var parsed struct {
		Quiet string `json:"quiet"`
	}
	if err := json.Unmarshal(prefs, &parsed); err != nil {
		return nil, invalid("notification preferences must be a JSON object")
	}
	if strings.TrimSpace(parsed.Quiet) == "" {
		return nil, nil
	}
	start, end, ok := parseQuietRange(parsed.Quiet)
	if !ok {
		return nil, invalid(`notification_prefs.quiet must be "HH:MM-HH:MM"`)
	}
	return &quietWindow{startMinute: start, endMinute: end}, nil
}

func parseQuietRange(s string) (start, end int, ok bool) {
	parts := strings.SplitN(s, "-", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	start, okStart := parseClockMinutes(parts[0])
	end, okEnd := parseClockMinutes(parts[1])
	if !okStart || !okEnd || start == end {
		return 0, 0, false
	}
	return start, end, true
}

func parseClockMinutes(s string) (int, bool) {
	hm := strings.SplitN(strings.TrimSpace(s), ":", 2)
	if len(hm) != 2 {
		return 0, false
	}
	h, errH := strconv.Atoi(hm[0])
	m, errM := strconv.Atoi(hm[1])
	if errH != nil || errM != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, false
	}
	return h*60 + m, true
}

// memberLocation resolves a member's IANA timezone, defaulting to UTC for an unregistered or
// zero-value member (SPEC §7.6).
func memberLocation(timezone string) (*time.Location, error) {
	if timezone == "" {
		return time.UTC, nil
	}
	return time.LoadLocation(timezone)
}

// memberLocalTime converts at (UTC) into member's local time.
func memberLocalTime(member domain.TeamMember, at time.Time) (time.Time, error) {
	loc, err := memberLocation(member.Timezone)
	if err != nil {
		return time.Time{}, err
	}
	return at.In(loc), nil
}

// memberInQuietHours reports whether at falls within member's configured quiet window,
// evaluated in the member's own local time. A member with no quiet window is never quiet.
func memberInQuietHours(member domain.TeamMember, at time.Time) (bool, error) {
	window, err := parseQuietWindow(member.NotificationPrefs)
	if err != nil || window == nil {
		return false, err
	}
	local, err := memberLocalTime(member, at)
	if err != nil {
		return false, err
	}
	return window.contains(local.Hour()*60 + local.Minute()), nil
}

// memberDailyPeriodKey returns the local-date daily digest period key for member, so the daily
// digest lands at the member's own local morning rather than a shared UTC date (SPEC §7.4, §8.2).
func memberDailyPeriodKey(member domain.TeamMember, at time.Time) (string, error) {
	local, err := memberLocalTime(member, at)
	if err != nil {
		return "", err
	}
	return local.Format("2006-01-02"), nil
}

// memberP1BatchPeriodKey returns the 4-hour local bucket key for a P1 batch digest (SPEC §7.4, §8.2).
func memberP1BatchPeriodKey(member domain.TeamMember, at time.Time) (string, error) {
	local, err := memberLocalTime(member, at)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s-p%d", local.Format("2006-01-02"), local.Hour()/4), nil
}
