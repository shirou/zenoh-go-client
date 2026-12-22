package zenohext

import "github.com/shirou/zenoh-go-client/zenoh"

// SessionExt gives access to this package's functions on a session. Obtain
// one with Ext.
type SessionExt struct {
	session *zenoh.Session
}

// Ext returns the extension of the given session.
func Ext(session *zenoh.Session) *SessionExt { return &SessionExt{session: session} }
