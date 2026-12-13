package handshake

import "github.com/shirou/zenoh-go-client/internal/codec"

// extIDCompression is the INIT extension (Unit, not mandatory) with which
// each side offers LZ4 batch compression. Compression is on when both
// INIT SYN and INIT ACK carry it; OPEN carries nothing, and the OPEN
// messages themselves are sent uncompressed.
const extIDCompression byte = 0x06

func compressionExt() codec.Extension {
	return codec.Extension{Header: codec.ExtHeader{ID: extIDCompression, Encoding: codec.ExtEncUnit}}
}

// hasCompressionExt matches only the non-mandatory Unit form; zenoh-rust
// treats any other encoding of ID 0x6 as a different extension.
func hasCompressionExt(exts []codec.Extension) bool {
	for _, e := range exts {
		if e.Header.ID == extIDCompression && e.Header.Encoding == codec.ExtEncUnit && !e.Header.Mandatory {
			return true
		}
	}
	return false
}
