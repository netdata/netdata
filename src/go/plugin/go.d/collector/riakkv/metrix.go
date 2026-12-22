// SPDX-License-Identifier: GPL-3.0-or-later

package riakkv

import (
	"math"
	"reflect"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// The first successful /stats response (usually Check) fixes the job's dimensions.
// A snapshot gauge can report a gap even on the first poll after detection.
type collectorMetrics struct {
	stats  metrix.SnapshotMeasureSetGauge
	fields []int
}

func newCollectorMetrics(store metrix.CollectorStore, stats *riakStats) collectorMetrics {
	// Use the JSON field names so there is only one list of supported Riak statistics.
	v := reflect.ValueOf(stats).Elem()
	var fields []int
	var specs []metrix.MeasureFieldSpec
	for i := 0; i < v.NumField(); i++ {
		if v.Field(i).IsNil() {
			continue
		}
		fields = append(fields, i)
		specs = append(specs, metrix.MeasureFieldSpec{
			Name: v.Type().Field(i).Tag.Get("json"),
		})
	}
	meter := store.Write().SnapshotMeter("")
	return collectorMetrics{
		stats:  meter.MeasureSetGauge("stats", metrix.WithMeasureSetFields(specs...)),
		fields: fields,
	}
}

func (m collectorMetrics) observe(stats *riakStats) {
	v := reflect.ValueOf(stats).Elem()
	values := make([]metrix.SampleValue, len(m.fields))
	for i, index := range m.fields {
		field := v.Field(index)
		if field.IsNil() {
			values[i] = math.NaN()
		} else {
			values[i] = float64(field.Elem().Int())
		}
	}
	m.stats.ObservePoint(metrix.MeasureSetPoint{
		Values: values,
	})
}
