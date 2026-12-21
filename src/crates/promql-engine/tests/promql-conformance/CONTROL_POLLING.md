# Control checks and the deadline clock budget

How the engine checks cancellation and the deadline: the C control-state exports, the cadence of raw-sample reads,
the rule for evaluator loops and the deadline clock budget. Paths are relative to the crate directory,
`src/crates/promql-engine`, except those under `src/web/api/promql/` and `src/database/`. The measurements that led to
these rules are in the git history of this file and in the commit messages of the changes.

## C control-state exports

- `netdata_promql_control_state` and `netdata_promql_callback_control_state` report the status and the remaining
  time from one clock read (`control_state` in `c_abi/mod.rs`, `Control::check_remaining_with` in `storage/mod.rs`).
  Cancellation is observed first and keeps precedence over expiry. Without a deadline they read no clock; a
  cancelled control with a deadline still reports its remaining time.
- Unlike `Control::check`, the exports read the clock at every call (see
  [Deadline clock budget](#deadline-clock-budget)).
- Tests: `control_snapshot_samples_one_clock_and_preserves_cancellation_precedence` (absent, future, equal and
  expired deadlines, with and without cancellation; it counts the clock reads) and
  `owned_and_borrowed_control_snapshots_preserve_status_and_remaining_time` (both exports).
- `c/control_poll.c` polls the owned export in a loop. Its arguments are the mode (0 no deadline, 1 active deadline,
  2 expired deadline, 3 cancelled with a deadline) and the number of polls. The harness runs it once with `1 100000`
  (`test_c_programs.py`) and checks only its assertions. To time it against a library built another way, compile
  it against that static archive and `include/netdata-promql.h`, with the native libraries that rustc reports for
  the archive.

## Raw-sample cadence

- **Streaming rows.** Query execution reads samples through rows (`Row`, `model/point.rs`). `Row::tick` checks the
  cancellation flag at every point the row delivers or replays and reads the deadline clock once per
  `CONTROL_STRIDE` (1,024) points. `Row::begin` reads the clock at every call. A row made without `Row::begin`
  (in `eval/series/cursor/mod.rs`, window replays and traversals) starts a fresh stride.
- **Per-sample sites.** Window loops, fold kernels, instant lookups and float copies call `check_cancelled()`, so
  cancellation is observed at the next sample.
- **Subquery results** are read back through computed-series readers (`operators/subquery.rs`,
  `DirectValueReader`); their point reads go through `Row::tick`.
- **The Agent's C cursor.** `cursor_next` reads the points of the page bound to the cursor with no read operation
  and no poll (`provider.c:804-862`). For the next page, `project_next` gives dbengine the read operation whose
  `poll` is `promql_read_poll` (`provider.c:555`); dbengine polls it when it opens, positions or advances a reader
  window and when it loads a page (`rrdeng_read_operation_poll` in `src/database/engine/demand.c`).
- **Page walks.** `walk_scheduled_pages` (`storage/mod.rs`), compiled only for tests and the helper programs,
  keeps the same cadence: a per-page `ControlStride` makes a full check every 1,024 samples, and the walk reads
  the clock at its entry and before each page and seek.
- **Accepted consequences.** An expired deadline can be noticed up to 1,024 samples later; C cancellation, up to one
  page later. An invalid sample after a mid-page expiry can report its storage error instead of `Deadline`.
- **Tests.** Test builds count deadline clock reads by call site (`clock_reads` in `storage/mod.rs`).
  `raw_sample_walks_amortize_deadline_clock_reads` fails when a site reads the clock more than once per four fetched
  samples in any of 19 range shapes (3 series of 20,000 samples, 316 steps);
  `raw_sample_walk_observes_deadline_mid_walk` checks that a long walk still stops.

## Evaluator loop rule

A loop whose length depends on the input (series, points, steps, buckets, label bytes, expression size) MUST bound
the engine work between two control checks. The rule is a latency bound and a cost cap:

- **Cancellation at every item.** The cancellation flag is checked at every item. On a streaming row an item is a
  point the row delivers or replays (`Row::tick`), a lookup that delivers no point and re-uses the member's held
  one (`RowScheduledInput::walk` in `eval/series/scheduled.rs`), or a step of the in-memory quantile sort
  (`functions/temporal_quantile/temporary_float_bits.rs`). Elsewhere it is a `Control::check`, `check_cancelled` or
  `ControlStride::tick` per item.
- **The clock at least once per `CONTROL_STRIDE` items.** The deadline clock is read at least once per
  `CONTROL_STRIDE` (1,024) items: the latency bound. A streaming row and a `ControlStride` read it exactly once per
  stride: the cost cap. A per-item `Control::check` reads it once per `CLOCK_CHECKS` (64) full checks (the clock
  budget below); the member loops of `info()` (`functions/info/range.rs`) do. The rows that drain a group
  (`eval/execution/operators/group.rs`) start each drained step with `Row::begin`, which reads the clock at every
  call. The full checks at walk entry, before each page and seek, and before the other provider calls of the budget
  section read it at every call; per output step checks read it within the budget. The bound counts items, not work
  units.
- **Constant-size work** (one point's arithmetic, a fixed header) needs no check of its own.
- **Provider polls do not count.** A provider can poll the control inside its cursor (the Agent's does through
  dbengine's read operation), but resident and computed data replay without a provider call, so the engine does
  not rely on it.
- **Test.** The cancellation tests in `eval/execution/operators/tests/mod.rs` cancel at the moment a work unit is
  charged (`test_storage::interrupt_after_units`) and bound the work charged after it by
  `CANCELLATION_OVERSHOOT_BOUND` (1,024 units).

The rule is not met everywhere yet. Known exceptions:

| Where | Grows with |
| --- | --- |
| Native-histogram bucket loops on a streaming row: `HistogramWork::check`, `check_cancelled` and `step` (`histogram/work.rs`) do not check when the work belongs to a row | buckets |
| Label hashing (`model/label_hash.rs`, `field`): one check per 32 KiB chunk | label bytes, by design per chunk |
| `label_replace` (`functions/label_functions.rs`): the replacement's length is charged as work in one charge between two checks; the expansion itself checks | replacement length |
| Rows made without `Row::begin` start a fresh stride: a row with fewer than 1,024 points never reads the clock from `Row::tick` | deadline only; per-member full checks elsewhere read the clock within the clock budget, and the cursor open of each member reads it at every call |

## Deadline clock budget

A deadline is set for every Agent request whose web client has a timeout; the Agent passes the remaining time
(`src/web/api/promql/api.c`). A `timeout` parameter sets another deadline, and the earlier of the two applies
(`promql_operation_activate` in `src/web/api/promql/operations.c`). Reading the clock in every full check made those
reads a large share of query time; the budget removes most of them with the same answers and work.

- **The budget.** `Control::check` reads the clock once per `CLOCK_CHECKS` (64, `storage/mod.rs`) full checks of one
  control on one thread. The cancellation flag is still read at every check. The budget is a thread-local value
  keyed by the control's address and deadline: no check writes shared memory, and a control at another address, or
  with another deadline, reads the clock at its first check. A new control at a reused address with an equal
  deadline takes over the budget that is left; this is harmless, because the deadline is the same. Once a read finds
  the deadline expired, every later full check reads the clock again and reports it.
- **Unconditional reads (`Control::check_now`).** Where the work until the next check can block or is long, a check
  reads the clock at every call:
  - `ControlStride` and `Row::tick` boundaries (every 1,024 items) and `Row::begin`;
  - a page walk: entry (cursor open), before each `seek` and each page `next`;
  - before each provider `select` and `SeriesSelection::next` (`plan/catalog.rs`, `c_abi/discovery.rs` with its
    `open`), and before each streaming, matrix and window cursor open (`eval/series/cursor/mod.rs`);
  - in the C adapter (`c_abi/provider.rs`), before `selection_open`.
- **Scope entry.** `Control::observe` (at every query and C call entry, and at the start of a page walk) makes the
  next full check read the clock, so a deadline that expired before the call, or between compile and execute, is
  noticed at the first check. A streaming row starts with `Row::begin` instead.
- **The bound.** An expired deadline is noticed within 64 full checks, within 1,024 items on a stride, and before the
  next page, seek, selection or cursor open of the list above. So at most one such provider call runs after the
  expiry; the point reads of a streaming row stay bounded by its stride. In work, the latency is at most 64 times the
  longest stretch between two checks. The known exceptions above are stretches between checks: a repeated one is
  multiplied by up to 64 (for example 64 label-hash chunks of 32 KiB); a single long stretch is followed by at most
  63 checks.
- **Not changed.** The C exports `netdata_promql_control_state` and `netdata_promql_callback_control_state` read the
  clock at every call. The Agent's code in `src/web/api/promql/` calls them through `promql_read_status` and
  `promql_read_poll` (`memory.h:128-143`), not at each per-point `cursor_next`: a point of the page bound to a
  cursor is read with no read operation and no poll (`provider.c:804-862`, `rrdeng_reader_point` at 821). These are
  all its call sites, by caller:
  - Provider callbacks, during a query:
    - at the entry of the query-open, selection-open, selection-next and cursor-open callbacks (`provider.c:151`,
      `190`, `220`, `253`), and for each matcher that selection-open reads to decide whether only names are needed
      (`196`);
    - in the page reads of a cursor: `project_next` and `cursor_release_to` give dbengine the read operation of
      `cursor_operation` (`provider.c:536-542`, `555`, `1001`), whose `poll` is `promql_read_poll`
      (`memory.h:148-152`). dbengine polls it when it opens, positions or advances a reader window and when it
      loads a page (`rrdeng_read_operation_poll` in `src/database/engine/demand.c`), not for each point;
    - before each page acquisition while selection-next freezes the pages of a metric (`metadata.c:481`);
    - in the metadata loops of selection-next (`promql_metadata_next`): at each pass over hosts and metrics
      (`metadata.c:697`), when it takes the next host and while it waits for a busy host (`selection_host`, 528 and
      559), for each metric it examines (390), for each host or chart label it reads (236) and while it loads
      archived chart labels (410).
  - Sinks and encoders the engine calls, during a query or a discovery call:
    - the output sink: for each output point (`output.c:338`), every 1,024 series when its series table grows
      (193), at each step of merging two series with the same labels (438, 456), and for each series at commit
      when series were merged (573);
    - the discovery sink: every 1,024 entries when its table grows (`discovery.c:67`) and at each probe of a hash
      collision (102);
    - key encoding (`keys.c:12`, `80`) and the response body (`body.c:76`, `122`, `164`, `182`, `221`): once per
      8 KiB window of an append, read, compare or key field, at the seal and at each gzip step. The same encoders
      also serve the responses outside a query.
  - Outside a query, with the call control of the request:
    - request parsing (`request.c:19`, `44`, `48`, `198`, `215`, `229`, `239`) and the label name of the URL
      (`api.c:279`);
    - the metadata endpoint: `promql_metadata_describe` for each host (`metadata.c:641`), each catalogue step
      (657), while it loads a description (600) and before each description it reports (620); then the sort and
      the write of the descriptions (`discovery.c:343`, `360`), after the gzip (423) and in the limit parameters
      (452);
    - `operations.c:44` (timeout) and `56-58` (activation) call `netdata_promql_control_state` directly.

  Checks without a deadline read only the flag. No work, sample or memory figure changes.
- **Tests.** `clock_budget_reads_once_per_budget_and_cancellation_at_every_check` and
  `clock_budget_notices_expiry_within_the_budget_and_then_at_every_check` pin the budget;
  `deadline_expiring_in_a_page_load_stops_the_walk_at_the_next_page` (the walk stops after 4 page reads),
  `deadline_expiring_in_a_long_page_stops_the_walk_at_the_stride` and
  `deadline_expiring_in_a_row_is_noticed_at_its_stride` pin the unconditional sites;
  `deadline_expiring_in_label_comparisons_is_noticed_within_the_clock_budget` expires a `quantile by` at seven points;
  `deadline_clock_budget_keeps_figures_and_bounds_reads_per_check` bounds the budgeted reads of ten query shapes by
  one per 64 checks plus one per scope entry, and compares every reported figure with and without a deadline. Test
  builds simulate the expiry through `clock_reads::expire_after`.
