// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/xml"
	"errors"
	"fmt"
	"iter"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
)

// SQL Server can write a blocked process report for every session that waits for a lock longer than its setting
// "blocked process threshold", and again after every further threshold. An Extended Events session of the operator
// keeps them in files. They fill the gaps of the session history.

const (
	// reportedRound is the time that one sample made from reports stands for, unless the threshold is longer.
	reportedRound = 10 * time.Second
	// reportSettleTime is how long after a gap and the dispatch latency of the event session its events are in the files.
	reportSettleTime = 10 * time.Second

	reportReadTimeout  = 30 * time.Second
	reportReadMaxBytes = 256 << 20
	// reportReadMaxGaps is how many gaps one statement selects.
	reportReadMaxGaps = 50
)

// ReportGap is an open gap, with what a fill has stored for it that did not come to its end.
type ReportGap struct {
	sessionhistory.Gap
	storedTo time.Time // server time of the last complete sample
	stored   int       // complete samples
	// sessions are the ones of samples that are not complete, by sample ID.
	sessions map[string]map[int]bool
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
			Gap:      gap,
			sessions: make(map[string]map[int]bool),
		}
		byPrefix[reportSamplePrefix(gap)] = &found[i]
	}
	for row, err := range reported {
		if err != nil {
			return nil, err
		}
		id := row.Sample.ID
		gap := byPrefix[id[:strings.LastIndexByte(id, '-')+1]]
		switch {
		case gap == nil:
		case row.Session.ID == 0: // the row of the sample, which is the last one
			delete(gap.sessions, id)
			gap.stored++
			gap.storedTo = later(gap.storedTo, row.ServerTime)
		default:
			if gap.sessions[id] == nil {
				gap.sessions[id] = make(map[int]bool)
			}
			gap.sessions[id][row.Session.ID] = true
		}
	}
	return found, nil
}

// reportSamplePrefix starts the IDs of the samples for a gap. The rest is the time of the reports, so the same
// reports always give the same ID.
func reportSamplePrefix(gap sessionhistory.Gap) string {
	return "r" + strconv.FormatInt(gap.From.UnixMicro(), 36) + "-"
}

// NotFilled closes the gap without reading reports.
func (g *ReportGap) NotFilled(reason string) GapFill {
	fill := GapFill{
		Gap: g.Gap,
	}
	fill.Gap.Samples, fill.Reason = g.stored, reason
	fill.Result = sessionhistory.GapNotFilled
	if g.stored > 0 {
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

// GapFiller fills gaps of the session history with blocked process reports.
type GapFiller struct {
	db           Queryer
	sampler      *SessionSampler
	eventSession string
	maxBytes     int // of reports for one Fill
}

func NewGapFiller(
	db Queryer,
	serverInfo func(version string, edition int) ServerInfo,
	eventSession string,
) *GapFiller {
	return &GapFiller{
		db:           db,
		sampler:      NewSessionSampler(db, serverInfo),
		eventSession: eventSession,
		maxBytes:     reportReadMaxBytes,
	}
}

// Fill reads the reports for gaps, which are in order of time. It waits until SQL Server has written the events of
// the last one to its files. It returns at least the first gap, and leaves out those that it did not come to. After an
// error a later try can succeed.
func (f *GapFiller) Fill(ctx context.Context, gaps []ReportGap) ([]GapFill, error) {
	gaps = gaps[:min(len(gaps), reportReadMaxGaps)]
	server, err := f.readServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading the state of the server: %w", err)
	}
	var fills []GapFill
	var readable []ReportGap
	for _, gap := range gaps {
		if gap.Server.Name == server.Name {
			readable = append(readable, gap)
		} else {
			fills = append(fills, gap.NotFilled("the job reaches another server now"))
		}
	}
	if len(readable) == 0 {
		return fills, nil
	}

	source, reason, err := f.readSource(ctx, server)
	if err == nil && reason == "" {
		written := readable[len(readable)-1].ServerTo.Add(source.latency + reportSettleTime)
		if wait := written.Sub(server.now); wait > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(wait):
			}
			source, reason, err = f.readSource(ctx, server) // what it lost can have changed
		}
	}
	if err != nil {
		return nil, fmt.Errorf("reading the event session: %w", err)
	}
	if reason != "" {
		for _, gap := range readable {
			fills = append(fills, gap.NotFilled(reason))
		}
		return fills, nil
	}

	if err := f.readCoverage(ctx, source, readable[0].ServerFrom); err != nil {
		return nil, fmt.Errorf("listing the event files: %w", err)
	}
	read, err := f.readReports(ctx, source, readable)
	if err != nil {
		return nil, fmt.Errorf("reading the event files: %w", err)
	}
	names, err := f.readDatabaseNames(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading database names: %w", err)
	}
	for i, gap := range readable {
		if i > 0 && read.stopped && !read.to.After(gap.readFrom()) {
			break
		}
		fill, err := source.fill(ctx, gap, read, names)
		if err != nil {
			return nil, err
		}
		fills = append(fills, fill)
	}
	return fills, nil
}

func (f *GapFiller) readServer(ctx context.Context) (sampledServer, error) {
	ctx, cancel := context.WithTimeout(ctx, reportReadTimeout)
	defer cancel()
	return f.sampler.readServer(ctx)
}

func (f *GapFiller) readDatabaseNames(ctx context.Context) (map[int]string, error) {
	ctx, cancel := context.WithTimeout(ctx, reportReadTimeout)
	defer cancel()
	return readDatabaseNames(ctx, f.db)
}

// readFrom is the server time after which reports are still to read.
func (g *ReportGap) readFrom() time.Time { return later(g.ServerFrom, g.storedTo) }

// reportSource is the event session with what decides whether its files have every report.
type reportSource struct {
	server      sampledServer
	serverStart time.Time
	target      mssqlXEventReadTarget

	threshold   time.Duration // zero when SQL Server writes no reports
	latency     time.Duration
	flushesLate bool // events can stay in memory until its buffer is full
	started     time.Time
	dropped     int64  // events since it was started
	currentFile string // empty when the event session does not run

	filesFrom time.Time // the files have every event since then
}

// readSource returns the event session, or the reason why there are no reports to read.
func (f *GapFiller) readSource(ctx context.Context, server sampledServer) (*reportSource, string, error) {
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
	var threshold, latencyMs, dropped sql.NullInt64
	var file, target sql.NullString
	var hasEvent bool
	var started sql.NullTime
	err := f.db.QueryRowContext(
		ctx,
		server.info.sessionQueries().blockedProcessSession,
		sql.Named("sessionName", f.eventSession),
	).Scan(&threshold, &source.serverStart, &latencyMs, &file, &hasEvent, &started, &dropped, &target)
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
	source.threshold = time.Duration(threshold.Int64) * time.Second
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
  (SELECT CONVERT(int, c.value_in_use) FROM sys.configurations AS c WHERE c.name = N'blocked process threshold (s)'),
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

// readCoverage finds out since when the files have every event. A file holds all events from its creation until the
// next file, and SQL Server deletes the oldest one first.
func (f *GapFiller) readCoverage(ctx context.Context, source *reportSource, from time.Time) error {
	source.filesFrom = eventFileCreated(source.currentFile)
	if source.currentFile == "" || !source.filesFrom.After(from) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, reportReadTimeout)
	defer cancel()
	return sessionReader{
		db: f.db,
	}.query(ctx, func(rows *sql.Rows) error {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		created := eventFileCreated(name)
		if source.target.wrote(name) && !created.IsZero() && created.Before(source.filesFrom) {
			source.filesFrom = created
		}
		return nil
	}, queryEventFileNames, sql.Named("filePath", source.target.filePath))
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

// missing tells why the files can lack reports of the gap, or nothing when they have all of them.
func (s *reportSource) missing(gap ReportGap) string {
	switch {
	case s.threshold == 0:
		return "the blocked process threshold is 0, which turns the reports off"
	case s.currentFile == "":
		return "the event session does not run"
	case s.started.After(gap.ServerFrom):
		return "the event session was started at " + s.started.Format(time.DateTime) + " UTC"
	case s.filesFrom.After(gap.ServerFrom):
		return "the event files go back only to " + s.filesFrom.Format(time.DateTime) + " UTC"
	case s.dropped > 0:
		return "the event session has dropped events"
	case s.flushesLate:
		return "the event session has no limit for its dispatch latency, so events can still be in memory"
	default:
		return ""
	}
}

// blockedProcessReport is one event.
type blockedProcessReport struct {
	at       time.Time
	blocked  reportedProcess
	blocking reportedProcess
}

type reportedProcess struct {
	Session        string `xml:"spid,attr"` // empty when SQL Server cannot name it
	Request        string `xml:"sbid,attr"`
	Task           string `xml:"ecid,attr"`
	Status         string `xml:"status,attr"`
	WaitTimeMs     int64  `xml:"waittime,attr"`
	WaitResource   string `xml:"waitresource,attr"`
	LockMode       string `xml:"lockMode,attr"` // only while it waits for a lock
	Application    string `xml:"clientapp,attr"`
	Host           string `xml:"hostname,attr"`
	Login          string `xml:"loginname,attr"`
	IsolationLevel string `xml:"isolationlevel,attr"` // such as "read committed (2)"
	Transactions   int    `xml:"trancount,attr"`
	Transaction    int64  `xml:"xactid,attr"`
	DatabaseID     int    `xml:"currentdb,attr"`
	Database       string `xml:"currentdbname,attr"`
	Query          string `xml:"inputbuf"`
}

// readReports are the reports of all gaps, in order of time.
type readReports struct {
	reports []blockedProcessReport
	damaged int
	stopped bool      // at a limit
	to      time.Time // up to which every report was read, when it stopped
}

func (f *GapFiller) readReports(ctx context.Context, source *reportSource, gaps []ReportGap) (*readReports, error) {
	query := &strings.Builder{}
	query.WriteString(`
SELECT file_name, CAST(timestamp_utc AS datetime2(7)), event_data
FROM sys.fn_xe_file_target_read_file(@filePath, NULL, NULL, NULL)
WHERE object_name = N'blocked_process_report' AND (`)
	args := []any{sql.Named("filePath", source.target.filePath)}
	for i, gap := range gaps {
		if i > 0 {
			query.WriteString(" OR ")
		}
		// The server must not parse the XML: that takes a thousand times longer than to send it.
		fmt.Fprintf(query, "CAST(timestamp_utc AS datetime2(7)) BETWEEN @from%d AND @to%d", i, i)
		args = append(
			args,
			sql.Named(fmt.Sprintf("from%d", i), gap.readFrom()),
			sql.Named(fmt.Sprintf("to%d", i), gap.ServerTo),
		)
	}
	query.WriteString(");")

	read := &readReports{}
	parser := reportParser{
		texts: make(map[string]string),
	}
	var bytes int
	var newest time.Time
	var disorder time.Duration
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
		if !source.target.wrote(file) {
			return nil
		}
		at = at.UTC().Truncate(time.Microsecond)
		if at.Before(newest) {
			disorder = max(disorder, newest.Sub(at))
		} else {
			newest = at
		}
		report, err := parser.parse(event)
		if err != nil {
			read.damaged++
		} else {
			report.at = at
			read.reports = append(read.reports, report)
		}
		if bytes += len(event); bytes > f.maxBytes {
			return errFull
		}
		return nil
	}, query.String(), args...)
	switch {
	case err == nil:
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case errors.Is(err, errFull), errors.Is(readCtx.Err(), context.DeadlineExceeded) && !newest.IsZero():
		// Files are read from the oldest to the newest. The reports of the last second can be incomplete.
		read.stopped, read.to = true, newest.Add(-disorder-time.Second)
	default:
		return nil, err
	}
	slices.SortStableFunc(read.reports, func(a, b blockedProcessReport) int { return a.at.Compare(b.at) })
	return read, nil
}

// reportParser keeps one copy of texts that repeat, such as the query of a blocker in the reports of its waiters.
type reportParser struct {
	texts map[string]string
}

// controlCharacters are references that SQL Server writes and XML 1.0 does not allow.
var controlCharacters = regexp.MustCompile(`&#(x0*([0-8bcBC]|[eE]|[fF]|1[0-9a-fA-F])|0*([0-8]|1[124-9]|2[0-9]|3[01]));`)

func (p reportParser) parse(event string) (blockedProcessReport, error) {
	const open, end = "<blocked-process-report", "</blocked-process-report>"
	from := strings.Index(event, open)
	to := strings.LastIndex(event, end)
	if from < 0 || to < from {
		return blockedProcessReport{}, errors.New("no blocked process report")
	}
	text := event[from : to+len(end)]
	for _, stack := range []string{"stackFrames", "executionStack"} { // most of the text
		text = withoutElement(text, stack)
	}
	if strings.Contains(text, "&#") {
		text = controlCharacters.ReplaceAllString(text, " ")
	}
	var parsed struct {
		Blocked  reportedProcess `xml:"blocked-process>process"`
		Blocking reportedProcess `xml:"blocking-process>process"`
	}
	if err := xml.Unmarshal([]byte(text), &parsed); err != nil {
		return blockedProcessReport{}, err
	}
	if id, err := strconv.Atoi(parsed.Blocked.Session); err != nil || id <= 0 {
		return blockedProcessReport{}, errors.New("no blocked session")
	}
	for _, process := range []*reportedProcess{&parsed.Blocked, &parsed.Blocking} {
		process.Query = strings.TrimSpace(process.Query)
		for _, s := range []*string{
			&process.Session, &process.Request, &process.Task, &process.Status, &process.WaitResource, &process.LockMode,
			&process.Application, &process.Host, &process.Login, &process.IsolationLevel, &process.Database, &process.Query,
		} {
			*s = p.shared(*s)
		}
	}
	return blockedProcessReport{
		blocked:  parsed.Blocked,
		blocking: parsed.Blocking,
	}, nil
}

func (p reportParser) shared(text string) string {
	if known, ok := p.texts[text]; ok {
		return known
	}
	p.texts[text] = text
	return text
}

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

// fill makes the samples of a gap and closes it.
func (s *reportSource) fill(
	ctx context.Context,
	gap ReportGap,
	read *readReports,
	databases map[int]string,
) (GapFill, error) {
	fill := GapFill{
		Gap: gap.Gap,
	}
	from, to := gap.readFrom(), gap.ServerTo
	stopped := read.stopped && read.to.Before(to)
	if stopped {
		to = read.to
	}
	ahead := gap.To.Sub(gap.ServerTo) // the clock of the Agent
	agentTime := func(t time.Time) time.Time { return earliest(later(t.Add(ahead), gap.From), gap.To) }

	round := max(reportedRound, s.threshold)
	reports := reportsBetween(read.reports, from, to)
	for len(reports) > 0 {
		// SQL Server looks for blocked processes in rounds and reports all of a round within some milliseconds. A
		// round can come a little early.
		end := reports[0].at.Add(round * 9 / 10)
		n := slices.IndexFunc(reports, func(r blockedProcessReport) bool { return !r.at.Before(end) })
		if n < 0 {
			n = len(reports)
		}
		sample, err := newReportSample(ctx, reports[:n], databases)
		if err != nil {
			return GapFill{}, err
		}
		at := reports[n-1].at
		sample.ID = reportSamplePrefix(gap.Gap) + strconv.FormatInt(at.UnixMicro(), 36)
		sample.Time, sample.ServerTime = agentTime(at), at
		sample.Interval = min(round, at.Sub(from))
		sample.Server.Name = s.server.Name
		if !at.Before(s.serverStart) {
			sample.Server.Start = s.server.Start // before that it was another instance
		}
		if stored := gap.sessions[sample.ID]; stored != nil {
			sample.StoredSessions = len(stored)
			sample.Sessions = slices.DeleteFunc(sample.Sessions, func(session sessionhistory.Session) bool {
				return stored[session.ID]
			})
		}
		fill.Samples = append(fill.Samples, sample)
		reports, from = reports[n:], at
	}

	fill.Gap.Samples = gap.stored + len(fill.Samples)
	fill.MinBlock = 2 * s.threshold
	fill.Reason = s.missing(gap)
	switch {
	case fill.Reason != "":
		fill.Result = sessionhistory.GapIncomplete
		if fill.Gap.Samples == 0 && (s.threshold == 0 || s.currentFile == "") {
			fill.Result = sessionhistory.GapNotFilled
		}
	case read.damaged > 0:
		fill.Result, fill.Reason = sessionhistory.GapIncomplete, "some reports could not be read"
	case !stopped:
		fill.Result = sessionhistory.GapComplete
	default:
		fill.Result, fill.Reason = sessionhistory.GapPartial, "there are too many reports to read all"
		fill.FilledTo = agentTime(to)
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
	type task struct{ session, request, id string }
	last := make(map[task]*blockedProcessReport)
	for i := range reports {
		p := &reports[i].blocked
		last[task{p.Session, p.Request, p.Task}] = &reports[i]
	}
	tasks := slices.SortedFunc(maps.Values(last), func(a, b *blockedProcessReport) int {
		return cmp.Or(
			cmp.Compare(b.blocked.WaitTimeMs, a.blocked.WaitTimeMs),
			strings.Compare(a.blocked.Session, b.blocked.Session),
			strings.Compare(a.blocked.Task, b.blocked.Task),
		)
	})

	bySession := make(map[int]*sessionRow)
	for _, report := range tasks {
		id, _ := strconv.Atoi(report.blocked.Session)
		row := bySession[id]
		if row == nil {
			row = report.blocked.row(id, databases)
			row.wait = report.blocked.wait()
			bySession[id] = row
		}
		blocker := sessionBlocker{
			sessionID: unknownBlocker,
			wait:      report.blocked.wait(),
		}
		if id, err := strconv.Atoi(report.blocking.Session); err == nil && id != 0 {
			blocker.sessionID = id
		}
		if !slices.ContainsFunc(row.blockers, func(b sessionBlocker) bool { return b.sessionID == blocker.sessionID }) {
			row.blockers = append(row.blockers, blocker)
		}
	}
	for _, report := range tasks {
		id, _ := strconv.Atoi(report.blocking.Session)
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
	sampled := newSampledSessions(rows, tree)
	sample := ReportSample{
		Sample: sessionhistory.Sample{
			Source:          sessionhistory.SourceReport,
			Sessions:        len(sampled),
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
			sql: p.Query,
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

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
