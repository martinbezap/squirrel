package store

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"github.com/mbertschler/squirrel/syncproto"
)

// AlarmKindFilesLost marks the alarm of this machine, under its own node name,
// that files vanished from one of its folders. Only AcknowledgeDestinationAlarm
// ends it.
const AlarmKindFilesLost = "files-lost"

// MarkLost is MarkMissing for a folder in which a vanished file counts as lost
// where its content is at no other present path of the volume, outside the
// reserved folders. The same transaction raises the alarm about the lost files,
// or adds them to the standing one, and they are returned in path order.
// .DS_Store counts for none.
func (s *Store) MarkLost(ctx context.Context, volumeID, runID int64) (int64, []string, error) {
	return s.markMissing(ctx, volumeID, runID, true)
}

// alarmLostTx returns the files which run runID found lost, and raises the alarm
// about them, if there are any.
func alarmLostTx(ctx context.Context, tx *sql.Tx, volumeID, runID int64) ([]string, error) {
	lost, err := listLost(ctx, tx, volumeID, runID)
	if err != nil || len(lost) == 0 {
		return nil, err
	}
	return lost, raiseLossAlarmTx(ctx, tx, volumeID, runID, lost)
}

func listLost(ctx context.Context, tx *sql.Tx, volumeID, runID int64) ([]string, error) {
	lost, err := queryRows(ctx, tx, `
		SELECT gone.path FROM (
			SELECT `+pathFromFolderAndName+` AS path, f.content_id, fo.volume_id FROM `+fileFromJoin+`
			WHERE fo.volume_id = ? AND f.status = 'missing' AND f.status_changed_run_id = ? AND f.name <> ?
		) gone
		WHERE NOT EXISTS (
			SELECT 1 FROM `+fileFromJoin+`
			WHERE f.content_id = gone.content_id AND fo.volume_id = gone.volume_id AND f.status = 'present'
			  AND `+reservedSubtreeFilter+`)
		ORDER BY 1`,
		func(row rowScanner) (path string, err error) { return path, row.Scan(&path) },
		volumeID, runID, syncproto.FolderViewName)
	if err != nil {
		return nil, fmt.Errorf("list the files lost in run %d: %w", runID, err)
	}
	return lost, nil
}

// raiseLossAlarmTx raises the alarm about the lost files of run runID, or adds
// them to the standing one, which keeps its first file and its time.
func raiseLossAlarmTx(ctx context.Context, tx *sql.Tx, volumeID, runID int64, lost []string) error {
	var self, volume, standing string
	if err := tx.QueryRowContext(ctx, `
		SELECT n.name, v.name, COALESCE((SELECT detail FROM destination_alarms a WHERE a.destination = n.name AND a.kind = ?1), '')
		FROM nodes n, volumes v WHERE n.endpoint IS NULL AND v.id = ?2 ORDER BY n.id LIMIT 1`,
		AlarmKindFilesLost, volumeID).Scan(&self, &volume, &standing); err != nil {
		return fmt.Errorf("look up the alarm about lost files: %w", err)
	}
	detail, atNs := lossDetail(standing, volume+"/"+lost[0], len(lost)), NowNs()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO destination_alarms (destination, kind, detail, raised_run_id, raised_at_ns) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(destination) DO UPDATE SET detail = excluded.detail WHERE kind = excluded.kind`,
		self, AlarmKindFilesLost, detail, runID, atNs); err != nil {
		return fmt.Errorf("raise the alarm about lost files: %w", err)
	}
	note := fmt.Sprintf("destination=%s %s", self, detail)
	return appendRunAuditTx(ctx, tx, RunAuditEntry{RunID: runID, Transition: TransitionAlarmRaise, Note: note}, atNs)
}

// lossDetail words n lost files, of which first is one. They are added to those
// of standing, the words of an earlier call, whose first file stays named.
func lossDetail(standing, first string, n int) string {
	head := "gone from this disk without `squirrel delete`: " + strconv.Quote(first)
	if standing != "" {
		end := strings.LastIndexByte(standing, '"') + 1
		head, n = standing[:end], n+1
		var more int
		if _, err := fmt.Sscanf(standing[end:], " and %d more", &more); err == nil {
			n += more
		}
	}
	if n == 1 {
		return head
	}
	return fmt.Sprintf("%s and %d more", head, n-1)
}
