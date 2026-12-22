package wire

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"go.ymotongpoo.com/pbt"
)

// The properties in this file draw well-formed network messages, encode
// them, decode the bytes, and compare the result field by field with what
// was drawn. Comparing the decoded struct, not the re-encoded bytes,
// catches an encoder that drops a field the decoder then cannot recover.

// genSmallString draws valid UTF-8 that fits every Z8 length prefix the
// messages use. Mostly short, sometimes 128..255 ASCII bytes so that a
// length prefix takes two VLE bytes.
var genSmallString = pbt.Frequency(
	pbt.W(4, pbt.StringN(0, 12)),
	pbt.W(1, pbt.StringOfN(pbt.Map(pbt.ByteRange('a', 'z'), func(b byte) rune { return rune(b) }), 128, 255)),
)

// genBytes draws a ZBuf or payload: mostly short, sometimes long enough
// for a two-byte length prefix.
var genBytes = pbt.Frequency(
	pbt.W(4, pbt.BytesN(0, 16)),
	pbt.W(1, pbt.BytesN(128, 300)),
)

var genWireExpr = pbt.Custom("WireExpr", func(t *pbt.T) WireExpr {
	return WireExpr{
		Scope:   pbt.Integer[uint16]().Draw(t, "scope"),
		Suffix:  genSmallString.Draw(t, "suffix"),
		Mapping: pbt.Bool().Draw(t, "mapping"),
	}
})

// genZenohID draws the canonical form DecodeZIDBytes returns: 1..16
// bytes with a non-zero last byte.
var genZenohID = pbt.Custom("ZenohID", func(t *pbt.T) ZenohID {
	b := pbt.BytesN(0, 15).Draw(t, "low")
	last := pbt.ByteRange(1, 0xFF).Draw(t, "high")
	return ZenohID{Bytes: append(b, last)}
})

var genTimestamp = pbt.Custom("Timestamp", func(t *pbt.T) Timestamp {
	return Timestamp{NTP64: pbt.Uint64().Draw(t, "ntp64"), ZID: genZenohID.Draw(t, "zid")}
})

var genEncoding = pbt.Custom("Encoding", func(t *pbt.T) Encoding {
	return Encoding{
		ID:     pbt.Uint32Range(0, MaxEncodingID).Draw(t, "id"),
		Schema: genSmallString.Draw(t, "schema"),
	}
})

var genConsolidation = pbt.Map(pbt.IntegerRange[uint8](0, 3), func(b uint8) ConsolidationMode {
	return ConsolidationMode(b)
})

// genExtension draws an extension of any encoding. IDs run from 1, the
// lowest the extension header allows, to 0x0E: 0x0F carries the key
// expression of an UNDECLARE, and that decoder lifts it out of the
// extension list.
var genExtension = pbt.Custom("Extension", func(t *pbt.T) codec.Extension {
	h := codec.ExtHeader{
		ID:        pbt.IntegerRange[uint8](1, 0x0E).Draw(t, "id"),
		Mandatory: pbt.Bool().Draw(t, "mandatory"),
		Encoding:  pbt.SampledFrom([]codec.ExtEncoding{codec.ExtEncUnit, codec.ExtEncZ64, codec.ExtEncZBuf}).Draw(t, "encoding"),
	}
	ext := codec.Extension{Header: h}
	switch h.Encoding {
	case codec.ExtEncZ64:
		ext.Z64 = pbt.Uint64().Draw(t, "z64")
	case codec.ExtEncZBuf:
		ext.ZBuf = genBytes.Draw(t, "zbuf")
	}
	return ext
})

var genExtensions = pbt.SliceOfN(genExtension, 0, 3)

var genPutBody = pbt.Custom("PutBody", func(t *pbt.T) PushBody {
	return &PutBody{
		Timestamp:  pbt.Ptr(genTimestamp, true).Draw(t, "timestamp"),
		Encoding:   pbt.Ptr(genEncoding, true).Draw(t, "encoding"),
		Extensions: genExtensions.Draw(t, "extensions"),
		Payload:    genBytes.Draw(t, "payload"),
	}
})

var genDelBody = pbt.Custom("DelBody", func(t *pbt.T) PushBody {
	return &DelBody{
		Timestamp:  pbt.Ptr(genTimestamp, true).Draw(t, "timestamp"),
		Extensions: genExtensions.Draw(t, "extensions"),
	}
})

var genPushBody = pbt.OneOf(genPutBody, genDelBody)

var genPush = pbt.Custom("Push", func(t *pbt.T) codec.Encoder {
	return &Push{
		KeyExpr:    genWireExpr.Draw(t, "keyexpr"),
		Extensions: genExtensions.Draw(t, "extensions"),
		Body:       genPushBody.Draw(t, "body"),
	}
})

var genRequest = pbt.Custom("Request", func(t *pbt.T) codec.Encoder {
	return &Request{
		RequestID:  pbt.Uint32().Draw(t, "request_id"),
		KeyExpr:    genWireExpr.Draw(t, "keyexpr"),
		Extensions: genExtensions.Draw(t, "extensions"),
		Body: &QueryBody{
			Consolidation: pbt.Ptr(genConsolidation, true).Draw(t, "consolidation"),
			Parameters:    genSmallString.Draw(t, "parameters"),
			Extensions:    genExtensions.Draw(t, "body_extensions"),
		},
	}
})

var genReplyBody = pbt.Custom("ReplyBody", func(t *pbt.T) ResponseBody {
	return &ReplyBody{
		Consolidation: pbt.Ptr(genConsolidation, true).Draw(t, "consolidation"),
		Extensions:    genExtensions.Draw(t, "extensions"),
		Inner:         genPushBody.Draw(t, "inner"),
	}
})

var genErrBody = pbt.Custom("ErrBody", func(t *pbt.T) ResponseBody {
	return &ErrBody{
		Encoding:   pbt.Ptr(genEncoding, true).Draw(t, "encoding"),
		Extensions: genExtensions.Draw(t, "extensions"),
		Payload:    genBytes.Draw(t, "payload"),
	}
})

var genResponse = pbt.Custom("Response", func(t *pbt.T) codec.Encoder {
	return &Response{
		RequestID:  pbt.Uint32().Draw(t, "request_id"),
		KeyExpr:    genWireExpr.Draw(t, "keyexpr"),
		Extensions: genExtensions.Draw(t, "extensions"),
		Body:       pbt.OneOf(genReplyBody, genErrBody).Draw(t, "body"),
	}
})

var genResponseFinal = pbt.Custom("ResponseFinal", func(t *pbt.T) codec.Encoder {
	return &ResponseFinal{
		RequestID:  pbt.Uint32().Draw(t, "request_id"),
		Extensions: genExtensions.Draw(t, "extensions"),
	}
})

var genDeclareBody = pbt.OneOf(
	pbt.Custom("DeclareKeyExpr", func(t *pbt.T) DeclareBody {
		return &DeclareKeyExpr{
			ExprID:     pbt.Integer[uint16]().Draw(t, "expr_id"),
			Scope:      pbt.Integer[uint16]().Draw(t, "scope"),
			Suffix:     genSmallString.Draw(t, "suffix"),
			Extensions: genExtensions.Draw(t, "extensions"),
		}
	}),
	pbt.Custom("UndeclareKeyExpr", func(t *pbt.T) DeclareBody {
		return &UndeclareKeyExpr{
			ExprID:     pbt.Integer[uint16]().Draw(t, "expr_id"),
			Extensions: genExtensions.Draw(t, "extensions"),
		}
	}),
	pbt.Custom("DeclareEntity", func(t *pbt.T) DeclareBody {
		return &DeclareEntity{
			Kind:       pbt.SampledFrom([]byte{IDDeclareSubscriber, IDDeclareQueryable, IDDeclareToken}).Draw(t, "kind"),
			EntityID:   pbt.Uint32().Draw(t, "entity_id"),
			KeyExpr:    genWireExpr.Draw(t, "keyexpr"),
			Extensions: genExtensions.Draw(t, "extensions"),
		}
	}),
	pbt.Custom("UndeclareEntity", func(t *pbt.T) DeclareBody {
		return &UndeclareEntity{
			Kind:       pbt.SampledFrom([]byte{IDUndeclareSubscriber, IDUndeclareQueryable, IDUndeclareToken}).Draw(t, "kind"),
			EntityID:   pbt.Uint32().Draw(t, "entity_id"),
			WireExpr:   genWireExpr.Draw(t, "wire_expr"),
			Extensions: genExtensions.Draw(t, "extensions"),
		}
	}),
	pbt.Custom("DeclareFinal", func(t *pbt.T) DeclareBody {
		return &DeclareFinal{Extensions: genExtensions.Draw(t, "extensions")}
	}),
)

var genDeclare = pbt.Custom("Declare", func(t *pbt.T) codec.Encoder {
	m := &Declare{
		HasInterestID: pbt.Bool().Draw(t, "has_interest_id"),
		Extensions:    genExtensions.Draw(t, "extensions"),
		Body:          genDeclareBody.Draw(t, "body"),
	}
	if m.HasInterestID {
		m.InterestID = pbt.Uint32().Draw(t, "interest_id")
	}
	return m
})

// genInterest leaves Filter and KeyExpr empty for the Final mode, which
// does not carry them.
var genInterest = pbt.Custom("Interest", func(t *pbt.T) codec.Encoder {
	m := &Interest{
		InterestID: pbt.Uint32().Draw(t, "interest_id"),
		Mode:       InterestMode(pbt.IntegerRange[uint8](0, 3).Draw(t, "mode")),
		Extensions: genExtensions.Draw(t, "extensions"),
	}
	if m.Mode != InterestModeFinal {
		m.Filter = InterestFilter{
			KeyExprs:    pbt.Bool().Draw(t, "keyexprs"),
			Subscribers: pbt.Bool().Draw(t, "subscribers"),
			Queryables:  pbt.Bool().Draw(t, "queryables"),
			Tokens:      pbt.Bool().Draw(t, "tokens"),
			Aggregate:   pbt.Bool().Draw(t, "aggregate"),
		}
		m.KeyExpr = pbt.Ptr(genWireExpr, true).Draw(t, "keyexpr")
	}
	return m
})

// decodeNetworkMessage dispatches on the header the way the session
// reader does.
func decodeNetworkMessage(r *codec.Reader) (codec.Encoder, error) {
	h, err := r.DecodeHeader()
	if err != nil {
		return nil, err
	}
	switch h.ID {
	case IDNetworkPush:
		return DecodePush(r, h)
	case IDNetworkRequest:
		return DecodeRequest(r, h)
	case IDNetworkResponse:
		return DecodeResponse(r, h)
	case IDNetworkResponseFinal:
		return DecodeResponseFinal(r, h)
	case IDNetworkDeclare:
		return DecodeDeclare(r, h)
	case IDNetworkInterest:
		return DecodeInterest(r, h)
	default:
		return nil, fmt.Errorf("unexpected network message id %#x", h.ID)
	}
}

// messageVariant names the message type and body variant of m, so the
// property can require each of them to come up.
func messageVariant(m codec.Encoder) string {
	pushVariant := func(b PushBody) string {
		if _, ok := b.(*DelBody); ok {
			return "DEL"
		}
		return "PUT"
	}
	switch m := m.(type) {
	case *Push:
		return "PUSH " + pushVariant(m.Body)
	case *Request:
		return "REQUEST"
	case *Response:
		if r, ok := m.Body.(*ReplyBody); ok {
			return "RESPONSE REPLY " + pushVariant(r.Inner)
		}
		return "RESPONSE ERR"
	case *ResponseFinal:
		return "RESPONSE_FINAL"
	case *Declare:
		switch m.Body.(type) {
		case *DeclareKeyExpr:
			return "DECLARE KeyExpr"
		case *UndeclareKeyExpr:
			return "DECLARE UndeclareKeyExpr"
		case *DeclareEntity, *UndeclareEntity:
			return fmt.Sprintf("DECLARE entity %#x", m.Body.SubID())
		default:
			return "DECLARE Final"
		}
	case *Interest:
		return "INTEREST"
	}
	return fmt.Sprintf("%T", m)
}

// variantCoverage lists every variant with a floor about a third of its
// share: a sixth for each message type, split evenly among its bodies.
// Entity declarations are named by sub-message id: Subscriber,
// Queryable and Token, each declared and undeclared.
var variantCoverage = []struct {
	label string
	pct   float64
}{
	{"PUSH PUT", 3},
	{"PUSH DEL", 3},
	{"REQUEST", 5},
	{"RESPONSE REPLY PUT", 1},
	{"RESPONSE REPLY DEL", 1},
	{"RESPONSE ERR", 3},
	{"RESPONSE_FINAL", 5},
	{"DECLARE KeyExpr", 1},
	{"DECLARE UndeclareKeyExpr", 1},
	{fmt.Sprintf("DECLARE entity %#x", IDDeclareSubscriber), 0.3},
	{fmt.Sprintf("DECLARE entity %#x", IDUndeclareSubscriber), 0.3},
	{fmt.Sprintf("DECLARE entity %#x", IDDeclareQueryable), 0.3},
	{fmt.Sprintf("DECLARE entity %#x", IDUndeclareQueryable), 0.3},
	{fmt.Sprintf("DECLARE entity %#x", IDDeclareToken), 0.3},
	{fmt.Sprintf("DECLARE entity %#x", IDUndeclareToken), 0.3},
	{"DECLARE Final", 1},
	{"INTEREST", 5},
}

func isRestrictedInterest(m codec.Encoder) bool {
	i, ok := m.(*Interest)
	return ok && i.KeyExpr != nil
}

// TestNetworkMessageRoundtrip checks that every network message decodes
// to what was encoded and that the decoder reads exactly the encoded
// bytes, so the next message in a batch starts where it should.
func TestNetworkMessageRoundtrip(t *testing.T) {
	genMessage := pbt.OneOf(genPush, genRequest, genResponse, genResponseFinal, genDeclare, genInterest)
	pbt.Check(t, func(t *pbt.T) {
		m := genMessage.Draw(t, "msg")
		trailer := pbt.BytesN(0, 3).Draw(t, "trailer")
		v := messageVariant(m)
		for _, c := range variantCoverage {
			t.Cover(v == c.label, c.pct, c.label)
		}
		t.Cover(isRestrictedInterest(m), 3, "restricted INTEREST")
		checkRoundtrip(t, m, decodeNetworkMessage, trailer)
		// Each entity kind is about 1% of the cases, too rare to settle
		// its coverage within the 2,000 cases the default 100 checks allow.
	}, pbt.CheckCoverage(), pbt.Checks(1000))
}

// checkRoundtrip encodes m, decodes the bytes and compares the result with
// m. The decoder must stop at the trailer that follows the message.
func checkRoundtrip(t pbt.TB, m codec.Encoder, decode func(*codec.Reader) (codec.Encoder, error), trailer []byte) {
	t.Helper()
	w := codec.NewWriter(64)
	if err := m.EncodeTo(w); err != nil {
		t.Errorf("EncodeTo(%+v): %v", m, err)
		return
	}
	encoded := len(w.Bytes())
	w.AppendBytes(trailer)
	r := codec.NewReader(w.Bytes())
	got, err := decode(r)
	if err != nil {
		t.Errorf("decode of %T: %v (bytes % x)", m, err, w.Bytes()[:encoded])
		return
	}
	if diff := wireDiff(reflect.ValueOf(m), reflect.ValueOf(got), "msg"); diff != "" {
		t.Errorf("%T round trip: %s", m, diff)
		return
	}
	if r.Len() != len(trailer) {
		t.Errorf("decoding %T left %d bytes, want the %d-byte trailer", m, r.Len(), len(trailer))
	}
}

// wireDiff compares two decoded values and returns the path of the first
// difference. It treats a nil and an empty slice as equal, since a
// decoder returns empty sub-slices of its input, and it ignores the More
// bit of extension headers, which EncodeExtensions sets from the
// position in the list.
func wireDiff(a, b reflect.Value, path string) string {
	if a.Type() != b.Type() {
		return fmt.Sprintf("%s: type %s, decoded %s", path, a.Type(), b.Type())
	}
	switch a.Kind() {
	case reflect.Pointer, reflect.Interface:
		if a.IsNil() || b.IsNil() {
			if a.IsNil() != b.IsNil() {
				return fmt.Sprintf("%s: %v, decoded %v", path, a, b)
			}
			return ""
		}
		return wireDiff(a.Elem(), b.Elem(), path)
	case reflect.Struct:
		for i := range a.NumField() {
			f := a.Type().Field(i)
			if a.Type() == reflect.TypeFor[codec.ExtHeader]() && f.Name == "More" {
				continue
			}
			if d := wireDiff(a.Field(i), b.Field(i), path+"."+f.Name); d != "" {
				return d
			}
		}
		return ""
	case reflect.Slice:
		if a.Len() != b.Len() {
			return fmt.Sprintf("%s: length %d, decoded %d", path, a.Len(), b.Len())
		}
		for i := range a.Len() {
			if d := wireDiff(a.Index(i), b.Index(i), fmt.Sprintf("%s[%d]", path, i)); d != "" {
				return d
			}
		}
		return ""
	default:
		if !a.Equal(b) {
			return fmt.Sprintf("%s: %v, decoded %v", path, a, b)
		}
		return ""
	}
}
