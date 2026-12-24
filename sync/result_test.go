package sync

import "testing"

// TestDisplayErrors pins the summary error count: the per-file count wins,
// and a fatal failure with none still reports at least one, so a failed run
// never claims errors=0.
func TestDisplayErrors(t *testing.T) {
	cases := []struct {
		name string
		r    TransferResult
		want int64
	}{
		{"per-file errors", TransferResult{Errors: 3}, 3},
		{"fatal, no count, no captured files", TransferResult{FatalError: true}, 1},
		{"fatal, captured files", TransferResult{FatalError: true, FailedFiles: []FailedFile{{Message: "a"}, {Message: "b"}}}, 2},
		{"fatal but per-file count wins", TransferResult{FatalError: true, Errors: 5}, 5},
		{"clean", TransferResult{}, 0},
	}
	for _, c := range cases {
		if got := c.r.DisplayErrors(); got != c.want {
			t.Errorf("%s: DisplayErrors() = %d, want %d", c.name, got, c.want)
		}
	}
}
