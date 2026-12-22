// SPDX-License-Identifier: GPL-3.0-or-later

package rethinkdbfunc

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunningQueries(t *testing.T) {
	methods := Methods()
	require.Len(t, methods, 1)
	method := methods[0]
	assert.Equal(t, "running-queries", method.ID)
	assert.True(t, method.RequireCloud)
	queries := &fakeJobs{
		rows: []map[string]any{
			{"id": "short", "duration_sec": 0.1},
			{
				"id":           "long",
				"type":         "query",
				"duration_sec": 1.25,
				"servers":      []any{"a", "b"},
				"info": map[string]any{
					"query":          strings.Repeat("x", 4097),
					"user":           "reader",
					"client_address": "localhost",
					"client_port":    float64(42),
				},
			},
		},
	}
	h := New(queries, Settings{
		Limit:   1,
		Timeout: time.Second,
	})
	params, err := h.MethodParams(t.Context(), method.ID)
	require.NoError(t, err)
	require.Equal(t, method.RequiredParams, params)
	require.Len(t, params, 1)
	resolved := funcapi.ResolvedParams{
		"__sort": funcapi.ResolveParam(params[0], nil),
	}
	resp := h.Handle(t.Context(), method.ID, resolved)
	require.Equal(t, 200, resp.Status)
	assert.Equal(t, "durationMs", resp.DefaultSortColumn)
	assert.Equal(t, [][]any{
		{"long", strings.Repeat("x", 4093) + "...", float64(1250), "query", "reader", "localhost", int64(42), "a,b"},
	}, resp.Data)
	assert.True(t, queries.hasDeadline)
}

func TestRunningQueries_Status(t *testing.T) {
	for name, tc := range map[string]struct {
		disabled bool
		expired  bool
		err      error
		want     int
		calls    int
	}{
		"empty table":       {want: 200, calls: 1},
		"not connected":     {err: ErrNotReady, want: 503, calls: 1},
		"disabled":          {disabled: true, want: 503},
		"query error":       {err: errors.New("query failed"), want: 500, calls: 1},
		"deadline exceeded": {expired: true, want: 504},
	} {
		t.Run(name, func(t *testing.T) {
			queries := &fakeJobs{
				err: tc.err,
			}
			h := New(queries, Settings{
				Disabled: tc.disabled,
				Limit:    1,
				Timeout:  time.Second,
			})
			ctx := t.Context()
			if tc.expired {
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, time.Now().Add(-time.Second))
				defer cancel()
			}
			_, err := h.MethodParams(ctx, "running-queries")
			if tc.disabled {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			resp := h.Handle(ctx, "running-queries", nil)
			assert.Equal(t, tc.want, resp.Status)
			assert.Equal(t, tc.calls, queries.calls)
			if tc.want == 200 {
				assert.Equal(t, [][]any{}, resp.Data)
				assert.NotEmpty(t, resp.Columns)
			}
		})
	}
}

type fakeJobs struct {
	rows        []map[string]any
	err         error
	calls       int
	hasDeadline bool
}

func (f *fakeJobs) Jobs(ctx context.Context) ([]map[string]any, error) {
	f.calls++
	_, f.hasDeadline = ctx.Deadline()
	return f.rows, f.err
}
