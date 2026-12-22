package zenoh

import (
	"fmt"

	"github.com/shirou/zenoh-go-client/internal/session"
)

// Locality restricts where messages go to, or where they may come from,
// relative to the session. The zero value does not restrict anything.
type Locality uint8

const (
	LocalityAny          = Locality(session.LocalityAny)          // this session and all others
	LocalitySessionLocal = Locality(session.LocalitySessionLocal) // only this session
	LocalityRemote       = Locality(session.LocalityRemote)       // only other sessions

	LocalityDefault = LocalityAny
)

func (l Locality) String() string {
	switch l {
	case LocalityAny:
		return "Any"
	case LocalitySessionLocal:
		return "SessionLocal"
	case LocalityRemote:
		return "Remote"
	default:
		return fmt.Sprintf("Locality(%d)", uint8(l))
	}
}
