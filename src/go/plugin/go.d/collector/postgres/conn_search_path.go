// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc"
)

// catalogConnector opens the sessions of a pool. The queries name PostgreSQL's own functions, operators, types and
// catalogs without a schema, so its sessions look names up in pg_catalog only (pgfunc.CatalogSearchPath), whatever
// search_path the server, the database or the role sets and whatever objects the other schemas hold.
//
// The startup message sets the path, which costs the queries nothing. A connection pooler can refuse the setting or
// drop it, so every new session is checked, and a session that does not keep the path sets it in a transaction around
// every statement (localPathConn).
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
	checkServerOnCatalogPath(cfg)

	conn, refused, err := c.dialWithPath(ctx, cfg)
	if refused {
		if conn, err = c.dial(ctx, cfg); err != nil {
			return nil, err
		}
		return newLocalPathConn(ctx, conn)
	}
	if err != nil {
		return nil, err
	}
	keepsPath, err := keepsCatalogPath(ctx, conn.Conn().PgConn())
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("reading the search_path of a new session: %w", err)
	}
	if !keepsPath {
		return newLocalPathConn(ctx, conn)
	}
	return markedConn{conn}, nil
}

// dialWithPath connects with the path in the startup message. It returns no connection when a server refused the
// setting, even if the driver then reached another server of the DSN: the setting must not decide which server is used.
func (c catalogConnector) dialWithPath(ctx context.Context, cfg *pgx.ConnConfig) (*stdlib.Conn, bool, error) {
	cfg = cfg.Copy()
	cfg.RuntimeParams["search_path"] = pgfunc.CatalogSearchPath
	refused := false
	onPgError := cfg.OnPgError
	cfg.OnPgError = func(conn *pgconn.PgConn, err *pgconn.PgError) bool {
		refused = refused || startupSettingRefused(err)
		return onPgError(conn, err)
	}

	conn, err := c.dial(ctx, cfg)
	if refused && conn != nil {
		_ = conn.Close()
		conn = nil
	}
	return conn, refused, err
}

func (c catalogConnector) dial(ctx context.Context, cfg *pgx.ConnConfig) (*stdlib.Conn, error) {
	conn, err := stdlib.GetConnector(*cfg, c.options...).Connect(ctx)
	if err != nil {
		return nil, err
	}
	return conn.(*stdlib.Conn), nil
}

// SQLSTATE codes of a pooler that does not accept a setting in the startup message.
const (
	sqlStateProtocolViolation   = "08P01" // PgBouncer
	sqlStateFeatureNotSupported = "0A000" // Amazon RDS Proxy
)

func startupSettingRefused(err *pgconn.PgError) bool {
	return err.Code == sqlStateProtocolViolation || err.Code == sqlStateFeatureNotSupported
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

// This query runs before the path is known to be safe, so it qualifies every name.
const sessionSearchPathSQL = `SELECT s.setting, s.source, pg_catalog.pg_backend_pid()
FROM pg_catalog.pg_settings s
WHERE s.name OPERATOR(pg_catalog.=) 'search_path'::pg_catalog.text`

// keepsCatalogPath reports whether every statement of the session runs with pgfunc.CatalogSearchPath. The path must
// come from the startup message (source "client"): the owner of a database can set the same path for it and change it
// later. The backend that answers must be the one that accepted the connection: a pooler sends a process ID of its own
// and can run the next statement on another backend, with another path.
func keepsCatalogPath(ctx context.Context, conn *pgconn.PgConn) (bool, error) {
	results, err := conn.Exec(ctx, markStatement(sessionSearchPathSQL)).ReadAll()
	if err != nil {
		// A server can deny the role pg_settings. The session works, but nothing proves its path.
		if _, ok := errors.AsType[*pgconn.PgError](err); ok && !conn.IsClosed() {
			return false, nil
		}
		return false, err
	}
	if len(results) != 1 || len(results[0].Rows) != 1 {
		return false, nil
	}
	row := results[0].Rows[0]
	return string(row[0]) == pgfunc.CatalogSearchPath &&
		string(row[1]) == "client" &&
		string(row[2]) == strconv.FormatUint(uint64(conn.PID()), 10), nil
}

// localPathConn is a session that does not keep its search_path, because a pooler can run each of its transactions on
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
