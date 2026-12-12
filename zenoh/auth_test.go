package zenoh

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestInsertJSON5UsrPwd(t *testing.T) {
	keys := map[string]func(*UsrPwdConfig) string{
		"user":            func(u *UsrPwdConfig) string { return u.User },
		"password":        func(u *UsrPwdConfig) string { return u.Password },
		"dictionary_file": func(u *UsrPwdConfig) string { return u.DictionaryFile },
	}
	for key, get := range keys {
		var c Config
		mustInsert(t, &c, "transport/auth/usrpwd/"+key, `"value"`)
		if get(&c.Auth.UsrPwd) != "value" {
			t.Errorf("%s did not land in its field: %+v", key, c.Auth.UsrPwd)
		}
		mustInsert(t, &c, "transport/auth/usrpwd/"+key, `null`)
		if c.Auth.UsrPwd != (UsrPwdConfig{}) {
			t.Errorf("%s=null did not clear the field: %+v", key, c.Auth.UsrPwd)
		}
	}
}

// TestUsrPwdUnknownKeyIsAnError: a misspelt key would otherwise leave a
// listening peer accepting anyone, so it fails instead of being ignored.
func TestUsrPwdUnknownKeyIsAnError(t *testing.T) {
	_, err := NewConfigFromString(`{transport: {auth: {usrpwd: {dictionary: "users.txt"}}}}`)
	if err == nil || !strings.Contains(err.Error(), "transport/auth/usrpwd/dictionary") {
		t.Fatalf("err = %v, want an unknown-key error", err)
	}
	// Unknown keys elsewhere are still ignored.
	if _, err := NewConfigFromString(`{transport: {auth: {pubkey: {key_size: null}}}}`); err != nil {
		t.Fatalf("unknown key outside usrpwd: %v", err)
	}
}

func writeDictionary(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "dict.txt")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReadUsrPwdDictionary(t *testing.T) {
	dict, err := readUsrPwdDictionary(writeDictionary(t, "alice:secret\n\n  bob : pa:ss  \n"))
	if err != nil {
		t.Fatal(err)
	}
	if string(dict["alice"]) != "secret" || string(dict["bob"]) != "pa:ss" || len(dict) != 2 {
		t.Errorf("dictionary = %q", dict)
	}

	for name, content := range map[string]string{
		"missing colon":  "alice secret\n",
		"empty user":     ":secret\n",
		"empty password": "alice:\n",
		"no entries":     "\n\n",
		"invalid UTF-8":  "alice:\xff\n",
	} {
		if _, err := readUsrPwdDictionary(writeDictionary(t, content)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestOpenRejectsUnusableUsrPwd(t *testing.T) {
	for name, u := range map[string]UsrPwdConfig{
		"user without password": {User: "alice"},
		"password without user": {Password: "secret"},
		"missing dictionary":    {DictionaryFile: filepath.Join(t.TempDir(), "absent")},
	} {
		t.Run(name, func(t *testing.T) {
			// Open fails before dialing, so the endpoint is never used.
			cfg := NewConfig().WithEndpoint("tcp/127.0.0.1:7")
			cfg.Auth.UsrPwd = u
			s, err := Open(context.Background(), cfg)
			if err == nil {
				s.Close()
				t.Fatal("Open succeeded")
			}
			if !strings.Contains(err.Error(), "usrpwd") {
				t.Errorf("err = %v, want a usrpwd error", err)
			}
		})
	}
}

func TestUsrPwdConfigRedactsPassword(t *testing.T) {
	c := Config{Auth: AuthConfig{UsrPwd: UsrPwdConfig{User: "alice", Password: "hunter2"}}}
	for _, verb := range []string{"%v", "%+v", "%#v"} {
		if out := fmt.Sprintf(verb, c); strings.Contains(out, "hunter2") {
			t.Errorf("%s leaks the password: %s", verb, out)
		}
	}

	// A Session keeps its Config in an unexported field, where fmt does
	// not call String.
	addr := peerListenAddr(t)
	c.Mode = ModePeer
	c.ListenEndpoints = []string{"tcp/" + addr}
	c.Scouting = ScoutingConfig{MulticastMode: MulticastOff}
	s, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.cfg.Auth.UsrPwd.Password != "" {
		t.Error("Session keeps the password in its stored Config")
	}
}

// TestUsrPwdClientToPeer opens client sessions against a peer that
// requires user/password authentication.
func TestUsrPwdClientToPeer(t *testing.T) {
	addr := peerListenAddr(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	peer, err := Open(ctx, Config{
		Mode:            ModePeer,
		ListenEndpoints: []string{"tcp/" + addr},
		Scouting:        ScoutingConfig{MulticastMode: MulticastOff},
		Auth:            AuthConfig{UsrPwd: UsrPwdConfig{DictionaryFile: writeDictionary(t, "alice:secret\n")}},
	})
	if err != nil {
		t.Fatalf("Open(peer): %v", err)
	}
	defer peer.Close()

	open := func(u UsrPwdConfig) error {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		s, err := Open(ctx, Config{Endpoints: []string{"tcp/" + addr}, Auth: AuthConfig{UsrPwd: u}})
		if err == nil {
			s.Close()
		}
		return err
	}
	if err := open(UsrPwdConfig{User: "alice", Password: "secret"}); err != nil {
		t.Errorf("valid credentials: %v", err)
	}
	if err := open(UsrPwdConfig{User: "alice", Password: "guess"}); err == nil {
		t.Error("wrong password was accepted")
	}
	if err := open(UsrPwdConfig{}); err == nil {
		t.Error("session without credentials was accepted")
	}

	// A peer dials with the same credentials; scouted dials share this path.
	dialer, err := Open(ctx, Config{
		Mode:      ModePeer,
		Endpoints: []string{"tcp/" + addr},
		Scouting:  ScoutingConfig{MulticastMode: MulticastOff},
		Auth:      AuthConfig{UsrPwd: UsrPwdConfig{User: "alice", Password: "secret"}},
	})
	if err != nil {
		t.Fatalf("Open(peer dialer): %v", err)
	}
	defer dialer.Close()
	if err := waitForCondition(2*time.Second, func() bool { return len(dialer.PeersZId()) == 1 }); err != nil {
		t.Errorf("authenticated peer dial did not connect: %v", err)
	}
}
