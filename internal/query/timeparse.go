package query

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/daropotter/index-watcher/internal/config"
)

// timeSpan is a parsed time literal: the instant it denotes and, for
// literals with limited precision (a date, a minute, a second), the end of
// the period it covers (exclusive). For exact instants End == Start.
type timeSpan struct {
	Start, End time.Time
}

func (s timeSpan) isPeriod() bool { return s.End.After(s.Start) }

var absLayouts = []struct {
	layout string
	unit   time.Duration // 0 = calendar day
}{
	{"2006-01-02", 0},
	{"2006-01-02T15:04", time.Minute},
	{"2006-01-02 15:04", time.Minute},
	{"2006-01-02T15:04:05", time.Second},
	{"2006-01-02 15:04:05", time.Second},
}

// ParseTime parses a time literal: absolute dates and times
// (2026-01-01, 2026-01-01T12:00, 2026-01-01 12:00:00, RFC 3339), the
// keywords now, today and yesterday, relative durations (7d, -7d, 2h, 30m:
// that long ago) and @unix seconds. Absolute values without a zone are in
// loc (nil = time.Local). For literals covering a period (a date) the start
// of the period is returned.
func ParseTime(s string, now time.Time, loc *time.Location) (time.Time, error) {
	sp, err := parseTimeSpan(s, now, loc)
	if err != nil {
		return time.Time{}, err
	}
	return sp.Start, nil
}

// TimeRange parses a time literal like ParseTime and also returns the end
// of the period it covers (exclusive): the next day for a date, the next
// minute for 2026-01-01T12:00. For exact instants (now, relative values
// such as 7d, fractional seconds) end equals start.
func TimeRange(s string, now time.Time, loc *time.Location) (start, end time.Time, err error) {
	sp, err := parseTimeSpan(s, now, loc)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	return sp.Start, sp.End, nil
}

func startOfDay(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, t.Location())
}

func parseTimeSpan(s string, now time.Time, loc *time.Location) (timeSpan, error) {
	if loc == nil {
		loc = time.Local
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.In(loc)
	in := strings.TrimSpace(s)
	if in == "" {
		return timeSpan{}, fmt.Errorf("empty time")
	}
	switch strings.ToLower(in) {
	case "now":
		return timeSpan{now, now}, nil
	case "today":
		d := startOfDay(now)
		return timeSpan{d, d.AddDate(0, 0, 1)}, nil
	case "yesterday":
		d := startOfDay(now).AddDate(0, 0, -1)
		return timeSpan{d, d.AddDate(0, 0, 1)}, nil
	case "tomorrow":
		d := startOfDay(now).AddDate(0, 0, 1)
		return timeSpan{d, d.AddDate(0, 0, 1)}, nil
	}
	if in[0] == '@' {
		f, err := strconv.ParseFloat(in[1:], 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || math.Abs(f) > 1e11 {
			return timeSpan{}, fmt.Errorf("invalid unix time %q", s)
		}
		if f == math.Trunc(f) && !strings.Contains(in, ".") {
			t := time.Unix(int64(f), 0).In(loc)
			return timeSpan{t, t.Add(time.Second)}, nil
		}
		sec, frac := math.Modf(f)
		t := time.Unix(int64(sec), int64(math.Round(frac*1e9))).In(loc)
		return timeSpan{t, t}, nil
	}
	for _, l := range absLayouts {
		if t, err := time.ParseInLocation(l.layout, in, loc); err == nil {
			if l.unit == 0 {
				return timeSpan{t, t.AddDate(0, 0, 1)}, nil
			}
			if strings.Contains(in, ".") {
				// time.Parse accepts fractional seconds the layout does
				// not mention; such a literal is an exact instant.
				return timeSpan{t, t}, nil
			}
			return timeSpan{t, t.Add(l.unit)}, nil
		}
	}
	// Fractional seconds without a zone: exact instant.
	for _, l := range []string{"2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999"} {
		if t, err := time.ParseInLocation(l, in, loc); err == nil {
			return timeSpan{t, t}, nil
		}
	}
	if t, err := time.Parse(time.RFC3339Nano, in); err == nil {
		if strings.Contains(in, ".") {
			return timeSpan{t, t}, nil
		}
		return timeSpan{t, t.Add(time.Second)}, nil
	}
	if t, err := time.Parse("2006-01-02 15:04:05Z07:00", in); err == nil {
		return timeSpan{t, t.Add(time.Second)}, nil
	}
	// Relative: "7d", "-7d", "2h30m" = that long ago.
	rel := strings.TrimPrefix(in, "-")
	if rel != "" && rel[0] >= '0' && rel[0] <= '9' && rel[len(rel)-1] > '9' {
		d, err := config.ParseDuration(rel)
		if err == nil {
			t := now.Add(-d.D())
			return timeSpan{t, t}, nil
		}
	}
	return timeSpan{}, fmt.Errorf("invalid time %q (examples: 2026-01-01, 2026-01-01T12:00, RFC 3339, now, today, yesterday, 7d, @1735689600)", s)
}
