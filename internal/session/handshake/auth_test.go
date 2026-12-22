package handshake

import (
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// TestUsrPwdHMAC pins the proof to HMAC-SHA3-256 keyed with the nonce in
// little-endian, which is what zenohd verifies. The expected value comes
// from Python: hmac.new(struct.pack('<Q', nonce), b'secret', hashlib.sha3_256).
func TestUsrPwdHMAC(t *testing.T) {
	got := hex.EncodeToString(usrpwdHMAC(0x0123456789abcdef, []byte("secret")))
	const want = "739007695761d7cae64d2f14e3bd55cffc36d0e365aba5341e0ac296acaa029d"
	if got != want {
		t.Errorf("hmac = %s, want %s", got, want)
	}
}

// handshakeWithAuth runs both sides of a handshake over a pipe and
// returns their errors.
func handshakeWithAuth(t *testing.T, initiator, responder *UsrPwd) (initErr, respErr error) {
	t.Helper()
	initCfg := testConfig(wire.WhatAmIClient, 0x01)
	initCfg.UsrPwd = initiator
	respCfg := testConfig(wire.WhatAmIPeer, 0x02)
	respCfg.UsrPwd = responder
	i, r := runBoth(t, initCfg, respCfg)
	return i.err, r.err
}

// TestFindUsrPwdChecksEncoding: each handshake step carries the
// sub-extension in one encoding; another one is malformed, not a match.
func TestFindUsrPwdChecksEncoding(t *testing.T) {
	ext, err := authExt(codec.NewZ64Ext(authIDUsrPwd, false, 7))
	if err != nil {
		t.Fatal(err)
	}
	exts := []codec.Extension{ext}
	if sub, err := findUsrPwd(exts, codec.ExtEncZ64); err != nil || sub == nil || sub.Z64 != 7 {
		t.Fatalf("Z64: sub = %+v, err = %v", sub, err)
	}
	if err := checkUsrPwdOpenAck(exts); err == nil {
		t.Error("OPEN ACK with a Z64 sub-extension was accepted")
	}
}

func TestUsrPwdHandshake(t *testing.T) {
	dict := map[string][]byte{"alice": []byte("secret")}
	responder := &UsrPwd{Dictionary: dict}

	t.Run("accepted", func(t *testing.T) {
		initErr, respErr := handshakeWithAuth(t, &UsrPwd{User: []byte("alice"), Password: []byte("secret")}, responder)
		if initErr != nil || respErr != nil {
			t.Fatalf("initiator: %v, responder: %v", initErr, respErr)
		}
	})
	for _, tc := range []struct {
		name      string
		initiator *UsrPwd
		respErr   error
	}{
		{"wrong password", &UsrPwd{User: []byte("alice"), Password: []byte("guess")}, ErrAuthRejected},
		{"unknown user", &UsrPwd{User: []byte("mallory"), Password: []byte("secret")}, ErrAuthRejected},
		{"no credentials", nil, ErrAuthMissing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initErr, respErr := handshakeWithAuth(t, tc.initiator, responder)
			if !errors.Is(respErr, tc.respErr) {
				t.Errorf("responder err = %v, want %v", respErr, tc.respErr)
			}
			// zenoh-rust refuses with a generic CLOSE.
			wantCloseReason(t, "initiator", initErr, wire.CloseReasonGeneric)
		})
	}

	t.Run("responder without authentication", func(t *testing.T) {
		initErr, _ := handshakeWithAuth(t, &UsrPwd{User: []byte("alice"), Password: []byte("secret")}, nil)
		if initErr == nil || !strings.Contains(initErr.Error(), "does not use user/password") {
			t.Fatalf("initiator err = %v, want the peer to be refused for skipping authentication", initErr)
		}
	})
}
