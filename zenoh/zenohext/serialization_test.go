package zenohext

import (
	"bytes"
	"math"
	"reflect"
	"testing"

	"github.com/shirou/zenoh-go-client/zenoh"
)

type point struct {
	X    int16
	Name string
}

func (p point) SerializeWithZSerializer(s *ZSerializer) error {
	s.SerializeString(p.Name)
	s.SerializeInt16(p.X)
	return nil
}

func (p *point) DeserializeWithZDeserializer(d *ZDeserializer) (err error) {
	if p.Name, err = d.DeserializeString(); err != nil {
		return err
	}
	p.X, err = d.DeserializeInt16()
	return err
}

// ptrOnly implements both interfaces on the pointer receiver.
type ptrOnly struct{ v uint8 }

func (p *ptrOnly) SerializeWithZSerializer(s *ZSerializer) error { s.SerializeUint8(p.v); return nil }
func (p *ptrOnly) DeserializeWithZDeserializer(d *ZDeserializer) (err error) {
	p.v, err = d.DeserializeUint8()
	return err
}

type celsius float32

type tree []tree

func checkFormat[T any](t *testing.T, v T, want ...byte) {
	t.Helper()
	b, err := ZSerialize(v)
	if err != nil {
		t.Errorf("ZSerialize(%#v): %v", v, err)
		return
	}
	if want != nil && !bytes.Equal(b.Bytes(), want) {
		t.Errorf("ZSerialize(%#v) = %v, want %v", v, b.Bytes(), want)
	}
	got, err := ZDeserialize[T](b)
	if err != nil || !reflect.DeepEqual(got, v) {
		t.Errorf("ZDeserialize = %#v, %v, want %#v", got, err, v)
	}
	// Nothing shorter or longer is a value of the same type.
	if _, err := ZDeserialize[T](zenoh.NewZBytes(b.Bytes()[:b.Len()-1])); err == nil {
		t.Errorf("a truncated %T was accepted", v)
	}
	if _, err := ZDeserialize[T](zenoh.NewZBytes(append(b.Bytes(), 0))); err == nil {
		t.Errorf("an overlong %T was accepted", v)
	}
}

// The expected bytes of the first group are those of zenoh-ext's own
// binary_format test.
func TestSerializationFormat(t *testing.T) {
	checkFormat(t, int32(1234566), 134, 214, 18, 0)
	checkFormat(t, int32(-49245), 163, 63, 255, 255)
	checkFormat(t, "test", 4, 116, 101, 115, 116)
	checkFormat(t, []int64{-100, 500, 100000, -20000000},
		4, 156, 255, 255, 255, 255, 255, 255, 255, 244, 1, 0, 0, 0, 0, 0, 0,
		160, 134, 1, 0, 0, 0, 0, 0, 0, 211, 206, 254, 255, 255, 255, 255)
	checkFormat(t, []point{{10, "s1"}, {-10000, "s2"}}, 2, 2, 115, 49, 10, 0, 2, 115, 50, 240, 216)

	checkFormat(t, int8(-1), 255)
	checkFormat(t, uint8(7), 7)
	checkFormat(t, int16(-2), 254, 255)
	checkFormat(t, uint16(500), 244, 1)
	checkFormat(t, uint32(0xfffefdfc), 252, 253, 254, 255)
	checkFormat(t, int64(math.MinInt64), 0, 0, 0, 0, 0, 0, 0, 128)
	checkFormat(t, uint64(1), 1, 0, 0, 0, 0, 0, 0, 0)
	checkFormat(t, float32(1234), 0, 64, 154, 68)
	checkFormat(t, 1.5, 0, 0, 0, 0, 0, 0, 248, 63)
	checkFormat(t, true, 1)
	checkFormat(t, false, 0)
	checkFormat(t, []byte{1, 2}, 2, 1, 2)
	checkFormat(t, [2]uint16{1, 2}, 2, 1, 0, 2, 0)
	checkFormat(t, map[string]uint8{"k": 9}, 1, 1, 107, 9)
	checkFormat(t, celsius(1234), 0, 64, 154, 68)
	checkFormat(t, []ptrOnly{{3}}, 1, 3)
	checkFormat(t, tree{{}, {{}}}, 2, 0, 1, 0)
	checkFormat(t, map[uint8][]string{1: {"a", "é"}, 2: {}})
	checkFormat(t, make([]byte, 300))

	var s ZSerializer
	s.SerializeUint16(500)
	s.SerializeFloat32(1234)
	s.SerializeString("test")
	if got := s.Finish().Bytes(); !bytes.Equal(got, []byte{244, 1, 0, 64, 154, 68, 4, 116, 101, 115, 116}) {
		t.Errorf("tuple = %v", got)
	}
	if s.Finish().Len() != 0 {
		t.Error("Finish did not empty the serializer")
	}
}

func TestSerializationErrors(t *testing.T) {
	var s ZSerializer
	for _, v := range []any{nil, 1, uint(1), struct{}{}, []int{1}, map[string]any{"a": nil}, (*ptrOnly)(nil), make(chan int), "\xff"} {
		if err := s.Serialize(v); err == nil {
			t.Errorf("Serialize(%#v) succeeded", v)
		}
	}
	reject := func(name string, err error) {
		t.Helper()
		if err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	_, err := ZDeserialize[bool](zenoh.NewZBytes([]byte{2}))
	reject("the bool 2", err)
	_, err = ZDeserialize[string](zenoh.NewZBytes([]byte{1, 0xff}))
	reject("a string that is not UTF-8", err)
	_, err = ZDeserialize[[3]uint8](zenoh.NewZBytes([]byte{2, 0, 0}))
	reject("a short array", err)
	_, err = ZDeserialize[int](zenoh.NewZBytes(make([]byte, 8)))
	reject("the type int", err)
	huge := zenoh.NewZBytes([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x7f})
	_, err = ZDeserialize[[]uint64](huge)
	reject("a huge slice", err)
	_, err = ZDeserialize[map[uint8]uint8](huge)
	reject("a huge map", err)
	_, err = ZDeserialize[[]byte](huge)
	reject("huge bytes", err)
	_, err = ZDeserialize[[]byte](zenoh.NewZBytes(bytes.Repeat([]byte{0xff}, 11)))
	reject("an endless length", err)
	deep := append(bytes.Repeat([]byte{1}, 10_000_000), 0)
	_, err = ZDeserialize[tree](zenoh.NewZBytes(deep))
	reject("a value nested deeply enough to overflow the stack", err)
	d := NewZDeserializer(huge)
	for _, out := range []any{nil, uint8(0), (*uint8)(nil)} {
		reject("a target that is not a pointer", d.Deserialize(out))
	}
}

func FuzzDeserialize(f *testing.F) {
	f.Add([]byte{2, 1, 97, 1, 1, 0, 1, 98, 0})
	f.Fuzz(func(t *testing.T, data []byte) {
		v, err := ZDeserialize[map[string][]int16](zenoh.NewZBytes(data))
		if err != nil {
			return
		}
		b, err := ZSerialize(v)
		if err != nil {
			t.Fatal(err)
		}
		if again, err := ZDeserialize[map[string][]int16](b); err != nil || !reflect.DeepEqual(again, v) {
			t.Errorf("round trip = %v, %v, want %v", again, err, v)
		}
	})
}
