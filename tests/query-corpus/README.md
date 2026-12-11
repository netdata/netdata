# Query Contract Corpus

End-to-end correctness testing for the Netdata query engine against a
completely **stock** `netdata` daemon. A fake child ingests fixtures through
the real streaming protocol, queries use the normal HTTP API, and structured
results pass through strict typed decoders before semantic assertions.
Explicit formatter stability cases use labeled byte or shape pins. The daemon
contains no test hooks; storage and contexts are real.

Every daemon uses private configuration, database, log and runtime directories.
The harness overrides inherited CLI socket and runtime paths in the child
environment, so separate daemons and concurrent corpus runs cannot replace
another instance's CLI socket.

Runtime directories are created under `TMPDIR`. Relative temporary and data
directories are resolved to absolute paths before the daemon changes its working
directory. Before launching a daemon, the harness checks that its CLI socket path
fits the platform's Unix-socket byte limit. If a path is too long, the launch is rejected
and its private runtime directory is removed. Set `TMPDIR` to a shorter writable
directory; other corpus data continues to use that temporary directory too.


## Native PromQL

With DBengine and PromQL enabled, run `go test -count=1 -run '^TestPromQLGeneratedCorpus$' .` from this module. Two generated streaming children supply per-second gauges and counter increments at a fixed epoch. Eight independently reported contracts cover instant and range queries, host and fleet scope, labels, selector aliases and arithmetic. Expected results come from the submitted points. Dense grids cross a gap, a counter reset and a change in rate. Aligned grids use the dashboard windows of 31, 61, 301 and 1,801 seconds and a five-minute count. A build with PromQL disabled fails the PromQL contracts in a full run.

To compare the native reader with the generic evaluator on the same storage windows, run `go test -count=1 -run '^TestPromQLGeneratedCorpus$' -promql.require-forward .`. This also checks diagnostics and logical sample totals across gaps, resets and disjoint windows. Halving the evaluation step from 60 to 30 seconds over the same input interval must deliver exactly the same number of physical sample positions.

For the retained-page median trial, use a qualification Agent and run `PROMQL_QUALIFICATION_MEDIAN_WINDOW=1 go test -count=1 -run '^TestPromQLGeneratedCorpus$/^retained-median$' -promql.retained-median .`. It checks exact gauge medians across gaps and overlapping windows, including windows larger than a delivery batch. It also checks that widening the selection to two metrics uses the general evaluator.

The benchmarks send HTTP requests against persisted data. Set `QUERY_CORPUS_NETDATA` to the test executable and `QUERY_CORPUS_SRC` to its source directory as for the rest of this module.

- `go test -run '^$' -bench '^BenchmarkPromQLNativeBaseline$' -benchtime=1x -count=1 .` compares the native data API with PromQL for six-hour gauge averages, sums, minima, maxima and last values, and a one-hour median. The generated gauges are positive, so native magnitude extrema agree with signed PromQL extrema on this fixture. Each answer has 360 or 60 adjacent one-minute buckets for one or twenty metrics. Both endpoints read tier 0. The benchmark checks each result against the submitted samples and reports HTTP time and uncompressed response bytes. Add `-promql.history-from=/path/to/completed/generated/run` to reuse a sealed stored-history run. To give each endpoint the same initial cache history, invoke it on separate restores, for example with `-bench '^BenchmarkPromQLNativeBaseline$/^sum$/^20-series$/^native$'` and then with `^promql$` as the last component.

- `go test -run '^$' -bench '^BenchmarkPromQLGenerated$' -benchtime=200x -count=1 .` checks each response against generated values. It reports mean and nearest-rank p95 from request start through the last response byte. It varies history at fixed series count and series count at fixed history. Seeding, restart, one warm-up, and answer checking are outside the timed interval. Responses use identity encoding.
- `QUERY_CORPUS_KEEP=1 go test -run '^$' -bench '^BenchmarkPromQLStoredHistory$' -benchtime=1x -count=1 -v .` streams seven days plus margins for 20 children, restarts the Agent, and checks retained coverage in each of its three tiers. It runs the three leaf shapes on the 15-minute, 6-hour, 24-hour and 7-day grids. Fetched samples and page encounters count repeated provider work. Each 25-second attempt contributes to latency, including a timed-out attempt. An extended query supplies the complete answer and work counts when the timed attempt expires.
- For a paired comparison, add `-promql.history-from=/path/to/completed/generated/run` to the second command. Use an absolute path to the run directory printed by the generator after successful shutdown. Regenerating a fixture reproduces its values and expected answers. Restoring its sealed cache also preserves the physical series identifiers and page layout. Each launch copies the stored pages and catalogue into a new private directory and validates all results. Fingerprint the source cache before and after the series. Alternate unobserved reference launches to measure latency variation, then use the matching qualification build with `PROMQL_QUALIFICATION_FOOTPRINT=1` to capture simultaneous owned and pinned peaks. For the stored selector's short-grid p95, use `-bench '^BenchmarkPromQLStoredHistory$/^selector$/^20-series$/^900s$' -benchtime=200x` over the same copies. Report the paired absolute differences. A single long-query observation records its completion time.

The default history writes one series through seven days before starting the next. To test a different physical layout, pass `-promql.interleaved` when generating and restoring the history. The same 20 children collect their gauge, counter and four additional gauge dimensions at each timestamp. Writing one series at a time can group its consecutive pages in one compressed extent. Collecting together puts pages from many metrics in the same extent. The benchmark selects the same `load` dimension on each child. The interleaved population uses its own completion marker. Compare builds on the same sealed population and report the layout with each timing result.

The long history uses 16-bit deterministic variation per second, giving the codec frequent changes. Smoother metrics can have a different storage footprint. A separate width control, `go test -run '^$' -bench '^BenchmarkPromQLWideCatalogue$' -benchtime=1x -count=1 -v .`, uses one hour of 2,048 series. It verifies an exact-name lookup, a broad empty match, a top-ten ranking, and an instant response returning all series. Its saved dataset supports the same restore option. Each measurement-build benchmark prints the response transaction ID. Run `qualification.py --log COLLECTOR_LOG --benchmark-log BENCHMARK_LOG` from the integration-test directory to join attempts to terminal memory observations by ID and report the range of both peaks per case, HTTP status and requested deadline.

To qualify a wide, time-synchronized read, run `QUERY_CORPUS_KEEP=1 go test -run '^$' -bench '^BenchmarkPromQLWideCatalogue$/^multi-page-average$' -promql.group-width -benchtime=1x -count=1 -v .`. This streams one hour of one-second data for 2,048 dimensions on a single chart, restarts the Agent and waits for all dimensions to appear in the series catalogue. The first range query reads tier 0. Its 22,528 averages must match independently summed generator values. To compare the single-series and grouped readers, restore the same completed run on each side with `-promql.history-from`, keeping `-promql.group-width` on both. Enable `PROMQL_QUALIFICATION_GROUP_READ=1` on the grouped qualification binary. The ordinary 32-chart catalogue uses its own snapshot marker.

Pass `-promql.require-forward` to the stored-history and short scaling benchmarks to require the native forward reader. The checks compare physical stream opens, distinct deliveries, pinned replay, fold updates and maximum simultaneous windows with the generated input. The short benchmark checks work on a separate request after the timed observations. Receipt joins also verify the bounds and chronological ordering of each physical stream.

For an acceptance measurement, run one designated case first in each freshly restored process. For example, select `-bench '^BenchmarkPromQLStoredHistory$/^rate$/^20-series$/^604800s$'` or `-bench '^BenchmarkPromQLWideCatalogue$/^all-series$'` with `-benchtime=1x`. The history benchmark probes the final slot until the child catalogue publishes the required bounds on every tier. Keep readiness and CPU affinity the same across four paired blocks in alternating AB/BA order. The multi-case benchmark measures a different cache condition because a later case can reuse pages from an earlier one. Both protocols leave the operating system's page cache uncontrolled.

For wall-time qualification, run the two builds back to back for each case. First run the unchanged reference on both sides and confirm that every reference request completes. On Linux, record a numeric CPU pressure limit for starting a launch before measuring the candidate. Save `/proc/pressure/cpu` immediately before and after each launch and use `some avg10` for the admission check. Keep builds and other tests out of the timing interval. Report elapsed time, deadlines and the four per-pair ratios of reference time to candidate time. Use their median for relative speed and check the absolute time budget on every admitted candidate launch. A reference timeout leaves its ratio unknown. Keep both outcomes and mark the relative comparison incomplete if four ratios are unavailable.

The qualification summary gives the phase of each peak and the maximum number of distinct pinned pages. Resident HTTP buffers count toward owned memory. A response spooled to disk can exceed that peak in wire bytes. The native `temporaryStorage` statistic covers evaluation backing, and the HTTP body fixture measures output backing separately.

To audit minute counter rollups, restore the sealed corpus and select `-bench '^BenchmarkPromQLStoredHistory$/^rate$/^20-series$/^(86400s|604800s)$' -benchtime=1x -promql.history-reference -promql.tier-audit`. The benchmark verifies every normal PromQL result against the generator and checks that fine storage served it. For each physical series it then reads aligned sums through the native data API on tiers 0 and 1, verifies the requested tier actually served the request, and applies the same endpoint factor. The report gives the number of differing values, maximum absolute and relative differences, and storage points read. These inputs have complete, positive, reset-free counter increments.

The companion command `go test -count=1 -run '^TestPromQLGeneratedCorpus$/^tier-input-precision$' -promql.tier-audit .` exercises small positive fractional increments, including values below the fine format's smallest nonzero increment. Fine storage rounds each increment before accumulation. The minute rollup sums the submitted values before it rounds the bucket.

Run `go test -count=1 -v -run '^TestPromQLGeneratedCorpus$/^tier-horizon$' -promql.tier-audit .` to exercise 180 stored days on a 200-point graph. This child collects once per minute, so tier 1 holds hourly records. The test checks the forced minute and hour streams against generated gauge values and counter arithmetic. It includes two empty gauge hours, a half-collected counter hour, two lookbacks, a five-minute rate window, a six-hour rate window, and a separate half-hour evaluation grid that crosses every hourly page boundary.

On this fixture, forced hourly input with a five-minute lookback returns 17 of 200 gauge values. An explicit one-hour lookback returns 199, the same presence as minute input. The missing evaluation falls in a real collection gap. The six-hour rate returns 200 values at both resolutions and the five-minute rate returns no values on hourly data. In the window containing the half-collected hour, the six-hour rate is 3.4373 at minute resolution and 4 at hourly resolution. Minute samples on the same five whole hours would give 3.6. The hourly mean fills the half-collected hour, and the minute-resolution window also covers a longer interval between its first and last samples. Run the tier audit as well as the complete corpus before pushing changes to tier selection.

Set `PROMQL_QUALIFICATION_AUTO_TIERS=lookback` on the qualification build and run `go test -count=1 -v -run '^TestPromQLGeneratedCorpus$' -promql.tier-audit -promql.require-auto-tiers -promql.require-forward .` to exercise the proposed implicit lookback. A rollup sample can remain visible for the longer of its recorded page interval and the configured lookback. A sample from the fine tail or from another child on the fine tier uses the configured lookback. The two-child `tier-selector-lookback` case checks values, source timestamps, grouped results, missing hours and the last fine sample. An explicit positive lookback or forced tier uses the ordinary age rule. In this trial, controls with generated per-second expectations request tier 0. The planner witnesses send ordinary requests, and the shipping-build corpus also exercises the ordinary endpoint.

The `tier-retained-selector-age` case queries three children after the base tier has expired. It checks ten-minute and hourly records, changes in both directions, and an hourly record on a page ending before the shorter query begins. The bare selector, `timestamp()` and `sum()` must all agree at a shared evaluation whether the caller requests four graph points or just that point. A separate control verifies that the older ten-minute record expires at its own interval after the child switches to hourly records.

The separate `tier-page-gap` case stops minute collection, seals its page, and resumes with the next record two minutes later. Both a direct selector and a selector inside `floor` retain the last value for thirty seconds, return no value at the missed minute, and see the next stored record.

The qualification build also exercises real retention rotation with `go test -count=1 -v -run '^TestLayer4ThreeTierJoin$/^promql-retained-prefix$' -promql.require-auto-tiers .` under `PROMQL_QUALIFICATION_AUTO_TIERS=1`. The generated store has 1-, 5- and 15-second records. A 25-second gauge average needs the oldest 15-second history and can use 5-second records wherever they remain. The test calculates every output directly from the submitted sawtooth and requires zero base-tier points, including where all three tiers have data.

In a build configured with `-DENABLE_PROMQL_QUALIFICATION=On`, set `PROMQL_QUALIFICATION_AUTO_TIERS=1` and run `go test -count=1 -v -run '^TestPromQLGeneratedCorpus$/^tier-(horizon|automatic-roles|page-gap)$' -promql.tier-audit -promql.require-auto-tiers .` to exercise the proposed automatic range policy. These fixtures compare ordinary HTTP requests with forced reads on the same database. One selector matches children collected every second and every minute. The live-edge checks cover the freshest gauge value and its original timestamp, the stream used by a gauge average, and a gauge shared by an instant selector and an average in one expression. The 180-day test exercises the sampling requirement for hourly rates and grouped increases. Ordinary builds continue to choose tiers by retention while this policy is being qualified.

The `promql-counter-retention` case in `TestLayer4ThreeTierJoin` runs with `-promql.tier-audit` on an ordinary Release build. It checks a steady counter across both actual retention boundaries, with an independent volume calculation and Prometheus window extrapolation. The `tier-counter-boundary` case in `TestPromQLGeneratedCorpus` combines two stopped generated tiers sharing a metric catalogue to place the first fine record inside a known five-second bucket. It covers a complete bucket, a partial bucket, an empty slot, a missing record and a change in the finer collection cadence.

The `tier-cadence-change` case follows one chart through 60-second, one-second and ten-second collection periods. Run it with the automatic-tier qualification flags above. Each request must return every evaluation time and match a forced read of the appropriate tier. Older and crossing windows exercise fallback, including when both stored cadences fit the requested resolution. Recent windows exercise successful promotion after each change.

With the same flags, `tier-single-record` stops and reopens two generated histories. When the first page holds only one minute, the counter uses minute records and the gauge falls back to fine samples. When the first page establishes the minute interval, both series use a subsequent one-record minute page after restart. The storage fixture checks known, unknown and mismatching intervals for selection and counter handoff. The rotating counter case repeats its increase on a five-second grid, checks the older prefix against generated volume and verifies zero base-tier samples even where base data exists.

Run `go test -count=1 -v -run '^TestPromQLGeneratedCorpus$/^tier-' -promql.tier-audit .` for the count and rate boundary cases as well. The count fixture queries `count_over_time(system_net{netdata_host_name=~"promql-count-(a|b)",netdata_dimension_id="InOctets"}[5m])` on a 24-hour grid with a 300-second step. Each five-minute window contains 75, 150, 225 or 300 samples according to the generated schedule. The test checks the ordinary fine-tier response and the underlying sample count in the forced minute-tier API's `db.dimensions.sts.cnt`. Both tiers cover the queried interval. Separate streams exercise a restart within a minute and a repeated collection timestamp.

To compare the existing fine and minute PromQL semantics over the **same generated history**, start with a completed stored-history benchmark. For each query, start a fresh private corpus Agent with the benchmark's three-tier configuration and disabled time-based retention. Give one restore the entire generated `cache` directory. Give the other the same catalogue files and the `dbengine-tier1` and `dbengine-tier2` directories so it starts with an empty fine tier. Query the 20 selected `load` dimensions through ordinary `/api/v1/query_range` with the benchmark expressions, fixed timestamps, and `stats=all`. Verify that only the expected tier reports positive `storage.tiers[].points`. The integration receipt gives the input hashes, grids and results. [Minute-resolution comparison](../promql-integration/README.md#what-changes-at-minute-resolution)

The paired rate fixture uses two repeating four-sample sequences in units of 2⁻²⁸, `[4, 24, 12, 16]` and `[4, 24, 14, 14]`. They have the same submitted sum, extrema and sample count. Two values per group round to a nonzero fine sample in the first series and three in the second. The test checks both fine PromQL rates and compares the two minute-tier database summaries on each five-minute window. All tier controls query persisted storage after a restart.

If a stored-history query reaches the 25-second deadline, retain that observation. To measure the complete request on equally conditioned pages, repeat the case in a separate restore with `-promql.history-reference`. Its first request uses the 300-second correctness deadline. Go reports its elapsed time as `mean-ns/timed-request`, and the transaction log marks it as `extended`. Keep this run separate from latency qualification.

The [generated PromQL qualification receipt](../promql-integration/generated-corpus-qualification.json) records the exact contract roster, build identities and working-set measurements.

## The layered ladder

The ladder isolates narrow query stages to control combinatorial growth.
Isolation does not prove every composition: dedicated cross-layer cases cover
tier seams, cadence changes, re-delivery, grouping options, and multipass
state where one stage changes another stage's inputs.

- **Layer 0 — harness**: exact typed fixture readback through live burst,
  legacy paced and replication ingestion, plus labels, independent children
  and journal-replay restart; retention barriers and deliberate disconnect
  regressions exercise delivery and teardown.
- **Layer 1 — tier-0 storage**: storage-number quantization, timestamps, gaps,
  reset/anomaly flags, incremental-rate collection, precision, and
  restart-sensitive gap states.
- **Layer 2 — higher-tier rollups**: aligned sum/min/max/count/anomaly-count
  windows, empty and absent windows, float32 page rounding, multiple
  collection intervals, and tier 2. Higher tiers aggregate the original
  collected `STORAGE_POINT`, not the tier-0 packed value.
- **Layer 3 — time groupings**: source-derived arithmetic for the registered
  stateless and stateful families and aliases, including `latest`, option
  handling, sparse buckets, and smoothing state. CASE-023 separately owns
  strict condition-expression and fleet-grouping contracts.
- **Layer 4 — tier selection and joins**: forced-tier oracles, automatic
  selection, overlapping retention, two-tier plan switching, and a
  three-tier join, with explicit seam controls.
- **Layer 5 — first-pass group-by**: the declared key/aggregation matrix,
  percentage behavior, multi-key grouping, metadata/statistics, and both
  non-raw and aggregatable raw responses.
- **Layer 6 — multipass group-by**: selected key/aggregation chains plus
  explicit first-pass-average and second-pass-percentage contracts, in
  non-raw and raw modes, including contributor-weighted anomaly metadata.
- **Layer 7 — formatters**: explicit stability and validity checks across
  classic v1 formats and relevant option sets.
- **Layer 8 — post-processing**: percentage, absolute, nonzero, null-to-zero,
  cardinality limits, and partial-data trimming.
- **Layer 9 — view/window surfaces**: bounded virtual-point interpolation
  checks, natural-points pins, relative/default/live windows, resampling, and
  v2/v3 parity.
- **Layer 10 — grouping invariants**: roster-driven sweeps over every
  requestable grouping declared by the paired source tree, across the finite
  tier/resolution matrices named by each case.
- **Layer 11 — slicing laws**: deterministic pairwise and seeded randomized
  additivity/conservation checks with explicit approximation bounds at
  stored-record edges.
- **Cross-cutting surfaces**: CASE regressions plus selector, option,
  anomaly-bit, rate, reset, update-every, and weights contracts complement
  the numbered layers.
- **Cloud boundary**: this repository does not run `cloud-charts-service` or
  `DataV2Aggregator`; the manifest's Cloud column is reserved for external
  replay and status tracking.

## The edge-data palette

"Representative data" is a named, fixed set of fixture shapes, reused across
layers; each layer declares which entries it consumes:

`complete`, `leading-gap`, `interior-gap`, `trailing-gap` (short retention),
`reset-flagged`, `anomalous`, `negative`, `all-zero`, `single-point`,
`mixed-update-every`, `two-children`.

## Additional regression coverage

- **CASE-020 — result units:** normalized rate/gauge groups, cardinality
  folds, raw percentage badges, and raw DB-unit preservation have separate
  contracts. Combined view units have an independent verdict and must match
  the exposed computed dimensions. Inputs with different raw units use distinct source contexts.
- **CASE-023 — missing slots:** stopped instances and explicit stored gaps
  exercise occurrence identity and sample weights at coarse, fine and partial-slot resolutions.
- **CASE-040 — retained tier coverage and handoffs:** late-enabled tiers,
  inverted or isolated retention, genuine gaps, partial first records,
  changing cadence, and conventional coarse-to-fine tails. Numeric values,
  anomaly evidence, and annotations have independent verdicts. Fixtures use
  constants or complete records where exact arithmetic is required; the
  shifted varying-record seam retains its documented coarse estimate bound.
- **CASE-041 — tiered MIN/MAX:** forced tier0 controls and tier1/tier2
  aligned, coarser, finer, and shifted grids, with sharp positive extrema
  and empty records. Aligned value correctness, rejection of invented
  intermediate extrema, and preservation of the overall extremum are
  independent contracts. The fine-grid checks do not prescribe which
  subbucket owns an extremum whose timestamp was lost during rollup.
- **CASE-042 — full historical backfill:** a late-enabled tier backfills
  four numeric observations across a cadence change and an explicit gap.
  AVG/MIN/MAX, SUM, anomaly rate, and partial-data annotation have separate
  fixture-derived expectations.
- **CASE-043 — completed-tier publication:** aligned 60-second collection
  tests the existing 65535-second spreading ceiling on 2.5-day tier2 records.
  A private daemon disables pulse before boot to control chart ordering;
  an immediate-publication chart and eventual exact-value recovery distinguish
  delayed visibility from absent source data. Streams stay open throughout.
- **CASE-044 — retained-tail resumption:** fine-selected automatic queries
  must resume on newer retained values after an older tier ends. Long-gap,
  short-gap and overlap fixtures use forced-tier controls. Gap emptiness has
  its own verdict so missing the entire newer tail cannot pass unnoticed.
- **CASE-035 and storage backends:** the independent
  `CASE-035/intermediate-page-max-preserved` contract keeps intermediate-page
  and singleton-bridge maxima across restart and repeated warmed queries. A separate signed
  fixture checks negative values, RESET, and anomaly rates across Gorilla,
  raw DBENGINE pages, RAM, and ALLOC while preserving the positive controls.

## Rules

- **One green/red verdict represents one semantic invariant.** A manifest
  contract may exercise several inputs that all prove the same claim, but it
  must not combine independently actionable claims such as numeric values and
  units. Give independent claims separate contract keys and register them in
  separate test or subtest scopes. Otherwise a known failure in one claim can
  hide a new regression in another while the broken-contract set appears
  unchanged.
- Class A fixture-derived expectations are the default. Deterministic fixtures
  normally use `fixture.T0`; cases that must touch wall-clock time assert
  bounded envelopes.
- Engine-design transforms may use source-revision-cited Class B ports.
  Explicit Class C byte/parity pins prove stability or coherence, not
  first-principles correctness.
- A new engine defect is first stated as the correct contract in a failing
  corpus case, then fixed in a separate focused branch/PR.
- **A broken contract fails. Always.** On master, on a feature branch, whether
  or not the break is already known. There is no recorded "expected failure"
  anywhere in this suite: a corpus that reports success on a broken engine is
  worse than no corpus, because it is the thing you would trust. An unfiltered
  run ends with the complete, deduplicated list of broken contracts and fails
  if any manifest contract or required test component did not run. A filtered
  daemon-backed run reports its partial coverage and never claims the complete
  corpus holds. The explicitly named daemon-free harness/unit fast path prints
  only its Go test result and no query-contract verdict.
- The manifest tracks case -> proves-what -> cloud status -> fixed-by. It
  records no expected outcome; only running a case can say whether it holds.

The full developer contract — how to run the suite, author fixtures and
oracles, add a case for a new bug, and change pins safely — is
`.agents/skills/tests-query-corpus/SKILL.md`.
