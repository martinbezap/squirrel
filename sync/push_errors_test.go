package sync

import (
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/store"
)

// wantFailureCounted asserts that a push which failed without a failed file
// still reports an error.
func wantFailureCounted(t *testing.T, rep Report, err error) {
	t.Helper()
	if err == nil || rep.Status != store.RunStatusFailed || rep.Transfer.Errors != 0 {
		t.Fatalf("push = status=%q errors=%d err=%v, want a failure no file counts", rep.Status, rep.Transfer.Errors, err)
	}
	if got := rep.Transfer.DisplayErrors(); got != 1 {
		t.Fatalf("DisplayErrors = %d, want 1", got)
	}
}

func TestFailedPushReportsAnError(t *testing.T) {
	t.Run("mirror", func(t *testing.T) {
		f := setupMirrorFixture(t)
		f.write(t, "a.txt", "alpha")
		f.index(t)
		rep, err := f.pushVia(t, Options{}, func(tr transport) transport {
			return refusingTransport{transport: tr, refuse: func(op, name string) bool {
				return op == "put" && strings.Contains(name, "/"+IndexDirName+"/")
			}}
		})
		wantFailureCounted(t, rep, err)
	})
	t.Run("packed", func(t *testing.T) {
		f := setupNativeContentFixture(t, localContent, "1MiB")
		f.write(t, "a.txt", "alpha")
		f.index(t)
		rep, err := f.pushRefusing(t, func(op, name string) bool {
			return op == "rename" && strings.HasPrefix(name, PacksDirName+"/"+packMapPrefix)
		})
		wantFailureCounted(t, rep, err)
	})
}
