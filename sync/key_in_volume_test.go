package sync

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
)

// keyVolumes is a config folder under root/outer/inner, holding the key file,
// and volumes that may or may not reach around it.
type keyVolumes struct {
	store *store.Store
	root  string
	conf  string
}

func setupKeyVolumes(t *testing.T) keyVolumes {
	t.Helper()
	root := t.TempDir()
	k := keyVolumes{root: root, conf: filepath.Join(root, "outer", "inner", "squirrel")}
	for _, dir := range []string{k.conf, filepath.Join(root, "photos"), filepath.Join(root, "usb")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		writeSpoiled(t, filepath.Join(dir, "a.txt"), []byte("in "+filepath.Base(dir)))
	}
	if err := os.Remove(filepath.Join(root, "usb", "a.txt")); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(filepath.Join(root, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	k.store = s
	return k
}

// load writes a config declaring the named volumes, each at its folder under
// root, loads it, and indexes them.
func (k keyVolumes) load(t *testing.T, folders map[string]string) *config.Config {
	t.Helper()
	body := "[destinations.usb]\ntype = \"local\"\nroot = " + strconv.Quote(filepath.Join(k.root, "usb")) + "\nformat = \"mirror\"\n"
	for name, folder := range folders {
		body += "[volumes." + name + "]\npath = " + strconv.Quote(filepath.Join(k.root, folder)) + "\nsync_to = [\"usb\"]\n"
	}
	path := filepath.Join(k.conf, "config.toml")
	writeSpoiled(t, path, []byte(body))
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	for name, v := range cfg.Volumes {
		if _, err := index.Index(context.Background(), k.store, v.Path, index.Options{Name: name}); err != nil {
			t.Fatalf("index: %v", err)
		}
	}
	return cfg
}

func (k keyVolumes) push(cfg *config.Config, volume string) (Report, error) {
	pair := Pair{Volume: cfg.Volumes[volume], Destination: cfg.Destinations["usb"]}
	return RunPair(context.Background(), k.store, nil, pair, Options{Init: true})
}

func (k keyVolumes) wantRefused(t *testing.T, cfg *config.Config, volume string) {
	t.Helper()
	rep, err := k.push(cfg, volume)
	if !errors.Is(err, ErrRefused) || rep.Status != store.RunStatusRefused {
		t.Fatalf("push of %s: status=%q err=%v, want a recorded refusal", volume, rep.Status, err)
	}
	for _, want := range []string{`lies in volume "` + volume + `"`, "--config or SQUIRREL_CONFIG", "move the file it points to", "delete the copies", "start a new root"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want it to say %q", err, want)
		}
	}
	run, err := k.store.GetRun(context.Background(), rep.RunID)
	if err != nil || run.Status != store.RunStatusRefused {
		t.Fatalf("run %d = %+v, %v; want it recorded as refused", rep.RunID, run, err)
	}
	if held, err := os.ReadDir(filepath.Join(k.root, "usb")); err != nil || len(held) != 0 {
		t.Fatalf("the destination holds %v, %v", held, err)
	}
}

func (k keyVolumes) saveKey(t *testing.T) {
	t.Helper()
	_, content := testKeyFile(t, 1)
	writeSpoiled(t, filepath.Join(k.conf, "key.txt"), content)
}

// A push refuses a volume that holds the key file, whatever the target, from
// the moment the file is there.
func TestPushRefusesAVolumeThatHoldsTheKeyFile(t *testing.T) {
	k := setupKeyVolumes(t)
	cfg := k.load(t, map[string]string{"inner": "outer/inner", "outer": "outer"})
	k.saveKey(t)
	for _, volume := range []string{"inner", "outer"} {
		k.wantRefused(t, cfg, volume)
	}
	for _, pair := range []Pair{
		{Volume: cfg.Volumes["inner"], Node: &config.Node{Name: "hub", Endpoint: &url.URL{Scheme: "https", Host: "hub.invalid"}}},
		{Volume: cfg.Volumes["inner"], Destination: &config.Destination{Name: "repo", Type: "kopia"}},
	} {
		if rep, err := RunPair(context.Background(), k.store, nil, pair, Options{}); !errors.Is(err, ErrRefused) || rep.Status != store.RunStatusRefused {
			t.Fatalf("push to %s: status=%q err=%v, want a recorded refusal", pair.TargetName(), rep.Status, err)
		}
	}
}

func TestPushRecordsARefusalForAMachineWhoseEndpointChanged(t *testing.T) {
	ctx := context.Background()
	k := setupKeyVolumes(t)
	cfg := k.load(t, map[string]string{"inner": "outer/inner"})
	k.saveKey(t)
	peer, err := k.store.GetOrCreatePeerNode(ctx, "hub", "https://old.invalid", true)
	if err != nil {
		t.Fatal(err)
	}
	hub := &config.Node{Name: "hub", Endpoint: &url.URL{Scheme: "https", Host: "new.invalid"}}
	rep, err := RunPair(ctx, k.store, nil, Pair{Volume: cfg.Volumes["inner"], Node: hub}, Options{})
	if !errors.Is(err, ErrRefused) || rep.Status != store.RunStatusRefused {
		t.Fatalf("push: status=%q err=%v, want a recorded refusal", rep.Status, err)
	}
	run, err := k.store.GetRun(ctx, rep.RunID)
	if err != nil || run.PeerNodeID.Int64 != peer.ID {
		t.Fatalf("run %d = %+v, %v; want it recorded for node %d", rep.RunID, run, err, peer.ID)
	}
}

// The key usually exists before the volume that holds it is declared.
func TestPushRefusesAVolumeAddedAroundTheKeyFile(t *testing.T) {
	k := setupKeyVolumes(t)
	k.saveKey(t)
	k.load(t, map[string]string{"photos": "photos"})
	k.wantRefused(t, k.load(t, map[string]string{"photos": "photos", "inner": "outer/inner"}), "inner")
}

func TestPushRefusesAKeyFileLinkedIntoAVolume(t *testing.T) {
	k := setupKeyVolumes(t)
	cfg := k.load(t, map[string]string{"photos": "photos"})
	_, content := testKeyFile(t, 1)
	held := filepath.Join(k.root, "photos", "kit")
	writeSpoiled(t, held, content)
	if err := os.Symlink(held, filepath.Join(k.conf, "key.txt")); err != nil {
		t.Fatal(err)
	}
	k.wantRefused(t, cfg, "photos")
}

// An exact copy of the key file in a volume stops its push under any name,
// until the copy is gone and the volume indexed again. A copy that differs is
// an ordinary file.
func TestPushRefusesACopyOfTheKeyFile(t *testing.T) {
	k := setupKeyVolumes(t)
	_, content := testKeyFile(t, 1)
	writeSpoiled(t, filepath.Join(k.conf, "key.txt"), content)
	held := filepath.Join(k.root, "photos", "kit.txt")
	writeSpoiled(t, held, content)
	cfg := k.load(t, map[string]string{"photos": "photos"})

	rep, err := k.push(cfg, "photos")
	if !errors.Is(err, ErrRefused) || rep.Status != store.RunStatusRefused {
		t.Fatalf("push: status=%q err=%v, want a recorded refusal", rep.Status, err)
	}
	for _, want := range []string{"kit.txt in volume \"photos\" is a copy of the key file", "squirrel index photos", "start a new root"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want it to say %q", err, want)
		}
	}
	if entries, err := os.ReadDir(filepath.Join(k.root, "usb")); err != nil || len(entries) != 0 {
		t.Fatalf("the destination holds %v, %v", entries, err)
	}

	writeSpoiled(t, held, append(content, ' '))
	cfg = k.load(t, map[string]string{"photos": "photos"})
	if rep, err := k.push(cfg, "photos"); err != nil || rep.Status != store.RunStatusSuccess {
		t.Fatalf("push beside a changed copy: status=%q err=%v", rep.Status, err)
	}
}

// A key.txt that holds no key, and a key file outside the volume, leave the
// push alone.
func TestPushTakesAVolumeWithoutTheKeyFile(t *testing.T) {
	k := setupKeyVolumes(t)
	cfg := k.load(t, map[string]string{"inner": "outer/inner", "photos": "photos"})
	writeSpoiled(t, filepath.Join(k.conf, "key.txt"), []byte("the key is under the mat\n"))
	if rep, err := k.push(cfg, "inner"); err != nil || rep.Status != store.RunStatusSuccess {
		t.Fatalf("push beside an unrelated key.txt: status=%q err=%v", rep.Status, err)
	}
	k.saveKey(t)
	if rep, err := k.push(cfg, "photos"); err != nil || rep.Status != store.RunStatusSuccess {
		t.Fatalf("push of a volume away from the key file: status=%q err=%v", rep.Status, err)
	}
}
