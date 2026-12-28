// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"database/sql/driver"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAgentJobNames(t *testing.T) {
	const (
		invoices = "SQLAgent - TSQL JobStep (Job 0xE135438585932E4D874044E0DC12268B : Step 1)"
		reports  = "SQLAgent - TSQL JobStep (Job 0x2E79EBCC051FC344879DE5F0B2DC1EB2 : Step 12)"
		deleted  = "SQLAgent - TSQL JobStep (Job 0xD41E8F58D2BDD14EB57F84396183D441 : Step 1)"
	)
	jobs := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"id", "name"}).
			AddRow("0xE135438585932E4D874044E0DC12268B", "Archive old invoices").
			AddRow("0x2E79EBCC051FC344879DE5F0B2DC1EB2", "Rebuild \"sales\" report ")
	}
	const query = "FROM msdb.dbo.sysjobs"

	for name, test := range map[string]struct {
		prepare func(sqlmock.Sqlmock)
		reads   [][]string
		want    [][]string
	}{
		"no job": {
			reads: [][]string{{"shop", "", "SQLAgent - Job Manager"}},
			want:  [][]string{{"shop", "", "SQLAgent - Job Manager"}},
		},
		"one query for all jobs, and another one for a new job": {
			prepare: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(query).WillReturnRows(jobs())
				mock.ExpectQuery(query).WillReturnRows(jobs())
			},
			reads: [][]string{{invoices, "shop", invoices}, {invoices}, {reports, deleted}},
			want: [][]string{
				{`SQLAgent - Job "Archive old invoices", step 1`, "shop", `SQLAgent - Job "Archive old invoices", step 1`},
				{`SQLAgent - Job "Archive old invoices", step 1`},
				{`SQLAgent - Job "Rebuild "sales" report", step 12`, deleted},
			},
		},
		"the login gets the right later": {
			prepare: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(query).WillReturnRows(sqlmock.NewRows(nil))
				mock.ExpectQuery(query).WillReturnRows(jobs())
			},
			reads: [][]string{{invoices}, {invoices}},
			want:  [][]string{{invoices}, {`SQLAgent - Job "Archive old invoices", step 1`}},
		},
		"a server that does not answer is asked again only for a new job": {
			prepare: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(query).WillReturnError(context.DeadlineExceeded)
				mock.ExpectQuery(query).WillReturnRows(jobs())
			},
			reads: [][]string{{invoices}, {invoices}, {reports}, {invoices}},
			want: [][]string{
				{invoices},
				{invoices},
				{`SQLAgent - Job "Rebuild "sales" report", step 12`},
				{`SQLAgent - Job "Archive old invoices", step 1`},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			db, mock := newMockDB(t)
			if test.prepare != nil {
				test.prepare(mock)
			}
			names := make(agentJobNames)
			var got [][]string
			for _, applications := range test.reads {
				applications = slices.Clone(applications)
				names.apply(t.Context(), db, func(yield func(*string) bool) {
					for i := range applications {
						if !yield(&applications[i]) {
							return
						}
					}
				})
				got = append(got, applications)
			}
			assert.Equal(t, test.want, got)
		})
	}
}

// The driver closes a connection whose read reached its time limit. So the names must be the last read, and what the
// other reads returned must stay.
func TestAgentJobNames_AreReadLast(t *testing.T) {
	const (
		id   = "SQLAgent - TSQL JobStep (Job 0xE135438585932E4D874044E0DC12268B : Step 1)"
		name = `SQLAgent - Job "Archive old invoices", step 1`
	)
	history := func(t *testing.T, sessions []sessionhistory.Session) []string {
		require.Len(t, sessions, 2)
		require.NotNil(t, sessions[1].Root)
		return []string{sessions[0].Application, sessions[1].Root.Application}
	}
	blocked := sessionFixture{
		requests: [][]driver.Value{fixtureRequest{
			id: 52, status: "suspended", command: "UPDATE", blockedBy: 51, waitType: "LCK_M_X", waitMs: 5000,
		}.values()},
		sessions: [][]driver.Value{fixtureSession(51, true, id, 1), fixtureSession(52, true, "shop", 1)},
	}

	readers := map[string]func(t *testing.T, expectNames func(sqlmock.Sqlmock)) []string{
		"Session History, samples": func(t *testing.T, expectNames func(sqlmock.Sqlmock)) []string {
			db, mock := newMockDB(t)
			expectSampledServer(mock, 1, 0)
			mock.ExpectQuery("dm_exec_requests").WillReturnRows(rowsOf(25, blocked.requests))
			mock.ExpectQuery("dm_tran_session_transactions").WillReturnRows(rowsOf(4, nil))
			mock.ExpectQuery("dm_exec_sessions").WillReturnRows(rowsOf(15, blocked.sessions))
			expectSampledDetails(mock)
			expectNames(mock)
			_, sessions, err := NewSessionSampler(db).Read(t.Context())
			require.NoError(t, err)
			return history(t, sessions)
		},
		"Session History, reports of SQL Server": func(t *testing.T, expectNames func(sqlmock.Sqlmock)) []string {
			server := defaultReportServer()
			server.files = []float64{-4000, -500}
			server.reports = []serverReport{waits(-450, 52, 51, 12)}
			server.reports[0].xml = strings.ReplaceAll(server.reports[0].xml, "app51", id)
			server.jobNames = expectNames
			var fills []GapFill
			synctest.Test(t, func(t *testing.T) {
				var err error
				fills, _, err = server.fill(t, openReportGaps(testGap(time.Now(), -1000, -400)), reportReadMaxBytes)
				require.NoError(t, err)
			})
			require.Len(t, fills, 1)
			assert.Equal(t, sessionhistory.GapComplete, fills[0].Result, fills[0].Reason)
			require.Len(t, fills[0].Samples, 1)
			return history(t, fills[0].Samples[0].Sessions)
		},
		"Running Queries": func(t *testing.T, expectNames func(sqlmock.Sqlmock)) []string {
			db, mock := newMockDB(t)
			blocked.expect(mock)
			expectSampledDetails(mock)
			expectNames(mock)
			response := callRunningQueries(t.Context(), &testDeps{db: db}, RunningQueriesConfig{}, "")
			require.Equal(t, 200, response.Status, response.Message)
			rows := rowsByColumn(t, response)
			require.Len(t, rows, 2)
			var applications []string
			for _, row := range rows {
				if row["Session"] == 51 {
					applications = append(applications, row["Application"].(string))
				}
			}
			return applications
		},
	}
	for reader, read := range readers {
		t.Run(reader, func(t *testing.T) {
			got := read(t, func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery("sysjobs").WillReturnRows(
					sqlmock.NewRows([]string{"id", "name"}).AddRow("0xE135438585932E4D874044E0DC12268B", "Archive old invoices"),
				)
			})
			for _, application := range got {
				assert.Equal(t, name, application)
			}
			assert.NotEmpty(t, got)
		})
		t.Run(reader+", no answer in time", func(t *testing.T) {
			got := read(t, func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery("sysjobs").WillReturnError(context.DeadlineExceeded)
			})
			for _, application := range got {
				assert.Equal(t, id, application)
			}
			assert.NotEmpty(t, got)
		})
	}
}
