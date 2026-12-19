# PromQL engine: design decisions

The native query engine is a standalone Rust implementation of the pinned PromQL language with a typed C interface.
It evaluates raw storage through bounded pages and replay, supports streaming and owned results, and accounts for
resources with enforcement disabled. The containing Netdata tree supplies live dbengine/API integration;
the independent rule engine and Go Cloud execution remain subsequent stages.

This document extracts the approved design and its consequences. Its original core extraction records code checkpoint
`e5a9338d766eea359425641e1539760fca33c491` and qualification checkpoint
`5d1cb3c03caf202535161321ccde9f41b5803dc6`. Later source-bound qualification records preserve each actual implementation.

"Old guide" below means the earlier conformance README, which held the records of past qualification runs. References
to it name its sections as (old guide, section "Heading"). Read it with
`git show b67e487961:src/crates/promql-engine/tests/promql-conformance/README.md`; when the commit is missing, fetch it
first with `git fetch <netdata remote> pull/25372/head`.

## Implementation status

| Status | Scope |
| --- | --- |
| Completed standalone core | Owned parser/type checker, float and native-histogram values, selectors, time/range/subquery evaluation, operators, joins, aggregations, stable and explicitly enabled optional functions, diagnostics, typed storage/output interfaces, C ABI 5, accounting and cooperative control. |
| Qualified evidence | Pinned upstream and required SRE expression panels, source-bound native/foreign checks, ownership/control regressions and actual C/C++ embedding. These finite checks do not prove equivalence for every possible input. |
| Implemented Netdata integration | Caller-owned contexts metadata, dual metric names, paged dbengine reads, fixed counter origin, endpoint/tier policy, Agent/Parent query/discovery APIs, fleet/explicit-host scope and bounded sealed responses. [Installation and API guide](../../../../../tests/promql-integration/GETTING_STARTED.md). |
| Approved later integration | Go Cloud distribution and a meta health engine parallel to existing health. |
| Designs still open | Distributed plan/transport, rule configuration/lifecycle/ownership, adaptive enforcement and broader platform/rollout policy. |
| Excluded | Alertmanager implementation and compatibility. |

The implementation summary (old guide, section "Standalone expression core") covers implementation and qualification.
[contract.json](contract.json) records the comparison/runtime contract;
[core-qualification.json](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/core-qualification.json) preserves actual source/binary cohorts and limitations.

## Product and implementation direction

### 1. One query language across Agent, Parent and Cloud

- **Choice:** provide complete PromQL for API queries and internal alert expressions on all three roles. Native
  Agent/Parent execution uses Rust through a C interface; the Cloud implementation must be Go.
- **Reason:** the query and alert paths need the same expression semantics, including matching, time, histograms,
  diagnostics and threshold outcomes.
- **Consequence:** Go Cloud must share the semantic contract. The division of processing between native executors
  and Cloud remains a design discussion; the core's local scheduler does not select that distributed split.
- **Status:** native expression core and Netdata API integration delivered; Cloud integration remains later work.

### 2. A parallel meta health engine; Alertmanager excluded

- **Choice:** build a rule engine outside chart/component health, running alongside existing health. It must work
  on Agents, Parents and Cloud. Alert routing and notification features remain Netdata product concerns.
- **Reason:** arbitrary PromQL expressions and fleet scopes should not require chart-bound alert definitions.
- **Consequence:** rule loading, recording outputs, state identity, timers, persistence, reload/failover and delivery
  need explicit integration contracts. Alertmanager exclusion does not settle Prometheus rule-file compatibility.
- **Status:** required expression evaluation is delivered; the rule lifecycle and notification integration are later stages.

### 3. Choose Rust after comparable C, C++ and Rust experiments

- **Choice:** preserve all three native prototypes and complete the modular engine in Rust with a C interface.
- **Reason:** gradual migration of Netdata to Rust is a project objective. The experiment established working
  implementations and a C boundary, then profiled and reduced confirmed Rust costs before selecting it.
- **Consequence:** native ownership benefits come with a Rust toolchain, C-boundary qualification and ongoing
  compatibility maintenance. Prototype timings and optimization flags are historical measurements; they do not
  establish completed-core performance or select production packaging flags.
- **Experiment scope:** the approximate common dashboard/alert slice was an 80/20 feasibility threshold, not a
  measured percentage of monthly traffic. Full language and SRE completion replaced that prototype scope.
- **Evidence:** [comparative prototypes and performance study](https://github.com/ktsaou/netdata/blob/feature/promql-rust-core/tests/promql-prototype/README.md).

## Language and compatibility contract

### 4. Pin upstream behavior and keep feature profiles explicit

- **Choice:** target Prometheus v3.15.0, module `v0.315.0`, commit
  `5241a27fe3c6983549fccc32f6e65917408c63cd`, with the retained Go 1.27.1 / Unicode 17.0.0 reference.
- **Profiles:** `server-default` enables stable language behavior, duration expressions, `@` and negative offsets. Optional functions,
  fill modifiers, extended range selectors, delayed name removal and start-timestamp evaluation remain disabled
  unless explicitly enabled. `upstream-tests` records the options used by the complete builtin test corpus.
- **Reason:** upstream release, parser options, Go arithmetic and Unicode behavior all affect observable results.
- **Consequence:** optional support is implemented and gated, rather than silently folded into server defaults.
  Upstream upgrades require deliberate source/profile qualification.
- **Evidence:** reference and profiles (old guide, section "Reference and profiles"),
  [language catalog](data/language-catalog.json).

### 5. Own the byte lexer, Pratt parser and ordered typed validator

- **Choice:** own the frontend: byte-safe lexical analysis, explicit-stack Pratt parsing, a flat typed AST with
  source spans, and a separate validator following upstream validation/error order.
- **Reason:** the inspected parser alternative would require a compatibility fork for byte escapes, diagnostics,
  spans, profiles and newer grammar. Owning these layers makes the full pinned contract explicit.
- **Consequence:** parsing does not depend on recursive expression depth fitting the call stack, but grammar,
  diagnostics and upstream drift become maintenance responsibilities. Strings and labels preserve their byte
  semantics rather than undergoing blanket UTF-8 conversion.
- **Effective argument edges:** keep the typed AST intact and use the existing preprocessing owner to resolve
  function arguments. Aggregation-parameter subtrees retain parentheses that upstream does not visit. Absence
  label inference inspects the resulting immediate node; it does not remove surviving parentheses a second time.
  The separate generic matrix-call path remains intact.
  See [absence argument qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/absence-argument-qualification.json).
- **Evidence:** owned frontend (old guide, section "Owned Rust frontend"), [frontend source](../../src/frontend).

### 6. Own Go regex compatibility; reuse a Rust execution backend

- **Choice:** own Go-compatible syntax, byte/Unicode handling, captures, replacement expansion and selector
  optimizations. Use pinned `regex-automata` and `regex-syntax` as execution/encoding components.
- **Reason:** ordinary Rust regex or C++ RE2 behavior alone does not reproduce Go's ASCII `\w`, duplicate capture
  names or replacement-reference rules such as `$1x`. The backend does not define the accepted grammar.
- **Consequence:** this avoids writing a complete matcher from scratch while retaining responsibility for the
  compatibility frontend, generated Unicode data and dependency changes. Regex allocation estimates have the
  separate limitations described under decision 17 below.
- **Boolean execution:** selector fallback requests no capture outputs from the same PikeVM search and Input.
  Capture consumers retain their owned ranges. Shared search setup finishes capture export while the cache and
  estimate remain alive. Normalization/offsets, raw prefix checks and fresh execution-local caches remain.
  The [boolean-search panel](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/selector-boolean-qualification.json) measures output-buffer removal.
- **Backend construction:** a shared private compilation policy omits explicit capture markers only for selectors.
  Original parsing, frontend names, flat-program prefix/OnePass analysis and implicit group zero remain intact.
  Full capture consumers retain their backend groups. The
  [capture-table panel](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/selector-capture-tables-qualification.json) separates dependency estimates, query timings and
  fixture binary size; no mode is retained in each compiled matcher.
- **Shared byte validation:** validate bounded 1024-byte batches, repairing a crossing scalar against the original
  suffix. This removes per-rune accounting updates without a buffer, dependency or caller change. Malformed input
  charges through its first invalid byte; valid U+FFFD remains accepted. The initial control check, bounded later polls
  and existing terminal phase remain. The UTF-8 panel (old guide, section "Bounded UTF-8 validation") distinguishes
  unchanged work/memory from measured execution time.
- **Evidence:** Go-compatible regex frontend (old guide, section "Owned Go-compatible regex frontend"),
  [pinned dependencies](../../Cargo.toml).

### 7. Preserve upstream arithmetic and exact expression outcomes

- **Choice:** use upstream numerical algorithms and operation order. Require exact value kinds, byte labels and
  strings, timestamps, series membership, discrete/boolean outcomes, diagnostic sets and error attribution.
- **Numeric test contract:** use upstream `almost.Equal` with epsilon `1e-6` and its near-zero/NaN rules for
  numeric fields; histogram boundaries are exact and equivalent packing follows `Compact(0)`. Report every paired
  binary64 difference independently of the tolerance result.
- **Reason:** a one-bit intermediate difference can change whether an alert threshold matches. Tolerated numeric
  closeness cannot excuse a different boolean, selected series or error.
- **Consequence:** tolerance is a comparison rule, not a runtime rounding/normalization step. Algebraic rewrites
  or reassociated reductions need semantic qualification rather than a real-number equivalence argument.
- **Evidence:** [numerical contract](contract.json), [comparison owner](compare.py).

### 8. Fix Go AMD64, including its retained FMA-on route, across devices

- **Choice:** use the retained AMD64 arithmetic and semantic integer behavior on every supported target, refined
  to its FMA-on route. Preserve observable NaN operand destinations, signed zero and source conversion behavior.
- **Reason:** architecture and CPU-feature differences can change histogram equality and boolean thresholds;
  matching each device's local Go route would produce device-dependent expression outcomes.
- **Consequence:** portable arithmetic/conversions can require more work than host primitives, including software
  fused arithmetic. Runtime CPU features must not select different semantics. Semantic integer behavior stays
  canonical while physical slice/allocation indexes remain checked, target-sized indexes.
- **Evidence:** canonical numerical behavior (old guide, section "Canonical numerical operations and semantic integer
  widths"), [numerical source](../../src/numerical.rs).

### 9. Define deterministic order only where upstream leaves it unspecified

Record series in first-insertion order at the four intermediate boundaries where pinned
Prometheus iterates a Go map. The order is fixed by the first productive step for each key.
Keep explicit sorting, direct instant results and provider traversal on their own order.

| Prometheus boundary | Map iteration in the pinned source |
| --- | --- |
| Range evaluation | [engine.go:1622](https://github.com/prometheus/prometheus/blob/5241a27fe3c6983549fccc32f6e65917408c63cd/promql/engine.go#L1622) |
| Ranking and sampling aggregation | [engine.go:1751](https://github.com/prometheus/prometheus/blob/5241a27fe3c6983549fccc32f6e65917408c63cd/promql/engine.go#L1751) |
| Count by sample value | [engine.go:4307](https://github.com/prometheus/prometheus/blob/5241a27fe3c6983549fccc32f6e65917408c63cd/promql/engine.go#L4307) |
| Info enrichment | [info.go:513](https://github.com/prometheus/prometheus/blob/5241a27fe3c6983549fccc32f6e65917408c63cd/promql/info.go#L513) |

A single Go group has eight slots. These four maps insert keys and never delete them during
assembly. In a small map, successive first insertions occupy the first empty slots, and the
iterator visits slots in rotation. Offset zero visits them in insertion order. See
[slot count](https://github.com/golang/go/blob/go1.27.1/src/internal/abi/map.go#L15),
[small-map insertion](https://github.com/golang/go/blob/go1.27.1/src/internal/runtime/maps/map.go#L556),
[iterator initialization](https://github.com/golang/go/blob/go1.27.1/src/internal/runtime/maps/table.go#L751)
and [slot traversal](https://github.com/golang/go/blob/go1.27.1/src/internal/runtime/maps/table.go#L886).

Larger maps also use insertion order in Netdata. Go seeds each map and traverses hashed
groups. The seed alone gives no proof that sorting by label bytes is a reachable order.
The small-map rotation proof applies only to one-group small maps. Qualification retains
the original oracle results alongside the deterministic reference and checks order-sensitive
controls on unmodified Go. See [map seed](https://github.com/golang/go/blob/go1.27.1/src/internal/runtime/maps/map.go#L198),
[table traversal](https://github.com/golang/go/blob/go1.27.1/src/internal/runtime/maps/table.go#L980)
and the nesting panel (old guide, section "Netdata nesting panel").

### 10. Preserve value fidelity and keep float slots compact

- **Choice:** retain raw binary64 bits, the distinct stale marker, start timestamps, native histogram schemas,
  spans/buckets/custom bounds, reset hints and declared optional-array presence. Owned histogram payloads are boxed;
  ordinary float slots stay compact.
- **Reason:** blanket normalization would lose source-observable semantics. Inline histogram ownership fields
  would inflate every float value and output point.
- **Consequence:** histogram values pay an additional accounted allocation/indirection. Metadata and histogram
  payloads can still grow; compact float storage is not a total-memory bound. Rust value layout is separate from
  the public typed C layout.
- **Evidence:** [value model](../../src/value.rs),
  [owned values and output](../../src/result.rs).

### 11. Record two narrow upstream compatibility exceptions

| Choice | Reason and boundary |
| --- | --- |
| A specific error when reached `changes()`/`resets()` float/histogram heads share a timestamp and the source merge cannot advance. | Avoid reproducing nontermination without inventing float-first semantics. Earlier acquisition and errors keep precedence; this is not a rejection of all mixed samples. |
| Reject each finalized/provider label name or value of at least `2^24` bytes. | The pinned encoder corrupts the exactly-16 MiB boundary. Apply representation validity per field, preserving source phases and provisional label operations; this is not an enabled memory/cardinality cap or a total-labelset limit. |

Original failures remain evidence. [Approved exceptions](contract.json) and
label encoding (old guide, section "Label encoding compatibility exception") record the exact scope.

## Execution and memory

### 12. Consume bounded pages; retain operator state and replay

- **Choice:** never require a whole metric's raw history, or all selected raw metrics at one instant, to fit RAM.
  Read metrics through bounded cursor pages, fold sufficient state, and replay when exact evaluation requires it.
  The provider declares its page bound; the core validates returned pages against that contract.
- **Reason:** dbengine datasets can exceed RAM along either the time or series axis.
- **Consequence:** replay trades CPU/I/O for bounded raw-input retention. Descriptors, groups, current histogram
  payloads, diagnostics and an owned complete result may grow with cardinality; raw paging does not guarantee
  bounded total query memory or RSS, especially with enforcement disabled.
- **Cache policy:** the live adapter will reuse dbengine's existing shared LRU. The core introduces no second
  raw-history cache. Its completed-fold cache replaces earlier clocks and retains scalar progress certificates,
  rather than raw timelines.
- **Evidence:** [typed storage](../../src/storage.rs),
  fold cache (`src/range_cache.rs`, removed with the legacy evaluators), [memory contract](contract.json).

### Shared streaming API for stored and computed series

The target is **one evaluation path for every PromQL expression**. An operator reads the same series API whether
its input comes from DBengine or from an upstream operator producing samples in RAM. A series has one label set
and yields samples in time order. A set contains zero or more series. At an evaluation time, a PromQL instant
vector presents at most one sample from each series, and a range vector presents the samples in a time window
for each series.

Each independent use of a series has its own reader, reused across evaluation steps. Even when two readers share
a page, each advances its own anchors. A reader starts empty with both anchors at its first required time.

- `scanned_to` is the latest time the producer has examined, including any gaps. The reader reports this
  progress on a forward read.
- `keep_from` is the earliest time the consumer may still revisit. The consumer tells the provider when it
  advances this bound, even if it is releasing data without requesting another sample. That release is final
  for this reader.

Through that same reader, the consumer can revisit any part of the inclusive interval `[keep_from, scanned_to]`.
A successful replay yields the same timestamps, sample types, values and gaps in the same order. Both anchors
stay in place during replay. PromQL selects its own window within those bounds. For example, `m[5m]` at time
`t` selects samples in `(t - 5m, t]`. A consumer can release everything through the last examined time,
leaving its retained interval empty and its forward position intact. If the source can no longer reproduce
the promised input, it reports a read or expiry error.

The two anchors tell the provider exactly which interval must remain replayable. Each provider chooses how
to serve it. An embedding application may pin pages, use its existing cache or reread its own storage after
eviction. DBengine owns that choice for its files. For example, a low-memory child could release pages to the
cache sooner while a Parent could keep a larger window pinned. Both serve the same evaluator replay request.

| Source | Example implementation | When `keep_from` advances |
|---|---|---|
| DBengine under the tested pinned-window policy | DBengine pins every acquired page intersecting the interval in its page cache (PGC). A replay uses those pages without further storage reads. | The reader drops its reference to each page whose last timestamp falls before `keep_from`. Other readers can still hold that page. |
| Computed series | The upstream operator produces samples on demand. A RAM buffer charged to the query holds the completed samples its consumer can still revisit. | The reader discards earlier samples and can reuse their space. |

Closing a reader releases its remaining references or buffers. The same cleanup applies if preparation fails
partway through, the query is cancelled or its storage promise expires.

In `abs(rate(m[5m]))`, the selector supplies stored counter samples. For each series and evaluation time,
`rate` can pass its result directly to `abs`. As soon as `abs` consumes it, that intermediate sample can be
released. A grouped sum can likewise consume each value as it arrives and emit its totals once every input
series has completed that evaluation time or reached its end.

The following expression uses the same series at three independent positions for a single output.

```promql
  avg_over_time(m[1h])
+ avg_over_time(m[1h] offset 1w)
+ avg_over_time(m[1h] offset 2w)
```

At noon UTC on the third Monday, this expression uses the hour ending at noon on each of three Mondays. Each
matched series has three selector readers. Advancing the graph by one minute advances each reader by one minute
in its own week. Each retains only its own live interval. Across metrics, readers scanning the same period can
still progress together so DBengine can unpack a shared extent once.

**Implementation status.** The private Rust reader exposes independent forward, replay and release
operations for stored samples and completed float outputs. Its ABI4 adapter opens one cursor per consumer.
It can seek that cursor again to replay an interval or resume inside a previously borrowed page.
The computed source serves replays from its fixed-capacity accounted ring. Qualification fixtures drive the same
operations against a provider that pins pages and one that reloads them.
[Series reader](../../src/streaming.rs) · [ABI4 adapter](../../src/streaming/cursor.rs) · [Computed floats](../../src/streaming/memory.rs)

The query fixture selects the new evaluator per request with `"evaluator": "streaming"` in a qualification
build. The first parsed chains take `rate` or `avg_over_time` of a named float series on contiguous or
overlapping windows and apply any outer `abs` calls as each value becomes available. One stored cursor
scans the source continuously, finishing evaluation times within each borrowed page. A late read or sink
error aborts the transaction. Concurrent requests can select their own evaluator on the same compiled query.
[Parsed execution](../../src/streaming/query.rs) · [Pinned Prometheus comparison](cases/streaming_chain_cases.py)

Across two release profiles and three page sizes, seven queries matched the pinned Prometheus reference in
all 42 comparisons (1,980 output values). On the same release binary with one-sample fixture pages,
`abs(rate(counter_total[5m]))` returned 82 values for two series. The streaming evaluator fetched 1,800
source positions and the ordinary evaluator fetched 74,046. [Qualification record](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-chain-qualification.json)

Requiring an exact metric name fixes the first benchmark's input roster. Stage 2 broadens selector matching
and checks when dropping the metric name makes two actual output label sets identical.

The private evaluator also accepts an outer `sum by (...)` or `avg by (...)` on these chains. It freezes the
input roster once and finishes each group tick when every contributor has supplied its values or reported
an empty interval. It adds the present contributors in provider order, which preserves the reference's
floating-point reduction order even when DBengine delivers another metric's page first. A series that starts
late or ends early reports the corresponding empty prefix or tail. A group with no values emits no point.

The fixture's ABI4 provider opens one cursor per input and advances through complete borrowed pages. The
private Netdata range endpoint can submit the same roster to the synchronized DBengine reader on a dense,
single-span schedule. It releases each page on the next delivery and reports the time each member has
examined. Both routes use the same rolling fold and group reduction. [Grouped reduction](../../src/streaming/group.rs)

Direct ordinary-clock raw-selector `sum` and `avg` now use that same grouped scheduler. Each member resumes the shared
instant selector with one compact typed predecessor and its physical pause state; the cursor retains any unread page suffix.
Reduction borrows `RawSelector.seed` directly without a raw pending vector, and fault drain restores the unconsumed seed
before visiting every remaining tick. Thin lookback retains the required Seek-before-Next operation. Raw labels remain
intact until aggregate `by`/`without` projection. Fixed `@`, offsets, maps, subqueries and nested aggregates remain
outside this tranche. [Historical raw-group qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-raw-groups-qualification.json)

The 142-case tranche passes both optimized profiles and pages 1/17/1024 without prior-result loss. Native predecessor
ownership, real-provider M-page pins and the wide copied-store acquisition path remain stage-3 cost checks even where
float fixture Workspace is below frozen. The historical linked receipt describes its own pending-based source; it is not
the current layout, a production cutover or a stage-exit claim.

An outer `avg_over_time` can read those groups on a subquery's independent grid. Each group has a
computed-series reader. When a child tick completes, the outer average consumes its value and releases
that tick. Missing child values advance the reader without contributing a sample. In the two-second
subquery fixture, the successive group values are 2, 6, absent, 10 and 14. Four-second windows ending
at seconds 5, 8 and 11 return 4, 10 and 12. Starting at second 8 returns the same last two values.
[Subquery consumer](../../src/streaming/subquery.rs)

The 16-query panel matched the pinned Prometheus reference on all 2,544 values across both release profiles
and three page sizes. With 20 DBengine counters and a 97-second dashboard step, the nested query matched
the frozen evaluator bit for bit and the independent generator within one ULP. It read 16,720 source
positions against 356,588 for the full request, and 12,840 against 206,021 after cropping the start. In a
three-input fixture, extending the output from 21 to 321 ticks kept both peak workspace and peak samples
constant. Each group holds at most one buffered child value and an accumulator for each occupied outer
window, up to the window length divided by the outer step, rounded up. Stage 3 will measure the effect
of higher group counts. [Subquery qualification record](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-subquery-qualification.json)

**Grouped cost checkpoint.** On isolated restores of the same tier-0 store, 128 requests returned 14,752
checked values. The two PromQL evaluators agreed bit for bit with the generator. Native's seven-decimal
output agreed within 0.000000060. Both stores produce one group. Separate fixture cases exercise named
groups, missing ticks, cancellation and floating-point contributor order. Four timing sets rotated the
three arms on six logical CPUs. Host CPU pressure averaged over ten seconds ranged from 27.7% to 53.1%.
The latency figures below are repeat medians. Ratios use the paired runs. The receipt includes first use,
process CPU, RSS, extent expansions and both types of pin measurement. [Grouped benchmark and paired measurements](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-group-qualification.json)

| Tier-0 query | Native Netdata | Frozen PromQL | Streaming PromQL | Frozen / streaming | Streaming / native |
|---|---:|---:|---:|---:|---:|
| Sum of five-minute rates, 20 counters | 162 ms | 2,976 ms | 211 ms | 13.46× | 1.44× |
| Average of adjacent 300-second averages, 2,048 gauges | 461 ms | 7,222 ms | 957 ms | 7.77× | 2.16× |
| Average of overlapping 301-second averages, 2,048 gauges | — | 7,262 ms | 942 ms | 8.14× | — |

The 299-second output step makes the native counter buckets cover the exact 299 increments between
each window's 300 PromQL levels on these dense, reset-free counters. The adjacent gauge windows each
contain 300 values. The 301-second gauge windows share their boundary sample and use PromQL for attribution.
On first use, the native and streaming medians were 432 and 523 ms for the counters (paired ratio 1.23×),
and 656 and 2,223 ms for the adjacent gauge windows (3.39×). In that first wide request, native used
2.57 process CPU-seconds and streaming used 2.11. The native workers ran in parallel. These workloads
have no registered latency threshold.

On the first wide 300-second request, streaming owned 8,860,579 B against 8,981,088 B for frozen
PromQL. On repeat, ownership fell to 7,662,351 B against 8,635,487 B. The first-use difference amounts
to 59 B less per selected metric across the whole request. At peak, 6,144 completed member values
awaited reduction. Their timestamps and values occupy 96 KiB before spare capacity. First-use distinct
request pins rose from 208,301 to 451,085 B (+117%). The simultaneous peak of ownership and pins fell
from 8,981,088 to 8,901,523 B (−0.89%), and cold extent expansions fell from 10,240 to 96. For the
301-second overlap, first-use combined ownership and pins rose from 8,981,088 to 9,048,979 B (+0.76%).

Across two restores, first-use process RSS rose by 53.2–55.6 MiB for native, 48.9–49.0 MiB for frozen
PromQL and 42.6–42.7 MiB for streaming on the adjacent gauge case. The corresponding process-wide
main-cache pin peaks were 588,448 B, 80,456–165,368 B and 318,728 B. Native supplies no query-owned
byte counter. The separate stage 3 check covers high group cardinality.

**Per-series functions.** The private evaluator uses the shared compensated sum, average and variance
folds for `sum_over_time`, `avg_over_time`, `stdvar_over_time` and `stddev_over_time` over float samples.
Single-argument float functions can consume each fold or rate output immediately. This includes `round(v)`
with its default quantum of one and calendar functions with an explicit input vector. Each additional map
uses one function slot per query. Mapping does not open a cursor or retain another copy of the input series.
The private coverage here is for exact-name float inputs and the existing window and name-removal conditions.
[Planner](../../src/streaming/query.rs) · [Numeric folds](../../src/range_reduce.rs) · [Float functions](../../src/float_functions.rs)

A six-hour query summed one stored gauge in 60-second windows. Native Netdata and both PromQL evaluators
each read 21,600 tier-0 positions and returned all 360 generated integer sums exactly. The repeat medians
were 5.28 ms native, 10.43 ms using the original evaluator and 8.74 ms streaming (paired streaming/native
ratio 1.64×). Native used 5.17 ms of process CPU and streaming used 7.78 ms. On first use the process RSS
increase was 8.46 MiB native and 7.61 MiB streaming. Four matched sets ran on the shared host at
28.8–37.0% CPU pressure. Across two release profiles and three page sizes, the function panel matched all
4,482 reference values bit for bit. It covers the 32 one-vector float function names, compensated sums and
small variance at a large offset. The stage 1 fixture declined 35 of the 37 additional test queries.
[Per-series qualification record](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-functions-qualification.json)

The same per-series evaluator now handles float minima, maxima, counts, presence, last values,
increase, delta and instant rate on these grids. Each occupied count or presence window keeps its
end and initial sample count. An extremum adds one float per window. Last and instant rate retain
one and two values per series respectively. Extrapolated counters retain the ordered reset corrections
needed by open windows. Gauge delta keeps its signed change. Plain `last_over_time` preserves
metric metadata, including through an explicit grouping key. A subsequent float map or outer
`avg_over_time` removes it. Two subquery groups that would then have the same output labels are
currently declined before reading samples.
[Shared window state](../../src/range_windows.rs) · [Extrapolated change](../../src/range_rolling.rs)

For 80 queries on three page sizes and two optimized profiles, the streaming evaluator matched all
5,142 Prometheus float bit patterns, labels and annotations. The previous private build declined all
27 new positive cases before reading a sample. On real DBengine storage, all eight grouped functions
used one synchronized reader for two metrics. The frozen evaluator visited 23,454 gauge positions or
26,690 counter positions for ten output ticks. Streaming visited 1,200 or 1,202, including one starting
counter level per metric. Both evaluators returned the same bits, matched the generator and released
all owned and pinned bytes at request close.
[Window qualification record](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-window-qualification.json)

The simple native comparison used one metric and 360 adjacent sixty-second windows on tier zero.
Each latency cell gives first-use and repeat medians in milliseconds. RSS gives the median
first-request rise above the process's opening value.

| Six-hour workload | Native first / repeat | Frozen PromQL first / repeat | Streaming first / repeat | Paired streaming / native on repeat | First-use RSS, native / streaming |
|---|---:|---:|---:|---:|---:|
| Gauge maximum | 9.62 / 2.18 | 26.86 / 5.14 | 25.29 / 4.08 | 1.89× | 10.95 / 7.27 MiB |
| Counter instant rate | 9.17 / 3.08 | 28.30 / 6.41 | 29.33 / 5.31 | 1.74× | 10.48 / 7.32 MiB |

For this dense, reset-free one-second counter, native latest returns the same increment as
`irate`. All 34,560 checked values across both workloads matched the generator. Each arm ran on
four fresh restores, with two timed repeats per restore. Host CPU pressure ranged from 1.1% to
2.7%. The one-metric streaming cases used the ordinary per-series cursor. The synchronized
two-metric checks above exercised the native group reader.

The literal median now consumes the common two-anchor reader. On DBengine's qualified tier-zero
gauge provider, 11 overlapping windows contained 3,311 samples drawn from 601 distinct positions.
The rank passes made zero new page acquisitions or index lookups. A 1,201-second window also
replayed correctly across the 1,024-sample batch boundary. The ABI4 adapter serves the same
operator by seeking its own open cursor. Each provider controls retention and reports its cost.

On one gauge with sixty adjacent one-minute windows, native median took 4.90 ms on first use
and 1.56 ms on repeat. Streaming PromQL took 11.31 and 8.20 ms. The frozen evaluator took
77.42 and 62.89 ms. The paired repeat ratios were 5.67× native and 7.67× faster than frozen.
The first-request RSS increases were 3.29 MiB native and 2.60 MiB streaming. On separate
traced repeats, streaming held 6,544 bytes of request pins at peak and released every pin.
Its simultaneous owned and pinned peak was 88,173 bytes, compared with 91,085 bytes for frozen.
Replaying the compressed pages still decoded 188,825 prefix positions for 3,600 distinct inputs.
The production replay latency target remains open.
[Median qualification and native comparison](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-median-qualification.json)

For `first_over_time`, the streaming evaluator retains the first float in each occupied window.
For `changes` and `resets`, the series holds one previous sample and a running transition count.
Each window records that count after receiving its first sample. Subtraction at the window end
therefore counts only transitions with both samples inside it. `idelta` shares the two-sample
instantaneous difference with the frozen evaluator. The four functions matched the pinned
reference on signed zeros, distinct NaNs, stale points and sparse windows. Both evaluators
matched all 10,080 generated values on DBengine, for individual series and for group sums.

On 20 dense gauges, the native `incremental_sum` took 7.94 ms on first use and 1.91 ms on
repeat. Streaming `idelta` took 19.29 and 6.11 ms. The frozen evaluator took 15.55 and 4.79 ms.
Both PromQL evaluators consumed 1,220 distinct positions for 2,400 window memberships, with
20 cursors and zero replay. In the matched pairs, streaming took 3.20× native time on repeat
and 1.28× frozen time. The measured storage counts agree and the timing run did not isolate
the cause of that regression. The first-request RSS increases were 8.67 MiB native and 4.19 MiB
streaming. Streaming's traced repeat peak of query-owned and pinned memory was 170,969 bytes,
compared with 195,489 bytes for frozen. Each ended with zero query-owned bytes and request pins.
[Transition functions and native instantaneous differences](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-transitions-qualification.json)

The private evaluator also runs literal quantiles, median absolute deviation, regression,
linear prediction and double exponential smoothing over stored series. Regression and
smoothing consume each input once. Quantiles and MAD replay the interval between the
two anchors. Each of the six optimized test cells matched 96 numeric cases against
the pinned Prometheus reference, including mixed histograms, exceptional floats and
diagnostics.

On one stored gauge with sixty one-minute windows, the table gives median first-request
and repeat times from four restores, in milliseconds.

| Function | Native Netdata first / repeat | Frozen PromQL first / repeat | Streaming PromQL first / repeat | Replayed positions | Decoded prefix positions |
|---|---:|---:|---:|---:|---:|
| Quarter quantile | — | 81.48 / 67.34 | 14.86 / 7.98 | 16,320 | 184,036 |
| Median | 4.88 / 1.48 | 77.64 / 63.49 | 14.99 / 8.24 | 16,620 | 188,825 |
| MAD (experimental) | — | 129.05 / 111.13 | 19.17 / 12.99 | 34,140 | 350,893 |

Each streaming request acquired four pages for 3,600 distinct samples. Replays acquired
zero pages and performed zero index lookups. The three repeat peaks for owned memory plus
request pins were 88,194, 88,192 and 86,336 bytes, respectively. All ownership and pins
were released at close. Median repeat latency was 5.31× native in the paired comparison.
On these 60-sample windows native `percentile25` averages the lowest 15 values. PromQL
interpolates between the 15th and 16th sorted values. Their answers differed in all 60 windows.
Netdata had no equivalent MAD reducer for this comparison. The production replay latency target remains open.
[Numeric window qualification and paired storage measurements](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-numeric-qualification.json)

#### Scalar values, selectors and source timestamps

The private evaluator runs scalar expressions on the prepared query clock. A stored selector
retains the latest eligible sample, including its type and source timestamp. A computed selector
can release each sample after consumption. For example, `timestamp(m)` returns a storage timestamp
while `timestamp(abs(m))` returns the evaluation timestamp of the computed value.

On one dense gauge, native Netdata `latest` and both PromQL selectors returned the same 3,600
values. Four sets of restores gave median first / repeat HTTP times of 7.27 / 3.14 ms native,
20.19 / 12.25 ms frozen and 14.83 / 11.02 ms streaming. Streaming took 3.56× native time on
repeat in the paired comparison. First-request RSS rose by 3.68, 2.43 and 2.38 MiB respectively.

Prometheus visits the members of a bare `timestamp` or `start_timestamp` selector at each tick
in roster order. This determines which provider error a query reports. Over 2,048 gauges and four
ticks, both PromQL evaluators returned all 8,192 expected values. In source 7e2f257e23 the private
Netdata provider reserved 1,024 decoded samples of 32 bytes per open cursor.

| Query and evaluator | Peak simultaneous cursors | Peak query-owned bytes | Peak request pins in bytes | Decoded positions |
|---|---:|---:|---:|---:|
| `timestamp(m)`, frozen | 1 | 8,169,132 | 208,301 | 24,576 |
| `timestamp(m)`, streaming | 2,048 | 77,944,794 | 4,771,646 | 20,480 |
| `abs(m)`, frozen | 1 | 11,150,838 | 208,301 | 24,576 |
| `abs(m)`, streaming | 1 | 5,257,203 | 208,301 | 8,192 |

Both optimized profiles passed 1,185 unit tests each, with two ignored. At each of the three page
sizes in each profile the ordinary evaluator matched all 21,442 pinned queries. The private
evaluator completed 841 of those queries with zero bit differences. In the focused controls it
matched 252 of 311 cases per cell. The remaining 59 declined before reading samples, including
40 that require merging contributors with equal output labels.
[Selector qualification, native comparison and wide cursor measurements](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-series-qualification.json)

#### Cursor memory and forward progress for direct timestamps

The private Netdata provider gives the first independent cursor space for 1,024 samples
and each additional concurrent cursor space for 64. Each cursor owns its decoded batch.
The evaluator can consume the rest of that batch after another series advances. At four
ticks over 2,048 gauges, the capacity sweep reduced peak owned memory from 74.35 to
14.38 MiB. On the final implementation the four-tick dense query made 4,096 `next`
calls, delivered 8,192 source positions and issued zero seeks. All 8,192 results matched.

The longer test queried the same 2,048 gauges at 1,440 one-second ticks. Each successful
arm returned the same 2,949,120 timestamps. Times are single fresh-process observations
with a 120-second deadline.

| Timestamp reader | HTTP time | Source positions delivered | Seeks | Codec prefix positions | Peak owned bytes | Peak request pins in bytes |
|---|---:|---:|---:|---:|---:|---:|
| Frozen | 68.79 s | 6,373,376 | 0 | 4,042,752 | 8,169,139 | 208,301 |
| Streaming with compact batches | 65.05 s | 177,103,336 | 2,947,072 | 1,474,691,072 | 15,263,440 | 4,809,957 |
| Streaming consuming its current batch | 25.64 s | 2,949,120 | 0 | 1,347,584 | 15,345,347 | 4,809,957 |

**Every arm missed the primary 25-second deadline.** The final streaming run had staged
all values when that request timed out. The extended run reported 20.62 seconds of query
execution and sent response headers after 25.45 seconds. The source of that 4.84-second
difference is unresolved. The native `latest` reducer returns gauge values, so it cannot
serve as a timing baseline for source timestamps.

The pin difference follows the iteration order. On success the frozen evaluator makes three
series-major passes and holds one cursor at a time. The streaming evaluator holds one cursor
per member and advances them in tick order, as pinned Prometheus does for a direct clock
selector. Both evaluators report a failure during the second member's first probe. When
both probes succeed and two later reads fail, frozen reports the first member's failure at
4 s. Streaming and Prometheus report the second member's earlier failure at 3 s. All
provisional output was discarded and every cursor closed.

Median, quantile and MAD still decode prefixes on backward replay. Each visit to a retained
DBengine page creates a new decoder and positions it at the first required record. These
measurements cover consecutive forward evaluations.
[Source-bound cursor qualification and measurements](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-cursor-qualification.json)

#### Histogram maps over stored selectors

The streaming evaluator runs `histogram_count`, `histogram_sum`, `histogram_avg`,
`histogram_stdvar` and `histogram_stddev` on stored selectors. The same reader schedules
plain selectors and float maps. Across both optimized profiles and all three page sizes,
the five histogram maps added 108 passing variants to the pinned suite. The streaming
evaluator now answers 949 of 21,442 variants (4.43%), with zero bit differences and all
previously admitted cases retained. The other 20,493 variants remain open. The ordinary
evaluator passed all 21,442 in every cell. Each profile passed 1,188 unit tests with two
ignored. A separate public C provider matched the expected answers, errors and cleanup
in all 792 comparisons covering integer histograms, float histograms, floats and gaps.

The 804 focused selector cases in each profile matched the frozen evaluator. Seven
expressions at each of the two larger page sizes reached the next evaluation inside a live
page. ABI4 permits this advance without calling the provider's seek callback. Their answers
matched the unarmed Prometheus reference. At page size one all three evaluators observed
the injected seek failure. The public C control passed all 42 comparisons.

Both evaluators committed 1,378 points on the 578 successful focused queries per profile.
Streaming also staged 322 points in 133 queries that subsequently failed. The sink discarded
all of them. `output_samples` counts points accepted by the sink before commit or abort.
The fixture charged and released 117,818 bytes of result storage across the failed queries,
with a peak of 1,936 bytes in any one of them.

The native cost comparison used one dense tier-0 gauge over one hour. All 57 requests
returned the same 3,600 expected values. Four fresh process restores per reader supplied
the timing medians. A separate process-wide cache observer measured peak pins.

| Reader | First request | Repeat | First-request RSS increase | Peak pinned cache bytes |
|---|---:|---:|---:|---:|
| Native Netdata `latest` | 6.68 ms | 3.53 ms | 3.70 MiB | 13,088 |
| Frozen PromQL selector | 11.86 ms | 11.49 ms | 2.48 MiB | 3,272 |
| Streaming PromQL selector | 14.12 ms | 7.91 ms | 2.56 MiB | 3,272 |

Within matched restores, streaming took 2.31× native time on first use and 2.82× on repeat.
These HTTP measurements include the two APIs' different response formats. The histogram
comparisons establish correctness through the public provider. [Source-bound evidence and native gauge restores](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-histogram-qualification.json)

#### Pointwise maps that produce the same labels

When a pointwise function evaluates once, it can remove the only label distinguishing two
source series. A missing, stale or filtered sample contributes no output identity. The
streaming evaluator holds one float per productive row until the map completes. Immediate
name removal checks the resulting label hashes before emitting. Delayed cleanup checks them
as it emits. A range whose end falls between ticks also checks original productive identities
inside the map. This preserves which error reaches a caller with a failing output callback.

The pinned suite now has 950 of 21,442 variants admitted in each streaming configuration.
The new case is an instant `ceil` that must raise the duplicate-label error. Every previously
admitted variant still passes. Each optimized profile matched the reference on 261 focused
requests and exercised 77 public C callback and resource controls. On the five-member
duplicate, peak workspace was 4,056 bytes and peak simultaneously owned samples were six.
Both optimized profiles passed 1,190 unit tests with two ignored.

One pre-existing frozen discrepancy affects the error text. With immediate name removal,
two valid `histogram_stdvar` outputs can share a label hash before the third input reaches a
malformed custom bucket. Prometheus and streaming report the invalid bucket index. Frozen
reports duplicate labels. All nine controls aborted with zero committed values.
[Source-bound identities, callback order and the nine error outcomes](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-map-identity-qualification.json)

#### Fixed-time stored selectors and value maps

A selector with a fixed `@` time reads each matching series once. Once all inputs and
value maps succeed, it publishes the productive values on the requested output grid.
`@ end()` resolves to the requested end even when that time falls between output ticks.
In a real tier-0 query ending at 1700611190.625 with a negative one-second offset, the
reader selected the sample at 1700611191. The last output tick was 1700611189.875.

Literal times added 1,511 pinned variants and request boundaries added two. Streaming
now matches 2,463 of 21,442 variants (11.49%) in each of six configurations. All 950
previously admitted cases kept their results. Both optimized profiles passed 1,193 unit
tests with two ignored. In the mixed histogram and float control, extending the output
from four to 400 ticks kept two reader opens, 15 weighted units read, 3,904 bytes of
workspace and 81 peak held bytes. The logical count grew from 60 to 6,000. An exact
lookup stops at its sample. A lookup between samples observes a reachable end-of-input
error before the first output callback.

| Fixed tier-0 gauge, four matched restores | First HTTP request | Repeat | First-request RSS increase | Process-wide peak pinned bytes |
|---|---:|---:|---:|---:|
| Native Netdata `latest` | 3.98 ms | 1.81 ms | 2.79 MiB | 3,272 |
| Frozen PromQL | 4.26 ms | 1.91 ms | 2.61 MiB | 3,272 |
| Streaming PromQL | 3.97 ms | 1.68 ms | 2.26 MiB | 3,272 |

All 84 singleton responses returned 2132184. Within each restore, the median
streaming/native time ratio was 1.02× on first use and 0.98× on repeat.
On a separate 20-gauge, 360-tick range, both PromQL evaluators returned all 7,200
values. Streaming used 20 cursor opens and decoded 9,489 positions before its selected
samples. Frozen used 40 opens and decoded 18,978 such positions. The native timing
comparison covers the singleton. [Source-bound panel, provider and Netdata results](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-fixed-selector-qualification.json)

#### Single-window range functions at an instant or a fixed time

The range-function plan accepts 19 one-pass functions over a stored matrix at an
instant or an invariant `@` time. Each member finishes reading its left-open window
before its function can fail. The next member opens only after the current member
succeeds. The evaluator stages one productive value per member and publishes after
the full vector succeeds. This preserves the first error and bounds the scan to one
open cursor. A fixed window repeats on the requested output clock. With 19 weighted
inputs and four ticks, it reports 19 reads and 76 logical sample units.

The moving float algorithm updates overlapping windows incrementally. The typed
single-window kernel handles float and histogram inputs and is shared with computed
windows. Both algorithms are retained at cutover and qualified against the pinned
reference. For a populated instant with invalid smoothing parameters, Go and the
public Netdata provider report zero logical units. The provider also reports its
three actual reads. Standard HTTP errors contain no Prometheus sample statistics.
Requesting `stats=all` exposes the separate Netdata resource observation. The exact
smoothing check ran through ABI4. A populated many-to-many error verified the HTTP
envelope on a live private daemon.

| Five-minute maximum over one nonnegative tier-0 gauge | First HTTP request | Repeat | First peak RSS | Process-wide peak pinned bytes |
|---|---:|---:|---:|---:|
| Native Netdata | 3.90 ms | 1.21 ms | 66.87 MiB | 6,544 |
| Frozen PromQL | 5.35 ms | 2.15 ms | 66.49 MiB | 3,272 |
| Streaming PromQL | 4.30 ms | 1.62 ms | 65.72 MiB | 3,272 |

The four matched restores gave median streaming/native latency ratios of 1.16× on
first use and 1.34× on repeat. All 84 singleton measurements returned the generated
maximum. Including the excluded left endpoint changed the expected value from
2161598 to 2162328. Native maximum compares magnitudes, so this comparison uses a
verified nonnegative gauge. At 20 metrics, native, frozen and streaming visited 6,000,
22,628 and 11,314 stored positions. The streaming reader visited 5,314 more
positions than the windows contained. The storage observer counts codec prefix
decoding separately. Both PromQL arms produced 20 exact maxima per request and
released all request-owned and pinned bytes.

Streaming now matches 3,870 of 21,442 pinned query variants (18.05%) in each of six
configurations. This adds 1,407 and preserves every earlier result. Both optimized
profiles passed 1,195 unit tests with two ignored. All 1,644 public C controls
passed, including a rejected first output chunk and a later source failure.
The first frozen fixture run lacked its private temporary-store directory and
reported that error on 388 cases. Both evaluators reran from their first request
with the directory present, using the same inputs and binaries. All 21,442 frozen
cases then matched in each configuration.
[Source-bound conformance, matched native restores and resource observations](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-stored-window-qualification.json)

#### Replaying a single stored window

The same range-function plan now serves sum, average, rate, increase, delta,
quantile and median absolute deviation at an instant or an invariant fixed time.
Each series keeps its reader until its kernel finishes. A stored sample at the
exact right endpoint completes the visit, including when that sample is stale.
A missing endpoint leaves any terminal read error observable. A generic ABI4
provider can seek on its open handle for a replay. The retained DBengine gauge
reader revisits the pages between its anchors. Cutover must cover both uses of
this provider contract, for moving numeric windows and single stored windows.

The private evaluator matches 5,700 of 21,442 pinned query variants (26.58%).
The 1,830 additions comprise 162 plain instant, 834 fixed instant and 834 fixed
range requests. All six configurations preserved every earlier result.
Both optimized profiles passed 1,197 unit tests each, with two ignored. The public
C controls opened at most one cursor simultaneously. The initial control expected
a single pass for float rate and increase. The shared kernel requests a reset pass
when its correction has yet to be computed. The final 3,066 controls cover that
rewind and failures on its data pages. A four-tick quantile that required exact
temporary backing used two metric opens and one 104-byte store. Frozen evaluation
used 46 opens and opened that size of store twice. Both returned 104 logical units.

| One tier-0 gauge, first / repeat HTTP time | Native Netdata | Frozen PromQL | Streaming PromQL | Paired streaming/native, first / repeat |
|---|---:|---:|---:|---:|
| Five-minute sum | 4.81 / 2.04 ms | 3.91 / 1.73 ms | 4.54 / 1.92 ms | 0.97× / 0.94× |
| One-hour sum | 5.76 / 2.16 ms | 8.18 / 3.20 ms | 8.07 / 2.13 ms | 1.30× / 0.96× |
| Five-minute median | 4.85 / 1.73 ms | 7.18 / 4.27 ms | 4.55 / 1.71 ms | 1.09× / 1.15× |
| One-hour median | 5.27 / 2.48 ms | 11.49 / 8.18 ms | 9.14 / 5.23 ms | 1.84× / 2.23× |

Four paired restores used the same generated gauge and checked each answer. Ratios
are medians of within-restore ratios. Tier zero supplies 300 or 3,600 gauge samples.
On the hour, native automatic selection chose 65 tier-one positions and yielded a
different sum and median. The five-minute sum had a 1.18× streaming/frozen repeat
latency ratio. Across all four singleton cases, first-request peak RSS ranged from
65.34 to 66.68 MiB for streaming and 66.78 to 67.76 MiB for native Netdata.

| One active metric, warm repeat | Owned query bytes at peak | Pinned bytes at peak | Codec prefix positions, initial / replay |
|---|---:|---:|---:|
| Five-minute median | 78,404 | 3,272 | 705 / 3,525 |
| One-hour median | 79,969 | 13,088 | 1,908 / 11,448 |
| Five-minute median absolute deviation | 76,477 | 3,272 | 705 / 7,050 |
| One-hour median absolute deviation | 78,042 | 13,088 | 1,908 / 22,896 |

On first use the one-hour median reached 673,956 owned and 309,003 pinned bytes.
With 20 members, its warm peak was 166,450 owned and 16,360 pinned bytes for the
whole request, including output. Repeated decoding costs CPU. All 5,715,900
retained replay positions observed across the storage checks used zero new page
acquisitions and zero cache lookups. Each observed request released its memory and
pins. The fixed four-tick, 20-member hour median visited 500,400 positions and
returned the same 80 values as frozen evaluation, which visited 2,340,311.
The median absolute deviation measurements used the experimental profile.
[Source-bound conformance, matched native costs and per-pass storage counts](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-stored-replay-qualification.json)

#### Pointwise functions over a stored window

A pointwise consumer receives the completed value of one metric at a time. For
example, `histogram_count(rate(h[3s]))` stages one float for each productive
metric. When the prepared selector requests histogram statistics, the input
decoder checks raw buckets for counter resets before passing count and sum to
the range function. A counter whose total grew while a bucket lost observations
returned a rate of 4.0 in the reset fixture. With rising buckets it returned 3.0.
Both cases had a stale histogram between the two observations. Each member used
one reader through all its passes. A pending pointwise error is reported after
the inner window computations finish, so a later storage error takes precedence.

The private evaluator matched 5,975 of 21,442 pinned query variants (27.87%) in
each profile and page-size combination. The 275 additions were 25 ordinary
instant queries, 125 fixed-time instant queries and 125 fixed-time range queries.
All earlier outcomes matched. Both optimized profiles passed 1,198 unit tests
with two ignored. The histogram results come from the reference and the C
embedding fixtures. Netdata stores floats on the measured DBengine path.

| Members in `histogram_count(rate(...))` | Logical samples, instant / four fixed ticks | Peak samples, Prometheus / frozen / streaming |
|---:|---:|---:|
| 1 | 33 / 132 | 44 / 72 / 72 |
| 2 | 66 / 264 | 55 / 83 / 73 |
| 8 | 264 / 1,056 | 121 / 149 / 79 |

All three engines returned the same logical sample totals. Each reports its
own peak sample ownership. On the eight-member query, the streaming evaluator
read 264 sample units and opened eight cursors in succession. The frozen
evaluator read 3,168 units and opened 192 cursors. When the eighth member failed,
the logical count matched Prometheus at 231 for the instant and zero for the
fixed range. All three returned the error with zero committed points.

| One positive gauge, five-minute sum | Native first / repeat | Frozen first / repeat | Streaming first / repeat |
|---|---:|---:|---:|
| Instant, `abs(sum_over_time(...))` | 3.43 / 1.19 ms | 5.15 / 2.55 ms | 5.71 / 2.56 ms |
| Same value at four fixed ticks | — | 4.13 / 1.84 ms | 3.30 / 1.47 ms |

Every response matched the generated sum of 639,215,803. The native request
read the same 300 tier-zero samples and returned one value. Streaming visited
600 stored positions and opened one cursor for either PromQL request, against
1,800 positions and three opens in frozen evaluation. Across four matched
restores the median streaming/frozen repeat latency ratio was 1.09× on the
instant and 0.81× on the four-tick query. The individual instant pairs went in
both directions. Peak process RSS on the instant was 66.60 MiB for native,
66.54 MiB for frozen and 66.34 MiB for streaming on first use. All three held
3,272 bytes of distinct main-cache pages at peak in the observed requests.
[Source-bound panels, sample ownership and native gauge comparison](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-stored-maps-qualification.json)

#### Reading through the last moving window

A sample exactly at the last evaluation closes a stored window, including a
stale marker at that time. In a gap, the reader must find the next sample
within its prepared storage bounds or reach the end of the input. For example,
when the last tick is at 600 seconds and the request ends at 625, a sample at
610 proves the gap. It contributes to no output window. If that read fails,
the query reports the storage error. This rule applies to forward scans,
grouped readers and replay on the same handle. The retained DBengine reader
checks the successor on its forward pass only.

The pinned Prometheus comparison matched all 1,728 outcomes. Across both
optimized profiles and all three page sizes, the streaming evaluator kept the
same 5,975 completed cases and the frozen evaluator completed all 21,442.
All 164,502 previously complete result records matched. Both profiles passed
1,199 unit tests with two ignored. The receipt includes three superseded unit
expectations and the independent iterator traces that settled them.

An unaligned request end can require a different proof for each metric. The
group reduction then uses its per-member readers. In a 20-gauge DBengine
comparison, extending the request by 25 seconds kept all six answers and
36,000 logical sample memberships identical. The warm query went from one
distinct pinned page to 20. Both requests opened 20 metric cursors, acquired
30 pages, and released all query memory and pins at close.

| Same six output ticks | Streaming first / repeat | Frozen first / repeat | Streaming warm peak owned / pinned bytes |
|---|---:|---:|---:|
| Request ends on the last tick | 13.48 / 4.13 ms | 68.90 / 29.74 ms | 198,025 / 3,272 |
| Request ends 25 seconds later | 18.34 / 3.85 ms | 61.60 / 28.32 ms | 259,249 / 65,440 |

These are medians over four paired restores. The first-request partial/aligned
ratios ranged from 0.53× to 3.98×. Native Netdata time grouping uses disjoint
buckets, so it supplies no equivalent timing for this overlapping query.

Moving outputs are provisional until the sink commits. If the sink refuses a
chunk and a later metric also has a storage error, streaming can report the
sink failure first. The frozen evaluator can report the later storage error.
Netdata discards all provisional values on either failure. Client cancellation
maps to HTTP 499 and a deadline to HTTP 503. Refused memory accounting,
overflow or a temporary response-backing error can produce HTTP 500. The
result-count limit produces its truncation warning at commit.
[Endpoint controls, per-restore timings and reader costs](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-moving-endpoint-qualification.json)

#### Literal arithmetic and the identity of a series

A vector and one literal number can share the pointwise map used by selectors
and stored windows. On an instant query the map runs once for each productive
series. With a fixed source time, the result repeats on the requested grid.
A filtering comparison keeps the vector's value and labels. Arithmetic and
`bool` comparisons apply the binary operator's label rules. The two operand
orders also share the typed arithmetic used by the shipping evaluator.

Each operator owns its output labels. For instance, an aggregate can keep
`__type__` in its grouping, and an outer range function can then remove it.
Two distinct groups may therefore become one output identity. Preparation
checks the input, intermediate and final projections at the operators that own
them. Where duplicates depend on which series produce values, an unqualified
shape stops before its first sample read. The checks cover eight moving-window
cases that previously returned two series from the private evaluator where
Prometheus returned a duplicate-label error, as well as a computed window over
an aggregate. The shipping evaluator returned the pinned error in those eight cases.

Streaming matched **7,922 of 21,442** queries in each complete reference panel
(36.95%), adding 1,947 and losing zero. After the computed-window correction,
all 176,184 completed records across both optimized builds, all three page sizes
and both evaluators remained identical. Each optimized build passed 1,202 unit
tests with two ignored. A separate 120-query suite checks where labels change
across selectors, maps, windows, groups and subqueries. Each streaming cell
matched 55 pinned outcomes and declined 65 before reading a sample. The shipping
evaluator matched all 120. Run this suite alongside the full panels through stages
2 and 3. [Repeatable identity checks](cases/streaming_identity_cases.py)

| One gauge, tier zero | Native Netdata first / repeat | Frozen first / repeat | Streaming first / repeat |
|---|---:|---:|---:|
| Current observation multiplied by one | 4.13 / 1.70 ms | 5.84 / 2.62 ms | 5.34 / 2.79 ms |
| Same observation at four fixed output times | — | 5.98 / 2.58 ms | 5.86 / 2.50 ms |

Native latest and both PromQL evaluators returned the generated value of
2,132,184. The fixed range repeated it at all four ticks. Streaming opened one
cursor and visited one stored position in either request. Frozen opened three
and four cursors respectively. Warm query-owned peaks fell from 85,539 to
77,560 bytes on the instant query and from 91,138 to 79,902 on the fixed range.
Both readers released all query memory and pins. Across four paired restores,
streaming took 1.80× native latency on the instant repeat and 1.10× frozen.
The fixed-range repeat took 1.13× frozen by paired ratio. One first request
took 29.13 ms. [Source revisions, pinned comparisons and native measurements](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-literal-vector-qualification.json)

#### Literal arithmetic on a moving query clock

A selector or moving range function can now apply the same literal arithmetic
at each evaluation time. A filter such as `sum by (job) (rate(m[5m]) > 0)`
admits only the members that pass at that tick. The range function still counts
all its inputs and reports its own annotations. A later storage error aborts
the result, including any points already sent to the provisional output sink.

Streaming matched **8,148 of 21,442** queries in each complete reference
panel (38.00%). It gained 226 and preserved all 176,184 previously completed
records across the twelve cells. Both optimized builds passed 1,203 unit tests
with two ignored. The 438-query arithmetic comparison, the standing series
identity suite and separate grouped and subquery checks matched the reference
on their admitted cases. In the C provider checks a failure after five
provisional points left zero committed points.

| One gauge, 3,600 one-second ticks at tier zero | Native Netdata latest | Frozen PromQL `m * 1` | Streaming PromQL `m * 1` |
|---|---:|---:|---:|
| First request / repeat | 4.23 / 2.36 ms | 84.43 / 75.89 ms | 16.54 / 10.77 ms |
| Decoded positions | 3,600 | 10,800 | 3,600 |
| Peak resident memory on first request | 67.64 MiB | 67.21 MiB | 65.91 MiB |
| Warm query-owned bytes | — | 87,781 | 79,970 |
| Response bytes | 226,468 | 83,242 | 83,242 |

All 205,200 values from the 57 requests matched the generator. Streaming opened
one cursor and acquired four pages. Frozen opened three cursors and acquired
twelve pages. Both PromQL arms peaked at 3,272 request-pinned bytes on repeat
and released all request pins and owned bytes. The median of the four paired
repeat ratios was 0.145× frozen latency and 4.02× native latency. These timings
measure an entire HTTP response on one dense gauge. [Source, checks and matched restores](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-moving-literal-qualification.json)

#### Nested operations with literal scalars

A selector or window can pass its result through several literal scalar
operations in one scan. When an operation rejects a sample type, that
operation keeps the last incompatible pair that reached it. Child
diagnostics merge before their parents. A filtering operation can leave
an outer operation with no input. The first diagnostic triggers allocation
of the per-operation slots. A float-only chain with ordinary arithmetic
needs none.

The streaming evaluator completed **11,742 of 21,442** queries in each
reference panel (54.8%), adding 156 selector and 44 stored-window cases.
All 197,904 previously completed response records stayed identical.
Both optimized builds passed 1,224 unit tests with two ignored. For 344
focused expressions across the six build and page-size configurations,
streaming matched 1,686 pinned outcomes. Of the 378 expected declines,
282 required no provider call and 96 stopped after checking catalog labels,
before fetching samples. The separate public C fixture passed all 492
checks, including two distinct diagnostic spans, a later provider fault,
cancellation, and final release of every owned byte and pin.

The matched DBengine query `(m * 2) / 2` and native latest returned the
same exactly representable gauge value at each of 3,600 one-second ticks.
All 205,200 values matched across 57 requests. The preceding streaming
build declined this expression before opening storage.

| Evaluator | First / repeat HTTP | First / repeat process CPU | Delivered positions | Cursors opened |
|---|---:|---:|---:|---:|
| Native Netdata | 4.70 / 2.29 ms | 6.14 / 3.21 ms | 3,600 | — |
| Frozen PromQL | 276.04 / 268.89 ms | 282.74 / 277.91 ms | 21,600 | 6 |
| Streaming PromQL | 12.20 / 8.99 ms | 11.95 / 9.64 ms | 3,600 | 1 |

Across four paired restores, streaming took 2.61× native HTTP time on first
use and 3.83× on repeat. Its repeat HTTP time was 0.033× frozen. Streaming
owned 676,121 / 81,606 B on first use and repeat, compared with frozen's
681,960 / 96,053 B. The two PromQL engines had identical request pin peaks
of 299,489 / 3,272 B. All engines read 598,016 process-attributed bytes
on the first request and zero on repeat. Native produced a 226,468 B
response and PromQL produced 83,242 B. The native timing gap remains
part of the stage 3 evaluator and output cost check.

[Signed source, exact outcomes, resources and matched native requests](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-nested-literal-vectors-qualification.json)

#### Moving count and presence on histogram inputs

`count_over_time` counts every live float or histogram as one sample, and
`present_over_time` returns one for each occupied window. Both skip stale
markers. Each series has one reader. A window records the cardinality and
weighted sample position at its opening. Subtracting these positions at the end
gives both the function result and its share of `totalQueryableSamples`.
The operator retains zero histogram payloads.

The public C provider and pinned Prometheus agreed on 28 of 60 focused cases
admitted per build and page size, including 24 newly supported cases. The
other 32 declined before any read. One mixed series used 39 distinct sample
units across 92 window memberships. A two-series group used 65 across 158.
The complete suite stayed at 8,148 of 21,442 queries, with all 177,540 earlier
completed responses intact across both evaluators, builds and page sizes.

Four moving functions had undercounted a histogram that first entered exactly
on an evaluation tick. `deriv`, `predict_linear`, `quantile_over_time` and
`mad_over_time` now retain its first weight across overlapping windows,
including replays. In the affected cases `stats=all` now reports 52 logical
sample units, up from 50, with the same 20 distinct units read. All 288 C
comparisons preserved output values, errors, annotations and physical work.

| One tier-zero gauge, 120 thirty-second windows | Native first / repeat | Frozen first / repeat | Streaming first / repeat | Streaming / native paired repeat |
|---|---:|---:|---:|---:|
| Count | 2.36 / 1.32 ms | 2.69 / 1.66 ms | 2.41 / 1.74 ms | 1.40× |
| Presence | 2.62 / 1.43 ms | 2.75 / 1.79 ms | 16.75 / 1.79 ms | 1.24× |

The gauge held one at every second, so native sum and latest provided exact
comparators for count and presence. A second gauge verified the bucket
boundaries. All 13,680 returned values matched. Each observed arm decoded
3,600 positions. Streaming and frozen both peaked at 712 request-pinned bytes
on repeat and released their pins. Warm query-owned memory fell by 104 bytes
for both operators, to 79,870 bytes for count and 79,874 for presence.
Two first-use streaming presence requests took 27.82 and 54.95 ms. Host I/O
pressure varied during those restores. The timing data do not establish the
cause. DBengine supplied the floats. The C provider supplied the histograms.
[Source revisions, pinned comparisons and native measurements](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-moving-typed-window-qualification.json)

#### Literal parameters on vector functions

Selectors and range functions use the same prepared arguments for `round`,
`clamp`, `clamp_min` and `clamp_max`. The inner window runs exactly once
per evaluation time. A reversed clamp drops its value and retains the child's
sample counts, annotations and errors. The focused panel exercised 252 cases
in each release profile at page sizes 1, 17 and 1,024. Streaming gained 130
cases per configuration. Each configuration matched 142 successful results,
ten execution errors and nine construction errors. Ninety cases declined
before a read. Moving `clamp_max(last_over_time(nh[3s]), 5)` reached its
histogram-valued input and declined there. All 180 C provider checks passed.
Both optimized profiles passed 1,206 unit tests with two ignored.

| Rounded sum over one tier-zero gauge | Native sum | Frozen PromQL | Streaming PromQL |
|---|---:|---:|---:|
| First request / repeat | 1.99 / 1.77 ms | 21.69 / 17.89 ms | 3.08 / 2.04 ms |
| Decoded positions | 3,600 | 179,457 | 3,600 |
| PromQL cursors opened | — | 360 | 1 |
| Warm query-owned bytes | — | 89,922 | 81,930 |

Each thirty-second bucket held thirty samples of one. Native sum and
`round(sum_over_time(ones[30s]), 0.5)` returned exactly 30 in all 6,840
comparisons. Streaming took 1.20× native latency and 0.115× frozen latency
on the median paired repeat. Both PromQL arms released all query memory and
pins. The complete reference panel held at 8,148 of 21,442 queries. The
focused cases exercise the new parameter combinations.
[Source revisions, pinned comparisons and native measurements](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-window-parameter-qualification.json)

#### Moving extrema and variance on mixed inputs

`min_over_time`, `max_over_time`, `stdvar_over_time` and `stddev_over_time`
read each metric once. The existing float fold determines the result, including
the sign of zero and the ordering of NaNs. When the first live histogram
arrives, the evaluator starts counting its weighted memberships. It retains
zero histogram payloads. A window containing only histograms contributes to
`totalQueryableSamples` and produces no point or diagnostic. A mixed window
reports that it ignored histograms, even if an outer filter removes its result.

On the public C provider the four histogram-only cases each counted 99 logical
sample units and 37 distinct units, with zero output or annotations. The
mixed case counted 111 and 42, and the two-metric grouped case counted 180
and 70. All 576 focused comparisons and 288 checks of the shared window
boundary calculation passed. The standing identity suite passed in both
builds at all three page sizes. The full panel still covers 8,148 of 21,442
queries on the private evaluator. All 177,540 previously completed records
were byte-identical across the two evaluators. Each optimized build passed
1,207 unit tests with two ignored.

| Maximum of one positive gauge over 120 thirty-second windows | Native Netdata | Frozen PromQL | Streaming PromQL |
|---|---:|---:|---:|
| First request / repeat | 2.71 / 1.68 ms | 3.33 / 2.21 ms | 3.14 / 1.90 ms |
| Decoded positions | 3,600 | 3,600 | 3,600 |
| Warm query-owned bytes | — | 79,982 | 79,878 |
| Warm request-pinned bytes | — | 8,392 | 8,392 |

All 6,840 values matched at tier zero. Across four paired restores, streaming
took 1.14× native and 0.84× frozen latency on repeat. One native first request
took 14.34 ms. Each PromQL arm opened one reader and released all query memory
and pins. Native maximum compares magnitudes, which gives the same answer on
this positive gauge. Native standard deviation uses the sample divisor, and
PromQL uses the population divisor. In the first window they returned
21.0996541 and 20.7450128 respectively, and their answers differed in all 120
windows. DBengine supplied the floats and the C provider supplied histograms.
[Source revisions, reference cases and raw measurement digests](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-moving-mixed-fold-qualification.json)

#### Moving last value on mixed inputs

`last_over_time` keeps one selected value per metric. Every window still
open at the next live sample contains that sample. The reader can therefore
release or reuse its page as soon as the operator copies the selection. It
copies and normalizes a selected histogram once, even when several output
ticks use it. Each window counts the original input weight. In the C fixture
a histogram with sum 30 produced 30 at three successive ticks, or 60 at
each tick under multiplication by two. Both queries fetched two samples,
opened one cursor, and counted 39 logical and 13 distinct sample units.

Across the two optimized profiles and three page sizes, the private evaluator
returned 456 exact matrices and 72 expected provider errors. Of those 528
outcomes, 432 previously stopped on typed input. The public C suite also
validated 24 cancellations. Each build passed 1,208 unit tests with two
ignored. The standing identity suite passed, and all 177,540 previously
completed full-panel records were byte-identical. The full panel covers
8,148 of 21,442 queries on the private evaluator.

| Latest value of one varying gauge over 120 thirty-second windows | Native Netdata | Frozen PromQL | Streaming PromQL |
|---|---:|---:|---:|
| First request / repeat | 3.21 / 2.57 ms | 3.84 / 2.70 ms | 4.72 / 3.09 ms |
| Decoded positions | 3,600 | 3,600 | 3,600 |
| Warm query-owned bytes | — | 80,008 | 79,920 |
| Warm request-pinned bytes | — | 8,392 | 8,392 |

All 6,840 values matched at tier zero. Across four paired restores,
streaming took 1.47× native and 1.17× frozen latency on first use, and
1.36× native and 1.15× frozen on repeat. Both PromQL arms acquired five
pages and released all query memory and pins. Their paired repeat CPU ratio
was 1.01×. Individual streaming-to-frozen repeat wall-time ratios ranged
from 0.86× to 1.55×. These measurements establish the observed regression
for this gauge and leave its cause open. DBengine supplied the floats and
the public C provider supplied histograms.
[Source revisions, reference cases and native latest measurements](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-moving-typed-last-qualification.json)

#### Moving first value on mixed inputs

When a sample first enters several windows, `first_over_time` keeps one
selected value for all of them. Later samples still count in each window.
The evaluator releases the selection when the last window that first saw
it closes. In the C fixture a 257-bucket histogram supplied the first value
of three successive windows. Its original sum was 30, and each multiplication
by two produced 60. The bare query counted 923 logical units and 308 distinct
units from nine fetched positions. Its owned sample weight peaked at 153.
The multiplication peaked at 293 while both histogram values were live.

A provider cursor must return strictly increasing timestamps across pages.
An equal-time float and histogram are possible inputs to the fold on an
already computed matrix with separate typed arrays. That fold follows
Prometheus and chooses the histogram on a tie.

The private evaluator returned 354 exact matrices and 36 expected storage
errors in six configurations. Of those 390 outcomes, 330 previously stopped
on typed input. The public C suite also validated 24 cancellations.
Each optimized build passed 1,209 unit tests with two ignored. All 177,540
previously completed full-panel records were byte-identical. The full panel
continues to cover 8,148 of 21,442 queries on the private evaluator.

| First value over 120 aligned thirty-second windows | Native Netdata `latest` | Frozen PromQL | Streaming PromQL |
|---|---:|---:|---:|
| First request / repeat | 2.94 / 2.19 ms | 17.62 / 15.31 ms | 2.80 / 1.81 ms |
| Decoded positions | 3,600 | 113,286 | 3,600 |
| Warm query-owned bytes | — | 84,243 | 80,134 |
| Warm request-pinned bytes | — | 712 | 712 |

Native Netdata has no first-value aggregation. The fixture used a tier-zero
gauge that changes between buckets and stays constant within each aligned
bucket. All 6,840 measured values matched. Moving the window one second
earlier made native latest and PromQL first differ in all 120 buckets.
Across the four restores, the median paired streaming-to-frozen latency was
0.18× on first use and 0.12× on repeat. Streaming opened one cursor and
decoded 30 prefix positions. Frozen opened 240 and decoded 104,788 prefix
positions. The paired repeat ratio to native ranged from 0.68× to 1.71×.
The live gauge comparison prices float execution. The C provider verifies
histogram execution.
[Source revisions, reference cases and aligned native measurements](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-moving-typed-first-qualification.json)

#### Bare moving windows with optional engine flags

The prepared evaluator admits count, presence, minimum, maximum, variance,
standard deviation, first and last at the root of a moving range query with
either start timestamps or delayed metric-name removal enabled. Their kernels
use sample values and evaluation times. First and last preserve the input
labels. The other six use the shared output-label projection. The catalog
validates names before opening a sample cursor, and these operators only keep
or remove labels. A malformed label fails during expansion. With valid labels,
a later sample failure reaches the caller. The implementation adds no state
per member or window. Operators that create labels still need their own checks.

Each of the six streaming panels reached 8,186 of 21,442 queries, up from
8,148. The 38 additions belong to the bundled upstream-tests profile. The
static estimate of 37 missed `stddev_over_time((metric[2m]))`. Twenty-nine
queries returned 112 values and nine returned an empty matrix. All 177,540
previously completed records across both evaluators matched byte for byte.
Both optimized builds passed 1,210 units. The standing output-identity cohort
gained six cases that check the labels preserved by `last_over_time`
under this profile, reaching 61 of 120 on the streaming evaluator.

The public C fixture exercised all four flag combinations. Across 1,056
executions, streaming gained 288 successful responses and reached 48 expected
provider errors. All 816 successful responses across both evaluators matched
the reference logical sample counts. The 144 streaming controls with a map,
group or offset still declined before a sample read. The existing numeric
window rule also kept its prior behavior under these options.

| Tier-zero maximum with both flags enabled | Native Netdata | Frozen PromQL | Streaming PromQL |
|---|---:|---:|---:|
| First request / repeat | 3.62 / 1.43 ms | 4.05 / 2.19 ms | 3.73 / 2.59 ms |
| Decoded positions | 3,600 | 3,600 | 3,600 |
| Warm query-owned bytes | — | 79,982 | 79,878 |
| Warm request-pinned bytes | — | 8,392 | 8,392 |

All 6,840 measured values matched. Across four restores, the median paired
repeat took 1.81× native wall time and 1.23× frozen wall time. The streaming
and frozen readers each opened one cursor and acquired five pages. First and
repeat measurements are recorded separately. This live fixture exercises
floats. The public C fixture supplies the histogram inputs.
[Signed source, profile controls and native cost](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-moving-fold-profiles-qualification.json)

#### Literal quantiles and fractions of native histogram samples

`histogram_quantile(q, vector)` and `histogram_fraction(lo, hi, vector)`
use the pointwise map pipeline when their scalar arguments are literals.
They compose with selectors, stored windows, and moving windows that can
already supply a typed result. Each call consumes a histogram and returns a
float. The frozen evaluator uses the same bucket arithmetic. A float histogram
is borrowed directly. An integer histogram is converted into query-accounted
float buckets for the call and released immediately. This per-point allocation
is recorded for the stage 3 cost review.

An invalid quantile warns once even for an empty vector. A live float without
`le` produces a warning at the vector argument and contributes no row.
Immediate name removal omits the metric from that warning and from native
NaN information. Delayed removal includes it. Warnings and infos are compared
by their full text and source position within each severity. Merging child
diagnostics before the parent preserves the outer position when the same
message occurs at both nodes. A later provider error aborts provisional output
and discards those diagnostics.

Prometheus accepts a native histogram carrying `le` and keeps that label.
It can also combine float buckets across series. Until stage 5 handles those
cases together, the private evaluator declines any roster with an `le`
label after catalog expansion and before opening a sample cursor.

Each streaming panel completed **10,855 of 21,442** queries. The gain of 2,669
includes 2,548 direct-selector cases and 121 stored-rate compositions. All
177,768 previously completed records across the twelve panels were identical.
The public C controls checked 824 executions, including nested warnings,
fixed clocks, roster eligibility and later provider errors. Both optimized
builds passed 1,211 unit tests with two ignored in each.

| 32 ticks per member | Frozen first / repeat | Streaming first / repeat | Peak query-owned bytes, frozen / streaming |
|---|---:|---:|---:|
| Quantile, 1 member | 1.174 / 0.934 ms | 0.162 / 0.035 ms | 17,736 / 8,463 |
| Quantile, 20 members | 17.402 / 16.979 ms | 0.823 / 0.692 ms | 61,891 / 18,127 |
| Fraction, 1 member | 1.307 / 1.085 ms | 0.156 / 0.038 ms | 18,318 / 8,469 |
| Fraction, 20 members | 17.344 / 17.099 ms | 0.848 / 0.713 ms | 62,473 / 18,133 |

This benchmark uses the public C provider with in-memory native histograms.
Netdata DBengine stores floats, so a native Netdata latency comparison for
these inputs is unavailable. Four paired fresh-process runs per workload
timed the first execution after compilation and 24 repeats. Across timing
and separate resource runs, all 271,488 output values matched pinned Go.
For 20 members, either function delivered 640 positions through 20 cursor
opens. Frozen delivered 53,760 through 2,580 opens. Both held at most one
cursor at once and released all query-owned bytes.
[Signed source, full-panel coverage, Go behavior and measured resource costs](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-histogram-distributions-qualification.json)

#### Absence over stored series

`absent(m)` and `absent_over_time(m[range])` publish one series with a value
of 1 at each evaluation time where every selected metric is missing. The
evaluator scans members one at a time and subtracts productive ticks from
sorted intervals of possible gaps. A long empty span takes one interval.
The number of intervals grows when the data contains separate missing runs.
A fixed `@` lookup decides presence once for the entire output grid.
Publication starts after the last required read, so a later storage error
aborts even when an earlier metric covers every tick.

Both functions infer output labels from the selector's equality matchers.
With delayed name removal, Prometheus marks the synthesized `absent_over_time`
series for metadata cleanup. Plain `absent` preserves inferred `__type__`
and `__unit__` in both profiles. The focused controls exercise both clocks,
stale markers, histogram weights and this label distinction.

Each streaming panel completed **11,191 of 21,442** queries. The 336 additions
were 84 direct selectors and 252 stored windows. All 193,782 previously
completed response records across the twelve cells were byte-identical.

On a 384-tick DBengine fixture, 20 metrics alternate between presence and
absence and share a 192-second gap. These are medians over four paired
restores. First means the first request for that case within its restore.

| Query | Frozen first / repeat | Streaming first / repeat | Frozen / streaming peak owned | Peak request pins in both |
|---|---:|---:|---:|---:|
| `absent` | 321.71 / 322.61 ms | 3.21 / 2.74 ms | 237,710 / 218,030 B | 1,934 B |
| `absent_over_time`, 3 s | 321.87 / 316.82 ms | 2.95 / 2.42 ms | 136,400 / 122,018 B | 1,224 B |

Both queries opened 20 cursors. Frozen opened 15,380 and 23,040 respectively.
Native Netdata `latest` verified all 10,240 member-by-time positions. A
client would still have to combine those series, invert presence and synthesize
the result labels to answer the PromQL query. The frozen PromQL evaluator
therefore supplies the timing comparison. The 288 checked HTTP responses
covered 63,360 output-grid ticks and 37,664 emitted samples.

The stage 3 cost review includes one shared cost for stored matrix windows.
The initial reader probe and lower-bound seek can deliver the first page
twice on the same ABI4 cursor. The public C fixture measured 88 repeated
positions across 72 cursor lifetimes. Membership counted each source point
once per applicable window. Any reduction in these deliveries must preserve
the order of errors from the initial probe and the seek.
[Signed source, Prometheus label rules, correctness checks and DBengine measurements](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-direct-absence-qualification.json)

#### Prepared selector offsets and window durations

The streaming plan takes the resolved window width and selector offset from
the same prepared request that supplies storage bounds and hints. For example,
`count_over_time(m[step()*3])` on a two-second step reads a six-second
left-open window. A fixed `@` lookup uses the outer request's step. The
reference tests also cover the requested end between two output ticks, the
order of duration errors, and offsets that resolve to a fraction of a
millisecond. A zero-width window after truncation and a nonzero offset on a
moving stored window still decline before storage opens.

Each streaming panel completed **11,418 of 21,442** queries. The 227 additions
are duration-expression cases from the optional-profile capture. All 195,798
previously completed response records matched across both evaluators, two
optimized builds and three provider page sizes. All 376 traced provider
selections matched the bounds and step and width hints from pinned Prometheus.
Both optimized builds passed 1,214 unit tests with two ignored in each.

The DBengine comparison uses a one-second gauge whose value is always one.
Native tier-zero `SUM` and PromQL `count_over_time(unit[step()])` both return
30 at each of the 120 ticks. Times are medians over four paired restores.

| Evaluator | First / repeat HTTP | First / repeat process CPU | Tier-zero positions |
|---|---:|---:|---:|
| Native Netdata | 2.88 / 2.15 ms | 3.38 / 2.78 ms | 3,600 |
| Frozen PromQL | 13.55 / 12.96 ms | 14.46 / 14.15 ms | 119,638 |
| Streaming PromQL | 3.44 / 2.15 ms | 4.30 / 2.85 ms | 3,600 |

Streaming opened one cursor and decoded 30 prefix positions. Frozen opened
240 and decoded 113,070. The literal `[30s]` control already opened one
cursor on both evaluators. Streaming peak query-owned memory fell from
179,900 to 175,684 B on first use and from 84,300 to 79,972 B on repeat.
Both evaluators peaked at 1,760 B of request pins on first use and 712 B on
repeat, and released all query-owned bytes and pins. Paired first-request
HTTP latency was 1.20× native. Repeat latencies crossed in the four pairs.

A separate offset control on a varying gauge matched all 120 values and
timestamps. Streaming delivered 238 positions and decoded 56,386 codec
prefix positions. Frozen delivered 7,022 and decoded 178 prefix positions.
This additional decoder work is in the stage 3 cost review. This control
has no offset-specific latency measurement.
[Signed source, provider-bound comparisons, exact values and Netdata measurements](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-prepared-durations-qualification.json)

#### Moving changes across floats and histograms

Moving `changes()` keeps one predecessor per active series. Each open window
records the cumulative change count and sample weight at its first sample.
Overlapping windows use a histogram as it appeared at the first tick that
admitted it. In the custom-histogram control, placing the first sample on the
2s tick produced counts of 0, 1, 1 and 0. Moving it to 1.9s produced four zeros.
The common moving-window state remains 160 B per series. Each open transition
window now uses 48 B, up from 24 B for a float-only count.

The streaming panel completed **11,449 of 21,442** queries. The 31 additions
all use the optional upstream-tests profile, including the 12 duration cases
left open in the preceding measurement. All 197,160 earlier response records
matched across both evaluators, two optimized builds and three provider page
sizes. Each optimized build passed 1,216 unit tests with two ignored. The
typed controls also exercised the public C provider with mixed series, storage
errors and cancellation. DBengine stores floats in the tested configuration.

The native comparison uses a one-second gauge whose increments are zero or
one. Its value stays level across the left edge of each of the 120 buckets.
Native incremental sum and PromQL therefore return the same change count at
each tick, with all counts from 0 to 29 represented. Moving the grid one
second broke that equivalence in 87 buckets. Times are medians over four
matched restores.

| Evaluator | First / repeat HTTP | First / repeat process CPU | Tier-zero positions |
|---|---:|---:|---:|
| Native Netdata | 2.22 / 1.50 ms | 3.00 / 2.30 ms | 3,600 |
| Frozen PromQL | 15.35 / 12.87 ms | 16.06 / 13.86 ms | 120,630 |
| Streaming PromQL | 3.00 / 2.07 ms | 3.81 / 2.93 ms | 3,600 |

Streaming used one cursor and decoded 30 prefix positions. Frozen used 240
cursors and decoded 112,188. Streaming peak query-owned memory was
175,566 B on first use and 79,854 B on repeat, 24 B above the previous
streaming implementation in both cases. Frozen used 179,750 B and 84,150 B.
Both PromQL evaluators released all query-owned bytes and request pins.
Peak request pins were 2,413 B on first use and 1,224 B on repeat.
[Signed source, exact comparisons and matched Netdata costs](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-moving-changes-qualification.json)

A separate test found an error-order difference in grouped execution. In
`sum by (job)(changes(ll[3s]))`, roster member a failed on the read after 5s
and b on the read after 3s. Prometheus and frozen returned a's error. Grouped
streaming returned b's in both builds at all three page sizes. Both aborted
with no committed output. All three returned the same error when only one
series failed. Stage 3 will address competing member errors in the common
group scheduler before cutover.

#### Completing an examined numeric window

A live sample or a stale marker exactly at an interior tick completes that
window. The one-pass numeric functions now finish it before asking the
provider for another page. The final tick is published after the reader
closes. With `deriv()` and a subsequent storage failure, the logical count
rose from 22 to the Prometheus count of 25, with 11 actual reads. A stale
marker at the tick also settles an invalid smoothing factor before the next
read. Moving the marker one millisecond earlier makes the storage error win.

Both optimized builds passed 1,216 unit tests, with two ignored. The first
release-min compilation exceeded its ten-minute limit. Its retry used the
same source and dependencies. Across the twelve panels, all 197,346 earlier
response records matched, with 11,449 of 21,442 cases covered by streaming.
The fix adds no query allocation. Netdata's physical read counter on failure
can include samples already consumed. The failed HTTP response returns the
error and omits the Prometheus statistics object.
[Signed source, error-order controls and sample accounting](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-moving-numeric-endpoint-qualification.json)

#### Moving resets across floats and histograms

The series-major reader uses the stored evaluator's reset comparison on the
two successive samples. It preserves explicit reset hints, type changes and
the optional source start timestamp. Each open window holds its ending tick,
its starting change count and its starting sample weight in 32 B. The moving
state stays at 160 B per series. If a checked comparison fails, one accounted
slot holds its error until the earliest affected window completes. A provider
fault or cancellation required before that boundary takes precedence.

Streaming completed **11,467 of 21,442** queries, including 18 new
upstream-tests cases. All 197,346 earlier response records matched. Both
optimized builds passed 1,218 unit tests with two ignored. The public C
provider passed 240 lifecycle checks and 72 additional overlap and disjoint
window checks. In the exact-interior failure, both Prometheus and streaming
reported 172 logical units and 72 reads. In the gapped failure, streaming
consumed one extra histogram of weight 13. Both failures discarded all nine
provisional points. Native histogram behavior was tested through the C
provider. The live DBengine comparison used a float gauge.

Each isolated one-second unit pulse returned to zero inside a 30-second
bucket. Every bucket started and ended at zero, so native SUM and PromQL
`resets()` returned the same count at all 120 ticks. Shifting the grid two
seconds broke the equivalence in 112 buckets. All 7,560 benchmark and
control values were checked.

| Evaluator | First / repeat HTTP | First / repeat process CPU | Tier-zero positions | Request pins first / repeat |
|---|---:|---:|---:|---:|
| Native Netdata | 2.49 / 1.25 ms | 4.05 / 2.17 ms | 3,600 | Process observer only |
| Frozen PromQL | 23.44 / 21.01 ms | 26.69 / 22.43 ms | 224,196 | 3,585 / 2,760 B |
| Streaming PromQL | 4.64 / 2.99 ms | 5.75 / 4.35 ms | 3,600 | 3,585 / 2,760 B |

The median paired repeat was 2.36× native wall time and 0.125× frozen.
Streaming opened one cursor and decoded 30 prefix positions. Frozen opened
480 and decoded 211,448. Streaming peak query-owned memory was
175,547 / 79,835 B on first use and repeat, down 16 B in each phase from
the previous streaming reader. Frozen used 179,745 / 84,145 B. All query
memory and request pins were released. The four-pair result includes a
23.26 ms streaming first request that used 8.24 ms of process CPU.
[Signed source, histogram checks and matched native costs](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-moving-resets-qualification.json)

#### Moving instantaneous rates and deltas across floats and histograms

For each series, `irate()` and `idelta()` keep the newest two live samples.
A window produces a value only when both samples lie inside it. The endpoint
calculation is shared with the stored-window evaluator, including source
start times, counter resets and histogram diagnostics. Each chronological
endpoint occupies 32 B before its histogram payload. The common per-series
moving state remains 160 B. The last occupied window can take ownership of
its result directly.

Streaming completed **11,492 of 21,442** queries. The 25 additions comprise
15 `irate()` and 10 `idelta()` cases under the upstream-tests profile.
All 197,454 previously completed response records matched. Both optimized
builds passed 1,219 unit tests with two ignored. The 52-case focused cohort
and 480 public C provider checks cover expiring predecessors, mixed types,
reset hints and start timestamps, and a tick with two annotations. An exact
final sample committed ten points. A missing final sample exposed the
provider fault and discarded nine provisional points. Both implementations
credited 182 logical sample units on that failure. Streaming consumed one
additional histogram worth 12 read units.

The live tier-zero counter produced one stored increment each second.
All 21,601 native increments and 21,600 consecutive reconstructed level
differences matched the independent generator. On this reset-free series,
native `latest` and PromQL `irate(counter[60s])` therefore returned the
same increment at all 360 ticks. A one-second range provided a single
sample per window and correctly returned an empty PromQL result. The
histogram checks exercised the public C provider.

| Evaluator | First / repeat HTTP | First / repeat process CPU | Tier-zero positions |
|---|---:|---:|---:|
| Native Netdata | 10.59 / 3.11 ms | 25.92 / 4.05 ms | 21,600 |
| Frozen PromQL | 29.31 / 8.57 ms | 29.92 / 9.11 ms | 21,601 |
| Streaming PromQL | 27.30 / 8.33 ms | 28.54 / 9.44 ms | 21,601 |

Pairing by restore before taking the median gives 2.56× native on first use
and 2.53× on repeat. Relative to frozen, streaming took 0.83× on first use
and 1.095× on repeat. The four pairs include a 41.48 ms streaming first
request. The repeat regression is in the stage 3 CPU profile. Both PromQL
arms opened one cursor, read 22 pages and decoded 781 counter-prefix
positions. Streaming owned 675,057 / 80,376 B on first use and repeat,
16 B more than the preceding streaming implementation in each phase.
Both PromQL arms held 299,489 / 3,272 B of peak request pins and
released all pins and owned bytes. The native pin counter covers the process.

[Signed source, histogram checks and native comparison](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-moving-instant-rates-qualification.json)


#### Histogram count, sum and average on moving endpoints

A stored series now uses one histogram statistics decoder for the whole
moving `irate()`, `idelta()`, `first_over_time()` or `last_over_time()`
when its immediate consumer is `histogram_count()`, `histogram_sum()` or
`histogram_avg()`. The decoder inspects the original buckets to infer
counter resets before passing the header to the window. Two samples with
count six and buckets [4, 2] then [2, 4] produced an instantaneous count
rate of six. The instantaneous count delta was zero. One initial matrix
Reset and Seek establishes the first input. The windows share that cursor
across pages, gaps and intervening floats.

The main streaming panel still completed **11,492 of 21,442** queries.
All 197,604 previously completed responses matched in both optimized
profiles and at all three page sizes. The gain appears in the focused
64-query suite. All 384 frozen executions matched pinned Prometheus.
Streaming matched 312 executions and declined 72 projected-label
collisions before reading a sample. Both builds passed 1,220 unit tests
with two ignored. The public C provider passed 360 lifecycle checks.
A required final read failure discarded eleven provisional points.
Prometheus and streaming credited 286 logical sample units. Streaming
had consumed 132 weighted units, against 121 settled by Prometheus.

With native histograms supplied by the in-memory C provider, all 404
benchmark requests returned the exact expected result. The table shows
medians for `histogram_count(irate(ll[3s]))`.

| Series | Evaluator | First / repeat wall | Peak owned bytes | Delivered positions | Cursor opens |
|---:|---|---:|---:|---:|---:|
| 1 | Frozen | 2.863 / 2.610 ms | 19,507 | 8,064 | 192 |
| 1 | Streaming | 0.189 / 0.055 ms | 11,435 | 50 | 1 |
| 20 | Frozen | 52.882 / 51.788 ms | 72,099 | 161,280 | 3,840 |
| 20 | Streaming | 1.182 / 0.989 ms | 20,075 | 1,000 | 20 |

The twenty-series test held one cursor at a time and credited 20,900
logical units on both evaluators. DBengine supplied a separate float-only
control. All six raw `irate()` requests returned 360 exact values. All six
header requests returned empty matrices, with 21,600 logical samples and
no annotations. On each first request, both evaluators read 8,572,928
process-attributed bytes and decompressed 22 extents. Both counters were
zero on repeat. For the filtered query, frozen delivered 16,652,401
tier-zero positions through 1,440 cursors. Streaming delivered 21,841
through one cursor. Peak request pins matched at 299,489 / 3,272 B on first
use and repeat. All owned bytes and pins were released. The capture initially
required identical physical positions. An independent check verified the
original twelve responses and preserved the differing work counts.
DBengine timings for this control were collected with observation enabled.

[Signed source, exact comparisons and both provider measurements](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-moving-histogram-headers-qualification.json)

#### Moving sum and average on typed samples

Each series keeps one reader. A float-only window completes on the forward
walk. A mixed window emits the Prometheus warning and omits the value. A
histogram-only window replays its members in timestamp order through the sum
or average kernel used for stored windows. The lower anchor advances as soon
as older pages cannot contribute to another histogram-only window. Twenty
overlapping windows require one temporary histogram accumulator during replay.

Streaming completed **11,542 of 21,442** queries in each reference-panel
configuration. The 50 additions were 39 averages and 11 sums in the optional
upstream profile. All 197,604 previously completed responses were byte-identical.
Both optimized builds passed 1,221 unit tests with two ignored. A timed-out
release-min compile succeeded on the same source with a longer build timeout.
The identity check for the optional moving average now reaches the overlapping
label check and declines before any samples are read. Correcting that fixture
expectation left all 1,488 results and stable observations identical.

On the public C provider, all 624 checks passed. With 20 overlapping windows
and 17 samples per page, the two evaluators credited the same 3,000 logical
units. Streaming opened one cursor and received 634 positions, including
replays. Frozen opened 176 cursors and received 6,184 positions. Streaming
workspace peaked at 4,616 B for sum and 4,960 B for average. Frozen peaked
at 9,757 B for both. Borrowed page views peaked at 3,672 B on both.

DBengine supplied a dense tier-zero float gauge. Each of the 672 output
buckets used 32 samples, for exactly representable sums and averages.
All four arms matched 118,272 values across 176 requests. Times below are
median first and repeat HTTP latency in milliseconds. Ratios were computed
within paired restores before taking their median.

| Operation | Native Netdata | Frozen PromQL | Previous streaming | Streaming | Streaming / native first and repeat | Streaming / previous first and repeat |
|---|---:|---:|---:|---:|---:|---:|
| Sum | 32.82 / 8.23 | 52.80 / 10.44 | 61.41 / 10.57 | 66.67 / 11.93 | 2.10× / 1.45× | 1.03× / 1.15× |
| Average | 9.72 / 2.69 | 41.63 / 8.72 | 27.17 / 7.50 | 37.06 / 6.44 | 3.82× / 2.38× | 1.08× / 1.12× |

The paired repeat CPU ratios against previous streaming were 1.17× for sum
and 1.10× for average. Host CPU pressure ranged from 16.4–22.7% in the
sum timing runs and 1.2–9.8% in the average runs. The matched follow-up
below measures the correction on the same float workload.

The streaming builds decoded 21,504 positions on the ordinary grid, including
the clipped-end control, and 21,505 when a successor was required. Each used
one cursor and 22 pages. First and repeat peak request pins were 299,489 B
and 3,272 B. Repeat owned memory was 79,627 B for both operations on both
builds. All requests released their owned bytes and pins. Each build expanded
22 extents on the first request and zero on repeats. First-request whole-process
disk bytes varied for sum, including in 12 additional checks with restore
order reversed. The average used 8,572,928 process read bytes on first use
and zero on repeat in both streaming builds.

[Signed source, provider checks and four-arm native comparison](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-moving-histogram-folds-qualification.json)

#### Float cost at moving-window boundaries

A sample between two evaluation ticks can enter a window. Only reaching or
passing the next tick can close one. The moving reader now tests for completion
at those boundaries. A successor that proves a gap still waits for the previous
window to finish. A stale float or histogram cannot open a window. For four
queries with 672 ticks each, rolling completion calls fell from 88,784 to
2,688. The public provider matched all 1,384 checks, including flags and
sample counts on injected failures. Each of the six streaming panels kept
11,542 of 21,442 cases, with all 197,904 previously completed records identical
across both evaluators. Both optimized builds passed 1,223 unit tests.

The Netdata comparison used the same 32-sample windows as the preceding test.
Fifty restored processes returned 1,864,128 exact values. Each engine served
five first requests and ten sets of 24 measured repeats per operation, with
three warmups per operation and restore. Times are median first HTTP latency
and median of the per-restore mean repeat latency. Ratios were paired within
restore order before taking the median.

| Operation | Native first / repeat | Streaming first / repeat | Streaming / native repeat CPU / wall | Repeat CPU vs. first histogram build | Repeat CPU vs. pre-histogram build |
|---|---:|---:|---:|---:|---:|
| Sum | 8.80 / 2.13 ms | 27.44 / 4.70 ms | 1.92× / 2.25× | 0.931× | 0.973× |
| Average | 8.88 / 2.13 ms | 24.74 / 4.73 ms | 1.88× / 2.21× | 0.928× | 0.965× |

The 97.85% paired intervals for repeat CPU against pre-histogram streaming
were 0.936–0.987× for sum and 0.943–0.996× for average. Two copies of the
same binary gave intervals of 0.922–1.189× and 0.948–1.182×. This comparison
recovers the earlier CPU regression. The size of an improvement around 3%
is less certain. First-use streaming wall was 3.19× and 2.98× native in
paired restores. Against pre-histogram streaming it was 1.09× and 1.06×.

All three streaming builds delivered 21,504 positions on one cursor and
22 pages, with 1,005 codec-prefix positions. First and repeat owned peaks
were 674,444 / 79,627 B, and request pins were 299,489 / 3,272 B. All
requests returned every owned byte and pin. The observed first/repeat process
reads were 8,572,928 / 0 B. Host CPU pressure ranged from 0.85% to 2.93%.
The stage 3 native cost comparison still includes the evaluator and output
cost on the ordinary float workload.

[Paired Netdata timings, CPU intervals and provider checks](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-moving-window-grid-cost-qualification.json)

#### Moving histogram rate, increase and delta

The series reader retains the oldest window that can still produce a
histogram result. A window with one live histogram can acquire a second
sample until its right edge is known. When source start timestamps are off,
a singleton closes without arithmetic or an annotation. A mixed window
warns and omits the row. A productive histogram window reuses the stored
rate kernel on the same handle. It observes the histogram representation
from the first evaluation tick that admitted each sample. Endpoint
subtraction precedes each counter-reset correction in timestamp order.

Pinned Prometheus emits the possible-non-counter metric-name info for rate
and increase only when the series produces a float result. The ordinary
histogram warnings have the input range's source span.
[Pinned range-call annotation](https://github.com/prometheus/prometheus/blob/5241a27fe3c6/promql/engine.go#L2445-L2462)

With source start timestamps disabled, 720 of 738 focused streaming
executions matched the pinned values or expected errors. The 18 controls
that enable source starts declined before the reader opened. Frozen matched
all 738. Each whole-panel streaming cell retained **11,542 of 21,442**
queries, and all 197,904 previously completed results were identical.
The optional profile in that panel enables source start timestamps. The
focused tests exercise the newly supported histogram rates directly.
Both optimized builds passed 1,222 unit tests with two ignored. The 564
public C checks and the standing identity cohort passed.

For a one-second native histogram in the public C provider, a five-minute
rate at 15-second steps produced 41 exact results. The 900 distinct input
positions contributed 12,300 window memberships, or 147,600 weighted
sample units. The table counts physical positions delivered by the provider,
including page tails. Each page held at most 17 samples.

| Evaluator | Cursor opens | Most cursors held at once | Positions delivered | Peak owned bytes | Peak borrowed page bytes |
|---|---:|---:|---:|---:|---:|
| Frozen | 656 | 1 | 410,144 | 15,701 | 3,672 |
| Streaming | 1 | 1 | 38,604 | 11,105 | 3,672 |

The streaming reader received 984 positions during forward progression and
resumption. Three arithmetic passes per completed counter window delivered
another 37,620 positions through 123 seeks. The in-memory provider measures
borrowed page views. DBengine stores floats. Both evaluators released all
query ownership at close.

The live Netdata comparison used a dense, reset-free tier-zero counter. In
each 33-second range the 33 reconstructed levels span 32 seconds. PromQL
extrapolation yields exactly the native average of the same 32 increments.
All four arms matched all 53,760 output values over 80 HTTP responses.

| Evaluator | First / repeat HTTP time | First / repeat CPU time |
|---|---:|---:|
| Native Netdata AVG | 24.68 / 5.73 ms | 35.66 / 6.13 ms |
| Frozen PromQL | 38.90 / 7.80 ms | 36.32 / 8.42 ms |
| Previous streaming | 42.32 / 7.70 ms | 37.94 / 7.86 ms |
| Streaming | 33.62 / 7.29 ms | 34.14 / 8.23 ms |

Within paired restores, streaming took 1.32× native on first use and
1.35× on repeat. Repeat CPU was 1.30× native and 1.027× previous streaming.
Host CPU pressure ranged from 25.5% to 34.2%. Both streaming builds decoded
21,506 positions with one cursor and acquired 22 pages. First and repeat
request peaks were 675,227 B and 80,483 B owned, with 299,489 B and 3,272 B
pinned. All returned to zero. This workload establishes native equivalence
for reset-free rate. Increase and delta have separate pinned-reference checks.

[Signed source, exact comparisons and dense rate costs](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-moving-extrapolated-histograms-qualification.json)

#### Moving rates with source start timestamps

The optional source-start profile lets a counter report a reset even when
its value rises. A single sample can produce a rate or increase if its
start falls strictly between the left boundary and the sample. With a
sample at 1.8 s and a start at 1 s, the test counter yields 2 at ticks 2 s
and 3 s. At tick 4 s, the window starts at 1 s and the result is empty.
Delta ignores the counter start. The public histogram provider exercises
the same boundary. A productive singleton takes one replay per output
tick on its existing handle. A mixed window emits its mixed-type warning.
[Pinned float reset and first-start rules](https://github.com/prometheus/prometheus/blob/5241a27fe3c6/promql/functions.go#L514-L567) ·
[Pinned histogram resets and overlap rule](https://github.com/prometheus/prometheus/blob/5241a27fe3c6/promql/functions.go#L724-L803)

The reader settles each window before accepting a later sample. One
timestamp per series records the latest overlapping pair. Its right
endpoint must be later than the window's first sample to affect the
answer. A still-open window supplies its newest end to calculate the next
opening. After a gap, the reader gets that tick from the prepared grid.
This kept the moving state at 160 B and a grouped member at 304 B.
Each occupied rolling window fell from 72 to 64 B. The allocation made on
first histogram input grew from 112 to 128 B. Float series do not pay it.

The new evaluator completed 11,830 of 21,442 captured cases. All 88
additions used the optional profile, including 44 rate, 37 increase and
seven delta cases. All 199,104 previously completed response records
matched across both evaluators, two profiles and three page sizes. The
focused reference suite passed 2,772 comparisons. The public C provider
passed 1,728 checks with at most one streaming handle and zero final
owned and pinned bytes. Both optimized suites passed 1,225 unit tests
with two ignored. The frozen nested-binary test, which then used a 128 KiB caller
stack, overflowed in unoptimized builds on both the predecessor and the
candidate. Both optimized builds passed it. It remains in the stage 7
inventory for the frozen evaluator.

Netdata supplies zero source start times. With the optional profile
enabled, six frozen and streaming HTTP requests matched all 4,032 values
across rate, increase and delta. The comparable native workload used a
dense reset-free counter. Each 33-second PromQL window covers the same
32 increments as native AVG. All 53,760 values matched in four restored
sets.

| Evaluator | First / repeat HTTP time | First / repeat CPU time |
|---|---:|---:|
| Native Netdata AVG | 13.87 / 4.18 ms | 34.65 / 5.28 ms |
| Frozen PromQL | 28.61 / 5.99 ms | 28.14 / 6.84 ms |
| Previous streaming | 29.14 / 7.63 ms | 30.21 / 8.69 ms |
| Streaming | 38.10 / 9.30 ms | 37.00 / 10.55 ms |

The paired repeat CPU and wall ratios against previous streaming were
1.24× and 1.25×. Both versions decoded 21,506 positions from 22 pages.
First and repeat owned peaks fell by 16 B to 675,211 and 80,467 B.
Request pins stayed at 299,489 and 3,272 B. A longer comparison used
32 fresh restores in eight balanced blocks, including same-binary pairs.
All 608,160 values matched. Repeat CPU was 1.04× previous streaming
before adjustment and 0.89× after adjustment for those pairs. The
adjusted 92.97% interval was 0.78–1.33×. The size of the live CPU
difference is unresolved.

In the public C fixture, the optimized release copied a 144-byte sample
view once more per input. Four dense rate requests made 86,020 extra
copies with identical provider work. Total instructions rose 7.45% in
release and 0.79% in release-min. The latter build already avoided the
extra libc copy.

[Source binding, start-time witnesses and paired resource measurements](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-moving-rate-source-starts-qualification.json)

#### Borrowing the rolling window's sample view

The page reader now lends its sample view to the window for the
duration of the callback. A histogram header projection constructs
a new view only when the header changes. The same reader and
release schedule still serve the query.

Four public C requests evaluated `rate(m_total[33s])` on 672 ticks
each. Each request admitted 21,505 samples from 22 pages. Callgrind
counted the following instructions at the exact endpoint.

| Optimized build | Before source starts | With source starts | With borrowed samples |
|---|---:|---:|---:|
| Release | 52,158,805 | 56,044,517 | 45,030,529 |
| Release-min | 106,073,397 | 106,912,953 | 86,956,137 |

Across those requests the release build made 86,020, 172,040 and zero
144-byte libc copies respectively. Release-min made zero at this site in
all three builds. Extending the request one second past its final
evaluation tick produced the same ordering. Each candidate request had
one cursor, 39,649 B of peak
owned memory and 2,424 B of workspace, the same as the source-start
build. Both optimized suites passed 1,225 unit tests with two ignored.
All 199,632 previously admitted panel records and all 3,756 focused Rust
outcomes matched. The independent public C suite matched 1,728
source-start cases and 36 cancellations.

On Netdata the same dense, reset-free counter permits an exact comparison
with native AVG over 32 increments per bucket. All 309,120 output values
matched across 460 HTTP requests. Four fresh processes per arm supplied
the timing medians.

| Evaluator | First / repeat HTTP time | First / repeat process CPU | First peak RSS |
|---|---:|---:|---:|
| Native Netdata AVG | 9.65 / 2.66 ms | 25.13 / 3.33 ms | 72.38 MiB |
| Streaming before source starts | 25.54 / 5.73 ms | 26.13 / 6.51 ms | 70.61 MiB |
| Streaming with source starts | 26.40 / 5.58 ms | 26.47 / 6.40 ms | 70.54 MiB |
| Streaming with borrowed samples | 25.49 / 5.33 ms | 26.48 / 6.03 ms | 70.63 MiB |

Paired first and repeat HTTP times were 2.77× and 2.03× native.
Repeat CPU was 1.80× native and 0.92× the preceding streaming build.
The four ratios against that build ranged from 0.85× to 1.76×. That
spread limits the precision of the live comparison. The deterministic
instruction counts close the regression. First and repeat request-owned
peaks stayed at 675,211 and 80,467 B. Distinct request pins stayed at
299,489 and 3,272 B, with zero final ownership and pins. All repeat arms
performed zero disk reads and decompressions. First requests read
8,572,928 B on streaming and 7,176,192 B on native in the observed runs.

[Signed sources, instruction counts and matched native requests](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-borrowed-window-samples-qualification.json)

#### Direct label joins and replacements

Consecutive literal `label_join` and `label_replace` calls now use the stored
selector's reader on moving, instant and fixed `@` clocks. Literal arguments
are checked from the outside inward before selector expansion. Each member's
labels are rewritten from the inside outward. Preparation hashes the original
key and the result of each call. A potential merger or an overlength field
can depend on whether a member produces a value, so either condition defers
this shape before sample reads. If both apply, the private eligibility reason
can change with the first condition encountered.

The first implementation kept every rewritten label set until publication.
On 2,048 real DBengine gauges this added 3,969,906 B to the bare selector's
peak request-owned memory on repeat. Preparation now keeps one temporary
label set and one 64-bit hash per member per call depth. It frees all hashes
before opening a reader. A productive member's labels are rebuilt once and
used for all its output ticks.

| 10,000 series, public C provider | Workspace at first read, retained / rebuilt | Peak workspace, retained / rebuilt | CPU for 10,000 output rows, retained / rebuilt |
|---|---:|---:|---:|
| Bare selector | 6.80 / 6.80 MB | 7.80 / 7.80 MB | 30.21 / 32.41 ms |
| Label join | 27.86 / 6.80 MB | 28.05 / 7.80 MB | 98.84 / 106.58 ms |
| Capture replacement | 27.50 / 6.80 MB | 27.69 / 7.80 MB | 172.44 / 276.65 ms |

At the first read the join used 880 B more than the bare selector and the
replacement used 1,012 B more. The public provider held a separate 10.88 MB. Each
member had 394 bytes of label names and values. The empty and productive
queries had the same streaming workspace peaks. Capture replacement pays
for a second regex execution only on productive members. In the oversized
empty-member controls, checking the generated field length before allocation
reduced the initial join workspace from 92.28 to 8.39 MB and replacement
from 92.28 to 33.56 MB.

Native Netdata `latest` supplied the value and timestamp comparison on
dense tier-zero gauges. The fixture separately verified the added PromQL
labels. The first matched campaign used
four fresh restores per arm for timing.

| 3,600 one-second ticks per gauge | Native latest, first / repeat | Frozen join, first / repeat | Streaming join with retained rows, first / repeat |
|---|---:|---:|---:|
| One gauge | 10.02 / 4.47 ms | 53.66 / 54.25 ms | 18.17 / 12.62 ms |
| Twenty gauges | 24.55 / 13.88 ms | 770.30 / 767.78 ms | 227.47 / 203.93 ms |

With twenty gauges the native and retained streaming responses occupied
about 923 KB and 1,665 KB respectively. First-process RSS medians were
73.75 and 69.17 MiB. The follow-up alternated both streaming revisions,
each with a bare control.
On 2,048 gauges and four ticks, repeat peak owned bytes fell from 8,885,896
to 4,920,351. The bare selector used 4,915,990 B. The paired repeat join
was 1.083× the retained version's wall time and 1.094× its CPU, or 1.030×
and 1.039× after normalizing each pair to its bare control. The cold wall
ratio was 0.874× with substantial variation. All four arms read 8,192
positions, pinned 208,301 B on first use and 2,248 B on repeat, and released
all owned and pinned bytes. On twenty gauges and 3,600 ticks the revised
join took 260.38 / 207.50 ms first / repeat, with paired repeat wall time
0.985× the retained version. This follow-up compared 6,094,592 exact values.

Direct labels added 52 vectors, 52 matrices and eight reference errors.
The streaming panel passes 11,942 of 21,442 cases in both profiles at pages
1, 17 and 1,024. The memory correction preserved all 200,304 previously
completed records across twelve cells. Both optimized suites pass 1,228
unit tests with two ignored. The 520 public C checks and 80 before-and-after
prefix and cancellation controls cover both productive and aborted output.

[Signed sources, native requests and roster memory](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-direct-labels-qualification.json)

#### Moving timestamps of first, last and extreme samples

With experimental functions enabled, `ts_of_first_over_time` keeps the
opening timestamp of each occupied window. `ts_of_last_over_time` keeps the
last live timestamp of each sample type. For dates before 1970, the pinned
function takes the maximum of those two timestamps, substituting zero for
a missing type. The timestamp of an extremum uses the same comparison as
the stored evaluator, including the last equal extremum. A timestamped
extremum uses 16 B per choice and ordinary min and max still use 8 B.
Increasing a histogram from two buckets to 256 raised the reference input
weight from 192 to 2,224 logical units on the first-timestamp control. The
streaming workspace stayed at 2,536 B at page size one.

The public C controls cover mixed types, negative times, cancellation and
a required end-of-file error. The strict streaming panel completed 11,953
of 21,442 cases, adding five first, four last and two extremum queries in
the optional profile. All 200,304 previously completed records matched in
the twelve cells. Both optimized suites passed 1,230 units with two
ignored. With only the experimental-functions flag set, bare, mapped,
stacked and grouped values and annotations also matched the pinned engine.

That flag combination also reaches the existing grouped failure-order
defect. In 24 dual-fault timestamp comparisons streaming returned member
B's 3-second error while the reference returned member A's 5-second
error. In 24 single-fault comparisons the error text agreed and the
streaming ABI reported 13 or 16 logical units against 18. Every failed
transaction discarded its provisional output. Ordinary min and last
groups reproduce both outcomes. Stage 3 owns the common group scheduling
and failure accounting before cutover.

| Twelve 1,000-second windows, first / repeat | Native min or max | Frozen timestamp | Streaming timestamp | Paired streaming / native, first / repeat |
|---|---:|---:|---:|---:|
| Maximum | 2.65 / 2.07 ms | 10.58 / 7.63 ms | 4.27 / 2.37 ms | 1.70× / 1.26× |
| Minimum | 2.38 / 2.22 ms | 8.81 / 7.20 ms | 39.62 / 2.66 ms | 15.47× / 1.31× |

Each generated gauge has a unique extreme whose stored value equals its
epoch timestamp. Native latest independently verified 26,004 stored
values. Shifting the grid by 764 seconds changed all twelve chosen
timestamps. The two matched extrema trials checked 1,476 values in 123
responses. Two first-use minimum requests took 231.01 and 73.03 ms wall
time and 10.13 and 7.27 ms CPU. The cause remains open. On the priced grid
native and streaming each visited 12,000 stored positions. Frozen visited
57,216. Streaming opened one cursor and acquired 13 pages, against 48
and 96 for frozen. On repeat, streaming held 79,930 B of query-owned
memory against 84,284 B for frozen. Both pinned 712 B on repeat and
released all query-owned bytes and pins.

[Signed timestamp source, reference comparisons and paired native requests](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-moving-timestamp-folds-qualification.json)

#### Anchored changes and resets on one stored window

An instant query or fixed `@` window scans the lookback and the requested
range on one reader. For an arithmetic window `(A,E]`, every live sample
in `(A − lookback,E]` contributes to the query statistics. The last live
sample at or before `A` supplies the predecessor for the first sample
strictly after `A`. An anchor-only window emits no result. Fixed windows
repeat the answer and logical weight on the request clock after the
single physical evaluation.

At `E=8000` ms with a two-second range and levels 100, 7 and 2 at 6000,
7000 and 8000 ms, a precise 500 µs lookback requested `[6001,8000]`.
Both functions returned 1 and counted two input units. A 1 ms lookback
included the live point at 6000. Both returned 2 and counted three units.
A separate stale marker at `A` preserved the previous live histogram as
the anchor. The ordered predecessor comparison is shared with ordinary
changes and resets. [Pinned anchor selection](https://github.com/prometheus/prometheus/blob/5241a27fe3c6/promql/functions.go#L2318-L2355)

The whole streaming panel completed 12,250 of 21,442 cases, adding all
297 captured instant and fixed anchored queries. All 200,370 previously
completed records matched. Both optimized suites passed 1,231 units with
two ignored. The 422-query focused cohort and 624 public C comparisons
include provider faults and cancellation. The supplemental live-edge test
covers 96 optimized Rust and 96 C comparisons. A checked reset-comparison
failure competing with a later storage error has a separate modeled
ordering witness. The injected storage errors themselves ran through the
public provider.

With twenty 160-bucket histograms before the edge, a productive C query
held 5,448 B of workspace and visited 39 stored positions, including 17
priming positions. Frozen visited 312. The anchor-only case held 4,208 B
and visited 37 positions against 74. The candidate kept one cursor. A
productive ordinary control used 5,448 B and read four positions. The
extra 20 widened samples count toward the anchored request and each can
replace its single stored predecessor.

| Thirty-second pulse gauge, first / repeat | Native SUM | Frozen | Streaming | Paired streaming / frozen, first / repeat |
|---|---:|---:|---:|---:|
| Anchored changes, instant | 2.12 / 1.34 ms | 3.32 / 2.07 ms | 2.75 / 1.33 ms | 0.77× / 0.68× |
| Anchored resets, instant | 2.32 / 1.43 ms | 3.41 / 1.56 ms | 2.36 / 1.37 ms | 0.67× / 0.88× |
| Anchored changes, fixed four-tick range | — | 2.11 / 1.48 ms | 2.74 / 2.08 ms | 1.22× / 1.11× |
| Anchored resets, fixed four-tick range | — | 2.59 / 1.55 ms | 2.38 / 1.49 ms | 0.96× / 1.05× |

The instant fixture has a 1 at the arithmetic left edge followed by
thirty zeros. Native SUM on those 31 positions therefore equals both
anchored counts. Shifting the grid one second earlier produces two changes
and a sum of one. Omitting the anchor produces zero on the original grid.
Repeat streaming/native ratios were 0.87× for changes and 1.01× for
resets across four matched pairs each. The four-tick comparison measures
fixed PromQL publication. The paired wall-time ratios vary substantially
at this request length.

Streaming reduced eight cursors to one, 496 delivered positions to 62 and
13,888 prefix positions to 1,736. The initial matrix probe accounts for
the second delivery of the 31-position input. Repeat query-owned memory
for instant changes fell from 82,070 B to 76,704 B. Both paths pinned
3,073 B on first use and 2,248 B on repeat, and released all owned and
pinned bytes. The paired and instrumented requests verified 436 values in
208 responses, with another 38 exact controls.

[Signed anchored source, boundary cases and native costs](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-anchored-transitions-qualification.json)

#### Anchored and smoothed rate, increase and delta on a single source clock

An instant query and a fixed `@` range query use one stored-series handle.
For arithmetic edges `A` and `E` and lookback `L`, anchored functions read
`(A − L, E]` and smoothed functions read `(A − L, E + L]`. Every live
member counts toward the logical window. A mix of floats and histograms
anywhere in that population suppresses the result and produces the
mixed-type warning. A float series needs at most two float operands
and a chronological reset sum. A histogram series uses the same open
handle for the ordered schema, interpolation and correction passes.
Both evaluators use the same boundary arithmetic. [Pinned extended rate functions](https://github.com/prometheus/prometheus/blob/5241a27fe3c6/promql/functions.go#L309-L451)

The widened membership and the first buffered seek can differ. At
`E=8000` ms and a two-second range, smoothed lookbacks of 1 ms and
1.5 ms both select `[6000,8001]`. The initial seeks are 5999 and 5998
ms, respectively. A 500 µs lookback selects `[6001,8000]` and seeks
to 5999 ms. The focused Go controls distinguish all three.

All six private streaming panels completed 13,152 of 21,442 cases, up
902, and preserved 202,152 previously completed responses across both
evaluators. Both optimized suites passed 1,232 units with two ignored.
The 522-case focused cohort produced 480 exact streaming outcomes per
cell, including 474 new admissions, and 42 pre-read declines. The six
ordinary cells and the 124-case identity cohort retained their results.

| One reset-free counter, first / repeat HTTP ms | Native | Frozen | Streaming | Paired streaming / frozen, first / repeat |
|---|---:|---:|---:|---:|
| Anchored rate, instant | 3.78 / 1.45 | 5.28 / 2.26 | 3.81 / 1.33 | 0.71× / 0.59× |
| Smoothed increase, instant | 4.13 / 1.59 | 7.09 / 3.19 | 5.23 / 1.96 | 0.67× / 0.57× |
| Anchored rate, fixed four-tick range | — | 7.03 / 3.42 | 5.15 / 1.76 | 0.73× / 0.57× |
| Smoothed increase, fixed four-tick range | — | 6.32 / 2.92 | 3.98 / 1.46 | 0.65× / 0.49× |

On the exact integer clock, 33 cumulative levels delimit 32 stored
increments. Native AVG and anchored rate both returned 2,129,281.3125.
Native SUM and smoothed increase both returned 68,137,002. A half-second
shift changed smoothed increase to 68,129,377.5. The native ratios apply
to the two equivalent instant queries. Across four crossed restores for
each, streaming/native first/repeat wall ratios were 1.06×/0.92× for
rate and 1.18×/1.16× for increase. Repeat CPU was 1.06× native for both.
The native audit includes 190 timed and observed responses with 418
checked values, 90 prerequisite controls and eight literal-offset responses.

The two instant queries reduced sixteen cursor opens to one. The initial
matrix probe contributed to 67 and 69 delivered positions, down from
1,057 and 1,089. Codec-prefix positions fell from 12,383 to 773. Warm
query-owned peaks fell from 82,485 to 77,121 B for rate and from 82,493 to
77,129 B for increase. Both PromQL arms pinned 299,416 B on first use and
3,272 B on repeat, read 299,008 physical bytes on first use and released
their final ownership.

The public in-memory provider covers native histograms. With 160 buckets
per sample and a five-minute range and lookback, ordinary, anchored and
smoothed histogram rate delivered 50, 117 and 167 positions, including
the priming page and arithmetic replays, through one handle each. Frozen
delivered 320, 740 and 940 through 16, 20 and 20 handles. Workspace peaked
at 8,696, 10,320 and 10,320 B against 12,984, 14,608 and 14,608 B.
All 540 public comparisons matched values, required errors and diagnostics.
DBengine on this fixture stores floats.

[Signed extended-rate source, cases and matched cost data](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-stored-extended-rates-qualification.json)

**Direct smoothed vector selectors.** On an instant or an invariant source
clock, one series reader examines the live samples in the lookback on
both sides of the lookup. Two neighboring floats suffice for
interpolation. A histogram calculation can revisit the same handle.
The type check covers the whole interval because a mixture can produce
a warning even when both interpolation neighbors are floats. A fixed
lookup evaluates once and publishes on the request clock.

Prometheus reports zero logical samples for a smoothed selector, including
one that returns a value at every fixed output tick. Streaming now reports
that zero in `totalQueryableSamples`. The Netdata read counter records
the actual stored inputs. Frozen reported two logical samples on the
singleton and eight on the four-tick query. This is a pre-existing
difference in the publicly reported statistics. A direct
`timestamp(selector)` uses the original sample time in Prometheus.
Wrapping a smoothed value map in `timestamp` uses its evaluation clock.
[Pinned selector and clock handling](https://github.com/prometheus/prometheus/blob/5241a27fe3c6983549fccc32f6e65917408c63cd/promql/engine.go#L1770)

Each streaming panel completed 13,286 of 21,442 cases, an increase of
134. All 207,564 previously completed response records were identical.
Each optimized build passed 1,233 unit tests with two ignored. The
focused set covered 387 queries, with 355 exact streaming outcomes and
32 preparation-time declines per configuration. An initial expectation
classified two instant queries as declines. Both reached the reference
duplicate-label error. A further 336 comparisons checked productive keys
and 144 checked cancellation. The public provider ran 2,688 comparisons
across the two signed sources. An initial label test enabled delayed
name removal only in Go. With options matched, both engines kept type
and unit labels on the immediate histogram converter and removed them
at delayed cleanup. The corrected and original captures are bound below.

| One tier-0 gauge at an exact stored time | Native latest | Frozen | Streaming |
|---|---:|---:|---:|
| HTTP wall, first / repeat (ms) | 4.20 / 1.54 | 5.09 / 2.30 | 5.67 / 2.50 |
| Process CPU, first / repeat (ms) | 4.83 / 2.51 | 5.55 / 3.63 | 7.00 / 4.15 |
| Stored positions delivered | 1 | 32 | 4 |
| Cursor opens | — | 8 | 1 |
| Owned peak, first / repeat (B) | — | 675,833 / 81,509 | 671,289 / 76,262 |
| Pinned peak, first / repeat (B) | — | 299,187 / 3,272 | 299,187 / 3,272 |

All three returned 2,131,915 at the exact stored time. Native latest
reads one point for that result. Smoothing examines two stored samples,
and matrix initialization accounts for the four delivered positions.
The halfway lookup returned the interpolated value 2,118,607. Four
crossed restore pairs gave streaming/frozen wall ratios of 1.30× on
first use and 1.16× on repeat, with CPU ratios of 1.32× and 1.31×.
Streaming/native wall ratios were 1.74× and 1.78×. One first use took
51.455 ms wall time and 8.261 ms CPU and is included. Codec-prefix
positions fell from 3,664 to 458. Final ownership and pins were zero.
The source of the remaining CPU cost is open for the stage 3 checkpoint.

[Signed smoothed-selector source, profiles and restore measurements](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-smoothed-selector-qualification.json)

**Raw extended matrices.** For `m[w] anchored` and `m[w] smoothed`,
the raw matrix reader scans one series through its widened interval.
It keeps two boundary values for the reference extension arithmetic.
After that scan succeeds, it emits the opening boundary, revisits any
strictly interior samples on the same handle, and emits the closing
boundary. Empty interiors require no second pass. A sample exactly
on either edge appears once. A submillisecond width can round to
zero and produce two endpoints with the same timestamp, as in the
reference. An admitted stale histogram creates a histogram lane and
raises the modifier error. A stale histogram exactly at the open
lower edge is excluded. Source errors during the initial scan precede
the modifier error. A provider failure during interior replay aborts
the provisional response.
[Pinned matrix acquisition](https://github.com/prometheus/prometheus/blob/5241a27fe3c6983549fccc32f6e65917408c63cd/promql/engine.go#L2891) · [Endpoint calculation](https://github.com/prometheus/prometheus/blob/5241a27fe3c6983549fccc32f6e65917408c63cd/promql/engine.go#L4946)

The logical sample count includes the synthetic endpoints and the
original interior. On a dense in-memory fixture, both extended matrices
had ten output points. The pinned engine and streaming reported ten.
Frozen reported the widened population of 21 for anchored and 34 for
smoothed. This is a second pre-existing difference in the public
`totalQueryableSamples` statistic. The corresponding streaming
physical-read counters were 21 and 34.

The six streaming panels reached 13,310 of 21,442 cases, adding 24.
All 208,368 previously completed response records were identical.
Each optimized build passed 1,234 unit tests with two ignored. All
198 focused Go cases matched in both evaluators across both builds and
three page sizes. The public provider passed 1,464 comparisons and 240
supplemental checks for replay and empty intervals. Injected replay
failures preserved the provider error and released the handle and
provisional opening point.

| Tier-0 gauge, first / repeat HTTP ms | Native latest | Frozen | Streaming | Paired streaming / native |
|---|---:|---:|---:|---:|
| Anchored | 3.615 / 1.361 | 3.842 / 1.665 | 3.436 / 1.590 | 0.97× / 1.20× |
| Smoothed | 3.193 / 1.322 | 3.486 / 1.623 | 3.470 / 1.396 | 1.15× / 1.06× |

Four crossed restore sets per modifier returned exactly the same 33
tier-0 timestamps and values as native latest on the integer grid.
This covered 114 timed and observed responses and 3,762 values.
Nineteen separate control responses covered fixed clocks and fractional
interpolation. Paired streaming/frozen repeat wall times were 0.970×
and 0.907× for anchored and smoothed. Repeat CPU ratios were 0.973×
and 0.895×. Delivered positions fell from 528 to 98 for anchored and from
544 to 101 for smoothed. Both went from eight cursors to one and from
3,152 to 592 codec-prefix positions. First-use and warm owned peaks
were 671,838 and 79,227 B for both PromQL arms. Both pinned 299,187
and 3,272 B, respectively, and released all final ownership and pins.

[Signed raw-matrix source, boundary cases and native costs](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-raw-extended-matrix-qualification.json)

### Original sample clocks on extended selectors

`anchored` vector selectors use the ordinary lookback. A direct
`timestamp` or `start_timestamp` reads the stored sample clock even on a
`smoothed` selector. The prepared storage selection still extends into
the future. When a single series has a gap between step intervals and
storage reaches beyond the last lookup, the reader delivers the interval
continuously. An exact endpoint can satisfy the clock without requesting a
successor. A lookup between samples can encounter a provider error at that
successor. True value interpolation uses the existing smoothed selector.

On signed `4b0c213d61`, six streaming panels kept 13,310 of 21,442 cases,
with 208,512 prior result records identical across the twelve cells.
This corpus had no new direct extended-clock cases. In a separate set of
322 cases per cell, streaming gained 168, matched all 296 admitted cases
and declined 26 before sample I/O. Both optimized builds passed 1,235 unit
tests with two ignored. The public provider passed 1,380 primary and 216
supplemental checks. Eight two-member fault cases across the name-removal
and clock options reproduce the existing frozen error-order discrepancy.
Both evaluators abort these queries. Streaming reports the first affected
tick across the roster, as does the pinned reference.

| DBengine workload, first / repeat HTTP ms | Native latest | Frozen | Streaming | Paired streaming / frozen |
|---|---:|---:|---:|---:|
| Anchored gauge, 120 ticks | 4.831 / 1.900 | 4.891 / 2.380 | 4.576 / 2.534 | 0.900× / 0.984× |
| Smoothed source timestamp, 24 sparse ticks | — | 4.215 / 3.135 | 2.417 / 1.532 | 0.517× / 0.457× |

The dense gauge matched native latest on every tick. Its paired
streaming/native first and repeat ratios were 0.912× and 1.290× for wall
time and 1.027× and 1.165× for CPU. It opened one cursor and delivered
120 positions, down from two and 240 in frozen. The sparse workload
returned the same 24 source timestamps on both engines. Streaming opened
one cursor and delivered 186 positions, after 49 cursors and 9,114
positions in frozen. First and repeat owned peaks fell from 177,210 and
84,298 B to 175,971 and 82,131 B. Pins matched at 3,598 and 1,224 B,
and all final ownership and pins were zero. Across four crossed restores
per workload, 95 responses supplied 7,752 values. The shared host's CPU
pressure was 26.5–28.9%. Sparse cold requests of 141.967 ms in frozen
and 94.028 ms in streaming occurred in different restores and are included.

A separate delivery observer recorded the real sample at 1700610251 s
in the widened interval. The predecessor's discontinuous reader stopped at
1700610250 s on the same bounds. The continuous scan delivered 94 real
positions and 92 stale positions, while the narrow ordinary control
retained its 24-position forward scan. Both healthy modes returned the
same visible predecessor. The observer visited 19 catalog contexts and
the stock control visited one. A warmed stock daemon reproduced this
difference when fleet-wide discovery included 18 local monitoring contexts.
Scoping the request to the fixture host gave one visit. All other selection
counters and the output matched. Pricing used stock binaries.

[Signed selector-clock source, fault controls and native costs](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-direct-extension-clock-qualification.json)

### Errors from unsupported matrix modifiers

Both evaluators use the same list of range functions allowed with
`anchored` or `smoothed`. A directly reached range call with literal scalar
arguments reports an invalid modifier after the query provider opens and the
evaluation grid is activated. Selection has been registered at that point.
The engine can return the error without expanding the selector or opening
a series cursor. Cancellation, a rejected sink begin or a provider-open
failure can still win. A scalar child with work of its own can also affect
error order and is outside this admission.

At signed source `4b41966649`, the streaming evaluator passed 13,348 of
21,442 cases in each build and page-size configuration. All 38 additions
are error results. The 208,512 previously completed records matched byte
for byte. Each optimized build passed 1,236 unit tests with two ignored.
The focused reference tests covered 200 expressions in all twelve cells.
There were also 708 public provider comparisons. A separate pinned
Prometheus control showed that evaluating a step-wise literal can exhaust
an explicit sample limit first. ABI4 exposes cancellation and deadlines.
Its options have no sample-limit field.

On real DBengine, both evaluators returned the same HTTP 422 status, error
type and message for `max_over_time` with `anchored` and `predict_linear`
with `smoothed`. Each ran on grids of one, five and 1,201 ticks. All twelve
responses used two provider calls and zero metric cursors, page reads
or pins. For the two expressions, respectively, streaming peak ownership
was 37,031 and 38,879 B, against 39,069 and 45,151 B for frozen. Each peak
was constant across the three grids. Failed responses contained no data
or Prometheus sample statistics.

[Signed modifier source, error-order checks and DBengine results](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-matrix-modifier-errors-qualification.json)

### Histogram quantile and fraction over moving windows

An ungrouped moving window can pass its result directly to
`histogram_quantile` or `histogram_fraction` with literal parameters.
The map reads the full histogram when present. A float with no `le`
label yields the pinned missing-bucket-label warning. The range kernel
still owns membership, replay, and annotations at its call span. The map
adds no sample reads. A roster carrying `le` requires classic bucket
grouping, which is tracked with the cross-series operators.

At signed source `7e760c1a37`, each streaming panel passed 13,359 of
21,442 cases. All 11 additions returned values, with 66 points per cell.
The 208,740 previously completed records matched byte for byte. Both
optimized builds passed 1,236 unit tests, with two ignored. The 326-case
focused suite gained 151 exact answers per streaming cell. Twenty-nine
cases reached a more specific guard after catalog expansion, with zero
sample reads. One existing grouped query in the default profile still
reached a guard after its first page. Stage 3 owns that group. The public
provider passed 912 checks, including 96 matched comparisons of mapped and
bare window reads.

| In-memory C provider, 32 ticks | Frozen, 1 member | Streaming, 1 member | Frozen, 20 members | Streaming, 20 members |
|---|---:|---:|---:|---:|
| Positions delivered | 15,756 | 847 | 315,120 | 16,940 |
| Cursors opened | 384 | 1 | 7,680 | 20 |
| Peak owned bytes | 22,654 | 10,579 | 89,935 | 20,019 |
| Median release CPU, ms | 3.256 | 0.182 | 63.368 | 3.863 |

Both engines used one cursor at a time. Logical membership was 1,116
units for one member and 22,320 for twenty. These histogram measurements
use a public ABI provider in memory. DBengine stores floats. Its four-tick
control returned the expected warning and zero rows in both evaluators.
Streaming read four positions through one cursor, and frozen read 34
through eight. Both reported four logical units, pinned 3,272 B, and
released all ownership. The DBengine control was untimed.

[Signed moving-window distribution results and provider measurements](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-moving-window-distributions-qualification.json)

#### Moving windows over a regex or a label-only selector

The common series reader now accepts ungrouped moving windows without a
literal metric name. The catalog supplies the matching series. The same
output-label check runs before opening a sample cursor. Grouped windows
keep their existing admission until the aggregation scheduler governs
their error order.

Source `c9728f45fe` completed 13,371 of 21,442 cases in each streaming
cell, up by 12. All 208,806 previously completed responses were
byte-identical across the two builds, three page sizes and two evaluators.
Both builds passed 1,237 units with two ignored. The 218-expression
focused suite gained 145 exact results per streaming cell. Thirty-three
cases reached the label check, including the original
`present_over_time` case at `functions.test:1939`. Each declined before
reading samples. The public provider passed 972 checks, including 72
metadata collision guards and per-series counter-name annotations.

Four crossed fresh restores per size measured four aligned one-second
ticks. Each physical metric has two exported names. The regex selects
the canonical spelling. The label-only query publishes both spellings
and can be compared directly with frozen PromQL. The scored requests
returned 993,120 values. A separate audit compared full labels and
floating-point bits for the scored responses, diagnostics and observers.

| Physical metrics | Regex frozen first / repeat, ms | Regex streaming first / repeat, ms | Label-only frozen first / repeat, ms | Label-only streaming first / repeat, ms |
|---:|---:|---:|---:|---:|
| 1 | 4.17 / 1.80 | 4.76 / 1.65 | 5.14 / 2.55 | 3.56 / 1.53 |
| 20 | 16.96 / 7.08 | 12.45 / 2.82 | 28.68 / 14.41 | 13.64 / 3.77 |
| 2,048 | 1,558.93 / 475.50 | 1,267.85 / 150.94 | 2,198.25 / 850.18 | 1,197.74 / 262.72 |

On the 2,048-metric regex the paired streaming/native HTTP ratios were
7.22× first use and 4.77× repeat. Native produced the same numeric
values at 8,192 positions. On the label-only query the paired
streaming/frozen ratios were 0.553× and 0.309×. The 4,096 returned
series used 4,096 cursor opens and 16,384 fetched positions against
32,768 and 139,264 in frozen. The first observer recorded peak owned
bytes of 7,567,143 and 15,182,370 respectively, with 208,301 pinned bytes
in each arm. The repeat streaming peak was 7,299,970 owned bytes with
2,248 pinned. Final owned and pinned bytes were zero.

An expression that removed the distinguishing names reached its
metadata guard with 6,739,624 peak owned bytes and zero sample cursors or
pins. Its HTTP time was 37.90 ms on first use and 30.29 ms on repeat.
Stage 3 will price this preflight alongside the label-rewrite checks.
The wide exact-name control also retained a cold cost from the previous
streaming source. Both streaming versions decompressed 2,048 extents on
the first observer against 20 in frozen. The paired current/frozen HTTP
ratios were 5.73× first use and 1.00× repeat. Host CPU pressure on the
wide runs ranged from 1.45% to 15.89%.

[Signed matcher, identity and DBengine measurements](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-moving-selector-rosters-qualification.json)

#### Label rewrites over stored window results

An ungrouped window can feed a chain of `label_join` and `label_replace`
calls on an instant, fixed or moving clock. Selectors and windows share
literal validation, label rewriting and hash checks. Preflight holds
one hash per series and call depth. It releases those hashes before
opening any sample cursor. Publication rewrites a productive series
once, even when it emits many ticks.

With immediate name removal, a label call over `rate` reads an empty
`__name__`. With delayed removal, each call sees the labels its child
currently holds. Writing `__name__` clears the pending removal for that
member. A missed regular expression preserves it. Pinned Prometheus
hashes the full current labels after each label call, then removes marked
labels at root cleanup. Across three clocks an outer rewrite copied the
original metric names into `m=a` and `m=b`, preserving two output rows.
The same input raised a duplicate-label error in immediate mode.
Streaming deferred the potential collision before reading samples.
A later provider failure discarded earlier rows and annotations.

Source `5567740de5` completed 13,419 of 21,442 cases in each private
cell, up by 48. All 208,878 previously completed responses were
byte-identical across the twelve cells. Both builds passed 1,238 units
with two ignored. The 248-expression focused suite had 1,368 exact
streaming results and 120 pre-read declines. The additional 36-case
nested-name suite and the public provider's 1,044 controls exercised
intermediate label identity, failed rewrites and aborts.

Four balanced DBengine restores timed an ordered join and replace over
four one-second `last_over_time` outputs per member. The native latest
query verified the input values and timestamps. The two PromQL arms
also compared the resulting labels. All 6,048 scored values matched.

| Members | Frozen first / repeat, ms | Streaming first / repeat, ms | Fetched positions, frozen / streaming | Peak owned bytes, frozen / streaming |
|---:|---:|---:|---:|---:|
| 1 | 5.69 / 3.29 | 5.12 / 2.25 | 68 / 4 | 689,093 / 678,917 |
| 20 | 35.45 / 23.64 | 19.49 / 5.70 | 1,360 / 80 | 810,715 / 767,972 |

The 20-member observer used 20 cursors against 320 in frozen. Both
pinned 299,406 B on first use and released all owned and pinned memory.
The singleton bare query initially measured 1.42× the predecessor's
repeat wall time and 1.29× its CPU. A follow-up used eight balanced
blocks, 32 fresh restores and 896 verified responses. Under 42.62–51.45%
host CPU pressure, the A/A-normalized warm CPU ratio was 0.978
(interval 0.892–1.035). The warm wall ratio was 1.139 (0.801–1.439).
The direct A/B wall ratio was 1.268. Cold normalized CPU was 1.142
(1.042–1.347), with a same-binary orientation effect. An independent
generic C provider measured 77 additional instructions per complete
bare request, or 0.095%, with identical reads and outputs. The HTTP wall
cost remains unresolved.

[Signed label semantics, provider checks and storage measurements](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-stored-window-labels-qualification.json)

#### Constant scalar parameters

Pointwise functions, range functions and scalar-vector operations use the
same prepared numeric program for a step-invariant scalar argument.
Number and duration literals retain their direct binding. Arithmetic
keeps the original argument span for diagnostics. A native histogram
quantile with an invalid argument warns even on an empty vector.
A quantile over an empty stored matrix produces an empty result without a
warning.

Source `0a8ae53bdf` added 56 cases, bringing each private cell to 13,475
of 21,442. The gains were 48 native histogram quantiles, six predictions
with a duration argument and two uses of the request's step or range as a
scalar operand. All 209,166 previously completed responses were byte-identical.
Both optimized builds passed 1,239 units with two ignored. The 458-expression
reference suite returned 2,040 exact private results and 708 pre-read
declines. On the public provider, 492 literal and expression pairs gave
identical storage work and outputs. The embedded peak-sample counter
measures actual ownership. Prometheus can allocate additional intermediate
scalar values for the same expression.

Four crossed restores compared the closed arithmetic form to a literal,
the frozen evaluator and the corresponding native operation. The tier-zero
median was 2,130,547.5 on 300 inputs. A 30-second sum followed by rounding
emitted 120 values of 30. All 8,712 scored values matched.

| Workload | Native first / repeat, ms | Frozen first / repeat, ms | Streaming first / repeat, ms | Fetched positions, frozen / streaming |
|---|---:|---:|---:|---:|
| Single median | 4.13 / 1.57 | 4.64 / 2.66 | 4.64 / 2.52 | 7,800 / 1,800 |
| Moving rounded sum | 3.08 / 2.12 | 22.50 / 20.61 | 3.81 / 2.26 | 179,457 / 3,600 |

The within-restore streaming/native first and repeat ratios were 1.18×
and 1.64× for median, and 1.29× and 1.31× for rounded sum. Both streaming
queries opened one cursor and released all request-owned and pinned bytes.
On unchanged literal queries the four HTTP restores measured 13.6% and 15.1%
more repeat CPU than the preceding streaming source. A separate generic C
provider on the same inputs measured 58 and 97 additional instructions per
request, respectively. The cause of the HTTP CPU difference remains open.

[Scalar parameter qualification and matched costs](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-constant-parameters-qualification.json)

#### Absence over computed series values

`absent` receives the points that survive its child's computation. For
example, `absent(m > 32)` emits 1 whenever every member is missing or
fails the comparison. A zero from a `bool` comparison still counts as a
present value. When a series contributes a value, the scheduler removes
that tick from the shared missing intervals. It visits the remaining
series even if those intervals become empty, so a later storage error
and the child's complete logical sample count remain observable.
A computed child gives `absent` an empty label set. A parenthesized
selector preserves its inferred equality labels.

Source `c828c61038` brought each private panel to 13,499 of 21,442 cases,
adding 24. Across both drivers, all 209,502 previously completed responses
were byte-identical. Both optimized builds passed 1,240 units with two
ignored. The 316-expression pinned suite returned 1,404 exact streaming
results and 492 pre-read declines. In each private cell 44 potential
identity conflicts reached metadata. In immediate name-removal mode,
20 corresponded to a reference duplicate error and two to a successful
result. All 22 in delayed mode corresponded to successful results. The
other 38 declines per cell were outside the child's supported plan.
On the public provider, all 1,404 controls matched their expected
outcomes, including a late read failure after an earlier child note.
Failed queries committed zero points and annotations.

The tier-zero DBengine fixture had 390 one-second output ticks and used
four crossed restores per size. Native latest independently verified the
10,240 underlying stored positions. Both PromQL evaluators returned the
same labels, annotations and 30,360 scored absence values.

| Child | Members | Missing ticks | Frozen first / repeat, ms | Streaming first / repeat, ms | Fetched positions, frozen / streaming |
|---|---:|---:|---:|---:|---:|
| `m > 32` | 1 | 376 | 28.76 / 26.05 | 3.40 / 1.72 | 233,288 / 390 |
| `rate(m[3s])` | 1 | 287 | 27.29 / 22.89 | 3.53 / 2.05 | 142,254 / 392 |
| `m > 32` | 20 | 315 | 366.75 / 361.56 | 7.82 / 4.10 | 4,200,744 / 7,800 |
| `rate(m[3s])` | 20 | 287 | 347.41 / 337.08 | 8.28 / 4.45 | 2,845,080 / 7,840 |

The 20-member filtered query used 20 storage readers against 14,080 in
frozen. The rate used 20 against 23,400. First-request owned peaks fell
from 254,068 to 219,308 B and from 267,326 to 221,146 B, respectively.
The two implementations had equal request pins and zero owned and pinned
bytes at close. The timed comparison is between the two PromQL evaluators.

[Computed absence qualification and restored storage results](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-computed-absence-qualification.json)

#### Moving window maps with optional source times and delayed name removal

An ungrouped moving window can now pass its result to a float function or
scalar operand under these options. The source-start and delayed-name
profiles use the same maps, kernels and identity checks as ordinary queries.
On the strict panel this added 17 optional-profile cases, bringing each
streaming cell to 13,516 of 21,442. All 209,646 previously completed
responses remained byte-identical across the twelve cells. Both optimized
builds passed 1,241 units with two ignored. The focused set reached 480 new
responses, and the public provider completed 1,248 checks plus 240 matched
read comparisons.

The source-start controls show where the input start changes a value. On
the last two relevant ticks, rounding a counter increase produced 8 and
12 with starts enabled, against 6 and 12 with starts disabled. A histogram
`irate * 60` changed its third count and sum from −180 to 60. A kept float
comparison preserves its value. Applying `start_timestamp` to any of these
computed outputs returned no rows. The raw selector did return its stored
start. The receipt includes 29 indexed Go outcomes with per-step counts.

The standing identity test now completes 67 of 124 streaming cases in all
six cells. The newly admitted result contains two distinct jobs and matches
the pinned Go rows at all three ticks. Its sibling with equal projected
labels declines after six metadata calls and zero sample work. The first
run already passed the distinct-jobs result. Its expected decline reason
for the same-job sibling still named the earlier structural guard. Both
runs are bound in the receipt.

Four crossed DBengine restores produced 735 and 725 on the aligned grid.
Streaming first use and repeat took 5.58 and 4.40 ms, against 10.27 and
10.80 ms with the frozen evaluator. The paired repeat ratios were 0.408×
frozen and 1.191× native. Fetched positions fell from 52,488 to 3,001 and
reader opens from 24 to one. The cold owned peak fell from 184,745 to
178,732 B. A one-second shift made native return 734 for the first point,
so the ratio uses the aligned result. A default-profile control with
identical storage work used 8.6% more warm HTTP CPU in four pairs. The
quiet stage 3 comparison includes this control. Native histograms were
priced on the public in-memory provider. DBengine stores floats.

[Moving map profile qualification and restored storage results](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-moving-map-profiles-qualification.json)

#### Fixed source timestamps and start timestamps

For a direct `timestamp(m @ T)` or `start_timestamp(m @ T)`, the lookup
uses T, the storage bounds keep the selector's original offset, and the
result rows use the request times. The evaluator selects each productive
source coordinate once. Four range ticks over 20 members produce 80
logical samples from 20 physical sample selections. With start timestamps
disabled, the start-time function still counts the lookup and omits the row.

The pinned evaluator constructs the member iterators before visiting their
lookups (engine.go:2716–2749). Construction primes each iterator by calling
Next (storage/memoized_iterator.go:48–65), and a failed initial Next can
surface later at lookup (engine.go:2796–2801). On ABI4, a later member's
open failure won over the earlier member's read failure on both evaluators.
One physical Seek control at 6501 ms illustrates the retained-page
contract. At page size one, Go and both ABI4 evaluators issued Seek and
returned the armed failure. At larger pages both ABI4 evaluators reached
the target in their current page and returned the healthy reference answer.
This accounted for 16 injected differences per evaluator.

Each streaming panel completed 13,524 of 21,442 cases, adding eight, with
209,748 previously completed responses byte-identical across the twelve
cells. Both optimized builds passed 1,243 units with two ignored. The
fixed-clock qualification covers 4,176 wire observations and 1,920 public
provider checks.

On real DBengine, a positive two-second offset selected 1700609401 and
a negative two-second offset selected 1700609403 at reference time
1700609403. Four output ticks started 17 seconds later. For twenty
members, paired first-use and repeat HTTP times were 0.832× and 0.730×
frozen for the positive offset, and 0.837× and 0.664× for the negative
offset. Fetched positions fell from 240 to 80 and reader opens from 60
to 20. Native latest independently verified the source slots. Timing
covers the two PromQL implementations.

Memory increased on the signed implementation. With 20 members and a
negative offset, the owned peak rose from 762,862 to 828,412 B on first
use and from 205,957 to 233,385 B on repeat. Pins matched and both
implementations released all query ownership. At both offsets the
provider-held peak rose by exactly 42,864 B. Each of the 19 extra handles
had 176 B of cursor state, a 32 B allocation header and 2,048 B of
reserved delivery space. The category peaks occur at different times.
The memory follow-up moves the compact delivery allocation to the first
read and removes the fixed clock's duplicate label projection.

[Fixed source clock qualification and restored storage results](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-fixed-source-clocks-qualification.json)

#### Memory held by fixed direct clocks

The private DBengine provider opens the roster's cursors before visiting a
fixed source timestamp. At first read, each extra compact cursor attaches
its 64 decoded sample slots to its existing allocation lease. A peer can
continue to use its own current page. Fixed output also obtains each
productive member's projected labels once, at publication.

Twenty series produced the same 80 values at both tested offsets. All
three PromQL arms released their owned bytes and pins. The negative-offset
case on the same restored tier-zero store gave these byte peaks.

| Peak in bytes | Frozen | Eager streaming | Streaming with allocation at first read |
|---|---:|---:|---:|
| Provider held | 89,831 | 132,695 | 93,783 |
| Owned on first request | 762,862 | 828,403 | 779,251 |
| Owned on repeat | 205,957 | 233,376 | 190,136 |
| Request pins on first request | 299,406 | 299,406 | 299,406 |
| Request pins on repeat | 3,272 | 3,272 | 3,272 |

The 38,912 B saving in the provider peak is exactly 19 arrays of 2,048 B.
The remaining 3,952 B above frozen pays for 19 open handles and their
allocation headers. The fixed query delivered 80 positions through 20
cursors. Dense and sparse moving clocks actually used their 20 private
buffers, and both streaming sources peaked at 132,695 B of provider-held
memory with identical physical reads. Third-party providers continue to
choose their own allocation policy.

On the negative offset, repeat CPU initially measured 1.252× the eager
source at 20 members. Eight additional crossed blocks gave 0.956×, or
0.951× after normalizing to an adjacent same-binary pair. At one member
the normalized ratio was 1.065× with a 92.97% interval of 1.012–1.183.
The singleton uses zero compact peers. Its CPU cost remains in the stage
3 investigation. This comparison also spans the intervening fixed-child map
change, which limits attribution to a single edit.

Both optimized builds passed 1,244 units with two ignored. All six
streaming cells retained 13,532 of 21,442 cases, all six frozen cells
passed the full panel, and 209,844 prior wire responses remained identical.
The 7,536 fixed-clock wire checks and 3,780 C executions retained their
results and failure ordering. The native peer-view assertion failed on
both predecessor codecs and passed on both after the change. Stage 7 owns
production promotion of compact sizing and allocation at first read.
[Fixed-clock memory and matched CPU measurements](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-fixed-clock-memory-qualification.json)

#### Request-clock maps over fixed selector values

A selector fixed by `@` can feed a function that still runs at each
request tick. The evaluator finds the invariant child in the prepared
expression and evaluates that child and its inner maps once. After a
child succeeds, an outer `timestamp` needs only its presence. A calendar
function with an explicit argument needs the child's float value and
silently skips a native histogram. The existing staged publisher runs any
remaining maps on the request clock.

At a source reference of 8 seconds, `timestamp(h @ 8)` repeated 8 on
all four output ticks. `timestamp(timestamp(h @ 8))` returned 12.2,
13.2, 14.2 and 15.2. Both used one source selection and counted four
logical samples. In the histogram fixture `timestamp(abs(h @ 8))` and
`minute(h @ 8)` returned empty results and no annotation. The smoothed
child reported zero logical samples as in pinned Prometheus. The public
provider separately observed 4 weighted units and 8 delivered positions
on a float bracket, and 15 units and 8 positions on a mixed bracket.
A later member's failure discarded all earlier notes and rows.

Each streaming panel completed 13,532 of 21,442 cases, an increase of
eight. All 209,796 previous responses stayed byte-identical across the
twelve cells. Both optimized builds passed 1,244 units with two ignored.
The focused fixture compared 3,360 outcomes, including 204 expected
pre-read declines, and preserved the non-timing public observations of
all 1,896 previously completed cases. The public ABI ran 1,416 checks.
With 20 productive native-histogram inputs, increasing the bucket count
from two to 160 raised peak streaming workspace from 14,776 to 14,832 B.
This bucket-width check uses the in-memory provider.

The matched DBengine range contained four ticks crossing a UTC minute.
With 20 metrics, `timestamp(abs(...))` took 14.18 ms first and 2.75 ms
on repeat, against 18.89 and 9.20 ms for frozen. The corresponding
calendar took 13.86 and 4.14 ms, against 20.48 and 9.48 ms. Fetched
positions fell from 320 to 80 for the timestamp and from 400 to 80 for
the calendar. The streaming evaluator selected each source once. Both
drivers released all owned and pinned memory. Native latest independently
checked the stored input at 69 and 1,380 positions for one and 20 members.

[Invariant-child output maps and restored storage costs](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-invariant-output-maps-qualification.json)

A bare `predict_linear` over a fixed matrix fits the same observations at
each request tick. The reference time enters the compensated sums used by
linear regression. Shifting a previous fit changes the result by up to
12 ULP on the three-sample off-grid control. The streaming evaluator
acquires one member at a time and replays its window through the existing
regression for each further productive tick. Fewer than two floats give
the same empty outcome and annotations on every tick. A failure during
replay aborts the transaction, including all provisional values and notes.

At `299e5bd7b4`, streaming completed 13,540 of 21,442 cases in each
panel, an increase of eight. All 209,844 previously completed wire
responses remained byte-identical across the twelve cells. Both profiles
passed 1,245 unit tests with two ignored. The 284 focused requests
produced 1,584 exact streaming outcomes and 120 expected pre-read
declines. The public provider ran 480 semantic and fault checks plus
24 cost checks. At 256 inputs and 32 ticks it delivered 8,209 positions
through one streaming cursor, against 18,033 through 97 frozen cursors.
Owned peaks were 9,303 and 17,993 bytes, respectively.

On restored DBengine tier-zero gauges, all 4,820 forecasts over 20
members and 241 ticks matched the pinned Prometheus values. Native
latest verified all 6,040 stored fixture positions. Streaming took
253.24 ms on first use and 216.94 ms on repeat, against 971.06 and
943.08 ms for frozen. The generic reader acquired 25 pages for a
single fit per member and 2,425 for the hour. The 4,800 replays incurred
2,400 additional acquisitions. The hour required 2,276,978 codec-prefix
positions, compared with 18,818 for one fit per member. Both drivers
decompressed 25 extents on first use and zero on repeat. This acquisition
cost qualifies fixed predictions for the existing per-member retained
reader when the five-minute window covers its complete bounds.

[Fixed-matrix prediction values, fault controls and generic replay costs](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-fixed-prediction-qualification.json)

At `4c231ed77f`, a fixed `predict_linear` over eligible tier-zero gauges
keeps the acquired compressed pages until that member's last fit. Each
request tick still feeds the same regression in chronological order with
its own reference time. External providers use their existing cursor.
Streaming completed 13,540 of 21,442 cases in each panel. All 209,892
previously completed responses and 3,408 external fixture observations
were identical. Both optimized suites passed 1,245 tests with two ignored.

On the one-hour grid, 20 series each produced 241 exact forecasts from a
fixed five-minute window. Native latest independently verified the input.
Each series retained one or two pages and released them before the next
series opened. All 4,800 replays used the original pages, with zero replay
acquisitions and lookups. Four paired restores gave the following medians.

| Reader | First / repeat HTTP ms | Repeat CPU ms | Page acquisitions | Codec-prefix positions | Warm owned / pinned B |
|---|---:|---:|---:|---:|---:|
| Frozen | 990.42 / 965.27 | 988.62 | 16,890 | 11,347,254 | 213,313 / 3,272 |
| Streaming, generic cursor | 237.19 / 218.70 | 226.56 | 2,425 | 2,276,978 | 169,377 / 3,272 |
| Streaming, retained pages | 283.25 / 261.53 | 270.15 | 25 | 2,267,569 | 169,380 / 6,544 |

Retaining the pages raised repeat CPU by 19%. In the warmed 20-member
Callgrind run the engine executed 2.744 billion instructions, up from
2.521 billion. Deadline checks increased from 80,829 to 1,507,589 because
the retained visitor polled per decoded point. The regression arithmetic
took 596 million instructions in both arms. Positioning the compressed
decoder took 504 million instructions, 18.4% of the retained total.
Those are instruction shares. The elapsed and CPU times above came from
uninstrumented requests. The signed page-boundary measurements follow below. The stage 3 replay cost register retains the
decoder-prefix measurement.
[Storage traces, matched timings and instruction attribution](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-retained-fixed-prediction-qualification.json)

At `600f5274f0`, moving sum, average and extrapolated rate windows can
feed the histogram count, sum and average functions through the existing
statistics decoder. Histogram standard deviation and variance over an
extrapolated rate use full buckets. A histogram-only opening that needs
statistics replay records its first member's forward reset hint in one
byte. A later overlapping window may inherit that hint from a predecessor
outside the window. In the pinned sum and average controls, starting
fresh at the same tick preserved the value and removed a reset-collision
info. A replay decoder restores the opening hint before inferring the
remaining headers in order.

Streaming completed 13,564 of 21,442 cases in all six cells. All 24 gains
came from optional-profile expressions. All 209,892 previously completed
responses were identical. Both optimized suites passed 1,246 tests with
two ignored. The focused set included 1,608 exact frozen answers, 1,488
exact streaming answers and 120 expected declines before sampling.
The first resource comparison found 16 extra bytes per active series on
the ordinary mixed and native-histogram path. The charge is fixed across
window counts. Float series showed no increase.

The public C provider supplied histograms for 2,760 ABI checks. At 20
series with 160 buckets, header count over a moving sum fetched 1,980
positions with one live cursor and 22,907 B peak owned. Full variance
over rate fetched 4,000 with one live cursor and 25,443 B peak owned.
DBengine stores floats. Its separate 20-gauge checks returned no rows
and 4,800 logical units on both evaluators. Header count fetched 9,003
positions through 20 readers, against frozen's 283,724 through 640.
Full variance fetched 4,800 through 20, against 149,100 through 960,
and preserved the pinned counter-name info. These storage checks were
untimed.
[Moving histogram header replay, costs and float-only storage controls](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-moving-histogram-header-replay-qualification.json)

At `4a5b6e9f96`, moving anchored `changes` and `resets` share the
ordinary transition counter and a single previous live sample. For a
pair of consecutive live samples at p and s, a tick T includes the pair
when s is in (T − width, T] and p is above T − width − lookback.
Each opening records its counter baseline when its first interior member
arrives. A stale marker between p and s preserves the pair. A window
with only an anchor contributes its full logical weight and emits no row.
The trial covers ungrouped, zero-offset, full-bucket inputs with a step at
most the window width.

Streaming completed 13,591 of 21,442 cases in each panel, adding all 27
captured queries with 210,036 prior responses identical. Both optimized
suites passed 1,248 tests with two ignored. The focused set contains
798 exact frozen responses, 774 exact streaming responses and 24 positive
offset cases declined before I/O. The 1,884 public ABI checks include
48 gapped EOF failures. Both engines reported 87 logical units and the
same terminal error. ABI4 counted 63 physical read units and Go counted
62. All failed transactions discarded every row and annotation.

On the aligned 30-second grid, native SUM and both PromQL evaluators
matched the independent pulse generator. Shifting that grid by two
seconds broke the equivalence. The paired campaign checked 302,400
values. On 20 series, frozen opened 19,200 cursors per query and streaming
opened 20. Warm pins were 2,760 B on both. Median repeat HTTP times in ms
were 4.87 native, 675.02 frozen and 27.62 streaming for changes, and
5.85, 703.49 and 20.08 for resets. CPU pressure ranged from 26.9% to
54.8%. Keep the paired streaming/native repeat ratios of 4.73× and
3.97× with the stage 3 wide-roster measurements.
[Anchored transition queries, provider faults and matched native costs](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-moving-anchored-transition-qualification.json)

At `14f2ad150d` the private DBengine retained reader checks cancellation
before visiting and after each page or visitor-limited batch. It still
validates every decoded point. The regression test failed on the preceding
source on both real codecs. Mid-page cancellation discarded the current
batch on each codec, including when the visitor stopped at capacity. The
504 generic-provider reruns matched the earlier two-driver results and
callback sequences. In the late cancellation control, streaming aborted
32 provisional points and frozen aborted before emitting a point. Both
committed zero rows and notes and released their query memory.

On 20 metrics and 241 forecast ticks, all 366,320 scored values matched.
The warm CPU comparison below uses four paired restores. Cold requests
decompressed 25 extents and warm requests decompressed zero in every arm.

| Reader | First / repeat HTTP, ms | First / repeat CPU, ms |
|---|---:|---:|
| Streaming, generic cursor | 239.06 / 221.54 | 243.64 / 225.99 |
| Streaming, prior retained reader | 284.91 / 269.06 | 289.07 / 275.40 |
| Streaming, page-boundary polls | 235.36 / 210.52 | 239.77 / 217.14 |
| Frozen | 986.96 / 946.87 | 1,008.79 / 971.41 |

The new reader acquired 25 pages and performed 4,800 replays without a
replay acquisition or lookup. One member held at most two pages, with
6,544 B pinned on repeat. Every request released its pins and owned bytes.
Visits to the deadline callback fell from 1,507,589 to 67,614. Decoder
prefix positioning still cost 504 million instructions over 2,267,569
positions. The stage 3 replay cost register retains that measurement.

The optional retained hook on the frozen moving median also uses this C
visitor. On 120 overlapping five-minute windows, all 9,120 scored values
matched. Paired warm CPU fell 24.2% and wall time fell 22.5% with the hook
enabled. The hook-disabled warm CPU ratio was 1.001. The 613 repeat rank
passes needed zero extra page acquisitions or lookups. Each request closed
its reader and released its pins.
[Codec faults, public ABI controls, stock timings and instruction counts](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-retained-window-poll-qualification.json)

At `251d0335f2`, moving anchored and smoothed `rate`, `increase` and
`delta` use the same boundary interpolation and ordered reset correction
as a fixed window. Each occupied opening accumulates its own float
correction from zero. Subtracting two cumulative floating-point sums
would lose the rounding order required by Go. The maximum simultaneous
openings is the physical width divided by the step, rounded up and capped
at the request tick count. With a whole-millisecond width W and lookback
L, anchored reads (T − W − L, T] and smoothed reads (T − W − L, T + L].
Smoothed results retain the request timestamp T. Mixed windows produce
their warning without a replay. Histogram-only windows reuse the
same-handle chronological visitor. Histograms have C reference coverage only.

The six streaming panels each completed 13,674 of 21,442 cases, adding
38 anchored and 45 smoothed queries. All 210,198 earlier wire records
were identical. Both optimized suites passed 1,250 tests with two
ignored. The standing identity cohort passed in all twelve cells.
Among 7,116 focused executions, streaming matched Go on 3,414 and
declined 144 offset or disjoint-clock requests before I/O. Frozen matched
on 3,534 with 24 previously recorded callback-only differences. The
6,588 public ABI checks included 2,826 successful streaming comparisons
with exact values, annotations and weighted counts. In 180 required EOF
failures, ABI4 counted one or two physically visited units beyond Go's
unfinished accounting. Failed responses committed zero points and notes.

The DBengine campaign checked 351,120 values at one and twenty metrics over
four paired restores. At a 32-second step the 32 covered counter increments
gave the same 56 rates per metric as native AVG. At a 15-second step the
ordinary 33-second rate and the fixture generator supplied the comparison.
These are median warm HTTP times for twenty metrics, in milliseconds.

| Step | Native AVG | Ordinary streaming rate | Anchored streaming / frozen | Smoothed streaming / frozen |
|---|---:|---:|---:|---:|
| 32 s | 5.25 | — | 16.98 / 4,206.71 | 15.78 / 4,183.10 |
| 15 s | — | 19.68 | 16.87 / 9,182.23 | 20.53 / 9,242.93 |

On the 32-second grid the paired warm wall ratios to native were 2.91×
and 3.00× for anchored and smoothed. Carry both into the stage 3 profile.
On the 15-second grid all three streaming queries opened 20 readers
and acquired 56 pages. The ordinary, anchored and smoothed scans visited
36,380, 45,562 and 45,582 tier-zero positions. The extended forms used
175,487 B peak owned on repeat, 18 B above ordinary. Pinned memory was
equal and each request released its memory. Paired warm CPU relative to
ordinary varied from 0.56× to 1.45× for anchored and 0.70× to 1.38×
for smoothed.

A separate one-metric run checked 456,057 values on the smallest
supported positive step, 1 ms. The gauge cadence was one second. On
8,001 output ticks a 5-second ordinary rate, a 4-second anchored rate
and a 4-second smoothed rate with 1-second lookback reached 5,000, 5,000
and 6,000 open windows. Repeat CPU was 33.92, 36.29 and 35.27 ms. Peak
owned memory was 659,591, 659,609 and 723,609 B, with one acquired page
and 712 B pinned for each. At 999 µs the private streaming HTTP endpoint
declined before storage. Frozen returned HTTP 422 with an integer
divide-by-zero error. Keep that frozen sub-millisecond error in the
pre-existing defect inventory.

Subsequent single-sample-page controls found a fault in moving
histogram replay on this source and earlier sources. If an interior
physical endpoint is an exact stale marker, replay to the last live
histogram can make the next forward operation seek past a required
provider Next or EOF error. On the signed sum and average reproductions,
Go and frozen aborted and private streaming could return values. Healthy
queries agreed. The shared moving replay correction at `d84ee3da6d`
restores the required provider operation.
[Moving extended rates, Go and ABI comparisons, and stock costs](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-moving-extended-rates-qualification.json)

At an exact interior physical endpoint, the moving histogram replay returns
the cursor to the point already examined by the forward scan. A following
forward read can borrow the unread suffix of that page at its next position.
It checks cancellation first. If the page ended at the boundary, the next
provider call advances normally. On a smoothed clock the endpoint includes
the future lookback. The last live member still ends the replay for final
ticks and for windows whose completion required a later sample.

Both regression units failed on `9979687fcc` and passed on the correction.
The 12 corpus cells preserved 210,696 earlier responses. Each streaming cell
completed 13,674 cases, and each optimized build passed 1,252 units with
two ignored. The 930 pinned Go requests supplied 10,332 comparisons,
including 84 corrected streaming fault outcomes. In the 11,592 public ABI
executions, 64 formerly misplaced seek errors now report the required Next
or EOF error, and 48 controls armed only on an unnecessary seek now succeed.
Subset counts belong to their respective harnesses. The shared cursor also
removes excess forward seeks in moving median and median absolute deviation.
A seek required by a later arithmetic pass can still fail through the
provider. The first candidate test accidentally rejected that seek. The
receipt preserves both geometries and the original failed expectation.
[Replay regressions, pinned results and public cursor observations](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-moving-histogram-replay-continuity-qualification.json)

At `b4bb0b6fc6`, a moving smoothed vector selector scans each series once
in roster order. For lookup time C and millisecond lookback L it examines
(C − L, C + L] and publishes at the request tick. The forward cursor visits
the gap even when adjacent lookbacks are disjoint. A series keeps one prior
float. Its first float after a center determines the interpolated result.
A histogram-only population uses the same-handle replay and interpolation
as a fixed selector. A mixed population emits the selector warning.
Direct source timestamps continue to use their raw lookup clock.

The six streaming corpus cells completed 13,688 of 21,442 requests, up
14, with 210,696 earlier responses identical. Both optimized suites passed
1,253 units with two ignored. The 621 pinned Go requests produced 6,204
wire comparisons including 12 planned scope guards and 228 physical seek
controls. The public ABI exercised 13,560 cases. With 160 histogram buckets
and 17-sample pages, one member produced nine values, read 440 weighted
units and reported zero logical units. Go reports zero logical
`totalQueryableSamples` for true selector smoothing.

The stock DBengine comparison used one-second stored gauges, a 15-second
request step, and four crossed restores for each of the one- and twenty-metric
fixtures. All 335,160 values in 266 measured or instrumented bodies matched
their references. These times are warm HTTP medians in milliseconds.

| Members and clock | Native latest | Frozen smoothed | Streaming smoothed |
|---|---:|---:|---:|
| 1, aligned | 1.22 | 130.02 | 2.44 |
| 20, aligned | 4.13 | 2,753.58 | 12.90 |
| 1, half-second phase and −100 s offset | — | 193.28 | 1.82 |
| 20, half-second phase and −100 s offset | — | 4,192.29 | 21.87 |

Native latest supplies the aligned comparator. The offset clock uses pinned
Go and independently generated values. At 20 metrics on the aligned clock,
streaming opened 20 readers, visited 44,795 positions and peaked at 167,581
owned bytes warm. Frozen opened 19,200 readers, visited 33,814,920 positions
and peaked at 200,454 owned bytes. The paired warm CPU ratio to native was
2.66×. Include this request in the stage 3 cost record. Both PromQL arms
released every pin.

The remaining 7,754 captured cases have higher-stage owners. A separate
995-request catalog and composition check found 148 stage 2 declines across
43 expressions, 129 of which returned values in Go. A further 208-request
typed check found 18 stage 2 scalar-left trims that declined after reading a
histogram. All completed responses matched. These controls keep same-clock
composition and typed diagnostics in the stage 2 inventory.
[Smoothed selector results, storage measurements and composition audit](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-moving-smoothed-selectors-qualification.json)

At `f228356a66`, selectors and ungrouped stored and moving windows share
the binder for parentheses, unary signs and pointwise calls. Unary plus
passes the input through. Unary minus reuses the established float and
native histogram negation and label projection. The regression for
`-(+last_over_time(counter_total[1s]))` declined on the predecessor.
It now preserves the negative zero bit and negates the histogram. Grouped
evaluation of a negated window, such as `sum(-rate(x[5m]))`, remains on
the stage 3 aggregation inventory.

The whole panel retained 13,688 completions per streaming cell and 21,442
per frozen cell. All 210,780 previously completed responses were identical.
Each optimized build passed 1,254 units with two ignored. The 290 focused
Go requests produced 2,976 exact responses and 504 expected declines
across two builds, three page sizes and both evaluators. Streaming newly
answered 1,158 of these comparisons. The public provider supplied another
2,640 observations, including 792 newly answered streaming requests and
480 matched unary and bare storage traces. With nine ticks and a 160-bucket
histogram, negation increased peak owned memory from 11,115 to 13,852 B.
The reader and its buffers were released on success, cancellation and
late failure.

The stock DBengine trial verified 430,920 values in 342 bodies and checked
16 additional one- and two-second window controls. Four crossed restores
used one and twenty one-second gauges with 120 output ticks. On aligned
samples, native latest returns the same members, times and values as bare,
unary plus and double minus. Single minus uses the independently negated
source values. Warm HTTP medians in milliseconds were as follows.

| Members | Native latest | Frozen + | Streaming + | Frozen − | Streaming − | Frozen −(−x) | Streaming −(−x) |
|---|---:|---:|---:|---:|---:|---:|---:|
| 1 | 3.96 | 21.88 | 4.72 | 22.54 | 4.64 | 32.69 | 4.59 |
| 20 | 2.23 | 262.98 | 10.06 | 276.23 | 10.96 | 430.71 | 11.77 |

At 20 members, the two-second streaming arms opened 20 readers, fetched
2,420 positions, acquired 22 pages and peaked at 3,272 B of warm pins.
Warm owned peaks were 167,645 B bare, 169,491 B for plus, 169,622 B
for minus and 169,649 B for double minus. All final ownership was zero.
Include the 3.41× and 4.09× paired warm CPU ratios to native for plus and
double minus in the stage 3 profile. The candidate bare workload measured
1.03× its predecessor's warm CPU at both roster sizes. At 20 members,
first-use CPU ratios ranged from 0.97× to 1.54× across four restores.
The storage traces were identical. The origin of the first-use spread
remains open.
[Unary window regressions, provider traces and timing](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-unary-window-maps-qualification.json)

At `08315c6f63`, label rewrites and value maps on a single series execute
in expression order. Each label function validates its literals before
catalog expansion. The preflight then rewrites one member at a time and
checks the current labels at each merge, at each immediate name removal
and at delayed root cleanup. A distribution reads its input's current
`le` label. A diagnostic uses the metric name visible at its own call.
The evaluator releases the hashes before opening sample readers and creates
the final label row once for each productive series on these clocks.

Across two release builds, three page sizes and both evaluators, 21,900
focused responses were compared with 1,825 pinned Go requests. Per
streaming cell, the ordered composition suite advanced from 32 to 234
of 276. Of its 42 remaining pre-read declines, 24 need classic bucket
grouping and 18 have potentially equal output labels. The 995-request
catalog advanced from 741 to 767 and the 346-request clock suite from
125 to 291. Both builds passed 1,256 units with two ignored. All 210,780
previously completed whole-panel responses were identical and the 124
identity cases passed their expected outcomes in each cell.

The public ABI supplied 2,160 executions. With 2,048 members and nine
ticks, streaming peaked at 1,176,194 B of workspace against 17,151,736 B
for frozen. On a subsequent required EOF failure, twelve C comparisons
counted 31 live reads while Go counted 29. The signed bare twin had
the same C trace, both logical totals were 48 and the sink discarded
three provisional points. This belongs with the earlier failed-read
accounting difference of 63 against 62. The HTTP error body omits statistics.

In stock DBengine, the direct rewrite, stored-window rewrite and ordered
chain returned byte-identical bodies on positive one-second gauges.
Native latest verified the underlying member, time and value. The trial
checked 1,424,696 values across 399 measured bodies plus 60 controls.
Warm HTTP medians in milliseconds were as follows.

| Members × ticks | Streaming direct | Streaming stored window | Streaming ordered | Frozen ordered |
|---|---:|---:|---:|---:|
| 1 × 120 | 1.73 | 2.00 | 1.70 | 6.65 |
| 20 × 120 | 10.21 | 12.66 | 11.64 | 101.86 |
| 2,048 × 4 | 182.42 | 184.25 | 228.20 | 590.30 |

At 2,048 members all three streaming forms read 8,192 positions with
2,048 readers. Frozen read 24,576 with 6,144 readers. The ordered form
peaked at 4,925,853 B owned on repeat, 4,362 B above direct and 682 B
above the stored window. Each peaked at 2,248 B of pins and released
them. The four paired ordered-to-direct warm CPU ratios ranged from
1.172× to 1.289×, with a median of 1.224×. Against the stored window
the paired median was 1.217×. Include the large productive roster in
the stage 3 profile. Moving direct source-clock rewrites have a separate
qualification because the sink receives the full labels on every callback.
[Ordered rewrite conformance, ownership and timing](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-ordered-label-map-chains-qualification.json)

At `c63ddc7b58`, moving direct `timestamp` and `start_timestamp`
queries can rewrite labels. Each public series callback carries a stable
member ID and the complete rewritten labels. After value filters keep
a point, the evaluator creates one accounted label row and releases it
before visiting the next member. Fixed clocks still stage productive
members for publication.

Both optimized builds passed 1,257 units with two ignored. The whole
panel retained 13,688 streaming and 21,442 frozen completions per cell,
with all 210,780 earlier responses unchanged. Across 21,900 focused
comparisons the clock cohort advanced from 291 to 330 of 346 per
streaming cell. The 39 additions were productive. The 16 outstanding
fixed computed-start cases need the computed child's clock. All 522 bare
or numeric-only clock comparisons retained the same results, charged
work, physical reads and memory.

The public provider supplied 3,756 executions. All 7,656 successful
callbacks per evaluator carried the expected label bytes and ID. Streaming
also supplied 120 checked provisional callbacks on failed requests. No
failed transaction committed rows or notes. All 690 bare/rewrite pairs
kept their physical callback trace. At a cancellation on the second
tick, Go reported four logical and four actual units. The public ABI
reported two and two on streaming, and two and three on frozen. Each
arm's signed bare twin already reported those same counts. With 2,048
members, nine productive ticks and 4,400 input label bytes per member,
peak workspace was 2,755,304 B for streaming and 41,834,648 B for frozen.
Eight additional fully filtered ticks added zero label work or cumulative
workspace on all three roster sizes.

The stock DBengine campaign verified 1,088,472 values across 110 fresh
restores. Native latest independently checked 10,712 source values at
integer seconds. Go verified the raw and computed timestamps, labels
and filters on the half-second request grid. Warm HTTP medians for the
short join were as follows.

| Members × ticks | Streaming ms | Frozen ms | Paired streaming/frozen wall |
|---|---:|---:|---:|
| 1 × 120 | 3.04 | 5.14 | 0.597× |
| 20 × 120 | 32.66 | 65.54 | 0.492× |
| 2,048 × 4 | 279.29 | 399.02 | 0.689× |

At 20 members, the 2,163-byte join cost 1.575× the short join's warm CPU.
The short join itself used twice the paired warm CPU of bare. At 2,048
members, extending the labels raised peak workspace by 13,594 B and
cumulative workspace allocation from 60,853,016 to 155,985,184 B.
The short join fetched 8,192 positions with 2,048 readers, against
24,576 and 6,144 on frozen. Streaming held 4,603,904 B of warm pins
on the tick-major clock, the same as the prior bare request. Frozen
held 2,248 B. Warm owned peaks were 14,034,884 B on streaming and
12,219,818 B on frozen. All readers and pins were released. Carry both
the large-roster pin cost and the measured rewrite CPU into stage 3.
[Moving source-clock callback, storage and cost evidence](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-moving-source-clock-labels-qualification.json)

At signed source `16a458f2b6`, ungrouped moving windows accept
compositions of histogram conversions, distributions, arithmetic and
pointwise maps. The selector’s prepared decode mode applies to the whole
expression. In the native histogram control,
`histogram_count(-last_over_time(h[4s]))` gave −20, −23, −27 and −30.
Scaling the histogram by two before `histogram_sum` gave 40, 46, 54
and 60. Both used headers and counted 209 logical units and 77 read
units. The corresponding full-bucket variance used 228 and 84. On
anchored and smoothed header-rate controls, wrapping the converter in
unary plus or absolute value preserved the source trace and the
per-tick weights.

Both optimized profiles passed 1,257 unit tests, with two ignored.
Streaming completed 13,688 of 21,442 in each whole-suite cell, and all
210,780 previously completed records matched. The standing identity
cohort passed in all 12 cells. Of 2,712 focused wire observations,
2,592 matched pinned Go, 96 declined before sample reads and 24
reproduced frozen’s existing error-order difference when malformed
histogram variance first coincides with duplicate output labels. On
that tick Go reports the malformed histogram, frozen reports the
duplicate, and streaming detects potential duplicate keys before
reading. Each streaming cell newly answered 119 cases, including 11
execution errors. The 1,902 retained outcomes preserved their
non-timing fields.

The public C qualification covered 4,208 executions, including 732
paired expressions with identical physical input. Among 996 newly
handled executions, 828 succeeded, 108 reached provider errors, 48
reached cancellation and 12 reported malformed input. On a required
EOF, 54 anchored and 54 smoothed cases retain 22 and 11 additional
ABI read units respectively. Another 60 late-member cases retain
12 additional read units. The corresponding bare controls have the
same counts, logical units match Go and the failed output is discarded.

| 20 series, 160 buckets | Positions | Read units | Seek / Next | Peak owned, streaming / frozen |
|---|---:|---:|---:|---:|
| Header conversion stack | 520 | 2,860 | 20 / 40 | 20,049 / 73,425 B |
| Full-bucket stack | 6,320 | 23,660 | 720 / 740 | 24,216 / 99,608 B |

Each stack used one live cursor, fetched the same inputs as its
single-map control and added 37 B of peak ownership at both roster
sizes. On real DBengine storage the 32 untimed HTTP comparisons
checked output, annotations and releases over one and 20 float series.
Native latest verified all 294 underlying gauge values. At 20 series
and 12 ticks, three float-producing controls returned 240 exact values
each. Count and variance over floats returned no rows. The distribution
controls emitted the missing-`le` warning at column 24. Streaming
count and variance both charged 720 logical and 280 read samples.
Count delivered 560 positions and decoded 20,298 codec-prefix positions
through the existing Reset/Seek priming path. Variance delivered 280
and decoded 10,149. Both opened 20 readers, acquired 20 pages and
released all pins. [Typed moving map stack qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-moving-window-map-stacks-qualification.json)

At signed source `8509aa230d`, `timestamp` of a completed vector
returns the evaluation time at each productive tick. A direct selector
keeps its original source timestamp. A computed `start_timestamp`
evaluates its child, preserves its diagnostics and storage failures,
and drops the point. For a fixed child the selectors and stored windows
share the same staged publisher. It applies the invariant maps and
filters once, then stores a presence token when the next map needs only
the evaluation time. For a fixed two-sample window, one, three and 120
request ticks charged 2, 6 and 240 logical memberships and read two
source samples in every case.

The regression declined on the signed predecessor. Both optimized
builds passed 1,258 unit tests with two ignored. All 210,780 previously
completed records were identical, each streaming cell answered
13,688 of 21,442 and the 124-request identity cohort passed in all
12 cells. The directed set compared 20,280 executions. Streaming
matched Go on 1,537 of 1,690 per cell, gaining 153 productive results,
252 empty results and 72 exact errors. Frozen matched all 1,690.
The remaining 69 planner and 84 metadata guards fetched no samples.
The 34 queries newly reaching a metadata guard all had potentially
overlapping outputs.

Across 6,096 public C executions, the 1,182 newly handled observations
comprised 990 successes, 96 kernel errors, 72 provider errors and
24 cancellations. A separate 828-report counter comparison matched
Go’s logical and actual counts on all completed streaming controls.
On the 20-member fixed histogram fixture, staging a timestamp used
13,688 B of workspace at first output with either two or 160 buckets.
Staging the full child used 22,040 and 47,000 B respectively. Computed
start emitted no chunks. On moving smoothed inputs and the half-second
grid, complementary filters published just the middle tick or the two
edge ticks. Both took one reader, 20 logical units and eight read units.

The existing callback-granularity differences on injected failures can
also be observed through the new wrappers. With cancellation at the
first member’s Next, Go credited 21 logical and nine read units, frozen
credited 0/0 and streaming 0/3. At the second member’s required EOF
the respective counts were 37/17, 37/74 and 37/18. The failed bare
child and both wrappers followed the same source trace on each
evaluator and committed no rows or notes. The separate public counter
panel also reproduced frozen’s higher physical reads on 64 of its
69 healthy or error controls in every configuration.

The stock campaign checked 430,920 values in 342 timed and observed
HTTP bodies from 90 fresh restores. Native latest independently
checked 2,541 stored values. Go supplied the timestamp oracle at
half-second offsets. The table gives 20 members at 120 request ticks.

| Query | Streaming first / warm ms | Frozen first / warm ms | Positions, streaming / frozen | Peak warm ownership, streaming / frozen |
|---|---:|---:|---:|---:|
| Timestamp of fixed last | 22.38 / 11.02 | 89.70 / 75.60 | 80 / 240 | 164,723 / 242,708 B |
| Timestamp of fixed absolute value | 25.02 / 10.46 | 84.52 / 68.44 | 20 / 80 | 166,716 / 229,141 B |
| Timestamp of moving last | 21.92 / 12.28 | 253.74 / 218.90 | 2,420 / 430,290 | 169,683 / 244,045 B |

All six arms released their 3,272 B of warm pins. A separate 24-restore
control held the physical lookup fixed while changing the grid from
one to 120 ticks. Warm streaming workspace held at 26,264 B for
fixed last and 25,208 B for fixed absolute value. Actual reads held at
40 and 20. The moving window read 40 and 2,420 respectively. The
unchanged bare fixed-last control used 1.087× the predecessor’s warm
CPU at 20 members, with four ratios from 0.984 to 1.596. CPU pressure
during the 20-member run ranged from 1.33% to 39.01%. Carry that
unattributed spread into the stage 3 quiet-host rerun.
[Computed vector clock semantics and costs](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-computed-vector-clocks-qualification.json)

A fixed `predict_linear` query refits its stored matrix at each
request tick. At signed source `af02e9dd07`, each fit reaches the
same map evaluator as other window values. An output series keeps
one ID from its first surviving point. Absence records only ticks
that survive the filter. With two forecasts crossing in opposite
directions, a threshold kept the first member at 8 s and the second
at 10 s. Absence returned one point at 9 s. A third member's ignored
histogram info survived even though its forecast never passed the
filter. A later source failure discarded the earlier member's one
provisional point and committed no rows or notes. Its nine logical
and three actual units matched Go.

The predecessor declined the regression. Both release builds passed
1,258 unit tests with two ignored. All 210,780 previously completed
records were identical, with 13,688 of 21,442 answered per streaming
cell and 124 identity cases checked in each of twelve cells.
The directed comparison used 230 Go requests and exercised 227 of
them on each optimized configuration. Streaming matched 181 per
cell, up from 22, and frozen matched all 227. The seven original
clock wrappers now pass all 42 streaming configurations. The generic
fixture used a flag adapter for delayed removal without source
timestamps. The public C controls exercised those options directly.
The 46 pre-read guards per streaming cell include four dynamic
horizons, four classic-bucket cases and 38 potentially equal label
sets. Of the 38, Go reported 22 errors and completed 16. Go can
merge equal output labels with disjoint times under delayed cleanup.
An immediate identity check inside the predictor can fail before an
outer filter has the opportunity to separate the series.

The public C qualification ran 3,648 executions per source. It
matched 1,146 annotation byte ranges across 1,284 healthy streaming
responses. All 120 modeled series failures agreed with Go on their
error and both counters. On the 120-tick label control, the three
productive members produced 235 points and three output rewrites.
The all-filtered control performed zero output rewrites. A first
observer expectation attributed one-tick publication to the most
recently opened reader. All readers have already closed when staged
one-tick output publishes. The corrected observation counts its
rewrites at publication. With twenty 512-byte source labels copied
by the rewrite, streaming used 19,460 B of workspace against
78,527 B frozen. Raising all twenty labels from 2 B to 512 B added
1,020 B of peak streaming workspace.

On stock DBengine, 224,675 forecast values matched the reference
in 380 timed and observed bodies across 100 fresh restores. Native
latest checked the stored inputs. The following measurements apply
the same threshold to each evaluator. Times are medians in ms.

| Members | Request ticks | Passing points | Streaming first / warm wall | Frozen first / warm wall | Streaming first / warm CPU | Frozen first / warm CPU |
|---:|---:|---:|---:|---:|---:|---:|
| 1 | 1 | 1 | 6.14 / 2.89 | 5.36 / 2.07 | 7.32 / 4.82 | 5.82 / 3.01 |
| 1 | 120 | 60 | 12.22 / 8.34 | 68.26 / 51.03 | 13.72 / 9.32 | 69.40 / 52.77 |
| 20 | 1 | 17 | 20.92 / 6.93 | 22.71 / 11.25 | 21.93 / 8.31 | 23.01 / 12.10 |
| 20 | 120 | 2,023 | 153.18 / 101.66 | 1,048.26 / 1,019.57 | 157.85 / 104.55 | 1,074.03 / 1,041.83 |

At twenty members and 120 ticks the filtered and bare streaming
forecasts delivered 720,000 positions, read 6,000 source samples
and acquired 25 pages, all on the initial visits. Replay made zero
page acquisitions or lookups. The filter returned 2,023 of the 2,400
bare points, used 0.988× bare warm CPU in paired runs and added
3,870 B of peak warm ownership. Both pinned 6,544 B warm and
released all query-owned bytes and pins. The singleton instant filter
had the same 368 delivered positions, 300 reads and 49 callbacks as
bare. Across four restores its warm CPU was 2.063× bare, with ratios
from 0.892 to 2.361, and 1.260× frozen, with ratios from 0.796 to
1.942. Keep this singleton comparison in the stage 3 setup profile.
[Mapped fixed prediction semantics and costs](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-mapped-fixed-prediction-qualification.json)

#### Sparse rolling-window openings

At signed source `db3d80425c`, `WindowSchedule::open_for_sample` aligns
its next grid coordinate across an empty gap in one step. It polls at the
jump and at each occupied opening, without changing membership width,
exhaustion or clipped-grid behavior. The focused predecessor regression
performed 1,432 polls at one sample; the qualified schedule performs only
the gap and occupied-window polls.

A direct pinned-Go execution of bare `last_over_time(ll[1ms])` covered
1,000,000,001 request ticks and returned three exact points in 50.04
seconds of user CPU. Both optimized streaming fixtures returned the same
three points with three fetched positions and reported 0.00 seconds of
user CPU at centisecond resolution. The public C ABI repeated eighteen
sparse cases. In release-min, the giant bare and trimmed requests fell
from 6.73 and 6.67 seconds to 0.00 at the same resolution. Their fourteen
logical and read units, three delivered positions, annotations and work
were unchanged. Bare and trimmed workspace peaks stayed at 3,856 and
4,904 B; owned peaks stayed at 8,852 and 10,689 B. All resources were
released.

Twenty-five directed wire cases ran in both profiles at pages 1, 17 and
1,024, for 150 exact candidate executions. They include a three-millisecond
window, narrow and wide `absent_over_time`, a clipped end and dense 65- and
1,025-tick negative controls. The dense controls returned 4,360 reference
points across the two profiles. The complete chain also passed 576 query
executions and 5,586 points. Its fixture now preserves the observed
page-size distinction in two grouped subqueries: 14/8 fetched positions at
page 1 and 16/10 on wider pages. Both the engine source and its predecessor
had those counts; only the fixture's single expectation was stale.

Both optimized unit ledgers passed 1,260 tests with two ignored. All six
streaming cells completed 13,688 of 21,442 cases with no semantic or bit
differences. All 210,780 previously completed records were identical and
frozen retained all 21,442 cases. Native C/C++ embedding passed both
profiles, caller ASan/UBSan and the abort-build rejection.

The identical C caller's fixed code/data/BSS costs are below. The immediate
baseline is `6014076f83`; cumulative attribution starts at `af02e9dd07`.
These linked bytes are separate from unchanged per-query memory.

| Profile | Immediate code / data / BSS | Cumulative code / data / BSS |
|---|---:|---:|
| release | +20,494 / -64 / 0 B | -17,372 / -328 / 0 B |
| release-min | +2,632 / +24 / 0 B | +5,072 / +64 / 0 B |

[Sparse grid correctness, ABI and cost qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-sparse-grid-qualification.json)

#### Source-free scalar operands

At signed source `d4b8fa1d1d`, scalar operands reuse the existing prepared
scalar program at their owning request tick. The admitted subtree contains
literals, `time()`, unary negation and total arithmetic or comparison.
`MapEffects` owns AST-sized operand programs and clears each evaluation
stack. Moving numeric kernels refresh prediction and quantile parameters at
each opening; fixed windows refresh them before replay. No grid-sized scalar
table or cross-member scalar-value cache is retained. A mapped subquery keeps
its prepared inner grid rather than substituting the outer request grid.

Invariant modulo, power and `atan2` deliberately use the existing one-time,
error-free parameter path. Twelve pinned requests cover signed zero, NaN and
large-magnitude results; all 72 optimized/page executions are bit-identical
to Go. Conversion, calendar/`FloatFunction` scalar subtrees, `min_of`,
`max_of`, trim, source-reading expressions and runtime-failing smoothing stay
unsupported. Moving offset and the three directed `sum_over_time`
modifier/subquery forms also decline before source reads. Moving prediction,
fixed `@ 100`, `@ start()` and `@ end()` match Go.

Four focused regressions cover the request tick, distinct empty-roster
warnings, the inner subquery clock and pre-I/O rejection of effectful scalar
subtrees. The last is a negative control, not a fail-before defect. The inner
clock witness originally returned three outer-clock warnings instead of
eight; independent review reproduced it and the focused re-review found no
remaining correctness or ownership blocker. Both optimized unit ledgers
passed 1,264 tests with two ignored.

The final 146-request differential completed 135 cases and intentionally
declined eleven in each optimized/page arm: 810 exact completed comparisons
and 66 expected open outcomes. Fourteen extra rank/modifier requests produced
ten exact completions and four intentional opens. The 167-case public C ABI
campaign made 1,998 executions with zero issues. Each streaming arm completed
152 cases and declined fifteen controls. Moving dynamic quantile/fraction
keep 36 logical units but read their two native histograms once: 24 weighted
read units instead of Go's 36. This physical saving is recorded separately
from logical statistics.

Full ABI4 annotations retain 1, 3, 11 or 24 distinct native and ranked
warnings. Their result memory grows with distinct annotations; repeated
alternating values deduplicate. Valid empty grids at one and 100,000 ticks
both peak at 8,583 B owned and 3,360 B workspace in every streaming arm.
Work still scales with evaluated ticks. An isolated DBengine Agent matched
the first ten HTTP warnings to full ABI4 output on both native and ranked
paths and appended `1 more warning annotations omitted`. Native warning-only
requests made the same four query/selection lifecycle calls as frozen, with
zero cursors, readers, fetched samples or read samples. Every HTTP query
released its owned bytes and pins.

All twelve whole-panel cells retained every previous result. Streaming stayed
at 13,688 of 21,442 and frozen at full coverage; all 210,780 previous records
were identical. The new directed forms are outside that pinned corpus, so
this is zero loss rather than a claimed whole-panel coverage gain. The chain
passed 576 executions and 5,586 points. Native C/C++ embedding, caller
ASan/UBSan and abort-build rejection passed both profiles.

The identical C caller's fixed code/data/BSS costs follow. The immediate
baseline is signed engine `db3d80425c`; cumulative attribution starts at
`af02e9dd07`. These linked bytes are separate from query workspace and
annotation-owned result memory.

| Profile | Immediate code / data / BSS | Cumulative code / data / BSS |
|---|---:|---:|
| release | +31,796 / +200 / 0 B | +14,232 / -128 / 0 B |
| release-min | +19,324 / +440 / 0 B | +24,204 / +504 / 0 B |

[Scalar operand correctness, ABI, HTTP and cost qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/streaming-scalar-operands-qualification.json)


The private grouped evaluator can still decline after reading a histogram in
sum, average, rate, increase, delta, resets, irate and idelta. A group can require a histogram from first or last in its pending
output. A trim with a scalar on the left of a typed first, last, instantaneous
rate or instantaneous delta can require a diagnostic chosen across
contributors at each tick.
Each case needs typed execution or a preparation-time eligibility check
before cutover.

Exposing the two anchors to external providers requires a compatible extension or a versioned
interface. The migration ends with the retirement of the general and forward evaluation drivers.
[Current storage interface](../../src/storage.rs) · [Public provider contract](../../include/netdata-promql.h)

#### Query initialization

The target evaluator prepares the whole query once. Requirements flow backward from the requested output times.
Samples then flow forward through the prepared readers and operators.

1. **Collect each operator's requirements.** For each input, the operator specifies the evaluation times,
   the window it needs and when it can release older samples. The planner composes those requirements through
   nested operators. Each subquery keeps its own step alignment. Lookback, offsets and `@` apply at their
   own sites.
   A subtree fixed across evaluations can run once when all its dependencies are invariant. The consumer
   declares whether it folds input as it arrives or needs to revisit a window. It also declares its fixed
   state per instance, series or active window and which buffers can grow with the data.
   The same declaration works for a stored input and for a computed one.
2. **Share DBengine preparation.** Resolve equivalent selector matches once within their metadata scope. For
   each matched physical metric, prepare its compatible tier spans once and create the requested reader handles
   from that setup. For the same metric, tier and sample interpretation, plan one forward pass over the
   required sample positions across all uses. Each use retains its series identity, window and
   independent anchors. In the three-Monday example, each matched metric is resolved once and has three
   separate one-hour spans at the first evaluation.
   The planner preserves the gaps between weeks. The prepared roster lets DBengine batch reads across metrics
   covering the same period. Only readers doing work or retaining a live interval need page references.
3. **Assign RAM slots in bulk.** Once the selected series and evaluation grids are known, allocate reader
   descriptors, fixed operator state and known-size computed-series buffers together in typed arrays owned by
   the query. Give each active instance its own slots. Size the reservation from the state that can be live
   together. For variable-size state, record a bound where one is known and acquire additional blocks as values
   arrive. Advancing `keep_from` or finishing a window makes its slots available for reuse. Capacity stays
   charged for as long as the query owns the block.

For example, initialization knows the five-minute input window of `rate(m[5m])`. The current rate calculation
records downward counter transitions for reset correction. Two series with the same cadence and time span can
have different numbers of resets, so the exact bytes for those records become known during the scan.
Rate window implementation: `src/forward_range.rs`, removed with the legacy evaluators.

#### Scheduling and memory

The evaluator schedules work in blocks of output times. A chain such as `abs(rate(m[5m]))` can process a
batch for one series as soon as it arrives. A cross-series operation such as `sum by (job)` accumulates
the contributions for each group in the current block. It can finish a tick when every possible contributor
has progressed through that time, even if some produced no sample. A join or a ranking may need all matching
candidates at that tick. Choose the block size and the active series from their combined live state and the
opportunity to read a shared extent once. Logical readers and unfinished calculations survive a block boundary.
An inactive reader's descriptor still occupies memory. Report those bytes separately from active fold state.

A forward fold can release raw input as soon as its state incorporates it. A paused reader keeps its cursor
position and any counter reconstruction state. If a batch stops mid-page, the provider can keep the page or
acquire it again for the unread suffix. A consumer that needs replay can revisit its whole live interval until
it releases it. Processing one such series to completion before opening the next can reduce the provider's
working set when the downstream operation permits it.
Skipping directly to a disjoint span is a separate operation from trimming. A counter can skip only when its
starting level can be reconstructed correctly at the new position. [DBengine window reader](../../../../database/engine/demand.h)

The plan preserves source and evaluation timestamps, sample types, staleness and gaps. It also preserves the
observable reduction order, labels, warnings and errors. For example, `timestamp(m)` can return 93 at
evaluation time 100, while `timestamp(abs(m))` returns 100. A `count_values` result can gain a new label
value during execution. A grouped join can yield an empty result while its left side is empty and report
duplicate right-side matches at the first tick with a left-side sample. Set membership and completed empty
ticks are runtime results.

Widely separated uses have a real cost when their input spans eventually overlap. For example,
`m - (m offset 1w)` over several weeks may need a past value again one week later. At a one-minute step,
holding a week of dense pending float values takes 10,080 slots, or 80,640 payload bytes per active series.
Shared acquisition can retain the cheaper legal representation, such as completed intermediate values or
already held pages. Count allocated buffer capacity and distinct pinned pages. A shared page contributes its
bytes once to the process-wide pin peak. Include any provider buffers held for replay in resource snapshots.
Count logical forward reads and replay visits separately from physical page acquisitions, disk reads and
repeated decoding.

Qualification checks exact results against the pinned Prometheus reference. For equivalent queries, compare
peak memory and latency with the native Netdata query engine at the same tier. Use the existing evaluator to
attribute changes. Measure sparse grids, overlapping windows, wide selections and concurrent requests. For
example, a seven-day window evaluated hourly can have 168 active windows per series. Count fold updates per
input as well as storage reads. Choose the faster schedule within the agreed memory band. Drive a pinning
provider and an evicting provider with the same window requests and verify identical replayed samples and
gaps. Measure memory and I/O under the policy actually used. The existing DBengine pinned-window
qualification checks one forward acquisition per required position and zero storage refetches during replay.

#### Migration to one evaluator

Build the new core inside the existing crate. Keep the parser, numerical kernels, label and histogram rules,
resource accounting, DBengine reader and output transaction. Freeze new features on the existing general
and forward drivers. During qualification, choose the evaluator for the whole request before opening
storage or beginning output. A failure aborts the request. The frozen evaluator supplies a comparison
on the same inputs while each part moves.

| Stage | Work and evidence |
|---|---|
| 1. First working chain | Run stored and computed series through the same two-anchor interface. Exercise `abs(rate(m[5m]))`, a grouped rate, and a range over computed group output on a separate subquery clock. Check cancellation, late errors, memory release and independent concurrent executions. |
| 2. Per-series functions | Move scalar, label, range and instant functions onto the scheduler. Check floats, histograms, staleness and replay-dependent functions against the pinned reference. |
| 3. Grouped reductions | Finish each group when all contributors have passed its evaluation time. Check empty groups, contributor order and the memory cost of many groups. |
| 4. Independent clocks | Cover offsets, fixed evaluation times, nested subqueries, sparse spans and multiple uses of one metric across retention boundaries. |
| 5. Cross-series operators | Move vector matching, ranking, sorting, histogram and info joins. Verify labels, diagnostic order and when duplicate matches first become errors. |
| 6. Whole-engine qualification | Run both conformance profiles, embedding tests, the registered corpus and the 360 dashboard requests. Compare CPU, elapsed time, memory and pins with native Netdata on equivalent queries at the same tier. |
| 7. Cutover | After rollout approval, connect the ordinary entry points exclusively to the new core. Remove both old drivers, the private selection switch and the superseded replay machinery. Port each behavioral test or record its named successor or the retired mechanism it exercised. |

The first cost check uses a sum of rates over 20 counters and a grouped average over 2,048 gauges. Compare
exact answers first, then memory, CPU and latency. Repeat the check at high group cardinality after stage 3.
The initial estimate for one implementer with independent review is 16–26 reviewable changes and 5–9
five-day working weeks. Re-estimate from those two checkpoints. The first working chain is estimated at
2–5 working days. The production rollout and the external provider ABI have their own compatibility checks.

### Completed intermediate values and reader progress

- **Choice (70.A):** retain completed grouped Float values and selected evaluated Float points in
  provider-owned temporary backing. Stores start with one 1,024-word RAM page; grouped values and final selector replay can lazily
  retain a second page for adjacent lookups. Values preserve exact bits and
  source clocks; an explicit absent cell differs from a cell whose evaluation is unfinished.
- **Traversal layout:** selector preparation writes series-major records; final evaluation uses time-major records.
  Final generation tags invalidate preparation cells without transposing the backing. Both dirty pages are flushed
  on publication, preserving lower dirty records before initializing unwritten gaps. Each resident page owns its
  accounted buffer and sample credits; selector preparation retains one-page behavior.
  Completed selector preparation reads only the four-word record on a cache miss, preserving the resident page.
  A present temporary record owns one transient sample credit through the post-read cancellation check.
- **Reuse proof:** match the expression site, evaluation grid, options and existing descriptor identity.
  Keep existing contexts/label ownership. Publish only completed values; preserve separate preparation and
  final generations so preparation cannot satisfy the first required final read.
- **Forward instant lookups:** a previous completed final-generation Float or absence can seed the next lookup.
  Open a fresh cursor after the previous raw lookup time, preserving the query-global bounds and counter origin.
  Keep the first future sample, stale barriers, source/start timestamps, logical sample admission and callback errors.
  Native/unknown predecessors and unsafe clock arithmetic retain ordinary replay.
- **Already returned pages:** when a final selector stops, its entire borrowed page is validated before any reuse.
  A Float-only page may also supply later grid values covered by that page, without another cursor operation.
  Publication visits at most as many future steps as the page has samples, including skipped steps; sparse pages
  cannot trigger unbounded eager work. Checked clocks, offsets, lookback and stale markers keep ordinary selection
  semantics. Native pages and unsupported schedules retain replay. Only computed four-word cells are retained;
  the borrowed raw page is released with its cursor.
  Future publication outside both resident pages reads and writes only its four-word record when the backing
  location is initialized. Resident targets retain coherent page updates; uninitialized targets retain the same
  gap-initialization path. This prevents strided publication from repeatedly rewriting whole pages as series
  count grows. Scratch records carry transient sample credits through fallible callbacks.
  Prefetched values and absence are pending until actually requested. The first consumption clears that marker;
  a present value contributes one useful sample, absence contributes zero. Probes and overlapping publication
  cannot overwrite known values or grant duplicate credits. This does not bypass the fresh first final acquisition.
- **Subqueries:** after a successful dry traversal, consume completed current-window values with the original
  numerical kernel. A fixed 17-word record per existing row can retain the dry reader's cursor, lookahead and
  window state in provider backing. Later forward steps resume that state; earlier or incompatible requests replay.
  The progress owner holds one 136-byte record buffer, rather than an array of readers in RAM.
  When a cold aggregate has drained its inputs and finalized its selected group, a direct single-Float subquery
  consumer lets its actual terminal step finish. The ordinary reader visits the accepted value first, then retains
  at most one next-request action while the child completes. That action is delivered before acknowledging another
  fetch; progress cannot be saved until completion. This prevents later groups from repeating an already finished
  input scan while preserving visitor-before-terminal error order. Other child shapes retain ordinary traversal.
  A single literal-scalar binary map over a completed Float aggregate can use the same window and progress
  backing. Resolve the actual prepared source ordinal and validate labels on both sides of reserved-name removal.
  The aggregate store must exist and retain its Float-input eligibility. An observed native input revokes that
  eligibility across phases, including when the aggregate returns absence or a Float. Keep existing cells and
  backing ownership intact; a Float map output alone cannot prove native-free input history. Apply the ordinary
  scalar arithmetic, comparison filtering and Boolean rules before stale filtering;
  do not retain a second mapped-value history. Multiple maps and unsupported boundaries retain replay. The map's
  original terminal path still owns its deferred diagnostics.
  A completed group window touching at most two backing pages uses the two resident pages. Larger sparse
  windows, with at most four relevant cells per backing page, read nonresident four-word cells directly.
  Dense windows retain whole-page reads to amortize callbacks. Both paths preserve dirty residents and keep
  the transient sample lease through kernel consumption. The store derives that choice from exact grid/ordinal offsets; validation and
  consumption still execute their original passes. Extra cache memory is bounded per store, not per query.
- **Failure behavior:** missing optional backing retains ordinary replay. An actual backing error fails the query.
  Unknown/native/incomplete values fall back before consumption; there is no fallback after partially feeding a
  numerical kernel. Provider ownership and temporary I/O remain accounted and cancellation remains observable.
- **Adjacent raw Float windows:** the existing completed reader progress can also start an overlapping or
  equal-width forward window at its current lower bound. Require exact geometry, checked clocks, no statistics
  or buffered traversal, and no native allocation in the completed predecessor, including stale native values.
  Preserve the original start certificate for same-clock consumption if this window newly encounters native
  input; that input prevents reuse at the following clock. Keep the earlier disjoint-window proof first.
  Seek errors propagate, global data bounds and counter origin stay unchanged, and each current window is still
  read in ordinary chronological order. No raw-history buffer or additional progress allocation is introduced.
- **Boundary:** this is internal use of the existing ABI4 temporary storage callbacks. It does not change collection,
  interpolation, metric units, contexts ownership or the raw dbengine page interface. Original temporal sorting
  still requires backing when exact sorting needs it; the optional replay fallback does not relax that requirement.
- **Qualification:** [the recorded runs](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/computed-intermediates-qualification.json) bind both release profiles,
  original comparisons, C/C++ consumers and the Netdata storage checks. [The guide](INTERMEDIATE_REUSE.md)
  explains completion tests, measured improvements and short-query costs. Broad-run and final lint/test-only
  rebuild identities remain distinct. These results do not substitute for live Grafana verification.

### 13. Exact temporal sorting uses provider-owned temporary backing

- **Choice:** general temporal quantiles/provenance use exact float-bit slots and literal upstream sorting over
  provider-managed backing, with two 1,024-value RAM pages per active operator, bounded controller state and
  canonical 64-bit logical positions.
- **Reason:** exact sort-dependent outcomes cannot use an approximate quantile or a full raw-window RAM array.
- **Consequence:** the provider chooses the backend and cleanup policy. The core creates no files and has no
  whole-history RAM fallback. Missing, full or failed backing produces a specific storage error when that path is
  reached. Diskless providers need another suitable backend or return that error.
- **Accounting:** logical extent and read/write traffic are separate from RAM, RSS and allocated filesystem blocks.
  Netdata supplies the concrete backend through its containing provider.
- **Evidence:** [temporary interface](../../src/storage.rs),
  [paged float-bit owner](../../src/temporary_float_bits.rs).

The C page adapter retains a validated immutable pointer/count rather than an owned sample-descriptor array.
It checks the entire foreign shape and union footprint before cancellable publication, then decodes each requested
view with a lifetime tied to the wrapper borrow. Invalidation detaches the wrapper before cursor operations/close.
Only this immutable wrapper carries the public page's thread-marker requirements; the C owner remains unchanged.
Raw pointer/count avoids protected embedded slice references conflicting with provider cleanup during an owned
cursor move/drop. Generic Rust page paths and timestamp/error phases remain intact. See
borrowed page qualification (old guide, section "Borrowed foreign sample pages").

### 14. Stream certified common chains; retain general replay for other shapes

- **Choice:** certify common single-selector expressions and evaluate their original child ticks through one
  cursor/page using the ordinary operator machine. Keep the original grid, clocks, flags and diagnostics.
- **Reason:** repeatedly reconstructing earlier prefixes was prohibitively expensive even with bounded RAM.
- **Boundary:** certification needs one physical ordinal per row, unique projected full-label hashes, suitable
  scalar parameters and compatible clocks. Ambiguous projections, joins, aggregations, sorting, INFO, nested
  matrix children and vector-derived scalar parameters retain ordinary replay.
- **Consequence:** those are optimization boundaries, not unsupported language features. Nested replay can still
  multiply work; this is not a general distributed planner or a universal performance guarantee.
- **Evidence:** single-selector schedules (old guide, section "Common single-selector schedules"),
  certification owner (`src/scheduled_expression.rs`, removed with the legacy evaluators).

Final vector range output uses that certificate after every physical row and final label identity are checked. It emits
each row chronologically through one source cursor/page. Delayed cleanup and root negation preserve
first-productive-time series IDs with a bounded prefix pass and compact row-order metadata; collisions keep ordinary
evaluation. Direct clock initialization retains latched errors for their original lookup phase and withholds the
certificate when such an error exists. Preparation owns logical statistics and diagnostics; final traversal accounts its
actual work, resources and delivered points. See final range output (old guide, section "Certified final range output").

An ordinary selector inside a generic body can evaluate only its requested logical instant when the checked
nonwrapping schedule, exact grid membership and positive lookback prove that earlier Plain projections carry no
state. The local window and driver use the same admission. Full request headers, prepared offsets, raw source clocks,
sample indexes and the ordinary predecessor search remain intact. Fixed bindings, histogram-statistics decoding,
smoothed selectors and unsupported clocks keep their existing traversal. This adds no retained samples or cache.
Sparse data can require an additional physical Seek; its actual error remains observable. See
single-clock Plain selectors (old guide, section "Single-clock Plain selectors").

### 15. Advance within the immutable raw page already held

- **Choice:** scheduled instantaneous forward movement reuses its current page. Validate the unread tail before
  the first logical advance; perform physical Seek/Next when movement beyond the page requires them.
- **Reason:** discarding and refetching the same page at each step caused billions of repeated sample reads.
- **Consequence:** preserve page validation, earlier visitor errors and errors from actual operations reached.
  Removing a redundant callback also removes errors tied only to that callback; general range-scan semantics remain intact.
- **Measured witness:** the retained 100,000-point fixture fell from 7.44 billion fetched entries / 151.65 seconds
  to 7.3 million / 16.49 seconds, with flat accounted workspace. These are original fixture-cohort measurements,
  not dbengine/device throughput guarantees or total-RAM measurements.
- **Evidence:** shared cursor replay (old guide, section "Shared instantaneous cursor replay"),
  [paging driver](../../src/storage.rs).

## Runtime, ownership and accounting

### Compact group and join lookups

- **Choice:** accounted indexes store positions into the existing metadata arrays. Group identity remains hash-only;
  binary signatures and result-cache keys check cached hashes followed by complete canonical field identity. Arrays keep their
  original discovery/reduction order and first matching identity. Nonmonotonic ordinal rosters sort positions only.
- **Memory:** empty/singleton indexes allocate no slots. Sparse tables start at four slots, double at two-thirds
  load, and charge old/new capacity during replacement. Active join signatures switch to dense positions only when
  their domain fits the sparse allocation already required by the next insertion. Neither path stores raw values.
- **Phases:** both children finish before membership construction. Duplicate validation retains its original phase;
  reservations publish after successful values/labels and before false filtering. Cache first writers survive the
  whole logical scope. Aggregation releases its lookup before reversing or removing groups.
- **Tradeoff:** indexes reduce repeated searches and add metadata RAM. The measured AMD64 Frame remains 240 B and
  Active 16 B; the boxed binary Step grows 384→672 B. This does not remove computed-child replay or bound all metadata.
- **Evidence:** [lookup owner](../../src/position_index.rs),
  measured grouping and joins (old guide, section "Compact group and join lookups"),
  [source-bound cohorts](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/core-qualification.json).

#### Four-byte position slots

Ordinary tables store one `u32` per logical slot. A position whose encoded value needs more bits promotes the
table to two words per slot; the complete `usize` position remains authoritative. Hashes and caller predicates
retain their full identity rules. Empty and singleton indexes keep their existing allocation-free representation.

One tracked buffer and the existing state word preserve the header budget. Interpret the width marker only for
allocated tables: a singleton can use every state bit. Table counts have spare bits under the buffer's existing
checked allocation bounds. ARM32 needs one word for every representable position; no position cap is introduced.

Select width before probing or visiting. A width-only promotion copies physical bucket/signature offsets and
does not invoke rehash callbacks. A simultaneous capacity increase preserves the original rehash traversal.
Dense conversion retains its required-sparse-allocation comparison in the same width. Replacement allocations
remain private until success, with both capacity leases live during copying and unchanged work per logical slot.

Cold rebuild and dense-conversion loops borrow their hash/key callbacks through shared routines. Hot equality
predicates remain specialized. This shares growth code without boxing callbacks or adding persistent metadata.

The ordinary table payload halves on 64-bit targets. Whole-query peaks can stay unchanged when other metadata dominates.
A rare width-only promotion temporarily holds compact old plus wide new storage and can exceed an always-wide steady
table; this overlap remains accounted. Linked code, callback dispatch and stack costs are separate from heap payload.
See the finite slot qualification (old guide, section "Four-byte position slots") for measured query, memory and code
tradeoffs; raw histories and public interfaces are unchanged.

#### Mapped label and kind identity

`UniqueKinds` retains accepted `(full label hash, kind)` tuples in encounter order. Both mapped evaluation and final
delayed-name duplicate cleanup use this owner at their original phases. Kind zero is an exact identity value, not a
wildcard. Unequal label bytes with the same full hash retain the pinned hash-only duplicate behavior.

The original vector handles empty and singleton cases. Only a second distinct accepted tuple creates an accounted
boxed `PositionIndex`; the index stores positions and uses complete tuple equality on every target. A duplicate of
the first tuple allocates no index. Checked tuple growth and index rebuilding retain overlapping allocation charges.
Terminal cancellation polling precedes duplicate errors and follows successful insertion. Operation, diagnostic,
omission, name-removal and per-tick ownership rules remain with their existing callers.

The native frame remains 240 B. Plural queries pay additional index/header metadata; no raw samples or output values
are cached here. Removing this scan does not establish linear total execution across other metadata/replay owners.
See the mapped identity procedure (old guide, section "Mapped label identity lookup") for causal controls and
complete-query costs.

#### Final output identities

Generic final merging uses a query-wide `OutputIdentities`: append-only full hashes plus an inline
`Option<PositionIndex>`, initially `None`.
Append positions already are first-emitted IDs, so the separate ID field is removed. Equality uses the complete
64-bit hash and ignores value kind. Full-hash aliases preserve the first callback's labels; missing ticks retain IDs.
Canonical roster ordinals do not generally encode first productive output.

Up to two identities use a bounded scan of their full hashes. The third distinct identity builds a local index
containing both prior IDs and the candidate. Publish it only after construction succeeds, then immediately append
the reserved candidate hash. Interrupted construction leaves the original two hashes searchable and releases the
temporary index. Larger sets use the existing checked index insertion and rebuilding. There is no unused startup
index or separate box.

The owner is created only after scheduled output declines, for the existing delayed-name/root-unary-minus gate.
The same immutable gate remains the per-output dispatch condition, before borrowing the mutable owner.
Evaluation, name cleanup, duplicate validation and checked label views precede lookup. Checked key reservation
precedes index mutation; successful insertion immediately appends the reserved key. The original decisive hit has
no terminal lookup poll; checked output observes cancellation. Failure discards provisional output and all metadata.

Keys occupy 8 B versus the old 16 B tuple on measured native/ARM targets. Up to two identities allocate no slots;
larger tables add metadata and overlapping rebuild charges. The inline owner is once per generic query, not per
evaluator frame; it introduces no raw/value/label cache. Actual accounting, type layouts and linked costs are in the
output identity procedure (old guide, section "Final output identity lookup").

### 16. Observe resources now; keep every resource cap disabled

- **Choice:** account current/peak owned and query-held borrowed bytes, sample/work totals, retained series/groups,
  output/diagnostics, active/peak executions and elapsed time. Keep memory, sample/work, regex, cardinality, output,
  concurrency-admission and implicit engine-timeout enforcement disabled.
- **Reason:** one fixed profile would be excessive for small devices and restrictive for large Parents. The
  user explicitly replaced the earlier budget-enforcement proposal with accounting-only operation.
- **Consequence:** observations support later adaptive policy, but no adaptive formula, admission queue or fixed
  defaults are selected. Actual allocator OOM may remain process-fatal. Caller-requested cancellation/deadlines
  remain independent controls; representation/provider validity checks still apply.
- **Evidence:** [accounting](../../src/accounting.rs), [runtime contract](contract.json).

### 17. Precise observable accounting; explicit regex dependency estimates

- **Choice:** precisely charge observable engine-owned requested allocations and borrowed views by ownership and
  lifetime. Keep the qualified matcher and explicitly estimate opaque regex/backend and selector-table memory.
- **Reason:** the dependency's memory reports omit some capacities and temporary/high-water allocations; replacing
  the matcher solely to make those internals exact was not selected.
- **Consequence:** totals containing estimates are not exact allocator totals or guaranteed memory bounds. Allocator
  overhead and process RSS are different observations. Foreign allocations need provider reports/handles; the core
  cannot infer unreported memory. These limitations remain visible rather than hidden in a supposedly exact total.
  Rust keeps its normal allocator; accounting does not replace the process allocator.
- **Evidence:** [runtime accounting contract](contract.json),
  [regex backend accounting](../../src/frontend/regex_nfa.rs).

### 18. One precisely accounted shared owner; explicit cancellation attribution

- **Choice:** use one local strong-only shared wrapper with known allocation layout and structural Box trait
  erasure. Count one physical allocation across aliases and release its charge after final payload/deallocation.
- **Reason:** payload-only accounting misses shared headers/ownership allocations. A uniform owner covers bounds,
  matchers, diagnostics, selections and other shared engine state.
- **Consequence:** reference counting/layout code requires focused qualification. This wrapper does not add Weak
  or copy-on-write support. Engine-created cancellation allocations remain charged to their creator, including
  cross-engine use; caller/default tokens remain external and query-held references are observed separately.
  Cycle-free accounting roots avoid leases retaining their own account indefinitely.
- **Evidence:** [shared owner](../../src/shared.rs),
  [control ownership](../../src/storage.rs), [accounting roots](../../src/accounting.rs).

### 19. Query-owned allocation handles cover temporary C memory and cleanup

- **Choice:** C callbacks receive the actual query's borrowed accounting capability and acquire/resize/release
  allocation handles. Handles retain that query's account independently; they observe foreign requested bytes and
  do not allocate or free the foreign storage themselves.
- **Reason:** an allocation freed before a callback returns is invisible in a held-memory snapshot. Handles capture
  transient peaks and overlapping allocations.
- **Consequence:** separate overlapping allocations need separate handles. Snapshots exclude memory already charged
  through handles or descendants. Normal callbacks obtain accounting through control; resource/close/abort callbacks
  receive it directly, including abort-before-begin for a valid query. An invalid call that never establishes a query
  has no fabricated account. Charges persist through actual cleanup.
  Explicit handles also accept `BorrowedView`: a shared cache or pool loan measures this query's exposure without
  attributing the underlying allocation to its owned workspace. Wrapper ownership remains charged to accounting.
- **Evidence:** [C allocation interface](../../include/netdata-promql.h),
  [provider bridge](../../src/c_abi/provider.rs),
  [output cleanup](../../src/c_abi/output.rs).

### 20. Typed cursors and one coherent C ABI 4

- **Choice:** expose opaque engine/query/result/report/control handles, counted byte views, tagged samples,
  complete typed histograms and explicit paired ownership. Providers may conservatively prefilter; Rust applies
  actual matcher semantics. Selection, series, cursor and query scopes close through their declared lifecycle.
- **Reason:** typed cursors avoid caller materialization of the complete query dataset and define callback lifetimes.
- **Consequence:** borrowing, successful NULL tokens and failed-open cleanup are explicit contracts. Headers,
  adapters, callers and observations use one coherent ABI (version 5 now, `NETDATA_PROMQL_ABI_VERSION`);
  incompatible versions are rejected and ABI 2/3/4 consumers must rebuild. Optional temporary callbacks are
  supplied as one complete group or absent until needed. Callers check ABI version before using unprefixed
  observation layouts.
- **Metadata discovery:** the additive `netdata_promql_discover` operation uses the same query accounting,
  provider lifetimes and provisional output while opening no sample cursors. It validates every supplied series
  before matching, releases each series promptly and closes provider scopes before final commit. Selector unions,
  final ordering and endpoint limits belong to the caller. Returning END from a label-only metadata row is
  successful early stop; ordinary expression-output status rules remain unchanged. No ABI4 table layout changes.
- **Caller preparation:** time, duration and limit parsing return owned reports. A synchronous report callback can
  borrow that report's actual account for preparation and error-body backing, without returning an accounting pointer.
  Allocation handles retain their creator account after the callback/report ends. Limit syntax, width and diagnostics
  follow pinned Go AMD64; an explicit requested limit remains caller result policy, with enforcement otherwise disabled.
- **Concurrency:** immutable compiled queries have independent execution contexts; cancellation may be concurrent.
  Access/release of a handle must not race. Getter views belong to their live result/report owner.
- **Evidence:** [C header](../../include/netdata-promql.h),
  [checked ABI](../../src/c_abi/checked.rs).

### 21. Synchronous provisional chunks plus an independently owned collector

- **Choice:** execute callbacks synchronously on the caller's thread. Borrowed chunks remain provisional until
  final commit; failure aborts output. Consumers can release chunks promptly. An accounted owned collector can
  retain the complete answer until its own release.
- **Reason:** output itself can exceed input working memory; streaming gives API/internal consumers a way to avoid
  retaining the whole answer while collection remains useful for callers needing independent ownership.
- **Consequence:** there is no post-return provider access, output spool or selected HTTP publication policy.
  Owned collection deliberately grows with the answer and does not inherit the raw-page memory guarantee.
- **Singleton floats:** the C adapter borrows one stack sample descriptor through its callback and error copying. Labels
  keep their existing copied descriptors; other point shapes retain pointer-stable general buffers. Callback cadence,
  both point-work/control phases and transactional publication remain unchanged. No persistent buffer, batching or
  additional retained point is introduced. See singleton output qualification (old guide, section "Borrowed singleton
  float output") for allocation, timing and footprint costs.
- **Evidence:** [output model](../../src/result.rs),
  [C output bridge](../../src/c_abi/output.rs).

#### Dense owned-result identity lookup

The convenience Collector keeps a private positional-ID proof: every stored row has `series[index].series_id ==
index`. While that proof holds, a lower ID is a direct hit and an ID at or beyond the length is absent. Both cases
charge one checked lookup unit. Successful append preserves the proof only when the new ID equals the old length;
publish that update after owned label copy and row insertion. Sparse, permuted and arbitrary caller IDs retain the
existing identity scan. There is no additional index, per-row metadata, value cache or raw-history owner.

A successful begin resets the proof. An interrupted checked begin preserves the previous output. Invalidate before
fallible Matrix sorting, since cancellation may follow actual swaps. First labels, point arrival order, distinct IDs
with equal labels, pinned sort provenance, partial-copy ownership, abort, take and independent result release keep
their existing behavior. The proof never escapes with the collected result. Owned output still grows with the
answer; this specialization does not add a total query-memory bound.

The dense collection procedure (old guide, section "Dense owned-result collection") separates actual Collector callback
work from complete-query timing. Rust collection and the C convenience collector use this path. Netdata's HTTP streaming
consumer has its own indexed row lookup; this change does not accelerate that lookup.

### 22. Contain ordinary Rust panics; preserve source failure semantics

- **Choice:** catch ordinary unwinding at the C boundary, discard the affected execution context and return an
  Internal error. Require panic-unwind builds, including the standalone `release-min` profile; install no process
  runtime/executor/hooks. The standalone crate uses Rust edition 2024 and MSRV 1.91 and builds independently
  of the Agent's other Rust components.
- **Reason:** a Rust engine bug should not unwind into a C caller or require a process-wide runtime change.
- **Consequence:** allocator abort, invalid foreign pointers, foreign unwinding/longjmp and double-panic abort are
  outside ordinary panic containment. Predictable reached upstream native faults retain their Runtime/WrappedRuntime
  semantics; they are not silently converted to arbitrary successful values or confused with Rust bugs.
- **Evidence:** [crate profiles](../../Cargo.toml),
  [unwind guard](../../src/lib.rs), [C containment](../../src/c_abi/mod.rs).

### 23. Cooperative control preserves failure and diagnostic precedence

- **Choice:** poll explicit cancellation/deadlines and record work through variable task, metadata, label-byte,
  parenthesis and diagnostic walks. A completed provider/output failure retains precedence over later cancellation.
  Successful/END callbacks poll before diagnostic conversion; position scans still charge work on failure paths.
- **Reason:** paging alone does not stop long metadata/preprocessing work, and cancellation must not replace an
  already completed source failure or publish an incomplete diagnostic.
- **Consequence:** formatting uses accounted candidate storage before publishing a complete message; successful
  output commit has no later fallible setup. Controls do not preempt a blocking foreign callback.
- **Evidence:** control/work observations (old guide, section "Cooperative control and work observations"),
  [annotation owner](../../src/annotations.rs).

## Netdata data policies

### 24. Query the decoded retained Netdata dataset

- **Choice:** existing collectors, Prometheus profiles, NIDL entities and decoded retained values are authoritative.
  Evaluate complete PromQL over those inputs; do not add a separate original-exporter sample store.
- **Reason:** Netdata already collects and structures these metrics. The new language should use that existing data.
- **Consequence:** collector transformations, compression/downsampling and retained statistics remain meaningful.
  Language compatibility cannot reconstruct original values, gaps, timestamps or histogram meaning lost before evaluation.
- **Accepted limitation (decision 71):** historical interpretation when histogram bucket boundaries change retains
  Netdata's existing undefined behavior. Repairing it through versioned chart identities or metadata history is
  outside this PromQL work. This does not change the engine's same-input histogram contract.
- **Status/evidence:** approved production direction; the historical
  [dbengine replay prototype](https://github.com/ktsaou/netdata/blob/feature/promql-rust-core/tests/promql-prototype/README.md#implementations-and-input-contract) demonstrates a limited
  retained-data path. The completed typed core does not include the live NIDL/dbengine adapter.

### 25. Expose exact and underscore names as distinct logical series

- **Choice:** expose both exact context names and underscore forms, such as `system.cpu` and `system_cpu`, without
  a `netdata` prefix. They share stored samples but remain ordinary distinct query-visible `__name__` values.
- **Reason:** support Netdata's existing context vocabulary and conventional PromQL identifiers simultaneously.
- **Consequence:** selectors matching both names return both logical series; aggregates may count both and functions
  removing metric names may cause ordinary duplicate-label errors. There is no special alias deduplication. Dotted
  names use standard quoted/string-selector syntax, not a grammar extension.
- **Caller policy:** Netdata has selected `netdata_context` to distinguish colliding context aliases, separate
  host-label namespacing and a reserved `netdata_` prefix. Chart keys beginning with that prefix, and the chart
  key `__name__`, receive the once-only `netdata_chart_label_` escape. That adapter remains caller work.
  Future native-histogram storage/grouping remains a separate decision.
- **Evidence:** [NIDL model](https://github.com/ktsaou/netdata/blob/feature/promql-rust-core/docs/NIDL-Framework.md),
  [retained-data prototype contract](https://github.com/ktsaou/netdata/blob/feature/promql-rust-core/tests/promql-prototype/README.md#implementations-and-input-contract).

### 26. Endpoint means, finest-tier ownership and ordinary lookback

- **Choice:** expose numeric nonempty retained records as `(end_time_s * 1000, sum/count)`. Freeze each metric's
  per-tier retention spans before clipping the query window; the finest retained span owning an endpoint wins.
  A missing fine-tier record remains a gap rather than triggering coarse fallback.
- **Reason:** use actual completed retained records without dashboard interpolation or synthetic timestamps.
- **Consequence:** keep/discard whole records by endpoint, including records crossing a tier seam; do not trim,
  reweight or retimestamp them. Omit generic gaps without fabricating Prometheus stale markers; exclude uncompleted
  virtual accumulators and preserve read failures as errors. Ordinary range functions equally weight exposed
  samples, so coarse means do not recover original maxima or time-weighted histories.
- **Lookback:** ordinary configurable PromQL lookback, initially five minutes. No automatic holding over coarse
  intervals; sparse historical samples can yield sparse instant results.
- **Caller policy:** Netdata has selected explicit API lookback overrides, frozen promised-read errors and parent
  fleet scope with explicit host prefixes. Their live implementation remains caller work. Independent rule
  configuration and future native-histogram storage remain separate decisions; frozen ownership is not
  transactional isolation.
- **Evidence:** [retained point model](https://github.com/ktsaou/netdata/blob/feature/promql-rust-core/src/libnetdata/storage-point.h),
  [storage cursor interface](https://github.com/ktsaou/netdata/blob/feature/promql-rust-core/src/database/storage-engine.h),
  [prototype point projection](https://github.com/ktsaou/netdata/blob/feature/promql-rust-core/tests/promql-prototype/README.md#implementations-and-input-contract).

## Qualification and remaining decisions

### 27. Independent pinned expectations and every required SRE expression

- **Choice:** capture original upstream commands, computed lexer/parser cases, effective options, complete inputs/
  outputs/errors and original assertions. Bind source, runtime, inputs and candidate binaries; preserve original
  generated-range assertion scope. Rust output must not generate its own expected results.
- **Required workload:** all pinned SRE alert and recording expressions plus infra issue 6028, exercised with
  meaningful controlled inputs, matches/absence/time/threshold cases and candidate-owned recording dependencies.
  The inventory has 790 total source slots, 1,110 rendered expressions and 608 SLO recording expressions; these
  are not 790 recordings or a unique-query/traffic denominator. Private configuration stays local.
- **Consequence:** unsupported required cases cannot count as passes. Keep original failures, numeric declarations,
  raw policy disagreements and each cohort's actual source/binary identity. Catalog AST witnesses and overlapping
  counts do not establish node visitation, branch coverage or equivalence for every possible input.
- **Retained db210124 evidence:** 508 fixture units in each optimized standalone build and506 production units, finite
  expression/SRE panels and rebuilt ABI 4 C/C++ callers on three GNU targets. The earlier501/499-unit ABI 3
  statistics checkpoint remains historical; each cohort retains its actual source, binary and interface version.
  Native caller sanitizers instrument C/C++, not Rust. Historical selected-owner Miri used ABI 2; it is not a
  complete current ABI 4 gate. Wider platform/operational qualification remains later work.
- **Evidence:** [qualification report](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/core-qualification.json), [catalog witnesses](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/catalog-coverage.json),
  SRE source and replay contract (old guide, section "Required SRE expression sources").

### 28. Complete the approved integration stages through explicit contracts

| Stage | Decisions still needed |
| --- | --- |
| NIDL/dbengine adapter | Netdata has selected its contexts identity, frozen reads, counter-only storage and paged provider contracts. Their live implementation/qualification and any future native-histogram storage remain caller work. |
| Agent/Parent APIs | Netdata has selected query/discovery endpoints, feature configuration, host scope and sealed publication. Library protocol primitives are implemented; endpoint/transport acceptance remains caller work. |
| Go Cloud execution | Native/Cloud split, safe pushdown versus exact fallback, replica/source ownership, lossless fragments, permissions, cancellation and incomplete-result policy. |
| Independent rules | Rule-file contract, recording storage, result identity, templates, timers, persistence/reload and cross-role ownership/failover. |
| Netdata alert integration | State/events and notification integration alongside existing component health. |
| Platform and rollout | Broader OS/libc/device qualification, workload performance, adaptive limits and deployment policy. |

The generic core does not own those caller integrations. Cloud remains Go, the native engine remains Rust with C
integration, and Alertmanager remains excluded.

## Precise requests and protocol primitives

- **Choice:** preserve normalized seconds/nanoseconds and raw duration nanoseconds at the request boundary.
  Keep the existing millisecond sample/evaluation grid, including the pinned Go clock projections and reached
  errors. Millisecond request entry points remain available; precise Rust/C entry points share ABI 4.
- **Ownership:** protocol parse reports and selector handles own their data after the source bytes or engine are
  released. Matcher/getter views remain borrowed from their handle. Label conjunctions match caller-owned bytes
  with explicit work accounting and cancellation checks. The core owns no URL router, HTTP client or catalog API.
- **Catalog behavior:** evaluate frozen selector matchers before copying a provisional descriptor. Continue
  draining nonmatches for reached errors/annotations; preserve upstream's empty-expansion behavior. Narrow
  selectors therefore avoid retaining the unrelated catalog's labels.
- **Evidence:** `protocol-original.json` (in the test data) and `data/precision-original.json` preserve unchanged
  original outcomes. Their replay tools bind each actual binary/source cohort. These checks qualify primitives and
  execution clocks; they do not qualify Netdata endpoints, forms, metadata discovery or retained-data projections.

## Basic query statistics

- **Choice:** expose the six pinned timing fields and three sample fields through execution observations and
  ABI4. Timings measure actual Rust execution phases. Evaluation includes preparation and inner evaluation;
  execution includes evaluation and result ordering. Queue time is zero while admission remains disabled.
  Observations are finalized before the output commit callback. Per-step arrays and their optional feature remain off.
- **Logical participation:** `totalQueryableSamples` counts source samples participating in the primary logical
  selector/windows, including overlaps and consumed subquery windows. Preparation carries compact counts through
  completed folds. Parent, ordering and output replays do not credit the same logical work again. The implicit
  `info()` selector participates before base-series or winning-info filtering.
  Failed or cancelled queries retain reached primary participation. A completed parent replaces its already
  counted children. Subquery bodies and invariant inner evaluations have private counts; successful scopes
  publish the merged windows or reached outer copies. Partial instant admissions and completed source windows,
  matrix series and info rows remain observable without retaining their raw history.
- **Actual reads:** `samplesRead` counts useful, nonstale source samples admitted by real consumers. Repeated
  numerical reads count again; acquisition-only validation, unused page prefixes/lookahead and generated subquery
  rows add no source reads. Fetched page entries and operator work remain separate counters.
- **Owned peak:** `peakSamples` measures simultaneously owned initialized sample values, scalar slots and float
  work buffers. A float is one unit. A native histogram uses the pinned Go AMD64 weight
  `floor((176 + 8 * combined_slice_lengths) / 16)` for its admitted five-slice representation. The timestamp
  selector has its upstream one-unit source exception. Owned copies count independently; shared aliases, rank/index
  metadata, numerical accumulators and borrowed provider pages add no owned samples.
- **Consequence:** peak values describe Rust's bounded owning lifetimes, which differ from Go's materialized
  matrices. Moves transfer leases; replacements and completed outputs retain their real overlaps. Cancellation,
  errors and unwinding release owners. A convenience collector retains its output samples until that result is
  released; the execution-time peak includes those outputs. These statistics are neither RAM-byte measurements
  nor enabled query limits. No raw history is materialized to imitate upstream's memory use.
- **Evidence:** `src/statistics.rs`, `src/accounting.rs` and focused tests in the scalar/window, histogram,
  numeric, temporal, classic and temporary-backing owners. Fresh cohort receipts bind the tested sources and callers.

## One coherent interface version

- **Choice:** ABI 4 replaces ABI 3. The statistics fields enlarge the observation structure, so every existing
  caller must rebuild and check the library version before using tables or observation outputs. Versioned inputs
  reject older tables before dispatch. There is no parallel legacy observation interface.
- **Reason:** an old ABI 3 declaration is 584 bytes while the enlarged structure is 704 bytes on the qualified
  AMD64 target. Retaining version 3 would admit callers whose observation destination is too small.
- **Evidence:** `src/c_abi/types.rs`, `include/netdata-promql.h` and the previous-header rejection caller.
  Historical ABI 2/3 qualification remains attributed to its original sources, layouts and binaries.

## Backed matrix ordering

- **Choice:** expose the existing pinned Go index sorter to synchronous C callbacks, using their actual query
  account and control. The caller compares immutable backed raw-label keys while Rust exclusively permutes a
  compact caller-owned index array. No complete result timeline is required.
- **Reason:** stable queries can produce distinct rows with identical displayed labels after grouping/projection.
  A stable secondary series-ID order or an arbitrary sort changes observable equal-label provenance.
- **Consequence:** comparisons return fallible statuses; errors own their bytes in a child report and win over
  cancellation raised by that callback. Failed sorting may leave a partial permutation, discarded by the enclosing
  output transaction. The helper observes borrowed exposure and actual sort work without copying the index array.
- **Evidence:** `src/c_abi/sort.rs`, `src/go_sort.rs`, the empty-group-label execution/collector fixtures and the
  six actual C controls. The new callback is additive; existing ABI4 table layouts remain unchanged.
- **Contract:** the sorter keeps the pinned Go controller's sequence of comparisons and swaps, so equal keys keep
  their provenance. A comparator must not access the index array, which Rust borrows exclusively during the sort.

## Retained library qualification

- Both optimized builds pass522 fixture units; the production feature set passes520 units. Strict lint,
  formatting and the installed Rust1.91.0 minimum-version checks pass.
- The retained full expression cohort at signed db210124 executes290956 cases, with overlapping families kept separate. All231540 required
  SRE executions pass across both builds and pages1/17/1024, including candidate-owned recording dependencies.
  Neither panel has an unresolved expression or bitwise difference. The subsequent isolated metadata/API additions
  do not change arithmetic owners; these historical panels retain their actual source and binary identities.
- At f72d6aa, the precise-clock panel passes27 comparisons per build. Protocol primitives pass230 cases and528 label
  conjunctions per build; the separate pinned limit panel passes34 cases per build. HTTP wrapper cases remain Netdata integration work.
- Actual rebuilt AMD64, ARM64 and ARM32 C/C++ callers pass448 records:432 current-caller records and16
  previous-header rejection records. Each layout has58 structures,17 callbacks and33 shared constants.
- Metadata discovery checks zero sample cursors, prompt series release, normal early stop, provider/output failures,
  cancellation and allocation handles retained beyond reports. Report-account callbacks and64-bit limits are exercised
  by actual C callers, including ARM32. Existing ABI4 table layouts are unchanged.
- Discovery selector preparation polls cancellation and counts work inside its execution timing. A prior-cancelled
  roster performs no selector copy; all six metadata C cases pass in that cohort. The current
  [descriptor-capacity cohort](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/label-descriptor-capacity-qualification.json) adds a seventh nine-label case. The corrected loop's fresh
  units/caller cohort remains distinct from the unchanged protocol/clock/arithmetic cohorts above.
- The current index-sort bridge adds four focused units and six controls per C caller. The prior discovery517/515
  and430-record cohort remains attributed to d56f263; existing arithmetic and parser owners are unchanged.
- The additive native quoting getter shares the existing Unicode17 printability table and checks its output shape.
  One new unit and twelve rune boundaries per current C caller qualify it; table contents and quoting algorithms
  are unchanged. The prior sorting521/519 and448-record cohort retains its56fea9c source identity.
- Native Clang C ASan/UBSan checks and the rejected panic-abort compilation pass. Caller instrumentation
  does not instrument the linked Rust archive. No current full-engine Miri gate is claimed.
- `core-qualification.json` (since retired with the other receipts) bound every fresh receipt to its actual sources
  and binaries. These finite checks qualify the library; live metadata, dbengine projection, HTTP routing and
  response delivery belong to Netdata.

## Final range output qualification

- The finalized 142-file source cohort passes 527 fixture units in each optimized profile, formatting, strict lint
  and the installed Rust 1.91.0 check. Final ARM64/ARM32 checks compile that source. Earlier actual foreign C/C++
  runs retain their pre-lint source identities; fresh final C/C++ execution is native AMD64.
- Both builds and pages 1/17/1024 pass 128,652 builtin comparisons and 231,540 required SRE comparisons, with no
  expression mismatch or paired-bit difference. Recording chains consume candidate-owned completed results.
  Focused schedule, default-profile, precise-clock and cursor-policy panels retain their separate complete outcomes.
- Page 1 matches all 82 unchanged cursor originals. Pages 17/1024 match 74 originals and separately qualify eight
  approved physical-Seek outcomes against independent Go controls; their raw original disagreements remain evidence.
- Current C/C++ callers preserve ABI4 layouts and reject ABI3, and the panic-abort build remains rejected.
  A controlled Netdata build passes 34 HTTP checks and 24 contexts-readiness scenarios across array/Gorilla storage.
  Both fixture processes exit successfully. No production service is part of this qualification.
- A 13-case before/after panel preserves complete results. Its 128-point selector fetches 256 entries instead of
  9,372 at page size 17, with the same 6,961-byte workspace peak. Generated final-output checks stream up to
  100,000 points through one active cursor with history-independent raw workspace. These observations do not
  establish DBengine disk throughput or whole-process memory.
- [core-qualification.json](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/core-qualification.json) records the final source/binary cohort and retained evidence
  identities. The public language, numerical, provider, C ABI and HTTP contracts are unchanged.

## Completed unique float join scans

- **Choice:** certify unambiguous bare root joins between two raw float selectors. The original first replay
  completes discovery, arithmetic, reservations and duplicate checks for the current timestamp. After successful
  completion and diagnostics, later output rows reuse its emitted-ordinal bitmap and read their own operand pair.
- **Ownership:** query-local bindings map frozen cache ordinals to original side positions. One accounted snapshot
  identifies all effective clock/options, step index, exact lookback and data bounds. Replacement releases the prior
  snapshot first; errors and partial replays never publish one. No raw values or timeline are retained.
- **Compatibility:** exact frozen keys and first-writer labels remain authoritative. Native operand values, filled,
  ambiguous, unproved nested delayed-name, invariant and unsupported clock shapes retain ordinary replay. Initial validation and
  error priority remain complete; errors tied to omitted physical operations follow the existing provider policy.
- **Grouped ranges:** existing direct/rate/earned Float operand proofs can admit `group_left`/`group_right`.
  Keep unique full float rows on both sides and unique matching signatures on the one side. Enumerate every
  many-side row; reject ambiguous histories, missing output bindings and conflicting cache ordinals. Pair positions
  remain in original left/right order while frozen keys use many/one label order. Existing cold validation,
  successful Done, exact-clock membership and fresh selected reads remain the same owners; no state field is added.
- **Deferred-name final roots:** the original extension used the structural predicate for final-root non-prefix certification.
  Keep the delayed-name wrapper for general target discovery and prefix paths. Later
  [direct-group](#completed-direct-groups-with-delayed-metadata-removal) and
  [grouped-ratio](#completed-grouped-ratios-with-delayed-metadata-removal) proofs narrowly extend grouped demand
  and nested PairCandidate admission. The later [raw-pair](#delayed-raw-pair-discovery) proof covers the immediate
  raw arithmetic child of a metadata-removing ordinary root aggregate. The general wrapper remains intact.
  Reuse the same complete unique-Float, cache-binding and clock proof. Actual root Matrix children drain through
  Done before sharing membership; fresh selected values, next-clock discovery and final name/duplicate/identity
  owners remain. The option stays disabled by default. No persistent layout, raw value/history or reader is added.
- **Root proof and costs:** [finite qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/root-delayed-name-qualification.json) retains 80 result-first causal
  controls, actual root cold/suffix/selected/new-clock errors, name aliases, 13,152 exact outcomes, portable/C ownership,
  all memory/statistic/read costs and serial timing samples. Optimized artifacts retain their actual pre-test-cleanup
  source; final checks explicitly prove production-source equivalence after one identity cast is removed in cfg(test).
- **Grouped evidence:** [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/grouped-pair-replay-qualification.json) records all comparisons and costs.
  Large-case reads/allocation traffic decrease with unchanged peaks; one mapped case adds 81 B peak and rejected
  native/mixed/history proofs add up to 39 work units and 112 cumulative bytes. Timings retain slower tiny controls.
- **Evidence:** `src/vector_matching.rs`, `src/evaluator_roster.rs`, `src/evaluator.rs`, `src/execution.rs`, the
  changing-membership/history fixtures and actual C caller's first-output and selected-pair failure cases.

## Completed instant numeric folds

- **Choice:** a productive true-instant root Numeric call over a raw matrix selector may retain its completed
  preparation folds when source and scope headers equal the effective evaluator header. Other clear sites and
  non-instant/composite/subquery/Rate/Fold paths keep their existing behavior.
- **Ownership:** stable in-place compaction keeps only that root/selector's completed float-or-absent snapshots.
  The existing sorted records and exact request key remain authoritative; no new array, raw page or history is
  retained. Absent summaries are useful because final ordinary traversal still visits their physical series.
- **Compatibility:** final initialization, scalar parameters, labels and diagnostic/statistics handling remain
  unchanged. Exact-key misses recompute normally. Parameterless functions have no separate outer initialization;
  omitted internal fold reads follow the existing physical-operation policy. Completed backing closes before reuse.
- **Evidence:** `src/execution.rs`, `src/range_cache.rs` (removed with the legacy evaluators), exact
  quantile/absent/history controls and the actual C caller's error armed after first output. The public instant
  step0 is distinct from effective evaluator step1.

## Completed direct rate join scans

- **Choice:** the original direct-rate cohort admitted `rate(raw_selector[range])` to the float join certificate.
  The current [operand proof](#completed-mapped-rate-join-discovery) also covers pure wrappers and the complete
  existing rate-function family and [per-series window folds](#completed-per-series-fold-join-discovery).
  Producer, source and scope grids must match the effective evaluator grid.
  Fixed, invariant, anchored, smoothed and unproven computed shapes retain ordinary replay.
- **Clocks:** certification checks the nanosecond range-plus-offset sum and both physical/extrapolation window
  endpoints before reuse. Physical selection and extrapolation truncate different expressions; fractional inputs
  retain their full existing arithmetic. A failed eligibility check uses ordinary evaluation without a new error.
- **Ownership:** range outputs preserve physical selector ordinals. Existing side positions bind those ordinals
  to frozen join identities; the existing accounted one-step membership bitmap and selected-pair evaluator suffice.
  No additional label roster, value array, raw history, cache or provider requirement is introduced.
- **Compatibility:** complete first-pass discovery, matching, diagnostics and successful completion still precede
  publication. Nonfloat values discard the candidate. Later selected-pair reads retain their existing errors,
  statistics and exact-key authority; omitted operations follow the established provider policy.
- **Evidence:** `src/execution.rs`, complete reversed-order/membership/comparison/mixed-operand fixtures and actual
  C first-pass provider-error, first-output cancellation/error and release controls. Matched work falls while raw
  reads and tracked workspace peaks remain unchanged in the recorded generated workload.
- **Phase proof:** the C error case uses the normal run's cursor observed before first output and checks a
  later physical series. Native traces establish final evaluation; output begin alone precedes preparation.

## Borrowed binary scheduling proof

- **Choice:** resolve the existing raw/rate selector nodes and call the shared pure schedule predicate directly.
  Keep the prepared effective lookback, timestamp-selector marker, grid and left-before-right short circuit.
  The temporary evaluator previously used only for this proof performed no evaluation, work charge, control poll
  or provider callback. Evaluators that produce results remain in place.
- **Scope:** all binary eligibility and certification rules remain authoritative, including rejected schedules and
  later nonfloat rejection. This adds no runtime state, cache, sample buffer, feature, dependency or public contract.
- **Memory:** the finite native comparison saves 960 acquired/released workspace bytes in 540 query/profile cases;
  480 cases retain their allocation counts. Complete outputs, reads, work and cleanup match. Measured whole-query
  workspace peaks remain unchanged; allocation traffic is distinct from peak RAM and RSS.
- **Evidence:** [binary scheduling qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/binary-schedule-qualification.json) binds the accepted/current
  source and executables, complete raw/rate/mixed/fallback/native/precise controls, native units/C callers and timing.
  Earlier language, SRE, ARM and Agent cohorts retain their actual historical source identities.

## Completed direct float-map join scans

- **Choice:** resolve the existing earned scheduled-selector marker for the operand. Its existing grammar proves
  one prepared vector path, pure scalar side arguments and projected-label uniqueness. Direct and composed Float
  maps, parameterized round/clamps, explicit-vector calendars, vector/pure-scalar operations, parens/unary, label
  projections and supported timestamp or histogram count/sum/avg conversions can qualify as outer operands.
  Require an actual raw Selector and
  identical outer/leaf producer/source/scope grids. Preserve all root, matching, uniqueness, selector-schedule,
  exact-key and successful-Done gates. The separate direct rate-family branch keeps its actual-arity-one restriction.
- **Ownership:** reuse existing pair bindings and accounted current-scope membership. Later outputs read selected
  wrapper operands afresh through canonical-to-physical mapping. First-final delivery drains all pairs before
  publishing membership. Release the previous completion before replacement. No raw history array, purity walk,
  function whitelist, additional runtime state or cache is introduced.
- **Parameters and omission:** normal evaluation computes scalar arguments before reading the vector, including
  either scalar position in a mixed Binary expression. Full clamp
  can emit an empty scope; completed empty and populated membership remains exact-key-specific. NaN bounds produce
  present float NaNs, and native values retain normal filtering. Sparse/stale and reordered inputs preserve wrapper
  ordinals. Source-reading scalar parameters, zero-argument clocks, unproven shapes and unsupported schedules retain
  ordinary evaluation. Direct timestamp selectors can lack the leaf producer required by the existing grid check;
  timestamp of a computed vector may qualify and observes that vector's source-time policy. Scalar parameter clocks
  may intentionally be invariant. No numerical/default/ABI/storage/reference contract changes.
- **Failure phases:** separately calibrate preparation and actual first/fourth/completed output acquisitions.
  Preserve first-empty, next-scope, cold pair suffix, warm selected and last-empty provider failures and provisional
  abort. Actual surviving private frames establish parameter-phase interruption before vector acquisition; a work
  budget alone is not phase evidence.
- **Tradeoff:** repeated reads, work and allocation traffic fall in qualifying ranges. All 384 scaling peaks in
  each retained one-argument/parameter cohort remain unchanged. Existing reuse owners raise some small-case peaks:
  82–312 B in the earlier one-argument cohort and 146–312 B in the parameter cohort. Some mixed-kind rejected
  certificates add 32 cumulative bytes and 16 work units with unchanged peaks. These are measured finite costs,
  not a global peak-memory reduction. Accounted bytes are not RSS; caps remain disabled.
- **Composed checkpoint:** [composed-map qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/composed-map-join-qualification.json) binds complete native/compiled-ARM
  outcomes and nonuniform label/time/native expectations. Pair selection keeps outer ordinals; existing source maps
  translate through intermediate projections. No second purity/clock walk or raw-ordinal substitution is added.
  All 240 scaling workspace peaks and 2,006 instant observation groups match; 396 small groups add 312 B at peak
  (at most 1.10%) through existing completion metadata, while 1,524 groups reduce reads/work/allocation and none
  increase them. These are
  measured finite costs, not a universal peak-memory reduction.
- **Direct operands:** [earned-operand qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/earned-operand-join-qualification.json) extends that checkpoint's
  outer Float restriction to every already-marked class, preserving the raw Selector and separate rate paths.
  Pair certification still requires actual unique Float operands/output; native-preserving results remain ordinary.
  Bare label projections keep child encounter order, which can differ from the sorted final root order. Cold fault
  landmarks therefore follow actual pair order; warm selected reads retain the requested outer ordinal.
  The finite panel passes 1,986 complete native and 1,196 compiled ARM matches, with independent value/label/time
  expectations. All 966 instant observations and 240 scaling workspace peaks match. In 774 groups, reads, work and
  cumulative workspace acquisition decrease. Forty-two small groups add 168 or 312 B at peak (at most 1.40%);
  six native-preserving fallbacks add 15 work units and 32 cumulative workspace bytes with unchanged reads/peaks.
  Fixed paired timings retain all five slower controls. No new state, cache, raw arrays or public contract is added.
- **Evidence:** [parameter-map qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/parameter-map-join-qualification.json) binds the earlier parameter,
  changing-membership, interruption, complete native/compiled-ARM, actual C/C++ and timing panels, including every
  slower group and distinct development failure. The [one-argument cohort](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/float-map-join-qualification.json) and
  [initial abs cohort](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/abs-join-qualification.json) retain their actual source/binary identities.

## Compact one-to-one result labels

- **Choice:** one-to-one projection with no included fields copies only retained labels. It removes empty values,
  conditionally removes the three reserved metadata names, then applies the existing `on`/`ignoring` predicate.
  Grouped and nonempty-include projections keep their existing replacement/removal path.
- **Ownership:** the existing accounted label vector grows with output fields rather than discarded input fields.
  A shared private field-copy helper preserves exact byte capacities and checked copy checkpoints. Public label
  types, complete pair keys, first-writer cache identities and independently owned output copies are unchanged.
- **Compatibility:** virtual reset precedes the original reserved-name preflight. A surviving empty name still
  reports its wrapped runtime error before matching can remove it. Existing reserved-removal callers share that
  same authority. Source order, cancellation/deadlines and partial-owner cleanup remain checked.
- **Boundaries:** contexts/catalog/provider metadata ownership and raw paging are unchanged. This targets retained
  projection capacity; input metadata, cache keys and collected output remain separate cardinality-dependent costs.
- **Evidence:** projection memory/error/cancellation controls, complete matching/include cases, actual derived
  empty-name expressions, discard-output statistics and source-bound whole-query comparisons.

## Single-series range head preparation

- **Choice:** the direct raw range-function branch skips step-kind collection and the accumulated-descriptor
  head sweep. Each physical series produces at most one optional value per tick; zero/one values of one kind
  cannot change a head summary. Generic multi-output preparation retains its existing bookkeeping.
- **Authority:** evaluation, parameters, initialization, label hashing, descriptor kinds/order, folds, diagnostics,
  clocks, statistics and roster publication keep their original owners and order. Kind changes across different
  ticks remain recorded independently. Meaningful work and final execution still poll cancellation/deadlines.
- **Ownership:** no cache, index, raw window, value array or public type is added. The removed one-entry scratch
  vector accounts for a small constant workspace reduction; raw paging is unchanged.
- **Boundaries:** other uniqueness and final replay costs remain. Removing this quadratic no-op scan does not
  make total preparation linear or reduce raw reads. Matched query timings qualify generated workloads only.
- **Evidence:** a complete-result/statistics/release work regression, retained native/mixed/generic/error/clock
  controls, and both-profile/page source-bound comparison and integration cohorts.

## Range preparation label uniqueness

- **Choice:** ordinary range-function preparation indexes descriptor positions with the existing accounted
  `PositionIndex` instead of scanning every earlier hash. The index stays local to the original duplicate-check
  phase and is discarded before roster sorting/publication.
- **Authority:** recompute each current label hash in its original order; compare only full hashes against
  immutable prior descriptor hashes. Unequal labels with equal hashes remain duplicates. Complete preparation,
  including later provider errors, still precedes duplicate detection.
- **Ownership:** release the finished collection index before allocating uniqueness metadata. Neither index
  owns raw samples or provider callbacks. The new table alone can exceed the old hash vector's size; whole-query
  memory benefit must come from measured lifetimes, not a smaller-table assumption.
- **Controls:** explicitly check cancellation after lookup before reporting duplicates or inserting a position,
  and after insertion. Rebuilds retain existing checked allocation/probing and cleanup.
- **Boundaries:** kind-aware streaming checks, delayed cleanup, generic merges and metadata-preserving functions
  keep their existing behavior. Hash collisions can still cause repeated probes; this is no worst-case linearity
  guarantee. Raw reads, numerical evaluation and public interfaces are unchanged.
- **Evidence:** [range uniqueness qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/range-uniqueness-qualification.json) records complete work,
  collision/error/control checks and both-profile/page comparisons, alongside current caller and Agent cohorts.

## Validated average acquisition reuse

- **Choice:** the initial ordinary raw-matrix average accumulates provisionally during acquisition. A successful
  float-only acquisition can omit its separate consuming traversal. Bounds must fit the current non-wrapping
  window; statistics projection, buffered windows and anchored reductions keep their original path.
- **Authority:** the original ordered average accumulator preserves compensation, overflow switching, NaN bits,
  signed zero and stale handling. Complete acquisition, page validation and the final control check precede read
  credit, finalization and publication. Generic reader callers still validate before invoking their helpers.
- **Histograms:** allocation state includes stale histograms. Populated native/mixed acquisitions retain consuming
  validation and its saved progress, with no repeated float accumulation. Later native arithmetic uses the original
  acquisition-then-consumption path, preserving failures and diagnostics.
- **Ownership:** reuse adds no raw samples, value array, backing store, cache or public interface. The existing
  page, stack accumulator and saved traversal state suffice. Callback errors remain tied to actual operations.
- **Boundaries:** wider private bounds can expose earlier-window values during acquisition; they retain ordinary
  consumption. This optimization targets physical reads and leaves other preparation and replay costs in place.
- **Evidence:** [average reuse qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/average-read-reuse-qualification.json) binds complete results and
  credits, saved-state comparisons, calibrated failures, C execution phases, memory and matched query measurements.

## Validated float rate acquisition reuse

Current instant-rate acquisition is documented under
[completed instant rate float windows](#completed-instant-rate-float-windows).

This section records the earlier acquisition-only qualification. Current zero-or-one-reset behavior
is documented under [single-reset correction ownership](#single-reset-correction-ownership).

- **Choice:** the initial ordinary `rate`, `increase` and `delta` float pass collects its existing endpoints/count
  during acquisition. After complete validation and terminal control, a pure-float acquisition can omit its
  separate consuming traversal. One private `FloatStep::scan` serves both float-rate callers; Avg and rates share
  the unchanged current-window/bounds certificate.
- **Arithmetic:** last-minus-first still precedes every chronological reset addition. Reset replay, raw/no-matrix
  calls, instant/extended rates, statistics projection, buffered/wrapping/wider windows and fresh evaluation/cache
  boundaries retain their existing paths.
- **Histograms:** allocation state includes stale histograms and earlier reached history. For populated histogram
  acquisitions, discard provisional float state and consume normally with the completed progress before later
  native/mixed handling. Generic helpers still run after acquisition validation.
- **Ownership:** existing fixed endpoint fields and their sample leases suffice; no raw array, value cache,
  persistent layout or interface is added. Failed acquisition may report two earlier local owned endpoint units,
  while useful reads stay zero. That reflects ownership timing, not extra heap allocation.
- **Cost:** fewer reads and allocation/view traffic do not imply lower peak RAM. The actual fixture text increases
  and all slower controls remain explicit; source-bound evidence is in the
  [rate acquisition qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/rate-acquisition-qualification.json).

## Histogram constructor key lookup

- **Choice:** a transient position index replaces repeated constructor lookup for larger classic histogram group
  sets. Up to two groups retain direct comparisons; third-group promotion uses their first-encounter positions.
- **Authority:** complete encoded label bytes define identity. Classic keys omit `le`; native correspondence uses
  complete labels after all classic groups are known. Hash collisions require byte comparison. Reset output labels
  remove empty values and cannot replace the original keys.
- **Ownership:** the index stores positions into existing keys and retires before plan publication. It adds no
  persistent plan field, key copy, raw value or history array. Whole-query peaks must be measured across lifetimes.
- **Controls:** checked lookup, promotion and replacement retain accounting and interruption checks. Explicit polls
  follow lookup/insertion and precede successful constructor publication.
- **Boundaries:** parsing, first group IDs, label preparation, separate passes, native/mixed semantics and later
  numerical/replay owners retain their behavior. Tiny-set lookup avoids unnecessary full hashing; larger collisions
  can still produce repeated probes.
- **Evidence:** [histogram key qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/histogram-key-qualification.json) records complete identity, parsing,
  cancellation and memory controls, current caller/Agent panels and matched measurements.

## Histogram active-group distribution

- **Choice:** temporary group-ID lookups replace repeated active-group discovery and native correspondence.
  Direct lookup through four groups avoids tiny-set tables. Discovery counts bucket references in existing ranges.
- **Order:** release discovery positions before label-based enumeration, then index surviving sorted groups.
  Checked prefix counts reserve the existing bounds buffer; source-order scatter preserves every bound bit and
  physical row ordinal before the pinned numerical sort. Skipped groups keep zero-length ranges at their offsets.
- **Native handling:** the first corresponding native suppresses an unskipped classic group and that native;
  later natives remain unchanged. Live-cache updates and annotations keep their existing phases.
- **Ownership:** use existing range fields for counts and write cursors, restore them before replay, and release
  both indexes before choosing values. No new persistent field or raw-value/history array. Small surviving sets
  retain ordinary distribution.
- **Controls:** discovery, promotion, prefix/initialization, scatter and restoration remain checked/accounted;
  interrupted partial state is discarded before completion.
- **Boundaries:** complete vector collection and later numerical/binding/derived replay remain. A deeper nested
  OR/projection range exceeded the live fixture client's timeout in both compared Debug Agents at that source;
  the independent historical throughput witness is retained separately.
- **Evidence:** [active distribution qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/histogram-distribution-qualification.json) binds exact
  pre-sort sequences, sparse/skipped/native/control cases, complete queries, caller/Agent checks and measurements.

## Ordered histogram streaming

- **Choice:** a histogram whose frozen binding order already equals canonical output order keeps one existing Step
  behind the descriptor adapter. This removes repeated full-vector construction per output row without a new cache.
- **Admission:** Quantile/Fraction scalar arguments must resolve to numeric literals. Require nonempty, complete
  one-to-one identity sources, matching full labels/hash/drop flags and single Float output heads. Invariant and
  boundary owners retain their ordinary route. Runtime admission requires `All`; other filters keep selected replay.
- **Publication:** certify after the histogram's own complete node finishing. Its own logical preparation starts
  with a new false Plan and is explicitly excluded at runtime. Ancestors may consume the finished child; stored
  child diagnostics and primary sample-unit owners remain authoritative. No discovery-completion credit is added.
- **Traversal:** each invocation still performs fresh full-vector discovery, ordinary Count/Native reads and actual
  child Done. Keep descriptor hash/head/drop normalization. Align sparse samples by their emitted canonical ordinal;
  an empty current tick drains normally. Vector forwarding retains the shared child, while ancestor truncation drops it.
- **Fallbacks:** dynamic scalar arguments, Quantiles, aliases/reordering, empty rosters and One/Ordinals/Contributors
  retain ordinary behavior, including no-match early exit. Numeric and physical bound order remain unchanged.
- **Emission:** outside own preparation, Quantile/Fraction reuse the binding ordinal already selected by `choose`.
  Checked subtraction/get and key/occurrence validation retain the missing-binding error. Dynamic and selected
  routes use the same identity; logical preparation and Quantiles retain their ordinary searches.
- **Duplicate proof:** canonical assembly merges equal hashes before certification. The complete singleton binding
  bijection therefore proves distinct hashes, allowing certified nonlogical emission to omit its seen buffer.
  Uncertified, plural and own-preparation routes keep hash-only duplicate handling. Poll after checked label copy
  before phase publication or fallback sample ownership, even when the hash walk is omitted.
- **Costs:** one Plan flag and a longer-lived existing Step, with no additional index or cache. Presence/group and
  other metadata searches remain. Measure peak, allocation traffic and useful/physical sample counts separately; no
  universal linear-work or lower-RSS claim. Procedure and finite evidence belong to
  the owning guide (old guide, section "Ordered histogram streaming").

## Direct classic quantile probes

- **Choice:** after the ordinary full quantile correction sweep, reuse existing prepared probes when raw/coalesced
  positions coincide and neither copied result repair flag is set. Repaired, coalesced and fraction cases retain
  their generic sweeps. Invalid-quantile, missing-infinity, short-group and zero-total exits stay with their owners.
- **Proof:** `groups == bounds.len()` makes sorted raw positions equal coalesced positions. Without precision or
  monotonicity repair, correction returns each original current count unchanged, including its bits. NaNs,
  infinities and signed zeros need no added restriction. Binary-search predicates and interpolation stay pinned.
- **Transition:** complete the original `finish_run/search/reset_sweep` first, then admit only the successful
  nonterminal total transition using `self.result`, not reset correction scratch. Redispatch at the generic loop
  top before indexing another Count. Remaining probes and endpoints still request fresh child values.
- **Ownership:** reset releases obsolete correction/count/previous sample owners and preserves total/result/rank
  state. Reuse is confined to this Replay at this instant. No field, buffer, index, cache or raw-value array is added.
  Logical source participation remains unchanged; actual numerical reads and resource traffic describe the new work.
- **Controls:** the complete first sweep retains input errors. Prepared traversal polls before its next action;
  cancellation after promotion releases all owners. Errors from remaining physical operations retain their existing
  precedence; the provider contract does not promise errors at omitted callbacks.
- **Evidence:** the owning guide (old guide, section "Direct classic quantile probes") describes complete
  helper/original, duplicate/repair/control, plural dispatcher, caller and finite whole-query qualification. Fewer Count
  requests do not by themselves establish lower peak RAM or general throughput.

## Completed set-input discovery

- **Choice:** eligible ordinary forward instant and range sets reuse active-input membership after both original child
  discovery streams exhaust. Owning preparation and nested ordered bodies share this private Plan owner.
- **Authority:** a cold pass retains full label/ordinal resolution and requires float, strictly ascending unique
  side-row positions. The bitmap includes suppressed inputs, not only returned outputs. Matching-signature
  duplicates remain legal; existing complete-byte signature IDs remain authoritative.
- **Eligibility:** raw nonextended selectors, transparent parentheses, prepared label projections and already
  qualified sets must share compatible resolved source/scope/producer grids. Original immediate-child aliases are
  checked before projections strip source ranges or move descriptors; actual owned side rows are checked afterward.
  Native/mixed, multiple, aliased, invariant, copied, wrapping and unsupported shapes use the original path.
- **Phases:** publication at Right-to-Begin certifies complete discovery, not successful binary emission. Warm
  reconstruction retains original side order, Begin, choice, selected/unverified rereads, duplicate/diagnostic
  completion and positive Vector truncation. Completed prefixes can omit the nonselected acquisitions described
  below; the original discovery-only cohort retained every reread. Pair replay still publishes only after Done.
- **Reconstruction:** warm discovery enumerates the existing membership words and their lowest set bits in ascending
  physical position. The actual left-side length maps positions across sides; final padding is ignored. Work and
  controls cover every word, including zero words, and every active row, followed by the existing final poll.
  No additional buffer or field is retained. Sparse reconstruction avoids inactive descriptor visits; dense
  reconstruction adds one work unit per bitmap word.
- **Final evaluation:** the successful end of roster preparation clears only set discovery snapshots. Both ordinary
  and standalone derived-matrix consumers therefore perform a complete first final discovery; eligibility and Pair
  state survive. Failed preparation drops its local state.
- **Ownership:** one exact existing ReplayKey and dense bitmap per eligible Plan, with accounted owners and old
  state released before replacement. No raw values, labels, pair mappings or history are cached. The replay enum
  occupies the existing vector niche, adding no persistent Plan/Step field or Replay size.
- **Controls:** allocation, capture, reconstruction, replacement, publication and clearing retain polling and work
  accounting. Kind/order ambiguity discards capture while continuing the original cold streams.
- **Limits:** selected/unverified acquisitions and histogram/projection replay remain independent costs. Reduced raw reads can
  add a small current-scope metadata allocation; whole-query workspace and timing require actual measurement.

## Completed set-operand prefixes

- **Choice:** one scalar frontier records the greatest successfully completed kept set ordinal at the current exact
  discovery scope. A targeted body in its original set-ordinal domain omits acquisition, value handling and label copying for verified
  nonselected operands. The requested operand is always acquired freshly; All bodies retain every value.
- **Authority:** discovery alone grants no prefix credit. Fresh acquisition, value presence, label copying, full
  hashing, seen bookkeeping and the terminal control check must succeed before progress advances. Choices visit
  kept rows in ascending flat left/right order; excluded matching rows need no operand credit.
- **Phases:** skipped operands reuse the immutable descriptor's canonical full hash and reconstruct the original
  seen and deferred-duplicate state. Raw construction and every label projection create that hash with the exact
  owned labels; copies and merges preserve the pair. Successful fresh emission validates those bytes before
  granting credit. This does not generalize to grouping hashes or arbitrary descriptors. Unverified prefixes/suffixes,
  selected errors, original Vector truncation and Finished checks retain their paths. No extra draining manufactures completion.
- **Scope:** initialization and advancement share one owner/filter predicate. Matrix bodies with bypassed ordering
  and the actual Matrix preparation owner retain their existing activation. A certified singleton set body may
  also activate directly in either mode when no ordered roster exists; its filter then addresses emitted set
  ordinals. A present ordering layer retains its original translation. Unfiltered Vector bodies and Pair activation
  remain unchanged. An inactive context cannot
  read or update progress. An eligible All context seeds success without skipping. Every skip/update checks the
  actual effective frame key; replacement, new discovery publication and preparation clearing reset progress.
  Ordinary Done without a pending owner preserves successfully completed All-body progress.
- **Ownership:** the scalar fits the existing replay enum payload on qualified native and ARM targets. A synchronous
  borrowed key/target context adds no persistent Step field, owned buffer, values, labels or history. Existing Pair
  layout/accounting and current-scope bitmap ownership remain unchanged.
- **Serial callers:** this representation relies on current production scheduling. Certified children are proper
  raw/projection/set descendants; parenthesis preprocessing does not redirect to ancestors. An outer OrderedRows
  frame is not a Binary Step and finishes or truncates its child before the next one. Preparation/final Machines
  run sequentially and reentrant queries own fresh Rosters. Key identity alone would not protect future overlapping
  same-Plan A→B→A Steps; shared/interleaved Rosters or ancestor redirects must revisit the certificate.
- **Controls:** fresh publication and skipped seen reconstruction poll after their accounted work. Interrupted
  queries discard their local state. Requested/unverified operands retain full hashing; warm bitmap/index
  reconstruction remains a separate measured cost. Helper-terminal cancellation is calibrated after actual seen
  reconstruction, independently of the enclosing loop's final work charge and completion poll.
- **Evidence:** [set prefix qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/set-prefix-qualification.json) binds meaningful acquisition/control
  failures, actual final sources/binaries, complete results, causal owners, integration and matched measurements.
  [Canonical skipped hashes](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/set-prefix-hash-qualification.json) separately binds the subsequent hash reuse,
  complete work-only regression, terminal seen control and unchanged measured reads/workspace.

### Direct singleton set bodies

- **Choice:** ordinary instant and equal-bound range clocks may pass the existing set certificate. Unequal-bound
  ranges with one effective tick already passed the old range restriction. Instant execution retains effective
  interval 1; public step 0 never replaces the replay key's evaluator interval.
- **Actual consumer:** classic histogram Count requests a singleton Vector child without bypassing ordering.
  When its descriptor output has moved to a parent, no ordered roster remains and Binary executes directly.
  Certifying an owner alone cannot reduce this work; the shared runtime predicate must admit this direct body.
- **Ordinal authority:** plain publication and projection moves preserve emitted set ordinals. If canonical
  remapping exists, entry creates OrderedRows before Binary initialization. The new condition requires both
  set certification and absent ordered metadata; it cannot skip that mapping or widen Pair replay.
- **Phases and memory:** retain complete cold discovery, preparation clearing, fresh requested and unverified
  values, original completion/truncation, duplicate controls and one accounted current-key snapshot. No values,
  history, cache field or persistent Step field is added. New instant metadata costs are measured explicitly.

## Instant set discovery

- **Choice:** ordinary instant and equal-bound range scopes use the same certified membership/prefix owner as
  eligible multi-tick sets. Instant execution keeps effective interval 1.
- **Direct body:** initialization and advancement recognize a certified set singleton with no ordered roster. A
  direct body needs a certified set and absent ordered metadata. Plain publication and projection moves keep its
  emitted set ordinal. With canonical remapping, entry keeps OrderedRows and its original source translation.
- **Unchanged:** Matrix/bypass and Matrix preparation-owner routes, Pair activation and unfiltered Vector
  truncation. Complete cold discovery, first-final preparation clearing, fresh requested and unverified reads and
  duplicate handling still apply. No raw values, history or persistent cache/Step field is added.
- **Qualification:** cover the direct singleton body as well as ordered Matrix consumers, in both name-removal
  modes. Instant scalar collectors store scalar results in `scalar`; range requests of scalar expressions produce
  matrix rows.
- **Evidence:** the `instant_set` case list and the C modes `--instant-sets-only` and `--instant-sets-delayed-only`;
  the earlier measurements (old guide, section "Instant set discovery").

## Copied grouping-label construction

- **Choice:** retained key-owning grouping consumers construct only the selected label fields through the existing
  checked filtered-copy owner. They share the exact selection predicate with in-place grouping.
- **Scope:** copied roster groups, quantile groups and temporary top-k group keys. Per-evaluation aggregate lookup
  now [borrows labels](#borrowed-aggregate-lookup-labels); the earlier four-path cohort keeps its source attribution.
  The roster branch that transfers owned descriptors still filters those labels in place.
- **Identity:** keep raw empty values and source order. `by` may explicitly select `__name__`; `without` excludes
  it. Ordinary `__type__` and `__unit__` fields follow grouping names. Binary result projection has different
  reserved-name/reset rules and does not define grouping selection.
- **Phases:** original grouping hashes, first hash matches, binding positions, full ranking descriptors,
  output reset, parameters, warnings and numerical operations remain in place.
- **Controls:** omitted label visits and retained byte copies remain checked and accounted. A final poll follows
  the last copy charge before the grouped key returns; interruption drops every partial copied buffer.
- **Limits:** copied keys avoid discarded payloads and input-sized unused outer capacity. Input metadata,
  output cardinality, full ranking labels and transferred descriptor capacity remain. This adds no raw-history
  cache, metadata provider, persistent view or query limit.
- **Evidence:** [copied grouping qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/grouped-label-qualification.json) binds the actual capacity red,
  final sources/executables, complete query measurements, interruption controls and containing-Agent checks.

## Parameterized aggregate preparation

- **Ranking:** prepare_rows computes the existing checked borrowed grouping hash at every raw field count.
  Its index stores hashes/positions; full input owners remain for selection, sampling and result labels.
- **Quantile:** the first key must miss and be retained, so it takes the original copied constructor. Later
  <=64-field keys reuse the existing raw-position mask and copy only misses. Above 64 fields preserve original
  copy/hash/lookup/drop-or-retain. Share copied construction with that fallback; no variable mask or retained field.
- **Contracts:** preserve raw empties/order/delimiter aliases, first labels, literal0 versus empty digest,
  hash-only identity, input buffers/ordinals/flags/kinds/sources, grouping-before-parameter validation and final
  publication. Failures consume inputs and release local groups/bindings/partial keys.
- **Controls:** retain 400 original causal scenarios/four exact regression bodies and 24 raw cases. Calibrate
  first-prefix work/acquisition before actual second-key hash/terminal/masked-copy and copied-fallback controls;
  second 64-field keys exercise raw bit63 with an empty value. Require complete-query original work/eight memory
  observations for all literal singleton quantiles and larger-field fallback cases.
- **Measured scope:** constructor acquisition, complete-query acquisition/peak, work, fixed timing, shared
  compiled helper code, linked size and transient layout are distinct. Preserve the initial fully qualified
  but unaccepted candidate and all slower controls; five extra work units do not explain an 11.360-microsecond elapsed cost.
- **Evidence:** [parameterized preparation qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/parameterized-preparation-qualification.json) binds
  current native/foreign/original/reducer/literal/default C/C++ outcomes and exact historical attribution.
  No public language/ABI/provider/contexts/storage/math/dependency/default/cap change or universal throughput claim.

## Prepared grouping key ownership

- **Choice:** retained-source preparation hashes <=64raw label fields while recording the existing named-first
  selection in one transient u64. A miss consumes those raw-position bits in checked copying; a hit keeps the
  first owned key. Above64fields retain original copy/hash/probe and hit cleanup, with no query cap or variable
  selection array. The consumed-input transfer branch stays byte-identical.
- **Identity/provenance:** retain raw empties, source order, delimiter aliases, literal-zero versus empty digest,
  hash-only first labels and encounter order. Record every canonical child ordinal, including hits; source
  binding ordinals are different. Zero/singleton/plural contributor proof semantics stay unchanged.
- **Control/ownership:** share checked predicate/digest with ordinary group_hash through a static no-op observer.
  Hash/copy/index/replay/final publication remain checked. Miss copy keeps raw-count capacity hint and final
  poll. Its borrowed source cannot outlive local preparation; no permanent field or metadata owner is added.
- **Measured trade-off:** first candidate's repeated unique-miss selection caused a retained5.615percent fixed
  follow-up slowdown; it was not accepted. Refined selection-word path reuses those decisions, while >64fallback
  keeps exact original work/memory. Record constant transient layout, shared ordinary compiled code, every
  slower row and linked size cost. Constructor acquisition, query peak and RSS are different quantities.
- **Evidence:** [prepared grouping qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/group-preparation-qualification.json) retains the causal old
  constructor failure, complete raw/contributor/0–128-field/control checks, native/installed foreign/C/original/
  reducer-policy/literal outcomes and fixed timings. Original strict differences and failed test reference
  remain separate. No public language/ABI/storage/provider/math/dependency/default or implicit cap change.

## Borrowed aggregate lookup labels

- **Choice:** ordinary aggregate receive hashes selected immutable sample labels directly. The existing prepared
  group remains the owner of its grouping labels; lookup needs no copied key or diagnostic view array.
- **Identity:** use the same `by`/`without` predicate and source-order name/255/value/255 encoding as owned keys.
  Keep raw empty values and hash-only first matches, including delimiter aliases. No grouping and `by()` use
  literal zero; other empty selections retain the ordinary empty digest. Full-label identity encoding is separate.
- **Diagnostics:** after `Group::add` and diagnostic-node/builder gates, borrow the checked metric name directly
  as the annotation argument. Child-span resolution follows it. Sample labels remain alive and unchanged;
  annotation formatting consumes their bytes synchronously. Native operation errors retain their earlier phase.
- **Controls:** check/count examined labels, checked grouping-name comparisons and selected hash chunks. Poll
  after the final charge. Removed copies remove actual copy work; checked warning lookup can add comparison work.
- **Ownership:** prepared copied/transferred descriptors and ranking labels retain their existing owners.
  [Aggregate-result borrowing](#borrowed-aggregate-result-labels) handles finalization separately. Lookup adds no
  retained field, metadata provider, shared-label owner or raw-history array.
- **Evidence:** [borrowed lookup qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/borrowed-aggregate-qualification.json) records exact complete
  operator/reducer results, selected C/target owners and actual whole-query allocation, timing and linked costs.

## Borrowed aggregate-result labels

- **Choice:** ordinary `Group::finish` borrows clean immutable roster labels through the existing private
  borrowed/owned representation, generalized as `SampleLabels`. Copies occur at real ownership boundaries.
- **Normalization:** numerical and native-histogram finalization precede the checked empty-value scan. An empty
  raw value enters the existing copied/reset fallback; clean labels retain the original frozen owner. Group
  hashes, source order, first matches and final output identity remain unchanged.
- **Lifetimes:** evaluated samples and retained actions use the frozen roster lifetime independently of a mutable
  `Machine` frame. Short replay borrows stay short. No unsafe lifetime extension or provider borrowing is added.
- **Mutation:** borrowed no-op reserved removal validates the initial name and scans without copying. Actual
  removal materializes checked/accounted ownership, then applies existing policy. Owned removal keeps its path.
  Failed materialization retains the original borrowed owner; partial copied buffers retire normally.
- **Retention:** existing-descriptor lookup precedes materialization. New descriptors and `count_values` own their
  labels. Conversion failure after provisional index insertion discards that complete local preparation owner.
  Selector, mutable-cache and ranking producers keep their existing owners; public collection remains
  independently owned after query/provider/internal lifetimes end.
- **Resources:** no raw-history array, global metadata cache or shared heap owner is introduced. Checked scans and
  copies account actual work; allocation traffic, peak bytes, layouts and linked code costs are separate measures.
- **Evidence:** [aggregate-result label qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/aggregate-result-labels-qualification.json) binds meaningful
  ownership/interruption controls, complete expressions/reducers, actual C consumers, three-target layouts and
  matched query measurements. Historical attempts retain their own source identities and dispositions.

## Borrowed projection-result labels

- **Choice:** productive `State::Labels` emission borrows exact immutable prepared descriptor labels through
  `SampleLabels`. It does not apply aggregate empty-value normalization to projection bytes.
- **Phases:** the original binding lookup finishes before terminal control and borrowed publication. Name flags,
  output ordinal and source clocks retain their existing meaning.
- **Lifetime:** the frozen roster outlives Machine frames, re-entry and pending values. Actual mutation and retained
  descriptors or public results keep their existing checked/accounted materialization and failure cleanup.
- **Resources:** no new field, heap owner, metadata provider or raw-history array. Allocation traffic, query peaks,
  elapsed engine time and linked code size remain separate measurements.
- **Evidence:** [projection-result qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/projection-result-labels-qualification.json) binds complete
  expressions, actual native C owners, focused ARM executions and all slower/memory/code-cost rows. Compressed
  query captures retain raw/compressed hashes; resource baselines match page, target and profile.

## Borrowed binary-result labels

The later [certified pair lookup](#certified-frozen-pair-label-lookup) avoids repeated operand hashing
only in an active certified frontier; this section retains its original qualification scope.

- **Choice:** Set results borrow immutable side-descriptor labels; frozen Pair cache hits borrow the exact entry
  labels through existing SampleLabels. Mutable preparation hits/inserts retain owned labels. No new field,
  shared owner, representation or cache is added.
- **Identity:** retain exact frozen bytes, including empty values. Aggregate normalization does not apply here.
  Undelimited keys, complete-key collision checks, first-writer results, false comparisons, source ordinals,
  name flags, hash-only duplicates and cardinality remain unchanged.
- **Phases:** poll at the replaced Set copy and after successful frozen lookup. Missing-key errors retain their
  earlier phase. Hashing, reservation, values, diagnostics, seen tracking and successful replay credit stay intact.
- **Pair cache keys:** one lookup owner validates/hashes both complete borrowed operand streams before probing.
  Ordinary entries retain original-side row positions in one immutable Plan; same positions prove identity only
  after validation/hash. Different positions compare flattened fields across splits. Exact Encoded fallbacks
  compare canonical prefix/payload bytes to exhaustion. Preserve raw empty/opaque fields, many/one order,
  collisions, first false/true writers and terminal controls. Transient matching signatures use the separate borrowed owner below.
- **Filled ownership:** matched synthetic operands retain an accounted boxed encoded vector, constructed before
  projection/output copy/insertion. Ordinary entries retain no operand-byte copy; preparation hits materialize
  only independent output labels. Mutable-to-frozen handoff stays with the same Plan/node. No metadata provider,
  raw history, source-label validation assumption or public interface is added.
- **Costs and proof:** [compact operand-key qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/operand-key-qualification.json) retains actual
  preparation retention/hit controls, complete fill aliases and partial cleanup, 13,152 original/before outcomes,
  actual native callers, portable layouts and every measured memory/latency/linked cost. Compact ordinary entries
  trade 24/16 B header savings for one extra 72/48 B allocation on filled entries: net 48/32 B before capacities.
  The [earlier frozen-key checkpoint](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/frozen-pair-key-qualification.json) retains its historical attribution.
- **Fresh Pair digest:** reuse the first successful full 64-bit result hash after reservation. Labels remain
  immutable until emission; false filtering still follows the original hash/reservation. Seen/prefix/pending
  checks remain. Set hashes once, without moving any observable work or fallible phase. This is a local tuple
  value, not a retained cache. See fresh Pair result digests (old guide, section "Fresh Pair result digests").
- **Lifetime:** the frozen Plan outlives evaluated samples and Machine frames/re-entry. OrderedRows keeps its
  conditional canonical replacement; real mutation, retained descriptors and public output materialize independent
  checked/accounted ownership. Borrowing never reaches the mutable preparation RefCell.
- **Evidence:** the binary-result procedure (old guide, section "Borrowed binary-result labels") and its finite
  qualification bind causal ownership failure, complete original outcomes, terminal controls, actual native C statistics
  and matched memory/timing/linked costs. Fixture statistics, foreign focused execution, query allocations and actual
  default-library/live throughput retain their distinct scopes.

## Borrowed matching-signature labels

- **Choice:** temporary signature keys borrow immutable Side label fields during Plan construction. A complete
  filtered sized-field digest validates selected incoming fields before probing. Contiguous selected spans avoid
  repeated predicates; interior omissions use independent fallible cursors. Do not normalize raw empty/opaque
  fields, reorder fields or substitute grouping's delimiter hash.
- **Reuse:** one named-first raw-name predicate serves matching encoding/views, matched-label filtering and the
  three grouping callers. Keep append exclusion/None branches, matched reset, grouping's literal-zero hash and
  caller control/work phases in place. Projection uses different semantics and retains its own predicate.
- **Ownership:** disjoint row/signature field borrows allow the sides to keep their label owners while signature
  arrays grow. Drop temporary views/index before sides move. Preserve first physical IDs, complete collision
  checks, index-before-signature publication and partial/terminal control cleanup. No view escapes construction.
- **Costs:** actual key headers become32/24 B native64/ARM32, replacing56/40 B and per-key byte buffers. All72
  constructor controls pass with width-independent acquisition. Whole-query peaks remain unchanged in the13,152
  binary pairs;11952reduce allocation traffic. Default C text grows28960/424 B release/size. These are explicit
  traffic/code trade-offs, not a universal reduction of resident memory or proof of throughput.
- **Evidence:** the procedure (old guide, section "Borrowed matching signatures") and
  [finite qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/matching-signature-qualification.json) retain original/before/literal outcomes, native C
  statistics, portable controls, layouts and every timing/resource/linked cost. Existing caps remain disabled.

## Completed vector-sort publication

- **Choice:** after the original numeric or label sorting callback completes, duplicate validation retains the
  direct pairwise path through 32 eligible inputs. Larger permutations use the existing accounted position
  index, storing physical input positions and comparing the descriptors' cached full hashes.
- **Identity:** duplicate equality remains hash-only, including unequal labels with the same hash. Numeric
  sorting admits float inputs; label sorting also admits native histograms. Lookup never changes the permutation.
- **Phases:** child scans, string validation and comparator acquisitions finish before duplicate validation.
  Delayed name removal bypasses this validation only when start and end are equal. Range warnings retain their
  original phase. A decisive duplicate still precedes cancellation caused by that comparison's work charge.
- **Ownership:** the temporary lookup retires before the terminal control check and snapshot publication. The
  publication checkpoint retains the existing permutation and exact time/start/end/step/position key. Same-key
  hits and invalidation keep their behavior. That change adds no raw values, history or Plan field; the subsequent
  completed-emission certificate below adds scalar delivery state.
- **Tradeoff:** the lookup reduces repeated hash comparisons but adds temporary allocations. Whole-query peaks,
  allocation traffic and elapsed time require separate measurements. Hash probing has no universal linear bound,
  and the cutoff is a measured private policy rather than a proven optimum.
- **Evidence:** the vector-sort qualification (old guide, section "Completed vector-sort publication") binds the
  actual owner regression, source phases, collision/gate/cache/error/interruption controls, complete outcomes and
  containing-Agent qualification.

## Completed vector-sort emission

- **Choice:** one snapshot-owned progress word distinguishes no credit, a successfully delivered contiguous
  permutation prefix, and successful full `Done`. Root consumers require full Done after the terminal control check.
  Nested singleton consumers may reuse a prefix after the Machine completes its filter check, before a parent can
  truncate that body. Sorting order or an uncompleted handoff grants no credit.
- **Eligibility:** only positive forward ranges with unequal bounds and an unchanged direct unique-float selector.
  Raw uniqueness, single-source/head/kind metadata, canonical correspondence and effective source/scope/producer
  grids must agree with the prepared evaluator header. Both bare and nested eligible sorting calls use the proof;
  computed sort inputs, shifted/modifier, instant, native/mixed and uncertified shapes keep ordinary evaluation.
- **Preparation:** install the certificate after each sort node completes its own output, projection and statistics,
  before parent consumption. After all preparation Machines drop, clear progress through the existing roster loop.
  Retain the permutation/key/certificate, including unequal bounds with one effective tick; final delivery starts cold.
- **Reuse:** root bodies keep the first complete operand traversal, including the suffix after provisional output.
  Nested bodies skip only previously delivered nonselected permutation positions; selected values are freshly acquired,
  and unvisited suffixes keep normal reads and failures when reached. Physical input positions, catalog ordinals and
  canonical output ordinals remain distinct. Sparse/absent targets create no extra selected read.
- **Ownership:** one Plan eligibility bool and one snapshot `AtomicUsize` replace the former snapshot bool without
  changing measured layouts. Positive values are contiguous prefix lengths; `usize::MAX` alone means successful Done.
  There is no new Step field. Snapshot/Strong thread traits remain intact; the Plan is serial. An old live owner
  credits its exact snapshot and cannot grant progress to a replacement or reduce later progress.
- **Memory:** no raw values, history, membership array or cache is added. The borrowed schedule proof still creates
  no temporary evaluator. The nested-prefix panel preserves all measured whole-query workspace peaks and reduces
  allocation traffic on eligible cases. These counters do not establish process RSS or a universal work bound.
- **Evidence:** [root emission qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/sort-emission-qualification.json) retains its original complete-query,
  terminal, failure and containing-Agent identities.
  [Nested-prefix qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/nested-sort-prefixes-qualification.json) separately binds preparation reset,
  sparse/nonmonotone owners, all prefix interruption boundaries, actual suffix and selected failures, complete
  native/ARM results, layouts, C/C++ callers and finite timings, including slower controls.


## Scheduled derived quantile rank traversals

- **Choice:** only a scheduled, dry `Kernel::Quantile` in its existing Rank phase may reuse validation as the
  consuming traversal. Capture that condition before visiting samples. Reuse the literal two-lane radix selector;
  preserve its ordered keys, signed-zero/NaN origin handling, interpolation and fixed integer state.
- **Phases:** classify provisionally during the dry visitor, await the complete child driver and `Reader::Done`,
  then update the existing dry/complete flags. The next ordinary advancement keeps its control checks, Reader
  reset/drop and `finish_pass`. The final visitor alone grants no completion. A failed driver discards query-local
  provisional counters; no rank, backing or output is published from that pass.
- **Accounting and control:** the Rank-only entry adds no poll, allocation or returned error. It charges actual
  float/native/stale samples by 4/1/0 work units immediately and reuses the existing selector charges. This traversal
  reuse does not apply to ordinary receive or MAD. Partial failures retain actual work without deferred `4*N` arithmetic.
- **Diagnostics:** preparation owns completed child/root annotations. Internal scheduled replays suppress their
  own builders; removing a second internal traversal removes no observable message. Preserve the remaining child
  diagnostic drain for errors and cancellation. Mixed native notes and classic nonmonotone fallback controls
  compare full kinds, spans and occurrences through accepted results.
- **Ownership:** add no Step field, sample retention, page cache, metadata owner or history array. Completed
  membership bounds counters under the existing repeatable-input contract. Provider backing and logical samples
  keep their existing owners; generic histogram probes follow the type-union exclusion documented below.
- **Evidence:** [rank traversal qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/quantile-rank-traversal-qualification.json) retains the meaningful
  growth red, complete driver/control failures, final-source and byte-equivalence identities, both native profiles,
  compiled ARM owners/queries, real C/C++ callers, all required reducer/temporal outcomes and warm paired timings.
  Finite source-bound evidence does not prove every input or globally optimal performance.


## Exact rank work accounting

- **Choice:** the shared temporal quantile/MAD selector uses one existing `work(3)` call in place of three
  non-failing `work(1)` calls. The call remains after shift/mask construction and before ordered-key classification.
- **Preserved phases:** no control, callback, allocation or returned error separates the original charges.
  Retain the caller's fourth work unit, finish-pass variable charges and every existing interruption boundary.
  Do not batch charges across fallible or control-sensitive operations.
- **Arithmetic:** literal key/digit/lane operations, numerical values, MAD deviations and operation order stay fixed.
  Work uses the existing saturating counter and sticky-overflow owner. No deferred `3*N` computation is introduced.
- **Observability:** completed totals and interruption at the next poll are unchanged. A concurrent snapshot can
  skip former intermediate within-helper work+1/work+2 totals, as with other existing `work(amount)` calls.
- **Ownership:** no field, array, allocation, cache, raw history, metadata owner, cap or ABI/storage/default change.
  Source-derived savings are two mutex acquisitions per classified float; whole-query benefit requires measurement.
- **Evidence:** [work-accounting qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/rank-work-accounting-qualification.json) binds original-charge
  invariant tests, exact complete results and nonelapsed observations, native/compiled-ARM/C owners, retained
  reducer/temporal panels and every warm timing group, including slower controls.


## Early completion of temporal ranks

- **Choice:** a whole successful replay may finish uniform populations or skip proven constant groups of key bits.
  Retain two fixed counter tables, both ordinary rank/control validations and the sixteen-pass final fallback.
- **Representation:** reuse full per-lane normalized representatives, masked admission and seen bits. One byte
  starts at 64 and records the exact minimum common leading length within the admitted lanes. A zero key is valid.
- **Continuation:** reconstruct the selected counted digit first, clearing lower bits. Jump only when the shared
  length proves more than the ordinary next nibble, bounded by nibble 15; only then fill bits from representatives.
  Without a true jump, a first representative can have an unselected digit. The final nibble returns reconstructed
  keys without asking for another pass.
- **Completion:** both rank/control checks and whole child/Reader success precede publication. A single uniform
  lane, partial driver or final visitor grants no completion. Preserve current-pass errors and cancellation.
- **Numerics:** normalized keys do not supply NaN payload/zero-sign provenance. Membership, ordinal Fetch,
  provider-owned exact sort backing, MAD deviations and interpolation retain their operation order and owners.
- **Accounting:** receive retains infallible `work(3)` and caller control boundaries. Extra leading-zero instructions
  are CPU cost, not new logical work units. Fewer physical passes may reduce reads/work without changing logical
  queryable totals. Omitted future replay callbacks are not a fixed physical-roster contract.
- **Controls:** preserve old adjacent/subnormal/clipped numerical cases as acceleration controls. Genuine `q=0` prefix
  and majority-zero MAD ladders retain all 16 rank passes and 33 MAD scans, late faults and clipped seek targets.
- **Ownership:** the two state bytes reuse measured padding. Selector, both medians, Kernel and enclosing Step/Frame
  sizes stay unchanged on AMD64/ARM32/ARM64. No new allocation, raw/history cache, backing policy, cap or public
  contract. Type sizes do not establish whole-function stack or process RSS bounds.
- **Evidence:** [common-prefix qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/rank-prefix-qualification.json) binds complete original/native/foreign/C
  results, generated page-bounded growth, no-jump and accelerated timings, and every memory/linked-code cost.
  [Uniform-only qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/rank-completion-qualification.json) remains the historical comparison cohort.


## Received-page accounting

- **Choice:** credit one received page and its sample count under one existing query observations guard.
  Preserve pages-then-samples order, independent saturation, sticky overflow and the existing usize-to-u64 cast.
  Exact maximum is not overflow; a zero-sample call still increments pages. No deferred aggregate is used.
- **Phases:** generic and C adapters keep their existing outer validation and Adapted exclusion. Accepted pages
  remain counted before later nested conversion, validation, consumer failure or cancellation. Invalid outer
  pages and early metadata/zero-maximum errors keep their existing no-credit behavior.
- **Observability:** a concurrent snapshot can skip the former pages-only intermediate state inside one call.
  Completed totals, next callback/control observations and poisoned-lock recovery remain unchanged.
- **Ownership:** add no field, allocation, cache, raw history, metadata owner, cap, ABI, storage or default change.
  Source-derived savings are one mutex acquisition per credited page; work units are not lock counts.
- **Evidence:** [page accounting qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/page-credit-qualification.json) preserves old-runtime invariants,
  exact complete queries/nonelapsed observations, current native/compiled-ARM/C owners, the original failed
  baseline reader and all warmed timing groups, including separate affinity/identical-binary controls.
  Engine-accounted bytes and shared-host timings have finite scope.


## Exact C label-descriptor capacity

- **Choice:** retain per-series copied label descriptors and borrowed provider bytes. Supply the already-known final
  count as an advisory hint to the shared private vector grower. Clamp only excess geometric growth; required size
  still wins and existing capacity never shrinks. A const policy selects the original formula for ordinary growth;
  its original push body and the untracked allocator path remain. Hint arithmetic belongs only to the hinted policy.
- **Phases:** keep per-label poll, work, name/value validation and push, plus the terminal poll and existing cleanup.
  Full early reservation would allocate unused suffix capacity before later field errors; the online hint avoids it.
- **Evidence:** [capacity qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/label-descriptor-capacity-qualification.json) records five improved native
  retained-capacity groups, including nine labels 512→288 bytes, 17 labels 1,024→544 bytes and a separate nine-label
  terminal-cancellation peak 768→544 bytes. All 17 error/cancellation phases retain work and cleanup. The 64 selected
  Debug units, twelve optimized native/ARM C/C++ callers and ordinary-query controls have explicit finite scope.
- **Boundaries:** this adds no stored field, public method, metadata provider, raw-history array or configured cap.
  Stronger descriptor-array immutability would require a separate provider contract; this change retains the existing
  copied pointers and lifetime rules. Measurements cover requested engine bytes, not allocator overhead or RSS.

## Bounded owned-label copies

- **Choice:** required full copies capture the exact iterator length; filtered copies use the input count as an
  upper bound. Feed the existing incremental hinted push after the original work check and name/value copy.
  Preserve the terminal check, one predicate visit per reached label and independent result ownership.
- **Coupled insertion:** when a copied array fills, the two local mutable append sites choose the next ordinary
  power-of-two boundary, minimum four. Compact 3/9/17-slot copies grow to 4/16/32. Shared vector growth, ordinary
  initial growth, untracked fallback, byte-copy/swap/control/error phases and existing larger capacities remain.
- **Reason:** exact byte buffers still left spare outer descriptors. Copy-only clipping exposed later 9→18 and
  10→20 mutable growth; the local insertion rule removes that measured retention regression without a global policy.
- **Evidence:** [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/owned-label-capacity-qualification.json) and
  complete measured scope (old guide, section "Bounded owned-label copies"): 1,032 native pairs preserve complete
  outcomes and
  nonmemory/nonelapsed observations. Workspace peaks fall in 852, retained results in 750, with no measured increase.
  The 64-series/17-label case reduces Workspace peak 237,480→145,320 B and retained Result 224,064→131,904 B.
- **Tradeoffs:** all 20 timing groups remain, including 13 slower medians; native fixture text grows 32,128/480 B in
  release/release-min. No universal lower-peak, faster-runtime, Agent-size or RSS guarantee follows. Existing contexts
  ownership, raw paging, public interfaces, dependency set and disabled caps remain unchanged.


## Scheduled selector label ownership

- **Choice:** keep ordinary borrowed selector copies. Move the already-owned scheduled point labels and existing
  sample lease through one shared private completion helper. Remove only scheduled label views and the second
  deep copy; the initial source copy remains.
- **Phases:** retain selector identity/take-once guards and logical sample accounting, then explicitly check control
  for present and absent points. Ordinary `None` remains lazy; ordinary `Some` keeps checked copying. Clock/name
  completion, scalar parameter ordering, scheduling eligibility and the second diagnostic drain remain unchanged.
- **Reason:** a consumed private scheduled point has no external label borrower. Copying it again provides no
  additional lifetime guarantee. Moving the existing owner avoids allocation and byte-walk work without retaining
  raw samples, adding state or changing a callback lifetime.
- **Evidence:** [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/scheduled-label-transfer-qualification.json) and
  measured scope (old guide, section "Scheduled selector label ownership") record 1,656 native and 1,104 compiled ARM
  complete
  comparisons, 654 native units/profile and actual C/C++ consumers. Workspace peaks fall in 864 pairs; allocation
  traffic/work fall in 1,218, with no measured increases. Other memory kinds and exported native counters match.
  Basic sample statistics are compared separately in 384 scheduled native C pairs; the JSON fixture omits them.
- **Tradeoffs:** all 20 timing groups remain, including five slower medians. The 64-series/17-label map improves
  1.28–1.34×; the 32 KiB-label release-min case slows 3.55%. Native fixture text grows 528/944 bytes. No universal
  lower-peak, faster-runtime, Agent-size or RSS guarantee follows. Public interfaces, contexts authority, raw paging,
  dependency set and disabled caps remain unchanged.

## Scheduled evaluator frame reuse

- **Choice:** move the metadata-only scheduled reader's already-held frame allocation through a shared fresh
  constructor. Every point reruns `Frame::new` and all Machine defaults. Return only drained capacity no larger than
  the donor; discard grown capacity without eager replacement. The separate raw reader retains its required frame.
- **Phases:** take frames and annotations into the callback before fallible work. Keep parameter/index/filter/
  selector/control/statistics phases, the visitor and second diagnostic drain. Release unused selected points before
  returning empty storage; errors and panics drop active state before provider unwind. No raw values survive reuse.
- **Evidence:** [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/scheduled-frame-reuse-qualification.json) and
  measured scope (old guide, section "Scheduled evaluator frame reuse") retain the old-runtime allocation failure,
  fresh-state/
  growth/page/failure controls, 1,836 native and 1,224 compiled ARM original comparisons, 657 native units/profile
  and actual C/C++ consumers. Workspace peaks fall in 1,296 native pairs and allocation traffic in 1,374; none rises.
- **Tradeoffs:** the 256-tick map halves allocation traffic but lowers workspace peak by only 960 bytes. Shared-host
  timings establish no throughput gain; all 20 groups, including nine slower medians, remain. Native fixture text
  grows 41,008/2,976 bytes in release/release-min. No Agent-size or RSS result follows. Ordinary constructors, contexts
  ownership, paging, interfaces, dependency set and disabled caps remain unchanged.

## Completed mapped rate join discovery

- **Choice:** extend the existing binary operand proof through pure Float functions, vector/scalar operations,
  unary expressions and parentheses ending at the ordinary direct range-rate proof. Both terminals use the existing
  `RangeFunction::Rate` class: `rate`, `increase`, `delta`, `irate` and `idelta`. One private predicate retains the
  established `rate` short circuit before typed classification; its registered-name membership is tested. Return immediately for
  already-supported raw, earned-marker and direct rate-family operands. Share the existing wrapper-purity predicate;
  preserve its scheduled caller's child, earned-marker, then scalar-purity order.
- **Authority:** use the original output header for producer/source/scope grid checks at every effective wrapper.
  Keep fixed/invariant/matrix exclusions and the direct rate-family arity, selector, extended-window and checked endpoint
  rules. Resolve left before right and propagate interruption immediately. Window outputs receive no raw-point marker.
- **Evaluation:** the existing Pair requests the original operand ordinal and evaluates its complete subtree,
  including fresh scalar parameters. Full successful cold discovery, Float/source/head/alias uniqueness, exact
  scope keys, matching cardinality, diagnostics and cancellation retain their existing owners. Grouped joins can
  use the same existing proof; unsupported transformations keep ordinary evaluation.
- **Memory:** no raw value, history, new cache or Pair representation is added. Newly eligible queries can use the
  existing accounted Pair maps and one-step membership bitmap; their small-query peak cost must remain visible.
  Lower cumulative allocation traffic does not imply lower peak memory or process RSS.
- **Original mapped-rate evidence:** [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/mapped-rate-join-qualification.json) and
  measured scope (old guide, section "Completed mapped rate join discovery") bind complete pinned expressions, the
  causal
  old-runtime work regression, calibrated source/output failures, actual C/C++ consumers and optimized timings.
  Public interfaces, contexts authority, storage, raw paging, dependencies and disabled caps remain unchanged.
- **Family evidence:** [range-rate qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/range-rate-join-qualification.json) and the
  measured scope (old guide, section "Completed range-rate join discovery") separately bind all five numerical
  dispatches,
  mixed-family joins, resets and typed-tail behavior. Numerical and diagnostic owners remain unchanged; equal-function
  ratios alone do not establish correct dispatch. Earlier rate-only measurements retain their original identities.
- **Measured result:** 804 native comparisons, 18 supplemental candidate boundary outcomes, 536 compiled ARM
  comparisons, 659 native units/profile and actual C/C++ consumers pass. Four 64-pair mapped shapes improve
  9.3–13.2× in the fixed shared-host timing panel; no live DBengine or concurrent-throughput claim follows.
- **Tradeoffs:** 96 of 804 workspace peaks rise by at most 312 B; 42 allocation-traffic observations rise by at
  most 64 B and 60 work counts by at most 18 units. The representative clamp workload lowers work, reads and
  allocation traffic while keeping its peak unchanged. Fixture `.text` grows 1,600/720 bytes in release/release-min.


## Completed per-series fold join discovery

- **Choice:** both direct and mapped ordinary-window terminals share `is_replay_window_function`. Preserve the
  established `rate` fast branch and classify other names through the existing `RangeFunction` owner. Admit
  per-series Fold functions alongside Rate; exclude `absent_over_time`, whose actual evaluator produces a global
  synthetic row. Numeric reducers keep their existing scalar/temporal owners.
- **Boundaries:** retain every original arity, selector, effective clock, invariant, fixed-time, extended-window
  and checked endpoint guard. Full successful cold discovery and the Float, source, head, hash, exact-key and
  cardinality checks remain authoritative. Failed certification uses the ordinary path.
- **Values and names:** Pair evaluates the original subtree and physical series ordinal, including fresh selected
  reads. First/Last preserve names; optional timestamp functions require their explicit parser options. No raw-point
  marker, retained history, new cache, Pair layout, provider, metadata, storage or ABI change is introduced.
- **Evidence:** [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/fold-join-qualification.json) and
  measured scope (old guide, section "Completed per-series fold join discovery") bind distinguishing complete original
  outcomes,
  optional positive paths, global absence, mixed/native states, failure phases and actual C statistics. Single-ID
  boundary controls establish clock/fallback outcomes; they cannot install a multi-row Pair.
- **Costs:** reuse existing membership metadata. Small-query peaks may rise; allocation traffic, tracked peaks,
  fetched samples and timings are reported separately. Neither reduced work nor allocation traffic proves lower RSS.

## Grouped aggregate contributors

- **Choice:** ordinary aggregate operands retain accounted group-to-child output ordinal membership, built during
  existing label projection. The existing hash-only grouping authority, alias unions, first labels and source order
  remain unchanged. Membership retains identities; values still pass through the original reducers.
- **Admission:** the initial cohort builds the private plan along eligible root arithmetic/comparison operand paths,
  including admitted Float maps, ordinary nested aggregates and supported raw/window leaves. Keep the actual Float output,
  cardinality and complete Pair proof. The aggregate certificate never grants a one-raw-point scheduling marker.
- **Histogram consumers:** each visited `histogram_quantile`, `histogram_fraction` or optional
  `histogram_quantiles` seeds demand from its resolved vector argument. Demand travels on the existing accounted
  preparation-task stack through ordinary aggregates and supported maps; scalar/string parameters, unsupported
  edges, invariants and
  clock boundaries stop propagation. An inner histogram seeds its own local demand independently of outer wrappers.
  The existing selector/grid proof still controls each plan. Pair-only Float/cardinality restrictions remain with
  joins; native/mixed histogram consumers do not inherit them. No persistent per-node context array is added.
- **Ordered scalar maps:** an unequal-header Vector Binary/Call can seed the same demand at its own visited
  boundary, after existing activation and specialized error handling. The existing pure-map/Float proof resolves its
  vector edge. Invariant, boundary, source/scope grid and aggregate leaf/producer checks still apply. Unary/Paren
  only propagate inherited demand. Nested sum/scalar consumers of All can contain ordered children that select rows;
  admission therefore belongs to each eligible map, rather than only the root. There is no additional Task field
  or persistent node context. The procedure and costs (old guide, section "Mapped group contributors") distinguish added
  membership metadata from saved repeated label work.
- **Label projections:** ordered `label_join` and `label_replace` seed the same demand from their resolved vector child,
  including instant/equal-header consumers. Preserve label-argument preparation and each child's existing
  clock/ordinary-group/supported-leaf guards; label calls remain excluded from global numeric-map classification.
  Original ordinals and merged aliases select contributors without caching aggregate values or raw history. The
  procedure and measured costs (old guide, section "Label projection group contributors") include complete
  cold/selected/ next-clock failure controls, singleton/merged setup costs and the retained incomplete large baseline.
- **Completion:** a full child traversal must reach successful Done for the exact clock before membership filters
  later requests. Clear preparation credit before final delivery. Singleton group lookup is direct; nested requests
  use sorted/deduplicated accounted ordinal unions without changing arithmetic traversal order. RefCell borrows stay
  inside each operation and nested plans own different active unions.
- **Ownership and failures:** selected values follow ordinary acquisition and existing completed-window folds,
  except the separately admitted completed singleton Float reduction described below. Preserve cold nonmember
  failures, genuinely read warm selected failures and provisional output cleanup.
  Exact-key changes force full traversal. Contributor membership itself owns no raw-history array, child labels
  or aggregate payload; completed singleton Float ownership has its separate bounded owner below.
- **Costs and evidence:** the optional roster pointer has a per-node cost even for standalone queries. Demanded plans
  add member/group metadata and temporary construction storage; lower allocation traffic does not imply a lower
  peak. The procedure and measurements (old guide, section "Grouped aggregate contributors") and
  [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/group-contributor-qualification.json) keep complete original outcomes, actual callback phases,
  resource counters and fixed paired timings separate from historical broader cohorts.

## Wrapped grouped joins

- **Choice:** resolve the first eligible arithmetic/comparison vector join through existing pure scalar/Float,
  unary, parenthesis and preprocessing paths. Demand the established contributor plans from that join. Keep the
  original clock, kind, uniqueness, cardinality and supported-leaf checks; unsupported shapes use ordinary evaluation.
- **Ownership handoff:** check original input aliases before label projection moves or copies their descriptors.
  An optional candidate marker carries only that eligibility. Final output certification consumes it; unsuccessful
  admission drops it. The marker cannot authorize input or value reuse.
- **Discovery:** publish accounted active input membership only after both original operand streams reach Done for
  the exact ReplayKey. Preserve suppressed and unmatched inputs and their strictly increasing physical ordinals.
  Restore sparse inputs in that order. Preparation, replacement or key changes clear completed progress.
- **Pair credit:** retain static pair identities, their original result hashes, and two bits per pair for unknown,
  suppressed or kept. Grant credit only after the original operand, label, reservation, seen and control phases
  succeed. A known non-target pair may reconstruct its original reservation and kept-only seen effect without
  reading its values again. The requested pair follows ordinary traversal; an admitted completed singleton
  Float operand may use the separate bounded result owner below.
- **Completion:** a processed prefix does not prove an unvisited suffix or full Done. If a fresh target becomes
  suppressed, continue ordinary traversal and preserve later operand failures. Do not replace a prefix with direct
  singleton output; surrounding operators may reject a sample or drain additional input.
- **Memory and limits:** reuse the existing discovery bitmap and replay wrapper. Optional boxed metadata keeps
  the maximum replay-enum and evaluator-Step layout unchanged. This membership mechanism owns no raw samples,
  retained values or child labels. Completed singleton Float ownership is separate; no dependency or public change.
  Metadata restoration and prefix
  walks can still grow quadratically with series count; no linear-runtime or optimality claim follows.
- **Evidence:** the procedure (old guide, section "Wrapped grouped joins") separates complete original outcomes,
  declared ordering-policy qualification, callback/control phases, query-owned memory and paired timing measurements.

## Ordered binary discovery

- **Choice:** let an eligible visited non-root ordered range Binary request the existing pair candidate before
  input descriptors move or copy. After output/cache/clocks freeze, pending candidates receive the unchanged
  prefix certificate. Root/wrapper replay keeps its existing route. An All-consuming parent does not imply that
  each descendant consumes All; its ordered child can repeatedly select individual source rows.
- **Proof:** retain operator/cardinality, original uniqueness, Float-only single-source ownership, supported leaf,
  producer/source/scope grid, invariant/boundary, name/fill and complete pair/hash/frontier checks. Instant/equal
  headers and unsupported ordinary grouped operands retain fallback. Failed certification discards the candidate.
- **Progress:** preparation cannot earn final credit. Cold final discovery validates original operands and pair
  prefixes; warm selected operands retain ordinary traversal, with the bounded singleton Float exception below.
  Exact-key changes restart discovery. Existing suppressed/unknown
  suffix, duplicate/cardinality, error, control and output-abort phases remain. Outer time-dependent pointwise
  parameters evaluate freshly even when the inner join has reusable metadata.
- **Coordinates:** an actual bypassed Matrix body consumes the source bindings in `sources[descriptor.sources]`.
  OrderedRows maps the result to the final descriptor ordinal afterward. Inner failure calibration and full public
  output checks must use their respective coordinates.
- **Ownership and cost:** reuse existing metadata, accounting and paged cursors without a new Plan field, evaluator
  mode, raw-value history or public contract. Extra matching metadata can raise peak bytes while reducing replay
  reads and allocation traffic. Whole-query linear complexity, minimal peak RAM or universal speed does not follow.
- **Evidence:** the procedure (old guide, section "Ordered binary discovery") and its finite qualification retain
  complete causal outcomes before growth assertions, actual inner failures, fresh dynamic parameters, fallback guards,
  original/native C/foreign checks and every memory, linked-size and paired-timing cost.

## Local grouped join operands

- **Choice:** at an eligible non-root ordered Binary, resolve both operands through preprocessing and OR
  their membership with existing single-child contributor demand. Keep Task unchanged and let ordinary child
  visits clamp their own clocks. An All-consuming ancestor can still have an ordered singleton descendant.
- **Proof:** keep supported operator/cardinality/name/fill and local clock guards for contributor demand,
  including instant/equal headers. Each ordinary group needs its supported selector/window leaf. Final Pair
  admission retains its stronger header/name guards, original uniqueness, Float
  single-source outputs and full pair/hash/frontier plus producer/source/scope grid checks. Partial group metadata
  can survive a rejected sibling/final certificate; it does not certify a Pair or change fallback outcomes.
- **Progress:** successful full child Done grants group credit; original successful Pair prefixes grant separate
  credit. Preparation clears both. Selected members retain ordinary evaluation, except the admitted completed
  singleton Float result below; new clocks validate again. Window caches can
  suppress physical reads, so actual inner failure calibration includes mixed directions with a raw side. Source
  binding ordinals remain distinct from final output ordinals; outer aggregate callbacks cannot locate inner phases.
- **Ownership and cost:** existing accounted member/group/Pair metadata only. No new persistent field, evaluator
  mode, raw array, metadata provider, storage or public contract. Additional setup/peak bytes are real even when
  replay work and cumulative allocation drop. Histories stay paged in both dimensions; implicit caps stay disabled.
- **Numerics:** retain upstream tolerance for continuous values and exact discrete outcomes. Preserve all original
  strict-bit diagnostics, exact native before/current results and exact reused cross-target/profile/page results.
  A diagnostic continuous one-ULP original difference is not a strict-bit pass or a changed tolerance.
- **Evidence:** the procedure (old guide, section "Local grouped join operands") and its finite report retain the
  meaningful unchanged growth failure, actual group/Pair controls, complete original/default C/foreign outcomes, all
  measured memory/linked costs and both primary/slower followup timing samples. Existing shared reducer/projection
  algorithms are unchanged; no unrelated historical reducer corpus is reattributed to this source.

## Completed pair-metadata traversal

The later [certified pair lookup](#certified-frozen-pair-label-lookup) avoids repeated operand hashing
only in an active certified frontier; this section retains its original qualification scope.

- **Choice:** extend the existing optional pair-discovery plan with direct traversal of completed operand
  membership. Eligible warm requests avoid rebuilding active-row, signature, reservation and seen tables and
  rescanning an already verified physical prefix. Cold discovery, original root replay and set operations retain
  their existing owners. No additional expression shape is admitted by this change.
- **Certificate:** require the existing Float, alias, signature and cardinality proof, then prove that every
  statically matching many-side row has a frozen output binding and every bound output has a distinct canonical
  full hash. Include suppressed outputs. A globally unmatched row is allowed; an unbound possible match or a hash
  collision retains ordinary evaluation and its original reached errors. Temporary proof indexes are accounted
  and released before execution.
- **Progress:** the exact-key completed membership bitmap and successful two-bit pair credit remain authoritative.
  Advance a physical many-side cursor only across inactive, unmatched or successfully credited rows. Choose the
  earlier of the next unverified pair and a fresh requested pair. Cache ordinals do not order traversal. Backward
  requests remain fresh; an absent or freshly suppressed target continues into unknown suffixes and ordinary
  Finished. A full, unscoped traversal reads every active pair freshly.
- **Phases:** the stronger certificate excludes reservation and seen conflicts, so only this warm mode omits those
  tables. Original child reads, labels, arithmetic, output and terminal control remain. Publish the cursor after
  control checks; publish credit only after successful original phases. Drop all temporary borrows before child
  actions. Preparation and every replay-key change clear cursor and credit together.
- **Ownership:** a private enum stores either ordinary saved hashes or the certified cursor. Successful
  certification releases the obsolete hash buffer. An ordinary prefix consumer of a certified plan derives its
  original hash from immutable frozen labels. No raw values, child-label copy, timeline or second page cache is
  retained. AMD64/ARM64 Step grows from680 to688bytes, and ARM32 from496 to504bytes. The other measured
  replay/plan layouts remain unchanged on each target.
- **Complexity and scope:** certified physical-prefix selection is amortized over rows and requests for an exact
  key. This does not establish linear whole-query execution: child evaluation, fallback paths and other metadata
  work remain. Public API/ABI, storage, contexts, math, dependencies, temporary backing and disabled implicit caps
  are unchanged. See the qualification procedure (old guide, section "Completed pair-metadata traversal") for complete
  results, costs and the separate original/order-policy reports.

## Borrowed quantile-result labels

Quantile emission borrows immutable GroupDescriptor labels for the prepared roster lifetime, using the existing
SampleLabels::aggregate constructor. Sorting/index snapshots retain their own lifetimes; refreshing a snapshot
leaves descriptor label addresses intact. Empty-valued labels keep the existing copied normalization, preserving
raw group/hash identity. The helper's existing final control check precedes publication.

Retained descriptors, public output and actual mutation materialize independent labels through the existing
owners. Whole-matrix and per-step name flags retain their existing precedence. Source paging, parameter and
error phases, sorting/interpolation arithmetic, sample leases and provider backing keep their existing contracts.

The finite qualification (old guide, section "Borrowed quantile-result labels") records actual owner/terminal controls,
complete original/order-policy/native/C/foreign outcomes and all resource/timing/linked costs. Two historical raw
membership differences per quantile corpus remain explicit. No public type, field, cache or operator workflow is
introduced; no arbitrary-input, live, concurrent, RSS, physical-device or MSRV-execution claim follows.

## Quantile group contributors

- **Choice:** aggregate QUANTILE seeds existing contributor demand from its resolved body. Keep parameter demand,
  Finish, primary role, Task shape and LIFO parameter-first order unchanged. The selection extension below shares this
  established demand. The local consumer repeats ordinal requests during scanning, sorting and interpolation in
  instant, equal-header and range queries; no outer unequal-range condition is needed.
- **Proof and ownership:** each child retains its own invariant/boundary/source/scope clamp and existing supported
  ordinary/raw/window/map proof. First full child Done, exact-key selected fresh members, changed-clock validation
  and final preparation clearing keep their current owners. No arithmetic, histogram, name, raw-history, metadata,
  storage/provider/public interface or implicit-limit policy changes.
- **Controls:** actual Engine outcomes precede growth assertions; actual inner-group failures exclude both cold
  and warm requested identities. Preserve the initial miscalibrated test beside the corrected native/foreign
  executions. The real C shape validates single-group plan/ownership/output/cleanup, while plural activation is
  qualified by Engine/inner-Machine fixtures. Logical C statistics and broad physical fixture scopes stay distinct.
- **Trade-off:** metadata can raise peak memory and tiny-query costs while reducing raw replay and cumulative
  allocation. The 16-group timing cases save about 25.2/8.6 MB allocation traffic with equal peaks, but expression
  qualification retains up to 880 extra peak bytes, all slower controls and all linked costs. There is no universal
  speed or total-memory bound. See the finite procedure and evidence (old guide, section "Quantile group contributors").

## Selection group contributors

- **Choice:** extend the existing numeric-aggregate body demand to TOPK/BOTTOMK/LIMITK/LIMIT_RATIO, leaving accepted
  QUANTILE demand unchanged. Keep parameter Visit false, body primary role, Finish, Task shape and LIFO order.
  A nested selection inside a scalar parameter independently requests its own grouped child.
- **Proof and ownership:** preserve each child's clock/invariant/boundary/leaf checks, complete cold Done, fresh
  selected members, exact-key invalidation and preparation clearing. A nonproductive or cached-empty selection may
  request no final body. No arithmetic, tie/hash/native/name, provider/storage/contexts/public ABI or cap changes.
- **Controls:** complete actual Engine outcomes precede growth assertions; actual inner-group faults distinguish
  both cold/warm identities, selected values and next clocks. Qualify parameter and nested parameter priority.
  Independently captured original child rows establish only the declared empty-alias order policy; injected
  controls never supply performance or physical observations. Raw original failures remain visible.
- **Trade-off:** extra metadata can raise tiny-query peaks and time while removing repeated raw reads/allocation.
  The finite panel includes reduced peaks, all positive costs, slower follow-ups and linked-size changes; no universal
  speed or total-memory bound follows. The actual C shape checks one inner group; plural activation belongs to
  Engine fixtures. See the procedure and evidence (old guide, section "Selection group contributors").

## Empty group owners

- **Choice:** finish empty contributor construction and final control, then omit its unused boxed owner. A full
  globally empty group union cannot filter members or certify a productive Pair; keep ordinary All evaluation.
- **Retained:** singleton/plural static selector provenance and exact clocks, full range unions, child/parameter/
  opposite-input errors, diagnostics and cleanup. Singleton proof remains necessary for productive nested joins.
- **Zero-only change boundary:** no inline marker, new field/type/cache, proof traversal or public change
  or implicit cap. Initially empty but later productive group unions keep their owner.
- **Evidence:** whole empty outcomes precede the old 280-byte ownership failure. Productive raw/rate singleton
  joins, later rows and real required-input faults qualify. Fresh originals need no new order policy; inherited
  raw failures remain separate. Rust gate reuse across C-only assertion calibration keeps actual source identity.
- **Trade-off:** nonempty construction pays an emptiness check; retain all normal/fallback/slower and linked
  costs. Accounted memory and fixture timings do not prove RSS bounds or universal speed. See the existing
  procedure and finite evidence (old guide, section "Empty group owners").

## Shared scheduling and group proof owner

- **Choice:** one tagged owner replaces disjoint scheduling/group fields. Keep the stronger scheduling marker
  separate from aggregate provenance; store singleton provenance inline and retain plural filtering ownership.
- **Construction:** ordinary aggregate nodes and certified raw/map/label schedule nodes are disjoint. Keep the
  contributor builder's final validation/control. A singleton filtering Plan always declined activation, so its
  completion/active allocation is unnecessary; its selector identity still certifies productive nested joins.
- **Retained:** exact clocks, complete range unions, plural membership/Done credit, fresh requested values,
  parameters/opposite inputs, diagnostics and cleanup. This representation change added no field, traversal,
  value cache or public change; the later bounded singleton result owner is described below.
- **Evidence:** actual node layouts shrink by eight bytes on AMD64, ARM64 and ARM32. Inactive singleton ownership
  removes 280 bytes on 64-bit and 216 bytes on ARM32. All native paired workspace peaks/traffic decrease; raw reads
  stay unchanged. Complete results, scheduling separation, actual C statistics and target scopes are measured.
- **Trade-off:** tagged getters change branch/code shape. Retain all tiny/normal/fallback/slower timing and linked
  costs rather than infer speed from smaller structs. The earlier empty-owner cohort remains historical evidence;
  singleton representation is now inline. See the
  procedure and finite evidence (old guide, section "Shared scheduling and group proof owner").

## Completed singleton aggregate values

- **Choice:** keep one lazy accounted boxed table in Folds. Sorted expression-node slots hold one current exact
  ReplayKey, completed Float bits, actual name flag and independent sample lease; no metric/time value array.
- **Admission:** require existing globally one-group provenance and exact ordinary frame/producer/source/scope
  clocks, plus the actual pending singleton physical side of a plural `group_left`/`group_right`. Recognize only
  typed transparent Paren and same-node OrderedRows frames. Exclude own diagnostics, materialized/invariant/
  boundary frames, plural/native/absent outcomes and unrelated one-pass consumers. Delayed-name proof fallback stays.
- **Publication and lifetime:** actual child Done, reducer finish and reached annotations precede insertion.
  Reserve/shift a successful Float slot before terminal control, then publish with constant work. Lookup releases
  its borrow before label/delivery construction. Deliveries retain independent leases. Key mismatch, preparation,
  clear and retain_numeric discard the owner; alternating nodes do not evict each other or retain old clocks.
- **Contributor demand:** ordinary local Binary group demand now also covers instant/equal headers with existing
  clock/name/operator/cardinality guards. Pair-specific certification keeps its own stronger restrictions. Cold
  inputs, many-side values and outer parameters keep their original evaluation; only admitted completed singleton
  Float reductions have the narrow freshness exception described here.
- **Costs:** Folds grows eight header bytes on each target. First table costs 192 bytes on AMD64/ARM64 and 168 on
  ARM32; two slots use normal vector growth to capacity four. No raw Record, Frame or NodeRoster field is added.
  Finite queries reduce reads/allocation traffic while some add Workspace peak; retain every cost and slower sample.
- **Evidence:** the procedure and qualification (old guide, section "Completed singleton aggregate values") cover actual
  read phases, complete bits/labels/clocks, controls, sample ownership, native/ARM/C scopes and all source attempts.
  No public/provider/contexts/storage/numerical/profile/dependency/cap change or linear/minimal-RAM claim follows.

## Known-empty derived histogram probes

- **Choice:** share one private Fetch predicate between ordinary Step and generic backing materialization:
  omit kind 2 only when the actual frozen selected Descriptor has kinds exactly 1. This is the completed
  output-kind union, not a predicted return type, raw metric type, source ordinal or singleton-head proof.
- **Phases:** Reader starts with Float. A histogram request follows an exhausted Float occurrence whose
  restricted body actually reached Done. Omit only that already-requested histogram body, then use normal
  Reader advancement with pending/current/occurrence untouched. Every Float acquisition, multiplicity and
  next-clock request remains. Controls still precede advancement and required reads retain their errors.
- **Backing:** copy the selected byte into the existing temporary BackingSource; use the identical predicate
  in generic materialization. Do not change scheduled_reader_pass or infer exhaustion from its mismatched
  samples. Actual mixed/native/unknown masks retain fallback. The case with 14 Floats and two native samples
  proves real generic backing with union 3 rather than merely evaluating an unbacked mixed quantile.
- **Ownership and cost:** add no Reader/Step field, heap owner, value timeline, metadata duplicate, provider,
  ABI, storage format or cap. BackingSource adds 8 temporary bytes on 64-bit targets, with unchanged containing
  Action/Step/Reader sizes; ARM32 stays unchanged. Actual C output/report ownership and all 8 lease balances
  remain. Fewer physical reads and allocations do not imply a smaller simultaneous peak or process RSS.
- **Evidence:** the [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/derived-kind-qualification.json) retains complete native/ARM results,
  causal old failure, required post-preparation read failures, real generic mixed backing, C/C++ logical and
  physical statistics, every timing sample/slower control and actual linked/layout costs. Its separate
  source phases preserve compiler/input identities. The final Python-only input extension refreshes fixtures
  and proves byte equality before reusing earlier code qualification; no old binary is reattributed.

## Borrowed ranking-result labels

- **Choice:** canonical TOPK/BOTTOMK and explicit LIMIT emission borrows the exact immutable first representative
  through the existing SampleLabels owner. Raw empty fields remain intact; fresh winner labels are not substituted.
- **Reason:** selection already retains that owner for the sample lifetime. Repeated copying adds byte work and
  allocation traffic without supplying independent retention at this boundary.
- **Consequences:** retain the explicit replacement-site control check, existing kind/head/error priority,
  canonical ordinal/flags/times, fresh winner reads and snapshot semantics. Actual mutation, first descriptor
  retention and public collection still materialize independently. No new representation, owner or cache.
- **Evidence:** the ranking-result procedure (old guide, section "Borrowed ranking-result labels") and
  [finite qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/ranking-result-labels-qualification.json) retain complete identities, controls,
  C ownership/statistics, all resource costs and slower timings. Allocation traffic differs from tracked peak
  and RSS; these finite shared-host observations establish no universal performance guarantee.

## Borrowed reserved-label detection

- Detection stops after its first exact reserved-name match; the existing owned removal still visits every field.
- Keep first-position empty-name errors, initial/terminal control checks and transactional conversion before mutation.
- No-match scans remain exhaustive. Raw order, duplicate/opaque/later-empty names and both removal modes stay valid.
- The frozen source remains independent through interrupted copies and partially changed owned cleanup.
- The qualification record (old guide, section "Borrowed reserved-label detection") holds complete
  ownership/cancellation, real Engine/C, unchanged-memory and paired early/last/no-op measurements. Original
  campaigns retain their actual historical attribution.

## Grouping helper inlining experiment

- Two precise inline(always) hints removed actual prepared-key calls in native fixture/default-C binaries.
- The fixed positive/negative panel showed small mixed timings with identical query-memory/work observations.
- Text and local caller-frame costs did not establish a useful overall throughput or query-memory gain.
- Reject the measured candidate and retain the original source plus compiler discretion; no algorithm changes.
- The experiment record (old guide, section "Grouping helper inlining experiment") and its report preserve all
  slower results, compiled costs and the corrected call-target check.


## Completed ranking delivery

TOPK/BOTTOMK shares the existing sort unchanged-selector/same-grid proof, then verifies Float single-head
inputs and a unique canonical-output-to-input mapping with at least two outputs. Every Some input binding
must agree with its descriptor/source; never-winning None inputs remain part of selection. Input kinds,
heads, catalog order, source, canonical ordinal, representative and hash retain their checks. One Plan
eligibility flag and one snapshot-owned
AtomicBool admit only warm canonical singleton delivery after checked full Done. Preparation clears completion,
new exact keys start false, and an old Step credits only its own held snapshot. Machine supplies a transient
target only for `RowFilter::Ordinals([canonical])`; existing cursor bounds skip completed nonselected delivery.
The requested winner still follows fresh acquisition and existing head/type/label/replacement checks.

There is no additional value array, cache expansion or Step/Frame/NodeRoster field. Native Plan/Snapshot/Step
types and accounted requests stay unchanged; actual target layouts, linked costs and all resource changes are
recorded. Cold suffix and next-clock validation, aliases/native/derived/shifted/plural routes and scalar prefix
truncation retain ordinary behavior. Heap metadata scanning remains, so fewer raw reads do not prove linear work.

The original full-input102 panel finds median ABS time ratios 0.43250/0.43762 for release/release-min and lower allocation traffic
with unchanged tracked peak in the 32-series wide TOPK example. A scalar fallback remains 6.5% slower in its fixed
release-min follow-up; every slower primary/follow-up and linked cost remains visible. Qualification preserves
the 216 existing strict upstream failures and their separate ordering-policy attribution. See
completed ranking delivery (old guide, section "Completed ranking delivery") for the mechanism, controls, measurements,
commands and exact source/runtime report. These finite results do not establish universal compatibility or speed.


The proper-subset extension retains all these completion rules. A changing union can reach cold full Done
without public output when its first canonical row is absent; its first public result may therefore be warm.
New actual Machine/C controls distinguish that phase from before-Done cancellation. No runtime field or value
array is added. All four measured target layouts equal accepted102. The subset panel finds grouped ABS median
ratios 0.96919/0.94395 for release/release-min, with mixed global/control results and all costs retained; no
universal speedup is claimed. See proper ranking winner subsets (old guide, section "Proper ranking winner subsets")
and its separate exact source/runtime report. The earlier full-input measurements retain102 attribution.


Completed ranking delivery now borrows the frozen node source table transiently at its singleton Machine call. Inside
the existing warm certificate, resolve canonical descriptor -> sole original input -> Binding.group, then check
membership in only that heap. Preserve forward-only row/group/ position progress, target zero, pending replies and
held-snapshot completion. Missing mapping retains the canonical target and ordinary scan. Cold selection/validation,
full Done, exact keys, reset and fresh selected values are unchanged. No persistent field/array/cache is added; charge
the actual mapping attempt. Static argument/entry/code costs and all slower timing controls are separate from tracked
allocation layouts. See direct completed ranking-group lookup (old guide, section "Direct completed ranking-group
lookup") and its separate accepted103/current report. The earlier102/103measurements keep their original scope.


## Certified derived Float completion

Generic derived Step and backed materialization share a visit-first Reader handoff. Ordinary matching
producer/source/scope grids, unique direct ordinals or single-source canonical rows, Float-only kinds,
nonmultiple heads and checked first-window interior geometry certify that Float1 will be empty.
Consume Float0 through the real visitor before continuing that same child through Done; leave the
expected empty occurrence pending. Unexpected post-mutation Action is an internal error. Preserve
required visit/write-before-tail failure priority, child options and sample credit. Endpoint/discarded,
later/disjoint, fixed/unchecked, native/mixed/multiple and scheduled paths retain their algorithms.
No Reader/Frame/history/value/completion cache is added. Input's small private source-mode enum and
BackingSource's proof have explicit per-target layout costs; no new metadata provider is introduced.
The owning procedure (old guide, section "Certified derived Float completion") distinguishes real Writer flush,
simulated Reader tail, calibrated Machine faults, actual full outcomes and every weaker/slower cost.

## Generated-label lookup indexes

COUNT_VALUES retains its original linear lookup and copy/push/polling through eight unique entries.
At the ninth, locally build the existing compact PositionIndex, polling/accounting prior-key visits and
rehash. Collection identity remains the grouping hash only; binding identity remains exact ordered raw
labels within that digest. First labels, wrapping counts, delimiter aliases and literal-zero hash behavior
are unchanged. Lookup metadata never orders results. Reserve the owner vector before index publication,
then immediately append before any fallible terminal poll. Failed construction retires local allocations;
post-append cancellation leaves consistent keys. Allocation capacity need not roll back.

Cache owns its binding vector and optional tracked index together. Plan.finish moves the whole owner;
Plan.project changes only existing canonical fields, preserving indexed raw keys. Step drops collection
lookup before sorting. Reset/format/overwrite/full modified-label validation/filter still precede every hit;
canonical label substitution remains after raw binding resolution. No sample/history array, per-binding
cached hash, shared index API or external metadata provider is added. All implicit caps remain disabled.

The first measured candidate allocated on its second entry and added insertion polls. The retained
refinement restores tiny work/polling, with measured512-series direct ratios0.37465/0.35953 and nested
0.27099/0.27189. Native private owners grow8bytes; lookup Workspace grows up to14608bytes in the panel.
Tiny/ordinary timing and linked costs remain explicit, including a5.18%slower projection follow-up.
The owning procedure (old guide, section "Generated-label lookup indexes") records both candidates, actual allocated
interruption/cleanup, distinct C activation scopes and the finite original/target/profile attribution.

## Conditional COUNT_VALUES preparation

- **Choice:** construct the local preparation `Option<RefCell<Cache>>` lazily using the existing exact-node
  COUNT_VALUES predicate. Borrow `Preparation` through the option; move the complete cache into its Plan only
  after the replay base drops. Keep actual empty/nested caches and exact-node filtering.
- **Reason:** ordinary nodes cannot use that local cache. Its empty vector owns a zero-byte accounting lease,
  so unconditional setup performs query-reference operations without retained payload.
- **Consequence:** no new persistent state, AST pass, polling, provider or ABI change. Error phases, full caches
  and all nonelapsed observations remain unchanged. Compiled C-provider paths prove the bypass; mixed timing
  and linked costs are explicit. Smaller entry frames do not prove runtime stack high-water or lower heap.
- **Evidence:** [finite qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/conditional-count-preparation-qualification.json) and
  procedure and costs (old guide, section "Conditional COUNT_VALUES preparation").


## Borrowed COUNT_VALUES input labels

- **Choice:** use the existing local SampleLabels ownership state. Strictly ordered reset-surviving borrowed
  names admit virtual destination replacement/full validation,then checked copying of retained originals and
  setting the retained generated value. Owned or unordered/duplicate input follows its original transfer path.
- **Reason:** copying a borrowed field before grouping discards it spends allocation and byte work without
  contributing to the result. Validate the full effective modified label set to preserve error behavior.
- **Consequence:** old overwritten values and reset-empty fields are absent from validation;discarded effective
  fields still validate. Formatting precedes encoding. Poll after final destination membership even if it is
  discarded;an empty key has no later hashing poll. Result keys remain independently owned before unchanged
  collection/binding logic. There is no persistent layout,ABI/provider,metadata or raw-history change.
- **Evidence:** procedure and finite measured scope (old guide, section "Borrowed COUNT_VALUES input labels") and
  [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/count-values-borrowed-inputs-qualification.json). All small/retained-label and compiled costs
  remain explicit;the local acquisition guard is distinct from whole-query peak memory.

## COUNT_VALUES retained-key copying

The accepted borrowed-input path filters discarded fields while constructing its retained owned key before
collection lookup. A later investigation of deferred ownership, checked borrowed hashing and transient
selection bits did not meet its throughput retention condition; none of those variants is retained.
Allocation traffic improved, while tracked query peaks stayed equal. The existing copying, binding and
collection contracts remain. The
rejected investigation (old guide, section "Rejected COUNT_VALUES hit ownership") owns the
candidate mechanisms, measured costs, validation limits and historical evidence.

## Histogram result label ownership

Frozen histogram emission still copies the selected binding labels into independent query-owned memory.
A private experiment with exact borrowed views preserved complete outcomes and ownership, and reduced
allocation acquisition, but did not improve the fixed target timing median in both native profiles.
All experimental code and tests were reversed; tracked whole-query peaks were unchanged. Mutable
preparation, downstream materialization, lookup/duplicate/control phases and accepted qualification remain.
The conformance guide's rejected investigation (old guide, section "Rejected frozen histogram label borrowing")
owns the measured trade-off, complete failed/slower evidence and candidate-specific scope.

## Completed no-reset float windows

Historical zero-reset design; the current [single-reset extension](#single-reset-correction-ownership)
reuses the existing predecessor slot and retains separate qualification.

- **Choice:** one private boolean certifies absence of a strict decrease between admitted consecutive floats
  during the existing eligible initial matrix probe. Require pristine Rate/Increase state and disabled start
  timestamps. Compare old `last` before `receive`; do not populate reset-pass `previous` or retain extra samples.
- **Completion:** clear credit on scan entry and publish only after successful reached-page validation,
  closure and terminal control, at least two floats and no histogram allocation. Populated histogram/stale
  allocation still discards tentative float state and consumes normally. No partial probe earns reuse.
- **Arithmetic:** preserve source subtraction before any chronological reset addition. Only the completed
  no-reset proof omits replay. Interior decreases, start/reset/overlap, raw/derived, statistics/buffer and
  uncertified bounds preserve their original path. Ordinary NaN and stale NaN keep distinct adjacency behavior.
- **Accounting:** actual skipped walks reduce useful/physical reads and cancellation-reference traffic.
  Keep logical participation, same-query C statistics, balanced references, terminal release and honest peaks.
  No raw history array, new provider/metadata/API contract or implicit cap is introduced.
- **Trade-off:** selected native timing medians improve by about57–58%; all measured query peaks stay equal.
  The private boolean fits the measured native debug layout; current optimized target sizes are reported
  separately from unmeasured foreign baselines. Small linked code growth and slower fallback/control medians
  remain explicit in the [finite report](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/completed-no-reset-rate-qualification.json), with all original guards.

## Completed instant rate float windows

Current Float endpoint-handle reuse is documented under
[reused instant-rate endpoint ownership](#reused-instant-rate-endpoint-ownership).

A rejected fallback-sharing experiment is recorded under
[rejected shared instant rate fallback](#rejected-shared-instant-rate-fallback).

- **Choice:** a local InstantStep scan collects its existing Float tails during the existing eligible initial
  matrix probe. Require pristine tails and preserve start fields; constructors, receive, finish, derived
  receive-driven evaluation and persistent layout remain unchanged.
- **Completion:** full reached-page validation, closure and terminal control precede useful-read credit.
  Pure-float input omits one consuming walk with the same N useful reads. Failed probes may own earlier
  provisional endpoints honestly without earning useful-read credit.
- **Histograms:** never copy native values provisionally. Any populated histogram allocation, including
  stale/interior history, clears tentative floats before original consumption with completed progress.
  Final tail kinds cannot establish Float-only history. Raw, derived and uncertified windows stay generic.
- **Accounting:** charge every provisional Float copy. Preserve logical participation, same-query C statistics,
  actual work/physical reads, balanced references and terminal release. No raw array, extra owned endpoint,
  provider/metadata/API change or implicit cap is introduced.
- **Tradeoff:** selected native float queries use about 33–34% less time, with no increased measured query
  peak. Native/mixed fallback costs, eight persistent mixed follow-ups per profile, all slower controls and
  linked code growth remain explicit in the [finite report](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/instant-rate-acquisition-qualification.json).
  This qualification establishes neither uniform speed nor lower process RSS.

## Rejected shared instant rate fallback

- **Experiment:** move the identical window/geometry/pristine-tail checks into ordinary guarded tuple
  dispatch and share the existing generic Step receiver for unproven Instant inputs. Probe, consuming
  fallback, terminal phases, numeric finish, derived receive and persistent fields stayed unchanged.
- **Result:** native default-C text shrank, but ARM32 fixture text grew 70,248 bytes and ARM64 grew 512.
  This failed the all-target nonincrease rule recorded before source changes. Semantic, resource and
  native timing successes could not override that gate.
- **Disposition:** reverse only the two own source chunks and verify all accepted source hashes.
  Keep the original `InstantStep::scan` fallback. No candidate production change is retained.
- **Evidence:** the [negative report](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/rejected-instant-fallback-qualification.json) distinguishes the
  candidate source/binaries from the restored accepted implementation and retains all slower controls.
- **Lesson:** compiler/code-generation effects differ by target. Native linked savings do not establish
  ARM savings; check the selected linked artifacts before broader qualification. Fixture costs do not
  by themselves measure production ARM C or whole-Agent footprint.

## Reused instant-rate endpoint ownership

- **Choice:** recycle only an oldest Float sample handle whose underlying QueryState matches the incoming
  account. Existing Strong allocation identity recognizes clones and excludes independent queries.
- A streaming float replaces a same-query float in an occupied slot. Its copy charges one unit of
  row work and cannot interrupt midway, so the slot keeps its sample credit until it expires.
- For a cancellable copy, expire credit before shifting endpoints and copying the value. Restore
  one unit after success. On failure, the zero-credit temporary drops and the shifted newest remains.
  Different-query handles keep the original drop-and-create path.
- **Reason:** a long Float window retains two endpoints, yet the previous receiver cloned and dropped a
  query reference for every input. Reuse removes that traffic without another field or history buffer.
- **Preserved:** native/stale input, complete acquired-page validation, histogram fallback clearing, numeric
  finish, derived delegation, exact sample peaks and the independently owned output. Avoid a transient
  ValueParts construction when a reusable handle already exists.
- **Evidence:** 120 complete old/current observation checks precede the actual construction guard; expiry
  cancellation and query affinity supplement the existing broader owners. Selected native fixture query
  time improves about 4%, with exactly equal serialized nonelapsed accounting. All six linked growth checks
  pass. The [finite report](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/instant-owner-reuse-qualification.json) retains every cost and slower control.
- **Limits:** fewer handle constructions are not fewer heap allocations or lower query memory. No language,
  API, metadata, dbengine, profile, ownership policy or query-limit change follows. Existing acquisition
  tradeoffs remain; finite timing does not establish device, concurrent, live or whole-Agent behavior.

## Reused Last Float ownership

- **Choice:** reuse the existing selected Float sample owner when its query state matches the incoming account.
  The private one-unit invariant follows from construction, successful replacement and output transfer. No field,
  raw-history array, buffer, provider interface, numerical rule or implicit cap is added.
- **Failure and overlap:** keep the checked copy before selection mutation. On success, charge one→two, replace the
  old Float, then charge two→one at the former lease-release boundary. This preserves both initialized values,
  separate global +1/−1 transitions, saturation, lock-visible phases and post-copy control behavior. Native,
  initial and different-query values retain ordinary construction; First/Last output transfers its existing lease.
- **Evidence:** actual old-producer semantic completion precedes the two owner-count failures. Four new tests,
  120 exact old/current observation records, complete original/paged comparisons, native/ARM units and actual C/C++
  consumers preserve the affected behavior. A bulk native failure's partial allocation is source-traced; its general
  peak assertion is not an independent phase discriminator.
- **Measured trade-off:** selected fixed-query median time is about 7–8% lower in both native profiles, with unchanged
  query memory/work/reads/statistics. Five chosen linked artifacts shrink; the size-optimized default-C link grows
  200 bytes. Concrete receive text grows 158 / 135 bytes, with unchanged finish sizes. The corrected static
  inventory appends owner methods and closures missed by the initial spelling filter, preserving the original
  partial record and unchanged linked gates. Every slower control and all six linked costs remain explicit.
  These are finite fixture costs and timings, not universal throughput, RSS or physical-device guarantees.
- **Evidence record:** [Last owner qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/last-owner-reuse-qualification.json), with its actual 369-input
  candidate and 368-input accepted baseline. The prior report-only addition and all historical identities remain
  explicit. Other predecessor owners have separate semantics and remain independent future opportunities.

## Rejected Changes/Resets predecessor reuse

- **Trial:** after original checked acquisition, transfer only an existing same-query one-unit Float predecessor
  lease, hold two units through infallible Float comparison and commit, then release the overlap. Keep native
  fallible comparisons and independently owned output unchanged. No persistent field or raw-history cache.
- **Outcome:** rejected at the predeclared ARM64 fixture-size gate: +24,076 combined section bytes versus an
  8,192-byte allowance. Four links were measured; the two size-optimized native links and timing were not run.
  Successful focused debug ownership checks establish no production throughput gain.
- **Retained state:** restore the exact accepted source and preserve the actual failed/successful test attempts,
  snapshots and compiled artifacts separately. No public contract, query-memory rule or implicit cap changes.
- **Evidence:** [rejected predecessor qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/previous-owner-reuse-rejected-qualification.json). The
  diagnostic function-size changes extend outside the edited module; compiler causality remains unisolated.

## Unchanged ARM64 compilation discriminator

- **Measurement:** rebuild the accepted source with a fresh private target, recording relevant inherited compiler
  overrides, resolved tools and verbose commands. Retain the historical source and binary attribution separately.
- **Outcome:** exact binary/section/selected-body equality; all 847 query pairs and 575 upstream comparisons match.
  The current baseline reproduces. Historical uncaptured settings and the rejected trial's compiler cause remain
  unknown; no profile change or relaxed size gate follows.
- **Evidence:** [ARM64 baseline reproduction](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/arm64-baseline-reproduction-qualification.json). This is a finite
  measurement and workflow clarification, with no accepted engine change or claimed performance gain.

## Catalog validation and matching share a local view

- **Ownership:** build one checked label-reference vector, validate it and pass it to the existing matcher. End
  that local borrow before the expansion handles its boolean result. No cache, field or label-byte copy is added.
- **Errors and phases:** preserve storage-error conversion for construction/validation and direct evaluation-error
  conversion for matching. Keep validation before filtering, control checks, snapshots and diagnostic order.
- **Measured trade-off:** lower allocation traffic and about 36% less evaluation time on selected metadata-heavy
  fixtures; no measured tracked-peak reduction. All six compiled-cost gates pass, including ARM64 growth of 8,076
  bytes. This is a local optimization with unchanged language, provider, contexts and paged-storage contracts.
- **Evidence:** [catalog view qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/catalog-validated-view-reuse-qualification.json) retains actual old/new
  producers, phase controls, full query/original comparisons, C/C++, ARM, native and static checks with their limits.

## Rejected zero accounting-update elimination

- **Trial:** return for amount zero inside the private additive counter helper. Preserve public work hooks,
  all control checks, page counting, positive locks and saturation. No field, cache or raw-data change.
- **Evidence:** complete focused observations and actual default-linked zero-return routes pass. All six size
  comparisons pass, but primary selected timing ratios 1.0301/0.9968 miss the fixed 0.98 benefit requirement.
- **Retained state:** reverse only the owned edits after all writers finish; every accepted input matches the
  signed base. Preserve timings, slower controls, compiled costs and unrun scope without changing the gate.
- **Report:** [rejected zero-update qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/zero-counter-update-rejected-qualification.json). No accepted
  speed or query-memory improvement follows from smaller compiled sections or a shorter zero route alone.

## Public direct default-hour evidence

- **Profiles:** execute two fresh default-profile originals with the retained checked Go executable. Preserve the
  four historical upstream-test outcomes separately; optional-profile evidence is not relabelled as default.
- **Replay:** a pinned public fixture and pure packet/check adapter reuse the canonical complete-result validators.
  Six cases pass on both native profiles and emulated ARM32/ARM64; a changed complete result fails the real checker.
- **Attribution:** preserve the historical catalog, 42-case default roster and actual compiled binary sources.
  The new evidence does not change calendar evaluation or establish additional language, speed or memory coverage.
- **Evidence:** [public hour qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/public-hour-qualification.json) binds the actual original and current
  executions, zero sample/page reads, public replay inputs and deliberately incorrect result control.

## Set-aside inherited ranking completion experiment

- **Trial:** prove certified singleton logical Vector demand through transparent same-key frames while preserving
  physical Matrix modes and the original full Done completion flag. No partial credit, new cache or Step growth.
- **Measured benefit:** selected scalar-map timing ratios 0.3980/0.4049; control-family and six linked-cost gates pass.
- **Failed criterion:** 12 tested read-error scenarios per profile acquire and release 4,434 extra Workspace bytes,
  with unchanged retained/peak values and complete outcomes. The frozen traffic policy does not permit that cost.
- **Retained state:** all 377 accepted inputs restored exactly; candidate sources and evidence preserved. The policy
  exception remains unanswered. Continuing from the accepted engine does not imply a user vote or an accepted gain.
- **Report:** [complete set-aside qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/ranking-parent-completion-set-aside-qualification.json). A diagnostic
  allocation sequence alone does not establish typed ownership, a universal memory bound or a no-cost repair.


## Ranking index capacity hints

The private ranking heap bounds tracked index growth with its already-resolved `k`, using the existing
`AccountedVec::push_with_capacity_hint`. Required length remains authoritative; growth is geometric and
only the final capacity is shortened. Zero `k` allocates no index buffer. There is no eager allocation,
new cache/field/history array or query limit. Shared accounting, replacement-overlap leases, insertion
order, fresh-value requests, snapshots and all provider/error phases remain unchanged.

TOPK/BOTTOMK and optional LIMITK/LIMIT_RATIO share this insertion. LIMIT_RATIO's `k` is the prepared
input count, rather than its fractional parameter. The capacity qualification separately proves smaller
live snapshot ownership and measures complete-query peaks/traffic. It preserves complete original outcomes,
all other exported resource fields and every slower timing; requested bytes are not an RSS contract.
See [the finite report](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/ranking-buffer-capacity-qualification.json) and
the procedure (old guide, section "Bounded ranking-buffer capacity").


## Set-aside cold ranking routing experiment

- Cold canonical-row group lookup was implemented without new persistent fields or arrays, preserving fresh
  samples, full cold delivery, nonwinner rows, ordinary fallbacks and held-snapshot ownership.
- Local emission-work gains did not satisfy the frozen complete-query criteria. Nested ABS benefited; bare Matrix
  delivery remained intentionally ordinary. Size-profile small-query costs also exceeded the original allowance.
- Requiring a bare-query work gain while preserving its unchanged Matrix admission was a planning conflict, not
  permission to broaden admission. The implementation, added test and factory were restored exactly to accepted122.
- Preserve the negative measurements and original criteria. Do not infer complete-query value from a local unit's
  growth bound. Existing warm routing, storage paging, completion credit and numerical/public contracts remain.
- See [the experiment report](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/cold-ranking-routing-set-aside-qualification.json) and
  its measured scope (old guide, section "Set-aside cold ranking routing").


## Set-aside incoming ranking-value experiment

- One validated Float can serve all initial heap-insertion ancestor comparisons through existing scratch and its
  exact one-unit query lease. It must supply the comparison directly, leaving the skipped value/owner slot unused.
- The tested boundary was initial certified Push only. Root clears before Fix, which can compare two children;
  retaining another candidate there could add a third live value. Sort and final emission remain fresh.
- The candidate preserves observed results and owners and reduces complete-query reads/work/allocation traffic.
  It nevertheless fails the original small-query timing families and the size profile's targeted gain requirement.
- Reject the candidate and restore runtime, added test and factory exactly. Do not replace failed primary criteria
  with follow-ups or infer instruction-level causes from observed timing alone.
- See [the measured record](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/ranking-push-value-set-aside-qualification.json) and
  its qualification scope (old guide, section "Set-aside incoming ranking-value reuse"). No new field, sample array,
  cap,
  public contract, data format or metadata owner is retained.


## Set-aside first ranking-item controller experiment

- The first accepted member of a group needs no heap comparison. A private experiment omitted only the
  `heap_push(1)` Step/Done controller after successful append, preserving group/Scan state and sample expiry.
- Causal delivery, control and ownership checks pass. Complete-query work falls with exactly unchanged
  physical acquisition and serialized byte/reference/backing observations.
- The original complete-query throughput gates fail. Runtime, causal/helper tests, factory and test-only C
  observer are restored exactly; the optimization is not retained. Fewer transitions do not establish faster queries.
- See [the measured record](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/ranking-first-item-set-aside-qualification.json) and
  its scope (old guide, section "Set-aside first ranking-item controller"). Follow-ups do not replace failed primary
  gates;
  no new field, raw array, cap, public contract, data format or metadata owner is retained.


## Set-aside histogram constructor key borrowing

- A private experiment replaced temporary encoded keys with row positions and cached canonical hashes.
  It retained raw selected-field identity, complete validation, direct lookup through two groups, promotion
  order and separate classic/native passes. Construction-only metadata retired before plan publication.
- Complete outcomes, reads and ownership agree. Constructor and whole-query allocation traffic decrease;
  every measured whole-query memory peak stays equal.
- Original complete-query throughput gates fail. Runtime, shared helper, tests and factory are restored
  exactly; borrowing is not retained. Fewer temporary copies do not establish faster complete queries.
- See [the measured record](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/histogram-constructor-borrowing-set-aside-qualification.json) and
  its scope (old guide, section "Set-aside histogram constructor key borrowing"). No new owner, field, raw array,
  public/data contract or cap is retained; follow-ups do not replace primary gates.


## Set-aside histogram delivery lookup

- A private experiment sorted existing frozen nonplural active groups by numeric ID above four total groups.
  Checked direct/binary presence lookup and locally returned positions removed repeated group scans without
  adding a retained owner. Logical/plural enumeration, cache IDs and phase-publication points stayed unchanged.
- Complete debug semantics, request traces, cancellation, cache flags, sample/byte ownership and work-growth
  checks passed. Actual debug layouts agreed; complete-query gains were not measured.
- Actual release fixture/default-C linked sections grew 16,352/9,700 bytes, exceeding the frozen 8,192-byte
  ceiling each. Both implementation files were restored exactly. No lookup optimization is retained.
- See [the measured record](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/histogram-delivery-lookup-set-aside-qualification.json) and
  its scope (old guide, section "Set-aside histogram delivery lookup"). No changed public/storage/provider/metadata
  contract.


## Set-aside shared histogram group ordering

- A private experiment shared the existing enumeration comparator with a numeric-mode boolean, enabled only
  for frozen nonplural populations above four. Logical/plural/tiny label/drop ordering stayed ordinary.
  Checked direct/binary presence lookup and locally returned positions removed repeated group scans without
  adding a retained owner. Logical/plural enumeration, cache IDs and phase-publication points stayed unchanged.
- Complete debug semantics, request traces, cancellation, cache flags, sample/byte ownership and work-growth
  checks passed. Actual debug layouts agreed; complete-query gains were not measured.
- Actual release fixture linked sections grew 12,248 bytes, exceeding the frozen 8,192-byte ceiling. The
  default-C link grew 508 bytes and passed. Both implementation files were restored exactly; no variant retained.
- See [the measured record](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/histogram-shared-order-set-aside-qualification.json) and
  its scope (old guide, section "Set-aside shared histogram group ordering"). No changed
  public/storage/provider/metadata contract.


## Set-aside typed histogram selection

- A private experiment used a two-variant transient selection type to carry native rows or active classic
  positions. Global binding identities remained separate. Shared numeric ordering and checked lookup removed
  repeated scans without adding a persistent owner or raw-history storage.
- All focused semantic/control checks and 288 complete-query resource pairs passed. All four default-feature
  C-consumer footprint gates passed. Fixture footprints were recorded separately under a prospective policy.
- The larger-case timing median improved by about 5.6% in `release` and 2.0% in `release-min`. The latter
  missed the frozen 3% requirement, so both implementation paths were restored. No runtime variant was retained.
- See [the measured record](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/histogram-typed-selection-set-aside-qualification.json) and
  its scope (old guide, section "Set-aside typed histogram selection"). Historical failures and public contracts remain
  unchanged.

## Validated Sum acquisition reuse

- **Choice:** extend the existing completed initial Avg acquisition admission to Sum. Reuse the same checked
  window geometry and publication path; keep Sum's zero-initialized compensated arithmetic and operation order.
- **Failure and ownership:** complete page validation, closure and terminal checks precede credit. Native/mixed
  allocations, including stale history, retain consuming validation; later native arithmetic keeps its phase.
  No raw-history cache, persistent field, provider/ABI or limit change follows.
- **Evidence:** the [finite qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/sum-acquisition-qualification.json) and
  measured scope (old guide, section "Validated Sum acquisition reuse") distinguish complete outcomes, logical
  statistics,
  physical reads, memory and timing. SRE parents are produced by each candidate, not copied from Go.
- **Trade-off:** the original 8,192-byte C-consumer growth ceiling fails only on ARM64, whose compiled text grows
  8,256 bytes. Decision 65.A explicitly accepts that specific increase. Native profiles and ARM32 have zero
  combined text/data/BSS growth; measured query-memory peaks do not increase. This grants no general size allowance.

## Rejected Count acquisition reuse

Count could reuse the completed initial Sum/Avg acquisition without adding raw-history storage. A finite candidate
preserved results, progress, logical reads and cleanup, including native/mixed/stale membership. It halved measured
Count reads, but failed the frozen release-min Avg-control timing criterion. The diagnostic repeat did not replace
that failure. The candidate was restored; the accepted admission remains Sum/Avg only. See
[count-acquisition-investigation.json](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/count-acquisition-investigation.json) for exact evidence and limits.

## Rejected Count driver specialization

A shared const-generic fold body was tried to isolate Count from the numerical specialization. It preserved the
focused semantic and ownership checks but added 72,116 bytes to the native release C executable, exceeding the
frozen footprint criterion. A single source body does not guarantee a compact compiled result. This candidate was
restored; see [count-specialization-investigation.json](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/count-specialization-investigation.json). The previous
Count admission experiment remains separately rejected under its original timing criterion.

## Rejected Present acquisition helper

Presence can reuse the completed acquisition result under the existing window proof. When allocated histograms
require consuming replay, that completed pass determines both presence and progress; the existing result lease
must remain. A changing-provider regression demonstrated this distinction.

The tested small helper passed focused checks but grew the native release C executable by 34,852 bytes,
exceeding its frozen footprint criterion. It was restored. Source size alone does not establish emitted size;
see [present-acquisition-investigation.json](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/present-acquisition-investigation.json). Count experiments remain
separately rejected under their original criteria.

## Shared acquisition validation visitor

- **Choice:** use a module-private named no-op visitor generic only over the error type for the initial acquisition
  probe. Its compiler identity no longer includes the consuming callback type. The consuming path is unchanged.
- **Contract:** preserve all existing traversal, validation, error, cancellation, credit and ownership phases.
  No persistent state, allocation, provider/ABI, arithmetic or query-limit change is introduced.
- **Evidence:** the [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/acquisition-visitor-qualification.json) and
  measured scope (old guide, section "Shared acquisition validation visitor") record emitted bodies, every section size,
  complete query/accounting equality, original comparisons and actual C callers. All frozen footprint/timing gates pass.
- **Limits:** this reduces compiled size on the measured builds. Timings and measured query-memory observations
  are roughly unchanged and exactly unchanged respectively. Present read reuse remains a rejected separate experiment.

## Shared Present acquisition

- **Choice:** eligible unanchored Present reuses completed acquisition and avoids the second float-window read.
  Both no-op callbacks use the existing named visitor directly; it is now crate-private for this caller.
- **Ownership and failure:** validation and terminal checks precede useful-read credit. Populated allocated
  histogram history keeps consuming validation and uses that pass's full acquisition, including membership and
  progress. Existing finalization owns output credit; global absence still visits every series.
- **Boundary:** reuse the existing checked window geometry. No new state, allocation, raw history, provider/ABI,
  arithmetic or limit change; other folds and unproven paths remain unchanged.
- **Evidence and trade-off:** the [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/shared-present-acquisition-qualification.json) and
  measured scope (old guide, section "Shared Present acquisition") retain complete outcomes, physical reads, unchanged
  logical credits, nonincreasing memory, all section sizes and the slower individual Sum control. Growth is
  measured against the already smaller shared-visitor build. All original frozen gates pass without exceptions.

## Shared fold validation visitor

- **Choice:** the remaining production no-op Sum/Avg consume callback uses the existing named function item.
  Stateful callbacks and the independent reference-test closure remain unchanged.
- **Contract:** callback type identity changes; phases, controls, progress, credits, arithmetic and ownership do not.
- **Evidence:** [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/shared-fold-visitor-qualification.json) retains actual section savings, complete
  outcomes, exact observations, timing controls and finite native/ARM/C/original checks. No throughput claim.

## Count from completed acquisition units

- **Choice:** reuse completed sample units only for proven Float-only, unanchored Count windows. Strict emitted
  timestamp progression makes the existing count exact even when physical Seek revisits a sample.
- **Ownership:** complete validation and terminal checks precede useful-read credit. Allocated histogram history
  retains the existing consuming visitor and its actual count, progress, failures and reached credits. Output
  finalization retains its sample lease; no new fields, allocation, interface or limits are introduced.
- **Fallbacks:** preserve statistics, buffered, non-reduced, wider, direct and anchored paths; the Sum/Avg
  arithmetic probe remains unchanged. Native histogram weights are never interpreted as counts.
- **Evidence:** [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/count-acquisition-units-qualification.json) records exact outcomes, bounded
  histories, actual failure phases, lower measured reads/time, all compiled sizes and slower individual controls.

## Native histogram field-map contributor demand

- **Choice:** request existing contributor metadata for HistogramSum/Count/Avg at ordinary unequal range clocks.
  Keep binary replay certification and schedule admission unchanged. This initial checkpoint excluded StdVar/StdDev;
  the subsequent variance-map stage below extends only local demand.
- **Ownership:** reuse only completed same-key membership. Cold validation, preparation clearing, fresh selected
  values, next-clock checks and diagnostics stay with the existing owners. Raw histories remain paged.
- **Trade-off:** contributor membership adds accounted per-member/group metadata while removing repeated unrelated
  reads. The finite 128-group example adds 4,376 B to tracked Workspace peak and cuts allocation traffic by about 95%.
- **Evidence:** [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/native-group-map-contributors-qualification.json) retains full outputs, original
  diagnostics, actual C/ARM callers, all compiled costs and slower timings. No API, limits or language change.

## Native histogram variance-map contributor demand

- **Choice:** extend local demand to StdVar/StdDev using the same completed group-membership owner. Keep their
  bucket-dependent kernels, schedule exclusions and statistics-only decode exclusions unchanged.
- **Error phases:** child Done proves membership, not kernel success. Full Engine preparation can itself report a
  malformed bucket. Separate actual Engine tests and constructed post-Done Machine/propagation owners qualify
  those phases without pretending that constructed metadata proves Engine admission.
- **Cost:** contributor metadata increases the measured peak within its frozen allowance while removing unrelated
  raw reads and allocation traffic. All timing, control, memory and independent default-C size gates pass.
- **Evidence:** [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/variance-group-map-contributors-qualification.json) preserves exact original outcomes,
  cold/selected/next-clock errors, caller cleanup, slower individual timings and finite measurement limits.

## Completed scalar aggregate values

- **Choice:** extend the existing completed Float table to exact scalar()/MixedBinary consumers under a
  running nonstreaming plural OrderedRows range owner. Both operand orders retain scalar-first evaluation.
  Parentheses, ordinary clocks, resolved child identities and exact ReplayKeys must all agree.
- **Preparation:** local Demand distinguishes None, Contributors and ScalarResult. Existing recursive
  contributor seeds keep their meaning. ScalarResult crosses Paren/scalar and admitted literal-sided Binary edges, requests global
  ordinary parameterless aggregate provenance at Finish, and stops before the aggregate body.
- **Lifetime:** successful full reduction and diagnostics precede publication. Existing independent leases,
  replacement, preparation clearing and terminal checks remain authoritative. No new value-table representation,
  retained history, provider surface, arithmetic route or implicit limit is introduced.
- **Fallback:** one-pass/instant/equal/grouped/nested/fixed/unsupported-wrapper consumers and native or absent
  reduction outputs keep ordinary evaluation. Float NaNs and native-input COUNT may qualify as Float results.
- **Evidence:** finite qualification (old guide, section "Completed scalar aggregate values") includes complete
  originals, actual cold/warm/new-clock failures, C logical statistics/cleanup, compiler layout, footprint, timing and
  memory costs. The prior grouped-join-only admission description records the preceding checkpoint.

## Rejected literal scalar arithmetic trial

- Existing scalar-result demand and completed Float ownership were experimentally extended through direct
  Number-sided Binary ancestors with exact pending-phase/child proof. Ordinary arithmetic remained unchanged.
- The native timing/memory panels passed, but ARM64 linked growth exceeded the frozen ceiling by 700 bytes.
  The implementation and coupled test changes were restored at that checkpoint. The later
  [literal scalar arithmetic qualification](#literal-scalar-arithmetic) records its accepted continuation.
- The [negative qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/scalar-arithmetic-rejected-qualification.json) retains every measured cost and
  source binding. A pure structural Binary predicate was separately tested and rejected below, not treated as an
  exception to this trial's gate. No numerical, storage, API or accounting contract changed.

## Rejected structural scalar arithmetic trial

- A pure Binary operand/phase classifier preserved the intended cache admission while removing the previous
  helper's unnecessary preprocessing context. Its linked ARM64 C cost still exceeded the unchanged ceiling.
- This successor was rejected at the early size gate, before functional or performance qualification.
  Exact restoration left the scalar-only optimization unchanged at that checkpoint; both failed gates remain historical.
- The [negative record](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/scalar-structural-rejected-qualification.json) makes no throughput or memory claim.
  Source length and fixture size are insufficient evidence for shipping executable footprint.

## Rejected scalar arithmetic inline hint

- An ordinary inline hint did not fold known caller facts: the ARM64 code text remained byte-identical to the
  rejected structural variant. CPU workaround handling and the footprint ceiling were unchanged.
- The early size gate rejected this variant before runtime qualification. Exact restoration leaves the accepted
  engine unchanged; [retained evidence](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/scalar-inline-rejected-qualification.json) reports no new performance gain.
- This closes the tested helper representations without selecting further arbitrary layout changes.

## Rejected C output label capacity hint

- Known-length output descriptor hints preserved lazy check/work/allocation order in the source trial, but failed
  the early ARM64 linked-size gate. [Evidence](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/output-label-capacity-rejected-qualification.json) separates
  24,480 bytes of additional linker padding from the two 12-byte function increases.
- At that rejection, runtime allocation savings remained a prediction. The exact owned diff was reversed; no compiler workaround,
  acceptance threshold, public interface or accepted runtime behavior changed.

## Proportional compiled-footprint review

The user revised the footprint policy on 2026-10-21. Minor fixed executable growth must not stop a useful
improvement merely because it crosses an experimental absolute-byte threshold. The blanket 8,192-byte veto
is retired for subsequent qualification decisions; it is not replaced by another arbitrary hard cutoff.

- Report compiled code, data and BSS separately from measured runtime allocations and RSS. A linked test
  executable's size is neither the complete Netdata executable's size nor a per-query memory charge.
- Report the before/after sizes, absolute and percentage changes, target/profile, and measured benefit.
  Track cumulative growth against an identified baseline as well as the immediate predecessor.
- Continue through minor fixed growth without requesting another exception when the change provides useful
  coverage or a demonstrated performance or memory benefit and satisfies the other qualification requirements.
  Discuss material resource trade-offs, target constraints or regressions with the user.
- Evaluate runtime memory separately, including costs that scale with concurrent queries, series or samples.
  This policy does not relax correctness, ownership, paging, accounting, throughput or query-memory requirements.
  It changes no configured query limit or compiler/CPU-workaround option.
- Preserve historical failed gates and their actual source/binary measurements. A later policy change permits
  renewed qualification; it does not retroactively turn an incomplete or failed experiment into a passing one.

For the retained scalar arithmetic trial, the ARM64 C consumer's code + data + BSS grew from 6,871,886 to
6,880,778 bytes: 8,892 bytes, approximately 0.13%. The user accepts this fixed increase. Its remaining
qualification was still required before accepting the optimization and is now recorded in
[Literal scalar arithmetic](#literal-scalar-arithmetic). The earlier
[negative record](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/scalar-arithmetic-rejected-qualification.json) retains the measured target benefits,
individual slower cases and unfinished checks.

## Literal scalar arithmetic

- Shared `literal_scalar_child` recognizes typed Binary operands with exactly one immediate Number sibling.
  Preparation forwards existing scalar-result demand only to the other operand.
- Runtime requires the exact pending child: phase zero with both slots empty, or phase one with completed left
  and empty right. Syntax and slot presence establish literal identity without floating equality.
- The ancestor walk still requires scalar(), exact ordinary clocks/keys and actual plural ordered consumption.
  Every arithmetic continuation remains unchanged; only the completed aggregate value is cached.
- Parenthesized/unary/compound/data-dependent siblings and call-based min/max retain ordinary evaluation.
  Native/absent values remain uncached. No new state or buffer is added.
- Finite results, errors, callback phases and costs are recorded in the qualification (old guide, section "Literal
  scalar arithmetic"). Historical scalar-only evidence retains its original scope.

## C output label descriptor capacity

- Both known-length C output-label loops reuse `AccountedVec::push_with_capacity_hint`; capacity is bounded by
  the final count only when another allocation is needed. Required growth and old/new allocation overlap remain accounted.
- Per-label cancellation and work precede the push. No eager allocation, copied label bytes, metadata owner,
  retained descriptor cache or output table change is introduced. Metadata END and query callback errors keep their semantics.
- Measured savings concern transient descriptor capacity and allocation traffic. Whole-query peaks can remain unchanged
  because other owned state dominates. Timing and cumulative fixed-binary costs remain separate measurements.
- Finite qualification (old guide, section "C output label descriptor capacity") records actual C calls, all slower
  primary cases, their bounded follow-up, native/ARM ownership checks and precise retained-versus-current evidence
  attribution.

## Rejected scalar arithmetic ownership transfer

- ScalarBinary was tested with an existing input sample lease moved to its result after successful arithmetic.
  The experiment targeted mutex/reference bookkeeping, not heap memory. The missing-owner fallback followed frame release.
- Complete native pilot outputs and fixture non-time observations matched, but release-min scalar-family timing
  missed the benefit criterion fixed before implementation. Exact baseline runtime and tests were restored.
- Retained negative qualification (old guide, section "Rejected scalar arithmetic ownership transfer") records all
  samples, both profiles, unchanged memory, unrun broader checks and source attribution. No new ownership rule was
  adopted.


## Completed binary subquery clocks

- **Decision:** reuse a constant-size interval of actually completed clocks for direct, certified unique Float
  binary subqueries. Keep selected values and membership fresh; do not retain a metric-by-time matrix.
- **Admission:** bare selector operands, one-to-one ordinary arithmetic/comparison, no fill or delayed-name mode,
  and a real range consumer through only transparent parentheses/same-node ordering frames. Every child-domain
  field stays exact; only checked positive aligned clocks can extend contiguous credit.
- **Completion:** successful unrestricted binary Done earns credit. A stopped endpoint, failed/native/nonmonotone
  discovery or restricted read cannot extend it. Selected left and right are rediscovered in order even if left
  is absent; ordinary pair reacquisition, matching, filtering and arithmetic remain authoritative.
- **Ownership:** one accounted interval per eligible plan, plus accounted active-attempt state. No partial
  global membership or generic prefix publication on restricted execution. Frozen child plans may be consumed
  during ancestor preparation; preparation-to-final clearing, replacement and recertification invalidate credit.
- **Measured trade-off:** the fixed synthetic target family takes about 40–41% of baseline time. One 16-pair
  case fetches 66,432 rather than 529,664 entries with a 529 B lower workspace peak; four-pair cases add 144 B.
  One aggregate-ratio control remains 10.3% slower in the fixed follow-up, with unchanged reads/work and an
  unresolved cause; a separate CPU diagnostic is mixed. Acceptance follows the predeclared family gates.
  The report preserves all controls and compiled costs separately from runtime memory. These observations
  do not establish live-dbengine throughput or RSS.
- **Evidence:** [completed-clock qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/derived-binary-clocks-qualification.json) and the corresponding
  reproduction procedure (old guide, section "Completed clocks in binary subqueries"). Initial non-activation,
  mismatched
  original options and strict order differences remain historical evidence, not silently converted passes.


## Unchanged provider resource snapshots

- **Decision:** skip ledger mutation for an entirely unchanged resource batch, after same-query validation.
  Borrow the first lease's live query owner for validation; clone it only for the existing changed-batch body.
- **Preserved:** all provider callbacks and hierarchy snapshots, ownership rejection, changed-batch locks,
  release-before-acquire transfers, exact memory counters and existing control/error phases. No new state or cap.
- **Measured result:** target-family time falls about 14% in the fixed synthetic panel; every reported nonelapsed
  observation matches. Preserve individual slower measurements and their single follow-up; no universal or live
  throughput claim follows. Compiled costs are separate from runtime memory.
- **Evidence:** [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/unchanged-resource-snapshots-qualification.json) and
  procedure (old guide, section "Unchanged provider resource snapshots"). This is separate from the rejected generic
  zero-count
  experiment; `MemoryLease::resize` and provider callback frequency remain unchanged.


## Completed grouped subquery clocks

- **Choice:** reuse the existing checked clock interval for direct Float-output SUM(rate) subqueries, with existing
  grouping membership. Selected contributors always read fresh values and run ordinary arithmetic.
- **Completion:** full child exhaustion plus selected-group finalization; no claim about unselected groups.
  Truncation, failure, own diagnostic preparation and preparation-to-final transitions cannot retain new credit.
- **Kinds and diagnostics:** emitted Float-only is not a raw-history certificate. Complete rate preparation owns
  mixed-window warnings, including absent nonmembers; native outputs retain fallback.
- **Memory:** lazy accounted constant-size interval, existing group/member metadata, no raw-history or value cache.
  Existing contributor plans carry the optional fields even when this optimization is not admitted.
- **Trade-off:** about 64% lower target-family time in the finite panel, with 512–816 B extra target workspace.
  Existing two-plan controls add 48 B; longer tested time extents keep workspace flat. Compiled costs and limits
  remain separate in the [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/grouped-subquery-clocks-qualification.json) and
  procedure (old guide, section "Completed clocks in grouped subqueries").


## Grouped rate-family admission

- **Choice:** admit only direct increase and delta beside rate in the existing grouped SUM subquery path.
  Keep the same Float-output proof, clock identity, fresh contributors and actual completion owner.
- **Arithmetic:** retain distinct kernels, including negative-gauge delta and start-aware counter increase.
  Shared storage traversal does not authorize arithmetic rewriting.
- **Memory:** no added fields or values; newly admitted paths activate existing bounded metadata.
- **Validation:** explicit enabled-start profiles, complete baseline and pinned-original outcomes, required-read
  failures and actual C consumers. Source, timing and proportional executable costs are in the
  [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/grouped-rate-family-qualification.json).


## Composed grouped ratio clocks

- **Choice:** compose existing grouped rate-family and unique pair intervals for direct one-to-one DIV subqueries.
  Reuse a shared static operand predicate and existing proven contributor plans; do not add a numerical cache.
- **Completion:** group exhaustion/finalization and binary Done remain independent. Exact resolved edges and clocks
  permit one binary parent crossing for group consumers; binary consumers still require direct range ancestry.
- **Values and diagnostics:** both operands execute fresh ordinary kernels. Complete preparation retains mixed and
  absent-series diagnostics; unsupported shapes keep fallback. Preparation-to-final clearing removes both credits.
- **Costs:** existing metadata becomes active without new fields. The measured larger case reduces both reads and
  workspace; the smaller case adds 344 B. Finite timings, per-target executable costs, original-order differences and
  all slower controls remain in the [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/grouped-ratio-clocks-qualification.json) and
  procedure (old guide, section "Completed clocks in grouped ratio subqueries").


## Completed classic histogram discovery

A consumed literal histogram_quantile over direct SUM(rate/increase/delta) may compose existing child
completed-clock proof with frozen classic bucket metadata. Input proof is computed once and is independent
of ordered output certification: nonempty Float-only rows, single heads, strictly increasing input ordinals
and parsed bound/group membership. A borrowed filter carries the classic group and enumerates bucket-output
ordinals; the existing SUM union expands raw contributors. Equal numeric bounds with distinct text remain
distinct inputs. No new membership array, value cache or histogram completion owner is introduced.

Only the exact admitted Histogram vector edge permits one ancestry crossing, with unchanged ReplayKey checks.
The first cold discovery and histogram's own diagnostic preparation remain complete. Later selected discovery
requires an already completed child clock; ordinary bucket-count reads remain fresh. Child completion cannot
certify histogram arithmetic, disappearance is decided from current values, and preparation progress clears
before final delivery. Unsupported shapes retain fallback. The existing binary-parent route is preserved.
See [the finite qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/histogram-discovery-qualification.json) for actual layouts, callback failures,
changing membership, special literals, complete original comparisons and proportional runtime/compiled costs.


## Completed grouped average clocks

- **Choice:** extend the existing grouped rate-family admission from SUM to SUM/AVG, including supported ratio
  and classic histogram compositions. Require the same nonempty Float-only, single-head child output proof.
- **Arithmetic:** recreate ordinary selected-group state; count only currently emitted contributors and preserve
  their order, compensated sum, overflow-to-incremental-mean transition and final division. Do not cache averages.
- **Completion:** keep child exhaustion and selected-group finalization as the owner. Binary pair and histogram
  completion remain separate; preparation credit clears before final delivery. Native/delayed/clock fallbacks stay.
- **Memory:** activate existing accounted membership and lazy intervals without adding fields or raw/value arrays.
  The larger measured direct case adds 816 bytes while reducing fetched entries by about 87%; its ratio reduces
  both entries and workspace. Longer tested time extents keep workspace fixed.
- **Evidence:** unequal and changing populations, mixed reducers, overflow, required failures and actual C callers
  are covered by the [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/grouped-average-clocks-qualification.json). Finite native timing and compiled
  costs remain distinct from live-provider throughput and process RSS.


## Completed ordinary grouped clocks

- **Choice:** use the existing ordinary-aggregation predicate for grouped rate/increase/delta admission. Retain
  the same Float-only, single-head child proof and all clock/parent checks, including ratio and histogram paths.
- **Arithmetic:** fresh groups preserve current membership and source order. COUNT/GROUP visit all required
  children; MIN/MAX preserve zero/NaN choices and sample ownership; STDVAR/STDDEV keep ordered online updates.
- **Completion:** retain child exhaustion plus selected-group finalization. Pair/histogram completion stays
  separate, and preparation credit clears before final delivery. No saved aggregate values or new owner is added.
- **Memory:** activate existing accounted contributor/interval metadata; raw data remains paged across both axes.
  Measured extent peaks stay fixed, while series-dependent metadata and result storage retain their existing costs.
- **Evidence:** complete before/original comparisons, reducer-specific numerical cases, actual required-read
  failures, C callbacks and native/ARM execution are recorded in the
  [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/ordinary-grouped-clocks-qualification.json). Native synthetic timing is separate from live data.


## Completed grouped comparison clocks

- **Choice:** recognize one literal scalar comparison around an existing interval group or certified grouped ratio.
  Preparation propagates contributor demand through the exact vector edge; runtime admits the same live map edge.
- **Scope:** keep parenthesis, clock, invariant and matrix checks. Limit comparison crossings with local traversal
  state, independently of the existing group-to-ratio allowance. Raw pairs and histogram wrappers stay excluded.
- **Semantics:** retain fresh comparison values, source-ordinal slices, scalar-first order, names/duplicates and
  logical statistics. Filtering removes samples; boolean comparisons retain zero. No comparison result earns credit.
- **Ownership:** existing Group/Pair completion and final clearing remain authoritative. No new retained owner,
  mapping table or value cache; raw samples stay paged across time and series.
- **Evidence:** the [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/grouped-comparison-clocks-qualification.json) records complete before/original
  outcomes, causal failure/completion tests, C/ARM execution and distinct query-memory/compiled costs.


## Completed grouped arithmetic clocks

- **Choice:** extend the existing literal binary-vector proof to the seven ordinary arithmetic operators,
  preserving comparisons. Preparation and runtime use the same resolved edge and eligible group/ratio owner.
- **Scope:** keep the immediate-number requirement, one-wrapper restriction and all clock/boundary/fallback checks.
  Rename private comparison-specific predicates; retain historical comparison tests and reports.
- **Semantics:** leave arithmetic kernels, scalar-first/left order, source slices, metadata and diagnostics unchanged.
  Nonfinite arithmetic results remain samples. Rate producers already remove reserved labels before grouping.
- **Ownership:** retain separate Group/Pair completion and final clearing; no new fields, owners or value cache.
  Raw samples stay paged across time and series, with existing series-dependent metadata and output storage.
- **Evidence:** the [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/grouped-arithmetic-clocks-qualification.json) retains independent numeric bits,
  complete baseline/original outcomes, causal failure/completion checks, C/ARM execution and all measured costs.


## Rejected broad fixed-map admission

- **Outcome:** fixed Float/unary admission over both groups and ratios failed its frozen ratio-family speed target;
  all runtime/test changes were reversed. See the [negative report](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/grouped-fixed-maps-rejected-qualification.json).
- **Finding:** Float Vector consumption truncates a ratio before Pair Done. Group completion cannot replace Pair
  completion or authorize skipping its unfiltered discovery. Parenthesized Call arguments resolve identically.
- **Implication:** preserve evaluation modes and independent completion proofs. A separately measured admission
  refinement may retain useful group/unary cases without enabling ineffective Float-over-ratio bookkeeping.
- **Limits:** positive subfamily results and passing finite semantics do not override the failed frozen gate.


## Qualified fixed maps over completed grouped clocks

- **Choice:** share a resolved vector-edge recognizer across preparation/runtime. Keep original literal binaries;
  initially admit unary ADD/SUB and fixed Float calls only over a qualified Aggregate child.
- **Reason:** Float calls over ratios stop before Pair Done, so their unfiltered discovery cannot reuse Group credit.
  Both ratio spellings initially remained generic. The separate prefix extension below covers them.
  Unary preserves its existing Matrix completion behavior.
- **Ownership:** retain all producer, clock, boundary and single-wrapper checks; no new cache, field or raw array.
- **Evidence:** the [refined qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/qualified-fixed-map-clocks-qualification.json) reports current outcomes,
  causal controls, finite speedups and all resource costs. The [broad trial](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/grouped-fixed-maps-rejected-qualification.json)
  remains rejected; its failed gate and source attribution are unchanged.


## Successful physical prefixes in grouped ratios

- **Choice:** reuse successful discovery and a common processed physical-row prefix for one fixed Float map over
  an already-qualified grouped DIV. Keep full Pair completion as a separate authority.
- **Reason:** Vector consumption can stop at one pair before Pair Done. Group completion alone cannot justify
  skipping other pairs. Prefix promotion therefore requires a contiguous successful sweep across every covered clock.
- **Ownership:** a lazy accounted constant-size certificate; fresh selected discovery/reacquisition; ordinary
  fallback for absent or invalid selected inputs; reset with preparation. No raw/value or clock-history cache.
- **Limits:** existing unique Float frontier, one-to-one DIV, no fills, one map and unchanged clock domain.
  Other operators and nested maps keep existing behavior.
- **Evidence:** [ratio-prefix qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/grouped-ratio-prefix-qualification.json) separates clock discovery,
  common-prefix advancement, full Done, sparse suffix cancellation, actual provider faults and measured costs.


## Unary over a fixed Float group map

- **Choice:** extend completed grouped-clock reuse through exactly Unary → fixed Float → qualified Group.
- **Reason:** Unary consumes Matrix, so the inner Float can finish its Group. An outer Float or scalar binary
  consumes Vector and cannot use the same completion argument.
- **Ownership:** reuse existing Group completion; return immediate resolved edges and preserve every intermediate
  clock/boundary check. No new owner, raw/value cache or evaluation mode.
- **Limits:** literal parameters, actual qualified Group and exactly two maps; ratio producers and further wrappers
  retain their existing paths. Final endpoint truncation and preparation clearing remain unchanged.
- **Evidence:** [unary/Float group qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/unary-float-group-clocks-qualification.json) records causal tests,
  complete outcomes, all slower/cost observations, source phases and native/ARM caller checks.


## Delivered histogram in an instant-rate probe

- **Choice:** stop provisional Float endpoint updates only after a histogram reaches the eligible probe callback.
- **Reason:** successful delivery proves the original consuming fallback will discard these tentative values.
  Allocation alone is insufficient because it includes stale and undelivered history.
- **Lifetime:** keep earlier endpoints until the established post-probe clearing point; continue validation and
  skipped-Float control polling. Native copies and final arithmetic remain in consumption.
- **Accounting:** count actual eliminated copy work honestly; failed-probe sample peaks can decrease. No new
  persistent owner, raw array, public interface or fixed query cap.
- **Evidence:** [mixed instant probe qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/mixed-instant-probe-qualification.json) separates complete
  results, causal ownership/failure checks, native/ARM callers, query-memory observations and compiled costs.


## Completed grouped selector clocks

The later [direct delayed-group extension](#completed-direct-groups-with-delayed-metadata-removal)
adds a separate identity proof; this section retains its original qualification scope.
The later [mapped-selector interval extension](#completed-mapped-selector-intervals) qualifies the existing fixed-map callers.

- **Choice:** extend the private ordinary-group recognizer to allow direct instant selectors only at consumed
  subquery demand and Group interval qualification. Four composition callers remain rate-only.
- **Proof:** delivered Float-only/single-head descriptors cover the actual child clock grid. Raw history can
  contain unselected histograms. Existing replay schedule and successful Group Done establish exact-key credit.
- **Ownership:** reuse existing grouping metadata; cold traversal remains complete and warm selected values
  are read fresh. No raw-value array, public contract, retained-data change or new query cap.
- **Cost:** measured Workspace grows 544B at four groups and 816B at sixteen groups while repeated reads and
  allocation traffic fall. Time-extent observations are at fixed cardinality, not a universal memory bound.
- **Evidence:** [grouped selector qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/grouped-selector-clocks-qualification.json) separates strict
  and agreed-order results, actual C callback controls, native/ARM checks and compiled/runtime costs. Reference
  capture options must match requests; a fixed-lookback adapter does not qualify custom-lookback inputs.


## Completed literal-comparison set discovery

- **Choice:** admit one literal-scalar comparison over direct Selector/Paren operands only on multi-step grids.
  Two local traversal guards prevent extension into projection wrappers, chains or arbitrary calls; existing
  raw/projection/nested-set paths retain their checks. Shared fixed-map resolution owns scalar/type validation.
- **Proof:** original child uniqueness and final Float/single-head certification remain required. Both actual
  discovery streams must finish at the exact key before reuse. Warm selected comparisons execute freshly.
- **Diagnostics:** final Float output does not certify raw Float-only history. Full comparison preparation owns
  incompatible native annotations and transfers them before raw child descriptors are released.
- **Ownership:** reuse the existing current-key bitmap and serial Plan lifecycle. No new retained state or raw
  cache; preparation clears completion before final evaluation. False bool values remain present set members.
- **Cost:** target Workspace increases280B; a nested-set control increases560B. Read/time reductions and all
  fixed/cumulative compiled costs are measured separately. No new implicit query cap or universal memory claim.
- **Evidence:** [comparison-set qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/comparison-set-discovery-qualification.json) separates complete
  baseline and original-policy checks, strict ordering differences, malformed-storage exclusions, actual callback
  phases and portable tests. Single-tick and other computed operand classes keep their existing fallbacks.


## Completed ordinary-window set discovery

- **Choice:** admit direct ordinary per-series Rate/Fold calls, optionally under one literal comparison, on
  multi-step grids. Reuse the existing direct-Matrix/Selector validator and common source/scope/producer clocks.
  Global absence, Numeric reducers and unsupported geometry retain their existing evaluation paths.
- **Proof:** both actual discovery streams complete at the exact key; original uniqueness and final Float,
  single-head descriptors remain mandatory. Zero bool outputs are present. Completed preparation owns native
  suppression diagnostics even when final descriptors contain only floats.
- **Ownership:** reuse the current membership bitmap and serial Plan lifecycle. Selected original expressions
  preserve existing window evaluation, including same-clock fold reuse. No new raw history or values cache.
  Direct label-wrapped windows remain excluded, while independently qualified nested set plans may compose.
- **Cost:** measured target Workspace increases280B; a nested-set control increases560B. Time/read reductions,
  all individual controls and proportional/cumulative compiled costs are reported separately, without new caps.
- **Evidence:** [window-set qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/window-set-discovery-qualification.json) records complete baseline and
  original comparisons, strict ordering differences, calibrated failures, C read boundaries and portable checks.
  C tests must observe actual required reads: an output callback does not imply the next row must read storage.


## Completed clocks in nested grouped subqueries

The later [delayed nested-group extension](#completed-nested-groups-with-delayed-metadata-removal)
adds a separate metadata proof; this section retains its original qualification scope.

- **Choice:** qualify exactly two ordinary aggregate levels under a direct consumed range, with an existing
  selector/rate/increase/delta terminal. Keep one-level map, ratio and histogram composition admission unchanged.
- **Preparation:** propagate grouped demand through the outer aggregate only for this shape. Require prepared
  inner interval support and outer Float/single-head descriptors; syntax alone cannot qualify the outer plan.
- **Completion:** preserve separate existing plans and child output ordinals. Runtime ancestry permits one
  collecting aggregate edge, requiring both prepared plans and exact clocks. Each level earns its own interval;
  completed inner work can coexist with an uncredited truncated outer endpoint. Failure and clearing retain
  their existing ownership, including ordinary selected evaluation and same-clock fold reuse.
- **Cost:** add no state fields or raw/value cache. Finite targets take about 64–69% less time; measured maximum
  Workspace increase is 1,248 bytes. Read/work, individual controls, fixed-cardinality extent and proportional/
  cumulative compiled sizes are recorded separately in [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/nested-grouped-clocks-qualification.json).
- **Boundary:** third-level and wrapped nested groups remain valid generic expressions. Their optimization is
  independent work, not omitted support or a reason to broaden the direct ancestry proof implicitly.


## Completed clocks through projected groups

- **Choice:** allow one nonmerging label_join/label_replace over one ordinary selector/rate/increase/delta
  group under a directly consumed subquery. Keep the existing projection and group owners.
- **Proof:** preparation preserves grouped demand only for this shape. Runtime requires equal binding/output
  counts, exact resolved child and clock ancestry, and an existing interval-capable group. Each output has a
  source; equal counts rule out merged aliases. A merged prepared plan does not earn runtime interval credit.
- **Ownership:** preserve label validation, duplicate detection, diagnostics, ordered source translation,
  actual completed traversal, ordinary selected evaluation and final clearing. Add no fields or raw/value cache.
- **Cost:** finite target families take about 59–68% less time, with measured maximum Workspace growth112bytes.
  Read/work, all category peaks, individual controls, extent and proportional/cumulative compiled costs remain
  separate in [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/projected-grouped-clocks-qualification.json).
- **Boundary:** broader compositions and merged aliases keep their valid generic evaluation. All-Float ordinary
  groups retain contiguous ordinals; sparse clock membership does not imply reordered whole-query bindings.


## Validated extrema acquisition reuse

- **Choice:** ordinary Min/Max joins the existing Sum/Avg acquisition gate, using the same window proof and
  original selection order. No new storage, state field or public contract is introduced.
- **Ownership:** retain the existing extremum earlier; complete validation, closure and controls precede
  publication and Float-only shortcut credit. Histogram allocation still requires consumption, which credits
  each reached sample. Late failures release provisional values.
- **Boundaries:** anchored/statistics/buffered/wider geometry and derived folds remain unchanged. Timestamp
  extrema and variance are separate opportunities, not unsupported expressions.
- **Evidence:** [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/extrema-acquisition-qualification.json) and
  measured scope (old guide, section "Validated extrema acquisition reuse") retain exact comparisons, early-lease
  failures,
  38–45% target time reductions, unchanged measured category peaks and separate proportional compiled costs.


## Validated variance acquisition reuse

- **Choice:** ordinary Stdvar/Stddev join the established numeric acquisition gate under the same window proof.
  The existing scalar accumulator performs identical updates; final division and square root remain after acquisition.
- **Ownership:** no new persistent field or buffer. Complete validation, closure and controls precede publication
  and Float-only shortcut credit. Histogram allocation still requires consumption with per-sample credit;
  unsupported geometry keeps the existing path.
- **Evidence:** [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/variance-acquisition-qualification.json) and
  measured scope (old guide, section "Validated variance acquisition reuse") retain original arithmetic edge cases,
  33–39% lower target query times, unchanged measured memory peaks and separate proportional compiled costs.


## Validated endpoint acquisition reuse

- **Choice:** First/Last join the existing ordinary acquisition gate; the existing selected value is retained earlier.
- **Ownership:** preserve histogram copying/normalization and mandatory consumption. Partial-copy and later-cursor
  failures release all owners; complete validation and controls precede results and Float-only shortcut credit.
  Required histogram consumption credits each reached sample. No new persistent state.
- **Names:** direct endpoint results retain the metric name, including mixed histories. Arithmetic consumers apply
  their normal name rules. Geometry fallbacks and derived folds retain their established paths.
- **Evidence:** [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/endpoint-acquisition-qualification.json) and
  measured scope (old guide, section "Validated endpoint acquisition reuse") record 36–58% lower target times,
  unchanged measured peaks including wide histograms, and separate proportional compiled costs.


## Validated regression acquisition reuse

- **Choice:** ordinary Deriv/PredictLinear acquisition updates the existing scalar NumericStep provisionally.
  Validation, required histogram consumption and final controls still precede completion and publication.
- **Contracts:** retain exact compensated arithmetic, prediction evaluation time, mixed diagnostics, parameter
  initialization, instant Numeric caching and shared/derived/fallback scanning. No new persistent storage.
- **Evidence:** [finite qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/regression-acquisition-qualification.json) and
  measured scope (old guide, section "Validated regression acquisition reuse") separate timing, accounted peaks,
  actual failure/control witnesses, preserved test correction and proportional compiled costs.


## Validated Changes acquisition reuse

- **Choice:** admit ordinary Changes to the existing acquisition proof and one-predecessor accumulator.
  Complete validation, required native consumption and terminal controls precede results. Float-only reuse
  credits reads after successful acquisition; required histogram consumption credits each reached sample,
  preserving reached credits on later cancellation or failure.
- **Contracts:** preserve native equality, raw strict timestamps, derived merge errors and all fallback paths.
  Resets remains separate because its native operation can return additional errors during evaluation.
- **Cost:** earlier predecessor ownership can modestly increase native-buffer overlap. Retain actual peak
  changes, failed preparation records, complete reference comparisons and proportional compiled costs in the
  [finite report](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/changes-acquisition-qualification.json)
  and measured scope (old guide, section "Validated Changes acquisition reuse").


## Rejected Float Resets acquisition

- **Decision:** retain the accepted Resets path. A Float-prefix acquisition candidate preserved results and
  native error order but added repeated work on required native/mixed consumption.
- **Evidence:** [negative qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/resets-acquisition-rejection.json) records useful Float savings,
  unchanged accounted peaks and persistent 8–23% individual mixed/stale regressions. Passing pooled controls
  did not override the explicit requirement to examine material native/mixed costs.
- **Disposition:** exact accepted runtime restored; failed candidate remains private evidence. No native
  error-phase relaxation or public contract change. Predecessor accounting is a separate future experiment.


## Same-query Float predecessor ownership

- Complete checked copying before taking any predecessor lease. Only a Float-to-Float replacement with a
  one-unit same-query owner transfers it; other paths construct ownership normally.
- Retain two units until the prior value is replaced, then return to one. Preserve saturation and output's
  independent owner. The transferred Float comparison is infallible; native comparisons retain their phases.
- This removes reference-count clone/drop operations without changing sample accounting updates or traversal.
  All 2,934 measured nonelapsed observation pairs agree; direct Float timings improve about 4–6 percent.
  Derived controls do not all improve. No new persistent fields, raw arrays, implicit limits or public contract.
- Use current proportional compiled-size review. The old stage 116 rejection and its then-fixed gate remain
  historical; they are not rewritten or treated as present performance evidence. See the current
  [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/previous-owner-reuse-qualification.json)
  and measured scope (old guide, section "Reused Float predecessor ownership").


## Single-reset correction ownership

- An eligible completed Float acquisition can certify zero or one decrease. Store the first reset predecessor
  in the existing Point slot; a second decrease clears it and permanently disqualifies that acquisition.
- Resize the existing sample lease at both transitions before `receive` can observe cancellation. Completed
  validation and terminal control still precede reuse. Native/stale-native allocation discards tentative state.
- Subtract last minus first before the single correction addition. Multiple resets retain chronological replay;
  start-enabled, Delta, raw/derived, statistics, buffered and uncertified paths stay unchanged.
- No field, raw history buffer, public option or new provider responsibility is introduced. Logical sample
  ownership may occur earlier on failed prefixes while the measured byte peaks remain unchanged. Record real
  read/work reductions; never equate a per-fold statistic with the total for a composed query.
- The [finite qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/single-reset-rate-qualification.json) records current-source results, both timing
  runs, proportional compiled costs and test-harness corrections without replacing historical evidence.


## Instant Boolean rate descriptor ownership

- A completed ordinary Float Rate/Increase child has the same presence, kinds, metric-name removal state and
  source ordinals as its literal Boolean parent. Reuse only at a root genuine instant request with matching
  source/scope/producer clocks and no invariant, boundary, ordered child or selector clock modifiers.
- Check each descriptor and terminal cancellation before taking completed output. Float-only descriptors
  must have no repeated/sorted heads or source list. Missing output falls back; completed empty output is valid.
- Transfer through ordinary roster output, preserving sparse ordinals and exact label ownership. Do not use
  projection bindings, copy labels or retain sample values. Keep child-order annotation merge, normal root
  statistics with zero local units, matrix preparation and normal child-output release.
- Final values are freshly evaluated through existing paged reads and arithmetic. Existing early/delayed
  duplicate phases and provisional output abort remain authoritative. Start-enabled folds still perform
  their required consuming passes; logical sample totals must not count removed preparation replay.
- Generic range (including equal endpoints), nested, dynamic, filtering, modified-clock and native-output
  paths remain valid. Literal arithmetic follows the extension below. The [finite qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/boolean-rate-preparation-qualification.json) binds complete
  original results, causal lifecycle checks, all slower controls, memory observations and compiled costs.


## Expired native endpoint ownership

- Instant-rate input owns at most two endpoints of each kind. Reuse the expired native owner only for
  incoming FloatHistogram fields, same-query accounting, absent custom bounds and matching optional-buffer
  presence/capacities. Fresh optional capacity is zero for empty input, otherwise max(length, 4).
- Consume the expired owner and zero its sample lease before the unchanged checked field-copy loop. Credit
  the replacement only after success. Failure/unwind drops partial storage with zero new sample credit;
  ordinary HistogramMutation is unsuitable because it credits partial state when its guard drops.
- Preserve endpoint rotation and drop ineligible expired ownership before fresh copying. Keep Float lease
  handling, source-copy work/polls, acquired native kinds, typed equal-time insertion and final arithmetic.
  Integer-origin owners may qualify for a later FloatHistogram; incoming integer histograms stay generic.
- Exact capacities prevent retaining historical wide buffers for later small endpoints. Capacity4 can still
  hold different logical lengths, so test changing sample weights independently of physical byte ownership.
- The [finite qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/native-endpoint-reuse-qualification.json) owns all-page original comparisons,
  actual callback/lifetime checks, native timing, allocation traffic and proportional compiled costs.


## Instant literal rate arithmetic ownership

- Extend the existing completed-child transfer to `binary_value::changes_metadata` operators. With
  Float operands these preserve membership and output kind, including NaN/infinity results; POW/MOD
  numerical-domain cases do not introduce evaluation errors beyond checked interruption.
- Keep every existing root/instant/literal/ordinary-selector/clock and descriptor guard. Take completed
  output only after descriptor and terminal control checks; retain ordinary statistics, annotation merge,
  matrix preparation, final fresh reads and duplicate handling. No new owner or cache is needed.
- Removed preparation arithmetic reduces work/polls; require bounded remaining interruption and release,
  not identical work indices. Separately test fresh final reads and actual root Map arithmetic interruption.
- The [finite qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/literal-rate-preparation-qualification.json) owns exact all-page results,
  explicit C outcomes/lifetimes, native timing, all resource observations and proportional compiled costs.


## Final native endpoint ownership

- Consume the final instant-rate native owner only when same-schema copying is identity: non-custom schema,
  absent custom bounds and absent-or-nonempty optional span/bucket arrays. Keep normalizing copies otherwise.
- Preserve the checked dispatch boundary before transfer. Reset detection must see original fields; retain
  fallback original ownership through subtraction, compaction and division. Preserve arithmetic/warning order.
- A partial move must leave Float endpoint sample leases alive through output accounting. Native result
  ownership is independent of endpoint slots; successful transfer, partial errors and warning-only exits
  must release every owner exactly once. No new history buffer or persistent state is needed.
- The [finite qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/native-final-owner-qualification.json) binds originals, resource observations,
  native timing, actual callers, cancellation/error cleanup and proportional compiled costs.


## Prepared native endpoint ownership

- After successful first-pair reset/start preparation, release the second native endpoint only when a
  separate final endpoint exists. Keep the second as the last fallback for two-point input.
- Preparation must finish before retirement: the optional zero histogram owns independent custom bounds,
  while preparation errors and mixed-schema exits preserve their previous phase and ownership.
- Preserve first/zero/last owners and all schema/reset replay, checked arithmetic and finalization. Continue
  cursor validation and control polling; no additional history or metadata state is needed.
- The [finite qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/native-second-owner-qualification.json) records full results, actual ownership
  and callback failures, all memory categories, native timings and proportional compiled costs.


## Aligned histogram arithmetic

- Pair slots directly only for identical complete single spans with more than one bucket, exact participating
  array lengths, nonwrapping signed index progression and no threshold-skipped first bucket.
- Preserve existing incoming-value negation and the ordinary/compensated accumulation helpers, including their
  NaN operand priority. Do not rewrite arithmetic or generalize admission to sparse or malformed layouts.
- Keep initial, span, each-bucket and completion control checks. Account the actual removed navigation work;
  do not add buffers, retained state or memory allowances.
- The [finite qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/aligned-merge-qualification.json) records exact original kernels and full queries,
  ownership/error/control checks, native timing, ARM correctness, C consumers and proportional compiled costs.


## Instant literal Sum and Avg ownership

- Extend completed literal range-fold preparation to ordinary Float `sum_over_time` and `avg_over_time`.
  Both drop the metric name and preserve successful Float membership beneath arithmetic or Boolean operators.
  Their singleton windows are valid; do not copy rate's minimum-two-point assumptions.
- Retain root/instant/literal, selector/clock and descriptor guards. Merge annotations before transfer,
  clear fold state, preserve logical sample statistics and perform fresh final reads and arithmetic.
- Sum/Avg reject a known non-Float first descriptor in constant-size admission. The full eligible descriptor
  scan remains checked and accounted; no unchecked variable-length scan or persistent state is introduced.
- Native fallback can have multiple preparation acquisitions. Place causal failure checks after the measured
  completed child phase, rather than assuming rate's acquisition number. Preserve late provider-error precedence,
  warning-only empty outputs, sparse source identity, duplicate handling and cleanup on interruption.
- The [finite qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/literal-fold-preparation-qualification.json) owns original full-query results,
  causal read/lifetime checks, actual C consumers, resource measurements and proportional compiled costs.


## Instant literal Count and extrema ownership

- Admit completed Count/Min/Max under the existing instant literal range-fold guards. Their successful values
  are Float and names are dropped. Keep the Sum/Avg first-native rejection specific to Sum/Avg.
- Count includes native and mixed samples without an ignored-histogram note; its numeric sample count differs
  from histogram-weighted logical accounting. Native-only extrema is empty; mixed extrema preserves Float and
  HistogramIgnoredInMixedRange. Singletons remain valid for all three functions.
- Preserve annotation merge, checked identity transfer, fold-state clearing, logical totals and final reads.
  An entirely empty result avoids final reads; partial native omission does not permit skipping the ordinary
  final selector traversal. Provider-error and duplicate publication order remain unchanged.
- Empty descriptor checks can poll cancellation without counted loop work. Test them with an already-cancelled
  token; retain work-triggered checks for populated scans and publication. No new state or buffers are needed.
- The [finite qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/literal-count-extrema-preparation-qualification.json) owns exact original outcomes,
  weighted-count and lifecycle evidence, native timing, actual C callers and proportional compiled costs.


## Instant literal Changes and Resets ownership

- Admit completed Changes/Resets through the existing instant literal preparation path. Their successful
  outputs are Float or empty and drop metric names, including native and mixed histories. Singletons produce
  a present zero; do not confuse zero with absence. Keep histogram-weighted logical accounting distinct from
  physical acquisition and fetched-sample counts.
- Require a syntactically direct Matrix argument before preprocessing these two new paths. Parenthesis
  unwrapping charges work even when a later modifier check rejects eligibility. Parenthesized windows remain
  generic; verify exact results, generic read counts, zero added admission work and cancellation. Existing
  functions retain their prior admission rules.
- Preserve full initial child completion, annotation merge, checked identity transfer, fold-state clearing
  and fresh final reads. Do not reuse predecessor values or alter native equality/reset helpers. Preserve
  public error conversion, provider failures, late-input-before-duplicate ordering and final arithmetic checks.
- Upstream map-assembled subquery rows retain the existing deterministic label-byte order contract. Keep
  strict failures separately and prove complete whole-row permutations for a specifically identified set;
  this is not permission to ignore order for arbitrary results or to change original captures.
- The [finite qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/literal-predecessor-preparation-qualification.json) owns the original outcomes,
  causal tests, native timing, actual C/ARM callers, failed initial attempt and proportional compiled costs.


## Instant literal Deriv ownership

- Admit completed Deriv through the existing instant literal path and direct-Matrix guard. Its zero-parameter
  Numeric preparation provides ordinary Float descriptors and a producer clock, including empty completion.
  Preserve the actual selector, clock, ordering and descriptor checks; do not generalize from Numeric to
  PredictLinear or smoothing. Parenthesized windows retain the generic path.
- A singleton or histogram-only window has no slope. Mixed history with just one Float also has no slope,
  but keeps `HistogramIgnoredInMixedRange`. Merge child diagnostics before transferring even an empty
  descriptor set. Preserve sparse ordinals and histogram-weighted logical statistics separately from reads.
- Keep regression arithmetic, fold clearing, error/duplicate priority and fresh final evaluation unchanged.
  An entirely empty result skips final traversal; when an ordinary row survives, final traversal still reads
  the mixed/native row. Test both cases, real arithmetic interruption, and empty/nonempty ownership cleanup.
- The [finite qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/literal-deriv-preparation-qualification.json) owns original outcomes, pre-change
  order-policy proof, causal read reductions, mixed empty warnings, native timings, C/ARM callers and compiled
  costs. Broader filters and numeric-function admission require their own proof and measured experiment.

## Compact cached window geometry

A completed fold snapshot keeps window geometry in its exact key. Stored progress uses the same field
layout as ordinary progress with a zero-sized geometry parameter; consuming conversion transfers every
other field and existing value/sample lease. A release-enabled assertion checks the producer geometry
before discarding its duplicate. Snapshot copies and prior-progress delivery reconstruct the full type
using the snapshot's own key, so the existing resume check still rejects a changed request geometry.

Cache lifetimes, lookup and control phases, sample accounting, arithmetic and provider reads stay
unchanged. Absent results may still carry meaningful progress. This adds no heap owner, raw history,
public contract or query cap. Full progress users keep their ordinary representation. Layout, memory,
throughput costs and finite compatibility evidence are recorded in
the qualification guide (old guide, section "Compact cached window geometry") and its linked report.


## Completed instant literal rate filters

- Admission requires a root ordinary instant comparison, exactly one immediate numeric literal, and a direct
  Rate/Increase Matrix selector. Effective clocks must match; modifiers, extended selectors, invariants and
  boundaries retain ordinary preparation. This changes optimization admission, not expression support.
- The existing `has_multiple` descriptor walk has a private statically specialized visitor. Ordinary callers use
  a no-op visitor; the eligible child observes `Descriptor.kinds`, which records actual emitted values. It does
  not trust a provider's declared sample kind. No second traversal, retained summary or per-sample check is added.
- Only a complete scan with no multiplicity and Float-only descriptors certifies eligibility. Empty output is
  eligible. Native/unknown/mixed kinds do not stop the required scan early; an early multiplicity return cannot
  certify an unseen suffix. Entry, row, terminal checks and charged work keep their existing order.
- The proof becomes usable only after the child's full Finish tail, including histogram-streaming certification,
  and with its exact producer clock and no ordered output. Errors and interrupted publication cannot enable reuse.
- Completed folds survive only literal/root preparation. Existing duplicate detection, annotations and comparison
  semantics remain authoritative; final evaluation clears replay progress and performs its own first reads.
- Shared metadata tests compare ordinary/observed sorting, source allocation, publication, work and every charged
  interruption boundary. Filter tests cover actual acquisition failures, exact labels, final read/statistic
  counts and both scalar orientations. Native-middle cases supplement first/last native fallback controls.
- The finite qualification and retained earlier rejection are linked from
  Completed instant literal rate filters (old guide, section "Completed instant literal rate filters").


## Compact precise range keys

- `Key.range_ns` remains the exact signed duration. `Input::Rate` no longer repeats it; all endpoint,
  start-timestamp and data-bound fields remain. Other input variants and cache lookup/progress ownership are unchanged.
- `Input::rate` checks the input against the producer's expected range before dropping the duplicate. Its sole
  production caller passes the same operation range used by `fold_request` to construct the key. Extended-window
  adjustments change endpoints and buffering, never that range. The assertion checks its argument; it does not
  validate an independently fabricated private Request assembled afterward.
- Numeric durations can preserve nanoseconds even when their sample-window endpoints have the same millisecond
  geometry. Keep the exact key field and qualify threshold outcomes, not just empty data or parsed expressions.
  Pinned computed durations truncate to milliseconds; they are separate rounding controls.
- The key regression preloads the same base before each individual input-field change, then exercises distinct
  nanosecond ranges with identical millisecond geometry, warm hits, absent results, metadata and cleanup.
  The constructor mismatch has an explicit internal-invariant test; valid query control/error phases are unchanged.
- Measure actual Key, Snapshot and shared allocations on every supported target. A smaller isolated enum does
  not establish reduced containing allocations or full-query memory. Results and costs are recorded in
  Compact precise range keys (old guide, section "Compact precise range keys").


## Atomic work accounting

- **Choice:** one private atomic work counter per accounting context. Successful checked additions publish immediately without
  taking the observations mutex. The public `QueryObservations` schema remains unchanged.
- **Coherence:** work never decreases. An addition that would overflow locks observations before storing `MAX`
  and setting the sticky flag. Snapshots retain that lock while loading work and copying the remaining fields.
  Exact addition to `MAX` and `MAX + 0` therefore remain distinct from overflow. Updating saturation before taking
  the flag's lock would violate this relationship.
- **Preserved behavior:** all work amounts, zero updates, observation hooks, polling, error phases and unrelated
  counters remain unchanged. No batch, deferred publication, new cap or raw-data retention is introduced.
- **Cost:** actual query allocations grow from 888 to 896 bytes on native and emulated ARM targets. The atomic is
  shared by context aliases; it adds no per-series/sample state. Compiled queries and executions own separate
  contexts, so one compiled query plus one active execution adds 16 bytes across their roots. Keeping the public
  observation schema avoids a
  second private schema and conversion path. Compiled executable costs are distinct from this fixed query cost.
- **Evidence:** [atomic work qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/atomic-work-qualification.json) binds complete outcomes/resources,
  boundary and concurrent snapshot tests, native/ARM/C consumers and timings. Concurrency tests are finite stress
  checks rather than exhaustive interleaving proof; physical ARM and concurrent-query throughput are not measured.

## Completed direct groups with delayed metadata removal

The later [nested-group extension](#completed-nested-groups-with-delayed-metadata-removal)
qualifies direct two-level groups separately.

The later [grouped-ratio extension](#completed-grouped-ratios-with-delayed-metadata-removal)
qualifies direct ratios separately; this section retains its original direct-group scope and measurements.

- **Choice:** allow delayed-mode completion reuse only at direct consumed-group discovery and matching Group
  preparation. This initial stage retained the early-mode requirement at composition callers; the linked
  later extensions qualify their own scopes.
- **Identity:** the shared grouping predicate must exclude all of `__name__`, `__type__`, and `__unit__`.
  Deferred cleanup then cannot merge group identities. `by(id)` qualifies; a `without` clause must explicitly
  exclude type/unit. Name- or metadata-retaining groups keep ordinary evaluation.
- **Proof:** retain nonempty Float-only/single-head child certification, complete diagnostic traversal,
  exact replay domains including delayed mode, and successful Group Done. Incomplete endpoints receive no
  credit. Warm contributor evaluation reads current values in the original arithmetic order.
- **Ownership:** existing group metadata and completion certificates; no new state fields, raw history/value
  cache, public option, ABI change or implicit limit. All ordinary aggregate operators retain their existing
  arithmetic and drop flags.
- **Cost:** the finite target panel takes about 68–69% less time with at most 544 bytes additional Workspace
  peak. Other category peaks do not grow. Recognition adds bounded measured work to some declined delayed
  shapes; early-mode observations stay exact. Compiled section changes remain separately reported.
- **Evidence:** [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/delayed-group-clocks-qualification.json) records complete originals/baselines,
  strict row-order differences, actual failure/control boundaries, portable callers and immediate/cumulative
  executable costs. No general throughput, RSS, physical ARM or exhaustive compatibility claim follows.

## Completed grouped ratios with delayed metadata removal

- **Admission:** direct consumed subqueries may request existing grouped ratio plans in delayed mode. Both ordinary
  rate/increase/delta groups must remove name/type/unit and pass the existing Float/single-head checks. Division
  stays one-to-one without fills; parentheses preserve the checked operand edges.
- **Preparation:** one Finish-local proof requires the matching grouped demand and both prepared interval-capable
  operands. It permits nested pair-candidate creation and final certification. Global binary replay admission stays
  unchanged; exact grids, selector schedules, source bindings, unique signatures and candidate discard still apply.
- **Completion:** runtime grouped provenance permits the delayed specialization only for a completed range path.
  Prefix admission remains the false specialization. Group exhaustion and binary Done remain independent; fresh
  selected values, diagnostics, cancellation, absent membership and preparation-to-delivery clearing keep their owners.
- **Compiled paths:** private const allowances replace runtime arguments for ratio recognition and completed pair
  intervals. A rejected first candidate and the unchanged acceptance gates remain in the evidence. Specialization
  adds no retained field; its fixed compiled cost is measured separately from query memory under decision 66.
- **Cost and scope:** the finite target panel uses about 81% less time, with maximum 2,312 bytes additional Workspace
  peak and no other category peak growth. Raw samples remain paged. Metadata-retaining, native/multiple-head,
  raw selector pairs, nested ratio operands, mapped and prefix fallbacks retain their existing evaluation.
- **Evidence:** [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/delayed-ratio-clocks-qualification.json) preserves both implementation revisions,
  complete outputs/resources, pinned originals, strict ordering differences, individual timings, C/ARM owners,
  static checks and executable costs. Procedure (old guide, section "Completed grouped ratios with delayed metadata
  removal")
  distinguishes query profiles, build profiles, accounted memory and the limits of finite synthetic measurements.

## Completed nested groups with delayed metadata removal

- **Admission:** exactly two ordinary aggregate levels beneath a direct consumed subquery. Both grouping clauses
  exclude name/type/unit through the shared checked grouping predicate. Inner selector/rate/increase/delta
  admission reuses the existing delayed-aware predicate. Parentheses preserve the checked edges.
- **Preparation:** retain the three existing callers for subquery discovery, grouped-demand propagation and
  outer plan certification. Outer certification requires prepared inner interval support and nonempty Float-only,
  single-head descriptors. Neither syntax nor inner completion alone establishes outer completion.
- **Runtime:** evaluator and aggregate replay code are unchanged. Exact ancestry/clocks, full required diagnostic
  traversals, independent intervals, final truncated endpoints, fresh selected values and cleanup retain their owners.
- **Boundary:** outer reserved-label exclusion is deliberately conservative, not a claim that an ordinary group
  recreates absent labels. Third-level, projected, mapped, paired and retained-metadata forms remain supported
  through their existing evaluation. They need separate optimization proofs.
- **Cost:** no state field, value cache, API/ABI/default or implicit-limit change. Finite targets take about 53%
  less time; maximum Workspace peak addition is 1,320 bytes. Other category peaks do not grow. Fixed executable
  costs remain separate from query RAM and are reviewed proportionally under decision 66.
- **Shared paths:** a separate fixed control panel checks previously qualified direct groups and ratios because
  their metadata predicate is now separately compiled. Its 320 complete timing/resource pairs pass the same
  1.05 control threshold; no main-panel rerun, threshold change or additional original claim is involved.
- **Evidence:** [qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/delayed-nested-clocks-qualification.json) retains actual original/baseline results,
  strict row-order failures, per-case timing/resources, causal interruption tests and actual C/ARM callers.
  The procedure (old guide, section "Completed nested groups with delayed metadata removal") distinguishes finite
  synthetic
  observations from universal compatibility, live-provider performance, concurrency and process RSS.

## Certified frozen pair label lookup

The later [delayed raw pair admission](#delayed-raw-pair-discovery) also enables the proved
root aggregate edge in delayed mode. The measurements below retain their earlier scope.

- **Choice:** a private frozen-result wrapper uses the existing `PairDiscovery::ordinal` lookup only while
  `Step.frontier` is active. It verifies the indexed ordinary cache key equals both original-side row positions,
  then borrows the existing result labels. Missing, encoded or different-row entries retain generic lookup.
- **Proof:** certification validated the same immutable side descriptors and bound physical pairs to cache
  insertion ordinals. Active frontier additionally requires completed exact-key membership and no fills.
  Physical positions, sample ordinals and cache insertion ordinals are distinct; the new causal test permutes
  insertion order and exercises both many-side orientations.
- **Phases:** fresh values and arithmetic still precede lookup. Result-label hashing, reservation, false-result
  suppression, seen tracking and successful completion credit remain unchanged. Entry and successful-return
  control checks remain; actual skipped byte work is no longer charged. Mutable preparation still validates
  complete operand streams. No validation assumption is imposed on the provider.
- **Scope:** no expression admission changes. Existing grouped/mapped consumers and qualified delayed grouped
  ratios may reach the path. Root replay and other unqualified forms continue normally. The restored test-only
  hit observer is absent from production and fixture builds. No state field, retained label copy, shared owner,
  raw page cache, ABI, dependency or default changes.
- **Measured trade-off:** the selected longer-label grouped cases take about 3.1% less time in release and 6.6% less in
  release-min, with exact observed memory and physical reads. The qualification procedure (old guide, section "Certified
  frozen pair label lookup") separates the fixed compiled cost, current resource measurements, historical originals and
  existing row-order policy. Finite measurements do not establish universal speedup or compatibility.

## Delayed raw pair discovery

- **Choice:** admit the immediate raw arithmetic child of an ordinary metadata-removing root aggregate to
  existing completed pair discovery in delayed-name mode. Compute the potential child once per preparation;
  only that edge performs the local proof. The general delayed-name gate and grouped-ratio proof remain intact.
- **Admission:** direct parameterless ordinary aggregate, direct one-to-one no-fill arithmetic Binary, two
  direct selectors, forward multi-step header, matching source/scope grids, no invariants, boundaries or matrix
  operands, and removal of all three reserved metadata labels. Final certification still validates Float/source
  provenance, unique bindings, selector schedules and published producer clocks. Unsupported shapes fall back.
- **Ownership and phases:** candidate creation and final certification share one local proof. Neither structural
  eligibility nor preparation gives final completion credit. The cold traversal, successful pair prefix,
  fresh selected values, exact-key invalidation, error priority and cleanup retain their existing owners.
  No state field, raw history, provider assumption, public interface or implicit limit is added.
- **Trade-off:** existing matching metadata becomes available to this edge. The finite primary maximum increase
  is 792 bytes of accounted Workspace, while targeted queries take about 84% less time. The representative
  32-pair narrow-label query reads 25,088 rather than 406,016 entries, with a 120-byte peak increase. These
  observations do not establish universal memory or performance bounds.
- **Evidence:** qualification procedure (old guide, section "Delayed raw pair discovery") separates exact baseline
  outcomes, preserved strict upstream differences, canonical-order variance evidence, rejected first implementation,
  native/ARM/C execution and fixed compiled costs. Deterministic intermediate label order remains the existing numerical
  contract; the optimization changes no arithmetic recurrence.

## Borrowed direct-selector group labels

- **Choice:** after fresh provider validation and sample completion, a direct Float selector may borrow the
  immediately consuming ordinary aggregate's frozen raw group labels. Its fresh grouping hash resolves the active
  compact position; a private label variant carries that position and consumer node into propagation.
- **Consumption:** propagation strips the hint at entry. Only the first receiving collecting Aggregate may use
  it, after consumer, bounds and raw-owner pointer checks. This avoids a second hash/lookup. Other paths perform
  ordinary lookup. Label mutation/materialization discards the hint; no-op reserved removal may retain it.
- **Admission:** exact current selector frame and direct collecting aggregate child; no smoothing; global grouping
  or `by` with fewer requested keys than source labels. `without`, native result values, intervening maps/calls,
  scheduled preowned samples and missing groups retain their existing paths.
- **Identity and diagnostics:** preserve raw empty values and hash-only first-writer aliases. Borrow the active
  raw key without output normalization. Native values keep source diagnostic labels. Selection ordinals,
  timestamps, statistical credits, arithmetic and final result ownership retain their existing owners.
- **Cost:** no label cache, new shared allocation or raw-history buffer. Native label/sample layouts are unchanged.
  The earlier broader candidate repeated lookup/hash work and remains rejected evidence; the current resolved
  position removes that duplicate work. See [current ownership and measurements](RESOLVED_GROUP_INPUTS.md).
- **Evidence:** historical one-key qualification (old guide, section "Borrowed direct-selector group labels") retains
  its original sources and limitations. Current qualification separately covers multiple keys, actual ownership,
  complete outputs and memory. API, ABI, implicit limits, dbengine and contexts contracts are unchanged.

## Borrowed rate and increase group labels

- **Choice:** reuse the immutable ordinary aggregate's raw group labels for completed ordinary Float `rate`,
  `increase`, `delta`, `irate` and `idelta` samples. Range evaluation, function diagnostics and statistical
  credits finish first; the original
  sample finalizer still owns timestamps, name-removal behavior and post-callback propagation.
- **Proof:** the current selection frame must match the actual function-call node, underlying selector and
  exact rate kind/range. Its immediate parent must be the collecting ordinary aggregate over that call.
  The raw-selector admission remains unchanged. A missing active group retains the full-label fallback.
- **Admission:** global grouping or nonreserved `by` keys, with fewer keys than source labels. Every requested
  metadata key is checked. Reserved metadata grouping, `without`, native values, extended or derived windows and
  intervening frames keep existing ownership. Raw empty keys and hash-only first-writer aliases retain
  their existing identity. The borrowed owner is the roster, never the callback's temporary label buffer.
- **Cost and evidence:** the direct consumer uses the resolved-position ownership above; no label cache is added.
  Avoiding transient full labels reduces measured
  allocation traffic and time without increasing measured query-memory peaks. The finite
  qualification (old guide, section "Borrowed rate and increase group labels") records complete results, metadata
  aliases, native diagnostics, sparse/cancelled owner checks, actual C consumers and fixed compiled costs.
  Numerical algorithms, language coverage, contexts/dbengine ownership, API/ABI and defaults are unchanged.

The direct rate-family extension (old guide, section "Borrowed direct rate-family group labels") qualifies
`delta`, `irate` and `idelta` with the same group owner. Whole-window mixed suppression, final-pair
type selection, native gauge diagnostics and signed reset arithmetic retain their distinct rules.
The counter-name diagnostic predicate and the separate mapped-label consumer proof are unchanged.

## Rejected Sum/Avg group-label borrowing

- **Candidate:** extend the existing immutable group-key owner to exact active Sum/Avg Fold kinds and ranges,
  with the current function/selector proof and immediate ordinary aggregate. Keep metadata/wider grouping,
  native/missing values and extended/derived operations on their existing paths. Mixed-history suppression
  must preserve range warnings and credits before any label substitution.
- **Decision:** reject and restore both files exactly. Target medians and allocation traffic improved, but
  five prescribed individual controls remained above the frozen 5% slowdown threshold. Family averages do
  not override those failures. No gate relaxation or unchanged retry was performed.
- **Consequence:** this candidate is not part of the implementation. The accepted rate/increase and raw-selector
  shortcuts remain unchanged. The finite record (old guide, section "Rejected Sum/Avg group-label borrowing") retains
  complete measured outcomes, all slower-case results and restored source identities. No established causal
  fix follows merely from the observed generated-code differences.

## Rejected checked label-view compaction

- **Candidate:** cap the private checked output-label descriptor array using its exact source length and
  the existing lazy growth hint. Preserve polling, work, byte borrowing, all consumers and public `views()`.
- **Outcome:** exact outputs/resources and lower allocation traffic, but ten prescribed release timing
  followups exceeded the predeclared ceiling. Restore `result.rs` including trial tests exactly.
- **Interpretation:** baseline timings varied materially within the same panel, so code-level causation is
  unestablished. Do not infer an allocator or generated-code explanation, retry unchanged, or accept based
  on family averages. The finite investigation (old guide, section "Rejected checked label-view compaction") preserves
  both the failed qualification and the repeatability limitation. No runtime change is retained.

## Timing repeatability evidence

The unchanged-binary calibration (old guide, section "Unchanged-binary timing calibration") demonstrates that short
pooled wall-time medians can suggest substantial differences even for identical executables. Report
paired blocks and absolute drift alongside pooled summaries, and declare measurement choices before
candidate execution. This evidence changes no historical gate and selects no new universal threshold.
Longer cohorts were more stable in this finite run; shared-host variation and sequential phases prevent
attributing that solely to repetition count. Process setup/capture costs remain distinct from query time
and accounted memory. No production implementation changed.

## Complete mapped-label reuse prerequisite

The availability census (old guide, section "Complete mapped-label availability census") finds existing complete
mapped descriptors during its range queries, but not instant queries. Catalog ordinals preserve handle
identity; the generic provider contract does not establish unchanged label bytes. Reuse therefore needs
checked equivalence with current complete mapped labels, with mismatch fallback. Preserve all existing
metadata, duplicate, hash/head and cancellation checks. The census measures eligibility only and changes
no runtime behavior or provider contract; raw payload counts are not allocated-byte savings.

## Borrowed complete mapped labels

A completed ordinary Float selector below a numeric Float map, scalar arithmetic or scalar comparison
may borrow its full ordered descriptor only
when node/frame/source identity and checked current mapped label bytes agree. The descriptor's owner
already spans evaluation; no new cache or provider immutability promise is introduced. Early metadata
removal is reflected in comparison without normalizing raw empty values. Map duplicate and OrderedRows
hash/head/equality checks still execute. Native, scheduled, absent-owner, multi-source and mismatching
paths retain their existing ownership. Comparison polls in bounded chunks and after the final charge.

Measured qualification (old guide, section "Borrowed complete mapped labels") distinguishes reduced allocation
traffic from unchanged live peaks, and records extra comparison work for changed-label fallback.

Numeric Float maps share the same label-independent application and metadata-removal rule. Scalar
parameters complete before the Map state is installed; borrowing does not move parameter diagnostics,
errors or filtering. This proof excludes timestamp and native-histogram maps and keeps the existing
exact frame shape. Numeric-map qualification (old guide, section "Borrowed numeric-map labels") includes actual
borrow hits, changing provider labels, sparse/native inputs and valid/empty/valid clamp bounds.

Scalar arithmetic uses the existing `binary_value::changes_metadata` predicate for this same complete-label
proof, on either scalar side. The selected Float/Float operation still executes normally after borrowing;
parameter evaluation precedes Map installation. The arithmetic extension excludes comparisons; the
separately qualified comparison path below handles their different metadata rule. Unary and other frame
shapes retain their existing paths.
Scalar-arithmetic qualification (old guide, section "Borrowed scalar-arithmetic labels") covers actual owner hits,
parameter Info/Warning/error outcomes and current-label mismatches without assuming provider immutability.

Scalar comparisons reuse that exact owner only after checking the operation's actual metadata projection:
ordinary comparisons retain all labels; Boolean comparisons remove reserved metadata early or at final
output according to the existing option. The comparator receives whether metadata is retained, preserving
raw empty labels. Actual filtering, Boolean zero values and scalar-left vector values are computed by the
unchanged Map code. Comparison qualification (old guide, section "Borrowed scalar-comparison labels") includes
independently expected membership/labels, real borrow hits, NaN/stale inputs and parameter failures.


Mapped Float rate-family calls (`rate`, `increase`, `delta`, `irate`, `idelta`) reuse the complete-label proof
only with exact active call node,
raw selector, kind and nanosecond range. Early metadata projection accounts for both child and map.
For these new admissions, the ordered/map/selection triple must be the whole stack or immediately
below a collecting ordinary aggregate. A nested map may need a newly owned outer descriptor, so
borrowing there can add comparison before rematerialization; that broad trial failed its work gate.
All existing Instant behavior is retained. Native, absent, extended and other-operation paths retain
their existing owners. Qualification (old guide, section "Borrowed mapped rate labels") records the retained failure,
the consumer-qualified successor, current-label fallbacks and separate runtime/compiled costs.

The remaining rate-family qualification (old guide, section "Borrowed mapped rate-family labels") separates
ownership eligibility from counter-name diagnostics. Only completed Float values borrow: `delta`
suppresses mixed whole windows, while `irate`/`idelta` may return Float after older native history
when their selected final pair is Float. Irregular spacing and final-pair resets retain their distinct
arithmetic. The existing consumer restriction applies to every Rate-function admission.

## Consumer-qualified mapped Sum and Avg labels

Completed Float Sum/Avg Fold values share the existing complete mapped-label proof: exact active
call/selector/kind/range, one physical source and checked current label bytes. Both child and map
metadata rules apply. Diagnostics and sample credits finish before borrowing; native/absent/mixed
values and direct-group Fold behavior retain their existing owners.

Only the new Fold admission excludes delayed-name root consumers before comparing labels. Final
output removes reserved metadata and must materialize a borrowed descriptor, defeating the original
copy saving while adding comparison work. Existing collecting aggregates and nondelayed roots can
consume the descriptor directly. Existing Rate/Instant admission is unchanged. The
measured qualification (old guide, section "Borrowed mapped Sum and Avg labels") retains the failed broad trial,
unchanged prospective cases/gates and exact-resource fallback checks.

## Rejected root rate-label ownership

Keeping owned labels for a full-expression-root Rate map can avoid comparison before final metadata
removal. That reasoning requires both a retained Float and actual metadata to remove: ordinary filtering
comparisons, invalid Clamp bounds and metadata-free rows can still benefit from borrowing. A machine-local
root alone does not identify the final consumer; child machines and restricted instant cohorts differ.

The finite experiment (old guide, section "Rejected root rate-label ownership") failed both target timing medians
and metadata-free allocation/work gates. Its runtime/tests were restored exactly. A metadata-presence
refinement remained unexecuted because fixing that allocation boundary did not establish a remedy for
the timing failure. Existing Rate/Instant/Fold ownership policies remain unchanged.

## Complete mapped reducer labels

Min/Max/Count/Present/Stdvar/Stddev share the accepted mapped Sum/Avg label proof. Admission remains
explicit: exact active kind/range/selector, one physical source, current complete label-byte equality
and an eligible immediate consumer. Delayed-name roots and nested maps remain excluded. No group-key
shortcut, raw-sample cache, new metadata owner or public interface is introduced.

Count and presence can produce a Float from native-only windows. Mixed extrema/variance windows keep
their Float and informational diagnostic; native-only windows produce no value. Complete diagnostics,
statistics and sample credits precede label borrowing. `absent_over_time` has an intervening absence
frame and remains structurally excluded despite sharing the Present reducer. See the
measured qualification (old guide, section "Borrowed mapped reducer labels").

## Fixed ranking over grouped histories

A common dashboard expression selects full group histories with `sum by(...)(m) and topk(k, sum by(...)(m @ end()))`.
Preparation can certify completed set discovery for direct SUM selectors, optionally through `abs()`, and a fixed
literal TOPK over that shape. Every admitted edge must retain its exact source, producer and value clock. An invariant
boundary collapses only its value clock; selector time still follows the original request's `@` modifier.

The implementation reuses existing membership bits and completed contributor identities. It does not cache raw
history or selected values. Root intersections request the existing left-group contributor plan; fixed literal TOPK
uses a separate demand for its collapsed SUM child. Other contributor consumers retain their prior admission rules.
Selected values are read again, and completion credit is cleared before final execution. Existing alias and Float-kind
checks remain mandatory; unsupported shapes use ordinary evaluation. See the finite qualification
(old guide, section "Fixed end-of-range grouped ranking").

## Completed Count boundary summaries

Ordinary overlapping direct Count windows may store exact integer prefixes at requested lower and upper boundaries
in optional provider-managed backing. Only committed coverage is readable. First final acquisition is fresh;
native allocations revoke admission for the series through query completion. Adjacent tails preserve the global
storage interval. Full-window logical credits are typed separately from Matrix cursor progress. Source validation
precedes deferred non-interruption staging failures; no partial frontier or result is published after an error.

A validated Float stopping page from an adjacent acquisition may supply bounded future integer summaries. Keep
certified coverage separate from consumed coverage and sample credits; skipped clocks do not advance consumption.
Do not retain the raw page, infer future completion from EOF, or reuse preparation cells for the first final read.

This is a Count-only integer identity, not a Float subtraction algorithm for SUM or other reducers. Keep raw samples
paged; use bounded transfer buffers and one clean header cache. Missing backing capability retains ordinary replay,
while actual backing errors fail. Exact scope, exclusions, error controls and measured costs are documented in
[Exact Count boundaries](INTERMEDIATE_REUSE.md#exact-count-boundaries).


## Completed mapped selector intervals

- **Cause:** ordinary contributor replay remembers one completed clock. Multiple inner clocks per outer step can
  displace that clock for every group, causing repeated complete contributor scans despite successful reader progress.
- **Admission:** the existing fixed-map recognizer also accepts ordinary groups over direct instant selectors.
  Literal scalar arithmetic/comparisons, unary maps, fixed Float functions and the already qualified Unary–Float–Group
  composition retain their existing edge, clock, Float-kind, boundary and delayed-name restrictions.
- **Completion:** preserve the real terminal step of an empty, non-collecting cold aggregate across qualified maps.
  Intervening frames must be transparent passes, running ordered rows or eligible maps without pending diagnostics.
  The exact range-path proof excludes unrelated compositions; the receiver still requires a single Float descriptor.
  Mapping, uniqueness checks and the ordinary kernel visitor precede completion. An emitted value alone grants no credit.
- **Ownership:** existing interval metadata and provider-backed cells remain unchanged. No extra time-key cache, raw
  history buffer, metadata catalogue or public interface is introduced. Existing rate-map producers share the handoff.
- **Fallback:** absent and filtered results finish naturally. Unsupported wrappers, pending annotations, incompatible
  descriptors and existing native/phase restrictions retain their established paths. Preparation never supplies fresh
  final values.

## Context-owned metric descriptions — decision 72.A

- **Mapping:** the Agent's GET `/api/v1/metadata` endpoint reports chart-instance titles, unchanged units and the
  query adapter's incremental-counter/other-gauge classification. Preserve distinct `(type, help, unit)` tuples
  across instances and hosts under both exact context names and underscore aliases.
- **Ownership:** use existing contexts references and immutable STRING references acquired under the instance
  lock. Traverse the catalogue, including archived and excluding deleted entries, without reading chart labels,
  SQL label rows, retained spans or raw samples. A description is not a retained-data availability guarantee.
- **Response:** reuse the C adapter's accounted deduplication index and spill-backed body. Sort unique complete
  keys with a fallible C index heapsort because this path has ordinary operation control, not an engine callback.
  Existing discovery keeps its pinned Rust callback sorter. No second catalogue, persistent cache or ABI change.
- **Compatibility:** metadata's signed limits and exact `metric` filter follow the pinned upstream endpoint;
  deterministic byte order resolves unspecified subset/order boundaries. Existing series/query limit semantics
  remain unchanged. Describe counters/gauges only; histogram identification and projection remain a separate decision.

### Provider operations on failing queries

With a healthy provider, a query must return the same result or terminal error as pinned Prometheus. The tick-major
evaluator may attempt a provider operation earlier on a failing query. For example, a later
error in a smoothing factor takes precedence over expansion of the raw matrix, even if an
earlier tick has already attempted that expansion. A subquery matrix is evaluated before
the factors and its error takes precedence. Netdata's provider produces no operation-dependent
output. Release every attempted read, account for its physical work, and preserve the logical
credits of the winning evaluation path. These rules apply within the single root tick loop.

A provider fault injected at a particular operation can produce different outcomes when only
one evaluator issues that operation. Keep the actual operation sequence. A panel classifies
such a difference only after recording the injection target and the observed call, comparing
the unarmed controls, and verifying the healthy answer including values and annotations.
Faults encountered on actual reads still follow the provider error contract.

The fractional-window panel has eight such witnesses at each of page sizes 1, 17 and 1024.
All use `delta`, a 2.5 ms range, a 0.5 ms offset and a 1.75 ms lookback, on both float
and native-histogram inputs. The anchored moving requests inject at Seek(997). The smoothed
instant, moving and fixed requests inject at Seek(996). Pinned Prometheus calls the target
and returns the injected error. Streaming returns the same answer as the unarmed request.
