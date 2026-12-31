// Package syncproto defines the JSON wire types exchanged between an
// initiator and a receiver during a node-to-node sync. The types are
// shared by agent (server-side handlers) and sync (client-side
// driver) so the wire contract has exactly one definition.
//
// Endpoint summary (all under /v1/sync/, all bearer-authenticated):
//
//	POST /v1/sync/begin   handshake → receiver allocates a run id
//	POST /v1/sync/plan    initiator sends index slice; receiver
//	                      returns per-path dispositions
//	PUT  /v1/sync/content/{run}/{blake3}
//	                      initiator streams one content object's bytes;
//	                      receiver hashes the stream and materialises it
//	                      at every path in the session wanting that content
//	POST /v1/sync/verify  initiator notifies "bytes sent"; receiver
//	                      re-hashes transfer+supersede paths
//	POST /v1/sync/close   initiator finalises; receiver commits the
//	                      index updates and advances the watermark
//
// Four session-less endpoints share the namespace. All read only:
//
//	POST /v1/sync/durability  returns the receiver's recorded
//	                          destination durability vectors for a
//	                          volume
//	POST /v1/sync/held        returns which of the named files the
//	                          receiver still has on its disk
//	POST /v1/sync/files       returns the files the receiver holds of a
//	                          volume, for a node restoring from it, or
//	                          describes the folders a syncing node names
//	POST /v1/sync/fetch       returns the bytes of one content of a
//	                          volume, or 410 where the receiver has no
//	                          good copy of it
//
// Wire-level invariants:
//
//   - Paths are always relative to the volume root (matches the
//     index's FileRow.Path representation, never the absolute
//     filesystem path).
//   - BLAKE3 digests travel as 64-char lowercase hex strings (not raw
//     bytes), so payloads stay JSON-clean and human-readable in
//     captured traffic.
//   - Node identity travels as the node NAME. Numeric node ids are
//     local surrogate keys and differ per node; every side maps a
//     wire name to its own nodes row.
//   - Content origin (origin node name + origin-space run id) is
//     carried verbatim across every hop. A forwarder never relabels
//     an origin to itself — the durability version-vector math
//     depends on origins staying in their introduction coordinates.
//   - Field names are part of the protocol; do not rename them
//     without bumping the version path.
package syncproto

import (
	"errors"
	"strconv"
)

// DispositionAlreadyCorrect — both sides have the same (path, blake3),
// so no bytes move for this path.
const DispositionAlreadyCorrect = "already-correct"

// DispositionTransfer — receiver has no live row at this path; the
// initiator's bytes are new content for the receiver.
const DispositionTransfer = "transfer"

// DispositionSupersede — the receiver has the version which the initiator's was
// made from, or one that is damaged, and moves it to `.squirrel-history/run-<id>/`
// before it answers. The initiator's version takes the name.
const DispositionSupersede = "supersede"

// DispositionConflict — both machines have a version the other one never had.
// The receiver keeps its own under the name, and the initiator's gets
// PlanDisposition.KeptAs. The answer has a disposition of its own for that name,
// which says whether to upload.
const DispositionConflict = "conflict"

// DispositionCopyFromExisting — receiver has no live row at this path
// but holds the requested blake3 at a different path in the same volume.
// Instead of forcing the initiator to re-transfer the bytes over the
// network, the receiver materialises the new path locally by copying
// from `CopyFromPath` (an independent inode — not a hardlink). The
// initiator uploads nothing for the path but still verifies
// the post-copy hash and writes a `present` row on /close carrying the
// entry's declared content origin (the path is logically
// initiator-owned from the receiver's view, identical to a successful
// Transfer).
const DispositionCopyFromExisting = "copy-from-existing"

// DispositionBehind — the receiver had the initiator's version at this path
// before, and has a later one there now, or another machine's file in its way.
// The receiver keeps what it has, no bytes move, and the initiator ends its run
// as partial.
const DispositionBehind = "behind"

// DispositionDeleted — the file at the path was deleted on purpose. For an entry,
// the receiver had the initiator's version before: no bytes move, the initiator
// removes its file with its next sync, and ends this one as partial. For a deletion,
// the receiver has no file at the path any more, and keeps the content in its history.
const DispositionDeleted = "deleted"

// DispositionKept — the receiver doesn't delete the file: it has another version at
// the path, or can't keep the content of the deletion.
const DispositionKept = "kept"

// DispositionIgnored — the receiver ignores files of this name and takes none.
// The initiator ends its run as partial.
const DispositionIgnored = "ignored"

// ProtocolVersion is the version of this package. A machine refuses a peer that
// speaks another one, whose answers it could misread.
const ProtocolVersion = 9

// BeginRequest opens a peer-sync session.
type BeginRequest struct {
	// Volume is the volume name (matched against the receiver's
	// config + index). A volume name unknown to the receiver fails
	// the handshake — silent volume materialisation is exactly the
	// kind of surprise the design forbids.
	Volume string `json:"volume"`
	// InitiatorNodeName is the initiator's declared identity. The
	// receiver looks up a peer-nodes row by this name (creating one
	// on first contact). A name collision with a different existing
	// row fails the handshake.
	InitiatorNodeName string `json:"initiator_node_name"`
	// InitiatorEndpoint is the URL the receiver could in theory dial
	// back to reach the initiator. The receiver currently ignores it —
	// a peer-supplied endpoint must not bind a dial-back URL from
	// unauthenticated wire input (#110b) — so it stays only for wire
	// compatibility until an operator-verified dial-back path exists.
	InitiatorEndpoint string `json:"initiator_endpoint,omitempty"`
	// InitiatorRunID is the initiator's *local* runs.id for this
	// sync. The receiver records it as runs.correlated_run_id and
	// later as peer_sync_state.last_shared_run_id; the two sides
	// thus share one logical identifier without negotiating a UUID.
	InitiatorRunID int64 `json:"initiator_run_id"`
	// ProtocolVersion is the version the initiator speaks. The receiver
	// refuses any other than its own.
	ProtocolVersion int `json:"protocol_version,omitempty"`
}

// BeginResponse closes the handshake.
type BeginResponse struct {
	// ReceiverRunID is the receiver-side runs.id allocated for this
	// session. Every subsequent /v1/sync/* request from the
	// initiator references it.
	ReceiverRunID int64 `json:"receiver_run_id"`
	// ReceiverNodeName is the receiver's self-row name. The
	// initiator stores it on its own runs row (via
	// runs.peer_node_id) so the local audit log is symmetric with
	// the receiver's.
	ReceiverNodeName string `json:"receiver_node_name"`
	// PendingWarnings is a list of one-line advisories the receiver
	// wants the initiator to surface to its operator. Currently used
	// for the drift-detection feature (#17): when the receiver has
	// read every file of the volume since the last successful sync
	// with this peer and found content changed or gone at a path
	// out-of-band, the corresponding lines land here so the
	// initiator's CLI renders them alongside its own warnings.
	// Empty in the common "no drift" case and omitted on the wire.
	PendingWarnings []string `json:"pending_warnings,omitempty"`
}

// PlanFoldersRequest asks the receiver for folder digests and direct
// child listings for one or more folder paths. The initiator drives a
// breadth-first walk: it sends every folder at depth N in one request,
// the receiver replies with their (shallow, deep, children) tuples,
// and the initiator picks which children at depth N+1 to query next.
// One round-trip per tree level is the design target; the request size
// is bounded by the number of folders sharing that depth.
//
// Paths are volume-relative folder paths with no trailing slash; the
// volume root is the empty string. The receiver looks up by exact
// match against folders.path — there is no wildcard.
type PlanFoldersRequest struct {
	ReceiverRunID int64    `json:"receiver_run_id"`
	Paths         []string `json:"paths"`
}

// PlanFoldersResponse echoes one entry per requested path, in the same
// order the initiator sent them so a positional join stays cheap.
type PlanFoldersResponse struct {
	Folders []FolderDigest `json:"folders"`
}

// FolderDigest is the receiver's snapshot of one folder. Present=false
// means the receiver has no folder at this path (the entire subtree is
// initiator-only and every direct file under it will end up in /plan).
// When Present=true the digests and children together let the
// initiator decide which child folders to descend into next.
type FolderDigest struct {
	Path       string        `json:"path"`
	Present    bool          `json:"present"`
	ShallowHex string        `json:"shallow,omitempty"`
	DeepHex    string        `json:"deep,omitempty"`
	Children   []ChildDigest `json:"children,omitempty"`
}

// ChildDigest carries one direct subfolder of a queried folder. Name
// is the last path segment (not the full path) so the initiator can
// reconstruct the child's path by appending to its parent — and so
// the wire size scales with name length, not depth.
type ChildDigest struct {
	Name    string `json:"name"`
	DeepHex string `json:"deep"`
}

// PlanRequest carries the initiator's index slice: the files in the
// folders that the walk identified as differing.
type PlanRequest struct {
	ReceiverRunID int64        `json:"receiver_run_id"`
	Entries       []IndexEntry `json:"entries"`
	// Deletions are the files deleted on the initiator or, as it knows, elsewhere.
	// The receiver handles them before the entries.
	Deletions []DeletedFile `json:"deletions,omitempty"`
	// DryRun asks for the answers alone: the receiver moves and copies nothing.
	DryRun bool `json:"dry_run,omitempty"`
}

// DeletedFile is a path at which a file was deleted, and the content it had. The
// answer to a FilesRequest without folders has its size and time as well.
type DeletedFile struct {
	Path      string `json:"path"`
	Blake3Hex string `json:"blake3"`
	SizeBytes int64  `json:"size,omitempty"`
	MtimeNs   int64  `json:"mtime_ns,omitempty"`
}

// IndexEntry is one (path, blake3, size, mtime, origin) tuple sent from
// the initiator's index. mtime_ns travels for symmetry with the schema
// even though the plan decides by content. Size and time only tell damage from
// an edit.
type IndexEntry struct {
	Path      string `json:"path"`
	Blake3Hex string `json:"blake3"`
	SizeBytes int64  `json:"size_bytes"`
	MtimeNs   int64  `json:"mtime_ns"`
	// OriginNode and OriginRun are the content's global origin
	// coordinate: the NAME of the node where the bytes first entered
	// the system and that node's local run id at introduction. The
	// sender materialises them for its own content (its node name +
	// the content's introduction run) and forwards a stored origin
	// verbatim — never relabelled to the immediate sender. The
	// receiver records them on its contents row; the destination
	// durability vectors are expressed in these coordinates. Both
	// fields are set together; an initiator predating the origin
	// exchange omits them and the receiver falls back to attributing
	// the content to the initiator at its declared sync run.
	OriginNode string `json:"origin_node,omitempty"`
	OriginRun  int64  `json:"origin_run,omitempty"`
	// Agreed is the version of the path which the initiator and the receiver
	// last both had, as far as the initiator knows, and empty where it knows none.
	Agreed string `json:"agreed,omitempty"`
	// AgreedDeleted is set where the initiator knows that the path was deleted, and
	// has put a file there since.
	AgreedDeleted bool `json:"agreed_deleted,omitempty"`
}

// PlanResponse carries the receiver's per-path verdict.
type PlanResponse struct {
	// Dispositions has one entry per path the initiator sent, in that order,
	// and then one per name a conflict gave.
	Dispositions []PlanDisposition `json:"dispositions"`
	// Deletions has one entry per deletion the initiator sent, in that order.
	Deletions []PlanDisposition `json:"deletions,omitempty"`
}

// PlanDisposition is the receiver's verdict on one path.
type PlanDisposition struct {
	Path        string `json:"path"`
	Disposition string `json:"disposition"`
	// Blake3Hex is the *initiator's* digest, echoed back so the
	// client can sanity-check that path↔hash didn't get reordered
	// across the wire.
	Blake3Hex string `json:"blake3"`
	// CopyFromPath is set only for Disposition == CopyFromExisting:
	// the volume-relative receiver path whose bytes were copied to
	// satisfy this path during pre-stage. Surfaced on the wire for
	// diagnostic clarity (the initiator's CLI can render "deduped from
	// X") and so the initiator can sanity-check that the receiver
	// picked a sane source. Empty for every other disposition.
	CopyFromPath string `json:"copy_from_path,omitempty"`
	// KeptAs is a volume-relative path in the same folder. For a conflict the
	// receiver keeps the initiator's version there. For a supersede it is set
	// where the initiator's version returns over a change made on the receiver's
	// disk, and the receiver keeps that change there.
	KeptAs string `json:"kept_as,omitempty"`
}

// VerifyRequest tells the receiver "the uploads are done, please
// re-hash the affected paths now".
type VerifyRequest struct {
	ReceiverRunID int64 `json:"receiver_run_id"`
	// Paths, when non-empty, narrows the verify scope to just those
	// relative paths. Empty means "everything in the transfer +
	// supersede buckets from the original plan" — the default.
	// Initiator-driven retries set this to the failing subset so the
	// second verify pass doesn't re-hash already-verified files.
	Paths []string `json:"paths,omitempty"`
}

// VerifyResponse is the post-transfer reconciliation report.
type VerifyResponse struct {
	// Matched lists paths whose on-disk BLAKE3 agrees with the plan's
	// initiator digest. The receiver may still drop the contents (for
	// memory bounds) — only counts are guaranteed when len exceeds a
	// CLI-friendly threshold. PR 3 returns full lists; future
	// hardening may bound them.
	Matched []string `json:"matched"`
	// Mismatched, Missing, Unexpected describe the deltas. Empty for
	// a clean transfer.
	Mismatched []VerifyMismatch `json:"mismatched,omitempty"`
	Missing    []string         `json:"missing,omitempty"`
	Unexpected []string         `json:"unexpected,omitempty"`
}

// VerifyMismatch documents one path whose on-disk hash differs from
// what the initiator's index claimed.
type VerifyMismatch struct {
	Path        string `json:"path"`
	ExpectedHex string `json:"expected"`
	ActualHex   string `json:"actual"`
}

// CloseRequest finalises the receiver-side session.
type CloseRequest struct {
	ReceiverRunID int64 `json:"receiver_run_id"`
	// Status is the initiator's terminal verdict: "success" when
	// verify came back clean, "partial" when one or more retries
	// failed and we're accepting the leftover delta until the next
	// sync replans. "failed" aborts without advancing the watermark.
	Status string `json:"status"`
	// FailedPaths carries the verifier's last-known mismatched /
	// missing entries so the receiver can refrain from committing
	// new file rows for them (the prior superseded row stays
	// superseded; no new live row materialises until a future sync
	// re-transfers). Empty on Status = "success".
	FailedPaths []string `json:"failed_paths,omitempty"`
}

// CloseResponse acknowledges and surfaces the receiver-side run id +
// committed file count for diagnostic clarity. No new wire data is
// required; the initiator already has the disposition list from
// /plan.
type CloseResponse struct {
	ReceiverRunID int64 `json:"receiver_run_id"`
	Committed     int   `json:"committed"`
}

// DurabilityRequest asks the receiver for its recorded destination
// durability vectors for one volume (matched by name, like /begin).
// The endpoint is session-less and read-only: it can be called outside
// any sync, which is how a node holds offline evidence about
// destinations only the peer can see.
type DurabilityRequest struct {
	Volume string `json:"volume"`
}

// DurabilityResponse carries every vector component the receiver has
// recorded for the volume, across all of its destinations, plus the
// freshness coordinates of each destination's most recent whole-volume
// push. Empty when the receiver has never advanced a vector for the volume.
// The puller shows it in status; its offload gate reads its own records
// alone.
type DurabilityResponse struct {
	Components []DurabilityComponent `json:"components,omitempty"`
	Freshness  []DurabilityFreshness `json:"freshness,omitempty"`
}

// DurabilityComponent is one destination-vector component: the highest
// origin-space run of OriginNode's content the responding node has
// verified durable on Destination. Destination names live in the flat
// target namespace shared by destinations and peers; OriginNode is a node
// name (the cross-node identity), and OriginRun is in that node's run
// space. UpdatedAtNs is when the responding node last advanced or
// re-confirmed the component. VerifyMethod names the comparison that
// advanced it on the responding node (empty for a pre-v19 responder).
//
// VerifiedAtNs is when the responding node last backed this component
// with genuine re-verification (its own verified_at_ns), so the age the
// puller shows is the responder's: a destination gone dead behind a
// still-answering peer ages there too. Zero means the responder's
// verification time is unknown.
//
// VerifyEveryNs is the responder's effective verify cadence (in
// nanoseconds) for Destination — a per-destination verify_every or the
// [agent] default. The puller keeps a VerifyMethodFingerprint component
// under that method only when this is positive, and records presence+size
// otherwise.
type DurabilityComponent struct {
	Destination   string `json:"destination"`
	OriginNode    string `json:"origin_node"`
	OriginRun     int64  `json:"origin_run"`
	UpdatedAtNs   int64  `json:"updated_at_ns"`
	VerifyMethod  string `json:"verify_method,omitempty"`
	VerifiedAtNs  int64  `json:"verified_at_ns,omitempty"`
	VerifyEveryNs int64  `json:"verify_every_ns,omitempty"`
}

// DurabilityFreshness is one origin-space freshness coordinate: the
// highest origin run of OriginNode's content the responding node held
// present when it last completed a successful whole-volume push to
// Destination. Coordinates are in OriginNode's run space.
type DurabilityFreshness struct {
	Destination string `json:"destination"`
	OriginNode  string `json:"origin_node"`
	OriginRun   int64  `json:"origin_run"`
	UpdatedAtNs int64  `json:"updated_at_ns"`
}

// HeldRequest asks the receiver which of the named files it still has on its
// disk, each at its path with its content.
type HeldRequest struct {
	Volume string     `json:"volume"`
	Files  []HeldFile `json:"files"`
	// Read asks the receiver to read each file in full before it answers, for an
	// initiator that is about to remove its own copy for good. A receiver that
	// doesn't know the field refuses the request.
	Read bool `json:"read,omitempty"`
	// NotWrittenOver asks the receiver to answer "not held" for a version which
	// other content was written over at its path, whatever copies it has. A
	// receiver that doesn't know the field refuses the request.
	NotWrittenOver bool `json:"not_written_over,omitempty"`
	// ReadBytes is the total size of the files, for how long the initiator waits
	// for an answer with Read. It stays with the initiator.
	ReadBytes int64 `json:"-"`
}

// ErrReadNotFinished is a question with Read that ran out of the time the
// initiator waits for its answer.
var ErrReadNotFinished = errors.New("the files were not read in time")

// HeldFile is one volume-relative path and the content the initiator has there.
type HeldFile struct {
	Path      string `json:"path"`
	Blake3Hex string `json:"blake3"`
}

// HeldResponse carries one answer per requested file, in request order.
type HeldResponse struct {
	Answers []HeldAnswer `json:"answers"`
}

// HeldAnswer is whether the receiver has one file. Why says what it found
// instead.
type HeldAnswer struct {
	Held bool   `json:"held"`
	Why  string `json:"why,omitempty"`
}

// DeleteRequest asks the receiver to delete files of Volume, as `squirrel delete`
// does there. Node is the asking node's name; where the bearer token names the
// caller, that name counts.
type DeleteRequest struct {
	Volume          string `json:"volume"`
	Node            string `json:"node"`
	ProtocolVersion int    `json:"protocol_version"`
	// Files are deleted where the receiver has the content named.
	Files  []DeletedFile `json:"files"`
	DryRun bool          `json:"dry_run,omitempty"`
}

// DeleteResponse says what the receiver did with the files of a DeleteRequest, or
// with a dry run would do.
type DeleteResponse struct {
	Deleted []string   `json:"deleted"`
	Left    []LeftFile `json:"left"`
}

// LeftFile is a file which stays, and why.
type LeftFile struct {
	Path string `json:"path"`
	Why  string `json:"why"`
}

// HeldWhyFreeing is the Why of every file while the receiver has an offload of
// the volume open.
const HeldWhyFreeing = "it is offloading files of this volume itself"

// HeldWhyMoved is the Why of a file that is no longer at its path while the
// receiver has its content at another path of the volume.
const HeldWhyMoved = "it has the file at another path of the volume"

// HeldWhyWrittenOver is the Why, with NotWrittenOver, of a version which other
// content was written over at its path.
const HeldWhyWrittenOver = "other content was written over it there"

// HeldWhyNoFile is the Why of a path at which the receiver has no file.
const HeldWhyNoFile = "its index has no file at this path"

// HeldWhyFolder is the Why of a path at which the receiver has a folder.
const HeldWhyFolder = "it has a folder at this path"

// ErrorResponse is the uniform error body. Mirrors agent's
// errorResponse type but is exported so client-side decoding can name it.
type ErrorResponse struct {
	Error string `json:"error"`
}

// ContentPath builds the upload URL path for one content object in a
// session: PUT <ContentPath(run, blake3hex)> with the object's bytes as
// the request body. Keying by BLAKE3 rather than by path is what makes
// the endpoint safe and cheap — the hex digest is a fixed 64-character
// alphabet the receiver validates before it touches the filesystem, so
// no peer-supplied path ever reaches a filesystem join, and one upload
// satisfies every path in the session that wants that content.
func ContentPath(receiverRunID int64, blake3Hex string) string {
	return "/v1/sync/content/" + strconv.FormatInt(receiverRunID, 10) + "/" + blake3Hex
}

// ContentResponse acknowledges one accepted content upload. Paths lists
// the volume-relative paths the receiver materialised from these bytes,
// in sorted order — normally one, more when the same content lands at
// several paths in the same run. The initiator surfaces the count; the
// authoritative check remains /verify, which re-reads what is on disk.
type ContentResponse struct {
	Paths []string `json:"paths"`
}

// FilesRequest asks the receiver which files it holds of Volume. Node is the
// asking node's name; where the bearer token names the caller, that name counts.
type FilesRequest struct {
	Volume string `json:"volume"`
	Node   string `json:"node"`
	// Folders, when set, asks for these folders alone, at most
	// MaxFoldersPerRequest of them. ProtocolVersion then has to be the
	// receiver's.
	Folders         []KnownFolder `json:"folders,omitempty"`
	ProtocolVersion int           `json:"protocol_version,omitempty"`
}

// MaxFoldersPerRequest bounds FilesRequest.Folders.
const MaxFoldersPerRequest = 1000

// KnownFolder is one folder of a FilesRequest. Path is relative to the volume,
// whose root is the empty string. KnownHex is the shallow hash of the files the
// asker has listed directly in it, in the coordinates of FolderDigest.
type KnownFolder struct {
	Path     string `json:"path"`
	KnownHex string `json:"known"`
}

// FilesResponse lists the receiver's present and offloaded files of a volume,
// the offloaded ones first, and counts the ones its index marks missing.
//
// For a request that names folders, Folders describes each of them, in the
// order asked, and Files holds the present files directly in those whose
// shallow hash isn't the known one.
type FilesResponse struct {
	Files   []FileEntry    `json:"files"`
	Missing int64          `json:"missing"`
	Folders []FolderDigest `json:"folders,omitempty"`
	// Mode and MutableNames are the receiver's `mode` and `mutable_names` of the
	// volume, in the answer to a request that names folders.
	Mode         string   `json:"mode,omitempty"`
	MutableNames []string `json:"mutable_names,omitempty"`
	// Deleted are the files deleted on purpose. For a request that names folders they
	// are those directly in them, of which the receiver still has the content, and
	// otherwise all of the volume.
	Deleted []DeletedFile `json:"deleted,omitempty"`
	// LastReceivedRun is the last sync of the volume which the receiver got from the
	// asker, by the receiver's number, and LastSentRun the same one by the asker's.
	// An index which doesn't know it went back in time.
	LastReceivedRun int64 `json:"last_received_run,omitempty"`
	LastSentRun     int64 `json:"last_sent_run,omitempty"`
}

// FileEntry is one file of a FilesResponse.
type FileEntry struct {
	Path      string `json:"path"`
	Blake3Hex string `json:"blake3"`
	SizeBytes int64  `json:"size"`
	MtimeNs   int64  `json:"mtime_ns"`
	// AskerRunID is the asking node's number of its latest sync which first
	// recorded this version on the receiver or last changed its status, and
	// zero where neither was a sync of that node.
	AskerRunID int64 `json:"asker_run_id,omitempty"`
}

// FetchRequest names one content of a volume by its BLAKE3.
type FetchRequest struct {
	Volume    string `json:"volume"`
	Blake3Hex string `json:"blake3"`
}
