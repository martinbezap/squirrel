package store

import "testing"

func TestDamagedInto(t *testing.T) {
	row := FileRow{Blake3: []byte{1}, SizeBytes: 10, MtimeNs: 100}
	for name, c := range map[string]struct {
		blake3      []byte
		size, mtime int64
		want        bool
	}{
		"other bytes":                {[]byte{2}, 10, 100, true},
		"the same bytes":             {[]byte{1}, 10, 100, false},
		"other bytes, another size":  {[]byte{2}, 11, 100, false},
		"other bytes, a later time":  {[]byte{2}, 10, 101, false},
		"other bytes, size and time": {[]byte{2}, 11, 101, false},
	} {
		if got := row.DamagedInto(c.blake3, c.size, c.mtime); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}
