// SPDX-License-Identifier: GPL-3.0-or-later

//go:build integration

package mssqlfunc

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory/sessionhistorytest"
)

// historyLab stores samples of the server as a job does, but whenever the test asks for one.
type historyLab struct {
	lab     *sessionLab
	login   labLogin // with only the documented grant
	sampler *SessionSampler
	stream  *sessionhistory.Recorder
	last    *sessionhistory.Sample
}

func newHistoryLab(t *testing.T, lab *sessionLab) *historyLab {
	t.Helper()
	h := &historyLab{
		lab:   lab,
		login: lab.newLogin(t),
	}
	lab.exec(t, fmt.Sprintf("USE master; GRANT %s TO [%s]", lab.info.serverStatePermission(), h.login.name))
	h.login.db.SetMaxIdleConns(0) // a read that uses the pool twice would connect again
	h.sampler = NewSessionSampler(h.login.db)
	var err error
	h.stream, err = sessionhistorytest.Run(t).Record(t.Context(), "local", sessionhistory.DefaultPolicy())
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		assert.NoError(t, h.stream.Release(ctx))
	})
	return h
}

// sample stores a sample that stands for the time since the last one, but not for more than limit.
func (h *historyLab) sample(t *testing.T, limit time.Duration) *sessionhistory.Sample {
	t.Helper()
	at := time.Now().Truncate(time.Microsecond)
	sample, sessions, err := h.sampler.Read(t.Context())
	require.NoError(t, err)
	sample.ID, sample.Time, sample.Interval = strconv.FormatInt(at.UnixMicro(), 36), at, limit
	if h.last != nil {
		sample.Interval = min(limit, at.Sub(h.last.Time))
	}
	require.NoError(t, h.stream.AddSample(t.Context(), sample, sessions))
	h.last = &sample
	return &sample
}

func (h *historyLab) blockers(t *testing.T, from time.Time) []*blockerLine {
	t.Helper()
	var blockers []*blockerLine
	for _, line := range readBlockerLines(t, &h.stream.Stream, from, time.Now()) {
		if line.head != "" {
			blockers = append(blockers, line)
		}
	}
	return blockers
}

// testBlockedProcessThreshold enables reports for the test and restores both server settings.
func testBlockedProcessThreshold(t *testing.T, lab *sessionLab) {
	t.Helper()
	var advanced, threshold int
	require.NoError(t, lab.admin.QueryRowContext(t.Context(), `
SELECT
  (SELECT CONVERT(int, value_in_use) FROM sys.configurations WHERE name = N'show advanced options'),
  (SELECT CONVERT(int, value_in_use) FROM sys.configurations WHERE name = N'blocked process threshold (s)')`,
	).Scan(&advanced, &threshold))

	set := func(ctx context.Context, name string, value int) error {
		_, err := lab.admin.ExecContext(ctx, `USE master; EXEC sp_configure @name, @value; RECONFIGURE`,
			sql.Named("name", name), sql.Named("value", value))
		return err
	}
	restore := func(name string, value int) {
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			assert.NoError(t, set(ctx, name, value))
		})
	}
	// Cleanup runs in reverse order. The threshold is an advanced option.
	restore("show advanced options", advanced)
	restore("blocked process threshold", threshold)
	require.NoError(t, set(t.Context(), "show advanced options", 1))
	require.NoError(t, set(t.Context(), "blocked process threshold", 5))
}

// Needs a server on which nothing else runs. Changes "blocked process threshold" and leaves an event file of some
// kilobytes in the log folder of the server. Run with MSSQL_DSN of a sysadmin login and
// go test -tags=integration -run TestIntegration_BlockingHistory.
func TestIntegration_BlockingHistory(t *testing.T) {
	lab := newSessionLab(t)
	h := newHistoryLab(t, lab)

	t.Run("a client that times out and retries", func(t *testing.T) {
		lab.requireNothingOpen(t)
		h.sample(t, time.Second) // the first one can take seconds, because SQL Server compiles the statements
		start := time.Now()
		h.last = nil
		root, client := lab.open(t, "root"), lab.open(t, "client")
		root.exec("BEGIN TRAN; UPDATE dbo.t SET v = 1 WHERE id = 1")
		ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			for ctx.Err() == nil {
				try, cancel := context.WithTimeout(ctx, 3*time.Second)
				_, _ = client.db.ExecContext(try, "UPDATE dbo.t SET v = 2 WHERE id = 1")
				cancel()
			}
		}()
		time.Sleep(500 * time.Millisecond)
		for ctx.Err() == nil {
			h.sample(t, 2*time.Second)
			time.Sleep(time.Second)
		}
		<-done
		root.exec("ROLLBACK")

		blockers := h.blockers(t, start)
		require.Len(t, blockers, 1)
		got := blockers[0]
		assert.Equal(t, fmt.Sprintf("Session %d", root.id), got.name)
		assert.Equal(t, "root", got.session.Application)
		assert.Equal(t, 1, got.blockedSessions)
		// Between two tries nothing is blocked for some milliseconds, and a sample can hit that.
		assert.InDelta(t, 12, got.blockingTime.Seconds(), 3)
		// One try waits for 3 seconds, two would be 6. A busy server ends a try a little later.
		assert.Less(t, got.longestWait, 5*time.Second, "every wait of the client is short")
	})

	t.Run("a gap filled from reports", func(t *testing.T) {
		if lab.info.MajorVersion < 14 {
			t.Skip("reading blocked process reports needs SQL Server 2017 or later")
		}
		lab.requireNothingOpen(t)
		h.last = nil
		testBlockedProcessThreshold(t, lab)
		eventSession := lab.newEventSession(t, `ADD EVENT sqlserver.blocked_process_report
ADD TARGET package0.event_file (SET filename = N'%[1]s', max_file_size = (5), max_rollover_files = (2))
WITH (MAX_DISPATCH_LATENCY = 1 SECONDS)`)
		filler := NewGapFiller(h.login.db, eventSession)
		gapOf := func(from, to *sessionhistory.Sample) sessionhistory.Gap {
			return sessionhistory.Gap{
				Time:       to.Time,
				From:       from.Time,
				To:         to.Time,
				Server:     to.Server,
				ServerFrom: from.ServerTime,
				ServerTo:   to.ServerTime,
				Result:     sessionhistory.GapOpen,
				Threshold:  to.Threshold,
			}
		}

		before := h.sample(t, time.Second)
		fills, err := filler.Fill(t.Context(), openReportGaps(gapOf(before, before)))
		require.NoError(t, err)
		assert.Equal(t, sessionhistory.GapNotFilled, fills[0].Result)
		assert.Equal(t, "the event session does not run", fills[0].Reason)

		lab.exec(t, fmt.Sprintf("USE master; ALTER EVENT SESSION [%s] ON SERVER STATE = START", eventSession))
		t.Run("a wait that ends before the first recovered sample", func(t *testing.T) {
			reader := reportReader{
				db:           h.login.db,
				eventSession: eventSession,
				maxBytes:     reportReadMaxBytes,
			}
			server, err := reader.readServer(t.Context())
			require.NoError(t, err)
			source, reason, err := reader.readSource(t.Context(), server)
			require.NoError(t, err)
			require.Empty(t, reason)
			first := h.sample(t, time.Second)
			time.Sleep(26 * time.Second) // long enough to make a gap before the wait starts
			root, waiter := lab.open(t, "short root"), lab.open(t, "short waiter")
			root.exec("BEGIN TRAN; UPDATE dbo.t SET v = 1 WHERE id = 3")
			waiter.start("UPDATE dbo.t SET v = 2 WHERE id = 3")
			lab.waitBlocked(t, waiter)
			// End the block as soon as its report is visible. Neither live sample can reveal the blocker.
			require.Eventually(t, func() bool {
				read, err := reader.readReports(t.Context(), source.target, []ReportGap{{Gap: sessionhistory.Gap{
					ServerFrom: first.ServerTime,
					ServerTo:   first.ServerTime.Add(time.Since(first.Time)),
				}}})
				return err == nil && len(read.reports) > 0
			}, 30*time.Second, 250*time.Millisecond)
			root.exec("ROLLBACK")
			lab.eventually(
				t,
				"SELECT COUNT(*) FROM sys.dm_exec_sessions WHERE session_id = @id AND status = 'sleeping'",
				waiter,
			)
			recovered := h.sample(t, 10*time.Second)
			require.Zero(t, first.BlockedSessions)
			require.Zero(t, recovered.BlockedSessions)
			fills, err := filler.Fill(t.Context(), openReportGaps(gapOf(first, recovered)))
			require.NoError(t, err)
			require.Len(t, fills, 1)
			require.NotEmpty(t, fills[0].Samples)
			last := fills[0].Samples[len(fills[0].Samples)-1]
			require.NotEmpty(t, last.Sessions)
			assert.Equal(t, root.id, last.Sessions[0].ID)
			assert.True(t, last.Sessions[0].Idle())
			assert.Equal(t, 1, last.Sessions[0].OpenTransactions)
			assert.Zero(t, last.Sessions[0].TransactionStart, "a report does not have it")
			assert.True(t, last.ServerTime.After(recovered.ServerTime.Add(-10*time.Second)))
		})

		root, middle, leaf := lab.open(t, "root"), lab.open(t, "middle"), lab.open(t, "leaf")
		root.exec("BEGIN TRAN; UPDATE dbo.t SET v = 1 WHERE id = 1 /* idle root */")
		middle.exec("BEGIN TRAN; UPDATE dbo.t SET v = 1 WHERE id = 2")
		middle.start("UPDATE dbo.t SET v = 2 WHERE id = 1")
		lab.waitBlocked(t, middle)
		leaf.start("UPDATE dbo.t SET v = 3 WHERE id = 2 /* < & \x01 é */")
		lab.waitBlocked(t, leaf)

		before = h.sample(t, time.Second)
		time.Sleep(40 * time.Second) // duration of the outage, independent of event dispatch
		after := h.sample(t, 10*time.Second)
		root.exec("ROLLBACK")
		gap := gapOf(before, after)

		// A successful read of the files alone does not prove that reports have arrived.
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		var fill GapFill
		for {
			connections := h.login.db.Stats().MaxIdleClosed
			fills, err = filler.Fill(ctx, openReportGaps(gap))
			require.NoError(t, err)
			require.Len(t, fills, 1)
			assert.Equal(t, connections+1, h.login.db.Stats().MaxIdleClosed, "one connection for all reads")
			fill = fills[0]
			if len(fill.Samples) >= 3 {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatalf("only %d rounds of reports arrived: %s", len(fill.Samples), fill.Reason)
			case <-time.After(time.Second):
			}
		}
		assert.Equal(t, sessionhistory.GapComplete, fill.Result, fill.Reason)
		assert.Equal(t, 10*time.Second, fill.MinWait)
		require.InDelta(t, 4, len(fill.Samples), 1)
		last := fill.Samples[len(fill.Samples)-1]
		require.Len(t, last.Sessions, 3)
		assert.Equal(t, []int{3, 2}, []int{last.Sample.Sessions, last.BlockedSessions})
		assert.Equal(t, before.Server, last.Server, "the samples of the Agent name the same instance")
		top, second, third := last.Sessions[0], last.Sessions[1], last.Sessions[2]
		assert.Equal(t, []int{root.id, middle.id, leaf.id}, []int{top.ID, second.ID, third.ID})
		assert.Equal(t, sessionhistory.HeadSession, top.Head)
		assert.Equal(t, 2, top.BlockedSessions)
		assert.Greater(t, top.LongestWait, 10*time.Second)
		assert.Equal(t, "root", top.Application)
		assert.Equal(t, lab.login, top.Login)
		assert.Equal(t, lab.database, top.Database)
		assert.Contains(t, top.Query, "/* idle root */")
		assert.Equal(t, "Lock", third.WaitCategory)
		assert.Equal(t, "LCK_M_X", third.WaitType)
		assert.Equal(t, middle.spid(), third.BlockedBy)
		assert.Contains(t, third.Query, "/* < &")
		assert.Contains(t, third.Query, "é */")

		lab.exec(t, fmt.Sprintf(`USE master;
ALTER EVENT SESSION [%[1]s] ON SERVER DROP EVENT sqlserver.blocked_process_report;
ALTER EVENT SESSION [%[1]s] ON SERVER ADD EVENT sqlserver.blocked_process_report (WHERE duration > 1000)`, eventSession))
		filtered, err := filler.Fill(t.Context(), openReportGaps(gap))
		require.NoError(t, err)
		assert.Equal(t, sessionhistory.GapIncomplete, filtered[0].Result)
		assert.Equal(t, "the event session has a filter for the reports", filtered[0].Reason)

		require.NoError(t, h.stream.Flush(t.Context()))
		require.NoError(t, IdentifyBlockers([]GapFill{fill}, h.stream.Heads(t.Context(), gap.From)))
		top = fill.Samples[len(fill.Samples)-1].Sessions[0]
		assert.False(t, top.LoginTime.IsZero(), "from the samples around the gap")
		assert.Equal(t, []string{sessionhistory.RootBlockerSelf, top.BlockerID(), top.BlockerID()}, []string{
			last.Sessions[0].RootBlocker, last.Sessions[1].RootBlocker, last.Sessions[2].RootBlocker,
		})
		for _, sample := range fill.Samples {
			require.NoError(t, h.stream.AddSample(t.Context(), sample.Sample, sample.Sessions))
		}
		require.NoError(t, h.stream.AddGap(t.Context(), fill.Gap))
		blockers := h.blockers(t, before.Time)
		require.Len(t, blockers, 1, "samples and reports are about the same session")
		assert.Equal(t, "samples and SQL Server reports", blockers[0].source())
		assert.Contains(t, blockers[0].notes(), "Idle when last seen, transaction open for ")
		assert.InDelta(t, after.Time.Sub(before.Time).Seconds(), blockers[0].blockingTime.Seconds(), 10, "counted once")
	})
}
