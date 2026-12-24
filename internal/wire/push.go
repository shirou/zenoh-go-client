package wire

import (
	"fmt"

	"github.com/shirou/zenoh-go-client/internal/codec"
)

// Push is the PUSH network message (ID 0x1D). Carries a PUT or DEL
// sub-message in its body.
//
// Flags: N (Named suffix, bit 5) / M (Mapping, bit 6) / Z (extensions).
//
// Wire:
//
//	header
//	key_scope z16
//	key_suffix <u8;z16> — if N==1
//	[extensions] — if Z==1 (QoS / Timestamp / NodeId / ...)
//	PushBody (PUT 0x01 or DEL 0x02)
type Push struct {
	KeyExpr    WireExpr
	Extensions []codec.Extension
	Body       PushBody // non-nil: PutBody or DelBody
}

// PushBody is the union of data sub-messages that can appear inside a
// PUSH (and also inside REPLY).
type PushBody interface {
	SubID() byte
	EncodePushBody(w *codec.Writer) error
}

func (m *Push) EncodeTo(w *codec.Writer) error {
	if m.Body == nil {
		return fmt.Errorf("wire: PUSH with nil body")
	}
	h := codec.Header{
		ID: IDNetworkPush,
		F1: m.KeyExpr.Named(),
		F2: m.KeyExpr.Mapping,
		Z:  len(m.Extensions) > 0,
	}
	w.EncodeHeader(h)
	if err := m.KeyExpr.EncodeScope(w); err != nil {
		return err
	}
	if h.Z {
		if err := w.EncodeExtensions(m.Extensions); err != nil {
			return err
		}
	}
	return m.Body.EncodePushBody(w)
}

// DecodePush reads a PUSH network message (the outer header has already
// been consumed by the caller).
func DecodePush(r *codec.Reader, h codec.Header) (*Push, error) {
	return new(PushDecoder).Decode(r, h)
}

// PushDecoder decodes PUSH messages into memory that it reuses. The zero
// value is ready to use.
type PushDecoder struct {
	push Push
	put  PutBody
	// exts is the first storage for push.Extensions: besides the QoS there
	// is seldom more than one.
	exts [2]codec.Extension
	// suffix is the last non-empty key suffix. Messages often repeat it, and
	// then need no new string.
	suffix string
}

// Decode is DecodePush, but the next call overwrites the message, its
// extensions and its body. What those point to stays valid, as far as the
// buffer of r does.
func (d *PushDecoder) Decode(r *codec.Reader, h codec.Header) (*Push, error) {
	if h.ID != IDNetworkPush {
		return nil, fmt.Errorf("wire: expected PUSH header, got id=%#x", h.ID)
	}
	d.push, d.put = Push{}, PutBody{}
	m := &d.push
	var err error
	if m.KeyExpr, err = decodeWireExpr(r, h.F1, h.F2, d.suffix); err != nil {
		return nil, err
	}
	if m.KeyExpr.Named() {
		d.suffix = m.KeyExpr.Suffix
	}
	if h.Z {
		if m.Extensions, err = r.AppendExtensions(d.exts[:0]); err != nil {
			return nil, fmt.Errorf("PUSH extensions: %w", err)
		}
	}
	m.Body, err = decodePushBody(r, &d.put)
	if err != nil {
		return nil, fmt.Errorf("PUSH body: %w", err)
	}
	return m, nil
}

// decodePushBody decodes a PUT into put, which must be zero.
func decodePushBody(r *codec.Reader, put *PutBody) (PushBody, error) {
	h, err := r.DecodeHeader()
	if err != nil {
		return nil, err
	}
	switch h.ID {
	case IDDataPut:
		if err := put.decode(r, h); err != nil {
			return nil, err
		}
		return put, nil
	case IDDataDel:
		return decodeDelBody(r, h)
	default:
		return nil, fmt.Errorf("wire: unknown PUSH body id=%#x", h.ID)
	}
}
