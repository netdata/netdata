// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"
)

// planConn runs plan requests on the wire protocol directly, which decides whether a text may hold several
// statements. Like the pools' sessions, it starts every statement it sends with the marker (markStatement).
type planConn struct {
	conn *pgconn.PgConn
}

func (p planConn) SimpleQuery(ctx context.Context, query string) ([]string, error) {
	results, err := p.conn.Exec(ctx, markStatement(query)).ReadAll()
	if err != nil {
		return nil, err
	}
	if len(results) != 1 {
		return nil, fmt.Errorf("the query text ran as %d statements, want 1", len(results))
	}
	return firstColumn(results[0].Rows), nil
}

func (p planConn) Query(ctx context.Context, query string, args ...string) ([]string, error) {
	res := p.execParams(ctx, query, args)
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

func (p planConn) execParams(ctx context.Context, query string, args []string) *pgconn.Result {
	params := make([][]byte, len(args))
	for i, a := range args {
		params[i] = []byte(a)
	}
	return p.conn.ExecParams(ctx, markStatement(query), params, nil, nil, nil).Read()
}

func (p planConn) Parse(ctx context.Context, query string) error {
	_, err := p.conn.Prepare(ctx, "", markStatement(query), nil)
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
