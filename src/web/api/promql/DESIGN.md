# PromQL design decisions

The approved expression-engine decisions are in
[the contained library design document](../../../crates/promql-engine/tests/promql-conformance/DESIGN.md).
The complete Rust library and generic conformance suite are included in the source. Historical qualification
identities and extraction provenance are preserved.

The Agent owns contexts metadata, dbengine page formats, configuration, access rules and delivery. The crate
`src/crates/netdata-agent` gives Rust safe types over this data, with retained-data projection and counter
reconstruction. The crate `src/crates/netdata-promql` answers the whole HTTP request with the engine, from the
parameters to the JSON
([the boundary](../../../crates/promql-engine/tests/promql-conformance/DESIGN.md#the-boundary-with-the-agent)). The
[operator guide](README.md) describes the public API.
Generic expression qualification and Agent integration qualification establish different contracts.
Alertmanager remains outside this work.

## Source and build ownership

- The engine lives in `src/crates/promql-engine` as ordinary tracked files, and knows neither HTTP nor the Agent. The
  crate `netdata-promql` has the HTTP API and the Agent's data as a data source of the engine, and is the library that
  the Agent links. Both are members of the Cargo workspace in `src/crates`, so they share the other crates' dependency
  lock, toolchain minimum, profiles and CI. Paths such as `src/agent/store.rs` below are those of `netdata-promql`.
- `api.c` calls `netdata-promql` once for each request, and `body.c` takes the answer. That crate reads the Agent's data
  through the crate `netdata-agent`, whose C functions are in the files `*-rust.c` beside the code of their area. The
  build makes the headers of both, `netdata-promql.h` and `netdata-agent.h`, from the crates, so the two sides cannot
  differ.
- PromQL is enabled by default when DBengine is enabled. Custom CMake or installer builds can explicitly opt out.
- Rust 1.91 is the minimum. Cargo builds use the workspace lockfile. Every build unwinds on panic, including MinSizeRel.
  Ordinary Rust panics do not reach C. A refused allocation for the points, the JSON or the body of an answer is an error
  of its request; any other refused allocation ends the Agent. Neither helps when the kernel grants the memory and then
  kills the process, as Linux does by default and at the limit of a container.
- The pinned engine targets the retained Go AMD64/FMA-on arithmetic route on all supported devices. The library
  design records numerical tolerance, deterministic ordering and explicit upstream-bug exceptions.

## Metadata belongs to contexts

- DBengine stores time series by UUID. The existing host/context/instance/metric hierarchy supplies metadata.
  There is no second persistent PromQL metadata catalogue or independent SQL-label cache.
- Acquired context, instance and metric handles protect the walk. The series of a query then keep references to
  immutable strings, their host open and the files of their samples in place. Queries wait for the existing initial-load attempt,
  with cancellation checks; an unavailable initial load returns an error rather than a successful empty catalogue. A
  host that is removed during the walk is left out.
- Archived labels use the existing on-demand contexts loader. Successful loads remain cached in the instance.
- Immutable `STRING` references retain original names and label bytes. `string_dup()` increments a reference
  count and returns the same pointer; it does not copy those bytes. Individual string references are necessary
  because a retained container can replace its fields during collection.
- Generated underscore aliases and prefixed label names require owned bytes, one copy for each context and chart.
  Independently owned results can contain transformed labels.
- One query reads the texts and labels of a chart and of a host once, and all its selectors use them while a series of
  the chart lives (`Known`, `src/agent/selection.rs`). This is neither historical label storage nor an atomic snapshot
  of all hosts and concurrently changing sample pages. Pinned by
  `the_dimensions_of_a_chart_have_the_labels_of_one_moment` and `all_selectors_of_a_query_see_the_labels_of_the_first`.
- Each label matcher is applied at the first level that knows its label: host, context, chart or dimension
  (`src/agent/matching.rs`). What is rejected there is not entered: its labels are not loaded and its stored data is not
  asked for, so it cannot fail the query either. Pinned by `each_matcher_decides_at_its_level` and
  `a_rejected_chart_does_not_ask_the_storage`.

## Series naming and units

- Every dimension becomes a series named by its exact context and, where different, its underscore alias.
  There is no metric-name prefix. Both aliases have distinct logical identities and share one physical reader.
- Eight built-in `netdata_*` labels identify host, context, chart, dimension and units. Host labels use
  `netdata_host_label_`. Chart keys beginning with `netdata_`, and `__name__`, use `netdata_chart_label_`.
- A chart can have empty units. The search passes the empty value on and the engine drops it, so such a series
  has no `netdata_units` label, as Prometheus stores no label with an empty value.
- Values retain Netdata's native unit magnitude. KiB remains KiB; counter integration converts retained rates
  back to their corresponding cumulative unit. Gauges retain their decoded stored values.
- The Agent's data are float samples. Language support for native histograms in the engine does not change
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

## Paged reads

- Demand cursors acquire one page at a time and decode into bounded batches. They reuse DBengine's shared page
  and extent LRUs rather than retaining all raw pages across a time range or all selected series.
- Forward evaluation reuses the current page; computed selectors retain bounded streaming state where supported.
  Other replay paths can repeat storage work, which the query observations report.
- The cursor of the crate `netdata-agent` (`src/storage/cursor.rs`) owns the read position, page retention, counters,
  gaps and replay; the engine pulls one point at a time. Each cursor carries the reconstructed counter value in its read
  position and takes its starting basis from the first page it reads: a native counter page starts from its stored
  anchor, a legacy one from zero. A cursor opens with the bounds of its own selector, but a counter cursor always starts
  at the first page of the query's range, so all selectors and aliases of a query agree. A gauge cursor starts at its
  own lower bound. Pinned by the query cases `ranges-common-basis` and `timestamp-own-range` (`samples-test.c`). A
  counter cursor whose own bounds start later first moves its lower position there, because nothing before them stays
  readable. Pinned by the query cases `two-windows*`. A release saves the lower position with its accumulated value, and
  a replay folds again from there. No per-page record list or file exists, so a longer history does not grow a cursor's
  state. DBengine page formats, interpolation, units and streaming are unchanged.
- Implicit resource caps are disabled pending device-adaptive policy. Deadlines and cancellation remain
  active. Aggregation, matching, metadata references and result indexes can still grow with cardinality.

The target evaluator uses one operator interface for DBengine samples and computed samples held in RAM.
Each reader exposes its scan progress and the earliest time its consumer may revisit. DBengine owns page
residency and I/O for its files. Its existing pinned-window reader supplies forward reads, trimming and
replay of the retained interval. When a cursor reads an extent from disk, the query's other open cursors offer the
pages they need next, so one expansion of the extent serves them all. [Series reader contract](../../../crates/promql-engine/tests/promql-conformance/DESIGN.md#the-series-reader) · [DBengine reader interface](../../../database/engine/demand.h)

### Native float range queries

Every query runs through the engine's one evaluator and the same cursors; a direct exact-name selector, `rate(m[r])` or `avg_over_time(m[r])` takes no separate route, and neither do offsets, fixed-time modifiers, subqueries or extended selectors. Equality on `__name__` includes both canonical names and underscore aliases. Other label matchers are applied during normal selection. Conflicting output label keys follow the engine's duplicate and error-order rules.

The ordinary reader acquires each required position once. A selector keeps the latest sample, including staleness. Rate captures the first level at each open window and shares the latest level and chronological reset events across those windows. The exact kernel subtracts the endpoints before adding the reset corrections and applying the usual extrapolation. Average uses the existing chronological compensated fold for each open window. A stored gauge can skip the gap between disjoint windows. A legacy counter carries its reconstruction basis across it.

PGC owns the retained raw pages. The dbengine reader also supports a lagging lower bound. It retains each intervening cache reference until that bound passes the page. An overlap contributes the suffix selected by the forward cursor. A private collision replacement owns its payload and releases the rejected cache entry when retained. The three direct operators use coincident bounds. An operator that needs all window values must qualify a retained-page walk against the resource and speed gates before using it.

A float `rate` window needs its first value and the shared last value. For exact Prometheus arithmetic, the reader also saves each downward transition inside the oldest still-open window. After subtracting the endpoints it adds those corrections in chronological order. The combined bound per active series is the number of open windows plus the number of drops inside their union. Each saved drop is a timestamp and a binary64 value (16 bytes before vector capacity). For a seven-day window at one-second cadence, one drop every two seconds requires about 4.6 MiB for the entries alone. The generated scaling cases with monotonic counters exercise the zero-drop case.

## API and response ownership

- Five v1 routes expose instant/range evaluation and labels/values/series discovery through the existing metrics
  ACL and anonymous-data permission. Base routes include retained fleet hosts; explicit host/node prefixes scope
  one host. GET and form POST are supported, except label values is GET-only.
- The crate parses the original URI and body bytes, independently of the dashboard query parser. Form body precedence,
  escaped separators, embedded bytes and singular/repeated fields follow the pinned API contract.
- Successful bodies, annotations and optional statistics are completed before publication. A failed
  query publishes its error envelope, rather than a partial successful body.
- Response lengths and offsets are 64-bit. Provisional rows and the answer are held in RAM.
  The crate frees each series as it writes it, and gives the complete JSON in one call. C copies or compresses it into
  one block (`body.c`), so for that moment a large answer is in RAM twice. The compression runs in rounds of 1 MB and
  looks at the stop flag and the deadline between them (`response_write`, `api.c`).
  Local HTTP retains bounded send state and releases its response reference on keepalive reuse or disconnect.
- ACLK sends one exact MQTT PUBLISH, retaining its bounded source through QoS1 acknowledgement or discard.
  Broker and MQTT packet ceilings return an explicit oversized-result error. This does not establish distributed
  Cloud expression execution or a live Cloud deployment qualification.
- Each running request is in the list of `operations.c`, with an ID, its socket and its stop flag. The one-second
  cancellation watcher observes socket retirement without retaining web-client or SSL pointers; a request leaves the
  list before its descriptor can be reused.
  Caller and explicit URI deadlines preserve the earlier deadline. A query with neither gets the 2 minutes of
  Prometheus (`DEFAULT_TIMEOUT`, `src/http/mod.rs`); an explicit `timeout` can be longer, which Prometheus
  does not allow.
  Blocking native SQL is not claimed to have fixed cancellation latency.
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
- `describe` (`src/agent/describe.rs`) walks the contexts of each host and skips what the Agent marked as without data.
  It reads the title and the unit of each chart, and no chart labels, retained spans or samples. A description does not
  promise that data is retained.
- The crate keeps the distinct descriptions in an ordered set until the walk ends, then applies the limits (`metadata`,
  `src/http/discovery.rs`). There is no second catalogue or persistent cache. Pinned by
  `descriptions_are_grouped_by_metric` (`src/http/tests.rs`).

## Metric-name discovery

Decision66.A permits `/api/v1/label/__name__/values` to validate only metadata relevant to a names-only selection. The
HTTP API marks such a request (`Reading::names_only`). `select` (`src/agent/store.rs`) then checks the matchers of each
selector, and reads the full metadata when a predicate uses any other label. Qualified selections use existing contexts
and the first actual retained-tier witness, then skip the remaining dimensions of that context. Context-wide first/last
envelopes are insufficient: a requested interval can lie between separate dimensions' retention. Names-only lookup
avoids unrelated chart-label loads and their errors. Existing name references, aliases, Rust matching and output
sorting/deduplication remain in use; there is no second catalogue or persistent cache.
