// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"iter"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
)

const (
	// reportedRound is the time that one sample made from reports stands for, unless the threshold is longer.
	reportedRound = 10 * time.Second

	// maxClockDifference is how much longer a gap can be on one clock than on the other. A sample reads the clock of the
	// server up to 5 seconds after the one of the Agent.
	maxClockDifference = 6 * time.Second

	reportRoundDigestSize = 16
)

// ReportGap is an open gap, with what a fill has stored for it that did not come to its end.
type ReportGap struct {
	sessionhistory.Gap
	// A later sample can outlive an earlier one. Only the marker for this
	// particular ID proves that the sample was committed.
	stored     []reportMarker // sorted by the server time that identifies each round
	lost       bool
	unfinished map[string]int // rows without a final marker, by attempt
}

type reportMarker struct {
	id              string
	first, at       time.Time
	sessions, heads int
}

// ReportGaps finds the rows that interrupted fills have stored for the gaps.
func ReportGaps(
	gaps []sessionhistory.Gap,
	reported iter.Seq2[sessionhistory.StoredSession, error],
) ([]ReportGap, error) {
	found := make([]ReportGap, len(gaps))
	byPrefix := make(map[string]*ReportGap, len(gaps))
	for i, gap := range gaps {
		found[i] = ReportGap{
			Gap:        gap,
			unfinished: make(map[string]int),
		}
		byPrefix[gap.SampleIDPrefix()] = &found[i]
	}
	for row, err := range reported {
		if err != nil {
			return nil, err
		}
		id := row.Sample.ID
		prefix := id[:strings.LastIndexByte(id, '-')+1]
		gap := byPrefix[prefix]
		if gap == nil {
			continue
		}
		switch row.Event {
		case sessionhistory.EventSample:
			round, from, err := storedReportRound(id, prefix, row.ServerTime)
			if err != nil {
				return nil, err
			}
			if gap.unfinished[id] != row.StoredSessions {
				gap.lost = true
			}
			delete(gap.unfinished, id)
			gap.stored = append(gap.stored, reportMarker{
				id:       round,
				first:    from,
				at:       row.ServerTime,
				sessions: row.Sessions,
				heads:    row.Heads,
			})
		case sessionhistory.EventSession:
			gap.unfinished[id]++
		default:
			return nil, errors.New("invalid event type in stored blocked process reports")
		}
	}
	for i := range found {
		markers := found[i].stored
		slices.SortFunc(markers, func(a, b reportMarker) int { return a.at.Compare(b.at) })
		found[i].stored = slices.CompactFunc(markers, func(a, b reportMarker) bool { return a.id == b.id })
	}
	return found, nil
}

// NotFilled closes the gap without reading reports.
func (g *ReportGap) NotFilled(reason string) GapFill {
	fill := GapFill{
		Gap: g.Gap,
	}
	fill.Gap.Samples, fill.Reason = len(g.stored), reason
	fill.Result = sessionhistory.GapNotFilled
	if len(g.stored) > 0 {
		fill.Result = sessionhistory.GapIncomplete
	}
	return fill
}

// GapFill closes a gap with the samples that are still to store for it, in order of time.
type GapFill struct {
	sessionhistory.Gap
	Samples []ReportSample
}

type ReportSample struct {
	sessionhistory.Sample
	Sessions []sessionhistory.Session
}

// applications yields the application names of all sessions and of the roots of their trees.
func (f *GapFill) applications(yield func(*string) bool) bool {
	for _, sample := range f.Samples {
		for i := range sample.Sessions {
			session := &sample.Sessions[i]
			if !yield(&session.Application) || session.Root != nil && !yield(&session.Root.Application) {
				return false
			}
		}
	}
	return true
}

// IdentifyBlockers adds the login times that reports do not have, from the samples of the Agent around the gaps. A
// blocker is then the same one in both. Give it the rows at the top of the blocking trees that the history has.
func IdentifyBlockers(fills []GapFill, tops iter.Seq2[sessionhistory.StoredSession, error]) error {
	if !slices.ContainsFunc(fills, func(f GapFill) bool { return len(f.Samples) > 0 }) {
		return nil
	}
	type transaction struct {
		server  sessionhistory.Server
		session int
		id      int64
	}
	logins := make(map[transaction]time.Time)
	for top, err := range tops {
		if err != nil {
			return err
		}
		key := transaction{top.Server, top.Session.ID, top.TransactionID}
		// A session that waits itself can have a later login time than the one that identifies it as a blocker.
		if top.Head == sessionhistory.HeadSession && logins[key].IsZero() {
			logins[key] = top.LoginTime
		}
	}
	for _, fill := range fills {
		for _, sample := range fill.Samples {
			identified := make(map[string]string) // by the ID without a login time
			for i := range sample.Sessions {
				top := &sample.Sessions[i]
				login := logins[transaction{sample.Server, top.ID, top.TransactionID}]
				if top.Head != sessionhistory.HeadSession || top.TransactionID == 0 || login.IsZero() {
					continue
				}
				reported := top.BlockerID()
				top.LoginTime = login
				identified[reported] = top.BlockerID()
			}
			for i := range sample.Sessions {
				waiting := &sample.Sessions[i]
				waiting.RootBlocker = cmp.Or(identified[waiting.RootBlocker], waiting.RootBlocker)
			}
		}
	}
	return nil
}

// threshold is the one that applied during the gap or, when that is not known, the one that applies now.
func (s *reportSource) threshold(gap ReportGap) time.Duration {
	if gap.Threshold.Known {
		return gap.Threshold.Duration
	}
	return s.server.threshold.Duration
}

// missing reports detected or unverifiable gaps in coverage. SQL Server reporting is best effort.
func (s *reportSource) missing(gap ReportGap) string {
	clocks := gap.To.Sub(gap.From) - gap.ServerTo.Sub(gap.ServerFrom)
	switch {
	case s.threshold(gap) == 0:
		return "the blocked process threshold is 0, which turns the reports off"
	case s.currentFile == "":
		return "the event session does not run"
	case s.started.After(gap.ServerFrom):
		return "the event session was started at " + s.started.Format(time.DateTime) + " UTC"
	case s.dropped > 0:
		return "the event session has dropped events"
	case s.flushesLate:
		return "the event session has no limit for its dispatch latency, so events can still be in memory"
	case s.filtered:
		return "the event session has a filter for the reports"
	case !gap.Threshold.Known:
		return "the blocked process threshold was changed, or it is not known what it was"
	case clocks.Abs() > maxClockDifference:
		return "the clock of the Agent or of the server was changed"
	default:
		return ""
	}
}

// The first timestamp and the marker's ServerTime bound the reports already
// published. A different set of events can have the same endpoints and counts.
func reportRoundID(prefix string, reports []blockedProcessReport) string {
	h := sha256.New()
	var timestamp [8]byte
	for i := range reports {
		binary.LittleEndian.PutUint64(timestamp[:], uint64(reports[i].at.UnixMicro()))
		h.Write(timestamp[:])
		h.Write(reports[i].digest[:])
	}
	first := strconv.FormatInt(reports[0].at.UnixMicro(), 36)
	return prefix + first + "." + hex.EncodeToString(h.Sum(nil)[:reportRoundDigestSize])
}

// storedReportRound reads the round start and strips the optional retry suffix.
func storedReportRound(id, prefix string, end time.Time) (string, time.Time, error) {
	round, attempt, retried := strings.Cut(id, "_")
	first, hash, _ := strings.Cut(round[len(prefix):], ".")
	var digest [reportRoundDigestSize]byte
	start, err := strconv.ParseInt(first, 36, 64)
	if err != nil || start > end.UnixMicro() || len(hash) != hex.EncodedLen(len(digest)) {
		return "", time.Time{}, errors.New("invalid stored blocked process report round")
	}
	if _, err := hex.Decode(digest[:], []byte(hash)); err != nil {
		return "", time.Time{}, errors.New("invalid stored blocked process report round")
	}
	if retried {
		n, err := strconv.Atoi(attempt)
		if err != nil || n < 1 || strconv.Itoa(n) != attempt {
			return "", time.Time{}, errors.New("invalid stored blocked process report attempt")
		}
	}
	return round, time.UnixMicro(start).UTC(), nil
}

// Never publish a prefix written by a previous attempt. Its ranking can
// differ and its journal timestamps can predate an already issued tail cursor.
func (g *ReportGap) attemptID(round string) string {
	id := round
	for n := 1; g.unfinished[id] > 0; n++ {
		id = round + "_" + strconv.Itoa(n)
	}
	return id
}

// fill makes the samples of a gap and closes it.
func (s *reportSource) fill(
	ctx context.Context,
	gap ReportGap,
	read *gapReports,
	databases map[int]string,
) (GapFill, error) {
	fill := GapFill{
		Gap: gap.Gap,
	}
	from, to := gap.ServerFrom, gap.ServerTo
	ahead := gap.To.Sub(gap.ServerTo) // the clock of the Agent
	// The reports come after the sample at the start of the gap. With the same time, that sample would count for nothing.
	first := gap.From.Add(time.Microsecond)
	agentTime := func(t time.Time) time.Time { return earlier(later(t.Add(ahead), first), gap.To) }

	threshold := s.threshold(gap)
	round := max(reportedRound, threshold)
	prefix := gap.SampleIDPrefix()
	markers := gap.stored
	var changed, cut bool
	reports := reportsBetween(read.reports, from, to)
	for len(reports) > 0 {
		// SQL Server looks for blocked processes in rounds and reports all of a round within some milliseconds. A
		// round can come a little early.
		end := reports[0].at.Add(round * 9 / 10)
		for len(markers) > 0 && markers[0].at.Before(reports[0].at) {
			// A committed round is missing from the new read.
			changed = true
			markers = markers[1:]
		}
		n := slices.IndexFunc(reports, func(r blockedProcessReport) bool { return !r.at.Before(end) })
		if n < 0 {
			n = len(reports)
		}
		sample, err := newReportSample(ctx, reports[:n], databases)
		if err != nil {
			return GapFill{}, err
		}
		at := reports[n-1].at
		id := reportRoundID(prefix, reports[:n])
		sample.Time, sample.ServerTime = agentTime(at), at
		sample.Interval = min(round, at.Sub(from))
		reports, from = reports[n:], at
		if sample.Heads > maxSampleSessions {
			cut = true
		}
		// A truncated read can move either edge of a round. A stored
		// interval can overlap several reconstructed rounds. Keep the
		// marker until the new read has crossed its last event.
		if len(markers) > 0 && !markers[0].first.After(at) {
			stored := markers[0]
			if stored.id != id || stored.sessions != sample.Sample.Sessions || stored.heads != sample.Heads {
				changed = true
			}
			if !stored.at.After(at) {
				markers = markers[1:]
			}
			continue
		}
		sample.ID = gap.attemptID(id)
		sample.Server.Name = s.server.Name
		if !at.Before(s.serverStart) {
			sample.Server.Start = s.server.Start // before that it was another instance
		}
		fill.Samples = append(fill.Samples, sample)
	}

	fill.Gap.Samples = len(gap.stored) + len(fill.Samples)
	fill.MinWait = 2 * threshold
	fill.Reason = s.missing(gap)
	switch {
	case fill.Reason != "":
		fill.Result = sessionhistory.GapIncomplete
		if fill.Gap.Samples == 0 && (threshold == 0 || s.currentFile == "") {
			fill.Result = sessionhistory.GapNotFilled
		}
	case read.stopped != "":
		fill.Result, fill.Reason = sessionhistory.GapIncomplete, read.stopped
	case read.damaged[prefix]:
		fill.Result, fill.Reason = sessionhistory.GapIncomplete, "some reports could not be read"
	case gap.lost:
		fill.Result, fill.Reason = sessionhistory.GapIncomplete, "some stored sessions are no longer available"
	case changed || len(markers) != 0:
		fill.Result, fill.Reason = sessionhistory.GapIncomplete, "the reports differ from the interrupted read"
	case cut:
		fill.Result, fill.Reason = sessionhistory.GapIncomplete, "the row limit left out some blockers"
	default:
		fill.Result = sessionhistory.GapComplete
	}
	return fill, nil
}

// reportsBetween returns the reports after from and not after to.
func reportsBetween(reports []blockedProcessReport, from, to time.Time) []blockedProcessReport {
	after := func(t time.Time) int {
		i, _ := slices.BinarySearchFunc(reports, t, func(r blockedProcessReport, t time.Time) int {
			if r.at.After(t) {
				return 1
			}
			return -1
		})
		return i
	}
	start, end := after(from), after(to)
	return reports[start:max(start, end)]
}

// newReportSample makes a sample of the reports of one round: the last one of every waiting task.
func newReportSample(
	ctx context.Context,
	reports []blockedProcessReport,
	databases map[int]string,
) (ReportSample, error) {
	type task struct {
		session     int
		request, id string
	}
	last := make(map[task]*blockedProcessReport)
	for i := range reports {
		r := &reports[i]
		last[task{r.waiter, r.blocked.Request, r.blocked.Task}] = r
	}
	tasks := slices.SortedFunc(maps.Values(last), func(a, b *blockedProcessReport) int {
		return cmp.Or(
			cmp.Compare(b.blocked.WaitTimeMs, a.blocked.WaitTimeMs),
			cmp.Compare(a.waiter, b.waiter),
			strings.Compare(a.blocked.Task, b.blocked.Task),
		)
	})

	bySession := make(map[int]*sessionRow)
	for _, report := range tasks {
		row := bySession[report.waiter]
		if row == nil {
			row = report.blocked.row(report.waiter, databases)
			row.wait = report.blocked.wait()
			bySession[report.waiter] = row
		}
		blocker := sessionBlocker{
			sessionID: report.blocker,
			wait:      report.blocked.wait(),
		}
		if !slices.ContainsFunc(row.blockers, func(b sessionBlocker) bool { return b.sessionID == blocker.sessionID }) {
			row.blockers = append(row.blockers, blocker)
		}
	}
	for _, report := range tasks {
		id := report.blocker
		if id <= 0 || bySession[id] != nil {
			continue
		}
		row := report.blocking.row(id, databases)
		if report.blocking.LockMode != "" {
			// It waits too, but not long enough for a report that would name its blocker.
			row.wait = report.blocking.wait()
			row.blockers = []sessionBlocker{{
				sessionID: unknownBlocker,
				wait:      row.wait,
			}}
		}
		bySession[id] = row
	}

	rows := slices.SortedFunc(maps.Values(bySession), func(a, b *sessionRow) int {
		return cmp.Compare(a.sessionID, b.sessionID)
	})
	tree, err := linkBlockingTree(ctx, rows)
	if err != nil {
		return ReportSample{}, err
	}
	sampled, heads := newSampledSessions(rows, tree)
	sample := ReportSample{
		Sample: sessionhistory.Sample{
			Source:          sessionhistory.SourceReport,
			Sessions:        len(sampled),
			Heads:           heads,
			BlockedSessions: countBlockedSessions(rows),
		},
	}
	for _, s := range sampled[:min(len(sampled), maxSampleSessions)] {
		sample.Sessions = append(sample.Sessions, s.session())
	}
	return sample, nil
}

// row has what a report tells about a process. Its times have no time zone, so they are left out.
func (p *reportedProcess) row(id int, databases map[int]string) *sessionRow {
	level := 0
	if _, number, ok := strings.Cut(p.IsolationLevel, "("); ok {
		level, _ = strconv.Atoi(strings.TrimSuffix(number, ")"))
	}
	return &sessionRow{
		sessionID:        id,
		sessionOnly:      true, // a report has no counters of the request
		status:           p.Status,
		isolationLevel:   level,
		openTransactions: p.Transactions,
		transactionID:    p.Transaction,
		database:         cmp.Or(p.Database, databases[p.DatabaseID]),
		text: sessionText{
			sql: tableQueryText(p.Query),
		},
		session: &sessionInfo{
			userProcess: true,
			status:      p.Status,
			login:       p.Login,
			host:        p.Host,
			application: p.Application,
		},
	}
}

func (p *reportedProcess) wait() sessionWait {
	return sessionWait{
		waitType: lockWaitType(p.LockMode),
		time:     milliseconds(p.WaitTimeMs),
		resource: p.WaitResource,
	}
}

var lockModeNames = strings.NewReplacer(
	"RangeI-N", "RIn_NL",
	"RangeI-", "RIn_",
	"RangeS-", "RS_",
	"RangeX-", "RX_",
	"Sch-", "SCH_",
)

// lockWaitType returns the wait type of a lock mode as reports write it, such as LCK_M_RS_S for RangeS-S.
func lockWaitType(mode string) string {
	if mode == "" {
		return ""
	}
	return "LCK_M_" + lockModeNames.Replace(mode)
}
