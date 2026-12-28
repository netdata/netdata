// SPDX-License-Identifier: GPL-3.0-or-later

package scaleio

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/scaleio/client"
)

const (
	pathLogin      = "/api/login"
	pathLogout     = "/api/logout"
	pathInstances  = "/api/instances"
	pathStatistics = "/api/instances/querySelectedStatistics"
)

// fakeGateway serves the test data. A test changes the data or the failures between polls.
type fakeGateway struct {
	instances  client.Instances
	statistics client.SelectedStatistics

	failures map[string]int // HTTP status codes by path
	requests map[string]int // number of requests by path
}

func newFakeGateway(t *testing.T) *fakeGateway {
	t.Helper()
	g := &fakeGateway{
		failures: make(map[string]int),
		requests: make(map[string]int),
	}
	require.NoError(t, json.Unmarshal(dataInstances, &g.instances))
	require.NoError(t, json.Unmarshal(dataSelectedStatistics, &g.statistics))
	return g
}

func (g *fakeGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.requests[r.URL.Path]++
	if code, ok := g.failures[r.URL.Path]; ok {
		w.WriteHeader(code)
		return
	}
	switch r.URL.Path {
	case pathLogin:
		_, _ = io.WriteString(w, `"token"`)
	case pathLogout:
	case pathInstances:
		_ = json.NewEncoder(w).Encode(g.instances)
	case pathStatistics:
		_ = json.NewEncoder(w).Encode(g.statistics)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func newTestCollector(t *testing.T, gateway *fakeGateway) *Collector {
	t.Helper()
	srv := httptest.NewServer(gateway)
	t.Cleanup(srv.Close)

	c := New()
	c.URL = srv.URL
	c.Username = "user"
	c.Password = "password"
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}
