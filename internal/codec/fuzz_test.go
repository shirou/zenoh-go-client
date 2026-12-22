package codec

import (
	"bytes"
	"testing"
)

// FuzzDecodeExtensions exercises the extension-chain decoder. The chain
// walks until it sees an extension with Z==0, so a malformed "Z keeps
// being set" input must terminate gracefully rather than spinning.
func FuzzDecodeExtensions(f *testing.F) {
	seeds := [][]Extension{
		{NewZ64Ext(0x1, true, 7)},
		{NewZ64Ext(0x1, false, 1), NewZ64Ext(0x2, true, 2)},
		{},
	}
	for _, exts := range seeds {
		w := NewWriter(16)
		if err := w.EncodeExtensions(exts); err != nil {
			f.Fatalf("seed encode: %v", err)
		}
		f.Add(w.Bytes())
	}
	f.Fuzz(func(t *testing.T, input []byte) {
		r := NewReader(input)
		_, _ = r.DecodeExtensions()
	})
}

// FuzzDecodeBytesZ32 / FuzzDecodeStringZ16 exercise the length-prefixed
// buffer/string decoders. A short length prefix must not over-read past
// input bounds.

func FuzzDecodeBytesZ32(f *testing.F) {
	for _, body := range [][]byte{nil, {}, {0x01}, bytes.Repeat([]byte("x"), 128)} {
		w := NewWriter(256)
		if err := w.EncodeBytesZ32(body); err != nil {
			f.Fatalf("seed encode: %v", err)
		}
		f.Add(w.Bytes())
	}
	f.Fuzz(func(t *testing.T, input []byte) {
		r := NewReader(input)
		_, _ = r.DecodeBytesZ32()
	})
}

func FuzzDecodeStringZ16(f *testing.F) {
	for _, s := range []string{"", "demo", "a/b/c/**", "日本語"} {
		w := NewWriter(64)
		if err := w.EncodeStringZ16(s); err != nil {
			f.Fatalf("seed encode: %v", err)
		}
		f.Add(w.Bytes())
	}
	f.Fuzz(func(t *testing.T, input []byte) {
		r := NewReader(input)
		_, _ = r.DecodeStringZ16()
	})
}

// FuzzReadStreamBatch: the TCP stream framing. A bad length prefix must
// not cause an over-read or panic.
func FuzzReadStreamBatch(f *testing.F) {
	for _, body := range [][]byte{nil, {0x05}, bytes.Repeat([]byte{0xAB}, 64)} {
		var buf bytes.Buffer
		if err := EncodeStreamBatch(&buf, body); err != nil {
			f.Fatalf("seed encode: %v", err)
		}
		f.Add(buf.Bytes())
	}
	f.Fuzz(func(t *testing.T, input []byte) {
		readBuf := make([]byte, MaxBatchSize)
		_, _ = ReadStreamBatch(bytes.NewReader(input), readBuf)
	})
}
