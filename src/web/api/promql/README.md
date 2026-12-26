# PromQL API

Netdata exposes PromQL instant queries, range queries and label discovery over its retained DBengine data.
The Rust expression engine reads the existing contexts catalogue and DBengine pages through Netdata's C adapter.
Agents and Parents use the same API; a Parent can query the hosts whose data it retains.

For a source installation and example queries over collected Linux data, see
[Install and try the PromQL API](../../../../tests/promql-integration/GETTING_STARTED.md).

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
| `netdata_units` | Netdata's stored unit magnitude; absent when the chart has empty units |

Host labels use `netdata_host_label_` followed by their original key. Chart labels keep their key, except keys
starting with `netdata_` and the key `__name__`, which use `netdata_chart_label_` followed by the original key.
Labels come from the existing contexts system. They are the values selected during the query, rather than
historical labels for every sample; a fleet query does not promise an atomic metadata snapshot across hosts.

A query reads the names and labels of a chart one time. All dimensions of the chart, their second names and all
selectors of the query use these values. If a chart gets a new name or label during the query, the next query uses the
new values. The labels need no additional permanent memory for each Netdata metric.

## Query parameters

| Parameter | Endpoint | Meaning |
|---|---|---|
| `query` | query, query_range | Required PromQL expression |
| `time` | query | Evaluation timestamp; defaults to now |
| `start`, `end`, `step` | query_range | Required inclusive evaluation interval and positive step |
| `timeout` | query, query_range | Maximum time for the query; the default is 2 minutes. An earlier caller deadline still wins |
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
limited responses select that ordered subset without truncation warnings. Cancellation, caller deadlines and normal
response compression remain available.

## Results and errors

Successful JSON uses `status: success` and `data`. Query data contains `resultType` and `result`; discovery data
is an array. Sample timestamps are numeric Unix seconds, and float values are JSON strings, including `NaN`,
`+Inf` and `-Inf`. Successful responses can include `warnings`, `infos` and requested `stats`.

Errors use `status: error`, `errorType` and `error`. Typical HTTP statuses are:

- `400`: invalid parameters or expression syntax.
- `422`: expression evaluation failure, or a failure to select the series of a query.
- `499`: canceled query or shutdown admission refusal when a response can still be returned.
- `503`: expired deadline.
- `500`: metadata, storage or internal failure.
- `413`: an ACLK result exceeds the MQTT packet or broker ceiling.

A response is completed before publication. An execution failure does not publish a partial successful result.
Large responses support bounded local HTTP sending and gzip, and ACLK delivery.
An already disconnected caller may receive no error body.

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
| `pin window pages` | yes on Parents, no on other Agents |
| `experimental functions` | no |
| `binary fill modifiers` | no |
| `extended range selectors` | no |
| `start timestamps` | no |
| `delayed metric name removal` | no |

Write `lookback delta` and `default subquery step` in the same way as the other durations in `netdata.conf`, for example
`90s`, `5m` or `1h`. A number without a unit is in seconds. The precision is one second: the Agent rounds `500ms` to `1s`.
The Agent ignores a minus sign. If a value is zero or not valid, the Agent writes an error to its log and uses the default.

Duration expressions are enabled. The optional language switches follow the pinned engine's upstream feature
contracts. The Agent counts samples and storage work for each query. Implicit sample, memory, work
and concurrency limits are disabled. A query without a `timeout` and without a caller deadline stops after 2 minutes.
To let a query run longer, set a longer `timeout`. Discovery and metadata requests have no default time limit. Native
request-size and transport packet ceilings remain in force.

Raw samples are read in bounded pages rather than loading a complete series or time-by-series dataset. Retained
metadata references, aggregation state and result indexes still grow with query cardinality.
With `pin window pages` disabled, the DBengine reader pins the pages touched by its two live cursor positions
and temporarily borrows one interior page at a time during replay. The upper cursor can touch a successor page
to prove a boundary without delivering a sample. With the setting enabled, retained window pages stay pinned
until the lower cursor passes them. Both modes use the same samples and windows.

PromQL keeps provisional output and the finished response in RAM. Range results retain timestamps
and exact float bits until identity checks and sorting finish. The Agent releases each series as it writes the
response. When the text is complete, the Agent copies or compresses it, so a large response is in RAM twice for a short
time. HTTP and ACLK receive only the completed body. Large responses and concurrent requests need more RAM. If the
system refuses the memory for the samples or the text of a response, the request fails with HTTP 500. Usually Linux does
not refuse memory: it stops a process that uses too much. Then a very large response can stop the Agent, for example
in a container with a memory limit.
Counter reconstruction keeps no list of page positions. Each cursor keeps the reconstructed counter value with its
read position, and keeps a copy at the start of its window, so that a replay starts from there. This keeps the
query's starting basis and the exact accumulated bits. A longer counter history needs no more memory for the counter and
no temporary files. DBengine page formats are unchanged.

## Building and scope

PromQL is enabled by default with DBengine. Source builds need Rust 1.91 or newer and the locked Cargo dependencies.
The complete engine source and conformance suite are included under `src/crates/promql-engine`. The crate that connects
the engine to the Agent is under `src/crates/netdata-promql`. No separate PromQL repository is required. Custom builds
can opt out with `--disable-promql` in `netdata-installer.sh` or `-DENABLE_PROMQL=Off` in CMake. An ordinary Rust panic
in the engine gives an error response and does not stop the Agent.

The [Agent integration design](DESIGN.md) explains storage and ownership.
The [library design](../../../crates/promql-engine/tests/promql-conformance/DESIGN.md) records expression
compatibility decisions. This API does not implement distributed Cloud query processing, a separate alert-rule
evaluation engine or Alertmanager.

### Optional evaluation resource observations

Exact `stats=all` adds `data.stats.netdata` to successful query/query_range responses. Ordinary responses and
`stats=true` retain their existing shape. The extension reports counts only; it does not enable limits.

- `snapshot: "evaluation-before-output-commit"` means the execution snapshot precedes response sorting, JSON assembly
  and gzip.
- `samplesRead`, `providerCalls`, `samplesFetched`, `work`, and `outputSamples` report execution work.
  `counterOverflowed` is a numeric flag: one of these counters reached its maximum. The existing standard `timings`
  and `samples` fields remain unchanged. `samplesRead` is Prometheus's `samplesRead`: an instant
  selector counts the sample that it selects at each step. A range function counts each sample that is inside a
  window once, also when windows overlap, and does not count the samples between two windows.
  `samples.totalQueryableSamples` counts a sample in every window that contains it. For the samples that the storage
  delivers, see `samplesFetched`.
- `timings` (also with `stats=true`) has Prometheus's six fields, in seconds:
  - `queryPreparationTime`: the engine prepares the query, opens the storage query and selects the series;
  - `innerEvalTime`: the engine evaluates the expression;
  - `evalTotalTime`: preparation, evaluation and `resultSortTime`;
  - `execTotalTime`: `evalTotalTime` plus the engine's checks and annotation output after evaluation;
  - `execQueueTime`: always 0; the engine times no queue;
  - `resultSortTime`: the Agent sorts the series of a matrix result (`query_range`, or an instant query of a range
    vector), measured in microseconds; 0 for other results. As in Prometheus, both totals include it.
- `storage.tiers` is ordered by tier index. Each entry reports `pageEncounters` and `points` across storage cursors;
  repeated encounters are counted and cache hits are not distinguished from physical I/O. `reconstructionPoints`
  reports additional counter reconstruction work. Overflow fields are numeric flags.
- `selection` counts what the search for series looked at. The search goes from the hosts to their contexts, instances
  and metrics, and checks each label matcher at the first of these levels that knows the label. What a matcher rejects
  at one level is not entered, so the numbers of the levels below get smaller. `contextsVisited`, `instancesVisited` and
  `metricsVisited` count each one that the search looked at. `contextsAdmitted` counts the contexts whose name can
  match. `candidateMetrics` counts the metrics that match and have stored data in the time of the query;
  `candidateContexts` and `candidateInstances` count the contexts and instances that have at least one of them.
  `aliasesEmitted` counts the series given under the name that Prometheus accepts (`system_cpu` for `system.cpu`). A
  second selector of the same query counts again. The shared `storage.counterOverflowed` flag includes selection counter
  overflow. `cursorsOpened` counts the cursors, and `readersOpened` the readers of the storage engine that they opened,
  one for each tier.
- In `selection`, `mainCacheReferences` counts main-cache lookups and `acquiredPages` counts pages
  delivered by DBengine to a reader. `codecPrefixPoints` counts skipped values decoded when seeking within a
  Gorilla page. `counterPrefixPoints` counts internal prefix folds needed to reconstruct a native
  counter on a seek. These can overlap. `pinnedReplayPoints` counts positions revisited through a
  retained cache interval. On plain range queries without `@`, `offset` or subqueries, the query corpus run with
  `-promql.require-forward` asserts zero pinned replay for direct selectors, `rate` and `avg_over_time`
  (`BenchmarkPromQLGenerated`) and for `min_over_time`, `max_over_time`, `last_over_time`, `irate` and `idelta`
  (`TestPromQLGeneratedCorpus`). No test checks other functions or queries with those modifiers. Instant rate
  and instant delta keep the last two present timestamped values for each series. A window with
  fewer than two produces no value. Instant delta returns their signed difference.

If execution started and its report is available, an error response requested with `stats=all` includes
`stats.netdata` at the top level, with `snapshot: "execution-report"`. This later snapshot includes any output work
performed before failure. Parse/parameter failures need not have execution statistics. An error during the compression of
the finished response has none. Success and failure snapshots
have different lifecycle positions; compare those positions explicitly. Client concurrency and end-to-end response
latency must be measured by the caller.
