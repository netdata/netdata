// SPDX-License-Identifier: GPL-3.0-or-later

package couchbasefunc

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/web"
)

func TestCouchbaseMethods(t *testing.T) {
	methods := Methods()

	require.Len(t, methods, 1)
	assert.Equal(t, "top-queries", methods[0].ID)
	assert.Equal(t, "Top Queries", methods[0].Name)
	require.NotEmpty(t, methods[0].RequiredParams)

	var sortParam *funcapi.ParamConfig
	for i := range methods[0].RequiredParams {
		if methods[0].RequiredParams[i].ID == "__sort" {
			sortParam = &methods[0].RequiredParams[i]
			break
		}
	}
	require.NotNil(t, sortParam, "expected __sort required param")
	require.NotEmpty(t, sortParam.Options)
}

func TestTopQueriesColumns_HasRequiredColumns(t *testing.T) {
	required := []string{"requestId", "statement", "elapsedTime"}

	f := &funcTopQueries{}
	cs := f.columnSet(topQueriesColumns)
	for _, id := range required {
		assert.True(t, cs.ContainsColumn(id), "column %s should be defined", id)
	}
}

func TestFuncTopQueries_MapSortColumn(t *testing.T) {
	tests := map[string]struct {
		input    string
		expected string
	}{
		"elapsedTime": {input: "elapsedTime", expected: "elapsedTime"},
		"serviceTime": {input: "serviceTime", expected: "serviceTime"},
		"requestTime": {input: "requestTime", expected: "requestTime"},
		"resultCount": {input: "resultCount", expected: "resultCount"},
		"invalid":     {input: "bad", expected: "elapsedTime"},
	}

	f := &funcTopQueries{}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.expected, f.mapSortColumn(tc.input))
		})
	}
}

type queryClient struct {
	request *http.Request
}

func (c *queryClient) RequestJSON(req *http.Request, dst any) error {
	c.request = req
	dst.(*topQueriesResponse).Status = "success"
	return nil
}

func TestTopQueriesRequest(t *testing.T) {
	for name, tc := range map[string]struct {
		queryURL string
		disabled bool
		wantURL  string
	}{
		"derive query port":  {wantURL: "http://localhost:8093/query/service"},
		"explicit query URL": {queryURL: "https://localhost:18093/base", wantURL: "https://localhost:18093/base/query/service"},
		"disabled":           {disabled: true},
	} {
		t.Run(name, func(t *testing.T) {
			client := &queryClient{}
			handler := New(client, Config{
				Request:  web.RequestConfig{URL: "http://localhost:8091"},
				QueryURL: tc.queryURL,
				Disabled: tc.disabled,
				Timeout:  time.Second,
				Limit:    1,
			})
			_, err := handler.MethodParams(t.Context(), "top-queries")
			resp := handler.Handle(t.Context(), "top-queries", nil)
			if tc.disabled {
				require.Error(t, err)
				assert.Equal(t, http.StatusServiceUnavailable, resp.Status)
				assert.Nil(t, client.request)
				return
			}
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, resp.Status)
			require.NotNil(t, client.request)
			assert.Equal(t, tc.wantURL, client.request.URL.String())
			_, ok := client.request.Context().Deadline()
			assert.True(t, ok)
		})
	}
}
