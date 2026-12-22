package handshake

import "testing"

func TestInitialSNMaskedByFSNWidth(t *testing.T) {
	// The hash of this pair has bits 7, 14, 28 and 63 set, so a mask one bit
	// too wide shows at every width.
	a := []byte{0xFF}
	b := []byte{0x0D}
	for _, bits := range []uint8{7, 14, 28, 63} {
		sn := ComputeInitialSN(a, b, bits)
		if sn >= (uint64(1) << bits) {
			t.Errorf("fsn=%d bits: value %#x exceeds mask", bits, sn)
		}
	}
}

func TestInitialSNAsymmetric(t *testing.T) {
	// swap order of args → different value (each side derives its own SN).
	a := []byte{0x01, 0x02, 0x03, 0x04}
	b := []byte{0x10, 0x20, 0x30, 0x40}
	if ComputeInitialSN(a, b, 32) == ComputeInitialSN(b, a, 32) {
		t.Error("swapping ZIDs should yield different initial_sn")
	}
}
