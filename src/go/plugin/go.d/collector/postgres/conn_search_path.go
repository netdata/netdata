// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc"
)

// catalogConnector opens the sessions of a pool. The queries name PostgreSQL's own functions, operators, types and
// catalogs without a schema, so its sessions look names up in pg_catalog only (pgfunc.CatalogSearchPath), whatever
// search_path the server, the database or the role sets and whatever objects the other schemas hold.
//
// The driver connects without the path, so the path has no part in which server of the DSN answers, or how fast. A
// session that keeps its settings then sets the path once. A connection pooler can run each transaction on another
// backend, so through a pooler every statement runs in a transaction that sets the path (localPathConn).
type catalogConnector struct {
	// config returns the settings of a new connection.
	config  func() (*pgx.ConnConfig, error)
	options []stdlib.OptionOpenDB
}

func (catalogConnector) Driver() driver.Driver { return stdlib.GetDefaultDriver() }

func (c catalogConnector) Connect(ctx context.Context) (driver.Conn, error) {
	cfg, err := c.config()
	if err != nil {
		return nil, err
	}
	cfg = cfg.Copy()
	// The session does not use a path of the DSN, and a pooler can refuse the connection because of it.
	delete(cfg.RuntimeParams, "search_path")
	checkServerOnCatalogPath(cfg)

	start := time.Now()
	session, err := stdlib.GetConnector(*cfg, c.options...).Connect(ctx)
	if err != nil {
		return nil, err
	}
	keepsPath, err := setCatalogPath(ctx, session.(*stdlib.Conn).Conn().PgConn(), start)
	if err != nil {
		_ = session.Close()
		return nil, fmt.Errorf("setting the search_path of a new session: %w", err)
	}
	if !keepsPath {
		return newLocalPathConn(ctx, session)
	}
	return markedConn{session}, nil
}

// checkServerOnCatalogPath makes the check that target_session_attrs asks for look names up in pg_catalog. The driver
// calls pg_is_in_recovery() without a schema while it connects, before anything is known about the session's path.
func checkServerOnCatalogPath(cfg *pgx.ConnConfig) {
	check := cfg.ValidateConnect
	if check == nil {
		return
	}
	cfg.ValidateConnect = func(ctx context.Context, conn *pgconn.PgConn) error {
		if _, err := conn.Exec(ctx, onCatalogPath(markStatement("BEGIN"))).ReadAll(); err != nil {
			return err
		}
		checkErr := check(ctx, conn)
		// The driver can keep a server that it does not prefer, so the transaction ends in any case. It tells such a
		// server by the type of the error, so the error stays as it is.
		_, err := conn.Exec(ctx, markStatement("COMMIT")).ReadAll()
		if checkErr != nil {
			return checkErr
		}
		return err
	}
}

// onCatalogPath adds the path to the statement that begins a transaction, in one message and so in one round trip.
func onCatalogPath(begin string) string {
	return begin + "; " + markStatement(pgfunc.CatalogSearchPathSQL)
}

// The session has no safe path yet when these queries run, so they qualify every name.
const (
	backendSQL = `SELECT a.pid,
       EXTRACT(EPOCH FROM pg_catalog.clock_timestamp() OPERATOR(pg_catalog.-) a.backend_start) AS age
FROM pg_catalog.pg_stat_activity a
WHERE a.pid OPERATOR(pg_catalog.=) pg_catalog.pg_backend_pid()`

	sessionSearchPathSQL = `SELECT s.setting, s.source, pg_catalog.pg_backend_pid()
FROM pg_catalog.pg_settings s
WHERE s.name OPERATOR(pg_catalog.=) 'search_path'::pg_catalog.text`
)

// setCatalogPath sets pgfunc.CatalogSearchPath for a session that began to connect at start, and reports whether the
// session keeps it. Other clients of a pooler can use the same backend, so it sets the path only on a backend that the
// connection started. It then reads the path in a later transaction, which a pooler can run on another backend or after
// a reset.
func setCatalogPath(ctx context.Context, conn *pgconn.PgConn, start time.Time) (bool, error) {
	pid := strconv.FormatUint(uint64(conn.PID()), 10)
	row, err := queryOneRow(ctx, conn, backendSQL)
	if err != nil || row == nil || !isOwnBackend(row, pid, time.Since(start)) {
		return false, err
	}

	if _, err := conn.Exec(ctx, markStatement("SET search_path TO "+pgfunc.CatalogSearchPath)).ReadAll(); err != nil {
		return false, err
	}

	row, err = queryOneRow(ctx, conn, sessionSearchPathSQL)
	if err != nil || row == nil {
		return false, err
	}
	return row[0] == pgfunc.CatalogSearchPath && row[1] == "session" && row[2] == pid, nil
}

// isOwnBackend reports whether the backend in row, the result of backendSQL, started for a connection that has the
// process ID pid and is connected no longer than connected. Most poolers send clients a process ID of their own. Some,
// such as pgagroal, pass on the ID of a backend, which is usually older than the connection.
func isOwnBackend(row []string, pid string, connected time.Duration) bool {
	age, err := strconv.ParseFloat(row[1], 64)
	return err == nil && row[0] == pid && age <= connected.Seconds()
}

// queryOneRow returns the only row of a query's result. It returns no row when the result has another shape or the
// server refuses the query, as it does when the role cannot read a view: the session works, but the query proves
// nothing about it.
func queryOneRow(ctx context.Context, conn *pgconn.PgConn, query string) ([]string, error) {
	results, err := conn.Exec(ctx, markStatement(query)).ReadAll()
	if _, ok := errors.AsType[*pgconn.PgError](err); ok && !conn.IsClosed() {
		return nil, nil
	}
	if err != nil || len(results) != 1 || len(results[0].Rows) != 1 {
		return nil, err
	}
	var row []string
	for _, value := range results[0].Rows[0] {
		row = append(row, string(value))
	}
	return row, nil
}

// localPathConn is a session that may not keep a search_path, because a pooler can run each of its transactions on
// another backend. It runs every statement in a transaction that first sets the path, which costs two round trips: one
// before the statement and one after it.
type localPathConn struct {
	markedConn
	inTx bool
}

// newLocalPathConn returns session as a localPathConn, or closes it when it refuses transactions, so a job behind such
// a pooler fails with the reason and not on its first query.
func newLocalPathConn(ctx context.Context, session driver.Conn) (driver.Conn, error) {
	conn := &localPathConn{
		markedConn: markedConn{session},
	}
	tx, err := conn.BeginTx(ctx, driver.TxOptions{})
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("setting the search_path in a transaction, as each query needs through a pooler: %w", err)
	}
	return conn, nil
}

func (c *localPathConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *localPathConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	begin, err := beginStatement(opts)
	if err != nil {
		return nil, err
	}
	if _, err := c.markedConn.ExecContext(ctx, onCatalogPath(begin), nil); err != nil {
		return nil, err
	}
	c.inTx = true
	return localPathTx{
		Tx: markedTx{
			ctx:  ctx,
			conn: c.markedConn,
		},
		conn: c,
	}, nil
}

func (c *localPathConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.inTx {
		return c.markedConn.QueryContext(ctx, query, args)
	}
	tx, err := c.BeginTx(ctx, driver.TxOptions{})
	if err != nil {
		return nil, err
	}
	rows, err := c.markedConn.QueryContext(ctx, query, args)
	if err != nil {
		_ = tx.Commit() // COMMIT also ends a failed transaction
		return nil, err
	}
	return localPathRows{
		Rows: rows,
		tx:   tx,
	}, nil
}

func (c *localPathConn) ExecContext(
	ctx context.Context,
	query string,
	args []driver.NamedValue,
) (driver.Result, error) {
	if c.inTx {
		return c.markedConn.ExecContext(ctx, query, args)
	}
	tx, err := c.BeginTx(ctx, driver.TxOptions{})
	if err != nil {
		return nil, err
	}
	result, err := c.markedConn.ExecContext(ctx, query, args)
	if commitErr := tx.Commit(); err == nil {
		err = commitErr
	}
	return result, err
}

var errPrepareNeedsPath = errors.New(
	"this session cannot prepare statements: it sets its search_path for each transaction",
)

func (c *localPathConn) Prepare(string) (driver.Stmt, error) { return nil, errPrepareNeedsPath }

func (c *localPathConn) PrepareContext(context.Context, string) (driver.Stmt, error) {
	return nil, errPrepareNeedsPath
}

type localPathTx struct {
	driver.Tx
	conn *localPathConn
}

func (tx localPathTx) Commit() error {
	tx.conn.inTx = false
	return tx.Tx.Commit()
}

func (tx localPathTx) Rollback() error {
	tx.conn.inTx = false
	return tx.Tx.Rollback()
}

// localPathRows ends the transaction of a single query once its rows are read.
type localPathRows struct {
	driver.Rows
	tx driver.Tx
}

func (r localPathRows) Close() error {
	err := r.Rows.Close()
	if commitErr := r.tx.Commit(); err == nil {
		err = commitErr
	}
	return err
}
