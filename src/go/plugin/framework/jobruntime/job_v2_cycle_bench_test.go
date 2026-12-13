// SPDX-License-Identifier: GPL-3.0-or-later

package jobruntime

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// benchmarkV2CycleMetricsPerEntity is the number of series one entity writes per cycle.
const benchmarkV2CycleMetricsPerEntity = 10

type benchmarkV2CycleEntity struct {
	counters [5]metrix.SnapshotCounter
	gauges   [5]metrix.SnapshotGauge
}

// BenchmarkBV2CycleLabeledEntities measures one synchronous steady-state V2 job cycle (collect through bound
// per-entity instruments, commit, chart planning, emission to a discarded output) for a single host scope with
// labeled entities, ten series each, charted as five per-instance charts.
// ns/op is a dev-machine trend indicator, not a CI gate; allocs/op is the comparison metric.
func BenchmarkBV2CycleLabeledEntities(b *testing.B) {
	for _, entities := range []int{30, 210} {
		b.Run(fmt.Sprintf("series_%d", entities*benchmarkV2CycleMetricsPerEntity), func(b *testing.B) {
			store := metrix.NewCollectorStore()
			meter := store.Write().SnapshotMeter("")
			instruments := make([]benchmarkV2CycleEntity, entities)
			for i := range instruments {
				instruments[i] = newBenchmarkV2CycleEntity(meter, i)
			}
			tick := 0
			module := &mockModuleV2{
				store:    store,
				template: benchmarkV2CycleTemplate(),
				collectFunc: func(context.Context) error {
					tick++
					for i := range instruments {
						entity := &instruments[i]
						for k := range entity.counters {
							entity.counters[k].ObserveTotal(metrix.SampleValue(tick * (k + 1)))
						}
						for k := range entity.gauges {
							entity.gauges[k].Observe(metrix.SampleValue(i + k + tick%7))
						}
					}
					return nil
				},
			}
			job := NewJobV2(JobV2Config{
				PluginName:  pluginName,
				Name:        jobName,
				ModuleName:  modName,
				FullName:    modName + "_" + jobName,
				Module:      module,
				Out:         io.Discard,
				UpdateEvery: 1,
			})
			job.Mute()
			if err := job.postCheck(); err != nil {
				b.Fatalf("initialize JobV2: %v", err)
			}
			for range 3 {
				job.runOnce()
				if job.panicked.Load() || job.retries.Load() != 0 {
					b.Fatal("warm-up collection failed")
				}
			}
			b.Cleanup(job.Cleanup)

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				job.runOnce()
				if job.panicked.Load() || job.retries.Load() != 0 {
					b.Fatal("collection failed")
				}
			}
		})
	}
}

func newBenchmarkV2CycleEntity(meter metrix.SnapshotMeter, index int) benchmarkV2CycleEntity {
	meter = meter.WithLabels(
		metrix.Label{Key: "database", Value: "production"},
		metrix.Label{Key: "schema", Value: "public"},
		metrix.Label{Key: "table", Value: "table_" + strconv.Itoa(index)},
		metrix.Label{Key: "parent_table", Value: ""},
	)
	return benchmarkV2CycleEntity{
		counters: [5]metrix.SnapshotCounter{
			meter.Counter("table_n_tup_ins"),
			meter.Counter("table_n_tup_upd"),
			meter.Counter("table_n_tup_del"),
			meter.Counter("table_seq_scan"),
			meter.Counter("table_idx_scan"),
		},
		gauges: [5]metrix.SnapshotGauge{
			meter.Gauge("table_n_live_tup"),
			meter.Gauge("table_n_dead_tup"),
			meter.Gauge("table_total_size"),
			meter.Gauge("table_bloat_size"),
			meter.Gauge("table_null_columns"),
		},
	}
}

func benchmarkV2CycleTemplate() string {
	return `
version: v1
context_namespace: bench
groups:
  - metrics:
      - table_n_tup_ins
      - table_n_tup_upd
      - table_n_tup_del
      - table_seq_scan
      - table_idx_scan
      - table_n_live_tup
      - table_n_dead_tup
      - table_total_size
      - table_bloat_size
      - table_null_columns
    chart_defaults:
      instances:
        by_labels: [database, schema, table]
    charts:
      - title: Table throughput
        family: throughput
        context: table_ops_rows_rate
        units: rows/s
        type: stacked
        dimensions:
          - selector: table_n_tup_ins
            name: inserted
          - selector: table_n_tup_upd
            name: updated
          - selector: table_n_tup_del
            name: deleted
      - title: Table scans
        family: throughput
        context: table_scans_rate
        units: scans/s
        dimensions:
          - selector: table_seq_scan
            name: sequential
          - selector: table_idx_scan
            name: index
      - title: Table rows
        family: maintenance
        context: table_rows_count
        units: rows
        dimensions:
          - selector: table_n_live_tup
            name: live
          - selector: table_n_dead_tup
            name: dead
      - title: Table size
        family: size
        context: table_size
        units: bytes
        dimensions:
          - selector: table_total_size
            name: size
          - selector: table_bloat_size
            name: bloat
      - title: Table null columns
        family: maintenance
        context: table_null_columns
        units: columns
        dimensions:
          - selector: table_null_columns
            name: "null"
`
}
