# PromQL engine instructions

This directory is part of the Netdata repository. Follow the root [AGENTS.md](../../../AGENTS.md) and its
shared SOW lifecycle; use the active Netdata SOW for engine/integration changes. Retained standalone SOW
workspace state is private and does not define another source authority.

## Scope

This crate owns the PromQL frontend and evaluator, the Prometheus HTTP API over them, the interface with the Agent's C
code, and the conformance suite. The Agent supplies contexts metadata, paged retained samples and the delivery of the
answer.

The [boundary with the Agent](tests/promql-conformance/DESIGN.md#the-boundary-with-the-agent) is one call. Keep it one:
the crate exports `netdata_promql_respond` and nothing else.

- You MUST define every type and function that C and Rust share in `src/agent/interface.rs` only. The build makes the C
  header from it: never write or edit a header.
- You MUST keep C handles, callbacks and calls of C inside `src/agent`, and the HTTP API (form, status codes, JSON)
  inside `src/http`. `frontend/http.rs` only parses the text of a time, a duration or a limit.

Before changing the frontend, the evaluator, the HTTP API, the interface or the statistics, or claiming compatibility,
read [the conformance workflow](../../../.agents/skills/tests-promql-conformance/SKILL.md) and the affected contracts.
Use the Netdata root's review and approval rules; source moves do not requalify historical binaries.

## Source layout

`src/` is arranged by role.

- `frontend/`: lexer, parser, AST, validation, number literals.
- `model/`: values, points, owned results and output, sample labels, label sets with their hashing and encoding,
  annotations.
- `plan/`: query time, bounds, catalog, preparation and scopes; evaluation rules, preprocessing, series and group
  descriptors.
- `eval/`: `execution/` (`CompiledQuery`, the planner and operator graph under `operators/`, scalar operators),
  `series/` (series readers and cursors), instant selection and its histogram statistics, matrix reading.
- `functions/`: kernels by kind: `aggregate/`, `binary/`, `range/`, `info/`, `temporal_quantile/`; single files for
  `absent`, label functions, `mad_over_time` and the functions of one sample (`pointwise.rs`, `float.rs`).
- `histogram/`: native and classic histogram values and kernels.
- `storage/`: the provider interface and its point cursor, control, and the bounds the engine puts on what it reads.
- `base/`: observations (counts, timers, executions), statistics. `support/`: compensated sums, position
  index.
- What reproduces Go rather than PromQL is in [go-compat](../go-compat), in crates that must not depend on the engine:
  `go-regex` (regexes and the label matcher built on them) and `go-std` (math, number text, sorting, dates).
- `http/`: the Prometheus HTTP API, from the bytes of a request to its JSON. `agent/`: the boundary with the Agent:
  `interface.rs` (what C sees), `reader.rs` (the Agent's data as the engine's storage), `mod.rs` (the call and the panic
  containment). `../build.rs` makes the C header.
- `testing/`: test storage, owned samples, fixtures and the helper programs' JSON codec.
  `bin/`: the harness helper programs.
- A test file sits beside the module whose private items it uses; crate-level tests are in `testing/`.
- Visibility: modules are private; `fixtures` (the helper programs) makes them public, except `agent` and `http`;
  `testing` exists only in tests and with `fixtures`. A dev-profile build of the plain library fails on code that the
  Agent's call does not reach, on unused imports or macros and on an unfulfilled `expect` (a release build only warns).
  Remove such code, or:
  - only unit tests use it: `#[cfg(test)]`. A whole function or type only tests and helpers use:
    `#[cfg(any(test, feature = "fixtures"))]` (never `expect` a function: the code it calls goes unchecked).
  - product code writes or matches a field or variant that only tests or helpers read or build:
    `#[cfg_attr(not(any(test, feature = "fixtures")), expect(dead_code, reason = "who reads it"))]`; for a
    private item a unit test reads, the condition is `not(test)`.
  - a function written before its caller: add the caller in the same change, or keep the function out of the
    tree until then. There is no escape hatch, on purpose.
  - The guard cannot see an impl of a trait that product code uses generically (the impl counts as used even if
    no product type reaches it), nor the code only such an impl calls. Gate a new impl that only tests or
    helpers instantiate like a function. To find such code, remove one impl at a time and run the plain check.

## Runtime contracts

[The design document](tests/promql-conformance/DESIGN.md) owns these contracts; read the section before you change
its path:

- same input, same answer, with retained-data approximation in the provider:
  [Same input, same answer](tests/promql-conformance/DESIGN.md#same-input-same-answer),
  [What the provider decides](tests/promql-conformance/DESIGN.md#what-the-provider-decides);
- raw samples paged across metrics and time, and the quantile and MAD window RAM:
  [Raw samples are paged](tests/promql-conformance/DESIGN.md#raw-samples-are-paged-across-metrics-and-time);
- panic containment, `panic=unwind` and `release-min`:
  [Panic containment](tests/promql-conformance/DESIGN.md#panic-containment);
- sample and work counts with no caps, controls and concurrency:
  [Observations without caps](tests/promql-conformance/DESIGN.md#observations-without-caps),
  [Control](tests/promql-conformance/DESIGN.md#control);
- Go AMD64 arithmetic with FMA, bytes, labels and regexes:
  [Go AMD64 arithmetic](tests/promql-conformance/DESIGN.md#go-amd64-arithmetic-on-every-target),
  [An own parser and regex frontend](tests/promql-conformance/DESIGN.md#an-own-parser-and-regex-frontend);
- who owns what at the boundary, stop and deadline, and how to add a field or a function:
  [The boundary with the Agent](tests/promql-conformance/DESIGN.md#the-boundary-with-the-agent).

Other runtime rules:

- The crate is a member of the workspace in `src/crates`, which owns its edition, MSRV, profiles and dependency lock. Build output goes to `../target`.

## Commands

Run these from this directory:

- Build: cargo build --locked.
- Fixture units: cargo test --locked --features fixtures -p netdata-promql-engine -p go-regex -p go-std.
- Build profile: use the default dev profile. You MUST NOT run a `--release` or `--profile release-min` build or
  test unless the user asks for one.
  - When the user asks: add `--release`, or `--profile release-min` with `CARGO_PROFILE_RELEASE_MIN_PANIC=unwind`.
- Conformance: python3 -m pytest tests/promql-conformance. It builds the helper programs and the Prometheus oracle
  itself (dev profile), skips a check whose input is missing and says why; `--promql-require all` turns a missing
  input into a failure. The table of test groups is `tests/promql-conformance/test_conformance.py`; the query case
  lists and the cases known to differ from Prometheus are `case_lists.py` and `known_differences.json` there.
  Scratch data goes to `../target/promql-conformance` (`--promql-scratch` moves it, `--promql-keep` keeps a run's).
  With pytest-xdist installed, add `-n 6`: the complete run takes about 4 minutes on 24 cores. A serial run takes
  several times longer.
- One test group: `python3 -m pytest tests/promql-conformance -k 'test_group[NAME]'` (a paged group runs as
  `test_group_by_page_size[pageN-NAME]`; `--promql-pages` picks the page sizes). `--promql-helpers DIR` replaces the
  dev-build helper programs (`../target/debug/promql-*-fixture`).
- Stored references and generated files: `tests/promql-conformance/refresh.py --list` names them and each one's rule
  for "equal". `refresh.py NAME DIR` makes one again into DIR (outside the sources and the test data, and without
  the files it makes) and says whether it is equal to the stored file; `--write` replaces the stored files of the
  mode, all or none, and a file in the test data also needs `--testdata` and the `testdata.sha256` line it prints.
  No test runs it.
- Everything else about the conformance harness (inputs, reading a failure, adding a case, the known
  differences): [the guide](tests/promql-conformance/README.md). It needs pytest 9.0 or later.

Use installed toolchains. Do not install another toolchain implicitly or change production services for validation.
