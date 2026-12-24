package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
)

// remotePackFixture creates one content and the single-member pack holding
// it, not recorded yet, with the run that packs it.
func remotePackFixture(t *testing.T, s *Store) (write PackWrite, contentID, runID int64) {
	t.Helper()
	vID := makeVolume(t, s, "/v")
	runID = makeRun(t, s, vID)
	contentID = packContentFixture(t, s, vID, runID, "a.txt", 0xa1)
	return singlePack(0x11, contentID, runID), contentID, runID
}

func requireNoPacks(t *testing.T, s *Store) {
	t.Helper()
	var packs, members int
	if err := s.db.QueryRow(`SELECT (SELECT COUNT(*) FROM packs), (SELECT COUNT(*) FROM pack_members)`).Scan(&packs, &members); err != nil {
		t.Fatal(err)
	}
	if packs != 0 || members != 0 {
		t.Fatalf("packs = %d, members = %d; want the refused record to leave none", packs, members)
	}
}

// TestRecordPackPending: an upload without a fingerprint is recorded as
// pending.
func TestRecordPackPending(t *testing.T) {
	s := openTestStore(t)
	write, _, runID := remotePackFixture(t, s)
	id := recordPack(t, s, write, RemotePack{Destination: "bucket-a", UploadedRunID: runID})

	got, err := s.GetRemotePack(context.Background(), id, "bucket-a")
	if err != nil {
		t.Fatalf("GetRemotePack: %v", err)
	}
	if got.UploadedRunID != runID || got.ChecksumAlgo.Valid || got.Checksum.Valid || got.VerifiedAtNs.Valid {
		t.Fatalf("round trip = %+v, want run %d and no fingerprint", got, runID)
	}
}

// TestRecordPackKeepsTheFirstUploadRecord: the fingerprint recorded at
// upload is the verification baseline, so recording the same (pack,
// destination) again keeps it.
func TestRecordPackKeepsTheFirstUploadRecord(t *testing.T) {
	s := openTestStore(t)
	write, _, runID := remotePackFixture(t, s)
	upload := RemotePack{Destination: "bucket-a", UploadedRunID: runID,
		ChecksumAlgo: nullStr("etag-md5"), Checksum: nullStr("aaaa")}
	first := recordPack(t, s, write, upload)
	upload.Checksum = nullStr("bbbb")
	if again := recordPack(t, s, write, upload); again != first {
		t.Fatalf("second record made pack %d beside %d", again, first)
	}

	got, err := s.GetRemotePack(context.Background(), first, "bucket-a")
	if err != nil {
		t.Fatalf("GetRemotePack: %v", err)
	}
	if got.Checksum != nullStr("aaaa") {
		t.Fatalf("checksum = %+v after the second record, want aaaa", got.Checksum)
	}
	var members int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM pack_members WHERE pack_id = ?`, first).Scan(&members); err != nil || members != 1 {
		t.Fatalf("%d members (err %v), want the one", members, err)
	}
}

// TestRecordPackIsAllOrNothing: a record the upload row refuses leaves no
// pack and no member behind.
func TestRecordPackIsAllOrNothing(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	write, _, runID := remotePackFixture(t, s)

	for name, upload := range map[string]RemotePack{
		"no destination":        {UploadedRunID: runID},
		"algo without checksum": {Destination: "bucket-a", UploadedRunID: runID, ChecksumAlgo: nullStr("etag-md5")},
		"unknown uploading run": {Destination: "bucket-a", UploadedRunID: 99999},
	} {
		if err := s.RecordPack(ctx, write, upload); err == nil {
			t.Fatalf("%s: accepted", name)
		}
		requireNoPacks(t, s)
	}
	recordPack(t, s, write, RemotePack{Destination: "bucket-a", UploadedRunID: runID})
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO remote_packs (pack_id, destination, uploaded_run_id, checksum_algo, checksum)
		SELECT id, 'bucket-b', ?, 'etag-md5', NULL FROM packs
	`, runID); err == nil {
		t.Fatalf("schema CHECK accepted a half-set checksum pair")
	}
}

// TestListRemotePacks joins the pack key in, filters by destination, and
// orders by key.
func TestListRemotePacks(t *testing.T) {
	s := openTestStore(t)
	vID := makeVolume(t, s, "/v")
	runID := makeRun(t, s, vID)
	c1 := packContentFixture(t, s, vID, runID, "a.txt", 0xa1)
	c2 := packContentFixture(t, s, vID, runID, "b.txt", 0xa2)
	upload := RemotePack{Destination: "bucket-a", UploadedRunID: runID}
	recordPack(t, s, singlePack(0x22, c1, runID), upload)
	recordPack(t, s, singlePack(0x11, c2, runID), upload)
	recordPack(t, s, singlePack(0x33, c2, runID), RemotePack{Destination: "bucket-b", UploadedRunID: runID})

	got, err := s.ListRemotePacks(context.Background(), "bucket-a")
	if err != nil {
		t.Fatalf("ListRemotePacks: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len = %d, want 2", len(got))
	}
	if string(got[0].PackKey) != string(packKey(0x11)) || string(got[1].PackKey) != string(packKey(0x22)) {
		t.Fatalf("order = %x, %x; want ascending by key", got[0].PackKey, got[1].PackKey)
	}
}

// mapFixture is two volumes whose syncs land packs, each of one content.
type mapFixture struct {
	s          *Store
	t          *testing.T
	pics, docs int64
	contents   map[byte]int64
}

func newMapFixture(t *testing.T) *mapFixture {
	t.Helper()
	s := openTestStore(t)
	return &mapFixture{s: s, t: t, pics: makeVolume(t, s, "/pics"), docs: makeVolume(t, s, "/docs"), contents: map[byte]int64{}}
}

// run begins a sync of volume to destination that landed a pack per key,
// and finishes it with status, "" leaving it running.
func (f *mapFixture) run(volume int64, destination, status string, keys ...byte) {
	f.t.Helper()
	ctx := context.Background()
	runID, err := f.s.BeginRun(ctx, RunKindSync, volume, destination)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, key := range keys {
		f.contents[key] = packContentFixture(f.t, f.s, volume, runID, fmt.Sprintf("%x.txt", key), key)
		recordPack(f.t, f.s, singlePack(key, f.contents[key], runID), RemotePack{Destination: destination, UploadedRunID: runID})
	}
	if status != "" {
		if err := f.s.FinishRun(ctx, runID, status, "", 0); err != nil {
			f.t.Fatal(err)
		}
	}
}

// listed is the pack keys, as their first byte, a map on "one" lists when
// its segment names the contents of the packs named.
func (f *mapFixture) listed(named ...byte) []byte {
	f.t.Helper()
	var ids []int64
	for _, key := range named {
		ids = append(ids, f.contents[key])
	}
	placements, err := f.s.ListMapPlacements(context.Background(), "one", ids)
	if err != nil {
		f.t.Fatalf("ListMapPlacements: %v", err)
	}
	var out []byte
	for _, p := range placements {
		if p.ByteOffset != 512 || p.ByteLength != 1 || len(p.Blake3) != 32 {
			f.t.Fatalf("placement = %+v", p)
		}
		out = append(out, p.PackKey[0])
	}
	return out
}

func (f *mapFixture) require(want []byte, named ...byte) {
	f.t.Helper()
	if got := f.listed(named...); !bytes.Equal(got, want) {
		f.t.Fatalf("map naming %x lists packs %x, want %x", named, got, want)
	}
}

// TestListMapPlacementsOfUnlistedPacks: a map lists the packs of every run
// that no successful sync of that run's volume has followed.
func TestListMapPlacementsOfUnlistedPacks(t *testing.T) {
	f := newMapFixture(t)
	f.require(nil)
	f.run(f.pics, "one", RunStatusSuccess, 0x01)
	f.require(nil)
	f.run(f.pics, "one", RunStatusFailed, 0x02)
	f.run(f.pics, "one", "", 0x03)
	f.require([]byte{0x02, 0x03})

	f.run(f.docs, "one", RunStatusSuccess, 0x04)
	f.run(f.pics, "two", RunStatusSuccess)
	f.require([]byte{0x02, 0x03})

	f.run(f.pics, "one", RunStatusSuccess)
	f.require(nil)
}

// TestListMapPlacementsOfNamedContents: a named content is listed with the
// pack the destination records it in, whichever run packed it.
func TestListMapPlacementsOfNamedContents(t *testing.T) {
	f := newMapFixture(t)
	f.run(f.pics, "one", RunStatusSuccess, 0x01, 0x02)
	f.run(f.pics, "two", RunStatusSuccess, 0x03)
	f.require([]byte{0x02}, 0x02)
	f.require([]byte{0x01, 0x02}, 0x01, 0x02)
	f.require(nil, 0x03)

	f.run(f.pics, "one", RunStatusFailed, 0x04)
	f.require([]byte{0x04}, 0x04)
	f.require([]byte{0x01, 0x04}, 0x01)
}

// TestGetRemotePackNotFound: the missing pair surfaces as sql.ErrNoRows.
func TestGetRemotePackNotFound(t *testing.T) {
	s := openTestStore(t)
	if _, err := s.GetRemotePack(context.Background(), 1, "bucket-a"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("err = %v, want sql.ErrNoRows", err)
	}
}

// TestTwoSourceFingerprintVerified: a packed content counts as verified on a
// destination via its pack's remote_packs row, a large one via its
// remote_objects row, and neither counts before a fingerprint is recorded or
// on a different destination.
func TestTwoSourceFingerprintVerified(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	write, packed, runID := remotePackFixture(t, s)
	// A separate content uploaded as a plain object (same volume; makeVolume
	// is idempotent on the path).
	vID := makeVolume(t, s, "/v")
	obj := packContentFixture(t, s, vID, runID, "big.bin", 0xc0)

	// Before any upload record.
	assertVerified(t, s, packed, "bucket-a", false)
	assertVerified(t, s, obj, "bucket-a", false)

	// Pending pack upload.
	recordPack(t, s, write, RemotePack{Destination: "bucket-a", UploadedRunID: runID})
	assertVerified(t, s, packed, "bucket-a", false)

	// A pack fingerprinted as it landed is verified via the pack source.
	recordPack(t, s, write, RemotePack{
		Destination: "bucket-c", UploadedRunID: runID,
		ChecksumAlgo: nullStr("sha256"), Checksum: nullStr("abc"),
		VerifiedAtNs: sql.NullInt64{Int64: NowNs(), Valid: true},
	})
	assertVerified(t, s, packed, "bucket-c", true)
	assertVerified(t, s, packed, "bucket-b", false)

	// The object source, pending and fingerprinted alike.
	if err := s.InsertRemoteObject(ctx, RemoteObject{ContentID: obj, Destination: "bucket-a", UploadedRunID: runID}); err != nil {
		t.Fatalf("InsertRemoteObject: %v", err)
	}
	assertVerified(t, s, obj, "bucket-a", false)
	if err := s.InsertRemoteObject(ctx, RemoteObject{
		ContentID: obj, Destination: "bucket-c", UploadedRunID: runID,
		ChecksumAlgo: nullStr("sha256"), Checksum: nullStr("deadbeef"),
		VerifiedAtNs: sql.NullInt64{Int64: NowNs(), Valid: true},
	}); err != nil {
		t.Fatalf("InsertRemoteObject: %v", err)
	}
	assertVerified(t, s, obj, "bucket-c", true)
	assertVerified(t, s, obj, "bucket-b", false)
}

func assertVerified(t *testing.T, s *Store, contentID int64, dest string, want bool) {
	t.Helper()
	verified, err := s.ContentFingerprintVerified(context.Background(), contentID, dest)
	if err != nil {
		t.Fatalf("ContentFingerprintVerified: %v", err)
	}
	if verified != want {
		t.Fatalf("ContentFingerprintVerified(content %d, %q) = %t, want %t", contentID, dest, verified, want)
	}
}
