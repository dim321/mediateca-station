package hours

import (
	"fmt"
	"time"
	_ "time/tzdata"

	"mediateca-station/internal/hub"
)

var weekdayKeys = []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}

// LoadLocation resolves a config time_zone. An empty name means UTC.
// A non-empty name that cannot be loaded is an error; callers must not
// substitute UTC for that case.
func LoadLocation(tz string) (*time.Location, error) {
	if tz == "" {
		return time.UTC, nil
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("time zone %q: %w", tz, err)
	}
	return loc, nil
}

func hasAnyWindows(raw map[string][]hub.HoursWindow) bool {
	for _, windows := range raw {
		if len(windows) > 0 {
			return true
		}
	}
	return false
}

func weekdayKey(local time.Time) string {
	return weekdayKeys[local.Weekday()]
}

func parseClockOnDate(date time.Time, clock string) (time.Time, bool) {
	t, err := time.Parse("15:04", clock)
	if err != nil {
		return time.Time{}, false
	}
	return time.Date(date.Year(), date.Month(), date.Day(), t.Hour(), t.Minute(), 0, 0, date.Location()), true
}

func OpenAt(tz string, raw map[string][]hub.HoursWindow, now time.Time) bool {
	if !hasAnyWindows(raw) {
		return false
	}
	loc, err := LoadLocation(tz)
	if err != nil {
		return false
	}
	local := now.In(loc)
	windows := raw[weekdayKey(local)]
	for _, w := range windows {
		start, ok1 := parseClockOnDate(local, w.Start)
		end, ok2 := parseClockOnDate(local, w.End)
		if !ok1 || !ok2 {
			continue
		}
		if local.Before(start) || !local.Before(end) {
			continue
		}
		return true
	}
	return false
}

func NightStarted(tz string, raw map[string][]hub.HoursWindow, now time.Time) bool {
	if !hasAnyWindows(raw) {
		return false
	}
	loc, err := LoadLocation(tz)
	if err != nil {
		return false
	}
	local := now.In(loc)
	windows := raw[weekdayKey(local)]
	if len(windows) == 0 {
		return true
	}
	var lastEnd time.Time
	gotEnd := false
	for _, w := range windows {
		end, ok := parseClockOnDate(local, w.End)
		if !ok {
			continue
		}
		if !gotEnd || end.After(lastEnd) {
			lastEnd = end
			gotEnd = true
		}
	}
	if !gotEnd {
		return true
	}
	return !local.Before(lastEnd)
}
