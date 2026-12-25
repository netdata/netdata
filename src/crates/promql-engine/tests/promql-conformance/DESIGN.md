# PromQL engine design

This crate is a Rust implementation of PromQL over the data of its caller. The crate
[netdata-promql](../../../netdata-promql) is that caller in the Netdata Agent: it has the Prometheus HTTP API, and the
Agent gives it each request ([The boundary with the Agent](#the-boundary-with-the-agent)). The conformance suite tests
both crates, so this document owns the decisions of both. The Agent's side (names, labels, counter pages, paged
dbengine reads, delivery) is described in [the Agent's integration design](../../../../web/api/promql/DESIGN.md).

Each section below states a decision or a contract, the reason for it, and the code and the tests that pin it.
Paths are relative to `src/` of the engine, `src/crates/promql-engine`. Paths that begin with `agent/`, `http/` or
`tests/` (`.rs`), and `entry.rs`, `interface.rs` and `agent_tests.rs`, are in `src/` of `src/crates/netdata-promql`. Paths
that begin with `src/web`, `src/crates` or `tests/query-corpus` are those of the repository.

## Keeping this document true

- A change that alters a decision or a contract MUST update the section that owns it, in the same change.
- A change that alters neither MUST NOT add text here. Measurements and change records go to the commit message.
- The contracts here hold unless the user approves a change
  ([the conformance workflow](../../../../../.agents/skills/tests-promql-conformance/SKILL.md)).
- A contract here names the code and the test that pin it, or says "Not pinned by a test.". A description of a
  mechanism names the code. A statement that nothing can check does not belong here.

## Where things are recorded

| What | Where |
|---|---|
| Running the harness, how answers are compared, the known differences | [the harness guide](README.md) |
| The workflow and rules for an engine change | [the conformance workflow](../../../../../.agents/skills/tests-promql-conformance/SKILL.md) |
| The pinned reference, the profiles and the rules of comparison | [Compatibility contract](#compatibility-contract) |
| Where the engine checks its control | [CONTROL_POLLING.md](CONTROL_POLLING.md) |
| How a Rust program uses the engine | the documentation of `src/lib.rs`, and the program `examples/in_memory.rs` |
| What C and Rust share, each type and function | the comments of `interface.rs` in the crate `src/crates/netdata-promql` |
| The Agent's provider and storage decisions | [the Agent's integration design](../../../../web/api/promql/DESIGN.md) |
| Change records, measurements, earlier qualification runs | git history. The earlier 6,186-line version of this file holds them: `git show 716d5007da:src/crates/promql-engine/tests/promql-conformance/DESIGN.md` |

## How a query runs

1. **Compile** (`CompiledQuery::new`, `api/mod.rs`; `compile_in`, `eval/execution/mod.rs`). `frontend::parser::parse_in`
   lexes, parses and validates the source and compiles each regex matcher (`go_regex::Selector`, the crate
   `src/crates/go-compat/go-regex`).
   `histogram::stats::configure` marks the selectors under `histogram_count`, `histogram_sum` or `histogram_avg`
   whose histogram buckets need not be decoded (`skip_histogram_buckets`).
   `plan::preprocess::preprocess` resolves the evaluation scope of each node as Prometheus's preprocessing does. The
   result is a `CompiledQuery`.
2. **Prepare** (`CompiledQuery::execute_accounted`). `plan::preparation::Prepared::with_timing` fixes the request
   clock and the subquery grids (`plan/time.rs`, `plan/scopes.rs`). `plan::bounds::find` computes the time bounds of
   the data the query can read. `operators::PreparedQuery::prepare` (`eval/execution/operators/mod.rs`) picks one plan:
   a scalar plan (`eval/execution/scalar.rs`), a stored matrix selector (`operators/matrix.rs`), an operator graph
   (`operators/graph/`, lowered in postorder by `operators/graph_compile.rs`), or `InactiveGrid` when the end is before
   the start or the step is zero, which only activates the evaluation grid (`Prepared::activate`), as Go does before
   it reaches the expression. Evaluation rules and errors are in `plan/rules.rs`.
3. **Select.** The output sink begins. `Provider::open` opens the provider's query with the data bounds.
   `plan::catalog::Catalog::new` selects the series of each selector and keeps their labels and ordinals
   (`plan/descriptors.rs`), never their samples. The provider MAY prefilter; the engine applies every matcher itself
   (`storage::matches_checked`). Pinned by
   `narrow_selection_retains_only_matches_from_a_large_unfiltered_catalog`.
4. **Evaluate.** `Graph::run` and `GraphRun::execute` (`operators/graph/graph_run/`) advance the root evaluation
   clock one tick at a time. The graph's operators work per tick and keep no time-indexed storage
   (`operators/graph/mod.rs`).
   - Range functions read their windows through window operators (`operators/window/`), which fold from the forward
     cursor or replay the live interval. The kernels are in `functions/` and `histogram/`.
   - An aggregation finishes a group's tick when every member has examined that tick, also a member with no sample
     there (`operators/group.rs`).
   - A subquery runs on its own grid and hands its completed ticks to the outer operator through computed-series
     readers (`operators/subquery.rs`).
   - A subquery grid can hold no step (`m[2s:7s]` at most times). Prometheus then returns an empty matrix before it
     looks at the expression
     ([engine.go:2116](https://github.com/prometheus/prometheus/blob/5241a27fe3c6983549fccc32f6e65917408c63cd/promql/engine.go#L2116)).
     `compile_operands` (`operators/graph_compile.rs`) puts an empty leaf in place of the expression, so nothing
     below it is planned, expanded, evaluated or refused, and it adds no annotation, error or sample count. The
     provider still sees the selections of the whole query, as Prometheus's querier does.
     - Pinned by `a_subquery_without_a_step_evaluates_and_refuses_nothing_below_it` and the case list
       `subquery_matrix`.
   - With `@` on a subquery, its grid still ends as far after the fixed time as the outer range is long, but the
     query reads no data after the fixed time. A window that lies beyond the data opens no reader
     (`WindowState::open_readers`, `operators/group.rs`).
     - Pinned by `a_fixed_subquery_reads_nothing_from_windows_beyond_the_data_of_the_query` and the case list
       `subquery_matrix`.
5. **Read.** Each use of a series has its own reader (`eval/series/`; see
   [The series reader](#the-series-reader)). A stored series reads one point at a time from a provider cursor
   (`eval/series/cursor/`); a computed series keeps its completed values in a ring
   (`eval/series/memory.rs`). Instant selection (`eval/instant_select.rs`) resumes from the point it held at the
   previous tick (`ResumePoint`).
6. **Publish.** Annotations are written, the observations are taken, then the sink commits. A query
   that fails never commits (see [Provisional output](#provisional-output)).

## Compatibility contract

### Pinned Prometheus and profiles

- **Reference.** Prometheus v3.15.0, module `github.com/prometheus/prometheus` v0.315.0, commit
  `5241a27fe3c6983549fccc32f6e65917408c63cd`, built with Go 1.27.1 for linux/amd64 (`GOAMD64=v1`), Unicode 17.0.0.
  - Owners: `oracle/go.mod` (the Prometheus release), `oracle/wire/types.go` (`ReferenceCommit`), `build.py`
    (`GO_PROFILE`, the Go release, which brings its Unicode version). The driver and CI read the releases from there;
    the checks of the stored references repeat them, because each reference records what made it.
  - Pinned by: `build.py` refuses another Go release; the group `upstream_inventory` checks that the replayed
    Prometheus test files are the pinned ones.
  - Reason: the release, the parser options, Go's arithmetic and its Unicode tables all change answers.
  - An upgrade of any of them MUST be qualified again with the complete conformance run. Not pinned by a test.
- **Profiles.** `server-default` is the server's language: stable functions, duration expressions, `@` and negative
  offsets. `upstream-tests` adds what Prometheus's own test corpus enables: experimental functions, extended range
  selectors, binary-operator fill modifiers, start timestamps and delayed name removal.
  - Where: `oracle/main.go` (`parserOptions`, `newEngine`) and `src/bin/query_fixture.rs` (`evaluate`).
  - `EngineOptions::default` and `ParserOptions::default` are `server-default`. The engine has no switch for `@`
    and negative offsets. Not pinned by a test.
  - A pass under `upstream-tests` does not qualify `server-default`. Not pinned by a test.

### Same input, same answer

- **Rule.** Given the same samples, the engine MUST return what the pinned Prometheus returns: value kinds, labels
  and strings as bytes, timestamps, sample types, series membership, warnings and infos, and errors. Numbers come
  from the upstream algorithms in the upstream order of operations. Pinned by the query groups and case lists of the
  conformance run (`test_conformance.py`, `case_lists.py`).
- **Tolerance.** The harness compares numbers with Prometheus's `util/almost.Equal`, relative epsilon `1e-6`
  (`compare.py`, `same_number`). Groups with strict bits, and cases with `exact_numeric`, compare exactly. The
  tolerance is a rule of the comparison only: the engine never rounds or normalizes a result. Pinned by
  `test_upstream_tolerance_and_bit_report_are_separate`, `test_threshold_membership_never_uses_numeric_tolerance`
  and `test_exact_boolean_values` (`test_compare.py`).
- **Reason.** One bit of difference can flip a threshold, a selected series or a ranking. Numerical closeness never
  excuses a different boolean, series or error.
- **Which error.** When several parts of a query fail, the answer is the error that Prometheus meets first: it
  evaluates an operand completely before the next one, and before the operator above. An operator that completes a
  range keeps its error for `finish_node`. On one step, such an operator blocks what runs after it, so its error is the
  first (`GraphRun::settle`, `operators/graph/graph_run/mod.rs`). Class `N8` has what still differs. Pinned by
  `the_error_of_the_operand_that_runs_first_is_the_answer` and the `output_label` cases `first-error:*`.
- **Known differences.** `known_differences.json` records, for each case list, the ids of the cases that still
  differ, by class: engine differences that wait for a fix, storage-fault cases that the harness cannot key to the
  engine's calls, and cases where Prometheus's own answer varies. The harness fails on a new difference, on a
  recorded one that now passes and, where the class says how its cases differ, on a recorded one that differs in
  another way. [The harness guide](README.md#known-differences) owns the classes and the rules.
  Pinned by `test_a_new_failure_fails`, `test_a_recorded_case_that_passes_fails` and
  `test_a_recorded_case_that_differs_in_another_way_is_a_new_failure` (`test_case_lists.py`).
- **"Same input"** is the samples the provider delivers. Which samples exist is the provider's decision (see
  [What the provider decides](#what-the-provider-decides)).

### Two upstream exceptions

| Exception | Reason and boundary | Code | Pinned by |
|---|---|---|---|
| `changes()` and `resets()` return an error when a float and a histogram head share a timestamp and the merge cannot advance. | Upstream loops forever there. Earlier reads and errors keep their precedence; mixed samples in general are accepted. | `functions/range/step.rs`, `functions/range/reduce.rs` | `owned_fold_ties_preserve_finite_consumers_and_reject_only_nonadvancing_merges` |
| A label name or value of 2^24 bytes or more is an error ("String too long to encode as label."). | The pinned label encoder corrupts the length at exactly 16 MiB. The check is per field, not a cap on a label set. | `model/label_encoding.rs` (`FIELD_BOUNDARY`) | `matching_views_validate_selected_fields_and_leave_omitted_fields_unencoded`, `count_values_lookup_hits_preserve_late_validation_errors` |

The user approved both.

### An own parser and regex frontend

- **Parser.** The crate owns the byte lexer, an explicit-stack Pratt parser (`frontend/parser.rs`, the `Frame`
  stack), a flat AST with source spans, and a separate validator in upstream validation and error order
  (`frontend/validate.rs`).
  - Reason: the parser alternatives inspected needed a fork for byte escapes, diagnostics, spans, profiles and
    newer grammar. With an explicit stack, nesting depth does not depend on the call stack.
  - A label in both `on` and `group_left` or `group_right` is an error for each pair of its places, as in Go. The
    pairs grow with the square of the query's length, so the list stops at 1,000 errors (`MAX_PAIR_ERRORS`). The first
    error, which is the answer, stays the same. Pinned by `a_label_in_both_clauses_gives_an_error_for_each_pair`.
  - Strings and labels keep their raw bytes; nothing converts them to UTF-8. Pinned by
    `byte_escapes_preserve_non_utf8_and_nul`; the harness compares bytes (`test_byte_strings_are_exact`).
  - After a syntax error it recovers as the parser that goyacc generates for pinned Go: the same rule takes the
    error, the same tokens are dropped, and tokens that do not fit are dropped without another error until one is
    accepted (`recover`, `recovering`). Not only the first error is equal, but the complete list with its positions.
    Pinned by `parse_error` and `a_syntax_error_recovers_as_the_generated_parser_of_go_does`.
  - Pinned by: `upstream_lexer`, `upstream_parser`, `parser_cases`, `literals`, `float_literals`;
    `deep_parse_counts_its_work`.
- **Regex.** A crate of its own, `src/crates/go-compat/go-regex`, which does not depend on the engine, owns Go-compatible
  syntax, byte and Unicode handling, captures, replacement expansion and the label matcher with its optimizations
  (`Selector`). It executes them with the `regex-automata` PikeVM and encodes ranges with `regex-syntax`; its
  `Cargo.toml` requires compatible versions and `src/crates/Cargo.lock` fixes them.
  - Reason: Rust `regex` or RE2 alone do not reproduce Go's ASCII `\w`, duplicate capture names or replacement
    references such as `$1x`. The backend does not define the accepted grammar.
  - Compiling a pattern and matching one value run to the end and count no work: the engine checks its control before
    each match and charges the value's length. Prometheus cancels neither step.
  - Accepted: a repeated Unicode class is stored once per repeat, so a short pattern can take much memory and time
    (`\pL{1000}`: 0.3 s and 280 MB in a dev build).
  - Pinned by: `regex_cases`, `generated_regex_tables`; `deeply_nested_groups_compile_execute_and_drop`.
- **UTF-8 validation** runs in 1,024-byte batches; a scalar that crosses a batch edge is decoded whole, and malformed
  input charges work up to its first invalid byte (`frontend/work.rs`, `Work::valid_utf8`). Pinned by the
  `utf8_validation_*` tests in that file.
- **Printability.** Messages quote text as Go does (`go_regex::quote`), with the generated Go 1.27.1
  `strconv.IsPrint` table (`go_regex::is_print`). `refresh.py unicode-print-ranges` makes the table again. Its limits
  are not pinned by a test.

### Grouping labels

- **Rule.** Aggregation grouping keeps a label when `by` names it, or when `without` does not name it; `without`
  always drops `__name__`, and `by` keeps it only when named. A grouping key keeps the source order of its labels.
- **Code.** One predicate, `keep_name` (`model/label_sets.rs`), serves grouping in place and the copied keys of
  groups that own their key (`copy_group_key`, `plan/descriptors.rs`), so the two cannot differ.
- **Pinned by** `copied_group_keys_keep_named_metadata_and_source_order` (`by` keeps `__name__` only when named,
  `without` drops it, source order).

### Labels that go at the end of the query

- **Rule.** With delayed name removal, a function marks a row, and the row keeps its name, `__type__` and `__unit__`
  until the end of the query. A label function and `info()` above can still read them. `label_replace` and
  `label_join` with the target `__name__` take the mark back (`Graph::rebind_map`, `operators/graph/mod.rs`).
- **An empty label name.** `histogram_quantiles` can give a label with an empty name, and pinned Go then fails where it
  drops the reserved labels: without delayed removal at the function that drops them, and only for a row with a
  value (`MapState::undroppable`). Two functions drop them earlier: `start_timestamp`, before it finds that a row has
  no value, and a range function over a subquery, before it reads the first window of a row
  (`TypedRow::check_label_drop`, `operators/subquery.rs`).
- **Pinned by** `a_label_call_reads_what_the_last_cleanup_will_drop`,
  `an_empty_label_name_fails_where_a_row_loses_its_name` and the `output_label` cases `late-cleanup:*` and
  `empty-name:*`.

### Rows with equal label sets

- **Rule.** With delayed name removal, an operator that runs on one step can return several rows with one label set:
  a binary operation, or `histogram_quantiles`. Each of them stays a row of its own through every parent, also in the
  matrix of a subquery. Only `label_replace`, `label_join` and the end of the query join rows, and two values of one
  label set at one time are an error there. An operator that runs on several steps raises this error itself.
- **Exception.** In a range query, `topk`, `bottomk`, `limitk` and `limit_ratio` over a range function of such rows,
  where every selector has a fixed time (`topk(3, rate((m @ 9 * on (a) m @ 9)[3s:1s]))`), return in Prometheus a
  matrix with two points at one time. The engine returns the error of equal label sets.
- **Exception, a mark that changes.** A label function can join series of which only some lose their name, type and
  unit, because another label function wrote the name of the others. Prometheus takes the mark of the first series in
  the finished matrix; the engine knows only the series that it has read so far. When the first series starts later
  than the others, the labels at the steps before it can be wrong, or an error of equal label sets comes or is missing.
  This needs three label functions on top of each other, and a range query, or an `or`, `and` or `unless` below a
  subquery. Not pinned by a test.
- **Reason.** Pinned Go returns the vector of one step as it is and leaves the check to its last cleanup
  ([engine.go:1580](https://github.com/prometheus/prometheus/blob/5241a27fe3c6983549fccc32f6e65917408c63cd/promql/engine.go#L1580), [4345](https://github.com/prometheus/prometheus/blob/5241a27fe3c6983549fccc32f6e65917408c63cd/promql/engine.go#L4345)).
- **Code.** `NodeClock` (the steps of the evaluator that Go runs a node with), `Node::copies` and `Graph::bind_copies`
  (`operators/graph/mod.rs`), `Copies` (`graph_run/binary.rs`), `row_source` (`graph_run/mod.rs`) and
  `SubqueryState::keeps_copies` (`operators/subquery.rs`).
- **Pinned by** `rows_with_equal_label_sets_stay_apart_until_the_query_ends` and the `output_label` cases
  `equal-label-sets:*` and `mixed-names:*`.

### Go AMD64 arithmetic on every target

- **Rule.** On every target the engine computes what pinned Go computes on linux/amd64, including the fused
  multiply-add that Go's math routines take on a CPU with FMA. Runtime CPU features MUST NOT select different
  arithmetic, and native host math MUST NOT replace a routine where it changes bits.
- **How.** The crate `src/crates/go-compat/go-std` ports the Go math routines (`go_std::math`) and fuses with
  `f64::mul_add`, which rounds once on every target (for example `exp_kernel` in `math/exponential.rs`). The engine
  calls no host transcendental function; `sqrt` is IEEE correctly rounded. The same crate holds the text of floats
  (`strconv`), Go's sort (`sort`) and UTC dates (`time`), and does not depend on the engine. Prometheus's compensated
  sums stay in the engine (`support/numerical.rs`).
- **Numbers and text.** `go_std::strconv` owns Go's syntax and layout. The nearest value of a decimal text comes from
  the standard library: there is only one. The shortest digits come from the crate `zmij`, which takes the even digit
  in a tie, as Go does; the standard library does not, so it cannot be used for them.
- **Difference from Prometheus.** Go reads some texts with more than 800 digits before the point wrong, too small by one
  or more powers of ten; the engine reads them right. So a text that is really out of range is an error here, and can
  have a value in Go. Pinned by `a_long_integer_keeps_its_magnitude` and by `LONG_INTEGERS` in `float_literals.py`, which
  computes the right value on its own for the cases of that group. None of them has a point or is out of range.
- **Reason.** Device-dependent arithmetic would give device-dependent thresholds and histogram equality.
- **Pinned by:** the strict-bit groups `numerical_bits`, `portable_arithmetic`, `netdata_composition` and
  `netdata_nesting`, and the group `numerical`.
- **Not pinned:** the harness checks the host it runs on, and CI runs it on linux x86-64 only
  (`.github/workflows/promql-conformance.yml`). No CI run checks another architecture.

### 9. Define deterministic order only where upstream leaves it unspecified

- **Rule.** Where pinned Prometheus builds an intermediate result by iterating a Go map, the engine uses
  first-insertion order: a key takes its place at its first productive step. Explicit sorts, direct instant results
  and the provider's series order keep their own order.
- **The rows of a subquery.** Prometheus completes the matrix of a subquery before a range function walks it
  ([engine.go:2316](https://github.com/prometheus/prometheus/blob/5241a27fe3c6983549fccc32f6e65917408c63cd/promql/engine.go#L2316)).
  The engine creates a row when a series gets its first point, so it sorts the rows into the order of that matrix.
  The order depends on the expression below the subquery:

  | Expression over several steps | Order of its matrix |
  |---|---|
  | Selector, range function of stored series | storage order ([1888](https://github.com/prometheus/prometheus/blob/5241a27fe3c6983549fccc32f6e65917408c63cd/promql/engine.go#L1888), [2316](https://github.com/prometheus/prometheus/blob/5241a27fe3c6983549fccc32f6e65917408c63cd/promql/engine.go#L2316)) |
  | Range function of a subquery | order of the rows of that subquery |
  | Unary minus, `label_replace`, `label_join` | order of the operand; when two rows become equal, all rows go through a Go map, and the joined row stands at the first of its members that has a point |
  | `sum`, `quantile` and the other aggregations with one result for each group | each group at its first member that has a point ([1651](https://github.com/prometheus/prometheus/blob/5241a27fe3c6983549fccc32f6e65917408c63cd/promql/engine.go#L1651)) |
  | All other functions, binary operators, `topk`, `limitk`, `count_values`, `info` | Go map: first seen, first placed |

  A grid whose start and end are equal keeps the order in which the expression returns its rows. At a step of a range
  query or of a subquery the engine does not know which series get their first point at a later step, so there the place
  of a group or of a joined row can still change (class `N11` of `known_differences.json`). Groups of rows that come from
  a Go map keep the storage order: their members have no fixed order in Go either.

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
- **Code.** Range evaluation: `FirstSeen` (`operators/graph/mod.rs`). Rows of a subquery: `MatrixOrder`
  (`operators/graph/mod.rs`) and `SubqueryState::arrange` (`operators/subquery.rs`). Groups of a one-step aggregation: the
  presence order of `operators/group.rs` and `functions/aggregate/topk.rs` (`follow_presence`). Count by value:
  `finish_in_order` (`functions/aggregate/count_values.rs`).
- **Pinned by:**
  - the group `netdata_nesting` (strict bits, all page sizes), which compares the engine with an oracle patched to
    read all four maps in first-insertion order (`netdata_nesting.py`, `REPLACEMENTS`). The answers of the
    unmodified oracle are counted, not judged;
  - `mapped_range_order_is_deterministic_but_instant_and_fixed_order_are_preserved` and
    `one_step_aggregations_order_groups_by_their_first_present_series`;
  - `a_range_function_reads_the_rows_of_a_subquery_in_the_order_of_its_matrix` and the case list
    `subquery_matrix`, for the rows of a subquery;
  - `a_joined_row_stands_at_the_first_of_its_members_for_the_whole_query`, for rows that become equal.
- **Not pinned.** For a map larger than one group, nothing shows that first-insertion order is an order unmodified
  Go can produce: Go seeds each map and walks hashed groups. No test checks it.

### Value fidelity

- **Rule.** Values keep their raw binary64 bits, the stale marker `STALE_NAN_BITS` (`0x7ff0000000000002`) distinct
  from other NaNs, start timestamps, and native histograms whole: schema, spans, buckets, custom bounds and the
  reset hint (`model/value.rs`, `histogram/mod.rs`). Pinned by
  `stale_payload_is_distinct_from_ordinary_nan_in_every_sample_kind`; the harness compares whole histograms
  (`test_complete_histogram_and_exact_boundaries` in `test_compare.py`) and raw bits in the strict-bit groups.
- **Invalid fields.** A histogram with custom buckets has no zero bucket, but division by zero makes its zero count
  NaN. Pinned Go's `Copy` clears the field, and a bare subquery, which shares the histogram, does not
  (`TickVector::copy_checked`, `operators/graph/mod.rs`). Pinned by
  `the_matrix_of_a_subquery_keeps_every_histogram_field`.
- **Compact floats.** An owned histogram keeps its payload in a box (`OwnedHistogram`,
  `model/result.rs`), so a float value stays small. Pinned by
  `float_output_slots_remain_compact` (`OwnedValue` is at most 16 bytes).
- **Reason.** Normalizing values loses what a query can observe; inline histogram fields would enlarge every float.

## Storage and the provider

### Raw samples are paged across metrics and time

- **Rule.** The engine MUST NOT need one metric's whole history, or all selected metrics at one instant, in RAM.
  It reads stored samples one point at a time through provider cursors, folds what a window needs and replays the
  live interval when an exact answer needs the samples again.
  - Pinned along time by `numerical_range_history_length_does_not_grow_retained_raw_memory` and
    `native_range_history_length_does_not_grow_retained_raw_memory` (the same peak sample count for a short and a long
    history).
  - Pinned along series by `a_raw_sum_retains_one_groups_buckets_when_all_members_carry` (a sum of 64 histograms holds
    the buckets of its one group) and `direct_subquery_keeps_one_raw_page_as_series_cardinality_grows` (one open
    cursor for each series).
- **Reason.** A dbengine dataset can exceed RAM along time and along series.
- **Consequence.** Replay trades provider work for memory. Descriptors, groups, histogram payloads, diagnostics and
  owned output still grow with the data: paging does not bound total query memory.
- **Exact temporal quantiles.** `quantile_over_time` and `mad_over_time` select ranks in passes over the window: each
  pass resolves one 4-bit digit of the 64-bit order key, at most 16 passes, and a pass that proves a common leading
  prefix jumps past it (`functions/range/quantile_rank.rs`).
  - The first pass copies the float bits of the window into one vector, and the later passes read that vector
    (`functions/temporal_quantile/temporary_float_bits.rs`, `HeldWindow`). It holds at most 512 values (4 KiB).
    For a window with more, each later pass replays the window from the provider. So a window need not fit in memory.
  - Only when the ranks cannot select the value and the window has more than 12 members does the kernel sort the float
    bits with the pinned Go sort program (`functions/temporal_quantile/mod.rs`, `Pass::Backing`; `quantile_ram`). The
    sort needs the whole window in the vector, also above the limit. It changes the order in the vector, so a pass
    of `mad_over_time` after it replays the window from the provider.
  - Each such function of a query has one vector for all its series and steps. It holds one window, never the history;
    the engine writes no files; the provider supplies no storage for it.
  - Pinned by: `common_prefix_boundaries_keep_selected_keys_and_final_nibble`,
    `completed_populations_preserve_early_and_full_depth_ranks`,
    `current_window_ram_keeps_nan_and_zero_sort_semantics`, `ranked_windows_read_their_samples_once`,
    `a_ranked_window_above_the_limit_is_read_again_and_not_held`,
    `a_held_window_gives_the_bits_of_a_window_that_is_read_again`.

### The series reader

- **Anchors.** A `SeriesReader` (`eval/series/mod.rs`) serves one use of one series and is reused across ticks. It
  has two anchors: `scanned_to`, the latest time examined, gaps included; and `keep_from`, the earliest time the
  consumer can still revisit.
- **Replay.** The consumer can replay any part of `[keep_from, scanned_to]` and gets the same timestamps, sample
  types, values and gaps in the same order. A replay moves neither anchor. A release raises `keep_from` and is
  final.
- **Provider side.** `VectorCursor` (`storage/mod.rs`) is the contract, and `Cursor` of the crate `netdata-agent` serves
  it over the Agent's data (`agent/series.rs`). Both work on inclusive `[from, to]` anchors, one point per call, with no
  page envelope. The provider chooses how to serve a replay (keep pages pinned, use its cache, reacquire the selected
  storage within the anchors), and a failure it returns stays the query's error. Pinned by
  `raw_sum_borrows_exact_hits_and_replays_only_live_carried_histograms` (`operators/tests/selector_groups.rs`: a failed
  `window` ends the query with the provider's message and without a commit) and
  `a_failed_replay_closes_only_its_reader_and_reports_the_error` (`eval/series/tests.rs`).
- **Computed series** keep their completed values in a fixed-capacity ring that releases from its lower
  bound (`eval/series/memory.rs`).
- **Pinned by** `eval/series/tests.rs`: `pin_and_reload_deliver_the_same_typed_stream_and_release_without_a_read`,
  `vector_next_and_window_preserve_one_point_streaming_and_permanent_release`,
  `counter_reset_replay_and_computed_rate_use_independent_anchors`,
  `computed_ring_rotates_without_growth_and_rejects_overflow`.

### What the provider decides

- The same-input contract covers the samples the provider delivers. What those samples are (retained values,
  tiers, counter reconstruction, metric names and labels) is the provider's decision. Retained-data approximation
  belongs to the provider, never to the engine. Not pinned by a test.
- **A label with an empty value is no label.** The engine drops such labels from each series a provider delivers,
  for evaluation and for metadata discovery, as Prometheus's storage does on append (`tsdb/head_append.go`,
  `getOrCreate`). It first validates the labels as they were delivered, so an empty value hides no unsorted,
  repeated, empty or too long name. A provider MUST NOT deliver two series that differ only in such labels.
  - **Code.** `BoundedSeries::accept_labels` (`storage/bounded.rs`): the first read of every series' labels.
    `OwnedLabels::set` (`model/result.rs`) deletes a label that a function sets to "". So no label set inside a query
    has an empty value, and the other code does not look for one. A debug assertion checks each copy of a label.
  - **Pinned by** `a_label_with_an_empty_value_is_no_label` and the case list `empty_label`, for evaluation. Not pinned
    by a test for metadata discovery.
- **A selector sees only its own time range.** No sample outside the range of a selector reaches its readers, as a TSDB
  gives none (`promql/engine.go`, `getTimeRangesForSelector`; `tsdb/querier.go`, `selectSeriesSet`). The bounds of the
  whole query are wider when another selector reads more, and Prometheus's evaluator can look past the range of a
  selector: a fixed `@` below the parameter of an aggregation moves with the step, and `timestamp()` of a selector
  with `@` ignores its offset. The provider's cursor opens with the common part of the reader's bounds and the
  selector's range; where they share no time, no cursor opens.
  - **Code.** `selection_sites` (`plan/bounds.rs`) computes the ranges; `BoundedSeries::vector_cursor`
    (`storage/bounded.rs`) is the only place that opens a provider's cursor, and holds the rule.
  - **Pinned by** `eval/execution/selector_range_tests.rs`,
    `a_cursor_with_wider_bounds_serves_only_the_range_of_its_selector`,
    `a_sample_before_the_window_gives_no_reset_warning_when_another_selector_reaches_it` and the case lists, whose
    oracle serves the same ranges (`oracle/wire/source.go`, `Querier`).
- For the Agent's provider these decisions are in [its integration design](../../../../web/api/promql/DESIGN.md):
  exact and underscore names, the `netdata_*` labels, counter pages and paged dbengine reads.

## Runtime and ownership

### Observations without caps

- **What is observed.** Each query counts provider calls, fetched samples, work units and output samples, keeps the
  sample counts and phase timings of [Query statistics](#query-statistics), and measures its elapsed time
  (`QueryObservations`, `base/accounting.rs`). There are no byte figures.
- **Owned sample units.** `QueryAccounting::resize_samples` updates the units that the query owns now and raises their
  peak before it returns, so no peak is missed. Moving units between owners changes neither figure. Pinned by
  `transfers_preserve_peaks_and_unwind_releases_owned_values`.
- **Plain collections.** Buffers are ordinary `Vec` and `Box` values and shared state has `Arc` owners. Paging bounds
  the raw samples a query holds ([Raw samples are paged](#raw-samples-are-paged-across-metrics-and-time)); the other
  buffers grow with the data.
- **No caps.** The engine enforces no limit on memory, samples, work, regex size, cardinality, output, concurrency or
  time. Cancellation and the deadline are the only controls. Not pinned by a test. The HTTP API gives a query without a
  deadline the 2 minutes of Prometheus (`DEFAULT_TIMEOUT`, `http/mod.rs`). Pinned by `the_earlier_of_two_deadlines_counts`.
  - Reason: one fixed profile is too much for a small device and too little for a large Parent; the user chose to
    set no limits.
- **Without memory.** The points and the JSON of an answer grow with `try_reserve` (`api/answer.rs`; `Writer::step` and
  `Writer::room`, `http/json.rs`): when the system refuses the memory, the answer is 500, "not enough memory for the
  answer". Any other refused allocation ends the process, as everywhere in the Agent. The exceptions are small: the
  value of a string query and the text of an error, which the size of a request limits, and the JSON of one histogram,
  which the Agent's data does not have. Pinned by `an_answer_without_memory_is_an_error_of_its_request`,
  `the_end_of_an_answer_without_memory_is_an_error_too` and `a_long_item_without_memory_is_an_error`.
  - This is a small help only. By default Linux grants the memory and kills the process when it uses too much, and so
    does the memory limit of a container or service.

### Control

- **Rule.** A query that is cancelled, or whose deadline has passed, MUST end within about a second. The engine checks
  the flag and the clock together, at a few places: before provider calls, at each evaluation step and operator, every
  1,024 points or rows, and at each output chunk. The code between two checks MUST NOT take a control or return an
  interruption. The crates under `src/crates/go-compat` know no control; Go's sort calls the caller at each step.
  [CONTROL_POLLING.md](CONTROL_POLLING.md) lists the places and the tests.
  - Reason: checking every item made most functions of the engine able to fail, although only an interruption could
    make them fail, and the clock then needed a budget to stay cheap. The clients' own cancellation takes about a
    second to arrive, so a finer check gains nothing. Prometheus also checks at a few places.
- **Concurrent executions.** A compiled query is immutable: several threads MAY execute one `CompiledQuery`
  (`eval/execution/mod.rs`) at the same time, each execution with its own context. Pinned by
  `immutable_dynamic_plan_preserves_original_contexts_during_concurrent_executions`. Requests of the Agent share
  nothing: each has its own plan, counters and control (`query`, `http/mod.rs`). Not pinned by a test.
- A provider or output failure that has returned keeps precedence over a later cancellation. Pinned by
  `checked_output_preserves_returned_error_and_successful_commit_precedence`,
  `provider_failure_keeps_its_bytes_despite_concurrent_cancellation` and
  `a_failed_read_wins_over_a_stop_at_the_same_time`.
- A control cannot interrupt a provider call that blocks. The provider watches the flag and its own clock
  ([The boundary with the Agent](#the-boundary-with-the-agent)).

### Provisional output

- **Rule.** The sink (`OutputSink`, `model/result.rs`) gets `begin` and `chunk` while the query runs, on the same
  thread, and `commit` at the end. What it gets before `commit` is provisional: a query that fails never commits, and
  returns the error (`execute_accounted`).
- **The public API** keeps the points until `commit`, and gives them only in a complete `Answer` (`api/answer.rs`). The
  HTTP API then writes the JSON (`http/output.rs`). An error after that replaces the text, and the Agent gets the body
  once, complete (`Response::write`). A client never gets a part of an answer. Pinned by
  `an_answer_that_fails_late_is_replaced_by_the_error`.
- **Pinned by:**
  - `grouped_raw_selector_failure_drains_every_remaining_tick` (a provider failure) and
    `vector_binary_duplicate_output_left_error_priority_and_cancellation` (a cancellation after a provisional chunk),
    without a commit;
  - `a_panic_after_provisional_chunks_aborts_and_releases_the_context` and
    `direct_subquery_aborts_provisional_output_on_failure_cancellation_and_panic`: a failure, a cancellation or a panic
    after provisional chunks does not commit.

### Panic containment

- **Rule.** An ordinary Rust panic MUST NOT unwind into C.
  - A panic of the engine or of the HTTP API becomes the answer 500, "internal PromQL error" (`execute_accounted`;
    `respond`, `http/mod.rs`).
  - The one exported function runs inside `contain` (`entry.rs`), which catches what is left and drops its payload.
    The code is 500 then.
  - C calls Rust back only to ask whether long work goes on (`Poll`, crate `netdata-agent`). That function reads a flag
    and the clock, and does not panic.
- **Unwind builds.** Containment needs `panic=unwind`: `lib.rs` of `netdata-promql` refuses to compile with
  `panic=abort`. The workspace's `release-min` profile aborts, so a `release-min` build MUST set
  `CARGO_PROFILE_RELEASE_MIN_PANIC=unwind`.
- **Upstream runtime errors.** A fault that Prometheus recovers from a Go panic keeps its runtime-error form
  (`EvaluationError::Runtime`, `WrappedRuntime`) and is not reported as an engine bug. Pinned by
  `literal_rate_preparation_keeps_late_input_errors_before_duplicates` (Go's recovered "runtime error: negative
  shift amount").
- **Outside containment:** allocator aborts, invalid foreign pointers, foreign unwinding or `longjmp`, and a panic
  during a panic.
- **Pinned by** `test_panic_abort_does_not_compile` (`test_build.py`), `a_panic_stays_inside`,
  `panic_discards_context_and_later_execution_still_works`.

## The boundary with the Agent

- **One call.** The Agent answers a request with one call of `netdata_promql_respond(request, response)`, on the thread
  of the request (`answer`, `src/web/api/promql/api.c`). It returns the HTTP status code, also when C has no body; the
  Agent then answers with a short error of its own. The body goes to C in one piece at the end, and C copies it. Nothing
  outlives the call. Pinned by `the_code_says_why_there_is_no_body` (`tests/entry.rs`).
- **The Agent's data.** Rust reads hosts, contexts, charts, labels and samples through the safe types of the crate
  [netdata-agent](../../../netdata-agent), which owns the C functions behind them. The engine knows nothing of the Agent:
  no C function, no HTTP, and not the crates `netdata-promql` and `netdata-agent`.
- **Who does what.**

  | Side | Owns |
  |---|---|
  | C, `src/web/api/promql` | configuration, access rules, the web client and the ACLK, the list of running requests, the body and its gzip |
  | Rust, crate `netdata-promql`, `http` | the Prometheus HTTP API: form, parameters, limit, statistics, JSON, status codes |
  | Rust, crate `netdata-promql`, `agent` | the search for series, their names and labels, the Agent as the engine's storage |
  | Rust, crate `netdata-promql`, `entry.rs` | the call, and what joins the two modules above |
  | Rust, crate `netdata-promql-engine` | PromQL: parser, evaluation, the order of an answer, kinds and texts of the errors |
  | Rust, crate `netdata-agent` | handles that keep the Agent's data valid, the read position of a cursor, counters, replay |

  `agent` does not use `http`. `http` takes only plain types from `agent` (`Reading`, `Description`, `Usage`), and
  otherwise works over the trait `Store`, so Rust tests reach all of it.
- **Lifetimes.** C owns the bytes that it gives with a request, and they stay valid as the comments in
  `interface.rs` say. What Rust opens in the Agent is a value that gives it back when it is dropped, also after a
  failure or a panic. The fake Agent of the tests fails a test that leaves something open. Everything of a query is
  closed before the body is made. Pinned by `every_failure_of_the_agent_ends_the_request` and
  `nothing_of_the_agent_is_open_when_the_body_is_made`.
- **Stop.** `Request::stop` is a flag of the Agent that another thread sets. Rust reads it atomically
  (`respond`, `entry.rs`; `Cancellation`, `storage/mod.rs`; `Stop`, crate `netdata-agent`).
- **Deadline.** The time crosses the boundary as the time that is left, `Request::timeout_us`. Rust then applies the
  parameter `timeout` or its default. Long work of C asks Rust whether to go on, with a `Poll`: C has no clock of its
  own for a request. The body has a poll of its own (`Response::write`), and that of an error has no limit. Stop and
  deadline are pinned by `the_flag_and_the_time_of_the_request_end_it` and `the_code_says_why_there_is_no_body`.
- **The header.** `interface.rs` holds every type of the call and the exported function. `build.rs` makes
  `netdata-promql.h` from it with `cbindgen`, in Cargo's output directory and in `NETDATA_RUST_HEADER_DIR`, which the
  Agent's CMake build sets. The header is not in the source tree. You MUST NOT edit it: edit `interface.rs`. CMake
  copies the header only when its content changed, and then compiles the C files that include it
  (`NetdataDaemon.cmake`).
- **To add a field to the call:**
  1. Add it to `interface.rs`, with a comment that says what C must know. A shared type is a `pub struct` or a
     `pub enum` with `#[repr(C)]`, or a `pub type`; `build.rs` makes its C name. An enum whose values only C makes needs
     an `expect(dead_code)`. C MUST give an enum only the values that it lists: Rust does not check them, and another
     value is undefined behaviour.
  2. Fill it in `answer` (`api.c`). The C compiler does not report a field that you forget. It is zero.
  3. Use it in `entry.rs`, and test it in `tests/entry.rs`.
- **To read more of the Agent's data,** add it to the crate `netdata-agent`, as
  [its rules](../../../netdata-agent/AGENTS.md) say, and use it in `agent`. You MUST NOT declare a C function in
  `netdata-promql` or in the engine.
- **Tests inside the Agent.** With the feature `agent-tests`, which only a Debug build of the Agent with
  `ENABLE_UNITTESTS` turns on, the crate also exports the functions of `agent_tests.rs`. C tests call them.
- **Metadata discovery** visits one series at a time and opens no cursor (`visit_series`, `api/mod.rs`). Not pinned
  by a test.

## Annotations

- **Texts.** An answer keeps one annotation for each text, the one added last, as pinned Go does (`Annotations.Add`
  and `Merge`, `util/annotations/annotations.go`).
- **Equal texts of several parts of a query.** The answer names the part that pinned Go evaluates last: Go evaluates
  an operand over the whole range before the operation, and an inner part before the outer one. The engine evaluates
  all parts step by step, so an evaluator graph keeps its own annotations apart until those of its operands and of its
  window's arguments are merged (`finish_operators`, `operators/graph/graph_run/mod.rs`). The text of an outer part
  stays over that of a part inside it (`merge_one`, `model/annotations/mod.rs`). Pinned by
  `of_equal_annotations_the_one_of_the_part_evaluated_last_stays` and the `generated_findings` cases
  `warning-place-*`.
- **Incompatible elements.** An operation between a scalar and a vector names the last incompatible element of each
  step, and the answer has the texts of all steps (`ScalarNotes`, `operators/maps.rs`). Pinned by
  `a_scalar_operation_keeps_the_last_incompatible_element_of_each_step` and the `scalar_trim` cases
  `scalar-trim-rejected:*`.
- **Position under a subquery.** An annotation about the range of a function points at the start of the query when
  the range is a subquery (`FoldRun::argument_span`, `eval/execution/operators/mod.rs`): pinned Go evaluates the
  subquery into a matrix selector that has no position (`evalSubquery`, `promql/engine.go`). Pinned by
  `an_annotation_of_a_function_over_a_subquery_points_at_the_start_of_the_query` and the `fold_geometry` cases
  `geometry-subquery-annotation-*`.

## Query statistics

| Field | Meaning | Compared with Prometheus |
|---|---|---|
| `total_queryable_samples` | Prometheus's `totalQueryableSamples`: the samples of the query's windows, a sample once in each window that holds it | yes, exactly, for every passing successful case |
| `samples_read` | Prometheus's `samplesRead`: the samples that the query needs, a sample once for all overlapping windows (see below) | yes, exactly, in the same cases; one form of `info()` can differ (see below) |
| `peak_samples` | the peak of simultaneously owned sample units: a float is 1, a native histogram `floor((176 + 8 × slice lengths) / 16)`, as pinned Go AMD64's `FloatHistogram.Size`. The samples of the series of the answer count, as in Prometheus, and each counts once: the evaluator hands it over (`ValueParts::hand_over`). A scalar and a string do not count | no: the engine owns its samples in its own way |

- **Where.** `Samples` and `weight` (`base/statistics.rs`); the counts in `base/accounting.rs`. The harness
  rules are in [the harness guide](README.md#sample-statistics); `known_differences.json` (`statistics`) records a
  different total or a different number of samples read.
- **Comparison.** A different total or a different `samples_read` fails its case; a different `peak_samples` is
  counted, not judged. Pinned by `test_a_difference_of_a_judged_figure_fails_and_is_named` and
  `test_a_peak_difference_is_counted_not_judged` (`test_case_lists.py`).
- **What `samples_read` counts.** It is what Prometheus's evaluator counts (`IncrementSamplesReadAtStep`,
  `promql/engine.go`), not the work of the storage: `samples_fetched` counts every sample that the provider delivers,
  a replayed one again. A native histogram counts as its weight.
  - An instant selector counts the sample that it selects, at each step, also when several steps select the same one.
    `timestamp()` of a selector and the info series of `info()` count one for each selected point. A smoothed instant
    selector counts nothing, as in the total.
  - A range function counts each sample that is inside a window, once for all windows. A sample between two windows
    does not count, although the engine can read it.
  - A raw matrix, such as `m[5m] smoothed`, counts the samples that it returns.
  - An expression that `@` makes independent of the step counts its samples once. The parameter of an aggregation is
    the exception: Prometheus evaluates it at each step, so a selector with `@` in it counts at each step
    (`FixedRaw::reads_per_tick`, `eval/execution/operators/mod.rs`). A range function there reads its window once.
  - A subquery gives the samples of an inner step to the first outer step at or after it. When the window of that
    outer step does not hold the inner step, the samples do not count (`MergeSamplesReadFromSubquery`,
    `util/stats/query_stats.go`; `OuterWindows`, `operators/subquery.rs`). The engine finds this out once for each
    inner step and keeps it in `QueryAccounting::reads_unused`.
  - The exception: `info()` below a subquery with `@`, such as `predict_linear(info(m)[3s:1s] @ 8, 2)`. Prometheus reads
    the info series up to the last step of the subquery, also after the time range of the query, because the select
    hints of `info()` replace that range (`infoSelectHints`, `promql/info.go`). The engine reads no sample outside the
    time range of the query, so it counts fewer. No window uses these steps, so the values are equal; but where
    an info series has a histogram there, Prometheus returns an error and the engine an answer. Not pinned by a test.
  - Pinned by `samples_read_counts_a_selected_sample_at_each_step_and_a_window_sample_once` and
    `samples_read_leaves_out_the_subquery_steps_between_two_windows` (`eval/execution/tests/statistics.rs`), with the
    figures of Prometheus, and by each case list. `ranked_windows_read_their_samples_once` and
    `overlapping_numeric_windows_keep_tick_local_results_and_unique_reads` pin that a later pass counts nothing. In
    `tests/query-corpus`, `TestPromQLGeneratedCorpus` pins the figures of a running Agent for `last_over_time` and
    `quantile_over_time`.
- **`info()`.** The points of each info series that the identifying matchers of `info()` select count in
  `total_queryable_samples` at each step, also at a step where another info series wins the join (`Range::finish`,
  `functions/info/range.rs`). Pinned by `range_info_keeps_a_carried_base_and_credits_the_selected_candidates`.
- **The timestamp selector.** `timestamp()` of a selector holds one unit of `peak_samples` for the point it selects,
  also for a native histogram, as pinned Go does (`ClockMember`, `eval/series/selector.rs`). Pinned by
  `a_timestamp_selector_holds_one_unit_for_a_histogram_of_any_size`.
- **Timings.** The engine reports four of Prometheus's six timing fields. The HTTP API writes 0 for `execQueueTime`,
  because there is no admission queue. The sixth, `resultSortTime`, is the sort of a matrix result, which the public
  API does and adds to both totals (`api/mod.rs`). The observations are taken before the output commits. Pinned by
  `primary_logical_windows_exclude_output_replay_and_compose_subqueries` (the committed statistics equal the reported
  ones).
- **The peak and Prometheus.** A plain selector has the peak of Prometheus. A function over a window often has a smaller
  one, because the engine reads the window in pages and does not hold it. Pinned by
  `a_sample_of_the_answer_counts_once_in_the_peak` (`eval/execution/tests/statistics.rs`), with figures of Prometheus' own
  test.
- **Weights.** `weight` gives the `peak_samples` units of the table. Pinned by
  `weights_use_admitted_slice_lengths_and_conversion_fields`.
- **Float predecessors.** A float that replaces a float takes over the predecessor's sample units instead of adding
  new ones, and the copy completes before the units move (`functions/range/reduce.rs`). Pinned by
  `previous_float_owners_are_reused_and_keep_output`.
- **Failed queries** keep the participation they reached. Pinned by the `failed_statistics_*` and
  `cancelled_statistics_*` tests in `eval/execution/tests/statistics.rs`.
- These are sample units, and no limit uses them.

## The order of a matrix

- **Rule.** The public API sorts the series of a matrix by their label sets with the pinned Go sort program
  (`go_std::sort`, the crate `src/crates/go-compat/go-std`): the same comparisons and swaps as Go, so series with equal
  label sets keep their Go order (`Collected::commit`, `api/answer.rs`). The limit of the HTTP API applies after the sort.
- **Reason.** A result can have several series with equal labels. A stable order, or another sort, changes which of them
  comes first.
- **Pinned by** the group `go_sort`, `label_keys_have_the_order_of_the_label_sets` and
  `a_matrix_is_sorted_and_its_limit_keeps_the_first_series`.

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

- Samples and evaluation run on a millisecond grid. A request (`QueryTime`, `plan/time.rs`) carries seconds and
  nanoseconds and a nanosecond step, and `EngineOptions` a nanosecond lookback; the engine projects them onto the
  millisecond grid as pinned Go does.
- Pinned by the groups `precision` and `protocol_primitives`.
