package zenohext

import (
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"

	"github.com/shirou/zenoh-go-client/zenoh"
)

// Advanced publishers and subscribers meet on keys below the user's:
//
//	<key>/@adv/pub/<zid>/<eid>/<metadata>
//	<key>/@adv/sub/<zid>/<eid>/<metadata>
//
// "uhlc" replaces the entity id of a publisher that does not number its
// samples, and "_" absent metadata. A publisher uses its key for its
// liveliness token, its cache's queryable and its heartbeats. "@adv" is a
// verbatim chunk, so a subscriber on "<key>/**" sees none of this.
const (
	advPrefix     = "@adv"
	entityPub     = "pub"
	entitySub     = "sub"
	eidTimestamp  = "uhlc"
	emptyMetadata = "_"
)

// Query parameters a cache understands.
const (
	paramRange = "_sn"   // "<first>..<last>", both optional and inclusive
	paramMax   = "_max"  // only the newest n samples
	paramTime  = "_time" // a time range, see parseTimeRange
)

// entityKey returns the key below ke that stands for one entity.
func entityKey(ke zenoh.KeyExpr, kind string, zid zenoh.Id, eid string, metadata zenoh.KeyExpr) (zenoh.KeyExpr, error) {
	meta := emptyMetadata
	if !metadata.IsZero() {
		meta = metadata.String()
	}
	return ke.Join(strings.Join([]string{advPrefix, kind, zid.String(), eid, meta}, "/"))
}

// sourceKey returns the key expression of the cache of one publisher,
// whatever its metadata.
func sourceKey(ke zenoh.KeyExpr, id zenoh.EntityGlobalId) (zenoh.KeyExpr, error) {
	return ke.Join(fmt.Sprintf("%s/*/%s/%d/**", advPrefix, id.ZId(), id.EntityId()))
}

// publisherKey is a parsed publisher key. numbered is false for a publisher
// that does not number its samples; id then has no entity id.
type publisherKey struct {
	id       zenoh.EntityGlobalId
	numbered bool
}

func parsePublisherKey(ke zenoh.KeyExpr) (publisherKey, bool) {
	chunks := strings.Split(ke.String(), "/")
	for i := range chunks {
		if len(chunks)-i < 4 || chunks[i] != advPrefix || chunks[i+1] != entityPub {
			continue
		}
		zid, err := zenoh.NewIdFromHex(chunks[i+2])
		if err != nil {
			return publisherKey{}, false
		}
		if chunks[i+3] == eidTimestamp {
			return publisherKey{id: zenoh.NewEntityGlobalId(zid, 0)}, true
		}
		eid, err := strconv.ParseUint(chunks[i+3], 10, 32)
		if err != nil {
			return publisherKey{}, false
		}
		return publisherKey{id: zenoh.NewEntityGlobalId(zid, uint32(eid)), numbered: true}, true
	}
	return publisherKey{}, false
}

// parameter returns the value of one of the ";"-separated "name=value"
// query parameters.
func parameter(params, name string) (string, bool) {
	for p := range strings.SplitSeq(params, ";") {
		if k, v, _ := strings.Cut(p, "="); k == name {
			return v, true
		}
	}
	return "", false
}

// A heartbeat's payload is the number of the publisher's last sample, as
// zenoh-ext serializes a u32: four bytes, little-endian.

func encodeHeartbeat(sn uint32) zenoh.ZBytes {
	return zenoh.NewZBytes(binary.LittleEndian.AppendUint32(nil, sn))
}

func decodeHeartbeat(payload zenoh.ZBytes) (sn uint32, ok bool) {
	b := payload.Bytes()
	if len(b) != 4 {
		return 0, false
	}
	return binary.LittleEndian.Uint32(b), true
}
