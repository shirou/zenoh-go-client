package wire

import (
	"bytes"
	"slices"

	"github.com/shirou/zenoh-go-client/internal/codec"
)

// ExtIDTimestampStack is the extension ID of the TimestampStack on PUSH,
// REQUEST and RESPONSE (ZBuf, M=0).
const ExtIDTimestampStack byte = 0x07

// MaxTimestampStackRecords is how many records a TimestampStack holds at
// most. Nodes add no more once it is reached.
const MaxTimestampStackRecords = 255

// Interception points: where on its way a message is timestamped. They are
// bits, so that TimestampStack.Points can select several.
const (
	InterceptionSend    byte = 1 << 0 // the application sends the message
	InterceptionRoute   byte = 1 << 1 // a node forwards it
	InterceptionReceive byte = 1 << 2 // it reaches the receiving application

	// interceptionCustom marks, in a record's flags, a timestamp in the
	// application's own format.
	interceptionCustom byte = 1 << 7
)

// TimestampStack collects the times at which a message passed the points
// its sender selected.
//
// Wire (extension body):
//
//	|    points     |   non-zero
//	%    count      %   at most 255
//	count times:
//	  |C|  point    |   C: the timestamp is custom
//	  ~ <u8;z32>    ~   a Timestamp, unless C is set
//
// A stack is shared between deliveries, so it is never modified; With
// returns a new one.
type TimestampStack struct {
	Points  byte
	Records []TimestampRecord
}

// TimestampRecord is one entry of a TimestampStack.
type TimestampRecord struct {
	Point     byte
	Custom    bool
	Timestamp []byte
}

// With returns a copy of s with r added.
func (s *TimestampStack) With(r TimestampRecord) *TimestampStack {
	return &TimestampStack{Points: s.Points, Records: append(slices.Clip(s.Records), r)}
}

// Ext returns s as the extension a PUSH, REQUEST or RESPONSE carries.
func (s *TimestampStack) Ext() (codec.Extension, error) {
	size := 3
	for _, r := range s.Records {
		size += 3 + len(r.Timestamp)
	}
	w := codec.NewWriter(size)
	w.AppendByte(s.Points)
	w.EncodeZ64(uint64(len(s.Records)))
	for _, r := range s.Records {
		flags := r.Point
		if r.Custom {
			flags |= interceptionCustom
		}
		w.AppendByte(flags)
		if err := w.EncodeBytesZ32(r.Timestamp); err != nil {
			return codec.Extension{}, err
		}
	}
	return codec.Extension{
		Header: codec.ExtHeader{ID: ExtIDTimestampStack, Encoding: codec.ExtEncZBuf},
		ZBuf:   w.Bytes(),
	}, nil
}

// AppendExt appends s's extension to exts, unless s is nil.
func (s *TimestampStack) AppendExt(exts []codec.Extension) ([]codec.Extension, error) {
	if s == nil {
		return exts, nil
	}
	ext, err := s.Ext()
	if err != nil {
		return nil, err
	}
	return append(exts, ext), nil
}

// FindTimestampStack returns a copy of the TimestampStack in exts, or nil
// when there is none or it is malformed: the extension is optional, so a
// bad one does not invalidate the message.
func FindTimestampStack(exts []codec.Extension) *TimestampStack {
	b, ok := findZBufExt(exts, ExtIDTimestampStack)
	if !ok {
		return nil
	}
	r := codec.NewReader(bytes.Clone(b))
	points, err := r.ReadByte()
	if err != nil || points == 0 {
		return nil
	}
	n, err := r.DecodeZ64()
	if err != nil || n > MaxTimestampStackRecords {
		return nil
	}
	s := &TimestampStack{Points: points, Records: make([]TimestampRecord, n)}
	for i := range s.Records {
		flags, err := r.ReadByte()
		if err != nil {
			return nil
		}
		ts, err := r.DecodeBytesZ32()
		if err != nil {
			return nil
		}
		s.Records[i] = TimestampRecord{
			Point:     flags &^ interceptionCustom,
			Custom:    flags&interceptionCustom != 0,
			Timestamp: ts,
		}
	}
	if r.Len() != 0 {
		return nil
	}
	return s
}
