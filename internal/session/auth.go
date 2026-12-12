package session

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha3"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/transport"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// The auth extension of INIT and OPEN carries, in its ZBuf, a chain of
// sub-extensions, one per authentication method. Only user/password is
// implemented. Wire format follows zenoh-transport's
// unicast/establishment/ext/auth:
//
//	INIT SYN  auth{usrpwd: Unit}              initiator has credentials
//	INIT ACK  auth{usrpwd: Z64 nonce}         responder's challenge
//	OPEN SYN  auth{usrpwd: ZBuf user, hmac}   hmac = HMAC-SHA3-256(key=nonce LE, password)
//	OPEN ACK  auth{usrpwd: Unit}              accepted
const (
	extIDAuth    byte = 0x3
	authIDUsrPwd byte = 0x2
)

// UsrPwd configures user/password authentication, zenoh's
// transport/auth/usrpwd. A nil *UsrPwd disables it.
type UsrPwd struct {
	// User and Password are sent when this side opens a session. Both
	// empty means it presents no credentials.
	User, Password []byte
	// Dictionary maps the users accepted on incoming sessions to their
	// passwords.
	Dictionary map[string][]byte
}

func (a *UsrPwd) hasCredentials() bool { return a != nil && len(a.User) > 0 }

// A responder fails the handshake with one of these, so a listening peer
// can tell authentication failures apart from other handshake errors.
var (
	// ErrAuthRejected reports credentials the responder did not accept.
	ErrAuthRejected = errors.New("usrpwd: invalid user or password")
	// ErrAuthMissing reports a peer that skipped user/password
	// authentication.
	ErrAuthMissing = errors.New("usrpwd: peer did not send the user/password extension")
)

// sendAuthClose ends a handshake that failed authentication the way
// zenoh-rust does: a link-level CLOSE with the generic reason.
func sendAuthClose(link transport.Link) error {
	return writeTransport(link, &wire.Close{Session: false, Reason: CloseReasonGeneric})
}

// usrpwdHMAC is the proof of the password for a nonce.
func usrpwdHMAC(nonce uint64, password []byte) []byte {
	var key [8]byte
	binary.LittleEndian.PutUint64(key[:], nonce)
	m := hmac.New(func() hash.Hash { return sha3.New256() }, key[:])
	m.Write(password)
	return m.Sum(nil)
}

// authExt wraps sub-extensions into the auth extension.
func authExt(sub codec.Extension) (codec.Extension, error) {
	w := codec.NewWriter(64)
	if err := w.EncodeExtensions([]codec.Extension{sub}); err != nil {
		return codec.Extension{}, err
	}
	return codec.Extension{
		Header: codec.ExtHeader{ID: extIDAuth, Encoding: codec.ExtEncZBuf},
		ZBuf:   w.Bytes(),
	}, nil
}

// findUsrPwd returns the user/password sub-extension of the auth
// extension in exts, or nil if there is none. Each handshake step uses one
// encoding; a sub-extension in another one is malformed.
func findUsrPwd(exts []codec.Extension, enc codec.ExtEncoding) (*codec.Extension, error) {
	auth := codec.FindExt(exts, extIDAuth)
	if auth == nil || len(auth.ZBuf) == 0 {
		return nil, nil
	}
	subs, err := codec.NewReader(auth.ZBuf).DecodeExtensions()
	if err != nil {
		return nil, fmt.Errorf("usrpwd: auth extension: %w", err)
	}
	sub := codec.FindExt(subs, authIDUsrPwd)
	if sub != nil && sub.Header.Encoding != enc {
		return nil, fmt.Errorf("usrpwd: sub-extension encoded as %v, want %v", sub.Header.Encoding, enc)
	}
	return sub, nil
}

// usrpwdInitSynExt announces that the initiator will authenticate.
func usrpwdInitSynExt() (codec.Extension, error) {
	return authExt(codec.Extension{Header: codec.ExtHeader{ID: authIDUsrPwd, Encoding: codec.ExtEncUnit}})
}

// usrpwdOpenSynExt answers the responder's challenge from its INIT ACK.
func usrpwdOpenSynExt(a *UsrPwd, initAckExts []codec.Extension) (codec.Extension, error) {
	sub, err := findUsrPwd(initAckExts, codec.ExtEncZ64)
	if err != nil {
		return codec.Extension{}, err
	}
	if sub == nil {
		return codec.Extension{}, errors.New("usrpwd: peer does not use user/password authentication")
	}
	w := codec.NewWriter(64)
	if err := w.EncodeBytesZ32(a.User); err != nil {
		return codec.Extension{}, err
	}
	if err := w.EncodeBytesZ32(usrpwdHMAC(sub.Z64, a.Password)); err != nil {
		return codec.Extension{}, err
	}
	return authExt(codec.Extension{
		Header: codec.ExtHeader{ID: authIDUsrPwd, Encoding: codec.ExtEncZBuf},
		ZBuf:   w.Bytes(),
	})
}

// checkUsrPwdOpenAck confirms the responder accepted our credentials.
func checkUsrPwdOpenAck(openAckExts []codec.Extension) error {
	sub, err := findUsrPwd(openAckExts, codec.ExtEncUnit)
	if err != nil {
		return err
	}
	if sub == nil {
		return ErrAuthMissing
	}
	return nil
}

// usrpwdChallenge checks that the initiator announced user/password
// authentication and returns the nonce and the INIT ACK extension that
// carries it.
func usrpwdChallenge(initSynExts []codec.Extension) (uint64, codec.Extension, error) {
	sub, err := findUsrPwd(initSynExts, codec.ExtEncUnit)
	if err != nil {
		return 0, codec.Extension{}, fmt.Errorf("%w: %w", ErrAuthRejected, err)
	}
	if sub == nil {
		return 0, codec.Extension{}, ErrAuthMissing
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 0, codec.Extension{}, fmt.Errorf("usrpwd: nonce: %w", err)
	}
	nonce := binary.LittleEndian.Uint64(b[:])
	ext, err := authExt(codec.NewZ64Ext(authIDUsrPwd, false, nonce))
	return nonce, ext, err
}

// verifyUsrPwd checks the initiator's OPEN SYN proof against the
// dictionary and returns the OPEN ACK extension.
func verifyUsrPwd(a *UsrPwd, nonce uint64, openSynExts []codec.Extension) (codec.Extension, error) {
	sub, err := findUsrPwd(openSynExts, codec.ExtEncZBuf)
	if err != nil {
		return codec.Extension{}, fmt.Errorf("%w: %w", ErrAuthRejected, err)
	}
	if sub == nil {
		return codec.Extension{}, ErrAuthMissing
	}
	r := codec.NewReader(sub.ZBuf)
	user, err := r.DecodeBytesZ32()
	if err != nil {
		return codec.Extension{}, fmt.Errorf("%w: user: %w", ErrAuthRejected, err)
	}
	proof, err := r.DecodeBytesZ32()
	if err != nil {
		return codec.Extension{}, fmt.Errorf("%w: hmac: %w", ErrAuthRejected, err)
	}
	// Compute the HMAC for unknown users too, so the time to reject does
	// not tell which users exist.
	password, ok := a.Dictionary[string(user)]
	match := hmac.Equal(proof, usrpwdHMAC(nonce, password))
	if !ok || !match {
		return codec.Extension{}, ErrAuthRejected
	}
	return authExt(codec.Extension{Header: codec.ExtHeader{ID: authIDUsrPwd, Encoding: codec.ExtEncUnit}})
}
