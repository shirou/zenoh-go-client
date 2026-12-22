package zenohext

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"unicode/utf8"

	"github.com/shirou/zenoh-go-client/zenoh"
)

// The format (zenoh roadmap, rfcs/ALL/Serialization.md): numbers are
// little-endian and of fixed size, a bool is one byte, a sequence is its
// length as unsigned LEB128 followed by its elements, a string is the
// sequence of its UTF-8 bytes, a map is a sequence of keys and values, and a
// tuple is its fields without anything else.

// ZSerializeable is implemented by types that serialize themselves, such as
// structs, which are usually written field by field like a tuple.
type ZSerializeable interface {
	SerializeWithZSerializer(*ZSerializer) error
}

// ZDeserializeable is implemented, on the pointer receiver, by types that
// deserialize themselves. A type that reads nothing at all cannot be the
// element of a slice or map.
type ZDeserializeable interface {
	DeserializeWithZDeserializer(*ZDeserializer) error
}

// ZSerialize serializes a value of one of these types:
//   - int8 to int64, uint8 to uint64, float32, float64, bool and string, and
//     types based on them. int and uint are not supported, as their size
//     depends on the platform.
//   - types that implement ZSerializeable
//   - slices, arrays and maps of supported types
func ZSerialize[T any](value T) (zenoh.ZBytes, error) {
	var s ZSerializer
	if err := s.Serialize(value); err != nil {
		return zenoh.ZBytes{}, err
	}
	return s.Finish(), nil
}

// ZDeserialize reads a value of a type that ZSerialize supports, or that
// implements ZDeserializeable. T is the value's type, not a pointer to it.
// It is an error if payload holds more than that.
func ZDeserialize[T any](payload zenoh.ZBytes) (T, error) {
	var value T
	d := NewZDeserializer(payload)
	if err := d.Deserialize(&value); err != nil {
		var zero T
		return zero, err
	}
	if !d.IsDone() {
		var zero T
		return zero, fmt.Errorf("zenohext: %d bytes left after deserializing %T", len(d.data), value)
	}
	return value, nil
}

// ZSerializer serializes values one after the other. The zero value is
// ready to use.
type ZSerializer struct {
	buf []byte
}

// NewZSerializer returns an empty serializer.
func NewZSerializer() ZSerializer { return ZSerializer{} }

// Finish returns what was serialized and empties the serializer.
func (s *ZSerializer) Finish() zenoh.ZBytes {
	out := zenoh.NewZBytes(s.buf)
	s.buf = nil
	return out
}

// SerializeInt8 appends v.
func (s *ZSerializer) SerializeInt8(v int8) { s.SerializeUint8(uint8(v)) }

// SerializeUint8 appends v.
func (s *ZSerializer) SerializeUint8(v uint8) { s.buf = append(s.buf, v) }

// SerializeInt16 appends v.
func (s *ZSerializer) SerializeInt16(v int16) { s.SerializeUint16(uint16(v)) }

// SerializeUint16 appends v.
func (s *ZSerializer) SerializeUint16(v uint16) { s.buf = binary.LittleEndian.AppendUint16(s.buf, v) }

// SerializeInt32 appends v.
func (s *ZSerializer) SerializeInt32(v int32) { s.SerializeUint32(uint32(v)) }

// SerializeUint32 appends v.
func (s *ZSerializer) SerializeUint32(v uint32) { s.buf = binary.LittleEndian.AppendUint32(s.buf, v) }

// SerializeInt64 appends v.
func (s *ZSerializer) SerializeInt64(v int64) { s.SerializeUint64(uint64(v)) }

// SerializeUint64 appends v.
func (s *ZSerializer) SerializeUint64(v uint64) { s.buf = binary.LittleEndian.AppendUint64(s.buf, v) }

// SerializeFloat32 appends v.
func (s *ZSerializer) SerializeFloat32(v float32) { s.SerializeUint32(math.Float32bits(v)) }

// SerializeFloat64 appends v.
func (s *ZSerializer) SerializeFloat64(v float64) { s.SerializeUint64(math.Float64bits(v)) }

// SerializeBool appends v.
func (s *ZSerializer) SerializeBool(v bool) {
	if v {
		s.SerializeUint8(1)
	} else {
		s.SerializeUint8(0)
	}
}

// SerializeSequenceLen appends the length of a sequence, whose elements the
// caller serializes next.
func (s *ZSerializer) SerializeSequenceLen(n int) { s.buf = binary.AppendUvarint(s.buf, uint64(n)) }

// SerializeBytes appends v, like a slice of uint8.
func (s *ZSerializer) SerializeBytes(v []byte) {
	s.SerializeSequenceLen(len(v))
	s.buf = append(s.buf, v...)
}

// SerializeString appends v, which should be valid UTF-8: receivers refuse
// anything else.
func (s *ZSerializer) SerializeString(v string) {
	s.SerializeSequenceLen(len(v))
	s.buf = append(s.buf, v...)
}

// Serialize appends a value of a type that ZSerialize supports.
func (s *ZSerializer) Serialize(value any) error {
	if value == nil {
		return errors.New("zenohext: cannot serialize nil")
	}
	return s.serialize(reflect.ValueOf(value))
}

var (
	serializeableType   = reflect.TypeFor[ZSerializeable]()
	deserializeableType = reflect.TypeFor[ZDeserializeable]()
)

func (s *ZSerializer) serialize(v reflect.Value) error {
	t := v.Type()
	if t.Implements(serializeableType) {
		if k := t.Kind(); (k == reflect.Pointer || k == reflect.Interface) && v.IsNil() {
			return fmt.Errorf("zenohext: cannot serialize a nil %v", t)
		}
		return v.Interface().(ZSerializeable).SerializeWithZSerializer(s)
	}
	if reflect.PointerTo(t).Implements(serializeableType) {
		p := reflect.New(t) // v may not be addressable
		p.Elem().Set(v)
		return p.Interface().(ZSerializeable).SerializeWithZSerializer(s)
	}
	switch v.Kind() {
	case reflect.Int8:
		s.SerializeInt8(int8(v.Int()))
	case reflect.Int16:
		s.SerializeInt16(int16(v.Int()))
	case reflect.Int32:
		s.SerializeInt32(int32(v.Int()))
	case reflect.Int64:
		s.SerializeInt64(v.Int())
	case reflect.Uint8:
		s.SerializeUint8(uint8(v.Uint()))
	case reflect.Uint16:
		s.SerializeUint16(uint16(v.Uint()))
	case reflect.Uint32:
		s.SerializeUint32(uint32(v.Uint()))
	case reflect.Uint64:
		s.SerializeUint64(v.Uint())
	case reflect.Float32:
		s.SerializeFloat32(float32(v.Float()))
	case reflect.Float64:
		s.SerializeFloat64(v.Float())
	case reflect.Bool:
		s.SerializeBool(v.Bool())
	case reflect.String:
		if !utf8.ValidString(v.String()) {
			return errors.New("zenohext: string is not valid UTF-8")
		}
		s.SerializeString(v.String())
	case reflect.Slice, reflect.Array:
		if t.Kind() == reflect.Slice && t.Elem() == reflect.TypeFor[byte]() {
			s.SerializeBytes(v.Bytes())
			return nil
		}
		s.SerializeSequenceLen(v.Len())
		for i := range v.Len() {
			if err := s.serialize(v.Index(i)); err != nil {
				return err
			}
		}
	case reflect.Map:
		s.SerializeSequenceLen(v.Len())
		for it := v.MapRange(); it.Next(); {
			if err := s.serialize(it.Key()); err != nil {
				return err
			}
			if err := s.serialize(it.Value()); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("zenohext: cannot serialize type %v", t)
	}
	return nil
}

// ZDeserializer deserializes values one after the other.
type ZDeserializer struct {
	data  []byte // what is left
	depth int    // of nested deserialize calls
}

// maxDepth is how deeply values may be nested, which matters for recursive
// types: there the sender decides, and a stack overflow ends the process.
const maxDepth = 10000

// NewZDeserializer returns a deserializer for payload.
func NewZDeserializer(payload zenoh.ZBytes) ZDeserializer {
	return ZDeserializer{data: payload.Bytes()}
}

// IsDone reports whether the whole payload was read.
func (d *ZDeserializer) IsDone() bool { return len(d.data) == 0 }

// next takes n bytes.
func (d *ZDeserializer) next(n int) ([]byte, error) {
	if n > len(d.data) {
		return nil, fmt.Errorf("zenohext: %d bytes needed, %d left: %w", n, len(d.data), io.ErrUnexpectedEOF)
	}
	b := d.data[:n:n]
	d.data = d.data[n:]
	return b, nil
}

// DeserializeInt8 reads an int8.
func (d *ZDeserializer) DeserializeInt8() (int8, error) {
	v, err := d.DeserializeUint8()
	return int8(v), err
}

// DeserializeUint8 reads a uint8.
func (d *ZDeserializer) DeserializeUint8() (uint8, error) {
	b, err := d.next(1)
	if err != nil {
		return 0, err
	}
	return b[0], nil
}

// DeserializeInt16 reads an int16.
func (d *ZDeserializer) DeserializeInt16() (int16, error) {
	v, err := d.DeserializeUint16()
	return int16(v), err
}

// DeserializeUint16 reads a uint16.
func (d *ZDeserializer) DeserializeUint16() (uint16, error) {
	b, err := d.next(2)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint16(b), nil
}

// DeserializeInt32 reads an int32.
func (d *ZDeserializer) DeserializeInt32() (int32, error) {
	v, err := d.DeserializeUint32()
	return int32(v), err
}

// DeserializeUint32 reads a uint32.
func (d *ZDeserializer) DeserializeUint32() (uint32, error) {
	b, err := d.next(4)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(b), nil
}

// DeserializeInt64 reads an int64.
func (d *ZDeserializer) DeserializeInt64() (int64, error) {
	v, err := d.DeserializeUint64()
	return int64(v), err
}

// DeserializeUint64 reads a uint64.
func (d *ZDeserializer) DeserializeUint64() (uint64, error) {
	b, err := d.next(8)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(b), nil
}

// DeserializeFloat32 reads a float32.
func (d *ZDeserializer) DeserializeFloat32() (float32, error) {
	v, err := d.DeserializeUint32()
	return math.Float32frombits(v), err
}

// DeserializeFloat64 reads a float64.
func (d *ZDeserializer) DeserializeFloat64() (float64, error) {
	v, err := d.DeserializeUint64()
	return math.Float64frombits(v), err
}

// DeserializeBool reads a bool.
func (d *ZDeserializer) DeserializeBool() (bool, error) {
	v, err := d.DeserializeUint8()
	if err != nil {
		return false, err
	}
	if v > 1 {
		return false, fmt.Errorf("zenohext: invalid bool %d", v)
	}
	return v == 1, nil
}

// DeserializeSequenceLen reads the length of a sequence, whose elements the
// caller deserializes next. The length comes from the sender, so do not
// allocate memory for it unchecked.
func (d *ZDeserializer) DeserializeSequenceLen() (int, error) {
	v, n := binary.Uvarint(d.data)
	if n == 0 {
		return 0, fmt.Errorf("zenohext: incomplete sequence length: %w", io.ErrUnexpectedEOF)
	}
	if n < 0 || v > math.MaxInt {
		return 0, errors.New("zenohext: sequence length out of range")
	}
	d.data = d.data[n:]
	return int(v), nil
}

// DeserializeBytes reads a sequence of uint8.
func (d *ZDeserializer) DeserializeBytes() ([]byte, error) {
	n, err := d.DeserializeSequenceLen()
	if err != nil {
		return nil, err
	}
	return d.next(n)
}

// DeserializeString reads a string.
func (d *ZDeserializer) DeserializeString() (string, error) {
	b, err := d.DeserializeBytes()
	if err != nil {
		return "", err
	}
	if !utf8.Valid(b) {
		return "", errors.New("zenohext: string is not valid UTF-8")
	}
	return string(b), nil
}

// Deserialize reads a value of a type that ZDeserialize supports into out,
// a non-nil pointer to it.
func (d *ZDeserializer) Deserialize(out any) error {
	p := reflect.ValueOf(out)
	if p.Kind() != reflect.Pointer || p.IsNil() {
		return fmt.Errorf("zenohext: cannot deserialize into %T, want a non-nil pointer", out)
	}
	return d.deserialize(p.Elem())
}

// set stores what a Deserialize method returned with one of v's setters.
func set[T, S any](store func(S), convert func(T) S) func(T, error) error {
	return func(v T, err error) error {
		if err == nil {
			store(convert(v))
		}
		return err
	}
}

func (d *ZDeserializer) deserialize(v reflect.Value) error {
	if d.depth == maxDepth {
		return errors.New("zenohext: value is nested too deeply")
	}
	d.depth++
	defer func() { d.depth-- }()
	t := v.Type()
	if reflect.PointerTo(t).Implements(deserializeableType) {
		return v.Addr().Interface().(ZDeserializeable).DeserializeWithZDeserializer(d)
	}
	switch v.Kind() {
	case reflect.Int8:
		return set(v.SetInt, func(n int8) int64 { return int64(n) })(d.DeserializeInt8())
	case reflect.Int16:
		return set(v.SetInt, func(n int16) int64 { return int64(n) })(d.DeserializeInt16())
	case reflect.Int32:
		return set(v.SetInt, func(n int32) int64 { return int64(n) })(d.DeserializeInt32())
	case reflect.Int64:
		return set(v.SetInt, func(n int64) int64 { return n })(d.DeserializeInt64())
	case reflect.Uint8:
		return set(v.SetUint, func(n uint8) uint64 { return uint64(n) })(d.DeserializeUint8())
	case reflect.Uint16:
		return set(v.SetUint, func(n uint16) uint64 { return uint64(n) })(d.DeserializeUint16())
	case reflect.Uint32:
		return set(v.SetUint, func(n uint32) uint64 { return uint64(n) })(d.DeserializeUint32())
	case reflect.Uint64:
		return set(v.SetUint, func(n uint64) uint64 { return n })(d.DeserializeUint64())
	case reflect.Float32:
		return set(v.SetFloat, func(f float32) float64 { return float64(f) })(d.DeserializeFloat32())
	case reflect.Float64:
		return set(v.SetFloat, func(f float64) float64 { return f })(d.DeserializeFloat64())
	case reflect.Bool:
		return set(v.SetBool, func(b bool) bool { return b })(d.DeserializeBool())
	case reflect.String:
		return set(v.SetString, func(s string) string { return s })(d.DeserializeString())
	case reflect.Slice:
		if t.Elem() == reflect.TypeFor[byte]() {
			return set(v.SetBytes, func(b []byte) []byte { return b })(d.DeserializeBytes())
		}
		return d.deserializeSlice(v)
	case reflect.Array:
		return d.deserializeArray(v)
	case reflect.Map:
		return d.deserializeMap(v)
	default:
		return fmt.Errorf("zenohext: cannot deserialize type %v", t)
	}
}

// elementCount reads a sequence length and refuses one that the rest of the
// payload cannot hold, as an element takes at least one byte. That bounds
// the memory and time a forged length can cost.
func (d *ZDeserializer) elementCount() (int, error) {
	n, err := d.DeserializeSequenceLen()
	if err == nil && n > len(d.data) {
		err = fmt.Errorf("zenohext: %d elements in %d bytes: %w", n, len(d.data), io.ErrUnexpectedEOF)
	}
	return n, err
}

func (d *ZDeserializer) deserializeSlice(v reflect.Value) error {
	n, err := d.elementCount()
	if err != nil {
		return err
	}
	// Elements can be much larger in memory than in the payload, so let the
	// slice grow with what is really there.
	out := reflect.MakeSlice(v.Type(), 0, 0)
	for range n {
		e := reflect.New(v.Type().Elem()).Elem()
		if err := d.deserialize(e); err != nil {
			return err
		}
		out = reflect.Append(out, e)
	}
	v.Set(out)
	return nil
}

func (d *ZDeserializer) deserializeArray(v reflect.Value) error {
	n, err := d.DeserializeSequenceLen()
	if err != nil {
		return err
	}
	if n != v.Len() {
		return fmt.Errorf("zenohext: sequence of %d elements does not fit %v", n, v.Type())
	}
	for i := range n {
		if err := d.deserialize(v.Index(i)); err != nil {
			return err
		}
	}
	return nil
}

func (d *ZDeserializer) deserializeMap(v reflect.Value) error {
	n, err := d.elementCount()
	if err != nil {
		return err
	}
	t := v.Type()
	out := reflect.MakeMap(t)
	for range n {
		key, value := reflect.New(t.Key()).Elem(), reflect.New(t.Elem()).Elem()
		if err := d.deserialize(key); err != nil {
			return err
		}
		if err := d.deserialize(value); err != nil {
			return err
		}
		out.SetMapIndex(key, value)
	}
	v.Set(out)
	return nil
}
