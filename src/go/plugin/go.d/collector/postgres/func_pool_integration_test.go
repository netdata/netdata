// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// NETDATA_POSTGRES_TEST_DSN names a role on a cluster with pg_stat_statements loaded and created in the DSN database.

func TestFunctionsDoNotWaitForMetricsPostgreSQL(t *testing.T) {
	c := newPoolTestCollector(t)

	// Hold the only metrics connection, as a slow metric query would.
	held, err := c.db.Conn(context.Background())
	require.NoError(t, err)
	defer func() { _ = held.Close() }()

	for _, method := range functionMethods {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		params, err := c.funcRouter.MethodParams(ctx, method)
		require.NoError(t, err, method)
		response := c.funcRouter.Handle(ctx, method, funcapi.ResolveParams(params, nil))
		cancel()
		assert.Equal(t, 200, response.Status, "%s: %s", method, response.Message)
	}
}

func TestMetricsDoNotWaitForFunctionsPostgreSQL(t *testing.T) {
	c := newPoolTestCollector(t)

	// Hold the only Function connection, as a slow Function query would.
	held, err := c.functionDB.Conn(context.Background())
	require.NoError(t, err)
	defer func() { _ = held.Close() }()

	assert.NotNil(t, c.Collect(context.Background()))
}

func newPoolTestCollector(t *testing.T) *Collector {
	t.Helper()
	dsn := os.Getenv("NETDATA_POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("NETDATA_POSTGRES_TEST_DSN must name a test cluster")
	}
	c := New()
	c.DSN = dsn
	require.NoError(t, c.Init(context.Background()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	require.NotNil(t, c.Collect(context.Background()))
	return c
}
