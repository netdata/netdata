# metrix

`metrix` stores metrics for go.d `CollectorV2` jobs and runtime components. A collector writes observations during
`Collect`. Readers see an immutable snapshot with the last committed series and the status of the latest attempt.

**Audience**: `CollectorV2` collector authors and framework contributors.

**See also**: [charttpl](/src/go/plugin/framework/charttpl/README.md) (template DSL),
[chartengine](/src/go/plugin/framework/chartengine/README.md) (compile + plan),
[how-to-write-a-collector.md](/src/go/plugin/go.d/docs/how-to-write-a-collector.md) (end-to-end integration).

## What metrix Does

A collector observes values into a store. The store manages series identity, descriptors and snapshot publication.
Each metric **name** has one canonical **descriptor** across all labels and host scopes. By default, the collector
store evicts idle series and eventually their descriptors. This limits how long old names accumulate. Memory use
still depends on the number of distinct series and names observed within the retention window.

Two store flavors exist for two kinds of producer:

| Consumer                         | Store type       | Typical usage                                              |
|----------------------------------|------------------|------------------------------------------------------------|
| Collector jobs (`CollectorV2`)   | `CollectorStore` | Cycle-scoped writes, snapshot reads, chart planning input  |
| Internal/runtime instrumentation | `RuntimeStore`   | Stateful immediate-commit writes, runtime metrics planning |

The rest of this document is mostly about `CollectorStore` (the cycle model and the descriptor lifecycle).
`RuntimeStore` differences are called out where they matter.

## Source Map

`metrix` intentionally keeps its public API and implementation in one Go package. The public import path is
`github.com/netdata/netdata/go/plugins/pkg/metrix`; `metrix/selector` is the only subpackage and imports the root
package. The root package must not import `selector`, or it would create a cycle.

This single-package shape preserves root-defined public type identity and avoids facade/wrapper overhead on write,
commit, read, and Vec hot paths. Use file ownership, tests, and docs to keep the package navigable; introduce a new
subpackage only when a future concern has a proven one-way dependency boundary.

Current ownership map:

| Concern | Files |
| --- | --- |
| Public API contracts | `interfaces.go`, `types.go`, `options.go`, `read_options.go`, `errors.go`, `host_scope.go` |
| Shared store model and series helpers | `store_model.go`, `descriptor_model.go`, `series_helpers.go`, `identity.go`, `retention.go` |
| Collector store facade, cycle commit, descriptor lifecycle | `collector_store.go`, `collector_cycle.go`, `collector_scalar.go`, `collector_retention.go`, `descriptor_resolution.go`, `descriptor_registry.go`, `descriptor_schema.go` |
| Snapshot gauge admission, rows, detection | `fixed.go`, `membership.go`, `check_snapshot.go` |
| Runtime store, immediate writes, overlay snapshots | `runtime_store.go`, `runtime_model.go`, `runtime_write.go`, `runtime_commit.go` |
| Write API, meters, Vec, instruments | `backend.go`, `meter.go`, `vec.go`, `vec_cache.go`, `vec_factory.go`, `vec_handles.go`, `gauge.go`, `counter.go`, `histogram.go`, `summary.go`, `summary_sketch.go`, `stateset.go`, `measureset.go`, `measureset_normalize.go`, `measureset_store.go`, `seeded.go` |
| Labels, label sets, metadata, validation | `labels.go`, `labelset.go`, `meta.go`, `value_validation.go` |
| Snapshot reads, indexing, and flattening | `reader.go`, `reader_index.go`, `reader_flatten.go` |
| Public-contract tests | `public_contract_test.go` (`package metrix_test`); white-box implementation tests remain in `package metrix` |
| Selector expressions | `selector/` |

## The Big Picture

A few words carry the whole model. This table is the vocabulary the rest of the document uses; later sections make each
part precise.

| Term | Plain meaning |
| --- | --- |
| **Series** | One time series identified by its host scope key, metric **name** and canonical **label set**. |
| **Descriptor** | The per-**name** contract: kind (gauge/counter/…), mode, freshness, window, type schema (histogram bounds / summary quantiles), and metadata. One per name. |
| **Cycle** | One collect round. Collector writes are **staged**, then published all-at-once on success. |
| **Snapshot** | The immutable published view readers see. Swapped atomically at commit. |
| **Freshness** | Whether a not-recently-observed series is still visible to normal reads. |
| **Window** | Whether a stateful histogram/summary accumulates across cycles or resets each cycle. |
| **Retention** | How long an idle series, then its descriptor, are kept before eviction. |

The flow from a collector write to a reader read:

```mermaid
flowchart LR
    collector("Collector<br/>Observe values") --> staged("Staged frame<br/>this cycle's writes")
    staged --> resolve("Commit: resolve descriptors<br/>fail / supersede / drop")
    resolve --> retain("Apply retention<br/>+ descriptor sweep")
    retain --> publish("Publish snapshot<br/>atomic swap")
    publish --> snap("Immutable snapshot")
    snap --> reader("Readers<br/>chart planning / tooling")

    abort("AbortCycle<br/>scrape failed") -. discard staged .-> staged

    classDef input fill:#eef1f4,stroke:#8b949e,color:#24292f;
    classDef sched fill:#ece2ff,stroke:#8250df,color:#3b1f6b;
    classDef commit fill:#d8f3e0,stroke:#2da44e,color:#0b3d1f;
    classDef hard fill:#ffdcdc,stroke:#cf222e,color:#5a0b0b;

    class collector,reader input;
    class staged,resolve,retain sched;
    class publish,snap commit;
    class abort hard;
```

Key properties that fall out of this shape:

- **Reads do not take the commit lock.** A reader holds an immutable snapshot; commits swap in a new one. The first
  index or flattened-view request for a CollectorStore snapshot synchronizes one builder; subsequent readers use the
  published immutable result concurrently.
- **Writes are invisible until commit.** A half-collected or failed cycle never leaks partial data to readers.
- **Commit is transactional.** An aborted cycle or failed commit preserves the previous series and `LastSuccessSeq`.
  The new snapshot records the failed attempt in `LastAttemptSeq` and `LastAttemptStatus`.

## The Collect Cycle

JobV2 opens a cycle around `Collect`. A `CollectorV2` implementation can bind handles during setup. Writing samples
outside an active cycle panics. [CheckSnapshot](#learning-membership-during-check) can learn membership without
writing samples. The runtime owns the following transitions.

| Phase   | Action                                                                                         |
|---------|------------------------------------------------------------------------------------------------|
| Begin   | Open a staged frame (`BeginCycle`).                                                             |
| Collect | Collector writes via `Write().SnapshotMeter(...)` or `Write().StatefulMeter(...)`.             |
| Success | `CommitCycleSuccess` resolves descriptors, applies retention, and publishes a new snapshot.     |
| Failure | `AbortCycle` discards staged writes and registrations. A commit error already closes the cycle. |

`RuntimeStore` has **no cycle API**: writes commit immediately, each producing a new overlay snapshot, and it is
**stateful-only** (snapshot-mode registration returns an error; calling snapshot record methods panics). A producer
that records many series at once can use the optional `RuntimeBatchWriter` (type assertion): writes made during
`WriteBatch(fn)` are published together as one snapshot when `fn` returns or panics, and readers see none of them
earlier. A store has one batch at a time, owned by the goroutine that opened it: any write made while it is open joins
it, and a nested or concurrent `WriteBatch` only runs its `fn`, whose writes after the batch ends commit immediately.
The chartengine runtime aggregator publishes each job cycle's rollup this way.

## Metric Identity: Names, Series, and Descriptors

A **series** is identified by its host scope key, metric name and sorted labels. The same metric and labels in
two scopes produce two distinct series.

All series of a name share **one descriptor**. The descriptor is the name's contract and is the thing whose growth
metrix bounds:

- **Authority** — kind, mode, freshness, window, and the type schema (histogram bounds / summary quantiles). Two writes
  with different authority for one name are a conflict.
- **Declaration** — metadata (description, unit, chart family/priority, float). Compatible declarations for one
  authority are **merged** into a single canonical descriptor; a genuine conflict (e.g. two different units) fails.

At commit the store computes exactly **one canonical descriptor per accepted name** and stamps every surviving series of
that name with it, so readers, the registry, and every series agree regardless of write or label order.

## Descriptor Lifecycle and Retention

These rules apply to `CollectorStore`. `RuntimeStore` manages retention separately.

### Two coupled retentions

Two things age out, on the **successful-commit clock** (only successful commits advance it; aborted cycles do not):

1. **Series retention** — a series not observed for `expireAfterSuccessCycles` successful commits is evicted.
   `maxSeries` optionally caps the total series count, evicting the oldest first.
2. **Descriptor grace** — after a name's *last* series is gone, its descriptor is kept for `descriptorGraceCycles` more
   successful commits (in case the name returns), then swept from the registry.

With the defaults, an idle name loses its last series after 10 successful commits and its descriptor after 10 more.
A series cap can evict a series earlier. Disabling series expiry removes the time bound on descriptor retention.

### The descriptor state machine

```mermaid
flowchart LR
    new("New name observed") --> live

    live("LIVE<br/>has ≥1 live series")
    grace("ZERO-LIVE-IN-GRACE<br/>no series, within grace")
    evicted("EVICTED<br/>removed from the registry")

    live -->|last series evicted by retention| grace
    grace -->|observed again| live
    grace -->|grace elapsed → universe sweep| evicted
    evicted -->|name reappears| live

    classDef commit fill:#d8f3e0,stroke:#2da44e,color:#0b3d1f;
    classDef effect fill:#ffe6cc,stroke:#e36209,color:#5a2a00;
    classDef hard fill:#ffdcdc,stroke:#cf222e,color:#5a0b0b;
    classDef input fill:#eef1f4,stroke:#8b949e,color:#24292f;

    class new input;
    class live commit;
    class grace effect;
    class evicted hard;
```

- **LIVE** — at least one series exists. The descriptor is authoritative; a conflicting re-registration of a truly-live
  name fails loud.
- **ZERO-LIVE-IN-GRACE** — the series aged out but the descriptor lingers, so a briefly-absent name resumes without
  re-registration churn.
- **EVICTED** — swept from the registry. The name is a clean slate: it may reappear with the **same or a changed**
  contract and re-register without error.

The sweep runs at commit, after retention, over the whole descriptor universe (the names in the registry) in one pass —
bounded work, no per-series refcounts.

### Conflict resolution at commit

Because registration is staged and resolved at commit (never a mid-cycle panic for collector code), a name observed with
an incompatible authority is resolved by state:

| Situation | Outcome |
| --- | --- |
| New name, one authority | **Accept**. |
| Incompatible kind, old kind **not** observed this cycle (idle/in-grace) | **Supersede** — drop the old series + descriptor, install the new. |
| Incompatible kinds both observed this cycle (a truly-live conflict) | **Fail** the whole commit and record a failed attempt. |
| Multiple incompatible kinds, none established | **Drop** this name for the cycle; other names still commit. |

### Consumers that cache per-name state

Keep accepted handles for at least `DescriptorRetentionWindow()` successful commits after their last use.
Dropping them earlier can cause a name to be registered again while the store still holds its descriptor.
The [Prometheus writer](../../plugin/go.d/collector/prometheus/writer.go) ages accepted handles on
`SuccessfulCommits()` and drops them when the window expires. A handle staged for the first time in an aborted
cycle was never accepted and can be discarded immediately.

Obtain the retention policy with a type assertion. This interface is optional on `CollectorStore`.

```go
type DescriptorRetention interface {
    DescriptorRetentionWindow() uint64 // expire+grace; DescriptorRetentionUnbounded if expiry is disabled
    SuccessfulCommits() uint64         // the successful-commit clock the window is measured in
}
```

`DescriptorRetentionWindow()` returns `DescriptorRetentionUnbounded` (`math.MaxUint64`) when series expiry is disabled
(`WithExpireAfterSuccessCycles(0)`), meaning descriptors can live indefinitely — a consumer must then never age out its
cached state for that name.

## Reading

`Read(...)` returns an immutable `Reader` over the latest published snapshot. Two independent axes control what and how
it reads:

- **Raw** (`ReadRaw()`) — bypass freshness filtering; return all committed series regardless of when last observed.
- **Flatten** (`ReadFlatten()`) — project complex types (Histogram, Summary, StateSet, MeasureSet) into individual
  scalar series.

| Read options                     | Visibility           | Shape                    |
|----------------------------------|----------------------|--------------------------|
| `Read()`                         | Freshness-filtered   | Canonical typed families |
| `Read(ReadRaw())`                | All committed series | Canonical typed families |
| `Read(ReadFlatten())`            | Freshness-filtered   | Flattened scalar view    |
| `Read(ReadRaw(), ReadFlatten())` | All committed series | Flattened scalar view    |

**Freshness** decides visibility for non-raw reads:

- `FreshnessCycle` — the latest attempt must have succeeded and observed the series. After a failure, a new reader
  needs `ReadRaw()` to see the last committed values for these series.
- `FreshnessCommitted` — the series stays visible as long as it is committed, even if not re-observed this cycle.

**Window** decides how stateful histogram/summary instruments accumulate:

- `WindowCumulative` — observations accumulate across cycles.
- `WindowCycle` — observations reset each cycle.

The `Reader` interface exposes typed getters (`Value/Delta/Histogram/Summary/StateSet/MeasureSet`), metadata
(`SeriesMeta/MetricMeta/CollectMeta`), host scopes, and iteration helpers (`ForEachByName/ForEachSeries/ForEachMatch`).

### Snapshot-owned projection and scope indexes

`CollectorStore` owns read acceleration at the published-snapshot boundary:

- With only gauges and counters, `Read(ReadFlatten())` returns a reader over the canonical snapshot. The first
  operation that needs the name and scope index, such as `Family`, builds it for both views.
- With structured families, the first `Read(ReadFlatten())` builds the scalar projection and its index together.
  Later flattened readers of that snapshot share both.
- A successful commit and a failed/aborted attempt each publish a new exact snapshot, so freshness metadata and cached
  projections cannot cross the boundary.
- Scalar gauge/counter series are shared with the canonical snapshot because committed series are immutable. Structured
  families' synthetic series are built once per snapshot into shared series, descriptor and label blocks; each family
  allocates one text buffer for its children's names, label keys and series keys, and bucket/quantile label values
  come from the descriptor. A projection therefore allocates O(1) per structured family, not per synthetic series.
- Text is per family, not per snapshot: consumers keep series IDs and label values across snapshots (chartengine route
  caches, dimension names), so a retained ID pins only its own family's text.
- Raw and flattened readers use immutable per-scope name indexes ordered by scope, name and labels key.
  For structured data, the new collector snapshot holds a weak reference to the previous flattened index.
  When building the projection, it checks that the index is still available and the same size, then validates
  the keys and their order. It falls back to sorting if any check fails. The hint keeps no projected series alive.

To separate commit cost from lazy read work, use `BenchmarkCollectorCommitSparseAtCardinality` for sparse writes
and commit at a fixed retained population. `BenchmarkCollectorStoreFirstReadAfterCommit` times the first `Family`
lookup with commit outside the timer. Its fixture uses only gauges, so even the flattened case measures the
shared index. For measurements that include emission, see the
[framework benchmark guide](../../plugin/framework/chartengine/README.md#performance-validation).

`RuntimeStore` deliberately keeps per-read flattening because its immediate-write overlay snapshots have a different
lifetime and reuse profile. It still uses the same deterministic reader indexes within each read.

### Host-scope reads and metadata

Vec handles are cached by scope key and metric label values. A lookup with
changed host metadata replaces the cached immutable handle without changing
series identity or adding a cache key per metadata revision. Identical normalized
metadata reuses the existing handle. Previously returned handles retain their
original metadata: obtain a handle from the current `WithHostScope` view after
metadata changes. Writing old and new metadata for one scope in the same
collector cycle remains a conflict.

The cache retains instrument pointers and reads metadata from each immutable
instrument, without copying a `HostScope` into every cache entry. Cache entries
live for the vector's lifetime, so performance checks must include cache
population or retained heap: steady-state allocations per lookup do not capture
the storage cost of existing entries.

- `Read()` selects the default host scope; `ReadHostScope(key)` selects one explicit scope.
- `HostScopes()` returns every scope present in the snapshot, independent of the reader's active scope. Returned
  metadata is defensively cloned.
- `MetricMeta(name)` is scope-local. Fresh readers prefer visible series and may fall back to stale metadata only inside
  the active scope; raw readers may use stale metadata in that scope. Neither mode falls back to a peer scope.
- CollectorStore readers optionally implement `FreshVisibleHostScopesReader`. Its `FreshVisibleHostScopes()` result
  contains only scopes with at least one series visible under normal freshness rules and is independent of `ReadRaw()`.

## Instruments

An instrument is declared on a meter and identified by its name; observing through it writes a series.

| Mode     | Meter                | Freshness default    | Window default     |
|----------|----------------------|----------------------|--------------------|
| Snapshot | `SnapshotMeter(...)` | `FreshnessCycle`     | `WindowCumulative` |
| Stateful | `StatefulMeter(...)` | `FreshnessCommitted` | `WindowCumulative` |

Kinds: **Gauge**, **Counter**, **Histogram**, **Summary**, **StateSet**, and **MeasureSet** (below). Instruments accept
options:

| Option                                                                            | Scope                                                                                          |
|-----------------------------------------------------------------------------------|------------------------------------------------------------------------------------------------|
| `WithFreshness(...)`                                                              | Freshness policy override (subject to mode constraints)                                        |
| `WithWindow(...)`                                                                 | Stateful histogram/summary window mode                                                         |
| `WithHistogramBounds(...)`                                                        | Histogram bucket boundaries                                                                    |
| `WithSummaryQuantiles(...)`                                                       | Summary quantile output (required for quantile series in flattened view)                       |
| `WithSummaryReservoirSize(...)`                                                   | Stateful summary estimator size                                                                |
| `WithStateSetStates(...)`                                                         | StateSet allowed states                                                                        |
| `WithStateSetMode(...)`                                                           | `ModeBitSet` (multiple simultaneous active states) or `ModeEnum` (exactly one active state)    |
| `WithMeasureSetFields(...)`                                                       | MeasureSet fixed ordered field schema (required for MeasureSet instruments)                    |
| `WithDescription(...)`, `WithChartFamily(...)`, `WithChartPriority(...)`, `WithUnit(...)`, `WithFloat(...)` | Metadata hints for downstream consumers (chart identity, units, float SET mode) |

## MeasureSet

`MeasureSet` stores one logical metric family with a fixed ordered list of named numeric fields — a structured family,
similar to `StateSet` for chart autogen.

- **Family-level semantics** — a family is either gauge-like or counter-like; never mixed per field.
- **Family-level metadata** — `Description`, `ChartFamily`, and `Unit` apply to the whole family.
- **Field-level schema** — `MeasureFieldSpec` declares per-field `Name` and `Float`.

### Writers

| Mode     | Gauge-like family                                                                                                           | Counter-like family                                                                    |
|----------|-----------------------------------------------------------------------------------------------------------------------------|----------------------------------------------------------------------------------------|
| Snapshot | `MeasureSetGauge(...).ObservePoint(...)` or preferred `ObserveFields(...)`                                                  | `MeasureSetCounter(...).ObserveTotalPoint(...)` or preferred `ObserveTotalFields(...)` |
| Stateful | `MeasureSetGauge(...).SetPoint(...)`, `AddPoint(...)`, `SetFields(...)`, `AddFields(...)`, `SetField(...)`, `AddField(...)` | `MeasureSetCounter(...).AddPoint(...)`, `AddFields(...)`, `AddField(...)`              |

### Write contract

- **Prefer named write helpers** over raw positional `MeasureSetPoint` values.
- **Snapshot handles** support full-family positional and named writes.
- **Snapshot gauges** accept NaN for a declared field with no available value this snapshot. Zero is an available
  numeric value. Infinity is rejected; stateful gauge writes and all counter writes still require finite values.
- **Stateful handles** additionally support singular field writes (`SetField`/`AddField`), which update only the
  addressed field on top of the committed/staged family.
- **Snapshot writes replace the whole point**, including availability. Multiple writes in one cycle use the last
  complete point. Singular field writes do not exist for snapshot handles.
- **Named full-family writes require the exact declared field set** — missing or unknown fields panic.
- **Positional writes require exactly one value per declared field**, in declaration order. Use NaN for unavailable
  snapshot gauge fields rather than shortening the vector or omitting named fields.

### Field availability

A present field with no numeric observation keeps its identity. Snapshot gauges store NaN unchanged; typed reads and
flattened scalar reads preserve it, and chartengine emits an empty value for that dimension. Available siblings remain
visible. This applies to both integer and float fields: `Float` controls finite output formatting, not availability.

An all-NaN point written with `ObservePoint` or `ObserveFields` still publishes the family.
Autogen creates or retains the grouped chart and all its declared dimensions, including on the first snapshot.
Repeating that snapshot keeps the fields observed without replaying old
values. Omitting the family write instead follows normal snapshot freshness and configured series/chart expiry.
The collector chooses which behavior matches its source; empty observation windows need not mean the family is gone.

NaN is an explicit part of this instrument's contract: an accidental arithmetic NaN also becomes a gap. Callers that
need to distinguish a computation error must check it before writing. Scalar gauge writes remain finite-only;
Summary quantile values have their own existing NaN contract.

Authored selectors can select each flattened field. If multiple label instances contribute to one rendered dimension,
the existing [chart aggregation rules](../../plugin/framework/charttpl/README.md#aggregation) apply: sum/avg propagate
NaN, while min/max ignore it when a finite contributor exists. Availability does not make percentiles mergeable.

### Optional and expected observations

Use these methods on a snapshot measure-set gauge when an entire reading can be missing. Bind the handle once.
A non-nil map must contain exactly the declared keys. Use NaN for an unavailable field and zero for a measured zero.

| Observation | Before the first reading | After admission |
|---|---|---|
| `ObserveOptional(fields)` | A finite field admits the family. Nil or all NaN stays silent. | Nil emits gaps for all fields. A map replaces the whole point. |
| `ObserveExpected(fields)` | Admits immediately, even with nil or all NaN. | Same as optional. |
| No call | Silent | Silent |

Admission belongs to the handle, including its bound labels and scope. A new handle starts fresh. A Vec can
reuse a handle for a label tuple. Ordinary `ObservePoint` and `ObserveFields` calls do not change admission.
The first admission is visible to further calls on that handle in the same transaction. An abort or failed commit
rolls it back. A rejected chart plan after store commit leaves admission intact, so the first delivered update
can be blank. Output limits count unavailable series too.

For an `absolute` dimension, an empty reading breaks interpolation even between storage boundaries.
If the job skips the entire chart, the Agent can still interpolate between valid readings.

### Rows with changing membership

For changing entities, construct one group on a store-backed snapshot meter in setup. During each collection,
add readings and indicate what the source established about missing keys.

```go
// Setup
ages := metrix.NewRows[string](meter, "backup", "full")

// Collect
for _, db := range databases {
    ages.Add(db.Name, map[string]float64{"full": db.Seconds}, metrix.Label{Key: "database", Value: db.Name})
}
ages.EndPoll(3)
```

- `Add` captures the fields immediately. A nil map means present without a reading. The last call for a key wins.
  The first labels stay bound until retirement. Use stable keys with reflexive equality and unique label sets.
  `Known` reports only committed membership, including during a poll.
- `EndListing(true)` replaces the inventory. `EndListing(false)` admits and retires nothing. It updates known keys
  and emits gaps for missing known keys. Use a partial listing when a source cannot establish membership.
- `EndPoll(n)` counts consecutive committed absences. With `n = 3`, two misses emit gaps and the third retires
  the key without another update. A present key resets its count. Chart expiry still follows the template.

Use one writer per group. Finish an empty result too. Omitting the group entirely leaves it unchanged and silent.
An unfinished group or two retained keys with the same canonical labels reject the whole transaction. Retirement
removes membership even if the store still retains older samples. Normalize source keys consistently with labels.

### Learning membership during Check

When detection already reads the source, reuse its result without publishing probe samples.

```go
func (c *Collector) Check(ctx context.Context) error {
    return metrix.CheckSnapshot(ctx, c.MetricStore(), c.readSnapshot, c.observeSnapshot)
}
```

The callbacks run synchronously with exclusive use of the owning store. The read returns a snapshot and an error.
A read failure skips observation. The observer returns an error and may use the two admission methods and Rows.
Keep ordinary sample writes in `Collect`. A successful Check may establish applicability and replace a complete
listing. `EndPoll` can discover keys during Check but never advances or resets misses. Errors, cancellation and
panics discard staged changes. Check does not publish samples or advance collection clocks.

These methods extend the `SnapshotMeasureSetGauge` interface. External implementations must implement both new
methods. `NewRows` requires a metrix gauge backed by a collector store, and `CheckSnapshot` requires that store.

### Schema example

Bind the instrument once on the store returned by the collector's `MetricStore()`.

```go
meter := store.Write().SnapshotMeter("svc")
latency := meter.MeasureSetGauge(
	"latency",
	metrix.WithMeasureSetFields(
		metrix.MeasureFieldSpec{Name: "value", Float: true},
		metrix.MeasureFieldSpec{Name: "ratio", Float: true},
	),
	metrix.WithUnit("seconds"),
)

// During Collect, while JobV2 has the cycle open.
latency.ObserveFields(map[string]metrix.SampleValue{
	"value": 1.5,
	"ratio": math.NaN(), // Declared, but unavailable in this snapshot.
})
```

A subsequent complete snapshot with a finite `ratio` restores its value on the same dimension.

### Stateful singular-write example

```go
store := metrix.NewRuntimeStore()
meter := store.Write().StatefulMeter("svc")
usage := meter.MeasureSetGauge(
	"usage",
	metrix.WithMeasureSetFields(
		metrix.MeasureFieldSpec{Name: "value"},
		metrix.MeasureFieldSpec{Name: "limit"},
	),
)

usage.SetFields(map[string]metrix.SampleValue{"value": 10, "limit": 20})
usage.SetField("value", 15)
usage.AddField("limit", 3)
// committed point == metrix.MeasureSetPoint{Values: []metrix.SampleValue{15, 23}}
```

## Flattened View Mapping

`Read(ReadFlatten())` projects non-scalar families into scalar series:

| Source kind | Flattened outputs                                                                                                |
|-------------|------------------------------------------------------------------------------------------------------------------|
| Histogram   | `<name>_bucket{le=...}`, `<name>_count`, `<name>_sum`                                                            |
| Summary     | `<name>_count`, `<name>_sum` (always); `<name>{quantile=...}` (only when `WithSummaryQuantiles()` is configured) |
| StateSet    | `<name>{<name>=state}` with scalar 0/1 values                                                                    |
| MeasureSet  | `<name>_<field>{measure_field=field}`; flattened kind follows family semantics (`Gauge` or `Counter`)            |

Histogram bucket flattening emits non-overlapping range bucket totals while keeping the `le` label as the bucket upper
bound: the first finite bucket is `<= le[0]`; each later finite bucket is `(previous le, current le]`; `+Inf` is
`count - last finite cumulative bucket`. Typed `Histogram()` reads stay canonical cumulative points.

Flatten metadata is exposed via `SeriesMeta.Kind`, `SeriesMeta.SourceKind`, and `SeriesMeta.FlattenRole`. `MeasureSet`
flattening keeps per-field metric names for `MetricMeta(name)` compatibility and adds a synthetic
`measure_field=<field>` label for explicit field identity.

## Configuration

`NewCollectorStore(opts ...CollectorStoreOption)` is variadic and additive; existing callers keep working. The options
tune the retention model above:

| Option | Default | Effect |
| --- | --- | --- |
| `WithExpireAfterSuccessCycles(n)` | `10` | Successful commits an unobserved series is kept (`0` disables series expiry → unbounded descriptor window). |
| `WithMaxSeries(n)` | `0` (off) | Hard cap on total committed series; oldest evicted past the cap. |
| `WithDescriptorGraceCycles(n)` | `= expire` | Successful commits a descriptor is kept after its last series is gone, before the sweep removes it. |

Eviction and drop activity is exposed as cumulative counters on the per-snapshot `CollectMeta` (read via
`Reader.CollectMeta()`); metrix itself never logs:

| Field | Meaning |
| --- | --- |
| `EvictedDescriptors` | Descriptors removed by the universe sweep (idle past grace). |
| `DroppedNames` | Names dropped for a cycle as ambiguous multi-kind conflicts. |
| `LastAttemptSeq` / `LastAttemptStatus` | Sequence number and status of the most recent collection attempt. |
| `LastSuccessSeq` | Number of successful collector commits, including empty collections. Failed attempts preserve this count. |

On a collector store, `SeriesMeta.LastSeenSuccessSeq` identifies the successful commit that last wrote the series.
For example, after a success, a failure, and another success, the latest attempt is 3 and the latest success is 2.
Counter deltas still require consecutive attempts. On a runtime store, both snapshot sequences and each series' stamp
use the runtime write sequence.

## Usage Snippets

### Collector write path

Use the store returned by `MetricStore()`. Keep the counter handle on the collector across calls.

```go
// Bind once during setup.
meter := store.Write().SnapshotMeter("mysql")
queries := meter.Counter("queries_total")

// During Collect, while JobV2 has the cycle open.
queries.ObserveTotal(42)
```

### Read path for planning

Read the new values after a successful metric commit. For a standalone example that drives the cycle, see
[chartengine's end-to-end example](../../plugin/framework/chartengine/README.md#end-to-end-example-single-flow).

```go
reader := store.Read(metrix.ReadRaw(), metrix.ReadFlatten())
value, ok := reader.Value("mysql.queries_total", nil)
_ = value
_ = ok
```

### Direct MeasureSet read

After committing the [schema example](#schema-example), use the same store to read the structured point.

```go
reader := store.Read()
point, ok := reader.MeasureSet("svc.latency", nil)
if ok {
	// The field order is value, ratio from the declaration above.
	ratioAvailable := !math.IsNaN(point.Values[1])
	_ = ratioAvailable
}
```

The boolean reports family presence under the reader's freshness policy, not whether its fields are numeric. It is
true even for an all-NaN point. A flattened `Value` lookup similarly returns `(NaN, true)` for an unavailable field;
iteration includes it, with its usual field label and metadata. Returned typed value slices are owned by the caller.

For a complete collector integration pattern (cycle management, error handling), see
[how-to-write-a-collector.md](/src/go/plugin/go.d/docs/how-to-write-a-collector.md).

## Contracts and Pitfalls

- **Descriptor lifetime** depends on series retention and grace. [Age accepted handles](#consumers-that-cache-per-name-state)
  on the same successful-commit clock. After eviction a name can return with a different contract.
- **Aborted cycles pause retention.** Retention, grace, and the sweep advance only on successful commits, so endpoint
  downtime does not age anything out.
- **Label sets** — `LabelSet` is store-owned; do not share between stores.
- **Counter deltas** require observations on consecutive attempts in `CollectorStore`. A failed attempt or a
  successful cycle that skips the counter breaks the sequence. `RuntimeStore` tracks writes per series.
- **Snapshot freshness** — snapshot-mode instruments cannot use `FreshnessCommitted`.
- **Runtime writes** — `RuntimeStore` rejects snapshot-mode registration with an error; calling snapshot record methods
  (`ObserveTotal`, `ObservePoint`) panics. MeasureSet families work only through `StatefulMeter(...)`.
- **MeasureSet full-family writes** require the full declared shape. Only snapshot gauge fields may use NaN for unavailability;
  it does not mean an omitted field or an absent family. See [field availability](#field-availability).
- **MeasureSet counter semantics** — stateful counter-like families reject negative `AddPoint(...)` deltas, like scalar
  counters.
- **Window/freshness coupling** — stateful histogram/summary with `WindowCycle` requires (and silently forces)
  `FreshnessCycle`; an explicit non-Cycle freshness with `WindowCycle` is an error.
- **Truly-live schema conflicts fail the commit.** Re-registering an actively-observed name with a different
  kind/mode/schema fails loud (transactional); an idle name is superseded instead. Init-time registration keeps a
  synchronous panic.
- **Summary NaN quantiles** — a summary point may carry NaN quantile *values* (e.g. an empty window); they are stored
  (only Inf is rejected) and render as a chart gap downstream. Count and Sum must be finite.

## Internal Architecture Notes

| Area | Implementation pattern |
|------|------------------------|
| Snapshot publish | Read snapshots are immutable and atomically swapped. |
| General collector commit | Staged frame → descriptor resolution → host scope refresh → retention → single canonical pass → publish, all success-path; abort discards staged state. The host scope refresh walks all series only when a written scope is new or its metadata changed (the store keeps the metadata each scope's series hold); the canonical pass does its per-name work once per descriptor. Commits clone the previous series map. After deletion the next successful commit rebuilds it at the surviving size to release excess capacity. The frame allocates a staging map on the first write of its kind. The next cycle reuses the emptied frame, its maps, and its gauge/counter entry slabs unless the peak is at least 1024 staged entries and the current cycle staged less than a quarter of it. Entry counts include writes for ambiguous names that commit drops. |
| Stable scalar commit | When a prior reader indexed exactly the same default-scope gauges and counters, the store verifies every staged key and descriptor before copying fresh series in index order. All series survive the fixed cap and expiry. Idle descriptors still age. The first reader builds the name index from these new copies. A missing index, new registration, conflict, changed identity or changed scope takes the general path. |
| Collector scalar write | A gauge or counter handle written without call-site labels resolves its labels and series key once and keeps its staged entry for the cycle: a repeated write is one store, and a warm store allocates nothing per write. |
| Descriptor resolution | Observed authorities per name are grouped in a value-typed map sized by the cycle's writes; the first authority is inline and further ones are fingerprint-indexed (no cap); one canonical descriptor per accepted name. |
| Descriptor eviction | One O(descriptor-universe) sweep at commit after retention, skipped when a stable scalar commit proves all registered names are live; `instrumentZeroSince` tracks idle-since on the successful-commit clock. |
| Runtime commit | Overlay/compaction strategy with its own retention pruning; a single-write overlay holds its series inline, and a batch publishes one overlay for all its writes. |
| Collector read projection | One failure-safe lazy flattened view per exact published snapshot; concurrent first users synchronize on one complete build. A snapshot holding only gauge and counter series is its own flattened view (same series, collect meta and index); any other snapshot gets a flattened projection. |
| Flattened measure sets | Repeated rows can share field descriptors within a projection. A weak hint permits reuse of immutable field identities when every parent identity and descriptor still matches. Sample values, metadata and counter state always come from the current snapshot. |
| Iteration | Immutable per-scope name indexes keep scoped traversal independent of foreign series. A stable scalar commit supplies the exact order. Otherwise the canonical index builder tries the previous snapshot's scalar order, validates keys and positions, and sorts if the hint is missing or invalid. It drops the hint after building the index. |
| Identity | The host scope key, metric name and canonical labels determine the `SeriesIdentity` hash. |
| Committed series layout | A series keeps its ID, key, name, labels and host scope in an immutable identity that every committed generation of the series shares, so a commit's clone of a written series copies only its values; a host scope refresh gives the series a new identity. Single-field snapshot gauge sets keep their typed descriptor and store the reading in the scalar slot. Larger snapshot gauge sets take ownership of the staged point on commit. Other aggregate state is copied when needed. Normalized StateSet maps are immutable across snapshots. Each observation builds a private map and each typed read returns a copy. |
