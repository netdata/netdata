# Live PromQL integration checks

The checks in this directory test the code that connects the PromQL engine to the Netdata Agent: DBengine storage,
the contexts catalogue, the C provider, the HTTP API and response delivery. The engine's own same-input checks are in
the [conformance harness](../../src/crates/promql-engine/tests/promql-conformance/README.md).

- To install an Agent and try queries by hand, use [Install and try the PromQL API](GETTING_STARTED.md).
- For the Grafana dashboards and the workload catalogue, see [the Grafana dashboard set](grafana/README.md).
- The [generated Go query corpus](../query-corpus/README.md#native-promql) checks PromQL results against values that
  it calculates from the points it sends to a stock Agent.

## Run the checks

One command runs every check of this directory. From the repository root:

```bash
python3 -m pytest tests/promql-integration --promql-agent=BUILD/netdata
```

The run needs pytest 9.0 or later. `pytest.ini` sets `minversion`, so an older pytest stops with a message.

The run needs a set of inputs. When an input is missing, the tests that need it are skipped, and pytest shows the
reason. Use `--promql-require all` to make a missing input fail the run:

```bash
python3 -m pytest tests/promql-integration --promql-agent=BUILD/netdata --promql-require all
```

When an input is present but cannot be used, its tests fail. For example, an Agent that does not know the test entry
`-W promql-http-fixture` fails all the Agent tests with the reason.

| Input | What it is | Where the run finds it |
|---|---|---|
| `agent` | An Agent binary [built for these checks](#build-an-agent-for-the-checks) | `--promql-agent` |
| `cc` | A C compiler | `CC`, else `cc` |
| `helpers` | The engine's query helper `promql-query-fixture` | `--promql-helpers`, else `src/crates/target/debug` |

The run does not build the query helper.

You can run the command from another directory: give the path of this directory. From this directory, give `.` as
the path, or write a path value after `=`, as in `--promql-agent=PATH`. Pytest reads the options of this directory
only after it finds the tests. Before that, without a path argument, it takes a separate value that is an existing
path as the tests to run, and then stops at the unknown option.

### What runs

| Test | Needs | What it checks |
|---|---|---|
| `test_agent.py::test_storage[CODEC-PHASE]` | `agent` | DBengine storage, the provider, the API and delivery, in five phases per codec |
| `test_agent.py::test_live[CODEC]` | `agent` | The ordinary HTTP server over collected DBengine data |
| `test_c_probes.py::test_backing` | `cc` | The backing I/O of `src/web/api/promql/backing.c`, sparse offsets above 2 GiB |
| `test_c_probes.py::test_checkpoints` | `cc` | The checkpoint and backing owners, with controlled allocation and I/O failures |
| `test_c_probes.py::test_journal_lookup` | `cc` | [Journal metric lookup](JOURNAL_METRIC_LOOKUP.md) in `src/database/engine/demand.c` |
| `test_c_probes.py::test_journal_pages` | `cc` | [Journal page search](JOURNAL_PAGE_SEARCH.md) in `src/database/engine/demand.c` |
| `grafana/test_workloads.py` | `helpers` for two tests | [The Grafana dashboards](grafana/README.md), their catalogue and generator |
| `test_live.py`, `test_live_lifecycle.py`, `test_performance.py` | nothing | The Python code that starts an Agent |
| `test_driver_rules.py`, `test_python_files.py` | nothing | The rules of the driver and of the Python files |

`storage.py`, `live.py` and the four C probe files are modules. They do not have a command line.

To select tests, use `-k` or a test ID. Examples:

```bash
python3 -m pytest tests/promql-integration -k test_c_probes
python3 -m pytest 'tests/promql-integration/test_agent.py::test_storage[gorilla-read]' --promql-agent=BUILD/netdata
```

### Options

| Option | Environment variable | What it does |
|---|---|---|
| `--promql-require INPUTS` | `NETDATA_PROMQL_REQUIRE` | A comma-separated list of inputs, or `all`. A missing input in the list fails its tests. |
| `--promql-agent PATH` | `NETDATA_PROMQL_AGENT` | The Agent binary for the Agent tests. |
| `--promql-helpers DIR` | `NETDATA_PROMQL_HELPERS` | Use the query helper program in `DIR`. |
| `--promql-codecs CODECS` | none | The page codecs of the Agent tests, comma-separated. The default is `array,gorilla`. |
| `--promql-emulator 'COMMAND'` | `NETDATA_PROMQL_EMULATOR` | Run the compiled C probes with this command, for a cross compiler in `CC`. |
| `--promql-scratch DIR` | `NETDATA_PROMQL_SCRATCH` | Make the directory of each run in `DIR`. |
| `--promql-keep` | none | Keep the directory of this run. |

The C probe results are module checks with shims. They do not measure the memory accounting of the daemon.

### Run tests in parallel

Install `pytest-xdist` and add `-n` with a number of workers:

```bash
python3 -m pytest tests/promql-integration --promql-agent=BUILD/netdata -n 4
```

Each worker makes its own run directory, and each Agent listens on a port that the kernel selects. The storage
phases of one codec stay together on one worker. The driver sets `--dist loadgroup` for this. Do not give another
`--dist` value.

### Scratch and evidence

Each run makes a private directory `promql-XXXXXXXX` in the scratch root: the repository's ignored `.tmp/`, which
the run makes when it is missing. `--promql-scratch` gives another scratch root. The run deletes its directory at its
end. Use `--promql-keep` to keep it.

- Each check writes its logs, receipt, compiled probe or Agent data into a directory of its own in the run directory,
  named after the check, for example `live` and `live-2`.
- Each Agent that a run starts gets a runtime directory `run1`, `run2`, ... in the run directory. Its command pipe
  goes there. A local socket path must be shorter than 104 bytes, so the scratch root may have at most 69 bytes: a
  repository path of up to 64 bytes works with the default. With a longer scratch root, the run stops before any test
  with one message that shows the scratch root and its length. Then give a shorter one with `--promql-scratch`.
- When a test fails or you stop the run (for example with Ctrl-C), the test ends the Agent that it started before the
  run deletes the directory. A run that was killed (for example with `kill -9`) can leave its directory and its Agent;
  delete the directory when no run is active.

A failing test prints what failed and a command to run it again with `--promql-keep`. The command repeats the options
of the run that change what runs (`CC`, `--promql-agent`, `--promql-helpers`, `--promql-emulator` and
`--promql-scratch`), with absolute paths. With `--promql-keep`, the message also names the evidence directory.

The storage phases of a codec use the data of the phases before them: `write`, `read`, `census` and `append`, in this
order. `journal-order` uses its own data. When a phase fails, the later phases that need it fail with a message that
names it. A test that selects a later phase alone runs the earlier phases first.

### Continuous integration

The workflow `.github/workflows/promql-agent.yml` builds a Debug Agent with internal checks, as in the next
section, and runs `python3 -m pytest tests/promql-integration --promql-agent build/netdata --promql-require all`.
A skipped test fails the job. The same job runs the Go test `TestPromQLGeneratedCorpus` of the
[query corpus](../query-corpus/README.md#native-promql) against that Agent.

## Build an Agent for the checks

The Agent tests need an Agent with DBengine, PromQL, `ENABLE_UNITTESTS` and `NETDATA_INTERNAL_CHECKS`. The test entry
`-W promql-http-fixture`, and the cases that the storage test expects, exist only in such a build. Use a Debug build;
it also builds the Rust engine with the dev Cargo profile. From the repository root:

```bash
CFLAGS="-O1 -DNETDATA_INTERNAL_CHECKS=1 -DNETDATA_VERIFY_LOCKS=1" cmake -S . -B .tmp/promql-live-debug -G Ninja \
  -DCMAKE_BUILD_TYPE=Debug -DDEFAULT_FEATURE_STATE=Off \
  -DENABLE_PLUGIN_SCRIPTS=Off -DENABLE_DASHBOARD=Off -DENABLE_LOG2JOURNAL=Off \
  -DENABLE_DBENGINE=On -DENABLE_PROMQL=On -DENABLE_UNITTESTS=On
cmake --build .tmp/promql-live-debug --target netdata
python3 -m pytest tests/promql-integration --promql-agent=.tmp/promql-live-debug/netdata
```

Before the Agent tests start, the run asks the binary for `-W promql-http-fixture`. A build without these options
does not know it, and the Agent tests fail with that reason.

`performance.py` and `calibrate.py` measure time. For them only, and only when you need the measurement, build with
`-DCMAKE_BUILD_TYPE=Release` in another build directory.

For `qualification.py`, also configure with `-DENABLE_PROMQL_QUALIFICATION=On` (see
[Request memory records](#request-memory-records)).

## Checks without an Agent

The self-tests check the Python code that starts an Agent (launch environment, the identity check before `/exit`) and
the statistics envelope of `performance.py`.

`test_backing` compiles the production I/O owner with a small allocation and control shim. It checks sparse 3 GiB
sizing, bounded reads and writes across the 2 GiB boundary, and offset overflow.

`test_checkpoints` compiles the checkpoint and backing owners with allocation, control and I/O wrappers. Its cases
cover exact NaN, zero and integer bits, interleaved metrics, 65,537 checkpoints, the fast paths, failed allocation,
reservation, copy and write, interrupted publication, short I/O and sparse offsets above 3 GiB.

`test_journal_lookup` and `test_journal_pages` extract functions from the production sources, compile them with a
fixture and run it. When the extracted code calls a static function of `demand.c` that the extraction does not copy,
the test fails with the name of that function. Their documents describe the cases.

## Checks with an Agent

### Storage

`test_storage` runs the Agent's storage fixture (`-W promql-dbengine-storage`) in the phases `write`, `read`,
`census`, `append` and `journal-order`, as separate processes, for each codec. Each phase and codec is a test. Both
codecs run by default; `--promql-codecs array` or `--promql-codecs gorilla` selects one. Each phase must return its
exact closed set of cases, without duplicate or missing cases and without errors. Fixture timeouts enable no query
limit of the product.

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

The `census` phase identifies stored pages by reading their payload headers through the demand reader. The storage
test runs it on its fixture data. To run it on other data, use a separate private working copy with the same directory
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

`test_live` starts an isolated foreground Agent (`-W promql-http-fixture`) on a kernel-selected loopback port, with
private configuration, claim state, caches and logs. It disables unrelated collection, streaming, ML and health.
Two hosts are seeded with gauge and incremental dimensions through Netdata's fixed-clock collection path.

- Ordinary HTTP requests check fleet and host scope, exact and underscore names, gauge sums, instant and range
  averages, counter resets and rates, histogram quantiles derived with `label_replace`, form precedence, discovery,
  metric descriptions, plain and gzip 100,000-point ranges, syntax errors and explicit timeouts.
- The native initial-load checks of the hosts use private SQLite preparation and partial-scan failures, creator
  ownership, concurrent query references and cancellation of waiters.
- The test ends the Agent through its `/exit` endpoint and waits up to 90 seconds for that exact child process to
  exit; the Agent's own shutdown takes about 40 seconds. When the Agent does not exit in time, or when a check fails or
  the run is stopped, the test kills that child (after 5 seconds when it was asked to exit) and waits for it. It sends
  no signal to any other process.
- With `PROMQL_QUALIFICATION_FOOTPRINT=1` or `PROMQL_QUALIFICATION_PLAN=1` set and a qualification build, it also
  joins the request memory records to its checks.

## Measurement tools

These tools measure and record; they do not pass or fail a change. Each run writes into a new private directory under
the repository's ignored `.tmp/` and keeps its files, logs and a `receipt.json` there. The tools make `.tmp/` when it
is missing. Remove old run directories by hand. The tools find the repository from their own path, so you can run
them from any directory.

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
