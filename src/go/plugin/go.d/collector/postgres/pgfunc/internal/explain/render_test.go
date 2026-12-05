// SPDX-License-Identifier: GPL-3.0-or-later

package explain

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRenderPlanText(t *testing.T) {
	tests := map[string]struct {
		fixture string
		want    string
	}{
		"join": {
			fixture: "pg17_generic_join.json",
			want: `Limit  (cost=969.83..969.83 rows=1 width=43)
  ->  Sort  (cost=969.83..969.84 rows=2 width=43)
        Sort Key: (count(*)) DESC
        ->  HashAggregate  (cost=969.80..969.82 rows=2 width=43)
              Group Key: c.region
              Planned Partitions: 0
              ->  Hash Join  (cost=267.38..907.30 rows=8333 width=7)
                    Hash Cond: (o.customer_id = c.id)
                    Inner Unique: true
                    ->  Bitmap Heap Scan on app.orders o  (cost=211.38..829.38 rows=8333 width=8)
                          Filter: (o.status = $1)
                          Recheck Cond: (o.customer_id > $2)
                          ->  Bitmap Index Scan on orders_customer_idx  (cost=0.00..209.29 rows=16667 width=0)
                                Index Cond: (o.customer_id > $2)
                    ->  Hash  (cost=31.00..31.00 rows=2000 width=7)
                          ->  Seq Scan on app.customers c  (cost=0.00..31.00 rows=2000 width=7)`,
		},
		"subplans": {
			fixture: "pg17_initplan_cte.json",
			want: `Nested Loop Semi Join  (cost=1230.40..1485.10 rows=334 width=12)
  Inner Unique: false
  CTE big
    ->  HashAggregate  (cost=1118.00..1143.00 rows=2000 width=36)
          Group Key: orders.customer_id
          Planned Partitions: 0
          ->  Seq Scan on app.orders  (cost=0.00..868.00 rows=50000 width=8)
  InitPlan 2
    ->  Aggregate  (cost=36.00..36.01 rows=1 width=32)
          ->  Seq Scan on app.customers  (cost=0.00..31.00 rows=2000 width=3)
  ->  Hash Join  (cost=51.10..93.44 rows=334 width=16)
        Hash Cond: (c.id = big.customer_id)
        Inner Unique: true
        ->  Seq Scan on app.customers c  (cost=0.00..36.00 rows=1000 width=12)
              Filter: (c.region = (InitPlan 2).col1)
        ->  Hash  (cost=48.64..48.64 rows=197 width=4)
              ->  HashAggregate  (cost=46.67..48.64 rows=197 width=4)
                    Group Key: big.customer_id
                    Planned Partitions: 0
                    ->  CTE Scan on big  (cost=0.00..45.00 rows=667 width=4)
                          Filter: (big.s > $1)
  ->  Index Scan using orders_customer_idx on app.orders o  (cost=0.29..2.51 rows=12 width=4)
        Filter: (o.status = $2)
        Index Cond: (o.customer_id = c.id)`,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			plan, err := ParseJSON([]byte(readPlanFixture(t, tc.fixture)))
			require.NoError(t, err)
			text := renderPlanText(plan.root)
			assert.Equal(t, tc.want, text)
			// The rendering reads back as a plan of the same shape.
			assert.Len(t, ParseText(text), len(planRows(plan.root)))
		})
	}
}
