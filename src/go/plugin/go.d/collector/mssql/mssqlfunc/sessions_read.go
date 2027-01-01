// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/hex"
	"fmt"
	"iter"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	mssqlDriver "github.com/microsoft/go-mssqldb"
)

// sessionReader reads what the sessions of a server do now. The reads are small and joined
// here, milliseconds apart: one statement over the same views loses links of a blocking chain.
//
// A statement that joins with a hash, sorts or groups needs a memory grant, which grows with the number of connections.
// When SQL Server is short of memory for queries, it waits for the grant behind the queries that it should show. So the
// statements only list rows.
type sessionReader struct {
	db     Queryer
	server ServerInfo
	// everyBlocker looks up all sessions that hold the lock a query waits for. That can take hundreds of milliseconds
	// when hundreds of tasks wait for one lock. Without it a query has the one blocker that its request reports. The
	// request of a parallel query reports none, so these are looked up as long as at most maxLockWaitsToName tasks wait.
	everyBlocker bool
}

// DMV datetimes carry no offset. Convert display values on the server, keeping
// the raw datetimes for identity comparisons across reads. SQL Server 2022+
// and Azure expose the server zone ID. Earlier releases supply the current offset.
type sessionQueries struct {
	requests, transactions, info, eventSession string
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
	return sessionQueries{
		requests:     declareZone + fmt.Sprintf(querySessionRequests, timestamp("r.start_time")),
		transactions: declareZone + fmt.Sprintf(querySessionTransactions, timestamp("a.transaction_begin_time")),
		info:         declareZone + fmt.Sprintf(querySessionInfo, timestamp("s.login_time"), timestamp(lastActivity)),
		eventSession: declareZone + fmt.Sprintf(
			queryEventSession,
			timestamp("i.sqlserver_start_time"),
			timestamp("x.create_time"),
		),
	}
}

func (s ServerInfo) sessionQueries() sessionQueries {
	if s.MajorVersion >= majorVersion2022 || s.AzureSQLDatabase || s.AzureSQLManagedInstance {
		return namedZoneSessionQueries
	}
	return fixedOffsetSessionQueries
}

// readSessions returns every user request and every session that blocks or is blocked, ordered by session and request.
// Idle user sessions that hold an open transaction and block nobody are optional.
func (r sessionReader) readSessions(ctx context.Context, idleTransactions bool) ([]*sessionRow, error) {
	// This read has the login times first, and readSessionInfo comes last. What the reads in between return about a
	// session is about the same login when both have the same time. SQL Server uses the numbers of sessions again.
	read, err := r.readRequests(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading requests: %w", err)
	}
	waits, err := r.readWaits(ctx, read)
	if err != nil {
		return nil, err
	}
	transactions, err := r.readTransactions(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading transactions: %w", err)
	}

	var ids []int
	if idleTransactions {
		ids = slices.Collect(maps.Keys(transactions))
	}
	for _, req := range read.requests {
		ids = append(ids, req.sessionID, req.reported)
		for _, b := range waits[req.key].blockers {
			ids = append(ids, b.sessionID)
		}
	}
	sessions, err := r.readSessionInfo(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("reading sessions: %w", err)
	}
	// Compare the raw local times for equality, never order them across a clock change.
	replaced := make(map[int]bool)
	for id, session := range sessions {
		if login, ok := read.logins[id]; !ok || !session.loginLocal.Equal(login) {
			replaced[id] = true
			delete(sessions, id)
		}
	}

	var rows []*sessionRow
	blocking := make(map[int]bool)
	hasRequest := make(map[int]bool)
	for _, req := range read.requests {
		session := sessions[req.sessionID]
		if session == nil {
			continue
		}
		row, waits := &req.sessionRow, waits[req.key]
		row.session = session
		row.blockers = orderBlockers(row.sessionID, sessionBlocker{req.reported, row.wait}, waits.blockers, replaced)
		row.moreBlockers = waits.moreBlockers
		if len(row.blockers) > 0 {
			row.wait = row.blockers[0].wait
		}
		row.workers = waits.workers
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
		_, open := transactions[id]
		idleTransaction := idleTransactions && session.userProcess && session.sleeping() &&
			session.openTransactions > 0 && open
		if blocking[id] || idleTransaction {
			rows = append(rows, session.rowWithoutRequest(id))
		}
	}
	rows = slices.DeleteFunc(rows, func(row *sessionRow) bool {
		return !row.session.userProcess && !blocking[row.sessionID] && len(row.blockers) == 0
	})
	for _, row := range rows {
		if txn, ok := transactions[row.sessionID]; ok {
			row.transactionStart, row.transactionID = txn.start, txn.id
		}
	}
	slices.SortFunc(rows, compareSessionRows)
	return rows, nil
}

// requestKey identifies a request. Requests on a non-MARS connection all have the ID 0. The task address tells apart
// two that started in the same tick of a datetime.
type requestKey struct {
	requestID
	start            time.Time
	connection, task string
}

type readRequest struct {
	sessionRow
	key      requestKey
	reported int // blocker ID
}

// requestsRead is what one batch reads.
type requestsRead struct {
	logins   map[int]time.Time // local, without a time zone
	requests []*readRequest
	parallel parallelQueries
}

// Without the server state grant the first two views show only the own session, and the others fail.
const querySessionRequests = `
SET NOCOUNT ON;
SELECT s.session_id, s.login_time
FROM sys.dm_exec_sessions AS s;

SELECT %s,
  r.session_id, r.request_id, r.start_time, r.status, r.command, r.sql_handle,
  r.statement_start_offset, r.statement_end_offset, r.database_id, r.blocking_session_id,
  r.wait_type, r.wait_time, r.wait_resource, r.open_transaction_count, r.cpu_time,
  r.logical_reads, r.writes, r.transaction_isolation_level,
  CONVERT(varchar(18), r.query_hash, 1), r.total_elapsed_time, r.connection_id, r.task_address
FROM sys.dm_exec_requests AS r
WHERE r.session_id <> @@SPID;
` + queryParallelTasks

func (r sessionReader) readRequests(ctx context.Context) (*requestsRead, error) {
	read := &requestsRead{
		logins: make(map[int]time.Time),
	}
	err := forEachResult(ctx, r.db, slices.Concat([]func(*sql.Rows) error{
		func(rows *sql.Rows) error {
			var id int
			var login time.Time
			if err := rows.Scan(&id, &login); err != nil {
				return err
			}
			read.logins[id] = login
			return nil
		},
		func(rows *sql.Rows) error {
			request, err := scanRequest(rows)
			if err == nil {
				read.requests = append(read.requests, request)
			}
			return err
		},
	}, read.parallel.scans()), r.server.sessionQueries().requests)
	return read, err
}

func scanRequest(rows *sql.Rows) (*readRequest, error) {
	var row readRequest
	var requestStart, startLocal sql.NullTime
	var connection, task []byte
	var elapsedMs int64
	var status, command, waitType, resource, queryHash sql.NullString
	var handle []byte
	var startOffset, endOffset, databaseID, blockedBy, waitMs, transactions, cpuMs, isolation sql.NullInt64
	if err := rows.Scan(
		&requestStart, &row.sessionID, &row.requestID, &startLocal, &status, &command, &handle,
		&startOffset, &endOffset, &databaseID, &blockedBy, &waitType, &waitMs, &resource,
		&transactions, &cpuMs, &row.logicalReads, &row.writes, &isolation, &queryHash,
		&elapsedMs, &connection, &task,
	); err != nil {
		return nil, err
	}
	row.key = requestKey{requestID{row.sessionID, row.requestID}, startLocal.Time, string(connection), string(task)}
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
	row.reported = int(blockedBy.Int64)
	row.cpuTime = milliseconds(cpuMs.Int64)
	row.isolationLevel = int(isolation.Int64)
	row.queryHash = queryHash.String
	row.databaseID = int(databaseID.Int64)
	row.openTransactions = int(transactions.Int64)
	row.textKey = newSessionTextKey(handle, int(startOffset.Int64), int(endOffset.Int64))
	return &row, nil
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
	start time.Time
	id    int64
}

const querySessionTransactions = `
SET NOCOUNT ON;
SELECT s.transaction_id, s.session_id
FROM sys.dm_tran_session_transactions AS s
WHERE s.session_id <> @@SPID;

IF @@ROWCOUNT > 0
  SELECT a.transaction_id, %s
  FROM sys.dm_tran_active_transactions AS a;
`

// readTransactions returns the oldest open transaction of each session that has one. Transaction IDs only grow, so it is
// the one with the lowest ID.
func (r sessionReader) readTransactions(ctx context.Context) (map[int]sessionTransaction, error) {
	sessions := make(map[int64][]int) // a bound transaction has several
	oldest := make(map[int]sessionTransaction)
	err := forEachResult(ctx, r.db, []func(*sql.Rows) error{
		func(rows *sql.Rows) error {
			var id int64
			var session int
			if err := rows.Scan(&id, &session); err != nil {
				return err
			}
			sessions[id] = append(sessions[id], session)
			return nil
		},
		func(rows *sql.Rows) error {
			var id int64
			var start sql.NullTime
			if err := rows.Scan(&id, &start); err != nil {
				return err
			}
			for _, session := range sessions[id] {
				if known, ok := oldest[session]; !ok || id < known.id {
					oldest[session] = sessionTransaction{start.Time, id}
				}
			}
			return nil
		},
	}, r.server.sessionQueries().transactions)
	return oldest, err
}

// selectedSessions is a condition for the sessions of a sessionSet. It reads a view once for any number of sessions,
// and has one plan.
const selectedSessions = `SUBSTRING(@sessions, %[1]s.session_id / 8 + 1, 1) & POWER(2, %[1]s.session_id %% 8) <> 0`

// sessionSet returns the argument of selectedSessions: a bit for each session ID, which is a smallint.
func sessionSet(ids iter.Seq[int]) sql.NamedArg {
	set := make([]byte, (math.MaxInt16+1)/8)
	for id := range ids {
		if id > 0 && id <= math.MaxInt16 { // not for the IDs of blockers that are no sessions
			set[id/8] |= 1 << (id % 8)
		}
	}
	return sql.Named("sessions", set)
}

var querySessionInfo = `
SELECT s.session_id, s.is_user_process, s.status, s.login_name, s.host_name, s.program_name,
  s.login_time, s.last_request_start_time, s.last_request_end_time, s.database_id,
  s.open_transaction_count, s.transaction_isolation_level, SYSDATETIMEOFFSET(),
  %s, %s
FROM sys.dm_exec_sessions AS s
WHERE s.session_id <> @@SPID AND ` + strings.ReplaceAll(fmt.Sprintf(selectedSessions, "s"), "%", "%%") + ";\n"

func (r sessionReader) readSessionInfo(ctx context.Context, ids []int) (map[int]*sessionInfo, error) {
	sessions := make(map[int]*sessionInfo)
	err := forEachRow(ctx, r.db, func(rows *sql.Rows) error {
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
	}, r.server.sessionQueries().info, sessionSet(slices.Values(ids)))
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

// nameAgentJobs shows the names of SQL Server Agent jobs in the application names of rows. Call it after all other reads.
func (r sessionReader) nameAgentJobs(ctx context.Context, jobs agentJobNames, rows []*sessionRow) {
	jobs.apply(ctx, r.db, func(yield func(*string) bool) {
		for _, row := range rows {
			if !yield(&row.session.application) {
				return
			}
		}
	})
}

// queryDatabaseNamesByID retrieves database_id to name mappings. READPAST leaves out a
// database that is being created or restored: without it the read waits until that ends.
const queryDatabaseNamesByID = `
SELECT database_id, name
FROM sys.databases WITH (READPAST);
`

func readDatabaseNames(ctx context.Context, db Queryer) (map[int]string, error) {
	names := make(map[int]string)
	err := forEachRow(ctx, db, func(rows *sql.Rows) error {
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

var querySessionConnections = `
SET NOCOUNT ON;
SELECT c.session_id, c.client_net_address, c.last_read,
  CASE WHEN c.most_recent_session_id = c.session_id THEN c.most_recent_sql_handle END
FROM sys.dm_exec_connections AS c
WHERE ` + fmt.Sprintf(selectedSessions, "c") + `;

SELECT s.session_id, s.status, s.login_time, s.last_request_start_time, s.last_request_end_time
FROM sys.dm_exec_sessions AS s
WHERE ` + fmt.Sprintf(selectedSessions, "s") + ";\n"

// readConnections returns the client address of each session and the last text it ran. A session
// with multiple active result sets has several connections; the last used one with a value counts.
func (r sessionReader) readConnections(
	ctx context.Context,
	sessions map[int]*sessionInfo,
) (map[int]sessionConnection, error) {
	type connection struct {
		address  string
		handle   []byte
		lastRead time.Time
	}
	read := make(map[int][]connection)
	connections := make(map[int]sessionConnection)
	err := forEachResult(ctx, r.db, []func(*sql.Rows) error{
		func(rows *sql.Rows) error {
			var id int
			var address sql.NullString
			var lastRead sql.NullTime
			var c connection
			if err := rows.Scan(&id, &address, &lastRead, &c.handle); err != nil {
				return err
			}
			c.address, c.lastRead = address.String, lastRead.Time
			read[id] = append(read[id], c)
			return nil
		},
		func(rows *sql.Rows) error {
			var id int
			var status string
			var login time.Time
			var start, end sql.NullTime
			if err := rows.Scan(&id, &status, &login, &start, &end); err != nil {
				return err
			}
			session := sessions[id]
			if session == nil || !session.loginLocal.Equal(login) {
				return nil
			}
			slices.SortStableFunc(read[id], func(a, b connection) int { return b.lastRead.Compare(a.lastRead) })
			// A session that slept all the time since readSessionInfo ran nothing else.
			slept := strings.EqualFold(status, "sleeping") && start == session.lastRequestStart &&
				end == session.lastRequestEnd
			var out sessionConnection
			for _, c := range read[id] {
				out.clientAddress = cmp.Or(out.clientAddress, c.address)
				if slept {
					out.lastText = cmp.Or(out.lastText, newSessionTextKey(c.handle, 0, 0))
				}
			}
			connections[id] = out
			return nil
		},
	}, querySessionConnections, sessionSet(maps.Keys(sessions)))
	return connections, err
}

// sessionTextBatch is how many texts one statement reads. The statement never changes, so the
// server caches one plan for it.
const sessionTextBatch = 50

var querySessionTexts = buildSessionTextsSQL()

// Use a non-SC collation so SUBSTRING counts UTF-16 code units, even for surrogate pairs.
// A batch can start with a parameter list. The statement after a long one must not be cut off, see tableQueryText.
func buildSessionTextsSQL() string {
	slots := make([]string, sessionTextBatch)
	for i := range slots {
		slots[i] = fmt.Sprintf("(%d, @handle%d, @start%d, @length%d)", i, i, i, i)
	}
	return fmt.Sprintf(`
SET LOCK_TIMEOUT 10;
SELECT k.slot, t.encrypted, SUBSTRING(t.text COLLATE Latin1_General_100_BIN2, k.start,
  CASE WHEN k.length > %d AND t.text LIKE N'(%%' THEN k.length + %d ELSE k.length END)
FROM (VALUES %s) AS k(slot, handle, start, length)
CROSS APPLY sys.dm_exec_sql_text(CONVERT(varbinary(64), NULLIF(k.handle, N''), 2)) AS t;
`, maxQueryTextLength, maxParameterListLength, strings.Join(slots, ", "))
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
	return forEachRow(ctx, r.db, func(result *sql.Rows) error {
		var slot int
		var encrypted sql.NullBool
		var text sql.NullString
		if err := result.Scan(&slot, &encrypted, &text); err != nil {
			return err
		}
		texts[batch[slot]] = sessionText{
			// Cut first: without the spaces around it, a text that was cut could seem to fit.
			sql:       strings.TrimSpace(tableQueryText(text.String)),
			encrypted: encrypted.Bool,
		}
		return nil
	}, querySessionTexts, args...)
}

// isLockTimeout reports that a statement gave up waiting for a lock.
func isLockTimeout(err error) bool {
	return sqlErrorNumber(err) == 1222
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

// elapsed returns the time since start, and false when start is not known.
func elapsed(start, now time.Time) (time.Duration, bool) {
	if start.IsZero() {
		return 0, false
	}
	return max(0, now.Sub(start)), true // a datetime is rounded and can be slightly ahead
}
