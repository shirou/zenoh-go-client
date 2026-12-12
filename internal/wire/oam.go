package wire

import (
	"fmt"

	"github.com/shirou/zenoh-go-client/internal/codec"
)

// OAM is the network-layer OAM message (ID 0x1F). Rust routers and peers
// use it for gossip / link-state; the client does not act on it, but it
// must be decoded exactly so the network messages that follow it in the
// same FRAME are not lost.
//
//	 7 6 5 4 3 2 1 0
//	+-+-+-+-+-+-+-+-+
//	|Z|ENC|  OAM    |
//	+-+-+-+---------+
//	%    oam_id     %  z16
//	+---------------+
//	~  [oam_exts]   ~  if Z==1
//	+---------------+
//	%    body       %  Unit / z64 / <u8;z32> per ENC
//	+---------------+
//
// ENC occupies the header bits that other messages use for F1/F2 and
// follows the extension-body encoding (zenoh-codec network/oam.rs).
type OAM struct {
	ID         uint16
	Encoding   codec.ExtEncoding
	Z64        uint64
	ZBuf       []byte
	Extensions []codec.Extension
}

// oamEncoding reconstructs the ENC selector from the header's F1/F2 bits.
func oamEncoding(h codec.Header) codec.ExtEncoding {
	var e codec.ExtEncoding
	if h.F1 {
		e |= 0b01
	}
	if h.F2 {
		e |= 0b10
	}
	return e
}

func (m *OAM) EncodeTo(w *codec.Writer) error {
	if m.Encoding == codec.ExtEncReserved {
		return fmt.Errorf("wire: OAM reserved body encoding")
	}
	h := codec.Header{
		ID: IDNetworkOAM,
		F1: m.Encoding&0b01 != 0,
		F2: m.Encoding&0b10 != 0,
		Z:  len(m.Extensions) > 0,
	}
	w.EncodeHeader(h)
	w.EncodeZ16(m.ID)
	if h.Z {
		if err := w.EncodeExtensions(m.Extensions); err != nil {
			return err
		}
	}
	switch m.Encoding {
	case codec.ExtEncZ64:
		w.EncodeZ64(m.Z64)
	case codec.ExtEncZBuf:
		return w.EncodeBytesZ32(m.ZBuf)
	}
	return nil
}

// DecodeOAM reads one OAM message whose header has already been consumed,
// leaving the reader positioned at the next message.
func DecodeOAM(r *codec.Reader, h codec.Header) (*OAM, error) {
	if h.ID != IDNetworkOAM {
		return nil, fmt.Errorf("wire: expected OAM header, got id=%#x", h.ID)
	}
	m := &OAM{Encoding: oamEncoding(h)}
	var err error
	if m.ID, err = r.DecodeZ16(); err != nil {
		return nil, fmt.Errorf("OAM id: %w", err)
	}
	if h.Z {
		if m.Extensions, err = r.DecodeExtensions(); err != nil {
			return nil, fmt.Errorf("OAM extensions: %w", err)
		}
	}
	switch m.Encoding {
	case codec.ExtEncUnit:
	case codec.ExtEncZ64:
		if m.Z64, err = r.DecodeZ64(); err != nil {
			return nil, fmt.Errorf("OAM z64 body: %w", err)
		}
	case codec.ExtEncZBuf:
		// rust bounds this length by usize; z32 is the same VLE encoding
		// and already exceeds any batch.
		if m.ZBuf, err = r.DecodeBytesZ32(); err != nil {
			return nil, fmt.Errorf("OAM zbuf body: %w", err)
		}
	default:
		return nil, fmt.Errorf("wire: OAM reserved body encoding")
	}
	return m, nil
}
