package sync

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

var destinationLayouts = map[string]string{"mirror": config.FormatMirror, "packed": config.FormatEncrypted}

// backsUp pushes the machine's folder to a new local destination of the format.
func (m *machine) backsUp(t *testing.T, format string) *config.Destination {
	t.Helper()
	dest := &config.Destination{Name: "usb", Type: "local", Format: format, Root: t.TempDir()}
	if format == config.FormatEncrypted {
		_, content := testKeyFile(t, 1)
		dest.KeyFile = filepath.Join(t.TempDir(), "key.txt")
		if err := os.WriteFile(dest.KeyFile, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := RunPair(t.Context(), m.store, Pair{Volume: m.vol, Destination: dest}, Options{Init: true})
	if err != nil || rep.Status != store.RunStatusSuccess {
		t.Fatalf("push = %+v, %v", rep.Transfer, err)
	}
	return dest
}

// onFirstArrival is a context which runs happens whenever it is asked for its
// error and one of the files is in the machine's folder.
type onFirstArrival struct {
	context.Context
	m       *machine
	files   map[string]string
	happens func()
}

func (c onFirstArrival) Err() error {
	for rel := range c.files {
		if _, err := os.Stat(c.m.path(rel)); err == nil {
			c.happens()
			break
		}
	}
	return c.Context.Err()
}

// TestARestoreFromADestinationThatBreaksOffDeletesNothing: an index and a sync
// with the hub run, and the same restore then finishes.
func TestARestoreFromADestinationThatBreaksOffDeletesNothing(t *testing.T) {
	for name, format := range destinationLayouts {
		t.Run(name, func(t *testing.T) {
			f, laptop, desktop, want := restoreFleet(t)
			dest := laptop.backsUp(t, format)
			laptop.replaceDisk(t)
			ctx, cancel := context.WithCancel(t.Context())
			opts := RestoreOptions{InPlace: true}

			if _, err := Restore(onFirstArrival{ctx, laptop, want, cancel}, laptop.store, laptop.vol, dest, opts); err == nil {
				t.Fatal("the restore went through")
			}
			if got := len(laptop.visible(t)); got == 0 || got == len(want) {
				t.Fatalf("%d of %d files arrived, want a part", got, len(want))
			}
			laptop.requireWaiting(t, true)
			laptop.agentRuns(t)
			desktop.syncs(t)
			desktop.requireFiles(t, want)

			if rep, err := Restore(t.Context(), laptop.store, laptop.vol, dest, opts); err != nil {
				t.Fatalf("restore again = %+v, %v", rep.Transfer, err)
			}
			laptop.requireWaiting(t, false)
			laptop.syncs(t)
			desktop.syncs(t)
			requireEverywhere(t, want, laptop, f.hub, desktop)
		})
	}
}

// TestAGivenUpContentTakesEveryPathWithIt: a packed destination lacks content
// which two files hold, and no sync sends a deletion of either.
func TestAGivenUpContentTakesEveryPathWithIt(t *testing.T) {
	f, laptop, desktop, want := restoreFleet(t)
	laptop.write(t, "trip/copy.jpg", want["trip/1.jpg"])
	laptop.syncs(t)
	desktop.syncs(t)
	want["trip/copy.jpg"] = want["trip/1.jpg"]
	dest := laptop.backsUp(t, config.FormatEncrypted)
	for _, dir := range []string{"objects", "packs"} {
		if err := os.RemoveAll(filepath.Join(dest.Root, dir)); err != nil {
			t.Fatal(err)
		}
	}
	laptop.replaceDisk(t)

	if _, err := Restore(t.Context(), laptop.store, laptop.vol, dest, RestoreOptions{InPlace: true}); err == nil {
		t.Fatal("the restore went through")
	}
	laptop.requireWaiting(t, false)
	laptop.index(t)

	if rep := laptop.sync(t, Options{}); len(rep.Deletions.Sent) != 0 {
		t.Errorf("sent the deletions %v", rep.Deletions.Sent)
	}
	desktop.syncs(t)
	requireEverywhere(t, want, f.hub, desktop)
}

// TestADestinationUnpluggedDuringARestoreKeepsItWaiting: the files which are not
// found then aren't ones the destination lacks.
func TestADestinationUnpluggedDuringARestoreKeepsItWaiting(t *testing.T) {
	_, laptop, _, want := restoreFleet(t)
	dest := laptop.backsUp(t, config.FormatMirror)
	laptop.replaceDisk(t)
	tree := filepath.Join(dest.Root, "pics")
	unplug := func() { _ = os.Rename(tree, tree+".away") }

	_, err := Restore(onFirstArrival{t.Context(), laptop, want, unplug}, laptop.store, laptop.vol, dest, RestoreOptions{InPlace: true})

	if err == nil {
		t.Fatal("the restore went through")
	}
	laptop.requireWaiting(t, true)
}
