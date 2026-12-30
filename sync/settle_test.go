package sync

import (
	"testing"
	"time"
)

// after syncs the machine when d more time has passed.
func (m *machine) after(t *testing.T, d time.Duration) Report {
	t.Helper()
	settleNow = func() time.Time { return time.Now().Add(d) }
	defer func() { settleNow = time.Now }()
	return m.sync(t, Options{})
}

// requireGoneAfterItsTime syncs once the files of the history are due, and
// requires that the folder then holds want and no old version.
func (m *machine) requireGoneAfterItsTime(t *testing.T, want map[string]string) {
	t.Helper()
	m.after(t, 2*m.vol.KeepReplacedFor)
	m.requireFiles(t, want)
}
