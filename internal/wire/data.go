package wire

import (
	"bytes"
	"fmt"

	"github.com/shirou/zenoh-go-client/internal/codec"
)

// CloneTimestamp returns a deep copy of t (with an independent ZID.Bytes
// backing array), or nil if t is nil. Used on decode paths where the wire
// reader buffer is reused after return.
func CloneTimestamp(t *Timestamp) *Timestamp {
	if t == nil {
		return nil
	}
	out := *t
	out.ZID.Bytes = bytes.Clone(t.ZID.Bytes)
	return &out
}

// CloneEncoding returns a shallow copy of e, or nil if e is nil. Encoding
// contains no slices so a plain struct copy suffices; the wrapper keeps
// call sites symmetric with CloneTimestamp.
func CloneEncoding(e *Encoding) *Encoding {
	if e == nil {
		return nil
	}
	out := *e
	return &out
}

// PutBody is a PUT sub-message (ID 0x01) nested inside a PUSH or REPLY.
//
// Flags: T (Timestamp present, bit 5) / E (Encoding present, bit 6) / Z.
//
// Wire:
//
//	header
//	Timestamp     — if T==1
//	Encoding      — if E==1
//	[put_exts]    — if Z==1 (SourceInfo, Shm, Attachment)
//	payload <u8;z32>
type PutBody struct {
	Timestamp  *Timestamp
	Encoding   *Encoding
	Extensions []codec.Extension
	Payload    []byte // aliases decoder buffer on decode; caller copies if needed
}

func (p *PutBody) SubID() byte { return IDDataPut }

func (p *PutBody) EncodePushBody(w *codec.Writer) error { return p.EncodeTo(w) }

// EncodeTo writes a PUT sub-message. Kept separate from EncodePushBody so
// REPLY (which reuses the same layout) can share it.
func (p *PutBody) EncodeTo(w *codec.Writer) error {
	h := codec.Header{
		ID: IDDataPut,
		F1: p.Timestamp != nil,
		F2: p.Encoding != nil,
		Z:  len(p.Extensions) > 0,
	}
	w.EncodeHeader(h)
	if h.F1 {
		if err := p.Timestamp.EncodeTo(w); err != nil {
			return err
		}
	}
	if h.F2 {
		if err := p.Encoding.EncodeTo(w); err != nil {
			return err
		}
	}
	if h.Z {
		if err := w.EncodeExtensions(p.Extensions); err != nil {
			return err
		}
	}
	if err := w.EncodeBytesZ32(p.Payload); err != nil {
		return fmt.Errorf("PUT payload: %w", err)
	}
	return nil
}

// decode reads a PUT sub-message, whose header is h, into the zero PutBody p.
func (p *PutBody) decode(r *codec.Reader, h codec.Header) error {
	if h.ID != IDDataPut {
		return fmt.Errorf("wire: expected PUT sub-msg, got id=%#x", h.ID)
	}
	if h.F1 {
		ts, err := DecodeTimestamp(r)
		if err != nil {
			return fmt.Errorf("PUT timestamp: %w", err)
		}
		p.Timestamp = &ts
	}
	if h.F2 {
		enc, err := DecodeEncoding(r)
		if err != nil {
			return fmt.Errorf("PUT encoding: %w", err)
		}
		p.Encoding = &enc
	}
	if h.Z {
		exts, err := r.DecodeExtensions()
		if err != nil {
			return fmt.Errorf("PUT extensions: %w", err)
		}
		p.Extensions = exts
	}
	payload, err := r.DecodeBytesZ32()
	if err != nil {
		return fmt.Errorf("PUT payload: %w", err)
	}
	p.Payload = payload
	return nil
}

// DelBody is a DEL sub-message (ID 0x02). No payload.
//
// Flags: T (Timestamp present, bit 5) / Z.
type DelBody struct {
	Timestamp  *Timestamp
	Extensions []codec.Extension
}

func (d *DelBody) SubID() byte { return IDDataDel }

func (d *DelBody) EncodePushBody(w *codec.Writer) error { return d.EncodeTo(w) }

func (d *DelBody) EncodeTo(w *codec.Writer) error {
	h := codec.Header{
		ID: IDDataDel,
		F1: d.Timestamp != nil,
		Z:  len(d.Extensions) > 0,
	}
	w.EncodeHeader(h)
	if h.F1 {
		if err := d.Timestamp.EncodeTo(w); err != nil {
			return err
		}
	}
	if h.Z {
		return w.EncodeExtensions(d.Extensions)
	}
	return nil
}

func decodeDelBody(r *codec.Reader, h codec.Header) (*DelBody, error) {
	if h.ID != IDDataDel {
		return nil, fmt.Errorf("wire: expected DEL sub-msg, got id=%#x", h.ID)
	}
	d := &DelBody{}
	if h.F1 {
		ts, err := DecodeTimestamp(r)
		if err != nil {
			return nil, err
		}
		d.Timestamp = &ts
	}
	if h.Z {
		exts, err := r.DecodeExtensions()
		if err != nil {
			return nil, err
		}
		d.Extensions = exts
	}
	return d, nil
}

// Attachment extension IDs (zenoh-protocol zenoh/put.rs, del.rs,
// query.rs). M=0 so a receiver that does not know the extension skips it.
const (
	PutExtIDAttachment   byte = 0x03
	DelExtIDAttachment   byte = 0x02
	QueryExtIDAttachment byte = 0x05
)

func AttachmentExt(id byte, b []byte) codec.Extension {
	return codec.Extension{
		Header: codec.ExtHeader{ID: id, Encoding: codec.ExtEncZBuf},
		ZBuf:   b,
	}
}

// Attachment returns the PUT's attachment; the slice aliases p.Extensions.
func (p *PutBody) Attachment() ([]byte, bool) {
	return FindAttachment(p.Extensions, PutExtIDAttachment)
}

// SetAttachment sets the PUT's attachment, replacing any existing one.
func (p *PutBody) SetAttachment(b []byte) {
	p.Extensions = setAttachment(p.Extensions, PutExtIDAttachment, b)
}

// Attachment returns the DEL's attachment; the slice aliases d.Extensions.
func (d *DelBody) Attachment() ([]byte, bool) {
	return FindAttachment(d.Extensions, DelExtIDAttachment)
}

// SetAttachment sets the DEL's attachment, replacing any existing one.
func (d *DelBody) SetAttachment(b []byte) {
	d.Extensions = setAttachment(d.Extensions, DelExtIDAttachment, b)
}

// Attachment returns the QUERY's attachment; the slice aliases q.Extensions.
func (q *QueryBody) Attachment() ([]byte, bool) {
	return FindAttachment(q.Extensions, QueryExtIDAttachment)
}

// SetAttachment sets the QUERY's attachment, replacing any existing one.
func (q *QueryBody) SetAttachment(b []byte) {
	q.Extensions = setAttachment(q.Extensions, QueryExtIDAttachment, b)
}

// QueryExtIDValue is the QUERY extension that holds the query's payload
// and its encoding (zenoh-protocol zenoh/query.rs QueryBodyType). M=0.
const QueryExtIDValue byte = 0x03

// SetValue sets the payload the QUERY carries and its encoding. The body
// of the extension is the encoding followed by the payload, which runs to
// the end of the extension.
func (q *QueryBody) SetValue(enc Encoding, payload []byte) error {
	w := codec.NewWriter(8 + len(enc.Schema) + len(payload))
	if err := enc.EncodeTo(w); err != nil {
		return err
	}
	w.AppendBytes(payload)
	q.Extensions = setZBufExt(q.Extensions, QueryExtIDValue, w.Bytes())
	return nil
}

// Value returns the payload the QUERY carries and its encoding. ok is
// false when it carries none, or a malformed one. payload aliases
// q.Extensions.
func (q *QueryBody) Value() (enc Encoding, payload []byte, ok bool) {
	b, ok := findZBufExt(q.Extensions, QueryExtIDValue)
	if !ok {
		return Encoding{}, nil, false
	}
	r := codec.NewReader(b)
	enc, err := DecodeEncoding(r)
	if err != nil {
		return Encoding{}, nil, false
	}
	return enc, r.Bytes(), true
}

func isZBufExt(e codec.Extension, id byte) bool {
	return e.Header.ID == id && e.Header.Encoding == codec.ExtEncZBuf
}

func setAttachment(exts []codec.Extension, id byte, b []byte) []codec.Extension {
	return setZBufExt(exts, id, b)
}

func setZBufExt(exts []codec.Extension, id byte, b []byte) []codec.Extension {
	ext := codec.Extension{Header: codec.ExtHeader{ID: id, Encoding: codec.ExtEncZBuf}, ZBuf: b}
	for i, e := range exts {
		if isZBufExt(e, id) {
			exts[i] = ext
			return exts
		}
	}
	return append(exts, ext)
}

// FindAttachment returns the body of the attachment extension with the
// given ID. The returned slice aliases exts.
func FindAttachment(exts []codec.Extension, id byte) (b []byte, ok bool) {
	return findZBufExt(exts, id)
}

// findZBufExt returns the body of the ZBuf extension with the given ID. An
// extension with the same ID but another encoding is skipped, as the
// reference matches on the whole header.
func findZBufExt(exts []codec.Extension, id byte) (b []byte, ok bool) {
	for _, e := range exts {
		if isZBufExt(e, id) {
			return e.ZBuf, true
		}
	}
	return nil, false
}

// CloneExtensions deep-copies an extension chain so it survives reuse of
// the reader buffer the ZBuf bodies alias.
func CloneExtensions(exts []codec.Extension) []codec.Extension {
	if len(exts) == 0 {
		return nil
	}
	out := make([]codec.Extension, len(exts))
	for i, e := range exts {
		out[i] = e
		if e.ZBuf != nil {
			out[i].ZBuf = bytes.Clone(e.ZBuf)
		}
	}
	return out
}
