---
name: tests-promql-conformance
description: "Required when changing the PromQL frontend, evaluator, C ABI, accounting or compatibility claims. Use before selecting qualification or declaring same-input compatibility, and when running, extending or refreshing the PromQL conformance harness (test groups, case lists, known differences, stored references)."
---
# PromQL conformance workflow

Keep the engine's answers equal to the pinned Prometheus, and keep the evidence for that claim honest.

## Scope

Paths below are relative to the repository root. Run Cargo and conformance commands from the crate directory,
`src/crates/promql-engine`. Root instructions govern authorization and review.

- Use for `src/crates/promql-engine/src/`, `src/crates/promql-engine/include/netdata-promql.h`, Cargo profiles and
  `src/crates/promql-engine/tests/promql-conformance/`.
- Netdata metadata, dbengine formats, HTTP transports and rule scheduling are caller integration work
  (`tests/promql-integration/`).

## Owners

| Owner | What it owns |
|---|---|
| `src/crates/promql-engine/tests/promql-conformance/README.md` | how to run, select, read failures, add cases, refresh references; the harness's words |
| `src/crates/promql-engine/tests/promql-conformance/contract.json` | the reference pin, the profiles, the numerical contract, approved exceptions |
| `src/crates/promql-engine/tests/promql-conformance/DESIGN.md` | engine decisions and contracts, one section each, with the code and tests that pin them |
| `src/crates/promql-engine/tests/promql-conformance/CONTROL_POLLING.md` | control checks and the deadline clock budget, site by site |
| `src/crates/promql-engine/tests/promql-conformance/known_differences.json` | recorded differences from Prometheus and their classes |
| `src/crates/promql-engine/include/netdata-promql.h` | the C ABI (`NETDATA_PROMQL_ABI_VERSION`) |
| `src/crates/promql-engine/src/storage/mod.rs`, `src/crates/promql-engine/src/c_abi/` | provider, ownership, control and accounting contracts |

## Task router

| Task | Read |
|---|---|
| Run the harness, select tests, use the options | `src/crates/promql-engine/tests/promql-conformance/README.md#run-it` |
| A test is skipped for a missing input | `src/crates/promql-engine/tests/promql-conformance/README.md#getting-the-reference` |
| Find which test covers an area | `src/crates/promql-engine/tests/promql-conformance/README.md#what-runs` |
| Read a failure, keep evidence | `src/crates/promql-engine/tests/promql-conformance/README.md#how-answers-are-compared`, `src/crates/promql-engine/tests/promql-conformance/README.md#scratch-and-evidence` |
| A case list fails on new or now-passing ids | `src/crates/promql-engine/tests/promql-conformance/README.md#known-differences` |
| Add a case, a case list or a test group | `src/crates/promql-engine/tests/promql-conformance/README.md#add-a-case-or-a-case-list` |
| Search for unknown differences with generated queries, after an evaluator change | `src/crates/promql-engine/tests/promql-conformance/README.md#generated-queries` |
| Regenerate a stored reference or a generated Rust file | `src/crates/promql-engine/tests/promql-conformance/README.md#refresh-a-stored-reference` |
| Change an evaluator path | the `DESIGN.md` section that owns its contract ([Path invariants](#path-invariants) lists some), then [Engine changes](#engine-changes) below |

## Contracts

- Reference: the pinned Prometheus release and Go 1.27.1, with the retained AMD64 FMA-on numerical route on every
  target. `src/crates/promql-engine/tests/promql-conformance/contract.json` owns the pin. The references are made on
  linux/amd64 only.
- Profiles: `server-default` and `upstream-tests` differ. A case that passes under `upstream-tests` (an optional
  feature) does not qualify `server-default`.
- Raw history MUST stay paged on both axes (metrics and time). Exact `quantile_over_time` and `mad_over_time` rank
  the current window in replay passes; only when ranks cannot select the value do they sort its float bits in
  accounted active-window RAM.
- The C ABI's version is `NETDATA_PROMQL_ABI_VERSION`; the header says when it changes. It owns explicit handles,
  borrows callback buffers and commits provisional output only after successful evaluation.
- Ordinary C-boundary panics MUST unwind. `src/crates/promql-engine/src/lib.rs` rejects an abort build; the harness
  test `test_panic_abort_does_not_compile` checks it.
- Row order at the map boundaries Prometheus leaves unspecified is first-insertion order
  (`src/crates/promql-engine/tests/promql-conformance/DESIGN.md#9-define-deterministic-order-only-where-upstream-leaves-it-unspecified`).

## Rules

Enforced by the harness (a run fails):

- A changed case count of a test group or case list (`cases` in the tables).
- A failing id of a case list that `src/crates/promql-engine/tests/promql-conformance/known_differences.json` does not
  record, or a recorded id that passes.
- A case whose answer is a passing success and whose total queryable samples or samples read differ from
  Prometheus's, unless the `statistics` record of that file lists it with the same figures; or a listed id that is
  equal now.
- A case list that compares the statistics of no case and has no `statistics_exempt` reason, or that has one and
  compares cases.
- An "unsupported" answer fails its case, as a different answer does.
- A bit difference in a test group or case list with strict bits.

Rules with no code owner:

- Conformance: any change to the frontend, evaluator, C interface or accounting MUST pass the complete conformance
  run, `python3 -m pytest tests/promql-conformance --promql-require all` from the crate directory, before you claim it
  works. The controls of every engine path are tests of that run. You MUST NOT weaken a check, a count or a recorded
  difference to make the run pass.
- Measurements: when a change claims or risks an effect on time or memory, measure it as well, and record the result in
  the commit message. Earlier methods are in the path's commit messages and the old guide
  (`src/crates/promql-engine/tests/promql-conformance/README.md#related-documents-and-history`). Record the next rule's
  identity with every timing or footprint comparison.
- A timing or footprint comparison MUST record the Cargo profile, the binary and source hashes, the Rust/Cargo
  overrides in effect, the tool versions, the verbose compiler commands and an allowlisted environment. Keep a
  setting you do not know as unknown.
- A new measurement runner MUST own the child processes it starts: start each with `subprocess.Popen`, wait for it
  with `communicate`, and record its process id and exit status. It MUST NOT signal processes it did not start.
- Build profile: validation uses the dev Cargo profile. You MUST NOT run a `--release` or `--profile release-min`
  build or test unless the user asks for one. An optimized run adds `--release`, or `--profile release-min` with
  `CARGO_PROFILE_RELEASE_MIN_PANIC=unwind`.
- When arithmetic, layout or optimization can affect behavior, report that the release profiles were not checked,
  unless the user asked for an optimized run.
- You MUST NOT edit a reference to match the engine. Make a stored reference again only from the pinned sources,
  with `src/crates/promql-engine/tests/promql-conformance/refresh.py` where it has an item for the file.
- You MUST NOT reattribute past results to new source; a pass covers the source it ran on.
- You MUST NOT turn empty-data or parse-only checks into function-coverage claims.
- A case author MUST set `exact_numeric` for boolean or discrete results and test the complete threshold, matching or
  ranking expression.
- Report every id you add to `src/crates/promql-engine/tests/promql-conformance/known_differences.json` as a difference
  from Prometheus, not as a pass.
- Change a qualification claim (a status in `contract.json`, a statement in the guide or `DESIGN.md`) only with new
  evidence from a run.
- You MUST NOT replace bounded replay with a complete metric/time array or hidden RAM spill. The approved U2
  exception is an accounted active-window vector, only for raw-bit-ambiguous quantile and MAD.
- You MUST NOT apply native-host math where it changes the selected portable arithmetic contract.
- Fixed executable growth: no fixed byte threshold vetoes a useful change. Report compiled code, data and BSS separately
  from runtime allocations and RSS: the sizes before and after, the absolute and relative change, the target and
  profile, the cumulative growth against a named baseline, and the measured benefit. Discuss a material trade-off with
  the user. This policy does not relax correctness, paging, accounting or query-memory requirements.
- A C consumer linked outside the harness MUST link an archive built with `--lib` from the source it claims; a `--bin`
  build can leave the top-level static archive stale.

## Engine changes

1. Read `src/crates/promql-engine/tests/promql-conformance/contract.json` and the `DESIGN.md` sections that own the
   path you change. List them with `grep -n '^##' src/crates/promql-engine/tests/promql-conformance/DESIGN.md` from
   the repository root. Their contracts hold unless the user approves a change.
   - Keep `DESIGN.md` true in the same change:
     `src/crates/promql-engine/tests/promql-conformance/DESIGN.md#keeping-this-document-true`.
2. Trace the affected core and C callback owners, including error and cancellation cleanup.
3. Keep these properties on every evaluator path:
   - Callback, error and control phases: a returned provider failure keeps precedence; cancellation is checked
     before size-dependent copies; an interrupted query publishes no partial output.
   - Reuse and borrowing: an optimization keeps its generic fallback, grants work credit only after validation, and
     returns freshly requested values, never a stale reused one.
   - Labels: raw bytes, full-hash aliases and first-emitted identities stay as they are. An input label with an empty
     value is dropped at the provider boundary, and only there.
   - Inputs: native histograms, mixed float/histogram timelines and stale samples take part in every path.
   - Accounting: statistics describe actual paged ownership; counts are not RAM bytes.
4. Run `cargo test --locked --features fixtures` from the crate directory for owned core behavior.
5. Use the conformance tests that cover the area while you work (case lists are named after their modules), then the
   complete run of the Conformance rule. All page sizes (1, 17, 1024) run by default; keep them.
6. When the ABI or a header layout changes, the C program tests rebuild real C and C++ callers
   (`src/crates/promql-engine/tests/promql-conformance/test_c_programs.py`). When the user asks for a release library,
   check it with `src/crates/promql-engine/tests/promql-conformance/c_embedding.py`.
7. Keep a run's evidence with `--promql-keep` when you need it for a report.

## Path invariants

`DESIGN.md` owns the contracts of each engine path. These sections hold the ones this skill used to repeat:

| Path | Owner |
|---|---|
| Shared UTF-8 validation | `src/crates/promql-engine/tests/promql-conformance/DESIGN.md#an-own-parser-and-regex-frontend` |
| Native protocol quoting (Unicode printability table) | `src/crates/promql-engine/tests/promql-conformance/DESIGN.md#an-own-parser-and-regex-frontend` |
| Metadata discovery | `src/crates/promql-engine/tests/promql-conformance/DESIGN.md#the-c-interface` |
| Basic statistics | `src/crates/promql-engine/tests/promql-conformance/DESIGN.md#query-statistics` |
| Observation and layout roster (statistics, histogram visitors) | `src/crates/promql-engine/tests/promql-conformance/DESIGN.md#the-c-interface` |
| Callback index sorting, its checks | `src/crates/promql-engine/tests/promql-conformance/DESIGN.md#backed-matrix-ordering` |
| Shared allocation hints | `src/crates/promql-engine/tests/promql-conformance/DESIGN.md#accounting-without-caps` |
| Common-prefix rank jumps | `src/crates/promql-engine/tests/promql-conformance/DESIGN.md#raw-samples-are-paged-across-metrics-and-time` |
| Copied grouping keys | `src/crates/promql-engine/tests/promql-conformance/DESIGN.md#grouping-labels` |
| Float predecessor owner reuse | `src/crates/promql-engine/tests/promql-conformance/DESIGN.md#query-statistics` |
| Resumable grouped raw-selector `sum`/`avg` | `src/crates/promql-engine/tests/promql-conformance/DESIGN.md#how-a-query-runs` |

Rules for your own qualification work:

- Qualify selector backends with anchored-selector originals; unanchored Find endpoints do not establish
  whole-subject acceptance.
- When observation or layout structures change, the C program tests must rebuild real callers (step 6 above).

## Update rules

Update this skill when a canonical test group or case list, an ownership defect, a comparison exception or a
qualification gap is found.
