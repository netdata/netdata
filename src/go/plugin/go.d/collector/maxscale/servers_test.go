// SPDX-License-Identifier: GPL-3.0-or-later

package maxscale

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ServerStates(t *testing.T) {
	tests := map[string]struct {
		state string
		want  []string
	}{
		"one state":      {state: "Down", want: []string{"down"}},
		"primary server": {state: "Master, Running", want: []string{"master", "running"}},
		"states with spaces": {
			state: "Relay Master, Slave, Running",
			want:  []string{"relay_master", "running", "slave"},
		},
		"binlog router":    {state: "Binlog Relay, Running", want: []string{"binlog_relay", "running"}},
		"Galera node":      {state: "Slave, Synced, Running", want: []string{"running", "slave", "synced"}},
		"maintenance":      {state: "Maintenance, Running", want: []string{"maintenance", "running"}},
		"drained":          {state: "Drained, Slave, Running", want: []string{"drained", "running", "slave"}},
		"draining":         {state: "Draining, Slave, Running", want: []string{"draining", "running", "slave"}},
		"not on the chart": {state: "Auth Error, Down", want: []string{"down"}},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, srv := newTestCollector(t)
			db := newServer("db", 1)
			db.Attributes.State = test.state
			srv.servers = serversJSON(t, db)

			_, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, test.want, serverActiveStates(t, c, "db", "192.0.2.1:3306"))
		})
	}
}

func TestCollector_ServerLifecycle(t *testing.T) {
	c, srv := newTestCollector(t)
	srv.servers = serversJSON(t, newServer("db", 2), newServer("db_ro", 5))
	charts := newServerCharts(t, c)
	assert.Equal(t, map[string]int64{"db": 2, "db_ro": 5}, charts.collect())

	// A failed collection forgets no server.
	srv.servers = "invalid"
	_, err := collecttest.CollectScalarSeries(c)
	require.Error(t, err)
	assert.Len(t, c.chartedServers, 2)

	// The name of the server that is gone is a prefix of the other name.
	srv.servers = serversJSON(t, newServer("db_ro", 3))
	assert.Equal(t, map[string]int64{"db_ro": 3}, charts.collect())

	srv.servers = serversJSON(t, newServer("db", 2), newServer("db_ro", 5))
	assert.Equal(t, map[string]int64{"db": 2, "db_ro": 5}, charts.collect())

	srv.servers = serversJSON(t)
	assert.Empty(t, charts.collect())
}

func TestCollector_ServerAddress(t *testing.T) {
	c, srv := newTestCollector(t)
	charts := newServerCharts(t, c)

	db := newServer("db", 2)
	srv.servers = serversJSON(t, db)
	charts.collect()
	assert.Equal(t, map[string]string{"db": "192.0.2.1:3306"}, charts.addresses())
	chartIDs := charts.ids()

	// The server keeps its charts when its address changes.
	db.Attributes.Parameters.Address = "2001:db8::1"
	srv.servers = serversJSON(t, db)
	charts.collect()
	assert.Equal(t, map[string]string{"db": "[2001:db8::1]:3306"}, charts.addresses())
	assert.Equal(t, chartIDs, charts.ids())

	srv.servers = `{"data":[{"id":"db","attributes":{"statistics":{"connections":7},
		"parameters":{"address":null,"port":null,"socket":"/run/db.sock"}}}]}`
	assert.Equal(t, map[string]int64{"db": 7}, charts.collect())
	assert.Equal(t, map[string]string{"db": "/run/db.sock"}, charts.addresses())
	assert.Equal(t, chartIDs, charts.ids())
}

// The names of each case give one chart ID, and the first server has the chart.
func TestCollector_ServersWithOneChartID(t *testing.T) {
	tests := map[string]struct {
		first string
		other string
	}{
		"dot":        {first: "db.one", other: "db_one"},
		"backslash":  {first: `db\one`, other: "db_one"},
		"apostrophe": {first: "db'one", other: "dbone"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			first, other := newServer(test.first, 8), newServer(test.other, 5)
			c, srv := newTestCollector(t)
			var logs bytes.Buffer
			c.Logger = logger.NewWithWriter(&logs)
			charts := newServerCharts(t, c)

			srv.servers = serversJSON(t, first, other)
			assert.Equal(t, map[string]int64{test.first: 8}, charts.collect())
			assert.Contains(t, logs.String(), "its chart ID is taken by")

			// The first server keeps its chart when MaxScale changes the order.
			logs.Reset()
			srv.servers = serversJSON(t, other, first)
			assert.Equal(t, map[string]int64{test.first: 8}, charts.collect())
			assert.Empty(t, logs.String(), "the warning is not repeated in every collection")

			srv.servers = serversJSON(t, other)
			assert.Equal(t, map[string]int64{test.other: 5}, charts.collect())

			// The other server now has the chart, so it keeps it when the first one is back.
			srv.servers = serversJSON(t, first, other)
			assert.Equal(t, map[string]int64{test.other: 5}, charts.collect())
		})
	}
}

func newServer(name string, connections int64) server {
	srv := server{
		Name: name,
	}
	srv.Attributes.State = "Running"
	srv.Attributes.Parameters.Address = "192.0.2.1"
	srv.Attributes.Parameters.Port = 3306
	srv.Attributes.Statistics.Connections = connections
	return srv
}

func serversJSON(t *testing.T, servers ...server) string {
	t.Helper()
	data, err := json.Marshal(serversResponse{
		Data: servers,
	})
	require.NoError(t, err)
	return string(data)
}

// serverActiveStates returns the states of a server in the last collection, in alphabetical order.
func serverActiveStates(t *testing.T, c *Collector, name, address string) []string {
	t.Helper()
	point, ok := c.MetricStore().Read().StateSet("server_state", metrix.Labels{
		"server":  name,
		"address": address,
	})
	require.True(t, ok)

	var active []string
	for state, isActive := range point.States {
		if isActive {
			active = append(active, state)
		}
	}
	slices.Sort(active)
	return active
}

// serverCharts follows the server charts that the chart engine creates and removes over consecutive collections.
type serverCharts struct {
	t      *testing.T
	c      *Collector
	engine *chartengine.Engine
	labels map[string]map[string]string // chart labels by chart ID
}

func newServerCharts(t *testing.T, c *Collector) *serverCharts {
	return &serverCharts{
		t:      t,
		c:      c,
		engine: collecttest.NewChartEngine(t, c),
		labels: make(map[string]map[string]string),
	}
}

// collect runs a collection and returns the connections of each server that has charts.
func (s *serverCharts) collect() map[string]int64 {
	s.t.Helper()
	connections := make(map[string]int64)
	updated := make(map[string]bool)
	for _, action := range collecttest.CollectPlan(s.t, s.c, s.engine).Actions {
		switch action := action.(type) {
		case chartengine.CreateChartAction:
			if action.Labels["server"] != "" {
				s.labels[action.ChartID] = action.Labels
			}
		case chartengine.UpdateChartLabelsAction:
			s.labels[action.ChartID] = action.Labels
		case chartengine.RemoveChartAction:
			delete(s.labels, action.ChartID)
		case chartengine.UpdateChartAction:
			name := s.labels[action.ChartID]["server"]
			if name == "" {
				continue
			}
			updated[action.ChartID] = true
			for _, value := range action.Values {
				if value.Name == "connections" {
					connections[name] = value.Int64
				}
			}
		}
	}
	assert.Len(s.t, updated, len(s.labels), "every chart has a reading")
	return connections
}

// addresses returns the address label of each server.
func (s *serverCharts) addresses() map[string]string {
	addresses := make(map[string]string)
	for _, labels := range s.labels {
		addresses[labels["server"]] = labels["address"]
	}
	return addresses
}

func (s *serverCharts) ids() []string { return slices.Sorted(maps.Keys(s.labels)) }
