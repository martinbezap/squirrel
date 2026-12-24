package sync

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/volmark"
)

// sftpMarkerDestBlock declares a plain (no-crypt) sftp destination whose
// root the shim strips, so a marker at <volume>/.squirrel-volume
// materialises directly under the fake remote root — keeping the
// on-disk assertions in these tests independent of RemoteRoot arithmetic.
const sftpMarkerDestBlock = `[destinations.offsite]
type   = "sftp"
host   = "remote.invalid"
user   = "u"
root   = "/data"
layout = "content-addressed"
`

func setupRemoteMarkerFixture(t *testing.T) *caFixture {
	t.Helper()
	return setupCAFixture(t, sftpMarkerDestBlock, "/data")
}

// TestRemoteMarkerStatErrorRefusesWithoutWriting is the safety-critical
// case: the presence probe (lsjson --stat) failing for any reason other
// than a canonical "not found" must refuse the sync even under --init,
// never mistaking a reachability blip for a fresh root and writing a
// marker against an unreachable host. "host not found" is the trap — it
// contains the substring "not found" yet is a DNS failure, not an absent
// object.
func TestRemoteMarkerStatErrorRefusesWithoutWriting(t *testing.T) {
	for _, probeErr := range []string{
		"Failed to stat: host not found",
		"Failed to stat: connection refused",
	} {
		t.Run(probeErr, func(t *testing.T) {
			f := setupRemoteMarkerFixture(t)
			dest := f.cfg.Destinations["offsite"]
			t.Setenv("RCLONE_FAKE_STAT_FAIL", probeErr)
			err := ensureRemoteDestinationMarker(context.Background(), f.store, f.rcl, dest, "fresh", true)
			if err == nil || strings.Contains(err.Error(), "--init") {
				t.Fatalf("a transient probe error must refuse hard, got %v", err)
			}
			if _, statErr := os.Stat(f.remotePath("fresh", volmark.MarkerName)); statErr == nil {
				t.Fatalf("a transient error must not bootstrap the marker")
			}
		})
	}
}

// TestRemoteMarkerBucketAbsenceInitBootstraps models the bucket backends
// (s3/b2/gcs): `rclone cat` of a missing object exits 0 with empty
// stdout and `lsjson --stat` reports a "null" body, rather than sftp's
// canonical "not found" exit. Absence must still be detected from the
// stat, so a fresh sync without --init refuses with the bootstrap hint
// (never a parse error from cat's empty reply), --init bootstraps the
// marker, and every later sync then validates clean.
func TestRemoteMarkerBucketAbsenceInitBootstraps(t *testing.T) {
	f := setupRemoteMarkerFixture(t)
	dest := f.cfg.Destinations["offsite"]
	t.Setenv("RCLONE_FAKE_BUCKET_ABSENCE", "1")
	ctx := context.Background()

	err := ensureRemoteDestinationMarker(ctx, f.store, f.rcl, dest, "fresh", false)
	if err == nil || !strings.Contains(err.Error(), "--init") || !strings.Contains(err.Error(), volmark.MarkerName) {
		t.Fatalf("want an --init hint naming %s, got %v", volmark.MarkerName, err)
	}
	if strings.Contains(err.Error(), "parse marker") {
		t.Fatalf("a bucket-style absence must not surface as a parse error: %v", err)
	}
	if _, statErr := os.Stat(f.remotePath("fresh", volmark.MarkerName)); statErr == nil {
		t.Fatalf("a refused check must not write the marker")
	}

	if err := ensureRemoteDestinationMarker(ctx, f.store, f.rcl, dest, "fresh", true); err != nil {
		t.Fatalf("init on a bucket-absence remote: %v", err)
	}
	if _, err := os.Stat(f.remotePath("fresh", volmark.MarkerName)); err != nil {
		t.Fatalf("marker not written on --init: %v", err)
	}
	if err := ensureRemoteDestinationMarker(ctx, f.store, f.rcl, dest, "fresh", false); err != nil {
		t.Fatalf("validate after init: %v", err)
	}
}

// TestIsNotFoundErrClassification pins the tightened classifier: only
// rclone's canonical absence messages count as "path absent"; a
// "not found"-bearing network error (DNS) does not.
func TestIsNotFoundErrClassification(t *testing.T) {
	cases := map[string]bool{
		"object not found":                    true,
		"directory not found":                 true,
		"failed to open: Object Not Found":    true,
		"host not found":                      false,
		"lookup remote.invalid: no such host": false,
		"connection refused":                  false,
		"AccessDenied: 403":                   false,
	}
	for msg, want := range cases {
		if got := isNotFoundErr(errors.New(msg)); got != want {
			t.Errorf("isNotFoundErr(%q) = %v, want %v", msg, got, want)
		}
	}
}
