// SPDX-License-Identifier: GPL-3.0-or-later

package sql

import (
	"math"
	"slices"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type metricBlock struct {
	meter     metrix.SnapshotMeter
	values    metrix.SnapshotMeasureSetGauge
	scalars   []metrix.SnapshotGauge
	dims      []ConfigDimConfig
	kv        *ConfigKVMode
	static    []metrix.Label
	rowLabels []ConfigLabelFromRow
	detected  map[string]metrix.LabelSet

	// Reuse compiled labels and aggregation buffers for one poll. Missing
	// groups drop out of this map when the next result replaces it.
	previous map[string]*rowGroup
}

type rowGroup struct {
	labels metrix.LabelSet
	fields []fieldValue
}

type fieldValue struct {
	total   int64
	present bool
}

func (b *metricBlock) addRow(groups map[string]*rowGroup, row map[string]string, check bool) {
	key, ok := b.groupKey(row)
	if !ok {
		return
	}
	group := groups[key]
	if group == nil {
		group = b.previous[key]
		if group == nil {
			group = &rowGroup{
				labels: b.labels(row),
			}
			if !check {
				group.fields = make([]fieldValue, len(b.dims))
			}
		} else {
			clear(group.fields)
		}
		groups[key] = group
	}
	if check {
		return
	}

	var keyName, value string
	if b.kv != nil {
		var hasName, hasValue bool
		keyName, hasName = row[b.kv.NameCol]
		value, hasValue = row[b.kv.ValueCol]
		if !hasName || !hasValue {
			return
		}
	}
	for i, dim := range b.dims {
		if b.kv == nil {
			value, ok = row[dim.Source]
			if !ok {
				continue
			}
		} else if dim.Source != keyName {
			continue
		}
		field := &group.fields[i]
		field.present = true
		if dim.StatusWhen == nil {
			field.total += toInt64(value)
		} else if field.total == 0 && dim.StatusWhen.matches(value) {
			field.total = 1
		}
	}
}

// Keep the SQL collector's case-insensitive row grouping and first label spelling.
var groupReplacer = strings.NewReplacer(" ", "_", ".", "_")

func (b *metricBlock) groupKey(row map[string]string) (string, bool) {
	switch len(b.rowLabels) {
	case 0:
		return "", true
	case 1:
		value, ok := row[b.rowLabels[0].Source]
		return normalizeGroupKey(value), ok
	}

	var key strings.Builder
	for i, label := range b.rowLabels {
		v, ok := row[label.Source]
		if !ok {
			return "", false
		}
		if i > 0 {
			key.WriteByte('_')
		}
		key.WriteString(v)
	}
	return normalizeGroupKey(key.String()), true
}

func normalizeGroupKey(key string) string {
	if strings.ContainsAny(key, " .") {
		key = groupReplacer.Replace(key)
	}
	return strings.ToLower(key)
}

func (b *metricBlock) labels(row map[string]string) metrix.LabelSet {
	labels := make([]metrix.Label, len(b.static), len(b.static)+len(b.rowLabels))
	copy(labels, b.static)
	for _, l := range b.rowLabels {
		labels = append(labels, metrix.Label{
			Key:   l.Name,
			Value: row[l.Source],
		})
	}
	return b.meter.LabelSet(labels...)
}

func (sw *ConfigStatusWhen) matches(value string) bool {
	switch {
	case sw.Equals != "":
		return value == sw.Equals
	case len(sw.In) > 0:
		return slices.Contains(sw.In, value)
	case sw.re != nil:
		return sw.re.MatchString(value)
	default:
		return false
	}
}

func (b *metricBlock) write(groups map[string]*rowGroup) {
	// Use a complete point for each result group. Missing columns and KV keys
	// create gaps even on the first observation. Algorithms are set per chart.
	point := metrix.MeasureSetPoint{
		Values: make([]float64, len(b.dims)),
	}
	for _, group := range groups {
		for i, field := range group.fields {
			if !field.present {
				point.Values[i] = math.NaN()
				continue
			}
			point.Values[i] = float64(field.total)
			if b.scalars != nil {
				b.scalars[i].Observe(point.Values[i], group.labels)
			}
		}
		if b.values != nil {
			b.values.ObservePoint(point, group.labels)
		}
	}
	b.previous = groups
}
