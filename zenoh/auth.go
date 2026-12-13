package zenoh

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"unicode/utf8"

	"github.com/shirou/zenoh-go-client/internal/session/handshake"
)

// AuthConfig configures session authentication, zenohd's transport/auth.
type AuthConfig struct {
	// UsrPwd is user/password authentication.
	UsrPwd UsrPwdConfig
}

// UsrPwdConfig is zenohd's transport/auth/usrpwd.
//
// User and Password are the credentials this session presents when it
// opens a session with a router or peer. DictionaryFile lists the users a
// listening peer accepts, one "user:password" per line.
//
// As in zenohd, setting any of them makes a listening peer require every
// incoming session to authenticate against the dictionary.
type UsrPwdConfig struct {
	User           string
	Password       string
	DictionaryFile string
}

// String and GoString keep the password out of %v / %+v / %#v output,
// for example when a whole Config is logged.
func (u UsrPwdConfig) String() string { return fmt.Sprintf("%+v", u.redacted()) }

// GoString implements fmt.GoStringer; see String.
func (u UsrPwdConfig) GoString() string { return fmt.Sprintf("%#v", u.redacted()) }

// usrpwdConfigFields has UsrPwdConfig's fields but none of its methods,
// so formatting it does not recurse into String / GoString.
type usrpwdConfigFields UsrPwdConfig

func (u UsrPwdConfig) redacted() usrpwdConfigFields {
	if u.Password != "" {
		u.Password = "[REDACTED]"
	}
	return usrpwdConfigFields(u)
}

// buildUsrPwd turns the config into the handshake's authenticator, or nil
// when user/password authentication is off.
func buildUsrPwd(c UsrPwdConfig) (*handshake.UsrPwd, error) {
	if (c.User == "") != (c.Password == "") {
		return nil, errors.New("zenoh: usrpwd: user and password must be set together")
	}
	a := &handshake.UsrPwd{User: []byte(c.User), Password: []byte(c.Password)}
	if c.DictionaryFile != "" {
		dict, err := readUsrPwdDictionary(c.DictionaryFile)
		if err != nil {
			return nil, err
		}
		a.Dictionary = dict
	}
	if c.User == "" && len(a.Dictionary) == 0 {
		return nil, nil
	}
	return a, nil
}

// readUsrPwdDictionary parses zenohd's dictionary format: one
// "user:password" per line, split at the first ':', both sides trimmed,
// blank lines skipped.
func readUsrPwdDictionary(path string) (map[string][]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("zenoh: usrpwd: dictionary_file: %w", err)
	}
	// zenohd reads the file as a UTF-8 string and rejects anything else.
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("zenoh: usrpwd: dictionary_file %s is not valid UTF-8", path)
	}
	dict := make(map[string][]byte)
	n := 0
	for raw := range bytes.Lines(data) {
		n++
		line := bytes.TrimSpace(raw)
		if len(line) == 0 {
			continue
		}
		user, password, ok := bytes.Cut(line, []byte(":"))
		if !ok {
			return nil, fmt.Errorf("zenoh: usrpwd: dictionary_file %s line %d: missing ':'", path, n)
		}
		user, password = bytes.TrimSpace(user), bytes.TrimSpace(password)
		if len(user) == 0 || len(password) == 0 {
			return nil, fmt.Errorf("zenoh: usrpwd: dictionary_file %s line %d: empty user or password", path, n)
		}
		dict[string(user)] = bytes.Clone(password)
	}
	if len(dict) == 0 {
		return nil, fmt.Errorf("zenoh: usrpwd: dictionary_file %s has no entries", path)
	}
	return dict, nil
}
