// SPDX-License-Identifier: GPL-3.0-or-later

package metrix

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// orderTestExpireAfter is the retention the order tests run with: a series not written for
// this many successful cycles is evicted.
const orderTestExpireAfter = 2

const (
	orderGauge     = "gauge"
	orderCounter   = "counter"
	orderHistogram = "histogram"
)

// orderWrite is one series a cycle writes. Label values are fixed-width, so the expected order
// within a name is the order of the label values.
type orderWrite struct {
	scope string
	kind  string
	name  string
	id    string
}

type orderCycle struct {
	writes []orderWrite
	// hostname is the metadata every scoped write of the cycle carries; a change replaces the
	// identities of all the scope's series.
	hostname string
	abort    bool
	// unread skips every read of the published snapshot.
	unread bool
}

// orderRow is one series a reader iteration visits.
type orderRow struct {
	Name   string
	Labels string
	Value  SampleValue
}

type orderModelSeries struct {
	orderWrite
	lastSeq uint64
	value   SampleValue
}

// orderModel is the test's own account of what the store holds after each cycle.
type orderModel struct {
	series     map[string]*orderModelSeries
	successSeq uint64
	lastFailed bool
	scopes     map[string]struct{}
}

func newOrderModel() *orderModel {
	return &orderModel{
		series: make(map[string]*orderModelSeries),
		scopes: map[string]struct{}{"": {}, "foreign": {}},
	}
}

func (m *orderModel) apply(cycle orderCycle, value func(i int) SampleValue) {
	if cycle.abort {
		m.lastFailed = true
		return
	}
	m.lastFailed = false
	m.successSeq++
	written := make(map[string]string)
	for _, w := range cycle.writes {
		written[w.name] = w.kind
	}
	// A name written with a new kind replaces the series of its old kind.
	maps.DeleteFunc(m.series, func(_ string, s *orderModelSeries) bool {
		kind, ok := written[s.name]
		return ok && kind != s.kind
	})
	for i, w := range cycle.writes {
		m.scopes[w.scope] = struct{}{}
		key := w.scope + "/" + w.name + "/" + w.id
		m.series[key] = &orderModelSeries{orderWrite: w, lastSeq: m.successSeq, value: value(i)}
	}
	maps.DeleteFunc(m.series, func(_ string, s *orderModelSeries) bool {
		return m.successSeq-s.lastSeq >= orderTestExpireAfter
	})
}

// expected returns the rows a reader of scope visits, in index order: by name, then label
// values.
func (m *orderModel) expected(scope string, raw, flatten bool) []orderRow {
	type sortable struct {
		row  orderRow
		id   string
		le   string
		name string
	}
	var rows []sortable
	add := func(name, id, le string, v SampleValue) {
		labels := "id=" + id
		if le != "" {
			labels += ",le=" + le
		}
		rows = append(rows, sortable{row: orderRow{Name: name, Labels: labels, Value: v}, id: id, le: le, name: name})
	}
	for _, s := range m.series {
		if s.scope != scope {
			continue
		}
		fresh := !m.lastFailed && s.lastSeq == m.successSeq
		if !raw && !fresh {
			continue
		}
		switch s.kind {
		case orderGauge, orderCounter:
			add(s.name, s.id, "", s.value)
		case orderHistogram:
			if !flatten {
				continue
			}
			// orderHistogramPoint: one observation at or below the bound and one above it.
			add(s.name+"_bucket", s.id, "1", 1)
			add(s.name+"_bucket", s.id, "+Inf", 1)
			add(s.name+"_count", s.id, "", 2)
			add(s.name+"_sum", s.id, "", s.value)
		}
	}
	slices.SortFunc(rows, func(a, b sortable) int {
		return cmp.Or(strings.Compare(a.name, b.name), strings.Compare(a.id, b.id), strings.Compare(a.le, b.le))
	})
	out := make([]orderRow, len(rows))
	for i, r := range rows {
		out[i] = r.row
	}
	return out
}

func orderHistogramPoint(v SampleValue) HistogramPoint {
	return HistogramPoint{
		Count: 2,
		Sum:   v,
		Buckets: []BucketPoint{{
			UpperBound:      1,
			CumulativeCount: 1,
		}},
	}
}

func orderScope(key, hostname string) HostScope {
	return HostScope{ScopeKey: key, GUID: "guid-" + key, Hostname: hostname}
}

func writeOrderCycle(store CollectorStore, cycle orderCycle, value func(i int) SampleValue) {
	for i, w := range cycle.writes {
		meter := store.Write().SnapshotMeter("")
		if w.scope != "" {
			hostname := cycle.hostname
			if hostname == "" {
				hostname = "host-" + w.scope
			}
			meter = meter.WithHostScope(orderScope(w.scope, hostname))
		}
		meter = meter.WithLabels(Label{Key: "id", Value: w.id})
		switch w.kind {
		case orderGauge:
			meter.Gauge(w.name).Observe(value(i))
		case orderCounter:
			meter.Counter(w.name).ObserveTotal(value(i))
		case orderHistogram:
			meter.Histogram(w.name, WithHistogramBounds(1)).ObservePoint(orderHistogramPoint(value(i)))
		}
	}
}

func renderOrderLabels(labels LabelView) string {
	var parts []string
	labels.Range(func(key, value string) bool {
		parts = append(parts, key+"="+value)
		return true
	})
	slices.Sort(parts)
	return strings.Join(parts, ",")
}

// readOrderRows returns the rows every iteration entry point of r visits, by entry point.
func readOrderRows(r Reader, names []string) map[string][]orderRow {
	got := make(map[string][]orderRow)
	add := func(entry string) func(name string, labels LabelView, v SampleValue) {
		got[entry] = []orderRow{}
		return func(name string, labels LabelView, v SampleValue) {
			got[entry] = append(got[entry], orderRow{Name: name, Labels: renderOrderLabels(labels), Value: v})
		}
	}
	r.ForEachSeries(add("ForEachSeries"))
	identity := add("ForEachSeriesIdentity")
	r.ForEachSeriesIdentity(func(_ SeriesIdentity, _ SeriesMeta, name string, labels LabelView, v SampleValue) {
		identity(name, labels, v)
	})
	family, byName, match := add("Family"), add("ForEachByName"), add("ForEachMatch")
	for _, name := range names {
		if view, ok := r.Family(name); ok {
			view.ForEach(func(labels LabelView, v SampleValue) { family(name, labels, v) })
		}
		r.ForEachByName(name, func(labels LabelView, v SampleValue) { byName(name, labels, v) })
		r.ForEachMatch(name, func(LabelView) bool { return true }, func(labels LabelView, v SampleValue) {
			match(name, labels, v)
		})
	}
	return got
}

func rowsByEntry(rows []orderRow) map[string][]orderRow {
	if rows == nil {
		rows = []orderRow{}
	}
	return map[string][]orderRow{
		"ForEachSeries":         rows,
		"ForEachSeriesIdentity": rows,
		"Family":                rows,
		"ForEachByName":         rows,
		"ForEachMatch":          rows,
	}
}

func rowNames(rows []orderRow) []string {
	var names []string
	for _, row := range rows {
		if len(names) == 0 || names[len(names)-1] != row.Name {
			names = append(names, row.Name)
		}
	}
	return names
}

// orderScenarios are cycle sequences whose snapshots every reader must iterate in index order.
func orderScenarios() map[string][]orderCycle {
	g := func(scope, name, id string) orderWrite {
		return orderWrite{scope: scope, kind: orderGauge, name: name, id: id}
	}
	c := func(scope, name, id string) orderWrite {
		return orderWrite{scope: scope, kind: orderCounter, name: name, id: id}
	}
	h := func(scope, name, id string) orderWrite {
		return orderWrite{scope: scope, kind: orderHistogram, name: name, id: id}
	}
	base := []orderWrite{g("", "m", "a02"), g("", "m", "a01"), c("", "b", "a01"), g("", "z", "a03")}
	with := func(writes []orderWrite, extra ...orderWrite) []orderWrite {
		return append(slices.Clone(writes), extra...)
	}
	without := func(writes []orderWrite, drop func(orderWrite) bool) []orderWrite {
		return slices.DeleteFunc(slices.Clone(writes), drop)
	}
	scoped := []orderWrite{
		g("s2", "m", "a01"), g("s1", "m", "a02"), g("", "m", "a01"),
		c("s1", "b", "a01"), g("s2", "z", "a01"), g("s1", "m", "a01"),
	}
	return map[string][]orderCycle{
		"first snapshot": {
			{writes: base},
		},
		"unchanged set": {
			{writes: base}, {writes: base}, {writes: base},
		},
		"series added": {
			{writes: base}, {writes: with(base, g("", "m", "a00"), g("", "a", "a01"))}, {writes: with(base, g("", "m", "a00"), g("", "a", "a01"))},
		},
		"series removed by retention expiry": {
			{writes: base},
			{writes: without(base, func(w orderWrite) bool { return w.id == "a02" })},
			{writes: without(base, func(w orderWrite) bool { return w.id == "a02" })},
			{writes: without(base, func(w orderWrite) bool { return w.id == "a02" })},
		},
		"whole name dropped": {
			{writes: base},
			{writes: without(base, func(w orderWrite) bool { return w.name == "m" })},
			{writes: without(base, func(w orderWrite) bool { return w.name == "m" })},
			{writes: without(base, func(w orderWrite) bool { return w.name == "m" })},
		},
		"series evicted and re-created with the same key": {
			{writes: base},
			{writes: without(base, func(w orderWrite) bool { return w.name == "z" })},
			{writes: without(base, func(w orderWrite) bool { return w.name == "z" })},
			{writes: base},
			{writes: base},
		},
		"series re-created under the same key with another scalar kind": {
			{writes: base},
			{writes: with(without(base, func(w orderWrite) bool { return w.name == "z" }), c("", "z", "a03"))},
			{writes: with(without(base, func(w orderWrite) bool { return w.name == "z" }), c("", "z", "a03"))},
		},
		"series re-created under the same key as a histogram": {
			{writes: base},
			{writes: with(without(base, func(w orderWrite) bool { return w.name == "z" }), h("", "z", "a03"))},
			{writes: with(without(base, func(w orderWrite) bool { return w.name == "z" }), h("", "z", "a03"))},
		},
		"series re-created as a histogram while another is added": {
			{writes: base},
			{writes: with(without(base, func(w orderWrite) bool { return w.name == "b" }), h("", "b", "a01"), g("", "zz", "a01"))},
		},
		"host scope refresh replaces identities": {
			{writes: scoped, hostname: "old"},
			{writes: scoped[:2], hostname: "new"},
			{writes: scoped, hostname: "newer"},
		},
		"several host scopes": {
			{writes: scoped}, {writes: scoped}, {writes: with(scoped, g("s1", "m", "a00"))}, {writes: scoped[1:]},
		},
		"gains its first non-scalar series": {
			{writes: base}, {writes: with(base, h("", "hist", "a01"))}, {writes: with(base, h("", "hist", "a01"))},
		},
		"flattened histogram changes labels without changing projection size": {
			{writes: with(base, h("", "hist", "a01"))},
			{writes: with(base, h("", "hist", "a01"))},
			{writes: base},
			{writes: with(base, h("", "hist", "a00"))},
			{writes: with(base, h("", "hist", "a00"))},
		},
		"loses its last non-scalar series": {
			{writes: with(base, h("", "hist", "a01"))},
			{writes: with(base, h("", "hist", "a01"))},
			{writes: base},
			{writes: base},
			{writes: base},
		},
		"unread snapshots between commits": {
			{writes: base},
			{writes: base, unread: true},
			{writes: with(base, g("", "m", "a00")), unread: true},
			{writes: with(base, g("", "m", "a00"))},
			{writes: base, unread: true},
			{writes: base},
		},
		"failed cycles between commits": {
			{writes: base},
			{writes: base, abort: true},
			{writes: with(base, g("", "m", "a00"))},
			{writes: base, abort: true, unread: true},
			{writes: base},
		},
	}
}

func TestCollectorReaderIterationFollowsIndexOrder(t *testing.T) {
	for name, cycles := range orderScenarios() {
		t.Run(name, func(t *testing.T) {
			store := NewCollectorStore(WithExpireAfterSuccessCycles(orderTestExpireAfter))
			cc := cycleController(t, store)
			model := newOrderModel()

			for n, cycle := range cycles {
				value := func(i int) SampleValue { return SampleValue(100*(n+1) + i) }
				cc.BeginCycle()
				writeOrderCycle(store, cycle, value)
				if cycle.abort {
					cc.AbortCycle()
				} else {
					require.NoError(t, cc.CommitCycleSuccess())
				}
				model.apply(cycle, value)
				if cycle.unread {
					continue
				}

				for scope := range model.scopes {
					for _, raw := range []bool{false, true} {
						for _, flatten := range []bool{false, true} {
							opts := []ReadOption{ReadHostScope(scope)}
							if raw {
								opts = append(opts, ReadRaw())
							}
							if flatten {
								opts = append(opts, ReadFlatten())
							}
							want := model.expected(scope, raw, flatten)
							got := readOrderRows(store.Read(opts...), rowNames(want))
							assert.Equalf(t, rowsByEntry(want), got, "cycle %d scope %q raw %v flatten %v", n, scope, raw, flatten)
						}
					}
				}
			}
		})
	}
}

// TestCollectorIndexOrderHint shows when the replaced snapshot's order is reused: a hint is
// accepted exactly when it names every scalar series of the new snapshot, in a position the
// new series still sorts to.
func TestCollectorIndexOrderHint(t *testing.T) {
	g := func(scope, name, id string) orderWrite {
		return orderWrite{scope: scope, kind: orderGauge, name: name, id: id}
	}
	base := []orderWrite{g("", "m", "a01"), g("", "m", "a02"), g("s1", "m", "a01"), g("", "z", "a01")}

	tests := map[string]struct {
		cycles []orderCycle
		// hint is whether the published snapshot holds a hint; accepted whether it is used.
		hint     bool
		accepted bool
	}{
		"unchanged set": {
			cycles:   []orderCycle{{writes: base}, {writes: base}},
			hint:     true,
			accepted: true,
		},
		"host scope refresh": {
			cycles:   []orderCycle{{writes: base, hostname: "old"}, {writes: base, hostname: "new"}},
			hint:     true,
			accepted: true,
		},
		"series removed": {
			cycles:   []orderCycle{{writes: base}, {writes: base[1:]}, {writes: base[1:]}},
			hint:     true,
			accepted: true,
		},
		"series added": {
			cycles:   []orderCycle{{writes: base}, {writes: append(slices.Clone(base), g("", "m", "a00"))}},
			hint:     true,
			accepted: false,
		},
		"series replaced": {
			cycles:   []orderCycle{{writes: base}, {writes: base[1:]}, {writes: append(slices.Clone(base[1:]), g("", "a", "a01"))}},
			hint:     true,
			accepted: false,
		},
		"failed cycle keeps the set": {
			cycles:   []orderCycle{{writes: base}, {writes: base, abort: true}},
			hint:     true,
			accepted: true,
		},
		"replaced snapshot never read": {
			cycles: []orderCycle{{writes: base}, {writes: base, unread: true}, {writes: base}},
			hint:   false,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			store := NewCollectorStore(WithExpireAfterSuccessCycles(orderTestExpireAfter))
			cc := cycleController(t, store)
			core := collectorStoreViewForTest(t, store).core
			for n, cycle := range tc.cycles {
				value := func(i int) SampleValue { return SampleValue(100*(n+1) + i) }
				cc.BeginCycle()
				writeOrderCycle(store, cycle, value)
				if cycle.abort {
					cc.AbortCycle()
				} else {
					require.NoError(t, cc.CommitCycleSuccess())
				}
				if n < len(tc.cycles)-1 && !cycle.unread {
					store.Read(ReadRaw()).ForEachSeries(func(string, LabelView, SampleValue) {})
				}
			}

			snapshot := core.snapshot.Load()
			hint := snapshot.collector.scalarOrderHint
			require.Equal(t, tc.hint, hint != nil, "hint presence")
			var scalars []*committedSeries
			for _, s := range snapshot.series {
				if isScalarKind(s.desc.kind) {
					scalars = append(scalars, s)
				}
			}
			if tc.hint {
				ordered := slices.Clone(scalars)
				accepted := len(hint) >= len(ordered) && orderScalarsByHint(ordered, snapshot.series, hint)
				assert.Equal(t, tc.accepted, accepted, "hint accepted")
			}

			index := snapshot.seriesIndex()
			assert.Nil(t, snapshot.collector.scalarOrderHint, "the index build drops the hint")
			want := slices.Clone(scalars)
			slices.SortFunc(want, func(a, b *committedSeries) int {
				return cmp.Or(strings.Compare(a.hostScopeKey, b.hostScopeKey), strings.Compare(a.name, b.name),
					strings.Compare(a.labelsKey, b.labelsKey))
			})
			assert.Equal(t, seriesKeys(want), seriesKeys(index.scalars))
			for _, s := range index.scalars {
				assert.Same(t, snapshot.series[s.key], s, "the index holds the snapshot's own series")
			}
		})
	}
}

// TestCollectorIndexOrderHintRejectsForeignEntries feeds hints that do not describe the
// snapshot: each must be rejected (or, where it still describes every scalar, ordered
// correctly), never yield a partial or misordered index.
func TestCollectorIndexOrderHintRejectsForeignEntries(t *testing.T) {
	store := NewCollectorStore()
	cc := cycleController(t, store)
	core := collectorStoreViewForTest(t, store).core
	meter := store.Write().SnapshotMeter("")
	cc.BeginCycle()
	for _, id := range []string{"a01", "a02", "a03"} {
		meter.WithLabels(Label{Key: "id", Value: id}).Gauge("m").Observe(1)
	}
	meter.Histogram("h", WithHistogramBounds(1)).ObservePoint(orderHistogramPoint(1))
	require.NoError(t, cc.CommitCycleSuccess())
	snapshot := core.snapshot.Load()
	sorted := slices.Clone(snapshot.seriesIndex().scalars)
	require.Len(t, sorted, 3)

	foreign := func(key, name, labelsKey string) *committedSeries {
		return &committedSeries{seriesIdentity: &seriesIdentity{key: key, name: name, labelsKey: labelsKey}}
	}
	histogram := seriesByName(t, snapshot, "h")
	// moved has the key of sorted[0] but sorts last.
	moved := foreign(sorted[0].key, "zz", sorted[0].labelsKey)

	tests := map[string]struct {
		hint     []*committedSeries
		accepted bool
	}{
		"exact":                  {hint: sorted, accepted: true},
		"exact with extras":      {hint: []*committedSeries{foreign("x", "a", ""), sorted[0], sorted[1], histogram, sorted[2]}, accepted: true},
		"missing one":            {hint: []*committedSeries{sorted[0], sorted[2], foreign("x", "zz", "")}},
		"non-scalar in place":    {hint: []*committedSeries{sorted[0], histogram, sorted[2]}},
		"entry sorts elsewhere":  {hint: []*committedSeries{sorted[1], sorted[2], moved}},
		"duplicate entry":        {hint: []*committedSeries{sorted[0], sorted[0], sorted[1], sorted[2]}},
		"all foreign same count": {hint: []*committedSeries{foreign("x", "a", ""), foreign("y", "b", ""), foreign("z", "c", "")}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ordered := slices.Clone(sorted)
			slices.Reverse(ordered)
			assert.Equal(t, tc.accepted, orderScalarsByHint(ordered, snapshot.series, tc.hint))
			if tc.accepted {
				assert.Equal(t, seriesKeys(sorted), seriesKeys(ordered))
			}

			index := buildSnapshotSeriesIndex(snapshot.series, snapshot.collectMeta, tc.hint)
			assert.Equal(t, seriesKeys(sorted), seriesKeys(index.scalars))
			assert.Equal(t, []string{"m"}, index.defaultScope.names)
		})
	}
}

func seriesKeys(series []*committedSeries) []string {
	keys := make([]string, len(series))
	for i, s := range series {
		keys[i] = fmt.Sprintf("%q", s.key)
	}
	return keys
}

// TestCollectorIndexConcurrentFirstReadersDuringCommits races first readers of each snapshot
// against the commits that replace it (and hand its order to the next snapshot). Every reader
// must see its snapshot's complete iteration in index order.
func TestCollectorIndexConcurrentFirstReadersDuringCommits(t *testing.T) {
	const (
		cycles  = 300
		readers = 4
	)
	type readConfig struct {
		scope   string
		raw     bool
		flatten bool
	}
	configs := []readConfig{
		{scope: "", raw: true, flatten: true},
		{scope: "s1", raw: false, flatten: true},
		{scope: "", raw: false, flatten: false},
	}

	store := NewCollectorStore(WithExpireAfterSuccessCycles(orderTestExpireAfter))
	cc := cycleController(t, store)
	model := newOrderModel()
	var (
		mu       sync.Mutex
		expected = make(map[uint64][][]orderRow) // attempt seq => rows per config
		wait     sync.WaitGroup
	)
	ctx := t.Context()
	t.Cleanup(wait.Wait) // The test context is canceled before cleanup, including on FailNow.
	checkSnapshot := func() bool {
		for i, config := range configs {
			opts := []ReadOption{ReadHostScope(config.scope)}
			if config.raw {
				opts = append(opts, ReadRaw())
			}
			if config.flatten {
				opts = append(opts, ReadFlatten())
			}
			r := store.Read(opts...)
			seq := r.CollectMeta().LastAttemptSeq
			mu.Lock()
			want := expected[seq][i]
			mu.Unlock()
			if !assert.Equalf(t, rowsByEntry(want), readOrderRows(r, rowNames(want)), "attempt %d config %+v", seq, config) {
				return false
			}
		}
		return true
	}

	startReaders := func() {
		var checked sync.WaitGroup
		checked.Add(readers)
		for range readers {
			wait.Go(func() {
				ok := checkSnapshot()
				checked.Done()
				for ok && ctx.Err() == nil {
					ok = checkSnapshot()
				}
			})
		}
		checked.Wait()
	}

	for n := range cycles {
		writes := []orderWrite{
			{kind: orderGauge, name: "m", id: "a01"},
			{kind: orderCounter, name: "b", id: "a01"},
			{scope: "s1", kind: orderGauge, name: "m", id: "a01"},
			{scope: "s1", kind: orderGauge, name: "m", id: fmt.Sprintf("a%02d", 10+n%4)},
		}
		if n%3 == 0 {
			writes = append(writes, orderWrite{kind: orderGauge, name: "m", id: fmt.Sprintf("a%02d", 20+n%5)})
		}
		if n%5 == 0 {
			writes = append(writes, orderWrite{kind: orderHistogram, name: "h", id: "a01"})
		}
		cycle := orderCycle{writes: writes, hostname: fmt.Sprintf("host-%d", n/4), abort: n%7 == 6}
		value := func(i int) SampleValue { return SampleValue(100*(n+1) + i) }
		model.apply(cycle, value)
		rows := make([][]orderRow, len(configs))
		for i, config := range configs {
			rows[i] = model.expected(config.scope, config.raw, config.flatten)
		}
		mu.Lock()
		expected[uint64(n+1)] = rows
		mu.Unlock()

		cc.BeginCycle()
		writeOrderCycle(store, cycle, value)
		if cycle.abort {
			cc.AbortCycle()
		} else {
			require.NoError(t, cc.CommitCycleSuccess())
		}
		if n == 0 {
			// Every reader checks the first published snapshot before the writer advances.
			startReaders()
		}
		if t.Failed() {
			break
		}
	}
}
