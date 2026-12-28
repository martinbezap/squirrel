package main

import (
	"fmt"
	"io"

	"github.com/mbertschler/squirrel/sync"
)

// printMachineReport renders one machine's pass: a stderr line per offloaded file
// the machine no longer holds, then the counters and the alarm transition.
func printMachineReport(out, errOut io.Writer, rep sync.RemoteVerifyReport, runErr error) {
	for _, f := range rep.Lost {
		fmt.Fprintf(errOut, "error: %s: offloaded here, and %q no longer holds it: %s\n", f.Name, rep.Destination, f.Why)
	}
	for _, name := range rep.LostAcknowledged {
		fmt.Fprintf(out, "verify %s: %s: still lost, and its alarm was cleared earlier\n", rep.Destination, name)
	}
	switch {
	case runErr != nil:
		fmt.Fprintf(errOut, "verify %s: %s\n", rep.Destination, sync.Printable(runErr.Error()))
	case rep.RunID == 0:
		fmt.Fprintf(out, "verify %s: nothing to check: no file was offloaded on its word\n", rep.Destination)
	default:
		lost, acknowledged := len(rep.Lost), len(rep.LostAcknowledged)
		fmt.Fprintf(out, "verify %s: run=%d offloaded=%d held=%d lost=%d still_lost=%d\n",
			rep.Destination, rep.RunID, rep.Freed, rep.Freed-lost-acknowledged, lost, acknowledged)
	}
	printVerifyAlarmTransition(out, errOut, rep)
}
