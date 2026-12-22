// SPDX-License-Identifier: GPL-3.0-or-later

package rethinkdbfunc

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunningQueries_Table(t *testing.T) {
	jobs := []Job{
		{
			ID: []string{"query", "short"}, DurationSec: 0.1,
		},
		{
			ID: []string{"query", "long"}, DurationSec: 1.25,
			Info: JobInfo{
				Query: strings.Repeat("x", 4097),
			},
		},
		{
			ID: []string{"query", "medium"}, DurationSec: 0.5,
		},
	}
	h := NewRouter(&mockDeps{
		jobs: jobs,
	}, FunctionsConfig{
		Timeout: confopt.Duration(time.Second),
		RunningQueries: RunningQueriesConfig{
			Limit: 2,
		},
	})

	resp := h.Handle(t.Context(), runningQueriesMethodID, nil)

	require.Equal(t, 200, resp.Status)
	data, ok := resp.Data.([][]any)
	require.True(t, ok)
	require.Len(t, data, 2, "the limit applies")
	assert.Equal(t, "[query long]", data[0][0], "the longest query is first")
	assert.Equal(t, "[query medium]", data[1][0])
	assert.Equal(t, strings.Repeat("x", 4093)+"...", data[0][1], "long queries are cut")
}

func TestRunningQueries_Status(t *testing.T) {
	for name, tc := range map[string]struct {
		disabled bool
		deps     mockDeps
		want     int
	}{
		"no jobs": {
			want: 200,
		},
		"not connected": {
			deps: mockDeps{
				err: ErrNotConnected,
			},
			want: 503,
		},
		"disabled": {
			disabled: true,
			want:     503,
		},
		"query failed": {
			deps: mockDeps{
				err: errors.New("query failed"),
			},
			want: 500,
		},
		"timeout": {
			deps: mockDeps{
				hangs: true,
			},
			want: 504,
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := NewRouter(&tc.deps, FunctionsConfig{
				RunningQueries: RunningQueriesConfig{
					Disabled: tc.disabled,
					Timeout:  confopt.Duration(10 * time.Millisecond),
				},
			})

			_, err := h.MethodParams(t.Context(), runningQueriesMethodID)
			assert.Equal(t, tc.disabled, err != nil)

			resp := h.Handle(t.Context(), runningQueriesMethodID, nil)
			assert.Equal(t, tc.want, resp.Status)
			assert.NotEmpty(t, resp.Message)
			if tc.want == 200 {
				assert.NotNil(t, resp.Data)
				assert.NotEmpty(t, resp.Columns)
			}
		})
	}
}

func TestFunctionsConfig_RunningQueriesTimeout(t *testing.T) {
	for name, tc := range map[string]struct {
		configured time.Duration
		want       time.Duration
	}{
		"not set": {
			want: time.Second,
		},
		"longer than the job timeout": {
			configured: 10 * time.Second,
			want:       10 * time.Second,
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := FunctionsConfig{
				Timeout: confopt.Duration(time.Second),
				RunningQueries: RunningQueriesConfig{
					Timeout: confopt.Duration(tc.configured),
				},
			}

			assert.Equal(t, tc.want, cfg.runningQueriesTimeout())
		})
	}
}

type mockDeps struct {
	jobs  []Job
	err   error
	hangs bool
}

func (m *mockDeps) Jobs(ctx context.Context) ([]Job, error) {
	if m.hangs {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return m.jobs, m.err
}
