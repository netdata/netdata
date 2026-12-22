// SPDX-License-Identifier: GPL-3.0-or-later

package rethinkdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// https://rethinkdb.com/docs/system-stats/
type serverStats struct {
	ID          []string         `json:"id"`
	Server      string           `json:"server"`
	QueryEngine queryEngineStats `json:"query_engine"`
	Error       string           `json:"error"`
}

type queryEngineStats struct {
	ClientConnections int64 `json:"client_connections"`
	ClientsActive     int64 `json:"clients_active"`
	QueriesTotal      int64 `json:"queries_total"`
	ReadDocsTotal     int64 `json:"read_docs_total"`
	WrittenDocsTotal  int64 `json:"written_docs_total"`
}

type clusterStats struct {
	success, timeout int64
	queryEngineStats
}

// Check validates the same rows as Collect and remembers the labels discovered
// there, but only Collect runs inside a metric-store cycle.
func (c *Collector) collectStats(ctx context.Context, publish bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.rdb == nil {
		conn, err := c.newConn(c.Config)
		if err != nil {
			return fmt.Errorf("connect to RethinkDB: %w", err)
		}
		c.rdbMu.Lock()
		c.rdb = conn
		c.rdbMu.Unlock()
	}
	rows, err := c.rdb.stats(ctx)
	if err != nil {
		return fmt.Errorf("query rethinkdb.stats: %w", err)
	}
	if len(rows) == 0 {
		return errors.New("empty stats response from server")
	}

	var cluster clusterStats
	var srv serverStats
	labels := make(map[string]metrix.LabelSet, len(c.serverLabels))
	for _, row := range rows {
		// Reuse the ID slice across stats rows, including table and table_server rows.
		srv = serverStats{
			ID: srv.ID[:0],
		}
		if err := json.Unmarshal(row, &srv); err != nil {
			return fmt.Errorf("invalid stats response: %w", err)
		}
		if len(srv.ID) == 0 || srv.ID[0] == "" {
			return errors.New("invalid stats response: empty id")
		}
		if srv.ID[0] != "server" {
			continue
		}
		if len(srv.ID) != 2 || srv.ID[1] == "" {
			return errors.New("invalid stats response: unexpected server id")
		}

		uuid := srv.ID[1]
		// A member keeps its first reported name until it leaves the cluster.
		ls, ok := c.serverLabels[uuid]
		if !ok {
			ls = c.metrics.labels(uuid, srv.Server)
		}
		labels[uuid] = ls
		if publish {
			c.metrics.writeServer(srv, ls)
			cluster.add(srv)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if publish {
		c.metrics.writeCluster(cluster)
	}
	c.serverLabels = labels
	return nil
}

func (s *clusterStats) add(srv serverStats) {
	if srv.Error != "" {
		s.timeout++
		return
	}
	s.success++
	q := srv.QueryEngine
	s.ClientConnections += q.ClientConnections
	s.ClientsActive += q.ClientsActive
	s.QueriesTotal += q.QueriesTotal
	s.ReadDocsTotal += q.ReadDocsTotal
	s.WrittenDocsTotal += q.WrittenDocsTotal
}
