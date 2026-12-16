// SPDX-License-Identifier: GPL-3.0-or-later

package sql

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// metricBlock turns the rows of one configured metric block into chart values. Rows with the
// same row labels form a group, and every group is one instance of each chart in the block.
type metricBlock struct {
	dims         []dimension
	kv           *KVModeConfig // nil when dimensions read columns
	staticLabels []metrix.Label
	rowLabels    []RowLabelConfig

	// Groups live as long as the job. A group without rows gets explicit gaps, because a
	// missing row does not prove that the instance is gone.
	groups map[string]*rowGroup

	meter  metrix.SnapshotMeter
	values metrix.SnapshotMeasureSetGauge
	gauges []metrix.SnapshotGauge // replaces values, see newMetricBlock
}

type dimension struct {
	metric  string // the metric that the chart dimension selects
	source  string
	matches func(value string) bool // set for a status dimension
}

type rowGroup struct {
	labels metrix.LabelSet
	totals []dimTotal
	known  bool // seen by a read that completed
}

type dimTotal struct {
	value   int64
	present bool
}

func newMetricBlock(
	meter metrix.SnapshotMeter, name string, labels map[string]string, cfg MetricBlockConfig,
) *metricBlock {
	b := &metricBlock{
		meter:  meter,
		groups: make(map[string]*rowGroup),
	}
	if cfg.mode() == modeKV {
		b.kv = cfg.KVMode
	}
	b.setLabels(labels, cfg.LabelsFromRow)

	// Metric names are generated, because configured names may not be valid in selectors.
	var fields []metrix.MeasureFieldSpec
	for _, chart := range cfg.Charts {
		for _, dim := range chart.Dims {
			field := fmt.Sprintf("d%d", len(fields))
			fields = append(fields, metrix.MeasureFieldSpec{
				Name: field,
			})
			b.dims = append(b.dims, newDimension(name+"_"+field, dim))
		}
	}

	// A measure set adds its own "measure_field" label. It would overwrite a configured label
	// of that name, so such a block writes plain gauges instead.
	if b.hasLabel(metrix.MeasureSetFieldLabel) {
		for _, dim := range b.dims {
			b.gauges = append(b.gauges, meter.Gauge(dim.metric))
		}
	} else {
		b.values = meter.MeasureSetGauge(name, metrix.WithMeasureSetFields(fields...))
	}
	return b
}

func newDimension(metric string, cfg DimensionConfig) dimension {
	dim := dimension{
		metric: metric,
		source: cfg.Source,
	}
	if cfg.StatusWhen != nil {
		// Validation has already compiled the condition.
		dim.matches, _ = cfg.StatusWhen.matcher()
	}
	return dim
}

// setLabels resolves labels of the same name: a row label replaces a static label, and the
// last row label wins.
func (b *metricBlock) setLabels(static map[string]string, fromRow []RowLabelConfig) {
	for _, label := range fromRow {
		i := slices.IndexFunc(b.rowLabels, func(l RowLabelConfig) bool { return l.Name == label.Name })
		if i >= 0 {
			b.rowLabels[i] = label
		} else {
			b.rowLabels = append(b.rowLabels, label)
		}
		delete(static, label.Name)
	}
	for _, name := range slices.Sorted(maps.Keys(static)) {
		b.staticLabels = append(b.staticLabels, metrix.Label{
			Key:   name,
			Value: static[name],
		})
	}
}

func (b *metricBlock) hasLabel(name string) bool {
	return slices.Contains(b.staticLabelNames(), name) || slices.Contains(b.rowLabelNames(), name)
}

// staticLabelNames never returns nil, which would put every label of the series on the chart.
func (b *metricBlock) staticLabelNames() []string {
	names := make([]string, 0, len(b.staticLabels))
	for _, label := range b.staticLabels {
		names = append(names, label.Key)
	}
	return names
}

func (b *metricBlock) rowLabelNames() []string {
	names := make([]string, 0, len(b.rowLabels))
	for _, label := range b.rowLabels {
		names = append(names, label.Name)
	}
	return names
}

// startRead drops the previous totals, and the groups found only by a read that failed.
func (b *metricBlock) startRead() {
	for key, group := range b.groups {
		if !group.known {
			delete(b.groups, key)
			continue
		}
		clear(group.totals)
	}
}

func (b *metricBlock) completeRead() {
	for _, group := range b.groups {
		group.known = true
	}
}

func (b *metricBlock) addRow(row map[string]string) {
	group := b.rowGroup(row)
	if group == nil {
		return
	}

	if b.kv == nil {
		for i, dim := range b.dims {
			if value, ok := row[dim.source]; ok {
				group.totals[i].add(value, dim.matches)
			}
		}
		return
	}

	name, hasName := row[b.kv.NameCol]
	value, hasValue := row[b.kv.ValueCol]
	if !hasName || !hasValue {
		return
	}
	for i, dim := range b.dims {
		if dim.source == name {
			group.totals[i].add(value, dim.matches)
		}
	}
}

// rowGroup returns the group of a row, or nil when the result lacks a label column.
func (b *metricBlock) rowGroup(row map[string]string) *rowGroup {
	key, ok := b.groupKey(row)
	if !ok {
		return nil
	}
	group := b.groups[key]
	if group == nil {
		group = &rowGroup{
			labels: b.labelSet(row),
			totals: make([]dimTotal, len(b.dims)),
		}
		b.groups[key] = group
	}
	return group
}

var groupKeyReplacer = strings.NewReplacer(" ", "_", ".", "_")

// groupKey ignores letter case and treats a space, "." and "_" as equal. The group keeps the
// label values of its first row.
func (b *metricBlock) groupKey(row map[string]string) (string, bool) {
	var key string
	for i, label := range b.rowLabels {
		value, ok := row[label.Source]
		if !ok {
			return "", false
		}
		if i == 0 {
			key = value
		} else {
			key += "_" + value
		}
	}
	return strings.ToLower(groupKeyReplacer.Replace(key)), true
}

func (b *metricBlock) labelSet(row map[string]string) metrix.LabelSet {
	labels := slices.Clone(b.staticLabels)
	for _, label := range b.rowLabels {
		labels = append(labels, metrix.Label{
			Key:   label.Name,
			Value: row[label.Source],
		})
	}
	return b.meter.LabelSet(labels...)
}

func (b *metricBlock) write() {
	values := make([]float64, len(b.dims))
	for _, group := range b.groups {
		for i, total := range group.totals {
			values[i] = total.float64()
		}
		if b.values != nil {
			b.values.ObservePoint(metrix.MeasureSetPoint{
				Values: values,
			}, group.labels)
		} else {
			b.writeGauges(values, group.labels)
		}
	}
}

// writeGauges skips missing values: a plain gauge cannot carry an explicit gap.
func (b *metricBlock) writeGauges(values []float64, labels metrix.LabelSet) {
	for i, value := range values {
		if !math.IsNaN(value) {
			b.gauges[i].Observe(value, labels)
		}
	}
}

// add sums the values of a group. A status dimension is 1 when any of its rows matches.
func (t *dimTotal) add(value string, matches func(string) bool) {
	t.present = true
	switch {
	case matches == nil:
		t.value += parseInt(value)
	case t.value == 0 && matches(value):
		t.value = 1
	}
}

// float64 returns NaN, which charts show as a gap, when no row had the dimension.
func (t dimTotal) float64() float64 {
	if !t.present {
		return math.NaN()
	}
	return float64(t.value)
}

// parseInt reads a SQL value as a whole number: fractions are dropped, booleans and their
// common spellings are 1 or 0, and NULL or any other text is 0.
func parseInt(s string) int64 {
	if s == "" {
		return 0
	}
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		return i
	}
	// PostgreSQL has NaN and infinite numbers. Converting them to int64 depends on the CPU.
	if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
		return int64(f)
	}
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true", "t", "yes", "y", "on", "up":
		return 1
	}
	return 0
}
