// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
)

const (
	// maxSampleSessions is the highest number of sessions that a sample stores.
	maxSampleSessions = 200

	// maxLockWaitsToName is the highest number of tasks waiting for a lock with which a sample reads
	// sys.dm_os_waiting_tasks for the blockers of parallel queries. The time to read it grows with the square of these
	// tasks: about 25 ms for this many.
	maxLockWaitsToName = 250
)

// SessionSampler reads samples for the session history: what runs, what is blocked, and by whom. It uses the reads and
// rules of Running Queries, so both agree on who blocks whom.
type SessionSampler struct {
	db       *sql.DB
	jobs     agentJobNames
	blockers knownBlockers
}

// knownBlockers has the transaction that each session last blocked with, and the login time that it had first. A
// connection pool logs in again when it hands out a connection, and a .NET TransactionScope keeps its transaction then.
// Before SQL Server 2022, login times also move when daylight saving time begins or ends.
type knownBlockers struct {
	server       sessionhistory.Server
	transactions map[int]blockerTransaction // by session
}

type blockerTransaction struct {
	id    int64
	login time.Time
}

// keepLogins gives the sessions at the top of blocking trees the login time that identifies them.
func (k *knownBlockers) keepLogins(server sessionhistory.Server, rows []*sessionRow, tree blockingTree) {
	if k.transactions == nil || k.server != server {
		k.server, k.transactions = server, make(map[int]blockerTransaction)
	}
	for _, row := range rows {
		if row.transactionID == 0 || tree.head(row) != sessionhistory.HeadSession {
			continue
		}
		if known := k.transactions[row.sessionID]; known.id == row.transactionID {
			row.session.loginTime = known.login
			continue
		}
		k.transactions[row.sessionID] = blockerTransaction{
			id:    row.transactionID,
			login: row.session.loginTime,
		}
	}
}

// NewSessionSampler returns a sampler. The server behind an address can change between two statements when db connects
// again. So every sample uses one connection and reads the version of its server.
func NewSessionSampler(db *sql.DB) *SessionSampler {
	return &SessionSampler{
		db:   db,
		jobs: make(agentJobNames),
	}
}

const querySampledServer = `
SELECT SYSUTCDATETIME(),
  CONVERT(nvarchar(128), COALESCE(SERVERPROPERTY('ServerName'), @@SERVERNAME)),
  i.sqlserver_start_time,
  CONVERT(nvarchar(128), SERVERPROPERTY('ProductVersion')),
  CONVERT(int, SERVERPROPERTY('EngineEdition')),
  (SELECT CONVERT(int, c.value_in_use) FROM sys.configurations AS c WHERE c.name = N'blocked process threshold (s)')
FROM sys.dm_os_sys_info AS i;
`

// serverStartLayout is a datetime of the server without a time zone.
const serverStartLayout = "2006-01-02T15:04:05.000"

type sampledServer struct {
	sessionhistory.Server
	info      ServerInfo
	now       time.Time
	threshold sessionhistory.Threshold
}

func readSampledServer(ctx context.Context, db Queryer) (sampledServer, error) {
	var server sampledServer
	var name, version sql.NullString
	var threshold sql.NullInt64
	var edition int
	var start time.Time
	err := db.QueryRowContext(ctx, querySampledServer).Scan(
		&server.now, &name, &start, &version, &edition, &threshold,
	)
	if err != nil {
		return sampledServer{}, err
	}
	server.Name = name.String
	server.Start = start.Format(serverStartLayout)
	server.now = server.now.Truncate(time.Microsecond)
	server.threshold = sessionhistory.Threshold{
		Duration: time.Duration(threshold.Int64) * time.Second,
		Known:    threshold.Valid,
	}
	server.info = NewServerInfo(version.String, edition)
	return server, nil
}

// Read takes a sample: the sessions to store, those at the top of blocking trees first, and the totals. The caller
// adds its ID, time and interval.
func (s *SessionSampler) Read(ctx context.Context) (sessionhistory.Sample, []sessionhistory.Session, error) {
	fail := func(err error) (sessionhistory.Sample, []sessionhistory.Session, error) {
		return sessionhistory.Sample{}, nil, err
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fail(fmt.Errorf("connecting: %w", err))
	}
	defer func() { _ = conn.Close() }()
	server, err := readSampledServer(ctx, conn)
	if err != nil {
		return fail(fmt.Errorf("reading the state of the server: %w", err))
	}
	reader := sessionReader{
		db:     conn,
		server: server.info,
	}
	rows, err := reader.readSessions(ctx, false)
	if err != nil {
		return fail(err)
	}
	tree, err := linkBlockingTree(ctx, rows)
	if err != nil {
		return fail(err)
	}

	s.blockers.keepLogins(server.Server, rows, tree)
	sampled, heads := newSampledSessions(rows, tree)
	sample := sessionhistory.Sample{
		Source:          sessionhistory.SourceAgent,
		Server:          server.Server,
		ServerTime:      server.now,
		Sessions:        len(sampled),
		Heads:           heads,
		BlockedSessions: countBlockedSessions(rows),
		Threshold:       server.threshold,
	}
	sampled = sampled[:min(len(sampled), maxSampleSessions)]
	stored := make([]*sessionRow, len(sampled))
	for i := range sampled {
		stored[i] = sampled[i].row
	}
	if err := reader.readDetails(ctx, stored); err != nil {
		return fail(err)
	}
	// All rows: the root of a stored row can be one that is not stored.
	reader.nameAgentJobs(ctx, s.jobs, rows)
	sessions := make([]sessionhistory.Session, len(sampled))
	for i := range sampled {
		sessions[i] = sampled[i].session()
	}
	return sample, sessions, nil
}

// sampledSession is a row with its place in the blocking tree.
type sampledSession struct {
	row          *sessionRow
	role         string
	head         sessionhistory.Head
	rootBlocker  string        // of the tree that the row is in
	root         *sessionRow   // the session at the top of the tree, for a row below it
	longestWait  time.Duration // in the tree, for its top row
	waitedFor    waitCategories
	groupBlocked int // distinct sessions waiting on this unnamed type
}

// newSampledSessions places the rows in their trees and orders them by what is worth storing: the tops of trees,
// other blockers, blocked sessions by wait, and running requests by duration.
func newSampledSessions(rows []*sessionRow, tree blockingTree) ([]sampledSession, int) {
	blocking := make(map[int]bool)
	for _, row := range rows {
		for _, blocker := range row.blockers {
			blocking[blocker.sessionID] = true
		}
	}
	tops := make(map[*sessionRow]*sessionRow, len(rows))
	longest := make(map[*sessionRow]time.Duration)
	waitedFor := make(map[*sessionRow]waitCategories)
	circles := make(map[*sessionRow]map[*sessionRow]bool)
	// Multiple requests of one session can wait under different roots
	// that Blocking History combines into one unnamed line. Count the
	// union here, before truncation or storage loses the tree membership.
	waiters := make(map[sessionhistory.Head]map[int]bool)
	for _, row := range rows {
		top := topOfTree(row, tops)
		if len(row.blockers) > 0 {
			longest[top] = max(longest[top], row.wait.time)
			head := tree.head(top)
			if head == sessionhistory.HeadCircle && circles[top] == nil {
				circles[top] = tree.circle(top)
			}
			if row.waitsDirectlyFor(top, head, circles[top]) {
				if waitedFor[top] == nil {
					waitedFor[top] = make(waitCategories)
				}
				waitedFor[top].add(row.wait.category())
			}
			if head != sessionhistory.HeadSession {
				if waiters[head] == nil {
					waiters[head] = make(map[int]bool)
				}
				waiters[head][row.sessionID] = true
			}
		}
	}

	sampled := make([]sampledSession, len(rows))
	heads := 0
	for i, row := range rows {
		s := sampledSession{
			row:  row,
			head: tree.head(row),
		}
		top := tops[row]
		switch head := tree.head(top); {
		case head == "":
		case head == sessionhistory.HeadSession && top == row:
			s.rootBlocker = sessionhistory.RootBlockerSelf
		case head == sessionhistory.HeadSession:
			s.rootBlocker, s.root = top.blockerID(), top
		default:
			s.rootBlocker = string(head)
		}
		if s.head != "" {
			heads++
			s.longestWait = longest[row]
			s.waitedFor = waitedFor[row]
			s.groupBlocked = len(waiters[s.head])
		}
		switch blocked := len(row.blockers) > 0; {
		case blocked && blocking[row.sessionID]:
			s.role = sessionhistory.RoleBlockedBlocking
		case blocked:
			s.role = sessionhistory.RoleBlocked
		case blocking[row.sessionID]:
			s.role = sessionhistory.RoleRootBlocker
		default:
			s.role = sessionhistory.RoleRunning
		}
		sampled[i] = s
	}
	slices.SortStableFunc(sampled, func(a, b sampledSession) int {
		return cmp.Or(
			cmp.Compare(a.rank(), b.rank()),
			cmp.Compare(b.row.blockedSessions, a.row.blockedSessions),
			cmp.Compare(b.blockedFor(), a.blockedFor()),
			cmp.Compare(b.row.duration, a.row.duration),
		)
	})
	return sampled, heads
}

// waitsDirectlyFor reports whether a blocked row waits for what the top of its tree stands for, and not only for another
// session in between. A circle has its own rows, which wait for each other.
func (r *sessionRow) waitsDirectlyFor(top *sessionRow, head sessionhistory.Head, circle map[*sessionRow]bool) bool {
	switch head {
	case sessionhistory.HeadSession:
		return r.parent == top
	case sessionhistory.HeadCircle:
		return r == top || circle[r.parent]
	default:
		return r == top
	}
}

// blockerID identifies a session at the top of a tree.
func (r *sessionRow) blockerID() string {
	top := sessionhistory.Session{
		ID:            r.sessionID,
		LoginTime:     r.session.loginTime,
		Head:          sessionhistory.HeadSession,
		TransactionID: r.transactionID,
	}
	return top.BlockerID()
}

// topOfTree follows the parents of a row and remembers the result for all rows on the way.
func topOfTree(row *sessionRow, tops map[*sessionRow]*sessionRow) *sessionRow {
	var path []*sessionRow
	for tops[row] == nil && row.parent != nil {
		path = append(path, row)
		row = row.parent
	}
	top := cmp.Or(tops[row], row)
	tops[row] = top
	for _, r := range path {
		tops[r] = top
	}
	return top
}

// head tells what the row stands for at the top of a tree, or nothing for a row that is not at the top.
func (t blockingTree) head(row *sessionRow) sessionhistory.Head {
	switch {
	case row.parent != nil:
		return ""
	case len(row.blockers) == 0:
		if row.blockedSessions == 0 {
			return ""
		}
		return sessionhistory.HeadSession
	}
	switch id := row.blockers[0].sessionID; id {
	case -2:
		return sessionhistory.HeadTransaction
	case -3:
		return sessionhistory.HeadRecovery
	case -4:
		return sessionhistory.HeadLatch
	default:
		if t.bySession[id] != nil {
			return sessionhistory.HeadCircle
		}
		// It ended between two reads, or nobody looked it up.
		return sessionhistory.HeadUnknown
	}
}

func (s *sampledSession) rank() int {
	switch {
	case s.head != "":
		return 0
	case s.role == sessionhistory.RoleRootBlocker, s.role == sessionhistory.RoleBlockedBlocking:
		return 1
	case s.role == sessionhistory.RoleBlocked:
		return 2
	default:
		return 3
	}
}

func (s *sampledSession) blockedFor() time.Duration {
	if len(s.row.blockers) == 0 {
		return 0
	}
	return s.row.wait.time
}

// session returns the row to store. Call it after readDetails and nameAgentJobs.
func (s *sampledSession) session() sessionhistory.Session {
	row := s.row
	session := sessionhistory.Session{
		ID:                   row.sessionID,
		LoginTime:            row.session.loginTime.UTC(),
		Role:                 s.role,
		Head:                 s.head,
		Application:          row.session.application,
		Host:                 row.session.host,
		Login:                row.session.login,
		ClientAddress:        row.clientAddress,
		Database:             row.database,
		Status:               row.status,
		Command:              row.command,
		WaitType:             row.wait.waitType,
		WaitCategory:         row.wait.category(),
		WaitTime:             row.wait.time,
		WaitResource:         row.wait.resource,
		BlockedBy:            row.blockedBy(),
		WorkerActivity:       row.workers,
		RootBlocker:          s.rootBlocker,
		BlockedSessions:      row.blockedSessions,
		GroupBlockedSessions: s.groupBlocked,
		LongestWait:          s.longestWait,
		WaitedFor:            s.waitedFor.String(),
		Duration:             row.duration,
		OpenTransactions:     row.openTransactions,
		TransactionID:        row.transactionID,
		TransactionStart:     row.transactionStart.UTC(),
		IsolationLevel:       isolationLevelName(row.isolationLevel),
		Query:                row.queryText(),
		QueryHash:            row.queryHash,
	}
	if s.head != "" && s.head != sessionhistory.HeadSession {
		session.BlockedSessions++ // this row waits as well
	}
	if s.root != nil {
		session.Root = &sessionhistory.Root{
			Session:     s.root.sessionID,
			Application: s.root.session.application,
			Host:        s.root.session.host,
			Login:       s.root.session.login,
		}
	}
	if !row.sessionOnly {
		session.Request = &sessionhistory.Request{
			ID:           row.requestID,
			Start:        row.requestStart.UTC(),
			CPUTime:      row.cpuTime,
			LogicalReads: row.logicalReads,
			Writes:       row.writes,
		}
	}
	return session
}

func countBlockedSessions(rows []*sessionRow) int {
	blocked := make(map[int]bool)
	for _, row := range rows {
		if len(row.blockers) > 0 {
			blocked[row.sessionID] = true
		}
	}
	return len(blocked)
}

// ReadFailure tells why a read of the session history failed, without the message of the server, which can hold query
// text, and with its error number if it sent one.
func ReadFailure(err error) (reason string, number int) {
	number = int(sqlErrorNumber(err))
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "SQL Server did not answer in time", number
	case isPermissionError(err):
		return "the login has no permission", number
	case number == 18456:
		return "the login failed", number
	case number != 0:
		return "SQL Server returned an error", number
	default:
		return "the connection to SQL Server failed", 0
	}
}
