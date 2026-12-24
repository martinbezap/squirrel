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

// recordPack records write as landed on upload's destination and returns the
// pack's id.
func recordPack(t *testing.T, s *Store, write PackWrite, upload RemotePack) int64 {
	t.Helper()
	ctx := context.Background()
	if err := s.RecordPack(ctx, write, upload); err != nil {
		t.Fatalf("RecordPack: %v", err)
	}
	records, err := s.ListRemotePacks(ctx, upload.Destination)
	if err != nil {
		t.Fatalf("ListRemotePacks: %v", err)
	}
	for _, r := range records {
		if bytes.Equal(r.PackKey, write.Pack.PackKey) {
			return r.PackID
		}
	}
	t.Fatalf("pack %x is not recorded on %q", write.Pack.PackKey, upload.Destination)
	return 0
}

// singlePack is a pack of one member.
func singlePack(key byte, contentID, runID int64) PackWrite {
	return PackWrite{
		Pack:    Pack{PackKey: packKey(key), SizeBytes: 50, CreatedRunID: runID},
		Members: []PackMember{{ContentID: contentID, ByteOffset: 512, ByteLength: 1}},
	}
}

// TestRecordPackRoundTrip: a pack, its members and the upload record insert
// together and read back with the pack id linking them.
func TestRecordPackRoundTrip(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	vID := makeVolume(t, s, "/v")
	runID := makeRun(t, s, vID)
	c1 := packContentFixture(t, s, vID, runID, "a.txt", 0xa1)
	c2 := packContentFixture(t, s, vID, runID, "b.txt", 0xa2)

	id := recordPack(t, s, PackWrite{
		Pack: Pack{PackKey: packKey(0x11), SizeBytes: 500, CreatedRunID: runID},
		Members: []PackMember{
			{ContentID: c1, ByteOffset: 512, ByteLength: 1},
			{ContentID: c2, ByteOffset: 1024, ByteLength: 1},
		},
	}, RemotePack{Destination: "one", UploadedRunID: runID})

	pack, err := s.GetPack(ctx, id)
	if err != nil {
		t.Fatalf("GetPack: %v", err)
	}
	if pack.SizeBytes != 500 || pack.MemberCount != 2 || pack.CreatedRunID != runID {
		t.Fatalf("pack = %+v, want size 500 members 2 run %d", pack, runID)
	}
	members, err := s.ListPackMembers(ctx, id)
	if err != nil {
		t.Fatalf("ListPackMembers: %v", err)
	}
	if len(members) != 2 || members[0].ContentID != c1 || members[0].ByteOffset != 512 ||
		members[1].ContentID != c2 || members[1].PackID != id {
		t.Fatalf("members = %+v, want c1@512 then c2 linked to pack %d", members, id)
	}
}

// landPack records one single-member pack as a sync to destination does, and
// returns its id.
func landPack(t *testing.T, s *Store, vID, contentID int64, destination string, key byte) int64 {
	t.Helper()
	runID, err := s.BeginRun(context.Background(), RunKindSync, vID, destination)
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	return recordPack(t, s, singlePack(key, contentID, runID), RemotePack{Destination: destination, UploadedRunID: runID})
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

// TestRecordPackRejectsBadKey: a pack key that is not 32 bytes is refused
// (the schema CHECK plus the accessor guard).
func TestRecordPackRejectsBadKey(t *testing.T) {
	s := openTestStore(t)
	vID := makeVolume(t, s, "/v")
	runID := makeRun(t, s, vID)
	err := s.RecordPack(context.Background(), PackWrite{
		Pack: Pack{PackKey: []byte("short"), SizeBytes: 1, CreatedRunID: runID},
	}, RemotePack{Destination: "one", UploadedRunID: runID})
	if err == nil {
		t.Fatalf("RecordPack accepted a non-32-byte pack key")
	}
}
