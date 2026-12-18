// SPDX-License-Identifier: GPL-3.0-or-later

package clickhouse

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
)

// The queries are part of the URL that request errors show, so each is one line.
const (
	queryEvents       = "SELECT event, value FROM system.events"
	queryMetrics      = "SELECT metric, value FROM system.metrics"
	queryAsyncMetrics = "SELECT metric, value FROM system.asynchronous_metrics" +
		" WHERE metric IN ('Uptime', 'MaxPartCountForPartition', 'ReplicasMaxAbsoluteDelay')"
	queryParts = "SELECT database, table, sum(bytes) AS bytes, count() AS parts, sum(rows) AS rows" +
		" FROM system.parts WHERE active = 1 GROUP BY database, table"
	queryDisks = "SELECT name, sum(free_space) AS free_space, sum(total_space) AS total_space" +
		" FROM system.disks GROUP BY name"
	queryProcesses = "SELECT max(elapsed) AS longest_query FROM system.processes"
)

func (c *Collector) readEvents(ctx context.Context, s *snapshot) (err error) {
	s.events, err = readValues(ctx, c.client, queryEvents, "event", c.metrics.events)
	return err
}

func (c *Collector) readMetrics(ctx context.Context, s *snapshot) (err error) {
	s.metrics, err = readValues(ctx, c.client, queryMetrics, "metric", c.metrics.metrics)
	return err
}

func (c *Collector) readAsyncMetrics(ctx context.Context, s *snapshot) (err error) {
	s.asyncMetrics, err = readValues(ctx, c.client, queryAsyncMetrics, "metric", c.metrics.asyncMetrics)
	return err
}

// readValues reads a table that has one name and value per row, and returns the values that have an instrument.
func readValues[T any](
	ctx context.Context,
	client *client,
	query string,
	nameColumn string,
	instruments map[string]T,
) (map[string]float64, error) {
	values := make(map[string]float64, len(instruments))
	err := client.queryCSV(ctx, query, []string{nameColumn, "value"}, func(row []string) {
		name := row[0]
		if newName, ok := replacedEvents[name]; ok {
			name = newName
		}
		if _, ok := instruments[name]; !ok {
			return
		}
		if v, err := parseFloat(row[1]); err == nil {
			values[name] = v
		}
	})
	if err != nil {
		return nil, err
	}
	if len(values) == 0 {
		return nil, errors.New("no known values returned")
	}
	return values, nil
}

func (c *Collector) readParts(ctx context.Context, s *snapshot) error {
	columns := []string{"database", "table", "bytes", "parts", "rows"}
	return c.client.queryCSV(ctx, queryParts, columns, func(row []string) {
		s.tables = append(s.tables, tableSnapshot{
			id: tableID{
				database: row[0],
				name:     row[1],
			},
			bytes: parseInt(row[2]),
			parts: parseInt(row[3]),
			rows:  parseInt(row[4]),
		})
	})
}

func (c *Collector) readDisks(ctx context.Context, s *snapshot) error {
	columns := []string{"name", "free_space", "total_space"}
	return c.client.queryCSV(ctx, queryDisks, columns, func(row []string) {
		s.disks = append(s.disks, diskSnapshot{
			name:  row[0],
			free:  parseInt(row[1]),
			total: parseInt(row[2]),
		})
	})
}

func (c *Collector) readProcesses(ctx context.Context, s *snapshot) error {
	var value string
	err := c.client.queryCSV(ctx, queryProcesses, []string{"longest_query"}, func(row []string) {
		value = row[0]
	})
	if err != nil {
		return err
	}
	s.longestQuery, err = parseFloat(value)
	return err
}

// parseFloat rejects NaN and infinity, which metrics cannot have.
func parseFloat(s string) (float64, error) {
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, err
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, fmt.Errorf("not a finite number: %s", s)
	}
	return v, nil
}

// parseInt returns the largest int64 for a UInt64 value above it.
func parseInt(s string) int64 {
	v, _ := strconv.ParseInt(s, 10, 64)
	return v
}
