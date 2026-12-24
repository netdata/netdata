// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	mssqlDriver "github.com/microsoft/go-mssqldb"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc/internal/deadlock"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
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

var errNoDeadlockSource = errors.New("SQL Server has no event session that records deadlocks")

// deadlockReader reads the deadlocks that SQL Server recorded in a timeframe.
type deadlockReader struct {
	db            Queryer
	server        ServerInfo
	log           *logger.Logger
	healthRuns    *healthRunCache
	extraSession  string // of a DBA, for a longer history than system_health
	useRingBuffer bool

	after, before time.Time // zero: no limit
}

// deadlockSource is an event session that records deadlocks.
type deadlockSource struct {
	name    string
	target  mssqlXEventReadTarget // empty for a ring buffer
	oldest  time.Time             // of what SQL Server still has
	started time.Time             // zero when the event session does not run
	covered []timeRange
	doubt   string // why deadlocks can be missing even while the event session ran
	noOlder string // why there are no older records, when that is not because SQL Server deleted them
}

type recordedDeadlock struct {
	deadlock.Deadlock
	id string
	at time.Time
}

// deadlockHistory is what SQL Server recorded in the timeframe.
type deadlockHistory struct {
	deadlocks  []recordedDeadlock // the newest
	total      int
	patterns   map[string]*deadlockPattern
	unreadable int
	latest     time.Time // of all deadlocks that SQL Server still has, also outside of the timeframe
	gaps       []recordingGap
	problems   []string

	databases map[int]string
	seen      map[[sha256.Size]byte]bool
	rows      int // of deadlocks
	limit     int
}

// deadlockPattern counts the deadlocks of the same statements on the same objects.
type deadlockPattern struct {
	deadlock.Pattern
	deadlocks, victims int
	first, last        time.Time

	applications, victimApplications, databases nameList
}

func (r *deadlockReader) read(ctx context.Context) (*deadlockHistory, error) {
	history := &deadlockHistory{
		patterns: make(map[string]*deadlockPattern),
		seen:     make(map[[sha256.Size]byte]bool),
		limit:    deadlockListLimit,
	}
	var err error
	if history.databases, err = readDatabaseNames(ctx, r.db); err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		r.log.Debugf("deadlock-info: cannot read the names of databases: %v", err)
	}

	health, err := r.readHealth(ctx, history)
	if err != nil {
		return nil, err
	}
	extra, err := r.readExtra(ctx, history)
	if err != nil {
		return nil, err
	}
	if health == nil && extra == nil {
		return nil, errNoDeadlockSource
	}
	history.trim()
	history.gaps = r.gaps(ctx, health, extra)
	return history, ctx.Err()
}

// readHealth reads the event session that is part of SQL Server. It returns nil when there is no such session.
func (r *deadlockReader) readHealth(ctx context.Context, history *deadlockHistory) (*deadlockSource, error) {
	session, err := readEventSession(ctx, r.db, r.server, healthSessionName, deadlockEventName)
	if err != nil || session == nil {
		return nil, err
	}
	var unreadable error
	if !r.useRingBuffer && session.target.filePath != "" {
		source, err := r.readFiles(ctx, history, healthSessionName, session)
		if !isUnreadableEventFile(err) {
			return source, err
		}
		r.log.Debugf("deadlock-info: reading the ring buffer instead of the files of %s: %v", healthSessionName, err)
		unreadable = err
	}
	source, err := r.readRingBuffer(ctx, history, session)
	switch {
	case err != nil:
		return nil, err
	case source == nil:
		return nil, unreadable
	case unreadable != nil:
		source.noOlder = fmt.Sprintf(
			"SQL Server cannot open the files of the event session %q (error %d). Its ring buffer has no older records.",
			healthSessionName,
			sqlErrorNumber(unreadable),
		)
	default:
		source.noOlder = "The ring buffer of SQL Server has no older records."
	}
	return source, nil
}

// readExtra reads the event session of a DBA. It returns nil when there is nothing to read.
func (r *deadlockReader) readExtra(ctx context.Context, history *deadlockHistory) (*deadlockSource, error) {
	if strings.EqualFold(r.extraSession, healthSessionName) {
		return nil, nil
	}
	session, err := readEventSession(ctx, r.db, r.server, r.extraSession, deadlockEventName)
	if err != nil || session == nil {
		return nil, err
	}
	if session.target.filePath == "" {
		history.addProblem("The event session %q writes no event file.", r.extraSession)
		return nil, nil
	}
	source, err := r.readFiles(ctx, history, r.extraSession, session)
	if err != nil && ctx.Err() == nil {
		r.log.Debugf("deadlock-info: cannot read the event session %q: %v", r.extraSession, err)
		reason := ""
		if number := sqlErrorNumber(err); number != 0 {
			reason = fmt.Sprintf(" (SQL Server error %d)", number)
		}
		history.addProblem("Cannot read the files of the event session %q%s.", r.extraSession, reason)
		return nil, nil
	}
	return source, err
}

// isUnreadableEventFile reports whether SQL Server cannot find or open the files of an event session.
func isUnreadableEventFile(err error) bool {
	number := sqlErrorNumber(err)
	return number == 25717 || number == 25718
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

// queryDeadlockEvents compares the time in the text of an event: SQL Server 2016 has no column for it. Only a filter
// for one event name is fast.
const queryDeadlockEvents = `
SELECT f.file_name, t.at, CASE WHEN t.at >= @from AND t.at < @to THEN f.event_data END
FROM sys.fn_xe_file_target_read_file(@filePath, NULL, NULL, NULL) AS f
CROSS APPLY (
  SELECT SUBSTRING(f.event_data, CHARINDEX(N'timestamp="', f.event_data) + 11, 24) COLLATE Latin1_General_BIN2 AS at
) AS t
WHERE f.object_name = N'xml_deadlock_report';
`

func (r *deadlockReader) readFiles(
	ctx context.Context,
	history *deadlockHistory,
	name string,
	session *eventSession,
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
	err := reader.query(
		ctx,
		func(rows *sql.Rows) error {
			var file, at string
			var event sql.NullString
			if err := rows.Scan(&file, &at, &event); err != nil {
				return err
			}
			if session.target.wrote(file) {
				addFile(file)
				history.add(at, event.String, event.Valid)
			}
			return nil
		},
		queryDeadlockEvents,
		sql.Named("filePath", session.target.filePath),
		sql.Named("from", from),
		sql.Named("to", to),
	)
	if err != nil {
		return nil, err
	}
	// SQL Server can have deleted a file during the read. What counts is the oldest file after it.
	err = reader.query(ctx, func(rows *sql.Rows) error {
		var file string
		err := rows.Scan(&file)
		if session.target.wrote(file) {
			addFile(file)
		}
		return err
	}, queryOldestEventFile, sql.Named("filePath", session.target.filePath))
	if err != nil {
		return nil, err
	}
	source := newDeadlockSource(name, session, oldest)
	source.target = session.target
	return source, nil
}

func newDeadlockSource(name string, session *eventSession, oldest time.Time) *deadlockSource {
	source := &deadlockSource{
		name:    name,
		oldest:  oldest,
		started: session.started,
	}
	switch {
	case !session.hasEvent:
		source.doubt = fmt.Sprintf("The event session %q does not record deadlocks.", name)
	case session.filtered:
		source.doubt = fmt.Sprintf("The event session %q has a filter for deadlocks.", name)
	case session.dropped > 0:
		source.doubt = fmt.Sprintf(
			"SQL Server lost %d events of the event session %q since its start. Deadlocks can be among them.",
			session.dropped,
			name,
		)
	case !session.started.IsZero():
		// SQL Server deletes the oldest file first, so what comes after its creation is complete.
		source.covered = []timeRange{
			{from: later(session.started, oldest), to: endOfTime},
		}
	}
	return source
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
	oldest := endOfTime
	for events != "" {
		var event string
		event, events, _ = strings.Cut(events, "</event>")
		at, ok := eventTime(event)
		if !ok {
			continue
		}
		if at.Before(oldest) {
			oldest = at
		}
		if strings.HasPrefix(strings.TrimSpace(event), `<event name="`+deadlockEventName+`"`) {
			inRange := !at.Before(r.after) && (r.before.IsZero() || at.Before(r.before))
			history.add(at.Format(eventTimeLayout), event, inRange)
		}
	}
	if oldest == endOfTime {
		oldest = session.started
	}

	source := newDeadlockSource(healthSessionName, session, oldest)
	if !strings.Contains(header, ` truncated="0"`) {
		source.covered = nil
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

// deadlockGraph cuts the graph from an event and leaves out what the parser cannot read or does not need.
func deadlockGraph(event string) (string, error) {
	const end = "</deadlock>"
	from, to := strings.Index(event, "<deadlock>"), strings.LastIndex(event, end)
	if from < 0 || to < from {
		return "", errors.New("no deadlock graph")
	}
	text := withoutElement(event[from:to+len(end)], "stackFrames")
	if strings.Contains(text, "&#") {
		text = controlCharacters.ReplaceAllString(text, " ")
	}
	return text, nil
}

func (h *deadlockHistory) add(at, event string, inRange bool) {
	when, err := time.Parse(eventTimeLayout, at)
	if err != nil {
		h.unreadable++
		return
	}
	h.latest = later(h.latest, when)
	if !inRange {
		return
	}
	graph, err := deadlockGraph(event)
	if err != nil {
		h.unreadable++
		return
	}
	// Two event sessions record the same graph, but not always at the same millisecond.
	digest := sha256.Sum256([]byte(graph))
	if h.seen[digest] {
		return
	}
	h.seen[digest] = true
	deadlocks, err := deadlock.Parse(graph)
	if err != nil {
		h.unreadable++
		return
	}
	for i, d := range deadlocks {
		h.addDeadlock(recordedDeadlock{
			Deadlock: d,
			id:       fmt.Sprintf("%s %s %d", at, hex.EncodeToString(digest[:4]), i+1),
			at:       when,
		})
	}
}

func (h *deadlockHistory) addDeadlock(d recordedDeadlock) {
	pattern, ok := h.patterns[d.Pattern.ID]
	if !ok {
		pattern = &deadlockPattern{
			Pattern: d.Pattern,
			first:   d.at,
			last:    d.at,
		}
		h.patterns[d.Pattern.ID] = pattern
	}
	pattern.deadlocks++
	pattern.victims += d.Victims()
	pattern.first, pattern.last = earlier(pattern.first, d.at), later(pattern.last, d.at)
	for i := range d.Sessions {
		s := &d.Sessions[i]
		s.Database = cmp.Or(s.Database, h.databases[s.DatabaseID])
		s.Statement.Text = strmutil.TruncateText(s.Statement.Text, maxQueryTextLength)
		s.Batch = strmutil.TruncateText(s.Batch, maxQueryTextLength)
		pattern.databases.add(s.Database)
		pattern.applications.add(s.Application)
		if s.Victim {
			pattern.victimApplications.add(s.Application)
		}
	}

	h.total++
	h.deadlocks = append(h.deadlocks, d)
	h.rows += 1 + len(d.Sessions)
	if h.rows > 2*h.limit {
		h.trim()
	}
}

// trim keeps the newest deadlocks, in order.
func (h *deadlockHistory) trim() {
	slices.SortFunc(h.deadlocks, func(a, b recordedDeadlock) int {
		return cmp.Or(b.at.Compare(a.at), strings.Compare(a.id, b.id))
	})
	h.rows = 0
	for i := range h.deadlocks {
		rows := 1 + len(h.deadlocks[i].Sessions)
		if i > 0 && h.rows+rows > h.limit {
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
