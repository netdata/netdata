# Where the engine checks its control

A control carries a cancellation flag and an optional deadline. A query that is cancelled, or whose deadline has
passed, MUST end within about a second. The engine checks at a few places that every query passes often enough for
that. Between two checks the code computes and knows no control. Paths are relative to the crate directory,
`src/crates/promql-engine`, except those under `src/web/api/promql/` and `src/database/`.

## The check

- `Control::check` (`storage/mod.rs`) reads the flag, and the clock if there is a deadline. A cancellation wins over a
  deadline that has passed. There is one kind of check, and it keeps no state.
- `ControlStride::step` counts the steps of a long loop and checks once per `CONTROL_STRIDE` (1,024) steps.
  `ControlStride::steps` counts several steps at a time and checks at most once.
- A check costs two reads. It MUST NOT run for each point, bucket, label or byte.

## The places

| Place | Code |
| --- | --- |
| The start of a C call outside a query: parse a time, a duration or a limit; compile a selector or match with it; list metadata | `c_abi/protocol.rs`, `c_abi/selection.rs`, `c_abi/discovery.rs` |
| The start of the compilation | `Engine::compile`, `eval/execution/mod.rs` |
| The start of an execution, before it opens the provider and after the selection | `eval/execution/mod.rs` |
| Before each selection, each series taken from it and each cursor open | `storage/bounded.rs` |
| Each evaluation step of a row (`Row::begin`), and every 1,024 points that the row delivers or replays, lookups that deliver no point and steps of the in-memory quantile sort (`Row::tick`) and open windows that a point is folded into (`Row::tick_windows`) | `model/point.rs` |
| Each evaluation step of a query that reads no series | `eval/execution/scalar.rs` |
| Each operator at each evaluation step | `reduce_node`, `eval/execution/operators/graph/graph_run/dispatch.rs` |
| Each operator when its state is built, and each series in the loops that build the members of a group, match the labels of two vectors, rewrite labels before the evaluation or name the output | `operators/group.rs`, `operators/numeric.rs`, `operators/graph/mod.rs`, `graph_run/mod.rs`, `functions/binary/vector_matching.rs` |
| Every 1,024 rows of vector matching and of `count_values`, and once when the groups of `count_values` are finished | `graph_run/binary.rs`, `operators/parameter_aggregates.rs` |
| Every 1,024 steps of a sort whose comparisons are expensive or whose items are series: the C callback sort (also at its start), the sorts of the output, the order of a collected result | `c_abi/sort.rs`, `operators/graph/mod.rs`, `model/result.rs` |
| Each operand of a chain of operators, when the query finishes after its last step | `finish_operators`, `graph_run/mod.rs` |
| Each output chunk and the commit | `c_abi/output.rs`, `model/result.rs` |

A new operator needs no check of its own if it runs in the graph and reads its samples through a row. Add one only for
a loop over all series that does expensive work for each of them outside a step.

## What a check does not cover

- **One value.** Compiling a regex, matching it, hashing or copying one label, reading one number, the arithmetic of
  one histogram and the visit of its buckets (`netdata_promql_callback_histogram_buckets`) run to the end. Their time
  grows with the size of that one value.
- **The compilation.** It checks once, at its start. Its time grows with the length of the query: about a second for the
  worst shape found (400,000 operators) in a query of 1 MiB.
- **The annotations.** They are merged after the last step. A million different ones take about a second.
- **A provider call.** The engine cannot interrupt a callback. The provider asks for the state of the control itself
  (`netdata_promql_callback_control_state`).
- **A failure that has returned.** The error of a provider or of an output callback keeps precedence over a later
  cancellation.

## The Agent's side

- `src/web/api/promql/operations.c` sets the flag when the client has gone (it looks once per second) and when the
  Agent shuts down; a cancel message of Netdata Cloud sets it too. The deadline comes from the `timeout` parameter or
  from the request; the earlier of the two applies. A query without either gets 2 minutes; discovery and metadata
  requests without a deadline have none.
- `netdata_promql_control_state` and `netdata_promql_callback_control_state` report the status and the time left from
  one observation of the clock. The Agent calls them through `promql_read_status` and `promql_read_poll`
  (`read-frame.h`): at the entry of its provider callbacks, in its metadata loops, in its output sink and encoders,
  and, through dbengine's read operation, when a page is loaded (`rrdeng_read_operation_poll` in
  `src/database/engine/demand.c`). A point of the page that a cursor already holds is read without asking.

## Tests

- `no_operator_works_long_without_a_check` (`eval/execution/operators/tests/cancellation.rs`) runs 45 query shapes and
  measures the longest stretch of counted work between two checks: at most 400 units per series over 1,000 series,
  and at most 8,192 units inside long windows. If you add an operator, add its shape to `SHAPES`. The test sees only
  the shapes that it runs, and only what counts work.
- `many_steps_do_not_work_long_without_a_check` does the same for 20,000 steps without output and for points that
  belong to thousands of open windows. `a_chain_of_operators_checks_for_each_operand_while_it_finishes` counts checks.
- The other tests of that file cancel while work is counted and bound the work that still follows.
- `a_stride_checks_once_per_1024_steps`, `a_row_checks_when_it_begins_and_once_per_1024_points` and
  `a_stopped_query_opens_no_cursor` (`storage/mod.rs`) pin the check itself, for a cancellation and for a deadline.
- `control_snapshot_samples_one_clock_and_preserves_cancellation_precedence` (`storage/mod.rs`) and
  `owned_and_borrowed_control_snapshots_preserve_status_and_remaining_time` (`c_abi/tests.rs`) cover the two exports.
- `c/control_poll.c` calls the owned export in a loop. Its arguments are the mode (0 no deadline, 1 active deadline,
  2 expired deadline, 3 cancelled with a deadline) and the number of calls. `c/long_window_under_deadline.c` runs a long
  window under a deadline that has passed and checks that the query closes every handle.

Measured with 100,000 series of 8 points in the development build on a busy machine, 55 query shapes: the longest
stretch between two checks was 0.6 seconds (the groups of one step of `count_values`), then 0.4 seconds (the states of
the operators of `sum by` over rewritten labels). These stretches are passes that handle every series once without a
check. With 10 times the series such a pass takes about 10 times as long.
