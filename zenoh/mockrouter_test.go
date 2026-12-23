package zenoh

import (
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/session/handshake"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// mockRouter listens on a TCP port, completes the INIT/OPEN handshake as
// a responder, then exposes a loop that reads DECLARE messages, records
// them, and can inject PUSHes back to the client. The accept loop restarts
// after a connection is torn down so reconnect tests can observe multiple
// handshakes in sequence.
type mockRouter struct {
	t          *testing.T
	ln         net.Listener
	connMu     sync.Mutex // guards conn swap between serve and tests
	conn       net.Conn
	declared   chan declaredEntity
	declaredQ  chan declaredEntity
	declaredT  chan declaredEntity
	undeclared chan undeclaredEntity
	interests  chan observedInterest
	requests   chan inboundRequest
	responses  chan inboundResponse
	finals     chan uint32      // request ids of RESPONSE_FINALs; dropped when full
	pushes     chan inboundPush // best-effort: dropped when full
	injectCh   chan []byte      // framed network-msg bytes to send (wrapped in FRAME)
	closed     chan struct{}
	// initAckDelay, when non-zero, stalls each handshake before INIT ACK
	// to model a slow or unresponsive link. Close cuts the stall short.
	initAckDelay atomic.Int64 // time.Duration
	// initSynSeen receives a token each time a handshake has read INIT
	// SYN (best-effort: dropped when full).
	initSynSeen chan struct{}
	stop        chan struct{}
	stopOnce    sync.Once
	// keyLog records, in wire order, each D_KEYEXPR / U_KEYEXPR and how
	// each PUSH / REQUEST names its key (best-effort: dropped when full).
	keyLog chan string
}

// setConn swaps in a freshly-accepted connection.
func (m *mockRouter) setConn(c net.Conn) {
	m.connMu.Lock()
	m.conn = c
	m.connMu.Unlock()
}

// currentConn returns the most recently accepted connection, or nil.
func (m *mockRouter) currentConn() net.Conn {
	m.connMu.Lock()
	defer m.connMu.Unlock()
	return m.conn
}

// declaredEntity is a D_SUBSCRIBER, D_QUERYABLE or D_TOKEN.
type declaredEntity struct {
	id       uint32
	key      string
	complete bool // QueryableInfo Complete bit, set on queryables only
}

type undeclaredEntity struct {
	kind byte // wire.IDUndeclareSubscriber / Queryable / Token
	id   uint32
	key  string
}

type observedInterest struct {
	id     uint32
	final  bool
	mode   wire.InterestMode
	filter wire.InterestFilter
	key    string // empty when unrestricted
}

type inboundRequest struct {
	requestID  uint32
	key        string
	parameters string
	extensions []codec.Extension
	bodyExts   []codec.Extension // QUERY sub-message extensions (owned copy)
}

type inboundResponse struct {
	requestID uint32
	key       string
	payload   []byte
	isErr     bool
	replyExts []codec.Extension // PUT/DEL extensions inside the REPLY (owned copy)
}

type inboundPush struct {
	key   string
	isDel bool
	exts  []codec.Extension // PUT/DEL extensions (owned copy)
}

func newMockRouter(t *testing.T) *mockRouter {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	m := &mockRouter{
		t:           t,
		ln:          ln,
		declared:    make(chan declaredEntity, 8),
		declaredQ:   make(chan declaredEntity, 8),
		declaredT:   make(chan declaredEntity, 8),
		undeclared:  make(chan undeclaredEntity, 8),
		interests:   make(chan observedInterest, 8),
		requests:    make(chan inboundRequest, 8),
		responses:   make(chan inboundResponse, 8),
		finals:      make(chan uint32, 8),
		pushes:      make(chan inboundPush, 16),
		keyLog:      make(chan string, 64),
		injectCh:    make(chan []byte, 8),
		closed:      make(chan struct{}),
		initSynSeen: make(chan struct{}, 8),
		stop:        make(chan struct{}),
	}
	go m.serve()
	return m
}

func (m *mockRouter) Addr() string { return m.ln.Addr().String() }

func (m *mockRouter) logKey(entry string) {
	select {
	case m.keyLog <- entry:
	default:
	}
}

// wireExprString renders a WireExpr as "scope/M/suffix" for keyLog.
func wireExprString(we wire.WireExpr) string {
	m := 0
	if we.Mapping {
		m = 1
	}
	return fmt.Sprintf("%d/%d/%s", we.Scope, m, we.Suffix)
}

func (m *mockRouter) Close() {
	m.stopOnce.Do(func() { close(m.stop) })
	select {
	case <-m.closed:
		return
	default:
	}
	if c := m.currentConn(); c != nil {
		c.Close()
	}
	m.ln.Close()
}

func (m *mockRouter) serve() {
	defer close(m.closed)
	for {
		conn, err := m.ln.Accept()
		if err != nil {
			return
		}
		m.setConn(conn)

		// --- Handshake as responder ---
		if err := m.handshake(conn); err != nil {
			select {
			case <-m.stop:
				// Close aborted the handshake, possibly after the test
				// returned, when t.Logf is no longer allowed.
				conn.Close()
				return
			default:
			}
			m.t.Logf("mockRouter handshake: %v", err)
			conn.Close()
			continue
		}

		m.serveConn(conn)
		conn.Close()
	}
}

// serveConn drives post-handshake traffic for one accepted connection.
// Returns when the peer hangs up so the outer loop can accept a reconnect.
func (m *mockRouter) serveConn(conn net.Conn) {
	buf := make([]byte, codec.MaxBatchSize)
	for {
		select {
		case payload := <-m.injectCh:
			if err := m.sendFrame(conn, payload); err != nil {
				return
			}
		default:
		}

		_ = conn.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
		n, err := codec.ReadStreamBatch(conn, buf)
		if err != nil {
			if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
				continue
			}
			return
		}
		m.processBatch(conn, buf[:n])
	}
}

func (m *mockRouter) handshake(conn net.Conn) error {
	buf := make([]byte, codec.MaxBatchSize)

	// INIT SYN
	n, err := codec.ReadStreamBatch(conn, buf)
	if err != nil {
		return err
	}
	r := codec.NewReader(buf[:n])
	h, _ := r.DecodeHeader()
	initSyn, err := wire.DecodeInit(r, h)
	if err != nil {
		return err
	}

	select {
	case m.initSynSeen <- struct{}{}:
	default:
	}

	// INIT ACK
	if d := time.Duration(m.initAckDelay.Load()); d > 0 {
		select {
		case <-time.After(d):
		case <-m.stop:
			return errors.New("router closed during stalled handshake")
		}
	}
	cookie := make([]byte, 8)
	_, _ = rand.Read(cookie)
	initAck := &wire.Init{
		Ack:         true,
		Version:     wire.ProtoVersion,
		ZID:         wire.ZenohID{Bytes: []byte{0xAB, 0xCD}},
		WhatAmI:     wire.WhatAmIRouter,
		HasSizeInfo: true,
		Resolution:  initSyn.Resolution,
		BatchSize:   initSyn.BatchSize,
		Cookie:      cookie,
	}
	// Echo QoS ext so the client enables QoS lanes.
	for _, e := range initSyn.Extensions {
		if e.Header.ID == wire.ExtIDQoS && e.Header.Encoding == codec.ExtEncUnit {
			initAck.Extensions = append(initAck.Extensions, e)
		}
	}
	w := codec.NewWriter(64)
	if err := initAck.EncodeTo(w); err != nil {
		return err
	}
	if err := codec.EncodeStreamBatch(conn, w.Bytes()); err != nil {
		return err
	}

	// OPEN SYN
	n, err = codec.ReadStreamBatch(conn, buf)
	if err != nil {
		return err
	}
	r = codec.NewReader(buf[:n])
	h, _ = r.DecodeHeader()
	openSyn, err := wire.DecodeOpen(r, h)
	if err != nil {
		return err
	}

	// OPEN ACK
	ourInitialSN := handshake.ComputeInitialSN(
		initAck.ZID.Bytes, initSyn.ZID.Bytes, initAck.Resolution.Bits(wire.FieldFrameSN))
	openAck := &wire.Open{
		Ack:       true,
		Lease:     openSyn.Lease,
		InitialSN: ourInitialSN,
	}
	w2 := codec.NewWriter(32)
	if err := openAck.EncodeTo(w2); err != nil {
		return err
	}
	return codec.EncodeStreamBatch(conn, w2.Bytes())
}

// processBatch walks transport messages in one batch and extracts DECLAREs
// carrying D_SUBSCRIBER.
func (m *mockRouter) processBatch(conn net.Conn, batch []byte) {
	r := codec.NewReader(batch)
	for r.Len() > 0 {
		h, err := r.DecodeHeader()
		if err != nil {
			return
		}
		switch h.ID {
		case wire.IDTransportFrame:
			if _, err := wire.DecodeFrame(r, h); err != nil {
				return
			}
			m.processFrameBody(r.Bytes())
			return
		case wire.IDTransportKeepAlive:
			_, _ = wire.DecodeKeepAlive(r, h)
		case wire.IDTransportClose:
			return
		default:
			return
		}
	}
}

func (m *mockRouter) processFrameBody(body []byte) {
	r := codec.NewReader(body)
	for r.Len() > 0 {
		h, err := r.DecodeHeader()
		if err != nil {
			return
		}
		switch h.ID {
		case wire.IDNetworkDeclare:
			d, err := wire.DecodeDeclare(r, h)
			if err != nil {
				return
			}
			switch body := d.Body.(type) {
			case *wire.DeclareKeyExpr:
				m.logKey(fmt.Sprintf("D_KEYEXPR %d %s", body.ExprID, body.Suffix))
			case *wire.UndeclareKeyExpr:
				m.logKey(fmt.Sprintf("U_KEYEXPR %d", body.ExprID))
			case *wire.DeclareEntity:
				switch body.Kind {
				case wire.IDDeclareSubscriber:
					m.declared <- declaredEntity{id: body.EntityID, key: body.KeyExpr.Suffix}
				case wire.IDDeclareQueryable:
					d := declaredEntity{id: body.EntityID, key: body.KeyExpr.Suffix}
					if ext := codec.FindExt(body.Extensions, wire.QueryableInfoExtID); ext != nil {
						d.complete = ext.Z64&1 != 0
					}
					m.declaredQ <- d
				case wire.IDDeclareToken:
					m.declaredT <- declaredEntity{id: body.EntityID, key: body.KeyExpr.Suffix}
				}
			case *wire.UndeclareEntity:
				m.undeclared <- undeclaredEntity{kind: body.Kind, id: body.EntityID, key: body.WireExpr.Suffix}
			}
		case wire.IDNetworkRequest:
			req, err := wire.DecodeRequest(r, h)
			if err != nil {
				return
			}
			m.logKey("REQUEST " + wireExprString(req.KeyExpr))
			m.requests <- inboundRequest{
				requestID:  req.RequestID,
				key:        req.KeyExpr.Suffix,
				parameters: paramsOf(req.Body),
				extensions: req.Extensions,
				bodyExts:   bodyExtsOf(req.Body),
			}
		case wire.IDNetworkInterest:
			msg, err := wire.DecodeInterest(r, h)
			if err != nil {
				return
			}
			obs := observedInterest{
				id:     msg.InterestID,
				final:  msg.Mode == wire.InterestModeFinal,
				mode:   msg.Mode,
				filter: msg.Filter,
			}
			if msg.KeyExpr != nil {
				obs.key = msg.KeyExpr.Suffix
			}
			m.interests <- obs
		case wire.IDNetworkResponse:
			res, err := wire.DecodeResponse(r, h)
			if err != nil {
				return
			}
			ir := inboundResponse{requestID: res.RequestID, key: res.KeyExpr.Suffix}
			switch body := res.Body.(type) {
			case *wire.ReplyBody:
				switch inner := body.Inner.(type) {
				case *wire.PutBody:
					ir.payload = inner.Payload
					ir.replyExts = wire.CloneExtensions(inner.Extensions)
				case *wire.DelBody:
					ir.replyExts = wire.CloneExtensions(inner.Extensions)
				}
			case *wire.ErrBody:
				ir.isErr = true
				ir.payload = body.Payload
			}
			m.responses <- ir
		case wire.IDNetworkResponseFinal:
			rf, err := wire.DecodeResponseFinal(r, h)
			if err != nil {
				return
			}
			select {
			case m.finals <- rf.RequestID:
			default:
			}
		case wire.IDNetworkPush:
			if push, err := wire.DecodePush(r, h); err == nil {
				m.logKey("PUSH " + wireExprString(push.KeyExpr))
				ip := inboundPush{key: push.KeyExpr.Suffix}
				switch b := push.Body.(type) {
				case *wire.PutBody:
					ip.exts = wire.CloneExtensions(b.Extensions)
				case *wire.DelBody:
					ip.isDel = true
					ip.exts = wire.CloneExtensions(b.Extensions)
				}
				select {
				case m.pushes <- ip:
				default:
				}
			}
			return // PUSH consumes rest of body
		default:
			return
		}
	}
}

func bodyExtsOf(q *wire.QueryBody) []codec.Extension {
	if q == nil {
		return nil
	}
	return wire.CloneExtensions(q.Extensions)
}

func paramsOf(q *wire.QueryBody) string {
	if q == nil {
		return ""
	}
	return q.Parameters
}

// sendFrame wraps a pre-encoded NetworkMessage in a FRAME + stream batch
// and writes it. SeqNum starts at 0 for simplicity (the client's reader
// doesn't verify monotonicity).
func (m *mockRouter) sendFrame(conn net.Conn, networkMsg []byte) error {
	w := codec.NewWriter(len(networkMsg) + 8)
	w.EncodeHeader(codec.Header{
		ID: wire.IDTransportFrame,
		F1: true, // reliable
	})
	w.EncodeZ64(0)
	w.AppendBytes(networkMsg)
	return codec.EncodeStreamBatch(conn, w.Bytes())
}

// injectPush makes the mock router deliver a PUSH/PUT to the client.
func (m *mockRouter) injectPush(t *testing.T, keyExpr, payload string) {
	t.Helper()
	m.inject(t, &wire.Push{
		KeyExpr: wire.WireExpr{Scope: 0, Suffix: keyExpr},
		Body:    &wire.PutBody{Payload: []byte(payload)},
	})
}

// injectRequest simulates a REQUEST arriving from a remote querier.
func (m *mockRouter) injectRequest(t *testing.T, requestID uint32, keyExpr, params string) {
	t.Helper()
	m.inject(t, &wire.Request{
		RequestID: requestID,
		KeyExpr:   wire.WireExpr{Scope: 0, Suffix: keyExpr},
		Body:      &wire.QueryBody{Parameters: params},
	})
}

// injectEntityDeclare emits a D_SUBSCRIBER / D_QUERYABLE / D_TOKEN. When
// interestID != 0 the DECLARE carries it (current-snapshot path);
// otherwise it's the passive fanout path.
func (m *mockRouter) injectEntityDeclare(t *testing.T, kind byte, interestID, entityID uint32, keyExpr string) {
	t.Helper()
	m.inject(t, &wire.Declare{
		InterestID:    interestID,
		HasInterestID: interestID != 0,
		Body: &wire.DeclareEntity{
			Kind:     kind,
			EntityID: entityID,
			KeyExpr:  wire.WireExpr{Scope: 0, Suffix: keyExpr},
		},
	})
}

// injectEntityUndeclare emits a U_SUBSCRIBER / U_QUERYABLE / U_TOKEN.
func (m *mockRouter) injectEntityUndeclare(t *testing.T, kind byte, entityID uint32, keyExpr string) {
	t.Helper()
	m.inject(t, &wire.Declare{
		Body: &wire.UndeclareEntity{
			Kind:     kind,
			EntityID: entityID,
			WireExpr: wire.WireExpr{Scope: 0, Suffix: keyExpr},
		},
	})
}

// injectDeclareFinal signals the end of the snapshot an INTEREST asked for.
func (m *mockRouter) injectDeclareFinal(t *testing.T, interestID uint32) {
	t.Helper()
	m.inject(t, &wire.Declare{
		InterestID:    interestID,
		HasInterestID: true,
		Body:          &wire.DeclareFinal{},
	})
}

// injectReply simulates a RESPONSE with a PUT body. Equivalent to
// injectReplyWithTS(..., 0).
func (m *mockRouter) injectReply(t *testing.T, requestID uint32, keyExpr, payload string) {
	t.Helper()
	m.injectReplyWithTS(t, requestID, keyExpr, payload, 0)
}

// injectReplyWithTS simulates a RESPONSE with a PUT body. ntp64 > 0
// attaches a Timestamp with that value; 0 omits the timestamp entirely
// — consolidation tests that rely on ordering use non-zero values.
func (m *mockRouter) injectReplyWithTS(t *testing.T, requestID uint32, keyExpr, payload string, ntp64 uint64) {
	t.Helper()
	put := &wire.PutBody{Payload: []byte(payload)}
	if ntp64 > 0 {
		put.Timestamp = &wire.Timestamp{NTP64: ntp64, ZID: wire.ZenohID{Bytes: []byte{1, 2}}}
	}
	m.inject(t, &wire.Response{
		RequestID: requestID,
		KeyExpr:   wire.WireExpr{Scope: 0, Suffix: keyExpr},
		Body:      &wire.ReplyBody{Inner: put},
	})
}

// injectResponseFinal signals end-of-replies for a request_id.
func (m *mockRouter) injectResponseFinal(t *testing.T, requestID uint32) {
	t.Helper()
	m.inject(t, &wire.ResponseFinal{RequestID: requestID})
}

func (m *mockRouter) inject(t *testing.T, msg codec.Encoder) {
	t.Helper()
	w := codec.NewWriter(64)
	if err := msg.EncodeTo(w); err != nil {
		t.Fatal(err)
	}
	bs := make([]byte, w.Len())
	copy(bs, w.Bytes())
	select {
	case m.injectCh <- bs:
	case <-time.After(time.Second):
		t.Fatal("inject: router busy")
	}
}

// openMockSession opens a session against a fresh mock router. Each tweak
// adjusts the session's config first. Both are closed when the test ends.
func openMockSession(t *testing.T, tweaks ...func(*Config)) (*mockRouter, *Session) {
	t.Helper()
	router := newMockRouter(t)
	t.Cleanup(router.Close)
	cfg := NewConfig().WithEndpoint("tcp/" + router.Addr())
	for _, tweak := range tweaks {
		tweak(&cfg)
	}
	return router, mustOpen(t, cfg)
}

// fastReconnect makes a session redial a dropped link almost at once.
func fastReconnect(cfg *Config) {
	cfg.ReconnectInitial = 20 * time.Millisecond
	cfg.ReconnectMax = 40 * time.Millisecond
}

// expectDeclared reads the next declaration from one of the router's
// declared channels and checks its key.
func expectDeclared(t *testing.T, ch <-chan declaredEntity, wantKey string) declaredEntity {
	t.Helper()
	d := receive(t, ch, "declaration of "+wantKey)
	if d.key != wantKey {
		t.Errorf("declared key = %q, want %q", d.key, wantKey)
	}
	return d
}
