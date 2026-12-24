package sync

import "testing"

// The expected sizes are worked out by hand from the rule: E, S, and the
// multiple 2^(E-S) stand beside each.
func TestPaddedSize(t *testing.T) {
	for _, tc := range []struct{ size, want int64 }{
		{0, 0},
		{1, 1},
		{2, 2},                     // E=1 S=1, 1
		{3, 3},                     // E=1 S=1, 1
		{7, 7},                     // E=2 S=2, 1
		{8, 8},                     // E=3 S=2, 2
		{9, 10},                    // E=3 S=2, 2
		{100, 104},                 // E=6 S=3, 8
		{1000, 1024},               // E=9 S=4, 32
		{1024, 1024},               // E=10 S=4, 64
		{1025, 1088},               // E=10 S=4, 64
		{65535, 65536},             // E=15 S=4, 2048
		{65536, 65536},             // E=16 S=5, 2048
		{65537, 67584},             // E=16 S=5, 2048
		{1_000_000, 1_015_808},     // E=19 S=5, 16384
		{1<<32 + 1, 4_362_076_160}, // E=32 S=6, 1<<26
		{1<<40 - 1, 1 << 40},       // E=39 S=6, 1<<33
		{1<<40 + 1, 1<<40 + 1<<34}, // E=40 S=6, 1<<34
	} {
		if got := paddedSize(tc.size); got != tc.want {
			t.Errorf("paddedSize(%d) = %d, want %d", tc.size, got, tc.want)
		}
	}
}

func TestPaddedSizeStaysClose(t *testing.T) {
	for size := int64(64 << 10); size < 8<<30; size += size/97 + 1 {
		part := int64(32)
		if size >= 4<<30 {
			part = 64
		}
		got := paddedSize(size)
		if got < size || got-size > size/part {
			t.Fatalf("paddedSize(%d) = %d, more than 1/%d above", size, got, part)
		}
		if again := paddedSize(got); again != got {
			t.Fatalf("paddedSize(%d) = %d, padding it again gives %d", size, got, again)
		}
	}
}
