// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRelationSelectionEmission(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(context.Background()))
	inserted := tableSeries("table_n_tup_ins", "db", "public", "t")
	hot := tableSeries("table_n_tup_hot_upd_perc", "db", "public", "t")
	observe := func(nTupIns int64) map[string]float64 {
		c.resetMetrics()
		m := c.getTableMetrics("t", "db", "public")
		m.updated = true
		m.nTupIns = nTupIns
		return publishCycle(t, c)
	}

	mx := observe(100)
	assert.Equal(t, 100.0, mx[inserted])
	assert.NotContains(t, mx, hot, "the first observation has no previous sample")
	mx = observe(110)
	assert.Equal(t, 110.0, mx[inserted])
	assert.Contains(t, mx, hot)

	// Leaving the selection retires the table: its series stop, so its charts show a gap.
	c.resetMetrics()
	delete(c.mx.tables, tableKey{db: "db", schema: "public", name: "t"})
	mx = publishCycle(t, c)
	assert.NotContains(t, mx, inserted)

	// A returning table starts from a new observation; no derivative state survives the retirement.
	mx = observe(10000)
	assert.Equal(t, 10000.0, mx[inserted])
	assert.NotContains(t, mx, hot)
}

func TestTableSourcesEmission(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(context.Background()))
	key := tableKey{db: "db", schema: "public", name: "t"}
	c.mx.tables[key] = newTableMetrics(nil, 1, "t", "db", "public")
	read := tableSeries("table_heap_blks_read", "db", "public", "t")
	miss := tableSeries("table_heap_blks_read_perc", "db", "public", "t")
	inserted := tableSeries("table_n_tup_ins", "db", "public", "t")

	for step := range 4 {
		c.resetMetrics()
		m := c.mx.tables[key]
		m.ioUpdated = true
		m.heapBlksRead.last = int64(100 + 10*step)
		m.heapBlksHit.last = int64(200 + 40*step)
		statsObserved := step == 1 || step == 3
		if statsObserved {
			m.updated = true
			m.nTupIns = int64(100 + 10*step)
		}

		mx := publishCycle(t, c)

		// I/O is written every cycle, whether or not the statistics source succeeded.
		assert.Equal(t, float64(100+10*step), mx[read], "step %d", step)
		if step > 0 {
			assert.Equal(t, 20.0, mx[miss], "step %d", step)
		} else {
			assert.NotContains(t, mx, miss, "step %d", step)
		}
		if statsObserved {
			assert.Equal(t, float64(100+10*step), mx[inserted], "step %d", step)
		} else {
			assert.NotContains(t, mx, inserted, "step %d", step)
		}
	}
}
