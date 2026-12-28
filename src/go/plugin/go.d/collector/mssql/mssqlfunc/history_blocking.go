// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
)

const (
	blockingHistoryMethodID = "blocking-history"
	blockingHistoryHelp     = "Root blockers ranked by the total wait that they caused, estimated from retained 10-second samples and SQL Server lock wait reports. " +
		"Not recorded rows flag gaps or missing blockers. SQL Server reports are best effort and can miss waits. " +
		"To see who waited, use the Blocked Sessions action of a row, or open Logs > Session History. " + queryTextWarning

	// blockingHistoryLimit is the highest number of blockers.
	blockingHistoryLimit = 500
	// blockingHistoryGapLimit is the highest number of single rows for times without samples. They come before the
	// blockers.
	blockingHistoryGapLimit     = 10
	blockingHistoryDefaultRange = time.Hour
	blockingHistoryTimeout      = 30 * time.Second
)

// Columns that only the link to the blocked sessions uses, after blockingHistoryColumns. The dashboard does not show
// them.
const (
	blockerSessionColumn     = "blockerSession"
	blockerApplicationColumn = "blockerApplication"
	blockerHeadColumn        = "blockerHead"
)

// noBlockerHead matches no row of the history. The dashboard offers a link on every row, and one without a blocker
// would open all sessions.
const noBlockerHead = "none"

// blockedSessionsLink opens the sessions that waited for the blocker of a row. Session numbers are reused, so the
// application and the host tell the blocker from another session with its number. The login can change during a session.
var blockedSessionsLink = funcapi.RowLink{
	Name:     "Blocked Sessions",
	Help:     "Show in Session History which sessions waited for this blocker, with their applications, hosts and logins",
	Function: sessionHistoryFunction,
	Selections: []funcapi.RowLinkSelection{
		{
			Param:     paramServer,
			Selection: paramServer,
		},
		{
			Param:  sessionhistory.FieldRootSession,
			Column: blockerSessionColumn,
		},
		{
			Param:  sessionhistory.FieldRootApplication,
			Column: blockerApplicationColumn,
		},
		{
			Param:  sessionhistory.FieldRootHost,
			Column: "Host",
		},
		{
			Param:  sessionhistory.FieldHead,
			Column: blockerHeadColumn,
		},
	},
}

func blockingHistoryFunctionConfig() funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:             blockingHistoryMethodID,
		Name:           "Blocking History",
		Help:           blockingHistoryHelp,
		ManagedInfo:    true,
		HasHistory:     true,
		AcceptedParams: []string{funcapi.ParamAfter, funcapi.ParamBefore},
	}
}

// blockerLine is what a blocker did in the timeframe, or a time without samples.
type blockerLine struct {
	key         string
	name        string
	head        sessionhistory.Head // empty for a time without samples
	first, last time.Time

	blockedTime     time.Duration // of all sessions that it blocked
	blockedSessions int           // in the sample with the most
	blockingTime    time.Duration
	longestWait     time.Duration

	sampled, reported bool
	// session is the blocker in its last sample. It is nil when the blocker is not a session.
	session *sessionhistory.Session
	// renamed is true when the samples have several names for the application. A step of a SQL Server Agent job has the
	// ID of the job until the login can read its name.
	renamed bool

	note string // for a time without samples

	samples    []blockerSample
	lastSample string // ID of the one added last
}

// blockerSample is what a blocker did in one sample. A long timeframe has many of them.
type blockerSample struct {
	at             time.Time
	earliestBefore time.Time     // earliest time that the sample before can have
	selected       time.Duration // the part of the interval in the timeframe, zero for the sample before it
	blocked        int
	longestWait    time.Duration
}

// add takes the rows of a sample one after the other, and the samples in any order.
func (l *blockerLine) add(row *sessionhistory.StoredSession, selected time.Duration) {
	if row.Sample.ID != l.lastSample {
		l.lastSample = row.Sample.ID
		l.samples = append(l.samples, blockerSample{
			at:             row.Time,
			earliestBefore: row.EarliestBefore(),
			selected:       selected,
		})
	}
	sample := &l.samples[len(l.samples)-1]
	if row.Head == sessionhistory.HeadSession {
		sample.blocked += row.Session.BlockedSessions
	} else {
		// All heads of this type repeat the same distinct waiter count.
		sample.blocked = row.GroupBlockedSessions
	}
	sample.longestWait = max(sample.longestWait, row.LongestWait)
	if selected == 0 {
		return
	}
	if row.Source == sessionhistory.SourceReport {
		l.reported = true
	} else {
		l.sampled = true
	}
	if l.first.IsZero() || row.Time.Before(l.first) {
		l.first = row.Time
	}
	if l.session != nil && l.session.Application != row.Application {
		l.renamed = true
	}
	if !row.Time.Before(l.last) {
		l.last = row.Time
		if row.Head == sessionhistory.HeadSession {
			l.session = &row.Session
		}
	}
}

// addUp adds up the samples. A sample tells how long its waits have lasted so far: one that found a wait of 20
// milliseconds says nothing about the seconds before. A client that gives up and tries again starts a new wait, so the
// wait in the sample before counts too.
func (l *blockerLine) addUp() {
	slices.SortStableFunc(l.samples, func(a, b blockerSample) int { return a.at.Compare(b.at) })
	for i, sample := range l.samples {
		if sample.selected == 0 {
			continue
		}
		waited := sample.longestWait
		if i > 0 && !l.samples[i-1].at.Before(sample.earliestBefore) {
			waited = max(waited, l.samples[i-1].longestWait)
		}
		counted := min(sample.selected, waited)
		l.blockingTime += counted
		l.blockedTime += time.Duration(sample.blocked) * counted
		l.blockedSessions = max(l.blockedSessions, sample.blocked)
		l.longestWait = max(l.longestWait, sample.longestWait)
	}
	l.samples = nil
}

func (l *blockerLine) source() string {
	switch {
	case l.sampled && l.reported:
		return "samples and SQL Server reports"
	case l.reported:
		return "SQL Server reports"
	case l.sampled:
		return "samples"
	default:
		return ""
	}
}

// blockerLines follows blockers through the samples of a timeframe.
type blockerLines struct {
	lines map[string]*blockerLine
	// byTransaction finds the line of a session in a report, which has no login time.
	byTransaction map[string]*blockerLine
}

func (b *blockerLines) add(row *sessionhistory.StoredSession, selected time.Duration) {
	instance := row.Server.Name + "\x00" + row.Server.Start
	if row.Head != sessionhistory.HeadSession {
		b.line(instance+"\x00"+string(row.Head), unnamedBlocker(row.Head), row.Head).add(row, selected)
		return
	}
	session := instance + "\x00" + strconv.Itoa(row.Session.ID)
	transaction := session + "\x00" + strconv.FormatInt(row.TransactionID, 10)
	line := b.byTransaction[transaction]
	if line == nil {
		key := transaction
		if !row.LoginTime.IsZero() {
			key = session + "\x00" + row.LoginTime.Format(time.RFC3339Nano)
		}
		line = b.line(key, fmt.Sprintf("Session %d", row.Session.ID), row.Head)
		if row.TransactionID != 0 {
			b.byTransaction[transaction] = line
		}
	}
	line.add(row, selected)
}

func (b *blockerLines) line(key, name string, head sessionhistory.Head) *blockerLine {
	line, ok := b.lines[key]
	if !ok {
		line = &blockerLine{
			key:  key,
			name: name,
			head: head,
		}
		b.lines[key] = line
	}
	return line
}

// ranked returns the lines with the most blocked session time.
func (b *blockerLines) ranked() []*blockerLine {
	lines := make([]*blockerLine, 0, len(b.lines))
	for _, line := range b.lines {
		if line.first.IsZero() {
			continue // It blocked only before the timeframe.
		}
		line.addUp()
		lines = append(lines, line)
	}
	slices.SortFunc(lines, func(a, b *blockerLine) int {
		return cmp.Or(
			cmp.Compare(b.blockedTime, a.blockedTime),
			a.first.Compare(b.first),
			strings.Compare(a.key, b.key),
		)
	})
	return lines[:min(len(lines), blockingHistoryLimit)]
}

func unnamedBlocker(head sessionhistory.Head) string {
	switch head {
	case sessionhistory.HeadTransaction:
		return "Orphaned distributed transactions"
	case sessionhistory.HeadRecovery:
		return "Deferred recovery transactions"
	case sessionhistory.HeadLatch:
		return "Latch owners in transition"
	case sessionhistory.HeadCircle:
		return "Sessions that wait for each other"
	default:
		return "Unknown sessions"
	}
}

func blockingHistory(ctx context.Context, req historyRequest) *funcapi.FunctionResponse {
	response := &funcapi.FunctionResponse{
		Status:         200,
		Help:           blockingHistoryHelp,
		RequiredParams: []funcapi.ParamConfig{req.selector},
	}
	if req.Info {
		return response
	}
	now := time.Now()
	after, before, err := requestedTimeRange(req.params, now, blockingHistoryDefaultRange)
	if err != nil {
		return funcapi.ErrorResponse(400, "%s", err)
	}
	if before.After(now) {
		before = now
	}

	ctx, cancel := context.WithTimeout(ctx, blockingHistoryTimeout)
	defer cancel()
	lines, err := readBlockerLines(ctx, req.stream, after, before)
	switch {
	case err == nil:
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return funcapi.ErrorResponse(
			504,
			"reading the history took longer than %s. Select a shorter timeframe.",
			blockingHistoryTimeout,
		)
	case ctx.Err() != nil:
		return funcapi.ErrorResponse(499, "query canceled")
	default:
		return funcapi.ErrorResponse(500, "cannot read the session history: %v", err)
	}

	// Without a default sort column the dashboard keeps this order. It would put the times without samples, which
	// have no numbers, below all blockers.
	response.Columns, response.Data = buildTable(blockingHistoryColumns, lines, func(line *blockerLine) string {
		if line.note != "" {
			return severityWarning
		}
		return severityNormal
	})
	response.RowLinks = addBlockedSessionsColumns(response.Columns, response.Data.([][]any), lines)
	return response
}

// addBlockedSessionsColumns adds what the link to the blocked sessions reads, and returns the link.
func addBlockedSessionsColumns(columns map[string]any, data [][]any, lines []*blockerLine) []funcapi.RowLink {
	if len(lines) == 0 {
		return nil
	}
	index := len(columns)
	columns[blockerSessionColumn] = linkColumn(index, "Session number of the blocker")
	columns[blockerApplicationColumn] = linkColumn(index+1, "Application of the blocker, unless it was renamed")
	columns[blockerHeadColumn] = linkColumn(index+2, "Kind of a blocker without a session")
	for i, line := range lines {
		var session, application, head any
		switch {
		case line.session != nil:
			session = strconv.Itoa(line.session.ID)
			if !line.renamed {
				application = optional(line.session.Application)
			}
		case line.head != "":
			head = string(line.head)
		default:
			head = noBlockerHead
		}
		data[i] = append(data[i], session, application, head)
	}
	return []funcapi.RowLink{
		blockedSessionsLink,
	}
}

// readBlockerLines returns the parts of the timeframe without samples and then the blockers, those with the most
// blocked session time first.
func readBlockerLines(
	ctx context.Context,
	stream *sessionhistory.Stream,
	after, before time.Time,
) ([]*blockerLine, error) {
	if err := stream.Flush(ctx); err != nil {
		return nil, err
	}
	window, err := stream.Window(ctx, after, before)
	if err != nil {
		return nil, err
	}
	blockers := &blockerLines{
		lines:         make(map[string]*blockerLine),
		byTransaction: make(map[string]*blockerLine),
	}
	type reportedHead struct {
		*sessionhistory.StoredSession
		selected time.Duration
	}
	var reported []reportedHead
	err = window.CheckHeads(ctx, stream, after, func(row *sessionhistory.StoredSession, selected time.Duration) {
		if row.Source == sessionhistory.SourceReport {
			reported = append(reported, reportedHead{row, selected})
		} else {
			blockers.add(row, selected)
		}
	})
	if err != nil {
		return nil, err
	}
	// Agent samples identify the sessions in reports. The rows of a report that was written twice must be together.
	slices.SortStableFunc(reported, func(a, b reportedHead) int {
		return cmp.Or(a.Time.Compare(b.Time), strings.Compare(a.Sample.ID, b.Sample.ID))
	})
	for _, row := range reported {
		blockers.add(row.StoredSession, row.selected)
	}
	return append(unsampledLines(window.Unsampled), blockers.ranked()...), nil
}

// unsampledLines returns the longest parts, in order of time, and one line for the rest.
func unsampledLines(parts []sessionhistory.Unsampled) []*blockerLine {
	var rest []sessionhistory.Unsampled
	if len(parts) > blockingHistoryGapLimit {
		parts = slices.Clone(parts)
		slices.SortStableFunc(parts, func(a, b sessionhistory.Unsampled) int {
			return cmp.Compare(b.To.Sub(b.From), a.To.Sub(a.From))
		})
		parts, rest = parts[:blockingHistoryGapLimit], parts[blockingHistoryGapLimit:]
		slices.SortStableFunc(parts, func(a, b sessionhistory.Unsampled) int { return a.From.Compare(b.From) })
	}
	lines := make([]*blockerLine, 0, len(parts)+1)
	// A missing blocker and an outage can start at the same instant.
	sameStart := 0
	for i, part := range parts {
		key := "unsampled " + part.From.UTC().Format(time.RFC3339Nano)
		if i > 0 && part.From.Equal(parts[i-1].From) {
			sameStart++
			key += " " + strconv.Itoa(sameStart)
		} else {
			sameStart = 0
		}
		lines = append(lines, &blockerLine{
			key:   key,
			name:  "Not recorded",
			first: part.From,
			last:  part.To,
			note:  part.Text,
		})
	}
	if len(rest) > 0 {
		line := &blockerLine{
			key:   "unsampled rest",
			name:  "Not recorded",
			first: rest[0].From,
			last:  rest[0].To,
		}
		var total time.Duration
		for _, part := range rest {
			total += part.To.Sub(part.From)
			if part.From.Before(line.first) {
				line.first = part.From
			}
			if part.To.After(line.last) {
				line.last = part.To
			}
		}
		line.note = fmt.Sprintf("%d shorter times without samples, %s in total", len(rest), total.Round(time.Second))
		if slices.ContainsFunc(rest, func(part sessionhistory.Unsampled) bool { return part.MissingHeads }) {
			line.note += ". Some blockers are missing from the ranking"
		}
		lines = append(lines, line)
	}
	return lines
}

// blockingHistoryColumns are in display order: visible columns first.
var blockingHistoryColumns = func() []valueColumn[*blockerLine] {
	column := func(meta funcapi.ColumnMeta, value func(*blockerLine) any) valueColumn[*blockerLine] {
		return valueColumn[*blockerLine]{
			ColumnMeta: meta,
			value:      value,
		}
	}
	// A time without samples has no numbers: zero would say that nothing was blocked.
	measured := func(value func(*blockerLine) any) func(*blockerLine) any {
		return func(l *blockerLine) any {
			if l.head == "" {
				return nil
			}
			return value(l)
		}
	}
	session := func(value func(*sessionhistory.Session) any) func(*blockerLine) any {
		return func(l *blockerLine) any {
			if l.session == nil {
				return nil
			}
			return value(l.session)
		}
	}

	visible := []valueColumn[*blockerLine]{
		column(
			textColumnMeta(
				"Blocker",
				"The session that blocked others and waited for nobody. When the blocker is not a session, this tells "+
					"what it is.",
			),
			func(l *blockerLine) any { return l.name },
		),
		column(
			durationColumnMeta(
				"Total Wait",
				"Time that sessions waited because of this blocker, added up: 5 sessions that wait for 1 minute are 5 "+
					"minutes. An estimate from 10-second samples.",
			),
			measured(func(l *blockerLine) any { return l.blockedTime.Milliseconds() }),
		),
		column(
			countColumnMeta(
				"Most Blocked",
				"Highest number of sessions that waited for the blocker at one time, directly or through another session",
			),
			measured(func(l *blockerLine) any { return l.blockedSessions }),
		),
		column(
			textColumnMeta("Application", "Application name from the connection string of the blocker"),
			session(func(s *sessionhistory.Session) any { return optional(s.Application) }),
		),
		column(
			textColumnMeta("Host", "Name of the client computer of the blocker, as the client reports it"),
			session(func(s *sessionhistory.Session) any { return optional(s.Host) }),
		),
		column(
			timeColumnMeta("First Seen", "First sample in the timeframe in which the blocker blocked others"),
			func(l *blockerLine) any { return optionalTime(l.first) },
		),
		column(
			timeColumnMeta("Last Seen", "Last sample in the timeframe in which the blocker blocked others"),
			func(l *blockerLine) any { return optionalTime(l.last) },
		),
		column(
			queryColumnMeta(
				"Query",
				"What the blocker ran in its last sample. For an idle session, the last text it ran, which may not be the "+
					"statement that took the lock.",
			),
			session(func(s *sessionhistory.Session) any { return optional(s.Query) }),
		),
		column(
			textColumnMeta("Login", "SQL Server login that the blocker runs as"),
			session(func(s *sessionhistory.Session) any { return optional(s.Login) }),
		),
		column(
			textColumnMeta("Database", "The database that the blocker used in its last sample"),
			session(func(s *sessionhistory.Session) any { return optional(s.Database) }),
		),
		column(
			durationColumnMeta(
				"Blocking Time",
				"Estimated time spent blocking others within the selection, counting overlapping intervals once",
			),
			measured(func(l *blockerLine) any { return l.blockingTime.Milliseconds() }),
		),
		column(
			durationColumnMeta(
				"Longest Wait",
				"The longest single wait. A client that gives up and tries again starts a new wait, so a block can last longer.",
			),
			measured(func(l *blockerLine) any { return l.longestWait.Milliseconds() }),
		),
		column(
			textColumnMeta("Note", "Gaps in sampling or missing blockers"),
			func(l *blockerLine) any { return optional(l.note) },
		),
	}
	visible[0].Sticky = true
	visible[len(visible)-1].Wrap = true
	for i := range visible {
		visible[i].Visible = true
	}

	return append(
		visible,
		column(
			textColumnMeta(
				"Status",
				"Status of the blocker in its last sample, sleeping for a session that ran nothing",
			),
			session(func(s *sessionhistory.Session) any { return optional(s.Status) }),
		),
		column(
			countColumnMeta("Open Transactions", "Transactions that the blocker had open in its last sample"),
			session(func(s *sessionhistory.Session) any { return s.OpenTransactions }),
		),
		column(
			timeColumnMeta("Transaction Start", "When the oldest open transaction of the blocker began"),
			session(func(s *sessionhistory.Session) any { return optionalTime(s.TransactionStart) }),
		),
		column(
			timeColumnMeta("Login Time", "When the blocker logged in"),
			session(func(s *sessionhistory.Session) any { return optionalTime(s.LoginTime) }),
		),
		column(
			textColumnMeta("Client Address", "Network address that the blocker connected from"),
			session(func(s *sessionhistory.Session) any { return optional(s.ClientAddress) }),
		),
		column(
			textColumnMeta(
				"Source",
				"Netdata samples or SQL Server reports. Reports can miss lock waits and underestimate their duration.",
			),
			func(l *blockerLine) any { return optional(l.source()) },
		),
		column(
			keyColumnMeta("Row ID", "Server instance and session, or the time without samples"),
			func(l *blockerLine) any { return strings.ReplaceAll(l.key, "\x00", " ") },
		),
	)
}()
