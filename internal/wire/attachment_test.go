package wire

import (
	"testing"

	"github.com/shirou/zenoh-go-client/internal/codec"
)

type attachmentBody interface {
	Attachment() ([]byte, bool)
	SetAttachment([]byte)
}

func TestBodyAttachment(t *testing.T) {
	for _, tc := range []struct {
		name string
		body attachmentBody
		id   byte
	}{
		{"put", &PutBody{}, PutExtIDAttachment},
		{"del", &DelBody{}, DelExtIDAttachment},
		{"query", &QueryBody{}, QueryExtIDAttachment},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, ok := tc.body.Attachment(); ok {
				t.Fatal("empty body reports an attachment")
			}
			tc.body.SetAttachment([]byte("a"))
			tc.body.SetAttachment([]byte("b"))

			var exts []codec.Extension
			switch b := tc.body.(type) {
			case *PutBody:
				exts = b.Extensions
			case *DelBody:
				exts = b.Extensions
			case *QueryBody:
				exts = b.Extensions
			}
			if len(exts) != 1 || exts[0].Header.ID != tc.id {
				t.Fatalf("extensions = %+v, want one with id %#x", exts, tc.id)
			}
			if att, ok := tc.body.Attachment(); !ok || string(att) != "b" {
				t.Errorf("Attachment() = %q, %v; want b, true", att, ok)
			}
		})
	}
}

func TestFindAttachmentSkipsSameIDOtherEncoding(t *testing.T) {
	exts := []codec.Extension{
		{Header: codec.ExtHeader{ID: QueryExtIDAttachment, Encoding: codec.ExtEncUnit}},
		AttachmentExt(QueryExtIDAttachment, []byte("att")),
	}
	if att, ok := FindAttachment(exts, QueryExtIDAttachment); !ok || string(att) != "att" {
		t.Errorf("FindAttachment = %q, %v; want att, true", att, ok)
	}
}
