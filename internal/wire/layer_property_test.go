package wire

import (
	"reflect"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"go.ymotongpoo.com/pbt"
)

// The property in this file does for the transport, scouting and OAM
// messages what TestNetworkMessageRoundtrip does for the network
// messages: draw a well-formed message, encode it, decode the bytes and
// compare field by field with what was drawn. Transport and scouting
// message ids overlap (INIT and SCOUT are both 0x01), so each drawn case
// carries the decoder of its own layer.

// layerCase is a drawn message and the decoder for its layer. A FRAGMENT
// body runs to the end of the batch, and the test gives a FRAME a raw
// body that does too, so for those takesRest is set and no trailer
// follows the message.
type layerCase struct {
	label     string
	msg       codec.Encoder
	decode    func(*codec.Reader, codec.Header) (codec.Encoder, error)
	takesRest bool
}

func decodeAs[M codec.Encoder](f func(*codec.Reader, codec.Header) (M, error)) func(*codec.Reader, codec.Header) (codec.Encoder, error) {
	return func(r *codec.Reader, h codec.Header) (codec.Encoder, error) { return f(r, h) }
}

// genCookie draws an INIT or OPEN cookie, half the time over 255 bytes:
// its length prefix is a z16, and a z8 writes the same bytes for shorter
// cookies. Past the z16 limit a z32 would too, which
// TestCookieLengthLimit covers.
var genCookie = pbt.Frequency(
	pbt.W(1, genBytes),
	pbt.W(1, pbt.BytesN(256, 600)),
)

var genWhatAmI = pbt.Map(pbt.IntegerRange[uint8](0, 3), func(b uint8) WhatAmI { return WhatAmI(b) })

var genInit = pbt.Custom("Init", func(t *pbt.T) layerCase {
	m := &Init{
		Ack:         pbt.Bool().Draw(t, "ack"),
		Version:     pbt.Integer[uint8]().Draw(t, "version"),
		ZID:         genZenohID.Draw(t, "zid"),
		WhatAmI:     genWhatAmI.Draw(t, "whatami"),
		HasSizeInfo: pbt.Bool().Draw(t, "size info"),
		Extensions:  genExtensions.Draw(t, "exts"),
	}
	if m.HasSizeInfo {
		m.Resolution = Resolution(pbt.Integer[uint8]().Draw(t, "resolution"))
		m.BatchSize = pbt.Integer[uint16]().Draw(t, "batch size")
	}
	if m.Ack {
		m.Cookie = genCookie.Draw(t, "cookie")
	}
	return layerCase{label: "INIT", msg: m, decode: decodeAs(DecodeInit)}
})

var genOpen = pbt.Custom("Open", func(t *pbt.T) layerCase {
	m := &Open{
		Ack:          pbt.Bool().Draw(t, "ack"),
		LeaseSeconds: pbt.Bool().Draw(t, "lease seconds"),
		Lease:        pbt.Uint64().Draw(t, "lease"),
		InitialSN:    pbt.Uint64().Draw(t, "initial sn"),
		Extensions:   genExtensions.Draw(t, "exts"),
	}
	if !m.Ack {
		m.Cookie = genCookie.Draw(t, "cookie")
	}
	return layerCase{label: "OPEN", msg: m, decode: decodeAs(DecodeOpen)}
})

var genJoin = pbt.Custom("Join", func(t *pbt.T) layerCase {
	m := &Join{
		LeaseSeconds: pbt.Bool().Draw(t, "lease seconds"),
		HasSizeInfo:  pbt.Bool().Draw(t, "size info"),
		Version:      pbt.Integer[uint8]().Draw(t, "version"),
		ZID:          genZenohID.Draw(t, "zid"),
		WhatAmI:      genWhatAmI.Draw(t, "whatami"),
		Lease:        pbt.Uint64().Draw(t, "lease"),
		NextSNRel:    pbt.Uint64().Draw(t, "next sn reliable"),
		NextSNBE:     pbt.Uint64().Draw(t, "next sn best effort"),
		Extensions:   genExtensions.Draw(t, "exts"),
	}
	if m.HasSizeInfo {
		m.Resolution = Resolution(pbt.Integer[uint8]().Draw(t, "resolution"))
		m.BatchSize = pbt.Integer[uint16]().Draw(t, "batch size")
	}
	return layerCase{label: "JOIN", msg: m, decode: decodeAs(DecodeJoin)}
})

var genClose = pbt.Custom("Close", func(t *pbt.T) layerCase {
	m := &Close{
		Session:    pbt.Bool().Draw(t, "session"),
		Reason:     pbt.Integer[uint8]().Draw(t, "reason"),
		Extensions: genExtensions.Draw(t, "exts"),
	}
	return layerCase{label: "CLOSE", msg: m, decode: decodeAs(DecodeClose)}
})

var genKeepAlive = pbt.Custom("KeepAlive", func(t *pbt.T) layerCase {
	m := &KeepAlive{Extensions: genExtensions.Draw(t, "exts")}
	return layerCase{label: "KEEPALIVE", msg: m, decode: decodeAs(DecodeKeepAlive)}
})

// decodeFrameBody reads a FRAME and takes the rest of the reader as its
// body, to compare with the raw body the test drew. DecodeFrame leaves
// Body empty: the session reader walks the network messages in the body
// instead, which internal/transport/property_test.go covers.
func decodeFrameBody(r *codec.Reader, h codec.Header) (codec.Encoder, error) {
	f, err := DecodeFrame(r, h)
	if err != nil {
		return nil, err
	}
	f.Body = r.Bytes()
	return f, r.Skip(r.Len())
}

var genFrame = pbt.Custom("Frame", func(t *pbt.T) layerCase {
	m := &Frame{
		Reliable:   pbt.Bool().Draw(t, "reliable"),
		SeqNum:     pbt.Uint64().Draw(t, "sn"),
		Extensions: genExtensions.Draw(t, "exts"),
		Body:       genBytes.Draw(t, "body"),
	}
	return layerCase{label: "FRAME", msg: m, decode: decodeFrameBody, takesRest: true}
})

var genFragment = pbt.Custom("Fragment", func(t *pbt.T) layerCase {
	m := &Fragment{
		Reliable:   pbt.Bool().Draw(t, "reliable"),
		More:       pbt.Bool().Draw(t, "more"),
		SeqNum:     pbt.Uint64().Draw(t, "sn"),
		Extensions: genExtensions.Draw(t, "exts"),
		Body:       genBytes.Draw(t, "body"),
	}
	return layerCase{label: "FRAGMENT", msg: m, decode: decodeAs(DecodeFragment), takesRest: true}
})

var genScout = pbt.Custom("Scout", func(t *pbt.T) layerCase {
	m := &Scout{
		Version:    pbt.Integer[uint8]().Draw(t, "version"),
		Matcher:    WhatAmIMatcher(pbt.IntegerRange[uint8](0, uint8(MatcherAny)).Draw(t, "matcher")),
		Extensions: genExtensions.Draw(t, "exts"),
	}
	if pbt.Bool().Draw(t, "has zid") {
		m.ZID = genZenohID.Draw(t, "zid")
	}
	return layerCase{label: "SCOUT", msg: m, decode: decodeAs(DecodeScout)}
})

var genHello = pbt.Custom("Hello", func(t *pbt.T) layerCase {
	m := &Hello{
		Version:    pbt.Integer[uint8]().Draw(t, "version"),
		WhatAmI:    genWhatAmI.Draw(t, "whatami"),
		ZID:        genZenohID.Draw(t, "zid"),
		Locators:   pbt.SliceOfN(genSmallString, 0, 3).Draw(t, "locators"),
		Extensions: genExtensions.Draw(t, "exts"),
	}
	return layerCase{label: "HELLO", msg: m, decode: decodeAs(DecodeHello)}
})

var genOAM = pbt.Custom("OAM", func(t *pbt.T) layerCase {
	m := &OAM{
		ID:         pbt.Integer[uint16]().Draw(t, "id"),
		Encoding:   pbt.SampledFrom([]codec.ExtEncoding{codec.ExtEncUnit, codec.ExtEncZ64, codec.ExtEncZBuf}).Draw(t, "encoding"),
		Extensions: genExtensions.Draw(t, "exts"),
	}
	switch m.Encoding {
	case codec.ExtEncZ64:
		m.Z64 = pbt.Uint64().Draw(t, "z64")
	case codec.ExtEncZBuf:
		m.ZBuf = genBytes.Draw(t, "zbuf")
	}
	return layerCase{label: "OAM", msg: m, decode: decodeAs(DecodeOAM)}
})

var layerLabels = []string{"INIT", "OPEN", "JOIN", "CLOSE", "KEEPALIVE", "FRAME", "FRAGMENT", "SCOUT", "HELLO", "OAM"}

// TestLayerMessageRoundtrip checks that every transport, scouting and OAM
// message decodes to what was encoded, and that the decoder stops at the
// end of the message, or takes the rest of the batch for a FRAME or
// FRAGMENT body.
func TestLayerMessageRoundtrip(t *testing.T) {
	gen := pbt.OneOf(genInit, genOpen, genJoin, genClose, genKeepAlive, genFrame, genFragment, genScout, genHello, genOAM)
	pbt.Check(t, func(t *pbt.T) {
		c := gen.Draw(t, "case")
		var trailer []byte
		if !c.takesRest {
			trailer = pbt.BytesN(0, 3).Draw(t, "trailer")
		}
		// Each message type is a tenth of the cases.
		for _, l := range layerLabels {
			t.Cover(c.label == l, 3, l)
		}
		t.Cover(longCookie(c.msg, "INIT"), 0.5, "an INIT cookie over 255 bytes")
		t.Cover(longCookie(c.msg, "OPEN"), 0.5, "an OPEN cookie over 255 bytes")
		checkLayerRoundtrip(t, c, trailer)
	}, pbt.CheckCoverage())
}

// longCookie reports whether m is the named message with a cookie over
// 255 bytes, the lengths where a z16 prefix and a z8 one differ.
func longCookie(m codec.Encoder, label string) bool {
	switch m := m.(type) {
	case *Init:
		return label == "INIT" && len(m.Cookie) > 255
	case *Open:
		return label == "OPEN" && len(m.Cookie) > 255
	}
	return false
}

func checkLayerRoundtrip(t pbt.TB, c layerCase, trailer []byte) {
	t.Helper()
	w := codec.NewWriter(64)
	if err := c.msg.EncodeTo(w); err != nil {
		t.Errorf("EncodeTo(%+v): %v", c.msg, err)
		return
	}
	encoded := len(w.Bytes())
	w.AppendBytes(trailer)
	r := codec.NewReader(w.Bytes())
	h, err := r.DecodeHeader()
	if err != nil {
		t.Errorf("%s header: %v", c.label, err)
		return
	}
	got, err := c.decode(r, h)
	if err != nil {
		t.Errorf("decode of %s: %v (bytes % x)", c.label, err, w.Bytes()[:encoded])
		return
	}
	if diff := wireDiff(reflect.ValueOf(c.msg), reflect.ValueOf(got), "msg"); diff != "" {
		t.Errorf("%s round trip: %s", c.label, diff)
		return
	}
	if r.Len() != len(trailer) {
		t.Errorf("decoding %s left %d bytes, want the %d-byte trailer", c.label, r.Len(), len(trailer))
	}
}
