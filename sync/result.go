package sync

// TransferResult counts what one push or restore moved. Transferred files
// were written, Checked ones were already correct, Errors counts the ones
// that failed. FailedFiles lists the individual error messages (capped to
// avoid unbounded memory for a pathological run).
type TransferResult struct {
	Transferred int64
	Checked     int64
	Errors      int64
	Bytes       int64
	FailedFiles []FailedFile
	// FatalError is true when the run failed in a way that did not produce
	// per-file errors — e.g. source root missing, auth failure.
	FatalError bool
}

// DisplayErrors is the error count for summary lines and status
// reconciliation. It returns the per-file Errors, except that a fatal
// failure that produced no per-file count reports the number of
// captured diagnostics (at least one) — so a run that is status=failed
// never simultaneously claims errors=0, the contradiction F6 flagged.
func (r TransferResult) DisplayErrors() int64 {
	if r.Errors > 0 {
		return r.Errors
	}
	if r.FatalError {
		if n := int64(len(r.FailedFiles)); n > 0 {
			return n
		}
		return 1
	}
	return 0
}

// FailedFile is one per-object error. Object may be empty for errors that do
// not relate to a specific file (auth, listing).
type FailedFile struct {
	Object  string
	Message string
}

// maxFailedFiles caps the in-memory list of failed-file diagnostics so a
// run that explodes on millions of files cannot exhaust memory. The total
// error count in TransferResult.Errors is exact regardless of this cap.
const maxFailedFiles = 100
