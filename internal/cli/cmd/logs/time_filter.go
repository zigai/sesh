package logs

import (
	"strconv"
	"strings"
	"time"
)

const (
	hoursPerDay     = 24
	daysPerWeek     = 7
	maxDurationDays = 100000
	maxDurationNs   = float64(maxDurationDays) * float64(hoursPerDay*time.Hour)
)

var durationUnits = map[string]time.Duration{
	"ns": time.Nanosecond,
	"us": time.Microsecond,
	"µs": time.Microsecond,
	"μs": time.Microsecond,
	"ms": time.Millisecond,
	"s":  time.Second,
	"m":  time.Minute,
	"h":  time.Hour,
	"d":  hoursPerDay * time.Hour,
	"w":  daysPerWeek * hoursPerDay * time.Hour,
}

func parseTimeFilter(value string, now time.Time, loc *time.Location) (time.Time, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return time.Time{}, nil
	}

	if strings.HasPrefix(trimmed, "-") || strings.HasPrefix(trimmed, "+") {
		return time.Time{}, errInvalidTimeFilter
	}

	if loc == nil {
		loc = now.Location()
	}

	localNow := now.In(loc)
	if strings.EqualFold(trimmed, "today") {
		return startOfDay(localNow, loc), nil
	}

	if strings.EqualFold(trimmed, "yesterday") {
		return startOfDay(localNow.AddDate(0, 0, -1), loc), nil
	}

	if duration, err := parseHumanDuration(trimmed); err == nil {
		return now.Add(-duration), nil
	}

	return parseTimestampLayout(trimmed, localNow, loc)
}

func startOfDay(t time.Time, loc *time.Location) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc)
}

func parseTimestampLayout(
	trimmed string,
	localNow time.Time,
	loc *time.Location,
) (time.Time, error) {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if parsed, err := time.Parse(layout, trimmed); err == nil {
			return parsed, nil
		}
	}

	localLayouts := []string{
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
		"2006-01-02",
		"15:04:05",
		"15:04",
	}
	for _, layout := range localLayouts {
		parsed, err := time.ParseInLocation(layout, trimmed, loc)
		if err != nil {
			continue
		}

		if layout == "15:04:05" || layout == "15:04" {
			candidate := time.Date(
				localNow.Year(),
				localNow.Month(),
				localNow.Day(),
				parsed.Hour(),
				parsed.Minute(),
				parsed.Second(),
				0,
				loc,
			)
			if candidate.After(localNow) {
				candidate = candidate.AddDate(0, 0, -1)
			}

			return candidate, nil
		}

		return parsed, nil
	}

	return time.Time{}, errInvalidTimeFilter
}

func parseHumanDuration(value string) (time.Duration, error) {
	if value == "" || strings.HasPrefix(value, "-") || strings.HasPrefix(value, "+") {
		return 0, errInvalidTimeFilter
	}

	var totalNs float64

	pos := 0
	for pos < len(value) {
		num, next, ok := scanDurationNumber(value, pos)
		if !ok {
			return 0, errInvalidTimeFilter
		}

		unit, end, ok := scanDurationUnit(value, next)
		if !ok {
			return 0, errInvalidTimeFilter
		}

		totalNs += num * float64(unit)
		if totalNs > maxDurationNs {
			return 0, errInvalidTimeFilter
		}

		pos = end
	}

	if totalNs <= 0 || time.Duration(totalNs) <= 0 {
		return 0, errInvalidTimeFilter
	}

	return time.Duration(totalNs), nil
}

func scanDurationNumber(value string, start int) (float64, int, bool) {
	pos := start
	hasDigit := false
	hasDot := false

	for pos < len(value) {
		ch := value[pos]
		if ch >= '0' && ch <= '9' {
			hasDigit = true
			pos++

			continue
		}

		if ch == '.' && !hasDot {
			hasDot = true
			pos++

			continue
		}

		break
	}

	if !hasDigit {
		return 0, start, false
	}

	num, err := strconv.ParseFloat(value[start:pos], 64)
	if err != nil || num < 0 {
		return 0, start, false
	}

	return num, pos, true
}

func scanDurationUnit(value string, start int) (time.Duration, int, bool) {
	pos := start
	for pos < len(value) {
		ch := value[pos]
		if (ch >= '0' && ch <= '9') || ch == '.' {
			break
		}

		pos++
	}

	if pos == start {
		return 0, start, false
	}

	unit, ok := durationUnits[value[start:pos]]
	if !ok {
		return 0, start, false
	}

	return unit, pos, true
}
