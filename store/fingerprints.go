package store

import (
	"database/sql"
	"strings"
)

// encodeFingerprints is a list of key fingerprints as the index holds it:
// comma-separated, NULL for none.
func encodeFingerprints(fingerprints []string) sql.NullString {
	return nullString(strings.Join(fingerprints, ","))
}

// decodeFingerprints reads back what encodeFingerprints wrote.
func decodeFingerprints(encoded string) []string {
	if encoded == "" {
		return nil
	}
	return strings.Split(encoded, ",")
}
