package zenohext

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Sequence numbers wrap around: of two, the later one is at most half the
// number space ahead of the other.

// snCompare orders two sequence numbers.
func snCompare(a, b uint32) int {
	switch d := a - b; {
	case d == 0:
		return 0
	case d <= 1<<31-1:
		return 1
	default:
		return -1
	}
}

// snRange is a range of sequence numbers. A nil bound is open.
type snRange struct{ first, last *uint32 }

// parseSNRange reads "<first>..<last>" or a single number. A bound that is
// not a number is open, as in zenoh-ext.
func parseSNRange(s string) snRange {
	bound := func(s string) *uint32 {
		n, err := strconv.ParseUint(s, 10, 32)
		if err != nil {
			return nil
		}
		sn := uint32(n)
		return &sn
	}
	first, last, isRange := strings.Cut(s, "..")
	r := snRange{first: bound(first)}
	if isRange {
		r.last = bound(last)
	} else {
		r.last = r.first
	}
	return r
}

func (r snRange) String() string {
	var b strings.Builder
	if r.first != nil {
		fmt.Fprint(&b, *r.first)
	}
	b.WriteString("..")
	if r.last != nil {
		fmt.Fprint(&b, *r.last)
	}
	return b.String()
}

func (r snRange) isOpen() bool { return r.first == nil && r.last == nil }

func (r snRange) contains(sn uint32) bool {
	return (r.first == nil || snCompare(sn, *r.first) >= 0) &&
		(r.last == nil || snCompare(sn, *r.last) <= 0)
}

// timeBound is one end of a timeRange; the zero value is open.
type timeBound struct {
	at        time.Time
	set       bool
	exclusive bool
}

// timeRange is a resolved zenoh time range.
type timeRange struct{ start, end timeBound }

func (r timeRange) contains(t time.Time) bool {
	if r.start.set && (t.Before(r.start.at) || r.start.exclusive && t.Equal(r.start.at)) {
		return false
	}
	return !r.end.set || t.Before(r.end.at) || !r.end.exclusive && t.Equal(r.end.at)
}

// sinceRange returns the text of the range that covers the last d.
func sinceRange(d time.Duration) string {
	return "[now(-" + strconv.FormatFloat(d.Seconds(), 'f', -1, 64) + "s)..]"
}

// parseTimeRange reads a time range of zenoh's selectors, relative to now:
// "[start..end]" or "[start;duration]", where "]" in front and "[" at the
// end exclude the bound. A time is an RFC 3339 timestamp or "now(<offset>)",
// and an empty one leaves that end open.
func parseTimeRange(s string, now time.Time) (timeRange, error) {
	bad := func() (timeRange, error) { return timeRange{}, fmt.Errorf("zenohext: invalid time range %q", s) }
	if len(s) < 4 {
		return bad()
	}
	first, last, inner := s[0], s[len(s)-1], s[1:len(s)-1]
	if first != '[' && first != ']' || last != '[' && last != ']' {
		return bad()
	}
	var r timeRange
	var err error
	if start, end, ok := strings.Cut(inner, ".."); ok {
		if r.start, err = parseTimeBound(start, now); err != nil {
			return bad()
		}
		if r.end, err = parseTimeBound(end, now); err != nil {
			return bad()
		}
	} else {
		start, dur, ok := strings.Cut(inner, ";")
		if !ok {
			return bad()
		}
		if r.start, err = parseTimeBound(start, now); err != nil || !r.start.set {
			return bad()
		}
		d, err := parseTimeOffset(dur)
		if err != nil {
			return bad()
		}
		r.end = timeBound{at: r.start.at.Add(d), set: true}
	}
	r.start.exclusive = first == ']'
	r.end.exclusive = last == '['
	return r, nil
}

func parseTimeBound(s string, now time.Time) (timeBound, error) {
	if s == "" {
		return timeBound{}, nil
	}
	if arg, ok := strings.CutPrefix(s, "now("); ok && strings.HasSuffix(arg, ")") {
		arg = strings.TrimSuffix(arg, ")")
		if arg == "" {
			return timeBound{at: now, set: true}, nil
		}
		d, err := parseTimeOffset(arg)
		return timeBound{at: now.Add(d), set: true}, err
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999"} {
		if t, err := time.Parse(layout, s); err == nil {
			return timeBound{at: t, set: true}, nil
		}
	}
	return timeBound{}, fmt.Errorf("zenohext: invalid time %q", s)
}

// parseTimeOffset reads a number and its unit: u (microseconds), ms, s, m,
// h, d or w. The default unit is the second.
func parseTimeOffset(s string) (time.Duration, error) {
	unit := time.Second
	for _, u := range []struct {
		suffix string
		unit   time.Duration
	}{
		{"ms", time.Millisecond},
		{"u", time.Microsecond},
		{"s", time.Second},
		{"m", time.Minute},
		{"h", time.Hour},
		{"d", 24 * time.Hour},
		{"w", 7 * 24 * time.Hour},
	} {
		if rest, ok := strings.CutSuffix(s, u.suffix); ok {
			s, unit = rest, u.unit
			break
		}
	}
	n, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, fmt.Errorf("zenohext: invalid duration %q", s)
	}
	d := n * float64(unit)
	const limit = float64(1<<63 - 1)
	if !(d > -limit && d < limit) { // also rejects NaN
		return 0, fmt.Errorf("zenohext: duration %q out of range", s)
	}
	return time.Duration(d), nil
}
