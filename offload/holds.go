package offload

import "github.com/mbertschler/squirrel/store"

// Coverage is what this machine's records say a place covers.
type Coverage struct {
	// Runs is the highest run covered per origin node.
	Runs map[int64]int64
}

// Holds reports whether the recorded coverage reaches the row's content, of
// origin node at run.
func (c Coverage) Holds(node, run int64, row store.FileRow) bool {
	return c.Runs[node] >= run
}
