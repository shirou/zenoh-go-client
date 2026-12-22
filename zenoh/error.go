package zenoh

import "fmt"

// ZError is the error type returned by zenoh operations.
//
// Code uses these ranges:
//   - positive values are reserved for zenoh-go compatible application errors
//   - negative values are this package's sentinels (see the vars below)
//   - -200 and below are internal decode / wire integrity errors
//
// Each sentinel has a distinct Code so [errors.Is] can discriminate them.
type ZError struct {
	Code int
	Msg  string
}

func (e ZError) Error() string {
	return fmt.Sprintf("zenoh error [%d]: %s", e.Code, e.Msg)
}

// Is enables errors.Is(err, ErrX) by comparing Code. Each sentinel uses a
// distinct Code value so that different sentinels do not alias each other.
func (e ZError) Is(target error) bool {
	t, ok := target.(ZError)
	if !ok {
		return false
	}
	return e.Code == t.Code
}

var (
	ErrAlreadyDropped   = ZError{Code: -2, Msg: "entity already dropped"}
	ErrConnectionLost   = ZError{Code: -3, Msg: "connection lost"}
	ErrSessionClosed    = ZError{Code: -6, Msg: "session is closed"}
	ErrInvalidKeyExpr   = ZError{Code: -7, Msg: "invalid or zero-value KeyExpr"}
	ErrSessionNotReady  = ZError{Code: -10, Msg: "session not ready"}
	ErrInvalidPriority  = ZError{Code: -11, Msg: "priority out of range"}
	ErrReplyKeyMismatch = ZError{Code: -12, Msg: "reply key does not intersect the query's key expression"}
)
