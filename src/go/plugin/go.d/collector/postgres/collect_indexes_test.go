// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"slices"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIndexIdentityAmbiguousNames(t *testing.T) {
	type index struct {
		oid         uint32
		table, name string
	}
	sizeChart := func(table, index string) string {
		return manifestChart{Context: "postgres.index_size", Labels: map[string]string{
			"database": "db", "schema": "public", "table": table, "parent_table": "", "index": index,
		}}.key()
	}
	tests := map[string]struct {
		indexes    []index
		wantCharts []string
		skip       string
	}{
		"index name extends the table name": {
			indexes:    []index{{11, "order_items", "pk"}, {12, "items", "pk_order"}},
			wantCharts: []string{sizeChart("items", "pk_order"), sizeChart("order_items", "pk")},
		},
		"table name extends into the index name": {
			indexes:    []index{{13, "a", "b_c"}, {14, "a_b", "c"}},
			wantCharts: []string{sizeChart("a", "b_c"), sizeChart("a_b", "c")},
			skip:       joinedChartIDLimitation,
		},
		"whitespace and underscore share one identity": {
			indexes:    []index{{21, "t", "a b"}, {22, "t", "a_b"}},
			wantCharts: []string{sizeChart("t", "a_b")},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			if test.skip != "" {
				t.Skip(test.skip)
			}
			c := New()
			require.NoError(t, c.Init(context.Background()))
			db, mock := newMock(t)
			c.db, c.MaxDBIndexes = db, 0
			r := newChartRenderer()
			for cycle := range 3 {
				rows := sqlmock.NewRows([]string{"datname", "indexrelid", "schemaname", "relname", "indexrelname", "size"})
				// The query has no ORDER BY; alternate the row order between cycles.
				for i := range test.indexes {
					idx := test.indexes[i]
					if cycle%2 == 1 {
						idx = test.indexes[len(test.indexes)-1-i]
					}
					rows.AddRow("db", idx.oid, "public", idx.table, idx.name, 100)
				}
				c.resetMetrics()
				mock.ExpectQuery(queryStatUserIndexes(false)).WillReturnRows(rows)
				require.NoError(t, c.collectIndexStatsIn(db))
				publishCycle(t, c)
				for _, ch := range r.plan(t, c) {
					if ch.Context == "postgres.index_size" {
						assert.Equal(t, 100.0, valueOrNaN(ch.Dims[0].Value), "cycle %d: chart %s", cycle, ch.key())
					}
				}
				assert.Empty(t, r.removed, "cycle %d", cycle)
				assert.Equal(t, slices.Sorted(slices.Values(test.wantCharts)), r.live("postgres.index_size"), "cycle %d", cycle)
			}
			assert.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
