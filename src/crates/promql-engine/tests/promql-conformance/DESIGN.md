# PromQL engine design

This crate is a Rust implementation of PromQL behind a C interface (`include/netdata-promql.h`). The Netdata Agent
links it as its PromQL engine; the Agent's side (names, labels, counter pages, paged dbengine reads, HTTP API) is
described in [the Agent's integration design](../../../../web/api/promql/DESIGN.md).

Each section below states a decision or a contract, the reason for it, and the code and the tests that pin it.
Paths are relative to the crate directory, `src/crates/promql-engine`, unless they start with `src/web` or `tests/`
of the repository.

## Keeping this document true

- A change that alters a decision or a contract MUST update the section that owns it, in the same change.
- A change that alters neither MUST NOT add text here. Measurements and change records go to the commit message.
- The contracts here hold unless the user approves a change
  ([the conformance workflow](../../../../../.agents/skills/tests-promql-conformance/SKILL.md)).
- A statement here names the code and the test that pin it. A statement that nothing can check does not belong here.

## Where things are recorded

| What | Where |
|---|---|
| Running the harness, how answers are compared, the known differences | [the harness guide](README.md) |
| The workflow and rules for an engine change | [the conformance workflow](../../../../../.agents/skills/tests-promql-conformance/SKILL.md) |
| The pinned reference, the profiles and the numerical contract as data | [contract.json](contract.json) |
| Control checks and the deadline clock budget, site by site | [CONTROL_POLLING.md](CONTROL_POLLING.md) |
| The Agent's provider, API and storage decisions | [the Agent's integration design](../../../../web/api/promql/DESIGN.md) |
| Change records, measurements, earlier qualification runs | git history. The earlier 6,186-line version of this file holds them: `git show 716d5007da:src/crates/promql-engine/tests/promql-conformance/DESIGN.md` |

## How a query runs

1. **Compile** (`Engine::compile_accounted`, `eval/execution/mod.rs`). `frontend::parser::parse_in` lexes, parses and
   validates the source and compiles each regex matcher (`frontend/selector/`, `frontend/regex/`).
   `histogram::stats::configure` marks the selectors under `histogram_count`, `histogram_sum` or `histogram_avg`
   whose histogram buckets need not be decoded (`skip_histogram_buckets`).
   `plan::preprocess::preprocess` resolves the evaluation scope of each node as Prometheus's preprocessing does. The
   result is a `CompiledQuery`.
2. **Prepare** (`CompiledQuery::execute_accounted`). `plan::preparation::Prepared::with_timing` fixes the request
   clock and the subquery grids (`plan/time.rs`, `plan/scopes.rs`). `plan::bounds::find` computes the time bounds of
   the data the query can read. `operators::PreparedQuery::prepare` (`eval/execution/operators/mod.rs`) picks one plan:
   a scalar plan (`eval/execution/scalar.rs`), a stored matrix selector (`operators/matrix.rs`) or an operator graph
   (`operators/graph/`, lowered in postorder by `operators/graph_compile.rs`). Evaluation rules and errors are in
   `plan/rules.rs` and `operators/rules.rs`.
3. **Select.** The output sink begins. `Provider::open` opens the provider's query with the data bounds.
   `plan::catalog::Catalog::new` selects the series of each selector and keeps their labels and ordinals
   (`plan/descriptors.rs`), never their samples. The provider MAY prefilter; the engine applies every matcher itself
   (`storage::matches_checked`; the header's provider contract).
4. **Evaluate.** `Graph::run` and `GraphRun::execute` (`operators/graph/graph_run/`) advance the root evaluation
   clock one tick at a time. The graph's operators work per tick and keep no time-indexed storage
   (`operators/graph/mod.rs`).
   - Range functions read their windows through window operators (`operators/window/`), which fold from the forward
     cursor or replay the live interval. The kernels are in `functions/` and `histogram/`.
   - An aggregation finishes a group's tick when every member has examined that tick, also a member with no sample
     there (`operators/group.rs`).
   - A subquery runs on its own grid and hands its completed ticks to the outer operator through computed-series
     readers (`operators/subquery.rs`).
5. **Read.** Each use of a series has its own reader (`eval/series/`; see
   [The series reader](#the-series-reader)). A stored series reads one point at a time from a provider cursor
   (`eval/series/cursor/`); a computed series keeps its completed values in an accounted ring
   (`eval/series/memory.rs`). Instant selection (`eval/instant_select.rs`) resumes from the point it held at the
   previous tick (`grouped_resume_point_preserves_only_required_state`).
6. **Publish.** Annotations are written, the observations are taken, then the sink commits. Any failure aborts the
   sink instead (see [Provisional output](#provisional-output)).

## Compatibility contract

### Pinned Prometheus and profiles

- **Reference.** Prometheus v3.15.0, module `github.com/prometheus/prometheus` v0.315.0, commit
  `5241a27fe3c6983549fccc32f6e65917408c63cd`, built with Go 1.27.1 for linux/amd64 (`GOAMD64=v1`), Unicode 17.0.0.
  - Owners: `contract.json` (`reference`, `rust_frontend.reference_go`, `rust_frontend.reference_unicode`),
    `oracle/go.mod`, `oracle/wire/types.go` (`ReferenceCommit`), `build.py` (`GO_PROFILE`).
  - Pinned by: `build.py` refuses another Go release; the group `upstream_inventory` checks that the replayed
    Prometheus test files are the pinned ones.
  - Reason: the release, the parser options, Go's arithmetic and its Unicode tables all change answers. An upgrade
    of any of them MUST be qualified again with the complete conformance run.
- **Profiles.** `server-default` is the server's language: stable functions, duration expressions, `@` and negative
  offsets. `upstream-tests` adds what Prometheus's own test corpus enables: experimental functions, extended range
  selectors, binary-operator fill modifiers, start timestamps and delayed name removal.
  - Where: `oracle/main.go` (`parserOptions`, `newEngine`) and `src/bin/query_fixture.rs` (`evaluate`).
    `EngineOptions::default` and `ParserOptions::default` are `server-default`. The engine has no switch for `@`
    and negative offsets.
  - A pass under `upstream-tests` does not qualify `server-default`.

### Same input, same answer

- **Rule.** Given the same samples, the engine MUST return what the pinned Prometheus returns: value kinds, labels
  and strings as bytes, timestamps, sample types, series membership, warnings and infos, and errors. Numbers come
  from the upstream algorithms in the upstream order of operations.
- **Tolerance.** The harness compares numbers with Prometheus's `util/almost.Equal`, relative epsilon `1e-6`
  (`compare.py`, `same_number`). Groups with strict bits, and cases with `exact_numeric`, compare exactly. The
  tolerance is a rule of the comparison only: the engine never rounds or normalizes a result.
- **Reason.** One bit of difference can flip a threshold, a selected series or a ranking. Numerical closeness never
  excuses a different boolean, series or error.
- **Known differences.** `known_differences.json` records, for each case list, the ids of the cases that still
  differ, by class: engine differences that wait for a fix, storage-fault cases that the harness cannot key to the
  engine's calls, and cases where Prometheus's own answer varies. The harness fails on a new difference and on a
  recorded one that now passes. [The harness guide](README.md#known-differences) owns the classes and the rules.
- **"Same input"** is the samples the provider delivers. Which samples exist is the provider's decision (see
  [What the provider decides](#what-the-provider-decides)).

### Two upstream exceptions

| Exception | Reason and boundary | Code | Pinned by |
|---|---|---|---|
| `changes()` and `resets()` return an error when a float and a histogram head share a timestamp and the merge cannot advance. | Upstream loops forever there. Earlier reads and errors keep their precedence; mixed samples in general are accepted. | `functions/range/step.rs`, `functions/range/reduce.rs` | `owned_fold_ties_preserve_finite_consumers_and_reject_only_nonadvancing_merges` |
| A label name or value of 2^24 bytes or more is an error ("String too long to encode as label."). | The pinned label encoder corrupts the length at exactly 16 MiB. The check is per field, not a cap on a label set. | `model/label_encoding.rs` (`FIELD_BOUNDARY`) | `matching_views_validate_selected_fields_and_leave_omitted_fields_unencoded`, `count_values_lookup_hits_preserve_late_validation_errors` |

`contract.json` (`approved_compatibility_exceptions`) records both as approved.

### An own parser and regex frontend

- **Parser.** The crate owns the byte lexer, an explicit-stack Pratt parser (`frontend/parser.rs`, the `Frame`
  stack), a flat AST with source spans, and a separate validator in upstream validation and error order
  (`frontend/validate.rs`).
  - Reason: the parser alternatives inspected needed a fork for byte escapes, diagnostics, spans, profiles and
    newer grammar. With an explicit stack, nesting depth does not depend on the call stack.
  - Strings and labels keep their raw bytes; nothing converts them to UTF-8.
  - Pinned by: `upstream_lexer`, `upstream_parser`, `parser_cases`, `literals`, `float_literals`;
    `deep_parse_counts_retained_slots_and_releases_transient_frames`.
- **Regex.** The crate owns Go-compatible syntax, byte and Unicode handling, captures, replacement expansion and the
  selector optimizations (`frontend/regex/`, `frontend/selector/`). It executes them with the pinned
  `regex-automata` PikeVM and encodes ranges with `regex-syntax` (`Cargo.toml`).
  - Reason: Rust `regex` or RE2 alone do not reproduce Go's ASCII `\w`, duplicate capture names or replacement
    references such as `$1x`. The backend does not define the accepted grammar.
  - Pinned by: `regex_cases`, `generated_regex_tables`; `deeply_nested_groups_compile_execute_and_drop`.
- **UTF-8 validation** runs in 1,024-byte batches; a scalar that crosses a batch edge is decoded whole, and malformed
  input charges work up to its first invalid byte (`frontend/work.rs`, `Work::valid_utf8`). Pinned by the
  `utf8_validation_*` tests in that file.
- **Printability.** `netdata_promql_api_rune_is_print` exports the generated Go 1.27.1 `strconv.IsPrint` table
  (`frontend/unicode.rs`) that the frontend's quoting uses, so the Agent quotes diagnostics the same way
  (`src/web/api/promql/json.c`). Pinned by `native_diagnostic_printability_checks_pinned_boundaries_and_pointer_shape`.

### Grouping labels

- **Rule.** Aggregation grouping keeps a label when `by` names it, or when `without` does not name it; `without`
  always drops `__name__`, and `by` keeps it only when named. A grouping key keeps raw empty values and the source
  order of its labels.
- **Code.** One predicate, `keep_name` (`model/label_sets.rs`), serves grouping in place and the copied keys of
  groups that own their key (`copy_group_key`, `plan/descriptors.rs`), so the two cannot differ.
- **Pinned by** `grouping_keeps_raw_empty_keys`.

### Go AMD64 arithmetic on every target

- **Rule.** On every target the engine computes what pinned Go computes on linux/amd64, including the fused
  multiply-add that Go's math routines take on a CPU with FMA. Runtime CPU features MUST NOT select different
  arithmetic, and native host math MUST NOT replace a routine where it changes bits.
- **How.** `support/numerical/` ports the Go math routines and fuses with `f64::mul_add`, which rounds once on every
  target (for example `exp_kernel` in `support/numerical/exponential.rs`). The engine calls no host transcendental
  function; `sqrt` is IEEE correctly rounded.
- **Reason.** Device-dependent arithmetic would give device-dependent thresholds and histogram equality.
- **Pinned by:** the strict-bit groups `numerical_bits`, `portable_arithmetic`, `netdata_composition` and
  `netdata_nesting`, and the group `numerical`.
- **Not pinned:** the harness checks the host it runs on, and CI runs it on linux x86-64 only
  (`.github/workflows/promql-conformance.yml`). No CI run checks another architecture.

### 9. Define deterministic order only where upstream leaves it unspecified

- **Rule.** Where pinned Prometheus builds an intermediate result by iterating a Go map, the engine uses
  first-insertion order: a key takes its place at its first productive step. Explicit sorts, direct instant results
  and the provider's series order keep their own order.

| Prometheus boundary | Map iteration in the pinned source |
|---|---|
| Range evaluation | [engine.go:1622](https://github.com/prometheus/prometheus/blob/5241a27fe3c6983549fccc32f6e65917408c63cd/promql/engine.go#L1622) |
| Ranking and sampling aggregation | [engine.go:1751](https://github.com/prometheus/prometheus/blob/5241a27fe3c6983549fccc32f6e65917408c63cd/promql/engine.go#L1751) |
| Count by sample value | [engine.go:4307](https://github.com/prometheus/prometheus/blob/5241a27fe3c6983549fccc32f6e65917408c63cd/promql/engine.go#L4307) |
| Info enrichment | [info.go:513](https://github.com/prometheus/prometheus/blob/5241a27fe3c6983549fccc32f6e65917408c63cd/promql/info.go#L513) |

- **Reason.** The order at these maps changes values (the order of a float sum, which of two equal values `min`
  keeps) and Go randomizes it from run to run. A map of one group has eight slots; successive first insertions fill
  the first empty slots and the iterator visits them in rotation, so first-insertion order is the rotation at
  offset zero, an order Go can produce
  ([slot count](https://github.com/golang/go/blob/go1.27.1/src/internal/abi/map.go#L15),
  [small-map insertion](https://github.com/golang/go/blob/go1.27.1/src/internal/runtime/maps/map.go#L556),
  [iterator start](https://github.com/golang/go/blob/go1.27.1/src/internal/runtime/maps/table.go#L751),
  [slot traversal](https://github.com/golang/go/blob/go1.27.1/src/internal/runtime/maps/table.go#L886)).
- **Code.** Range evaluation: `FirstSeen` (`operators/graph/mod.rs`). Groups of a one-step aggregation: the
  presence order of `operators/group.rs` and `functions/aggregate/topk.rs` (`follow_presence`). Count by value:
  `finish_in_order` (`functions/aggregate/count_values.rs`).
- **Pinned by:**
  - the group `netdata_nesting` (strict bits, all page sizes), which compares the engine with an oracle patched to
    read all four maps in first-insertion order (`netdata_nesting.py`, `REPLACEMENTS`). The answers of the
    unmodified oracle are counted, not judged;
  - `mapped_range_order_is_deterministic_but_instant_and_fixed_order_are_preserved` and
    `one_step_aggregations_order_groups_by_their_first_present_series`.
- **Not pinned.** For a map larger than one group, nothing shows that first-insertion order is an order unmodified
  Go can produce: Go seeds each map and walks hashed groups. No test checks it.

### Value fidelity

- **Rule.** Values keep their raw binary64 bits, the stale marker `STALE_NAN_BITS` (`0x7ff0000000000002`) distinct
  from other NaNs, start timestamps, and native histograms whole: schema, spans, buckets, custom bounds and the
  reset hint (`model/value.rs`, `histogram/mod.rs`).
- **Compact floats.** An owned histogram keeps its payload in an accounted box (`OwnedHistogram`,
  `model/result.rs`), so a float value stays small. Pinned by
  `float_output_slots_remain_compact_without_native_allocations` (`OwnedValue` is at most 16 bytes).
- **Reason.** Normalizing values loses what a query can observe; inline histogram fields would enlarge every float.

## Storage and the provider

### Raw samples are paged across metrics and time

- **Rule.** The engine MUST NOT need one metric's whole history, or all selected metrics at one instant, in RAM.
  It reads stored samples one point at a time through provider cursors, folds what a window needs and replays the
  live interval when an exact answer needs the samples again.
- **Reason.** A dbengine dataset can exceed RAM along time and along series.
- **Consequence.** Replay trades provider work for memory. Descriptors, groups, histogram payloads, diagnostics and
  owned output still grow with the data: paging does not bound total query memory (`contract.json`,
  `raw_input_memory_contract`).
- **Exact temporal quantiles.** `quantile_over_time` and `mad_over_time` select ranks by replaying the window: each
  pass resolves one 4-bit digit of the 64-bit order key, at most 16 passes, and a pass that proves a common leading
  prefix jumps past it (`functions/range/quantile_rank.rs`). Only when the ranks cannot select the value and the
  window has more than 12 members does the kernel copy that window's float bits into one accounted `Workspace`
  vector and sort them with the pinned Go sort program (`functions/temporal_quantile/mod.rs`, `Pass::Backing`;
  `temporary_float_bits.rs`, `quantile_ram`). That copy holds one window, never the history; the engine writes no
  files; the provider supplies no storage for it.
  - Pinned by: `common_prefix_boundaries_keep_selected_keys_and_final_nibble`,
    `completed_populations_preserve_early_and_full_depth_ranks`,
    `current_window_ram_keeps_nan_and_zero_sort_semantics`.

### The series reader

- **Anchors.** A `SeriesReader` (`eval/series/mod.rs`) serves one use of one series and is reused across ticks. It
  has two anchors: `scanned_to`, the latest time examined, gaps included; and `keep_from`, the earliest time the
  consumer can still revisit.
- **Replay.** The consumer can replay any part of `[keep_from, scanned_to]` and gets the same timestamps, sample
  types, values and gaps in the same order. A replay moves neither anchor. A release raises `keep_from` and is
  final.
- **Provider side.** The header's cursor contract owns the C form: `cursor_next`, `cursor_release`, `cursor_window`
  and `cursor_window_next` work on inclusive `[from, to]` anchors, one point per call, with no page envelope. The
  provider chooses how to serve a replay (keep pages pinned, use its cache, read again); when it cannot reproduce
  the interval it returns an error.
- **Computed series** keep their completed values in a fixed-capacity accounted ring that releases from its lower
  bound (`eval/series/memory.rs`).
- **Pinned by** `eval/series/tests.rs`: `pin_and_reload_deliver_the_same_typed_stream_and_release_without_a_read`,
  `vector_next_and_window_preserve_one_point_streaming_and_permanent_release`,
  `counter_reset_replay_and_computed_rate_use_independent_anchors`,
  `computed_ring_rotates_without_growth_and_rejects_overflow`.

### What the provider decides

- The same-input contract covers the samples the provider delivers. What those samples are (retained values,
  tiers, counter reconstruction, metric names and labels) is the provider's decision. Retained-data approximation
  belongs to the provider, never to the engine.
- For the Agent's provider these decisions are in [its integration design](../../../../web/api/promql/DESIGN.md):
  exact and underscore names, the `netdata_*` labels, counter pages, paged dbengine reads and their accounting.

## Runtime, ownership and accounting

### Accounting without caps

- **What is accounted.** Each query accounts memory by kind and counts provider calls, fetched samples, work units,
  output samples and elapsed time (`QueryObservations`, `base/accounting/mod.rs`); the engine counts active, peak and
  completed executions (`EngineObservations`).
- **Memory kinds.** `Compiled`, `Workspace`, `Result`, `ProviderHeld`, `BorrowedView`, `RegexEstimate`,
  `SharedCacheReference` and `Accounting` (`MemoryKind`). `MEMORY_KINDS` equals the header's
  `NETDATA_PROMQL_MEMORY_KINDS`; the C programs' layout probe compares them (`abi_layout` in `lib.rs`).
- **No caps.** The engine enforces no limit on memory, samples, work, regex size, cardinality, output, concurrency or
  time. Cancellation and the caller's deadline are the only controls (`contract.json`, `approved_core_runtime`).
  - Reason: one fixed profile is too much for a small device and too little for a large Parent; the user chose
    accounting only. An allocator out-of-memory can still end the process.
- **Regex estimates.** The regex backend does not report all its allocations, so its memory is estimated
  (`RegexEstimate`, `frontend/regex/nfa.rs`). A total that includes an estimate is not an exact allocator total.
- **Shared owner.** Shared engine state uses one strong-only owner (`Strong`, `base/shared.rs`): one charge for the
  allocation across all aliases, released at the last drop; there is no weak reference. Pinned by
  `aliases_charge_one_layout_until_the_last_owner_outlives_the_query_handle`.
- **Foreign memory.** C callbacks charge their allocations through query allocation handles
  (`netdata_promql_allocation_acquire` and its siblings). A `BorrowedView` handle measures exposure to a shared cache
  without counting it as owned. Pinned by `c_abi/tests/allocations.rs`, for example
  `foreign_shared_exposure_is_separate_from_owned_storage`.
- **Capacity hints.** `AccountedVec::push_with_capacity_hint` grows geometrically (twice, at least 4) but stops at the
  hint, never below the required length. The ranking heap passes its `k` (`functions/aggregate/topk.rs`); label sets
  and C output label descriptors pass their known size. Pinned by
  `capacity_hints_preserve_required_growth_and_accounted_overlap`.

### Control

- Every loop whose length depends on the input MUST check the cancellation flag at each item and read the deadline
  clock at least once per `CONTROL_STRIDE` (1,024) items. `Control::check` reads the clock once per `CLOCK_CHECKS`
  (64) full checks; `Control::check_now` reads it before provider calls (`storage/mod.rs`).
  [CONTROL_POLLING.md](CONTROL_POLLING.md) owns the sites, the known exceptions and the tests.
- A provider or output failure that has returned keeps precedence over a later cancellation (header, output
  contract). Pinned by `checked_output_preserves_returned_error_and_successful_commit_precedence` and
  `provider_errors_preserve_upstream_phase_precedence_and_scratch_lifetimes`.
- Controls cannot interrupt a blocking foreign callback; the provider polls the control itself
  (`netdata_promql_callback_control_state`).

### Provisional output

- **Rule.** Output callbacks run synchronously on the caller's thread. `begin` and `chunk` are provisional, `commit`
  makes the output final, and any failure calls `abort` exactly once, so a failed query publishes no partial answer
  (the header's output contract; `execute_accounted`).
- **Owned answers.** The `Collector` (`model/result.rs`) can own the complete answer until its release; it grows
  with the answer.
- **Pinned by** `a_panic_after_provisional_chunks_aborts_and_releases_the_context` and
  `direct_subquery_aborts_provisional_output_on_failure_cancellation_and_panic`.

### Panic containment

- **Rule.** An ordinary Rust panic MUST NOT unwind into C. Every C export runs inside `contain` (`c_abi/mod.rs`),
  which catches the panic, drops its payload and returns `NETDATA_PROMQL_INTERNAL_ERROR`; execution also catches it
  and aborts the output (`execute_accounted`).
- **Unwind builds.** Containment needs `panic=unwind`: `lib.rs` refuses to compile with `panic=abort`. The
  workspace's `release-min` profile aborts, so a `release-min` build MUST set `CARGO_PROFILE_RELEASE_MIN_PANIC=unwind`.
- **Upstream runtime errors.** A fault that Prometheus recovers from a Go panic keeps its runtime-error form
  (`EvaluationError::Runtime`, `WrappedRuntime`) and is not reported as an engine bug.
- **Outside containment:** allocator aborts, invalid foreign pointers, foreign unwinding or `longjmp`, and a panic
  during a panic.
- **Pinned by** `test_panic_abort_does_not_compile` (`test_c_programs.py`),
  `whole_export_containment_cleans_a_panicking_panic_payload`, `panic_discards_context_and_later_execution_still_works`.

## The C interface

- **Version.** `NETDATA_PROMQL_ABI_VERSION` stays 1 until the engine's first release or merge; after that an
  incompatible change takes the next number. Input tables start with `{abi_version, struct_size}`, and the engine
  refuses another version or a smaller size before reading them (`c_abi/checked.rs`, `versioned`). Output structs
  carry no size, so only the version protects their layout; a caller MUST check `netdata_promql_abi_version()`
  first. The header's "Interface version" comment owns the rule and says what is incompatible.
  - Pinned by `prefixes_of_another_version_are_rejected_before_table_access` and
    `provider_tables_of_another_version_or_a_short_size_are_rejected`; the C programs rebuild real C and C++ callers
    (`test_c_programs.py`).
- **Handles and lifetimes.** The header owns the contracts of each handle, callback and borrowed view, including
  metadata discovery (`netdata_promql_discover`: label-only rows, no sample cursor). Its discovery tests are in
  `c_abi/tests/discovery.rs`.

## Query statistics

| Field | Meaning | Compared with Prometheus |
|---|---|---|
| `total_queryable_samples` | Prometheus's `totalQueryableSamples`: the samples of the query's windows, a sample once in each window that holds it | yes, exactly, for every passing successful case |
| `samples_read` | stored samples per selector, each once: range functions such as `rate` count the samples inside their windows; instant selectors, `deriv` and `quantile_over_time` also count those they read between windows; overlapping windows and replays do not count a sample again | no: counted, not compared |
| `peak_samples` | the peak of simultaneously owned sample units: a float is 1, a native histogram `floor((176 + 8 × slice lengths) / 16)`, as pinned Go AMD64's `FloatHistogram.Size` | no: the engine's own definition |

- **Where.** `Samples` and `weight` (`base/statistics.rs`); the counts in `base/accounting/mod.rs`. The harness
  rules are in [the harness guide](README.md#sample-statistics); `known_differences.json` (`statistics`) records a
  different total.
- **Timings.** The engine reports five of Prometheus's six timing fields; `exec_queue_time` is always 0 because there
  is no admission queue. The sixth, `resultSortTime`, times the caller's sort of a matrix result: the Agent sorts and
  times it (`src/web/api/promql/output.c`). The observations are taken before the output commits.
- **Float predecessors.** A float that replaces a float of the same query takes over the predecessor's sample lease
  instead of a new one, and the copy completes before the lease moves (`functions/range/reduce.rs`). Pinned by
  `previous_float_owners_follow_query_state_and_keep_output` and
  `failed_float_predecessor_construction_does_not_raise_sample_peak`.
- **Failed queries** keep the participation they reached. Pinned by the `failed_statistics_*` and
  `cancelled_statistics_*` tests in `eval/execution/tests.rs`. `samples_read` is counted where a window or selector
  reads a sample (`operators/window/mod.rs` counts only samples above the window's lower bound;
  `operators/numeric.rs` and `eval/instant_select.rs` count every sample they read); `tests/query-corpus` pins one
  case (`TestPromQLGeneratedCorpus`, `last_over_time` with `-promql.require-forward`).
- These are sample units, not RAM bytes, and no limit uses them.

## Backed matrix ordering

- **Rule.** `netdata_promql_callback_sort_indices` (`c_abi/sort.rs`) sorts a caller-owned index array with the
  caller's comparisons, running the pinned Go sort program (`support/go_sort.rs`, `support/go_sort_program.rs`): the
  same comparisons and swaps as Go, so rows with equal keys keep their Go order.
- **Reason.** Grouping or projection can leave distinct rows with equal displayed labels. A stable secondary order,
  or another sort, changes which of them comes first.
- **Contract.** The comparator MUST NOT access the index array, which the engine borrows for the sort. A comparison
  error owns its bytes in a child report and wins over a cancellation raised by the same callback. A failed sort can
  leave a partial permutation; the enclosing output transaction discards it. An empty array calls no comparator.
- **Users.** The Agent sorts matrix results (`src/web/api/promql/output.c`) and discovery entries
  (`src/web/api/promql/discovery.c`) with it.
- **Pinned by** `ties_and_comparator_trace_reuse_existing_go_program`,
  `callback_error_owns_bytes_and_precedes_its_cancellation`, `cancelled_and_empty_arrays_do_not_call_comparator`,
  `shapes_and_overlapping_report_slot_are_rejected_before_mutation`; the group `go_sort`; the C program mode
  `c_embedding --sort-only`.

## Reset hints after a matrix seek

- **Rule.** Under `histogram_count`, `histogram_sum` and `histogram_avg`, a window forgets the previous histogram
  where Prometheus's buffered iterator seeks: when the last sample read sits at the previous tick and that tick is
  before the window, or when a step reads a sample before its window. The statistics decoder then derives the next
  unknown reset hint without the old histogram (`PrimedWindow`, `operators/window/fold.rs`).
- **Reason.** Prometheus's statistics iterator compares each histogram with the last one it read and forgets it on a
  seek (`promql/histogram_stats_iterator.go`, `storage/buffer.go` at the pinned commit). Keeping it gave "conflicting
  counter resets" warnings Prometheus does not give.
- **Pinned by** `statistics_windows_forget_the_previous_histogram_where_go_seeks` and the `fold_geometry` cases
  `geometry-reset-hint-*`, at page sizes 1, 17 and 1024.

## Requests and time

- Samples and evaluation run on a millisecond grid. A precise request (`PreciseQueryRequest`, `plan/time.rs`)
  carries seconds and nanoseconds and a nanosecond step and lookback; the engine projects them onto the millisecond
  grid as pinned Go does.
- Pinned by the groups `precision` and `protocol_primitives`.
