# Live PromQL integration checks

For a hands-on installation and real query examples, use [Install and try the PromQL branch](GETTING_STARTED.md).
For live dashboards and reusable query workloads, see [the Grafana dashboard set](grafana/README.md).

Qualify the engine against independently calculated values in the [generated Go query corpus](../query-corpus/README.md#native-promql) before replaying the fleet workload. The corpus sends known gauges, counters, gaps and resets through the streaming receiver. Its short and multi-day benchmarks measure native query latency and memory on generated, persisted storage. The frozen fleet requests preserve the historical query shapes, settings and load for a separate field comparison.

## Native Netdata query engine baseline

The same Release Agent answered a native `/api/v2/data` request and a PromQL `/api/v1/query_range` request on separate restores of the same generated store. Each request reduced six hours of per-second gauges into 360 adjacent one-minute buckets per metric on tier 0. The native API used `time_group=average` or `sum`, with one output column per node and dimension. PromQL used `avg_over_time` or `sum_over_time` with a 60-second window and step. All timestamps, series identities and values agreed with the generator at each formatter’s precision. The largest native average rounding difference was 0.000000034. All integer sums were exact. [Reproducible benchmark](../query-corpus/README.md#native-promql) · [Per-request measurements](native-query-engine-baseline.json)

| Query | Metrics | First request, native → PromQL | Repeat, native → PromQL | Paired repeat latency ratio |
|---|---:|---:|---:|---:|
| Average | 1 | 2.14 → 7.82 ms | 1.81 → 3.58 ms | 1.98× |
| Average | 20 | 22.27 → 78.09 ms | 20.26 → 54.38 ms | 2.72× |
| Sum | 1 | 2.22 → 7.66 ms | 1.86 → 3.40 ms | 1.81× |
| Sum | 20 | 22.23 → 77.13 ms | 19.54 → 53.22 ms | 2.72× |

Each timing row used four alternating pairs. The first request followed identical catalogue readiness probes. The repeat is the median across restores of the two subsequent requests’ mean. HTTP latency includes the complete uncompressed response. A repeated 20-metric average returned about 151 kB of native JSON and 230 kB of PromQL JSON. On the same build the two native-only arms differed by up to 23% on the first request and 12% on repeats. These timings describe this generated store and grid.

| Query | Metrics | Process CPU on repeat, native → PromQL | First-request RSS increase, native → PromQL | Whole-process peak RSS on first request, native → PromQL | Peak referenced main-cache pages on first request, native → PromQL |
|---|---:|---:|---:|---:|---:|
| Average | 1 | 2.98 → 4.84 ms | 0.15 → 4.48 MiB | 78.59 → 82.74 MiB | 284 → 215 KiB |
| Average | 20 | 23.27 → 56.92 ms | 7.03 → 7.32 MiB | 85.53 → 85.58 MiB | 1,481 → 222 KiB |
| Sum | 1 | 2.97 → 4.55 ms | 0.18 → 4.58 MiB | 78.12 → 82.65 MiB | 286 → 219 KiB |
| Sum | 20 | 21.60 → 55.88 ms | 8.39 → 7.12 MiB | 86.61 → 85.62 MiB | 1,483 → 222 KiB |

RSS and pin figures are medians from four further matched pairs of ordinary requests. RSS increase is relative to each process at request start. The page-cache observer records referenced bytes across the process, including background activity. A separate run with detailed PromQL statistics confirmed that both APIs visited exactly 21,600 stored positions per metric. The Agent’s CPU clock includes its workers.

On two further fresh restores, the first one-metric PromQL average brought 3.19 and 3.31 MiB of the Agent’s executable code into RAM. These file-backed pages are shareable and reclaimable. Their private-dirty byte count stayed constant, and a repeat added zero executable RSS. The controls leave roughly 1.2–1.3 MiB of the measured first-use peak unattributed.

Before the B1 sum change, PromQL visited 8,140,374 stored positions for 20 metrics. It now visits the same 432,000 as native Netdata. In a separate alternating comparison of the two PromQL builds, median repeat latency for that sum fell from 839 to 54 ms. The two-child gapped count audit fell from 1,230,358 fine positions to 173,402 and reproduced all 578 answers. These measurements cover direct range expressions. Native incremental dimensions store per-second rates, while PromQL `rate` reconstructs and extrapolates a counter. The average and sum comparison uses gauges.

### Minimum and maximum on the same six-hour gauges

Direct `min_over_time` and `max_over_time` now read each input sample once. Each occupied window holds a selected float, an end timestamp and a starting count, totaling 24 bytes before vector allocation overhead. Netdata’s native min and max compare magnitudes. PromQL compares signed values. The native cost comparison uses positive gauges, where both definitions give exactly the same 360 one-minute results per metric. Separate tests cover negative values, signed-zero ties, NaNs, stale markers and empty windows. The twenty-metric measurements used the synchronized reader. [Generated benchmark](../query-corpus/README.md#native-promql) · [Per-restore measurements](native-extrema-baseline.json)

| Operator | Metrics | Repeat HTTP, native / previous PromQL / forward PromQL | Repeat process CPU, native / forward | First-request RSS increase, native / forward |
|---|---:|---:|---:|---:|
| Minimum | 1 | 1.92 / 41.85 / 3.32 ms | 2.95 / 4.31 ms | 0.14 / 3.45 MiB |
| Maximum | 1 | 1.84 / 40.53 / 3.41 ms | 2.93 / 4.33 ms | 0.14 / 3.43 MiB |
| Minimum | 20 | 19.94 / 844.64 / 54.69 ms | 22.02 / 57.34 ms | 8.29 / 6.35 MiB |
| Maximum | 20 | 20.12 / 815.85 / 55.65 ms | 22.52 / 58.08 ms | 7.70 / 6.36 MiB |

First-request RSS includes executable pages brought into memory. In the earlier one-gauge average control, 3.19–3.31 MiB of shareable, reclaimable executable code became resident on first use. The extrema runs measured total process RSS.

Across four alternating sets of restores, the twenty-metric forward queries were 15.20× and 14.65× faster than previous PromQL on repeat. They took 2.75× and 2.78× the native latency. Both APIs visited 432,000 stored positions. Previous PromQL visited 8,140,374. PromQL page acquisitions fell from 15,240 to 440. The uncompressed twenty-metric responses were about 107 kB for native and 173 kB for PromQL. Host CPU pressure (`some avg10`) was 1.17–2.94% at request start.

The forward reader replayed zero window positions. To reach the requested samples within compressed pages it decoded 807 prefix positions for one gauge and 9,201 for twenty.

On twenty metrics, the simultaneous query-owned and pinned peak fell from 797,515 to 787,171 bytes on a first request and from 212,505 to 195,182 bytes on repeat. Separate process-wide page-cache measurements gave first-request referenced peaks of 1,278–1,302 KiB for native and 6.39 KiB for forward PromQL across the two operators. These figures apply to the generated layout and cache history used here.

The initial twenty-gauge comparison also measured `last_over_time`. At that stage it used the general evaluator, with a median paired excess of 792 ms over native latest. [Selection data and validation](native-extrema-baseline.json)

The final full candidate run evaluated all 287 contracts and matched the 80 historical failure IDs. Every PromQL contract passed. Two earlier candidate runs exposed different failures in the same native latest-value test. Replaying the first request’s absolute cutoff reproduced an empty aligned bucket on both builds. Running the second request one second after a minute boundary reproduced a storage read on both builds where the test requires a cache hit.

### Last value over the same six-hour gauges

For each of 360 adjacent one-minute windows, native `latest` and PromQL `last_over_time` returned the final submitted gauge value at the end of the window. All 544,320 values in 144 measured responses matched the generator, including their series and timestamps. The direct PromQL path keeps one latest present float per series and the end time and starting sample count for each occupied window. A stale marker leaves the latest present value visible until it leaves the explicit window. The generated contract checks both the dotted metric name and its queried alias. Both builds evaluated all 288 corpus contracts and reproduced the same 80 historical failures. Every PromQL contract passed. [Per-restore measurements](native-last-baseline.json) · [Generated contract](../query-corpus/MANIFEST.md)

| Metrics | Repeat HTTP, native / previous PromQL / forward PromQL | Repeat process CPU, native / forward | First-request RSS increase, native / forward | First-request peak referenced main-cache bytes, native / forward |
|---:|---:|---:|---:|---:|
| 1 | 1.89 / 41.75 / 3.46 ms | 2.85 / 4.70 ms | 0.14 / 3.64 MiB | 70.3 / 3.2 KiB |
| 20 | 20.29 / 844.01 / 56.29 ms | 22.47 / 58.88 ms | 7.46 / 6.84 MiB | 1,343.6 / 6.4 KiB |

For twenty gauges, the paired median speedup over previous PromQL was 15.01×. Forward PromQL took 2.78× the native latency. Both APIs visited 432,000 stored positions. Previous PromQL visited 8,140,374. PromQL page acquisitions fell from 15,240 to 440 and cursors from 14,400 to 20. The forward reader replayed zero window positions and decoded 9,201 prefix positions inside compressed pages. Responses at this width were 106 kB on native and 174 kB on PromQL.

The simultaneous PromQL query-owned and pinned peak fell from 797,908 to 787,037 bytes on first use and from 212,967 to 195,080 bytes on repeat. Both PromQL paths released all query-owned bytes and page references in every detailed run. The RSS and referenced-cache columns measure the whole process. First-use RSS includes mapped executable code. Four alternating timing sets used the single-series reader for one gauge and synchronized reading for twenty. CPU pressure at request start ranged from 1.14% to 2.23% (`some avg10`).

### Instant rate on dense one-second counters

For twenty reset-free counters collected every second, native `latest` and PromQL `irate` both return the last submitted increment per second. The one-hour query used sixty adjacent one-minute windows and a varying final increment. All 57,600 values in 48 measured responses matched the generator. [Generated population and paired restores](native-instant-rate-baseline.json)

| Twenty counters | Repeat HTTP | Repeat process CPU | First-request RSS increase | First-request peak referenced main-cache pages |
|---|---:|---:|---:|---:|
| Native Netdata | 6.35 ms | 7.88 ms | 5.55 MiB | 268.41 KiB |
| General PromQL | 212.48 ms | 218.99 ms | 5.29 MiB | 3.20 KiB |

The median paired latency ratio was 33.47×. Native processed 72,000 stored positions. PromQL counted the same 72,000 logical samples, with 1,403,706 position deliveries and 2,400 storage cursors per request. The RSS and referenced-cache columns cover the whole process. This equivalence depends on one-second sampling and an uninterrupted counter.

The forward implementation keeps the last two present counter levels for each series. On the same twenty counters, four paired sets measured the native endpoint, previous PromQL and forward PromQL. The first request of each set used a fresh restore. All 86,400 values across the 72 timed and instrumented responses matched the generator. [Forward comparison and per-restore observations](native-instant-rate-baseline.json)

| Twenty counters | First HTTP | Repeat HTTP | Repeat process CPU | First-request RSS increase | First-request peak referenced main-cache pages |
|---|---:|---:|---:|---:|---:|
| Native Netdata | 9.22 ms | 6.44 ms | 8.09 ms | 4.32 MiB | 290.77 KiB |
| Previous PromQL | 233.38 ms | 214.49 ms | 221.34 ms | 4.91 MiB | 3.20 KiB |
| Forward PromQL | 19.40 ms | 12.93 ms | 14.08 ms | 4.27 MiB | 6.39 KiB |

Forward PromQL was 16.69× faster than previous PromQL and took 2.05× the native latency on paired warm requests. Each PromQL request counted 72,000 window members. The forward reader delivered 72,020 stored positions, including one preceding position per counter, and opened 20 cursors. Page acquisitions fell from 2,544 to 92. Prefix positions decoded and folded to reconstruct counters fell from 1,106,248 to 10,304. Native returned about 31 kB and PromQL about 36 kB per response. Host CPU pressure at timed request start ranged from 1.99% to 4.84%.

The simultaneous PromQL query-owned and pinned peak rose from 761,745 to 788,665 bytes on the first request (+3.53%) and fell from 221,465 to 195,158 on repeat (−11.88%). Both paths released all query-owned bytes and page references. The existing twenty-gauge `last_over_time` control measured the same peak on both builds, 787,037 bytes on first use and 195,080 on repeat.

The candidate and the third previous-build run evaluated all 289 corpus contracts and reproduced the same 80 historical failure IDs. Two earlier previous-build runs missed wall-clock collection deadlines. The first added two native failures and the second left two native reset checks unevaluated. All six pinned Prometheus comparison panels passed their 21,442 cases with zero bit differences.

### Instant delta on consecutive gauge samples

On twenty gauges collected every second, PromQL `idelta(gauge[2s])` and native `incremental_sum` over consecutive one-second buckets returned the same signed difference. Each gauge rose and fell during the 60 evaluation ticks. Native also returned a leading row of twenty nulls while it established the starting values. The checks verified that row, and its cost is included below. All 86,400 signed differences across 72 responses matched the generator. [Per-restore measurements and validation](native-instant-delta-baseline.json)

| Twenty gauges | First HTTP | Repeat HTTP | Repeat process CPU | First-request RSS increase | First-request peak referenced main-cache pages |
|---|---:|---:|---:|---:|---:|
| Native Netdata | 1.54 ms | 1.31 ms | 2.40 ms | 0.08 MiB | 62.31 KiB |
| Previous PromQL | 62.68 ms | 61.24 ms | 63.32 ms | 3.85 MiB | 3.20 KiB |
| Forward PromQL | 5.06 ms | 4.70 ms | 5.79 ms | 3.44 MiB | 3.20 KiB |

Across four paired sets, forward PromQL was 12.89× faster than previous PromQL and took 3.66× the native latency. Native and forward PromQL each visited 1,220 stored samples for 1,200 answers. Previous PromQL delivered 80,400 samples. Page acquisitions and cursors both fell from 2,400 to 20. The decoder processed 9,901 preceding positions in compressed pages, down from 1,276,362. Host CPU pressure at timed request start ranged from 1.95% to 4.67%.

The simultaneous PromQL query-owned and pinned peak fell from 212,488 to 195,301 bytes on both first use and repeat. Both paths released all query-owned bytes and page references. The RSS and referenced-cache columns cover the whole process. On repeat, both PromQL builds had zero median RSS growth. Native returned about 29 kB and PromQL about 33 kB per response.

A separate one-hour comparison used twenty uninterrupted one-second counters. On this population the final two reconstructed counter levels differ by the last stored increment, which native `latest` returns directly. Across 43,200 checked values, repeat latency was 6.21 ms native, 211.88 ms previous PromQL and 12.53 ms forward PromQL. The existing `irate` control retained identical answers and peak bytes on both builds.

The previous and forward builds evaluated all 290 corpus contracts and reproduced the same 80 historical failure IDs. Every PromQL contract passed. Each of six comparison runs against the pinned Prometheus reference matched all 21,442 cases bit for bit.

### Median before retained-page optimization

For one hour of the same gauges, native `time_group=median` and PromQL `quantile_over_time(0.5, metric[60s])` returned the exact generated midpoint in each of 60 buckets per series. The general PromQL evaluator opened 27,920 cursors per 20-metric request. Four alternating pairs measured the cost. The ordinary first-request memory figures use separate matched restores. [Native median measurements](native-median-baseline.json)

| Metrics | Repeat latency, native → PromQL | Repeat CPU, native → PromQL | First-request RSS increase, native → PromQL | Stored positions, native → PromQL |
|---:|---:|---:|---:|---:|
| 1 | 1.20 → 62.31 ms | 2.41 → 65.42 ms | 0.08 → 4.53 MiB | 3,600 → 775,477 |
| 20 | 7.60 → 1,200.76 ms | 9.17 → 1,227.76 ms | 4.11 → 6.24 MiB | 72,000 → 14,768,259 |

The twenty-gauge timing was repeated with three literal quantiles on the same one-hour grid. Each native and PromQL pair returned the same 1,200 values. All 86,400 values across the 72 timed requests matched the submitted gauges. The median had the largest paired excess on this grid. Its lead over the minimum quantile was 7.5 ms, and their four paired observations overlapped. These results cover positive finite inputs. [Per-restore quantile measurements](native-median-baseline.json)

| PromQL quantile | Native equivalent on these gauges | Native repeat | PromQL repeat | Median paired excess |
|---|---|---:|---:|---:|
| 0.5 | median | 7.70 ms | 1,185.58 ms | 1,177.96 ms |
| 0 | min | 4.41 ms | 1,174.84 ms | 1,170.48 ms |
| 1 | max | 4.43 ms | 1,128.90 ms | 1,124.56 ms |

### Retained-page median trial

On the one-gauge workload above, the private PromQL reader kept each required DBengine page until the last window that needed it. All three paths returned the exact 60 generated medians. Four sets of fresh restores measured ordinary HTTP requests in alternating order. Four further sets measured process memory on the same grid. [Per-restore measurements and validation](retained-median-qualification.json)

| One-hour median, one gauge | Repeat HTTP latency | Repeat process CPU | First-request RSS increase | First-request peak referenced main-cache pages |
|---|---:|---:|---:|---:|
| Native Netdata | 1.57 ms | 2.63 ms | 0.09 MiB | 12.78 KiB |
| General PromQL | 70.37 ms | 73.84 ms | 4.07 MiB | 3.20 KiB |
| PromQL with retained pages | 6.08 ms | 7.30 ms | 3.26 MiB | 6.39 KiB |

The retained reader was 11.62× faster than general PromQL and took 3.85× the native latency by median paired ratio. Native processed 3,600 distinct one-second positions. General PromQL made 775,477 sample deliveries and 1,473 page acquisitions. The retained reader acquired four pages on its forward walk. It delivered 3,600 values for window membership and revisited 16,620 values to find their ranks, with zero new page acquisitions during replay. It also decoded 170,835 preceding positions to reach the requested values within compressed pages.

The simultaneous query-owned and pinned peak fell from 479,211 to 476,427 bytes on first use and from 91,073 to 88,265 bytes on repeat. Both fit the 5% memory band. Admission remains open until a latency target is set for this replay. That first experiment admitted one gauge on one tier-0 span. Its twenty-gauge control used the general path and took 1,200.76 ms against 7.60 ms native. Production builds use the general median evaluator.

On first use each PromQL path made three extent-cache lookups and expanded 874,749 compressed bytes. Native made one lookup and expanded 291,583 bytes. The counters identify the byte totals only. The cause of the extra lookups remains open. All three recorded zero datafile reads after catalogue readiness.

### Median on twenty gauges

The private reader checks that every selected series is a gauge with one tier-0 span, then processes one gauge at a time. Native Netdata, general PromQL and retained-page PromQL returned all 95,040 expected values in 144 measured requests on two grids. The PromQL readers also returned identical ordered matrices, including all labels. A selection containing both a gauge and an incremental series went through the general evaluator before emitting any row. [Per-restore measurements and validation](retained-median-roster.json)

| Twenty gauges, adjacent windows | Native repeat HTTP | General PromQL repeat HTTP | Retained PromQL repeat HTTP | Retained / native, paired | First-request RSS increase, native / general / retained |
|---|---:|---:|---:|---:|---:|
| One hour, 60 one-minute windows | 7.56 ms | 1,214.63 ms | 99.20 ms | 13.16× | 4.71 / 5.38 / 4.25 MiB |
| Six hours, 6 one-hour windows | 56.91 ms | 1,221.30 ms | 344.74 ms | 6.08× | 6.84 / 8.70 / 6.89 MiB |

General-to-retained repeat speedups were 12.24× and 3.52× by paired median. On the one-minute windows the simultaneous query-owned and pinned peak fell from 603,253 to 563,570 B cold and from 216,739 to 175,696 B on repeat. On the hourly windows it fell from 800,883 to 763,275 B cold and from 216,745 to 187,078 B on repeat. First-request peak referenced main-cache pages for native and retained were 274.80 and 6.39 KiB on the shorter windows, then 1,372.39 and 15.98 KiB on the longer ones. Each retained request opened 20 readers in sequence. It acquired 89 or 440 pages and acquired zero pages during rank replay.

Three additional restores per grid timed the work inside an isolated executable. All 11,880 diagnostic values matched. On repeat, the minute-window reader spent 46.92 ms skipping preceding values inside compressed pages, 26.79 ms decoding and delivering requested values again during rank passes, 10.55 ms validating and processing those batches in Rust, and 2.49 ms assembling output. The hourly reader spent 25.54, 205.08, 67.31 and 0.61 ms on the same work. The minute and hour grids each expanded zero extents on repeat. On first use they expanded 69 and 420 extents, taking 2.61 and 14.40 ms for decompression inside 12.83 and 78.03 ms of caller wait. Complete timings, remaining work and per-pass prefix counts are in the receipt. Ordinary latency was measured with that instrumentation disabled.

Both shapes passed the PromQL combined-memory comparison. Production admission and its latency target remain open. A copy of one dense window would hold 480 B or 28,800 B of float values for one active series. Its sorting cost and full peak memory still require measurement.

## Native forward reader on generated storage

The ordinary range endpoint streams direct exact-name float selectors, `rate` and `avg_over_time` through one DBengine cursor per physical series. Each layout comparison used four alternating pairs of Release Agents. Each request ran first after restoring the same seven-day population and selected 20 series. Every output point was checked against its generated value. Request memory includes the simultaneous query-owned and distinct pinned-page bytes.

| Seven-day query | Speedup, series-at-a-time | Speedup, interleaved | Slowest candidate, series-at-a-time / interleaved | Fine deliveries, previous → forward on original | Request memory change on original |
|---|---:|---:|---:|---:|---:|
| Selector | 2.583× | 2.311× | 2.21 / 6.19 s | 10,926,784 → 2,022,000 | −4.38% |
| `rate` | 2.279× | 1.683× | 4.40 / 12.17 s | 31,172,372 → 12,132,020 | −6.76% |
| `avg_over_time` | 1.873× | 1.374× | 5.18 / 11.56 s | 31,180,366 → 12,132,020 | −5.32% |

The original series-at-a-time population remains the acceptance reference. The seven-day average missed its 2× target in both qualifying experiments (1.965× and 1.873×). The reader delivered each required sample once. The short selector's p95 fell 58.5%. On all 15 short history and series-count tests the maximum pin was one 4,296-byte page. Both final Release builds evaluated the complete 280-contract Go corpus and reported the same 80 pre-existing failures outside PromQL. All eight PromQL contracts passed. The [qualification receipt](forward-range-qualification.json) includes the individual pairs, the excluded calibration, memory peaks, codec work and upstream differential.

### Synchronized multi-metric DBengine reader

The private range reader accepts the selected metrics and each metric's time bounds in one call. The oldest unread metric opens the next time slice. DBengine groups selected disk pages by datafile and extent, checks and expands that extent once for the batch, and extracts the pages for all its members. A cached page can go straight to its consumer. All selected cursors are active together. Each metric retains its own counter or window state and returns samples in time order. Each request has one extent command in flight and shares one decoded sample buffer across its metrics.

The reader can also take a later page from an open extent when ordinary DBengine lookup has already selected it for that metric. It inserts the page into the stock cache and immediately releases its reference. This preserves the selection rules for overlapping pages. Eviction or later selections can still cause another expansion of the same extent.

With automatic tier selection enabled, both readers returned identical labels, timestamps, values, annotations and logical sample counts for every registered grid on both storage layouts. Each reader returned 166,940 values per layout across 12 automatic requests and 19 forced-tier controls. Fine values matched the independent generator exactly. The largest difference on minute values was one ULP. For the one-day rate, `peakSamples` rose from 4 to 52 on serial storage and from 4 to 53 on interleaved storage as 20 counter streams advanced together. [Grid results and sample counts](synchronized-reader-qualification.json)

On each layout, 11 of the 12 automatic requests used the synchronized reader. The seven-day plain selector used single-series reads because its 30-minute step exceeds its five-minute lookback. An additional two-host average ran both hosts in one group and matched their individually forced answers. Its one-second source used tier 1 and its one-minute source used tier 0. [Mixed-tier corpus check](../query-corpus/promql_resolution_test.go)

On the seven-day fine-tier average, 20 streams delivered 12,132,020 source positions and all 6,740 expected values on both layouts. The interleaved request read and expanded each of the 657 distinct extents once. Processing its 11,868 pages took 191.78 MB of compressed input, down from 3.46 GB in the single-series reader. The grouped reader performed 28,296 optional page lookups on that layout and 141,961 on the series-at-a-time layout. These lookups use the same page-selection rules as an ordinary read. [Per-request work, answers and build fingerprints](synchronized-reader-qualification.json)

The grouped seven-day average exceeded the 2× time target on both layouts in four fixed, alternating pairs per layout against the original reference. Each request ran first on a restored store, with six pinned logical CPUs, a 25-second deadline and the plan and memory observers disabled. All sixteen requests returned their expected results within the deadline. The memory checks below still rule out adoption of this implementation. [Per-launch durations and work counts](synchronized-reader-qualification.json)

| Seven-day storage layout | Original median | Grouped median | Four paired speedups | Median paired speedup |
|---|---:|---:|---|---:|
| Series at a time | 8.119 s | 1.743 s | 6.681×, 4.559×, 4.428×, 4.766× | 4.663× |
| Metrics collected together | 18.600 s | 2.636 s | 6.968×, 7.263×, 6.941×, 7.076× | 7.022× |

Both legs required the Linux CPU pressure measure `some avg10` to be at most 5% before launch. The first serial reference started at 1.31% on that measure. Its one- and five-minute readings were still 9.21% and 24.04%, and its ten-second reading reached 11.99% by the end. That request took 11.53 s versus 7.93–8.21 s for the other three reference launches. Its candidate started 34 minutes later, after independent checks finished. All four pairs are included, and the other three ratios each exceeded 4.4×. [Launch conditions and intervals](synchronized-reader-qualification.json)

The earlier interleaved comparison measured a 1.374× speedup for the single-series forward reader. Its original-reference median was 15.24 s. The same reference executable on the same six CPUs took 18.60 s in the grouped-reader comparison. Each speedup uses the reference from its own four pairs. The cause of the difference between the reference times was not isolated. [Earlier timing](forward-range-qualification.json) · [Grouped timing](synchronized-reader-qualification.json)

| Generated average | Metrics | Values checked | Datafile reads | Extent expansions | Combined peak, single → grouped |
|---|---:|---:|---:|---:|---:|
| Seven days, series-at-a-time layout | 20 | 6,740 | 127 | 127 | 0.762 → 0.791 MB (+3.92%) |
| Seven days, interleaved layout | 20 | 6,740 | 657 | 657 | 0.762 → 0.799 MB (+4.87%) |
| Short history, cold pages | 2,048 | 6,144 | 19 | 19 | 4.990 → 8.096 MB (+62.26%) |
| Same short history, cached pages | 2,048 | 6,144 | 0 | 0 | 4.917 → 7.660 MB (+55.80%) |

The 2,048-metric cold query extracted up to 109 pages in one extent load. The cold grouped request pinned 129,018 bytes at peak against 52,122 for the single reader. Those request-level peaks include references to data pages and compressed extents. The separate 65,536-byte operating allowance applies to additional referenced bytes in the process-wide main page cache. With the pages already cached, both readers pinned one 712-byte page at peak. The grouped reader keeps a cursor and evaluator state for each active series. That cost exceeds the 5% combined-memory allowance at this width. Two 20-series controls also exceeded the band on interleaved storage, the fine seven-day rate (+5.01%) and the forced-minute average (+8.61%). The separate 2,048-series instant catalogue control held 7.991 MB against its 8.536 MB target. [All ten endpoint comparisons and both width controls](synchronized-reader-qualification.json)

On a separate cold, one-hour history, all 2,048 metrics had five selected pages each. Their 10,240 pages occupied 96 extents. DBengine issued 96 datafile reads and 96 expansions and performed 85,370 optional page lookups (8.34 per delivered page). All 22,528 averages matched the generator. Four diagnostic launches with the observers disabled started at 14.58–19.34% ten-second CPU pressure, above the 5% limit used for the seven-day speed verdict. Those requests took 7.37 and 6.73 seconds with the current single-series reader, and 1.81 and 1.95 seconds with grouping. The combined peak grew from 5.257 to 8.898 MB (+69.25%). Pinned bytes grew from 208,301 to 451,085. The grouped reader's owned peak alone was 8,856,617 bytes against a combined allowance of 5,520,036 bytes. Reducing the pinned contribution alone would leave the query above that allowance. [Stored page counts, lookup work and the diagnostic timings](synchronized-reader-qualification.json)

The 8.898 MB peak counts the grouped request’s own allocations and the cache entries it held at each instant. The shared main page cache also kept pages after the request released them. On cold replays of the same one-hour query, both readers started with zero clean pages and finished with all 10,240 in cache, occupying **17.95 MiB**. The stored page payloads totaled 16 MiB across 4,096 one-KiB pages and 6,144 two-KiB pages. The first cache reading after the grouped response showed **20.04 MiB** in the whole main cache. [Main page cache observations](synchronized-reader-qualification.json)

Eight clients then issued the same 2,048-metric query together. Each reader ran twice on fresh restores, with the run order reversed in the second pair. The Agent’s sampled peak resident memory rose from 143.20 to 169.03 MiB in the first pair and from 144.79 to 167.80 MiB in the second. Idle peaks were within 0.31 MiB in each pair. The grouped reader used **23.01–25.83 MiB more process RAM** and completed all eight responses in 2.63–2.65 seconds versus 4.26–4.52 seconds for the single-series reader. All 32 responses matched the generator. These diagnostic runs used a shared selection on sealed storage, with no live ingestion. [Per-restore process memory and completion times](synchronized-reader-qualification.json)

At 15-second steps, both readers returned all 411,648 expected averages per request on that store. A 30-second average had two windows open per metric and grouping added 3,640,599 bytes (3.47 MiB) to the combined request peak. A five-minute average kept twenty windows open and grouping added 6,293,511 bytes (6.00 MiB). The difference grew by exactly 72 bytes for each of the eighteen additional windows on each of the 2,047 additional active metrics. These are differences between whole-request peaks. [Window counts, allocation classes and generator checks](synchronized-reader-qualification.json)

A sixteen-minute average on the same 15-second grid kept 64 windows per metric. Across 2,048 metrics, the window slots alone occupied 9 MiB. The single-series reader peaked at 5,261,605 combined bytes and the synchronized reader at 18,039,853. Both returned all 133,120 expected values at 65 evaluation times and finished with zero owned and pinned bytes. This case supplies an exact answer for testing a future memory-based fallback. [64-window inputs, answer hashes and memory measurements](synchronized-reader-qualification.json)

Splitting the recorded roster into consecutive groups can make several groups touch the same extent. On the wide hour, all 2,048 metrics touched 96 extents. Counting each extent once per group gives 941 visits with twelve metrics per group and 1,789 with six. On the interleaved week the counts are 657, 1,308 and 2,566 respectively. On the series-at-a-time week all three counts are 127. These stored descriptor counts predict expansions if each group expands its extents once and shares no decoded pages with later groups. The timing, memory and disk reads of a partitioned reader still need measurement. [Roster and extent counts](synchronized-reader-qualification.json)

The wide corpus benchmark repeated the result on a fresh generated store and a restored copy. The grouped and single-series paths each returned all 22,528 expected values from 10,240 pages. The response transaction ID on a third restored request matched the grouped worker's 96 reads and 96 expansions. [Corpus qualification and build fingerprints](synchronized-reader-qualification.json)

Four and eight simultaneous 20-series day queries each returned their 5,780 expected values with zero temporary-backing I/O. On isolated twelve-series requests, grouping increased the seven-day fine average’s combined peak by 3.03% and the fine rate’s by 3.08%. The forced-minute average rose from 288,935 to 305,087 bytes (+5.59%), exceeding the 5% allowance. The readers agreed on all 4,044 values per request. Fine results matched the generator bit for bit and the minute results came within one ULP of the independent oracle. [Per-request footprints and answer hashes](synchronized-reader-qualification.json)

Eight clients then queried the interleaved history from fresh restores. An event observer recorded the **peak bytes pinned in the process-wide main cache** across all eight requests. A shared physical page counts once regardless of how many clients hold it. Each entry below gives the grouped peak increase above its own idle window minus the single-series increase above idle, in bytes. The two paths used the same executable. [Raw idle and loaded peaks for every restore](synchronized-reader-qualification.json)

| Cold query workload | Distinct series across eight clients | Pair 1 | Pair 2 | Pair 3 |
|---|---:|---:|---:|---:|
| One day, same twelve series | 12 | +35,992 | +32,720 | +29,448 |
| Seven days, same twelve series | 12 | +54,384 | −77,440 | +44,568 |
| One day, twelve different series per client | 96 | +116,680 | +130,880 | +124,336 |

All three disjoint cold pairs exceeded the proposed 65,536-byte allowance. The overlap between selections changes how many distinct pages the main cache has to hold at once. [Concurrent controls and protocol](synchronized-reader-qualification.json)

With twenty children streaming 1,280 dimensions, the same eight disjoint day queries ran repeatedly in twelve-second load windows. Each selection ran once as a warmup. The increase above idle was **+104,928 bytes** with the single reader tested first and **+63,232 bytes** in reverse order. One pair crossed the 65,536-byte allowance. All 1,806 measured responses and 672 numbered stream samples matched. Of the 772 grouped responses, 229 still required an extent command after warmup. The registered Agent and Parent operating comparisons use their original selection and reference executable. [Process-wide peaks, workloads and controls](synchronized-reader-qualification.json)

On the same four live restores, the sender and Parent receiver recorded each numbered sample on the same host clock. During the query windows the pooled p95 delay from send to receiver was 0.86 ms with the single reader and 1.61 ms with grouping. The idle figures were 2.54 and 1.33 ms. Each p95 covers 24 samples across two restores for that reader. This supplies a diagnostic for ingestion on the disjoint workload. The under-load cheap-query latency check uses its own arrival schedule and rig calibration. [Receiver delay by restore and window](synchronized-reader-qualification.json)

Four fresh Parent restores repeated the disjoint workload with **120-second query windows**. Across 240 loaded samples per reader, pooled send-to-receiver p95 was **1.95 ms single and 1.16 ms grouped**. The first pair gave 2.22 and 1.48 ms. With the run order reversed, the single and grouped figures were 1.72 and 1.02 ms. All 1,104 numbered stream samples arrived with their expected values. [Receiver measurements and upper tails](synchronized-reader-qualification.json)

Eight clients started their next day query as soon as the previous one finished. The single and grouped readers completed 5,140 and 5,061 queries in the first pair (−1.5% with grouping), then 5,870 and 4,862 in reverse order (−17.2%). All 20,933 answers matched the generator. Even after warmup, 4,759 of the 9,923 grouped requests issued an extent command. Grouping added 18.63 and 16.74 MiB to peak Parent RSS and 148,632 and 152,616 bytes to the main-cache pin increase above each reader’s own idle peak. The two receiver studies give opposite signs for the p95 change. The longer one compares the readers at different completed query rates. [Request counts and process memory by restore](synchronized-reader-qualification.json)

The four original Parents recorded **22.06–22.20 MiB of clean pages** at the peak of the main page cache’s clean queue. At the same elapsed time late in each load window, the page-data allocator had **10.77 and 9.36 MiB more unused mapped capacity** with grouping. Its occupied slots differed by −0.15 and +0.20 MiB. Glibc reported 5.17 and 4.43 MiB more occupied arena space. The stored pinned-byte readings matched all 1,104 observations from the original driver. [Archived cache and allocator readings](synchronized-reader-qualification.json)

Four fresh restores measured how much of that memory was resident. The table shows grouped minus single in kernel memory-map readings taken 105 seconds into the same 120-second load. Before the load, both readers had the same resident bytes in the 3 KiB allocation class in each pair. The larger block of resident page-allocator memory persisted after all eight clients finished. [Per-mapping RSS, allocator counters and drained windows](synchronized-reader-qualification.json)

| Resident memory difference | Single reader ran first | Grouped reader ran first |
|---|---:|---:|
| Whole Parent | +16.11 MiB | +14.25 MiB |
| DBengine page-data allocator | +9.35 MiB | +7.80 MiB |
| Of which, 3 KiB allocation class | +8.91 MiB | +8.00 MiB |

In the reverse-order pair, the other page-data size classes together fell by 0.20 MiB. A separate matched reading in that pair found **4.98 MiB more resident in glibc malloc arenas**. Individual allocation sites were unmeasured. Peak simultaneous extent-buffer checkouts across the Parent rose from two to seven in the first pair and from two to six in the second. Each buffer occupied 561,183 bytes. All checkouts were returned. Those peaks cover the full window, and the buffers already contribute to process memory. All 23,517 measured queries and 1,200 numbered stream samples matched the generator. The rollout checks measure whole-process memory and scheduled cheap-query latency alongside the proposed per-query allowance for synchronized state. [Pool checkouts, common-time readings and exact-answer controls](synchronized-reader-qualification.json)

**The synchronized reader exceeded the proposed +5 MiB allowance for additional loaded process RSS** in both eight-client diagnostics. The sampled peak rose by 16.74–18.63 MiB on the small live queries and by 23.01–25.83 MiB on the wide cold queries. In all four instrumented live restores, median RSS in the final 30 seconds was still 1.97–3.06 MiB higher than in the preceding 30 seconds. Both readers were ingesting data. The three-hour follow-up below measures how much memory the Parent kept through a drain and reload. The formal four- and eight-client RSS comparison on the registered profiles remains open. [Process peaks and 30-second medians](synchronized-reader-qualification.json)

In the original completion-driven runs, DBengine’s stored read counters gave **39.78 → 17.00** and **32.40 → 16.16** datafile calls per completed query, single → grouped. Of the 4,759 grouped requests that issued an extent command, 4,728 read a datafile. A command can also use compressed bytes already in the extent cache. [Archived counters and transaction totals](synchronized-reader-qualification.json)

Eight fresh Parent restores then replayed the same scheduled offers on each reader. Each wave submitted eight day queries on disjoint selections of twelve metrics apiece, after one warmup of each selection. Pair 1 ran the single reader first and pair 2 ran the grouped reader first. Each datafile call read 299,008 aligned bytes on this store. The table gives single → grouped for each comparison. [Per-request and process counters](synchronized-reader-qualification.json)

| Time between waves | Pair | Queries offered per reader | Queries with a datafile read | Datafile calls per query | Main-cache pages deleted per query |
|---|---:|---:|---:|---:|---:|
| 1 s | 1 | 960 | 490 → 948 | 185.2 → 24.1 | 213.7 → 914.2 |
| 1 s | 2 | 960 | 485 → 935 | 163.8 → 22.1 | 182.6 → 889.0 |
| 8 s | 1 | 120 | 114 → 114 | 367.7 → 24.2 | 747.8 → 853.3 |
| 8 s | 2 | 120 | 114 → 118 | 296.3 → 29.2 | 581.9 → 865.2 |

With one-second waves, the eight workers queued requests. In the single-reader runs, 353 and 371 requests started while another request for the same selection was active. With grouping, those counts were 0 and 18. The eight-second control gave each selection its own client. Every wave finished before the next offer. Nearly every query then read a datafile under either reader, and grouping reduced the total calls by **15.2× and 10.1×**. [Schedules, actual HTTP overlap and aligned bytes](synchronized-reader-qualification.json)

Grouping deleted more pages from the main cache in all four pairs. It inserted 47,529 and 48,425 pages ahead of demand on the spaced runs. All 4,320 scheduled answers and 2,272 numbered stream samples matched. The transaction read totals agreed exactly with DBengine’s process counters on every restore. [Cache measurements and answer validation](synchronized-reader-qualification.json)

Replaying the same eight-second schedules with an observer on each insertion showed that **the query that prefetched a page used it in all 92,667 cases**. The two grouped restores inserted 47,427 and 45,240 pages during the scheduled requests. By the time the requests drained, the main cache had evicted 43,935 and 41,729 of those pages after use. The other 3,492 and 3,511 had also been used and were still cached. [Page lifetimes and per-restore counts](synchronized-reader-qualification.json)

The read totals include any datafile rereads caused by eviction during the measured windows. Grouping reduced calls per query on both the spaced and completion-driven workloads. This closes the cache-displacement investigation for these selections. The fixed-arrival test measures the effect on small-query p95 latency. [Read totals for both workloads](synchronized-reader-qualification.json)

The private grouped build and the ordinary Release each evaluated all 280 query contracts, passed all eight native PromQL contracts and reproduced the same 80 known broken IDs outside PromQL. The first ordinary Release run evaluated 276 contracts and reported 82 broken. Six required components of the four incomplete contracts did not run. Two paced ingestion fixtures stored eight and six counter records, versus nine and seven on the completed grouped run. These counts match the earlier passing and failing controls. The receipt includes that first run and the completed ordinary repeat. [Full-corpus outcomes](synchronized-reader-qualification.json)

To exercise the reader, configure the Agent with `-DENABLE_PROMQL_QUALIFICATION=On`, set `PROMQL_QUALIFICATION_GROUP_READ=1`, and run the generated range corpus against that binary. The wide catalogue benchmark accepts `-promql.group-width` to reproduce the one-hour, 2,048-metric query. Dense direct selectors, `rate` and `avg_over_time` with a single storage span per selected series can use the trial. Sparse evaluation schedules, tier handoffs and single-series reads use their established paths. The DBengine fixture exercises both array and Gorilla pages, including allocation refusal, cancellation and colliding cache entries. For a diagnostic run, set both `PROMQL_QUALIFICATION_PLAN=1` and `PROMQL_QUALIFICATION_FOOTPRINT=1`. Match the Agent's `PROMQL_GROUP` record with the benchmark's `PROMQL_REQUEST` record by response transaction ID. For wall time, use the same group setting with the plan and footprint observers disabled. [Generated Go corpus and restore commands](../query-corpus/README.md#native-promql)

#### Three hours of synchronized reads during live ingestion

The private synchronized reader completed **44.86 queries/s** and peaked at **230.98 MiB** during three hours of load. The two single-reader runs completed **6.63 and 9.75 queries/s** and peaked at **201.55 and 206.54 MiB**. Each run used a fresh copy of the same generated DBengine store on tmpfs while twenty children streamed 1,280 metrics. Each client repeated a day query over its own twelve metrics as soon as its previous response completed. Concurrency was fixed at eight, so the synchronized reader processed 4.60–6.77× as many queries in the same time. The ingestion-only control followed the same clock with zero PromQL requests.

| Parent run | Three-hour responses | Three-hour peak RSS | Final drain minute, median RSS | Reload responses | Reload peak RSS | Reload peak change¹ |
|---|---:|---:|---:|---:|---:|---:|
| Ingestion only | 0 | 159.91 MiB | 148.23 MiB | 0 | 149.02 MiB | −3.04 MiB |
| Single reader, first restore | 71,618 | 201.55 MiB | 181.37 MiB | 11,893 | 191.05 MiB | +6.41 MiB |
| Single reader, second restore | 105,341 | 206.54 MiB | 188.02 MiB | 27,798 | 192.23 MiB | −13.21 MiB |
| Synchronized reader | 484,515 | 230.98 MiB | 220.87 MiB | 43,225 | 231.62 MiB | +4.04 MiB |

¹ The fifteen-minute reload is compared with the same fifteen minutes one hour earlier. Peaks use five RSS samples per second. Every loaded Parent spent over ten minutes ingesting with all query clients drained. In the final drain minute the synchronized Parent held **32.85–39.50 MiB more resident memory** than the single-reader runs. Its unused DBengine page-data capacity was 20.93 MiB, compared with 7.31 and 5.73 MiB in those runs. [RSS, cache, allocator and extent-buffer measurements](synchronized-reader-qualification.json)

**The synchronized three-hour peak was 24.44–29.44 MiB higher. Stabilization within 5 MiB remains unresolved.** Across the six matching ten-minute periods in hours two and three, median RSS changed by an average of +4.87 MiB with the synchronized reader, +5.25 MiB with ingestion alone, and −4.82 and −4.57 MiB in the two single-reader runs. Five of the six synchronized periods had higher RSS in hour three. The largest increase was 11.63 MiB. Before the synchronized run, the two single-reader runs set a tolerance of 24.07 MiB for the block changes and 19.61 MiB for the reload change. The synchronized reader stayed within both. [All 24 block changes and the frozen tolerances](synchronized-reader-qualification.json)

Across the four runs, all 744,390 measured responses and all 50,068 numbered stream samples matched the generator. Every extent buffer was returned. The fixed-arrival 5% cheap-query p95 test still needs a reserved 16-core runner. [Verified counts](synchronized-reader-qualification.json) · [Latency calibration and runner requirements](#generated-ingestion-under-query-load)

#### Matched Agent and Parent resource checks

The original evaluator and reader ran against the private forward evaluator on three fresh pairs per profile. All clients in a window queried the same selection. The two-CPU Agent queried one archived metric through the single-series path. The eight-CPU Parent read twenty archived metrics together. Each pair matched ingestion age, minute phase and load order.

| Profile | Concurrent day queries | Change in peak RSS | Change in pinned main-cache bytes above idle |
|---|---:|---:|---:|
| Agent | 4 | +4.38 MiB | +22.90 KiB |
| Agent | 8 | +1.21 MiB | +11.01 KiB |
| Parent | 4 | +2.64 MiB | −7.69 KiB |
| Parent | 8 | +2.81 MiB | −17.58 KiB |

All four paired medians met the +5 MiB RSS and +64 KiB pin allowances. One four-client Agent pair reached +5.69 MiB RSS. At fixed concurrency the forward evaluator completed 2.3–9.5× as many day queries per window. At equal scheduled arrival counts the median RSS changes were +1.09 MiB on the Agent and +2.43 MiB on the Parent. Two opening RSS readings exceeded the terminal high-water in the original Parent. Including those readings in the comparison left every median unchanged. [Per-window readings and sensitivity check](synchronized-reader-qualification.json)

Send-to-receiver p95 rose by 2.65 ms on the Agent and about 0.08 ms on the Parent, within the +3 ms allowance. Each p95 was the second-largest of 30 samples. The slowest Parent sample took 2.75 ms on the original build and 6.42 ms on the candidate. All 18,025 responses and 3,282 numbered stream samples matched the generator. Responses reported zero temporary I/O bytes. The stopped stores showed zero seconds with aggressive eviction, severe eviction or critical flushing across 576 observed seconds. The earlier disjoint selections exceeded the pin allowance, the sustained Parent exceeded the RSS allowance, and the 5% cheap-query latency check remains deferred. [Pooled delays, response counts and workload limits](synchronized-reader-qualification.json)

#### All twelve range-query workloads on the same history

Sixteen fresh Agents ran the same twelve requests in the order shown against twenty generated series. All 192 requests finished within the 25-second deadline. Each result matched its forced-tier control, including labels, timestamps, annotations and logical sample counts. Across 977,280 values the maximum difference from the independent generator was zero on fine data and one binary64 ULP on minute data.

The original build used fine data throughout. The candidate combined forward evaluation, automatic tier selection and synchronized reading where eligible. Elapsed times are medians from four alternating pairs. Speedup is the median of the four paired ratios. The two unchanged-build pairs per workload produced ratios from 0.95× to 1.24× across the table. Peak memory is the larger of two separately observed restores per build. Combined memory includes owned bytes and concurrently pinned pages.

| Range / step | Query | Candidate resolution | Elapsed ms, original → candidate | Paired speedup | Owned KiB, original → candidate | Combined KiB, original → candidate |
|---|---|---|---:|---:|---:|---:|
| 15 min / 30 s | Selector | fine | 14.6 → 9.9 | 1.50× | 281.4 → 282.9 | 569.9 → 571.3 |
| 15 min / 30 s | Rate | fine | 103.1 → 10.8 | 9.47× | 738.8 → 769.9 | 738.8 → 769.9 |
| 15 min / 30 s | Average | fine | 66.5 → 5.1 | 12.53× | 199.2 → 189.4 | 202.4 → 192.6 |
| 6 h / 60 s | Selector | minute | 219.8 → 39.3 | 5.60× | 766.0 → 340.8 | 766.0 → 356.0 |
| 6 h / 60 s | Rate | fine | 1,535.6 → 84.8 | 18.40× | 747.3 → 772.7 | 747.3 → 772.7 |
| 6 h / 60 s | Average | fine | 960.3 → 85.6 | 11.23× | 199.2 → 769.9 | 202.4 → 769.9 |
| 1 d / 5 min | Selector | minute | 714.8 → 36.0 | 19.75× | 768.6 → 340.2 | 768.6 → 356.2 |
| 1 d / 5 min | Rate | minute | 1,840.6 → 41.5 | 44.58× | 780.2 → 318.4 | 780.2 → 344.9 |
| 1 d / 5 min | Average | minute | 1,091.4 → 22.7 | 48.18× | 199.2 → 281.9 | 202.4 → 324.1 |
| 7 d / 30 min | Selector | minute | 6,940.4 → 714.8 | 9.89× | 772.5 → 280.8 | 772.5 → 329.7 |
| 7 d / 30 min | Rate | minute | 8,980.2 → 170.8 | 52.44× | 792.7 → 286.1 | 792.7 → 358.7 |
| 7 d / 30 min | Average | minute | 7,983.6 → 52.2 | 152.38× | 780.6 → 282.2 | 780.6 → 355.0 |

Two averages exceeded the original combined peak by more than 5%. At six hours the query workspace alone peaked at 70,703 original bytes and 641,911 candidate bytes. The preceding selector read fine gauges in the original build and minute gauges in the candidate. The candidate then expanded 25 fine extents during the average. At one day the average rose from 202 to 324 KiB. At seven days all three peaks fell by more than half. Earlier requests warmed the caches on this serial layout. In both observed weekly averages the candidate read 202,220 minute positions and issued zero datafile reads. The first-request and concurrent-load measurements above have their own cache conditions. [All individual times, memory peaks, per-tier reads and pressure readings](synchronized-reader-qualification.json)

#### Average-query memory with matching cache histories

Each of fourteen fresh restores ran the same storage readiness checks, then a twenty-series average as its first PromQL request, followed by an immediate repeat. The two restores of each configuration ran in opposite comparison orders and gave identical byte counts. All 28 responses matched the reference for their tier across 179,120 values. Every request released its owned memory and pins.

| Range and request | Original, fine | Forward, single-series | Forward, synchronized | Added by synchronization |
|---|---:|---:|---:|---:|
| 6 h, first | 773.7 KiB | 743.5 KiB | 769.9 KiB | +26.5 KiB |
| 6 h, repeat | 202.4 KiB | 167.1 KiB | 192.8 KiB | +25.7 KiB |
| 1 d, first | 777.1 KiB | 329.7 KiB | 357.6 KiB | +27.9 KiB |
| 1 d, repeat | 202.4 KiB | 165.1 KiB | 190.9 KiB | +25.9 KiB |

The table gives simultaneous owned-plus-pinned peaks. The two forward readers used the same executable and tier in each row, fine at six hours and minute at one day. Forcing the forward single-series reader to fine data for the day gave 743.6 KiB on the first request and 167.2 KiB on repeat. The full candidate stayed below the original on each matched request. The earlier twelve-query sequence still exceeded the original on both averages. The order of preceding requests changes which pages the average must load. [All 28 measurements and executable identities](synchronized-reader-qualification.json)

The cold eight-client measurements above cover a separate cost. In all three disjoint restores, each selected page accounted for 3,272 bytes of referenced main-cache memory. Returning the last page as soon as its final batch of samples was copied could save at most 26,176 bytes across eight clients at the same in-flight states. The three peaks exceeded the allowance by 51,144 to 65,344 bytes. The worker pins a batch of demanded pages before the consumer receives the first one. A cache collision can leave a private copy as the only valid result for a reader. Reducing this batch peak while preserving one expansion per extent would require changing how the worker hands those pages to the consumer. [Selected pages, cache charges and release bound](synchronized-reader-qualification.json)

In the final query-free minute of the three-hour Parent runs, grouping had 0.27–0.88 MiB fewer occupied page-data bytes and 13.62–15.20 MiB more unused page-data capacity. All extent-buffer loans had been returned by the end of the runs. DBengine shares the page allocator across clients and collectors. Its allocator can reuse free slots and can release whole empty blocks. A reader finishing a query cannot reclaim the unused slots of a block that still has other live pages. The process retained 32.85–39.50 MiB more RSS at these different completion rates. The sustained measurements establish only part of its composition. [Allocator and drain observations](synchronized-reader-qualification.json)

### Native catalogue memory

Sharing chart and host labels across dimensions and reserving retention promises for the host's configured tiers reduced the 2,048-series query's simultaneous peak by **29.8%**. Each case ran as the first measured request on a separate restored Agent. The two runs of each build agreed within three bytes. The table gives decimal MB and the full generated result size in series.

| Query | Series returned | Reference peak | Native catalogue peak | Change |
|---|---:|---:|---:|---:|
| All series | 2,048 | 11.382 MB | 7.991 MB | −29.8% |
| Top ten | 10 | 11.319 MB | 7.928 MB | −30.0% |
| One selected dimension | 1 | 0.343 MB | 0.343 MB | +256 bytes |
| Broad matcher with no matches | 0 | 0.040 MB | 0.040 MB | 0–3 bytes |

Both the query-owned peak and the simultaneous peak including distinct pinned pages met the 25% all-series target. The fixture has one generated host, 32 charts, 64 dimensions per chart and three configured storage tiers. Sharing labels alone reduced the all-series peak by 22.0%. Reserving three tier records per series saved a further 0.885 MB. A host using five tiers needs all five records. The label saving depends on how many selected dimensions share chart or host labels.

On the 20-host fixture, a 15-minute selector matched one series on one chart per host. Its query-owned peak rose from 257,486 to 262,606 bytes and its combined peak rose from 552,920 to 558,040 bytes (+0.93%). Both builds pinned 299,162 bytes at peak and returned the same 20 series. The increase was 256 bytes per selected series. This population cannot distinguish a per-host cost from a per-chart or per-series cost. With five tiers, two additional 216-byte records per series would bring the projected increase to 13,760 bytes (+2.5% combined and +5.3% query-owned), assuming the same live objects at peak.

The exact selector admitted one chart, visited its 64 dimensions and matched one. The broad-empty case visited all 2,048 dimensions and opened zero readers. Every returned series identity, timestamp and sample value matched the generator. The full selected label fingerprints, physical plans, traversal counts and reader opens matched the reference. These gauge queries have no counter-origin records. Reproduce the four cases individually with the sealed wide-catalogue benchmark. [Catalogue measurements](contexts-metadata-qualification.json) · [Corpus commands](../query-corpus/README.md#native-promql)

For the ordinary short selector, the catalogue and corrected-accounting builds each met the +5% p95 limit. Their four-pair medians were +3.8% and −3.6%, with 1,000 checked requests per launch and zero timeouts. Individual unchanged-build pairs ranged from −8.5% to +10.4%. The eight comparison pairs had a descriptive median of +1.1%. The rounds bracket zero and this protocol cannot resolve a speed change of a few percent.

The initial complete reference run identified 80 failing contracts. The first complete run of the corrected Release binary reported those 80 plus two failures involving paced incremental collection and its native volume query. Both passed on the same executables in isolation. Two further full pairs used the same runner and Release binaries, with four test slots on six cores. All eight PromQL contracts passed in every full run.

| Launch order | Reference evaluated / failed | Corrected evaluated / failed |
|---|---:|---:|
| Corrected first | 280 / 80 | 278 / 81 |
| Reference first | 276 / 82 | 280 / 80 |

In both pairs, a paced fixture failed to settle on the first launch and the second launch reproduced the initial reference's 80 failed IDs. In the reference-first pair, host CPU pressure (`some avg10` in `/proc/pressure/cpu`) was 53.67% at reference startup and 53.74% at corrected-build startup. The reason for the launch-order pattern remains unresolved.

The corrected build's complete 280-contract run closed the corpus comparison gate. On an earlier affected reference and on the affected corrected build, the one-second rate and counter-wrap fixtures stored eight and six records respectively. Each needed one more. Their first counter writes were logged about two seconds after stream negotiation. In the passing verification reference and the passing corrected build, the first writes took about one second and the fixtures stored nine and seven records. The Release binaries omit the future-clock diagnostic. These runs leave the relative frequency on the two builds uncertain. [Corpus results, stored records and executable hashes](contexts-metadata-qualification.json)

### Generated ingestion under query load

Forty fresh restores of the same A0 build answered 3,200 scheduled single-series queries and 3,568 day-range queries correctly. All 800 numbered stream samples reached storage. The two-CPU profile ingested 64 dimensions each second and queried one archived series. The eight-CPU profile ingested 1,280 and queried twenty. With four or eight day queries in flight, each restore recorded the peak of globally referenced main-cache bytes and the process resident high-water. The comparator was a fresh ingestion-only restore with the same feed. All query responses reported zero temporary-backing reads and writes. [Protocol, executable fingerprints and all 40 observations](operating-qualification.json)

The Parent's ingestion-only cache peak ranged from 3.47 to 4.95 MB during startup. The one-second pulse also rose after the minute boundary with ingestion alone. This spread can mask the cache contribution of concurrent queries. On the ordinary binary, 200 cheap queries per launch arrived at fixed 50 ms intervals while day queries ran. The four paired p95 differences had medians of −4.98% on the two-CPU profile and +5.21% on the eight-CPU profile. These comparisons use the same executable on both sides. They do not establish a candidate regression or justify raising the 5% target. [Per-launch memory, overlap and latency](operating-qualification.json)

On an ingestion-only Parent, the first 10 seconds after a minute boundary held 3.45–4.79 MB of referenced main-cache pages. At 50–59 seconds the range was 10.13–10.57 MB. At 70–79 seconds the cache held 10.71 MB. The pulse records the total across ingestion and other users of the cache. The steady-state runs opened 75 seconds after the first minute boundary and required both resident memory and global referenced bytes to vary by at most 3% of their median over the preceding eleven seconds. [Ingestion-only trace and warmed restores](operating-qualification.json)

Each warmed restore measured twelve seconds of ingestion alone, primed the day query and cheap selector, then measured four and eight concurrent day queries in the same process. The two loaded windows began at the same second of successive minutes. Their order alternated across restores. The table gives medians from three admitted restores per profile. The two additional-memory columns subtract the ingestion-only peak for the same process. The last column gives the absolute high-water during the loaded window. All memory values use decimal MB.

| Generated profile | Concurrent day queries | Additional referenced page bytes (MB) | Additional resident memory (MB) | Loaded resident peak (MB) |
|---|---:|---:|---:|---:|
| Two CPUs, one active child | 4 | 0.175 | 17.79 | 120.46 |
| Two CPUs, one active child | 8 | 0.324 | 21.78 | 124.40 |
| Eight CPUs, twenty active children | 4 | 0.948 | 20.93 | 142.70 |
| Eight CPUs, twenty active children | 8 | 0.322 | 24.60 | 145.56 |

On the Parent, the later of the two windows always had the higher referenced-page peak. Comparing the event maximum with the eleven-second median immediately before each loaded window gave increases of 18,208–165,952 bytes across both profiles. The raw increase over the earlier ingestion-only window includes pages retained as the process runs. The idle resident peak varied from 102.62 to 112.29 MB on two CPUs and 117.95 to 124.70 MB on eight. The two-CPU restores also differed in both warmup duration and load order. For build comparisons, match elapsed ingestion time and window order, and report both absolute and incremental peaks. The receipt retains one additional Agent restore whose measurement overlapped a diagnostic build and its replacement in the original order. [Per-window event peaks, resident high-water and query counts](operating-qualification.json)

The six admitted restores verified 2,493 day-range answers, 1,200 cheap answers and 1,641 consecutive numbered stream samples. Their responses reported zero temporary-backing reads or writes. During the final fixed-arrival window, ten numbered samples per restore timed the sender's write to the receiver parsing the timestamp on the same kernel. The nearest-rank p95 is the largest of those ten observations. It ranged from 1.26 to 3.27 ms on two CPUs and 0.88 to 3.00 ms on eight. The idle-window p95s were 0.47–6.48 ms and 0.50–2.32 ms respectively. The pooled fixed-arrival p95 over 30 samples per profile was 1.81 and 1.67 ms. Each sample's first queryable time also includes the collection tick. [Receiver timestamps and storage continuity](operating-qualification.json)

The longer fixed-arrival comparison ran 16 ordinary Release restores of the unchanged reference. Every restore passed the pre-window flatness check. All 16,000 cheap queries and 1,072 day queries returned the expected answers, and all 2,766 consecutive stream samples reached storage. Each 50-second schedule offered 1,000 cheap queries. Latency includes the time from the scheduled arrival until the client receives the complete body.

| Generated profile | Cheap starts during a day query | Per-launch cheap p95 | Four paired changes in p95 | Median paired change |
|---|---:|---:|---|---:|
| Two CPUs | 1,222 / 8,000 | 3.69–5.06 ms | +4.27%, −2.40%, +6.40%, +36.90% | +5.34% |
| Eight CPUs | 7,081 / 8,000 | 3.11–10.74 ms | −0.63%, +2.96%, −54.34%, −7.76% | −4.19% |

The identical two-CPU executable exceeded the 5% regression limit on the registered statistic. Its last pair differed by 36.90% with starting host CPU pressure below 3% on both launches. Their ingestion warmups differed by 13 seconds. On eight CPUs the two pairs begun at 1–2% pressure differed by less than 3%. The later pairs began at 41–49% pressure. Across the five pairs with matching warmup times, the absolute loaded RSS peaks differed by at most 1.30 MB. The reason for the latency spread is unresolved. These runs establish answer and ingestion continuity. [All pairs, launch delay, overlap-only p95s and CPU pressure](operating-qualification.json)

A separate calibration gave the client, stream generator and daemon disjoint physical cores on the same shared host. Every launch used the unchanged executable, the same first-send second, 120 seconds of ingestion and the same 1,000 scheduled cheap queries. Each leg required steady cache and resident memory and at most 3% host CPU pressure immediately before timing. The rig had to keep every admitted same-build pair within ±5%. The first Agent pair measured 3.569 and 3.539 ms at p95 (−0.84%). The first Parent pair measured 3.410 and 2.972 ms (−12.84%), which triggered the registered stop. All 4,000 cheap queries, 268 day queries and 708 consecutive stream samples matched the generator.

At the window start the Agent processes were 138.4 and 178.8 seconds old. Both Parent processes were 178.8 seconds old. On the Parent, CPU pressure was 1.76% and 0.71%, and the client's p95 delay in starting a scheduled request was 0.172 and 0.162 ms. Measuring from actual client start to complete response gave p95s of 3.218 and 2.846 ms. The source of that difference remains unresolved. [Matched conditions, individual results and stopping rule](operating-qualification.json)

The old schedule put 50 of every 1,000 cheap queries on a whole second, when a stream sample was due. On the Agent, a day query was also due at every one of those starts. Across twelve low-pressure launches, those 5% of starts accounted for 157 of the 300 slowest cheap responses on the Agent and 119 of 300 on the Parent. Even away from the whole second, the median time from client start to complete response varied within a launch. In the first matched Parent run it rose from 1.97 ms in the first ten seconds to 2.27 ms in the last ten. These timestamps include the client, daemon and local transport. They establish the timing pattern and leave its cause open. [Per-launch counts, timestamp checks and ten-second medians](operating-qualification.json)

The revised schedule places each cheap or day query at a reproducible offset inside its original arrival interval. Both legs of a pair use the same schedule. Two 200-second pilots on the unchanged Release verified 8,000 cheap answers, 534 day-query answers and all 654 numbered stream samples. Eleven cheap queries were scheduled within one millisecond of a whole second. [Schedule definition, input fingerprints and observed overlaps](operating-qualification.json)

The quiet-runner comparison calls for **24,000 cheap requests per launch**. This was the first registered sample count that gave an estimated standard error below 1% of the observed p95 on both profiles. Resampling individual requests and blocks of 1, 5 and 10 seconds gave a maximum estimate of 0.87% on the Agent and 0.76% on the Parent. At 16,000 requests the Agent estimate still reached 1.04%. These estimates describe variation within the two pilot traces. The unchanged-build check on reserved hardware measures variation between launches. [Precision estimates for all twelve sample counts](operating-qualification.json)

Allow eight hours on a Linux runner with 16 reserved physical cores and their SMT siblings free of other workloads. Four cores drive HTTP, four drive ingestion, and the Parent uses the remaining eight. The Agent uses two of those eight. Four unchanged-build pairs per profile take 5 h 52 min of measurements and ingestion warmup. The estimate allows time for fresh restores and keeps the windows inside each hour. Every admitted pair must agree within ±5% before this rig can score a build. [Frozen schedules and admission rules](operating-qualification.json)

The stopped stores retained the main-cache charts for those resource windows. Reading them back reproduced all 1,641 originally sampled referenced-byte values across the six admitted restores. Every second of the 24 measured windows had a value for aggressive eviction pressure, severe eviction pressure and critical flushes. All three rates were zero throughout the 288 seconds. This workload can reveal the onset of severe cache pressure. Behaviour with an already pressured cache remains unmeasured. [Pressure by restore and window](operating-qualification.json)

Eight fresh restores separately calibrated cold datafile reads for the seven-day fine average on interleaved storage. The readiness probes loaded seven extents each time. The harness verified direct I/O on all 21 tier-0 file descriptors before and after each request on ext4. Every request returned 6,740 expected values and inserted 11,385 extents. Linux attributed 3,404,206,080–3,404,214,272 bytes of storage reads to the process, a spread of 8,192 bytes. HTTP durations ranged from 16.95 to 20.16 seconds. The cache settings were stock, and the reference used a 300-second deadline to measure completed work. This controls cold reads from the daemon's datafiles on this setup. Device caches, journal metadata and other work on the host can affect elapsed time. The first successful request lacks host CPU pressure readings. [Cold input, all four pairs and process I/O](operating-qualification.json)

### Storage layout and extent cache

On the same cold ext4 workload, the original reader incurred 3.404–3.405 GB of process-attributed storage reads per request. The private synchronized reader incurred 196.45–196.46 MB, **94.23% fewer bytes** by the median of four alternating pairs. Each launch began with seven cached extent insertions and used direct I/O on all 21 open tier-0 datafiles. The weekly query added 11,385 extent insertions on the original reader and 657 on the synchronized reader. All 53,920 returned values matched the generator. Host CPU pressure ranged from 57.50% to 63.42% at the recorded endpoints, so the timings here are diagnostic. [Paired bytes and query work](synchronized-reader-qualification.json)

Writing history one series at a time grouped its pages in the same extent. A prototype that prepared the next such page in PGC reduced extent loads from 11,855 to 5,982 on that population. Collecting 120 metrics at every timestamp reduced the gain to 11,856 versus 10,778 with the same selected series and values. A six-hour control with 128 dimensions had 2,816 consecutive same-series runs of one page each. The shipping reader keeps demand loading. Reproduce both seven-day populations with the [corpus layout option](../query-corpus/README.md#native-promql).

Both layout trials used the 64-bit DBengine defaults of 32 MiB for the page cache and zero *additional* MiB for the compressed-extent cache. DBengine allocates part of the page-cache budget to extents and adjusts the target with use. On the interleaved seven-day average, both readers accessed 657 distinct datafile locations. The original internal-check runs measured 6.20 GB of compressed input for the reference and 3.46 GB for the forward reader. The cache-size controls below used separate Release runs. Datafile reads fell from 11,385 to 10,728, or 3.40 GB to 3.21 GB. On the original series-at-a-time history, 11,867 selected pages belonged to 127 extents. Its corresponding reads fell from 221 to 117, or 66.0 MB to 34.9 MB.

The same Release binaries queried the same sealed history on two storage setups. Each diagnostic and ordinary HTTP request returned all 6,740 expected values. All 20 tier-0 datafile descriptors had `O_DIRECT` on both setups. At the stock setting the forward reader requested 3.21 GB from datafiles on each. Linux charged it 194.13 MB of storage reads on Btrfs with zstd compression on an NVMe RAID5 array, and 3.21 GB on ext4 on a single NVMe logical volume. Both the filesystem and the backing device change between these observations. [Linux process I/O accounting](https://docs.kernel.org/filesystems/proc.html#proc-pid-io-display-the-io-accounting-fields)

| Storage setup and reader | Datafile calls, stock → +256 MiB extent cache | Agent storage reads, stock → +256 MiB | Compressed input processed | One ordinary HTTP observation per setting |
|---|---:|---:|---:|---:|
| Btrfs RAID5, reference | 11,385 → 650 | 194.13 → 194.13 MB | 6.19 → 6.18 GB | 15.12 → 9.30 s |
| Btrfs RAID5, forward | 10,728 → 650 | 194.13 → 194.13 MB | 3.46 → 3.46 GB | 8.88 → 4.47 s |
| ext4 LVM, reference | 11,385 → 650 | 3.40 GB → 194.36 MB | 6.19 → 6.18 GB | 16.15 → 9.54 s |
| ext4 LVM, forward | 10,728 → 650 | 3.21 GB → 194.37 MB | 3.46 → 3.46 GB | 9.65 → 4.61 s |

At stock settings on ext4, the process-attributed read counts were 3,404,214,272 bytes on the original reader and 3,207,761,920 on the forward reader, 5.77% less. This single comparison provides context for the proposed +1% cold-read allowance. Its scoring protocol uses four fresh reference/candidate pairs.

Each timing above comes from one request with a 300-second deadline. On Btrfs, four alternating build pairs on the same interleaved history with the stock cache and a 25-second deadline measured a median speedup of 1.374×. A 2× claim at +256 MiB would require a paired comparison at that setting.

Device counters covered the whole device during separate ordinary HTTP requests. The Btrfs array recorded 194–196 MB in each run. For the ext4 forward reader the logical volume and its backing NVMe both recorded 3.22 GB with the stock setting and 202.24 MB with the larger cache. For the ext4 reference the corresponding totals were 3.41 GB and 740.58 MB. These totals include other users of the device. [Linux block device counters](https://docs.kernel.org/admin-guide/iostats.html)

Both builds had loaded seven extents during readiness. After the forward query completed, the shared extent cache held 9.77 MB at the stock setting and 194.52 MB at the larger setting on both setups, an additional 184.75 MB. The cache reported zero bytes referenced at both endpoints. The reader processed the same 3.46 GB of compressed input at either setting. Each of the 657 extents contained pages from several selected series, averaging 18.1 selected pages per extent. A forward scan needing just one page in each extent has no cross-series reread to eliminate. The four-pair speed target uses the stock settings. [Detailed counters and memory observations](forward-range-qualification.json)

On the stock interleaved seven-day average, three cold fine-tier requests spent 81.3–84.0% of HTTP wall time waiting for page loads. The median request took 11.18 s. Across the three runs the median time from page submission until its worker finished was 9.23 s, including 4.07 s in datafile reads, 1.18 s in checksums and 0.44 s in the decompression call. Those three worker times sit inside the wait. Each request expanded 11,856 extents, including repeats, and acquired the same 12,132,020 positions once. [Query-thread and worker timings](forward-range-qualification.json)

A descriptor replay capped held pages at 32 KiB and varied the number of series advanced together. At group widths 1, 4 and 8 it modeled 10,728, 3,560 and 2,243 expansions on interleaved storage. Even width one retains useful successors from the current extent. The current reader performed 11,856 expansions in the timing study. The same replay needed 1,214 at all three widths on series-at-a-time storage. The current reader, cursor, page descriptor and average fold state together occupy about 1,712 bytes per active series on this build before scheduling metadata and pins. Keeping that state across 2,048 series would add about 3.5 MB of state. The synchronized-reader trial above measures the actual extent expansions, extra lookups and combined request memory at both 20 and 2,048 metrics. [Both layouts, group widths and measured structure sizes](forward-range-qualification.json)

For the user-visible range request on interleaved storage, four alternating fresh-restore pairs compared the original fine result with the complete current automatic minute result. The median times were 15.62 s and 0.96 s, with paired speedups of 11.12–18.84× and a median of 16.74×. Both sets of answers matched their generated streams. This comparison includes changing the reader and the resolution. The original fixed-fine speed gate remains open. [Executables and per-pair observations](forward-range-qualification.json)

To reproduce the larger setting, point `QUERY_CORPUS_NETDATA` at a private launcher that runs the same Agent binary and appends `-W set db 'dbengine extent cache size' 256MiB` to the corpus arguments. Set `TMPDIR` to a private directory on the filesystem being measured. Use `-promql.interleaved` and the same `-promql.history-from` database for each first request. [Stored-history benchmark commands](../query-corpus/README.md#native-promql)

The stored-tier audit compared native forced sums against the fine PromQL answer on 12,520 dense counter rates. The minute tier read about 60× fewer storage points. The census found 2.13× fewer distinct counter pages at 24 hours and 2.16× fewer at seven days. At small magnitudes the tiers round at different stages. One submitted rate of `0.00000004` became zero in fine storage and remained positive in the minute rollup. The automatic tier planner still needs a correctness rule and its own ordinary-HTTP qualification. Reproduce both controls with the [generated tier audit](../query-corpus/README.md#native-promql).

### Can the minute records certify the fine answer?

The generated 24-hour count used two children, a five-minute window and 289 evaluation times per child. The generator, ordinary fine-tier PromQL and forced minute-tier database counts agreed on all 578 answers, including counts of 75, 150, 225 and 300. Both tiers retained the entire measured interval. The general evaluator recorded 1,230,358 fine storage points for 173,400 distinct one-second slots on Release. The ratio of 7.10 measures repeated visits. A future forward implementation of `count_over_time` needs its own comparison to establish its elapsed-time benefit.

| Generated input | Ordinary fine PromQL on the two series | Evidence in the minute records |
|---|---|---|
| Collection restarted 20 seconds into a minute | Five-minute counts of 280 and 270 | Both counts were 260. The affected minute had a known count of 20 and the gap flag. |
| One sample used the previous timestamp, leaving the following second empty | Five-minute counts of 300 and 299 | Both counts were 300. The affected minute had a nominal count of 60 and clear gap and reset flags. |
| Two different sequences of small, positive increments | Rates of approximately 5.0 × 10⁻⁸ and 7.5 × 10⁻⁸ | All 29 corresponding persisted minute payloads were byte-identical, including the sum, extrema, counts and flags. The page anchors also agreed with the same minute-level counter history. |

The restart and repeated-timestamp cases produced identical minute payloads across the paired histories, including the affected records. On the repeated-timestamp case the fine rates also differed, about 9.0300 and 9.0067, even though every submitted increment was a positive integer. Both fractional generators submitted a mean increment of 14 × 2⁻²⁸ per second, about 5.2154 × 10⁻⁸. Their fine rates were 4.13% below and 43.80% above the submitted mean because each increment had already been rounded in fine storage. Alignment, full retention and the existing count flags therefore cannot certify exact fine counts or rates from these records alone.

For a partially collected, numeric counter minute, Netdata advances the reconstructed counter by the mean of the stored increments times the whole minute. In the restart fixture, the minute record held 20 increments totalling 189 and contributed 567. The two five-minute rates were 8.4533 and 8.1800 on fine data and 9.1333 on minute data, increases of 8.04% and 11.65%. The following undisturbed window returned 8.91 on both series at both resolutions. All twelve rates matched independent reconstruction. [Counter fold](../../src/libnetdata/storage-point.h) · [Qualification results](forward-range-qualification.json)

The sealed Release store contained 172 distinct fine pages and 84 minute pages for the day-count query. Only 144 of the 578 five-minute windows contained all 300 samples. On this page layout, reading just those windows from the minute tier would still touch all 172 fine pages for the other windows and add 83 minute pages. Accounting for the deliberately empty slots as well would make more windows eligible if the writer could attest to their contents. These figures come from the stored page ranges. Automatic coverage and avoided reads must be measured through ordinary PromQL. [Qualification results](forward-range-qualification.json)

### Automatic tier selection on the same stored data

The full leaf check traced 240 selector-site/series spans across 12 generated cases. Automatic planning selected minute data for 140 spans while their fine data was available. The other 100 used fine data. Every automatic response matched the full ordered response on its selected tier. The generator independently checked all 61,080 timestamps and values across the automatic cases, with a maximum difference of one binary64 unit in the last place.

| History / step | Series on minute data out of 20, selector / rate / average | Page encounters avoided, selector / rate / average |
|---|---:|---:|
| 15 min / 30 s | 0 / 0 / 0 | 0 / 0 / 0 |
| 6 h / 60 s | 20 / 0 / 0 | 313 / 0 / 0 |
| 24 h / 300 s | 20 / 20 / 20 | 1,249 / 912 / 1,248 |
| 7 d / 1,800 s | 20 / 20 / 20 | 5,636 / 6,374 / 8,788 |

On all promoted spans the query read zero fine points. All 120 preselected day/week spans used minute data. Among the 100 declines, 60 had a 30-second step and 40 had a 61-second function window. No numerical coverage floor was fixed before this trial. None of these four grids requests hourly resolution. The separate 180-day case exercises that tier. With the current five-sample rule and a function window of step plus one second, minute data becomes eligible at a five-minute step and hourly data at a five-hour step. On a 180-day graph that is 864 intervals or fewer for hourly function data. Plain selectors can use hourly data from a one-hour step when the explicit lookback permits an hour or the trial applies its implicit record-age rule.

The weekly rate read 202,240 input points against 12,132,040 on fine storage. The weekly average read 202,220 against 12,132,020. The 31 requests in this check shared one restored process and qualify work and answers. The paired timing experiments below use independent restores. [Work per leaf, grid and resolution](forward-range-qualification.json)

The qualification build ran ordinary range requests on the intact 20-series generated store. Its automatic minute results matched the forced-minute responses, including labels, times, values and annotations. All four cases also ran against forced base data on the same executable. Dense minute counter rates matched the generated minute arithmetic bit for bit. Minute averages differed from the independently calculated means by at most one binary64 unit in the last place.

| Query | Stored points, forced base → automatic | Page encounters, forced base → automatic | Median paired speedup | Combined peak bytes, forced base → automatic |
|---|---:|---:|---:|---:|
| One-day rate | 1,734,040 → 28,940 | 1,718 → 806 | 4.65× | 762,036 → 323,511 |
| One-day average | 1,734,020 → 28,920 | 1,711 → 463 | 4.27× | 761,619 → 337,933 |
| Seven-day rate | 12,132,040 → 202,240 | 11,892 → 5,518 | 6.03× | 762,155 → 336,212 |
| Seven-day average | 12,132,020 → 202,220 | 11,867 → 3,079 | 5.43× | 761,938 → 337,936 |

Each speedup is the median of four fine/automatic timing ratios. Each request was the first measured PromQL request on its own restore with both tiers present. Memory runs used separate first-request restores and measured the simultaneous peak of query-owned and distinct query-pinned page bytes. These observations describe this generated series-at-a-time layout at one request in flight. A Parent's page density and locality determine how much of the point reduction becomes an I/O or time saving. [Timing pairs and work counters](forward-range-qualification.json)

The planner also checks the cadence recorded in each overlapping page descriptor. On a chart that switched from minute to per-second collection, relying on its latest interval returned 51 of 601 historical averages and 36 of 91 across the change. The descriptor check restored all 601 and 91, and the recent period still returned all 89 from minute records. Changing collection to ten seconds exercised the reverse direction. The same positive descriptor interval qualifies a page with one record. A zero or different interval sends the series to its ordinary retention plan. Selection reads page indexes without loading extents. After a restart, an untyped single-record page can inherit the metric's last known interval. At a collection change its original bucket width can therefore be unknown even though its timestamp and value match a forced read. A counter handoff also checks that the finer descriptors share the boundary grid and cover its endpoint. On a restarted gauge with three minute records followed by a one-record page, the previous origin check read 661 fine positions for four timestamps. The descriptor check delivered the same timestamps from 11 minute positions. A first-ever one-record gauge with an unknown interval still used fine data. If that zero remains in the index after collection resumes, ranges covering the page still use ordinary retention even when the series now has a known cadence. Its frequency on live systems is unmeasured.

Repeating the four timing pairs per case with that check enabled gave 6.11× and 4.68× for the day rate and average, and 2.62× and 5.48× for the week rate and average. The work counts matched the table. The seven-day combined peaks were 336,212 and 337,936 bytes against 762,155 and 761,938 bytes on the fine tier.

The seven-day rate speedup changed from 6.03× to 2.62× between those experiments. To isolate the effect, four pairs alternated the original checked executable with a rebuild of the initial source, each reading the same 202,240 minute records. Median first-request times were 1.34 s with the check and 1.36 s on the initial source. Two additional instrumented requests spent 0.812 and 0.826 ms freezing all 20 series, including the descriptor checks. The earlier latency difference did not recur and its cause is unresolved. [Build fingerprints and individual measurements](forward-range-qualification.json)

On a separate 180-day history, a six-hour counter rate returned all 200 graph points at both resolutions. Automatic selection used 4,326 hourly positions on 99 pages. Forced minute input used 259,558 positions on 700 pages. Four paired first requests gave a median 9.36× speedup. With one series the combined peak changed only from 183,242 to 180,829 bytes. A five-minute rate needed the minute tier. For a plain gauge, forcing hourly data with the default five-minute lookback produced only 17 points. An explicit one-hour lookback allowed automatic hourly selection and returned 199, matching the minute graph's presence including a real gap. [Input fingerprints, timing pairs and footprints](forward-range-qualification.json)

In the implicit-lookback trial, a plain selector could use one hour of age for a sample read from the promoted hourly span. On the same 180-day history this returned 199 of 200 values. The missing evaluation was in a generated gap. The conservative automatic rule returned 199 from minute data. Stored point visits fell from 1,000 to 200, page encounters from 202 to 63, and the combined peak from 182,801 to 181,006 bytes. In four alternating first-request pairs the median speedup was 3.85× (individual ratios 3.03–6.40×). Both policies held at most two distinct pages at a time. In a two-child query, the latest fine sample was present two minutes after collection and absent after fourteen minutes for both the finer tail and the child with only fine data. The selector, its source timestamp and the grouped result all agreed. [Generated corpus and reproduction](../query-corpus/README.md#native-promql)

When only rollup data remained, three generated children contributed 112, 1,002 and 10,002 at the same evaluation. Extending the lookback only on a promoted tier returned a sum of 112. Using each stored page's interval recovered all three. At a later evaluation a child had changed its collection cadence. Using the latest registered interval yielded 1,117, while the stored records gave 11,119. The selector, `timestamp()` and `sum()` returned their expected answers on both the full grid and a query cropped to the single evaluation. An explicit positive lookback still governed each sample's age. [Generated cases](../query-corpus/README.md#native-promql)

On one series with stable hourly history, both policies returned 8,636 values over 180 days from 4,321 stored positions on 63 pages. Combined peak memory was 180,645 bytes using the registry and 180,867 bytes using the page intervals. The median whole-request time ratio across four alternating pairs was 1.27× (1.01–1.86×). The four-hour control, which inspected two descriptors, ranged from 0.59× to 1.49×. The two slowest six-month page-interval requests ran first in their pairs. Timed separately on four fresh restores, the index survey took 64–121 μs to inspect 64 cached descriptors. That accounts for a fraction of the observed wall-time differences, whose cause is unresolved. [First-request pairs and survey timings](forward-range-qualification.json)

A series born after the first evaluation needed no earlier lookup. Across a 22½-day gap, finding the preceding record touched 24 journals and two page descriptors. The first call took 244 μs and the next three took 34–35 μs. Initially the reader checked all 24 files' health in each of 13 time slices (312 checks). Checking the union of the slices reduced that to 24. For on-disk history, each selected series needs a directory lookup in each journal covering the surveyed interval. The cadence check already does this for a promoted series. The age survey extends that cost to series using ordinary rollup spans. An in-range read visits those journals anyway. Searching earlier history can open additional journals and verify their entire extent and metric directories. Those directories held only 1,356 bytes across this fixture. A damaged journal in the earlier search failed a query whose requested range excluded it. Previously certified spans skip this extra survey and can still miss a wider record immediately before their checked history. [Sparse-history and damage controls](forward-range-qualification.json)

The ordinary Release evaluated all 280 contracts on both full runs. The first run also reported `L1/reset-after-gap`, with three steady rows in a paced collection fixture that requires four. That case passed in isolation on both the reference and candidate. The scheduled full repetition reproduced the reference's 80 known broken identifiers exactly. The eight PromQL contracts passed on both runs. [Work, timing pairs and validation](forward-range-qualification.json)

A continuously increasing counter on rotated storage exposed a lost increment where five-second history took over from fifteen-second history. The old reader added 100 of the 200 units collected over ten seconds. The corrected reader matched the submitted volume and the independently projected 90-second increases at both retention boundaries under ordinary and automatic reads. Separate generated cases cover a complete, partial, empty and missing boundary record and a change of fine cadence. A range ending before the crossing record can still use the retained fine samples. [Corpus commands and expected behavior](../query-corpus/README.md#native-promql)

The implemented rule admits 102 of 136 dashboard expressions at a day-scale grid. Applying their actual range/instant flags leaves 88 range expressions. Of the 24 frozen long-range requests, 2 of 8 at six hours, 5 of 8 at one day, and 5 of 8 at seven days pass the syntax and resolution checks. All 336 requests outside those cohorts use instant evaluation or a step too short for minute data. The planner also checks each matched series' source type, cadence and retention. A plain gauge in an expression with a counter rate keeps its ordinary retention plan. A query containing both a rate and a gauge average does likewise. These counts measure potential coverage.

### What changes at minute resolution?

The same Release Agent served ordinary PromQL against two private copies of each generated history. One copy held all tiers. The other held the same catalogue and higher-tier files, with an empty fine tier. Every request reported positive storage work only on its intended tier. This exercises the existing retention fallback. Selecting a minute tier while fine data exists would require a planner policy.

All 208 range requests in the frozen roster started and ended on their step grid. At one such boundary, a private Agent had received the final fine sample on 60 continuously collected counters, and none had published the corresponding minute record. With one further sample per second, 26 records were available after 15 seconds, 46 after 30 seconds, and all 60 after 61 seconds. A forced minute read verified each published sum. Under the earlier proposal to fall back to fine data for each pending record, uniformly spaced refreshes would give 6.8% fallback at a five-minute step and 1.13% at a thirty-minute step, including all 60 series at the boundary. The automatic trial serves counter windows from the published minute records during this normal delay. An eligible plain selector can read the latest finer sample. [Frozen grid](grafana/measure.py) · [Publication measurements](forward-range-qualification.json)

The direct-query table covers a bare `rate` or `avg_over_time` over a selector. Of the 136 frozen dashboard targets, 32 contain `rate` and one contains `avg_over_time`. All 33 wrap the function in a larger expression. A planner limited to these two direct query shapes would select minute data for zero of the 136 complete targets while fine history is available. [Frozen dashboard workload](grafana/workload-catalogue.json)

The evaluation times and steps were on minute boundaries. The submitted windows were 301 and 1,801 seconds. At one-second resolution they contain 301 and 1,801 gauge samples. At minute resolution they contain six and 31 timestamped means. The provider divides each stored gauge sum by its stored count. PromQL then gives each resulting minute sample equal weight, including the earliest one. A retention count on a legacy gauge page cannot establish the exact number of surviving fine samples. Counters use the minute records to reconstruct levels before the ordinary `rate` kernel evaluates the endpoints. [Provider and retention semantics](../../src/web/api/promql/README.md#retained-data-behavior)

| Query over 20 generated series | Different values / compared | Median relative difference | 95th percentile | Maximum |
|---|---:|---:|---:|---:|
| 24-hour rate | 5,356 / 5,780 | 0.000000625% | 0.00000156% | 0.00000250% |
| 24-hour average | 5,780 / 5,780 | 0.0141% | 0.0408% | 0.0756% |
| Seven-day rate | 6,535 / 6,740 | 0.000000235% | 0.000000678% | 0.00000125% |
| Seven-day average | 6,740 / 6,740 | 0.00256% | 0.00734% | 0.0161% |

All dense outputs kept their labels, timestamps, presence and zero status. Each fine result matched the generator bit for bit. The minute counter rates matched the independently calculated rounded bucket sums. The minute averages agreed within one binary64 unit in the last place with the generator's mean of rounded minute records. The generated gauge was near 2.1 million units. Its largest 24-hour average difference was 1,609 units. These errors describe this dense positive population.

For a one-second gauge that jumps from 0 to 1 at the first fine sample in the window, the fine average is 1 on both grids. The earliest minute also includes 59 zeros, so the minute averages are 301/360 and 1,801/1,860. Those differences are 16.39% and 3.17% of the jump on the day and week grids respectively.

The small-increment control exposes a different outcome. At two timestamps the fine result was zero and the minute result was approximately `4.00000014e-8`. Ordinary range PromQL returned no series for `rate(x) > 0` on the fine copy and one series with both timestamps on the minute copy. A caller applying the same threshold to the returned rates sees the same difference. [Detailed qualification and reproduction inputs](forward-range-qualification.json)

| Generated layout and case | Median seconds, fine / minute | Median paired speedup | Pages encountered, fine / minute | Combined peak bytes, fine / minute |
|---|---:|---:|---:|---:|
| Series at a time, 24-hour rate | 0.539 / 0.174 | 3.05× | 1,718 / 806 | 761,726 / 323,479 |
| Series at a time, 24-hour average | 0.547 / 0.115 | 4.16× | 1,711 / 463 | 761,481 / 337,901 |
| Series at a time, seven-day rate | 4.601 / 0.934 | 4.93× | 11,892 / 5,518 | 762,017 / 336,180 |
| Series at a time, seven-day average | 3.733 / 0.978 | 3.92× | 11,867 / 3,079 | 761,800 / 337,904 |
| Interleaved collection, seven-day rate | 11.166 / 1.593 | 6.59× | 11,890 / 5,447 | 762,152 / 325,110 |
| Interleaved collection, seven-day average | 10.772 / 0.909 | 12.27× | 11,868 / 3,056 | 762,195 / 325,032 |

Each case used four alternating fine/minute pairs, with one timed HTTP query per fresh private restore on ext4 at stock cache settings. Both layouts returned identical answers at a given resolution. The interleaved workload selected 20 of 120 series. The combined peak comes from a separate observed request and includes query-owned memory and distinct query-pinned page bytes. Operating-system cache and host load were uncontrolled. The fixed-fine seven-day average performance target remains open. [Generated corpus reproduction](../query-corpus/README.md#native-promql)

### How much can a complete dashboard expression save?

Three dashboard expressions have one rate selector and the qualified step and window in both the 24-hour and seven-day cohorts. They sum network bandwidth, group database transaction rates, and group service CPU rates and divide by 100. This accounts for six of the 360 frozen requests. The service CPU target timed out on both grids in the later historical capture. On these grids, allowing multiple rate selectors would add no frozen request. [Frozen request manifest](grafana/baseline.py)

The unchanged Agent evaluated all three expressions on 20 generated counters, with both the fine and minute results checked against independent arithmetic. The service-shaped weekly query took a median of 25.51 seconds on fine input and 3.89 seconds on minute input. Its four paired speedups ranged from 4.21× to 9.62×, with a median of **7.02×**. Host CPU pressure (`some avg10`) was 42.6–51.0% in these pairs and 1.03–22.83% in the direct-query runs above. Compare times within each paired experiment. Two separate memory observations measured **848,104 and 359,732 bytes**, a 57.6% reduction in the combined peak. These measurements use the series-at-a-time layout and existing retention fallback. They price the complete expression on generated data. Production selection with both tiers retained still needs qualification. [Per-pair durations, storage work and oracle results](forward-range-qualification.json)

All three expressions used the existing generic evaluator. It visited 18,509,363 fine points per daily query and 57,058,742 per weekly query, or 10.7 and 4.7 visits per distinct required fine position. These counts measure repeated work. Its share of wall time is unknown. At minute resolution, the weekly query visited 1,376,603 points. Page encounters fell from 55,863 to 36,891. This counter includes repeated visits to a page. The generated values, labels, timestamps and annotations matched the oracle for the chosen resolution on both grids.

The runners use private directories under the repository's ignored `.tmp/` and preserve storage files, process
identities and logs. They install nothing and change no existing service. Use an existing Agent with DBengine,
PromQL and `NETDATA_INTERNAL_CHECKS` explicitly enabled. Debug is useful for correctness checks; performance
measurements require an optimized Release build. The HTTP runners also use a private runtime directory and
command pipe, filter inherited `NETDATA_*` settings, and retire only their verified instance through `/exit`.

| Runner | Exercised path |
|---|---|
| `storage.py --binary BUILD/netdata` | Five-tier storage, native provider/API/dispatcher and controlled delivery |
| `storage.py --binary BUILD/netdata --rtc-peers` | The same checks plus actual loopback WebRTC peers |
| `live.py --binary BUILD/netdata` | Ordinary HTTP server over real collected DBengine data |
| `performance.py --binary BUILD/netdata` | Fixed warm HTTP/DBengine latency, two-client completion and Linux process memory |
| `backing.py` | Native backing I/O with sparse offsets above 2 GiB |
| `checkpoints.py` | Exact bounded checkpoint ownership, shared backing and controlled I/O failures |

The storage restart cases include ordinary one-sample pages whose sampling interval was not stored. They
check metric-interval and profile-default fallback across all five tiers, an already-cached unknown interval,
and tier0 journal-v2 reads after catalogue eviction. The sample value and endpoint must remain unchanged.
Descriptor checks also distinguish inferred ordinary intervals from the recorded intervals in counter pages.

The separate `journal-order` phase creates two persisted journals in fresh storage, with relative time ranges
`[200,250]` and `[100,300]`. Both ordinary and checked journal lookup must find the second journal for time100,
and the demand reader must decode its stored value after main/open-cache eviction. The journal index orders
end times, so a future-only journal cannot prove that all later journals are also outside the query.
This phase runs for both codecs in the canonical storage runner and preserves its files and logs.

The isolated correction is qualified in [journal-order-qualification.json](journal-order-qualification.json).
The unchanged finder fails all three checks for both codecs; the corrected normal and internal-check builds
pass all eight storage phases each, and the internal-check build passes 142 HTTP checks. The production change
adds no reader state or history buffers. Normal executable text grows by 2,220 bytes (about 0.006%); data/BSS are
unchanged. Correct lookup may scan more journals than the incorrect early exit. This is a missing-data fix,
not a throughput claim; the separate checksum-reuse experiment is not included.

Both storage codecs run by default; `--codecs array` or `--codecs gorilla` selects one. Actual peer qualification
also requires the pinned libdatachannel build. Each runner requires its exact closed case roster, rejects duplicate
or missing cases and nonzero errors, and binds the source cohort and executable. Fixture timeouts enable no product
query cap.

## Optimized live API measurements

The Linux measurement runner reuses `live.py` startup, instance identity, all 29 HTTP checks, 12 host-readiness
checks and graceful shutdown for each codec. Its fixed panel covers scalar, fleet gauge, local counter rate,
fleet average and six-group histogram expressions. Separate plain/gzip 100,000-point `vector(1)` controls
exercise evaluation and delivery with zero DBengine samples. Every measured result is checked completely.

Use the Release options from the [installation guide](GETTING_STARTED.md#build-and-install-a-private-agent),
plus explicit internal checks in both compiler flags. A build-only invocation is:

```bash
cmake -S . -B .tmp/promql-live-release -G Ninja \
  -DCMAKE_BUILD_TYPE=Release -DDEFAULT_FEATURE_STATE=Off \
  -DENABLE_PLUGIN_SCRIPTS=Off -DENABLE_DASHBOARD=Off \
  -DENABLE_DBENGINE=On -DENABLE_PROMQL=On -DENABLE_BUNDLED_PROTOBUF=Off \
  -DCMAKE_C_FLAGS=-DNETDATA_INTERNAL_CHECKS=1 \
  -DCMAKE_CXX_FLAGS=-DNETDATA_INTERNAL_CHECKS=1
cmake --build .tmp/promql-live-release --parallel 2 --target netdata
python3 tests/promql-integration/performance.py --binary .tmp/promql-live-release/netdata
```

Each query gets one warmup, seven serial samples and four two-client batches. The receipt retains all timings,
headers, byte counts, complete compressed response artifacts, existing `stats=all` fields and owned-process
RSS/lifetime high-water readings. Request duration starts before connecting and ends after reading the final
wire bytes; client gzip decoding, JSON checks and evidence compression are excluded. Batch spans and overlaps
come from those same wire timestamps. Client overlap does not prove simultaneous Rust evaluation.
The six server timing fields are captured before final output commit, so they omit its completed JSON assembly
and compression. Use wire duration for the complete client-visible request.

This is a small warm integration baseline: two hosts, one gauge and one incremental counter each, fixed-clock
collection, one storage tier and 16 MiB page/extent caches. It is not a cold-disk or high-cardinality throughput
measurement. Internal checks remain enabled in the optimized binary. HTTP sample statistics are logical counts,
not fetched pages or allocation bytes. RSS covers the whole Agent; its high-water also includes startup and the
earlier HTTP qualification. It excludes kernel file-cache memory and temporary-file size. These observations do
not isolate Rust memory or establish IoT/large-parent sizing.

The [recorded Release baseline](live-release-qualification.json) retains the earlier binary and results. The
[direct set qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/instant-set-qualification.json)
binds its Rust engine and containing Release build, with 82 HTTP/readiness checks and
224 complete measured responses. Its histogram-replay measurements are retained below; the later C output
measurements follow under [output record reading](#output-record-reading). Seven-sample median wire times were:

| Query | Raw before → current (ms) | Gorilla before → current (ms) |
|---|---:|---:|
| Scalar | 0.352 → 0.341 | 0.341 → 0.351 |
| Fleet gauge | 0.992 → 0.657 | 0.851 → 0.783 |
| Local counter rate | 1.127 → 0.785 | 0.846 → 0.666 |
| Fleet average | 1.517 → 0.805 | 0.994 → 0.817 |
| Six-group histogram | 2434.536 → 18.388 | 2344.758 → 19.054 |
| 100,000-point delivery, plain | 235.925 → 237.216 | 226.310 → 234.433 |
| 100,000-point delivery, gzip | 261.891 → 247.216 | 240.830 → 247.050 |

The histogram expression improves about 123–132 times in this fixture. A matched generic-engine panel independently
removes the repeated discovery: the identical expression over two stored points fetches 99,952→390 entries.
Its simplified labels/history differ from the live provider, so the two panels do not measure a C/provider cost
ratio. Generic tracked workspace rises 336 bytes for this expression; some tiny controls use additional metadata
and have slower medians. Whole-Agent RSS remains a separate observation. The expression still accounts 12 logical
inputs; its live sample-unit peak changes 7→5, which is not a RAM-byte measurement.

The live before/current cohorts ran at different times on a shared host. Do not attribute every control's timing
change to this set optimization or infer maximum throughput. All serial outliers, two-client spans and whole-process
readings remain retained. The earlier baseline also preserves the caller's corrected `data.stats` parsing failure.
Both Agents in that cohort exit normally; shutdown response reads time out while native cleanup finishes.
That cohort changed private Rust replay behavior; storage, provider, API and resource-limit contracts remain.

## Output record reading

Final C response assembly reuses its existing 8 KiB workspace when one series has a single sample kind.
Those point records are physically consecutive. Multiple-series and mixed float/histogram results retain
exact-sized reads. Reader metadata is local to one chain, so sorting, labels and annotations can reuse the same
scratch buffer. Large points consume the cached prefix before refilling. This adds no heap buffer or retained
per-series field; generic body/backing and transport behavior are unchanged.

[Output record qualification](output-record-qualification.json) retains the original, rejected prototype and final
source/binary identities. The original 100,000-point chain makes 199,680 file reads; the final reader makes 390,
with the same 3,194,878 bytes read. Seven alternating measured pairs after one warmup pair give median isolated
assembly times of 118.474 → 4.181 ms. The probe uses controlled allocation/polling; it does not measure actual
Agent accounting or end-to-end latency. The first prototype over-read sparse, bursty and large histogram records;
the final ownership guard and partial-window consumption pass the corresponding byte bounds.

The following retained measurements cover output record reading. Its live API panel used the same Rust archive in both optimized Agents. Both codecs
pass all 82 HTTP/readiness checks and 224 complete measured responses, with normal zero exits. Seven-sample
median wire times from the two cohorts are:

| Query | Raw before → current (ms) | Gorilla before → current (ms) |
|---|---:|---:|
| Scalar | 0.341 → 0.348 | 0.351 → 0.350 |
| Fleet gauge | 0.657 → 0.796 | 0.783 → 0.822 |
| Local counter rate | 0.785 → 0.909 | 0.666 → 0.823 |
| Fleet average | 0.805 → 1.053 | 0.817 → 0.829 |
| Six-group histogram | 18.388 → 17.762 | 19.054 → 18.102 |
| 100,000-point delivery, plain | 237.216 → 118.003 | 234.433 → 117.476 |
| 100,000-point delivery, gzip | 247.216 → 134.889 | 247.050 → 128.644 |

Plain delivery improves about 50%; gzip improves about 45–48% in this fixture. Live cohorts ran at different
times on a shared host; small-control changes cannot all be attributed to this reader. Seven of the 16 paired
normal probe controls have slower medians: the largest relative increase is 11.1% (180 → 200 ns), and the largest
absolute increase is about 6 µs for mixed chains. Probe executable text grows 480 bytes. The measured containing
Agent adds 2,052 text bytes and 32 data bytes. All costs and raw samples remain in the report; these results do not
establish saturation throughput, cold-disk or high-cardinality scaling.

Both actual Agent builds also pass 672 storage/provider/API/delivery records each. All 16 output records, including
their real Result/Workspace peaks, match exactly between builds. Plain 2,049-point and 100,000-point results each
peak at 20,212 Result bytes and 14,592 Workspace bytes. Gzip has additional bounded codec allocations. These are
query-account categories; they are not total process or system memory.

Run the focused Linux/GNU-linker probe from the repository root:

```sh
python3 tests/promql-integration/output_records.py
python3 tests/promql-integration/output_records.py --cc arm-linux-gnueabihf-gcc-14 --runner 'qemu-arm -L /usr/arm-linux-gnueabihf'
python3 tests/promql-integration/output_records.py --cc 'gcc -fsanitize=address,undefined -fno-omit-frame-pointer'
```

It compiles the actual output/body/backing code, checks 29 complete cases and retains source copies, commands,
PIDs, statuses and counters in a new private scratch directory. Coverage includes inline/spill boundaries,
interleaved and mixed chains, a point over 8 KiB, sparse offsets above 2 GiB, short/EINTR/error I/O, cancellation
on cached data, bounded read counts/bytes and cleanup. Native, ARM32, ARM64 and native ASan/UBSan pass.
The allocation/control shim does not qualify daemon accounts, numerical formatting, gzip or transports; the
separate real Agent panel does. `--output-source` accepts an in-repository captured output.c for before/current
comparison. `--allow-legacy-reads` only disables the old large-case read-count bound; other checks remain active.

## Float point serialization

Float points use the engine's existing sample timestamp and float formatters, then append one complete record.
The already accounted 8 KiB window holds the record at its front and aligned formatter scratch at its tail.
Compile-time bounds keep those regions separate. Initial and terminal cancellation checks and the predecessor
link update remain. Histogram, scalar/string and generic backing/transport paths retain their existing owners.
This adds no heap buffer, retained point field or numerical conversion.

[Point append qualification](point-append-qualification.json) binds the original and final source, actual Rust
archives and complete caller results. For 100,000 points, observed polls fall from 1,000,779 to 400,779;
physical writes remain 780 / 3,198,000 bytes. Seven alternating measured pairs after one warmup pair give
isolated collection medians of 23.922 → 20.194 ms, about 16% less time. All 200 full case pairs pass.
The 12 successful timing groups retain every sample; the short-write median is slower by about 8 µs on
4.2 ms. These controlled allocation/polling measurements are separate from real Agent latency.

The following warm live API measurements use the unchanged Rust archive. The final Agent passes all 82
HTTP/readiness checks and 224 complete measured responses, and both owned processes exit normally:

| Query | Raw before → after (ms) | Gorilla before → after (ms) |
|---|---:|---:|
| Scalar | 0.348 → 0.363 | 0.350 → 0.338 |
| Fleet gauge | 0.796 → 0.915 | 0.822 → 1.061 |
| Local counter rate | 0.909 → 0.993 | 0.823 → 0.912 |
| Fleet average | 1.053 → 0.979 | 0.829 → 1.024 |
| Six-group histogram | 17.762 → 19.063 | 18.102 → 17.761 |
| 100,000-point delivery, plain | 118.003 → 106.937 | 117.476 → 107.360 |
| 100,000-point delivery, gzip | 134.889 → 116.919 | 128.644 → 120.596 |

Large-response latency improves about 6–13% in these fixtures. Cohorts ran separately on a shared host;
small-control variation does not establish attribution, and this is not saturation, cold-data or high-cardinality
qualification. Per-request statistics still precede completed response assembly. Client overlap is measured
separately from evaluator concurrency.

All 16 actual output/account records match the retained original Agent exactly; the current 672-record
storage/provider/API/delivery panel passes. Plain 2,049-point and 100,000-point outputs retain the same
20,212 Result / 14,592 Workspace peak bytes. Codec allocations remain separately accounted. Probe executable
text grows 560 bytes; the containing Agent's text shrinks 56 bytes, with data/BSS unchanged. Focused GCC
reports a 208-byte point frame versus 192 originally; the rejected stack-buffer version used 592 bytes.
Those per-function reports do not measure the whole Agent stack or process memory.

Build a Rust static archive and run the focused Linux/GNU-linker caller from the repository root:

```sh
cargo +stable build --manifest-path src/crates/promql-engine/Cargo.toml --release --locked --lib
python3 tests/promql-integration/point_append.py --library src/crates/promql-engine/target/release/libnetdata_promql_engine.a
```

Supply the corresponding archive path if using a different Cargo target directory. Cross targets require a
matching archive and installed `--cc`/`--runner` tools; sanitizer flags can be passed through `--cc`.
The 25 cases use real Rust getters and 21 float × 10 timestamp frozen independent examples, including signed
zero, specials, subnormals and pinned timestamp edge cases. They compare complete headers/payloads/chains,
cardinality and successful byte extents; cover seams, interleaving, synthetic histogram coexistence, cancellation,
formatter/write failures and cleanup; and stream the 100,000-point expectation without an array. Native,
ARM32, ARM64 and native C ASan/UBSan pass, plus the 29 reader regressions. Foreign archives were rebuilt
from current Rust source offline; the final C refinement reuses them because Rust source did not change.
The allocation/control shim is separate from real daemon accounting; histogram coexistence does not test
Rust histogram iteration, and C sanitizers do not instrument the Rust archive. `--output-source` accepts a
captured in-repository output.c; `--allow-legacy-polls` suppresses only the old work bound for timing comparisons.

## Caller checks

The launch, lifecycle and measurement-envelope checks run without starting an Agent:

```bash
python3 -m unittest discover -s tests/promql-integration -p 'test_*.py' -v
```

They retain their private fixture directories under `.tmp/`, like the integration runners.

`backing.py` compiles the exact production I/O owner with a small allocation/control shim. It checks sparse
3 GiB sizing, bounded reads and writes across the 2 GiB boundary, and offset overflow. Use `--cc COMPILER`
and `--runner 'EMULATOR OPTIONS'` for an installed cross compiler and emulator. Its receipts do not qualify
daemon memory accounting.

`checkpoints.py` compiles the actual checkpoint and backing owners with allocation/control and I/O wrappers.
Its closed cases cover exact NaN/zero/integer bits, interleaved metrics, 65,537 checkpoints, before/exact-first
and last fast paths, failed allocation/reservation/copy/write, interrupted publication, short I/O and sparse
offsets above 3 GiB. It accepts the same `--cc` and `--runner` options. These are module/shim observations;
the storage runner below measures the real daemon's query-owned allocation handles separately.

## Counter checkpoint memory

Each physical metric retains a short 16-record prefix, exact first/last records, and one recent counter prefix. Longer histories use one
query-owned anonymous file, shared across metrics and aliases, and a lazy copy window capped at 8 KiB. Successful
growth reserves a whole region before copying/appending and publishes after its final control check. Failed growth
leaves the earlier records valid; unreachable regions remain until query cleanup. No raw history is held in RAM.

The real provider fixture forces four samples per DBengine page, then compares complete native/legacy counter sums
and release accounting at 16/17/33/129/513/2,049 pages. In the retained checkpoint qualification's array baseline and both candidate codecs,
tracked provider peak at 2,049 pages falls from 135,097 to 45,097 bytes. A 16-page query grows from 37,017 to
37,081 bytes. These are source-bound fixture observations, not whole-process RSS or general throughput guarantees.
Checkpoint state is bounded in history length; metric metadata and reducer state still grow with cardinality.

The runner also exercises real forward/backward/ended seeks, alias-shared basis, two metrics sharing one file,
failed-open reference/account balance, sticky failed seek/next, reset-bearing gaps, and negative/absolute legacy
views after spill. Its callback cases use the existing output callback's borrowed account and close all descendants
before returning. Short no-backing queries succeed; the longer counter case returns a specific provider error.
Large counter histories can therefore require writable backing even when their output is tiny. Checkpoint disk
traffic remains separate from Rust temporary-float-store observations.

Three additional callback controls read only the first four-sample batch, then seek to point 4,099 of 8,196.
They verify native and legacy counter value 8,198 and reset/gap value 8,052 without first building a complete
checkpoint timeline. Both codecs read/fold 4,100 points, peak at 44,532 tracked provider bytes and release them all.
These source-bound observations check counter reconstruction after a cold seek; fewer entries fetched by Rust
do not imply fewer points folded by the C provider. The
[single-clock selector qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/plain-lookup-qualification.json)
binds the rebuilt Agent and its complete isolated storage/integration cohort.
The [checkpoint qualification](checkpoint-qualification.json) binds the source, executable, complete storage/live
receipts and actual module execution on AMD64/ARM64/ARM32. Existing Rust expression qualification retains its
unchanged source/binary identity; these C-only changes do not reattribute or rerun the full expression corpus.

The [journal metric lookup optimization](JOURNAL_METRIC_LOOKUP.md) avoids repeating mapped-file access
setup for each probe in a metric-directory search. Its isolated fixture exercises actual lookup and
mapping-error recovery, with separate complete-Agent qualification and lookup timing evidence.

The [recent counter prefix optimization](RECENT_COUNTER_PREFIX.md) reuses one successful batch's
pre-sample counter state across cursors. Its separate measurements record the added fixed memory, native/legacy
moving-window costs, gauge controls and expanded failure checks. The older peaks above retain their original
source attribution.

Natural DBengine page boundaries depend on chart alignment, including its process-local pointer hash. A probe can
fetch a whole page before a replay seeks, so fetched-sample totals may vary across processes with identical inputs.
The retained quantile case has identical outputs and 410 page callbacks but different probe overfetch. Use the
forced four-sample pages for stable checkpoint read-count comparisons; retain natural-page counts as observations.

The Rust adapter now accesses a validated borrowed C page without a second sample-descriptor array. Its
[owned qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/borrowed-page-qualification.json)
records exact payload/lifetime/control checks, standalone target execution and matched fixture memory/time.
New storage and live API cohorts qualify the complete containing Agent separately; standalone foreign targets
remain engine/caller evidence. The Netdata metadata, page formats and checkpoint backing owners are unchanged.

The [completed join qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/binary-replay-qualification.json)
separately binds the evaluator change and a rebuilt Agent's storage/API checks. Actual C caller cases cover a
later operand error before a second output error, selected-pair read failure after reuse, and complete resource
release. Their controlled fixture callbacks supplement the live storage and HTTP checks.

The [instant-fold qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/instant-fold-qualification.json)
binds reuse of completed instant numeric range results to both optimized profiles and fresh storage/API cohorts.
Actual C callers retain final initialization errors after the first output. Matched quantile fixtures roughly
halve sample reads with unchanged tracked workspace peaks; these observations are separate from live disk throughput.

## Storage and native components

The [range-head qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/range-head-qualification.json)
binds the removal of redundant per-series preparation scans to fresh containing storage/API checks. Generated
512-series numeric ranges use about 43% less recorded work and run about 1.4× faster, with unchanged outputs/reads
and a 96-byte workspace reduction. These are synthetic query measurements; storage and provider contracts are unchanged.

The [range uniqueness qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/range-uniqueness-qualification.json)
binds indexed preparation duplicate checks to fresh containing storage/API cohorts. Generated 512-series instant
range reductions use about 25% less tracked work, run about 1.1× faster and reduce peak workspace by 2 KiB,
with unchanged results and reads. The measurements cover synthetic queries; raw paging and provider contracts remain unchanged.

The [projected-label qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/projected-label-qualification.json)
binds compact join-label construction to fresh containing storage/API cohorts. Generated label-heavy joins use
about 21% less tracked query workspace with unchanged outputs and reads. Contexts references, provider metadata,
storage readers and raw paging retain their existing ownership; synthetic timings show no consistent speed gain.

The [rate-join qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/rate-join-qualification.json)
binds completed direct rate-operand discovery to the optimized engine and a freshly rebuilt Agent's storage/API
checks. Generated joins reduce repeated metadata work with unchanged fetched samples and peak query workspace.
Actual C callers preserve first-pass failure priority, cancellation, output failure and cleanup. Synthetic timing
improvements are separate from live DBengine throughput.

The fixture uses real storage writers and demand-reader APIs at all five tiers. Separate write, cold-read and append
processes exercise both tier0 codec families, counter-page anchors, coarse32-bit counts, positive counter storage
with negative presentation, reset-bearing gaps, all-gap pages, forced page boundaries, cadence changes,
ordinary/counter format transitions and rejected repeated writes. Every decoded point is compared with the
fixture's timestamp, format, calculated statistics, flags and independently calculated counter endpoint.

The cold-read process also checks twelve reader cases: warm/cold success, cancellation before opening and while
decoding, refused workspace/page/view accounting, worker cancellation, and a pinned failed-cache collision that
requires a real private page. Errors retain their first cause. Every case waits for its owned libuv work to retire
and requires zero remaining allocation handles. These artificial refusals enable no query limit.

Twenty-five collection checks per codec use real chart/dimension owners. They cover mixed gauge/counter buckets,
saved provenance after an algorithm change, partial/all-gap reset metadata, varied negative extrema at all four
higher tiers, raw incremental collection with a reset and cadence change, and legacy fine/coarse backfill.
Ordinary tier0 assertions use its decoded retained value, including existing codec rounding.

The cold-read process also exercises the live contexts bridge, alias/origin sharing, tier seams and replay,
discovery bounds, original metadata pointer reuse through field replacement, archived label loading/cache reuse,
form parsing, native handlers and ordinary API dispatch. Output checks cover bounded plain/gzip backing, refused
backing, native send windows and immediate pooled-client release. Controlled MQTT/ACLK sources cover short writes,
packet ceilings, acknowledgement/discard ownership and errors; WebRTC frame checks cover UTF-8, negotiated sizes
and stopped/send-failure cases. Operation checks cover socket retirement, copied IDs, descriptor reuse, deadline
precedence, watcher retirement and shutdown.

### Stored page formats for baseline qualification

The storage fixture's `census` phase identifies pages by reading their payload
headers through the demand reader. Run the census after timing or on a separate
private working copy. Run `storage.py` to exercise ordinary, counter and mixed
format spans on five-tier fixture data under both raw and Gorilla configurations.

On a separately authorized working copy, use the existing private fixture
directory layout, with sequential `cache/storage-tierN` directories containing
copies of the tier data and journal files. The same directory marker and
configuration checks as the storage fixture apply. DBengine starts with disk
and time retention limits disabled in this phase. Keep the restore master
offline. The working copy is opened by DBengine and can acquire runtime files.

From that private directory, run the internal-check binary with
`-c config/netdata.conf -W promql-dbengine-storage`, set
`PROMQL_PROTOTYPE_FIXTURE_ROOT` to its absolute path,
`PROMQL_STORAGE_FIXTURE_PHASE=census` and `PROMQL_STORAGE_FIXTURE_CODEC`
to `array` or `gorilla`. Feed one line per requested span to standard input,
`physical-uuid tier first-second last-second`. Both ends are inclusive.
Each private JSON output row identifies a request by its one-based line number.
Page rows give clipped coverage, full physical bounds, cadence and stored
page type from `rrddiskprotocol.h`. A bucket ending at E with cadence C covers the integer
seconds E−C+1 through E. Adjacent coarse pages can cover the seconds preceding the
next page's first endpoint. Longer uncovered intervals, tails without a known endpoint,
unknown retention and read failures have separate records. The summary gives retained bounds
and the tier's I/O counter deltas during the walk, including concurrent background activity.
A read failure exits nonzero.
The format describes a page's encoding. Bucket counts, flags and eligibility
require a separate qualification.

## Actual loopback WebRTC peers

With `--rtc-peers`, the fixture creates one SDK client and uses Netdata's real answerer and channel worker.
Both peers bind loopback with no external ICE server. Six cases check connection, live gauge, full HTTP form POST,
a 1,000,000-point range, remote close during sending and shutdown.

The receiver compares the 17,000,087-byte range body using fixed windows, validates consecutive frame headers
and UTF-8, and pauses a callback to observe native SDK buffering. Frames must stay below the negotiated 2,049-byte
size. Close/shutdown require retired owners, zero active operations and released query allocations.

## DBengine read allocation handles

The C adapter stores the Rust allocation handle directly in each DBengine read lease. This removes one C
allocation and its extra accounting handle per lease, including the six leases created for each demand-page
operation. Categories, resize results and release ownership remain unchanged.

The [qualification](allocation-handles-qualification.json) retains the failing wrapper baseline and passing
normal/internal storage checks. Actual C callbacks compare all current-memory categories with a direct handle,
exercise zero/nonzero sizes, resizing and refusal cleanup, and retain a handle beyond its query/report lifetime.
Both codecs pass all eight storage phases per build; the corrected HTTP fixture passes 148 HTTP checks and
24 host-readiness cases. Normal executable text grows by 5,036 bytes, including the regression tests; data/BSS
are unchanged. These checks establish behavior and removal of redundant ownership, not a live speedup.

## Actual HTTP server

`live.py` starts an isolated foreground Agent with a kernel-selected loopback HTTP port, private configuration,
claim state, caches and logs. Unrelated collection, streaming, ML, health and RTC activity is disabled. Two real
hosts are seeded with gauge and incremental dimensions through Netdata's fixed-clock collection path.
Description charts also collect gauge samples, and both hosts undergo retention processing before readiness.
Without samples, the contexts worker can mark these fixture charts deleted before the metadata checks run.
The runner verifies their stored values as well as their descriptions; this fixture requirement does not change
the metadata endpoint's treatment of existing, non-deleted entries without retained samples.

Ordinary HTTP requests check fleet/host scope, exact/underscore names, gauge sums, instant/range averages,
counter resets/rates, form precedence, discovery, plain/gzip 100,000-point ranges, syntax errors and explicit
timeouts. Native initial-load
checks use private SQLite preparation and partial-scan failures, successful creator ownership and concurrent
query references. A failed initial attempt returns the specific unavailable error and is not replayed. Actual API waiters also cover cancellation while UNLOADED or
LOADING, completion of the one original attempt, and abandonment of a queued load.

The average cases query constant local/child gauges collected into real DBengine pages. They check three scoped
instant averages and a fleet range average with exact HTTP results for both page codecs. The current average-engine
cohort records 66 combined HTTP/readiness checks and 672 storage records in
[the library qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/average-read-reuse-qualification.json).

The histogram constructor cohort adds three scoped instant quantiles and a fleet range quantile. It uses
`label_replace` to derive `le="1"` and `le="+Inf"` buckets from the same collected constant gauges. Each group's
quantile is exactly 0.5 and their fleet sum is 1. Both codecs pass all 74 combined HTTP/readiness checks and
672 storage records on the freshly rebuilt Agent, recorded in
[histogram key qualification](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/histogram-key-qualification.json).

The runner requests the fixture Agent's native `/exit` endpoint and waits for that exact child to exit normally.
It sends no signal to a running Agent or unrelated process; its PID, command, exit status and logs are retained.

### Cheap-query timing calibration

Run `python3 tests/promql-integration/calibrate.py --binary /path/to/netdata`
with the internal-check build. The runner relaunches a private seeded Agent
for every block and alternates the two sides as AB, BA, AB, BA. It compares the
complete result and diagnostics of the frozen `cheap-constant` range control
and verifies zero catalogue visits and storage readers. After one warm-up
per block it records 1,000 HTTP timings per block and 4,000 per side. The receipt
includes pooled p95, its difference and the range of the four paired block differences.
`completed` records completion of the run. The receipt and fixture logs stay under
`.tmp/`. `--compare-binary` repeats the same switch procedure with a second build.
`--observer-cost` compares one qualification executable with footprint observation off and on.
Keep selection tracing off for timed runs. This calibration covers the input-free
control on the local loopback rig. Storage-dependent fleet cases need their own
matched data and noise bands.

### Qualification-only request measurements

Build the internal-check Agent with `-DENABLE_PROMQL_QUALIFICATION=On` for private
measurement. The default build omits the observer. Set `PROMQL_QUALIFICATION_FOOTPRINT=1`
on the private HTTP instance. After the last request owner releases its leases, the
Agent writes one terminal record to its log for the HTTP transaction. Join the
`X-Transaction-ID` from every measured response to exactly one valid record. A missing,
duplicate, invalid or unbalanced record fails the measurement.

- `ownedPeak` measures simultaneously live compiled, workspace, result, provider-held and
  accounting leases. `combinedPeak` takes the maximum of that live sum plus the distinct
  PGC page bytes the request pins at the same instant. Two cursors referencing one page
  charge it once in that request. Different requests can still share the page.
  `maximumDistinctPages` is the largest number held simultaneously during that request.
  The known storage-hit control must show that pins increase its combined peak.
- Page size uses PGC's own `assumed_size`, including the cache entry overhead. Catalogue
  probes, main-cache demand reads and extent-cache loads on behalf of the demand reader
  contribute while their references live. A private collision copy is owned memory and the
  cache page it still references contributes to pins. A page changing size during a
  reference invalidates the receipt. Use a sealed input for peak comparisons.
- `regexEstimatePeak` reports the dependency estimate separately. Other borrowed views,
  observer allocations, untracked allocator overhead, persistent cache contents and kernel
  memory are outside the two peaks. Compare process memory and system-wide referenced
  PGC bytes at matched concurrency separately. Qualification adds observation overhead.
  Use observer-off runs for latency and the on/off calibration to quantify that overhead.
- The peak phases are request setup (0), preparation (1), evaluation or enumeration (2),
  output (3) and retirement or delivery (4). This HTTP fixture covers the ordinary server.
  ACLK and WebRTC have their own post-dispatch transport charges.

For a separate input-identity run, set `PROMQL_QUALIFICATION_PLAN=1`. It also enables
the footprint receipt. The private trace records the matched selector sites, label
fingerprints, physical metric identities, tier spans and the first counter projection
used during each read. From this directory, run `python3 qualification.py --log LOG
--transaction ID --census NEW_FILE --tier 0 --tier 1` to validate the records and
derive census intervals for those physical metrics. The command reports separate plan
and counter-basis hashes. Keep the generated UUID file and raw logs in the private
working directory. A result comparison also needs matched query, dataset and metadata
identities. Equal plan hashes alone cannot establish equal stored values.

## Evidence and limits

Receipts bind the actual executable and the source files used by each check. Storage receipts also record the
Netdata revision and include the contained Rust engine in their source hashes. Historical receipts retain their
original separate-library revision and source hashes. Allocation callbacks measure owned workspace, private pages
and borrowed cache/pool exposure separately and must balance after owned work retires.
They are not measurements of total process RSS.

Provider fixture `cursor_points` and `provider_folds` count cursor reads and provider reconstruction only.
Native page-prefix decoding is excluded; these diagnostics do not measure total physical work.

The library's separate conformance corpus establishes same-input expression behavior. These fixtures qualify
the retained-data bridge and the stated API/delivery paths. They do not prove original scrape timing recovery,
general collector behavior, a live Cloud connection, distributed Cloud execution or an alert-rule engine.
Controlled ACLK/MQTT cases must be reported separately from actual HTTP and loopback peer checks.

The active-distribution cohort retains 672 storage records and expands live HTTP/readiness checks to 82.
Four added expressions per codec derive `1`/`+Inf` bucket labels from the already collected gauges and project
three distinct groups per host. Fleet queries exercise six histogram groups and return a quantile sum of `3`;
local/child queries return `1.5`, and the three-tick fleet range returns `3` at every tick. This exercises the
indexed Rust path through the existing API, contexts and DBengine without changing collectors or stored metrics.

At the active-distribution source, that deeper range expression exceeded the ordinary 30s test-client allowance
with both compared Debug Agents. Those partial runs remain separate performance evidence. That cohort's final
functional checks used 180s for the one range request and passed under both codecs. The historical allowance
changed only the test client; it was not a production query-timeout change or a throughput fix.

The subsequent completed set-input discovery route retains one current-scope active bitmap and preserves the
original first discovery, operand rereads and raw paging. Its live fixture retires the exceptional wait and again
uses 30s for every request, including the unchanged exact six-group range. Refer to the contained engine's
conformance guide for source-bound qualification and measured resource costs.

The source-bound set-discovery cohort passes 672 storage records and 82 live HTTP/readiness checks with normal
owned Agent exits. Its exact six-group range no longer needs the exceptional client allowance. Separate matched
Rust engine measurements show approximately 13× faster deep-query evaluation, adding 1,240 bytes of tracked
workspace. This is finite generated-data timing, not a production disk or process-RSS measurement.

The subsequent completed-prefix route omits previously successful nonselected set operand acquisitions while
retaining fresh requested/unverified reads, first discovery, matching and cleanup. A freshly linked Debug Agent
again passes 672 storage records and 82 live HTTP/readiness checks under both codecs, using ordinary 30s client
reads and normal exits. The source-bound engine cohort measures the same deep query about 16× faster than the
preceding discovery-only build, with unchanged 189,077-byte tracked workspace; these remain synthetic Rust engine
measurements. See the contained conformance guide's completed set-operand prefix section for exact sources,
small-query tradeoffs and the current serial same-Plan ownership requirement.

The subsequent canonical-hash route reuses the already computed descriptor hash for verified skipped operands.
Requested and unverified values retain their acquisition, label validation and hashing. Its freshly linked Debug
Agent passes the same 672 storage records and 82 HTTP/readiness checks with both codecs and ordinary owned exits.
Separate engine measurements preserve every observed read and workspace peak while reducing metadata work; the
contained conformance guide records complete outcomes, small-query costs and shared-host timing limits.

The subsequent sparse-membership route enumerates the existing set bitmap instead of scanning inactive descriptors.
Its freshly linked Debug Agent passes 672 storage records and 82 HTTP/readiness checks under both codecs, using
ordinary reads and normal exits. Separate complete engine queries preserve measured reads and workspace peaks;
sparse cases use roughly 8–10% less work. The contained conformance guide records dense/tiny tradeoffs and the
finite source-bound measurements. Storage, contexts metadata, provider ownership and API contracts are unchanged.

The subsequent copied-grouping route constructs only selected grouping fields while retaining contexts/provider
ownership and full input/ranking labels. Its freshly linked Debug Agent passes 672 storage records and 82
HTTP/readiness checks under both codecs, using ordinary client reads and normal owned exits. Separate matched
Rust engine queries reduce quantile/nested-group peak workspace and copied allocation volume. Raw transfer-path
and top-k peaks remain unchanged. The contained conformance guide records original slower timings and their
separate follow-up; these are finite generated-data measurements, not production disk or process-RSS claims.

The subsequent sort-publication route replaces large pairwise duplicate-hash checks with a temporary position
lookup after the original sorting callback completes. A freshly linked Debug Agent passes 672 storage records
and 82 HTTP/readiness checks under both codecs, with ordinary client reads and normal owned exits. The contained
conformance guide records exact order/error/cache/control obligations and the allocation/timing tradeoff. Storage,
contexts ownership, API contracts and paged raw data remain unchanged; these checks do not measure live disk throughput.

The subsequent completed-sort-delivery route reuses only an exact snapshot's successful full operand delivery.
Eligible bare direct-float range queries still acquire fresh selected values; instant, nested/computed and
uncertified shapes keep their ordinary reads. A freshly rebuilt/relinked Debug Agent passes the canonical
672 storage records and 82 HTTP/readiness checks with both codecs and normal owned exits. A separately bound,
private additive HTTP helper passes 88 checks/readiness, including complete two-host `sort()` and `sort_desc()`
range results compared with the same Agent's raw DBengine query. It leaves the canonical helper unchanged.
See the contained conformance guide's completed vector-sort emission section for source-bound memory and timing
tradeoffs. These generated-data checks preserve contexts, raw paging and API contracts; they do not establish
production disk throughput or process RSS.


## Borrowed singleton float delivery

The [Rust C-adapter qualification](../../src/crates/promql-engine/tests/promql-conformance/README.md#borrowed-singleton-float-output)
removes the temporary sample-vector allocation for each singleton float chunk. Callback cadence, work, exact
values and labels remain unchanged; no batch, persistent buffer or additional retained point is introduced.
The actual optimized Agent passes the existing 672-record storage/API panel and 82 HTTP/readiness checks plus
224 complete measured responses. All 16 real output/account records match the preceding C-writer cohort.

| Delivery workload | Raw before → after (ms) | Gorilla before → after (ms) |
| --- | ---: | ---: |
| 100,000 points, plain | 106.937 → 96.389 | 107.360 → 92.698 |
| 100,000 points, gzip | 116.919 → 103.691 | 120.596 → 103.550 |

These are separately executed warm shared-host cohorts with the same small retained-data fixture. The full linked
report preserves slower small controls, body bytes, statistics, raw timings, two-client spans and process readings.
It establishes no maximum throughput, cold/high-cardinality behavior or total-memory reduction. The new Agent costs
1,504 B of executable text; the examined release callback reserves 64 B more initial stack while removing its
128 B temporary sample-vector heap allocation. Raw samples remain paged and resource caps remain disabled.

## Direct empty-vector ownership

The [constructor panel](../../src/crates/promql-engine/tests/promql-conformance/README.md#direct-empty-vector-owners)
removes a temporary query-reference pair while preserving zero-byte leases and all memory/accounting boundaries.
The current optimized Agent passes 672 storage/API records, 82 HTTP/readiness checks and 224 complete measured
responses. All 16 real output/account records remain exactly equal to the singleton-output predecessor.

| Delivery workload | Raw before → after (ms) | Gorilla before → after (ms) |
| --- | ---: | ---: |
| 100,000 points, plain | 96.389 → 91.916 | 92.698 → 95.161 |
| 100,000 points, gzip | 103.691 → 103.663 | 103.550 → 105.923 |

These warm shared-host results are mixed; they establish no blanket live-query speedup. The linked report retains
all small controls, full response checks and separate constructor/adapter timings. The Agent gains 29,700 B of
executable text and 24 B of data, with equal BSS. Heap observations remain equal; no process-memory decrease is
claimed. Raw samples remain paged, resource caps remain disabled, and no production service or installation changes.

## Context-backed metric-name discovery

The [name-discovery qualification](name-discovery-qualification.json) covers the C integration change that
answers name-only discovery with one retained metric witness per context. Context-owned name references and
actual tier retention are retained; generic Rust matching and full metadata for other-label predicates are unchanged.

The Release Agent passes 746 storage/integration records, 68 real HTTP checks and 24 host-readiness checks across
array and Gorilla codecs. New cases cover alias and regex matching, conjunctions and unions, mixed-label fallback,
limits, time bounds, a later dimension with higher-tier-only retention, and a hole between two dimensions' retention.
A nine-dimension context emits two name rows rather than eighteen full series rows. Archived name lookup performs
zero label SQL reads and leaves demand-loading pending; the existing full-label lookup then loads and caches it.
All metadata fixtures read zero sample pages and release provider allocations and borrowed views.

These finite fixture checks establish behavior and reduced enumeration, not a production latency guarantee.
Full-label discovery remains cardinality-dependent, and exact-name prefilters still visit dimensions in rejected
contexts. The separate `/api/v1/metadata` endpoint is described below.

## Context-owned metric descriptions

Decision 72.A adds GET `/api/v1/metadata` over existing contexts references. Unlike series discovery, this is a
catalogue of descriptions and does not require retained samples. It includes archived metadata, omits deleted entries,
and reports each instance's title, unchanged units and incremental-counter/other-gauge type. Exact names and aliases
share the same mapping; distinct tuples across instances/hosts remain visible. No chart-label SQL or DBengine cursor
is used. The [API reference](../../src/web/api/promql/README.md#metric-descriptions) specifies filters and limit semantics.

The native fixtures cover direct/routed responses, parameter boundaries, duplicate tuples and mixed types, archived
label-load avoidance, no-sample entries, deleted objects, immutable string references and cancellation after the first row. Internal sort cases cover
long common prefixes across backing windows, duplicates, known ascending/reverse permutations, cancellation at
initialization/comparison/emission and a failed backing read. HTTP fixtures cover fleet/host scopes, differing instance
descriptions, alias collisions and large normalized descriptions with gzip. Existing query and discovery checks remain.

Zero provider page/point counters alone do not prove that metadata never acquired storage handles. That claim also
requires following the dedicated contexts-only visitor: it never calls physical-series construction, retention lookup,
or sample cursors. The archived-label trace has the existing full-label discovery as a positive control. The failed-read
sort fixture exercises backing bounds failure; it does not simulate a physical disk fault.

The [qualification receipt](metadata-descriptions-qualification.json) binds 300 source files, all six storage phases,
20 metadata API cases per codec, nine ownership/traversal cases, eight sort cases, and 69 HTTP checks per codec
(25 metadata-specific). HTTP evidence uses identical production sources before the final test-only cancellation
addition; both binary identities and the two-file test delta are retained explicitly. This is fixture qualification,
not a deployed latency measurement.

A follow-up normal build exposed and corrected an unconditional call to an internal-check-only sort probe.
The receipt retains that failed VM link and the successful normal build plus all six normal storage/API phases
(379 read records per codec). Normal qualification omits only the eight internal sort probes; their earlier
internal-check results remain separately attributed. The normal build does not enable the HTTP fixture switch.

The [zero-limit follow-up](metadata-zero-limit-qualification.json) avoids preparing intermediate descriptions when
`limit=0`. It preserves contexts traversal, unavailable-host errors, parameter validation, cancellation and gzip.
The new long-description regression fails on the unchanged implementation with 37 entries and 669,663 intermediate
record bytes, then passes with zero entries and zero record bytes. These are backing bytes, not total query RAM.
Both codecs pass all storage phases (394 read records with internal checks, 385 in a normal build), 23 metadata
cases through each direct/routed API path, and 71 HTTP checks per codec. Positive limits and full-catalogue
preparation are unchanged; deployed latency measurements are separate from these fixture results.

### Buffered equality reads

Metadata and ordinary discovery now compare stored keys through the existing 8 KiB scratch window, reusing each
read across field and terminator callbacks. The caller supplies the encoded length it already checked. No additional
heap buffer or persistent metadata cache is introduced; the comparison has additional automatic bookkeeping.
The [qualification receipt](metadata-buffered-keys-qualification.json) records actual output-phase measurements,
complete generated JSON checks, boundary/failure checks, normal/internal storage and 142 HTTP checks.

For 5,000 short names repeated across 16 catalogue passes, equality preparation makes 74,400 backing reads instead
of 595,200, with unchanged bytes read. Four alternating old/new pairs, excluding the first warmup pair, measure
controlled preparation medians of 379 to 75 ms and combined preparation/sort/emission medians of 513 to 208 ms.
The distinct-name control remains approximately 140/138 ms. These synthetic shared-workstation timings omit contexts
traversal and gzip; they do not establish live endpoint speed or equality of total query memory.

The internal fixture also compares runs with and without ordinary query controls. Its per-file counters and body
accessor compile only with `NETDATA_INTERNAL_CHECKS`; normal backing structures do not grow. Boundary tests cover
empty fields, embedded zero bytes, multiple fields, keys crossing 8 KiB windows, unequal bytes/lengths, invalid offsets,
cancellation and allocation cleanup. The initial diagnostic incorrectly counted its still-owned report as a leak;
that failed capture remains attributed separately from the corrected allocation-baseline checks.

A follow-up uses relaxed atomic updates and per-field snapshots for these internal counters, preserving
independently acquired sealed-body readers. Snapshots are not transactions across all four fields; phase fixtures
read them after synchronous work. The receipt records fresh normal/internal storage and HTTP qualification for
the correction. The timings above retain their original non-atomic diagnostic instrumentation and source identity;
the buffered comparison algorithm and normal-build code are unchanged by this follow-up.

### Unselected validated-page search experiment

The [retained experiment](validated-page-search-experiment.json) measured a search within already validated
storage pages. A 1,024-point adapted-page fixture reduced first-to-last walker accesses from 2,047 to 1,044,
while retaining complete initial validation. Both profiles passed 1,108 units and 6,048 repeated exact comparisons
against the pinned original passed across baseline and candidate binaries. Recorded allocation and provider
resources matched in all 432 timed query/profile/page configurations; stack usage was not measured.

The result did not justify deployment. Common 60-second and 300-second steps with five-minute lookback continued
chronological traversal and saved no work. Dense 1,024-point pages with 1,800-second steps improved roughly 5–9%,
but several unchanged-work controls were slower. These shared-workstation measurements do not prove every small
timing difference is causal. Native fixture timings also omit C-adapter conversion costs and live DBengine reads.
The committed Rust sources were restored exactly; candidate sources, binaries, tests and measurements remain
retained. The experiment does not resolve the practical long-history latency findings.

Two failed qualification steps remain visible: a final-probe cancellation test before its terminal poll correction,
and an orchestration overwrite guard that preserved an existing baseline. The final measurements use verified
candidate32 baseline binaries and candidate33 experimental binaries; an older candidate32-labelled diagnostic
capture had used candidate31 and is not the causal baseline for this comparison.

The [journal page search optimization](JOURNAL_PAGE_SEARCH.md) retains the selected
right-bound descriptor instead of reading it twice, with selection/expiry tests
and isolated measurements.

The [context prefilter change](CONTEXT_PREFILTERS.md) applies name, context and
host-ID predicates before walking a context's dimensions, with focused tests and
live before/after measurements.
