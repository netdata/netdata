// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"database/sql/driver"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory/sessionhistorytest"
)

// reportXML is an event as SQL Server writes it. The parts are attributes and the query of each side.
func reportXML(blocked, blockedQuery, blocking, blockingQuery string) string {
	return `<event name="blocked_process_report" package="sqlserver" timestamp="2026-12-22T20:03:29.327Z">` +
		`<data name="duration"><value>47626000</value></data><data name="blocked_process"><value>` +
		`<blocked-process-report monitorLoop="67">
 <blocked-process>
  <process id="processa18758ca8" ` + blocked + `>
   <stackFrames>
      <frame id="00" address="0x3FFFABD9EAFF" module="sqlpal" rva="0x39EAFF" />
   </stackFrames>
   <executionStack>
    <frame line="1" stmtstart="38" sqlhandle="0x02000000"/>
   </executionStack>
   <inputbuf>
` + blockedQuery + `   </inputbuf>
  </process>
 </blocked-process>
 <blocking-process>
  <process ` + blocking + `>
   <executionStack/>
   <inputbuf>
` + blockingQuery + `   </inputbuf>
  </process>
 </blocking-process>
</blocked-process-report></value></data></event>`
}

func TestReportParser(t *testing.T) {
	tests := map[string]struct {
		event   string
		want    blockedProcessReport
		wantErr bool
	}{
		"a waiter and an idle blocker": {
			event: reportXML(
				`waitresource="KEY: 5:72057594045726720 (8194443284a0)" waittime="47626" lockMode="RangeS-U" status="suspended" `+
					`spid="140" sbid="1" ecid="2" trancount="2" clientapp="shop &amp; cart" hostname="web" loginname="app" `+
					`isolationlevel="serializable (4)" xactid="105742" currentdb="5" currentdbname="orders"`,
				"UPDATE t SET v = &apos;a&#x01;b&#10;c&apos; WHERE id &lt; 2",
				`status="sleeping" spid="90" sbid="0" ecid="0" trancount="1" clientapp="report" hostname="ws" `+
					`loginname="jobs" isolationlevel="read committed (2)" xactid="105700" currentdb="6"`,
				"BEGIN TRAN",
			),
			want: blockedProcessReport{
				blocked: reportedProcess{
					Session:        "140",
					Request:        "1",
					Task:           "2",
					Status:         "suspended",
					WaitTimeMs:     47626,
					WaitResource:   "KEY: 5:72057594045726720 (8194443284a0)",
					LockMode:       "RangeS-U",
					Application:    "shop & cart",
					Host:           "web",
					Login:          "app",
					IsolationLevel: "serializable (4)",
					Transactions:   2,
					Transaction:    105742,
					DatabaseID:     5,
					Database:       "orders",
					Query:          "UPDATE t SET v = 'a b\nc' WHERE id < 2",
				},
				blocking: reportedProcess{
					Session:        "90",
					Request:        "0",
					Task:           "0",
					Status:         "sleeping",
					Application:    "report",
					Host:           "ws",
					Login:          "jobs",
					IsolationLevel: "read committed (2)",
					Transactions:   1,
					Transaction:    105700,
					DatabaseID:     6,
					Query:          "BEGIN TRAN",
				},
				waiter:  140,
				blocker: 90,
			},
		},
		"no blocker": {
			event: reportXML(`spid="140" waittime="6000" lockMode="X"`, "", "", ""),
			want: blockedProcessReport{
				blocked: reportedProcess{
					Session:    "140",
					WaitTimeMs: 6000,
					LockMode:   "X",
				},
				waiter:  140,
				blocker: unknownBlocker,
			},
		},
		"no blocked session": {
			event:   reportXML("", "", `spid="90"`, ""),
			wantErr: true,
		},
		"another event": {
			event:   `<event name="xml_deadlock_report"></event>`,
			wantErr: true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := reportParser{
				texts: make(map[string]string),
			}.parse(test.event)
			if test.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

func TestLockWaitType(t *testing.T) {
	for mode, want := range map[string]string{
		"":         "",
		"S":        "LCK_M_S",
		"IX":       "LCK_M_IX",
		"Sch-M":    "LCK_M_SCH_M",
		"RangeS-U": "LCK_M_RS_U",
		"RangeI-N": "LCK_M_RIn_NL",
		"RangeX-X": "LCK_M_RX_X",
	} {
		assert.Equal(t, want, lockWaitType(mode), mode)
	}
}

// reportServer answers the statements of a gap filler. Times are seconds since the start of the test, on the clock of
// the server, which is three hours behind.
type reportServer struct {
	version     string
	name        string
	noSession   bool
	threshold   int
	latencyMs   int
	noEvent     bool
	filter      bool
	file        any
	started     any // nil when the event session does not run
	dropped     int
	files       []float64 // when each one was created, the current one last
	reports     []serverReport
	readDelay   time.Duration
	retry       []serverReport // the expected single-gap read after truncation
	coverageErr error
	restarted   float64
	lastRead    reportRead // the last statement that is sent
	// afterRead changes the server when the reports were read.
	afterRead func(*reportServer)
	jobNames  func(sqlmock.Sqlmock) // the last read, when a report has a job of SQL Server Agent
}

// reportRead is one of the reads of a fill, which can end after any of them.
type reportRead int

const (
	readsAll reportRead = iota
	readsServer
	readsSession
	readsReports
	readsSessionAgain
	readsDatabases
)

type serverReport struct {
	at  float64
	xml string
}

const reportFile = "/var/opt/mssql/data/blocked"

func defaultReportServer() reportServer {
	return reportServer{
		version:   "16.0.4000.1",
		name:      "sql1",
		threshold: 10,
		latencyMs: 5000,
		file:      reportFile + ".xel",
		started:   -5000.0,
		files:     []float64{-4000},
		restarted: -9000,
	}
}

// fill runs one fill for the gaps and returns what it stores and how long it took.
func (s reportServer) fill(t *testing.T, gaps []ReportGap, maxBytes int) ([]GapFill, time.Duration, error) {
	t.Helper()
	db, mock, connections := newCountedPool(t)
	start := time.Now()
	clock := func(seconds float64) time.Time { return serverClock(start, seconds) }
	fileName := func(created float64) string {
		return fmt.Sprintf("%s_0_%d.xel", reportFile, clock(created).UnixNano()/100+116_444_736_000_000_000)
	}
	expectServer := func() {
		mock.ExpectQuery("FROM sys.dm_os_sys_info AS i").WillReturnRows(
			sqlmock.NewRows(make([]string, 9)).
				AddRow(clock(0), s.name, clock(s.restarted), s.version, 3, s.threshold, 0, 0, 0),
		)
	}
	expectSession := func() {
		rows := sqlmock.NewRows(make([]string, 9))
		if !s.noSession {
			started, target := s.started, any(nil)
			if seconds, ok := started.(float64); ok {
				started = clock(seconds)
				target = `<EventFileTarget><File name="` + fileName(s.files[len(s.files)-1]) + `"/></EventFileTarget>`
			}
			rows.AddRow(
				clock(s.restarted),
				s.latencyMs,
				s.file,
				!s.noEvent,
				s.filter,
				started,
				s.dropped,
				target,
				"blocked",
			)
		}
		mock.ExpectQuery("FROM sys.server_event_sessions AS ses").
			WithArgs("blocked", "blocked_process_report").
			WillReturnRows(rows)
	}
	expectReportsOf := func(gaps []ReportGap, reports []serverReport, delay time.Duration) {
		rows := sqlmock.NewRows(make([]string, 3)).AddRow(reportFile+"_other_0_134000000000000000.xel", clock(5), "")
		for _, report := range reports {
			rows.AddRow(fileName(s.files[len(s.files)-1]), clock(report.at), report.xml)
		}
		args := []driver.Value{reportFile + "_0_*.xel"}
		for _, gap := range gaps {
			if gap.Server.Name == s.name {
				args = append(args, gap.ServerFrom, gap.ServerTo)
			}
		}
		mock.ExpectQuery("WHERE object_name = N'blocked_process_report'").WithArgs(args...).
			WillDelayFor(delay).WillReturnRows(rows)
	}
	expectReports := func() {
		expectReportsOf(gaps, s.reports, s.readDelay)
		if s.retry != nil {
			expectReportsOf(gaps[:1], s.retry, 0)
		}
		if s.afterRead != nil {
			s.afterRead(&s)
		}
	}
	expectDatabases := func() {
		mock.ExpectQuery("FROM sys.databases").
			WillReturnRows(sqlmock.NewRows(make([]string, 2)).AddRow(5, "orders").AddRow(6, "stock"))
	}
	expectFiles := func() {
		if s.started == nil || !clock(s.files[len(s.files)-1]).After(gaps[0].ServerFrom) {
			return
		}
		names := sqlmock.NewRows(make([]string, 1)).AddRow(reportFile + "_other_0_134000000000000000.xel")
		for _, created := range s.files {
			names.AddRow(fileName(created))
		}
		query := mock.ExpectQuery("SELECT DISTINCT file_name").WithArgs(reportFile + "_0_*.xel")
		if s.coverageErr != nil {
			query.WillReturnError(s.coverageErr)
		} else {
			query.WillReturnRows(names)
		}
	}
	reads := []func(){expectServer, expectSession, expectReports, expectSession, expectDatabases, expectFiles}
	if s.lastRead != readsAll {
		reads = reads[:s.lastRead]
	}
	for _, expect := range reads {
		expect()
	}
	if s.jobNames != nil {
		s.jobNames(mock)
	}

	filler := NewGapFiller(db, "blocked")
	filler.maxBytes = maxBytes
	fills, err := filler.Fill(t.Context(), gaps)
	assert.Equal(t, 1, *connections, "another connection can reach another server")
	return fills, time.Since(start), err
}

func serverClock(start time.Time, seconds float64) time.Time {
	return start.Add(time.Duration(seconds*float64(time.Second)) - 3*time.Hour).UTC().Truncate(time.Microsecond)
}

func agentClock(start time.Time, seconds float64) time.Time {
	return serverClock(start, seconds).Add(3 * time.Hour)
}

func testGap(start time.Time, from, to float64) sessionhistory.Gap {
	return sessionhistory.Gap{
		Time: agentClock(start, to),
		From: agentClock(start, from),
		To:   agentClock(start, to),
		Server: sessionhistory.Server{
			Name: "sql1",
		},
		ServerFrom: serverClock(start, from),
		ServerTo:   serverClock(start, to),
		Result:     sessionhistory.GapOpen,
		Threshold:  threshold(10),
	}
}

func threshold(seconds int) sessionhistory.Threshold {
	return sessionhistory.Threshold{
		Duration: time.Duration(seconds) * time.Second,
		Known:    true,
	}
}

func openReportGaps(gaps ...sessionhistory.Gap) []ReportGap {
	open, _ := ReportGaps(gaps, func(func(sessionhistory.StoredSession, error) bool) {})
	return open
}

// waits is the report of a session that waits for another one.
func waits(at float64, session, blocker, seconds int) serverReport {
	attributes := func(id int) string {
		return fmt.Sprintf(`spid="%d" clientapp="app%d" xactid="%d" currentdb="5" status="s%d"`, id, id, id*100, id)
	}
	blocking := ""
	if blocker != 0 {
		blocking = attributes(blocker)
	}
	return serverReport{
		at: at,
		xml: reportXML(
			attributes(session)+fmt.Sprintf(` waittime="%d" lockMode="X"`, seconds*1000),
			fmt.Sprintf("query of %d", session),
			blocking,
			fmt.Sprintf("last query of %d", blocker),
		),
	}
}

// fillText lists the samples of a fill with their sessions, and then its result.
func fillText(start time.Time, fill GapFill) []string {
	seconds := func(t time.Time) string { return fmt.Sprintf("%g", t.Sub(start).Round(time.Millisecond).Seconds()) }
	var lines []string
	for _, sample := range fill.Samples {
		var sessions []string
		for _, s := range sample.Sessions {
			text := fmt.Sprint(s.ID)
			if s.Head != "" {
				text += fmt.Sprintf(" heads %d (%s, %s)", s.BlockedSessions, s.Head, s.LongestWait)
			}
			if s.BlockedBy != "" {
				text += " waits for " + s.BlockedBy
			}
			sessions = append(sessions, text)
		}
		lines = append(lines, fmt.Sprintf(
			"%s for %s: %s",
			seconds(sample.Time),
			sample.Interval,
			strings.Join(sessions, "; "),
		))
	}
	result := fmt.Sprintf("%s-%s %s, %d samples", seconds(fill.From), seconds(fill.To), fill.Result, fill.Gap.Samples)
	return append(lines, result)
}

func TestGapFiller_Samples(t *testing.T) {
	tests := map[string]struct {
		threshold int
		reports   []serverReport
		want      []string
	}{
		"no block": {
			threshold: 10,
			want:      []string{"-1000--100 complete, 0 samples"},
		},
		"a chain with an idle root": {
			threshold: 10,
			reports: []serverReport{
				waits(-500, 53, 52, 12), waits(-499.9, 52, 51, 15),
				waits(-490.1, 52, 51, 25), waits(-490, 53, 52, 22),
			},
			want: []string{
				"-499.9 for 10s: 51 heads 2 (session, 15s); 52 waits for 51; 53 waits for 52",
				"-490 for 9.9s: 51 heads 2 (session, 25s); 52 waits for 51; 53 waits for 52",
				"-1000--100 complete, 2 samples",
			},
		},
		"a threshold below the time of a sample": {
			threshold: 5,
			reports: []serverReport{
				waits(-500, 52, 51, 6), waits(-495, 52, 51, 11), waits(-490, 52, 51, 16), waits(-485, 53, 51, 6),
			},
			want: []string{
				"-495 for 10s: 51 heads 1 (session, 11s); 52 waits for 51",
				"-485 for 10s: 51 heads 2 (session, 16s); 52 waits for 51; 53 waits for 51",
				"-1000--100 complete, 2 samples",
			},
		},
		"a threshold above the time of a sample": {
			threshold: 60,
			reports:   []serverReport{waits(-500, 52, 51, 61), waits(-440, 52, 51, 121), waits(-300, 54, 51, 70)},
			want: []string{
				"-500 for 1m0s: 51 heads 1 (session, 1m1s); 52 waits for 51",
				"-440 for 1m0s: 51 heads 1 (session, 2m1s); 52 waits for 51",
				"-300 for 1m0s: 51 heads 1 (session, 1m10s); 54 waits for 51",
				"-1000--100 complete, 3 samples",
			},
		},
		"the edges of the gap": {
			threshold: 10,
			reports: []serverReport{
				waits(-1000, 52, 51, 11), waits(-997, 52, 51, 14), waits(-100, 52, 51, 12), waits(-99, 52, 51, 13),
			},
			want: []string{
				"-997 for 3s: 51 heads 1 (session, 14s); 52 waits for 51",
				"-100 for 10s: 51 heads 1 (session, 12s); 52 waits for 51",
				"-1000--100 complete, 2 samples",
			},
		},
		"blockers without a name": {
			threshold: 10,
			reports:   []serverReport{waits(-500, 52, 0, 12), waits(-500, 53, -2, 11)},
			want: []string{
				"-500 for 10s: 52 heads 1 (unknown session, 12s) waits for unknown session; " +
					"53 heads 1 (distributed transaction, 11s) waits for orphaned distributed transaction (-2)",
				"-1000--100 complete, 1 samples",
			},
		},
		"waits that nothing blocks": {
			threshold: 10,
			reports:   []serverReport{waits(-500, 52, 52, 12), waits(-500, 53, latchOwnerNotTracked, 12)},
			want:      []string{"-1000--100 complete, 0 samples"},
		},
		"a damaged report": {
			threshold: 10,
			reports:   []serverReport{{at: -500, xml: "<event/>"}},
			want:      []string{"-1000--100 incomplete, 0 samples"},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				server := defaultReportServer()
				server.reports = test.reports
				gap := testGap(start, -1000, -100)
				gap.Threshold = threshold(test.threshold)
				fills, _, err := server.fill(t, openReportGaps(gap), reportReadMaxBytes)
				require.NoError(t, err)
				require.Len(t, fills, 1)
				assert.Equal(t, test.want, fillText(start, fills[0]))
				assert.Equal(t, time.Duration(2*test.threshold)*time.Second, fills[0].MinWait)
			})
		})
	}
}

func TestGapFiller_SessionDetails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		server := defaultReportServer()
		server.restarted = -300
		server.reports = []serverReport{waits(-500, 52, 51, 12), waits(-200, 52, 51, 12)}
		server.reports[1].xml = strings.Replace(
			server.reports[1].xml, "last query of 51", "(@id int)"+strings.Repeat("x", 2*maxQueryTextLength), 1,
		)
		fills, _, err := server.fill(t, openReportGaps(testGap(start, -1000, -100)), reportReadMaxBytes)
		require.NoError(t, err)
		samples := fills[0].Samples
		require.Len(t, samples, 2)

		for _, sample := range samples {
			assert.Equal(t, sessionhistory.SourceReport, sample.Source)
			assert.Equal(t, "sql1", sample.Server.Name)
			assert.Equal(t, sample.Time.Add(-3*time.Hour), sample.ServerTime)
			assert.Equal(t, []int{2, 1}, []int{sample.Sample.Sessions, sample.BlockedSessions})
		}
		assert.Empty(t, samples[0].Server.Start, "another instance, whose start is not known")
		assert.NotEmpty(t, samples[1].Server.Start)
		assert.Equal(t, strings.Repeat("x", maxQueryTextLength-3)+"...", samples[1].Sessions[0].Query)
		blocked := samples[1].Sessions[1]
		assert.Equal(t, sessionhistory.Session{
			ID:            52,
			Role:          sessionhistory.RoleBlocked,
			Application:   "app52",
			Database:      "orders",
			Status:        "s52",
			WaitType:      "LCK_M_X",
			WaitCategory:  "Lock",
			WaitTime:      12 * time.Second,
			BlockedBy:     "51",
			TransactionID: 5200,
			Query:         "query of 52",
			RootBlocker:   "Session 51 (transaction 5100)",
			Root: &sessionhistory.Root{
				Session:     51,
				Application: "app51",
			},
		}, blocked)
	})
}

func TestGapFiller_Coverage(t *testing.T) {
	block := []serverReport{waits(-500, 52, 51, 12)}
	tests := map[string]struct {
		change     func(*reportServer)
		changeGap  func(*sessionhistory.Gap)
		lastRead   reportRead
		wantResult string
		wantReason string
	}{
		"everything is there": {
			wantResult: sessionhistory.GapComplete,
		},
		"an older file has the start of the gap": {
			change:     func(s *reportServer) { s.files = []float64{-4000, -500} },
			wantResult: sessionhistory.GapComplete,
		},
		"the files are too new": {
			change:     func(s *reportServer) { s.files = []float64{-700, -500} },
			wantResult: sessionhistory.GapIncomplete,
			wantReason: "the event files go back only to",
		},
		"the event session is too new": {
			change:     func(s *reportServer) { s.started = -600.0 },
			wantResult: sessionhistory.GapIncomplete,
			wantReason: "the event session was started at",
		},
		"dropped events": {
			change:     func(s *reportServer) { s.dropped = 1 },
			wantResult: sessionhistory.GapIncomplete,
			wantReason: "the event session has dropped events",
		},
		"a filter for the reports": {
			change:     func(s *reportServer) { s.filter = true },
			wantResult: sessionhistory.GapIncomplete,
			wantReason: "the event session has a filter",
		},
		"a filter removed during the read": {
			change: func(s *reportServer) {
				s.filter = true
				s.afterRead = func(s *reportServer) { s.filter = false }
			},
			wantResult: sessionhistory.GapIncomplete,
			wantReason: "filter",
		},
		"the oldest file is deleted during the read": {
			change: func(s *reportServer) {
				s.files = []float64{-4000, -500}
				s.afterRead = func(s *reportServer) { s.files = []float64{-500, -10} }
			},
			wantResult: sessionhistory.GapIncomplete,
			wantReason: "the event files go back only to",
		},
		"events are dropped during the read": {
			change: func(s *reportServer) {
				s.afterRead = func(s *reportServer) { s.dropped = 1 }
			},
			wantResult: sessionhistory.GapIncomplete,
			wantReason: "the event session has dropped events",
		},
		"the event session is deleted during the read": {
			change: func(s *reportServer) {
				s.afterRead = func(s *reportServer) { s.noSession = true }
			},
			lastRead:   readsSessionAgain,
			wantResult: sessionhistory.GapNotFilled,
			wantReason: `there is no event session "blocked"`,
		},
		"the event file target changes during the read": {
			change: func(s *reportServer) {
				s.afterRead = func(s *reportServer) { s.file = "other.xel" }
			},
			lastRead:   readsSessionAgain,
			wantResult: sessionhistory.GapNotFilled,
			wantReason: "the event file target changed",
		},
		"the threshold is not the same before and after the gap": {
			change: func(s *reportServer) {
				s.files = []float64{-4000, -500}
			},
			lastRead:   readsDatabases,
			changeGap:  func(g *sessionhistory.Gap) { g.Threshold = sessionhistory.Threshold{} },
			wantResult: sessionhistory.GapIncomplete,
			wantReason: "the blocked process threshold was changed",
		},
		"the threshold was changed after the gap": {
			change:     func(s *reportServer) { s.threshold = 0 },
			wantResult: sessionhistory.GapComplete,
		},
		"reports were turned on after the gap": {
			change:     func(s *reportServer) { s.reports = nil },
			changeGap:  func(g *sessionhistory.Gap) { g.Threshold = threshold(0) },
			wantResult: sessionhistory.GapNotFilled,
			wantReason: "the blocked process threshold is 0",
		},
		"the clock of the server was set back": {
			changeGap:  func(g *sessionhistory.Gap) { g.ServerFrom = g.ServerFrom.Add(5 * time.Minute) },
			wantResult: sessionhistory.GapIncomplete,
			wantReason: "the clock of the Agent or of the server was changed",
		},
		"no limit for the latency": {
			change:     func(s *reportServer) { s.latencyMs = 0 },
			wantResult: sessionhistory.GapIncomplete,
			wantReason: "no limit for its dispatch latency",
		},
		"the event session was stopped after the block": {
			change:     func(s *reportServer) { s.started = nil },
			wantResult: sessionhistory.GapIncomplete,
			wantReason: "the event session does not run",
		},
		"the event session does not run": {
			change:     func(s *reportServer) { s.started, s.reports = nil, nil },
			wantResult: sessionhistory.GapNotFilled,
			wantReason: "the event session does not run",
		},
		"reports are off": {
			change:     func(s *reportServer) { s.threshold, s.reports = 0, nil },
			changeGap:  func(g *sessionhistory.Gap) { g.Threshold = sessionhistory.Threshold{} },
			wantResult: sessionhistory.GapNotFilled,
			wantReason: "the blocked process threshold is 0",
		},
		"no event session": {
			change:     func(s *reportServer) { s.noSession = true },
			lastRead:   readsSession,
			wantResult: sessionhistory.GapNotFilled,
			wantReason: `there is no event session "blocked"`,
		},
		"an event session for something else": {
			change:     func(s *reportServer) { s.noEvent = true },
			lastRead:   readsSession,
			wantResult: sessionhistory.GapNotFilled,
			wantReason: "has no event blocked_process_report",
		},
		"no event file": {
			change:     func(s *reportServer) { s.file = nil },
			lastRead:   readsSession,
			wantResult: sessionhistory.GapNotFilled,
			wantReason: "writes no event file",
		},
		"SQL Server 2016": {
			change:     func(s *reportServer) { s.version = "13.0.1.1" },
			lastRead:   readsServer,
			wantResult: sessionhistory.GapNotFilled,
			wantReason: "it needs SQL Server 2017 or later",
		},
		"another server": {
			change:     func(s *reportServer) { s.name = "sql2" },
			lastRead:   readsServer,
			wantResult: sessionhistory.GapNotFilled,
			wantReason: "the job reaches another server now",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := defaultReportServer()
				server.reports = block
				server.lastRead = test.lastRead
				if test.change != nil {
					test.change(&server)
				}
				gap := testGap(time.Now(), -1000, -100)
				if test.changeGap != nil {
					test.changeGap(&gap)
				}
				fills, _, err := server.fill(t, openReportGaps(gap), reportReadMaxBytes)
				require.NoError(t, err)
				require.Len(t, fills, 1)
				assert.Equal(t, test.wantResult, fills[0].Result)
				if test.wantReason == "" {
					assert.Empty(t, fills[0].Reason)
				} else {
					assert.Contains(t, fills[0].Reason, test.wantReason)
				}
			})
		})
	}
}

func TestGapFiller_WaitsForEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, took, err := defaultReportServer().
			fill(t, openReportGaps(testGap(time.Now(), -1000, -3)), reportReadMaxBytes)
		require.NoError(t, err)
		assert.Equal(t, 12*time.Second, took, "5 s of latency and 10 s of reserve since the end of the gap")
	})
}

func TestGapFiller_StopsAtLimit(t *testing.T) {
	for name, test := range map[string]struct {
		readDelay       time.Duration
		firstGapReports int
		want            []string
	}{
		"batch reaches the byte limit": {
			firstGapReports: 2,
			want: []string{
				"-900 for 10s: 51 heads 1 (session, 12s); 52 waits for 51",
				"-890 for 10s: 51 heads 1 (session, 22s); 52 waits for 51",
				"-1000--800 complete, 2 samples",
			},
		},
		"single gap also reaches the byte limit": {
			firstGapReports: 3,
			want: []string{
				"-900 for 10s: 51 heads 1 (session, 12s); 52 waits for 51",
				"-890 for 10s: 51 heads 1 (session, 22s); 52 waits for 51",
				"-1000--800 incomplete, 2 samples",
			},
		},
		"batch reaches the time limit before returning rows": {
			readDelay:       reportReadTimeout + time.Second,
			firstGapReports: 2,
			want: []string{
				"-900 for 10s: 51 heads 1 (session, 12s); 52 waits for 51",
				"-890 for 10s: 51 heads 1 (session, 22s); 52 waits for 51",
				"-1000--800 complete, 2 samples",
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				server := defaultReportServer()
				first := []serverReport{waits(-890, 52, 51, 22), waits(-900, 52, 51, 12), waits(-880, 52, 51, 32)}
				server.retry = first[:test.firstGapReports]
				// SQL can send the later gap before any report from the first one.
				server.reports = append(
					[]serverReport{waits(-300, 52, 51, 12), waits(-310, 52, 51, 22)},
					server.retry...)
				server.readDelay = test.readDelay
				gaps := openReportGaps(testGap(start, -1000, -800), testGap(start, -400, -100))
				fills, _, err := server.fill(t, gaps, 2*len(first[0].xml))
				require.NoError(t, err)
				require.Len(t, fills, 1, "the second gap needs another read")
				assert.Equal(t, test.want, fillText(start, fills[0]))
			})
		})
	}
}

func TestGapFiller_KeepsReportsWhenCoverageLookupFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		server := defaultReportServer()
		server.files = []float64{-4000, -500}
		server.reports = []serverReport{waits(-450, 52, 51, 12), waits(-200, 52, 51, 12)}
		server.coverageErr = context.DeadlineExceeded
		gaps := openReportGaps(testGap(start, -1000, -400), testGap(start, -350, -100))
		fills, _, err := server.fill(t, gaps, reportReadMaxBytes)
		require.NoError(t, err)
		require.Len(t, fills, 2)
		assert.Equal(t, []string{
			"-450 for 10s: 51 heads 1 (session, 12s); 52 waits for 51",
			"-1000--400 incomplete, 1 samples",
		}, fillText(start, fills[0]))
		assert.Equal(t, "the coverage of the event files could not be verified", fills[0].Reason)
		assert.Equal(t, []string{
			"-200 for 10s: 51 heads 1 (session, 12s); 52 waits for 51",
			"-350--100 complete, 1 samples",
		}, fillText(start, fills[1]))
	})
}

func TestGapFiller_InterruptedFillAfterRetention(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		server := defaultReportServer()
		server.started, server.files, server.restarted = -180000.0, []float64{-180000}, -190000
		server.reports = []serverReport{waits(-22*3600, 52, 51, 25), waits(-2*3600, 54, 53, 25)}
		gap := testGap(start, -23*3600, -100)
		fills, _, err := server.fill(t, openReportGaps(gap), reportReadMaxBytes)
		require.NoError(t, err)
		require.Len(t, fills[0].Samples, 2)

		// Interrupt after writing both samples, before the closing gap row.
		policy := sessionhistory.DefaultPolicy()
		policy.MaxDuration = 24 * time.Hour
		rec, err := sessionhistorytest.Run(t).Record(t.Context(), "local", policy)
		require.NoError(t, err)
		defer rec.Release(t.Context())
		require.NoError(t, rec.AddGap(t.Context(), gap))
		for _, sample := range fills[0].Samples {
			require.NoError(t, rec.AddSample(t.Context(), sample.Sample, sample.Sessions))
		}
		require.NoError(t, rec.Flush(t.Context()))
		time.Sleep(12 * time.Hour)
		open, err := rec.OpenGaps(t.Context(), time.Now().Add(-policy.MaxDuration))
		require.NoError(t, err)
		require.Len(t, open, 1)
		gaps, err := ReportGaps(open, rec.Reported(t.Context(), open[0].Time))
		require.NoError(t, err)
		require.Equal(t, 1, gaps[0].NotFilled("interrupted").Gap.Samples)

		// The same SQL events, now twelve hours older. Reconcile the entire
		// gap, without replaying the sample that survived.
		server.restarted -= 12 * 3600
		server.reports = []serverReport{waits(-34*3600, 52, 51, 25), waits(-14*3600, 54, 53, 25)}
		resumed, _, err := server.fill(t, gaps, reportReadMaxBytes)
		require.NoError(t, err)
		require.Len(t, resumed, 1)
		assert.Equal(t, fills[0].Samples[:1], resumed[0].Samples)
		assert.Equal(t, 2, resumed[0].Gap.Samples)
		assert.Equal(t, sessionhistory.GapComplete, resumed[0].Result, resumed[0].Reason)
	})
}

func TestGapFiller_TruncatedTrees(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := defaultReportServer()
		for i := range maxSampleSessions + 1 {
			server.reports = append(server.reports, waits(-500, 1000+i, 100+i, 25))
		}
		fills, _, err := server.fill(t, openReportGaps(testGap(time.Now(), -1000, -100)), reportReadMaxBytes)
		require.NoError(t, err)
		require.Len(t, fills[0].Samples, 1)
		sample := fills[0].Samples[0]
		assert.Len(t, sample.Sessions, maxSampleSessions)
		assert.Equal(t, maxSampleSessions+1, sample.Heads)
		assert.Equal(t, sessionhistory.GapIncomplete, fills[0].Result)
		assert.NotEmpty(t, fills[0].Reason)
	})
}

func TestGapFiller_ReplayAfterTruncatedRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		gap := testGap(start, -1000, -100)
		server := defaultReportServer()
		server.reports = []serverReport{
			waits(-500, 52, 51, 25), waits(-499.9, 53, 51, 26), waits(-490, 54, 51, 35),
		}
		first, _, err := server.fill(t, openReportGaps(gap), len(server.reports[0].xml))
		require.NoError(t, err)
		require.Len(t, first[0].Samples, 1)
		require.Equal(t, sessionhistory.GapIncomplete, first[0].Result)
		sample := first[0].Samples[0]
		rec, err := sessionhistorytest.Run(t).Record(t.Context(), "local", sessionhistory.DefaultPolicy())
		require.NoError(t, err)
		defer rec.Release(t.Context())
		require.NoError(t, rec.AddGap(t.Context(), gap))
		require.NoError(t, rec.AddSample(t.Context(), sample.Sample, sample.Sessions))
		require.NoError(t, rec.Flush(t.Context()))
		gaps, err := ReportGaps([]sessionhistory.Gap{gap}, rec.Reported(t.Context(), gap.Time))
		require.NoError(t, err)

		// The longer read changes the end of the first round and hence its
		// ID. It must not publish the same session twice.
		resumed, _, err := server.fill(t, gaps, reportReadMaxBytes)
		require.NoError(t, err)
		assert.Equal(t, []string{
			"-490 for 9.9s: 51 heads 1 (session, 35s); 54 waits for 51",
			"-1000--100 incomplete, 2 samples",
		}, fillText(start, resumed[0]))
	})
}

func TestGapFiller_ChangedRoundOnReplay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gap := testGap(time.Now(), -1000, -100)
		server := defaultReportServer()
		server.reports = []serverReport{waits(-495, 52, 51, 25), waits(-490, 53, 51, 26)}
		first, _, err := server.fill(t, openReportGaps(gap), reportReadMaxBytes)
		require.NoError(t, err)
		require.Len(t, first[0].Samples, 1)
		stored := first[0].Samples[0]
		// An unordered limited read missed the first event. A retry now groups the
		// first two events together and the third one separately.
		server.reports = append(server.reports, waits(-500, 54, 51, 27))
		rec, err := sessionhistorytest.Run(t).Record(t.Context(), "local", sessionhistory.DefaultPolicy())
		require.NoError(t, err)
		defer rec.Release(t.Context())
		require.NoError(t, rec.AddGap(t.Context(), gap))
		require.NoError(t, rec.AddSample(t.Context(), stored.Sample, stored.Sessions))
		require.NoError(t, rec.Flush(t.Context()))
		gaps, err := ReportGaps([]sessionhistory.Gap{gap}, rec.Reported(t.Context(), gap.From))
		require.NoError(t, err)
		resumed, _, err := server.fill(t, gaps, reportReadMaxBytes)
		require.NoError(t, err)
		assert.Empty(t, resumed[0].Samples, "both reconstructed rounds overlap the committed round")
		assert.Equal(t, sessionhistory.GapIncomplete, resumed[0].Result)
		assert.Equal(t, 1, resumed[0].Gap.Samples)
	})
}

func TestGapFiller_InterruptedHeadOnReplay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gap := testGap(time.Now(), -1000, -100)
		server := defaultReportServer()
		server.reports = []serverReport{waits(-490, 52, 51, 25)}
		first, _, err := server.fill(t, openReportGaps(gap), reportReadMaxBytes)
		require.NoError(t, err)
		sample := first[0].Samples[0]
		require.Equal(t, 1, sample.Sessions[0].BlockedSessions)
		gaps, err := ReportGaps([]sessionhistory.Gap{gap}, func(yield func(sessionhistory.StoredSession, error) bool) {
			yield(
				sessionhistory.StoredSession{
					Event:   sessionhistory.EventSession,
					Sample:  sample.Sample,
					Session: sample.Sessions[0],
				},
				nil,
			)
		})
		require.NoError(t, err)
		server.reports = append(server.reports, waits(-490.1, 53, 51, 26))
		resumed, _, err := server.fill(t, gaps, reportReadMaxBytes)
		require.NoError(t, err)
		require.Len(t, resumed[0].Samples, 1)
		retry := resumed[0].Samples[0]
		assert.NotEqual(t, sample.ID, retry.ID)
		require.Len(t, retry.Sessions, 3)
		assert.Equal(t, 2, retry.Sessions[0].BlockedSessions)
		assert.Equal(t, sessionhistory.GapComplete, resumed[0].Result)

		// The Agent published a live sample during backoff. A dashboard
		// already tailing that sample must receive the entire recovered tree.
		store := sessionhistorytest.Run(t)
		rec, err := store.Record(t.Context(), "local", sessionhistory.DefaultPolicy())
		require.NoError(t, err)
		defer rec.Release(t.Context())
		require.NoError(t, rec.AddSample(t.Context(), sessionhistory.Sample{
			ID:         "live",
			Source:     sessionhistory.SourceAgent,
			Time:       gap.To,
			ServerTime: gap.ServerTo,
			Interval:   10 * time.Second,
		}, nil))
		logs := NewHistoryHandler(store).(funcapi.RawMethodHandler)
		page := logs.HandleRaw(t.Context(), funcapi.RawMethodRequest{
			Method:  sessionHistoryMethodID,
			Payload: []byte(`{"after":-1000}`),
		})
		require.NotNil(t, page.RawResponse, page.Message)
		cursor, ok := page.RawResponse["last_modified"].(uint64)
		require.True(t, ok)
		require.NotZero(t, cursor)
		require.NoError(t, rec.AddSample(t.Context(), retry.Sample, retry.Sessions))
		tail := logs.HandleRaw(t.Context(), funcapi.RawMethodRequest{
			Method:  sessionHistoryMethodID,
			Payload: []byte(fmt.Sprintf(`{"after":-1000,"data_only":true,"tail":true,"if_modified_since":%d}`, cursor)),
		})
		require.NotNil(t, tail.RawResponse, tail.Message)
		assert.Len(t, tail.RawResponse["data"], 4, "one marker, root and both waiters")

		// A crash after the retry marker must not replay the new attempt.
		gaps, err = ReportGaps([]sessionhistory.Gap{gap}, rec.Reported(t.Context(), gap.From))
		require.NoError(t, err)
		last, _, err := server.fill(t, gaps, reportReadMaxBytes)
		require.NoError(t, err)
		assert.Empty(t, last[0].Samples)
		assert.Equal(t, sessionhistory.GapComplete, last[0].Result)
		assert.Equal(t, 1, last[0].Gap.Samples)
	})
}

func TestGapFiller_DamagedReportAffectsOnlyItsGap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		server := defaultReportServer()
		server.reports = []serverReport{{at: -900, xml: "<event/>"}, waits(-300, 52, 51, 12)}
		gaps := openReportGaps(testGap(start, -1000, -800), testGap(start, -400, -100))
		fills, _, err := server.fill(t, gaps, reportReadMaxBytes)
		require.NoError(t, err)
		require.Len(t, fills, 2)
		assert.Equal(t, sessionhistory.GapIncomplete, fills[0].Result)
		assert.Equal(t, sessionhistory.GapComplete, fills[1].Result)
		assert.Len(t, fills[1].Samples, 1)
	})
}

func TestGapFiller_ContinuesInterruptedFill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		server := defaultReportServer()
		for i := range 4 {
			at := float64(-500 + 10*i)
			server.reports = append(server.reports, waits(at, 53, 52, 12+10*i), waits(at+0.1, 52, 51, 15+10*i))
		}
		gap := testGap(start, -1000, -100)
		all, _, err := server.fill(t, openReportGaps(gap), reportReadMaxBytes)
		require.NoError(t, err)
		require.Len(t, all[0].Samples, 4)

		// Two samples and one session of the third were stored.
		var rows []sessionhistory.StoredSession
		for _, sample := range all[0].Samples[:3] {
			for _, session := range sample.Sessions {
				rows = append(rows, sessionhistory.StoredSession{
					Event:   sessionhistory.EventSession,
					Sample:  sample.Sample,
					Session: session,
				})
			}
			sample.StoredSessions = len(sample.Sessions)
			rows = append(rows, sessionhistory.StoredSession{
				Event:  sessionhistory.EventSample,
				Sample: sample.Sample,
			})
		}
		rows = rows[:len(rows)-3]
		stored := func(yield func(sessionhistory.StoredSession, error) bool) {
			for _, row := range rows {
				if !yield(row, nil) {
					return
				}
			}
		}
		gaps, err := ReportGaps([]sessionhistory.Gap{gap}, stored)
		require.NoError(t, err)
		rest, _, err := server.fill(t, gaps, reportReadMaxBytes)
		require.NoError(t, err)

		require.Len(t, rest[0].Samples, 2)
		third := all[0].Samples[2]
		// A tail cursor may already be past the unfinished row. Every row of
		// the retry must follow that cursor, under a fresh identity.
		assert.NotEqual(t, third.Sample.ID, rest[0].Samples[0].Sample.ID)
		assert.Equal(t, third.Interval, rest[0].Samples[0].Interval)
		assert.Equal(t, third.Sessions, rest[0].Samples[0].Sessions)
		assert.Zero(t, rest[0].Samples[0].StoredSessions)
		assert.Equal(t, all[0].Samples[3], rest[0].Samples[1])
		assert.Equal(t, all[0].Gap, rest[0].Gap, "the gap is closed as if nothing had happened")
	})
}

func TestReportGaps_RejectsInvalidRound(t *testing.T) {
	gap := testGap(time.Now(), -1000, -100)
	first := strconv.FormatInt(gap.ServerFrom.Add(time.Second).UnixMicro(), 36)
	hash := strings.Repeat("a", 32)
	for name, id := range map[string]string{
		"old marker":       first,
		"invalid start":    "!." + hash,
		"invalid digest":   first + "." + strings.Repeat("z", 32),
		"oversized digest": first + "." + hash + "ff",
		"invalid attempt":  first + "." + hash + "_0",
	} {
		t.Run(name, func(t *testing.T) {
			stored := func(yield func(sessionhistory.StoredSession, error) bool) {
				yield(sessionhistory.StoredSession{
					Event: sessionhistory.EventSample,
					Sample: sessionhistory.Sample{
						ID:         gap.SampleIDPrefix() + id,
						ServerTime: gap.ServerTo,
					},
				}, nil)
			}
			gaps, err := ReportGaps([]sessionhistory.Gap{gap}, stored)
			require.ErrorContains(t, err, "invalid stored blocked process report")
			assert.Empty(t, gaps)
		})
	}
}

func TestGapFiller_Errors(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery("sys.dm_os_sys_info").WillReturnError(context.DeadlineExceeded)
	filler := NewGapFiller(db, "blocked")
	gaps := openReportGaps(testGap(time.Now(), -1000, -100))
	fills, err := filler.Fill(t.Context(), gaps)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Empty(t, fills, "the gap stays open")
}
