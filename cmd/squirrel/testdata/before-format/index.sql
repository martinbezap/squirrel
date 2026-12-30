PRAGMA foreign_keys=OFF;
BEGIN TRANSACTION;
CREATE TABLE destination_alarms (
		destination   TEXT    NOT NULL PRIMARY KEY,
		kind          TEXT    NOT NULL,
		detail        TEXT    NOT NULL,
		raised_run_id INTEGER NOT NULL REFERENCES runs(id),
		raised_at_ns  INTEGER NOT NULL
	) STRICT;
CREATE TABLE contested_paths (
		volume_id         INTEGER NOT NULL REFERENCES volumes(id),
		path              TEXT    NOT NULL,
		live_blake3       BLOB    CHECK (live_blake3      IS NULL OR length(live_blake3)      = 32),
		preserved_blake3  BLOB    CHECK (preserved_blake3 IS NULL OR length(preserved_blake3) = 32),
		preserved_at_path TEXT,
		peer_node_id      INTEGER REFERENCES nodes(id),
		raised_run_id     INTEGER NOT NULL REFERENCES runs(id),
		raised_at_ns      INTEGER NOT NULL,
		PRIMARY KEY (volume_id, path)
	) STRICT;
CREATE TABLE IF NOT EXISTS "schema_version" (
	version INTEGER NOT NULL PRIMARY KEY
) STRICT;
INSERT INTO schema_version VALUES(5);
INSERT INTO schema_version VALUES(6);
INSERT INTO schema_version VALUES(7);
INSERT INTO schema_version VALUES(8);
INSERT INTO schema_version VALUES(9);
INSERT INTO schema_version VALUES(10);
INSERT INTO schema_version VALUES(11);
INSERT INTO schema_version VALUES(12);
INSERT INTO schema_version VALUES(13);
INSERT INTO schema_version VALUES(14);
INSERT INTO schema_version VALUES(15);
INSERT INTO schema_version VALUES(16);
INSERT INTO schema_version VALUES(17);
INSERT INTO schema_version VALUES(18);
INSERT INTO schema_version VALUES(19);
INSERT INTO schema_version VALUES(20);
INSERT INTO schema_version VALUES(21);
INSERT INTO schema_version VALUES(22);
INSERT INTO schema_version VALUES(23);
INSERT INTO schema_version VALUES(24);
INSERT INTO schema_version VALUES(25);
INSERT INTO schema_version VALUES(26);
INSERT INTO schema_version VALUES(27);
INSERT INTO schema_version VALUES(28);
INSERT INTO schema_version VALUES(29);
INSERT INTO schema_version VALUES(30);
INSERT INTO schema_version VALUES(31);
INSERT INTO schema_version VALUES(32);
INSERT INTO schema_version VALUES(33);
INSERT INTO schema_version VALUES(34);
INSERT INTO schema_version VALUES(35);
INSERT INTO schema_version VALUES(36);
INSERT INTO schema_version VALUES(37);
INSERT INTO schema_version VALUES(38);
CREATE TABLE IF NOT EXISTS "nodes" (
	id                     INTEGER PRIMARY KEY,
	name                   TEXT NOT NULL UNIQUE,
	endpoint               TEXT,
	public_key_fingerprint TEXT
) STRICT;
INSERT INTO nodes VALUES(1,'thisnode',NULL,NULL);
CREATE TABLE IF NOT EXISTS "volumes" (
	id   INTEGER PRIMARY KEY,
	name TEXT NOT NULL UNIQUE,
	path TEXT NOT NULL
) STRICT;
INSERT INTO volumes VALUES(1,'pics','/private/tmp/sqfix/pics');
CREATE TABLE IF NOT EXISTS "folders" (
	id                  INTEGER PRIMARY KEY,
	volume_id           INTEGER NOT NULL REFERENCES volumes(id),
	parent_id           INTEGER REFERENCES folders(id),
	path                TEXT    NOT NULL,
	shallow_blake3      BLOB    CHECK (shallow_blake3 IS NULL OR length(shallow_blake3) = 32),
	deep_blake3         BLOB    CHECK (deep_blake3    IS NULL OR length(deep_blake3)    = 32),
	last_changed_run_id INTEGER REFERENCES runs(id),
	file_count          INTEGER NOT NULL DEFAULT 0,
	cumulative_size     INTEGER NOT NULL DEFAULT 0,
	UNIQUE (volume_id, path)
) STRICT;
INSERT INTO folders VALUES(1,1,NULL,'',X'4454fd3126f588b89854fb8c212ced1241a0b5d21be3636752fa9bcdd69d8adc',X'0c56bb971acbbd0fc7cc555e18cbebfc7e54eed50e921abc7d29890c24d12ba1',1,3,3024);
INSERT INTO folders VALUES(2,1,1,'sub',X'e002b4fa25f33f1702d78f6b96b82d1a87bd3a755c0939bd4f37dff86c9d3d70',X'182c3ca1e9ab5c7d0839e410d4667da38850055ceb6f0dfff2a04931f238278d',1,1,18);
CREATE TABLE IF NOT EXISTS "contents" (
	id             INTEGER PRIMARY KEY,
	blake3         BLOB NOT NULL UNIQUE CHECK (length(blake3) = 32),
	size_bytes     INTEGER NOT NULL,
	origin_node_id INTEGER REFERENCES nodes(id),
	origin_run_id  INTEGER
) STRICT;
INSERT INTO contents VALUES(1,X'ac678d92b3d739773d18cd952cfcea443fa4a5a98ffc9554b66795bb22d5532d',6,NULL,NULL);
INSERT INTO contents VALUES(2,X'5a0fb2be9e4c424052c810ddeecf7456eaac97c576cd82a8fe9852fdd9a0312d',3000,NULL,NULL);
INSERT INTO contents VALUES(3,X'd7940582e8950465c1c62748eb91b1bef30891c573bf5c3a2653c1fa625bd07c',18,NULL,NULL);
CREATE TABLE IF NOT EXISTS "files" (
	folder_id             INTEGER NOT NULL REFERENCES folders(id),
	name                  TEXT    NOT NULL,
	content_id            INTEGER NOT NULL REFERENCES contents(id),
	mtime_ns              INTEGER NOT NULL,
	status                TEXT    NOT NULL CHECK (status IN ('present','missing','superseded','offloaded')),
	first_seen_run_id     INTEGER NOT NULL REFERENCES runs(id),
	last_seen_run_id      INTEGER NOT NULL REFERENCES runs(id),
	indexed_at_ns         INTEGER NOT NULL,
	status_changed_run_id INTEGER REFERENCES runs(id),
	PRIMARY KEY (folder_id, name, content_id)
) STRICT;
INSERT INTO files VALUES(1,'a.txt',1,1798598505167254806,'present',1,1,1798598509029655000,1);
INSERT INTO files VALUES(1,'large.bin',2,1798598505169751732,'present',1,1,1798598509029671000,1);
INSERT INTO files VALUES(2,'b.txt',3,1798598505167400140,'present',1,1,1798598509029770000,1);
CREATE TABLE IF NOT EXISTS "runs" (
	id                INTEGER PRIMARY KEY,
	kind              TEXT    NOT NULL CHECK (kind IN ('index','sync','restore','audit','offload')),
	volume_id         INTEGER REFERENCES volumes(id),
	destination       TEXT,
	started_at_ns     INTEGER NOT NULL,
	ended_at_ns       INTEGER,
	status            TEXT    NOT NULL CHECK (status IN ('running','success','failed','partial','refused','aborted')),
	error             TEXT,
	file_count        INTEGER NOT NULL DEFAULT 0,
	peer_node_id      INTEGER REFERENCES nodes(id),
	correlated_run_id INTEGER,
	shallow           INTEGER CHECK (shallow IS NULL OR shallow IN (0, 1)), changed_count INTEGER CHECK (changed_count IS NULL OR changed_count >= 0),
	CHECK (
		(kind IN ('index','audit','offload') AND destination IS NULL) OR
		(kind IN ('sync','restore') AND destination IS NOT NULL AND destination != '')
	)
) STRICT;
INSERT INTO runs VALUES(1,'index',1,NULL,1798598509027722000,1798598509030457000,'success',NULL,3,NULL,NULL,0,3);
INSERT INTO runs VALUES(2,'audit',NULL,NULL,1798598509041583000,1798598509041583000,'success',NULL,0,NULL,NULL,NULL,NULL);
INSERT INTO runs VALUES(3,'sync',1,'mirror',1798598509063457000,1798598509084643000,'success',NULL,3,NULL,NULL,NULL,3);
INSERT INTO runs VALUES(4,'sync',1,'vault',1798598509118611000,1798598509165757000,'success',NULL,3,NULL,NULL,NULL,3);
INSERT INTO runs VALUES(5,'audit',NULL,NULL,1798598509193399000,1798598509195021000,'success',NULL,3,NULL,NULL,NULL,0);
INSERT INTO runs VALUES(6,'audit',NULL,NULL,1798598509205723000,1798598509207749000,'success',NULL,2,NULL,NULL,NULL,0);
CREATE TABLE IF NOT EXISTS "runs_audit" (
	id         INTEGER PRIMARY KEY,
	run_id     INTEGER NOT NULL REFERENCES runs(id),
	transition TEXT    NOT NULL,
	operator   TEXT,
	at_ns      INTEGER NOT NULL,
	note       TEXT
) STRICT;
INSERT INTO runs_audit VALUES(1,1,'finish',NULL,1798598509030457000,'success');
INSERT INTO runs_audit VALUES(2,2,'kit-check',NULL,1798598509041583000,'keys=e36c236747601290');
INSERT INTO runs_audit VALUES(3,2,'finish',NULL,1798598509041583000,'success');
INSERT INTO runs_audit VALUES(4,3,'finish',NULL,1798598509084643000,'success');
INSERT INTO runs_audit VALUES(5,4,'finish',NULL,1798598509165757000,'success');
INSERT INTO runs_audit VALUES(6,5,'verify-destination',NULL,1798598509194886000,'destination=mirror objects=0 verified=0 pending=0 mismatched=0 missing=0 unrecorded=0 packs=0 packs_verified=0 packs_pending=0 packs_mismatched=0 packs_missing=0 unchecked=0 lacking_key=0 paths=3 paths_reread=1 paths_changed=0 paths_missing=0 paths_back=0 still_lost=0 offloaded=0 offloaded_missing=0');
INSERT INTO runs_audit VALUES(7,5,'finish',NULL,1798598509195021000,'success');
INSERT INTO runs_audit VALUES(8,6,'verify-destination',NULL,1798598509207641000,'destination=vault objects=1 verified=1 pending=0 mismatched=0 missing=0 unrecorded=0 packs=1 packs_verified=1 packs_pending=0 packs_mismatched=0 packs_missing=0 unchecked=0 lacking_key=0 paths=0 paths_reread=0 paths_changed=0 paths_missing=0 paths_back=0 still_lost=0 offloaded=0 offloaded_missing=0');
INSERT INTO runs_audit VALUES(9,6,'finish',NULL,1798598509207749000,'success');
CREATE TABLE IF NOT EXISTS "hook_runs" (
	id                INTEGER PRIMARY KEY,
	volume_id         INTEGER NOT NULL REFERENCES volumes(id),
	trigger           TEXT    NOT NULL CHECK (trigger IN ('change','interval')),
	triggering_run_id INTEGER REFERENCES runs(id),
	changed           INTEGER NOT NULL CHECK (changed IN (0, 1)),
	started_at_ns     INTEGER NOT NULL,
	ended_at_ns       INTEGER,
	status            TEXT    NOT NULL CHECK (status IN ('running','success','failed')),
	exit_code         INTEGER,
	error             TEXT,
	CHECK (
		(trigger = 'change'   AND triggering_run_id IS NOT NULL) OR
		(trigger = 'interval' AND triggering_run_id IS NULL)
	)
) STRICT;
CREATE TABLE IF NOT EXISTS "destination_run_ids" (
	volume_id      INTEGER NOT NULL REFERENCES volumes(id),
	destination    TEXT    NOT NULL,
	origin_node_id INTEGER NOT NULL REFERENCES nodes(id),
	origin_run_id  INTEGER NOT NULL,
	updated_at_ns  INTEGER NOT NULL,
	verify_method  TEXT,
	source_node_id INTEGER REFERENCES nodes(id),
	verified_at_ns INTEGER,
	PRIMARY KEY (volume_id, destination, origin_node_id)
) STRICT;
INSERT INTO destination_run_ids VALUES(1,'mirror',1,1,1798598509195660000,'fingerprint-verified',NULL,1798598509195660000);
INSERT INTO destination_run_ids VALUES(1,'vault',1,1,1798598509208355000,'fingerprint-verified',NULL,1798598509208355000);
CREATE TABLE IF NOT EXISTS "destination_run_ids_history" (
	id             INTEGER PRIMARY KEY,
	volume_id      INTEGER NOT NULL,
	destination    TEXT    NOT NULL,
	origin_node_id INTEGER NOT NULL,
	origin_run_id  INTEGER NOT NULL,
	at_ns          INTEGER NOT NULL,
	verify_method  TEXT,
	source_node_id INTEGER
) STRICT;
INSERT INTO destination_run_ids_history VALUES(1,1,'mirror',1,1,1798598509083676000,'fingerprint-verified',NULL);
INSERT INTO destination_run_ids_history VALUES(2,1,'vault',1,1,1798598509164951000,'fingerprint-verified',NULL);
INSERT INTO destination_run_ids_history VALUES(3,1,'mirror',1,1,1798598509195660000,'fingerprint-verified',NULL);
INSERT INTO destination_run_ids_history VALUES(4,1,'vault',1,1,1798598509208355000,'fingerprint-verified',NULL);
CREATE TABLE IF NOT EXISTS "destination_push_freshness" (
	volume_id      INTEGER NOT NULL REFERENCES volumes(id),
	destination    TEXT    NOT NULL,
	origin_node_id INTEGER NOT NULL REFERENCES nodes(id),
	origin_run_id  INTEGER NOT NULL,
	updated_at_ns  INTEGER NOT NULL,
	PRIMARY KEY (volume_id, destination, origin_node_id)
) STRICT;
INSERT INTO destination_push_freshness VALUES(1,'mirror',1,1,1798598509084456000);
INSERT INTO destination_push_freshness VALUES(1,'vault',1,1,1798598509165540000);
CREATE TABLE IF NOT EXISTS "remote_objects" (
	content_id      INTEGER NOT NULL REFERENCES contents(id),
	destination     TEXT    NOT NULL,
	uploaded_run_id INTEGER NOT NULL REFERENCES runs(id),
	checksum_algo   TEXT,
	checksum        TEXT,
	verified_at_ns  INTEGER, key_fingerprints TEXT CHECK (key_fingerprints <> ''), lost_run_id INTEGER REFERENCES runs(id), loss_acknowledged_at_ns INTEGER CHECK (loss_acknowledged_at_ns IS NULL OR lost_run_id IS NOT NULL),
	PRIMARY KEY (content_id, destination),
	CHECK ((checksum_algo IS NULL) = (checksum IS NULL))
) STRICT;
INSERT INTO remote_objects VALUES(2,'vault',4,'blake3','c3213f3eea0e1fd01411c181ad9da9b1a913ea2e703db7a8e488aa03c50395b5',1798598509207301000,'e36c236747601290',NULL,NULL);
CREATE TABLE IF NOT EXISTS "packs" (
	id             INTEGER PRIMARY KEY,
	pack_key       BLOB NOT NULL UNIQUE CHECK (length(pack_key) = 32),
	size_bytes     INTEGER NOT NULL,
	member_count   INTEGER NOT NULL,
	created_run_id INTEGER NOT NULL REFERENCES runs(id)
) STRICT;
INSERT INTO packs VALUES(1,X'cabf695c20b057fc2eb241504327ebec52a039b3fa9d4c914a7ea14c32f81d2b',203,2,4);
CREATE TABLE IF NOT EXISTS "remote_packs" (
	pack_id         INTEGER NOT NULL REFERENCES packs(id),
	destination     TEXT    NOT NULL,
	uploaded_run_id INTEGER NOT NULL REFERENCES runs(id),
	checksum_algo   TEXT,
	checksum        TEXT,
	verified_at_ns  INTEGER, key_fingerprints TEXT CHECK (key_fingerprints <> ''), lost_run_id INTEGER REFERENCES runs(id), loss_acknowledged_at_ns INTEGER CHECK (loss_acknowledged_at_ns IS NULL OR lost_run_id IS NOT NULL),
	PRIMARY KEY (pack_id, destination),
	CHECK ((checksum_algo IS NULL) = (checksum IS NULL))
) STRICT;
INSERT INTO remote_packs VALUES(1,'vault',4,'blake3','12c640fe7ee58e283f963212c6be88ab102ecba4a727772908ba90c9dc04dec9',1798598509207506000,'e36c236747601290',NULL,NULL);
CREATE TABLE IF NOT EXISTS "peer_sync_state" (
	volume_id          INTEGER NOT NULL REFERENCES volumes(id),
	peer_node_id       INTEGER NOT NULL REFERENCES nodes(id),
	last_shared_run_id INTEGER,
	last_synced_at     INTEGER NOT NULL,
	PRIMARY KEY (volume_id, peer_node_id)
) STRICT;
CREATE TABLE IF NOT EXISTS "peer_sync_state_history" (
	id                 INTEGER PRIMARY KEY,
	volume_id          INTEGER NOT NULL REFERENCES volumes(id),
	peer_node_id       INTEGER NOT NULL REFERENCES nodes(id),
	last_shared_run_id INTEGER,
	last_synced_at     INTEGER NOT NULL,
	at_ns              INTEGER NOT NULL
) STRICT;
CREATE TABLE config_drift (
		id            INTEGER NOT NULL PRIMARY KEY CHECK (id = 1),
		path          TEXT    NOT NULL,
		loaded_blake3 BLOB    NOT NULL CHECK (length(loaded_blake3) = 32),
		disk_blake3   BLOB    NOT NULL CHECK (length(disk_blake3)   = 32),
		raised_run_id INTEGER NOT NULL REFERENCES runs(id),
		raised_at_ns  INTEGER NOT NULL
	, pending_keys TEXT NOT NULL DEFAULT '', apply_error TEXT NOT NULL DEFAULT '') STRICT;
CREATE TABLE remote_paths (
		id               INTEGER PRIMARY KEY,
		destination      TEXT    NOT NULL,
		folder_id        INTEGER NOT NULL,
		name             TEXT    NOT NULL,
		content_id       INTEGER NOT NULL,
		written_run_id   INTEGER NOT NULL REFERENCES runs(id),
		state            TEXT    NOT NULL
		                 CHECK (state IN ('committing', 'live', 'displacing', 'displaced', 'lost')),
		displaced_run_id INTEGER REFERENCES runs(id),
		mtime_ns         INTEGER NOT NULL,
		checksum_algo    TEXT,
		checksum         TEXT,
		verified_at_ns   INTEGER, lost_run_id INTEGER REFERENCES runs(id),
		FOREIGN KEY (folder_id, name, content_id) REFERENCES files (folder_id, name, content_id),
		CHECK (state NOT IN ('committing', 'live') OR displaced_run_id IS NULL),
		CHECK (state NOT IN ('displacing', 'displaced') OR displaced_run_id IS NOT NULL),
		CHECK ((checksum_algo IS NULL) = (checksum IS NULL))
	) STRICT;
INSERT INTO remote_paths VALUES(1,'mirror',2,'b.txt',3,3,'live',NULL,1798598505167400140,'blake3','d7940582e8950465c1c62748eb91b1bef30891c573bf5c3a2653c1fa625bd07c',1798598509072628000,NULL);
INSERT INTO remote_paths VALUES(2,'mirror',1,'a.txt',1,3,'live',NULL,1798598505167254806,'blake3','ac678d92b3d739773d18cd952cfcea443fa4a5a98ffc9554b66795bb22d5532d',1798598509072626000,NULL);
INSERT INTO remote_paths VALUES(3,'mirror',1,'large.bin',2,3,'live',NULL,1798598505169751732,'blake3','5a0fb2be9e4c424052c810ddeecf7456eaac97c576cd82a8fe9852fdd9a0312d',1798598509194539000,NULL);
CREATE TABLE IF NOT EXISTS "pack_members" (
	content_id  INTEGER NOT NULL REFERENCES contents(id),
	pack_id     INTEGER NOT NULL REFERENCES packs(id),
	byte_offset INTEGER NOT NULL,
	byte_length INTEGER NOT NULL,
	PRIMARY KEY (content_id, pack_id)
) STRICT;
INSERT INTO pack_members VALUES(1,1,512,6);
INSERT INTO pack_members VALUES(3,1,1536,18);
CREATE TABLE freed_losses (
	machine                 TEXT    NOT NULL,
	folder_id               INTEGER NOT NULL,
	name                    TEXT    NOT NULL,
	content_id              INTEGER NOT NULL,
	freed_run_id            INTEGER NOT NULL REFERENCES runs(id),
	lost_run_id             INTEGER NOT NULL REFERENCES runs(id),
	loss_acknowledged_at_ns INTEGER,
	PRIMARY KEY (machine, folder_id, name, content_id),
	FOREIGN KEY (folder_id, name, content_id) REFERENCES files(folder_id, name, content_id)
) STRICT;
CREATE TABLE tombstones (
	folder_id        INTEGER NOT NULL,
	name             TEXT    NOT NULL,
	content_id       INTEGER NOT NULL,
	freed_run_id     INTEGER NOT NULL REFERENCES runs(id),
	tombstone_run_id INTEGER NOT NULL REFERENCES runs(id),
	placed_at_ns     INTEGER NOT NULL,
	operator         TEXT    NOT NULL,
	ended_run_id     INTEGER REFERENCES runs(id),
	PRIMARY KEY (folder_id, name, content_id, tombstone_run_id),
	FOREIGN KEY (folder_id, name, content_id) REFERENCES files(folder_id, name, content_id)
) STRICT;
CREATE TRIGGER contents_no_delete BEFORE DELETE ON contents
 BEGIN
     SELECT RAISE(ABORT, 'contents is append-only; a content row is never deleted');
 END;
CREATE TRIGGER contents_no_update BEFORE UPDATE ON contents
 BEGIN
     SELECT RAISE(ABORT, 'contents is append-only; supersede the files row and insert new content instead of updating');
 END;
CREATE INDEX idx_folders_parent ON folders(parent_id);
CREATE INDEX idx_contents_origin_node ON contents(origin_node_id)
 WHERE origin_node_id IS NOT NULL;
CREATE INDEX idx_files_content ON files(content_id);
CREATE INDEX idx_files_missing ON files(folder_id, name) WHERE status = 'missing';
CREATE UNIQUE INDEX uniq_files_live_per_path ON files(folder_id, name) WHERE status != 'superseded';
CREATE INDEX idx_runs_volume_started ON runs(volume_id, started_at_ns);
CREATE INDEX idx_runs_destination ON runs(destination) WHERE destination IS NOT NULL;
CREATE INDEX idx_runs_audit_run ON runs_audit(run_id);
CREATE INDEX idx_hook_runs_volume_trigger ON hook_runs(volume_id, trigger, started_at_ns);
CREATE INDEX idx_destination_run_ids_history
 ON destination_run_ids_history(volume_id, destination);
CREATE INDEX idx_peer_sync_history_pair
 ON peer_sync_state_history(volume_id, peer_node_id);
CREATE UNIQUE INDEX uniq_remote_paths_live ON remote_paths (destination, folder_id, name)
		WHERE state IN ('committing', 'live');
CREATE INDEX idx_remote_paths_unsettled ON remote_paths (destination)
		WHERE state IN ('committing', 'displacing');
CREATE INDEX idx_remote_paths_content ON remote_paths (content_id);
CREATE INDEX idx_remote_paths_lost ON remote_paths (destination) WHERE state = 'lost';
CREATE INDEX idx_pack_members_pack ON pack_members(pack_id);
COMMIT;
