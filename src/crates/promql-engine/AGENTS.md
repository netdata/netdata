# PromQL engine instructions

This directory is part of the Netdata repository. Follow the root [AGENTS.md](../../../AGENTS.md) and its
shared SOW lifecycle; use the active Netdata SOW for engine/integration changes. Retained standalone SOW
workspace state is private and does not define another source authority.

## Scope

This crate owns PromQL, its frontend and its evaluator, for any Rust program that has data, and the conformance suite.
It MUST NOT know a user: no HTTP, no C, no name of the Agent, and no dependency on `netdata-agent` or `netdata-promql`.
The Prometheus HTTP API, the call from C and the Agent's data are in [netdata-promql](../netdata-promql).

The public API is `storage`, which a data source implements, and the exports in `src/lib.rs`, which are in `api`.

- A function or a type MUST NOT become public without a use of it in `netdata-promql` or in `examples/in_memory.rs`. The
  example is the user that is not the Agent: a small program with its own data. The check `test_build.py` finds a public
  function that neither calls.
- `netdata-promql` MUST use the public API only. Its tests may use more, with the feature `fixtures`.
- The name or the comment of what is public MUST be clear to a reader who does not know the inside of the engine, and
  its signature MUST NOT show a type of a private module. What is public but not for users is `#[doc(hidden)]`.
- Rules of PromQL that each user needs belong here, not in a user: the order of an answer, the kind of an error, its
  place in the expression.

Before changing the frontend, the evaluator, the public API or the statistics, or claiming compatibility,
read [the conformance workflow](../../../.agents/skills/tests-promql-conformance/SKILL.md) and the affected contracts.
Use the Netdata root's review and approval rules; source moves do not requalify historical binaries.

## Code rules

- What reproduces Go rather than PromQL belongs in [go-compat](../go-compat), in crates that must not depend on the
  engine: `go-regex` (regexes, the label matcher built on them, and quoted text) and `go-std` (math, number text,
  sorting, dates).
- Each top-level module of `src/` says what it holds in the first line of its `mod.rs`. Keep that line true.
- A test file sits beside the module whose private items it uses; crate-level tests are in `testing/`.
- Visibility: `storage` is public and `api` through the exports of `src/lib.rs`. All other modules are private; `fixtures`
  (the helper programs) makes them public, and `testing` exists only in tests and with `fixtures`. A dev-profile build of
  the plain library fails on code that nothing public reaches, on unused imports or macros and on an unfulfilled `expect`
  (a release build only warns): `src/lib.rs` turns those compiler lints into errors. Remove such code, or:
  - only unit tests use it: `#[cfg(test)]`. A whole function or type only tests and helpers use:
    `#[cfg(any(test, feature = "fixtures"))]` (never `expect` a function: the code it calls goes unchecked).
  - product code writes or matches a field or variant that only tests or helpers read or build:
    `#[cfg_attr(not(any(test, feature = "fixtures")), expect(dead_code, reason = "who reads it"))]`; for a
    private item a unit test reads, the condition is `not(test)`.
  - a function written before its caller: add the caller in the same change, or keep the function out of the
    tree until then. There is no escape hatch, on purpose.
  - The guard counts everything public as used. For that there is `test_every_public_function_has_a_user`
    (`tests/promql-conformance/test_build.py`): it links the Agent's library and the example, and reports each function
    that is in neither. It cannot see generic and inlined functions, types, constants and fields.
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
- who owns what at the boundary, stop and deadline, how to add a field, and how to read more of the Agent's data:
  [The boundary with the Agent](tests/promql-conformance/DESIGN.md#the-boundary-with-the-agent).

Other runtime rules:

- The crate is a member of the workspace in `src/crates`, which owns its edition, MSRV, profiles and dependency lock. Build output goes to `../target`.

## Commands

Run these from this directory:

- Build: cargo build --locked.
- Fixture units: cargo test --locked --features netdata-promql/fixtures -p netdata-promql-engine -p netdata-promql
  -p netdata-agent -p c-header -p go-regex -p go-std.
- Units without fixtures: cargo test --locked -p netdata-promql-engine, and nothing else in the command: the tests of
  `netdata-promql` turn `fixtures` on for the engine too.
- Example: cargo run --locked --example in_memory.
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
