package zenohext

import (
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/shirou/zenoh-go-client/zenoh"
)

// cachedSample is one publication as the cache sends it again.
type cachedSample struct {
	isDelete bool
	payload  zenoh.ZBytes
	reply    zenoh.QueryReplyOptions
}

// sampleCache keeps the last samples of one publisher and answers queries
// for them.
type sampleCache struct {
	keyExpr   zenoh.KeyExpr // the publisher's, on which replies go out
	queryable *zenoh.Queryable

	mu      sync.Mutex
	samples []cachedSample // oldest first
	max     int
}

// newSampleCache declares the cache's queryable on queryKey.
func newSampleCache(s *zenoh.Session, ke, queryKey zenoh.KeyExpr, maxSamples int) (*sampleCache, error) {
	c := &sampleCache{keyExpr: ke, max: maxSamples}
	var err error
	c.queryable, err = s.DeclareQueryable(queryKey, c.answer, nil)
	if err != nil {
		return nil, err
	}
	return c, nil
}

func (c *sampleCache) add(s cachedSample) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.samples) >= c.max {
		c.samples[0] = cachedSample{} // release it before the array moves on
		c.samples = c.samples[1:]
	}
	c.samples = append(c.samples, s)
}

// answer replies with the samples the query's parameters select, oldest
// first.
func (c *sampleCache) answer(q *zenoh.Query) {
	for _, s := range c.selected(q.Parameters(), time.Now()) {
		var err error
		if s.isDelete {
			err = q.ReplyDel(c.keyExpr, &s.reply)
		} else {
			err = q.Reply(c.keyExpr, s.payload, &s.reply)
		}
		if err != nil {
			slog.Default().Warn("zenohext: cache reply failed", "key", c.keyExpr.String(), "err", err)
			return
		}
	}
}

func (c *sampleCache) selected(params string, now time.Time) []cachedSample {
	var sns snRange
	if v, ok := parameter(params, paramRange); ok {
		sns = parseSNRange(v)
	}
	var times timeRange
	if v, ok := parameter(params, paramTime); ok {
		// An invalid range does not restrict anything, as in zenoh-ext.
		times, _ = parseTimeRange(v, now)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	var out []cachedSample
	for _, s := range c.samples {
		if !sns.isOpen() && (!s.reply.HasSourceInfo || !sns.contains(s.reply.SourceInfo.Sn())) {
			continue
		}
		if s.reply.HasTimeStamp && !times.contains(s.reply.TimeStamp.SystemTime()) {
			continue
		}
		out = append(out, s)
	}
	if v, ok := parameter(params, paramMax); ok {
		if n, err := strconv.ParseUint(v, 10, 32); err == nil && uint64(len(out)) > n {
			out = out[uint64(len(out))-n:]
		}
	}
	return out
}

func (c *sampleCache) drop() { c.queryable.Drop() }
