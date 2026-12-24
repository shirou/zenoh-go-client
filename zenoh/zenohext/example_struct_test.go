package zenohext_test

import (
	"fmt"
	"log"

	"github.com/shirou/zenoh-go-client/zenoh/zenohext"
)

type Position struct {
	X, Y  float64
	Frame string
}

func (p Position) SerializeWithZSerializer(s *zenohext.ZSerializer) error {
	s.SerializeFloat64(p.X)
	s.SerializeFloat64(p.Y)
	s.SerializeString(p.Frame)
	return nil
}

func (p *Position) DeserializeWithZDeserializer(d *zenohext.ZDeserializer) (err error) {
	if p.X, err = d.DeserializeFloat64(); err != nil {
		return err
	}
	if p.Y, err = d.DeserializeFloat64(); err != nil {
		return err
	}
	p.Frame, err = d.DeserializeString()
	return err
}

// Serialize a struct field by field. Other languages read it as a tuple.
func ExampleZSerializeable() {
	payload, err := zenohext.ZSerialize([]Position{{1, 2, "map"}, {3, 4, "odom"}})
	if err != nil {
		log.Fatal(err)
	}
	positions, err := zenohext.ZDeserialize[[]Position](payload)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%+v\n", positions)
	// Output: [{X:1 Y:2 Frame:map} {X:3 Y:4 Frame:odom}]
}
