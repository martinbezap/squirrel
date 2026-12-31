package sync

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
)

// picsAndDocs is a packed destination "one" that volumes "pics" and "docs" were
// synced to. "docs" is left out of the config, like a volume that has left it.
func picsAndDocs(t *testing.T, docsFiles map[string]string) packedDestinations {
	t.Helper()
	p := setupPackedDestinations(t, map[string]string{"one": "1MiB"})
	p.dst = p.roots["one"]
	p.writeAndIndex(t, smallFiles)
	docs := *p.cfg.Volumes["pics"]
	docs.Name, docs.Path = "docs", t.TempDir()
	for name, content := range docsFiles {
		if err := os.WriteFile(filepath.Join(docs.Path, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := index.Index(context.Background(), p.store, docs.Path, index.Options{Name: docs.Name}); err != nil {
		t.Fatal(err)
	}
	p.syncTo(t, "one")
	p.push(t, &docs, "one", Options{Init: true})
	return p
}

func (p packedDestinations) verify(t *testing.T) RemoteVerifyReport {
	t.Helper()
	rep, err := VerifyRemote(context.Background(), p.store, p.cfg.Destinations["one"])
	if err != nil {
		t.Fatalf("VerifyRemote: %v", err)
	}
	return rep
}

func (p packedDestinations) docsVector(t *testing.T) []store.DestinationRunID {
	t.Helper()
	ctx := context.Background()
	v, err := p.store.GetVolumeByName(ctx, "docs")
	if err != nil {
		t.Fatalf("GetVolumeByName: %v", err)
	}
	vector, err := p.store.ListDestinationRunIDs(ctx, v.ID, "one")
	if err != nil {
		t.Fatalf("ListDestinationRunIDs: %v", err)
	}
	return vector
}

func TestVerifyRefusesAVolumeMarkerThatIsGone(t *testing.T) {
	p := picsAndDocs(t, map[string]string{"same.txt": "alpha"})
	if err := os.RemoveAll(p.atDestination("docs")); err != nil {
		t.Fatal(err)
	}

	_, err := VerifyRemote(context.Background(), p.store, p.cfg.Destinations["one"])

	if err == nil || !strings.Contains(err.Error(), "nothing was checked") {
		t.Fatalf("VerifyRemote = %v, want the pass refused over the marker of docs", err)
	}
}

// TestVerifyAfterAResetChecksWhatWasSentSince: a volume that hasn't synced since
// the reset has no marker on the new root, and the pass asks for none. What it
// then finds lost raises the alarm, which ends once the files are back.
func TestVerifyAfterAResetChecksWhatWasSentSince(t *testing.T) {
	p := picsAndDocs(t, map[string]string{"note.txt": "note"})
	p.replaceRootWithEmpty(t, "one")
	p.reset(t, "one")
	p.syncTo(t, "one")
	if rep := p.verify(t); !rep.Clean() || rep.PacksVerified == 0 {
		t.Fatalf("verify after the reset = %+v, want its packs verified", rep)
	}

	putBack := p.loseArtifacts(t)
	if rep := p.verify(t); len(rep.PacksMissing) == 0 || !rep.AlarmRaised {
		t.Fatalf("verify with the packs gone = %+v, want them missing and an alarm", rep)
	}

	putBack()
	if rep := p.verify(t); !rep.Clean() || !rep.AlarmCleared {
		t.Fatalf("verify with the packs back = %+v, want the alarm cleared", rep)
	}
}

// TestVerifyAfterAResetVouchesOnlyForVolumesSyncedSince: "docs" holds nothing
// but content that "pics" sent again, yet its own listing was not sent since the
// reset.
func TestVerifyAfterAResetVouchesOnlyForVolumesSyncedSince(t *testing.T) {
	p := picsAndDocs(t, map[string]string{"same.txt": "alpha"})
	p.reset(t, "one")
	p.syncTo(t, "one")

	if rep := p.verify(t); !rep.Clean() {
		t.Fatalf("verify = %+v, want it clean", rep)
	}

	p.requireVector(t, "one")
	if vector := p.docsVector(t); len(vector) != 0 {
		t.Fatalf("durability vector of docs = %v, want none until docs syncs again", vector)
	}
}
