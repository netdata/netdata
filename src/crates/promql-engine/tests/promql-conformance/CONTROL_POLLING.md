# C control-state polling

The C control-state exports report cancellation/deadline status and remaining time. Previously an active deadline
caused two clock reads: one in `Control::check()`, followed by another for the duration. Netdata calls this interface
while reading storage points. A retained playground CPU profile confirmed the path through `rrdeng_reader_point`,
`promql_read_poll` and `netdata_promql_callback_control_state`.

The exports now use one timestamp for both status and duration. Cancellation is observed first and retains
precedence over expiry. No deadline means no clock read; a cancelled control with a deadline still reports remaining
time. This snapshot change kept every polling location; the raw-sample cadence below later changed them. The exports
still read the clock at every call; the Rust `Control::check()` later moved to a clock budget (see "Deadline clock
budget" below).
There is no new heap allocation, retained query state, ABI field, timer, limit or deadline policy.

The deterministic unit panel covers absent, future, equal and expired deadlines with and without cancellation,
counts clock invocations, and checks cancellation ordering. The C-interface unit panel exercises both owned and
borrowed exports. [control-poll-qualification.json](https://github.com/ktsaou/netdata/blob/62d24e4e1c4cbd071900d5cdb5422c49f538ab29/src/crates/promql-engine/tests/promql-conformance/control-poll-qualification.json) binds the source, both build
profiles, unit results, strict Clippy and native C measurements. Broad expression and foreign-platform captures
remain attributed to their earlier sources; they were not repeated for this local snapshot change.

## Component measurement

Each run polls an actual C control two million times. These are medians of six alternating before/after pairs after
one warmup pair, on the development host. They measure the interface, not end-to-end query performance.

| Control | Release before → after | Size-optimized before → after |
| --- | ---: | ---: |
| No deadline | 10.22 → 10.83 ms | 30.30 → 29.73 ms |
| Active deadline | 122.58 → 67.51 ms | 147.34 → 90.92 ms |
| Expired deadline | 143.33 → 92.58 ms | 168.39 → 112.34 ms |
| Cancelled, deadline present | 66.24 → 66.23 ms | 91.26 → 90.14 ms |

The release no-deadline control is 0.61 ms slower per two million polls, about 0.30 ns per call. Cancelled controls
already used one clock read. The measured executable grows by 130 bytes of code in release and 96 bytes in
release-min, with unchanged data/BSS. Other query costs and the remaining live timeouts are separate findings.

To reproduce the component measurement on a supported Unix build, build the static library with the chosen profile,
then compile [control_poll.c](c/control_poll.c) against that exact archive and the matching header:

```sh
cargo build --locked --features fixtures --profile release --lib
cc -O2 -I include tests/promql-conformance/c/control_poll.c \
  ../target/release/libnetdata_promql_engine.a -ldl -lpthread -lm -o ../target/control-poll
../target/control-poll 1 2000000
```

Run from the crate directory; substitute the actual target directory if `CARGO_TARGET_DIR` is set. Modes 0/1/2/3
select no deadline, active deadline, expired deadline and cancelled-with-deadline respectively. Build and retain
both revisions before alternating runs. A component gain does not establish that a dashboard timeout is resolved.

## Raw-sample deadline cadence

Raw-sample walks previously read the deadline clock about three times per sample: in walk validation, in the
per-sample window and fold kernels, and through the C cursor's per-point dbengine poll.

- **Walk stride:** `walk_scheduled_pages` owns the deadline cadence. A per-page `ControlStride` makes a full check
  every 1024 samples. The existing full checks at walk entry, before each page and seek, and per output step remain;
  the first three read the clock at every call, the per-step checks within the clock budget below.
- **Per-sample sites:** window loops, fold kernels, instant lookups and constant-time float copies call
  `check_cancelled()`. Rust cancellation is therefore still observed at the next sample.
- **Derived points:** subquery-derived points have no enclosing walk, so `derived_range` keeps a full check per point.
- **C cursor:** `cursor_next` polls before each page acquisition. The inner point loop reads at most one page
  without polling.
- **Accepted consequences:** an expired deadline can be noticed up to 1024 samples later; C cancellation can be
  noticed up to one page later. An invalid sample after a mid-page expiry can report its storage error instead of
  Deadline.

Test builds count deadline clock reads by call site. `raw_sample_walks_amortize_deadline_clock_reads` fails if
any site reads the clock more than once per four fetched samples across 19 range shapes;
`raw_sample_walk_observes_deadline_mid_walk` checks that a long walk still stops. Fixture clock reads (3 series ×
20,000 samples, 316 steps):

| Query | Before | After |
| --- | ---: | ---: |
| `rate(x[2m])` | 603,123 | 143,343 |
| `avg_over_time(x[10m])` | 2,423,331 | 143,391 |
| `quantile_over_time(0.5, x[10m])` | 23,330,185 | 438,337 |
| `mad_over_time(x[10m])` | 43,994,769 | 603,369 |

Remaining reads are per page, walk, step or label operation, not per raw sample. `count_over_time` prefix reads from
temporary backing still check per entry; they are computed values, not raw samples.

### Live measurement

Playground VM, serial, five passes per query at a fixed end time (`1793860680`), before and after deployment of
`214e633f64`. Before and after span an Agent restart.

| Query | Before median | After median | Ratio |
| --- | ---: | ---: | ---: |
| `sum(rate(system_net[2m]))`, 1h at 60s, 18 series | 0.722 s | 0.529 s | 0.73 |
| same, 15s step | 2.738 s | 2.002 s | 0.73 |
| same, 6h | 4.315 s | 3.134 s | 0.73 |
| `sum(avg_over_time(system_net[1h]))` | 4.307 s | 2.581 s | 0.60 |
| `sum(quantile_over_time(0.9, system_net[10m]))` | 14.136 s | 9.062 s | 0.64 |
| `sum by (host)(rate(cgroup_cpu[2m]))`, 194 series | 11.570 s | 8.909 s | 0.77 |

Result digests and fetched samples are identical for every query. Work counters differ by 172 to 10,282 units out
of 18 to 277 million, growing with steps and series; the change keeps every work increment and the pinned work
tests pass, so this is attributed to metadata changed across the restart (not verified). Repeated raw-sample reads
remain the dominant cost; fetched samples are unchanged by design.

## Evaluator loop rule

A loop whose length depends on the input (series, points, steps, buckets, label bytes, expression size) MUST bound
the engine work between two control checks. The rule is a latency bound and a cost cap:

- **Cancellation at every item.** The cancellation flag is checked at every item. On a streaming row an item is a
  point the row delivers or replays (`Row::tick`), a lookup that delivers no point and re-uses the member's held
  one (`RowScheduledInput::walk` in `src/eval/streaming/scheduled.rs`), or a step of the in-memory quantile
  sort. Elsewhere it is a `Control::check`, `check_cancelled` or `ControlStride::tick` per item.
- **The clock at least once per `CONTROL_STRIDE` items.** The deadline clock is read at least once per
  `CONTROL_STRIDE` (1,024) items: the latency bound. A streaming row and a `ControlStride` read it exactly once per
  stride: the cost cap. A per-item `Control::check` reads it once per `CLOCK_CHECKS` (64) full checks (the clock
  budget below); the member loops of `info()` (`src/functions/info/range.rs`) and the rows that drain a group
  (`src/eval/execution/query/group.rs`) do. The full checks at `Row::begin`, at walk entry, before each page and
  seek, and before the other provider calls of the budget section read it at every call; per output step checks
  read it within the budget. The bound counts items, not work units: 1,024 points of a native histogram with 160
  buckets are about 1.2 million units.
- **Constant-size work** (one point's arithmetic, a fixed header) needs no check of its own.
- **Provider polls do not count.** A provider can poll the control inside its cursor (the Agent does at each page
  acquisition), but resident and computed data replay without a provider call, so the engine does not rely on it.
- **Test.** The cancellation tests in `src/eval/execution/query/tests/mod.rs` cancel at the moment a work unit is charged
  (`test_storage::interrupt_after_units`) and bound the work charged after it by `CANCELLATION_OVERSHOOT_BOUND`
  (1,024 units).

The rule is not met everywhere yet. Known exceptions, as the longest engine-only stretch between two checks
(work units, dev profile, measured at `1029c7bf3e` with the `check-probe` instrumentation):

| Where | Longest stretch | Grows with |
| --- | ---: | --- |
| Native-histogram bucket loops on a streaming row: `HistogramWork::check`, `check_cancelled` and `step` do not check when the work belongs to a row | 1,142 per point (160 buckets) | buckets |
| Label hashing (`label_hash.rs`, `field`): one check per 32 KiB chunk | 10,000 (10 KB values), at most 32,768 | label bytes, by design per chunk |
| `label_replace` bookkeeping: one charge for the literal | 200,000 (200 KB literal) | literal length; the expansion itself checks |
| Histogram `emit` tail | 8 | constant |
| Stretches that charge no work: a 50-term `g + g + …` over 2,000 series, `g or n` planning, collecting `p[1h]` | 0 units for 102 ms, 14.5 ms and 11 ms | terms × series; not located |
| Rows made without `Row::begin` (`src/eval/streaming/cursor/mod.rs`, window replays and traversals) start a fresh stride: a row with fewer than 1,024 points never reads the clock from `Row::tick` | deadline only; per-member full checks elsewhere read the clock within the clock budget, and the cursor open of each member reads it at every call | — |

## Deadline clock budget

With a deadline set (the Agent always sets one: `src/web/api/promql/operations.c`), a clock read in every full check
cost about 23 ns. On 21 workload queries of an optimized build the reads took a median 25% and up to 70% of query time
(`quantile by` over 1,640 series: 66.6 million reads). A prototype that read the clock once per 64 full checks removed
a median 26% and up to 66%, with identical answers and work.

- **The budget.** `Control::check` reads the clock once per `CLOCK_CHECKS` (64, `src/storage/mod.rs`) full checks
  of one control on one thread. The cancellation flag is still read at every check. The budget is a thread-local
  value keyed by the control's address and deadline: no check writes shared memory, and a control at another address,
  or with another deadline, reads the clock at its first check. A new control at a reused address with an equal
  deadline takes over the budget that is left; this is harmless, because the deadline is the same. Once a read finds
  the deadline expired, every later full check reads the clock again and reports it.
- **Unconditional reads (`Control::check_now`).** Where the work until the next check can block or is long, a
  check reads the clock at every call:
  - `ControlStride` and `Row::tick` boundaries (every 1,024 items) and `Row::begin`;
  - the walk: entry (cursor open), before each `seek` and each page `next`;
  - before each provider `select` and `SeriesSelection::next` (`src/plan/query_catalog.rs`, `src/c_abi/discovery.rs`
    with its `open`), and before each streaming, matrix and window cursor open (`src/eval/streaming/cursor/mod.rs`);
  - in the C adapter (`src/c_abi/provider.rs`), before `selection_open` and each temporary-storage create, read and
    write.
- **Scope entry.** `Control::observe` (every query and C call entry, and every walk) makes the next full check read
  the clock, so a deadline that expired before the call, or between compile and execute, is noticed at the first
  check.
- **The bound.** An expired deadline is noticed within 64 full checks, within 1,024 items on a stride, and before
  the next page, seek, selection, cursor open or temporary-storage transfer of the list above. So at most one such
  provider call runs after the expiry; the point reads of a streaming row stay bounded by its stride, as before. In
  work, the latency is at most 64 times the longest stretch between two checks. On the workload, the prototype (which
  had fewer unconditional reads than this change) moved the longest work between two clock reads from 3,201 to 5,220
  units. The known exceptions above are stretches between checks: a repeated one is multiplied by up to 64 (for
  example 64 label-hash chunks of 32 KiB); a single long stretch is followed by at most 63 checks.
- **Not changed.** The C exports `netdata_promql_control_state` and `netdata_promql_callback_control_state` read the
  clock at every call. The Agent's code in `src/web/api/promql/` calls them through `promql_read_status` and
  `promql_read_poll` (`memory.h:128-143`), not at each per-point `cursor_next`: a point of the page bound to a
  cursor is read with no read operation and no poll (`provider.c:808-866`, `rrdeng_reader_point` at 825). These are
  all its call sites, by caller:
  - Provider callbacks, during a query:
    - at the entry of the query-open, selection-open, selection-next, cursor-open and temporary-create callbacks
      (`provider.c:154`, `194`, `224`, `257`, `1116`), and for each matcher that selection-open reads to decide
      whether only names are needed (`200`);
    - in the page reads of a cursor: `project_next` and `cursor_release_to` give dbengine the read operation of
      `cursor_operation` (`provider.c:540-546`, `559`, `1005`), whose `poll` is `promql_read_poll`
      (`memory.h:148-152`). dbengine polls it when it opens, positions or advances a reader window and when it
      loads a page (`rrdeng_read_operation_poll` in `src/database/engine/demand.c`), not for each point;
    - before each page acquisition while selection-next freezes the pages of a metric (`metadata.c:482`);
    - for each 64 KiB part of a temporary read or write (`backing.c:72`), and at each step of the checkpoint store,
      its binary search included (`checkpoint.c`);
    - in the metadata loops of selection-next (`promql_metadata_next`): at each pass over hosts and metrics
      (`metadata.c:698`), when it takes the next host and while it waits for a busy host (`selection_host`, 529 and
      560), for each metric it examines (391), for each host or chart label it reads (237) and while it loads
      archived chart labels (411).
  - Sinks and encoders the engine calls, during a query or a discovery call:
    - the output sink: for each output point (`output.c:346`), every 1,024 series when its series table grows
      (201), at each step of merging two series with the same labels (446, 464), and for each series at commit
      when series were merged (571);
    - the discovery sink: every 1,024 entries when its table grows (`discovery.c:67`) and at each probe of a hash
      collision (102);
    - key encoding (`keys.c:12`, `80`) and the response body (`body.c:76`, `122`, `164`, `182`, `221`): once per
      8 KiB window of an append, read, compare or key field, at the seal and at each gzip step. The same encoders
      also serve the responses outside a query.
  - Outside a query, with the call control of the request:
    - request parsing (`request.c:19`, `44`, `48`, `198`, `215`, `229`, `239`) and the label name of the URL
      (`api.c:265`);
    - the metadata endpoint: `promql_metadata_describe` for each host (`metadata.c:642`), each catalogue step
      (658), while it loads a description (601) and before each description it reports (621); then the sort and
      the write of the descriptions (`discovery.c:343`, `360`), after the gzip (423) and in the limit parameters
      (452);
    - `operations.c:44` (timeout) and `56-58` (activation) call `netdata_promql_control_state` directly.

  Checks without a deadline read only the flag. No work, sample or memory figure changes.
- **Tests.** `clock_budget_reads_once_per_budget_and_cancellation_at_every_check` and
  `clock_budget_notices_expiry_within_the_budget_and_then_at_every_check` pin the budget;
  `deadline_expiring_in_a_page_load_stops_the_walk_at_the_next_page` (31 pages instead of 4 with a budgeted page
  check), `deadline_expiring_in_a_long_page_stops_the_walk_at_the_stride` and
  `deadline_expiring_in_a_row_is_noticed_at_its_stride` pin the unconditional sites;
  `deadline_expiring_in_label_comparisons_is_noticed_within_the_clock_budget` expires a `quantile by` at seven points;
  `deadline_clock_budget_keeps_figures_and_bounds_reads_per_check` bounds the budgeted reads of ten query shapes by
  one per 64 checks and compares every reported figure with and without a deadline. Test builds simulate the expiry
  through `clock_reads::expire_after`.
