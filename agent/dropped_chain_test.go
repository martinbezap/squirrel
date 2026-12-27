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

// TestAChainKeepsAConflictForAnotherOrigin pins that content first written on
// the hub meets a conflict over a version first written on the laptop.
func TestAChainKeepsAConflictForAnotherOrigin(t *testing.T) {
	const onHub = "written on the hub"
	laptop, onward := newChain(t)
	laptop.send(t, firstVersion)
	onward.pushAndKill(t)
	laptop.writeOnHub(t, onHub)
	laptop.indexHub(t)

	rep, err := onward.push()
	if err != nil {
		t.Fatal(err)
	}
	onward.requireConflict(t, rep, onHub, firstVersion)
}

// TestAChainKeepsAConflictForAnOlderVersion pins that an older version of the
// laptop's, passed on by the hub, meets a conflict.
func TestAChainKeepsAConflictForAnOlderVersion(t *testing.T) {
	laptop, onward := newChain(t)
	laptop.send(t, firstVersion)
	laptop.send(t, secondVersion)
	onward.pushAndKill(t)
	laptop.send(t, firstVersion)

	rep, err := onward.push()
	if err != nil {
		t.Fatal(err)
	}
	onward.requireConflict(t, rep, firstVersion, secondVersion)
}
