// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// mssqlXEventReadTarget identifies an Extended Events session target.
type mssqlXEventReadTarget struct {
	// filePath is the event_file read pattern. Empty when reading the ring buffer.
	filePath string
	// filePrefix is the exact generated-file prefix that queryMSSQLXEventFileEvents uses to
	// exclude other sessions whose configured filename shares this one's wildcard match.
	filePrefix string
}

// fileQueryArgs binds the parameters of queryMSSQLXEventFileEvents for one event type.
func (t mssqlXEventReadTarget) fileQueryArgs(eventName string) []any {
	return []any{
		sql.Named("filePath", t.filePath),
		sql.Named("filePrefix", t.filePrefix),
		sql.Named("eventName", eventName),
	}
}

// resolveMSSQLXEventReadTarget locates the Extended Events target for a session, reporting
// false when the session or the requested target does not exist.
//
// For the event_file target the on-disk name is read from the catalog rather than derived
// from the session name: the filename is operator-chosen and the two frequently differ.
// The ring_buffer target only exists while the session is running, so that path still
// goes through the runtime DMVs.
func (r *router) resolveMSSQLXEventReadTarget(
	ctx context.Context,
	sessionName string,
	useRingBuffer bool,
) (mssqlXEventReadTarget, bool, error) {
	if !useRingBuffer {
		query := queryMSSQLXEventSessionEventFilePath
		if r.deps.ServerInfo().AzureSQLDatabase {
			query = queryMSSQLXEventDatabaseSessionEventFilePath
		}
		var configured sql.NullString
		err := r.deps.DB().QueryRowContext(ctx, query, sql.Named("sessionName", sessionName)).Scan(&configured)
		if errors.Is(err, sql.ErrNoRows) {
			return mssqlXEventReadTarget{}, false, nil
		}
		if err != nil {
			return mssqlXEventReadTarget{}, false, err
		}
		target := eventFileReadTarget(configured.String)
		if target.filePath == "" {
			return mssqlXEventReadTarget{}, false, nil
		}
		return target, true, nil
	}

	available, err := r.mssqlRingBufferAvailable(ctx, sessionName)
	return mssqlXEventReadTarget{}, available, err
}

// eventFileReadTarget turns the configured event_file filename into the read path and
// exact generated-file prefix. Local files use a wildcard; Azure Storage uses the
// wildcard-free blob prefix required by sys.fn_xe_file_target_read_file.
func eventFileReadTarget(configured string) mssqlXEventReadTarget {
	path := strings.TrimSpace(configured)
	if path == "" {
		return mssqlXEventReadTarget{}
	}
	if strings.HasSuffix(strings.ToLower(path), ".xel") {
		path = path[:len(path)-len(".xel")]
	}

	prefix := path + "_0_"
	base := strings.ReplaceAll(path, `\`, "/")
	if idx := strings.LastIndex(base, "/"); idx >= 0 {
		base = base[idx+1:]
	}
	filePrefix := base + "_0_"
	lower := strings.ToLower(path)
	if strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://") {
		return mssqlXEventReadTarget{
			filePath:   prefix,
			filePrefix: filePrefix,
		}
	}
	return mssqlXEventReadTarget{
		filePath:   prefix + "*.xel",
		filePrefix: filePrefix,
	}
}

// The target query joins live sessions, so it also excludes stopped sessions.
func (r *router) mssqlRingBufferAvailable(ctx context.Context, sessionName string) (bool, error) {
	query := queryMSSQLXEventSessionHasRingBuffer
	if r.deps.ServerInfo().AzureSQLDatabase {
		query = queryMSSQLXEventDatabaseSessionHasRingBuffer
	}
	var count int
	err := r.deps.DB().QueryRowContext(ctx, query, sql.Named("sessionName", sessionName)).Scan(&count)
	return count > 0, err
}

// eventSession is an event session that writes an event to files, and the evidence about what it recorded.
type eventSession struct {
	serverStart time.Time
	target      mssqlXEventReadTarget // empty when it writes no file

	hasEvent    bool
	filtered    bool // the event has a predicate
	latency     time.Duration
	flushesLate bool      // events can stay in memory until its buffer is full
	started     time.Time // zero when the event session does not run
	dropped     int64     // events since it was started
	currentFile string    // empty when the event session does not run
}

// readEventSession returns nil when there is no such event session. SQL Server writes the events that are still in
// memory to the file during this read.
func readEventSession(ctx context.Context, db Queryer, server ServerInfo, name, event string) (*eventSession, error) {
	session := &eventSession{}
	var latencyMs, dropped sql.NullInt64
	var file, target sql.NullString
	var started sql.NullTime
	err := db.QueryRowContext(
		ctx,
		server.sessionQueries().eventSession,
		sql.Named("sessionName", name),
		sql.Named("eventName", event),
	).Scan(&session.serverStart, &latencyMs, &file, &session.hasEvent, &session.filtered, &started, &dropped, &target)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	session.target = eventFileReadTarget(file.String)
	session.latency = milliseconds(latencyMs.Int64)
	session.flushesLate = latencyMs.Int64 == 0
	session.dropped = dropped.Int64
	if started.Valid {
		session.started = started.Time.UTC()
		session.currentFile = eventFileName.FindString(target.String)
	}
	return session, nil
}

const queryEventSession = `
SELECT
  %s,
  ses.max_dispatch_latency,
  (SELECT TOP (1) CONVERT(nvarchar(2048), fld.value)
    FROM sys.server_event_session_targets AS tgt
    INNER JOIN sys.server_event_session_fields AS fld
      ON fld.event_session_id = tgt.event_session_id AND fld.object_id = tgt.target_id
    WHERE tgt.event_session_id = ses.event_session_id AND tgt.name = N'event_file' AND fld.name = N'filename'),
  CASE WHEN EXISTS (
    SELECT * FROM sys.server_event_session_events AS e
    WHERE e.event_session_id = ses.event_session_id AND e.name = @eventName
  ) THEN 1 ELSE 0 END,
  CASE WHEN EXISTS (
    SELECT * FROM sys.server_event_session_events AS e
    WHERE e.event_session_id = ses.event_session_id AND e.name = @eventName AND e.predicate IS NOT NULL
  ) THEN 1 ELSE 0 END,
  %s,
  CONVERT(bigint, x.dropped_event_count) + x.dropped_buffer_count,
  (SELECT TOP (1) CONVERT(nvarchar(max), t.target_data)
    FROM sys.dm_xe_session_targets AS t
    WHERE t.event_session_address = x.address AND t.target_name = N'event_file')
FROM sys.server_event_sessions AS ses
CROSS JOIN sys.dm_os_sys_info AS i
LEFT JOIN sys.dm_xe_sessions AS x ON x.name = ses.name
WHERE ses.name = @sessionName;
`

// eventFileName matches the end of the name that SQL Server gives an event file. The number is the time of its
// creation in units of 100 ns since 1601, in UTC.
var eventFileName = regexp.MustCompile(`_0_([0-9]{18})\.xel`)

// eventFileCreated returns when an event file was created, or the zero time.
func eventFileCreated(name string) time.Time {
	match := eventFileName.FindStringSubmatch(name)
	if match == nil {
		return time.Time{}
	}
	ticks, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil {
		return time.Time{}
	}
	const ticksPerSecond, secondsTo1970 = 10_000_000, 11_644_473_600
	return time.Unix(ticks/ticksPerSecond-secondsTo1970, ticks%ticksPerSecond*100).UTC()
}

// wrote reports whether the file belongs to the event session. The pattern also matches the files of a session whose
// file name starts with the same characters.
func (t mssqlXEventReadTarget) wrote(file string) bool {
	base := file[strings.LastIndexAny(file, `/\`)+1:]
	number, ok := strings.CutPrefix(base, t.filePrefix)
	if !ok {
		return false
	}
	number, ok = strings.CutSuffix(number, ".xel")
	return ok && number != "" && strings.Trim(number, "0123456789") == ""
}
