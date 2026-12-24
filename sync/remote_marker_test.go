package sync

import (
	"errors"
	"testing"
)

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
