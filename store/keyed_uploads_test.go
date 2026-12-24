package store

import (
	"cmp"
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// Objects and packs that name the same keys on a destination count together,
// and records that name none count nowhere.
func TestCountKeyedUploads(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	vID := makeVolume(t, s, "/v")
	runID := makeRun(t, s, vID)
	object := func(path string, hashByte byte, destination string, keys ...string) {
		t.Helper()
		contentID := packContentFixture(t, s, vID, runID, path, hashByte)
		if err := s.InsertRemoteObject(ctx, RemoteObject{ContentID: contentID, Destination: destination, UploadedRunID: runID, KeyFingerprints: keys}); err != nil {
			t.Fatalf("InsertRemoteObject: %v", err)
		}
	}
	object("a", 0xa1, "one", "aa")
	object("b", 0xb2, "one", "aa", "bb")
	object("c", 0xc3, "two", "aa")
	object("d", 0xd4, "one")
	packed := packContentFixture(t, s, vID, runID, "e", 0xe5)
	recordPack(t, s, singlePack(0x01, packed, runID), RemotePack{Destination: "one", UploadedRunID: runID, KeyFingerprints: []string{"aa"}})

	got, err := s.CountKeyedUploads(ctx)
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(got, func(a, b KeyedUploads) int {
		return cmp.Or(strings.Compare(a.Destination, b.Destination), slices.Compare(a.Fingerprints, b.Fingerprints))
	})
	want := []KeyedUploads{
		{Destination: "one", Fingerprints: []string{"aa"}, Records: 2},
		{Destination: "one", Fingerprints: []string{"aa", "bb"}, Records: 1},
		{Destination: "two", Fingerprints: []string{"aa"}, Records: 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("CountKeyedUploads = %+v, want %+v", got, want)
	}
}
