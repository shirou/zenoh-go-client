//go:build interop

package interop

import (
	"encoding/base64"
	"reflect"
	"testing"

	"github.com/shirou/zenoh-go-client/tests/internal/zenohtest"
	"github.com/shirou/zenoh-go-client/zenoh"
	"github.com/shirou/zenoh-go-client/zenoh/zenohext"
)

// serializedRecord is the value python_serialization.py expects. It is
// written field by field because it is a tuple there.
type serializedRecord struct {
	N    uint16
	F    float32
	S    string
	Data map[string][]int64
}

func (r serializedRecord) SerializeWithZSerializer(s *zenohext.ZSerializer) error {
	s.SerializeUint16(r.N)
	s.SerializeFloat32(r.F)
	s.SerializeString(r.S)
	return s.Serialize(r.Data)
}

func (r *serializedRecord) DeserializeWithZDeserializer(d *zenohext.ZDeserializer) error {
	for _, field := range []any{&r.N, &r.F, &r.S, &r.Data} {
		if err := d.Deserialize(field); err != nil {
			return err
		}
	}
	return nil
}

func TestSerializationWithPython(t *testing.T) {
	zenohtest.RequireZenohd(t)
	want := serializedRecord{500, 1234, "tést", map[string][]int64{"a": {-100, 1 << 40}, "b": {}}}
	payload, err := zenohext.ZSerialize(want)
	if err != nil {
		t.Fatal(err)
	}
	py := startPython(t, "python_serialization.py", "--payload", base64.StdEncoding.EncodeToString(payload.Bytes()))
	defer py.close(t)
	raw, err := base64.StdEncoding.DecodeString(py.readLine(t, ioTimeout))
	if err != nil {
		t.Fatal(err)
	}
	got, err := zenohext.ZDeserialize[serializedRecord](zenoh.NewZBytes(raw))
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("from python: %+v, %v, want %+v", got, err, want)
	}
	py.waitFor(t, doneMarker, ioTimeout)
}
