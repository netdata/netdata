// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"

	"github.com/netdata/netdata/go/plugins/logger"
)

const engineEditionAzureSQLDatabase = 5

type testDeps struct {
	db   Queryer
	info ServerInfo
}

func (d *testDeps) DB() Queryer                                     { return d.db }
func (d *testDeps) ServerInfo() ServerInfo                          { return d.info }
func (d *testDeps) EnsureServerInfo(context.Context, Queryer) error { return nil }

func (d *testDeps) WithSession(_ context.Context, read func(Queryer, ServerInfo)) error {
	if d.db == nil {
		return ErrNotInitialized
	}
	read(d.db, d.info)
	return nil
}

func (d *testDeps) WithFunctionConnection(ctx context.Context, read func(Queryer, ServerInfo)) error {
	return d.WithSession(ctx, read)
}

func newTestRouter(db Queryer) *router {
	return newRouter(&testDeps{
		db: db,
	}, logger.New(), FunctionsConfig{})
}

func statementID(database string, queryID int64) string {
	return queryStoreStatement{
		database: database,
		queryID:  queryID,
	}.optionID()
}
