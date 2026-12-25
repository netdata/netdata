// SPDX-License-Identifier: GPL-3.0-or-later

package metrix

import (
	"strings"
)

func flattenSnapshot(src *readSnapshot) *readSnapshot {
	series := snapshotSeriesView(src)

	// Size every structured family first so all children share exactly-sized blocks,
	// and the series map holds the scalars and every child without growing.
	var b flattenBlock
	var need flattenSize
	// Only the projection holds this index. Each canonical parent reserves
	// one contiguous range of field descriptors in the existing block.
	var fields map[*instrumentDescriptor]int
	var previous *snapshotSeriesIndex
	if src.collector != nil {
		previous = src.collector.flatOrderHint.Value()
		if n := src.collector.measureParentsHint; n > 0 {
			fields = make(map[*instrumentDescriptor]int, n)
		}
	}
	var rows int
	var measures flattenSize
	reserved := 0
	scalars := 0
	for _, s := range series {
		switch {
		case s.desc == nil:
		case isScalarKind(s.desc.kind):
			scalars++
		default:
			size := b.size(s)
			if fields != nil && s.desc.kind == kindMeasureSet && size.descs > 0 {
				if _, exists := fields[s.desc]; !exists {
					fields[s.desc] = reserved
					reserved += size.descs
				}
				rows++
				measures.add(size)
				continue
			}
			need.add(size)
		}
	}
	dst := &readSnapshot{
		collectMeta: src.collectMeta,
		series:      make(map[string]*committedSeries, scalars+need.children+measures.children),
	}
	b.init(dst, need)
	var measureBlock flattenBlock
	var layout *measureLayout
	if rows > 0 {
		if previous != nil && previous.measures.matches(series, rows) {
			layout = previous.measures
		}
		measureBlock.prepareMeasures(dst, layout, rows, measures, reserved)
	}
	for _, s := range series {
		if s.desc == nil {
			continue
		}
		switch s.desc.kind {
		case kindGauge, kindCounter:
			dst.series[s.key] = s
		case kindHistogram:
			b.appendHistogram(s)
		case kindSummary:
			b.appendSummary(s)
		case kindStateSet:
			b.appendStateSet(s)
		case kindMeasureSet:
			if first, ok := fields[s.desc]; ok {
				if layout == nil {
					measureBlock.appendMeasureSet(s, measureBlock.descs[first:reserved])
				}
			} else {
				b.appendMeasureSet(s, nil)
			}
		}
	}

	if layout != nil {
		// Validation covers the entire group. Use exactly its original row
		// order so identity offsets agree, regardless of Go map iteration.
		for _, row := range layout.rows {
			measureBlock.appendMeasureSet(series[row.id.key], measureBlock.descs[fields[row.desc]:reserved])
		}
	}
	var hint []*committedSeries
	if previous != nil && len(previous.scalars) == len(dst.series) {
		hint = previous.scalars
	}
	dst.index = buildSnapshotSeriesIndex(dst.series, dst.collectMeta, hint)
	dst.index.measures = measureBlock.layout
	return dst
}

// flattenBlock builds the flattened children of one snapshot's structured series.
// Blocks are sized before use so pointers stay valid. Repeated measure sets
// use a separate block so sharing their identities cannot pin unrelated labels
// or samples. Each structured series building new identities gets
// one text allocation holding its children's derived names, canonical labels keys
// and series keys. Consumers keep series IDs and label values across snapshots
// (chartengine route caches and dimension names), so text is not shared across
// series: a retained ID pins only its own series' text. Bucket and quantile label
// values come from the descriptor schema.
type flattenBlock struct {
	dst            *readSnapshot
	src            *committedSeries
	children       []flattenedChild
	descs          []instrumentDescriptor
	labels         []Label
	text           strings.Builder
	layout         *measureLayout
	measureSamples []committedSeries
	reusing        bool
}

// A layout owns identities and their label/text backing, never sample
// values or a previous snapshot. Only the existing weak index hint crosses
// a commit. If any row changed, release the whole layout and build anew.
type measureLayout struct {
	rows []measureRow
	ids  []seriesIdentity
}

type measureRow struct {
	id   *seriesIdentity
	desc *instrumentDescriptor
}

func (l *measureLayout) matches(series map[string]*committedSeries, rows int) bool {
	if l == nil || len(l.rows) != rows {
		return false
	}
	for _, row := range l.rows {
		s := series[row.id.key]
		if s == nil || s.seriesIdentity != row.id || s.desc != row.desc || !measureSetFlattenable(s) {
			return false
		}
	}
	return true
}

func (b *flattenBlock) prepareMeasures(dst *readSnapshot, layout *measureLayout, rows int, need flattenSize, reserved int) {
	b.dst = dst
	b.descs = make([]instrumentDescriptor, reserved)
	b.measureSamples = make([]committedSeries, 0, need.children)
	if layout != nil {
		b.layout = layout
		b.reusing = true
		return
	}
	b.layout = &measureLayout{rows: make([]measureRow, 0, rows), ids: make([]seriesIdentity, 0, need.children)}
	b.labels = make([]Label, 0, need.labels)
}

// flattenedChild keeps a flattened series and its identity in one block entry.
type flattenedChild struct {
	series   committedSeries
	identity seriesIdentity
}

// flattenSize counts what a structured family's children occupy: shared block
// entries and the family's own text.
type flattenSize struct {
	children int
	descs    int
	labels   int
	text     int
}

func (n *flattenSize) add(o flattenSize) {
	n.children += o.children
	n.descs += o.descs
	n.labels += o.labels
}

func (b *flattenBlock) init(dst *readSnapshot, need flattenSize) {
	b.dst = dst
	if need.children == 0 {
		return
	}
	b.children = make([]flattenedChild, 0, need.children)
	b.descs = make([]instrumentDescriptor, 0, need.descs)
	if need.labels > 0 {
		b.labels = make([]Label, 0, need.labels)
	}
}

// begin starts a structured family's text buffer.
func (b *flattenBlock) begin(src *committedSeries, need flattenSize) {
	b.src = src
	b.text = strings.Builder{}
	b.text.Grow(need.text)
}

// size sizes the children the matching append method publishes for src.
func (b *flattenBlock) size(src *committedSeries) flattenSize {
	b.src = src
	switch src.desc.kind {
	case kindHistogram:
		return b.sizeHistogram()
	case kindSummary:
		return b.sizeSummary()
	case kindStateSet:
		return b.sizeStateSet()
	case kindMeasureSet:
		return b.sizeMeasureSet()
	}
	return flattenSize{}
}

// mergedSets sizes the label backing of children that each add one label to src.
func (b *flattenBlock) mergedSets(children int) int {
	return children * (len(b.src.labels) + 1)
}

// Text sizing: each child writes, in order, its derived name (if any), its canonical
// labels key (if merged) and its series key. Sizes are exact except that replacing
// an existing source label shortens the key.

// labelsKeyLen is the canonical labels key length after adding one label.
func (b *flattenBlock) labelsKeyLen(key string, valueLen int) int {
	return len(b.src.labelsKey) + len(key) + valueLen + 2
}

// keyLen is the makeSeriesKey length for the source host scope.
func (b *flattenBlock) keyLen(nameLen, labelsKeyLen int) int {
	n := nameLen
	if b.src.hostScopeKey != "" {
		n += len(b.src.hostScopeKey) + 1
	}
	if labelsKeyLen > 0 {
		n += labelsKeyLen + 1
	}
	return n
}

// mergedChildLen sizes a child that adds one label and uses a name of the given length.
func (b *flattenBlock) mergedChildLen(nameLen int, key, value string) int {
	labelsKey := b.labelsKeyLen(key, len(value))
	return labelsKey + b.keyLen(nameLen, labelsKey)
}

// scalarChildLen sizes a count/sum child: its name and its key over the source labels.
func (b *flattenBlock) scalarChildLen(nameLen int) int {
	return nameLen + b.keyLen(nameLen, len(b.src.labelsKey))
}

func (b *flattenBlock) take(start int) string {
	return b.text.String()[start:]
}

func (b *flattenBlock) joinName(sep, suffix string) string {
	start := b.text.Len()
	b.text.WriteString(b.src.name)
	b.text.WriteString(sep)
	b.text.WriteString(suffix)
	return b.take(start)
}

// seriesKey writes makeSeriesKey(src.hostScopeKey, name, labelsKey).
func (b *flattenBlock) seriesKey(name, labelsKey string) string {
	start := b.beginKey()
	b.text.WriteString(name)
	return b.endKey(start, labelsKey)
}

func (b *flattenBlock) beginKey() int {
	start := b.text.Len()
	if b.src.hostScopeKey != "" {
		b.text.WriteString(b.src.hostScopeKey)
		b.text.WriteByte('\xff')
	}
	return start
}

func (b *flattenBlock) endKey(start int, labelsKey string) string {
	if labelsKey != "" {
		b.text.WriteByte('\xfe')
		b.text.WriteString(labelsKey)
	}
	return b.take(start)
}

func (b *flattenBlock) mergeLabel(key, value string) ([]Label, string, bool) {
	start, textStart := len(b.labels), b.text.Len()
	labels, ok := appendCanonicalLabel(b.labels, &b.text, b.src.labels, Label{
		Key:   key,
		Value: value,
	})
	if !ok {
		return nil, "", false
	}
	b.labels = labels
	return labels[start:len(labels):len(labels)], b.take(textStart), true
}

func (b *flattenBlock) desc(kind metricKind, name string, meta MetricMeta) *instrumentDescriptor {
	b.descs = append(b.descs, b.descriptor(kind, name, meta))
	return &b.descs[len(b.descs)-1]
}

func (b *flattenBlock) descriptor(kind metricKind, name string, meta MetricMeta) instrumentDescriptor {
	return instrumentDescriptor{
		name:      name,
		kind:      kind,
		mode:      b.src.desc.mode,
		freshness: b.src.desc.freshness,
		window:    b.src.desc.window,
		meta:      meta,
	}
}

// child publishes one flattened series sharing the source host scope.
func (b *flattenBlock) child(
	name string,
	labels []Label,
	labelsKey, key string,
	desc *instrumentDescriptor,
) *committedSeries {
	identity := seriesIdentity{
		id:           SeriesID(key),
		hash64:       seriesIDHash(SeriesID(key)),
		key:          key,
		name:         name,
		hostScopeKey: b.src.hostScopeKey,
		hostScope:    b.src.hostScope,
		labels:       labels,
		labelsKey:    labelsKey,
	}
	if b.layout != nil {
		b.layout.ids = append(b.layout.ids, identity)
		return b.measureChild(&b.layout.ids[len(b.layout.ids)-1], desc)
	}
	b.children = append(b.children, flattenedChild{identity: identity})
	child := &b.children[len(b.children)-1]
	child.series = committedSeries{
		seriesIdentity:   &child.identity,
		seriesAggregates: noSeriesAggregates,
		desc:             desc,
	}
	b.dst.series[key] = &child.series
	return &child.series
}

func (b *flattenBlock) measureChild(id *seriesIdentity, desc *instrumentDescriptor) *committedSeries {
	b.measureSamples = append(b.measureSamples, committedSeries{seriesIdentity: id, seriesAggregates: noSeriesAggregates, desc: desc})
	child := &b.measureSamples[len(b.measureSamples)-1]
	b.dst.series[id.key] = child
	return child
}

func histogramFlattenable(src *committedSeries) bool {
	schema := src.desc.histogram
	// A cumulative length mismatch is a malformed snapshot; Histogram() also reports unavailable.
	return schema != nil && len(src.histogramCumulative) == len(schema.bounds)
}

func (b *flattenBlock) sizeHistogram() flattenSize {
	src := b.src
	if !histogramFlattenable(src) {
		return flattenSize{}
	}
	labels := src.desc.histogram.bucketLabels()
	bucketNameLen := len(src.name) + len("_bucket")
	text := bucketNameLen
	for _, value := range labels {
		text += b.mergedChildLen(bucketNameLen, HistogramBucketLabel, value)
	}
	text += b.scalarChildLen(len(src.name)+len("_count")) + b.scalarChildLen(len(src.name)+len("_sum"))
	return flattenSize{
		children: len(labels) + 2,
		descs:    3,
		labels:   b.mergedSets(len(labels)),
		text:     text,
	}
}

func (b *flattenBlock) appendHistogram(src *committedSeries) {
	if !histogramFlattenable(src) {
		return
	}
	b.begin(src, b.size(src))
	schema := src.desc.histogram
	values := schema.bucketLabels()
	bucketName := b.joinName("", "_bucket")

	hasPrev := flattenedCounterDeltaSupported(src) && src.histogramHasPrev &&
		len(src.histogramPreviousCumulative) == len(schema.bounds)
	bucketDesc := b.desc(kindCounter, bucketName, src.desc.meta)
	bucketMeta := flattenedSeriesMeta(src.meta, MetricKindCounter, MetricKindHistogram, FlattenRoleHistogramBucket)
	prevCumulative := SampleValue(0)
	for i := range schema.bounds {
		cumulative := src.histogramCumulative[i]
		bucketValue := cumulative - prevCumulative
		prevCumulative = cumulative

		labels, labelsKey, ok := b.mergeLabel(HistogramBucketLabel, values[i])
		if !ok {
			continue
		}
		series := b.child(bucketName, labels, labelsKey, b.seriesKey(bucketName, labelsKey), bucketDesc)
		series.value = bucketValue
		series.meta = bucketMeta
		previous := SampleValue(0)
		if hasPrev {
			previous = src.histogramPreviousCumulative[i] - previousHistogramBucketFloor(src.histogramPreviousCumulative, i)
		}
		setFlattenedCounterState(
			series,
			bucketValue,
			previous,
			hasPrev,
			src.histogramCurrentSeq,
			src.histogramPreviousSeq,
		)
	}

	if labels, labelsKey, ok := b.mergeLabel(HistogramBucketLabel, values[len(schema.bounds)]); ok {
		series := b.child(bucketName, labels, labelsKey, b.seriesKey(bucketName, labelsKey), bucketDesc)
		series.value = src.histogramCount - prevCumulative
		series.meta = bucketMeta
		previous := SampleValue(0)
		if hasPrev {
			previous = src.histogramPreviousCount
			if len(src.histogramPreviousCumulative) > 0 {
				previous -= src.histogramPreviousCumulative[len(src.histogramPreviousCumulative)-1]
			}
		}
		setFlattenedCounterState(
			series,
			src.histogramCount-prevCumulative,
			previous,
			hasPrev,
			src.histogramCurrentSeq,
			src.histogramPreviousSeq,
		)
	}

	scalarPrev := flattenedCounterDeltaSupported(src) && src.histogramHasPrev
	b.scalar("_count", src.histogramCount, src.histogramPreviousCount, scalarPrev,
		flattenedSeriesMeta(src.meta, MetricKindCounter, MetricKindHistogram, FlattenRoleHistogramCount))
	b.scalar("_sum", src.histogramSum, src.histogramPreviousSum, scalarPrev,
		flattenedSeriesMeta(src.meta, MetricKindCounter, MetricKindHistogram, FlattenRoleHistogramSum))
}

// scalar publishes a histogram or summary count/sum child over the source labels.
func (b *flattenBlock) scalar(suffix string, value, previous SampleValue, hasPrev bool, meta SeriesMeta) {
	name := b.joinName("", suffix)
	src := b.src
	series := b.child(
		name,
		src.labels,
		src.labelsKey,
		b.seriesKey(name, src.labelsKey),
		b.desc(kindCounter, name, src.desc.meta),
	)
	series.value = value
	series.meta = meta
	series.counterNoResetFallback = flattenedCounterNoResetFallback(meta)
	setFlattenedCounterState(
		series,
		value,
		previous,
		hasPrev,
		flattenedCounterCurrentSeq(src, meta),
		flattenedCounterPreviousSeq(src, meta),
	)
}

func summaryQuantileCount(src *committedSeries) int {
	if src.desc.summary == nil {
		return 0
	}
	return len(src.desc.summary.quantiles)
}

func (b *flattenBlock) sizeSummary() flattenSize {
	src := b.src
	if !summaryQuantilesMatchSchema(src) {
		return flattenSize{}
	}
	quantiles := summaryQuantileCount(src)
	text := b.scalarChildLen(len(src.name)+len("_count")) + b.scalarChildLen(len(src.name)+len("_sum"))
	if quantiles > 0 {
		for _, value := range src.desc.summary.quantileLabels() {
			text += b.mergedChildLen(len(src.name), SummaryQuantileLabel, value)
		}
	}
	descs := 2
	if quantiles > 0 {
		descs++
	}
	return flattenSize{
		children: 2 + quantiles,
		descs:    descs,
		labels:   b.mergedSets(quantiles),
		text:     text,
	}
}

func (b *flattenBlock) appendSummary(src *committedSeries) {
	if !summaryQuantilesMatchSchema(src) {
		return
	}
	b.begin(src, b.size(src))

	scalarPrev := flattenedCounterDeltaSupported(src) && src.summaryHasPrev
	b.scalar("_count", src.summaryCount, src.summaryPreviousCount, scalarPrev,
		flattenedSeriesMeta(src.meta, MetricKindCounter, MetricKindSummary, FlattenRoleSummaryCount))
	b.scalar("_sum", src.summarySum, src.summaryPreviousSum, scalarPrev,
		flattenedSeriesMeta(src.meta, MetricKindCounter, MetricKindSummary, FlattenRoleSummarySum))

	if summaryQuantileCount(src) == 0 {
		return
	}
	quantileDesc := b.desc(kindGauge, src.name, src.desc.meta)
	quantileMeta := flattenedSeriesMeta(src.meta, MetricKindGauge, MetricKindSummary, FlattenRoleSummaryQuantile)
	for i, value := range src.desc.summary.quantileLabels() {
		labels, labelsKey, ok := b.mergeLabel(SummaryQuantileLabel, value)
		if !ok {
			continue
		}
		series := b.child(src.name, labels, labelsKey, b.seriesKey(src.name, labelsKey), quantileDesc)
		series.value = src.summaryQuantiles[i]
		series.meta = quantileMeta
	}
}

func summaryQuantilesMatchSchema(src *committedSeries) bool {
	schema := src.desc.summary
	if schema == nil {
		return len(src.summaryQuantiles) == 0
	}
	return len(src.summaryQuantiles) == len(schema.quantiles)
}

func previousHistogramBucketFloor(values []SampleValue, idx int) SampleValue {
	if idx == 0 {
		return 0
	}
	return values[idx-1]
}

func flattenedCounterDeltaSupported(src *committedSeries) bool {
	// Cycle-window histogram and summary samples are independent per cycle.
	return src.desc != nil && src.desc.window == WindowCumulative
}

func setFlattenedCounterState(series *committedSeries, current, previous SampleValue, hasPrev bool, currentSeq, previousSeq uint64) {
	series.counterCurrent = current
	series.counterCurrentSeq = currentSeq
	if !hasPrev {
		return
	}
	series.counterPrevious = previous
	series.counterPreviousSeq = previousSeq
	series.counterHasPrev = true
}

func flattenedCounterCurrentSeq(src *committedSeries, meta SeriesMeta) uint64 {
	switch meta.SourceKind {
	case MetricKindHistogram:
		return src.histogramCurrentSeq
	case MetricKindSummary:
		return src.summaryCurrentSeq
	default:
		return 0
	}
}

func flattenedCounterPreviousSeq(src *committedSeries, meta SeriesMeta) uint64 {
	switch meta.SourceKind {
	case MetricKindHistogram:
		return src.histogramPreviousSeq
	case MetricKindSummary:
		return src.summaryPreviousSeq
	default:
		return 0
	}
}

func flattenedCounterNoResetFallback(meta SeriesMeta) bool {
	return meta.FlattenRole == FlattenRoleHistogramSum || meta.FlattenRole == FlattenRoleSummarySum
}

func (b *flattenBlock) sizeStateSet() flattenSize {
	src := b.src
	schema := src.desc.stateSet
	if schema == nil {
		return flattenSize{}
	}
	text := 0
	for _, state := range schema.states {
		text += b.mergedChildLen(len(src.name), src.name, state)
	}
	return flattenSize{
		children: len(schema.states),
		descs:    1,
		labels:   b.mergedSets(len(schema.states)),
		text:     text,
	}
}

func (b *flattenBlock) appendStateSet(src *committedSeries) {
	schema := src.desc.stateSet
	if schema == nil {
		return
	}
	b.begin(src, b.size(src))
	stateDesc := b.desc(kindGauge, src.name, src.desc.meta)
	stateMeta := flattenedSeriesMeta(src.meta, MetricKindGauge, MetricKindStateSet, FlattenRoleStateSetState)
	for _, state := range schema.states {
		labels, labelsKey, ok := b.mergeLabel(src.name, state)
		if !ok {
			continue
		}
		series := b.child(src.name, labels, labelsKey, b.seriesKey(src.name, labelsKey), stateDesc)
		if src.stateSetValues[state] {
			series.value = 1
		}
		series.meta = stateMeta
	}
}

func measureSetFlattenable(src *committedSeries) bool {
	schema := src.desc.measureSet
	return schema != nil && len(src.measureValues()) == len(schema.fields)
}

func (b *flattenBlock) sizeMeasureSet() flattenSize {
	src := b.src
	if !measureSetFlattenable(src) {
		return flattenSize{}
	}
	fields := src.desc.measureSet.fields
	text := 0
	for _, field := range fields {
		name := len(src.name) + 1 + len(field.Name)
		labelsKey := b.labelsKeyLen(MeasureSetFieldLabel, len(field.Name))
		text += b.keyLen(name, labelsKey)
	}
	return flattenSize{
		children: len(fields),
		descs:    len(fields),
		labels:   b.mergedSets(len(fields)),
		text:     text,
	}
}

func (b *flattenBlock) appendMeasureSet(src *committedSeries, shared []instrumentDescriptor) {
	if !measureSetFlattenable(src) {
		return
	}
	if b.reusing {
		b.src = src
	} else {
		b.begin(src, b.size(src))
		if b.layout != nil {
			b.layout.rows = append(b.layout.rows, measureRow{src.seriesIdentity, src.desc})
		}
	}
	schema := src.desc.measureSet
	kind := MetricKindGauge
	descKind := kindGauge
	if schema.semantics == MeasureSetSemanticsCounter {
		kind = MetricKindCounter
		descKind = kindCounter
	}

	fieldMeta := flattenedSeriesMeta(src.meta, kind, MetricKindMeasureSet, FlattenRoleMeasureSetField)
	values := src.measureValues()
	hasPrev := src.measureSetHasPrev && len(src.measureSetPreviousValues) == len(schema.fields)
	for i, field := range schema.fields {
		var series *committedSeries
		if b.reusing {
			series = b.measureChild(&b.layout.ids[len(b.measureSamples)], nil)
		} else {
			// Encode labels once, directly in the key. Both the derived name and
			// the labels key are slices of the same row-local text.
			start := b.beginKey()
			name := b.joinName("_", field.Name)
			b.text.WriteByte('\xfe')
			labels, labelsKey, ok := b.mergeLabel(MeasureSetFieldLabel, field.Name)
			if !ok {
				continue
			}
			key := b.take(start)
			series = b.child(name, labels, labelsKey, key, nil)
		}
		name := series.name
		var desc *instrumentDescriptor
		if shared != nil {
			desc = &shared[i]
		}
		if desc == nil || desc.name == "" {
			meta := src.desc.meta
			meta.Float = field.Float
			if desc == nil {
				desc = b.desc(descKind, name, meta)
			} else {
				*desc = b.descriptor(descKind, name, meta)
			}
		}
		series.desc = desc
		series.value = values[i]
		series.meta = fieldMeta
		if schema.semantics == MeasureSetSemanticsCounter {
			series.counterCurrent = values[i]
			series.counterCurrentSeq = src.measureSetCurrentSeq
			if hasPrev {
				series.counterHasPrev = true
				series.counterPrevious = src.measureSetPreviousValues[i]
				series.counterPreviousSeq = src.measureSetPreviousSeq
			}
		}
	}
}
