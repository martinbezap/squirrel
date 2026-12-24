package sync

// TransferResult summarises the outcome of one rclone invocation as parsed from
// the --use-json-log output stream. Transferred and Checked come from the
// final stats line; Errors counts per-file error events. FailedFiles lists
// the individual error messages (capped to avoid unbounded memory for a
// pathological run).
type TransferResult struct {
	Transferred int64
	Checked     int64
	Errors      int64
	Bytes       int64
	FailedFiles []FailedFile
	// FatalError is true when the run failed in a way that did not produce
	// per-file errors — e.g. source root missing, auth failure.
	FatalError bool
	// HashFallback is true when rclone reported that --checksum found no
	// hash source and destination share, and silently fell back to a
	// size-based comparison. A run that hit this path compared no content,
	// however rclone exited, so the caller must not record it as verified.
	HashFallback bool
	// Stderr is a bounded tail of rclone's non-JSON stderr — the
	// human-readable diagnostics it prints before (or instead of) the
	// structured JSON log: backend construction, config, auth, and host-key
	// failures. Bounded to maxStderrCapture bytes so a pathological run
	// can't balloon memory. It is the evidence that made a failing
	// destination undiagnosable when it was dropped on the floor (#157,
	// F6/F15); callers fold it into the run row's error and the scheduler
	// log. Empty when rclone emitted only structured events.
	Stderr string
}

// DisplayErrors is the error count for summary lines and status
// reconciliation. It returns rclone's per-file Errors, except that a fatal
// invocation failure that produced no per-file count reports the number of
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

// FailedFile is one per-object error from the JSON log. Object may be
// empty for errors that do not relate to a specific file (auth, listing).
type FailedFile struct {
	Object  string
	Message string
}

// maxFailedFiles caps the in-memory list of failed-file diagnostics so a
// run that explodes on millions of files cannot exhaust memory. The total
// error count in TransferResult.Errors is exact regardless of this cap.
const maxFailedFiles = 100
