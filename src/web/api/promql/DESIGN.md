# PromQL design decisions

The approved expression-engine decisions are in
[the contained library design document](../../../crates/promql-engine/tests/promql-conformance/DESIGN.md).
The complete Rust library and generic conformance suite are included in the source. Historical qualification
identities and extraction provenance are preserved.

Netdata owns contexts metadata, dbengine page formats and retained-data projection, counter reconstruction,
HTTP and transport integration. The [operator guide](README.md) describes the public API.
Generic expression qualification and Agent integration qualification establish different contracts.
Alertmanager remains outside this work.

## Source and build ownership

- The independent engine lives in `src/crates/promql-engine` as ordinary tracked files. Its C header,
  notices and generic conformance harness ship in the same branch as the C/storage/API integration. There is one
  edited source authority. The engine is a member of the Cargo workspace in `src/crates`, so it shares the
  other crates' dependency lock, toolchain minimum, profiles and CI. The C interface is the library boundary.
- Netdata supplies the typed storage and output callbacks. Versioned tables reject mismatched versions and layouts.
- PromQL is enabled by default when DBengine is enabled. Custom CMake or installer builds can explicitly opt out.
- Rust 1.91 is the minimum. Cargo builds use the workspace lockfile. Every build unwinds on panic, including MinSizeRel.
  Ordinary Rust panics are contained at the C boundary; an actual allocator OOM can remain process-fatal.
- The pinned engine targets the retained Go AMD64/FMA-on arithmetic route on all supported devices. The library
  design records numerical tolerance, deterministic ordering and explicit upstream-bug exceptions.

## Metadata belongs to contexts

- DBengine stores time series by UUID. The existing host/context/instance/metric hierarchy supplies metadata.
  There is no second persistent PromQL metadata catalogue or independent SQL-label cache.
- Native acquired context, instance and metric handles protect metadata traversal and capture. Query descriptors
  then retain immutable string references, host lifetime guards and UUID-backed storage handles. Queries wait for
  the existing initial-load attempt, with cancellation checks;
  an unavailable initial load returns an error rather than a successful empty catalogue.
- Archived labels use the existing on-demand contexts loader. Successful loads remain cached in the instance.
- Immutable `STRING` references retain original names and label bytes. `string_dup()` increments a reference
  count and returns the same pointer; it does not copy those bytes. Individual string references are necessary
  because a retained container can replace its fields during collection.
- Generated underscore aliases and escaped label keys require owned bytes. Per-query descriptors, reference
  arrays and selected-series indexes are accounted. Independently owned results can contain transformed labels.
- Each descriptor retains its selected metadata and tier spans for query replay. This is neither historical
  label storage nor an atomic snapshot of all hosts and concurrently changing sample pages.

## Series naming and units

- Every dimension becomes a series named by its exact context and, where different, its underscore alias.
  There is no metric-name prefix. Both aliases have distinct logical identities and share one physical reader.
- Eight built-in `netdata_*` labels identify host, context, chart, dimension and units. Host labels use
  `netdata_host_label_`. Chart keys beginning with `netdata_`, and `__name__`, use `netdata_chart_label_`.
- A chart can have empty units. The provider passes the empty value on and the engine drops it, so such a series
  has no `netdata_units` label, as Prometheus stores no label with an empty value.
- Values retain Netdata's native unit magnitude. KiB remains KiB; counter integration converts retained rates
  back to their corresponding cumulative unit. Gauges retain their decoded stored values.
- The live provider emits float samples. Language support for native histograms in the engine does not change
  Netdata's storage model.

## Counter pages and migration

- Only counters use the new page formats. Ordinary gauge and legacy page encodings remain readable.
- Each counter page at every tier has one binary64 anchor before its first retained contribution: 8 bytes per
  page, with no per-point absolute counter field. Tier0 keeps its existing compact sample codec.
- Higher-tier counter records are 24 bytes: three float32 statistics, valid/anomalous u32 counts and one u32
  flags word. Reset and gap-presence flags survive aggregation. Unknown legacy provenance stays explicitly unknown.
- Positive counter amounts are stored positive; visual negation is a presentation flag. Existing interpolation,
  collection-side gap decisions, streaming and replay protocols are unchanged.
- Storage reads return the retained calculated view and reconstructed cumulative view together. Missing records
  remain gaps. For a reset-bearing contribution, reset the cumulative value before adding that contribution.
- Higher-tier reconstruction integrates the retained mean over the record interval. Coarse buckets lose the
  exact order of resets, gap positions and original timing; this is an approved approximation.
- Ordinary historical incremental data has no anchor. Its cumulative reconstruction starts synthetically and
  uses surviving reset flags. The `absolute` query option normalizes legacy negative counter inputs before
  reconstruction; it does not rewrite gauges or expression results. Already lost coarse signed cancellation
  cannot be recovered.
- The required query history establishes one starting basis per host/UUID, shared by selectors, aliases and
  replay. A legacy start remains legacy. An anchored start carries its accumulator across later pages and tiers;
  later anchors never replace it. Only retained resets restart the accumulator.
- A metric that starts in ordinary gauge/mixed data uses the legacy basis throughout that query. Algorithm
  transitions do not introduce duplicate records at the same timestamp.
- Queries with different required histories can reconstruct different levels at the same timestamp. Expression
  compatibility on identical samples does not promise recovery of original Prometheus scrape histories.

## Paged reads and accounting

- Demand cursors acquire one page at a time and decode into bounded batches. They reuse DBengine's shared page
  and extent LRUs rather than retaining all raw pages across a time range or all selected series.
- Forward evaluation reuses the current page; computed selectors retain bounded streaming state where supported.
  Other replay paths can repeat storage work, which the query observations report.
- The C provider owns disk position, page retention, counters, stale markers and replay; the engine pulls one point
  at a time. Each cursor carries the reconstructed counter value in its read position and takes its starting basis
  from the first page it reads: a native counter page starts from its stored anchor, a legacy one from zero. A cursor
  opens with the bounds of its own selector, but a counter cursor always starts at the first page of the query's
  range, so all selectors and aliases of a query agree. A gauge cursor starts at its own lower bound. Pinned by the
  provider cases `ranges-common-basis` and `timestamp-own-range` (`provider-test.c`). A release saves the lower
  position with its accumulated value, and a replay folds again from there. No per-page record list or file exists, so
  a longer history does not grow a cursor's state. Failed opens release their partial cursor/reference owners. DBengine page formats, interpolation, units and streaming are
  unchanged.
- Provider callbacks receive explicit query-owned allocation handles, including cleanup. This captures temporary
  C allocation peaks as well as retained memory. Shared borrowed views have separate observations.
- Accounting distinguishes engine-owned memory, provider workspaces, private pages, shared views, result state
  and concurrent queries. Regex dependency memory is explicitly estimated. Native global caches
  and SQLite's compiler allocations are not an exact whole-process allocation census.
- Implicit resource caps are disabled pending device-adaptive policy. Explicit deadlines and cancellation remain
  active. Aggregation, matching, metadata references and result indexes can still grow with cardinality.

The target evaluator uses one operator interface for DBengine samples and computed samples held in RAM.
Each reader exposes its scan progress and the earliest time its consumer may revisit. DBengine owns page
residency and I/O for its files. Its existing pinned-window reader supplies forward reads, trimming and
replay of the retained interval. When a cursor reads an extent from disk, the query's other open cursors offer the
pages they need next, so one expansion of the extent serves them all. [Series reader contract](../../../crates/promql-engine/tests/promql-conformance/DESIGN.md#the-series-reader) · [DBengine reader interface](../../../database/engine/demand.h)

### Native float range queries

Every query runs through the engine's one evaluator and the same provider cursors; a direct exact-name selector, `rate(m[r])` or `avg_over_time(m[r])` takes no separate route, and neither do offsets, fixed-time modifiers, subqueries or extended selectors. Equality on `__name__` includes both canonical names and underscore aliases. Other label matchers are applied during normal selection. Conflicting output label keys follow the engine's duplicate and error-order rules.

The ordinary reader acquires each required position once. A selector keeps the latest sample, including staleness. Rate captures the first level at each open window and shares the latest level and chronological reset events across those windows. The exact kernel subtracts the endpoints before adding the reset corrections and applying the usual extrapolation. Average uses the existing chronological compensated fold for each open window. A stored gauge can skip the gap between disjoint windows. A legacy counter carries its reconstruction basis across it.

PGC owns the retained raw pages. The native provider shares one transient delivery batch across the active series. The dbengine reader also supports a lagging lower bound. It retains each intervening cache reference until that bound passes the page. An overlap contributes the suffix selected by the forward cursor. A private collision replacement owns its payload and releases the rejected cache entry when retained. The three direct operators use coincident bounds. An operator that needs all window values must qualify a retained-page walk against the resource and speed gates before using it.

A float `rate` window needs its first value and the shared last value. For exact Prometheus arithmetic, the reader also saves each downward transition inside the oldest still-open window. After subtracting the endpoints it adds those corrections in chronological order. The combined bound per active series is the number of open windows plus the number of drops inside their union. Each saved drop is a timestamp and a binary64 value (16 bytes before vector capacity). For a seven-day window at one-second cadence, one drop every two seconds requires about 4.6 MiB for the entries alone. The generated scaling cases with monotonic counters exercise the zero-drop case.

## API and response ownership

- Five v1 routes expose instant/range evaluation and labels/values/series discovery through the existing metrics
  ACL and anonymous-data permission. Base routes include retained fleet hosts; explicit host/node prefixes scope
  one host. GET and form POST are supported, except label values is GET-only.
- Original URI and body bytes are parsed independently of the dashboard query parser. Form body precedence,
  escaped separators, embedded bytes and singular/repeated fields follow the pinned API contract.
- Successful bodies, annotations and optional statistics are completed and sealed before publication. A failed
  query publishes its error envelope, rather than a partial successful body.
- Response lengths and offsets are 64-bit. Provisional rows and response blocks are query-accounted RAM.
  The sink frees each row after serialization, and gzip frees plaintext blocks as it consumes them.
  Local HTTP retains bounded send state and releases its response reference on keepalive reuse or disconnect.
- ACLK sends one exact MQTT PUBLISH, retaining its bounded source through QoS1 acknowledgement or discard.
  Broker and MQTT packet ceilings return an explicit oversized-result error. This does not establish distributed
  Cloud expression execution or a live Cloud deployment qualification.
- Query operations retain owned controls and copied IDs. The one-second cancellation watcher observes socket
  retirement without retaining web-client or SSL pointers; registry retirement precedes descriptor reuse.
  Caller and explicit URI deadlines preserve the earlier deadline. Blocking native SQL is not claimed to have
  fixed cancellation latency.
- Shutdown closes admission, cancels outstanding work and drains transport/query owners before DBengine closes.

## Qualification boundaries

The [integration runners](../../../../tests/promql-integration/README.md) exercise real storage, collected data,
contexts, routed HTTP and loopback WebRTC independently of the library's same-input PromQL corpus. Receipts bind source,
contained engine hashes and actual binary. Historical receipts preserve their separate-library pins. Controlled
MQTT/ACLK tests establish bounded source ownership and framing; they do not substitute for a live Cloud connection.
Distributed Cloud execution and a separate rule evaluation engine remain subsequent targets.

## Metric descriptions

- GET `/api/v1/metadata` (`api_v1_promql_metadata`, `api.c`) reports a `(type, help, unit)` description for each
  metric name: `help` is the chart instance's title, `unit` its units unchanged, and `type` `counter` or `gauge` from
  the instance's classification. Each description is reported under the exact context name and, where different, its
  underscore alias; equal descriptions from several instances or hosts are reported once.
- `promql_metadata_describe` (`metadata.c`) walks the contexts catalogue of each host and skips deleted entries. It
  reads the description of each instance (`rrdcontext_promql_description`) and no chart labels, retained spans or
  samples. A description does not promise that data is retained.
- The response deduplicates through the discovery output's accounted index and sorts the unique keys with its own
  fallible heapsort (`description_sort`, `discovery.c`): this runs in a direct accounting callback, which has no
  engine callback control for `netdata_promql_callback_sort_indices`. Discovery and query output keep the engine's
  pinned sorter. There is no second catalogue, persistent cache or C interface change.
- Tests: `promql_description_sort_fixture` (`discovery.c`, run from `provider-test.c`), with its cost and key
  fixtures.

## Metric-name discovery

Decision66.A permits `/api/v1/label/__name__/values` to validate only metadata relevant to a names-only selection.
The C adapter qualifies each union component from its borrowed matcher roster, retaining full metadata when a
predicate uses any other label. Qualified selections use existing contexts and the first actual retained-tier
witness, then skip the remaining dimensions of that context. Context-wide first/last envelopes are insufficient:
a requested interval can lie between separate dimensions' retention. Names-only lookup avoids unrelated chart-label
loads and their errors. Existing name references, aliases, Rust matching, output sorting/deduplication and query
accounting remain in use; no second catalogue, persistent cache or C ABI extension is introduced.
