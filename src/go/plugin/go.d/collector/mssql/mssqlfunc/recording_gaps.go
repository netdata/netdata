// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
)

// SQL Server can write a blocked process report for every session that waits for a lock longer than its setting
// "blocked process threshold", and again after every further threshold. An Extended Events session of the operator
// keeps them in files. They fill the gaps of the session history.

const reportSettleTime = 10 * time.Second // after the gap and the event session's dispatch latency

// GapFiller fills gaps of the session history with blocked process reports.
type GapFiller struct {
	db           *sql.DB
	eventSession string
	maxBytes     int // of XML accepted per read
}

func NewGapFiller(db *sql.DB, eventSession string) *GapFiller {
	return &GapFiller{
		db:           db,
		eventSession: eventSession,
		maxBytes:     reportReadMaxBytes,
	}
}

// GapReadError identifies the gaps that consumed an attempt. A bounded
// batch can leave later gaps queued while the oldest is retried alone.
type GapReadError struct {
	Gaps []ReportGap
	Err  error
}

func (e *GapReadError) Error() string { return e.Err.Error() }
func (e *GapReadError) Unwrap() error { return e.Err }

// Fill reads the reports for gaps, which are in order of time. It waits until SQL Server has written the events of
// the last one to its files. Store any returned fills even on error. A GapReadError identifies which
// of the remaining gaps need to back off. Other gaps are immediately eligible for another batch.
func (f *GapFiller) Fill(ctx context.Context, gaps []ReportGap) ([]GapFill, error) {
	// One connection for all reads: a new one can reach another server.
	conn, err := f.db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("connecting: %w", err)
	}
	defer func() { _ = conn.Close() }()
	reader := reportReader{
		db:           conn,
		eventSession: f.eventSession,
		maxBytes:     f.maxBytes,
	}

	gaps = gaps[:min(len(gaps), ReportReadMaxGaps)]
	server, err := reader.readServer(ctx)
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

	failed := func(err error) ([]GapFill, error) {
		return fills, &GapReadError{
			Gaps: readable,
			Err:  err,
		}
	}
	notFilled := func(reason string) []GapFill {
		for _, gap := range readable {
			fills = append(fills, gap.NotFilled(reason))
		}
		return fills
	}

	source, reason, err := reader.readSource(ctx, server)
	if err != nil {
		return failed(fmt.Errorf("reading the event session: %w", err))
	}
	if reason != "" {
		return notFilled(reason), nil
	}
	written := readable[len(readable)-1].ServerTo.Add(source.latency + reportSettleTime)
	if wait := written.Sub(server.now); wait > 0 && source.currentFile != "" {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
	read, err := reader.readReports(ctx, source.target, readable)
	if err != nil {
		return failed(fmt.Errorf("reading the event files: %w", err))
	}
	if read.stopped != "" && len(readable) > 1 {
		// The rows arrive in no guaranteed order. Give the first gap its own
		// budget and leave the other gaps open for a later fill.
		readable = readable[:1]
		read, err = reader.readReports(ctx, source.target, readable)
		if err != nil {
			return failed(fmt.Errorf("reading the event files for the oldest gap: %w", err))
		}
	}

	// Recheck after the read. SQL Server can drop events and delete the oldest file at any time.
	initial := source
	source, reason, err = reader.readSource(ctx, server)
	if err != nil {
		return failed(fmt.Errorf("reading the event session again: %w", err))
	}
	if reason != "" {
		return notFilled(reason), nil
	}
	if initial.target != source.target {
		return notFilled("the event file target changed during the read"), nil
	}
	names, err := reader.readDatabaseNames(ctx)
	if err != nil {
		return failed(fmt.Errorf("reading database names: %w", err))
	}
	for _, gap := range readable {
		fill, err := source.fill(ctx, gap, read, names)
		if err != nil {
			return nil, err
		}
		// A later snapshot cannot disprove loss already observed, for
		// example when a predicate is removed during the read.
		if fill.Result == sessionhistory.GapComplete {
			if reason := initial.missing(gap); reason != "" {
				fill.Result, fill.Reason = sessionhistory.GapIncomplete, reason
			}
		}
		fills = append(fills, fill)
	}

	if err := reader.checkCoverage(ctx, source, fills); err != nil {
		return nil, err
	}
	agentJobNames(nil).apply(ctx, conn, func(yield func(*string) bool) {
		for i := range fills {
			if !fills[i].applications(yield) {
				return
			}
		}
	})
	return fills, nil
}

// checkCoverage marks fills as incomplete when the event files do not go back to the start of their gap. The name of the
// current file is known, so only a gap that began before it needs another read.
func (r *reportReader) checkCoverage(ctx context.Context, source *reportSource, fills []GapFill) error {
	currentFileFrom := eventFileCreated(source.currentFile)
	needsCoverage := func(fill GapFill) bool {
		return fill.Result == sessionhistory.GapComplete && currentFileFrom.After(fill.ServerFrom)
	}
	if !slices.ContainsFunc(fills, needsCoverage) {
		return nil
	}
	filesFrom, err := r.readCoverage(ctx, source.target, currentFileFrom)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	for i := range fills {
		fill := &fills[i]
		if !needsCoverage(*fill) {
			continue
		}
		switch {
		case err != nil:
			fill.Result = sessionhistory.GapIncomplete
			fill.Reason = "the coverage of the event files could not be verified"
		case filesFrom.After(fill.ServerFrom):
			fill.Result = sessionhistory.GapIncomplete
			fill.Reason = "the event files go back only to " + filesFrom.Format(time.DateTime) + " UTC"
		}
	}
	return nil
}
