package main

import (
	"path/filepath"
	"testing"
)

const acceptedLine = "lost, which you accepted with `squirrel verify ack`"

// Once the operator accepted the loss of freed files, status keeps their line
// and is green.
func TestCLIStatusGreenAfterAnAcceptedLossOfFreedFiles(t *testing.T) {
	for _, shape := range packedShapes {
		t.Run(shape.name, func(t *testing.T) {
			m, _ := freedMachine(t, shape)
			config := []string{"--config", m.cfgPath}
			m.loseObjectsAndPacks(t)
			_, _ = runCLIExpectErr(t, append(config, "verify", "backup")...)
			runCLI(t, append(config, "verify", "ack", "backup")...)
			writeTestFile(t, filepath.Join(m.path("docs"), "c.txt"), "docs gamma")
			m.indexAndSync(t)
			runCLI(t, append(config, "verify", "backup")...)

			out := runCLI(t, append(config, "status")...)

			wantContains(t, out, "2 freed files are "+acceptedLine+" (first a.txt)", "[green]", "overall: green")
		})
	}
}
