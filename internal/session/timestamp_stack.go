package session

import "github.com/shirou/zenoh-go-client/internal/wire"

// StampFunc returns the current time as a TimestampStack record holds it:
// an encoded wire.Timestamp, or bytes in the application's own format when
// custom is set. Without bytes no record is added.
type StampFunc func() (ts []byte, custom bool)

// WithStampFunc sets the clock of the records added to TimestampStacks. A
// session without one adds none.
func WithStampFunc(f StampFunc) Option {
	return func(s *Session) { s.stampFunc = f }
}

// Stamp returns stack with a record of the current time at point, one of
// the wire.Interception constants. It returns stack as it is when there is
// nothing to add: stack is nil, full or does not select the point, or there
// is no time to record.
func (s *Session) Stamp(stack *wire.TimestampStack, point byte) *wire.TimestampStack {
	if stack == nil || stack.Points&point == 0 || s.stampFunc == nil ||
		len(stack.Records) >= wire.MaxTimestampStackRecords {
		return stack
	}
	ts, custom := s.stampFunc()
	if len(ts) == 0 {
		return stack
	}
	return stack.With(wire.TimestampRecord{Point: point, Custom: custom, Timestamp: ts})
}
