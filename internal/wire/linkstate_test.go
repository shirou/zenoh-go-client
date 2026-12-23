package wire

import (
	"bytes"
	"reflect"
	"testing"
)

func TestLinkStatesRoundTrip(t *testing.T) {
	states := []LinkState{
		{PSID: 3, ZID: ZenohID{Bytes: []byte{0xaa}}, WhatAmI: WhatAmIPeer, HasWhatAmI: true},
		{PSID: 0, SN: 300, ZID: ZenohID{Bytes: []byte{1, 2}}, WhatAmI: WhatAmIRouter, HasWhatAmI: true,
			Locators: []string{"tcp/a:1"}, Links: []uint64{3, 200}},
		{PSID: 0, SN: 301, Locators: []string{}},
	}
	// Laid out by hand after zenoh/src/net/codec/linkstate.rs. A role is one
	// bit there, unlike in INIT.
	want := []byte{
		3,
		0x03, 3, 0, 1, 0xaa, 0x02, 0,
		0x07, 0, 0xac, 0x02, 2, 1, 2, 0x01, 1, 7, 't', 'c', 'p', '/', 'a', ':', '1', 2, 3, 0xc8, 0x01,
		0x04, 0, 0xad, 0x02, 0, 0,
	}
	got, err := EncodeLinkStates(states)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("encoded % x, want % x", got, want)
	}
	back, err := DecodeLinkStates(got)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(back, states) {
		t.Errorf("decoded %+v, want %+v", back, states)
	}
	for n := range got {
		if _, err := DecodeLinkStates(got[:n]); err == nil {
			t.Errorf("accepted the first %d bytes alone", n)
		}
	}
}

// TestDecodeLinkStatesWeights: zenoh 1.10 can add a weight per link and mark a
// node as a gateway. Both leave the following state intact.
func TestDecodeLinkStatesWeights(t *testing.T) {
	got, err := DecodeLinkStates([]byte{2, 0x18, 1, 5, 2, 7, 8, 0xac, 0x02, 1, 0x00, 9, 6, 0})
	if err != nil {
		t.Fatal(err)
	}
	want := []LinkState{{PSID: 1, SN: 5, Links: []uint64{7, 8}}, {PSID: 9, SN: 6}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestDecodeLinkStatesRejects(t *testing.T) {
	for name, body := range map[string][]byte{
		"huge node count": {0xff, 0xff, 0xff, 0xff, 0x0f},
		"huge link count": {1, 0, 0, 0, 0xff, 0xff, 0xff, 0x0f},
		"unknown role":    {1, 0x02, 0, 0, 0x03, 0},
		"long ZID":        append([]byte{1, 0x01, 0, 0, 17}, make([]byte, 20)...),
	} {
		if got, err := DecodeLinkStates(body); err == nil {
			t.Errorf("%s: accepted as %+v", name, got)
		}
	}
}
