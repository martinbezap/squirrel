package sync

import "math/bits"

// paddedSize is the size a file of size bytes is padded to by the Padmé rule
// (Nikitin et al., "Reducing Metadata Leakage from Encrypted Files and
// Communication with PURBs", PETS 2019): with E = floor(log2 size) and
// S = floor(log2 E) + 1, size is rounded up to a multiple of 2^(E-S).
func paddedSize(size int64) int64 {
	if size < 2 {
		return size
	}
	e := bits.Len64(uint64(size)) - 1
	s := bits.Len(uint(e))
	mask := int64(1)<<(e-s) - 1
	return (size + mask) &^ mask
}
