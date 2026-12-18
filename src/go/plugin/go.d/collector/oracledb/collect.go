// SPDX-License-Identifier: GPL-3.0-or-later

package oracledb

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/sqlquery"
)

const precision = 1000

type snapshot struct {
	sysMetrics  map[string]float64
	sysStat     map[string]float64
	waitClasses map[string]float64
	tablespaces map[string]tablespace
}

func (c *Collector) collect(ctx context.Context) (*snapshot, error) {
	s := &snapshot{
		sysMetrics:  make(map[string]float64, len(sysMetricFields)),
		sysStat:     make(map[string]float64, len(sysStatFields)),
		waitClasses: make(map[string]float64),
		tablespaces: make(map[string]tablespace),
	}
	if err := c.collectSysMetrics(ctx, s); err != nil {
		return nil, fmt.Errorf("collect system metrics: %w", err)
	}
	if err := c.collectSysStat(ctx, s); err != nil {
		return nil, fmt.Errorf("collect activities: %w", err)
	}
	if err := c.collectWaitClass(ctx, s); err != nil {
		return nil, fmt.Errorf("collect wait time: %w", err)
	}
	if err := c.collectTablespace(ctx, s); err != nil {
		return nil, fmt.Errorf("collect tablespace: %w", err)
	}
	if len(s.sysMetrics)+len(s.sysStat)+len(s.waitClasses)+len(s.tablespaces) == 0 {
		return nil, errors.New("no metrics collected")
	}
	return s, nil
}

type row map[string]string

func (r row) number(column string) (float64, error) {
	v, err := strconv.ParseFloat(r[column], 64)
	if err != nil {
		return 0, fmt.Errorf("parse %s: %w", column, err)
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, fmt.Errorf("non-finite %s", column)
	}
	return v, nil
}

// forEachRow reuses the same row for the duration of a query.
func (c *Collector) forEachRow(ctx context.Context, query string, handle func(row) error) error {
	c.Debugf("executing query: %s", query)
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	var parseErr error
	r := make(row)
	_, err := sqlquery.QueryRows(ctx, c.db, query, func(column, value string, rowEnd bool) {
		if parseErr != nil {
			return
		}
		r[column] = value
		if rowEnd {
			parseErr = handle(r)
		}
	})
	if err != nil {
		return err
	}
	return parseErr
}
