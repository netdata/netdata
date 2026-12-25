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
	blockingHistoryHelp     = "Root blockers ranked by estimated blocked session time, from retained 10-second samples and SQL Server lock wait reports. " +
		"Not recorded rows flag gaps or missing blockers. SQL Server reports are best effort and can miss waits. " +
		"Session History shows the individual requests. WARNING: Query text may contain unmasked literals (potential PII)."

	// blockingHistoryLimit is the highest number of blockers.
	blockingHistoryLimit = 500
	// blockingHistoryGapLimit is the highest number of single rows for times without samples. They come before the
	// blockers.
	blockingHistoryGapLimit     = 10
	blockingHistoryDefaultRange = time.Hour
	blockingHistoryTimeout      = 30 * time.Second
)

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
	first, last time.Time

	blockedTime     time.Duration // of all sessions that it blocked
	blockedSessions int           // in the sample with the most
	blockingTime    time.Duration
	longestWait     time.Duration

	sampled, reported bool
	// session is the blocker in its last sample. It is nil when the blocker is not a session.
	session *sessionhistory.Session

	note string // for a time without samples

	sampleID       string // of the sample added last
	sampleBlocked  int
	sampleInterval time.Duration
}

func (l *blockerLine) add(row *sessionhistory.StoredSession, interval time.Duration) {
	if row.Sample.ID != l.sampleID {
		l.endSample()
		l.sampleID, l.sampleInterval = row.Sample.ID, interval
	}
	if row.Head == sessionhistory.HeadSession {
		l.sampleBlocked += row.Session.BlockedSessions
	} else {
		// All heads of this type repeat the same distinct waiter count.
		l.sampleBlocked = row.GroupBlockedSessions
	}
	l.longestWait = max(l.longestWait, row.LongestWait)
	if row.Source == sessionhistory.SourceReport {
		l.reported = true
	} else {
		l.sampled = true
	}
	if l.first.IsZero() || row.Time.Before(l.first) {
		l.first = row.Time
	}
	if !row.Time.Before(l.last) {
		l.last = row.Time
		if row.Head == sessionhistory.HeadSession {
			l.session = &row.Session
		}
	}
}

// endSample adds up the last sample. A blocker can have several rows in one: a session with several requests, and
// every orphaned transaction.
func (l *blockerLine) endSample() {
	l.blockingTime += l.sampleInterval
	l.blockedTime += time.Duration(l.sampleBlocked) * l.sampleInterval
	l.blockedSessions = max(l.blockedSessions, l.sampleBlocked)
	l.sampleBlocked, l.sampleInterval = 0, 0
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

func (b *blockerLines) add(row *sessionhistory.StoredSession, interval time.Duration) {
	instance := row.Server.Name + "\x00" + row.Server.Start
	if row.Head != sessionhistory.HeadSession {
		b.line(instance+"\x00"+string(row.Head), unnamedBlocker(row.Head)).add(row, interval)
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
		line = b.line(key, fmt.Sprintf("Session %d", row.Session.ID))
		if row.TransactionID != 0 {
			b.byTransaction[transaction] = line
		}
	}
	line.add(row, interval)
}

func (b *blockerLines) line(key, name string) *blockerLine {
	line, ok := b.lines[key]
	if !ok {
		line = &blockerLine{
			key:  key,
			name: name,
		}
		b.lines[key] = line
	}
	return line
}

// ranked returns the lines with the most blocked session time.
func (b *blockerLines) ranked() []*blockerLine {
	lines := make([]*blockerLine, 0, len(b.lines))
	for _, line := range b.lines {
		line.endSample()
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

func (h *historyHandler) blockingHistory(
	ctx context.Context,
	req funcapi.RawMethodRequest,
) *funcapi.FunctionResponse {
	params, err := funcapi.ParseRawParams(req)
	if err != nil {
		return funcapi.ErrorResponse(400, "%s", err)
	}
	stream, selector, failed := h.selectStream(req, params)
	if failed != nil {
		return failed
	}
	response := &funcapi.FunctionResponse{
		Status:         200,
		Help:           blockingHistoryHelp,
		RequiredParams: []funcapi.ParamConfig{selector},
	}
	if req.Info {
		return response
	}
	now := time.Now()
	after, before, err := requestedTimeRange(params, now, blockingHistoryDefaultRange)
	if err != nil {
		return funcapi.ErrorResponse(400, "%s", err)
	}
	if before.After(now) {
		before = now
	}

	ctx, cancel := context.WithTimeout(ctx, blockingHistoryTimeout)
	defer cancel()
	lines, err := readBlockerLines(ctx, stream, after, before)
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

	cols := funcapi.Columns(
		blockingHistoryColumns,
		func(c blockingHistoryColumn) funcapi.ColumnMeta { return c.ColumnMeta },
	)
	response.Columns = cols.BuildColumns()
	response.Columns["rowOptions"] = funcapi.Column{
		Index:         len(blockingHistoryColumns),
		Name:          "rowOptions",
		Type:          funcapi.FieldTypeNone,
		Visualization: funcapi.FieldVisualRowOptions,
		Dummy:         true,
	}.BuildColumn()
	// Without a default sort column the dashboard keeps this order. It would put the times without samples, which
	// have no numbers, below all blockers.
	data := make([][]any, len(lines))
	for i, line := range lines {
		data[i] = make([]any, 0, len(blockingHistoryColumns)+1)
		for _, col := range blockingHistoryColumns {
			data[i] = append(data[i], col.value(line))
		}
		severity := "normal"
		if line.note != "" {
			severity = "warning"
		}
		data[i] = append(data[i], map[string]any{"severity": severity})
	}
	response.Data = data
	return response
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
		interval time.Duration
	}
	var reported []reportedHead
	err = window.CheckHeads(ctx, stream, after, func(row *sessionhistory.StoredSession, interval time.Duration) {
		if row.Source == sessionhistory.SourceReport {
			reported = append(reported, reportedHead{row, interval})
		} else {
			blockers.add(row, interval)
		}
	})
	if err != nil {
		return nil, err
	}
	// Agent samples identify the sessions in reports. Process backfilled reports in time order.
	slices.SortStableFunc(reported, func(a, b reportedHead) int {
		return cmp.Or(a.Time.Compare(b.Time), strings.Compare(a.Sample.ID, b.Sample.ID))
	})
	for _, row := range reported {
		blockers.add(row.StoredSession, row.interval)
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

type blockingHistoryColumn struct {
	funcapi.ColumnMeta
	value func(*blockerLine) any // nil when the value is not known or does not apply
}

// blockingHistoryColumns are in display order: visible columns first.
var blockingHistoryColumns = func() []blockingHistoryColumn {
	column := func(meta funcapi.ColumnMeta, value func(*blockerLine) any) blockingHistoryColumn {
		return blockingHistoryColumn{
			ColumnMeta: meta,
			value:      value,
		}
	}
	// A time without samples has no numbers: zero would say that nothing was blocked.
	measured := func(value func(*blockerLine) any) func(*blockerLine) any {
		return func(l *blockerLine) any {
			if l.blockingTime == 0 {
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

	visible := []blockingHistoryColumn{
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
				"Blocked Session Time",
				"Time that sessions waited because of this blocker, added up: 5 sessions that wait for 1 minute are 5 minutes",
			),
			measured(func(l *blockerLine) any { return l.blockedTime.Milliseconds() }),
		),
		column(
			countColumnMeta(
				"Blocked Sessions",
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
