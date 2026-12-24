package zenoh_test

import (
	"context"
	"fmt"
	"log"
	"net"
	"time"

	"github.com/shirou/zenoh-go-client/zenoh"
)

// openPeer opens a session that needs no router, so that the examples can
// run as tests. It returns the locator of the session too.
func openPeer() (session *zenoh.Session, locator string) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	locator = "tcp/" + l.Addr().String()
	l.Close()
	session, err = zenoh.Open(context.Background(), zenoh.Config{
		Mode:            zenoh.ModePeer,
		ListenEndpoints: []string{locator},
		Scouting:        zenoh.ScoutingConfig{MulticastMode: zenoh.MulticastOff},
	})
	if err != nil {
		log.Fatal(err)
	}
	return session, locator
}

func openSession() *zenoh.Session {
	session, _ := openPeer()
	return session
}

// openTwoSessions opens two sessions that are connected to each other.
func openTwoSessions() (session, other *zenoh.Session) {
	other, locator := openPeer()
	session, err := zenoh.Open(context.Background(), zenoh.NewConfig().WithEndpoint(locator))
	if err != nil {
		log.Fatal(err)
	}
	return session, other
}

// Connect to a router and publish a value.
func ExampleOpen() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	session, err := zenoh.Open(ctx, zenoh.NewConfig().WithEndpoint("tcp/127.0.0.1:7447"))
	if err != nil {
		log.Print(err)
		return
	}
	defer session.Close()

	key, err := zenoh.NewKeyExpr("demo/greeting")
	if err != nil {
		log.Print(err)
		return
	}
	if err := session.Put(key, zenoh.NewZBytesFromString("hello"), nil); err != nil {
		log.Print(err)
	}
}

// Read settings under the same keys as in a zenohd configuration file.
func ExampleNewConfigFromString() {
	config, err := zenoh.NewConfigFromString(`{
		mode: "peer",
		listen: { endpoints: ["tcp/0.0.0.0:7447"] }, // JSON5 has comments
	}`)
	if err != nil {
		log.Fatal(err)
	}
	if err := config.InsertJSON5("connect/endpoints", `["tcp/192.0.2.10:7447"]`); err != nil {
		log.Fatal(err)
	}
	fmt.Println(config.ListenEndpoints, config.Endpoints)
	// Output: [tcp/0.0.0.0:7447] [tcp/192.0.2.10:7447]
}

// In a key expression * stands for one chunk and ** for any number of them.
// Neither matches a chunk that starts with @.
func ExampleKeyExpr_Intersects() {
	rooms, err := zenoh.NewKeyExpr("home/*/temperature")
	if err != nil {
		log.Fatal(err)
	}
	for _, s := range []string{"home/kitchen/temperature", "home/kitchen/humidity", "home/**"} {
		key, err := zenoh.NewKeyExpr(s)
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(s, rooms.Intersects(key))
	}
	// Output:
	// home/kitchen/temperature true
	// home/kitchen/humidity false
	// home/** true
}

// Handle each sample in a callback.
func ExampleSession_DeclareSubscriber() {
	session := openSession() // see the example of Open
	defer session.Close()

	keys, err := zenoh.NewKeyExpr("home/**")
	if err != nil {
		log.Fatal(err)
	}
	subscriber, err := session.DeclareSubscriber(keys, zenoh.Closure[zenoh.Sample]{
		Call: func(s zenoh.Sample) {
			fmt.Printf("%s %s: %q\n", s.Kind(), s.KeyExpr(), s.Payload())
		},
	})
	if err != nil {
		log.Fatal(err)
	}

	kitchen, err := zenoh.NewKeyExpr("home/kitchen/temperature")
	if err != nil {
		log.Fatal(err)
	}
	if err := session.Put(kitchen, zenoh.NewZBytesFromString("21.5"), nil); err != nil {
		log.Fatal(err)
	}
	if err := session.Delete(kitchen, nil); err != nil {
		log.Fatal(err)
	}

	subscriber.Drop() // waits for the callback to finish
	// Output:
	// Put home/kitchen/temperature: "21.5"
	// Delete home/kitchen/temperature: ""
}

// Receive samples from a channel.
func ExampleNewFifoChannel() {
	session := openSession() // see the example of Open
	defer session.Close()

	key, err := zenoh.NewKeyExpr("demo/counter")
	if err != nil {
		log.Fatal(err)
	}
	subscriber, err := session.DeclareSubscriber(key, zenoh.NewFifoChannel[zenoh.Sample](16))
	if err != nil {
		log.Fatal(err)
	}

	for i := range 3 {
		if err := session.Put(key, zenoh.NewZBytesFromString(fmt.Sprint(i)), nil); err != nil {
			log.Fatal(err)
		}
	}
	subscriber.Drop() // closes the channel; the samples in it can still be read

	for s := range subscriber.Handler().(<-chan zenoh.Sample) {
		fmt.Println(s.Payload())
	}
	// Output:
	// 0
	// 1
	// 2
}

// Publish repeatedly on one key, with options that hold for every sample.
func ExampleSession_DeclarePublisher() {
	session := openSession() // see the example of Open
	defer session.Close()

	key, err := zenoh.NewKeyExpr("home/kitchen")
	if err != nil {
		log.Fatal(err)
	}
	subscriber, err := session.DeclareSubscriber(key, zenoh.Closure[zenoh.Sample]{
		Call: func(s zenoh.Sample) {
			encoding, _ := s.Encoding()
			fmt.Println(s.Payload(), encoding, s.Priority() == zenoh.PriorityDataHigh)
		},
	})
	if err != nil {
		log.Fatal(err)
	}

	publisher, err := session.DeclarePublisher(key, &zenoh.PublisherOptions{
		Encoding: zenoh.EncodingApplicationJson, HasEncoding: true,
		Priority: zenoh.PriorityDataHigh, HasPriority: true,
	})
	if err != nil {
		log.Fatal(err)
	}
	defer publisher.Drop()
	if err := publisher.Put(zenoh.NewZBytesFromString(`{"temperature": 21.5}`), nil); err != nil {
		log.Fatal(err)
	}

	subscriber.Drop()
	// Output: {"temperature": 21.5} application/json true
}

// Ask the queryables that match a key, and read their replies.
func ExampleSession_Get() {
	session := openSession() // see the example of Open
	defer session.Close()

	key, err := zenoh.NewKeyExpr("home/kitchen/temperature")
	if err != nil {
		log.Fatal(err)
	}
	queryable, err := session.DeclareQueryable(key, func(q *zenoh.Query) {
		if q.Parameters() != "unit=celsius" {
			_ = q.ReplyErr(zenoh.NewZBytesFromString("unknown unit"), nil)
			return
		}
		_ = q.Reply(key, zenoh.NewZBytesFromString("21.5"), nil)
	}, nil)
	if err != nil {
		log.Fatal(err)
	}
	defer queryable.Drop()

	for _, parameters := range []string{"unit=celsius", "unit=kelvin"} {
		replies, err := session.Get(key, &zenoh.GetOptions{
			Parameters: parameters,
			Timeout:    2 * time.Second,
		})
		if err != nil {
			log.Fatal(err)
		}
		for r := range replies { // ends after the last reply, or at the timeout
			if s, ok := r.Sample(); ok {
				fmt.Println(s.KeyExpr(), s.Payload())
			} else if message, _, ok := r.Err(); ok {
				fmt.Println("error:", message)
			}
		}
	}
	// Output:
	// home/kitchen/temperature 21.5
	// error: unknown unit
}

// Answer queries in goroutines of your own, several at a time.
func ExampleSession_DeclareQueryableWithHandler() {
	session := openSession() // see the example of Open
	defer session.Close()

	key, err := zenoh.NewKeyExpr("demo/slow")
	if err != nil {
		log.Fatal(err)
	}
	queryable, err := session.DeclareQueryableWithHandler(key, zenoh.NewFifoChannel[*zenoh.Query](64), nil)
	if err != nil {
		log.Fatal(err)
	}
	defer queryable.Drop() // ends the workers
	for range 4 {
		go func() {
			for q := range queryable.Handler() {
				_ = q.Reply(key, zenoh.NewZBytesFromString("done"), nil)
				q.Drop() // without it the querier waits until its timeout
			}
		}()
	}

	replies, err := session.Get(key, nil)
	if err != nil {
		log.Fatal(err)
	}
	for r := range replies {
		if s, ok := r.Sample(); ok {
			fmt.Println(s.Payload())
		}
	}
	// Output: done
}

// Follow which nodes are alive.
func ExampleLiveliness() {
	session, other := openTwoSessions() // connected to each other
	defer session.Close()
	defer other.Close()

	keys, err := zenoh.NewKeyExpr("robots/*")
	if err != nil {
		log.Fatal(err)
	}
	subscriber, err := session.Liveliness().DeclareSubscriber(keys, zenoh.NewFifoChannel[zenoh.Sample](16),
		&zenoh.LivelinessSubscriberOptions{History: true}) // tokens that exist already, too
	if err != nil {
		log.Fatal(err)
	}
	defer subscriber.Drop()
	changes := subscriber.Handler().(<-chan zenoh.Sample)

	robot, err := zenoh.NewKeyExpr("robots/r2")
	if err != nil {
		log.Fatal(err)
	}
	token, err := other.Liveliness().DeclareToken(robot, nil)
	if err != nil {
		log.Fatal(err)
	}
	s := <-changes
	fmt.Println(s.KeyExpr(), "is alive:", s.Kind() == zenoh.SampleKindPut)

	token.Drop() // the same happens when the session of the token ends
	s = <-changes
	fmt.Println(s.KeyExpr(), "is alive:", s.Kind() == zenoh.SampleKindPut)
	// Output:
	// robots/r2 is alive: true
	// robots/r2 is alive: false
}

// Learn whether anybody listens, for example to skip costly work.
func ExamplePublisher_DeclareMatchingListener() {
	session, other := openTwoSessions() // connected to each other
	defer session.Close()
	defer other.Close()

	key, err := zenoh.NewKeyExpr("camera/front")
	if err != nil {
		log.Fatal(err)
	}
	publisher, err := session.DeclarePublisher(key, nil)
	if err != nil {
		log.Fatal(err)
	}
	defer publisher.Drop()
	listener, err := publisher.DeclareMatchingListener(zenoh.NewFifoChannel[zenoh.MatchingStatus](4))
	if err != nil {
		log.Fatal(err)
	}
	defer listener.Drop()
	fmt.Println("subscribers:", (<-listener.Handler()).Matching)

	subscriber, err := other.DeclareSubscriber(key, zenoh.NewFifoChannel[zenoh.Sample](1))
	if err != nil {
		log.Fatal(err)
	}
	defer subscriber.Drop()
	fmt.Println("subscribers:", (<-listener.Handler()).Matching)
	// Output:
	// subscribers: false
	// subscribers: true
}

// List the routers and peers on the local network.
func ExampleScout() {
	found, err := zenoh.Scout(zenoh.NewConfig(), zenoh.NewFifoChannel[zenoh.Hello](16), &zenoh.ScoutOptions{
		What:      zenoh.WhatRouter | zenoh.WhatPeer,
		TimeoutMs: 1000,
	})
	if err != nil {
		log.Print(err)
		return
	}
	for hello := range found { // ends after the timeout
		fmt.Println(hello.WhatAmI(), hello.ZId(), hello.Locators())
	}
}
