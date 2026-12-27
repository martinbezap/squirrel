package agent

import "testing"

// TestAHubEditBeforeADroppedSyncEndsIsAConflict pins that an edit on the hub,
// made before the next sync ends the dropped one, is kept as a conflict, also
// when the dropped sync was the pair's first.
func TestAHubEditBeforeADroppedSyncEndsIsAConflict(t *testing.T) {
	const onHub, next = "edited on the hub", "third version"
	for name, finishedBefore := range map[string]bool{"after a finished sync": true, "in the first sync": false} {
		t.Run(name, func(t *testing.T) {
			p := newDroppedPair(t)
			if finishedBefore {
				p.send(t, firstVersion)
			}
			p.sendAndKill(t, secondVersion)
			p.writeOnHub(t, onHub)
			p.edit(t, next)

			rep, err := p.push()
			if err != nil {
				t.Fatal(err)
			}
			p.requireConflict(t, rep, next, onHub)
		})
	}
}
