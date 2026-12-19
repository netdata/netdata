# Live PromQL integration checks

The checks in this directory test the code that connects the PromQL engine to the Netdata Agent: DBengine storage,
the contexts catalogue, the C provider, the HTTP API and response delivery. The engine's own same-input checks are in
the [conformance harness](../../src/crates/promql-engine/tests/promql-conformance/README.md).

- To install an Agent and try queries by hand, use [Install and try the PromQL API](GETTING_STARTED.md).
- For the Grafana dashboards and the workload catalogue, see [the Grafana dashboard set](grafana/README.md).
- The [generated Go query corpus](../query-corpus/README.md#native-promql) checks PromQL results against values that
  it calculates from the points it sends to a stock Agent.

## What is here

| Command | Needs | What it checks |
|---|---|---|
| `python3 -m unittest discover -s tests/promql-integration -p 'test_*.py' -v` | Python 3 | The runners' launch, lifecycle and measurement envelope; no Agent starts |
| `backing.py` | A C compiler | The backing I/O of `src/web/api/promql/backing.c`, sparse offsets above 2 GiB |
| `checkpoints.py` | A C compiler | The checkpoint and backing owners, with controlled allocation and I/O failures |
| `journal_lookup.py` | A C compiler | [Journal metric lookup](JOURNAL_METRIC_LOOKUP.md) in `src/database/engine/demand.c` |
| `journal_pages.py` | A C compiler | [Journal page search](JOURNAL_PAGE_SEARCH.md); it does not compile on the current tree |
| `storage.py --binary BUILD/netdata` | An internal-check Agent | DBengine storage, the provider, the API and delivery, in five phases per codec |
| `live.py --binary BUILD/netdata` | An internal-check Agent | The ordinary HTTP server over collected DBengine data |
| `performance.py --binary BUILD/netdata` | An internal-check Agent, Linux | Warm HTTP latency, two-client batches and process memory |
| `calibrate.py --binary BUILD/netdata` | An internal-check Agent | Timing noise of an input-free control request |
| `qualification.py --log LOG ...` | A log of a qualification Agent | Joins per-request memory records to HTTP transactions |

Run the Python files from any directory: each one finds the repository from its own path. Every run writes into
a new private directory under the repository's ignored `.tmp/` and keeps its files, logs and a `receipt.json`
there. Create that directory once, with `mkdir -p .tmp` at the repository root: the runners and the self-tests
stop with `FileNotFoundError` without it. The runners install nothing and change no existing service. Remove old
run directories by hand.

The runners that start an Agent use a private runtime directory and command pipe. The pipe path must stay under
104 bytes, so a deep repository path makes them fail (`live.py` checks it before it starts the Agent).

## Build an Agent for the runners

The runners that take `--binary` need an Agent with DBengine, PromQL and `NETDATA_INTERNAL_CHECKS`. The test entry
`-W promql-http-fixture`, and the cases that `storage.py` expects, exist only in such a build. Use a Debug build; it also
builds the Rust engine with the dev Cargo profile. From the repository root:

```bash
CFLAGS="-O1 -DNETDATA_INTERNAL_CHECKS=1 -DNETDATA_VERIFY_LOCKS=1" cmake -S . -B .tmp/promql-live-debug -G Ninja \
  -DCMAKE_BUILD_TYPE=Debug -DDEFAULT_FEATURE_STATE=Off \
  -DENABLE_PLUGIN_SCRIPTS=Off -DENABLE_DASHBOARD=Off -DENABLE_LOG2JOURNAL=Off \
  -DENABLE_DBENGINE=On -DENABLE_PROMQL=On -DENABLE_UNITTESTS=On
cmake --build .tmp/promql-live-debug --target netdata
python3 tests/promql-integration/storage.py --binary .tmp/promql-live-debug/netdata
```

`performance.py` and `calibrate.py` measure time. For them only, and only when you need the measurement, build with
`-DCMAKE_BUILD_TYPE=Release` in another build directory.

For `qualification.py`, also configure with `-DENABLE_PROMQL_QUALIFICATION=On` (see
[Request memory records](#request-memory-records)).

## Checks without an Agent

The self-tests check the runners themselves (launch environment, the identity check before `/exit`, the statistics
envelope of `performance.py`):

```bash
python3 -m unittest discover -s tests/promql-integration -p 'test_*.py' -v
```

`backing.py` compiles the production I/O owner with a small allocation and control shim. It checks sparse 3 GiB
sizing, bounded reads and writes across the 2 GiB boundary, and offset overflow.

`checkpoints.py` compiles the checkpoint and backing owners with allocation, control and I/O wrappers. Its cases
cover exact NaN, zero and integer bits, interleaved metrics, 65,537 checkpoints, the fast paths, failed allocation,
reservation, copy and write, interrupted publication, short I/O and sparse offsets above 3 GiB.

Both accept `--cc COMPILER` and `--runner 'EMULATOR OPTIONS'` for a cross compiler and an emulator. Their results
are module checks with shims; they do not measure the memory accounting of the daemon.

`journal_lookup.py` and `journal_pages.py` extract functions from the production sources, compile them with a
fixture and run it. Both accept `--cc`. Their documents describe the cases.

## Checks with an Agent

### Storage

`storage.py` runs the Agent's storage fixture (`-W promql-dbengine-storage`) in the phases `write`, `read`,
`census`, `append` and `journal-order`, as separate processes, for each codec. Both codecs run by default;
`--codecs array` or `--codecs gorilla` selects one. Each phase must return its exact closed set of cases, without
duplicate or missing cases and without errors. Fixture timeouts enable no query limit of the product.

- The fixture uses the real storage writers and demand-reader APIs at all five tiers. The write, cold-read and
  append processes exercise both tier-0 codec families, counter-page anchors, positive counter storage with negative
  presentation, reset-bearing gaps, all-gap pages, forced page boundaries, cadence changes, transitions between
  ordinary and counter formats, and rejected repeated writes. Every decoded point is compared with the fixture's
  timestamp, format, statistics, flags and independently calculated counter endpoint.
- The read process also checks the reader cases: warm and cold success, cancellation before opening and while
  decoding, refused workspace, page and view accounting, worker cancellation, and a pinned failed-cache collision.
  Every case waits for its libuv work to retire and requires zero remaining allocation handles.
- The collection checks use real chart and dimension owners, the live contexts bridge, tier seams and replay,
  discovery bounds, form parsing, native handlers and ordinary API dispatch. Output checks cover plain and gzip
  bodies, allocation failures, partial writes, retries and pooled-client release. Controlled MQTT and ACLK sources
  cover short writes, packet ceilings, acknowledgement and discard ownership. Operation checks cover socket
  retirement, copied IDs, descriptor reuse, deadline precedence, watcher retirement and shutdown.
- The restart cases include ordinary one-sample pages whose sampling interval was not stored. They check the
  metric-interval and profile-default fallback across all five tiers and tier-0 journal reads after catalogue
  eviction.
- The `journal-order` phase creates two persisted journals in fresh storage, with relative time ranges `[200,250]`
  and `[100,300]`. Ordinary and checked journal lookup must find the second journal for time 100, and the demand
  reader must decode its stored value after cache eviction.

The fixture's own documents describe two parts in more detail: [context prefilters](CONTEXT_PREFILTERS.md) and the
[recent counter prefix](RECENT_COUNTER_PREFIX.md).

#### Stored page formats

The `census` phase identifies stored pages by reading their payload headers through the demand reader. `storage.py`
runs it on its fixture data. To run it on other data, use a separate private working copy with the same directory
layout: sequential `cache/storage-tierN` directories with copies of the tier data and journal files, the same
`.promql-fixture` marker file and the same configuration checks. DBengine starts with disk and time retention
limits disabled in this phase. Keep the original offline: DBengine opens the working copy and can add runtime files
to it.

From that private directory, run the internal-check binary with `-c config/netdata.conf -W promql-dbengine-storage`.
Set `PROMQL_FIXTURE_ROOT` to the directory's absolute path, `PROMQL_STORAGE_FIXTURE_PHASE=census` and
`PROMQL_STORAGE_FIXTURE_CODEC` to `array` or `gorilla`. Write one line per requested span to standard input:
`physical-uuid tier first-second last-second`, both ends inclusive.

- Each JSON output row identifies its request by the one-based line number.
- Page rows give clipped coverage, full physical bounds, cadence and the stored page type from `rrddiskprotocol.h`.
  A bucket ending at E with cadence C covers the integer seconds E−C+1 through E. Adjacent coarse pages can cover
  the seconds before the next page's first endpoint; that is not a gap.
- Longer uncovered intervals, tails without a known endpoint, unknown retention and read failures have separate
  records. The summary gives retained bounds and the tier's I/O counter changes during the walk, including
  concurrent background activity.
- A read failure exits nonzero. The format tells a page's encoding only; bucket counts, flags and eligibility need
  a separate check.

### HTTP server

`live.py` starts an isolated foreground Agent (`-W promql-http-fixture`) on a kernel-selected loopback port, with
private configuration, claim state, caches and logs. It disables unrelated collection, streaming, ML and health.
Two hosts are seeded with gauge and incremental dimensions through Netdata's fixed-clock collection path.

- Ordinary HTTP requests check fleet and host scope, exact and underscore names, gauge sums, instant and range
  averages, counter resets and rates, histogram quantiles derived with `label_replace`, form precedence, discovery,
  metric descriptions, plain and gzip 100,000-point ranges, syntax errors and explicit timeouts.
- The native initial-load checks of the hosts use private SQLite preparation and partial-scan failures, creator
  ownership, concurrent query references and cancellation of waiters.
- The runner ends the Agent through its `/exit` endpoint and waits for that exact child process. It sends no signal
  to any process.
- With `PROMQL_QUALIFICATION_FOOTPRINT=1` or `PROMQL_QUALIFICATION_PLAN=1` set and a qualification build, it also
  joins the request memory records to its checks.

## Measurement tools

These tools measure and record; they do not pass or fail a change. Their receipts stay under `.tmp/`.

### Live API performance

`performance.py` reuses the startup, checks and shutdown of `live.py` for each codec. Its fixed panel covers scalar,
fleet gauge, local counter rate, fleet average and six-group histogram expressions, plus plain and gzip
100,000-point `vector(1)` controls that read no DBengine samples. Every result is checked completely.

- Each query gets one warm-up, seven serial samples and four two-client batches.
- The receipt keeps all timings, headers, byte counts, compressed response bodies, the `stats=all` fields and the
  owned process's RSS and high-water readings.
- Request duration starts before connecting and ends after the final wire bytes. Client overlap does not prove
  simultaneous evaluation in Rust.
- This is a small warm baseline: two hosts, one storage tier and 16 MiB page and extent caches. It is not a
  cold-disk or high-cardinality measurement. RSS covers the whole Agent.

### Timing calibration

`calibrate.py --binary BUILD/netdata` starts a private seeded Agent for every block and alternates the two sides as
AB, BA, AB, BA. It checks the complete result and diagnostics of the frozen `cheap-constant` range control from
[the frozen baseline workload](grafana/README.md#frozen-baseline-workload) and requires zero catalogue visits and
storage readers. After one warm-up per block it records 1,000 HTTP timings per block. The receipt gives the pooled
p95 of each side, their difference and the range of the paired block differences.

- `--compare-binary` compares a second build with the same procedure.
- `--observer-cost` compares one qualification build with the footprint observer off and on.
- Keep `PROMQL_QUALIFICATION_PLAN` unset for timed runs; the tool refuses it.

### Request memory records

Build the internal-check Agent with `-DENABLE_PROMQL_QUALIFICATION=On`; the default build has no observer. Set
`PROMQL_QUALIFICATION_FOOTPRINT=1` for the Agent. After the last owner of a request releases its leases, the Agent
writes one terminal record for the HTTP transaction to its log. Join the `X-Transaction-ID` of every measured
response to exactly one valid record; a missing, duplicate, invalid or unbalanced record fails the measurement.

- `ownedPeak` measures the simultaneously live compiled, workspace, result, provider-held and accounting leases.
  `combinedPeak` adds the distinct page-cache bytes that the request pins at the same instant.
  `maximumDistinctPages` is the largest number of pages held at the same time.
- Page size is the page cache's own assumed size, including the entry overhead. A page that changes size during a
  reference invalidates the record. Use sealed input for peak comparisons.
- `regexEstimatePeak` reports the regex estimate separately. Borrowed views, observer allocations, allocator
  overhead, persistent cache contents and kernel memory are outside the two peaks.
- The peak phases are request setup (0), preparation (1), evaluation or enumeration (2), output (3) and retirement
  or delivery (4).

`PROMQL_QUALIFICATION_PLAN=1` also enables the footprint record. The trace records the matched selector sites,
label fingerprints, physical metric identities, tier spans and the first counter projection of each read. From
this directory, run `python3 qualification.py --log LOG --transaction ID --census NEW_FILE --tier 0 --tier 1` to
check the records and derive census intervals for those physical metrics. The command reports separate plan and
counter-basis hashes. `--benchmark-log` joins the transactions of a Go corpus benchmark log instead
(see [the query corpus](../query-corpus/README.md#native-promql)). Equal plan hashes alone do not prove equal stored
values.

### Reading the numbers

- Use the wire duration for the complete request that the client sees. The six server timing fields are taken
  before the final output commit, so they leave out the JSON assembly and compression of the response.
- Use runs with the observer off for latency. The observer adds overhead; `calibrate.py --observer-cost` measures
  it.
- The provider fixture's `cursor_points` and `provider_folds` count cursor reads and provider reconstruction only.
  They leave out the decoding of native page prefixes, so they do not measure the total physical work.
- Natural DBengine page boundaries depend on chart alignment, so fetched-sample totals can differ between
  processes with identical inputs. Compare read counts on the fixture's forced four-sample pages; treat counts on
  natural pages as observations.

## Results of past runs

Earlier versions of this directory kept the records of past measurement and qualification runs: the
`*-qualification.json`, `*-baseline.json` and `*-observations.jsonl.gz` files here, the `*-live.json` and
measurement files under `grafana/`, the Grafana findings, and the narrative of each run in this README. They are
in the Git history at `b67e487961`, the head of pull request 25372. To list them and to read one:

```sh
git ls-tree -r --name-only b67e487961 -- tests/promql-integration
git show b67e487961:tests/promql-integration/<file>
```

That narrative also cited qualification records of the engine harness, such as
`instant-set-qualification.json`. They are in the same history at an earlier commit:

```sh
git show 62d24e4e1c:src/crates/promql-engine/tests/promql-conformance/instant-set-qualification.json
```

When your clone does not have these commits, fetch that pull request from the Netdata repository first, with the
name of your remote for it:

```sh
git fetch origin pull/25372/head
```
