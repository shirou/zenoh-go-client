package zenoh

import (
	"bytes"
	"fmt"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// InterceptionPoint is a place on a message's way where it can be
// timestamped.
type InterceptionPoint uint8

const (
	// InterceptionPointSend is where the publishing, querying or replying
	// application sends the message.
	InterceptionPointSend = InterceptionPoint(wire.InterceptionSend)
	// InterceptionPointRoute is each node that forwards the message. A
	// router can add several records for one message.
	InterceptionPointRoute = InterceptionPoint(wire.InterceptionRoute)
	// InterceptionPointReceive is where the message reaches the session of
	// the receiving application, before it waits for a handler.
	InterceptionPointReceive = InterceptionPoint(wire.InterceptionReceive)
)

func (p InterceptionPoint) String() string {
	switch p {
	case InterceptionPointSend:
		return "Send"
	case InterceptionPointRoute:
		return "Route"
	case InterceptionPointReceive:
		return "Receive"
	default:
		return fmt.Sprintf("InterceptionPoint(%d)", uint8(p))
	}
}

// TimestampInstrumentation selects the points where a message is
// timestamped, to measure where its latency comes from. The zero value
// selects none, and the message then carries no TimestampStack.
//
// The nodes on the way must support it, as those of zenoh 1.10 do; an older
// router delivers the message without its TimestampStack. The times of
// different nodes compare only as well as their clocks agree. zenoh marks
// this API as unstable, so it may change.
type TimestampInstrumentation struct {
	Send    bool
	Route   bool
	Receive bool
}

func (i TimestampInstrumentation) points() byte {
	var p byte
	if i.Send {
		p |= wire.InterceptionSend
	}
	if i.Route {
		p |= wire.InterceptionRoute
	}
	if i.Receive {
		p |= wire.InterceptionReceive
	}
	return p
}

// TimestampStack holds the times at which a message passed the points its
// TimestampInstrumentation selected. That of a reply starts with the records
// of its query, so it covers the whole round trip.
type TimestampStack struct {
	raw wire.TimestampStack
}

// Instrumentation returns the points the sender selected.
func (s TimestampStack) Instrumentation() TimestampInstrumentation {
	return TimestampInstrumentation{
		Send:    s.raw.Points&wire.InterceptionSend != 0,
		Route:   s.raw.Points&wire.InterceptionRoute != 0,
		Receive: s.raw.Points&wire.InterceptionReceive != 0,
	}
}

// Records returns the timestamps in the order they were taken. Those this
// client cannot interpret are left out.
func (s TimestampStack) Records() []TimestampStackRecord {
	out := make([]TimestampStackRecord, 0, len(s.raw.Records))
	for _, r := range s.raw.Records {
		rec := TimestampStackRecord{point: InterceptionPoint(r.Point), isCustom: r.Custom}
		switch rec.point {
		case InterceptionPointSend, InterceptionPointRoute, InterceptionPointReceive:
		default:
			continue
		}
		if r.Custom {
			rec.custom = bytes.Clone(r.Timestamp)
		} else {
			ts, err := wire.DecodeTimestamp(codec.NewReader(r.Timestamp))
			if err != nil {
				continue
			}
			rec.ts = NewTimeStamp(ts.NTP64, IdFromWireID(ts.ZID))
		}
		out = append(out, rec)
	}
	return out
}

// TimestampStackRecord is one timestamp of a TimestampStack.
type TimestampStackRecord struct {
	point    InterceptionPoint
	ts       TimeStamp
	custom   []byte
	isCustom bool
}

// Point returns where the timestamp was taken.
func (r TimestampStackRecord) Point() InterceptionPoint { return r.point }

// TimeStamp returns the time, whose Id is the node that took it. The bool
// is false for a custom timestamp.
func (r TimestampStackRecord) TimeStamp() (TimeStamp, bool) { return r.ts, !r.isCustom }

// Custom returns what the Config.TimestampCallback of the node that took
// the timestamp returned. The bool is false for an ordinary timestamp.
func (r TimestampStackRecord) Custom() ([]byte, bool) { return r.custom, r.isCustom }

// TimestampContext tells a Config.TimestampCallback about its session.
type TimestampContext struct {
	ZId  Id
	Mode SessionMode
}

// stamp is the clock of the session's timestamp records.
func (s *Session) stamp() (ts []byte, custom bool) {
	if cb := s.cfg.TimestampCallback; cb != nil {
		// A panic would end the link's reader.
		callSafe(func(c TimestampContext) { ts = bytes.Clone(cb(c)) }, TimestampContext{ZId: s.zid, Mode: s.cfg.Mode})
		return ts, true
	}
	w := codec.NewWriter(32)
	if err := timestampToWire(s.NewTimestamp(), true).EncodeTo(w); err != nil {
		return nil, false
	}
	return w.Bytes(), false
}

// newTimestampStack returns the stack of a message being sent, or nil when
// i selects no point.
func (s *Session) newTimestampStack(i TimestampInstrumentation) *wire.TimestampStack {
	p := i.points()
	if p == 0 {
		return nil
	}
	return s.inner.Stamp(&wire.TimestampStack{Points: p}, wire.InterceptionSend)
}

func timestampStackFromWire(s *wire.TimestampStack) (TimestampStack, bool) {
	if s == nil {
		return TimestampStack{}, false
	}
	return TimestampStack{raw: *s}, true
}
