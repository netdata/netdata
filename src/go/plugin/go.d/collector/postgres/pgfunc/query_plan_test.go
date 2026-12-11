// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFuncQueryPlan_Disabled(t *testing.T) {
	// The Function is on by default; functions.query_plan.disabled turns it off, and a disabled Function runs no query.
	cfg := Config{}
	cfg.Functions.QueryPlan.Disabled = true
	pt := newPlanTest(t, cfg)

	resp := pt.handle(funcapi.RawMethodRequest{
		Info: true,
	})

	require.Equal(t, 503, resp.Status, resp.Message)
	assert.Contains(t, resp.Message, "disabled")
	assert.Contains(t, resp.Message, "functions.query_plan.disabled")
}

func TestFuncQueryPlan_CanceledBeforeListing(t *testing.T) {
	pt := newPlanTest(t, Config{})
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, stop := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer stop()

	for _, tc := range []struct {
		ctx    context.Context
		status int
	}{
		{canceled, 499},
		{expired, 504},
	} {
		resp := pt.router.HandleRaw(tc.ctx, funcapi.RawMethodRequest{Method: queryPlanMethodID})
		require.Equal(t, tc.status, resp.Status, resp.Message)
		assert.Nil(t, resp.Data)
	}
	assert.Empty(t, pt.databases)
}
