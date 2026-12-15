// SPDX-License-Identifier: GPL-3.0-or-later

package mongofunc

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

func TestMongoMethods(t *testing.T) {
	methods := Methods()

	require := require.New(t)
	require.Len(methods, 1)
	require.Equal("top-queries", methods[0].ID)
	require.Equal("Top Queries", methods[0].Name)
	require.NotEmpty(methods[0].RequiredParams)

	var sortParam *funcapi.ParamConfig
	for i := range methods[0].RequiredParams {
		if methods[0].RequiredParams[i].ID == "__sort" {
			sortParam = &methods[0].RequiredParams[i]
			break
		}
	}
	require.NotNil(sortParam, "expected __sort required param")
	require.NotEmpty(sortParam.Options)
}

func TestTopQueriesColumns_HasRequiredColumns(t *testing.T) {
	required := []string{"query", "execution_time", "docs_examined"}

	f := &funcTopQueries{}
	cs := f.columnSet(topQueriesColumns)
	for _, id := range required {
		assert.True(t, cs.ContainsColumn(id), "column %s should be defined", id)
	}
}

type testDeps struct {
	names []string
	err   error
}

func (d testDeps) ListDatabaseNames(context.Context) ([]string, error) { return d.names, d.err }
func (testDeps) Database(string) *mongo.Database                       { return nil }
func (testDeps) Debugf(string, ...any)                                 {}

func TestTopQueriesDatabases(t *testing.T) {
	f := funcTopQueries{deps: testDeps{names: []string{"admin", "app", "config", "local", "analytics"}}}
	databases, err := f.getDatabases(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{"app", "analytics"}, databases)
}

func TestTopQueriesHandler(t *testing.T) {
	for name, tc := range map[string]struct {
		method   string
		disabled bool
		status   int
		wantErr  string
	}{
		"disabled":             {method: "top-queries", disabled: true, status: 503, wantErr: "disabled"},
		"unknown method":       {method: "unknown", status: 404, wantErr: "unknown method"},
		"list databases fails": {method: "top-queries", status: 500, wantErr: "list failed"},
	} {
		t.Run(name, func(t *testing.T) {
			h := New(testDeps{err: errors.New("list failed")}, Config{Disabled: tc.disabled, Timeout: time.Second})
			_, err := h.MethodParams(t.Context(), tc.method)
			require.ErrorContains(t, err, tc.wantErr)
			assert.Equal(t, tc.status, h.Handle(t.Context(), tc.method, nil).Status)
		})
	}
}
