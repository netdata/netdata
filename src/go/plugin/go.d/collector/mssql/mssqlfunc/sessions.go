// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	mssqlDriver "github.com/microsoft/go-mssqldb"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

// sessionRow is a request that runs on the server, or a session without one. Session IDs are
// reused, so only the login time and the request start tell a session or a request from an
// earlier one with the same ID. Zero times and empty strings are values the server did not give.
type sessionRow struct {
	sessionID   int
	requestID   int
	sessionOnly bool // no request sampled, even if the session has since started one

	status       string
	command      string
	requestStart time.Time
	duration     time.Duration // since the request started or, for an idle session, since its last request ended
	hasDuration  bool

	wait     sessionWait
	blockers []sessionBlocker // the one that decides the wait and the parent first

	cpuTime        time.Duration
	logicalReads   int64
	writes         int64
	isolationLevel int
	queryHash      string

	session          *sessionInfo
	databaseID       int
	openTransactions int
	transactionStart time.Time // of the oldest open transaction of the session
	transactionID    int64     // of the same transaction

	textKey sessionTextKey

	// Read by readDetails.
	database      string
	clientAddress string
	text          sessionText

	// Set by linkBlockingTree.
	parent          *sessionRow
	blockedSessions int // sessions below this row in the tree
}

type sessionWait struct {
	waitType string // empty when nothing is waited for
	time     time.Duration
	resource string
}

// sessionBlocker is a session that another one waits for. A negative ID is one of the values
// that SQL Server reports when it cannot name the session, or unknownBlocker.
type sessionBlocker struct {
	sessionID int
	wait      sessionWait
}

type sessionText struct {
	sql       string // empty when the server has none, such as for most system requests
	encrypted bool
	locked    bool // the module that holds the text is being changed
}

type sessionTextKey struct {
	handle string // hexadecimal
	start  int    // first character, from 1
	length int
}

// sessionReader reads what the sessions of a server do now. The reads are small and joined
// here, milliseconds apart: one statement over the same views loses links of a blocking chain.
// Sessions and connections are looked up by ID, so idle connections do not slow the reads.
type sessionReader struct {
	db     Queryer
	server ServerInfo
}

// DMV datetimes carry no offset. Convert display values on the server, keeping
// the raw datetimes for identity comparisons across reads. SQL Server 2022+
// and Azure expose the server zone ID. Earlier releases supply the current offset.
type sessionQueries struct {
	requests, transactions, info, oldestTransaction, blockedProcessSession string
}

var (
	namedZoneSessionQueries = buildSessionQueries(
		"DECLARE @zone sysname = CURRENT_TIMEZONE_ID();",
		"%s AT TIME ZONE @zone",
	)
	fixedOffsetSessionQueries = buildSessionQueries(
		"DECLARE @zone int = DATEPART(tz, SYSDATETIMEOFFSET());",
		"TODATETIMEOFFSET(%s, @zone)",
	)
)

func buildSessionQueries(declareZone, format string) sessionQueries {
	timestamp := func(column string) string { return fmt.Sprintf(format, column) }
	const lastActivity = "CASE WHEN s.status = N'sleeping' THEN s.last_request_end_time ELSE s.last_request_start_time END"
	const transactionStart = "MIN(a.transaction_begin_time)"
	return sessionQueries{
		requests:          declareZone + fmt.Sprintf(querySessionRequests, timestamp("r.start_time")),
		transactions:      declareZone + fmt.Sprintf(querySessionTransactions, timestamp(transactionStart)),
		info:              declareZone + fmt.Sprintf(querySessionInfo, timestamp("s.login_time"), timestamp(lastActivity), sessionIDSlots),
		oldestTransaction: declareZone + fmt.Sprintf(queryOldestTransaction, timestamp(transactionStart)),
		blockedProcessSession: declareZone + fmt.Sprintf(
			queryBlockedProcessSession,
			timestamp("i.sqlserver_start_time"),
			timestamp("x.create_time"),
		),
	}
}

func (s ServerInfo) sessionQueries() sessionQueries {
	if s.MajorVersion >= 16 || s.AzureSQLDatabase || s.AzureSQLManagedInstance {
		return namedZoneSessionQueries
	}
	return fixedOffsetSessionQueries
}

// readSessions returns every user request, every session that blocks or is blocked, and every
// idle user session that holds an open transaction, ordered by session and request.
func (r sessionReader) readSessions(ctx context.Context) ([]*sessionRow, error) {
	// Even when the coordinator names no blocker, a parallel worker may be waiting.
	// Read these first. Unlike requests, this DMV fails on a missing server state grant.
	waits, err := r.readBlockedTasks(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading waiting tasks: %w", err)
	}
	return r.readSessionRows(ctx, waits, true)
}

// readSessionRows returns the sessions of readSessions for the waits of tasks that were read before. Idle sessions that
// only hold an open transaction are optional.
func (r sessionReader) readSessionRows(
	ctx context.Context,
	waits map[requestKey][]observedBlocker,
	idleTransactions bool,
) ([]*sessionRow, error) {
	requests, err := r.readRequests(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading requests: %w", err)
	}
	transactions, err := r.readTransactions(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading transactions: %w", err)
	}

	var ids []int
	if idleTransactions {
		ids = slices.Collect(maps.Keys(transactions))
	}
	for _, req := range requests {
		ids = append(ids, req.sessionID)
		if req.reported.sessionID > 0 {
			ids = append(ids, req.reported.sessionID)
		}
		for _, b := range waits[req.key] {
			if b.sessionID > 0 {
				ids = append(ids, b.sessionID)
			}
		}
	}
	sessions, err := r.readSessionInfo(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("reading sessions: %w", err)
	}

	// Reject observations from a previous login before a waiter can promote an unrelated
	// session to a blocker. Compare the raw local times for equality, never order them
	// across a clock change.
	var rows []*sessionRow
	blocking := make(map[int]bool)
	hasRequest := make(map[int]bool)
	for _, req := range requests {
		session := sessions[req.sessionID]
		if session == nil || !session.loginLocal.Equal(req.loginLocal) {
			continue
		}
		row := &req.sessionRow
		row.session = session
		row.blockers = orderBlockers(row.sessionID, req.reported, waits[req.key], sessions)
		if len(row.blockers) > 0 {
			row.wait = row.blockers[0].wait
		}
		for _, b := range row.blockers {
			if b.sessionID > 0 {
				blocking[b.sessionID] = true
			}
		}
		hasRequest[row.sessionID] = true
		rows = append(rows, row)
	}
	for id, session := range sessions {
		if hasRequest[id] {
			continue
		}
		txn, ok := transactions[id]
		idleTransaction := idleTransactions && session.userProcess && session.sleeping() &&
			session.openTransactions > 0 && ok && txn.loginLocal.Equal(session.loginLocal)
		if blocking[id] || idleTransaction {
			rows = append(rows, session.rowWithoutRequest(id))
		}
	}
	rows = slices.DeleteFunc(rows, func(row *sessionRow) bool {
		return !row.session.userProcess && !blocking[row.sessionID] && len(row.blockers) == 0
	})
	for _, row := range rows {
		if txn, ok := transactions[row.sessionID]; ok && txn.loginLocal.Equal(row.session.loginLocal) {
			row.transactionStart, row.transactionID = txn.start.Time, txn.id
		}
	}
	slices.SortFunc(rows, compareSessionRows)
	return rows, nil
}

func compareSessionRows(a, b *sessionRow) int {
	return cmp.Or(cmp.Compare(a.sessionID, b.sessionID), cmp.Compare(a.requestID, b.requestID))
}

// parentSessionID is the session that the row waits for, or 0 when there is none to name.
func (r *sessionRow) parentSessionID() int {
	if len(r.blockers) == 0 {
		return 0
	}
	return max(0, r.blockers[0].sessionID)
}

// latchOwnerNotTracked is the blocker ID of a wait for an asynchronous action, such as reading a
// page from disk. It is common and does not mean that another session blocks this one.
const latchOwnerNotTracked = -5

// isBlocker reports whether the blocker ID of a waiting session names something else that blocks it.
func isBlocker(id, waiting int) bool {
	return id != 0 && id != latchOwnerNotTracked && id != waiting
}

// orderBlockers merges the blocker that a request reports with those its tasks wait for. The
// first one decides the wait to show: a session that can be named goes before one that cannot,
// then the reported one, then the longest wait. A blocked parallel query reports no blocker and
// a parallelism wait, so only its tasks show what it waits for.
func orderBlockers(
	sessionID int, reported observedBlocker, workers []observedBlocker, sessions map[int]*sessionInfo,
) []sessionBlocker {
	slices.SortStableFunc(workers, func(a, b observedBlocker) int {
		return cmp.Or(cmp.Compare(b.wait.time, a.wait.time), cmp.Compare(a.sessionID, b.sessionID))
	})
	blockers := make([]sessionBlocker, 0, len(workers))
	seen := make(map[int]bool)
	add := func(b observedBlocker) {
		id := b.sessionID
		if !isBlocker(id, sessionID) || seen[id] { // workers can also wait for others of the same session
			return
		}
		if owner := sessions[id]; owner != nil && !owner.loginLocal.Equal(b.loginLocal.Time) {
			return
		}
		seen[id] = true
		blockers = append(blockers, b.sessionBlocker)
	}
	add(reported)
	for _, b := range workers {
		add(b)
	}
	slices.SortStableFunc(blockers, func(a, b sessionBlocker) int {
		switch {
		case a.sessionID > 0 && b.sessionID < 0:
			return -1
		case a.sessionID < 0 && b.sessionID > 0:
			return 1
		default:
			return 0
		}
	})
	return blockers
}

// Requests on a non-MARS connection reuse request ID 0. Match the coordinator at both
// observations, including its task address for requests starting in the same datetime tick.
type requestKey struct {
	sessionID, requestID int
	start                time.Time
	connection, task     string
}

type observedBlocker struct {
	sessionBlocker
	loginLocal sql.NullTime // null for a negative blocker or one that disappeared
}

type requestSample struct {
	sessionRow
	key        requestKey
	loginLocal time.Time
	reported   observedBlocker
}

// A worker's task address differs from its coordinator's. Resolve the worker's request
// first. A task that has already gone cannot safely be assumed to belong to request 0.
// Build the hash tables from the narrow rows. Hashing or sorting the wide wait
// descriptions instead can put the memory grant over the small-query threshold.
const querySessionBlockedTasks = `
SELECT w.session_id, t.request_id, w.blocking_session_id, w.wait_type,
  w.wait_duration_ms, w.resource_description, r.start_time, r.connection_id, r.task_address, b.login_time
FROM sys.dm_exec_sessions AS b
RIGHT HASH JOIN (
  sys.dm_exec_requests AS r
  INNER HASH JOIN sys.dm_os_tasks AS t ON r.session_id = t.session_id AND r.request_id = t.request_id
  INNER HASH JOIN sys.dm_os_waiting_tasks AS w ON t.task_address = w.waiting_task_address AND t.session_id = w.session_id
) ON b.session_id = w.blocking_session_id
WHERE w.blocking_session_id IS NOT NULL AND w.blocking_session_id <> w.session_id;
`

func (r sessionReader) readBlockedTasks(ctx context.Context) (map[requestKey][]observedBlocker, error) {
	waits := make(map[requestKey][]observedBlocker)
	err := r.query(ctx, func(rows *sql.Rows) error {
		var key requestKey
		var blocker observedBlocker
		var connection, task []byte
		var waitType, resource sql.NullString
		var waitMs sql.NullInt64
		if err := rows.Scan(&key.sessionID, &key.requestID, &blocker.sessionID, &waitType, &waitMs, &resource,
			&key.start, &connection, &task, &blocker.loginLocal); err != nil {
			return err
		}
		blocker.wait = sessionWait{
			waitType: waitType.String,
			time:     milliseconds(waitMs.Int64),
			resource: resource.String,
		}
		key.connection, key.task = string(connection), string(task)
		waits[key] = append(waits[key], blocker)
		return nil
	}, querySessionBlockedTasks)
	return waits, err
}

// The login times identify each end of the edge across the separate DMV reads.
const querySessionRequests = `
SELECT %s,
  r.session_id, r.request_id, r.start_time, r.status, r.command, r.sql_handle,
  r.statement_start_offset, r.statement_end_offset, r.database_id, r.blocking_session_id,
  r.wait_type, r.wait_time, r.wait_resource, r.open_transaction_count, r.cpu_time,
  r.logical_reads, r.writes, r.transaction_isolation_level,
  CONVERT(varchar(18), r.query_hash, 1), r.total_elapsed_time, r.connection_id, r.task_address,
  s.login_time, b.login_time
FROM sys.dm_exec_requests AS r
INNER HASH JOIN sys.dm_exec_sessions AS s ON s.session_id = r.session_id
LEFT HASH JOIN sys.dm_exec_sessions AS b ON b.session_id = r.blocking_session_id
WHERE r.session_id <> @@SPID;
`

func (r sessionReader) readRequests(ctx context.Context) ([]*requestSample, error) {
	var requests []*requestSample
	err := r.query(ctx, func(rows *sql.Rows) error {
		var row requestSample
		var requestStart, startLocal, blockingLogin sql.NullTime
		var connection, task []byte
		var elapsedMs int64
		var status, command, waitType, resource, queryHash sql.NullString
		var handle []byte
		var startOffset, endOffset, databaseID, blockedBy, waitMs, transactions, cpuMs, isolation sql.NullInt64
		if err := rows.Scan(
			&requestStart, &row.sessionID, &row.requestID, &startLocal, &status, &command, &handle,
			&startOffset, &endOffset, &databaseID, &blockedBy, &waitType, &waitMs, &resource,
			&transactions, &cpuMs, &row.logicalReads, &row.writes, &isolation, &queryHash,
			&elapsedMs, &connection, &task, &row.loginLocal, &blockingLogin,
		); err != nil {
			return err
		}
		row.key = requestKey{row.sessionID, row.requestID, startLocal.Time, string(connection), string(task)}
		row.status = status.String
		row.command = command.String
		row.requestStart = requestStart.Time
		// The server measures elapsed milliseconds independently of local clock changes.
		row.duration, row.hasDuration = milliseconds(elapsedMs), elapsedMs >= 0
		if waitType.String != "" {
			row.wait = sessionWait{
				waitType: waitType.String,
				time:     milliseconds(waitMs.Int64),
				resource: resource.String,
			}
		}
		row.reported = observedBlocker{
			sessionBlocker: sessionBlocker{sessionID: int(blockedBy.Int64), wait: row.wait},
			loginLocal:     blockingLogin,
		}
		row.cpuTime = milliseconds(cpuMs.Int64)
		row.isolationLevel = int(isolation.Int64)
		row.queryHash = queryHash.String
		row.databaseID = int(databaseID.Int64)
		row.openTransactions = int(transactions.Int64)
		row.textKey = newSessionTextKey(handle, int(startOffset.Int64), int(endOffset.Int64))
		requests = append(requests, &row)
		return nil
	}, r.server.sessionQueries().requests)
	return requests, err
}

type sessionInfo struct {
	userProcess      bool
	status           string
	login            string
	host             string
	application      string
	loginLocal       time.Time
	lastRequestStart sql.NullTime
	lastRequestEnd   sql.NullTime
	now              time.Time
	loginTime        time.Time
	lastActivity     sql.NullTime // last end when sleeping, otherwise last start
	databaseID       int
	openTransactions int
	isolationLevel   int
}

func (s *sessionInfo) sleeping() bool { return strings.EqualFold(s.status, "sleeping") }

// rowWithoutRequest is the row of a session of which no request was read.
func (s *sessionInfo) rowWithoutRequest(id int) *sessionRow {
	row := &sessionRow{
		sessionID:        id,
		sessionOnly:      true,
		session:          s,
		status:           s.status,
		isolationLevel:   s.isolationLevel,
		databaseID:       s.databaseID,
		openTransactions: s.openTransactions,
	}
	// A blocker can start work after the request read. Its batch is not evidence of
	// the current statement. Leave request-only counters and text absent.
	switch {
	case s.sleeping():
		row.duration, row.hasDuration = elapsed(s.lastActivity.Time, s.now)
	case strings.EqualFold(s.status, "running"):
		row.requestStart = s.lastActivity.Time
		row.duration, row.hasDuration = elapsed(row.requestStart, s.now)
	}
	return row
}

type sessionTransaction struct {
	start      sql.NullTime
	loginLocal time.Time
	id         int64
}

// Transaction IDs only grow, so the lowest one belongs to the oldest transaction. The join hint keeps the
// cost in line with the number of transactions: the server expects few of them and would read the second
// view once for each.
const querySessionTransactions = `
SELECT s.session_id, %s, owner.login_time, MIN(a.transaction_id)
FROM sys.dm_tran_session_transactions AS s
INNER HASH JOIN sys.dm_tran_active_transactions AS a ON a.transaction_id = s.transaction_id
INNER HASH JOIN sys.dm_exec_sessions AS owner ON owner.session_id = s.session_id
WHERE s.session_id <> @@SPID
GROUP BY s.session_id, owner.login_time;
`

// readTransactions returns the oldest open transaction of each session that has one.
func (r sessionReader) readTransactions(ctx context.Context) (map[int]sessionTransaction, error) {
	starts := make(map[int]sessionTransaction)
	err := r.query(ctx, func(rows *sql.Rows) error {
		var id int
		var txn sessionTransaction
		if err := rows.Scan(&id, &txn.start, &txn.loginLocal, &txn.id); err != nil {
			return err
		}
		starts[id] = txn
		return nil
	}, r.server.sessionQueries().transactions)
	return starts, err
}

// sessionIDBatch is how many sessions one statement looks up. The statements never change, so
// the server caches one plan for each. The views have no index on the ID: the join hint makes
// the server read them once, not once for every ID.
const sessionIDBatch = 100

var (
	sessionIDSlots = func() string {
		slots := make([]string, sessionIDBatch)
		for i := range slots {
			slots[i] = fmt.Sprintf("(@id%d)", i)
		}
		return strings.Join(slots, ", ")
	}()

	querySessionConnections = fmt.Sprintf(`
SELECT c.session_id, c.client_net_address,
  CASE WHEN c.most_recent_session_id = c.session_id AND s.status = N'sleeping' THEN c.most_recent_sql_handle END,
  s.login_time, s.last_request_start_time, s.last_request_end_time
FROM (VALUES %s) AS k(id)
INNER HASH JOIN sys.dm_exec_connections AS c ON c.session_id = k.id
INNER HASH JOIN sys.dm_exec_sessions AS s ON s.session_id = c.session_id
ORDER BY c.session_id, c.last_read DESC;
`, sessionIDSlots)
)

const querySessionInfo = `
SELECT s.session_id, s.is_user_process, s.status, s.login_name, s.host_name, s.program_name,
  s.login_time, s.last_request_start_time, s.last_request_end_time, s.database_id,
  s.open_transaction_count, s.transaction_isolation_level, SYSDATETIMEOFFSET(),
  %s, %s
FROM (VALUES %s) AS k(id)
INNER HASH JOIN sys.dm_exec_sessions AS s ON s.session_id = k.id
WHERE s.session_id <> @@SPID;
`

func (r sessionReader) readSessionInfo(ctx context.Context, ids []int) (map[int]*sessionInfo, error) {
	sessions := make(map[int]*sessionInfo)
	err := r.queryByID(ctx, func(rows *sql.Rows) error {
		var id int
		var session sessionInfo
		var login, host, application sql.NullString
		var databaseID, transactions, isolation sql.NullInt64
		if err := rows.Scan(
			&id, &session.userProcess, &session.status, &login, &host, &application,
			&session.loginLocal, &session.lastRequestStart, &session.lastRequestEnd, &databaseID,
			&transactions, &isolation, &session.now, &session.loginTime, &session.lastActivity,
		); err != nil {
			return err
		}
		session.login = login.String
		session.host = host.String
		session.application = application.String
		session.databaseID = int(databaseID.Int64)
		session.openTransactions = int(transactions.Int64)
		session.isolationLevel = int(isolation.Int64)
		sessions[id] = &session
		return nil
	}, r.server.sessionQueries().info, ids)
	return sessions, err
}

// readDetails adds what costs a lookup per row, so call it only with the rows to show.
func (r sessionReader) readDetails(ctx context.Context, rows []*sessionRow) error {
	if len(rows) == 0 {
		return nil
	}
	names, err := readDatabaseNames(ctx, r.db)
	if err != nil {
		return fmt.Errorf("reading database names: %w", err)
	}
	sessions := make(map[int]*sessionInfo, len(rows))
	for _, row := range rows {
		sessions[row.sessionID] = row.session
	}
	connections, err := r.readConnections(ctx, sessions)
	if err != nil {
		return fmt.Errorf("reading connections: %w", err)
	}
	for _, row := range rows {
		row.database = names[row.databaseID]
		row.clientAddress = connections[row.sessionID].clientAddress
		if row.sessionOnly && row.session.sleeping() {
			row.textKey = connections[row.sessionID].lastText
		}
	}
	return r.readTexts(ctx, rows)
}

func readDatabaseNames(ctx context.Context, db Queryer) (map[int]string, error) {
	names := make(map[int]string)
	err := sessionReader{
		db: db,
	}.query(ctx, func(rows *sql.Rows) error {
		var id int
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return err
		}
		names[id] = name
		return nil
	}, queryDatabaseNamesByID)
	return names, err
}

type sessionConnection struct {
	clientAddress string
	lastText      sessionTextKey
}

// readConnections returns the client address of each session and the last text it ran. A session
// with multiple active result sets has several connections; the last used one with a value counts.
func (r sessionReader) readConnections(ctx context.Context, sessions map[int]*sessionInfo) (map[int]sessionConnection, error) {
	connections := make(map[int]sessionConnection)
	err := r.queryByID(ctx, func(rows *sql.Rows) error {
		var id int
		var address sql.NullString
		var handle []byte
		var login time.Time
		var start, end sql.NullTime
		if err := rows.Scan(&id, &address, &handle, &login, &start, &end); err != nil {
			return err
		}
		session := sessions[id]
		if session == nil || !session.loginLocal.Equal(login) {
			return nil
		}
		connection := connections[id]
		connection.clientAddress = cmp.Or(connection.clientAddress, address.String)
		// Even a sleeping connection can have completed a new batch since readSessionInfo.
		if start == session.lastRequestStart && end == session.lastRequestEnd {
			connection.lastText = cmp.Or(connection.lastText, newSessionTextKey(handle, 0, 0))
		}
		connections[id] = connection
		return nil
	}, querySessionConnections, slices.Collect(maps.Keys(sessions)))
	return connections, err
}

// sessionTextBatch is how many texts one statement reads. The statement never changes, so the
// server caches one plan for it.
const sessionTextBatch = 50

var querySessionTexts = buildSessionTextsSQL()

// Use a non-SC collation so SUBSTRING counts UTF-16 code units, even for surrogate pairs.
func buildSessionTextsSQL() string {
	slots := make([]string, sessionTextBatch)
	for i := range slots {
		slots[i] = fmt.Sprintf("(%d, @handle%d, @start%d, @length%d)", i, i, i, i)
	}
	return fmt.Sprintf(`
SET LOCK_TIMEOUT 10;
SELECT k.slot, t.encrypted, SUBSTRING(t.text COLLATE Latin1_General_100_BIN2, k.start, k.length)
FROM (VALUES %s) AS k(slot, handle, start, length)
CROSS APPLY sys.dm_exec_sql_text(CONVERT(varbinary(64), NULLIF(k.handle, N''), 2)) AS t;
`, strings.Join(slots, ", "))
}

// readTexts gives the rows their texts. The text of a module cannot be read while a transaction
// that changes the module is open, so the statement gives up on a lock after a few milliseconds.
// The limit ends with the statement. The texts it leaves unread are then read one at a time.
func (r sessionReader) readTexts(ctx context.Context, rows []*sessionRow) error {
	var keys []sessionTextKey
	texts := make(map[sessionTextKey]sessionText)
	for _, row := range rows {
		if _, ok := texts[row.textKey]; !ok && row.textKey != (sessionTextKey{}) {
			texts[row.textKey] = sessionText{}
			keys = append(keys, row.textKey)
		}
	}

	var unread []sessionTextKey
	for batch := range slices.Chunk(keys, sessionTextBatch) {
		err := r.readTextBatch(ctx, batch, texts)
		if isLockTimeout(err) {
			unread = append(unread, batch...)
		} else if err != nil {
			return fmt.Errorf("reading query texts: %w", err)
		}
	}
	locked := make(map[string]bool) // by handle: the statements of a module share its lock
	for _, key := range unread {
		if !locked[key.handle] {
			err := r.readTextBatch(ctx, []sessionTextKey{key}, texts)
			if err != nil && !isLockTimeout(err) {
				return fmt.Errorf("reading query texts: %w", err)
			}
			locked[key.handle] = err != nil
		}
		if locked[key.handle] {
			texts[key] = sessionText{
				locked: true,
			}
		}
	}

	for _, row := range rows {
		row.text = texts[row.textKey]
	}
	return nil
}

func (r sessionReader) readTextBatch(
	ctx context.Context,
	batch []sessionTextKey,
	texts map[sessionTextKey]sessionText,
) error {
	args := make([]any, 0, 3*sessionTextBatch)
	for i := range sessionTextBatch {
		var key sessionTextKey // an unused slot has an empty handle, which matches no text
		if i < len(batch) {
			key = batch[i]
		}
		slot := strconv.Itoa(i)
		args = append(args,
			sql.Named("handle"+slot, mssqlDriver.NVarCharMax(key.handle)),
			sql.Named("start"+slot, key.start),
			sql.Named("length"+slot, key.length),
		)
	}
	return r.query(ctx, func(result *sql.Rows) error {
		var slot int
		var encrypted sql.NullBool
		var text sql.NullString
		if err := result.Scan(&slot, &encrypted, &text); err != nil {
			return err
		}
		texts[batch[slot]] = sessionText{
			// Cut first: without the spaces around it, a text that was cut could seem to fit.
			sql:       strings.TrimSpace(strmutil.TruncateText(text.String, maxQueryTextLength)),
			encrypted: encrypted.Bool,
		}
		return nil
	}, querySessionTexts, args...)
}

// isLockTimeout reports that a statement gave up waiting for a lock.
func isLockTimeout(err error) bool {
	var sqlErr mssqlDriver.Error
	return errors.As(err, &sqlErr) && sqlErr.Number == 1222
}

// newSessionTextKey names the part of a text to read: the statement between the offsets, which
// are in bytes of UTF-16, or the whole text when there are none. An end of -1 is the end of the
// text. The zero key means there is no text.
func newSessionTextKey(handle []byte, startOffset, endOffset int) sessionTextKey {
	if !slices.ContainsFunc(handle, func(b byte) bool { return b != 0 }) {
		return sessionTextKey{}
	}
	key := sessionTextKey{
		handle: hex.EncodeToString(handle),
		start:  1,
		length: maxQueryTextLength + 1, // one more than fits, to tell that the text was cut
	}
	if startOffset > 0 {
		key.start = startOffset/2 + 1
	}
	if endOffset > startOffset {
		key.length = min(key.length, (endOffset-max(startOffset, 0))/2+1)
	}
	return key
}

func (r sessionReader) query(ctx context.Context, scan func(*sql.Rows) error, statement string, args ...any) error {
	rows, err := r.db.QueryContext(ctx, statement, args...)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// queryByID runs a statement over the sessions in sessionIDSlots until all IDs are read.
func (r sessionReader) queryByID(ctx context.Context, scan func(*sql.Rows) error, statement string, ids []int) error {
	ids = slices.Compact(slices.Sorted(slices.Values(ids)))
	for batch := range slices.Chunk(ids, sessionIDBatch) {
		args := make([]any, sessionIDBatch)
		for i := range args {
			id := 0 // an unused slot: no session has this ID
			if i < len(batch) {
				id = batch[i]
			}
			args[i] = sql.Named("id"+strconv.Itoa(i), id)
		}
		if err := r.query(ctx, scan, statement, args...); err != nil {
			return err
		}
	}
	return nil
}

func milliseconds(n int64) time.Duration { return time.Duration(n) * time.Millisecond }

// elapsed returns the time since start, and false when start is not known.
func elapsed(start, now time.Time) (time.Duration, bool) {
	if start.IsZero() {
		return 0, false
	}
	return max(0, now.Sub(start)), true // a datetime is rounded and can be slightly ahead
}
