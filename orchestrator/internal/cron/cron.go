// Package cron parses standard 5-field cron expressions (UTC) and computes
// the next fire time. Supports *, lists (1,2), ranges (1-5), steps (*/5, 1-30/2)
// and the shortcuts @hourly, @daily, @weekly, @monthly.
package cron

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Schedule is a parsed cron expression.
type Schedule struct {
	min, hour, dom, month, dow uint64
	domStar, dowStar           bool
}

var shortcuts = map[string]string{
	"@hourly": "0 * * * *", "@daily": "0 0 * * *", "@midnight": "0 0 * * *",
	"@weekly": "0 0 * * 0", "@monthly": "0 0 1 * *", "@yearly": "0 0 1 1 *",
}

// Parse parses a cron expression.
func Parse(expr string) (*Schedule, error) {
	expr = strings.TrimSpace(expr)
	if s, ok := shortcuts[expr]; ok {
		expr = s
	}
	f := strings.Fields(expr)
	if len(f) != 5 {
		return nil, fmt.Errorf("cron: expected 5 fields, got %d", len(f))
	}
	var s Schedule
	var err error
	if s.min, err = field(f[0], 0, 59); err != nil {
		return nil, err
	}
	if s.hour, err = field(f[1], 0, 23); err != nil {
		return nil, err
	}
	if s.dom, err = field(f[2], 1, 31); err != nil {
		return nil, err
	}
	if s.month, err = field(f[3], 1, 12); err != nil {
		return nil, err
	}
	if s.dow, err = field(f[4], 0, 7); err != nil {
		return nil, err
	}
	if s.dow&(1<<7) != 0 { // 7 == Sunday
		s.dow |= 1
	}
	s.domStar, s.dowStar = f[2] == "*", f[4] == "*"
	return &s, nil
}

func field(f string, lo, hi int) (uint64, error) {
	var bits uint64
	for _, part := range strings.Split(f, ",") {
		step := 1
		if i := strings.Index(part, "/"); i >= 0 {
			n, err := strconv.Atoi(part[i+1:])
			if err != nil || n <= 0 {
				return 0, fmt.Errorf("cron: bad step %q", part)
			}
			step, part = n, part[:i]
		}
		a, b := lo, hi
		if part != "*" {
			if i := strings.Index(part, "-"); i >= 0 {
				var e1, e2 error
				a, e1 = strconv.Atoi(part[:i])
				b, e2 = strconv.Atoi(part[i+1:])
				if e1 != nil || e2 != nil {
					return 0, fmt.Errorf("cron: bad range %q", part)
				}
			} else {
				n, err := strconv.Atoi(part)
				if err != nil {
					return 0, fmt.Errorf("cron: bad value %q", part)
				}
				a, b = n, n
				if step > 1 {
					b = hi
				}
			}
		}
		if a < lo || b > hi || a > b {
			return 0, fmt.Errorf("cron: %q out of range %d-%d", part, lo, hi)
		}
		for v := a; v <= b; v += step {
			bits |= 1 << uint(v)
		}
	}
	return bits, nil
}

func has(bits uint64, v int) bool { return bits&(1<<uint(v)) != 0 }

func (s *Schedule) dayMatches(t time.Time) bool {
	d, w := has(s.dom, t.Day()), has(s.dow, int(t.Weekday()))
	if s.domStar || s.dowStar {
		return d && w
	}
	return d || w // standard cron: either matches when both are restricted
}

// Next returns the first fire time strictly after t (UTC, minute precision).
func (s *Schedule) Next(t time.Time) time.Time {
	t = t.UTC().Truncate(time.Minute).Add(time.Minute)
	limit := t.AddDate(5, 0, 0)
	for t.Before(limit) {
		if !has(s.month, int(t.Month())) {
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, time.UTC)
			continue
		}
		if !s.dayMatches(t) {
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, time.UTC)
			continue
		}
		if !has(s.hour, t.Hour()) {
			t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, time.UTC)
			continue
		}
		if !has(s.min, t.Minute()) {
			t = t.Add(time.Minute)
			continue
		}
		return t
	}
	return time.Time{}
}
