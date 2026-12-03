// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc"
)

// ConnectDatabase opens a connection of its own for one Function request, to the named database with the job's DSN
// and authentication. It never shares a connection with metric collection.
func (d functionDeps) ConnectDatabase(ctx context.Context, database string) (pgfunc.PlanConn, error) {
	c := d.collector
	cfg, err := pgx.ParseConfig(c.DSN)
	if err != nil {
		return nil, fmt.Errorf("error on parsing DSN: %v", err)
	}
	cfg.Database = database
	if c.CloudAuth.IsEnabled() {
		if err := c.azureADBeforeConnect(ctx, cfg); err != nil {
			return nil, err
		}
	}
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return planConn{
		conn: conn.PgConn(),
	}, nil
}

// planConn runs plan requests on the wire protocol directly, which decides whether a text may hold several
// statements.
type planConn struct {
	conn *pgconn.PgConn
}

func (p planConn) SimpleQuery(ctx context.Context, sql string) ([]string, error) {
	results, err := p.conn.Exec(ctx, sql).ReadAll()
	if err != nil {
		return nil, err
	}
	if len(results) != 1 {
		return nil, fmt.Errorf("the query text ran as %d statements, want 1", len(results))
	}
	return firstColumn(results[0].Rows), nil
}

func (p planConn) Query(ctx context.Context, sql string, args ...string) ([]string, error) {
	res := p.execParams(ctx, sql, args)
	if res.Err != nil {
		return nil, res.Err
	}
	return firstColumn(res.Rows), nil
}

func (p planConn) QueryRow(ctx context.Context, query string, args ...string) ([]string, error) {
	res := p.execParams(ctx, query, args)
	if res.Err != nil {
		return nil, res.Err
	}
	if len(res.Rows) == 0 {
		return nil, sql.ErrNoRows
	}
	if len(res.Rows) != 1 {
		return nil, fmt.Errorf("query returned %d rows, want 1", len(res.Rows))
	}
	row := make([]string, len(res.Rows[0]))
	for i, field := range res.Rows[0] {
		if field == nil {
			return nil, fmt.Errorf("unexpected NULL in column %d", i+1)
		}
		row[i] = string(field)
	}
	return row, nil
}

func (p planConn) execParams(ctx context.Context, sql string, args []string) *pgconn.Result {
	params := make([][]byte, len(args))
	for i, a := range args {
		params[i] = []byte(a)
	}
	return p.conn.ExecParams(ctx, sql, params, nil, nil, nil).Read()
}

func (p planConn) Parse(ctx context.Context, sql string) error {
	_, err := p.conn.Prepare(ctx, "", sql, nil)
	return err
}

func (p planConn) Close(ctx context.Context) error {
	return p.conn.Close(ctx)
}

func firstColumn(rows [][][]byte) []string {
	values := make([]string, 0, len(rows))
	for _, row := range rows {
		if len(row) == 0 {
			values = append(values, "")
			continue
		}
		values = append(values, string(row[0]))
	}
	return values
}
