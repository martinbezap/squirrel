package agent

import "testing"

// newChain is a laptop syncing to a hub which syncs on to a third machine.
func newChain(t *testing.T) (laptop, onward *droppedPair) {
	t.Helper()
	laptop = newDroppedPair(t)
	laptop.indexHub(t)
	return laptop, newPairFrom(t, laptop.hub, laptop.hubVol, "third")
}

// TestAChainTakesALaterVersionAfterADroppedSync pins that a third machine takes
// the laptop's edit from the hub as a replacement, also when the hub's sync
// which dropped was the first one.
func TestAChainTakesALaterVersionAfterADroppedSync(t *testing.T) {
	for name, finishedBefore := range map[string]bool{"after a finished sync": true, "in the first sync": false} {
		t.Run(name, func(t *testing.T) {
			laptop, onward := newChain(t)
			if finishedBefore {
				laptop.send(t, "an earlier version")
				onward.pushOK(t)
			}
			laptop.send(t, firstVersion)
			onward.pushAndKill(t)
			laptop.send(t, secondVersion)

			rep, err := onward.push()
			if err != nil || len(rep.NodeConflicts) != 0 {
				t.Fatalf("sync = (%+v, %v), want no conflict", rep.NodeConflicts, err)
			}
			onward.requireHubHolds(t, secondVersion)
			onward.requireInHistory(t, firstVersion)
		})
	}
}

// TestAChainPassesOnAnEditMadeOnTheHub pins that an edit of a version replaces it
// on the third machine, whichever machine either was written on.
func TestAChainPassesOnAnEditMadeOnTheHub(t *testing.T) {
	const onHub = "written on the hub"
	laptop, onward := newChain(t)
	laptop.send(t, firstVersion)
	onward.pushAndKill(t)
	laptop.writeOnHub(t, onHub)
	laptop.indexHub(t)

	onward.pushOK(t)

	onward.requireHubHolds(t, onHub)
	onward.requireInHistory(t, firstVersion)
}

// TestAChainPassesOnAVersionPutBack: the laptop turns its file back to an older
// version, which reaches the third machine as any other edit does.
func TestAChainPassesOnAVersionPutBack(t *testing.T) {
	laptop, onward := newChain(t)
	laptop.send(t, firstVersion)
	onward.pushOK(t)
	laptop.send(t, secondVersion)
	onward.pushOK(t)
	laptop.send(t, firstVersion)

	onward.pushOK(t)

	onward.requireHubHolds(t, firstVersion)
	onward.requireInHistory(t, secondVersion)
}
