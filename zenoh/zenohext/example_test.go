package zenohext_test

import (
	"context"
	"fmt"
	"log"
	"net"

	"github.com/shirou/zenoh-go-client/zenoh"
	"github.com/shirou/zenoh-go-client/zenoh/zenohext"
)

// openSession opens a session that needs no router, so that the examples can
// run as tests.
func openSession() *zenoh.Session {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	locator := "tcp/" + l.Addr().String()
	l.Close()
	session, err := zenoh.Open(context.Background(), zenoh.Config{
		Mode:            zenoh.ModePeer,
		ListenEndpoints: []string{locator},
		Scouting:        zenoh.ScoutingConfig{MulticastMode: zenoh.MulticastOff},
	})
	if err != nil {
		log.Fatal(err)
	}
	return session
}

// Exchange Go values with zenoh applications in any language. In Python,
// z_deserialize(dict[str, Float64], payload) reads this payload.
func ExampleZSerialize() {
	payload, err := zenohext.ZSerialize(map[string]float64{"temperature": 21.5})
	if err != nil {
		log.Fatal(err)
	}
	values, err := zenohext.ZDeserialize[map[string]float64](payload)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(values["temperature"])
	// Output: 21.5
}

// Receive the last samples from before the subscriber existed.
func ExampleSessionExt_DeclareAdvancedSubscriber() {
	session := openSession() // see the example of zenoh.Open
	defer session.Close()

	key, err := zenoh.NewKeyExpr("home/kitchen/temperature")
	if err != nil {
		log.Fatal(err)
	}
	publisher, err := zenohext.Ext(session).DeclareAdvancedPublisher(key, &zenohext.AdvancedPublisherOptions{
		Cache: &zenohext.AdvancedPublisherCacheOptions{MaxSamples: 2},
	})
	if err != nil {
		log.Fatal(err)
	}
	defer publisher.Drop()
	for _, t := range []string{"20.0", "20.5", "21.0"} {
		if err := publisher.Put(zenoh.NewZBytesFromString(t), nil); err != nil {
			log.Fatal(err)
		}
	}

	subscriber, err := zenohext.Ext(session).DeclareAdvancedSubscriber(key, zenoh.NewFifoChannel[zenoh.Sample](16),
		&zenohext.AdvancedSubscriberOptions{History: &zenohext.AdvancedSubscriberHistoryOptions{}})
	if err != nil {
		log.Fatal(err)
	}
	defer subscriber.Drop()
	samples := subscriber.Handler().(<-chan zenoh.Sample)
	fmt.Println((<-samples).Payload())
	fmt.Println((<-samples).Payload())
	// Output:
	// 20.5
	// 21.0
}
