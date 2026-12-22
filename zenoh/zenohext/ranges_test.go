package zenohext

import (
	"math"
	"testing"
	"time"
)

func TestSNRange(t *testing.T) {
	const top = math.MaxUint32
	for _, tc := range []struct {
		text    string
		in, out []uint32
	}{
		{"..", []uint32{0, 5, top}, nil},
		{"5..", []uint32{5, 6}, []uint32{4}},
		{"..5", []uint32{5, 0}, []uint32{6}},
		{"5..7", []uint32{5, 6, 7}, []uint32{4, 8}},
		{"5", []uint32{5}, []uint32{4, 6}},
		{"4294967295..1", []uint32{top, 0, 1}, []uint32{top - 1, 2}},
		{"x..y", []uint32{0, 5}, nil},
	} {
		r := parseSNRange(tc.text)
		for _, sn := range tc.in {
			if !r.contains(sn) {
				t.Errorf("%q does not contain %d", tc.text, sn)
			}
		}
		for _, sn := range tc.out {
			if r.contains(sn) {
				t.Errorf("%q contains %d", tc.text, sn)
			}
		}
	}
	for _, s := range []string{"..", "5..", "..5", "5..7"} {
		if got := parseSNRange(s).String(); got != s {
			t.Errorf("parseSNRange(%q).String() = %q", s, got)
		}
	}
}

func TestTimeRange(t *testing.T) {
	now := time.Date(2024, 5, 6, 7, 8, 9, 0, time.UTC)
	for _, tc := range []struct {
		text    string
		in, out []time.Duration // relative to now
	}{
		{"[..]", []time.Duration{-time.Hour, 0, time.Hour}, nil},
		{"[now(-2s)..]", []time.Duration{-2 * time.Second, 0}, []time.Duration{-3 * time.Second}},
		{"]now(-2s)..now()[", []time.Duration{-time.Second}, []time.Duration{-2 * time.Second, 0}},
		{"[now(-1.5m);1m]", []time.Duration{-90 * time.Second, -30 * time.Second}, []time.Duration{-91 * time.Second, -29 * time.Second}},
		{"[..2024-05-06T07:08:09Z]", []time.Duration{0, -time.Hour}, []time.Duration{1}},
		{sinceRange(1500 * time.Millisecond), []time.Duration{-1500 * time.Millisecond}, []time.Duration{-1501 * time.Millisecond}},
		{"[now(-100ms)..now(3)]", []time.Duration{-100 * time.Millisecond, 3 * time.Second}, []time.Duration{-101 * time.Millisecond}},
	} {
		r, err := parseTimeRange(tc.text, now)
		if err != nil {
			t.Error(err)
			continue
		}
		for _, d := range tc.in {
			if !r.contains(now.Add(d)) {
				t.Errorf("%q does not contain now%+v", tc.text, d)
			}
		}
		for _, d := range tc.out {
			if r.contains(now.Add(d)) {
				t.Errorf("%q contains now%+v", tc.text, d)
			}
		}
	}
	for _, s := range []string{"", "[]", "now()..now()", "[now(..]", "[x..]", "[;1s]", "[now();1y]", "[now(NaNs)..]", "[now(1e300w)..]", "[now()]"} {
		if r, err := parseTimeRange(s, now); err == nil {
			t.Errorf("parseTimeRange(%q) = %+v, want an error", s, r)
		}
	}
}

func TestParsePublisherKey(t *testing.T) {
	for _, tc := range []struct {
		key      string
		ok       bool
		eid      uint32
		numbered bool
	}{
		{"a/b/@adv/pub/ab12/7/_", true, 7, true},
		{"a/@adv/pub/ab12/uhlc/x/y", true, 0, false},
		{"@adv/pub/ab12/7", true, 7, true},
		{"a/@adv/sub/ab12/7/_", false, 0, false},
		{"a/@adv/pub/xyz/7/_", false, 0, false},
		{"a/@adv/pub/ab12/4294967296/_", false, 0, false},
		{"a/@adv/pub/ab12", false, 0, false},
		{"a/b", false, 0, false},
	} {
		got, ok := parsePublisherKey(mustKeyExpr(t, tc.key))
		if ok != tc.ok || ok && (got.id.ZId().String() != "ab12" || got.id.EntityId() != tc.eid || got.numbered != tc.numbered) {
			t.Errorf("parsePublisherKey(%q) = %+v, %v", tc.key, got, ok)
		}
	}
}

func TestHeartbeatPayload(t *testing.T) {
	b := encodeHeartbeat(0x01020304)
	if got := b.Bytes(); string(got) != "\x04\x03\x02\x01" {
		t.Errorf("payload = % x, want little-endian", got)
	}
	if sn, ok := decodeHeartbeat(b); !ok || sn != 0x01020304 {
		t.Errorf("decoded %#x, %v", sn, ok)
	}
}
