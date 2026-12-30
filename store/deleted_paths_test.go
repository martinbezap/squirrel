package store

import (
	"bytes"
	"errors"
	"slices"
	"testing"
)

func (f agreedFixture) requireDeleted(t *testing.T, path string, fill byte) {
	t.Helper()
	want := digest(fill)
	if fill == 0 {
		want = nil
	}
	if got, err := f.GetDeleted(t.Context(), f.peer.VolumeID, path); err != nil || !bytes.Equal(got, want) {
		t.Errorf("deleted at %s = %x, %v, want %x", path, got, err, want)
	}
}

func TestRecordDeletionTakesTheRowOutAndRemembersIt(t *testing.T) {
	f := newAgreedFixture(t)
	f.list(t, "trips/a", 1, StatusPresent)
	if err := f.RecordDeletion(t.Context(), f.run, f.peer, AgreedFile{"trips/a", digest(1)}); err != nil {
		t.Fatal(err)
	}
	f.requireSuperseded(t, "trips/a")
	f.requireDeleted(t, "trips/a", 1)
	f.requireAgreedDeleted(t, f.peer, "trips/a")

	if err := f.FinishRun(t.Context(), f.run, RunStatusSuccess, "", 0); err != nil {
		t.Fatal(err)
	}
	if err := f.RecordDeletion(t.Context(), f.run, f.peer, AgreedFile{"b", digest(1)}); !errors.Is(err, ErrAlreadyFinished) {
		t.Errorf("a deletion for an ended run: %v", err)
	}
}

func TestAFileAtADeletedPathEndsTheDeletionForEveryPeer(t *testing.T) {
	for name, putBack := range map[string]func(*testing.T, agreedFixture) error{
		"a scan": func(t *testing.T, f agreedFixture) error {
			return f.ApplyIndexBatch(t.Context(), f.run, []IndexBatchEntry{{Kind: BatchOpUpsert, Row: FileRow{VolumeID: f.peer.VolumeID, Path: "a", Blake3: digest(1), SizeBytes: 1,
				MtimeNs: 1, Status: StatusPresent, FirstSeenRunID: f.run, LastSeenRunID: f.run, IndexedAtNs: 1}}})
		},
		"an arrival": func(t *testing.T, f agreedFixture) error {
			return f.RecordArrival(t.Context(), FileRow{VolumeID: f.peer.VolumeID, Path: "a", Blake3: digest(1), SizeBytes: 1,
				MtimeNs: 1, Status: StatusPresent, FirstSeenRunID: f.run, LastSeenRunID: f.run, IndexedAtNs: 1}, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAgreedFixture(t)
			f.list(t, "a", 1, StatusPresent)
			if err := f.Agree(t.Context(), f.other, []AgreedFile{{"a", digest(1)}}); err != nil {
				t.Fatal(err)
			}
			if err := f.RecordDeletion(t.Context(), f.run, f.peer, AgreedFile{"a", digest(1)}); err != nil {
				t.Fatal(err)
			}
			if err := putBack(t, f); err != nil {
				t.Fatal(err)
			}
			f.requireDeleted(t, "a", 0)
			f.requireAgreedDeleted(t, f.peer, "a")
			f.requireAgreedDeleted(t, f.other, "a")
		})
	}
}

func TestAFetchedFileAtADeletedPathEndsTheDeletion(t *testing.T) {
	f := newAgreedFixture(t)
	if err := f.Agree(t.Context(), f.other, []AgreedFile{{"a", digest(1)}}); err != nil {
		t.Fatal(err)
	}
	if err := f.RecordDeletion(t.Context(), f.run, f.peer, AgreedFile{"a", digest(1)}); err != nil {
		t.Fatal(err)
	}
	if err := f.RecordFetched(t.Context(), f.run, f.peer, AgreedFile{"a", digest(2)}); err != nil {
		t.Fatal(err)
	}
	f.requireDeleted(t, "a", 0)
	f.requireAgreed(t, f.peer, "a", 2)
	f.requireAgreedDeleted(t, f.other, "a")
}

func TestADeletionCountsWhileTheVolumeHasItsContent(t *testing.T) {
	f := newAgreedFixture(t)
	for path, fill := range map[string]byte{"a": 1, "trips/b": 2, "trips/2026/c": 2, "trips/lost": 3} {
		if err := f.MarkDeleted(t.Context(), f.peer.VolumeID, f.run, AgreedFile{path, digest(fill)}); err != nil {
			t.Fatal(err)
		}
	}
	f.list(t, ".squirrel-history/run-1/a", 1, StatusPresent)
	f.list(t, ".squirrel-history/run-1/trips/b", 2, StatusPresent)
	f.list(t, ".squirrel-history/run-1/trips/lost", 3, StatusMissing)
	f.list(t, "sub/.squirrel-history/run-1/trips/lost", 3, StatusPresent)
	for folder, want := range map[string][]string{"": {"a"}, "trips": {"trips/b"}, "trips/2026": {"trips/2026/c"}, "trip": nil} {
		files, err := f.ListDeletedInFolder(t.Context(), f.peer.VolumeID, folder)
		if got := pathsOf(files); err != nil || !slices.Equal(got, want) {
			t.Errorf("deleted in %q = %v, %v, want %v", folder, got, err, want)
		}
	}
	for path, want := range map[string]bool{"a": true, "trips/lost": false, "never": false} {
		if got, err := f.KeepsDeleted(t.Context(), f.peer.VolumeID, path); err != nil || got != want {
			t.Errorf("keeps %s = %v, %v, want %v", path, got, err, want)
		}
	}
	if copies, err := f.ListCopies(t.Context(), f.peer.VolumeID, digest(3)); err != nil || len(copies) != 0 {
		t.Errorf("copies of the lost file = %+v, %v, want none", copies, err)
	}
}

func TestListGoneNamesTheAgreedFilesWhichAreMissing(t *testing.T) {
	f := newAgreedFixture(t)
	f.list(t, "gone", 1, StatusMissing)
	f.list(t, "moved", 2, StatusMissing)
	f.list(t, "to/moved", 2, StatusPresent)
	f.list(t, "never agreed", 3, StatusMissing)
	f.list(t, "freed", 4, StatusOffloaded)
	f.list(t, "here", 5, StatusPresent)
	f.list(t, "edited", 6, StatusMissing)
	f.list(t, ".squirrel-history/run-1/gone", 1, StatusPresent)
	f.list(t, "shelved", 8, StatusMissing)
	f.list(t, "sub/.squirrel-history/run-1/shelved", 8, StatusPresent)
	agreed := []AgreedFile{{"gone", digest(1)}, {"moved", digest(2)}, {"freed", digest(4)}, {"here", digest(5)}, {"edited", digest(7)}, {"shelved", digest(8)}}
	if err := f.Agree(t.Context(), f.peer, agreed); err != nil {
		t.Fatal(err)
	}
	if err := f.AgreeDeleted(t.Context(), f.peer, agreed[:1]); err != nil {
		t.Fatal(err)
	}
	got, err := f.ListGone(t.Context(), f.peer)
	want := []GoneFile{
		{Path: "edited", Blake3: digest(7), Had: digest(6)},
		{Path: "gone", Blake3: digest(1), Had: digest(1)},
		{Path: "moved", Blake3: digest(2), Had: digest(2), Moved: true},
		{Path: "shelved", Blake3: digest(8), Had: digest(8)},
	}
	if err != nil || !slices.EqualFunc(got, want, func(a, b GoneFile) bool {
		return a.Path == b.Path && a.Moved == b.Moved && bytes.Equal(a.Blake3, b.Blake3) && bytes.Equal(a.Had, b.Had)
	}) {
		t.Errorf("gone = %+v, %v, want %+v", got, err, want)
	}
	if n, err := f.CountAgreed(t.Context(), f.peer); err != nil || n != 5 {
		t.Errorf("agreed = %d, %v, want 5", n, err)
	}
	for fill, want := range map[byte]bool{2: true, 8: false} {
		if got, err := f.HasPresentContent(t.Context(), f.peer.VolumeID, digest(fill)); err != nil || got != want {
			t.Errorf("has content %d = %v, %v, want %v", fill, got, err, want)
		}
	}
}

func TestListUntoldNamesTheDeletionsAPeerHasNotHeard(t *testing.T) {
	f := newAgreedFixture(t)
	if err := f.Agree(t.Context(), f.other, []AgreedFile{{"a", digest(1)}, {"b", digest(2)}}); err != nil {
		t.Fatal(err)
	}
	if err := f.RecordDeletion(t.Context(), f.run, f.peer, AgreedFile{"a", digest(3)}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		peer Peer
		want []string
	}{{f.peer, nil}, {f.other, []string{"a"}}} {
		files, err := f.ListUntold(t.Context(), c.peer)
		if got := pathsOf(files); err != nil || !slices.Equal(got, c.want) {
			t.Errorf("untold = %v, %v, want %v", got, err, c.want)
		}
	}
	if err := f.ForgetSharedState(t.Context(), f.peer.VolumeID); err != nil {
		t.Fatal(err)
	}
	f.requireDeleted(t, "a", 0)
	f.requireAgreed(t, f.other, "b", 0)
}
