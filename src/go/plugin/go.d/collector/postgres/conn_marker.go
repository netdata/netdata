// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc"
)

// markStatement puts the marker that tells Netdata's own statements apart in the statistics views after the first word
// of query, which must be a keyword. PostgreSQL 18 and later do not record a comment before the first word, and
// pg_stat_activity cuts the end of a long text.
func markStatement(query string) string {
	query = strings.TrimSpace(query)
	end := strings.IndexFunc(query, func(r rune) bool { return !unicode.IsLetter(r) })
	if end < 0 {
		end = len(query) // a single word, such as COMMIT
	}
	return query[:end] + " " + pgfunc.StatementMarker + query[end:]
}

// markingConnector gives every session of a pool the marker: markedConn.
type markingConnector struct{ driver.Connector }

func (c markingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return markedConn{conn}, nil
}

// markedConn is a driver session that marks every statement it sends (markStatement). database/sql would let the driver
// send its own BEGIN, COMMIT and ROLLBACK, so markedConn sends them as statements. The optional driver interfaces pass
// through; where the session lacks one, markedConn answers as database/sql does without it.
type markedConn struct{ driver.Conn }

func (c markedConn) Prepare(query string) (driver.Stmt, error) {
	return c.Conn.Prepare(markStatement(query))
}

func (c markedConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if p, ok := c.Conn.(driver.ConnPrepareContext); ok {
		return p.PrepareContext(ctx, markStatement(query))
	}
	return c.Prepare(query)
}

func (c markedConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	e, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	return e.ExecContext(ctx, markStatement(query), args)
}

func (c markedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	q, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	return q.QueryContext(ctx, markStatement(query), args)
}

func (c markedConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c markedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	begin, err := beginStatement(opts)
	if err != nil {
		return nil, err
	}
	if _, ok := c.Conn.(driver.ExecerContext); !ok {
		return nil, errors.New("the driver session cannot run a statement without preparing it")
	}
	if _, err := c.ExecContext(ctx, begin, nil); err != nil {
		return nil, err
	}
	return markedTx{ctx: ctx, conn: c}, nil
}

func (c markedConn) Ping(ctx context.Context) error {
	if p, ok := c.Conn.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c markedConn) ResetSession(ctx context.Context) error {
	if r, ok := c.Conn.(driver.SessionResetter); ok {
		return r.ResetSession(ctx)
	}
	return nil
}

func (c markedConn) IsValid() bool {
	if v, ok := c.Conn.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

func (c markedConn) CheckNamedValue(nv *driver.NamedValue) error {
	if n, ok := c.Conn.(driver.NamedValueChecker); ok {
		return n.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}

// beginStatement is the BEGIN statement for database/sql transaction options, with the isolation levels pgx accepts.
func beginStatement(opts driver.TxOptions) (string, error) {
	begin := "BEGIN"
	switch sql.IsolationLevel(opts.Isolation) {
	case sql.LevelDefault:
	case sql.LevelReadUncommitted:
		begin += " ISOLATION LEVEL READ UNCOMMITTED"
	case sql.LevelReadCommitted:
		begin += " ISOLATION LEVEL READ COMMITTED"
	case sql.LevelRepeatableRead, sql.LevelSnapshot:
		begin += " ISOLATION LEVEL REPEATABLE READ"
	case sql.LevelSerializable:
		begin += " ISOLATION LEVEL SERIALIZABLE"
	default:
		return "", fmt.Errorf("unsupported isolation level: %v", sql.IsolationLevel(opts.Isolation))
	}
	if opts.ReadOnly {
		begin += " READ ONLY"
	}
	return begin, nil
}

// markedTx ends a transaction markedConn started. Like the pgx transaction, it ends under the context of BeginTx.
// A session left in a transaction after a failed end is discarded when database/sql resets it.
type markedTx struct {
	ctx  context.Context
	conn markedConn
}

// Commit reports a COMMIT that rolled back a failed transaction as pgx does. Only the command tag tells it, which
// database/sql does not return, so on a pgx session the COMMIT runs on the pgx connection.
func (tx markedTx) Commit() error {
	if pc, ok := tx.conn.Conn.(interface{ Conn() *pgx.Conn }); ok {
		tag, err := pc.Conn().Exec(tx.ctx, markStatement("COMMIT"))
		if err == nil && tag.String() == "ROLLBACK" {
			return pgx.ErrTxCommitRollback
		}
		return err
	}
	_, err := tx.conn.ExecContext(tx.ctx, "COMMIT", nil)
	return err
}

func (tx markedTx) Rollback() error {
	_, err := tx.conn.ExecContext(tx.ctx, "ROLLBACK", nil)
	return err
}
