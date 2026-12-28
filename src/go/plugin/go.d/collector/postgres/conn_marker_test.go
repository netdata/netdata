// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every statement a session sends has the marker that tells Netdata's own statements apart in the statistics views after
// its first word, including the statements that start and end a transaction.
func TestMarkedConn(t *testing.T) {
	ctx := context.Background()
	var sent []string
	db := sql.OpenDB(sessionFunc(func() driver.Conn { return markedConn{recordingSession{sent: &sent}} }))
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	_, err := db.ExecContext(ctx, "SET statement_timeout = 1000")
	require.NoError(t, err)
	rows, err := db.QueryContext(ctx, "\nSELECT 1\nFROM pg_class;\n")
	require.NoError(t, err)
	require.NoError(t, rows.Close())
	stmt, err := db.PrepareContext(ctx, "SELECT $1::int")
	require.NoError(t, err)
	require.NoError(t, stmt.Close())

	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted, ReadOnly: true})
	require.NoError(t, err)
	rows, err = tx.QueryContext(ctx, "SELECT 2")
	require.NoError(t, err)
	require.NoError(t, rows.Close())
	require.NoError(t, tx.Rollback())
	tx, err = db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	tx, err = db.BeginTx(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, tx.Rollback())

	_, err = db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelLinearizable})
	assert.Error(t, err, "an isolation level PostgreSQL does not have")

	assert.Equal(t, []string{
		"SET /* netdata */ statement_timeout = 1000",
		"SELECT /* netdata */ 1\nFROM pg_class;",
		"prepare: SELECT /* netdata */ $1::int",
		"BEGIN /* netdata */ ISOLATION LEVEL READ COMMITTED READ ONLY",
		"SELECT /* netdata */ 2",
		"ROLLBACK /* netdata */",
		"BEGIN /* netdata */ ISOLATION LEVEL SERIALIZABLE",
		"COMMIT /* netdata */",
		"BEGIN /* netdata */",
		"ROLLBACK /* netdata */",
	}, sent)
}

// sessionFunc is a connector that opens the sessions the function returns.
type sessionFunc func() driver.Conn

func (f sessionFunc) Connect(context.Context) (driver.Conn, error) { return f(), nil }

func (sessionFunc) Driver() driver.Driver { return stdlib.GetDefaultDriver() }

// recordingSession records statements; it starts a transaction with its own text, as a driver does. A statement that
// contains failing gets failure.
type recordingSession struct {
	sent    *[]string
	failing string
	failure error
}

func (s recordingSession) record(query string) error {
	*s.sent = append(*s.sent, query)
	if s.failing != "" && strings.Contains(query, s.failing) {
		return s.failure
	}
	return nil
}

func (s recordingSession) Prepare(query string) (driver.Stmt, error) {
	return recordingStmt{}, s.record("prepare: " + query)
}

func (recordingSession) Close() error { return nil }

func (s recordingSession) Begin() (driver.Tx, error) {
	return s.BeginTx(context.Background(), driver.TxOptions{})
}

func (s recordingSession) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return recordingTx{sent: s.sent}, s.record("begin")
}

func (s recordingSession) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(0), s.record(query)
}

func (s recordingSession) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	return noRows{}, s.record(query)
}

type recordingTx struct{ sent *[]string }

func (tx recordingTx) Commit() error   { *tx.sent = append(*tx.sent, "commit"); return nil }
func (tx recordingTx) Rollback() error { *tx.sent = append(*tx.sent, "rollback"); return nil }

type recordingStmt struct{}

func (recordingStmt) Close() error                               { return nil }
func (recordingStmt) NumInput() int                              { return -1 }
func (recordingStmt) Exec([]driver.Value) (driver.Result, error) { return driver.RowsAffected(0), nil }
func (recordingStmt) Query([]driver.Value) (driver.Rows, error)  { return noRows{}, nil }

type noRows struct{}

func (noRows) Columns() []string         { return nil }
func (noRows) Close() error              { return nil }
func (noRows) Next([]driver.Value) error { return io.EOF }
