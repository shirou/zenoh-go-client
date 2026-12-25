package link

// TLSOptions holds the tls and wss settings with every certificate and key
// already loaded as PEM. Field meanings follow zenoh's
// transport/link/tls config keys.
type TLSOptions struct {
	// RootCA verifies the remote side: the server when dialing, the client
	// certificate when listening with EnableMTLS. Empty uses the system
	// roots.
	RootCA []byte

	// ListenCert / ListenKey are presented to clients. Listening fails
	// without them.
	ListenCert []byte
	ListenKey  []byte

	// ConnectCert / ConnectKey are presented to servers when EnableMTLS is
	// set. Dialing with EnableMTLS fails without them.
	ConnectCert []byte
	ConnectKey  []byte

	// EnableMTLS makes the listener demand a client certificate signed by
	// RootCA, and the dialer present ConnectCert.
	EnableMTLS bool

	// VerifyName checks that the server certificate names the host in the
	// locator. With it off the chain is still verified against RootCA.
	VerifyName bool

	// CloseOnExpiration closes a link when the first certificate in the
	// peer's chain expires.
	CloseOnExpiration bool
}
