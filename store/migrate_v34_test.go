package store

import (
	"context"
	"testing"
)

// TestMigrateV33ToV34KeepsPackMembers gives pack_members its v33 shape and
// replays the v34 step: the recorded member survives, and its content can
// then sit in a second pack.
func TestMigrateV33ToV34KeepsPackMembers(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	vID := makeVolume(t, s, "/v")
	runID := makeRun(t, s, vID)
	c1 := packContentFixture(t, s, vID, runID, "a.txt", 0xa1)
	seed := []string{
		`DROP TABLE pack_members`,
		`CREATE TABLE pack_members (
			content_id  INTEGER NOT NULL REFERENCES contents(id),
			pack_id     INTEGER NOT NULL REFERENCES packs(id),
			byte_offset INTEGER NOT NULL,
			byte_length INTEGER NOT NULL,
			PRIMARY KEY (content_id)
		) STRICT`,
		`CREATE INDEX idx_pack_members_pack ON pack_members(pack_id)`,
		`DELETE FROM schema_version WHERE version = 34`,
	}
	for _, q := range seed {
		if _, err := s.db.ExecContext(ctx, q); err != nil {
			t.Fatalf("seed %q: %v", q, err)
		}
	}
	first := landPack(t, s, vID, c1, "one", 0x01)

	if err := migrateV33ToV34(ctx, s.db); err != nil {
		t.Fatalf("migrateV33ToV34: %v", err)
	}
	second := landPack(t, s, vID, c1, "two", 0x02)

	for destination, want := range map[string]int64{"one": first, "two": second} {
		m, err := s.GetPackMember(ctx, c1, destination)
		if err != nil || m.PackID != want || m.ByteOffset != 512 || m.ByteLength != 1 {
			t.Fatalf("GetPackMember(%q) = %+v (err %v), want pack %d at 512+1", destination, m, err, want)
		}
	}
}
