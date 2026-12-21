package zenoh

import "testing"

func TestEncodingStringRoundtrip(t *testing.T) {
	cases := []struct {
		enc   Encoding
		wantS string
	}{
		{EncodingZenohBytes, "zenoh/bytes"},
		{EncodingZenohString, "zenoh/string"},
		{EncodingTextPlain, "text/plain"},
		{EncodingApplicationJson, "application/json"},
		{EncodingImagePng, "image/png"},
		{EncodingVideoH264, "video/h264"},
		{EncodingAudioVorbis, "audio/vorbis"},
		{EncodingTextPlain.WithSchema("utf-8"), "text/plain;utf-8"},
	}
	for _, c := range cases {
		if got := c.enc.String(); got != c.wantS {
			t.Errorf("%+v.String() = %q, want %q", c.enc, got, c.wantS)
		}
		parsed := NewEncodingFromString(c.wantS)
		if parsed.ID() != c.enc.ID() || parsed.Schema() != c.enc.Schema() {
			t.Errorf("parse %q → %+v, want %+v", c.wantS, parsed, c.enc)
		}
	}
}

func TestEncodingUnknownString(t *testing.T) {
	// An unknown prefix gives a custom encoding with the full string
	// stored as the schema, as zenoh-rust does.
	e := NewEncodingFromString("custom/thing;v1")
	if e.ID() != customEncodingID {
		t.Errorf("unknown prefix should use the custom id %#x, got %#x", customEncodingID, e.ID())
	}
	if e.Schema() != "custom/thing;v1" {
		t.Errorf("unknown prefix schema = %q, want full string", e.Schema())
	}
}

func TestEncodingUnknownID(t *testing.T) {
	// Wire may deliver an id we don't know; String() must still render.
	e := Encoding{id: 9999}
	if got := e.String(); got != "unknown(9999)" {
		t.Errorf("unknown id String() = %q, want unknown(9999)", got)
	}
}

// A schema received off the wire may not be UTF-8. zenoh-rust shows it
// as "unknown(non-utf8)", and a custom encoding then has no name for
// WithSchema to keep.
func TestEncodingNonUTF8Schema(t *testing.T) {
	cases := []struct {
		enc  Encoding
		want string
	}{
		{Encoding{id: customEncodingID, schema: "abc;\xff"}, "unknown(non-utf8)"},
		{EncodingTextPlain.WithSchema("\xff"), "text/plain;unknown(non-utf8)"},
		{Encoding{id: customEncodingID, schema: "abc;\xff"}.WithSchema("v2"), "v2"},
	}
	for _, c := range cases {
		if got := c.enc.String(); got != c.want {
			t.Errorf("%#v.String() = %q, want %q", c.enc, got, c.want)
		}
	}
}
