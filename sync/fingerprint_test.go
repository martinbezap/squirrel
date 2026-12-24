package sync

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

func TestExtractChecksum(t *testing.T) {
	cases := []struct {
		name   string
		dest   *config.Destination
		hashes map[string]string
		want   remoteChecksum
		ok     bool
	}{
		{
			name:   "s3 plain etag",
			dest:   &config.Destination{Type: "s3"},
			hashes: map[string]string{"md5": "9e107d9d372bb6826bd81d3542a419d6"},
			want:   remoteChecksum{Algo: AlgoEtagMD5, Value: "9e107d9d372bb6826bd81d3542a419d6"},
			ok:     true,
		},
		{
			name:   "s3 multipart composite etag is opaque",
			dest:   &config.Destination{Type: "s3"},
			hashes: map[string]string{"md5": "9e107d9d372bb6826bd81d3542a419d6-12"},
			want:   remoteChecksum{Algo: AlgoEtagMD5Composite, Value: "9e107d9d372bb6826bd81d3542a419d6-12"},
			ok:     true,
		},
		{
			name:   "s3 without etag",
			dest:   &config.Destination{Type: "s3"},
			hashes: map[string]string{"sha1": "aa"},
			ok:     false,
		},
		{
			name:   "sftp configured algo",
			dest:   &config.Destination{Type: "sftp", HashAlgo: "sha256"},
			hashes: map[string]string{"sha256": "aa", "md5": "bb"},
			want:   remoteChecksum{Algo: "sha256", Value: "aa"},
			ok:     true,
		},
		{
			name:   "sftp configured algo not exposed",
			dest:   &config.Destination{Type: "sftp", HashAlgo: "sha256"},
			hashes: map[string]string{"md5": "bb"},
			ok:     false,
		},
		{
			name:   "preference picks the strongest exposed hash",
			dest:   &config.Destination{Type: "b2"},
			hashes: map[string]string{"md5": "bb", "sha1": "aa"},
			want:   remoteChecksum{Algo: "sha1", Value: "aa"},
			ok:     true,
		},
		{
			name:   "unlisted hash names fall back to name order",
			dest:   &config.Destination{Type: "b2"},
			hashes: map[string]string{"quickxor": "qq", "dropbox": "dd"},
			want:   remoteChecksum{Algo: "dropbox", Value: "dd"},
			ok:     true,
		},
		{
			name: "no hashes",
			dest: &config.Destination{Type: "b2"},
			ok:   false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := extractChecksum(c.dest, c.hashes)
			if ok != c.ok || got != c.want {
				t.Fatalf("extractChecksum = (%+v, %t), want (%+v, %t)", got, ok, c.want, c.ok)
			}
		})
	}
}

// shimLog returns the recorded fake-rclone argv lines.
func (f *caFixture) shimLog(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(f.logPath)
	if err != nil {
		t.Fatalf("read shim log: %v", err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

// captureLines filters the shim log to the fingerprint/verify listing
// invocations: lsjson directory listings, as opposed to the --stat
// presence confirms.
func (f *caFixture) captureLines(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, line := range f.shimLog(t) {
		if strings.Contains(line, " lsjson ") && !strings.Contains(line, "--stat") {
			out = append(out, line)
		}
	}
	return out
}

// s3DestBlock declares a plain (no-crypt) content-addressed s3
// destination named offsite for the capture/verify tests, whose ETag
// reads are mocked via installS3Reader.
const s3DestBlock = `[destinations.offsite]
type     = "s3"
provider = "Other"
bucket   = "b"
root     = "data"
layout   = "content-addressed"
`

// warnsContains reports whether any warning contains sub.
func warnsContains(warns []string, sub string) bool {
	for _, w := range warns {
		if strings.Contains(w, sub) {
			return true
		}
	}
	return false
}

// remoteObject fetches the upload record for a path on the fixture's
// offsite destination.
func (f *caFixture) remoteObject(t *testing.T, path string) store.RemoteObject {
	t.Helper()
	row, err := f.store.GetByPath(context.Background(), f.volumeID(t), path)
	if err != nil {
		t.Fatalf("GetByPath %s: %v", path, err)
	}
	obj, err := f.store.GetRemoteObject(context.Background(), row.ContentID, "offsite")
	if err != nil {
		t.Fatalf("GetRemoteObject %s: %v", path, err)
	}
	return obj
}

// TestListedNameCryptSuffix pins the crypt data-suffix mapping between
// recorded overlay names and underlying-remote listings: names read from
// a crypt destination's underlying remote shed ".bin", filters passed to
// such listings gain it, and non-crypt destinations pass through
// untouched. Without this mapping every scan-back and verify listing on
// a crypt destination reports recorded artifacts missing and listed
// ones unrecorded.
func TestListedNameCryptSuffix(t *testing.T) {
	crypt := &config.Destination{Name: "c", Type: "s3", Crypt: &config.Crypt{Password: "x"}}
	plain := &config.Destination{Name: "p", Type: "s3"}
	if got := listedPlainName(crypt, "abc.bin"); got != "abc" {
		t.Errorf("crypt listed name = %q, want abc", got)
	}
	if got := listedRemoteName(crypt, "abc"); got != "abc.bin" {
		t.Errorf("crypt remote name = %q, want abc.bin", got)
	}
	if got := listedPlainName(plain, "abc.bin"); got != "abc.bin" {
		t.Errorf("plain listed name = %q, want abc.bin (untouched)", got)
	}
	if got := listedRemoteName(plain, "abc"); got != "abc" {
		t.Errorf("plain remote name = %q, want abc (untouched)", got)
	}
}

// TestConcurrencyArgs: a destination rclone writes passes checkers and
// concurrency to rclone as --checkers and --transfers, and neither when
// unset, leaving rclone's defaults.
func TestConcurrencyArgs(t *testing.T) {
	cases := []struct {
		dest config.Destination
		want []string
	}{
		{config.Destination{}, nil},
		{config.Destination{Checkers: 2}, []string{"--checkers", "2"}},
		{config.Destination{Concurrency: 6}, []string{"--transfers", "6"}},
		{config.Destination{Checkers: 2, Concurrency: 6}, []string{"--checkers", "2", "--transfers", "6"}},
	}
	for _, c := range cases {
		if got := concurrencyArgs(&c.dest); !slices.Equal(got, c.want) {
			t.Errorf("concurrencyArgs(%+v) = %v, want %v", c.dest, got, c.want)
		}
	}
}
