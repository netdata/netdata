// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"context"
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
		"Blocks that end between two samples are missing: for the time that all sessions waited for locks, see Query Waits. " +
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

// blockerIDColumn has the key of each line. It is never empty, because a link without a filter would open all sessions.
const blockerIDColumn = "Row ID"

// blockedSessionsLink opens the sessions that waited for the blocker of a row. The dashboard offers it on every row. For
// a time without samples it finds nothing.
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
			Param:  sessionhistory.FieldRootBlocker,
			Column: blockerIDColumn,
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
	key         string // the BlockerID, or for a time without samples its start
	name        string
	head        sessionhistory.Head // empty for a time without samples
	first, last time.Time

	blockedTime     time.Duration // of all sessions that it blocked
	blockedSessions int           // in the sample with the most
	blockingTime    time.Duration
	longestWait     time.Duration
	seenIn          string

	sampled, reported bool
	// session is the blocker in its last sample. It is nil when the blocker is not a session.
	session *sessionhistory.Session

	note string // what the line or its link leaves out

	samples    []blockerSample
	lastSample string // ID of the one added last
}

// blockerSample is what a blocker did in one sample. A long timeframe has many of them.
type blockerSample struct {
	at       time.Time
	interval time.Duration
	selected time.Duration // the part of the interval in the timeframe that no earlier sample stands for
	blocked  int
	waited   time.Duration // the longest wait so far, but not from before the blocker began
}

// add takes the rows of a sample one after the other, and the samples in any order.
func (l *blockerLine) add(row *sessionhistory.StoredSession, selected time.Duration) {
	if row.Sample.ID != l.lastSample {
		l.lastSample = row.Sample.ID
		l.samples = append(l.samples, blockerSample{
			at:       row.Time,
			interval: row.Interval,
			selected: selected,
		})
	}
	sample := &l.samples[len(l.samples)-1]
	if row.Head == sessionhistory.HeadSession {
		sample.blocked += row.Session.BlockedSessions
	} else {
		// All heads of this type repeat the same distinct waiter count.
		sample.blocked = row.GroupBlockedSessions
	}
	l.longestWait = max(l.longestWait, row.LongestWait)
	sample.waited = max(sample.waited, waitForBlocker(row))
	if row.Source == sessionhistory.SourceReport {
		l.reported = true
	} else {
		l.sampled = true
	}
	if l.first.IsZero() || row.Time.Before(l.first) {
		l.first = row.Time
	}
	if row.RootBlocker == "" {
		l.note = "Blocked Sessions leaves out what an earlier version of Netdata recorded"
	}
	if !row.Time.Before(l.last) {
		l.last = row.Time
		if row.Head == sessionhistory.HeadSession {
			l.session = &row.Session
		}
	}
}

// waitForBlocker returns the part of the longest wait that this blocker can have caused. A wait keeps its age when
// another session becomes the top of the chain.
func waitForBlocker(row *sessionhistory.StoredSession) time.Duration {
	if row.Head != sessionhistory.HeadSession || row.LoginTime.IsZero() {
		return row.LongestWait
	}
	// A pooled connection can log in again during a transaction.
	began := row.LoginTime
	if !row.TransactionStart.IsZero() && row.TransactionStart.Before(began) {
		began = row.TransactionStart
	}
	age := row.ServerTime.Sub(began)
	if age <= 0 {
		// The clock of the server was set back, or the blocker logged in while the sample was read.
		return row.LongestWait
	}
	return min(row.LongestWait, age)
}

// addUp adds up the samples. In two or more samples, each one stands for its whole interval, as in Query Waits. That is
// right on average, also for a client that gives up and starts new waits.
//
// Most blockers are in one sample only, because their blocks are short. For them a whole interval would show 10 seconds
// for a block of 20 milliseconds.
func (l *blockerLine) addUp(end time.Time) {
	for _, sample := range l.samples {
		counted := sample.selected
		if len(l.samples) == 1 {
			counted = sample.likelyWait(end)
		}
		l.blockingTime += counted
		l.blockedTime += time.Duration(sample.blocked) * counted
		l.blockedSessions = max(l.blockedSessions, sample.blocked)
	}
	l.samples = nil
}

// likelyWait estimates the part of a wait in the timeframe when no other sample found it. A sample finds a wait on
// average halfway, so the wait goes on for as long again. After one interval another sample would have found it.
func (s *blockerSample) likelyWait(end time.Time) time.Duration {
	before := min(s.waited, s.interval)
	after := min(before, s.interval-before)
	return min(before, s.selected) + min(after, end.Sub(s.at))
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

// blockerLines follows blockers through the samples of a timeframe, by BlockerID.
type blockerLines map[string]*blockerLine

func (b blockerLines) add(row *sessionhistory.StoredSession, selected time.Duration) {
	key := row.BlockerID()
	line, ok := b[key]
	if !ok {
		line = &blockerLine{
			key:  key,
			name: lineName(&row.Session),
			head: row.Head,
		}
		b[key] = line
	}
	line.add(row, selected)
}

// ranked returns the lines with the most blocked session time. The timeframe ends at end and has this number of samples.
func (b blockerLines) ranked(end time.Time, samples int) []*blockerLine {
	lines := make([]*blockerLine, 0, len(b))
	for _, line := range b {
		line.seenIn = fmt.Sprintf("%d of %d samples", len(line.samples), samples)
		line.addUp(end)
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

func lineName(top *sessionhistory.Session) string {
	switch top.Head {
	case sessionhistory.HeadSession:
		return fmt.Sprintf("Session %d", top.ID)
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
	if err != nil {
		return historyReadError(ctx, err, blockingHistoryTimeout)
	}

	// Without a default sort column the dashboard keeps this order. It would put the times without samples, which
	// have no numbers, below all blockers.
	response.Columns, response.Data = buildTable(blockingHistoryColumns, lines, func(line *blockerLine) string {
		if line.head == "" {
			return severityWarning
		}
		return severityNormal
	})
	if len(lines) > 0 {
		response.RowLinks = []funcapi.RowLink{
			blockedSessionsLink,
		}
	}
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
	blockers := make(blockerLines)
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
	// The rows of a report that was written twice must be together.
	slices.SortStableFunc(reported, func(a, b reportedHead) int {
		return cmp.Or(a.Time.Compare(b.Time), strings.Compare(a.Sample.ID, b.Sample.ID))
	})
	for _, row := range reported {
		blockers.add(row.StoredSession, row.selected)
	}
	return append(unsampledLines(window.Unsampled), blockers.ranked(before, window.Samples)...), nil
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

	seenIn := textColumnMeta(
		"Seen In",
		"Samples in which sessions waited for this blocker. The fewer they are, the less exact are the times. "+
			"Reports of SQL Server count as samples too.",
	)
	seenIn.Sortable, seenIn.Filter = false, funcapi.FieldFilterNone // a text with numbers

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
					"minutes. An estimate: each sample counts for the time since the sample before it, about 10 seconds. A blocker "+
					"in a single sample counts for less when the longest wait was short: twice as long as that wait had lasted.",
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
				"Time that the blocker blocked others, estimated like Total Wait. Waits at the same time count once.",
			),
			measured(func(l *blockerLine) any { return l.blockingTime.Milliseconds() }),
		),
		column(
			durationColumnMeta(
				"Longest Wait",
				"How long the longest single wait had lasted when Netdata saw it. It can have gone on until the next sample. "+
					"A client that gives up and tries again starts a new wait, so a block can last longer.",
			),
			measured(func(l *blockerLine) any { return l.longestWait.Milliseconds() }),
		),
		column(seenIn, func(l *blockerLine) any { return optional(l.seenIn) }),
		column(
			textColumnMeta("Note", "Gaps in sampling, missing blockers, or what Blocked Sessions leaves out"),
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
			keyColumnMeta(
				blockerIDColumn,
				"The blocker as Session History names it under Root Blocker, or the time without samples",
			),
			func(l *blockerLine) any { return l.key },
		),
	)
}()
