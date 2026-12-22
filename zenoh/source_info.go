package zenoh

import (
	"fmt"

	"github.com/shirou/zenoh-go-client/internal/wire"
)

// EntityGlobalId names one entity (publisher, subscriber, ...) in the whole
// zenoh network: the session it belongs to, and its number there.
type EntityGlobalId struct {
	zid Id
	eid uint32
}

// NewEntityGlobalId returns the id of entity eid of session zid.
func NewEntityGlobalId(zid Id, eid uint32) EntityGlobalId {
	return EntityGlobalId{zid: zid, eid: eid}
}

// ZId returns the ZenohID of the entity's session.
func (e EntityGlobalId) ZId() Id { return e.zid }

// EntityId returns the entity's number in its session.
func (e EntityGlobalId) EntityId() uint32 { return e.eid }

// Equal reports whether both ids name the same entity.
func (e EntityGlobalId) Equal(other EntityGlobalId) bool {
	return e.eid == other.eid && e.zid.Equal(other.zid)
}

// String returns the id as "<zid>/<eid>".
func (e EntityGlobalId) String() string { return fmt.Sprintf("%s/%d", e.zid, e.eid) }

// SourceInfo says which entity issued a sample or query, and where it
// stands in the sequence that entity issues. It is optional metadata that
// the issuer sets; zenoh passes it on without interpreting it.
type SourceInfo struct {
	id EntityGlobalId
	sn uint32
}

// NewSourceInfo returns the SourceInfo of message sn of entity id.
func NewSourceInfo(id EntityGlobalId, sn uint32) SourceInfo { return SourceInfo{id: id, sn: sn} }

// Id returns the issuing entity.
func (s SourceInfo) Id() EntityGlobalId { return s.id }

// Sn returns the sequence number.
func (s SourceInfo) Sn() uint32 { return s.sn }

func (s SourceInfo) toWire() wire.SourceInfo {
	return wire.SourceInfo{ZID: s.id.zid.ToWireID(), EID: s.id.eid, SN: s.sn}
}

// sourceInfoFromWire copies what w aliases. ok is false for a nil w.
func sourceInfoFromWire(w *wire.SourceInfo) (s SourceInfo, ok bool) {
	if w == nil {
		return SourceInfo{}, false
	}
	return NewSourceInfo(NewEntityGlobalId(IdFromWireID(w.ZID), w.EID), w.SN), true
}
