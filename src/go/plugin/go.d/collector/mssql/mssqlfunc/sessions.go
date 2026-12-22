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
	idle        bool // no request of the session was read
	userProcess bool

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

	login            string
	host             string
	application      string
	loginTime        time.Time
	databaseID       int
	openTransactions int
	transactionStart time.Time // of the oldest open transaction of the session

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
// that SQL Server reports when it cannot name the session.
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
	db Queryer
}

// readSessions returns every user request, every session in a blocking chain, and every idle
// user session that holds an open transaction, ordered by session and request.
func (r sessionReader) readSessions(ctx context.Context) ([]*sessionRow, error) {
	// Waits first. A wait that has ended by the next read is harmless, but a request read before
	// its wait would miss a blocker. This is also the read that reports a missing permission:
	// without it the server lists only the session that asks.
	waits, err := r.readBlockedTasks(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading waiting tasks: %w", err)
	}
	requests, now, err := r.readRequests(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading requests: %w", err)
	}

	transactions, err := r.readTransactions(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading transactions: %w", err)
	}

	blocking := make(map[int]bool)
	for _, row := range requests {
		row.blockers = orderBlockers(row, waits[requestKey{row.sessionID, row.requestID}])
		for _, blocker := range row.blockers {
			if blocker.sessionID > 0 {
				blocking[blocker.sessionID] = true
			}
		}
		if len(row.blockers) > 0 {
			row.wait = row.blockers[0].wait
		}
	}

	ids := slices.Collect(maps.Keys(transactions))
	ids = slices.AppendSeq(ids, maps.Keys(blocking))
	for _, row := range requests {
		ids = append(ids, row.sessionID)
	}
	sessions, err := r.readSessionInfo(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("reading sessions: %w", err)
	}

	var rows []*sessionRow
	hasRequest := make(map[int]bool)
	for _, row := range requests {
		hasRequest[row.sessionID] = true
		session, ok := sessions[row.sessionID]
		if !ok {
			continue // it ended between the reads
		}
		if !session.userProcess && !blocking[row.sessionID] && row.parentSessionID() == 0 {
			continue
		}
		row.userProcess = session.userProcess
		row.login = session.login
		row.host = session.host
		row.application = session.application
		row.loginTime = session.loginTime
		rows = append(rows, row)
	}
	for id, session := range sessions {
		if hasRequest[id] {
			continue
		}
		// A request that started after the requests were read is not in this picture. Its session
		// is listed only when others wait for it.
		if blocking[id] || (session.userProcess && session.openTransactions > 0 && !session.running()) {
			rows = append(rows, session.rowWithoutRequest(id, now))
		}
	}
	for _, row := range rows {
		row.transactionStart = serverTime(transactions[row.sessionID], now)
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

// orderBlockers merges the blocker that a request reports with those its tasks wait for. The
// first one decides the wait to show: a session that can be named goes before one that cannot,
// then the reported one, then the longest wait. A blocked parallel query reports no blocker and
// a parallelism wait, so only its tasks show what it waits for.
func orderBlockers(row *sessionRow, waits []sessionBlocker) []sessionBlocker {
	blockers := slices.Clone(waits)
	slices.SortStableFunc(blockers, func(a, b sessionBlocker) int {
		return cmp.Or(cmp.Compare(b.wait.time, a.wait.time), cmp.Compare(a.sessionID, b.sessionID))
	})
	blockers = slices.Concat(row.blockers, blockers)

	seen := make(map[int]bool)
	blockers = slices.DeleteFunc(blockers, func(b sessionBlocker) bool {
		// A session that waits for itself, as in a parallel plan, is not blocked by another one.
		blocked := b.sessionID != 0 && b.sessionID != latchOwnerNotTracked && b.sessionID != row.sessionID
		if !blocked || seen[b.sessionID] {
			return true
		}
		seen[b.sessionID] = true
		return false
	})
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

type requestKey struct {
	sessionID int
	requestID int
}

// A session runs several requests at once only with multiple active result sets. The request of
// a waiting task comes from its task; request 0 is the only one of every other session.
const querySessionBlockedTasks = `
SELECT w.session_id, ISNULL(t.request_id, 0), w.blocking_session_id, w.wait_type,
  w.wait_duration_ms, w.resource_description
FROM sys.dm_os_waiting_tasks AS w
LEFT JOIN sys.dm_os_tasks AS t ON t.task_address = w.waiting_task_address
WHERE w.session_id IS NOT NULL
  AND w.blocking_session_id IS NOT NULL
  AND w.blocking_session_id <> w.session_id;
`

func (r sessionReader) readBlockedTasks(ctx context.Context) (map[requestKey][]sessionBlocker, error) {
	waits := make(map[requestKey][]sessionBlocker)
	err := r.query(ctx, func(rows *sql.Rows) error {
		var key requestKey
		var blocker sessionBlocker
		var waitType, resource sql.NullString
		var waitMs sql.NullInt64
		if err := rows.Scan(&key.sessionID, &key.requestID, &blocker.sessionID, &waitType, &waitMs, &resource); err != nil {
			return err
		}
		blocker.wait = sessionWait{
			waitType: waitType.String,
			time:     milliseconds(waitMs.Int64),
			resource: resource.String,
		}
		waits[key] = append(waits[key], blocker)
		return nil
	}, querySessionBlockedTasks)
	return waits, err
}

// The session that asks is always listed, so its row carries the server's time even when nothing
// else runs. The views give times in the server's time zone, which SYSDATETIMEOFFSET names.
const querySessionRequests = `
SELECT CASE WHEN r.session_id = @@SPID THEN 1 ELSE 0 END, SYSDATETIMEOFFSET(),
  r.session_id, r.request_id, r.start_time, r.status, r.command, r.sql_handle,
  r.statement_start_offset, r.statement_end_offset, r.database_id, r.blocking_session_id,
  r.wait_type, r.wait_time, r.wait_resource, r.open_transaction_count, r.cpu_time,
  r.logical_reads, r.writes, r.transaction_isolation_level,
  CONVERT(varchar(18), r.query_hash, 1)
FROM sys.dm_exec_requests AS r;
`

func (r sessionReader) readRequests(ctx context.Context) ([]*sessionRow, time.Time, error) {
	var requests []*sessionRow
	var now time.Time
	err := r.query(ctx, func(rows *sql.Rows) error {
		var row sessionRow
		var own bool
		var start sql.NullTime
		var status, command, waitType, resource, queryHash sql.NullString
		var handle []byte
		var startOffset, endOffset, databaseID, blockedBy, waitMs, transactions, cpuMs, isolation sql.NullInt64
		if err := rows.Scan(
			&own, &now, &row.sessionID, &row.requestID, &start, &status, &command, &handle,
			&startOffset, &endOffset, &databaseID, &blockedBy, &waitType, &waitMs, &resource,
			&transactions, &cpuMs, &row.logicalReads, &row.writes, &isolation, &queryHash,
		); err != nil {
			return err
		}
		if own {
			return nil
		}
		row.status = status.String
		row.command = command.String
		row.requestStart = serverTime(start, now)
		row.duration, row.hasDuration = elapsed(row.requestStart, now)
		if waitType.String != "" {
			row.wait = sessionWait{
				waitType: waitType.String,
				time:     milliseconds(waitMs.Int64),
				resource: resource.String,
			}
		}
		row.blockers = []sessionBlocker{{
			sessionID: int(blockedBy.Int64),
			wait:      row.wait,
		}}
		row.cpuTime = milliseconds(cpuMs.Int64)
		row.isolationLevel = int(isolation.Int64)
		row.queryHash = queryHash.String
		row.databaseID = int(databaseID.Int64)
		row.openTransactions = int(transactions.Int64)
		row.textKey = newSessionTextKey(handle, int(startOffset.Int64), int(endOffset.Int64))
		requests = append(requests, &row)
		return nil
	}, querySessionRequests)
	return requests, now, err
}

type sessionInfo struct {
	userProcess      bool
	status           string
	login            string
	host             string
	application      string
	loginTime        time.Time
	lastRequestStart time.Time
	lastRequestEnd   time.Time
	databaseID       int
	openTransactions int
	isolationLevel   int
}

func (s sessionInfo) running() bool { return strings.EqualFold(s.status, "running") }

// rowWithoutRequest is the row of a session of which no request was read.
func (s sessionInfo) rowWithoutRequest(id int, now time.Time) *sessionRow {
	row := &sessionRow{
		sessionID:        id,
		idle:             true,
		userProcess:      s.userProcess,
		status:           s.status,
		isolationLevel:   s.isolationLevel,
		login:            s.login,
		host:             s.host,
		application:      s.application,
		loginTime:        s.loginTime,
		databaseID:       s.databaseID,
		openTransactions: s.openTransactions,
	}
	since := s.lastRequestEnd
	if s.running() {
		since = s.lastRequestStart
	}
	row.duration, row.hasDuration = elapsed(since, now)
	return row
}

// The join hint keeps the cost in line with the number of transactions: the server expects few of
// them and would read the second view once for each.
const querySessionTransactions = `
SELECT s.session_id, MIN(a.transaction_begin_time)
FROM sys.dm_tran_session_transactions AS s
INNER HASH JOIN sys.dm_tran_active_transactions AS a ON a.transaction_id = s.transaction_id
WHERE s.session_id <> @@SPID
GROUP BY s.session_id;
`

// readTransactions returns the start of the oldest open transaction of each session that has one.
func (r sessionReader) readTransactions(ctx context.Context) (map[int]sql.NullTime, error) {
	starts := make(map[int]sql.NullTime)
	err := r.query(ctx, func(rows *sql.Rows) error {
		var id int
		var start sql.NullTime
		if err := rows.Scan(&id, &start); err != nil {
			return err
		}
		starts[id] = start
		return nil
	}, querySessionTransactions)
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

	querySessionInfo = fmt.Sprintf(`
SELECT s.session_id, s.is_user_process, s.status, s.login_name, s.host_name, s.program_name,
  s.login_time, s.last_request_start_time, s.last_request_end_time, s.database_id,
  s.open_transaction_count, s.transaction_isolation_level, SYSDATETIMEOFFSET()
FROM (VALUES %s) AS k(id)
INNER HASH JOIN sys.dm_exec_sessions AS s ON s.session_id = k.id
WHERE s.session_id <> @@SPID;
`, sessionIDSlots)

	querySessionConnections = fmt.Sprintf(`
SELECT c.session_id, c.client_net_address, c.most_recent_sql_handle
FROM (VALUES %s) AS k(id)
INNER HASH JOIN sys.dm_exec_connections AS c ON c.session_id = k.id
ORDER BY c.session_id, c.last_read DESC;
`, sessionIDSlots)
)

func (r sessionReader) readSessionInfo(ctx context.Context, ids []int) (map[int]sessionInfo, error) {
	sessions := make(map[int]sessionInfo)
	err := r.queryByID(ctx, func(rows *sql.Rows) error {
		var id int
		var session sessionInfo
		var login, host, application sql.NullString
		var loginTime, lastRequestStart, lastRequestEnd sql.NullTime
		var databaseID, transactions, isolation sql.NullInt64
		var now time.Time
		if err := rows.Scan(
			&id, &session.userProcess, &session.status, &login, &host, &application,
			&loginTime, &lastRequestStart, &lastRequestEnd, &databaseID,
			&transactions, &isolation, &now,
		); err != nil {
			return err
		}
		session.login = login.String
		session.host = host.String
		session.application = application.String
		session.loginTime = serverTime(loginTime, now)
		session.lastRequestStart = serverTime(lastRequestStart, now)
		session.lastRequestEnd = serverTime(lastRequestEnd, now)
		session.databaseID = int(databaseID.Int64)
		session.openTransactions = int(transactions.Int64)
		session.isolationLevel = int(isolation.Int64)
		sessions[id] = session
		return nil
	}, querySessionInfo, ids)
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
	var ids []int
	for _, row := range rows {
		ids = append(ids, row.sessionID)
	}
	connections, err := r.readConnections(ctx, ids)
	if err != nil {
		return fmt.Errorf("reading connections: %w", err)
	}
	for _, row := range rows {
		row.database = names[row.databaseID]
		row.clientAddress = connections[row.sessionID].clientAddress
		if row.idle {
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
func (r sessionReader) readConnections(ctx context.Context, ids []int) (map[int]sessionConnection, error) {
	connections := make(map[int]sessionConnection)
	err := r.queryByID(ctx, func(rows *sql.Rows) error {
		var id int
		var address sql.NullString
		var handle []byte
		if err := rows.Scan(&id, &address, &handle); err != nil {
			return err
		}
		connection := connections[id]
		connection.clientAddress = cmp.Or(connection.clientAddress, address.String)
		connection.lastText = cmp.Or(connection.lastText, newSessionTextKey(handle, 0, 0))
		connections[id] = connection
		return nil
	}, querySessionConnections, ids)
	return connections, err
}

// sessionTextBatch is how many texts one statement reads. The statement never changes, so the
// server caches one plan for it.
const sessionTextBatch = 50

var querySessionTexts = buildSessionTextsSQL()

func buildSessionTextsSQL() string {
	slots := make([]string, sessionTextBatch)
	for i := range slots {
		slots[i] = fmt.Sprintf("(%d, @handle%d, @start%d, @length%d)", i, i, i, i)
	}
	return fmt.Sprintf(`
SET LOCK_TIMEOUT 10;
SELECT k.slot, t.encrypted, SUBSTRING(t.text, k.start, k.length)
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

// serverTime reads a datetime, which has no time zone, in the time zone of now.
func serverTime(t sql.NullTime, now time.Time) time.Time {
	if !t.Valid {
		return time.Time{}
	}
	v := t.Time
	return time.Date(v.Year(), v.Month(), v.Day(), v.Hour(), v.Minute(), v.Second(), v.Nanosecond(), now.Location())
}

// elapsed returns the time since start, and false when start is not known.
func elapsed(start, now time.Time) (time.Duration, bool) {
	if start.IsZero() {
		return 0, false
	}
	return max(0, now.Sub(start)), true // a datetime is rounded and can be slightly ahead
}
