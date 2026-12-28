// SPDX-License-Identifier: GPL-3.0-or-later

package metrix

// CollectorStore is the collector-facing metrics container.
// Writes are cycle-scoped and reads are snapshot-bound.
type CollectorStore interface {
	Read(opts ...ReadOption) Reader
	Write() Writer
}

// RuntimeStore is reserved for out-of-cycle internal instrumentation.
// It is intentionally stateful-only on the write side.
type RuntimeStore interface {
	Read(opts ...ReadOption) Reader
	Write() RuntimeWriter
}

// RuntimeBatchWriter is an OPTIONAL RuntimeStore capability (type assertion; not part of
// RuntimeStore, so existing implementations and fakes keep compiling). Writes made while
// fn runs are published together as one snapshot when fn returns (or panics); readers do
// not see any of them earlier. A store has one batch at a time and it belongs to the
// goroutine that opened it: writes from anywhere join it while it is open, and a
// WriteBatch that starts meanwhile (nested, or from another goroutine) just runs its fn,
// so that fn's writes after the open batch ends commit immediately. Outside a batch,
// writes still commit immediately.
type RuntimeBatchWriter interface {
	WriteBatch(fn func())
}

// DescriptorRetention is an OPTIONAL interface a CollectorStore may implement to expose how
// long it keeps a descriptor and the clock that lifetime is measured in. A consumer that
// caches per-name state keyed off metrix descriptors (e.g. the prometheus writer) obtains it
// via a type assertion and keeps its state alive at least DescriptorRetentionWindow successful
// commits, so it never re-registers a name while metrix still holds the descriptor. It is
// deliberately NOT part of CollectorStore so existing implementations and test fakes keep
// compiling.
type DescriptorRetention interface {
	// DescriptorRetentionWindow is the number of successful commits a descriptor can outlive
	// its last series: expireAfterSuccessCycles + descriptorGraceCycles. It is
	// DescriptorRetentionUnbounded when series age-expiry is disabled (the descriptor can then
	// live indefinitely); a consumer MUST treat that as "never age out my cached state".
	DescriptorRetentionWindow() uint64
	// SuccessfulCommits is the number of successful commits so far - the clock the retention
	// window is measured against.
	SuccessfulCommits() uint64
}

// CycleController owns collect-cycle transitions for a cycle-managed store.
// Collector code does not call these methods directly.
type CycleController interface {
	BeginCycle()
	CommitCycleSuccess() error
	AbortCycle()
}

// CycleManagedStore extends CollectorStore with runtime-only cycle control.
type CycleManagedStore interface {
	CollectorStore
	CycleController() CycleController
}

// Reader exposes immutable snapshot reads.
// Read() defaults to freshness-filtered visibility; raw visibility is enabled via read options.
type Reader interface {
	Value(name string, labels Labels) (SampleValue, bool)
	Delta(name string, labels Labels) (SampleValue, bool)
	Histogram(name string, labels Labels) (HistogramPoint, bool)
	Summary(name string, labels Labels) (SummaryPoint, bool)
	StateSet(name string, labels Labels) (StateSetPoint, bool)
	// MeasureSet returns the full declared point. For snapshot gauges, NaN marks
	// unavailable fields; the bool reports family presence, including all-NaN points.
	MeasureSet(name string, labels Labels) (MeasureSetPoint, bool)
	SeriesMeta(name string, labels Labels) (SeriesMeta, bool)
	// MetricMeta resolves metadata by metric name in the active reader view and
	// host scope. A freshness-filtered reader may fall back to stale metadata in
	// that same scope, never to metadata from another scope.
	// With Read(ReadFlatten()), lookups use flattened scalar series names.
	// Example: histogram families resolve via *_bucket/*_count/*_sum names.
	MetricMeta(name string) (MetricMeta, bool)
	CollectMeta() CollectMeta
	// HostScopes returns all host scopes present in the snapshot, including the
	// default scope when it has series. The result is not filtered by the
	// reader's active scope.
	HostScopes() []HostScope
	// Family returns a scalar-only view. For non-scalar families use Histogram/Summary/StateSet,
	// or use Read(ReadFlatten()) at reader acquisition time.
	Family(name string) (FamilyView, bool)
	// ForEachByName iterates scalar series only. For non-scalar families use typed getters
	// or Read(ReadFlatten()).
	ForEachByName(name string, fn func(labels LabelView, v SampleValue))
	// ForEachSeries iterates scalar series only. For non-scalar families use typed getters
	// or Read(ReadFlatten()).
	ForEachSeries(fn func(name string, labels LabelView, v SampleValue))
	// ForEachSeriesIdentity iterates scalar series and includes stable identity/hash.
	// For non-scalar families use typed getters or Read(ReadFlatten()).
	ForEachSeriesIdentity(fn func(identity SeriesIdentity, meta SeriesMeta, name string, labels LabelView, v SampleValue))
	// ForEachMatch iterates scalar series only. For non-scalar families use typed getters
	// or Read(ReadFlatten()).
	ForEachMatch(name string, match func(labels LabelView) bool, fn func(labels LabelView, v SampleValue))
}

// SeriesIdentityRawIterator is an optional reader fast path that exposes
// raw canonical label slices to avoid per-series LabelView interface wrapping
// in hot iteration paths.
//
// Labels are snapshot-owned and immutable for the lifetime of that reader.
// Callers must not mutate returned label slices.
type SeriesIdentityRawIterator interface {
	ForEachSeriesIdentityRaw(fn func(identity SeriesIdentity, meta SeriesMeta, name string, labels []Label, v SampleValue))
}

// FreshVisibleHostScopesReader is an optional CollectorStore reader capability
// that returns the host scopes containing at least one series visible under
// freshness-filtered Read() semantics. The result is deterministic and is not
// affected by ReadRaw(). Returned scope metadata is defensively cloned.
type FreshVisibleHostScopesReader interface {
	FreshVisibleHostScopes() []HostScope
}

// Writer is the declaration/write entrypoint for collection stores.
// Metric mode is selected via SnapshotMeter or StatefulMeter.
type Writer interface {
	SnapshotMeter(prefix string) SnapshotMeter
	StatefulMeter(prefix string) StatefulMeter
}

// RuntimeWriter is stateful-only by design.
type RuntimeWriter interface {
	StatefulMeter(prefix string) StatefulMeter
}

// SnapshotMeter declares snapshot-mode instruments under a metric-name prefix.
type SnapshotMeter interface {
	WithHostScope(scope HostScope) SnapshotMeter
	WithLabels(labels ...Label) SnapshotMeter
	WithLabelSet(labels ...LabelSet) SnapshotMeter
	// Vec binds a reusable vec label-key schema for multiple vector instruments.
	Vec(labelKeys ...string) SnapshotVecMeter
	Gauge(name string, opts ...InstrumentOption) SnapshotGauge
	Counter(name string, opts ...InstrumentOption) SnapshotCounter
	Histogram(name string, opts ...InstrumentOption) SnapshotHistogram
	Summary(name string, opts ...InstrumentOption) SnapshotSummary
	StateSet(name string, opts ...InstrumentOption) StateSetInstrument
	MeasureSetGauge(name string, opts ...InstrumentOption) SnapshotMeasureSetGauge
	MeasureSetCounter(name string, opts ...InstrumentOption) SnapshotMeasureSetCounter
	LabelSet(labels ...Label) LabelSet
}

// SnapshotVecMeter declares snapshot vec instruments sharing one label-key schema.
type SnapshotVecMeter interface {
	WithHostScope(scope HostScope) SnapshotVecMeter
	Gauge(name string, opts ...InstrumentOption) SnapshotGaugeVec
	Counter(name string, opts ...InstrumentOption) SnapshotCounterVec
	Histogram(name string, opts ...InstrumentOption) SnapshotHistogramVec
	Summary(name string, opts ...InstrumentOption) SnapshotSummaryVec
	StateSet(name string, opts ...InstrumentOption) SnapshotStateSetVec
	MeasureSetGauge(name string, opts ...InstrumentOption) SnapshotMeasureSetGaugeVec
	MeasureSetCounter(name string, opts ...InstrumentOption) SnapshotMeasureSetCounterVec
}

// StatefulMeter declares stateful-mode instruments under a metric-name prefix.
type StatefulMeter interface {
	WithHostScope(scope HostScope) StatefulMeter
	WithLabels(labels ...Label) StatefulMeter
	WithLabelSet(labels ...LabelSet) StatefulMeter
	// Vec binds a reusable vec label-key schema for multiple vector instruments.
	Vec(labelKeys ...string) StatefulVecMeter
	Gauge(name string, opts ...InstrumentOption) StatefulGauge
	Counter(name string, opts ...InstrumentOption) StatefulCounter
	Histogram(name string, opts ...InstrumentOption) StatefulHistogram
	Summary(name string, opts ...InstrumentOption) StatefulSummary
	StateSet(name string, opts ...InstrumentOption) StateSetInstrument
	MeasureSetGauge(name string, opts ...InstrumentOption) StatefulMeasureSetGauge
	MeasureSetCounter(name string, opts ...InstrumentOption) StatefulMeasureSetCounter
	LabelSet(labels ...Label) LabelSet
}

// StatefulVecMeter declares stateful vec instruments sharing one label-key schema.
type StatefulVecMeter interface {
	WithHostScope(scope HostScope) StatefulVecMeter
	Gauge(name string, opts ...InstrumentOption) StatefulGaugeVec
	Counter(name string, opts ...InstrumentOption) StatefulCounterVec
	Histogram(name string, opts ...InstrumentOption) StatefulHistogramVec
	Summary(name string, opts ...InstrumentOption) StatefulSummaryVec
	StateSet(name string, opts ...InstrumentOption) StatefulStateSetVec
	MeasureSetGauge(name string, opts ...InstrumentOption) StatefulMeasureSetGaugeVec
	MeasureSetCounter(name string, opts ...InstrumentOption) StatefulMeasureSetCounterVec
}

// SnapshotGauge writes sampled absolute values; last write wins in a cycle.
type SnapshotGauge interface {
	Observe(v SampleValue, labels ...LabelSet)
}

// SnapshotGaugeVec provides labeled series handles for snapshot gauges.
// It follows the Prometheus vec pattern:
// - GetWithLabelValues returns (metric, error)
// - WithLabelValues panics on invalid label values
type SnapshotGaugeVec interface {
	WithHostScope(scope HostScope) SnapshotGaugeVec
	GetWithLabelValues(labelValues ...string) (SnapshotGauge, error)
	WithLabelValues(labelValues ...string) SnapshotGauge
}

// StatefulGauge writes maintained values:
// Set overwrites staged value, Add accumulates from committed baseline.
type StatefulGauge interface {
	Set(v SampleValue, labels ...LabelSet)
	Add(delta SampleValue, labels ...LabelSet)
}

// StatefulGaugeVec provides labeled series handles for stateful gauges.
type StatefulGaugeVec interface {
	WithHostScope(scope HostScope) StatefulGaugeVec
	GetWithLabelValues(labelValues ...string) (StatefulGauge, error)
	WithLabelValues(labelValues ...string) StatefulGauge
}

type SnapshotCounter interface {
	ObserveTotal(v SampleValue, labels ...LabelSet)
}

// SnapshotCounterVec provides labeled series handles for snapshot counters.
type SnapshotCounterVec interface {
	WithHostScope(scope HostScope) SnapshotCounterVec
	GetWithLabelValues(labelValues ...string) (SnapshotCounter, error)
	WithLabelValues(labelValues ...string) SnapshotCounter
}

type StatefulCounter interface {
	Add(delta SampleValue, labels ...LabelSet)
}

// StatefulCounterVec provides labeled series handles for stateful counters.
type StatefulCounterVec interface {
	WithHostScope(scope HostScope) StatefulCounterVec
	GetWithLabelValues(labelValues ...string) (StatefulCounter, error)
	WithLabelValues(labelValues ...string) StatefulCounter
}

type SnapshotHistogram interface {
	ObservePoint(p HistogramPoint, labels ...LabelSet)
}

// SnapshotHistogramVec provides labeled series handles for snapshot histograms.
type SnapshotHistogramVec interface {
	WithHostScope(scope HostScope) SnapshotHistogramVec
	GetWithLabelValues(labelValues ...string) (SnapshotHistogram, error)
	WithLabelValues(labelValues ...string) SnapshotHistogram
}

type StatefulHistogram interface {
	Observe(v SampleValue, labels ...LabelSet)
}

// StatefulHistogramVec provides labeled series handles for stateful histograms.
type StatefulHistogramVec interface {
	WithHostScope(scope HostScope) StatefulHistogramVec
	GetWithLabelValues(labelValues ...string) (StatefulHistogram, error)
	WithLabelValues(labelValues ...string) StatefulHistogram
}

type SnapshotSummary interface {
	ObservePoint(p SummaryPoint, labels ...LabelSet)
}

// SnapshotSummaryVec provides labeled series handles for snapshot summaries.
type SnapshotSummaryVec interface {
	WithHostScope(scope HostScope) SnapshotSummaryVec
	GetWithLabelValues(labelValues ...string) (SnapshotSummary, error)
	WithLabelValues(labelValues ...string) SnapshotSummary
}

type StatefulSummary interface {
	Observe(v SampleValue, labels ...LabelSet)
}

// StatefulSummaryVec provides labeled series handles for stateful summaries.
type StatefulSummaryVec interface {
	WithHostScope(scope HostScope) StatefulSummaryVec
	GetWithLabelValues(labelValues ...string) (StatefulSummary, error)
	WithLabelValues(labelValues ...string) StatefulSummary
}

type StateSetInstrument interface {
	ObserveStateSet(p StateSetPoint, labels ...LabelSet)
	Enable(actives ...string)
}

type SnapshotMeasureSetGauge interface {
	// ObservePoint replaces the full snapshot in declared field order. NaN means
	// unavailable; infinity and a mismatched field count panic.
	ObservePoint(p MeasureSetPoint, labels ...LabelSet)
	// ObserveFields requires exactly the declared keys, including unavailable
	// fields with NaN values. Missing/unknown keys and infinity panic.
	ObserveFields(fields map[string]SampleValue, labels ...LabelSet)
	// ObserveOptional starts with the first finite field, zero included. After that, nil fields publish a gap in
	// every field. A successful Check counts as the first reading. The state belongs to this handle, so reuse it.
	ObserveOptional(fields map[string]SampleValue)
	// ObserveExpected publishes a gap for nil fields even before the first reading.
	// A successful Check or poll also enables later ObserveOptional gaps on this handle.
	ObserveExpected(fields map[string]SampleValue)
}

type SnapshotMeasureSetGaugeVec interface {
	WithHostScope(scope HostScope) SnapshotMeasureSetGaugeVec
	GetWithLabelValues(labelValues ...string) (SnapshotMeasureSetGauge, error)
	WithLabelValues(labelValues ...string) SnapshotMeasureSetGauge
}

type SnapshotMeasureSetCounter interface {
	ObserveTotalPoint(p MeasureSetPoint, labels ...LabelSet)
	ObserveTotalFields(fields map[string]SampleValue, labels ...LabelSet)
}

type SnapshotMeasureSetCounterVec interface {
	WithHostScope(scope HostScope) SnapshotMeasureSetCounterVec
	GetWithLabelValues(labelValues ...string) (SnapshotMeasureSetCounter, error)
	WithLabelValues(labelValues ...string) SnapshotMeasureSetCounter
}

type StatefulMeasureSetGauge interface {
	SetPoint(p MeasureSetPoint, labels ...LabelSet)
	SetFields(fields map[string]SampleValue, labels ...LabelSet)
	SetField(field string, value SampleValue, labels ...LabelSet)
	AddPoint(delta MeasureSetPoint, labels ...LabelSet)
	AddFields(delta map[string]SampleValue, labels ...LabelSet)
	AddField(field string, delta SampleValue, labels ...LabelSet)
}

type StatefulMeasureSetGaugeVec interface {
	WithHostScope(scope HostScope) StatefulMeasureSetGaugeVec
	GetWithLabelValues(labelValues ...string) (StatefulMeasureSetGauge, error)
	WithLabelValues(labelValues ...string) StatefulMeasureSetGauge
}

type StatefulMeasureSetCounter interface {
	AddPoint(delta MeasureSetPoint, labels ...LabelSet)
	AddFields(delta map[string]SampleValue, labels ...LabelSet)
	AddField(field string, delta SampleValue, labels ...LabelSet)
}

type StatefulMeasureSetCounterVec interface {
	WithHostScope(scope HostScope) StatefulMeasureSetCounterVec
	GetWithLabelValues(labelValues ...string) (StatefulMeasureSetCounter, error)
	WithLabelValues(labelValues ...string) StatefulMeasureSetCounter
}

// SnapshotStateSetVec provides labeled series handles for snapshot statesets.
type SnapshotStateSetVec interface {
	WithHostScope(scope HostScope) SnapshotStateSetVec
	GetWithLabelValues(labelValues ...string) (StateSetInstrument, error)
	WithLabelValues(labelValues ...string) StateSetInstrument
}

// StatefulStateSetVec provides labeled series handles for stateful statesets.
type StatefulStateSetVec interface {
	WithHostScope(scope HostScope) StatefulStateSetVec
	GetWithLabelValues(labelValues ...string) (StateSetInstrument, error)
	WithLabelValues(labelValues ...string) StateSetInstrument
}
