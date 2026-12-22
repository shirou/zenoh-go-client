package zenoh

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/shirou/zenoh-go-client/internal/json5"
)

// Config is the session configuration. Field names align with the
// corresponding Rust `DEFAULT_CONFIG.json5` key paths so that values can be
// populated programmatically or via NewConfigFromString / InsertJSON5.
type Config struct {
	// Mode selects the session role. Zero value (ModeClient) preserves
	// pre-peer-mode behaviour. ModePeer enables incoming Listener
	// acceptance and outbound peer discovery via Scout.
	Mode SessionMode

	// Endpoints is the ordered list of locator strings (e.g.
	// "tcp/127.0.0.1:7447") to try when opening the session.
	Endpoints []string

	// OneOfEndpoints are groups of alternative locators, most preferred
	// first (a "oneOf" entry of connect/endpoints). In peer mode each group
	// gets a single link, to its first locator that answers; when that
	// link is lost the group is dialled again from its first locator. A
	// client has one link in any case and tries the groups' locators in
	// order after Endpoints. A udp/ locator joins no multicast group here
	// and is passed over like any locator that cannot be dialled. Mixing
	// tls/ and tcp/ in a group lets the link fall back to an unencrypted
	// one.
	OneOfEndpoints []EndpointGroup

	// ListenEndpoints, set in peer/router mode, is the ordered list of
	// locator strings the session binds for incoming connections (e.g.
	// "tcp/0.0.0.0:7447"). Ignored in client mode.
	ListenEndpoints []string

	// ZID is the local ZenohID, written as zenoh-rust prints it: a
	// non-zero hexadecimal number of at most 128 bits, most significant first
	// (see NewIdFromHex). Earlier versions of this client took the hex as
	// raw wire bytes, so the same string now gives the reversed bytes.
	// Empty means "generate a random ID at Open time".
	ZID string

	// ReconnectInitial / ReconnectMax / ReconnectFactor control the
	// exponential backoff used when the link drops. Zero values fall
	// back to Rust-compatible defaults (1s / 4s / 2.0).
	ReconnectInitial time.Duration
	ReconnectMax     time.Duration
	ReconnectFactor  float64

	// Scouting governs SCOUT/HELLO discovery via Scout. The zero value
	// selects multicast-enabled scouting on 224.0.0.224:7446 with a 3s
	// timeout, matching zenoh-rust defaults.
	Scouting ScoutingConfig

	// AutoconnectMask is the role bitmap consulted in peer mode when
	// Scouting receives a HELLO: discovered peers whose WhatAmI matches
	// the mask are auto-dialled. Zero value falls back to WhatDefault
	// (router|peer) at session open time.
	AutoconnectMask What

	// TLS configures tls/ endpoints, both dialed and listened on.
	TLS TLSConfig

	// Auth configures session authentication.
	Auth AuthConfig

	// Compression enables LZ4 compression of unicast batches
	// (transport/unicast/compression/enabled). It is used on a link only
	// when the other side enables it too; zenohd leaves it off by default.
	Compression bool

	// MulticastQoS makes the multicast transport carry per-priority lanes:
	// JOIN advertises an SN for every priority and each FRAME names its
	// priority (transport/multicast/qos/enabled). Off by default, as in
	// zenoh-rust, whose multicast transport ignores a JOIN with QoS unless
	// it enables QoS too. Enable it on every node of the group or none: a
	// zenoh-rust peer that enables it panics on the first FRAME from a
	// peer that does not (it indexes a per-priority table it built with
	// one entry).
	MulticastQoS bool

	// DisableKeyAliases makes Publishers and Queriers send their key in
	// full on every message instead of declaring it once with D_KEYEXPR
	// and naming it by a short id. For a peer or tool that mishandles
	// aliases; zenoh-rust has no such setting.
	DisableKeyAliases bool

	// Namespace is a key without wildcards under which the session keeps
	// all its keys (namespace). A Put on "a" goes out on "<namespace>/a",
	// and the session sees a sample on "<namespace>/a" as one on "a" and
	// nothing from outside the namespace. This includes queries, replies
	// and liveliness tokens. "" means none.
	Namespace string

	// TimestampCallback, if set, provides the timestamps the session adds
	// to messages with a TimestampInstrumentation, in place of the ones
	// Session.NewTimestamp returns. Receivers get the bytes from
	// TimestampStackRecord.Custom; without bytes no record is added. It is
	// called for each message on the sending or receiving goroutine, also
	// concurrently, so it must be quick and must not use the session.
	TimestampCallback func(TimestampContext) []byte `json:"-"`
}

// EndpointGroup lists alternative locators for one link, most preferred
// first. See Config.OneOfEndpoints.
type EndpointGroup []string

// SessionMode selects the local role advertised in INIT/OPEN handshakes
// and JOIN messages.
type SessionMode uint8

const (
	// ModeClient is the default. The session connects to one router or
	// peer at a time and does not accept incoming connections.
	ModeClient SessionMode = iota
	// ModePeer accepts incoming connections, dials configured endpoints,
	// and (when scouting is enabled) auto-connects to discovered peers.
	ModePeer
	// ModeRouter is reserved; the parser accepts the value but the
	// runtime currently rejects it because routing logic is not
	// implemented.
	ModeRouter
)

// String implements fmt.Stringer for SessionMode.
func (m SessionMode) String() string {
	switch m {
	case ModeClient:
		return "client"
	case ModePeer:
		return "peer"
	case ModeRouter:
		return "router"
	default:
		return fmt.Sprintf("unknown(%d)", uint8(m))
	}
}

// AsWhatAmI converts the local SessionMode to the WhatAmI value used in
// INIT/OPEN/JOIN handshakes.
func (m SessionMode) AsWhatAmI() WhatAmI {
	switch m {
	case ModePeer:
		return WhatAmIPeer
	case ModeRouter:
		return WhatAmIRouter
	default:
		return WhatAmIClient
	}
}

// MulticastMode selects whether Scout transmits to the multicast group.
// The zero value (MulticastAuto) enables multicast on the default group.
type MulticastMode uint8

const (
	// MulticastAuto sends to MulticastAddress (or the default group when empty).
	MulticastAuto MulticastMode = iota
	// MulticastOff suppresses multicast; only UnicastAddresses are used.
	MulticastOff
)

// ScoutingConfig is the subset of scouting settings honoured by Scout.
// Field names align with the Rust `scouting/*` config keys so the same
// configuration can be shared across implementations.
type ScoutingConfig struct {
	// MulticastMode selects whether multicast transmission is enabled.
	MulticastMode MulticastMode

	// MulticastAddress is the "host:port" UDP target (or "udp/host:port").
	// For IPv6 use the bracketed form, e.g. "[ff02::224]:7446".
	// Empty = default (224.0.0.224:7446).
	MulticastAddress string

	// MulticastInterface names the outgoing network interface (e.g. "eth0")
	// for multicast SCOUT and group membership. Empty = OS default.
	MulticastInterface string

	// MulticastTTL sets the multicast hop limit. 0 = OS default (typically
	// 1, i.e. link-local only).
	MulticastTTL int

	// MulticastListen, when true, opens an additional socket bound to the
	// multicast group + port so periodic HELLO advertisements from other
	// peers are observed. Unicast replies to our own SCOUT are received
	// regardless of this flag.
	MulticastListen bool

	// Timeout is the overall Scout duration. 0 = default (3s).
	Timeout time.Duration
}

// NewConfig returns a Config with no endpoints. Caller fills in fields as
// needed.
func NewConfig() Config { return Config{} }

// WithEndpoint returns a copy of c with endpoint appended.
func (c Config) WithEndpoint(endpoint string) Config {
	out := c
	out.Endpoints = append(append([]string(nil), c.Endpoints...), endpoint)
	return out
}

// WithOneOf returns a copy of c with a group of alternative locators, most
// preferred first, appended to OneOfEndpoints.
func (c Config) WithOneOf(locators ...string) Config {
	out := c
	out.OneOfEndpoints = append(slices.Clone(c.OneOfEndpoints), slices.Clone(locators))
	return out
}

// connectLocators returns every locator the session may dial, in the order
// a client tries them.
func (c Config) connectLocators() []string {
	out := slices.Clone(c.Endpoints)
	for _, group := range c.OneOfEndpoints {
		out = append(out, group...)
	}
	return out
}

// Rust-compatible config key paths. These mirror the names in
// zenoh-rust's `DEFAULT_CONFIG.json5`; kept here so the walker tree below
// reads like a schema map rather than a string pile.
const (
	keyMode                 = "mode"
	keyNamespace            = "namespace"
	keyID                   = "id"
	keyConnect              = "connect"
	keyScouting             = "scouting"
	keyEndpoints            = "endpoints"
	keyStrategy             = "strategy"
	keyLocators             = "locators"
	keyRetry                = "retry"
	keyPeriodInitMs         = "period_init_ms"
	keyPeriodMaxMs          = "period_max_ms"
	keyPeriodIncreaseFactor = "period_increase_factor"
	keyTimeout              = "timeout"
	keyMulticast            = "multicast"
	keyEnabled              = "enabled"
	keyAddress              = "address"
	keyInterface            = "interface"
	keyTTL                  = "ttl"
	keyListen               = "listen"
	keyAutoconnect          = "autoconnect"
	keyTransport            = "transport"
	keyLink                 = "link"
	keyTLS                  = "tls"
	keyAuth                 = "auth"
	keyUsrPwd               = "usrpwd"
	keyUser                 = "user"
	keyPassword             = "password"
	keyDictionaryFile       = "dictionary_file"
	keyUnicast              = "unicast"
	keyCompression          = "compression"
	keyQoS                  = "qos"

	keyRootCACertificate        = "root_ca_certificate"
	keyRootCACertificateBase64  = "root_ca_certificate_base64"
	keyListenCertificate        = "listen_certificate"
	keyListenCertificateBase64  = "listen_certificate_base64"
	keyListenPrivateKey         = "listen_private_key"
	keyListenPrivateKeyBase64   = "listen_private_key_base64"
	keyConnectCertificate       = "connect_certificate"
	keyConnectCertificateBase64 = "connect_certificate_base64"
	keyConnectPrivateKey        = "connect_private_key"
	keyConnectPrivateKeyBase64  = "connect_private_key_base64"
	keyEnableMTLS               = "enable_mtls"
	keyVerifyNameOnConnect      = "verify_name_on_connect"
	keyCloseLinkOnExpiration    = "close_link_on_expiration"
)

// NewConfigFromString parses a JSON5 config document into a Config, using
// the same key names as zenoh-rust's `DEFAULT_CONFIG.json5`. Keys the pure-Go
// client does not yet understand are silently ignored; keys with the wrong
// value type surface as an error.
//
// Currently recognised keys:
//
//	mode                                    // "client" or "peer"; Open rejects "router"
//	namespace                               // string, or null for none
//	id                                      // ZenohID as lowercase hex
//	connect/endpoints                       // [](string or group), per role
//	connect/retry/period_init_ms            // number, ms, per role
//	connect/retry/period_max_ms             // number, ms, per role
//	connect/retry/period_increase_factor    // number, per role
//	listen/endpoints                        // []string, per role
//	scouting/timeout                        // number, ms
//	scouting/multicast/enabled              // bool
//	scouting/multicast/address              // string
//	scouting/multicast/interface            // string ("auto" is treated as unset)
//	scouting/multicast/ttl                  // number
//	scouting/multicast/listen               // bool, per role
//	scouting/multicast/autoconnect          // []string of roles, per role
//	transport/unicast/compression/enabled             // bool
//	transport/multicast/qos/enabled                   // bool
//	transport/link/tls/root_ca_certificate[_base64]   // string
//	transport/link/tls/listen_certificate[_base64]    // string
//	transport/link/tls/listen_private_key[_base64]    // string
//	transport/link/tls/connect_certificate[_base64]   // string
//	transport/link/tls/connect_private_key[_base64]   // string
//	transport/link/tls/enable_mtls                    // bool
//	transport/link/tls/verify_name_on_connect         // bool
//	transport/link/tls/close_link_on_expiration       // bool
//	transport/auth/usrpwd/user                        // string
//	transport/auth/usrpwd/password                    // string
//	transport/auth/usrpwd/dictionary_file             // string
//
// A key marked "per role" takes either one value or an object with a value
// for each of router, peer and client, of which the one for mode is used.
// A role the object leaves out gets the default.
//
// A group in connect/endpoints is {strategy: "oneOf" or "allOf", locators:
// []string}. See Config.OneOfEndpoints for "oneOf"; the locators of an
// "allOf" group are the same as separate entries.
func NewConfigFromString(s string) (Config, error) {
	v, err := json5.Parse(s)
	if err != nil {
		return Config{}, err
	}
	root, ok := v.(map[string]any)
	if !ok {
		return Config{}, fmt.Errorf("zenoh: config root must be a JSON object")
	}
	var c Config
	if err := applyConfig(&c, root); err != nil {
		return Config{}, err
	}
	return c, nil
}

// NewConfigFromFile loads and parses a JSON5 config file. See
// NewConfigFromString for the recognised key set.
func NewConfigFromFile(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("zenoh: read config %q: %w", path, err)
	}
	return NewConfigFromString(string(data))
}

// InsertJSON5 parses jsonValue as a JSON5 value and assigns it to the config
// key addressed by keyPath. keyPath uses "/" as the separator and mirrors the
// nested structure of the Rust config schema (e.g.
// "scouting/multicast/enabled" or "connect/endpoints"). An unknown top-level
// or nested segment returns an error so typos are caught eagerly.
//
// A value given per role is resolved with the Mode c has at the time, so
// insert "mode" first.
func (c *Config) InsertJSON5(keyPath, jsonValue string) error {
	v, err := json5.Parse(jsonValue)
	if err != nil {
		return err
	}
	segs := strings.Split(keyPath, "/")
	if len(segs) == 0 || segs[0] == "" {
		return fmt.Errorf("zenoh: InsertJSON5: empty key path")
	}
	return applyKey(c, segs, v)
}

// applyConfig walks a parsed JSON5 root and populates c. Unknown top-level
// or nested keys are ignored so a config aimed at zenoh-rust (which defines
// many more keys than we implement) can be fed in without modification; a
// value of the wrong shape at a recognised key is always an error.
//
// InsertJSON5 follows the same walker but rejects unknown leaf keys because
// callers addressing a specific path almost always mean to type a key we
// know about; silently dropping their write would mask typos.
//
// `mode` is processed first so that perRole can read the local role.
func applyConfig(c *Config, root map[string]any) error {
	if v, ok := root[keyMode]; ok {
		if err := applyKey(c, []string{keyMode}, v); err != nil {
			return err
		}
	}
	for k, v := range root {
		if k == keyMode {
			continue
		}
		if err := applyKey(c, []string{k}, v); err != nil && !isUnknownKey(err) {
			return err
		}
	}
	return nil
}

// unknownKeyError flags a leaf that no handler recognised. The error type is
// what lets applyConfig distinguish "forward-compat, ignore" from real value
// errors.
type unknownKeyError struct{ path string }

func (e unknownKeyError) Error() string {
	return fmt.Sprintf("zenoh: unknown config key %q", e.path)
}

func isUnknownKey(err error) bool { _, ok := errors.AsType[unknownKeyError](err); return ok }

// applyKey dispatches one path (e.g. ["scouting", "multicast", "enabled"])
// into the appropriate setter. The path form lets the same walker service
// both whole-document parsing and InsertJSON5's single-key writes.
func applyKey(c *Config, path []string, v any) error {
	joined := strings.Join(path, "/")
	switch path[0] {
	case keyMode:
		return leafString(path, v, joined, func(s string) error {
			switch s {
			case "", "client":
				c.Mode = ModeClient
			case "peer":
				c.Mode = ModePeer
			case "router":
				c.Mode = ModeRouter
			default:
				return fmt.Errorf("zenoh: mode %q not supported", s)
			}
			return nil
		})
	case keyID:
		return leafString(path, v, joined, func(s string) error { c.ZID = s; return nil })
	case keyConnect:
		return walk(c, path, v, connectHandlers)
	case keyListen:
		return walk(c, path, v, listenHandlers)
	case keyNamespace:
		if len(path) != 1 {
			return unknownKeyError{joined}
		}
		return optionalString(func(c *Config) *string { return &c.Namespace })(c, v, joined)
	case keyScouting:
		return walk(c, path, v, scoutingHandlers)
	case keyTransport:
		return walk(c, path, v, transportHandlers)
	default:
		return unknownKeyError{joined}
	}
}

// leaf is the shape every config key ends in: coerce the JSON value and
// stuff it into the Config. Each entry in connectHandlers / scoutingHandlers
// is either a leaf or a subtree (another handlers map).
type leaf func(c *Config, v any, path string) error

type subtree map[string]any // values are leaf, subtree or strictSubtree

// strictSubtree is a subtree whose unknown keys are errors rather than
// ignored. It guards settings where a misspelt key would silently turn a
// protection off.
type strictSubtree subtree

// asSubtree returns n as a subtree and whether it is strict.
func asSubtree(n any) (tree subtree, strict, ok bool) {
	switch t := n.(type) {
	case subtree:
		return t, false, true
	case strictSubtree:
		return subtree(t), true, true
	}
	return nil, false, false
}

// perRole lets l's value also be given as {router: ..., peer: ...,
// client: ...}. The value for c.Mode is applied; without one the setting
// goes back to its default, so reset must clear every field l sets. The
// values of the other roles are only checked.
func perRole(l leaf, reset func(*Config)) leaf {
	return func(c *Config, v any, p string) error {
		roles, ok := v.(map[string]any)
		if !ok {
			return l(c, v, p)
		}
		for k := range roles {
			if k != "router" && k != "peer" && k != "client" {
				return fmt.Errorf("zenoh: %s/%s: unknown role key (want router/peer/client)", p, k)
			}
		}
		out := *c
		reset(&out)
		for _, mode := range []SessionMode{ModeRouter, ModePeer, ModeClient} {
			role := mode.String()
			// null stands for a role that is left out, as in zenoh-rust.
			if roles[role] == nil {
				continue
			}
			var other Config
			dst := &other
			if mode == c.Mode {
				dst = &out
			}
			err := l(dst, roles[role], p+"/"+role)
			if _, ok := errors.AsType[unsupportedValueError](err); ok && mode != c.Mode {
				continue // valid for zenoh-rust, and not used here
			}
			if err != nil {
				return err
			}
		}
		*c = out
		return nil
	}
}

var listenHandlers = subtree{
	keyEndpoints: perRole(func(c *Config, v any, p string) error {
		eps, err := asStringSlice(v, p)
		if err != nil {
			return err
		}
		c.ListenEndpoints = eps
		return nil
	}, func(c *Config) { c.ListenEndpoints = nil }),
}

var connectHandlers = subtree{
	keyEndpoints: perRole(func(c *Config, v any, p string) error {
		// A client has one link in any case, so it needs no groups. In one
		// list the locators keep the order the document gives them.
		eps, groups, err := parseConnectEndpoints(v, p, c.Mode != ModeClient)
		if err != nil {
			return err
		}
		c.Endpoints, c.OneOfEndpoints = eps, groups
		return nil
	}, func(c *Config) { c.Endpoints, c.OneOfEndpoints = nil, nil }),
	keyRetry: subtree{
		keyPeriodInitMs: perRole(func(c *Config, v any, p string) error {
			ms, err := asRetryMillis(v, p)
			if err != nil {
				return err
			}
			c.ReconnectInitial = time.Duration(ms) * time.Millisecond
			return nil
		}, func(c *Config) { c.ReconnectInitial = 0 }),
		keyPeriodMaxMs: perRole(func(c *Config, v any, p string) error {
			ms, err := asRetryMillis(v, p)
			if err != nil {
				return err
			}
			c.ReconnectMax = time.Duration(ms) * time.Millisecond
			return nil
		}, func(c *Config) { c.ReconnectMax = 0 }),
		keyPeriodIncreaseFactor: perRole(func(c *Config, v any, p string) error {
			f, err := asFloat(v, p)
			if err != nil {
				return err
			}
			c.ReconnectFactor = f
			return nil
		}, func(c *Config) { c.ReconnectFactor = 0 }),
	},
}

var scoutingHandlers = subtree{
	keyTimeout: leaf(func(c *Config, v any, p string) error {
		ms, err := asUint(v, p)
		if err != nil {
			return err
		}
		c.Scouting.Timeout = time.Duration(ms) * time.Millisecond
		return nil
	}),
	keyMulticast: subtree{
		keyEnabled: leaf(func(c *Config, v any, p string) error {
			b, err := asBool(v, p)
			if err != nil {
				return err
			}
			if b {
				c.Scouting.MulticastMode = MulticastAuto
			} else {
				c.Scouting.MulticastMode = MulticastOff
			}
			return nil
		}),
		keyAddress: leaf(func(c *Config, v any, p string) error {
			s, err := asString(v, p)
			if err != nil {
				return err
			}
			c.Scouting.MulticastAddress = s
			return nil
		}),
		keyInterface: leaf(func(c *Config, v any, p string) error {
			s, err := asString(v, p)
			if err != nil {
				return err
			}
			if s == "auto" {
				s = ""
			}
			c.Scouting.MulticastInterface = s
			return nil
		}),
		keyTTL: leaf(func(c *Config, v any, p string) error {
			n, err := asUint(v, p)
			if err != nil {
				return err
			}
			c.Scouting.MulticastTTL = int(n)
			return nil
		}),
		keyListen: perRole(func(c *Config, v any, p string) error {
			b, err := asBool(v, p)
			if err != nil {
				return err
			}
			c.Scouting.MulticastListen = b
			return nil
		}, func(c *Config) { c.Scouting.MulticastListen = false }),
		keyAutoconnect: perRole(func(c *Config, v any, p string) error {
			mask, err := parseAutoconnect(v, p)
			if err != nil {
				return err
			}
			c.AutoconnectMask = mask
			return nil
		}, func(c *Config) { c.AutoconnectMask = 0 }),
	},
}

var transportHandlers = subtree{
	keyUnicast: subtree{
		keyCompression: subtree{
			keyEnabled: leaf(func(c *Config, v any, p string) error {
				b, err := asBool(v, p)
				if err != nil {
					return err
				}
				c.Compression = b
				return nil
			}),
		},
	},
	keyMulticast: subtree{
		keyQoS: subtree{
			keyEnabled: leaf(func(c *Config, v any, p string) error {
				b, err := asBool(v, p)
				if err != nil {
					return err
				}
				c.MulticastQoS = b
				return nil
			}),
		},
	},
	keyLink: subtree{
		keyTLS: subtree{
			keyRootCACertificate:        tlsString(func(t *TLSConfig) *string { return &t.RootCACertificate }),
			keyRootCACertificateBase64:  tlsString(func(t *TLSConfig) *string { return &t.RootCACertificateBase64 }),
			keyListenCertificate:        tlsString(func(t *TLSConfig) *string { return &t.ListenCertificate }),
			keyListenCertificateBase64:  tlsString(func(t *TLSConfig) *string { return &t.ListenCertificateBase64 }),
			keyListenPrivateKey:         tlsString(func(t *TLSConfig) *string { return &t.ListenPrivateKey }),
			keyListenPrivateKeyBase64:   tlsString(func(t *TLSConfig) *string { return &t.ListenPrivateKeyBase64 }),
			keyConnectCertificate:       tlsString(func(t *TLSConfig) *string { return &t.ConnectCertificate }),
			keyConnectCertificateBase64: tlsString(func(t *TLSConfig) *string { return &t.ConnectCertificateBase64 }),
			keyConnectPrivateKey:        tlsString(func(t *TLSConfig) *string { return &t.ConnectPrivateKey }),
			keyConnectPrivateKeyBase64:  tlsString(func(t *TLSConfig) *string { return &t.ConnectPrivateKeyBase64 }),
			keyEnableMTLS:               tlsBool(func(t *TLSConfig, b bool) { t.EnableMTLS = b }),
			keyVerifyNameOnConnect:      tlsBool(func(t *TLSConfig, b bool) { t.SkipNameVerification = !b }),
			keyCloseLinkOnExpiration:    tlsBool(func(t *TLSConfig, b bool) { t.CloseLinkOnExpiration = b }),
		},
	},
	keyAuth: subtree{
		// A misspelt dictionary_file would leave a listening peer open
		// to anyone.
		keyUsrPwd: strictSubtree{
			keyUser:           usrpwdString(func(u *UsrPwdConfig) *string { return &u.User }),
			keyPassword:       usrpwdString(func(u *UsrPwdConfig) *string { return &u.Password }),
			keyDictionaryFile: usrpwdString(func(u *UsrPwdConfig) *string { return &u.DictionaryFile }),
		},
	},
}

// tlsString is a leaf for an optional string under transport/link/tls.
func tlsString(field func(*TLSConfig) *string) leaf {
	return optionalString(func(c *Config) *string { return field(&c.TLS) })
}

// usrpwdString is a leaf for an optional string under
// transport/auth/usrpwd.
func usrpwdString(field func(*UsrPwdConfig) *string) leaf {
	return optionalString(func(c *Config) *string { return field(&c.Auth.UsrPwd) })
}

// optionalString is a leaf for a string whose "" means "not configured".
// rust's DEFAULT_CONFIG.json5 writes unset entries as null, so null
// clears the field instead of failing the type check.
func optionalString(field func(*Config) *string) leaf {
	return func(c *Config, v any, p string) error {
		if v == nil {
			*field(c) = ""
			return nil
		}
		s, err := asString(v, p)
		if err != nil {
			return err
		}
		// "" would read as "not configured", so an empty root CA (say, an
		// unexpanded variable) would silently trust the system roots.
		if s == "" {
			return fmt.Errorf("zenoh: %s: empty string; omit the key or use null to leave it unset", p)
		}
		*field(c) = s
		return nil
	}
}

// tlsBool is a leaf for a bool under transport/link/tls. null, which
// rust's DEFAULT_CONFIG.json5 uses for "unset", leaves the field as it is.
func tlsBool(set func(*TLSConfig, bool)) leaf {
	return func(c *Config, v any, p string) error {
		if v == nil {
			return nil
		}
		b, err := asBool(v, p)
		if err != nil {
			return err
		}
		set(&c.TLS, b)
		return nil
	}
}

// parseConnectEndpoints splits the connect/endpoints array into the
// locators that each get a link and the "oneOf" groups. With keepGroups
// false the locators of every group go into eps. A group without locators
// connects to nothing and is dropped.
func parseConnectEndpoints(v any, p string, keepGroups bool) (eps []string, groups []EndpointGroup, err error) {
	arr, err := asArray(v, p)
	if err != nil {
		return nil, nil, err
	}
	eps = make([]string, 0, len(arr))
	for i, e := range arr {
		p := fmt.Sprintf("%s[%d]", p, i)
		switch t := e.(type) {
		case string:
			eps = append(eps, t)
		case map[string]any:
			strategy, err := asString(t[keyStrategy], p+"/"+keyStrategy)
			if err != nil {
				return nil, nil, err
			}
			locators, err := asStringSlice(t[keyLocators], p+"/"+keyLocators)
			if err != nil {
				return nil, nil, err
			}
			switch {
			case strategy != "allOf" && strategy != "oneOf":
				return nil, nil, fmt.Errorf("zenoh: %s/%s: unknown strategy %q (want oneOf/allOf)", p, keyStrategy, strategy)
			case strategy == "allOf" || !keepGroups:
				eps = append(eps, locators...)
			case len(locators) > 0:
				groups = append(groups, locators)
			}
		default:
			return nil, nil, fmt.Errorf("zenoh: %s: expected string or object, got %T", p, e)
		}
	}
	return eps, groups, nil
}

// parseAutoconnect coerces an array of role names ("router", "peer",
// "client") into a What bitmask.
func parseAutoconnect(v any, p string) (What, error) {
	arr, err := asArray(v, p)
	if err != nil {
		return 0, err
	}
	var mask What
	for i, e := range arr {
		s, ok := e.(string)
		if !ok {
			return 0, fmt.Errorf("zenoh: %s[%d]: expected string, got %T", p, i, e)
		}
		switch s {
		case "router":
			mask |= WhatRouter
		case "peer":
			mask |= WhatPeer
		case "client":
			mask |= WhatClient
		default:
			return 0, fmt.Errorf("zenoh: %s[%d]: unknown role %q", p, i, s)
		}
	}
	return mask, nil
}

// walk descends one step into the tree pointed at by path[0]. For a subtree
// with nothing left in the path, v must be an object and every child key is
// recursively walked. A leaf handler ends the descent.
func walk(c *Config, path []string, v any, tree subtree) error {
	joined := strings.Join(path, "/")
	// path[0] is the bucket name (e.g. "connect" / "scouting"). Everything
	// after is navigated through `tree`.
	node := any(tree)
	for i := 1; i < len(path); i++ {
		sub, strict, ok := asSubtree(node)
		if !ok {
			return unknownKeyError{joined}
		}
		next, ok := sub[path[i]]
		if !ok {
			if strict {
				return fmt.Errorf("zenoh: %s: unknown key", joined)
			}
			return unknownKeyError{joined}
		}
		node = next
	}
	if n, ok := node.(leaf); ok {
		return n(c, v, joined)
	}
	if _, _, ok := asSubtree(node); ok {
		m, ok := v.(map[string]any)
		if !ok {
			return fmt.Errorf("zenoh: %s: expected object", joined)
		}
		for k, val := range m {
			child := append(append([]string(nil), path...), k)
			if err := walk(c, child, val, tree); err != nil && !isUnknownKey(err) {
				return err
			}
		}
		return nil
	}
	return unknownKeyError{joined}
}

// leafString is the common "mode" / "id" coercion: require len(path) == 1
// and hand the string off to onValue.
func leafString(path []string, v any, joined string, onValue func(string) error) error {
	if len(path) != 1 {
		return unknownKeyError{joined}
	}
	s, err := asString(v, joined)
	if err != nil {
		return err
	}
	return onValue(s)
}

func asString(v any, path string) (string, error) {
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("zenoh: %s: expected string, got %T", path, v)
	}
	return s, nil
}

func asBool(v any, path string) (bool, error) {
	b, ok := v.(bool)
	if !ok {
		return false, fmt.Errorf("zenoh: %s: expected bool, got %T", path, v)
	}
	return b, nil
}

func asUint(v any, path string) (uint64, error) {
	switch n := v.(type) {
	case int64:
		if n < 0 {
			return 0, fmt.Errorf("zenoh: %s: expected non-negative integer, got %d", path, n)
		}
		return uint64(n), nil
	case float64:
		if n < 0 || n != float64(uint64(n)) {
			return 0, fmt.Errorf("zenoh: %s: expected non-negative integer, got %v", path, n)
		}
		return uint64(n), nil
	}
	return 0, fmt.Errorf("zenoh: %s: expected number, got %T", path, v)
}

// unsupportedValueError reports a value that zenoh-rust accepts and this
// client does not implement.
type unsupportedValueError struct{ msg string }

func (e unsupportedValueError) Error() string { return e.msg }

// asRetryMillis is asUint for a retry period, which zenoh-rust also lets
// be negative ("never" or "no limit").
func asRetryMillis(v any, path string) (uint64, error) {
	if n, ok := v.(int64); ok && n < 0 {
		return 0, unsupportedValueError{fmt.Sprintf("zenoh: %s: negative period %d is not supported", path, n)}
	}
	return asUint(v, path)
}

func asFloat(v any, path string) (float64, error) {
	switch n := v.(type) {
	case int64:
		return float64(n), nil
	case float64:
		return n, nil
	}
	return 0, fmt.Errorf("zenoh: %s: expected number, got %T", path, v)
}

func asArray(v any, path string) ([]any, error) {
	arr, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("zenoh: %s: expected array, got %T", path, v)
	}
	return arr, nil
}

func asStringSlice(v any, path string) ([]string, error) {
	arr, err := asArray(v, path)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(arr))
	for i, e := range arr {
		s, ok := e.(string)
		if !ok {
			return nil, fmt.Errorf("zenoh: %s[%d]: expected string, got %T", path, i, e)
		}
		out[i] = s
	}
	return out, nil
}
