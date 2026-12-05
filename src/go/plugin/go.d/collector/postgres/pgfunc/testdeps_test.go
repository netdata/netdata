// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

type testDeps struct {
	db                *sql.DB
	connect           func(ctx context.Context, database string) (PlanConn, error)
	planAllowed       func() bool
	sharedMetricsConn bool
}

func (d testDeps) PlanConnAllowed() bool {
	return d.planAllowed == nil || d.planAllowed()
}

func (d testDeps) Conn(ctx context.Context) (*sql.Conn, bool, error) {
	if d.db == nil {
		return nil, false, ErrNotReady
	}
	conn, err := d.db.Conn(ctx)
	return conn, d.sharedMetricsConn, err
}

func (d testDeps) PrivateConn(ctx context.Context) (*sql.Conn, error) {
	if d.sharedMetricsConn {
		return nil, ErrMetricsReserved
	}
	conn, _, err := d.Conn(ctx)
	return conn, err
}

func (d testDeps) ConnectDatabase(ctx context.Context, database string) (PlanConn, error) {
	if d.connect == nil {
		return nil, errors.New("no plan connection in this test")
	}
	return d.connect(ctx, database)
}

func newMockRouter(t *testing.T) (*Router, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return NewRouter(testDeps{db: db}, Config{Timeout: time.Second}), mock
}

type planConnectionAttempts struct {
	testDeps
	listing, target int
}

func (d *planConnectionAttempts) Conn(context.Context) (*sql.Conn, bool, error) {
	d.listing++
	return nil, false, ErrNotReady
}

func (d *planConnectionAttempts) ConnectDatabase(context.Context, string) (PlanConn, error) {
	d.target++
	return nil, ErrNotReady
}
