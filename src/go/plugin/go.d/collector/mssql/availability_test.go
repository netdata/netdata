// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/netdataapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartemit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

// Read back the emitted SET lines. Every chart must have one update at the poll's sample time.
func chartSamples(t *testing.T, plan chartengine.Plan, sec int64) map[string]string {
	t.Helper()
	var buf bytes.Buffer
	env := chartemit.EmitEnv{TypeID: "test", UpdateEvery: 10, CollectedAt: netdataapi.NewSampleTime(time.Unix(sec, 123456000))}
	require.NoError(t, chartemit.ApplyPlan(netdataapi.New(&buf), plan, env))
	require.NotContains(t, buf.String(), metrix.MeasureSetFieldLabel)
	frames := map[string]string{}
	for _, section := range strings.Split(buf.String(), "BEGIN 'test.mssql_")[1:] {
		id, values, ok := strings.Cut(section, "'\n")
		require.True(t, ok)
		data, _, ok := strings.Cut(values, fmt.Sprintf("END %d 123456 1\n", sec))
		require.True(t, ok, id)
		require.NotContains(t, frames, id)
		frames[id] = data
	}
	return frames
}

func TestCollector_OptionalQuerySamples(t *testing.T) {
	c, m := mockCollector(t)
	expectHadrEnabled(m, 0)
	engine := collecttest.NewChartEngine(t, c)
	for i, sec := range []int64{100, 110, 120, 130, 165, 175} {
		expectRequired(m)
		available := i == 1 || i == 5
		if available {
			expectOptional(m)
		} else {
			if i == 3 {
				m.ExpectQuery(queryActiveSessions).WillReturnRows(activeSessionRows())
			} else {
				m.ExpectQuery(queryActiveSessions).WillReturnError(errors.New("absent"))
			}
			for _, q := range []string{querySchedulers, queryTempdbSpace, queryBackupAccess} {
				m.ExpectQuery(q).WillReturnError(errors.New("absent"))
			}
		}
		expectJobInventory(m).WillReturnRows(jobRows())
		expectReplication(m)
		expectLocks(m)
		frames := chartSamples(t, collecttest.CollectPlan(t, c, engine), sec)
		require.NotEmpty(t, frames["user_connections"])
		require.Equal(t, available, frames["cpu_usage"] != "")
		switch {
		case i == 0:
			for _, id := range []string{"worker_threads", "worker_thread_utilization", "tasks_waiting", "active_sessions", "tempdb_space"} {
				require.NotContains(t, frames, id)
			}
		case available:
			require.Contains(t, frames["worker_threads"], "SET 'active' = 95\n")
		default:
			require.Equal(t, "SET 'active' = \n", frames["worker_threads"])
			require.Equal(t, "SET 'used' = \n", frames["worker_thread_utilization"])
			require.Equal(t, "SET 'cpu' = \nSET 'worker_thread' = \n", frames["tasks_waiting"])
			require.Equal(t, 5, strings.Count(frames["tempdb_space"], " = \n"))
			ending := " = \n"
			if i == 3 {
				ending = " = 0\n"
			}
			require.Equal(t, len(activities), strings.Count(frames["active_sessions"], ending))
		}
	}
}

func TestCollector_WorkerCountsAdmitUnavailableUtilization(t *testing.T) {
	c, m := mockCollector(t)
	e := collecttest.NewChartEngine(t, c)
	for i, limit := range []int{0, -1, 576} {
		if limit < 0 {
			m.ExpectQuery(querySchedulers).WillReturnError(errors.New("scheduler unavailable"))
		} else {
			m.ExpectQuery(querySchedulers).WillReturnRows(schedulerRows().AddRow(100, 200, 1, 1, 2, 95, limit, serverStart))
		}
		require.NoError(t, runCycle(t, c, t.Context(), func(ctx context.Context) error {
			c.metrics.instance.userConnections.Observe(5)
			err := c.collectSchedulers(ctx)
			if limit >= 0 {
				return err
			}
			require.Error(t, err)
			return nil
		}))
		plan, err := e.PreparePlan(c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
		require.NoError(t, err)
		frames := chartSamples(t, plan.Plan(), 100+int64(i)*10)
		require.NoError(t, plan.Commit())
		if limit > 0 {
			require.Contains(t, frames["worker_thread_utilization"], "SET 'used' = 16")
		} else {
			require.Equal(t, "SET 'used' = \n", frames["worker_thread_utilization"])
		}
	}
}

const (
	fullAge = "SET 'full' = 3600\n"
	fullGap = "SET 'full' = \n"
)

type backupPoll struct {
	online                                          []string
	offline                                         []string
	measured                                        []string
	failure                                         error
	slow                                            bool // the query takes longer than the timeout
	backoff, restart, reject, allAges, statusFailed bool
}

// Exercise the session, database status and backup reads, including their separate
// lifetimes across restarts. A rejected plan still follows a successful store commit.
func backupSamples(t *testing.T, limit int) func(backupPoll) map[string]string {
	t.Helper()
	c, m := mockCollector(t)
	e, err := chartengine.New(chartengine.WithEnginePolicy(chartengine.EnginePolicy{MaxOutputSeriesPerContext: &limit}))
	require.NoError(t, err)
	require.NoError(t, e.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
	start := serverStart
	return func(p backupPoll) map[string]string {
		t.Helper()
		if p.restart {
			start = start.Add(time.Hour)
		}
		m.ExpectQuery(querySessions).WillReturnRows(sessionRows().AddRow(start, 15, 26, "16.0", 3))
		if p.statusFailed {
			m.ExpectQuery(queryDatabaseStatus).WillReturnError(errors.New("status unavailable"))
		} else {
			status := databaseStatusRows()
			for i, name := range p.online {
				status.AddRow(5+i, name, 0, false)
			}
			for i, name := range p.offline {
				status.AddRow(5+len(p.online)+i, name, 6, false)
			}
			m.ExpectQuery(queryDatabaseStatus).WillReturnRows(status)
			switch {
			case p.backoff: // No backup query during the retry delay.
			case p.failure != nil:
				expectBackupAccess(m, 1)
				m.ExpectQuery(queryBackups).WillReturnError(p.failure)
			case p.slow:
				expectBackupAccess(m, 1)
				m.ExpectQuery(queryBackups).WillDelayFor(time.Minute).WillReturnRows(backupRows())
			default:
				c.backups.retryAt = time.Time{}
				rows := backupRows()
				for _, name := range p.measured {
					id := 5
					if name == "peer" {
						id = 6
					}
					var diff any
					if p.allAges {
						diff = backupNowUTC.Add(-time.Minute)
					}
					rows.AddRow(id, name, name, appCreated, p.allAges, backupNowLocal, backupNowUTC, 7, backupNowUTC.Add(-time.Hour), diff, nil)
				}
				expectBackups(m, 0, rows)
			}
		}
		err := runCycle(t, c, t.Context(), func(ctx context.Context) error {
			if err := c.collectSessions(ctx); err != nil {
				return err
			}
			if _, err := c.collectDatabaseStatus(ctx); err != nil {
				return err
			}
			c.collectBackups(ctx)
			return nil
		})
		require.NoError(t, m.ExpectationsWereMet())
		if p.statusFailed {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
		if p.slow {
			require.True(t, c.backups.retryAt.After(time.Now().Add(59*time.Minute)))
		}
		reader := c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten())
		plan, err := e.PreparePlan(reader)
		require.NoError(t, err)
		defer plan.Abort()
		frames := chartSamples(t, plan.Plan(), 1700000000+10*int64(reader.CollectMeta().LastSuccessSeq))
		if !p.reject {
			require.NoError(t, plan.Commit())
		}
		if p.statusFailed {
			require.Empty(t, frames)
		}
		got := map[string]string{}
		for id, body := range frames {
			if name, ok := strings.CutPrefix(id, "database_time_without_backup_"); ok {
				got[name] = body
			}
		}
		return got
	}
}

func TestCollector_BackupExclusions(t *testing.T) {
	poll := backupSamples(t, 0)
	both := []string{"app", "peer"}
	available := backupPoll{online: both, measured: both}
	excluded := backupPoll{online: both, measured: []string{"peer"}}
	failed := backupPoll{online: both, failure: errors.New("locked")}
	require.Empty(t, poll(failed))
	require.Equal(t, map[string]string{"app": fullAge, "peer": fullAge}, poll(available))
	// A database joining an availability group remains online but leaves the backup query.
	for i := range 100 {
		want := map[string]string{"peer": fullAge}
		if i < 2 {
			want["app"] = fullGap
		}
		require.Equal(t, want, poll(excluded), "miss %d", i+1)
	}
	require.Equal(t, map[string]string{"peer": fullGap}, poll(failed))
	require.Equal(t, fullAge, poll(available)["app"])
	require.Equal(t, fullGap, poll(excluded)["app"])
	require.Equal(t, fullAge, poll(available)["app"])
	// An online row during a query outage resets consecutive absences.
	for _, p := range []backupPoll{excluded, excluded, failed, excluded, excluded} {
		require.Equal(t, fullGap, poll(p)["app"])
	}
	require.Empty(t, poll(backupPoll{statusFailed: true}))
	require.NotContains(t, poll(excluded), "app")
}

func TestCollector_BackupAbsence(t *testing.T) {
	app := []string{"app"}
	failed := errors.New("locked")
	for name, p := range map[string]backupPoll{
		"hidden from both reads": {},
		"hidden during outage":   {failure: failed},
		"offline during outage":  {offline: app, failure: failed},
		"offline":                {offline: app},
	} {
		t.Run(name, func(t *testing.T) {
			poll := backupSamples(t, 0)
			available := backupPoll{online: app, measured: app}
			require.Equal(t, fullAge, poll(available)["app"])
			require.Equal(t, fullGap, poll(p)["app"])
			require.Empty(t, poll(backupPoll{statusFailed: true}))
			require.Equal(t, fullGap, poll(p)["app"])
			require.Empty(t, poll(p))
			require.Equal(t, fullAge, poll(available)["app"])
		})
	}
}

func TestCollector_BackupBackoffAndRejectedPlan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		poll := backupSamples(t, 0)
		both := []string{"app", "peer"}
		require.Equal(t, fullAge, poll(backupPoll{online: both, measured: both, reject: true})["app"])
		require.Equal(t, map[string]string{"app": fullGap, "peer": fullGap}, poll(backupPoll{online: both, slow: true}))
		app := []string{"app"}
		for i := range 359 {
			want := map[string]string{"app": fullGap}
			if i < 2 {
				want["peer"] = fullGap
			}
			require.Equal(t, want, poll(backupPoll{online: app, backoff: true}), "retry poll %d", i+1)
		}
		require.Equal(t, map[string]string{"app": fullAge}, poll(backupPoll{online: app, measured: app}))
	})
}

func TestCollector_BackupDimensionsAcrossRestart(t *testing.T) {
	poll := backupSamples(t, 0)
	app := []string{"app"}
	unavailable := "SET 'differential' = \nSET 'log' = \n"
	failed := errors.New("locked")
	require.Equal(t, fullAge+"SET 'differential' = 60\nSET 'log' = 864000\n", poll(backupPoll{online: app, measured: app, allAges: true})["app"])
	require.Equal(t, fullGap+unavailable, poll(backupPoll{online: app, restart: true, failure: failed})["app"])
	require.Equal(t, fullAge+unavailable, poll(backupPoll{online: app, measured: app})["app"])
	require.Equal(t, fullGap+unavailable, poll(backupPoll{online: app, failure: failed})["app"])
}

func TestCollector_BackupLabelIdentity(t *testing.T) {
	poll := backupSamples(t, 0)
	require.Equal(t, fullAge, poll(backupPoll{online: []string{"app"}, measured: []string{" app "}})["app"])
	for _, name := range []string{"app", "app", "app", " app ", " app ", " app "} {
		require.Equal(t, map[string]string{"app": fullGap}, poll(backupPoll{online: []string{name}, failure: errors.New("locked")}))
	}
	renamed := []string{"renamed"}
	require.Equal(t, map[string]string{"app": fullGap, "renamed": fullAge}, poll(backupPoll{online: renamed, measured: renamed}))
}

func TestCollector_BackupChurnAndContextLimit(t *testing.T) {
	poll := backupSamples(t, 0)
	for i := range 64 {
		name := fmt.Sprintf("db%d", i)
		db := []string{name}
		got := poll(backupPoll{online: db, measured: db})
		require.Len(t, got, min(i+1, 3))
		require.Equal(t, fullAge, got[name])
	}
	// A gap consumes the same context budget as a reading until the old row retires.
	limited := backupSamples(t, 1)
	app, peer := []string{"app"}, []string{"peer"}
	require.Equal(t, map[string]string{"app": fullAge}, limited(backupPoll{online: app, measured: app}))
	next := backupPoll{online: []string{"app", "peer"}, measured: peer}
	require.Empty(t, limited(next))
	require.Empty(t, limited(next))
	require.Equal(t, map[string]string{"peer": fullAge}, limited(next))
}
