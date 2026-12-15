package cron

import (
	"errors"
	"fmt"
	"math/bits"
	"strconv"
	"strings"
	"time"
)

// maxSearchYears bounds calendar scanning for fixed schedules so leap-year skips
// across non-leap century boundaries (e.g. 2096 to 2104) succeed while
// unsatisfiable dates such as Feb 30 terminate quickly and return zero time.
const maxSearchYears = 9

var monthNames = map[string]int{
	"jan": 1, "feb": 2, "mar": 3, "apr": 4,
	"may": 5, "jun": 6, "jul": 7, "aug": 8,
	"sep": 9, "oct": 10, "nov": 11, "dec": 12,
}

var dowNames = map[string]int{
	"sun": 0, "mon": 1, "tue": 2, "wed": 3,
	"thu": 4, "fri": 5, "sat": 6,
}

var descriptorAliases = map[string]string{
	"@yearly":   "0 0 1 1 *",
	"@annually": "0 0 1 1 *",
	"@monthly":  "0 0 1 * *",
	"@weekly":   "0 0 * * 0",
	"@daily":    "0 0 * * *",
	"@midnight": "0 0 * * *",
	"@hourly":   "0 * * * *",
}

// Schedule represents a parsed 5-field cron expression or fixed interval.
type Schedule struct {
	raw         string
	every       time.Duration
	minutes     uint64
	hours       uint32
	dom         uint32
	months      uint16
	dow         uint8
	domWildcard bool
	dowWildcard bool
	loc         *time.Location
}

// ParseSchedule parses a standard 5-field cron expression or @-descriptor.
func ParseSchedule(spec string) (*Schedule, error) {
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" {
		return nil, errors.New("cron: empty schedule")
	}
	if strings.HasPrefix(trimmed, "@") {
		return parseDescriptor(trimmed, spec)
	}
	return parseFiveField(trimmed, trimmed, spec)
}

func parseDescriptor(trimmed, rawSpec string) (*Schedule, error) {
	fields := strings.Fields(trimmed)
	desc := strings.ToLower(fields[0])
	if desc == "@every" {
		if len(fields) != 2 {
			return nil, fmt.Errorf("cron: invalid @every schedule %q", rawSpec)
		}
		d, err := time.ParseDuration(fields[1])
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("cron: invalid @every duration %q", fields[1])
		}
		return &Schedule{raw: trimmed, every: d}, nil
	}
	if len(fields) != 1 {
		return nil, fmt.Errorf("cron: unexpected arguments in %q", rawSpec)
	}
	expr, ok := descriptorAliases[desc]
	if !ok {
		return nil, fmt.Errorf("cron: unknown descriptor %q", fields[0])
	}
	return parseFiveField(trimmed, expr, rawSpec)
}

func parseFiveField(raw, expr, origSpec string) (*Schedule, error) {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return nil, fmt.Errorf("cron: expected 5 fields, got %d in %q", len(fields), origSpec)
	}
	minutes, err := parseCronField(fields[0], 0, 59, nil)
	if err != nil {
		return nil, fmt.Errorf("cron: minute field %q: %w", fields[0], err)
	}
	hours, err := parseCronField(fields[1], 0, 23, nil)
	if err != nil {
		return nil, fmt.Errorf("cron: hour field %q: %w", fields[1], err)
	}
	dom, err := parseCronField(fields[2], 1, 31, nil)
	if err != nil {
		return nil, fmt.Errorf("cron: day-of-month field %q: %w", fields[2], err)
	}
	months, err := parseCronField(fields[3], 1, 12, monthNames)
	if err != nil {
		return nil, fmt.Errorf("cron: month field %q: %w", fields[3], err)
	}
	dowMask, err := parseCronField(fields[4], 0, 7, dowNames)
	if err != nil {
		return nil, fmt.Errorf("cron: day-of-week field %q: %w", fields[4], err)
	}
	// Cron accepts both 0 and 7 for Sunday; normalize bit 7 onto bit 0.
	if dowMask&(1<<7) != 0 {
		dowMask = (dowMask | 1) &^ (1 << 7)
	}
	return &Schedule{
		raw:         raw,
		minutes:     minutes,
		hours:       uint32(hours),  //nolint:gosec // G115: parseCronField bounds hours to bits 0..23
		dom:         uint32(dom),    //nolint:gosec // G115: parseCronField bounds day-of-month to bits 1..31
		months:      uint16(months), //nolint:gosec // G115: parseCronField bounds months to bits 1..12
		dow:         uint8(dowMask), //nolint:gosec // G115: parseCronField and Sunday normalization bound dow to bits 0..6
		domWildcard: fields[2] == "*",
		dowWildcard: fields[4] == "*",
	}, nil
}

func parseCronField(field string, minVal, maxVal int, names map[string]int) (uint64, error) {
	var mask uint64
	for part := range strings.SplitSeq(field, ",") {
		if part == "" {
			return 0, errors.New("empty list item")
		}
		base, stepStr, hasSlash := strings.Cut(part, "/")
		step := 1
		if hasSlash {
			if strings.Contains(stepStr, "/") || stepStr == "" {
				return 0, fmt.Errorf("invalid step in %q", part)
			}
			var err error
			step, err = parseDigits(stepStr)
			if err != nil || step <= 0 {
				return 0, fmt.Errorf("step must be > 0 in %q", part)
			}
		}
		var start, end int
		switch {
		case base == "*":
			start, end = minVal, maxVal
		case strings.Contains(base, "-"):
			startStr, endStr, _ := strings.Cut(base, "-")
			if strings.Contains(endStr, "-") || startStr == "" || endStr == "" {
				return 0, fmt.Errorf("invalid range %q", base)
			}
			var err error
			start, err = parseCronValue(startStr, minVal, maxVal, names)
			if err != nil {
				return 0, err
			}
			end, err = parseCronValue(endStr, minVal, maxVal, names)
			if err != nil {
				return 0, err
			}
			if start > end {
				return 0, fmt.Errorf("range start %d > end %d in %q", start, end, base)
			}
		default:
			if hasSlash {
				return 0, fmt.Errorf("step requires '*' or range in %q", part)
			}
			var err error
			start, err = parseCronValue(base, minVal, maxVal, names)
			if err != nil {
				return 0, err
			}
			end = start
		}
		for v := start; v <= end; {
			mask |= uint64(1) << v
			if step > end-v {
				break
			}
			v += step
		}
	}
	return mask, nil
}

func parseCronValue(token string, minVal, maxVal int, names map[string]int) (int, error) {
	if names != nil {
		if v, ok := names[strings.ToLower(token)]; ok {
			return v, nil
		}
	}
	v, err := parseDigits(token)
	if err != nil || v < minVal || v > maxVal {
		return 0, fmt.Errorf("value %q out of range [%d,%d]", token, minVal, maxVal)
	}
	return v, nil
}

func parseDigits(s string) (int, error) {
	if s == "" {
		return 0, errors.New("empty number")
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return 0, fmt.Errorf("invalid integer %q", s)
		}
	}
	return strconv.Atoi(s)
}

// String returns the original schedule specification.
func (s *Schedule) String() string {
	if s == nil {
		return ""
	}
	return s.raw
}

// Every is the interval of an @every schedule, and 0 for any other.
func (s *Schedule) Every() time.Duration {
	if s == nil {
		return 0
	}
	return s.every
}

// Location is the time zone the schedule runs in, or nil when it uses the
// location of the time Next is given.
func (s *Schedule) Location() *time.Location {
	if s == nil {
		return nil
	}
	return s.loc
}

// Next returns the next scheduled activation strictly after after, or the zero
// time if the schedule cannot be satisfied.
func (s *Schedule) Next(after time.Time) time.Time {
	if s == nil {
		return time.Time{}
	}
	if s.every > 0 {
		if s.loc != nil {
			return after.In(s.loc).Add(s.every)
		}
		return after.Add(s.every)
	}
	loc := s.loc
	if loc == nil {
		loc = after.Location()
	}
	// Round(0) strips the monotonic reading so calendar math uses wall-clock time only.
	t := after.In(loc).Round(0)
	// Advance strictly past after to the next whole minute boundary.
	subMin := time.Duration(t.Second())*time.Second + time.Duration(t.Nanosecond())
	t = t.Add(time.Minute - subMin)
	if sec := t.Second(); sec != 0 {
		t = t.Add(time.Duration(60-sec) * time.Second)
	}
	limit := after.In(loc).AddDate(maxSearchYears, 0, 0)
	for !t.After(limit) {
		year, month, day := t.Date()
		m := int(month)
		if s.months&(1<<m) == 0 {
			nextMonth := time.Date(year, month+1, 1, 0, 0, 0, 0, loc)
			// Keep a 24h margin before month end so midnight DST transitions are never skipped.
			if safe := nextMonth.Add(-24 * time.Hour); safe.After(t) && int(safe.Month()) == m {
				t = safe
				continue
			}
			t = advanceDay(t, year, month, day, loc)
			continue
		}
		if !s.matchDay(day, int(t.Weekday())) {
			t = advanceDay(t, year, month, day, loc)
			continue
		}
		hour, min, _ := t.Clock()
		step := s.minutesUntilMatch(hour, min)
		if step == 0 {
			return t
		}
		next := t.Add(time.Duration(step) * time.Minute)
		// Wall-clock jumps are safe only within one UTC offset. Recheck the
		// clock at the transition so repeated and skipped hours are observed.
		if _, end := t.ZoneBounds(); end.After(t) && !end.After(next) {
			next = end
			if sec := next.Second(); sec != 0 {
				next = next.Add(time.Duration(60-sec) * time.Second)
			}
		}
		t = next
	}
	return time.Time{}
}

// minutesUntilMatch stops at midnight so Next can check the new date.
func (s *Schedule) minutesUntilMatch(hour, min int) int {
	if remaining := s.minutes >> min; s.hours&(1<<hour) != 0 && remaining != 0 {
		return bits.TrailingZeros64(remaining)
	}
	later := s.hours >> (hour + 1)
	if later == 0 {
		return (24-hour)*60 - min
	}
	return (1+bits.TrailingZeros32(later))*60 - min + bits.TrailingZeros64(s.minutes)
}

func (s *Schedule) matchDay(day, weekday int) bool {
	domMatch := s.dom&(uint32(1)<<day) != 0
	dowMatch := s.dow&(uint8(1)<<weekday) != 0
	if s.domWildcard || s.dowWildcard {
		return domMatch && dowMatch
	}
	return domMatch || dowMatch
}

func advanceDay(t time.Time, year int, month time.Month, day int, loc *time.Location) time.Time {
	cand := time.Date(year, month, day+1, 0, 0, 0, 0, loc)
	hour, min, _ := t.Clock()
	expected := time.Duration(24*60-(hour*60+min)) * time.Minute
	_, offT := t.Zone()
	_, offC := cand.Zone()
	if cand.After(t) && cand.Hour() == 0 && cand.Minute() == 0 && offT == offC && cand.Sub(t) == expected {
		return cand
	}
	if safe := cand.Add(-4 * time.Hour); safe.After(t) && safe.Year() == year && safe.Month() == month && safe.Day() == day {
		return safe
	}
	return t.Add(time.Minute)
}
