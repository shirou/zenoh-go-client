package session

// localResponder stands for this session's own queryables where a Get
// keeps track of who still has to answer.
var localResponder = new(Runtime)

// responderSet tracks who still owes the final of a request that was sent
// on several links. It goes by link and not by node: a node that connects
// again answers on the new link only what was sent there. The caller
// synchronizes access.
type responderSet struct {
	// pending is meaningful once armed is set, which happens after the
	// request was sent; finished collects the finals that came before.
	pending  map[*Runtime]struct{}
	finished map[*Runtime]struct{}
	armed    bool
}

// arm records which links the request was sent on. It reports whether none
// of them owes a final. A link that is closed by now owes none: finish may
// have been called for it before the request was even registered.
func (r *responderSet) arm(responders []*Runtime) (done bool) {
	r.armed = true
	r.pending = make(map[*Runtime]struct{}, len(responders))
	for _, rt := range responders {
		if _, ok := r.finished[rt]; !ok && !rt.linkIsClosed() {
			r.pending[rt] = struct{}{}
		}
	}
	return len(r.pending) == 0
}

// finish records that no more answers come on a link. It reports whether
// no other link owes a final.
func (r *responderSet) finish(rt *Runtime) (done bool) {
	if !r.armed {
		if r.finished == nil {
			r.finished = make(map[*Runtime]struct{})
		}
		r.finished[rt] = struct{}{}
		return false
	}
	delete(r.pending, rt)
	return len(r.pending) == 0
}

func (rt *Runtime) linkIsClosed() bool {
	select {
	case <-rt.LinkClosed:
		return true
	default:
		return false
	}
}
