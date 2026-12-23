// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	reportReadTimeout = 30 * time.Second
	// A batch of 1,000 reports used 14 MB of XML in a blocking storm. SQL Server can return
	// many reports per file offset, so paging by offset can lose events. Bound the text accepted
	// per read to roughly 19,000 reports of that size. Parsing and driver memory are additional.
	reportReadMaxBytes = 256 << 20

	// ReportReadMaxGaps is how many gaps one statement selects.
	ReportReadMaxGaps = 50
)

// reportReader makes the reads of one fill.
type reportReader struct {
	db           Queryer // a single connection
	eventSession string
	maxBytes     int
}

func (f *reportReader) readServer(ctx context.Context, serverInfo ServerInfoFunc) (sampledServer, error) {
	ctx, cancel := context.WithTimeout(ctx, reportReadTimeout)
	defer cancel()
	return readSampledServer(ctx, f.db, serverInfo)
}

func (f *reportReader) readDatabaseNames(ctx context.Context) (map[int]string, error) {
	ctx, cancel := context.WithTimeout(ctx, reportReadTimeout)
	defer cancel()
	return readDatabaseNames(ctx, f.db)
}

// reportSource is the event session and the evidence available about its coverage.
type reportSource struct {
	server      sampledServer
	serverStart time.Time
	target      mssqlXEventReadTarget

	latency     time.Duration
	filtered    bool // the event has a predicate
	flushesLate bool // events can stay in memory until its buffer is full
	started     time.Time
	dropped     int64  // events since it was started
	currentFile string // empty when the event session does not run
}

// readSource returns the event session, or the reason why there are no reports to read.
func (f *reportReader) readSource(ctx context.Context, server sampledServer) (*reportSource, string, error) {
	switch {
	case server.info.AzureSQLDatabase:
		return nil, "this is not supported on Azure SQL Database", nil
	case server.info.MajorVersion < 14 && !server.info.AzureSQLManagedInstance:
		return nil, "it needs SQL Server 2017 or later", nil
	}
	ctx, cancel := context.WithTimeout(ctx, reportReadTimeout)
	defer cancel()
	source := &reportSource{
		server: server,
	}
	var latencyMs, dropped sql.NullInt64
	var file, target sql.NullString
	var hasEvent bool
	var started sql.NullTime
	err := f.db.QueryRowContext(
		ctx,
		server.info.sessionQueries().blockedProcessSession,
		sql.Named("sessionName", f.eventSession),
	).Scan(&source.serverStart, &latencyMs, &file, &hasEvent, &source.filtered, &started, &dropped, &target)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, fmt.Sprintf("there is no event session %q", f.eventSession), nil
	case err != nil:
		return nil, "", err
	case !hasEvent:
		return nil, fmt.Sprintf("the event session %q has no event blocked_process_report", f.eventSession), nil
	}
	source.target = eventFileReadTarget(file.String)
	if source.target.filePath == "" {
		return nil, fmt.Sprintf("the event session %q writes no event file", f.eventSession), nil
	}
	source.latency = milliseconds(latencyMs.Int64)
	source.flushesLate = latencyMs.Int64 == 0
	source.started, source.dropped = started.Time.UTC(), dropped.Int64
	if started.Valid {
		source.currentFile = eventFileName.FindString(target.String)
	}
	return source, "", nil
}

const queryBlockedProcessSession = `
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
    WHERE e.event_session_id = ses.event_session_id AND e.name = N'blocked_process_report'
  ) THEN 1 ELSE 0 END,
  CASE WHEN EXISTS (
    SELECT * FROM sys.server_event_session_events AS e
    WHERE e.event_session_id = ses.event_session_id AND e.name = N'blocked_process_report' AND e.predicate IS NOT NULL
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

const queryEventFileNames = `
SELECT DISTINCT file_name FROM sys.fn_xe_file_target_read_file(@filePath, NULL, NULL, NULL);
`

// readCoverage finds the oldest file of the event session. SQL Server deletes the oldest file first.
func (f *reportReader) readCoverage(
	ctx context.Context,
	target mssqlXEventReadTarget,
	currentFileFrom time.Time,
) (time.Time, error) {
	oldest := currentFileFrom
	ctx, cancel := context.WithTimeout(ctx, reportReadTimeout)
	defer cancel()
	err := sessionReader{
		db: f.db,
	}.query(ctx, func(rows *sql.Rows) error {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		created := eventFileCreated(name)
		if target.wrote(name) && !created.IsZero() && created.Before(oldest) {
			oldest = created
		}
		return nil
	}, queryEventFileNames, sql.Named("filePath", target.filePath))
	return oldest, err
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

// readReports are the reports of all gaps, in order of time.
type readReports struct {
	reports []blockedProcessReport
	damaged map[string]bool // by gap
	stopped string          // which read limit was reached
}

func (f *reportReader) readReports(
	ctx context.Context,
	target mssqlXEventReadTarget,
	gaps []ReportGap,
) (*readReports, error) {
	query := &strings.Builder{}
	query.WriteString(`
SELECT file_name, CAST(timestamp_utc AS datetime2(7)), event_data
FROM sys.fn_xe_file_target_read_file(@filePath, NULL, NULL, NULL)
WHERE object_name = N'blocked_process_report' AND (`)
	args := []any{sql.Named("filePath", target.filePath)}
	for i, gap := range gaps {
		if i > 0 {
			query.WriteString(" OR ")
		}
		// The server must not parse the XML: that takes a thousand times longer than to send it.
		fmt.Fprintf(query, "CAST(timestamp_utc AS datetime2(7)) BETWEEN @from%d AND @to%d", i, i)
		args = append(
			args,
			sql.Named(fmt.Sprintf("from%d", i), gap.ServerFrom),
			sql.Named(fmt.Sprintf("to%d", i), gap.ServerTo),
		)
	}
	query.WriteString(");")

	read := &readReports{damaged: make(map[string]bool)}
	parser := reportParser{
		texts: make(map[string]string),
	}
	var readBytes int
	errFull := errors.New("enough")
	readCtx, cancel := context.WithTimeout(ctx, reportReadTimeout)
	defer cancel()
	err := sessionReader{
		db: f.db,
	}.query(readCtx, func(rows *sql.Rows) error {
		var file, event string
		var at time.Time
		if err := rows.Scan(&file, &at, &event); err != nil {
			return err
		}
		if len(event) > f.maxBytes-readBytes {
			return errFull
		}
		readBytes += len(event)
		if !target.wrote(file) {
			return nil
		}
		at = at.UTC().Truncate(time.Microsecond)
		report, err := parser.parse(event)
		switch {
		case err != nil:
			for _, gap := range gaps {
				if at.After(gap.ServerFrom) && !at.After(gap.ServerTo) {
					read.damaged[gap.SampleIDPrefix()] = true
				}
			}
		case isBlocker(report.blocker, report.waiter):
			report.at = at
			report.digest = sha256.Sum256([]byte(event))
			read.reports = append(read.reports, report)
		}
		return nil
	}, query.String(), args...)
	switch {
	case err == nil:
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case errors.Is(err, errFull):
		read.stopped = "there are too many reports to read all"
	// A batch can use its whole budget scanning other gaps before it yields a row.
	case errors.Is(readCtx.Err(), context.DeadlineExceeded) && (len(gaps) > 1 || readBytes > 0):
		read.stopped = "time ran out while reading the reports"
	default:
		return nil, err
	}
	slices.SortFunc(read.reports, func(a, b blockedProcessReport) int {
		if order := a.at.Compare(b.at); order != 0 {
			return order
		}
		return bytes.Compare(a.digest[:], b.digest[:])
	})
	return read, nil
}
