// SPDX-License-Identifier: GPL-3.0-or-later

package mongo

import (
	"context"
	"fmt"
	"slices"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (c *Collector) selectedDatabases(ctx context.Context) ([]string, error) {
	names, err := c.conn.listDatabaseNames(ctx)
	if err != nil {
		return nil, fmt.Errorf("list databases: %w", err)
	}
	if c.dbSelector != nil {
		names = slices.DeleteFunc(names, func(db string) bool { return !c.dbSelector.MatchString(db) })
	}
	return names, nil
}

func (c *Collector) collectDBStats(ctx context.Context, s *snapshot) error {
	names, err := c.selectedDatabases(ctx)
	if err != nil {
		return err
	}
	s.databases = make(map[string]*documentDBStats, len(names))
	for _, db := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		stats, err := c.conn.dbStats(ctx, db)
		if err != nil {
			return fmt.Errorf("dbStats command failed: %w", err)
		}
		s.databases[db] = stats
	}
	s.databasesComplete = true
	return nil
}

func (m *mongoMetrics) observeDatabases(names []string, stats map[string]*documentDBStats) {
	for _, name := range names {
		labels := m.meter.LabelSet(metrix.Label{Key: "database", Value: name})
		s := stats[name]
		if s == nil {
			m.database.ObservePoint(m.database.gap, labels)
			continue
		}
		m.database.ObserveFields(map[string]float64{
			"collections":  float64(s.Collections),
			"indexes":      float64(s.Indexes),
			"views":        float64(s.Views),
			"documents":    float64(s.Objects),
			"data_size":    float64(s.DataSize),
			"index_size":   float64(s.IndexSize),
			"storage_size": float64(s.StorageSize),
		}, labels)
	}
}
