package wire

import (
	"fmt"

	"github.com/shirou/zenoh-go-client/internal/codec"
)

// OAMIDLinkState is the ID of an OAM whose ZBuf body is a list of LinkState.
const OAMIDLinkState uint16 = 1

// LinkState is what a router or peer tells its neighbours about one node:
// itself, or another one it is connected to. Zenoh calls the exchange gossip.
//
//	%    options    %  z64: PID=0x01 WAI=0x02 LOC=0x04 WGT=0x08 GWY=0x10
//	%    psid       %  z64
//	%    sn         %  z64
//	~    zid        ~  <u8;z64>             if PID
//	|    whatami    |  u8, 1 << WhatAmI     if WAI
//	~    locators   ~  <<utf8;z8>;z64>      if LOC
//	~    links      ~  <z64;z64>
//	~    weights    ~  one z16 for each link if WGT
//
// GWY has no field of its own. WGT and GWY are read over, not kept.
type LinkState struct {
	// PSID is the sender's number for the node. A later LinkState on the
	// same link may name the node by it and leave ZID out.
	PSID uint64
	// SN grows with every change of the node's state.
	SN  uint64
	ZID ZenohID // may be empty

	WhatAmI    WhatAmI
	HasWhatAmI bool
	// Locators is nil when the sender does not tell them, as opposed to a
	// node that has none.
	Locators []string
	// Links are the PSIDs of the nodes this one is connected to.
	Links []uint64
}

const (
	linkStatePID uint64 = 1 << iota
	linkStateWAI
	linkStateLOC
	linkStateWGT
)

// EncodeLinkStates returns the OAM body for states.
func EncodeLinkStates(states []LinkState) ([]byte, error) {
	w := codec.NewWriter(64 * len(states))
	w.EncodeZ64(uint64(len(states)))
	for i := range states {
		s := &states[i]
		var options uint64
		if s.ZID.IsValid() {
			options |= linkStatePID
		}
		if s.HasWhatAmI {
			options |= linkStateWAI
		}
		if s.Locators != nil {
			options |= linkStateLOC
		}
		w.EncodeZ64(options)
		w.EncodeZ64(s.PSID)
		w.EncodeZ64(s.SN)
		if s.ZID.IsValid() {
			if err := w.EncodeBytesZ8(s.ZID.Bytes); err != nil {
				return nil, err
			}
		}
		if s.HasWhatAmI {
			w.AppendByte(1 << s.WhatAmI)
		}
		if s.Locators != nil {
			w.EncodeZ64(uint64(len(s.Locators)))
			for _, loc := range s.Locators {
				if err := w.EncodeStringZ8(loc); err != nil {
					return nil, err
				}
			}
		}
		w.EncodeZ64(uint64(len(s.Links)))
		for _, l := range s.Links {
			w.EncodeZ64(l)
		}
	}
	return w.Bytes(), nil
}

// DecodeLinkStates reads the body of an OAM with OAMIDLinkState. The ZIDs
// alias body.
func DecodeLinkStates(body []byte) ([]LinkState, error) {
	r := codec.NewReader(body)
	// Every element takes at least a byte, so a count beyond what is left is
	// refused before it can make the slices large.
	count := func(what string) (int, error) {
		n, err := r.DecodeZ64()
		if err != nil {
			return 0, fmt.Errorf("link state: number of %s: %w", what, err)
		}
		if n > uint64(r.Len()) {
			return 0, fmt.Errorf("link state: %d %s in %d bytes", n, what, r.Len())
		}
		return int(n), nil
	}
	n, err := count("nodes")
	if err != nil {
		return nil, err
	}
	var states []LinkState
	for range n {
		var s LinkState
		if err := s.decode(r, count); err != nil {
			return nil, err
		}
		states = append(states, s)
	}
	return states, nil
}

func (s *LinkState) decode(r *codec.Reader, count func(string) (int, error)) error {
	options, err := r.DecodeZ64()
	if err != nil {
		return fmt.Errorf("link state: options: %w", err)
	}
	if s.PSID, err = r.DecodeZ64(); err != nil {
		return fmt.Errorf("link state: psid: %w", err)
	}
	if s.SN, err = r.DecodeZ64(); err != nil {
		return fmt.Errorf("link state: sn: %w", err)
	}
	if options&linkStatePID != 0 {
		n, err := count("ZID bytes")
		if err != nil {
			return err
		}
		if s.ZID, err = DecodeZIDBytes(r, n); err != nil {
			return fmt.Errorf("link state: %w", err)
		}
	}
	if options&linkStateWAI != 0 {
		b, err := r.ReadByte()
		if err != nil {
			return fmt.Errorf("link state: whatami: %w", err)
		}
		switch b {
		case 1 << WhatAmIRouter:
			s.WhatAmI = WhatAmIRouter
		case 1 << WhatAmIPeer:
			s.WhatAmI = WhatAmIPeer
		case 1 << WhatAmIClient:
			s.WhatAmI = WhatAmIClient
		default:
			return fmt.Errorf("link state: unknown role %#x", b)
		}
		s.HasWhatAmI = true
	}
	if options&linkStateLOC != 0 {
		n, err := count("locators")
		if err != nil {
			return err
		}
		s.Locators = []string{}
		for range n {
			loc, err := r.DecodeStringZ8()
			if err != nil {
				return fmt.Errorf("link state: locator: %w", err)
			}
			s.Locators = append(s.Locators, loc)
		}
	}
	n, err := count("links")
	if err != nil {
		return err
	}
	for range n {
		l, err := r.DecodeZ64()
		if err != nil {
			return fmt.Errorf("link state: link: %w", err)
		}
		s.Links = append(s.Links, l)
	}
	if options&linkStateWGT != 0 {
		for range n {
			if _, err := r.DecodeZ16(); err != nil {
				return fmt.Errorf("link state: weight: %w", err)
			}
		}
	}
	return nil
}
