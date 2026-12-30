package offload

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// probeFolders lists the probe folders under root, by their folder.
func probeFolders(t *testing.T, root, name string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() && d.Name() == name {
			rel, _ := filepath.Rel(root, filepath.Dir(p))
			out = append(out, filepath.ToSlash(rel))
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestOffloadMarksTheFolderWhileItLooksAtSFTP: beside each file and in the top
// of the volume while an sftp destination is looked at, and gone afterwards,
// also when the look fails or is interrupted. A local one gets none.
func TestOffloadMarksTheFolderWhileItLooksAtSFTP(t *testing.T) {
	cases := map[string]struct {
		typ  string
		end  func(interrupt context.CancelFunc) error
		want []string
	}{
		"sftp":        {typ: "sftp", want: []string{".", "sub"}},
		"failed look": {typ: "sftp", want: []string{".", "sub"}, end: func(context.CancelFunc) error { return errors.New("gone") }},
		"interrupted": {typ: "sftp", want: []string{".", "sub"}, end: func(interrupt context.CancelFunc) error {
			interrupt()
			return context.Canceled
		}},
		"local": {typ: "local"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeFile(t, filepath.Join(root, "sub", "a.txt"), "alpha")
			s := setupStore(t)
			indexVolume(t, s, root)
			dest := pushNativeMirror(t, s, root, t.TempDir())
			dest.Type = c.typ
			ctx, interrupt := context.WithCancel(context.Background())
			defer interrupt()
			var probe string
			var during []string
			look := func(_ context.Context, _, name string, files [][]store.Proof) ([]error, error) {
				probe = name
				if name != "" {
					during = probeFolders(t, root, name)
				}
				if c.end != nil {
					return nil, c.end(interrupt)
				}
				return make([]error, len(files)), nil
			}

			_, _ = Offload(ctx, s, root, Options{Name: volName, Paths: []string{"."}, Require: []string{"usb"},
				RequireDests: map[string]*config.Destination{"usb": dest}, Looks: map[string]Look{"usb": look}, DryRun: true})

			slices.Sort(during)
			if !slices.Equal(during, c.want) || (probe == "") != (c.typ == "local") {
				t.Errorf("probe %q stood in %v during the look, want %v", probe, during, c.want)
			}
			if probe != "" {
				if left := probeFolders(t, root, probe); len(left) != 0 {
					t.Errorf("left behind in %v", left)
				}
			}
			if entries, err := os.ReadDir(filepath.Join(root, "sub")); err != nil || len(entries) != 1 {
				t.Errorf("sub holds %v, %v; want a.txt alone", entries, err)
			}
		})
	}
}

// TestNoEmptyFolderForATargetThatGaveNoAnswer: once a target stayed silent the
// later batches need no folder that takes an empty one, and are refused like
// the first.
func TestNoEmptyFolderForATargetThatGaveNoAnswer(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to every directory")
	}
	for _, kind := range []string{"destination", "node"} {
		t.Run(kind, func(t *testing.T) {
			batchesOf(t, 1)
			s, root := pushedToT1(t, "a", "b")
			silent := func() error {
				t.Cleanup(func() { _ = os.Chmod(root, 0o755) })
				if err := os.Chmod(root, 0o500); err != nil {
					t.Fatal(err)
				}
				return errors.New("gone")
			}
			opts := requireT1(map[string]AskHeld{"t1": func(context.Context, syncproto.HeldRequest) ([]syncproto.HeldAnswer, error) {
				return nil, silent()
			}})
			if kind == "destination" {
				dest := pushNativeMirror(t, s, root, t.TempDir())
				dest.Type = "sftp"
				opts = Options{Name: volName, Paths: []string{"."}, Require: []string{"usb"},
					RequireDests: map[string]*config.Destination{"usb": dest},
					Looks: map[string]Look{"usb": func(context.Context, string, string, [][]store.Proof) ([]error, error) {
						return nil, silent()
					}}}
			}

			rep, err := Offload(context.Background(), s, root, opts)

			if err != nil || rep.NotDurable != 2 || len(rep.Blocked) != 1 {
				t.Fatalf("report = %+v, err = %v; want both files refused for one reason", rep.Blocked, err)
			}
		})
	}
}
