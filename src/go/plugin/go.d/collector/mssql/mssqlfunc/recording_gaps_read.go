// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"slices"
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

func (r *reportReader) readServer(ctx context.Context) (sampledServer, error) {
	ctx, cancel := context.WithTimeout(ctx, reportReadTimeout)
	defer cancel()
	return readSampledServer(ctx, r.db)
}

func (r *reportReader) readDatabaseNames(ctx context.Context) (map[int]string, error) {
	ctx, cancel := context.WithTimeout(ctx, reportReadTimeout)
	defer cancel()
	return readDatabaseNames(ctx, r.db)
}

// reportSource is the event session and the evidence available about its coverage.
type reportSource struct {
	server sampledServer
	*eventSession
}

// readSource returns the event session, or the reason why there are no reports to read.
func (r *reportReader) readSource(ctx context.Context, server sampledServer) (*reportSource, string, error) {
	switch {
	case server.info.AzureSQLDatabase:
		return nil, "this is not supported on Azure SQL Database", nil
	case server.info.MajorVersion < majorVersion2017 && !server.info.AzureSQLManagedInstance:
		return nil, "it needs SQL Server 2017 or later", nil
	}
	ctx, cancel := context.WithTimeout(ctx, reportReadTimeout)
	defer cancel()
	session, err := readEventSession(ctx, r.db, server.info, r.eventSession, "blocked_process_report")
	switch {
	case err != nil:
		return nil, "", err
	case session == nil:
		return nil, fmt.Sprintf("there is no event session %q", r.eventSession), nil
	case !session.hasEvent:
		return nil, fmt.Sprintf("the event session %q has no event blocked_process_report", r.eventSession), nil
	case session.target.filePath == "":
		return nil, fmt.Sprintf("the event session %q writes no event file", r.eventSession), nil
	}
	return &reportSource{
		server:       server,
		eventSession: session,
	}, "", nil
}

const queryEventFileNames = `
SELECT DISTINCT file_name FROM sys.fn_xe_file_target_read_file(@filePath, NULL, NULL, NULL);
`

// readCoverage finds the oldest file of the event session. SQL Server deletes the oldest file first.
func (r *reportReader) readCoverage(
	ctx context.Context,
	target eventFileTarget,
	currentFileFrom time.Time,
) (time.Time, error) {
	oldest := currentFileFrom
	ctx, cancel := context.WithTimeout(ctx, reportReadTimeout)
	defer cancel()
	err := forEachRow(ctx, r.db, func(rows *sql.Rows) error {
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

// gapReports are the reports of all gaps, in order of time.
type gapReports struct {
	reports []blockedProcessReport
	damaged map[string]bool // by gap
	stopped string          // which read limit was reached
}

func (r *gapReports) applications(yield func(*string) bool) {
	for i := range r.reports {
		report := &r.reports[i]
		if !yield(&report.blocked.Application) || !yield(&report.blocking.Application) {
			return
		}
	}
}

// gapReportsQuery returns the statement that reads the reports of all gaps, and its parameters.
func gapReportsQuery(target eventFileTarget, gaps []ReportGap) (string, []any) {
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
	return query.String(), args
}

func (r *reportReader) readReports(
	ctx context.Context,
	target eventFileTarget,
	gaps []ReportGap,
) (*gapReports, error) {
	query, args := gapReportsQuery(target, gaps)
	read := &gapReports{
		damaged: make(map[string]bool),
	}
	parser := reportParser{
		texts: make(map[string]string),
	}
	var readBytes int
	errFull := errors.New("enough")
	readCtx, cancel := context.WithTimeout(ctx, reportReadTimeout)
	defer cancel()
	err := forEachRow(readCtx, r.db, func(rows *sql.Rows) error {
		var file, event string
		var at time.Time
		if err := rows.Scan(&file, &at, &event); err != nil {
			return err
		}
		if len(event) > r.maxBytes-readBytes {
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
	}, query, args...)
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
