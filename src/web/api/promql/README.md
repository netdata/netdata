# PromQL API

Netdata exposes PromQL instant queries, range queries and label discovery over its retained DBengine data.
The Rust expression engine reads the existing contexts catalogue and DBengine pages through Netdata's C adapter.
Agents and Parents use the same API; a Parent can query the hosts whose data it retains.

For branch installation and example queries over collected Linux data, see
[Install and try the PromQL branch](../../../../tests/promql-integration/GETTING_STARTED.md).

## Before upgrading or downgrading

**Back up the DBengine data directory before upgrading. An in-place downgrade can permanently lose metric history.** This version writes counter pages in formats 3, 4 and 5 even when the PromQL API is disabled. Older Agents can open the directory and silently skip those counters. Gauges stored alongside them can also disappear from queries.

An older Agent can rebuild the index with gaps and later delete the underlying files during retention. Upgrading again may leave those gaps in place. To downgrade, restore a consistent pre-upgrade backup into a separate data directory and point the older Agent at that copy. Keep the upgraded directory for history collected since the backup.

## Endpoints

| Endpoint | Methods | Result |
|---|---|---|
| `/api/v1/query` | GET, form POST | Instant scalar, string, vector or matrix |
| `/api/v1/query_range` | GET, form POST | Matrix evaluated at successive steps |
| `/api/v1/labels` | GET, form POST | Label names |
| `/api/v1/label/{name}/values` | GET | Values of one label |
| `/api/v1/series` | GET, form POST | Series label sets |
| `/api/v1/metadata` | GET | Metric descriptions, types and units |

These Prometheus-shaped endpoints use v1 paths. Other new Netdata API integrations should use v3.
They inherit the existing metrics access rules and anonymous-data permission, including any configured bearer
requirement. They are available when the Agent is built with PromQL and DBengine enabled.

POST bodies must use `application/x-www-form-urlencoded`. Body parameters precede URL parameters; for a singular
parameter, its first occurrence wins. Repeated `match[]` parameters are combined. URL-encode expressions and label
values so that characters such as `+`, `&` and `=` survive form parsing.

## Host scope and series identity

An unprefixed request queries all retained hosts on the contacted Agent or Parent. Netdata's existing host and node
prefixes select a single host, for example `/host/{machine_guid}/api/v1/query` or `/host/localhost/api/v1/query`.
This scope is independent of the v3 `scope_nodes` parameter.

Each dimension is a separate series. Its metric name is the exact context name, with an additional underscore
alias when the spelling differs: `system.cpu` and `system_cpu`. There is no `netdata_` metric-name prefix.
Quoted selectors can address exact context names. The two aliases share physical data but have distinct
`__name__` labels, so selecting both includes both logical series.

Every series has these labels:

| Label | Meaning |
|---|---|
| `__name__` | Exact context name or its underscore alias |
| `netdata_host_id`, `netdata_host_name` | Host identity |
| `netdata_context` | Exact context name |
| `netdata_chart_id`, `netdata_chart_name` | Chart identity |
| `netdata_dimension_id`, `netdata_dimension_name` | Dimension identity |
| `netdata_units` | Netdata's stored unit magnitude |

Host labels use `netdata_host_label_` followed by their original key. Chart labels keep their key, except keys
starting with `netdata_` and the key `__name__`, which use `netdata_chart_label_` followed by the original key.
Labels come from the existing contexts system. They are the values selected during the query, rather than
historical labels for every sample; a fleet query does not promise an atomic metadata snapshot across hosts.

The native contexts reader shares one copy of matching chart and host label descriptors across dimensions in
a request. Each selected series keeps the values it saw. If a chart is renamed or a label changes during
selection, newly selected metrics see the updated fields. An alias of an already selected physical metric
keeps that metric's labels. The catalogue requires no additional persistent memory per Netdata metric.

## Query parameters

| Parameter | Endpoint | Meaning |
|---|---|---|
| `query` | query, query_range | Required PromQL expression |
| `time` | query | Evaluation timestamp; defaults to now |
| `start`, `end`, `step` | query_range | Required inclusive evaluation interval and positive step |
| `timeout` | query, query_range | Explicit execution deadline; an earlier caller deadline still wins |
| `lookback_delta` | query, query_range | Positive lookback override; default is 5 minutes |
| `tier` | query, query_range | Read only this configured storage tier. Tier indices start at zero. |
| `limit` | query, query_range, labels, label values, series | Maximum returned series or discovery entries; omitted or zero means no output limit |
| `stats` | query, query_range | Optional query statistics; `all` requests the full statistics object |
| `options=absolute` | query, query_range | Normalize legacy presentation-negated counter inputs before reconstruction |
| `match[]` | Discovery | Repeated series selectors; at least one is required by series |
| `start`, `end` | Discovery | Optional retained-time overlap filter |
| `metric` | metadata | Exact metric name or alias; omitted or empty selects all names |
| `limit` | metadata | Maximum metric names; zero returns none, omitted or negative means unlimited |
| `limit_per_metric` | metadata | Maximum distinct descriptions per name; omitted or nonpositive means unlimited |

Timestamps accept Unix seconds or RFC3339. Durations accept seconds or PromQL duration syntax. A range query
requires a scalar or instant-vector expression. Discovery selectors must contain at least one matcher that does
not match an empty value. `options=absolute` leaves gauges and negative expression results unchanged.
Netdata dashboard shaping options are not supported by these endpoints.

Metric-name discovery (`/api/v1/label/__name__/values`) uses the existing contexts catalogue. With no selector,
or for each `match[]` containing only `__name__` predicates, it stops at the first metric in each context that has
retained DBengine data overlapping the requested time range. Both name aliases are still matched by the Rust
engine, and the usual union, sorting and limit rules apply. This path does not load or validate unrelated chart
labels, so an unrelated archived-label loading failure does not prevent listing a name. A selector that filters
other labels uses full series metadata. There is no separate metadata catalogue or persistent discovery cache.

## Metric descriptions

`/api/v1/metadata` returns a JSON object keyed by metric name. Each value is an array of distinct objects containing
`type`, `help` and `unit`. Help is the chart instance's title; units retain their Netdata spelling and magnitude.
Incremental dimensions contribute `counter`, and other dimensions contribute `gauge`, matching the query adapter.
An instance containing both kinds contributes both descriptions. Heatmap presentation does not imply a histogram type.

Both exact context names and underscore aliases are exposed. Identical descriptions across dimensions, instances and
hosts are deduplicated; differing titles, units or types remain separate. Alias collisions combine the descriptions
under that name. Host/node prefixes restrict the catalogue using the same scope as the other PromQL endpoints.

This endpoint reads the existing contexts catalogue, including archived entries and excluding deleted entries.
It does not read metric samples, load chart labels, or check retention. A description can therefore exist even when a
query returns no data. `match[]`, time bounds and expression parameters do not filter this endpoint. Current descriptions
are not historical metadata snapshots. Unavailable initial host metadata is an error, not an empty catalogue.

Metadata limits accept signed 64-bit decimal integers and follow the rules in the parameter table, which differ from
the series/query limits. Names and descriptions use deterministic byte order where Prometheus leaves order unspecified;
limited responses select that ordered subset without truncation warnings. Response strings use bounded buffers and
temporary backing, while the per-request deduplication index grows with distinct descriptions. No persistent catalogue
or cache is added. Cancellation, caller deadlines, accounting and normal response compression remain available.

## Results and errors

Successful JSON uses `status: success` and `data`. Query data contains `resultType` and `result`; discovery data
is an array. Sample timestamps are numeric Unix seconds, and float values are JSON strings, including `NaN`,
`+Inf` and `-Inf`. Successful responses can include `warnings`, `infos` and requested `stats`.

Errors use `status: error`, `errorType` and `error`. Typical HTTP statuses are:

- `400`: invalid parameters or expression syntax.
- `422`: expression evaluation failure.
- `499`: canceled query or shutdown admission refusal when a response can still be returned.
- `503`: expired deadline.
- `500`: metadata, storage, temporary backing or internal failure.
- `413`: an ACLK result exceeds the MQTT packet or broker ceiling.

A response is completed before publication. An execution failure does not publish a partial successful result.
Large responses support bounded local HTTP sending and gzip, and ACLK delivery.
An already disconnected caller may receive no error body.

`[promql] decoded replay buffer` enables an optional per-series cache for gauge averages on one
storage span. It defaults to `yes` for the Parent profile and `no` for Child, Standalone and IoT.
The cache uses query Workspace and holds at most one window of decoded positions. Netdata still
reads the original data from the page cache. A series uses the regular replay if its buffer
cannot be reserved or its requested interval is outside the cached data.

## Retained-data behavior

PromQL evaluates Netdata's stored data. Existing fixed-step interpolation, retention tiers and native units remain
in use: a metric measured in KiB remains in KiB. This can differ from evaluating original Prometheus scrape samples.
The live adapter currently supplies floating-point samples; the standalone engine's histogram language support
does not add native histogram storage to Netdata.

A stored empty slot or a missing collection interval supplies a PromQL stale marker. At that point an instant selector stops carrying the prior value forward. Consecutive samples may lie on different storage pages. The interval between consecutive samples follows the ordinary lookback rule. After an outage between pages, the preceding value expires at the first missing tick on the resumed cadence, just as it does for an empty slot. Range functions skip stale slots and omit a series when the window has no usable samples.

For eligible range queries, Netdata automatically uses the coarsest available tier that satisfies the
requested step and the selector lookback or function window. This can include hourly data. Netdata uses
the available retained data across tier boundaries. A coarser tier can change the values because it supplies
stored rollups. Instant queries have no step and select by retention.

Use `tier=0` to read the base resolution. Higher tier indices select the records stored at that tier for each series. For example, `count_over_time` counts the numeric records in its window. A forced tier contributes no samples for times outside its retention or beyond its latest published record. The query's lookback still applies. An empty, malformed or unconfigured tier index returns HTTP 400. With `stats=all`, the storage section reports the points read per tier.

Counter pages contain one 8-byte counter anchor per page at every tier. Higher-tier counter records retain aggregate
statistics and reset/gap flags. Counter levels are reconstructed page by page, with reset applied before adding
the flagged contribution. Coarse buckets do not retain exact reset order, missing-point positions or original
collection times, so reconstructed counters and expressions can differ from the original observations.

At a counter retention boundary, a coarse record represents an interval ending at its stored timestamp. When finer history starts inside that interval, PromQL finishes the coarse interval if it has a numeric record and the fine grid has the same endpoint. The next fine increment starts there. A partly collected record contributes its mean over the whole coarse interval. If the coarse record is empty, missing, or ends after the query, or the grids fail to line up, all retained fine records stay available. An increment before the first fine record can then be unrecoverable.

Older incremental data uses approximate cumulative reconstruction. A physical series keeps its starting basis
throughout the query: a legacy start remains legacy, and an anchored start carries its accumulator through later
page and tier transitions. Later anchors do not replace that basis. Different required query histories can therefore
produce different reconstructed levels at the same timestamp.

## Configuration and resources

The `[promql]` section in `netdata.conf` has these settings:

| Setting | Default |
|---|---|
| `lookback delta` | `5m` |
| `default subquery step` | `1m` |
| `temporary directory` | Netdata's configured cache directory |
| `experimental functions` | no |
| `binary fill modifiers` | no |
| `extended range selectors` | no |
| `start timestamps` | no |
| `delayed metric name removal` | no |

Duration expressions are enabled. The optional language switches follow the pinned engine's upstream feature
contracts. Query-owned memory, storage work and concurrent queries are accounted; implicit sample, memory, work,
concurrency and time limits are disabled. Explicit request and caller deadlines still apply. Native request-size
and transport packet ceilings remain in force.

Raw samples are read in bounded pages rather than loading a complete series or time-by-series dataset. Retained
metadata references, aggregation state and result indexes still grow with query cardinality. Shared DBengine LRU
memory is reported separately from query-owned allocations; accounting is not a measurement of total process RSS.

Temporary backing is required for large results and computations that need external storage. Keep the configured
directory writable with sufficient space. If backing is unavailable or full, the query returns an explicit error;
there is no fallback that loads the entire response into RAM. Small scalar results can complete without backing.
Completed single-series results with one sample kind read their point records through the existing 8 KiB output
window. Multiple-series and mixed-kind results retain exact-sized reads. This introduces no additional heap buffer;
[the integration measurements](../../../../tests/promql-integration/README.md#output-record-reading) record its
scope, real-account checks and measured costs. Float point serialization reuses that window for pinned sample
formatting and complete-record assembly, without another heap allocation. Its
[separate measurements](../../../../tests/promql-integration/README.md#float-point-serialization) retain complete
byte/account checks, timing distributions and finite qualification limits.
Counter reconstruction keeps 16 page-boundary checkpoints in RAM and spills longer histories into one query-owned
backing file. Such counter queries need backing even when their final result is small. Checkpoints preserve the
query's starting basis and exact accumulated bits; copy scratch stays within 8 KiB. DBengine page formats are unchanged.

## Building and scope

PromQL is enabled by default with DBengine. Source builds need Rust 1.91 or newer and the locked Cargo dependencies.
The complete engine source and conformance suite are included under `src/crates/promql-engine`; no separate PromQL
repository is required. Custom builds can opt out with
`--disable-promql` in `netdata-installer.sh` or `-DENABLE_PROMQL=Off` in CMake. The engine uses an unwind profile
so ordinary Rust panics can return an error through its C interface.

The [Agent integration design](../../../../tests/promql-conformance/DESIGN.md) explains storage and ownership.
The [library design](../../../crates/promql-engine/tests/promql-conformance/DESIGN.md) records expression
compatibility decisions. This API does not implement distributed Cloud query processing, a separate alert-rule
evaluation engine or Alertmanager.

### Optional evaluation resource observations

Exact `stats=all` adds `data.stats.netdata` to successful query/query_range responses. Ordinary responses and
`stats=true` retain their existing shape. The extension reuses existing accounting; it does not enable limits.

- `snapshot: "evaluation-before-output-commit"` means the execution snapshot precedes response sorting, JSON assembly
  and gzip. Compilation and initial request/output allocations use separate accounts. This is **not total HTTP-request
  memory**, process RSS or shared DBengine cache size.
- `memoryBytes` reports `current`, `peak`, `acquired`, `released`, and `overflowed` for each existing category:
  `compiled`, `workspace`, `result`, `providerHeld`, `borrowedView`, `regexEstimate`, `sharedCacheReference`, `accounting`.
  Engine-owned allocations are accounted; regex dependency memory is estimated, and borrowed/shared views are
  references rather than additional owned RAM. Peaks need not occur together: do not sum category peaks as total RAM.
- `samplesRead`, `providerCalls`, `sampleBatches`, `samplesFetched`, `work`, and `outputSamples` report execution work.
  `sampleBatches` counts returned provider batches, not disk reads. The existing standard `timings` and `samples`
  fields remain unchanged. On the forward path, `samplesRead` counts a sample once per physical series
  when used. The generic range path counts reads for each window acquisition.
- `temporaryStorage` reports accounted extent bytes plus read/write calls and bytes. It describes query backing,
  not total filesystem usage.
- `storage.tiers` is ordered by tier index. Each entry reports `pageEncounters` and `points` across storage cursors;
  repeated encounters are counted and cache hits are not distinguished from physical I/O. `reconstructionPoints`
  reports additional counter reconstruction work. Overflow fields are numeric flags.
- On range queries, `selection.forwardSelectors` counts direct selector sites using the forward float reader.
  `foldUpdates` counts chronological updates to sums, averages, extrema, population variance and
  standard deviation across open windows. Counts and presence use the number of present samples seen since
  each window opened. `last_over_time` uses that same count for sample statistics and retains
  one latest present value per series across overlapping windows. It preserves the metric name and labels.
  `maxOpenWindows` and
  `maxResetEvents` give the largest number held at once for one physical series. A plain lookup holds its
  most recent sample. The two window counters for that case are zero.
  `mainCacheReferences` counts successful main-cache lookups and `acquiredPages` counts pages delivered
  by DBengine to a reader. `codecPrefixPoints` counts skipped values decoded when seeking within a
  Gorilla page. `counterPrefixPoints` counts internal prefix folds needed to reconstruct a native
  counter on a seek. These can overlap. `pinnedReplayPoints` counts positions revisited through a
  retained cache interval. Direct selectors, `rate`, `irate`, `idelta`, `avg_over_time`, `sum_over_time`,
  `count_over_time`, `present_over_time`, `stdvar_over_time`, `stddev_over_time`, `min_over_time`,
  `max_over_time` and `last_over_time` perform zero pinned replay on the forward path. Instant rate
  and instant delta keep the last two present timestamped values for each series. A window with
  fewer than two produces no value. Instant delta returns their signed difference.
- `selection` counts native provider traversal for this request. Each entry into a context, instance or metric
  increments its visited count. `contextsAdmitted` counts contexts that pass the native prefilter.
  `candidateMetrics` counts metrics that emit a primary series. Their contexts and instances increment
  `candidateContexts` and `candidateInstances` once per visit. `aliasesEmitted` counts extra emitted names.
  The engine applies the full label matchers to these candidates. A query can visit and emit candidates and
  still return zero series. The shared `storage.counterOverflowed` flag includes selection counter overflow.
  `cursorsOpened` counts successful provider cursor opens and `readersOpened` counts successful tier-specific
  dbengine reader opens. Repeated walks count again.

If execution started and its report is available, an error response requested with `stats=all` includes
`stats.netdata` at the top level, with `snapshot: "execution-report"`. This later snapshot includes any output work
performed before failure. Parse/parameter failures need not have execution statistics. Success and failure snapshots
have different lifecycle positions; compare those positions explicitly. Client concurrency and end-to-end response
latency must be measured by the caller.
