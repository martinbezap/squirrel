package offload

import (
	"errors"
	"fmt"
	"strings"

	"github.com/mbertschler/squirrel/config"
)

// checkTargetsCanGate refuses the whole offload up front when a required target
// can never satisfy the gate: a destination that gives no evidence the gate
// accepts, or a name declared neither as a destination nor as a node.
// offload_requires is a conjunction, so one such target keeps every file for
// good. Each is named so the operator fixes the policy in one pass. No run row
// is opened and no machine is asked.
func checkTargetsCanGate(require []string, dests map[string]*config.Destination, machines map[string]AskHeld) error {
	var refusals []string
	for _, name := range require {
		switch d := dests[name]; {
		case d != nil:
			if capable, reason := d.CanEverGateOffload(); !capable {
				refusals = append(refusals,
					fmt.Sprintf("offload_requires target %q can never satisfy the durability gate (%s)", name, reason))
			}
		case declaredNowhere(name, dests, machines):
			refusals = append(refusals,
				fmt.Sprintf("offload_requires target %q is declared neither as a destination nor as a node, so nothing is freed; declare it, or take it out of offload_requires", name))
		}
	}
	if len(refusals) == 0 {
		return nil
	}
	return errors.New(strings.Join(refusals, "; "))
}

// declaredNowhere reports whether the config has name neither among its
// destinations nor among its nodes.
func declaredNowhere[N any](name string, dests map[string]*config.Destination, nodes map[string]N) bool {
	_, isNode := nodes[name]
	return dests[name] == nil && !isNode
}
