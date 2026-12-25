package sync

import (
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
)

const proofIsGone = "until then `offload` frees nothing"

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
	v := setupTwoVolumes(t, config.LayoutMirror)
	v.addFiles(t, "pics", 30)
	v.addFiles(t, "docs", 30)
	restore := onAnOlderCopy(t, v)
	pics, docs := len(v.files["pics"]), len(v.files["docs"])

	_, err := v.dryRun(t, "pics")
	if !errors.Is(err, ErrRefused) || strings.Contains(err.Error(), proofIsGone) {
		t.Fatalf("dry run = %v, want a refusal that leaves the proof", err)
	}
	v.requireFreeable(t, "pics", pics)
	v.requireFreeable(t, "docs", docs)

	rep, err := v.push(t, "pics", nil)
	if !errors.Is(err, ErrRefused) || rep.Status != store.RunStatusRefused || !strings.Contains(err.Error(), "squirrel verify one` once") || !strings.Contains(err.Error(), proofIsGone) {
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
			v := setupTwoVolumes(t, config.LayoutMirror)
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

// TestRefusedMirrorPushWithdrawsTheProofOfPackedRecords: a destination
// switched from the packed layout holds none of its files as a mirror.
func TestRefusedMirrorPushWithdrawsTheProofOfPackedRecords(t *testing.T) {
	v := setupTwoVolumes(t, config.LayoutPacked)
	v.mustPush(t, "pics")
	v.mustPush(t, "docs")
	v.dest.Layout = config.LayoutMirror
	if _, err := v.push(t, "pics", nil); !errors.Is(err, ErrRefused) {
		t.Fatalf("push = %v, want a refusal", err)
	}
	v.requireFreeable(t, "pics", 0)
	v.requireFreeable(t, "docs", 0)
}

func TestRefusedSftpMirrorPromisesNoProof(t *testing.T) {
	v := setupTwoVolumes(t, config.LayoutMirror)
	v.dest.Type = "sftp"
	h := &mirrorHandler{destinationRoot: newDestinationRoot(v.store, v.dest, "pics"), vol: v.vols["pics"]}
	err := h.foreignHistory(context.Background(), 1, true)
	if !errors.Is(err, ErrRefused) || strings.Contains(err.Error(), proofIsGone) {
		t.Fatalf("refusal = %v, want one without a word about the proof", err)
	}
}
