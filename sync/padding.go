package sync

import "math/bits"

const (
	// sealedPreambleBytes is what age writes ahead of the chunks of a file
	// encrypted to one hybrid post-quantum recipient: a 1627 byte header and
	// the 16 byte nonce of the payload.
	sealedPreambleBytes = 1627 + 16
	sealedChunkBytes    = 64 * 1024
	sealedTagBytes      = 16
)

// sealedSize is the size of the file an encrypted destination stores for
// plain bytes: age splits them into 64 KiB chunks, at least one, and ends
// each with a tag. A content object has its padded size sealed.
func sealedSize(plain int64) int64 {
	chunks := max(1, (plain+sealedChunkBytes-1)/sealedChunkBytes)
	return sealedPreambleBytes + plain + chunks*sealedTagBytes
}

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
