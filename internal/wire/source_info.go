package wire

import (
	"fmt"

	"github.com/shirou/zenoh-go-client/internal/codec"
)

// ExtIDSourceInfo is the SourceInfo extension ID on PUT, DEL and QUERY
// (ZBuf, M=0).
const ExtIDSourceInfo byte = 0x01

// SourceInfo names the entity that issued a message and the message's
// position in that entity's sequence.
//
// Wire (extension body):
//
//	 7 6 5 4 3 2 1 0
//	+-+-+-+-+-+-+-+-+
//	|zid_len|X|X|X|X|   zid_len = (actual bytes - 1)
//	~      ZID      ~
//	%   eid : z32   %
//	%   sn  : z32   %
type SourceInfo struct {
	ZID ZenohID
	EID uint32
	SN  uint32
}

// Ext returns s as the extension a PUT, DEL or QUERY carries.
func (s SourceInfo) Ext() (codec.Extension, error) {
	if !s.ZID.IsValid() {
		return codec.Extension{}, fmt.Errorf("wire: SourceInfo ZID must be 1..16 bytes (got %d)", s.ZID.Len())
	}
	w := codec.NewWriter(1 + s.ZID.Len() + 10)
	w.AppendByte(byte(s.ZID.Len()-1) << 4)
	w.AppendBytes(s.ZID.Bytes)
	w.EncodeZ32(s.EID)
	w.EncodeZ32(s.SN)
	return codec.Extension{
		Header: codec.ExtHeader{ID: ExtIDSourceInfo, Encoding: codec.ExtEncZBuf},
		ZBuf:   w.Bytes(),
	}, nil
}

// FindSourceInfo returns the SourceInfo in exts, or nil when there is none
// or it is malformed: the extension is optional, so a bad one does not
// invalidate the message. The ZID aliases exts.
func FindSourceInfo(exts []codec.Extension) *SourceInfo {
	b, ok := findZBufExt(exts, ExtIDSourceInfo)
	if !ok {
		return nil
	}
	r := codec.NewReader(b)
	flags, err := r.ReadByte()
	if err != nil {
		return nil
	}
	var s SourceInfo
	if s.ZID, err = DecodeZIDBytes(r, int(flags>>4)+1); err != nil {
		return nil
	}
	if s.EID, err = r.DecodeZ32(); err != nil {
		return nil
	}
	if s.SN, err = r.DecodeZ32(); err != nil {
		return nil
	}
	return &s
}

// CloneSourceInfo returns a deep copy of s, or nil if s is nil.
func CloneSourceInfo(s *SourceInfo) *SourceInfo {
	if s == nil {
		return nil
	}
	out := *s
	out.ZID.Bytes = append([]byte(nil), s.ZID.Bytes...)
	return &out
}
