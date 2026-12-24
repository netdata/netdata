// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"time"
	"unicode/utf16"

	mssqlDriver "github.com/microsoft/go-mssqldb"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc/internal/deadlock"
)

const (
	healthSessionName = "system_health"
	deadlockEventName = "xml_deadlock_report"

	// deadlockListLimit is the highest number of rows for the newest deadlocks: one for each deadlock and for each of
	// its sessions.
	deadlockListLimit = 1000

	// eventTimeLayout is the time of an event in its text. The order of such texts is the order of time.
	eventTimeLayout = "2006-01-02T15:04:05.000Z"
)

type deadlockUnavailable string

func (e deadlockUnavailable) Error() string { return string(e) }

// deadlockReader reads the deadlocks that SQL Server recorded in a timeframe.
type deadlockReader struct {
	db            Queryer
	server        ServerInfo
	log           *logger.Logger
	extraSession  string // of a DBA, for a longer history than system_health
	useRingBuffer bool

	after, before time.Time // zero: no limit
}

type recordedDeadlock struct {
	deadlock.Deadlock
	deadlockPosition
	patternID string
}

type deadlockPosition struct {
	at time.Time
	id string
}

func (p deadlockPosition) compare(other deadlockPosition) int {
	return cmp.Or(other.at.Compare(p.at), strings.Compare(p.id, other.id))
}

// deadlockHistory is what SQL Server recorded in the timeframe.
type deadlockHistory struct {
	total      int
	unreadable int
	latest     time.Time // of all deadlocks that SQL Server still has, also outside of the timeframe
	gaps       []recordingGap
	problems   []string
	seen       map[[sha256.Size]byte]bool

	// The list needs counts for the whole interval but details only for the newest deadlocks.
	repeats      map[string]int
	deadlocks    []recordedDeadlock
	rows, limit  int
	firstOmitted deadlockPosition

	// Only the patterns view needs representative statements and application names.
	patterns     map[string]*deadlockPattern
	unidentified int // deadlocks excluded from the ranking
}

func newDeadlockHistory(view string) *deadlockHistory {
	h := &deadlockHistory{seen: make(map[[sha256.Size]byte]bool)}
	if view == deadlockViewPatterns {
		h.patterns = make(map[string]*deadlockPattern)
	} else {
		h.repeats = make(map[string]int)
		h.limit = deadlockListLimit
	}
	return h
}

// deadlockPattern counts the deadlocks of the same statements on the same objects.
type deadlockPattern struct {
	deadlock.Pattern
	deadlocks, victims int
	first, last        time.Time

	applications, victimApplications, databases nameList
}

func (r *deadlockReader) read(ctx context.Context, view string) (*deadlockHistory, error) {
	history := newDeadlockHistory(view)
	var unavailable deadlockUnavailable = "SQL Server has no event session that records deadlocks"
	healthSession, err := readEventSession(ctx, r.db, r.server, healthSessionName, deadlockEventName)
	if err != nil {
		return nil, err
	}
	var extraSession *eventSession
	var extraErr error
	if !strings.EqualFold(r.extraSession, healthSessionName) {
		extraSession, extraErr = readEventSession(ctx, r.db, r.server, r.extraSession, deadlockEventName)
		if deadlockReadAborted(ctx, extraErr) {
			return nil, extraErr
		}
		if extraSession != nil && extraSession.target.filePath == "" {
			unavailable = deadlockUnavailable(fmt.Sprintf("The event session %q writes no event file.", r.extraSession))
			history.addProblem("%s", unavailable)
			extraSession = nil
		}
	}

	// Give system_health precedence even when its copy falls just outside the
	// requested timeframe. Match the retained reports before filtering.
	var health, extra *deadlockSource
	var healthErr error
	if healthSession != nil {
		health, healthErr = r.readHealth(ctx, history, healthSession, extraSession != nil)
		if healthErr != nil {
			switch {
			case canFallBackToDeadlockSource(ctx, healthErr):
				history.addProblem("SQL Server could not read the files of %q (error %d) and its ring buffer is unavailable.",
					healthSessionName, sqlErrorNumber(healthErr))
			case health == nil || deadlockReadAborted(ctx, healthErr) || isPermissionError(healthErr):
				return nil, healthErr
			default:
				// A late query failure leaves usable reports but cannot establish coverage.
				r.noteReadError(history, healthSessionName, healthErr)
			}
		}
	}
	if extraSession != nil {
		extra, extraErr = r.readFiles(ctx, history, r.extraSession, extraSession, health != nil)
	}
	if deadlockReadAborted(ctx, extraErr) {
		return nil, extraErr
	}
	if health == nil && extra == nil {
		return nil, cmp.Or(healthErr, extraErr, error(unavailable))
	}
	if extraErr != nil {
		r.noteReadError(history, r.extraSession, extraErr)
	}
	if history.repeats != nil {
		history.trim()
	}
	history.gaps = r.gaps(health, extra)
	return history, ctx.Err()
}

func (r *deadlockReader) noteReadError(history *deadlockHistory, name string, err error) {
	r.log.Debugf("deadlock-info: cannot read the event session %q: %v", name, err)
	reason := ""
	if number := sqlErrorNumber(err); number != 0 {
		reason = fmt.Sprintf(" (SQL Server error %d)", number)
	}
	history.addProblem("Cannot read the event session %q%s.", name, reason)
}

// Cancellation or a lost connection affects the entire read. Neither
// can be treated as a problem confined to one optional source.
func deadlockReadAborted(ctx context.Context, err error) bool {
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

func (r *deadlockReader) readHealth(
	ctx context.Context,
	history *deadlockHistory,
	session *eventSession,
	match bool,
) (*deadlockSource, error) {
	var files *deadlockSource
	var unreadable error
	if !r.useRingBuffer && session.target.filePath != "" {
		source, err := r.readFiles(ctx, history, healthSessionName, session, match)
		if !canFallBackToDeadlockSource(ctx, err) {
			return source, err
		}
		r.log.Debugf("deadlock-info: reading the ring buffer instead of the files of %s: %v", healthSessionName, err)
		files, unreadable = source, err
	}
	source, err := r.readRingBuffer(ctx, history, session)
	if err != nil {
		if unreadable == nil || deadlockReadAborted(ctx, err) || isPermissionError(err) {
			return nil, err
		}
		// A failed fallback leaves the original file result and error in effect.
		r.log.Debugf("deadlock-info: cannot read the fallback ring buffer: %v", err)
	}
	if source == nil {
		return files, unreadable
	}
	if unreadable == nil {
		source.noOlder = "The ring buffer of SQL Server has no older records."
		return source, nil
	}

	// The fallback reason applies even when the file scan returned rows.
	// Only the ring can establish coverage in this case.
	source.noOlder = fmt.Sprintf(
		"SQL Server could not read all files of the event session %q (error %d). Its ring buffer has no older records.",
		healthSessionName,
		sqlErrorNumber(unreadable),
	)
	if files != nil {
		if source.oldest.IsZero() || files.oldest.Before(source.oldest) {
			source.oldest = files.oldest
		}
		source.doubt = cmp.Or(source.doubt, files.doubt)
	}
	return source, nil
}

// Only a missing or inaccessible file permits switching sources on the same connection.
func canFallBackToDeadlockSource(ctx context.Context, err error) bool {
	number := sqlErrorNumber(err)
	return (number == 25717 || number == 25718) && !deadlockReadAborted(ctx, err)
}

// sqlErrorNumber returns the number of an error from SQL Server, or zero.
func sqlErrorNumber(err error) int32 {
	var sqlErr mssqlDriver.Error
	errors.As(err, &sqlErr)
	return sqlErr.Number
}

const queryOldestEventFile = `
SELECT TOP (1) file_name FROM sys.fn_xe_file_target_read_file(@filePath, NULL, NULL, NULL);
`

// SQL Server 2016 has no timestamp_utc. Keep the single object_name predicate
// so SQL Server can skip rendering other events. With two sources, send
// just the graph digest for events outside the window. The envelope (including
// the timestamp) can differ between sessions.
const queryDeadlockEvents = `
SELECT f.file_name, t.at,
       CASE WHEN t.at >= @from AND t.at < @to THEN f.event_data END,
       CASE WHEN @match = 1 AND g.first_pos > 0 AND g.end_pos > g.first_pos
            THEN HASHBYTES('SHA2_256', SUBSTRING(f.event_data, g.first_pos, g.end_pos + 11 - g.first_pos)) END
FROM sys.fn_xe_file_target_read_file(@filePath, NULL, NULL, NULL) AS f
CROSS APPLY (
  SELECT SUBSTRING(f.event_data, CHARINDEX(N'timestamp="', f.event_data) + 11, 24) COLLATE Latin1_General_BIN2 AS at
) AS t
CROSS APPLY (
  SELECT CHARINDEX(N'<deadlock>', f.event_data) AS first_pos, CHARINDEX(N'</deadlock>', f.event_data) AS end_pos
) AS g
WHERE f.object_name = N'xml_deadlock_report';
`

// Managed Instance can report version 12 even though it supports large HASHBYTES inputs.
func (s ServerInfo) supportsLargeHashInputs() bool {
	return s.AzureSQLManagedInstance || s.MajorVersion >= 13
}

func (r *deadlockReader) readFiles(
	ctx context.Context,
	history *deadlockHistory,
	name string,
	session *eventSession,
	match bool,
) (*deadlockSource, error) {
	reader := sessionReader{
		db: r.db,
	}
	oldest := eventFileCreated(session.currentFile)
	addFile := func(file string) {
		if created := eventFileCreated(file); !created.IsZero() && (oldest.IsZero() || created.Before(oldest)) {
			oldest = created
		}
	}
	from, to := "", "~" // before and after all times
	if !r.after.IsZero() {
		from = r.after.UTC().Format(eventTimeLayout)
	}
	if !r.before.IsZero() {
		to = r.before.UTC().Format(eventTimeLayout)
	}
	match = match && (!r.after.IsZero() || !r.before.IsZero())
	if match && !r.server.supportsLargeHashInputs() {
		// Before SQL Server 2016, HASHBYTES accepts at most 8,000 bytes.
		// Read both streams in full and compare their graphs in Go.
		match = false
		from, to = "", "~"
	}
	var readReport bool
	err := reader.query(
		ctx,
		func(rows *sql.Rows) error {
			var file, at string
			var event sql.NullString
			var digest []byte
			if err := rows.Scan(&file, &at, &event, &digest); err != nil {
				return err
			}
			if session.target.wrote(file) {
				readReport = true
				addFile(file)
				history.add(at, event.String, digest, r.after, r.before)
			}
			return nil
		},
		queryDeadlockEvents,
		sql.Named("filePath", session.target.filePath),
		sql.Named("from", from),
		sql.Named("to", to),
		sql.Named("match", match),
	)
	if err == nil {
		// SQL Server can delete a file during the scan. Check retention afterwards.
		err = reader.query(ctx, func(rows *sql.Rows) error {
			var file string
			if err := rows.Scan(&file); err != nil {
				return err
			}
			if session.target.wrote(file) {
				addFile(file)
			}
			return nil
		}, queryOldestEventFile, sql.Named("filePath", session.target.filePath))
	}
	if err != nil {
		if !readReport {
			return nil, err
		}
		// Retain the reports already read, without claiming their file
		// series is complete, even if only the retention query failed.
		return &deadlockSource{
			oldest: oldest,
			doubt:  fmt.Sprintf("Netdata could only partially read the event files of %q.", name),
		}, err
	}
	return newDeadlockSource(name, session, oldest), nil
}

const queryHealthRingBuffer = `
SELECT CONVERT(nvarchar(max), t.target_data)
FROM sys.dm_xe_sessions AS x
INNER JOIN sys.dm_xe_session_targets AS t ON t.event_session_address = x.address
WHERE x.name = N'system_health' AND t.target_name = N'ring_buffer';
`

// readRingBuffer reads what SQL Server keeps in memory. That is far less than in files.
func (r *deadlockReader) readRingBuffer(
	ctx context.Context,
	history *deadlockHistory,
	session *eventSession,
) (*deadlockSource, error) {
	var text sql.NullString
	err := r.db.QueryRowContext(ctx, queryHealthRingBuffer).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	// SQL Server cuts a long text, which can then be no XML.
	header, events, _ := strings.Cut(text.String, ">")
	var oldest time.Time
	for events != "" {
		var event string
		event, events, _ = strings.Cut(events, "</event>")
		report := strings.HasPrefix(strings.TrimSpace(event), "<event name=\""+deadlockEventName+"\"")
		at, ok := eventTime(event)
		if !ok {
			if report {
				history.unreadable++
			}
			continue
		}
		if oldest.IsZero() || at.Before(oldest) {
			oldest = at
		}
		if report {
			history.add(at.Format(eventTimeLayout), event, nil, r.after, r.before)
		}
	}
	if oldest.IsZero() {
		oldest = session.started
	}

	source := newDeadlockSource(healthSessionName, session, oldest)
	if !strings.Contains(header, ` truncated="0"`) {
		source.coveredFrom = time.Time{}
		source.doubt = "SQL Server returned only a part of the ring buffer of its event session."
	}
	return source, nil
}

// eventTime returns the time of an event from its text.
func eventTime(event string) (time.Time, bool) {
	_, text, ok := strings.Cut(event, ` timestamp="`)
	if !ok {
		return time.Time{}, false
	}
	text, _, _ = strings.Cut(text, `"`)
	at, err := time.Parse(eventTimeLayout, text)
	return at, err == nil
}

// deadlockGraph extracts the same raw text as the SQL projection.
func deadlockGraph(event string) string {
	const end = "</deadlock>"
	from, to := strings.Index(event, "<deadlock>"), strings.LastIndex(event, end)
	if from < 0 || to < from {
		return ""
	}
	return event[from : to+len(end)]
}

// SQL Server hashes nvarchar as UTF-16LE. Match it before dropping stack
// frames or repairing invalid XML, including when a file read falls back
// to the ring buffer after returning some reports.
func graphDigest(graph string) [sha256.Size]byte {
	data := make([]byte, 0, len(graph)*2)
	for _, r := range graph {
		if r <= 0xffff {
			data = binary.LittleEndian.AppendUint16(data, uint16(r))
		} else {
			hi, lo := utf16.EncodeRune(r)
			data = binary.LittleEndian.AppendUint16(data, uint16(hi))
			data = binary.LittleEndian.AppendUint16(data, uint16(lo))
		}
	}
	return sha256.Sum256(data)
}

func (h *deadlockHistory) add(at, event string, digest []byte, after, before time.Time) {
	when, err := time.Parse(eventTimeLayout, at)
	if err != nil {
		h.unreadable++
		return
	}
	inRange := !when.Before(after) && (before.IsZero() || when.Before(before))
	graph := deadlockGraph(event)
	if inRange && graph == "" {
		h.unreadable++
		return
	}
	var hash [sha256.Size]byte
	if graph != "" || len(digest) == sha256.Size {
		if len(digest) == sha256.Size {
			hash = [sha256.Size]byte(digest)
		} else {
			hash = graphDigest(graph)
		}
		if h.seen[hash] {
			return
		}
		h.seen[hash] = true
	}
	h.latest = later(h.latest, when)
	if !inRange {
		return
	}
	graph = withoutElement(graph, "stackFrames")
	if strings.Contains(graph, "&#") {
		graph = controlCharacters.ReplaceAllString(graph, " ")
	}
	deadlocks, err := deadlock.Parse(graph)
	if err != nil {
		h.unreadable++
		return
	}
	h.total += len(deadlocks)
	for i, d := range deadlocks {
		pattern := d.Pattern(h.patterns != nil)
		if h.patterns != nil {
			h.addPattern(pattern, d, when)
			continue
		}
		if pattern.ID != "" {
			h.repeats[pattern.ID]++
		}
		position := deadlockPosition{at: when, id: fmt.Sprintf("%s %s %d", at, hex.EncodeToString(hash[:4]), i+1)}
		// A smaller group from the next source cannot fill space left by a newer omitted group.
		if h.firstOmitted.id != "" && position.compare(h.firstOmitted) >= 0 {
			continue
		}
		h.deadlocks = append(h.deadlocks, recordedDeadlock{Deadlock: d, deadlockPosition: position, patternID: pattern.ID})
		h.rows += 1 + len(d.Sessions)
		if h.rows > 2*h.limit {
			h.trim()
		}
	}
}

func (h *deadlockHistory) addPattern(p deadlock.Pattern, d deadlock.Deadlock, at time.Time) {
	if p.ID == "" {
		h.unidentified++
		return
	}
	pattern := h.patterns[p.ID]
	if pattern == nil {
		pattern = &deadlockPattern{Pattern: p, first: at, last: at}
		h.patterns[p.ID] = pattern
	}
	pattern.deadlocks++
	pattern.first, pattern.last = earlier(pattern.first, at), later(pattern.last, at)
	for i := range d.Sessions {
		s := &d.Sessions[i]
		pattern.databases.add(s.Database)
		pattern.applications.add(s.Application)
		if s.Victim {
			pattern.victims++
			pattern.victimApplications.add(s.Application)
		}
	}
}

// trim keeps the newest deadlocks, in order.
func (h *deadlockHistory) trim() {
	slices.SortFunc(h.deadlocks, func(a, b recordedDeadlock) int {
		return a.compare(b.deadlockPosition)
	})
	h.rows = 0
	for i := range h.deadlocks {
		rows := 1 + len(h.deadlocks[i].Sessions)
		if i > 0 && h.rows+rows > h.limit {
			h.firstOmitted = h.deadlocks[i].deadlockPosition
			clear(h.deadlocks[i:])
			h.deadlocks = h.deadlocks[:i]
			return
		}
		h.rows += rows
	}
}

func (h *deadlockHistory) addProblem(format string, args ...any) {
	h.problems = append(h.problems, fmt.Sprintf(format, args...))
}

func earlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// nameList collects some different names.
type nameList struct {
	names []string
	more  bool
}

func (l *nameList) add(name string) {
	const limit = 10
	switch {
	case name == "" || l.more || slices.Contains(l.names, name):
	case len(l.names) == limit:
		l.more = true
	default:
		l.names = append(l.names, name)
	}
}

func (l *nameList) String() string {
	text := strings.Join(slices.Sorted(slices.Values(l.names)), ", ")
	if l.more {
		text += ", …"
	}
	return text
}
