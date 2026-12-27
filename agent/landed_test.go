//go:build unix

package agent

import (
	"context"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

const (
	landedPath = "a.txt"
	sentBytes  = "as sent"
	editBytes  = "EDITED!"
)

// arrive opens a session and uploads sentBytes to landedPath, declaring mtimeNs.
func (f *preStageFixture) arrive(t *testing.T, mtimeNs int64) (runID int64, abs string) {
	t.Helper()
	runID = f.begin(t)
	req := syncproto.PlanRequest{ReceiverRunID: runID, Entries: []syncproto.IndexEntry{{
		Path: landedPath, Blake3Hex: blakeHex([]byte(sentBytes)), SizeBytes: int64(len(sentBytes)), MtimeNs: mtimeNs,
	}}}
	if code, body := call(t, f.srv, "/v1/sync/plan", req); code != http.StatusOK {
		t.Fatalf("plan = %d (%s)", code, body)
	}
	if code, body := putContent(t, f.srv, runID, blakeHex([]byte(sentBytes)), []byte(sentBytes)); code != http.StatusOK {
		t.Fatalf("upload = %d (%s)", code, body)
	}
	return runID, filepath.Join(f.vol.Path, landedPath)
}

func rewrite(t *testing.T, abs, content string, mtimeNs int64) {
	t.Helper()
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	stamp := time.Unix(0, mtimeNs)
	if err := os.Chtimes(abs, stamp, stamp); err != nil {
		t.Fatal(err)
	}
}

func remove(t *testing.T, abs string) {
	t.Helper()
	if err := os.Remove(abs); err != nil {
		t.Fatal(err)
	}
}

// TestFailedCloseRecordsWhatIsThere pins what a failed close records for a file
// that arrived: the file as sent while the folder holds it, the content which
// stands there once it has changed, and nothing where no file is left.
func TestFailedCloseRecordsWhatIsThere(t *testing.T) {
	const exact = plannedMtimeNs + 123456789
	const rounded = plannedMtimeNs
	cases := []struct {
		name     string
		mtimeNs  int64
		change   func(t *testing.T, abs string)
		recorded string
	}{
		{name: "untouched", mtimeNs: exact, recorded: sentBytes},
		{name: "deleted", mtimeNs: exact, change: remove},
		{name: "replaced by a folder", mtimeNs: exact, change: func(t *testing.T, abs string) {
			remove(t, abs)
			writeFiles(t, abs, "inside")
		}},
		{name: "replaced by a link to the same bytes", mtimeNs: exact, change: func(t *testing.T, abs string) {
			target := filepath.Join(t.TempDir(), "elsewhere")
			rewrite(t, target, sentBytes, exact)
			remove(t, abs)
			if err := os.Symlink(target, abs); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "another size", mtimeNs: exact, recorded: sentBytes + " and more", change: func(t *testing.T, abs string) {
			rewrite(t, abs, sentBytes+" and more", exact)
		}},
		{name: "edited", mtimeNs: exact, recorded: editBytes, change: func(t *testing.T, abs string) {
			rewrite(t, abs, editBytes, exact+int64(time.Minute))
		}},
		{name: "time rounded", mtimeNs: exact, recorded: sentBytes, change: func(t *testing.T, abs string) {
			rewrite(t, abs, sentBytes, rounded)
		}},
		{name: "time rounded and edited", mtimeNs: exact, recorded: editBytes, change: func(t *testing.T, abs string) {
			rewrite(t, abs, editBytes, rounded)
		}},
		{name: "no time declared", recorded: sentBytes},
		{name: "no time declared and edited", recorded: editBytes, change: func(t *testing.T, abs string) {
			rewrite(t, abs, editBytes, exact)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPreStageFixture(t)
			runID, abs := f.arrive(t, tc.mtimeNs)
			if tc.change != nil {
				tc.change(t, abs)
			}

			req := syncproto.CloseRequest{ReceiverRunID: runID, Status: store.RunStatusFailed}
			if code, body := call(t, f.srv, "/v1/sync/close", req); code != http.StatusOK {
				t.Fatalf("close = %d (%s)", code, body)
			}

			want := ""
			if tc.recorded != "" {
				want = blakeHex([]byte(tc.recorded))
			}
			row, err := f.store.GetByPath(context.Background(), f.volID, landedPath)
			if got := hex.EncodeToString(row.Blake3); got != want || (err == nil) != (want != "") {
				t.Errorf("recorded = (%q, %v), want %q", got, err, tc.recorded)
			}
		})
	}
}

// TestEndedSessionForgetsADeletedFile pins that the next sync sends a file again
// that was deleted before the receiver ended the session it arrived in.
func TestEndedSessionForgetsADeletedFile(t *testing.T) {
	f := newPreStageFixture(t)
	_, abs := f.arrive(t, plannedMtimeNs)
	remove(t, abs)

	f.endAfterSilence(t)

	req := syncproto.PlanRequest{ReceiverRunID: f.begin(t), Entries: []syncproto.IndexEntry{{
		Path: landedPath, Blake3Hex: blakeHex([]byte(sentBytes)), SizeBytes: int64(len(sentBytes)), MtimeNs: plannedMtimeNs,
	}}}
	var resp syncproto.PlanResponse
	if code := postJSON(t, f.srv, "/v1/sync/plan", "test-token", req, &resp); code != http.StatusOK {
		t.Fatalf("plan = %d", code)
	}
	if got := resp.Dispositions[0].Disposition; got != syncproto.DispositionTransfer {
		t.Errorf("disposition = %q, want %q", got, syncproto.DispositionTransfer)
	}
}

// TestEndedSessionKeepsTheNewerRecord pins that a file edited and indexed before
// its session ended keeps the record of the edit.
func TestEndedSessionKeepsTheNewerRecord(t *testing.T) {
	f := newPreStageFixture(t)
	_, abs := f.arrive(t, plannedMtimeNs)
	rewrite(t, abs, editBytes, plannedMtimeNs+int64(time.Minute))
	f.indexedPaths(t)

	f.endAfterSilence(t)

	row, err := f.store.GetByPath(context.Background(), f.volID, landedPath)
	if err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(row.Blake3) != blakeHex([]byte(editBytes)) {
		t.Errorf("the record holds the content as sent, not the edit")
	}
}
