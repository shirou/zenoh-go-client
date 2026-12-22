package session

import "sync/atomic"

// idAllocators holds the per-session entity ID allocators described in
// docs/internal-design.md §7. All are monotonically increasing 32-bit and
// start at 1 for debug friendliness. Entities (subscribers, queryables,
// tokens, and the INTERESTs that stand for publishers and queriers) share
// one, so that an id names one entity of the session in SourceInfo. ExprIds are not here: they are reused
// once released, see AcquireLocalAlias.
type idAllocators struct {
	nextEntityID  atomic.Uint32
	nextRequestID atomic.Uint32
}

// AllocSubsID returns the next D_SUBSCRIBER entity ID.
func (a *idAllocators) AllocSubsID() uint32 { return a.nextEntityID.Add(1) }

// AllocQblsID returns the next D_QUERYABLE entity ID.
func (a *idAllocators) AllocQblsID() uint32 { return a.nextEntityID.Add(1) }

// AllocTokenID returns the next D_TOKEN entity ID.
func (a *idAllocators) AllocTokenID() uint32 { return a.nextEntityID.Add(1) }

// AllocRequestID returns the next REQUEST correlation ID (starts at 1).
func (a *idAllocators) AllocRequestID() uint32 { return a.nextRequestID.Add(1) }

// AllocInterestID returns the next INTEREST ID.
func (a *idAllocators) AllocInterestID() uint32 { return a.nextEntityID.Add(1) }
