package zenoh

import "time"

// TimeStamp is an HLC timestamp: a time in NTP64 format and the ZenohID of
// the node whose clock produced it.
type TimeStamp struct {
	ntp64 uint64
	zid   Id
}

// NewTimeStamp constructs a TimeStamp from its wire fields. Use
// Session.NewTimestamp for the current time.
func NewTimeStamp(ntp64 uint64, zid Id) TimeStamp {
	return TimeStamp{ntp64: ntp64, zid: zid}
}

// Time returns the raw NTP64 time: seconds since the UNIX epoch in the
// upper 32 bits, the fraction of a second in the lower 32.
func (t TimeStamp) Time() uint64 { return t.ntp64 }

// SystemTime returns the time as a time.Time.
func (t TimeStamp) SystemTime() time.Time {
	nanos := (t.ntp64 & 0xFFFF_FFFF) * uint64(time.Second) >> 32
	return time.Unix(int64(t.ntp64>>32), int64(nanos))
}

// Id returns the originating ZenohID.
func (t TimeStamp) Id() Id { return t.zid }

// NewTimestamp returns the current time stamped with the session's
// ZenohID. Timestamps from one session are strictly increasing, even when
// the system clock is set back.
func (s *Session) NewTimestamp() TimeStamp {
	now := ntp64(time.Now())
	for {
		last := s.lastTimestamp.Load()
		next := max(now, last+1)
		if s.lastTimestamp.CompareAndSwap(last, next) {
			return TimeStamp{ntp64: next, zid: s.zid}
		}
	}
}

func ntp64(t time.Time) uint64 {
	return uint64(t.Unix())<<32 | uint64(t.Nanosecond())<<32/uint64(time.Second)
}
