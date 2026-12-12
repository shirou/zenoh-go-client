//go:build interop

package interop

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/zenoh"
)

// zenohd-auth in docker-compose.yml requires user/password
// authentication; ./auth/usrpwd.txt holds the accepted user.
const (
	authHostEndpoint = "tcp/127.0.0.1:7449"
	authUser         = "alice"
	authPassword     = "interop-secret"
)

func requireZenohdAuth(t *testing.T) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", "127.0.0.1:7449", 2*time.Second)
	if err != nil {
		t.Skipf("zenohd-auth not reachable at 127.0.0.1:7449 (run `make interop-up` first): %v", err)
	}
	_ = conn.Close()
}

func openAuth(u zenoh.UsrPwdConfig) (*zenoh.Session, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cfg := zenoh.NewConfig().WithEndpoint(authHostEndpoint)
	cfg.Auth.UsrPwd = u
	return zenoh.Open(ctx, cfg)
}

// TestGoUsrPwdPubSubThroughZenohd: two authenticated Go sessions exchange
// a sample through zenohd-auth.
func TestGoUsrPwdPubSubThroughZenohd(t *testing.T) {
	requireZenohdAuth(t)
	creds := zenoh.UsrPwdConfig{User: authUser, Password: authPassword}

	sub, err := openAuth(creds)
	if err != nil {
		t.Fatalf("Open(sub): %v", err)
	}
	defer sub.Close()
	pub, err := openAuth(creds)
	if err != nil {
		t.Fatalf("Open(pub): %v", err)
	}
	defer pub.Close()

	ke, err := zenoh.NewKeyExpr("interop/usrpwd")
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan string, 1)
	s, err := sub.DeclareSubscriber(ke, zenoh.Closure[zenoh.Sample]{
		Call: func(s zenoh.Sample) { got <- string(s.Payload().Bytes()) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Drop()

	time.Sleep(subPropagationDelay)
	if err := pub.Put(ke, zenoh.NewZBytesFromString("authenticated"), nil); err != nil {
		t.Fatalf("Put: %v", err)
	}
	select {
	case v := <-got:
		if v != "authenticated" {
			t.Errorf("payload = %q", v)
		}
	case <-time.After(ioTimeout):
		t.Fatal("subscriber did not receive the Put")
	}
}

// TestGoUsrPwdRejectedByZenohd: zenohd-auth refuses sessions with a wrong
// password or none at all.
func TestGoUsrPwdRejectedByZenohd(t *testing.T) {
	requireZenohdAuth(t)
	for name, u := range map[string]zenoh.UsrPwdConfig{
		"wrong password": {User: authUser, Password: "guess"},
		"unknown user":   {User: "mallory", Password: authPassword},
		"no credentials": {},
	} {
		t.Run(name, func(t *testing.T) {
			s, err := openAuth(u)
			if err == nil {
				_ = s.Close()
				t.Fatal("zenoh.Open succeeded")
			}
			// zenohd refuses by closing the session during the handshake;
			// a dial failure or timeout would pass without testing that.
			if !strings.Contains(err.Error(), "peer closed session") {
				t.Fatalf("zenoh.Open failed for another reason than a refusal: %v", err)
			}
		})
	}
}
