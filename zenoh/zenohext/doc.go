// Package zenohext adds two things on top of package zenoh: publishers and
// subscribers that recover lost samples and past ones, and the
// serialization format that zenoh applications in all languages share.
//
// # Serialization
//
// ZSerialize and ZDeserialize convert Go values to and from a payload, for
// example a map[string]float64 that a Python subscriber reads with
// z_deserialize(dict[str, Float64], payload). The format does not describe
// itself: both sides must know the type. ZSerializer writes several values
// one after the other, which other languages read as a tuple.
//
// # Advanced publishers and subscribers
//
// An AdvancedPublisher can keep its last samples in a cache, number its
// samples, and announce itself. An AdvancedSubscriber uses that to fetch
// samples published before it existed (history), to fetch samples it missed
// (recovery), and to report those it could not get back. Both work with
// their counterparts in zenoh-ext of the other zenoh bindings.
//
// Start from Ext:
//
//	pub, err := zenohext.Ext(session).DeclareAdvancedPublisher(ke, &zenohext.AdvancedPublisherOptions{
//		Cache:               &zenohext.AdvancedPublisherCacheOptions{MaxSamples: 10},
//		SampleMissDetection: &zenohext.AdvancedPublisherSampleMissDetectionOptions{},
//		PublisherDetection:  true,
//	})
//
// zenoh marks this part as unstable: it may change in a future release.
package zenohext
