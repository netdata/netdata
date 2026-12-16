// SPDX-License-Identifier: GPL-3.0-or-later

package mongodb

import (
	"context"
	"fmt"
	"slices"
)

func (c *Collector) collectDatabases(ctx context.Context, s *snapshot) error {
	names, err := c.selectedDatabases(ctx)
	if err != nil {
		return err
	}

	s.databases = make(map[string]*documentDBStats, len(names))
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		stats, err := c.conn.dbStats(ctx, name)
		if err != nil {
			return fmt.Errorf("dbStats command failed: %w", err)
		}
		s.databases[name] = stats
	}
	s.databasesComplete = true

	return nil
}

// selectedDatabases lists the databases the selector matches, or every database without a selector. Functions use
// it too.
func (c *Collector) selectedDatabases(ctx context.Context) ([]string, error) {
	names, err := c.conn.listDatabaseNames(ctx)
	if err != nil {
		return nil, fmt.Errorf("list databases: %w", err)
	}
	if c.dbSelector != nil {
		names = slices.DeleteFunc(names, func(name string) bool { return !c.dbSelector.MatchString(name) })
	}
	return names, nil
}
