package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"testing"
)

// packContentFixture upserts one file so a contents row exists and returns
// its content id. hashByte seeds a distinct BLAKE3 per call.
func packContentFixture(t *testing.T, s *Store, vID, runID int64, path string, hashByte byte) int64 {
	t.Helper()
	ctx := context.Background()
	if err := s.Upsert(ctx, FileRow{
		VolumeID: vID, Path: path, Blake3: digest(hashByte), SizeBytes: 1, MtimeNs: 1,
		Status: StatusPresent, FirstSeenRunID: runID, LastSeenRunID: runID, IndexedAtNs: 1,
	}, nil); err != nil {
		t.Fatalf("Upsert %s: %v", path, err)
	}
	row, err := s.GetByPath(ctx, vID, path)
	if err != nil {
		t.Fatalf("GetByPath %s: %v", path, err)
	}
	return row.ContentID
}

func packKey(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

// TestInsertPacksRoundTrip: a pack and its members insert atomically and
// read back with the freshly assigned pack id linking members to the pack.
func TestInsertPacksRoundTrip(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	vID := makeVolume(t, s, "/v")
	runID := makeRun(t, s, vID)
	c1 := packContentFixture(t, s, vID, runID, "a.txt", 0xa1)
	c2 := packContentFixture(t, s, vID, runID, "b.txt", 0xa2)

	err := s.InsertPacks(ctx, []PackWrite{{
		Pack: Pack{PackKey: packKey(0x11), SizeBytes: 500, MemberCount: 2, CreatedRunID: runID},
		Members: []PackMember{
			{ContentID: c1, ByteOffset: 512, ByteLength: 1},
			{ContentID: c2, ByteOffset: 1024, ByteLength: 1},
		},
	}})
	if err != nil {
		t.Fatalf("InsertPacks: %v", err)
	}

	pack, err := s.GetPackByKey(ctx, packKey(0x11))
	if err != nil {
		t.Fatalf("GetPackByKey: %v", err)
	}
	if pack.SizeBytes != 500 || pack.MemberCount != 2 || pack.CreatedRunID != runID {
		t.Fatalf("pack = %+v, want size 500 members 2 run %d", pack, runID)
	}

	members, err := s.ListPackMembers(ctx, pack.ID)
	if err != nil {
		t.Fatalf("ListPackMembers: %v", err)
	}
	if len(members) != 2 || members[0].ContentID != c1 || members[0].ByteOffset != 512 ||
		members[1].ContentID != c2 || members[1].PackID != pack.ID {
		t.Fatalf("members = %+v, want c1@512 then c2 linked to pack %d", members, pack.ID)
	}
}

// landPack records one single-member pack as a sync to destination does, and
// returns its id.
func landPack(t *testing.T, s *Store, vID, contentID int64, destination string, key byte) int64 {
	t.Helper()
	ctx := context.Background()
	runID, err := s.BeginRun(ctx, RunKindSync, vID, destination)
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := s.InsertPacks(ctx, []PackWrite{{
		Pack:    Pack{PackKey: packKey(key), SizeBytes: 50, CreatedRunID: runID},
		Members: []PackMember{{ContentID: contentID, ByteOffset: 512, ByteLength: 1}},
	}}); err != nil {
		t.Fatalf("InsertPacks: %v", err)
	}
	pack, err := s.GetPackByKey(ctx, packKey(key))
	if err != nil {
		t.Fatalf("GetPackByKey: %v", err)
	}
	if err := s.InsertRemotePack(ctx, RemotePack{PackID: pack.ID, Destination: destination, UploadedRunID: runID}); err != nil {
		t.Fatalf("InsertRemotePack: %v", err)
	}
	return pack.ID
}

// TestGetPackMemberPerDestination: one content sits in a pack per destination,
// and each destination is pointed at the bytes it holds, with or without
// upload records.
func TestGetPackMemberPerDestination(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	vID := makeVolume(t, s, "/v")
	runID := makeRun(t, s, vID)
	c1 := packContentFixture(t, s, vID, runID, "a.txt", 0xa1)
	requirePack := func(destination string, want int64) {
		t.Helper()
		m, err := s.GetPackMember(ctx, c1, destination)
		if err != nil || m.PackID != want {
			t.Fatalf("GetPackMember(%q) = %+v (err %v), want pack %d", destination, m, err, want)
		}
	}
	if _, err := s.GetPackMember(ctx, c1, "one"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("GetPackMember of unpacked content = %v, want ErrNoRows", err)
	}

	one := landPack(t, s, vID, c1, "one", 0x01)
	two := landPack(t, s, vID, c1, "two", 0x02)
	requirePack("one", one)
	requirePack("two", two)

	if err := s.InsertRemoteObject(ctx, RemoteObject{ContentID: c1, Destination: "objects", UploadedRunID: runID}); err != nil {
		t.Fatalf("InsertRemoteObject: %v", err)
	}
	if _, err := s.GetPackMember(ctx, c1, "objects"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("GetPackMember where the content is an object = %v, want ErrNoRows", err)
	}

	if _, _, err := s.ResetDestination(ctx, "one"); err != nil {
		t.Fatalf("ResetDestination: %v", err)
	}
	requirePack("one", one)
	requirePack("unknown", two)
}

// TestGetPackMemberPrefersAVerifiedPack: of the packs a destination records
// with the content, one whose verification stands is read before a newer
// one without.
func TestGetPackMemberPrefersAVerifiedPack(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	vID := makeVolume(t, s, "/v")
	c1 := packContentFixture(t, s, vID, makeRun(t, s, vID), "a.txt", 0xa1)
	older := landPack(t, s, vID, c1, "one", 0x01)
	newer := landPack(t, s, vID, c1, "one", 0x02)

	for _, want := range []int64{newer, older} {
		m, err := s.GetPackMember(ctx, c1, "one")
		if err != nil || m.PackID != want {
			t.Fatalf("GetPackMember = %+v (err %v), want pack %d", m, err, want)
		}
		if err := s.MarkRemotePackVerified(ctx, older, "one", NowNs()); err != nil {
			t.Fatal(err)
		}
	}
}

// TestGetPackMemberYieldsToAVerifiedObject: where a destination records the
// content as its own verified object, a pack without a verification is not
// what a restore reads.
func TestGetPackMemberYieldsToAVerifiedObject(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	vID := makeVolume(t, s, "/v")
	runID := makeRun(t, s, vID)
	c1 := packContentFixture(t, s, vID, runID, "a.txt", 0xa1)
	pack := landPack(t, s, vID, c1, "one", 0x01)
	if err := s.InsertRemoteObject(ctx, RemoteObject{ContentID: c1, Destination: "one", UploadedRunID: runID}); err != nil {
		t.Fatalf("InsertRemoteObject: %v", err)
	}
	requirePack := func(when string) {
		t.Helper()
		if m, err := s.GetPackMember(ctx, c1, "one"); err != nil || m.PackID != pack {
			t.Fatalf("GetPackMember %s = %+v (err %v), want pack %d", when, m, err, pack)
		}
	}
	requirePack("while neither is verified")

	if err := s.MarkRemoteObjectVerified(ctx, c1, "one", NowNs()); err != nil {
		t.Fatal(err)
	}
	if m, err := s.GetPackMember(ctx, c1, "one"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("GetPackMember beside a verified object = %+v (err %v), want ErrNoRows", m, err)
	}

	if err := s.MarkRemotePackVerified(ctx, pack, "one", NowNs()); err != nil {
		t.Fatal(err)
	}
	requirePack("once both are verified")
}

// TestInsertPacksRejectsBadKey: a pack key that is not 32 bytes is refused
// (the schema CHECK plus the accessor guard).
func TestInsertPacksRejectsBadKey(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	vID := makeVolume(t, s, "/v")
	runID := makeRun(t, s, vID)
	err := s.InsertPacks(ctx, []PackWrite{{
		Pack: Pack{PackKey: []byte("short"), SizeBytes: 1, MemberCount: 0, CreatedRunID: runID},
	}})
	if err == nil {
		t.Fatalf("InsertPacks accepted a non-32-byte pack key")
	}
}
