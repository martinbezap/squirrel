package sync

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/store"
)

const proofIsGone = "`offload` frees nothing"

// addFiles gives volume count more small files and indexes them.
func (v twoVolumes) addFiles(t *testing.T, volume string, count int) {
	t.Helper()
	for i := range count {
		name := fmt.Sprintf("small-%02d.txt", i)
		v.files[volume][name] = volume + " " + name
		writeFile(t, filepath.Join(v.vols[volume].Path, name), v.files[volume][name])
	}
	if _, err := index.Index(context.Background(), v.store, v.vols[volume].Path, index.Options{Name: volume}); err != nil {
		t.Fatal(err)
	}
}

// onAnOlderCopy puts an older copy of a mirror's root in place, which lacks
// c.bin of both volumes. restore brings the right root back.
func onAnOlderCopy(t *testing.T, v twoVolumes) (restore func()) {
	t.Helper()
	v.mustPush(t, "pics")
	v.mustPush(t, "docs")
	restore = lostRoots[len(lostRoots)-1].lose(t, v)
	v.files["docs"]["c.bin"] = v.files["pics"]["c.bin"]
	return restore
}

func TestRefusedMirrorPushWithdrawsTheProofOfEveryVolume(t *testing.T) {
	v := setupTwoVolumes(t, config.FormatMirror)
	restore := onAnOlderCopy(t, v)
	pics, docs := len(v.files["pics"]), len(v.files["docs"])

	_, err := v.dryRun(t, "pics")
	if !errors.Is(err, ErrRefused) || strings.Contains(err.Error(), proofIsGone) {
		t.Fatalf("dry run = %v, want a refusal that leaves the proof", err)
	}
	v.requireFreeable(t, "pics", pics)
	v.requireFreeable(t, "docs", docs)

	rep, err := v.push(t, "pics", nil)
	if !errors.Is(err, ErrRefused) || rep.Status != store.RunStatusRefused || !strings.Contains(err.Error(), "until `squirrel verify one` has confirmed them again") || !strings.Contains(err.Error(), proofIsGone) {
		t.Fatalf("push = status=%q err=%v, want a refusal that says how the proof comes back", rep.Status, err)
	}
	for _, volume := range []string{"pics", "docs"} {
		v.requireFreeable(t, volume, 0)
		v.requireMethod(t, volume, store.VerifyMethodPresenceSize)
	}

	restore()
	verified, err := VerifyRemote(context.Background(), v.store, v.dest)
	if err != nil || verified.PathsReread != pics+docs {
		t.Fatalf("VerifyRemote re-read %d of %d copies, err=%v", verified.PathsReread, pics+docs, err)
	}
	v.requireFreeable(t, "pics", pics)
	v.requireFreeable(t, "docs", docs)
	v.requireMethod(t, "pics", store.VerifyMethodFingerprint)
	v.requireMethod(t, "docs", store.VerifyMethodFingerprint)
}

func TestPushKeepsTheProofWhenTheMirrorCannotBeRead(t *testing.T) {
	for name, fails := range map[string]func(op, name string) bool{
		"receipt": func(op, name string) bool { return op == "stat" && path.Base(path.Dir(name)) == IndexDirName },
		"root":    func(op, name string) bool { return op == "list" && name == "." },
	} {
		t.Run(name, func(t *testing.T) {
			v := setupTwoVolumes(t, config.FormatMirror)
			onAnOlderCopy(t, v)
			_, err := v.push(t, "pics", func(tr transport) transport { return refusingTransport{transport: tr, refuse: fails} })
			if !errors.Is(err, errRefusedCall) || errors.Is(err, ErrRefused) {
				t.Fatalf("push = %v, want the failed read and no refusal", err)
			}
			v.requireFreeable(t, "pics", len(v.files["pics"]))
			v.requireMethod(t, "pics", store.VerifyMethodFingerprint)
		})
	}
}

// TestRefusedPushAfterAFormatSwitchWithdrawsTheProof: a mirror turned
// encrypted holds records that nothing of an encrypted destination looks at.
func TestRefusedPushAfterAFormatSwitchWithdrawsTheProof(t *testing.T) {
	v := setupTwoVolumes(t, config.FormatMirror)
	v.mustPush(t, "pics")
	v.mustPush(t, "docs")
	v.dest.Format, v.dest.PackThreshold, v.dest.PackSize = config.FormatEncrypted, 1<<20, 64<<10
	v.dest.KeyFile = filepath.Join(filepath.Dir(v.dest.Root), "key.txt")
	if _, err := v.push(t, "pics", nil); !errors.Is(err, ErrRefused) {
		t.Fatalf("push = %v, want a refusal", err)
	}
	v.requireFreeable(t, "pics", 0)
	v.requireFreeable(t, "docs", 0)
}

// TestAnEncryptedDestinationTurnedMirrorFreesNothing: the push is refused at
// the root marker, and the look before a deletion finds no record of an
// encrypted destination true on a mirror.
func TestAnEncryptedDestinationTurnedMirrorFreesNothing(t *testing.T) {
	v := setupTwoVolumes(t, config.FormatEncrypted)
	v.mustPush(t, "pics")
	v.dest.Format, v.dest.PackThreshold, v.dest.PackSize = config.FormatMirror, 0, 0
	if _, err := v.push(t, "pics", nil); !errors.Is(err, ErrRefused) {
		t.Fatalf("push = %v, want a refusal", err)
	}
	rep, err := offload.Offload(context.Background(), v.store, v.vols["pics"].Path, offload.Options{KeyRefusal: everyKeyChecked,
		Name: "pics", Paths: []string{"."}, Require: []string{"one"}, RequireDests: declared(v.dest), Looks: looking(declared(v.dest), v.vols["pics"].Path),
	})
	if err != nil || rep.Offloaded != 0 {
		t.Fatalf("offload freed %d file(s), err=%v; want none: %+v", rep.Offloaded, err, rep.Results)
	}
}

// TestRefusedPackedPushForAMissingMapGivesTheProofBack: with every object and
// pack in place, one verify confirms all of them again.
func TestRefusedPackedPushForAMissingMapGivesTheProofBack(t *testing.T) {
	v := setupTwoVolumes(t, config.FormatEncrypted)
	v.dest.PackThreshold = 100 << 10
	v.addFiles(t, "pics", 2)
	rep := v.mustPush(t, "pics")
	v.mustPush(t, "docs")
	placementMap := filepath.Join(v.dest.Root, mapName(rep.RunID))
	content, err := os.ReadFile(placementMap)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(placementMap); err != nil {
		t.Fatal(err)
	}
	if _, err := v.push(t, "pics", nil); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), proofIsGone) {
		t.Fatalf("push = %v, want a refusal that says the proof is gone", err)
	}
	v.requireFreeable(t, "pics", 0)
	v.requireFreeable(t, "docs", 0)

	writeFile(t, placementMap, string(content))
	if _, err := VerifyRemote(context.Background(), v.store, v.dest); err != nil {
		t.Fatalf("VerifyRemote: %v", err)
	}
	v.requireFreeable(t, "pics", len(v.files["pics"]))
	v.requireFreeable(t, "docs", len(v.files["docs"]))
}
