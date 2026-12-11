// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"

	"github.com/stretchr/testify/require"
)

// collectCycle runs Collect inside a store cycle the way the job runtime does: commit on success, abort on error.
func collectCycle(t *testing.T, c *Collector) error {
	t.Helper()
	cc := mustCycleController(t, c.MetricStore())
	cc.BeginCycle()
	if err := c.Collect(context.Background()); err != nil {
		cc.AbortCycle()
		return err
	}
	require.NoError(t, cc.CommitCycleSuccess())
	return nil
}

// runCollectionQuery runs a server-wide collection query the way collect does, so the cycle writes its metrics, and
// requires it to succeed.
func runCollectionQuery(t *testing.T, c *Collector, op operation, run func() error) {
	t.Helper()
	require.NoError(t, c.runQuery(c.now(), op, run))
	require.True(t, c.queries.ok[op], "%s", op)
}

// publishCycle finishes a collection whose queries the test ran itself: it derives the cycle's values and writes
// them in one store cycle, then returns the series that cycle committed.
func publishCycle(t *testing.T, c *Collector) map[string]float64 {
	t.Helper()
	c.deriveMetrics()
	cc := mustCycleController(t, c.MetricStore())
	cc.BeginCycle()
	c.writeMetrics()
	require.NoError(t, cc.CommitCycleSuccess())
	return committedSeries(c)
}

// committedSeries returns the scalar series of the last successful cycle keyed by seriesKey.
func committedSeries(c *Collector) map[string]float64 {
	out := make(map[string]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, labels metrix.LabelView, v metrix.SampleValue) {
		var kv []string
		labels.Range(func(key, value string) bool {
			kv = append(kv, key, value)
			return true
		})
		out[seriesKey(name, kv...)] = v
	})
	return out
}

// seriesKey renders name{key="value",...} with the keys sorted; labels are key/value pairs.
func seriesKey(name string, labels ...string) string {
	if len(labels) == 0 {
		return name
	}
	pairs := make([][2]string, 0, len(labels)/2)
	for i := 0; i+1 < len(labels); i += 2 {
		pairs = append(pairs, [2]string{labels[i], labels[i+1]})
	}
	slices.SortFunc(pairs, func(a, b [2]string) int { return strings.Compare(a[0], b[0]) })
	var sb strings.Builder
	sb.WriteString(name)
	sb.WriteByte('{')
	for i, p := range pairs {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(p[0])
		sb.WriteByte('=')
		sb.WriteString(strconv.Quote(p[1]))
	}
	sb.WriteByte('}')
	return sb.String()
}

func tableSeries(name, db, schema, table string) string {
	return seriesKey(name, "database", db, "schema", schema, "table", table, "parent_table", "")
}

func indexSeries(name, db, schema, table, index string) string {
	return seriesKey(name, "database", db, "schema", schema, "table", table, "parent_table", "", "index", index)
}

func mustCycleController(t *testing.T, store metrix.CollectorStore) metrix.CycleController {
	t.Helper()
	managed, ok := metrix.AsCycleManagedStore(store)
	require.True(t, ok, "store does not expose cycle control")
	return managed.CycleController()
}
