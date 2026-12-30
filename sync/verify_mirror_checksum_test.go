package sync

import (
	"crypto/md5"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"slices"
	"testing"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/store"
)

// recordUnder rewrites the mirror's one record to hold body's checksum under
// algo and keeps its verified mark.
func (f *mirrorFixture) recordUnder(t *testing.T, algo, body string) {
	t.Helper()
	db, err := sql.Open("sqlite", f.store.Path())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	b, s, m := blake3.Sum256([]byte(body)), sha256.Sum256([]byte(body)), md5.Sum([]byte(body))
	sum := map[string][]byte{store.ChecksumAlgoBlake3: b[:], store.ChecksumAlgoSHA256: s[:], "md5": m[:]}[algo]
	res, err := db.Exec(`UPDATE remote_paths SET checksum_algo = ?, checksum = ? WHERE verified_at_ns IS NOT NULL`, algo, hex.EncodeToString(sum))
	if err != nil {
		t.Fatalf("record under %s: %v", algo, err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("recorded %d verified row(s) under %s, %v; want one", n, algo, err)
	}
}

// TestVerifyFindsDamageInAMirrorCopyUnderEveryChecksum: whatever checksum a
// mirror copy's record holds, and on whichever kind of destination, a pass
// finds bytes that changed behind size and mtime, and offload keeps the file.
// An intact copy is no finding.
func TestVerifyFindsDamageInAMirrorCopyUnderEveryChecksum(t *testing.T) {
	servers := map[string]map[string]string{"hashing server": hashingServer, "no commands": serverNoCommand}
	fixtures := map[string]func(t *testing.T) *mirrorFixture{"local": setupMirrorFixture}
	for name, commands := range servers {
		fixtures["sftp, "+name] = func(t *testing.T) *mirrorFixture {
			f, _ := serverMirror(t, commands)
			return f
		}
	}
	for name, setup := range fixtures {
		for _, algo := range []string{store.ChecksumAlgoBlake3, store.ChecksumAlgoSHA256, "md5"} {
			t.Run(name+"/"+algo, func(t *testing.T) {
				f := setup(t)
				f.pushFiles(t, map[string]string{"a.txt": "alpha"})
				f.verify(t)
				f.recordUnder(t, algo, "alpha")
				if rep := f.verify(t); !rep.Clean() || rep.AlarmRaised {
					t.Fatalf("intact: rep = %+v, want no finding", rep)
				}

				f.damageKeepingTime(t, "a.txt")
				found := f.verify(t)
				if !slices.Equal(found.PathsChanged, []string{"pics/a.txt"}) || !found.AlarmRaised {
					t.Fatalf("damaged: rep = %+v, want a.txt found changed", found)
				}
				f.offloadGated(t)
				if left := f.onSource(t, "a.txt"); len(left) != 1 {
					t.Fatalf("offload freed a.txt on the strength of a damaged copy")
				}
			})
		}
	}
}
