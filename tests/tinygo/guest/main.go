// guest is the TinyGo side of the tests in the directory above. It returns
// every sample on tinygo/in to tinygo/out, answers one query on tinygo/query,
// and ends after the sample "quit".
package main

import (
	"context"
	"io"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/shirou/zenoh-go-client/zenoh"
)

func main() {
	// On a microcontroller the log would share the serial line with zenoh.
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := run(setUp()); err != nil {
		panic(err)
	}
}

func run(endpoint string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	session, err := zenoh.Open(ctx, zenoh.NewConfig().WithEndpoint(endpoint))
	if err != nil {
		return err
	}
	defer session.Close()

	out, err := zenoh.NewKeyExpr("tinygo/out")
	if err != nil {
		return err
	}
	query, err := zenoh.NewKeyExpr("tinygo/query")
	if err != nil {
		return err
	}
	queried := make(chan struct{})
	var answered atomic.Bool
	queryable, err := session.DeclareQueryable(query, func(q *zenoh.Query) {
		_ = q.Reply(query, zenoh.NewZBytesFromString("answer"), nil)
		close(queried)
		time.Sleep(50 * time.Millisecond)
		answered.Store(true)
	}, nil)
	if err != nil {
		return err
	}
	last := make(chan string, 1)
	go func() {
		<-queried
		queryable.Drop() // must wait for the callback that is running
		if answered.Load() {
			last <- "bye"
		} else {
			last <- "Drop did not wait for the callback"
		}
	}()

	in, err := zenoh.NewKeyExpr("tinygo/in")
	if err != nil {
		return err
	}
	declared := make(chan struct{})
	quit := make(chan struct{})
	var sub *zenoh.Subscriber
	sub, err = session.DeclareSubscriber(in, zenoh.Closure[zenoh.Sample]{
		Call: func(s zenoh.Sample) {
			if s.Payload().String() == "quit" {
				<-declared
				sub.Drop() // must not wait for the callback it is in
				close(quit)
				return
			}
			_ = session.Put(out, s.Payload(), nil)
		},
	})
	if err != nil {
		return err
	}
	close(declared)
	<-quit
	return session.Put(out, zenoh.NewZBytesFromString(<-last), nil)
}
