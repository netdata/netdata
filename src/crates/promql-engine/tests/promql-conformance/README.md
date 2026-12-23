# PromQL conformance harness

This guide tells you how to run the harness, read a failure, add a case and refresh a stored reference.
Run every command in this guide from the crate directory, `src/crates/promql-engine`.

## What this harness is

The harness gives the same queries and data to Prometheus and to the Rust engine of this crate. Then it compares
the answers. It does not need a running Netdata Agent.

The Prometheus release is pinned. `contract.json` names it (`reference.release`, `reference.module`,
`reference.commit`) and names the Go release that builds it (`rust_frontend.reference_go`).

A passing run tells you this:

- The engine gives the same answers as Prometheus for every case that ran, apart from the recorded
  [known differences](#known-differences).
- A pass is evidence for those cases only. It is not proof for all queries and all data.
- The run uses the dev Cargo profile. A pass does not cover the release profiles.
- An answer that the engine marks "unsupported" makes its case fail, as a different answer does.

## Words used here

| Word | Meaning |
|---|---|
| reference | The answers of the pinned Prometheus that a test compares with. |
| oracle | A Go program, built from the pinned Prometheus sources, that answers queries as Prometheus does. Its sources are in `oracle/`. |
| capture | A step that runs Prometheus code and stores its answers in the scratch directory. Most captures run the oracle; some run a Go program of `capture/` against the pinned Prometheus module. |
| stored reference | A reference that is kept in a file: in `data/`, or in the [test data](#getting-the-reference). |
| replay | A step that gives the inputs of a capture or a stored reference to the engine through a helper program, and compares the answers. |
| helper program | One of the four engine programs that the harness talks to: `promql-query-fixture`, `promql-kernel-fixture`, `promql-frontend-fixture` and `promql-protocol-fixture`. Cargo builds them from this crate. |
| test group | One entry in the table `GROUPS` of `test_conformance.py`: a check, and often a capture. |
| case list | One row of the table `ROWS` of `case_lists.py`: query cases made by a Python module (most are in `cases/`), captured with the oracle and replayed with the query helper. |
| producer | A function of that module that returns cases. The row names its producers. |
| page size | The number of samples in one page of the test storage. The engine reads one sample at a time. The page size changes when the test storage loads and keeps pages. The default page sizes are 1, 17 and 1024. |
| profile | The Prometheus language options of a query: `server-default` (the options of a Prometheus server) or `upstream-tests` (the options of the Prometheus test files). Every case names its profile. |
| known difference | A case where the engine and Prometheus give different answers, recorded in `known_differences.json`. |
| tolerance | The largest difference between two numbers that the comparison accepts: the relative epsilon `1e-6` of Prometheus's own tests (see [How answers are compared](#how-answers-are-compared)). |
| strict bits | A test group or case list with `strict_bits=True` fails on a difference in the bits of a binary64 value, also when the two numbers are equal within the tolerance. |

Cargo profiles (dev, release) are called "Cargo profiles" in this guide. The word "mode" is used only for the
modes of two C programs ([C programs](#c-programs)); `request.mode` is the name of a case field.

## Run it

The reference is made on linux/amd64 only. On another machine the tests that need Go are skipped (or fail with
`--promql-require`); the tests that need only the helper programs and the test data run.

The run needs pytest 9.0 or later. `pytest.ini` sets `minversion`, so an older pytest stops with a message.

Run all the tests:

```sh
python3 -m pytest tests/promql-conformance
```

The run builds what it needs:

- the helper programs, with `cargo build --locked --features fixtures --bins`;
- the engine's static library for the C programs, with `cargo rustc --locked --lib`;
- the oracle, with `build.py`, when its sources changed since the last build.

All of these use the dev Cargo profile. A complete run takes several times longer without
[parallel workers](#run-tests-in-parallel).

The run needs a set of inputs. When an input is missing, the tests that need it are skipped, and pytest shows the
reason. Use `--promql-require all` to make a missing input fail the run:

```sh
python3 -m pytest tests/promql-conformance --promql-require all
```

When an input is present but cannot be prepared (for example, a build fails), its tests fail.

| Input | What it is | Where the run finds it |
|---|---|---|
| `helpers` | the four helper programs | built by Cargo, or `--promql-helpers` |
| `go` | the pinned Go release | a `go` command on `PATH` (any release): it is the pinned release, or it names the module cache that holds the pinned release |
| `prometheus` | the pinned Prometheus module, and the oracle built from it | the Go module cache |
| `testdata` | the PromQL test data | `NETDATA_PROMQL_TESTDATA_DIR`, else `src/go/testdata/promql` |
| `rustfmt` | the Rust formatter, for the generated Rust files | `rustfmt` on `PATH` |
| `library` | the engine's static library | built by Cargo, or `--promql-library` |
| `cc` | a C compiler; some C program tests also need gcc, g++, clang, clang++ and `nm` | `CC`, else `cc`; the others on `PATH` |

[Getting the reference](#getting-the-reference) tells you how to get `go`, `prometheus` and `testdata`.

### Run tests in parallel

Install `pytest-xdist` and add `-n` with a number of workers:

```sh
python3 -m pytest tests/promql-conformance -n 6
```

The tests that share a capture or a build stay together on one worker. The driver sets `--dist loadgroup` for
this. Do not give another `--dist` value.

### Select tests

Use `-k` to select tests by name. The test names are in [What runs](#what-runs). Five test groups run once for
each page size, as `test_group_by_page_size[pageN-NAME]`: `upstream_evaluation`, `portable_arithmetic`,
`public_hour`, `netdata_composition` and `netdata_nesting`. `-k 'test_group[public_hour]'` selects nothing; use
`-k public_hour`. Examples:

```sh
python3 -m pytest tests/promql-conformance -k 'test_group[literals]'
python3 -m pytest tests/promql-conformance -k 'public_hour' --promql-pages 17
python3 -m pytest tests/promql-conformance -k 'test_case_list[page17-frame]' --promql-pages 17
python3 -m pytest tests/promql-conformance/test_compare.py
```

To list all the tests without running them:

```sh
python3 -m pytest tests/promql-conformance --collect-only -q
```

### Options

| Option | Environment variable | What it does |
|---|---|---|
| `--promql-require INPUTS` | `NETDATA_PROMQL_REQUIRE` | A comma-separated list of inputs, or `all`. A missing input in the list fails its tests. |
| `--promql-helpers DIR` | `NETDATA_PROMQL_HELPERS` | Use the helper programs in `DIR`. Cargo does not build them. |
| `--promql-library FILE` | `NETDATA_PROMQL_LIBRARY` | Use this static library for the C programs. Give `--promql-link-libraries` too. |
| `--promql-link-libraries LIBS` | `NETDATA_PROMQL_LINK_LIBRARIES` | The native libraries of that library, as `rustc --print native-static-libs` prints them. |
| `--promql-pages SIZES` | none | The page sizes, comma-separated. The default is `1,17,1024`. |
| `--promql-scratch DIR` | `NETDATA_PROMQL_SCRATCH` | Put all scratch data in `DIR`. |
| `--promql-keep` | none | Keep the scratch data of this run. |

`NETDATA_PROMQL_TESTDATA_REQUIRED=1` has the same effect as `--promql-require testdata`.

### Limits of the driver

- The test modules run under pytest only. `python3 -m unittest` and a plain `import` of a harness module do not
  work: `conftest.py` puts the module directories on the import path (`layout.importable()`).
- `test_sre_inventory.py` imports `sre_inventory.py`, which needs PyYAML.
- A test that runs longer than 30 minutes stops its process (`pytest.ini`).
- A run that is stopped (for example with Ctrl-C) can leave its `run-*` directory. See
  [Scratch and evidence](#scratch-and-evidence).

### Continuous integration

The workflow `.github/workflows/promql-conformance.yml` does the complete run with `--promql-require all` and four
workers (`-n 4`). It uses the dev Cargo profile. It runs on each pull request, and on each push to `master`, that
changes this crate, the workspace's `Cargo.toml` or `Cargo.lock`, or the workflow.

Before the run, the job installs the pinned Go release, downloads the Go modules (see [Prometheus](#prometheus))
and fetches the test data at the pinned commit. It checks that the runner has cargo, rustc, rustfmt, cc, gcc, g++,
clang, clang++, `nm` and a sanitizer runtime. It also runs the unit tests of the engine, `go-regex` and `go-std` with `--features fixtures`.

A skipped test fails the job: the job counts the skipped tests in the JUnit report of the run.

When the job fails, read the short test summary at the end of the log of the step "Complete conformance run". The
JUnit report is the artifact `promql-conformance-junit` of the job.

## Getting the reference

The harness works offline. It never downloads Go, Prometheus or the test data. Get them once, as follows.

### Go

The reference needs the Go release in `contract.json` (`rust_frontend.reference_go`). Another Go release can
change the arithmetic and the Unicode tables of the reference.

The run needs a `go` command on `PATH`. It runs `go env` to find the Go module cache. When that `go` is the pinned
release, the run uses it. When it is another release, the run uses the pinned release from the module cache
(`golang.org/toolchain@v0.0.1-go1.27.1.linux-amd64`). With no `go` on `PATH`, the tests that need Go are skipped
with the reason "go is not installed", also when the module cache holds the pinned release.

To put the pinned release in the module cache, with a `go` of release 1.21 or later on `PATH`:

```sh
GOTOOLCHAIN=go1.27.1 go version
```

### Prometheus

The oracle module `oracle/go.mod` requires the pinned Prometheus module. Some captures also run Prometheus's own
tests, and these need the modules of Prometheus's `go.mod`. To put all of them in the Go module cache:

```sh
cd tests/promql-conformance/oracle
GOTOOLCHAIN=go1.27.1 go mod download
module="$(GOTOOLCHAIN=go1.27.1 go list -m -f '{{.Dir}}' github.com/prometheus/prometheus)"
requirements="$(mktemp -d)"
cp "$module/go.mod" "$module/go.sum" "$requirements"
(cd "$requirements" && GOTOOLCHAIN=go1.27.1 go mod download)
cd -
```

The run builds the oracle with `build.py` when its sources changed since the last build. The build is offline
(`GOPROXY=off`) and checks the module cache with `go mod verify`. It also runs the oracle's Go tests. You do not
need to run `build.py` yourself. To do it, put the pinned Go first on `PATH`, because `build.py` uses the `go` on
`PATH` and refuses another release:

```sh
PATH="$(GOTOOLCHAIN=go1.27.1 go env GOROOT)/bin:$PATH" \
  python3 tests/promql-conformance/build.py --mod-cache "$(go env GOMODCACHE)"
```

### Test data

Large stored references are in the `promql` directory of the repository `netdata/testdata`. The CI workflow pins
the commit to use. To get that commit into the default place, `src/go/testdata`:

```sh
git clone --filter=blob:none --no-checkout https://github.com/netdata/testdata ../../go/testdata
git -C ../../go/testdata sparse-checkout set promql
git -C ../../go/testdata checkout "$(sed -n 's/^ *ref: \([0-9a-f]*\).*/\1/p' ../../../.github/workflows/promql-conformance.yml)"
```

Git ignores `src/go/testdata`, so the clone does not show as a change. To use a test data directory in another
place, set `NETDATA_PROMQL_TESTDATA_DIR` to its `promql` directory.

The file `testdata.sha256` holds the SHA-256 of each test data file. The test group `testdata_digests` compares
them.

## What runs

The run has five kinds of test.

| Test name | Defined in | What it does |
|---|---|---|
| `test_group[NAME]` | `GROUPS`, `test_conformance.py` | Runs one test group. |
| `test_group_by_page_size[pageN-NAME]` | `GROUPS`, `test_conformance.py` | Runs one test group that replays queries, at page size N. |
| `test_case_list[pageN-ROW]` | `ROWS`, `case_lists.py` | Replays one case list at page size N. |
| tests in `test_c_programs.py` | `PROGRAMS`, `MODES`, `ROWS` there | Builds the C programs in `c/` and runs them. |
| tests in the other `test_*.py` files | those files | Unit tests of the harness itself. |

### Test groups

Each test group states the number of cases it compares (`cases` in `GROUPS`). When a check compares another
number, the test fails. The groups, by kind:

| Kind | Test groups | Helper program |
|---|---|---|
| Prometheus's own test files | `upstream_inventory`, `selector_extraction`, `upstream_evaluation`, `upstream_lexer`, `upstream_parser` | query (`upstream_evaluation`), frontend (`upstream_lexer`, `upstream_parser`), none (the other two) |
| Parser and text tables | `literals`, `parser_cases`, `float_literals`, `float_text`, `regex_cases`, `histogram_annotations` | frontend |
| Value kernels, one function at a time | `histogram`, `trim`, `histogram_functions`, `histogram_statistics`, `numerical`, `numerical_bits`, `classic`, `classic_mutation`, `classic_replay`, `go_sort`, `selection_order`, `ratio_sampler`, `portable_arithmetic` | kernel (`portable_arithmetic` also query and frontend) |
| Requests and protocol text | `precision`, `public_hour`, `protocol_primitives`, `protocol_api_limits` | query, protocol |
| Netdata-shaped queries | `testdata_digests`, `netdata_composition`, `netdata_nesting`, `preprocessing_flags` | query (`testdata_digests`: none) |
| Generated Rust files | `generated_regex_tables`, `generated_histogram_bounds` | none |

Notes on some groups:

- `upstream_evaluation` replays every query of the Prometheus test files (`promql/promqltest/testdata` in the
  Prometheus module). `upstream_inventory` checks that these files are the pinned ones.
- `numerical_bits`, `classic_mutation`, `classic_replay`, `portable_arithmetic`, `public_hour`,
  `netdata_composition` and `netdata_nesting` use strict bits.
- `protocol_primitives` does not run the `time_param` and selector `batch` cases of its reference. These are
  cases of the caller, not of the engine. The group does not test an HTTP router.
- `netdata_nesting` compares with answers of a changed oracle. That oracle reads every Go map that builds a
  result in first-insertion order, which is the engine's rule (see
  [How answers are compared](#how-answers-are-compared)).
- `generated_regex_tables` and `generated_histogram_bounds` compare the generated files under `src/` with what
  their generators make now. `refresh.py` writes them.
- Some captures record Go functions that the engine does not have, because PromQL does not use them. The checks
  do not replay these cases:
  - `classic` compares only `almost.Equal`. `classic_replay` and `classic_mutation` replay the classic bucket
    steps of its capture through the classic kernels of the engine.
  - `histogram` does not replay the copies of integer histograms, or the targets that `ReduceResolution`
    refuses.
  - `regex_cases` does not compare `SubexpIndex`.

### Case lists

A case list is a set of query cases with their data. Its module makes the cases: most modules are in `cases/`;
`case_capture` and `netdata_scalar_arguments` are in the harness directory. The oracle answers the cases
(`oracle --cases`), and the query helper answers them at each page size. Each row of `ROWS` states:

- `module` and `producers`: the module and its producers;
- `cases`: the number of cases. A different number fails the test. Some rows are made in a loop over a dict, for
  example `{"zero": 220, ...}.items()`; there the number is the value of the dict entry;
- `ordered`, `exact_numeric` and `strict_bits`: how the answers are compared;
- `inputs`: other captures that the producers read;
- `page_sizes`: the only page sizes of the list. When the row does not state it, the list runs at each page size of
  the run;
- `construction_errors`: with `False`, a case that Prometheus cannot parse or prepare stops the capture with an
  error, so that a list of valid queries does not gain an invalid one without notice.

The query helper ends when the engine panics or stops with an internal error. Then the case that it was asked fails
("stopped"), and a new helper program answers the other cases. When a list stops the helper more than 100 times at
one page size, the test fails with an error.

Some cases inject storage faults, to test how the engine handles a failing storage callback. The oracle injects
the same faults into Prometheus.

The oracle reads the cases from a file in the JSON Lines format: one JSON object on each line. Each line ends with
a newline, the last line too. The input has two kinds of lines:

- A dataset line: `{"op":"dataset","dataset_id":ID,"dataset":{...},"faults":{...}}`. It gives a dataset and its
  storage faults, and it makes this dataset the current dataset. `ID` is a string. It must not be empty, and the
  file must not use it again for another dataset line.
- A request line: `{"op":"request","dataset_id":ID,"request":{...}}`. `ID` must be the id of the current dataset,
  that is, of the last dataset line before this line.

Each line has exactly these keys. The oracle stops with an error for an unknown key, an unknown `op`, a request
for another dataset than the current one, or a last line without its newline. An empty file has no cases.

The harness writes one dataset line for each different pair of dataset and faults. The requests that use this
pair come after it. So a dataset with two different sets of faults is on two lines.

The oracle writes its answers in the same format, one line at a time:

1. A header line: `{"op":"header","schema_version":4,...}`. The other keys tell where the answers come from: the
   Prometheus module and commit, the Go version, OS and architecture, and the Unicode version.
2. One answer line for each request, in the order of the input: `{"request":{...},"result":{...},"stats":{...}}`.
   `request` is the request as the oracle read it, with its default values. `result` is the answer of Prometheus.
   `stats` is the sample statistics of Prometheus for the query:
   `{"total_queryable_samples":N,"samples_read":N,"peak_samples":N}`. An answer that is a construction error
   has no `stats`, because the query did not run. An execution error has `stats`.
3. An end line: `{"op":"end","cases":N}`. `N` is the number of answer lines.

The answers are not complete when the end line is not there, when `N` is not the number of requests, when the
last line has no newline, or when a line comes after the end line. The oracle writes no end line when it stops
with an error. The capture then fails. The comments in `oracle/cases.go` give the details.
`oracle/wire/types.go` defines the request, dataset and result objects.

Before version 3, each answer line also had the syntax trees of the query and an evaluation header. Nothing
compared them, and they were a large part of the file. Version 3 answer lines had no `stats`. The harness reads
only version 4: it refuses the answers of an older oracle. The stored file `data/public-hour-originals.json` still
has them. It uses the earlier format, with all answers in one JSON document.

The harness writes and reads these files one line at a time, so a long case list does not use much memory. A
capture directory holds the input (`inputs.jsonl`), the request ids in the order of the list (`order.json`) and
the answers (`original.jsonl`).

### C programs

`test_c_programs.py` compiles each program in `c/` with `cc` (C11, warnings are errors) against the engine's static
library, and runs it.

- A program must exit 0 and print its summary line. Some programs are measurements: the test checks only their
  assertions, not the numbers they print.
- `embedding_rows.c` is a table: each of its rows is one test.
- `c_embedding.c` and `output_label_capacity.c` have modes. Each mode is one test, and `MODES` pins the number of
  lines it prints.
- `c_embedding.c` is also checked through `c_embedding.py`: the exported symbols, the Rust and C layouts of the header
  types, one build per installed compiler (gcc, g++, clang, clang++) and a sanitizer build.
- `test_panic_abort_does_not_compile` checks that the crate does not build with `panic=abort`.

A fixture that replaces the values of the default C provider must replace them in every callback that returns a
point: `cursor_next` and `cursor_window_next`. The header requires a replay to return the bits that `next` returned,
and the engine reads points through both.

## How answers are compared

Each test group has a check, which states what it compares. The query comparisons (case lists,
`upstream_evaluation` and the other query groups) use `compare.py`. `compare.py` applies these rules;
`contract.json` (`numerical_contract`) states them.

- **Exact fields.** Labels (as bytes), timestamps, sample types, series membership, strings, the warning and info
  sets and errors must be equal.
- **Numbers.** Numbers use the tolerance of Prometheus's own tests (`util/almost.Equal`, relative epsilon `1e-6`).
- **Exact numbers.** A case with `exact_numeric` compares numbers exactly. Set it for boolean, count and other
  discrete results. With `exact_numeric="analyze"` (the default of a case list), the oracle decides for each
  query (`oracle --analyze`).
- **Bits.** The comparison reports every difference in the bits of a binary64 value. Only a test with strict bits
  fails on it.
- **Row order.** Range results are always compared in order. An instant result is compared in order only when its
  case is `ordered`. Prometheus builds some results from a Go map, so their order can change from run to run. At
  those places the engine uses first-insertion order (`DESIGN.md`, section 9).
- **Repeated rows.** Prometheus can return two rows with the same labels. The comparison keeps each occurrence and
  compares how many there are.
- **Unsupported.** When the engine answers "unsupported", the case fails.

### Sample statistics

Each case list and the test group `upstream_evaluation` also compare the sample statistics of the engine with those
of Prometheus. For a case list, the oracle gives the statistics of Prometheus (`stats` in its answer lines). For
`upstream_evaluation`, the capture gives them (`stats` in the lines of `evaluation.jsonl`): Prometheus runs each
query again on the same dataset that the engine gets. The query helper gives the statistics of the engine
(`observations.statistics` in its answer lines). There are three numbers:

| Number | Prometheus | Engine | Part of the verdict |
|---|---|---|---|
| total queryable samples | `totalQueryableSamples` | `total_queryable_samples` | yes, exact |
| samples read | `samplesRead` | `samples_read` | yes, exact |
| peak samples | `peakSamples` | `peak_samples` | no: the run only counts the equal cases |

The engine defines the peak samples in its own way, so the run does not judge them.

The other test groups do not compare statistics. Most of them do not run queries. Six groups run queries, but
their references do not have the statistics of Prometheus. `precision`, `public_hour`, `netdata_composition` and
`netdata_nesting` compare with stored references. `portable_arithmetic` and `preprocessing_flags` compare with the
output of capture programs of their own, which do not write statistics.

The run compares the statistics of a case only when all of these are true:

- the answer of the case passes;
- the answer is a success, not an error;
- the case has no storage faults;
- the case is not recorded under class `R`, and the replay did not find it varying.

An answer is an error when its `kind` is `error`: in the answer of the oracle, and in the answer of the query
helper. When the answer passes, both have the same error. The run does not compare the statistics of an error,
because each engine counts the samples until it stops, and the two engines stop at different points. The Agent
also gives statistics only with a successful answer: an error response of its PromQL API has no `stats`.

This applies at each page size. `upstream_evaluation` has no storage faults and no case of class `R`.

Each answer of a query that ran must have its statistics, also when the run does not compare them. A query ran
when its answer is a success, "unsupported" or an execution error. In the answers of the oracle, a construction
error has no `stats`. In the answers of the query helper, a parse error and a range query of a wrong type have no
`observations`, because the query did not run. A construction error that the engine finds while the query runs has
`observations`, so it must have the statistics too. An answer without them stops the test with an error: the
helper program or the oracle is older than the harness.

A test fails when the total or the samples read of a compared case are not equal and `known_differences.json` does
not record the case for its statistics. A test also fails when a recorded case is now equal, or when it differs in
other numbers than its class names. `known_differences.json` has no record for `upstream_evaluation`: a different
number fails its case, as a different answer does.

A case list and `upstream_evaluation` must compare at least one case at each page size. When a case list can
compare none, its row in `ROWS` gives the reason in `statistics_exempt`. A test fails when a list without this
reason compares no case, and when a list with this reason compares cases. `logical_bucket` is the only row with a
reason: each of its cases is an error answer. `upstream_evaluation` has no row and no reason: when it compares no
case, `query.statistics_verdict` raises an error and the test stops.

## Known differences

`known_differences.json` records the cases of each case list where the engine and Prometheus give different
answers. The file has three objects:

- `classes`: one entry for each class of difference, with a description and an example query.
- `lists`: for each case list, the ids of its failing cases, by class.
- `statistics`: the differences of the total queryable samples and of the samples read (see
  [Sample statistics](#sample-statistics)). It has its own `classes` and `lists`, with the same form. Each class also
  names its `figures`: a list with `total_queryable_samples`, `samples_read` or both, in this order. Each case of the
  class must differ in exactly these numbers.

A class can also have two regular expressions (Python `re.search`):

- `difference`: how its cases differ. The harness describes each failing case in parts, for example
  `refused: streaming evaluator does not cover this expression`, `labels of the rows`, `value: float` or
  `place of the warnings: ...` (`difference.py`). The expression must match each part.
- `request`: which requests it is about. The text is the profile, the mode and the query, for example
  `upstream-tests range sort(m)`. Only the [search with generated queries](#generated-queries) and the failure
  messages use it, to find the class of a case that is not recorded.

A case list passes when its failing ids are equal to the ids recorded for it. A test fails when a new case fails,
and also when a recorded case passes. The failure message names the ids. It also groups the new ids by their
difference and names the class that fits.

A recorded case whose class has `difference` also fails when it differs in another way. So the record does not hide
a second difference of that case. There are limits: the harness cannot see a second difference that has the same
description. For a class without `difference` (`E3`, `N11`, `F` and `R`) it accepts each wrong answer, but not a
case that stops the engine or gives an answer that cannot be read. For a case in `statistics` it checks which numbers
differ, but not their values.

The classes, in short. The description in the file is the full text.

| Class | Where the answers differ |
|---|---|
| `E3` | Label sets built to share one 64-bit hash. |
| `E4` | A failed selection in a function's matrix argument after an earlier argument warned: Prometheus also returns that warning. |
| `N8` | Two errors in one query (storage faults, equal label sets, a NaN parameter, a parenthesized raw matrix in a range query): both fail, but with different errors. Without a storage fault, this needs several steps (of the query or of a subquery), or a range function with a scalar operand. |
| `N11` | The order of the groups of an aggregation over several steps, when a series has no point on the grid, or when a series of a subquery gets its first point at a later step. Also the place of a row that a minus or a label function joins, when its first member gets its first point at a later step. |
| `F` | Storage faults: they fire at different points, because the two engines read the storage at different points. |
| `R` | Prometheus's own answer changes from run to run. These cases are not part of the verdict. |

The `E` and `N` classes are engine differences of one kind: the letter and the number only identify a class, and
there is no `E1`, `E2`, `E5`, `N1`, `N2`, `N3`, `N4`, `N6`, `N7`, `N9` or `N10`. They wait for a fix in the engine. Class `F` is a
limit of the harness: its faults are keyed to the storage calls of Prometheus. Class `R` comes from Prometheus.

The `statistics` record has no class now: every compared total and every compared number of samples read is equal to
that of Prometheus. As for the answer classes, the letter and the number only identify a class. The names `S1` and `S2` were used before. Do not
use them again.

When a case starts or stops failing, the replay asks the oracle again for that case, up to 24 times
(`RECHECKS` in `case_lists.py`). A case that passes against one answer of Prometheus and fails against another is
varying. The test shows a warning that names it: add it under `R`.

To record a difference:

1. Find the cause. When the engine is wrong, fix the engine.
2. When the difference stays, add the id under its class in `lists`. Use an existing class when its description
   fits.
3. For a new kind of difference, add a class with a description and an example. `test_conformance.py` refuses the
   file when a class has no description, when a list uses a class that is not described, or when a class is not
   used. Add `difference` when the cases of the class differ in one way.

After an engine fix, the message of the failing list gives the ids to remove ("listed cases now pass"). Remove them.
Remove a class from `classes` when no list uses it. This command gives the ids for the lists of generated queries:

```sh
python3 -m pytest tests/promql-conformance -k 'test_case_list and (page17-generated or generated_findings)'
```

A difference of the total queryable samples or of the samples read is recorded in the same way, in `statistics`. The
replay also refuses an id in `statistics` that the list never compares: an id that is not a case of the list, an id
with storage faults, an id whose answer is an error, or an id that the answer record has.

## Add a case or a case list

To add cases to an existing case list:

1. Add the cases to a producer of the row's module, or add a producer and put its name in the row's `producers` in
   `case_lists.py`.
2. Give each case a unique `id`. Each case has a `request` (`id`, `query`, `profile`, `mode` and the times) and a
   `dataset`.
3. Run the case list. The test fails with "expected N cases, compared M".
4. Set `cases` in the row (or its dict entry) to the new number.
5. Run the case list again. Look at each failing case, as [Known differences](#known-differences) tells you.

```sh
python3 -m pytest tests/promql-conformance -k 'test_case_list and frame'
```

To add a case list, add a `Row` to `ROWS` with its module, producers and number of cases. To add a test group, add
a `Group` to `GROUPS`. Its check returns a `verdict.Verdict`. A group with strict bits must build its verdict with
`Verdict.from_report`.

### Case format

A case is a JSON object with a `request`, a `dataset` and optional `faults`. The oracle reads this format, and the
case lists send it to the query helper. `oracle/wire/types.go` defines it; `oracle/main.go` sets the defaults.

| Field | Meaning |
|---|---|
| `request.id` | A unique, non-empty id. |
| `request.query` | The expression as text. Use `request.query_bytes` (base64) instead for bytes that are not text; never both. |
| `request.profile` | `server-default` or `upstream-tests`. |
| `request.mode` | `instant`, with `time_ms`; or `range`, with `start_ms`, `end_ms` and `step_ms` (milliseconds). |
| `request.lookback_ms` | Optional. 0 or absent means 5 minutes. |
| `request.subquery_step_ms` | Optional: the step of a subquery without one. 0 or absent means 1 minute. |
| `request.delayed_name_removal` | Optional. Absent means the profile's setting: on for `upstream-tests`, off for `server-default`. |
| `dataset.schema_version` | `1`. |
| `dataset.series` | A list of series, each with `labels` (a list of `{name, value}`, both base64) and `points`. A label may have an empty value; the oracle then drops it, as a TSDB does on append. Without such labels, two series must not have the same labels. |
| point | `time_ms`, `kind` (`float`, `histogram` or `float_histogram`) and one payload of that kind. The times of a series increase strictly. |
| `float` | 16 hexadecimal digits: the bits of the binary64 value. |
| `faults` | Storage faults, keyed by selector name, or by `name/<value of label z>` for one series; `caseFault` in `oracle/cases.go` lists the fields. |

The oracle also sets a sample limit of 10,000,000 and a timeout of 1 minute for each query. These are settings of
the harness, not of the engine.

Rules:

- Never change a reference to make the engine pass. A reference comes only from Prometheus.
- Set `exact_numeric` for a result that is boolean or discrete. Test the complete expression around a threshold,
  not only the number below it.
- Set `ordered` only where Prometheus defines the row order.

## Generated queries

`cases/generated_cases.py` makes random queries that have correct types, over the twelve small datasets of
`cases/generated_data.py`. A case depends only on its seed and its number: the id `2:5510` is case 5510 of seed 2.
Two case lists and one command use them:

- The case list `generated` has 20,000 cases of one seed. It runs at page size 17 only.
- The case list `generated_findings` has the smallest query for each difference that a search found. It keeps the
  corrected ones too, so that they do not come back.
- `generated.py` compares as many other cases as you want.

Search after a change of the evaluator. Use a new seed each time:

```sh
python3 tests/promql-conformance/generated.py --seed 3 --cases 500000
```

This takes two to four minutes with 8 processes, and less than 1 GB of memory. The command writes no large files. It
builds the helper programs, or uses those of `--helpers DIR`. It prints:

1. the number of failures for each recorded class;
2. each other kind of failure (`NO CLASS`), with a shrunk case for each form of query: the query, the request, the
   data and both answers.

The exit status is 1 when a failure has no recorded class and occurs again each time. The search finds the class from
the description of the difference and the request. So a new defect that looks like a recorded class counts as that
class. Look at the counts: a class that grows much can hide something. In 1,000,000 cases `N8` has fewer than 10
failures, and the other classes none.

A case is "not judged" when Prometheus gives different rows from one run to the next and the engine gives other
rows again. This occurs when values are equal and Prometheus reads a Go map. A case is also not judged when
Prometheus never answers it: its `changes()` and `resets()` do not end when a series has a float and a histogram at
one time.

To look at one case again, also one of the case list:

```sh
python3 tests/promql-conformance/generated.py --case 3:1234
```

It prints the case, then the shrunk case. The shrinker (`shrink.py`) removes parts of the query, the request and the
data while the answers differ in the same way in each of 24 tries.

To make a finding permanent:

1. Find the cause. One cause can have several forms: look at all of them.
2. Add the shrunk query to `cases/generated_findings_cases.py`, with a name that says what it checks and data that is
   easy to read. Set `cases` in the row `generated_findings`.
3. Run the list. When the engine is not corrected now, record the id (see [Known differences](#known-differences)).

When the generator, a dataset or the function table of the engine changes, the ids name other cases. The case list
then stops with an error that gives the new digest:

1. Remove the ids of the list `generated` from `known_differences.json`, those of `statistics` too.
2. Put the new digest in `SHA256` in `cases/generated_cases.py`.
3. Run the list a few times and record the ids that it prints. The warning names the ids for class `R`.
4. Do a search with some 100,000 cases, to see that the change finds what the old generator found.

The case list has the first cases of the seed, so more cases (`CASES`) keep the ids.

## Refresh a stored reference

`refresh.py` makes a stored reference, or a generated Rust file, again from the pinned sources. It compares the
result with the stored file. No test runs it. To list what it can make, the files of each one and its rule for
"equal":

```sh
python3 tests/promql-conformance/refresh.py --list
```

| Use | Command | What it does |
|---|---|---|
| compare | `refresh.py NAME DIR` | Writes the result into `DIR` and compares it. Exit 0 means equal. |
| write | `refresh.py NAME --write` | Replaces the stored files of `NAME`: all of them or none. |

Compare first. `DIR` must be outside the harness, `src/` and the test data, and must not hold the files that
`NAME` makes. Example:

```sh
python3 tests/promql-conformance/refresh.py literal-cases "$(mktemp -d)"
```

Write only when the pinned sources change, or when a stored reference must hold more cases. A file
in the test data needs `--testdata` too. Then `refresh.py` prints the new line for `testdata.sha256`. Put that line
in the file, and put the new file in the `netdata/testdata` repository.

`refresh.py` finds Go, the module cache, the oracle and the test data as the test run does. Run it where the test
run passes.

## Scratch and evidence

The harness writes all scratch data below `src/crates/target/promql-conformance`. `--promql-scratch` moves it.
`cargo clean` deletes it.

- Each run writes its captures, builds and evidence into a directory `run-*` there. The run deletes that
  directory at its end. Use `--promql-keep` to keep it. A run that was stopped can leave its `run-*` directory;
  delete it when no run is active.
- These stay between runs: the oracle and its build stamp, the Go build cache (`go-build`), the copy of the Go
  root (`goroot-*`), the lock file of the inputs and the target directory of the `panic=abort` check.
- Some captures copy the Prometheus sources into the run's directory and build them there. These builds use
  `-trimpath`, so the Go build cache does not keep a new copy of the same packages for each run.

A failing test prints what failed, the counts and a command to run it again with `--promql-keep`. The command
repeats the options of the run that change what runs (`--promql-helpers`, `--promql-library`,
`--promql-link-libraries`, `--promql-scratch` and the page size). With `--promql-keep`, the message also names the
evidence directory.

Example: a case list fails at page size 17.

1. The message names the failing ids and gives the command:

   ```text
   frame at page size 17: 1 cases fail that known_differences.json does not list with this difference:
   ['frame-map-ticks16']; 0 listed cases now pass: {}. [no class] value: float: ["frame-map-ticks16"]. Run it again
   keeping the evidence: python3 -m pytest tests/promql-conformance/test_conformance.py
   -k 'test_case_list[page17-frame]' --promql-pages 17 --promql-keep
   ```

2. Run that command. The message now also names the evidence directory, for example
   `.../run-ttvgbquz/list-frame-replay-w49diadx/case-list-replay-_fa11ccb/page17`. It holds the requests sent to
   the query helper (`requests.jsonl`), its answers (`candidate.jsonl`), its error output (`candidate.stderr`) and
   `report.json`. Each new helper program after a stop has its own three files, with a number in the name.
3. In `report.json`, read these fields:
   - `new_failures`: the failing ids that `known_differences.json` does not list; `now_passing`: the listed ids that
     pass now;
   - `differences`: for each failing id, how the answers differ, in words (see
     [Known differences](#known-differences));
   - `semantic_failures`: for each failing id, where the answers differ, for example
     `{"frame-map-ticks16": ["row[0].point[2].float"]}` (row 0, point 2, the float value);
   - `bitwise_differences`: the bits of each differing binary64 value, for example
     `{"id": "frame-map-ticks16", "path": "row[0].point[2].float", "reference": "4008000000000000",
     "candidate": "4010000000000000"}` (Prometheus gives 3, the engine gives 4);
   - `open`: the ids that the engine answered "unsupported", each with its reason (base64);
     `unsupported_reasons`: those reasons as text, counted; `varying`: the ids found
     [varying](#known-differences);
   - `statistics`: the [sample statistics](#sample-statistics) of the replay: `compared` (the number of compared
     cases), `equal` (for each of the three numbers, the number of compared cases where it is equal),
     `not_compared` (the other cases, by reason: `answer`, `fault`, `R`, `error`), `new_failures` and
     `now_passing` (as above, for the total and the samples read);
   - `statistics_differences`: each compared case whose total or samples read are not equal, with the three numbers of
     Prometheus and of the engine, in the order total, read, peak, and with `figures`, the names of the judged numbers
     that differ. `null` means that one side has no statistics.

A case list can also fail on its statistics. Then the message names the ids, and for the first 10 new ones it
gives the query, the profile, the time, the dataset and the two values of each judged number that differs. For
example:

```text
frame at page size 17: statistics: 1 cases whose total_queryable_samples or samples_read differs from Prometheus's in
a way that the "statistics" record of known_differences.json does not list: ['frame-map-ticks16']; 0 listed cases are
now equal: {}. First new ones: frame-map-ticks16: 'rate(m[4s])' (server-default, instant at 4000 ms, dataset-3):
total_queryable_samples: Prometheus 48, engine 37. Run it again keeping the evidence: ...
```

The dataset name, here `dataset-3`, is the name of the dataset line in the `inputs.jsonl` of the capture and in the
`requests.jsonl` of the replay.

A failing test group gives the same command. Its evidence directory holds the files of its check.

Each test of a test group or case list writes the counts `cases`, `failing` and `bit_differences` to its JUnit
properties. A case list and `upstream_evaluation` also write `statistics_compared`, and `total_equal`, `read_equal`
and `peak_equal`: the number of compared cases where each number of its sample statistics is equal. Add
`--junitxml FILE` to keep them.

## Files

The harness directory, by role:

| Path | Role |
|---|---|
| `conftest.py` | The pytest driver: options, inputs, skip and fail rules, scratch. |
| `layout.py` | Where the harness files are. It puts the module directories on the import path. |
| `test_conformance.py` | The table of test groups, and the tests of the case lists. |
| `case_lists.py` | The table of case lists, and their capture and replay. |
| `known_differences.json` | The recorded differences of the case lists. |
| `test_c_programs.py` | The table of C programs and their tests. |
| `refresh.py`, `generated.py`, `build.py`, `c_embedding.py`, `sre_inventory.py` | The five tools with a command line (see below). |
| `compare.py`, `query.py`, `verdict.py`, `reference_json.py`, `case_capture.py`, `upstream_capture.py` | Libraries: comparison, query replay, verdicts, stored references, the captures of case lists and of Prometheus's tests. |
| `difference.py`, `shrink.py` | How a failing answer differs, in words; and the shrinker of generated cases. |
| other modules in the harness directory | The checks, captures and reference readers of the test groups. The entry of a group in `GROUPS` names its modules (`module("...")`); most have the name of their group. |
| other `test_*.py` | Unit tests of the harness. |
| `cases/` | Case generators: most modules of the case lists, and their helpers. |
| `c/` | The C programs. |
| `data/` | Small stored references and input lists, read by path. |
| `oracle/` | The Go module of the oracle. `oracle/wire/types.go` defines the case format (see [Case format](#case-format)). |
| `capture/` | Go programs, test overlays and templates that the captures use. |
| `contract.json` | The pinned reference, the profiles and the numerical contract. |
| `testdata.sha256` | The SHA-256 of each test data file. |
| `pytest.ini` | pytest settings. |
| `DESIGN.md` | The design decisions and contracts of the engine. |
| `CONTROL_POLLING.md` | The places where the engine checks for a cancellation or a deadline. |

The five tools:

| Tool | Use |
|---|---|
| `refresh.py` | Makes a stored reference or a generated file again. See [Refresh a stored reference](#refresh-a-stored-reference). |
| `generated.py` | Compares many generated queries, or shows one. See [Generated queries](#generated-queries). |
| `build.py` | Builds the oracle. The test run calls it. |
| `c_embedding.py` | Checks a static library that was built another way (for example, a release build) with real C and C++ callers. It builds no library. Run `python3 tests/promql-conformance/c_embedding.py --help`. |
| `sre_inventory.py` | Makes a private list of expressions from private infrastructure sources. Its output stays private. Run `python3 tests/promql-conformance/sre_inventory.py --help`. |

`../../IMPORT.json` records the original import of this crate into the Netdata repository. It is a record of
that one time. Many of its paths do not exist now. The qualification record of the move into `src/crates` is in
the history (see below for how to fetch that commit):

```sh
git show 62d24e4e1c:src/crates/promql-engine/tests/promql-conformance/extraction-qualification.json
```

## Related documents and history

- [DESIGN.md](DESIGN.md): the design decisions and contracts of the engine.
- [CONTROL_POLLING.md](CONTROL_POLLING.md): the places where the engine checks for a cancellation or a deadline.
- `contract.json`: the pinned reference, the profiles and the numerical contract.
- [The crate's README](../../README.md).
- [PromQL integration tests](../../../../../tests/promql-integration/README.md): tests with a running Agent.

The old guide is the earlier version of this file. It holds the records of past qualification runs: the counts,
measurements and qualification results of each engine change. To read it:

```sh
git show b67e487961:src/crates/promql-engine/tests/promql-conformance/README.md
```

When your clone does not have that commit, fetch it from the Netdata repository first, with the name of your
remote for it:

```sh
git fetch origin pull/25372/head
```
