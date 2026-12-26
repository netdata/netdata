// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"

	mssqlDriver "github.com/microsoft/go-mssqldb"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

const (
	healthSessionName = "system_health"

	// eventTimeLayout is the time of an event in its text. The order of such texts is the order of time.
	eventTimeLayout = "2006-01-02T15:04:05.000Z"
)

// eventsUnavailable tells why no event session has the events of a Function.
type eventsUnavailable string

func (e eventsUnavailable) Error() string { return string(e) }

// eventReadResponse is the answer when a read of events failed, or nil for an error that needs no answer of its own.
func (t functionTimeout) eventReadResponse(
	ctx context.Context,
	db Queryer,
	server ServerInfo,
	permission string,
	err error,
) *funcapi.FunctionResponse {
	if response := t.contextError(ctx, err); response != nil {
		return response
	}
	if _, ok := errors.AsType[eventsUnavailable](err); ok {
		return funcapi.UnavailableResponse(err.Error())
	}
	if isPermissionError(err) {
		return t.refusedResponse(ctx, db, server, permission, err)
	}
	return nil
}

// eventFileTarget identifies the files of an event session.
type eventFileTarget struct {
	filePath string // the pattern to read
	// filePrefix is what the names of these files start with. The pattern also matches the files of a session whose
	// file name starts with the same characters.
	filePrefix string
}

// newEventFileTarget turns the configured event_file filename into the read path and
// exact generated-file prefix. Local files use a wildcard; Azure Storage uses the
// wildcard-free blob prefix required by sys.fn_xe_file_target_read_file.
func newEventFileTarget(configured string) eventFileTarget {
	path := strings.TrimSpace(configured)
	if path == "" {
		return eventFileTarget{}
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
		return eventFileTarget{
			filePath:   prefix,
			filePrefix: filePrefix,
		}
	}
	return eventFileTarget{
		filePath:   prefix + "*.xel",
		filePrefix: filePrefix,
	}
}

// eventSession is an event session that writes an event to files, and the evidence about what it recorded.
type eventSession struct {
	name        string          // as resolved by the server's catalog collation
	serverStart time.Time       // zero on Azure SQL Database
	target      eventFileTarget // empty when it writes no file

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
	var serverStart sql.NullTime
	var latencyMs, dropped sql.NullInt64
	var file, target sql.NullString
	var started sql.NullTime
	err := db.QueryRowContext(
		ctx,
		server.eventSessionSQL(server.sessionQueries().eventSession),
		sql.Named("sessionName", name),
		sql.Named("eventName", event),
	).Scan(&serverStart, &latencyMs, &file, &session.hasEvent, &session.filtered, &started, &dropped, &target, &session.name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	session.serverStart = serverStart.Time
	session.target = newEventFileTarget(file.String)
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
    WHERE t.event_session_address = x.address AND t.target_name = N'event_file'),
  ses.name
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
func (t eventFileTarget) wrote(file string) bool {
	base := file[strings.LastIndexAny(file, `/\`)+1:]
	number, ok := strings.CutPrefix(base, t.filePrefix)
	if !ok {
		return false
	}
	number, ok = strings.CutSuffix(number, ".xel")
	return ok && number != "" && strings.Trim(number, "0123456789") == ""
}

// likePattern matches the files of the event session in SQL, where the name starts with a slash and has no backslash.
func (t eventFileTarget) likePattern() string {
	escaped := strings.NewReplacer("[", "[[]", "%", "[%]", "_", "[_]").Replace(t.filePrefix)
	return "%/" + escaped + strings.Repeat("[0-9]", 18) + ".xel"
}

// eventTimeBounds returns the timeframe as texts that compare with the time in the text of an event. A zero time means
// no limit.
func eventTimeBounds(after, before time.Time) (from, to string) {
	from, to = "", "~" // before and after all times
	if !after.IsZero() {
		from = after.UTC().Format(eventTimeLayout)
	}
	if !before.IsZero() {
		to = before.UTC().Format(eventTimeLayout)
	}
	return from, to
}

// eventFileAge finds out how far back the files of an event session go.
type eventFileAge struct {
	target eventFileTarget
	oldest time.Time
}

func newEventFileAge(session *eventSession) *eventFileAge {
	return &eventFileAge{
		target: session.target,
		oldest: eventFileCreated(session.currentFile),
	}
}

// add reports whether the file belongs to the event session.
func (a *eventFileAge) add(file string) bool {
	if !a.target.wrote(file) {
		return false
	}
	if created := eventFileCreated(file); !created.IsZero() && (a.oldest.IsZero() || created.Before(a.oldest)) {
		a.oldest = created
	}
	return true
}

// Filter before TOP. The wildcard can read other targets, including on case-sensitive file systems.
const eventFileMatches = `N'/' + REPLACE(f.file_name, N'\', N'/') COLLATE Latin1_General_BIN2 LIKE @files`

const queryOldestEventFile = `
SELECT TOP (1) file_name FROM sys.fn_xe_file_target_read_file(@filePath, NULL, NULL, NULL) AS f
WHERE ` + eventFileMatches + `;`

// readOldest reads the oldest file name. SQL Server can delete a file during a scan, so call it after that.
func (a *eventFileAge) readOldest(ctx context.Context, db Queryer) error {
	return forEachRow(ctx, db, func(rows *sql.Rows) error {
		var file string
		if err := rows.Scan(&file); err != nil {
			return err
		}
		a.add(file)
		return nil
	}, queryOldestEventFile, sql.Named("filePath", a.target.filePath), sql.Named("files", a.target.likePattern()))
}

// ringBuffer is what an event session keeps in memory. That is far less than in files.
type ringBuffer struct {
	events    []ringEvent
	truncated bool // SQL Server returned only a part
	wholeRun  bool // it still has every event since the start of the event session
}

type ringEvent struct {
	name string
	at   time.Time // zero when it cannot be read
	text string    // without the end tag
}

const queryRingBuffer = `
SELECT CONVERT(nvarchar(max), t.target_data)
FROM sys.dm_xe_sessions AS x
INNER JOIN sys.dm_xe_session_targets AS t ON t.event_session_address = x.address
WHERE x.name = @sessionName AND t.target_name = N'ring_buffer';
`

// readRingBuffer returns nil when the event session does not run or has no ring buffer.
func readRingBuffer(ctx context.Context, db Queryer, server ServerInfo, name string) (*ringBuffer, error) {
	var text sql.NullString
	err := db.QueryRowContext(ctx, server.eventSessionSQL(queryRingBuffer), sql.Named("sessionName", name)).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	// SQL Server cuts a long text, which can then be no XML.
	header, events, _ := strings.Cut(text.String, ">")
	processed := attributeValue(header, "totalEventsProcessed")
	ring := &ringBuffer{
		truncated: attributeValue(header, "truncated") != "0",
		wholeRun:  processed != "" && processed == attributeValue(header, "eventCount"),
	}
	for events != "" {
		var event string
		event, events, _ = strings.Cut(events, "</event>")
		event = strings.TrimSpace(event)
		if !strings.HasPrefix(event, "<event ") {
			continue
		}
		at, _ := time.Parse(eventTimeLayout, attributeValue(event, "timestamp"))
		ring.events = append(ring.events, ringEvent{
			name: attributeValue(event, "name"),
			at:   at,
			text: event,
		})
	}
	return ring, nil
}

// attributeValue returns the first attribute with this name, or an empty text.
func attributeValue(text, name string) string {
	_, value, ok := strings.Cut(text, " "+name+`="`)
	if !ok {
		return ""
	}
	value, _, _ = strings.Cut(value, `"`)
	return value
}

func (b *ringBuffer) coverage(name string, session *eventSession, events eventKind) *eventCoverage {
	var oldest time.Time
	for _, event := range b.events {
		if !event.at.IsZero() && (oldest.IsZero() || event.at.Before(oldest)) {
			oldest = event.at
		}
	}
	if b.wholeRun || oldest.IsZero() {
		oldest = session.started
	}
	coverage := newEventCoverage(name, session, oldest, events)
	if b.truncated {
		coverage.coveredFrom = time.Time{}
		coverage.doubt = "SQL Server returned only a part of the ring buffer of its event session."
	}
	return coverage
}

// eventSessionSQL returns a query of event sessions for this server. Azure SQL Database has them per database, in views
// with other names. It shows its start only in some service tiers.
func (s ServerInfo) eventSessionSQL(query string) string {
	if !s.AzureSQLDatabase {
		return query
	}
	return strings.NewReplacer(
		"sys.server_event_session", "sys.database_event_session",
		"sys.dm_xe_session", "sys.dm_xe_database_session",
		"sys.dm_os_sys_info", "(SELECT CONVERT(datetime, NULL) AS sqlserver_start_time)",
	).Replace(query)
}

// eventReadAborted reports a cancellation or a lost connection. It affects the entire read, so neither can be treated
// as a problem confined to one optional source.
func eventReadAborted(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, driver.ErrBadConn) || errors.Is(err, sql.ErrConnDone) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	// Once rows are streaming, go-mssqldb invalidates the connection
	// but returns the original error without wrapping ErrBadConn.
	_, network := errors.AsType[net.Error](err)
	_, stream := errors.AsType[mssqlDriver.StreamError](err)
	_, server := errors.AsType[mssqlDriver.ServerError](err)
	return network || stream || server
}

// cannotOpenEventFiles reports a missing or inaccessible file.
func cannotOpenEventFiles(ctx context.Context, err error) bool {
	number := sqlErrorNumber(err)
	return (number == 25717 || number == 25718) && !eventReadAborted(ctx, err)
}

// controlCharacters are references that SQL Server writes and XML 1.0 does not allow.
var controlCharacters = regexp.MustCompile(`&#(x0*([0-8bcBC]|[eE]|[fF]|1[0-9a-fA-F])|0*([0-8]|1[124-9]|2[0-9]|3[01]));`)

func withoutElement(text, name string) string {
	open, end := "<"+name+">", "</"+name+">"
	if !strings.Contains(text, open) {
		return text
	}
	var out strings.Builder
	for {
		from := strings.Index(text, open)
		if from < 0 {
			break
		}
		length := strings.Index(text[from:], end)
		if length < 0 {
			break
		}
		out.WriteString(text[:from])
		text = text[from+length+len(end):]
	}
	out.WriteString(text)
	return out.String()
}

// recordedTimeRange returns the timeframe of a request that lists events. A zero time means no limit.
func recordedTimeRange(params funcapi.RawParams, now time.Time) (after, before time.Time, err error) {
	after, before, err = requestedTimeRange(params, now, 0)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	if !params.Has(funcapi.ParamAfter) {
		after = time.Time{}
	}
	// Only an omitted or zero bound means through now. A continuation can name this second or a
	// later one when the SQL Server clock is ahead. Keep that explicit bound exclusive.
	raw, _ := params.Text(funcapi.ParamBefore) // requestedTimeRange already validated the integer
	if raw == "" || raw == "0" {
		before = time.Time{}
	}
	return after, before, nil
}
