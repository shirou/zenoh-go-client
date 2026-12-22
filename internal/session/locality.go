package session

// Locality restricts traffic to entities of this session, or to those of
// other sessions. The values match zenoh.Locality.
type Locality uint8

const (
	LocalityAny Locality = iota
	LocalitySessionLocal
	LocalityRemote
)

// Accepts reports whether an entity with this allowed origin takes traffic
// that this session issued (local) or that came in on a transport.
func (l Locality) Accepts(local bool) bool {
	return l == LocalityAny || (l == LocalitySessionLocal) == local
}
