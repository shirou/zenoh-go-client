// Package zenohext adds publishers and subscribers that recover lost
// samples and past ones, on top of package zenoh.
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
// zenoh marks this API as unstable: it may change in a future release.
package zenohext
