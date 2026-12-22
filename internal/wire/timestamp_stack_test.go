package wire

import (
	"bytes"
	"reflect"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/codec"
)

var (
	timestampStackFixture = &TimestampStack{
		Points: InterceptionSend | InterceptionReceive,
		Records: []TimestampRecord{
			{Point: InterceptionSend, Timestamp: []byte{0x05, 0x01, 0xAA}}, // time 5, ZID aa
			{Point: InterceptionReceive, Custom: true, Timestamp: []byte("hi")},
		},
	}
	timestampStackBytes = []byte{
		0x05,                         // Send | Receive
		0x02,                         // two records
		0x01, 0x03, 0x05, 0x01, 0xAA, // Send
		0x84, 0x02, 'h', 'i', // Receive, custom
	}
)

func timestampStackExt(body []byte) []codec.Extension {
	return []codec.Extension{
		QoS{}.Ext(),
		{Header: codec.ExtHeader{ID: ExtIDTimestampStack, Encoding: codec.ExtEncZBuf}, ZBuf: body},
	}
}

func TestTimestampStackWire(t *testing.T) {
	ext, err := timestampStackFixture.Ext()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(ext.ZBuf, timestampStackBytes) {
		t.Errorf("encoded % x, want % x", ext.ZBuf, timestampStackBytes)
	}
	if ext.Header.Mandatory {
		t.Error("the extension is mandatory; nodes that do not know it would refuse the message")
	}

	body := bytes.Clone(timestampStackBytes)
	got := FindTimestampStack(timestampStackExt(body))
	clear(body) // the reader buffer is reused
	if !reflect.DeepEqual(got, timestampStackFixture) {
		t.Errorf("decoded %+v, want %+v", got, timestampStackFixture)
	}
}

func TestFindTimestampStackMalformed(t *testing.T) {
	records := func(n int) []byte { return bytes.Repeat([]byte{0x01, 0x01, 0x00}, n) }
	for name, body := range map[string][]byte{
		"empty":            {},
		"no points":        {0x00, 0x00},
		"no count":         {0x01},
		"truncated record": timestampStackBytes[:len(timestampStackBytes)-1],
		"missing record":   {0x01, 0x01},
		"trailing byte":    {0x01, 0x00, 0xFF},
		"too many records": append([]byte{0x01, 0x80, 0x02}, records(256)...),
	} {
		if s := FindTimestampStack(timestampStackExt(body)); s != nil {
			t.Errorf("%s: got %+v, want none", name, s)
		}
	}
	if s := FindTimestampStack(timestampStackExt(append([]byte{0x01, 0xFF, 0x01}, records(255)...))); s == nil || len(s.Records) != 255 {
		t.Errorf("a full stack was not decoded: %+v", s)
	}
}

// Deliveries of one message add records to the same stack.
func TestTimestampStackWithDoesNotShare(t *testing.T) {
	base := &TimestampStack{Points: InterceptionReceive, Records: make([]TimestampRecord, 1, 4)}
	a := base.With(TimestampRecord{Point: InterceptionReceive})
	b := base.With(TimestampRecord{Point: InterceptionSend})
	if len(base.Records) != 1 || a.Records[1].Point != InterceptionReceive || b.Records[1].Point != InterceptionSend {
		t.Errorf("stacks share records: base %+v, a %+v, b %+v", base, a, b)
	}
}

func FuzzFindTimestampStack(f *testing.F) {
	f.Add(timestampStackBytes)
	f.Fuzz(func(t *testing.T, input []byte) {
		s := FindTimestampStack(timestampStackExt(input))
		if s == nil {
			return
		}
		ext, err := s.Ext()
		if err != nil {
			t.Fatal(err)
		}
		if again := FindTimestampStack(timestampStackExt(ext.ZBuf)); !reflect.DeepEqual(again, s) {
			t.Errorf("got %+v after a round trip, want %+v", again, s)
		}
	})
}
