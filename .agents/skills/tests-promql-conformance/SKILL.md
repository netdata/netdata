---
name: tests-promql-conformance
description: "Required when changing the PromQL frontend, evaluator, C ABI, accounting or compatibility claims. Use before selecting qualification or declaring same-input compatibility, and when running, extending or refreshing the PromQL conformance harness (test groups, case lists, known differences, stored references)."
---
# PromQL conformance workflow

Keep the engine's answers equal to the pinned Prometheus, and keep the evidence for that claim honest.

## Scope

The Cargo root is `src/crates/promql-engine`. Commands and paths below are relative to that directory; root
instructions govern authorization and review.

- Use for `src/`, `include/netdata-promql.h`, Cargo profiles and `tests/promql-conformance/`.
- Netdata metadata, dbengine formats, HTTP transports and rule scheduling are caller integration work
  (`tests/promql-integration/` at the repository root).

## Owners

| Owner | What it owns |
|---|---|
| `src/crates/promql-engine/tests/promql-conformance/README.md` | how to run, select, read failures, add cases, refresh references; the harness's words |
| `src/crates/promql-engine/tests/promql-conformance/contract.json` | the reference pin, the profiles, the numerical contract, approved exceptions |
| `src/crates/promql-engine/tests/promql-conformance/DESIGN.md` | engine decisions; one section per engine change, named after it |
| topic notes in `src/crates/promql-engine/tests/promql-conformance/` | one engine change each; `src/crates/promql-engine/tests/promql-conformance/README.md#files` lists them |
| `src/crates/promql-engine/tests/promql-conformance/known_differences.json` | recorded differences from Prometheus and their classes |
| `src/crates/promql-engine/include/netdata-promql.h` | the C ABI (`NETDATA_PROMQL_ABI_VERSION`) |
| `src/crates/promql-engine/src/storage.rs`, `src/crates/promql-engine/src/c_abi/` | provider, ownership, control and accounting contracts |

## Task router

| Task | Read |
|---|---|
| Run the harness, select tests, use the options | `src/crates/promql-engine/tests/promql-conformance/README.md#run-it` |
| A test is skipped for a missing input | `src/crates/promql-engine/tests/promql-conformance/README.md#getting-the-reference` |
| Find which test covers an area | `src/crates/promql-engine/tests/promql-conformance/README.md#what-runs` |
| Read a failure, keep evidence | `src/crates/promql-engine/tests/promql-conformance/README.md#how-answers-are-compared`, `src/crates/promql-engine/tests/promql-conformance/README.md#scratch-and-evidence` |
| A case list fails on new or now-passing ids | `src/crates/promql-engine/tests/promql-conformance/README.md#known-differences` |
| Add a case, a case list or a test group | `src/crates/promql-engine/tests/promql-conformance/README.md#add-a-case-or-a-case-list` |
| Regenerate a stored reference or a generated Rust file | `src/crates/promql-engine/tests/promql-conformance/README.md#refresh-a-stored-reference` |
| Change an evaluator path | its `DESIGN.md` section or topic note ([Path invariants](#path-invariants) lists some), then [Engine changes](#engine-changes) below |

## Contracts

- Reference: the pinned Prometheus release and Go 1.27.1, with the retained AMD64 FMA-on numerical route on every
  target. `contract.json` owns the pin. Without the pinned Go release, the tests that need Go are skipped, or fail
  with `--promql-require`.
- Profiles: `server-default` and `upstream-tests` differ. A case that passes under `upstream-tests` (an optional
  feature) does not qualify `server-default`.
- Raw history MUST stay paged on both axes (metrics and time). Required sorting backing belongs to the provider; its
  absence is an error. Optional completed-intermediate backing MAY be unavailable; ordinary replay then stays valid.
- The C ABI is version 5 (`NETDATA_PROMQL_ABI_VERSION`). It owns explicit handles, borrows callback buffers and
  commits provisional output only after successful evaluation.
- Ordinary C-boundary panics MUST unwind. An abort build is rejected by `src/lib.rs`; the harness test
  `test_panic_abort_does_not_compile` checks it.
- Row order at the map boundaries Prometheus leaves unspecified is first-insertion order
  (`src/crates/promql-engine/tests/promql-conformance/DESIGN.md#9-define-deterministic-order-only-where-upstream-leaves-it-unspecified`).

## Rules

Enforced by the harness (a run fails):

- A changed case count of a test group or case list (`cases` in the tables).
- A failing id of a case list that `known_differences.json` does not record, or a recorded id that passes.
- An "unsupported" answer from the engine; it never counts as a pass.
- A bit difference in a test group or case list with strict bits.

Rules with no code owner:

- Build profile: validation uses the dev Cargo profile. You MUST NOT run a `--release` or `--profile release-min`
  build or test unless the user asks for one. An optimized run adds `--release`, or `--profile release-min` with
  `CARGO_PROFILE_RELEASE_MIN_PANIC=unwind`.
- When arithmetic, layout or optimization can affect behavior, report that the release profiles were not checked,
  unless the user asked for an optimized run.
- You MUST NOT edit a reference to match the engine. Make a stored reference again only from the pinned sources,
  with `refresh.py` where it has a mode for the file.
- You MUST NOT reattribute past results to new source; a pass covers the source it ran on.
- You MUST NOT turn empty-data or parse-only checks into function-coverage claims.
- A case author MUST set `exact_numeric` for boolean or discrete results and test the complete threshold, matching or
  ranking expression.
- Report every id you add to `known_differences.json` as a difference from Prometheus, not as a pass.
- Change a qualification claim (a status in `contract.json`, a statement in the guide or `DESIGN.md`) only with new
  evidence from a run.
- You MUST NOT replace bounded replay with a complete metric/time array or hidden RAM spill. The approved U2
  exception is an accounted active-window vector, only for raw-bit-ambiguous quantile and MAD.
- You MUST NOT apply native-host math where it changes the selected portable arithmetic contract.
- Review fixed executable growth proportionally under
  `src/crates/promql-engine/tests/promql-conformance/DESIGN.md#proportional-compiled-footprint-review`. Report
  absolute, relative and cumulative costs separately from runtime memory.
- A C consumer linked outside the harness MUST link an archive built with `--lib` from the source it claims; a `--bin`
  build can leave the top-level static archive stale.

## Engine changes

1. Read `contract.json` and the `DESIGN.md` section or topic note of the path you change. List the `DESIGN.md`
   sections with `grep -n '^##' tests/promql-conformance/DESIGN.md`. Their invariants hold unless the user approves
   a change.
2. Trace the affected core and C callback owners, including error and cancellation cleanup.
3. Keep these properties on every evaluator path:
   - Callback, error and control phases: a returned provider failure keeps precedence; cancellation is checked
     before size-dependent copies; an interrupted query publishes no partial output.
   - Reuse and borrowing: an optimization keeps its generic fallback, grants work credit only after validation, and
     returns freshly requested values, never a stale reused one.
   - Labels: raw bytes, raw empty values, full-hash aliases and first-emitted identities stay as they are.
   - Inputs: native histograms, mixed float/histogram timelines and stale samples take part in every path.
   - Accounting: statistics describe actual paged ownership; counts are not RAM bytes.
4. Run `cargo test --locked --features fixtures` for owned core behavior.
5. Run the conformance tests that cover the area (case lists are named after their modules in `cases/`), then the
   complete conformance run before you claim compatibility. All page sizes (1, 17, 1024) run by default; keep them
   when the change touches cursors, replay or temporal evaluation.
6. When the ABI or a header layout changes, the C program tests rebuild real C and C++ callers
   (`tests/promql-conformance/test_c_programs.py`). When the user asks for a release library, check it with
   `c_embedding.py`.
7. Keep a run's evidence with `--promql-keep` when you need it for a report.

The measurements and qualification records of past engine changes are in Git history; the guide's last section names
the revision that held them.

## Path invariants

`DESIGN.md` owns the invariants of each engine path. These sections hold the ones this skill used to repeat:

| Path | Owner |
|---|---|
| Shared UTF-8 validation | `src/crates/promql-engine/tests/promql-conformance/DESIGN.md#6-own-go-regex-compatibility-reuse-a-rust-execution-backend` |
| Native protocol quoting (Unicode printability table) | `src/crates/promql-engine/tests/promql-conformance/DESIGN.md#retained-library-qualification` |
| Metadata discovery | `src/crates/promql-engine/tests/promql-conformance/DESIGN.md#20-typed-cursors-and-one-coherent-c-abi-4` |
| Basic statistics | `src/crates/promql-engine/tests/promql-conformance/DESIGN.md#basic-query-statistics` |
| Observation and layout roster (statistics, histogram visitors) | `src/crates/promql-engine/tests/promql-conformance/DESIGN.md#one-coherent-interface-version` |
| Callback index sorting | `src/crates/promql-engine/tests/promql-conformance/DESIGN.md#backed-matrix-ordering` |
| Completed sort publication | `src/crates/promql-engine/tests/promql-conformance/DESIGN.md#completed-vector-sort-publication` |
| Completed sort emission | `src/crates/promql-engine/tests/promql-conformance/DESIGN.md#completed-vector-sort-emission` |
| Common-prefix rank jumps | `src/crates/promql-engine/tests/promql-conformance/DESIGN.md#early-completion-of-temporal-ranks` |
| Copied grouping keys | `src/crates/promql-engine/tests/promql-conformance/DESIGN.md#copied-grouping-label-construction` |
| Mapped-label borrowing (current provider label bytes) | `src/crates/promql-engine/tests/promql-conformance/DESIGN.md#complete-mapped-label-reuse-prerequisite` |
| Numeric Float-map, scalar arithmetic and comparison, mapped rate-family label reuse | `src/crates/promql-engine/tests/promql-conformance/DESIGN.md#borrowed-complete-mapped-labels` |
| Instant set reuse | `src/crates/promql-engine/tests/promql-conformance/DESIGN.md#instant-set-discovery` |
| Float predecessor owner reuse | `src/crates/promql-engine/tests/promql-conformance/DESIGN.md#same-query-float-predecessor-ownership` |
| Resumable grouped raw-selector `sum`/`avg` | `src/crates/promql-engine/tests/promql-conformance/DESIGN.md#shared-streaming-api-for-stored-and-computed-series` |
| Foreign page wrappers | `src/crates/promql-engine/tests/promql-conformance/DESIGN.md#13-exact-temporal-sorting-uses-provider-owned-temporary-backing` |
| Callback failure phase (output begin precedes preparation) | `src/crates/promql-engine/tests/promql-conformance/DESIGN.md#completed-direct-rate-join-scans` |

Rules for your own qualification work on these paths:

- Qualify selector backends with anchored-selector originals; unanchored Find endpoints do not establish
  whole-subject acceptance.
- For fixed-map grouped reuse, trace resolved Call edges and actual Group/Pair completion separately.
- When observation or layout structures change, the C program tests must rebuild real callers (step 6 above).

## Update rules

Update this skill when a canonical test group or case list, an ownership defect, a comparison exception or a
qualification gap is found.
