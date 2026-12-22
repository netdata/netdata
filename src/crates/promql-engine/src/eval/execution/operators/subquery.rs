// SPDX-License-Identifier: GPL-3.0-or-later
//! Feed completed group ticks through computed-series readers to an independent outer clock.
use super::graph::graph_run::{self, GraphRun};
use super::*;
use crate::{
    base::statistics::ValueParts,
    eval::series::{DirectValueReader, direct_values},
    functions::range::step::Output,
    model::result::{OwnedLabels, OwnedValue},
    storage::LabelRef,
};

#[derive(Clone, Copy)]
pub(super) struct Clock {
    pub(super) parent: Grid,
    pub(super) offset_ns: i64,
    pub(super) fixed: bool,
}

impl Clock {
    pub(super) fn end(self, time: i64) -> i64 {
        let tick = if self.fixed {
            self.parent.start_ms
        } else {
            time
        };
        tick.wrapping_sub(self.offset_ns / 1_000_000)
    }
}

/// The outer steps of a range function over a subquery. Go gives the reads of an inner step to the
/// first outer step at or after it, and to none when the window of that step does not hold it
/// (query_stats.go MergeSamplesReadFromSubquery).
#[derive(Clone, Copy)]
pub(super) struct OuterWindows {
    start_ms: i64,
    interval_ms: i64,
    last_step: i64,
    range_ms: i64,
    /// The offset as written, also with `@`.
    offset_ms: i64,
}

impl OuterWindows {
    /// `None` when one evaluation holds every inner step.
    pub(super) fn new(parent: Grid, range_ms: i64, offset_ns: i64) -> Option<Self> {
        let last_step = parent.steps().ok()? - 1;
        (last_step > 0 && range_ms > 0).then_some(Self {
            start_ms: parent.start_ms,
            interval_ms: parent.interval_ms,
            last_step,
            range_ms,
            offset_ms: offset_ns / 1_000_000,
        })
    }

    /// The time of the outer step that gets the reads of an inner step.
    pub(super) fn reader(self, inner_time: i64) -> Option<i64> {
        let time = inner_time.wrapping_add(self.offset_ms);
        let after = time.saturating_sub(self.start_ms);
        let step = if after <= 0 {
            0
        } else {
            ((after - 1) / self.interval_ms + 1).min(self.last_step)
        };
        let outer = self.start_ms + step * self.interval_ms;
        (time > outer - self.range_ms).then_some(outer)
    }
}

#[derive(Clone, Copy)]
pub(super) struct ComputedRange {
    pub(super) node: NodeId,
    pub(super) root: SeriesRoot,
    pub(super) function: RangeFunction,
    pub(super) matrix_call: MatrixCall,
    pub(super) parameters: [f64; 2],
    pub(super) parameter_nodes: [Option<NodeId>; 2],
    pub(super) schedule: WindowSchedule,
    pub(super) ring_capacity: usize,
    pub(super) inner: Grid,
    pub(super) clock: Clock,
    pub(super) windows: Option<OuterWindows>,
    pub(super) last: i64,
}

impl ComputedRange {
    pub(super) fn prepare(
        query: &CompiledQuery,
        prepared: &Prepared<'_>,
        grid: Grid,
        node: NodeId,
        root: SeriesRoot,
        argument: NodeId,
        function: RangeFunction,
        parameters: [f64; 2],
        parameter_nodes: [Option<NodeId>; 2],
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Self, ExecutionError> {
        let Expr::Subquery {
            range, modifiers, ..
        } = &query.expression.arena[argument].expression
        else {
            unreachable!("computed window requires a subquery matrix")
        };
        let unsupported = || {
            EvaluationError::Unsupported("streaming evaluator does not cover this subquery clock")
        };
        let (schedule, last) =
            window_schedule(grid, prepared.range(argument, *range), 0).ok_or_else(unsupported)?;
        let clock = Clock {
            parent: grid,
            offset_ns: prepared.subquery_offset(argument, modifiers, grid.start_ms),
            fixed: prepared.timestamp(argument, modifiers).is_some(),
        };
        clock
            .end(grid.start_ms)
            .checked_sub(schedule.width)
            .ok_or_else(unsupported)?;
        let inner = prepared.subquery_scope(argument, control, account)?;
        // A call that is fixed as a whole runs once.
        let windows = (!prepared.flags().invariants[node.0])
            .then(|| {
                OuterWindows::new(
                    grid,
                    prepared.range(argument, *range) / 1_000_000,
                    prepared.offset(argument, modifiers.original_offset),
                )
            })
            .flatten();
        let ring_capacity =
            computed_ring_capacity(schedule.width, inner.interval_ms).ok_or_else(unsupported)?;
        Ok(Self {
            node,
            root,
            function,
            matrix_call: MatrixCall::Window,
            parameters,
            parameter_nodes,
            inner,
            clock,
            windows,
            last,
            schedule,
            ring_capacity,
        })
    }
}

#[derive(Clone, Copy)]
pub(super) struct ForwardWindow {
    scan: MovingScan,
    operator: Operator,
}

impl ForwardWindow {
    pub(super) fn new(plan: &Plan, clock: Clock) -> Option<Self> {
        let operator = plan.operator;
        let scan = physical_scan(plan, clock);
        if scan.ticks.end_ms < scan.ticks.start_ms
            || scan.ticks.end_ms.checked_sub(scan.ticks.start_ms).is_none()
        {
            return None;
        }
        let forward = Self { scan, operator };
        forward.state()?;
        Some(forward)
    }

    fn state(self) -> Option<WindowState> {
        match self.operator {
            Operator::Window(WindowOperator::Select(FoldKind::First)) => Some(
                WindowState::Endpoint(window::endpoint::MovingEndpoint::First(None), None),
            ),
            Operator::Window(WindowOperator::Last) => Some(WindowState::Endpoint(
                window::endpoint::MovingEndpoint::Last(None),
                None,
            )),
            Operator::Window(WindowOperator::Transitions {
                anchored: false, ..
            }) => Some(WindowState::Transition(None, None)),
            Operator::Window(WindowOperator::Rolling(RollingOperator::Extrapolated {
                start_timestamps,
                ..
            })) => Some(WindowState::Rate(window::rate::MovingRate::new(
                start_timestamps,
            ))),
            Operator::Window(WindowOperator::Instant { .. }) => Some(WindowState::Instant(None)),
            Operator::Window(operator) => {
                window::fold::MovingFold::new(operator).map(WindowState::Fold)
            }
            Operator::Numeric(NumericWindow {
                kind: NumericRangeFunction::Deriv | NumericRangeFunction::PredictLinear,
                ..
            }) => Some(WindowState::Regression(None)),
            _ => None,
        }
    }

    fn receive<'a>(
        self,
        state: &mut WindowState,
        outer_time: i64,
        request_time: i64,
        mut lanes: impl Iterator<Item = SampleRef<'a>>,
        row: &crate::eval::series::Row,
        work: &mut WindowWork,
    ) -> Result<Option<i64>, ExecutionError> {
        let Some(first) = lanes.next() else {
            return Ok(None);
        };
        let companion = lanes.next();
        match (state, self.operator) {
            (WindowState::Endpoint(endpoint, current), Operator::Window(_)) => {
                *current = endpoint
                    .receive_computed(&self.scan, outer_time, first, companion, row, work)?;
            }
            (WindowState::Transition(state, failure), Operator::Window(operator)) => {
                use window::transitions::Transitions;
                if failure.is_none() {
                    let result = Transitions::receive(
                        state, &self.scan, operator, outer_time, first, 0, row, work,
                    );
                    if let Err(error) = result {
                        *failure = Some((outer_time, error));
                    } else if let Some(companion) = companion {
                        *failure = Transitions::companion_error(
                            &self.scan, operator, outer_time, first, companion,
                        );
                        if first.value.is_stale() {
                            let skip = usize::from(companion.time_ms == outer_time);
                            if let Err(error) = Transitions::receive(
                                state, &self.scan, operator, outer_time, companion, skip, row, work,
                            ) {
                                *failure = Some((outer_time, error));
                            }
                        }
                    }
                }
            }
            (WindowState::Rate(rate), Operator::Window(operator)) => {
                let through = rate.receive_computed(
                    &self.scan, operator, outer_time, first, companion, row, work,
                )?;
                return Ok(Some(through));
            }
            (
                WindowState::Instant(state),
                Operator::Window(WindowOperator::Instant {
                    counter,
                    start_timestamps,
                }),
            ) => {
                let lower = outer_time - self.scan.schedule.width;
                let capacity = self.scan.live_capacity(outer_time);
                let mut receive = |sample: SampleRef<'_>| {
                    if sample.time_ms <= lower {
                        return Ok::<_, ExecutionError>(());
                    }
                    let state = match state {
                        Some(state) => state,
                        None => state.insert(AccountedBox::new(
                            ComputedInstant {
                                tails: crate::functions::range::rates::InstantStep::new(
                                    counter,
                                    start_timestamps,
                                ),
                                logical: window::WindowUnits::new(capacity, row.account)?,
                            },
                            &AllocationContext::new(row.account, MemoryKind::Workspace),
                        )),
                    };
                    let live = self.scan.live_memberships(sample.time_ms, lower, capacity);
                    if !sample.value.is_stale() {
                        work.max_windows = work.max_windows.max(live as u64);
                        work.folds = work.folds.saturating_add(live as u64);
                        state.receive(sample, live, row)?;
                    }
                    Ok(())
                };
                receive(first)?;
                if let Some(companion) = companion {
                    if companion.time_ms == outer_time {
                        // The current tick only sees the first lane. Keep this one slot
                        // until settlement can hand the companion to the next tick.
                        if capacity > 1 {
                            return Ok(None);
                        }
                    } else {
                        receive(companion)?;
                    }
                }
            }
            (WindowState::Fold(fold), Operator::Window(operator)) => {
                for (lane, point) in std::iter::once(first).chain(companion).enumerate() {
                    fold.receive_computed(
                        &self.scan,
                        operator,
                        outer_time,
                        point,
                        lane != 0,
                        row,
                        work,
                    )?;
                }
            }
            (WindowState::Regression(state), Operator::Numeric(window)) => {
                for (lane, point) in std::iter::once(first).chain(companion).enumerate() {
                    let skip = usize::from(lane != 0 && point.time_ms == outer_time);
                    numeric::MovingRegression::receive(
                        state,
                        &self.scan,
                        window,
                        outer_time,
                        request_time,
                        point,
                        skip,
                        row,
                        work,
                    )?;
                }
            }
            _ => unreachable!("computed forward window"),
        }
        Ok(Some(first.time_ms))
    }
}

fn physical_scan(plan: &Plan, clock: Clock) -> MovingScan {
    MovingScan {
        ticks: TimeBounds {
            start_ms: clock.end(clock.parent.start_ms),
            end_ms: clock.end(plan.last),
        },
        ..plan.series_scan()
    }
}

enum WindowState {
    Replay(Option<crate::histogram::stats::StatisticsDecoder>),
    Fold(window::fold::MovingFold),
    Rate(window::rate::MovingRate),
    Instant(Option<AccountedBox<ComputedInstant>>),
    Endpoint(window::endpoint::MovingEndpoint, Option<ValueParts>),
    Transition(
        Option<AccountedBox<window::transitions::Transitions>>,
        Option<(i64, ExecutionError)>,
    ),
    Regression(Option<AccountedBox<numeric::MovingRegression>>),
}

struct ComputedInstant {
    tails: crate::functions::range::rates::InstantStep,
    logical: window::WindowUnits,
}

impl ComputedInstant {
    fn receive(
        &mut self,
        sample: SampleRef<'_>,
        live: usize,
        row: &crate::eval::series::Row,
    ) -> Result<(), ExecutionError> {
        self.tails.receive_with(
            &sample,
            crate::histogram::work::HistogramWork::streaming(row),
        )?;
        self.logical.receive(
            crate::base::statistics::weight(sample.value),
            0..live,
            row.account,
        );
        Ok(())
    }

    fn settle(
        &mut self,
        scan: &MovingScan,
        physical: i64,
        final_tick: bool,
        companion: Option<SampleRef<'_>>,
        row: &crate::eval::series::Row,
        work: &mut WindowWork,
    ) -> Result<(Output, u64), ExecutionError> {
        let (units, _) = self.logical.settle();
        let next = (!final_tick).then(|| physical + scan.schedule.step_ms);
        let lower = next.map_or(i64::MAX, |next| next - scan.schedule.width);
        let mut result: Output = self
            .tails
            .finish_window(lower, row.control, row.account)?
            .into();
        result.nonempty = units != 0;
        if let Some(next) = next {
            self.tails.expire(lower);
            if let Some(companion) = companion
                && companion.time_ms > lower
                && !companion.value.is_stale()
            {
                let live =
                    scan.live_memberships(companion.time_ms, lower, scan.live_capacity(next));
                self.receive(companion, live, row)?;
                work.max_windows = work.max_windows.max(live as u64);
                work.folds = work.folds.saturating_add(live as u64);
            }
        }
        Ok((result, units))
    }
}

pub(super) struct TypedRow {
    input: DirectValueReader,
    labels: OwnedLabels,
    metric_index: usize,
    representative: usize,
    drop_name: bool,
    // The window function produced a value for this row at some tick.
    produced: bool,
    window: WindowState,
}

impl TypedRow {
    fn metric(&self) -> &[u8] {
        self.labels
            .0
            .get(self.metric_index)
            .map_or(&[], |label| &label.value[..])
    }

    /// A row at or after a failed one is not read again, but the subquery still adds its points.
    fn discard(&mut self, row: &mut crate::eval::series::Row) -> Result<(), ExecutionError> {
        match self.input.scanned_to() {
            Some(scanned) => self.input.release_inclusive_row(scanned, row),
            None => Ok(()),
        }
    }

    /// Go drops the reserved labels of a row before its first window, whether or not the function
    /// then has a value; that fails on an empty label name.
    fn check_label_drop(
        &self,
        delayed: bool,
        projection: LabelProjection,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        let first = self.labels.0.first().map(|label| &label.name[..]);
        if first == Some(b"") && !delayed && (self.drop_name || projection != LabelProjection::All)
        {
            crate::plan::rules::check_reserved_name(first, account, control)?;
        }
        Ok(())
    }
}

// Only a change to an already published immediate projection needs a second label binding.
// The two bindings read the same computed ring.
struct WindowNames {
    rows: AccountedVec<(usize, bool)>,
    by_ring: AccountedVec<[usize; 2]>,
}

impl WindowNames {
    fn new(rows: &[TypedRow], account: &QueryAccounting) -> Self {
        let mut names = Self {
            rows: AccountedVec::new(account, MemoryKind::Workspace),
            by_ring: AccountedVec::new(account, MemoryKind::Workspace),
        };
        for (ring, row) in rows.iter().enumerate() {
            names.bind(ring, row.drop_name);
        }
        names
    }

    fn bind(&mut self, ring: usize, drop_name: bool) {
        if self.by_ring.len() <= ring {
            self.by_ring.resize(ring + 1, [usize::MAX; 2]);
        }
        let binding = &mut self.by_ring[ring][usize::from(drop_name)];
        if *binding == usize::MAX {
            *binding = self.rows.len();
            self.rows.push((ring, drop_name));
        }
    }
}

enum InnerValue {
    OutsideWindow(u8),
    Member(i64, crate::eval::series::TickLanes),
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum MatrixUse {
    Publish,
    Window,
    Discard,
    Discarded,
}

pub(super) struct SubqueryState {
    pub(super) child: usize,
    inner: Grid,
    next_inner: i64,
    pub(super) blocked: bool,
    forward_window: Option<ForwardWindow>,
    ring_capacity: Option<usize>,
    outer_width_ms: i64,
    clock: Clock,
    pub(super) windows: Option<OuterWindows>,
    matrix_use: MatrixUse,
    delayed: bool,
    // Equal label sets of one tick are series of their own: Go merges them in its label calls and
    // at the root only.
    keeps_copies: bool,
    rows: AccountedVec<TypedRow>,
    window_names: Option<AccountedBox<WindowNames>>,
    bindings: AccountedVec<usize>,
    identities: crate::support::position_index::PositionIndex,
    hashes: AccountedVec<u64>,
    values: AccountedVec<Option<InnerValue>>,
    // The rows sorted as Go's matrix, by `keys`; both stay empty when rows are made in that order.
    order: AccountedVec<usize>,
    keys: AccountedVec<usize>,
    output: Option<super::graph::TickVector>,
}

impl SubqueryState {
    pub(super) fn new<'r, 'q, Q: QueryProvider>(
        spec: &'r mut super::graph::SubquerySpec,
        runs: &mut graph_run::Runs<'r, 'q, Q>,
        compiled: &CompiledQuery,
        account: &QueryAccounting,
    ) -> Result<Self, ExecutionError> {
        let child = runs[spec.child].as_ref().expect("subquery producer");
        child.set_progress_publish(spec.bare);
        let delayed = compiled.options.delayed_name_removal;
        let keeps_copies = delayed && !child.merges_labels();
        Ok(Self {
            inner: spec.inner,
            blocked: false,
            next_inner: spec.inner.start_ms,
            forward_window: spec.forward_window,
            ring_capacity: spec.ring_capacity,
            outer_width_ms: spec.outer_width_ms,
            clock: spec.clock,
            windows: spec.windows,
            matrix_use: if spec.bare {
                MatrixUse::Publish
            } else if spec.ring_capacity.is_some() {
                MatrixUse::Window
            } else {
                MatrixUse::Discard
            },
            delayed,
            keeps_copies,
            child: spec.child,
            rows: AccountedVec::new(account, MemoryKind::Workspace),
            window_names: None,
            bindings: AccountedVec::new(account, MemoryKind::Workspace),
            identities: crate::support::position_index::PositionIndex::new(account),
            hashes: AccountedVec::new(account, MemoryKind::Workspace),
            values: AccountedVec::new(account, MemoryKind::Workspace),
            order: AccountedVec::new(account, MemoryKind::Workspace),
            keys: AccountedVec::new(account, MemoryKind::Workspace),
            output: Some(super::graph::TickVector::with_capacity(0, 0, account)),
        })
    }

    pub(super) fn discards_matrix(&self) -> bool {
        matches!(self.matrix_use, MatrixUse::Discard | MatrixUse::Discarded)
    }

    pub(super) fn finish_discard(&mut self) -> bool {
        if self.matrix_use != MatrixUse::Discard {
            return false;
        }
        self.matrix_use = MatrixUse::Discarded;
        true
    }

    pub(super) fn discarded(&self) -> bool {
        self.matrix_use == MatrixUse::Discarded
    }

    pub(super) fn bare_child(&self) -> Option<usize> {
        (self.matrix_use == MatrixUse::Publish).then_some(self.child)
    }

    pub(super) fn len(&self) -> usize {
        debug_assert!(self.matrix_use != MatrixUse::Publish);
        self.rows.len()
    }

    pub(super) fn labels(
        &self,
        ordinal: usize,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<AccountedVec<LabelRef<'_>>, ExecutionError> {
        debug_assert!(self.matrix_use != MatrixUse::Publish);
        self.rows[ordinal]
            .labels
            .views_checked(account, control)
            .map_err(Into::into)
    }

    pub(super) fn representative(&self, ordinal: usize) -> usize {
        if self.matrix_use == MatrixUse::Publish {
            ordinal
        } else {
            self.rows[ordinal].representative
        }
    }

    fn bind<Q: QueryProvider>(
        &mut self,
        child: &mut GraphRun<'_, '_, Q>,
        ordinal: usize,
        drop_name: bool,
        inner_time: i64,
        last_retained: i64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<usize, ExecutionError> {
        while self.bindings.len() <= ordinal {
            self.bindings.push(usize::MAX);
        }
        if self.bindings[ordinal] != usize::MAX {
            let ring = self.bindings[ordinal];
            self.observe_name(ring, ordinal, drop_name, account);
            return Ok(ring);
        }
        let source = child.local_labels(ordinal, control, account)?;
        let labels =
            OwnedLabels::copy_from_checked(&source, account, MemoryKind::Workspace, control)?;
        let metric_index = source
            .iter()
            .position(|label| label.name == b"__name__")
            .unwrap_or(usize::MAX);
        drop(source);
        let hash = crate::model::label_hash::full(&labels, control, account)?;
        let known = self.identities.find(
            hash,
            |prior| Ok(self.rows[prior].labels.same(&labels)),
            control,
            account,
        )?;
        let row = if let Some(row) = known
            && !(self.keeps_copies && self.values[row].is_some())
        {
            row
        } else {
            control.check()?;
            let row = self.rows.len();
            let bounds = TimeBounds {
                start_ms: self.inner.start_ms,
                end_ms: self.inner.end_ms,
            };
            // The first productive point can leave fewer inner ticks than a full window.
            let remaining =
                last_retained.max(inner_time).abs_diff(inner_time) / self.inner.interval_ms as u64;
            let capacity = self
                .ring_capacity
                .expect("outer subquery ring")
                .min(usize::try_from(remaining.saturating_add(1)).unwrap_or(usize::MAX));
            let (capacity, window) = if let Some(forward) = self.forward_window {
                (1, forward.state().expect("computed forward window"))
            } else {
                (capacity, WindowState::Replay(None))
            };
            self.rows.push(TypedRow {
                input: direct_values(bounds, capacity, account)?,
                labels,
                metric_index,
                representative: ordinal,
                drop_name,
                produced: false,
                window,
            });
            self.values.push(None);
            self.hashes.push(hash);
            if known.is_none() {
                self.identities.insert_new(
                    hash,
                    row,
                    |prior| Ok(self.hashes[prior]),
                    control,
                    account,
                )?;
            }
            row
        };
        self.bindings[ordinal] = row;
        self.observe_name(row, ordinal, drop_name, account);
        Ok(row)
    }

    fn observe_name(
        &mut self,
        ring: usize,
        ordinal: usize,
        drop_name: bool,
        account: &QueryAccounting,
    ) {
        if ordinal > self.rows[ring].representative {
            return;
        }
        let changed = self.rows[ring].drop_name != drop_name;
        if !self.delayed
            && changed
            && self.window_names.is_none()
            && self.rows[ring]
                .labels
                .0
                .iter()
                .any(|label| crate::plan::rules::metadata(&label.name))
        {
            self.window_names = Some(AccountedBox::new(
                WindowNames::new(&self.rows, account),
                &AllocationContext::new(account, MemoryKind::Workspace),
            ));
        }
        let row = &mut self.rows[ring];
        row.representative = ordinal;
        row.drop_name = drop_name;
        if let Some(names) = &mut self.window_names {
            names.bind(ring, drop_name);
        }
    }

    /// Go's range function walks a matrix that is complete before the first outer step
    /// (engine.go:2316). A row is made here when its series has a first point, which is that
    /// order only below an operator that collects its rows in a map.
    fn arrange<Q: QueryProvider>(
        &mut self,
        runs: &graph_run::Runs<'_, '_, Q>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        let child = runs[self.child].as_ref().expect("subquery producer");
        if child.emits_matrix_order() {
            return Ok(());
        }
        self.keys.clear();
        self.order.clear();
        let mut sorted = true;
        for row in &*self.rows {
            control.check()?;
            let key = child.matrix_key(row.representative);
            sorted &= self.keys.last().is_none_or(|&last| last <= key);
            self.keys.push(key);
        }
        if !sorted {
            for ring in 0..self.rows.len() {
                self.order.push(ring);
            }
            let keys = &self.keys;
            crate::support::heap_sort::sort(&mut self.order, control, account, |&a, &b| {
                (keys[a], a).cmp(&(keys[b], b))
            })?;
        }
        Ok(())
    }

    /// The row at `position` of the matrix, and the number that sorts it there.
    fn row_at(&self, position: usize) -> (usize, usize) {
        let ring = self.order.get(position).copied().unwrap_or(position);
        (ring, self.row_key(ring))
    }

    fn row_key(&self, ring: usize) -> usize {
        self.keys.get(ring).copied().unwrap_or(ring)
    }

    /// The matrix key of a window output's row.
    pub(super) fn window_key(&self, ordinal: usize) -> usize {
        self.row_key(
            self.window_names
                .as_ref()
                .map_or(ordinal, |names| names.rows[ordinal].0),
        )
    }

    pub(super) fn window_len(&self, projection: LabelProjection) -> usize {
        if projection == LabelProjection::All
            && let Some(names) = &self.window_names
        {
            names.rows.len()
        } else {
            self.rows.len()
        }
    }

    fn stage<Q: QueryProvider>(
        &mut self,
        child: &mut GraphRun<'_, '_, Q>,
        inner_time: i64,
        request_time: i64,
        retain: bool,
        vector: &super::graph::TickVector,
        run: &mut FoldRun<'_>,
        row: &mut crate::eval::series::Row,
    ) -> Result<(), ExecutionError> {
        let outer_time = self.clock.end(request_time);
        for sample in &vector.samples {
            let binding = self.bind(
                child,
                sample.ordinal,
                sample.drop_name,
                inner_time,
                if self.clock.fixed {
                    outer_time
                } else {
                    self.inner.end_ms
                },
                run.control,
                run.account,
            )?;
            let prior = self.values[binding].take();
            let kinds = match &prior {
                None => 0,
                Some(InnerValue::OutsideWindow(kinds)) => *kinds,
                Some(InnerValue::Member(_, lanes)) => lanes.kinds(),
            };
            let kind = sample.value.as_ref().kind_bit();
            if kinds & kind != 0 {
                run.control.check()?;
                return Err(
                    EvaluationError::Invalid(crate::histogram::call::DUPLICATE_LABELSET).into(),
                );
            }
            if !retain {
                self.values[binding] = Some(InnerValue::OutsideWindow(kinds | kind));
                continue;
            }
            let mut value = OwnedValue::from_sample_checked(
                sample.value.as_ref(),
                run.control,
                run.account,
                MemoryKind::Workspace,
            )?;
            value.clear_subquery_reset_hint();
            let float_samples = crate::base::statistics::hold_float(run.account, value.as_ref());
            let current = (
                sample.value.start_ms(),
                crate::eval::series::TickLanes::single(ValueParts {
                    value,
                    float_samples,
                }),
            );
            let (start, lanes) = match prior {
                Some(InnerValue::Member(start, lanes)) => {
                    crate::eval::series::TickLanes::pair((start, lanes), current)?
                }
                None => current,
                Some(InnerValue::OutsideWindow(_)) => {
                    unreachable!("one membership decision per tick")
                }
            };
            self.values[binding] = Some(InnerValue::Member(start, lanes));
        }
        // A disjoint outer window can start beyond the next unproduced inner tick.
        let retain_from = (outer_time - self.outer_width_ms + 1).min(inner_time.saturating_add(1));
        for (ordinal, typed) in self.rows.iter_mut().enumerate() {
            let value = self.values[ordinal].take();
            if !retain {
                continue;
            }
            let (start, value) = match value {
                Some(InnerValue::Member(start, value)) => (start, Some(value)),
                None => (0, None),
                Some(InnerValue::OutsideWindow(_)) => {
                    unreachable!("membership checked at this tick")
                }
            };
            // A failed consumer can leave its previous window full while the producer
            // still owes later errors. Expire the old prefix before adding a live point.
            if retain_from > self.inner.start_ms && retain_from <= inner_time {
                crate::eval::series::Vector::release(&mut typed.input, retain_from, row)?;
            }
            typed.input.produce(inner_time, start, value, row)?;
            if let Some(forward) = self.forward_window {
                let through = forward.receive(
                    &mut typed.window,
                    outer_time,
                    request_time,
                    typed.input.produced_lanes(inner_time),
                    row,
                    &mut run.work,
                )?;
                if let Some(through) = through {
                    typed.input.release_inclusive_row(through, row)?;
                }
            } else if retain_from > inner_time {
                crate::eval::series::Vector::release(&mut typed.input, retain_from, row)?;
            }
        }
        Ok(())
    }

    pub(super) fn next_time(&self, outer_time: i64) -> Option<i64> {
        let edge = self.clock.end(outer_time);
        // Go finishes the producer even when a fixed window consumes only its prefix.
        // Later child errors and annotations still belong to this matrix argument.
        let through = if self.discards_matrix()
            || self.matrix_use != MatrixUse::Publish && self.clock.fixed
        {
            self.inner.end_ms
        } else {
            edge.min(self.inner.end_ms)
        };
        (self.next_inner <= through).then_some(self.next_inner)
    }

    pub(super) fn receive<Q: QueryProvider>(
        &mut self,
        child: &mut GraphRun<'_, '_, Q>,
        produced: super::graph::Produced,
        outer_time: i64,
        run: &mut FoldRun<'_>,
        row: &mut crate::eval::series::Row,
    ) -> Result<(), ExecutionError> {
        let inner_time = self.next_inner;
        let edge = self.clock.end(outer_time);
        self.next_inner = inner_time
            .checked_add(self.inner.interval_ms)
            .ok_or(ExecutionError::Internal)?;
        if matches!(produced, super::graph::Produced::Blocked) {
            self.blocked = true;
            return Ok(());
        }
        let super::graph::Produced::Vector(owner) = produced else {
            return Err(ExecutionError::Internal);
        };
        if self.discards_matrix() {
            return Ok(());
        }
        let vector = child.take_output(owner);
        let result = if self.matrix_use == MatrixUse::Publish {
            self.output = Some(super::graph::TickVector::copy_checked(
                &vector,
                run.control,
                run.account,
            )?);
            Ok(())
        } else {
            self.stage(
                child,
                inner_time,
                outer_time,
                inner_time <= edge,
                &vector,
                run,
                row,
            )
        };
        child.restore_output(owner, vector);
        result
    }

    pub(super) fn computed_labels(
        &self,
        ordinal: usize,
        projection: LabelProjection,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<AccountedVec<LabelRef<'_>>, ExecutionError> {
        let (ring, drop) = if projection == LabelProjection::All
            && let Some(names) = &self.window_names
        {
            names.rows[ordinal]
        } else {
            (
                ordinal,
                self.rows[ordinal].drop_name || projection != LabelProjection::All,
            )
        };
        let row = &self.rows[ring];
        labels::publication_views(
            row.labels.views_checked(account, control)?,
            drop && !self.delayed,
            control,
            account,
        )
    }

    pub(super) fn output(&self) -> &super::graph::TickVector {
        self.output.as_ref().expect("subquery output")
    }
    pub(super) fn output_mut(&mut self) -> &mut super::graph::TickVector {
        self.output.as_mut().expect("subquery output")
    }
    pub(super) fn take_output(&mut self) -> super::graph::TickVector {
        self.output.take().expect("subquery output")
    }
    pub(super) fn restore_output(&mut self, output: super::graph::TickVector) {
        self.output = Some(output);
    }
    pub(super) fn sync_resources(&mut self) {
        for row in &mut *self.rows {
            row.input.sync_resources();
        }
    }
}

// Go checks a range function's matrix once it has evaluated the whole range (engine.go:2512): two
// productive rows with equal labels fail, at any ticks. The rows of a subquery differ, so only a
// row that loses its reserved labels here can repeat another one. The index exists only once this
// is possible: when two productive rows of a name-dropping function differ in those labels, or
// when a function that keeps the name has a productive row that is marked to lose them.
struct SeriesCheck {
    drops_name: bool,
    first: Option<usize>,
    index: Option<AccountedBox<ProjectedRows>>,
}

struct ProjectedRows {
    drops_name: bool,
    positions: crate::support::position_index::PositionIndex,
    rows: AccountedVec<(u64, usize)>,
}

impl SeriesCheck {
    fn reserved(label: &crate::model::result::OwnedLabel) -> bool {
        !LabelProjection::DropReserved.keeps(&label.name)
    }

    fn reserved_labels(row: &TypedRow) -> impl Iterator<Item = (&[u8], &[u8])> {
        let labels = row.labels.0.iter().filter(|label| Self::reserved(label));
        labels.map(|label| (&label.name[..], &label.value[..]))
    }

    /// Whether `ring`, productive now, repeats the projected labels of another productive row.
    fn duplicate(
        &mut self,
        rows: &mut [TypedRow],
        ring: usize,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<bool, ExecutionError> {
        if std::mem::replace(&mut rows[ring].produced, true) {
            return Ok(false);
        }
        let Some(first) = self.first else {
            self.first = Some(ring);
            return Ok(false);
        };
        if self.index.is_none() {
            control.check()?;
            let distinct = if self.drops_name {
                Self::reserved_labels(&rows[first]).eq(Self::reserved_labels(&rows[ring]))
            } else {
                [first, ring].iter().all(|&row| {
                    !rows[row].drop_name || Self::reserved_labels(&rows[row]).next().is_none()
                })
            };
            if distinct {
                return Ok(false);
            }
            let mut index = ProjectedRows {
                drops_name: self.drops_name,
                positions: crate::support::position_index::PositionIndex::new(account),
                rows: AccountedVec::new(account, MemoryKind::Workspace),
            };
            for prior in 0..rows.len() {
                if prior != ring && rows[prior].produced {
                    index.insert(rows, prior, control, account)?;
                }
            }
            self.index = Some(AccountedBox::new(
                index,
                &AllocationContext::new(account, MemoryKind::Workspace),
            ));
        }
        let index = self.index.as_deref_mut().expect("projected rows");
        index.insert(rows, ring, control, account)
    }
}

impl ProjectedRows {
    /// Whether the function's result has `label` of `row`.
    fn keeps(&self, row: &TypedRow, label: &crate::model::result::OwnedLabel) -> bool {
        !(self.drops_name || row.drop_name) || !SeriesCheck::reserved(label)
    }

    fn labels<'a>(&self, row: &'a TypedRow) -> impl Iterator<Item = (&'a [u8], &'a [u8])> {
        let labels = row.labels.0.iter().filter(|label| self.keeps(row, label));
        labels.map(|label| (&label.name[..], &label.value[..]))
    }

    /// Adds `ring` unless a row with the same projected labels is present.
    fn insert(
        &mut self,
        rows: &[TypedRow],
        ring: usize,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<bool, ExecutionError> {
        let row = &rows[ring];
        let hash =
            crate::model::label_hash::full_filtered(&row.labels, control, account, |label| {
                Ok(self.keeps(row, label))
            })?;
        if self
            .positions
            .find(
                hash,
                |position| {
                    let (other, prior) = self.rows[position];
                    Ok(other == hash && self.labels(&rows[prior]).eq(self.labels(row)))
                },
                control,
                account,
            )?
            .is_some()
        {
            return Ok(true);
        }
        let position = self.rows.len();
        self.rows.push((hash, ring));
        self.positions.insert_new(
            hash,
            position,
            |position| Ok(self.rows[position].0),
            control,
            account,
        )?;
        Ok(false)
    }
}

pub(super) struct ComputedWindowState {
    fixed_complete: bool,
    pub(super) operands: RangeOperands,
    output: Option<super::graph::TickVector>,
    check: Option<SeriesCheck>,
    pub(super) duplicate: bool,
}

impl ComputedWindowState {
    /// `check`: whether this window owns Go's matrix check. A top-level root leaves it to the
    /// publication, and delayed name removal has none.
    pub(super) fn new(
        spec: &super::graph::WindowSpec,
        check: bool,
        account: &QueryAccounting,
    ) -> Self {
        Self {
            fixed_complete: false,
            operands: spec.operands.clone(),
            output: Some(super::graph::TickVector::with_capacity(0, 0, account)),
            check: check.then_some(SeriesCheck {
                drops_name: spec.plan.operator.labels() != LabelProjection::All,
                first: None,
                index: None,
            }),
            duplicate: false,
        }
    }

    pub(super) fn evaluate<Q: QueryProvider>(
        &mut self,
        source: &mut SubqueryState,
        runs: &graph_run::Runs<'_, '_, Q>,
        spec: &super::graph::WindowSpec,
        time: i64,
        run: &mut FoldRun<'_>,
        row: &mut crate::eval::series::Row,
    ) -> Result<(), ExecutionError> {
        let plan = &spec.plan;
        if source.discards_matrix() {
            plan.matrix_call
                .finish_generic(run.scope.prepared, run.control, run.account)?;
            self.output
                .as_mut()
                .expect("generic window output")
                .set_computed_time(time);
            return Ok(());
        }
        let fixed = plan.fixed.is_some();
        if fixed && self.fixed_complete {
            self.output
                .as_mut()
                .expect("computed window output")
                .set_computed_time(time);
            return Ok(());
        }
        if matches!(plan.operator, Operator::Numeric(_)) {
            return self.evaluate_numeric(source, runs, spec, time, run, row);
        }
        let Operator::Window(operator) = plan.operator else {
            return Err(EvaluationError::Unsupported(
                "streaming evaluator does not cover this computed window",
            )
            .into());
        };
        let physical = source.clock.end(time);
        let at = source.clock;
        let scan = physical_scan(plan, at);
        let mut output = self.output.take().expect("computed window output");
        output.samples.clear();
        let final_tick = fixed || time == plan.last;
        source.arrange(runs, run.control, run.account)?;
        for position in 0..source.rows.len() {
            let (ordinal, _) = source.row_at(position);
            let rows = &mut source.rows;
            let typed = &mut rows[ordinal];
            let (mut result, units, released, release_from) = match &mut typed.window {
                WindowState::Fold(fold) => {
                    let (result, units) = fold.settle_computed(operator, final_tick, row)?;
                    (result, units, None, None)
                }
                WindowState::Rate(rate) => {
                    let range_clock = Some((time, at.offset_ns));
                    let (result, units, _) = rate.advance(
                        &scan,
                        operator,
                        &mut typed.input,
                        physical,
                        range_clock,
                        row,
                        &mut run.work,
                    )?;
                    let release = typed.input.scanned_to().and_then(|scanned| {
                        if final_tick {
                            Some(scanned)
                        } else {
                            physical
                                .checked_add(plan.schedule.step_ms)
                                .map(|next| (next - plan.schedule.width).min(scanned))
                        }
                    });
                    (result, units, release, None)
                }
                WindowState::Instant(state) => {
                    let result = if let Some(tail) = state {
                        tail.settle(
                            &scan,
                            physical,
                            final_tick,
                            typed.input.produced_lanes(physical).nth(1),
                            row,
                            &mut run.work,
                        )?
                    } else {
                        (Output::default(), 0)
                    };
                    if final_tick {
                        *state = None;
                    }
                    (result.0, result.1, typed.input.scanned_to(), None)
                }
                WindowState::Endpoint(endpoint, current) => {
                    let (result, units) =
                        endpoint.settle_computed(&scan, physical, current.take(), row)?;
                    (result, units, None, None)
                }
                WindowState::Transition(state, failure) => {
                    if let Some((_, error)) = failure.take_if(|(tick, _)| *tick <= physical) {
                        row.control.check()?;
                        return Err(error);
                    }
                    let (result, units) =
                        window::transitions::Transitions::settle(state, &scan, physical, row);
                    (result, units, None, None)
                }
                WindowState::Regression(_) => unreachable!("numeric computed window"),
                WindowState::Replay(decoder) => {
                    if plan.statistics_only && decoder.is_none() {
                        *decoder = Some(crate::histogram::stats::StatisticsDecoder::default());
                    }
                    scan.advance_tick(&mut typed.input, physical, decoder, true, row)?;
                    let scanned = typed.input.scanned_to();
                    // A fixed clock without a fixed plan (an aggregation parameter) evaluates
                    // the same matrix on every tick, so it keeps every sample until the last.
                    let released = if final_tick {
                        scanned
                    } else if at.fixed {
                        None
                    } else {
                        physical
                            .checked_add(plan.schedule.step_ms)
                            .and_then(|next| {
                                scanned.map(|scanned| (next - plan.schedule.width).min(scanned))
                            })
                    };
                    let (result, units, release_from) = scan.evaluate_tick(
                        operator,
                        &mut typed.input,
                        physical,
                        Some((time, at.offset_ns)),
                        released,
                        row,
                        run.control,
                        run.account,
                        &mut run.work,
                    )?;
                    (
                        result,
                        units,
                        released,
                        (!final_tick).then_some(release_from).flatten(),
                    )
                }
            };
            if units != 0 {
                typed.check_label_drop(
                    source.delayed,
                    plan.operator.labels(),
                    run.control,
                    run.account,
                )?;
            }
            run.window_notes(&result.annotations, typed.metric())?;
            if result.value.is_some()
                && let Some(check) = &mut self.check
            {
                self.duplicate |= check.duplicate(rows, ordinal, run.control, run.account)?;
            }
            let typed = &mut rows[ordinal];
            let produced = run.value(
                ordinal,
                time,
                result.value.as_ref().map(OwnedValue::as_ref),
                units,
                typed.metric(),
                None,
                |_| Ok(Bytes::Borrowed(typed.metric())),
            )?;
            if let Some(value) = produced {
                let parts = match value {
                    SelectorValue::Owned(parts) => parts,
                    SelectorValue::Borrowed(_) if run.map_effects.is_empty() => ValueParts {
                        value: result.value.take().expect("computed window value"),
                        float_samples: result.float_samples.take(),
                    },
                    SelectorValue::Borrowed(value) => {
                        let value = OwnedValue::from_sample_with(
                            value,
                            run.account,
                            MemoryKind::Workspace,
                            crate::histogram::work::HistogramWork::streaming(row),
                        )?;
                        let float_samples =
                            crate::base::statistics::hold_float(run.account, value.as_ref());
                        ValueParts {
                            value,
                            float_samples,
                        }
                    }
                };
                let mut sample = super::graph::TickSample::computed_value(ordinal, parts, time);
                sample.drop_name =
                    typed.drop_name || plan.operator.labels() != LabelProjection::All;
                output.samples.push(sample);
            }
            if let Some(released) = released
                && typed
                    .input
                    .keep_from()
                    .is_some_and(|first| first <= released)
            {
                crate::eval::series::Vector::release(
                    &mut typed.input,
                    release_from.unwrap_or(released.saturating_add(1)),
                    row,
                )?;
            }
        }
        if plan.operator.labels() == LabelProjection::All
            && let Some(names) = &source.window_names
        {
            for sample in &mut output.samples {
                sample.ordinal = names.by_ring[sample.ordinal][usize::from(sample.drop_name)];
            }
        }
        if self.duplicate {
            output.samples.clear();
        }
        output.set_computed_time(time);
        self.output = Some(output);
        self.fixed_complete = fixed;
        Ok(())
    }

    fn evaluate_numeric<Q: QueryProvider>(
        &mut self,
        source: &mut SubqueryState,
        runs: &graph_run::Runs<'_, '_, Q>,
        spec: &super::graph::WindowSpec,
        time: i64,
        run: &mut FoldRun<'_>,
        row: &mut crate::eval::series::Row,
    ) -> Result<(), ExecutionError> {
        let plan = &spec.plan;
        let Operator::Numeric(window) = plan.operator else {
            unreachable!("numeric computed window")
        };
        let window = numeric::at_time(window, time, &mut self.operands, run.control, run.account)?;
        let clock = source.clock;
        let physical = clock.end(time);
        let mut output = self.output.take().expect("computed numeric output");
        output.samples.clear();
        source.arrange(runs, run.control, run.account)?;
        for position in 0..source.rows.len() {
            let (ordinal, order) = source.row_at(position);
            let typed = &mut source.rows[ordinal];
            if !run.visit_range_member(order) {
                typed.discard(row)?;
                continue;
            }
            let range = TimeBounds {
                start_ms: (physical - plan.schedule.width + 1).max(typed.input.bounds().start_ms),
                end_ms: physical.min(typed.input.bounds().end_ms),
            };
            if range.start_ms > range.end_ms {
                continue;
            }
            let grid = Grid {
                start_ms: clock.end(clock.parent.start_ms),
                end_ms: physical,
                interval_ms: plan.schedule.step_ms,
            };
            let reduced = if let WindowState::Regression(state) = &mut typed.window {
                Ok(numeric::MovingRegression::settle(
                    state,
                    window,
                    plan.fixed.is_some() || time == plan.last,
                    row,
                ))
            } else {
                numeric::ranked_window(
                    false,
                    numeric::Input::Computed,
                    window,
                    &mut typed.input,
                    grid,
                    time,
                    range,
                    row,
                    run.control,
                    run.account,
                    &mut run.work,
                    &mut run.numeric_scratch,
                )
            };
            let (mut result, units) = match reduced {
                Ok(result) => result,
                Err(error) => {
                    run.range_error(order, time, error)?;
                    typed.discard(row)?;
                    continue;
                }
            };
            if units != 0 {
                typed.check_label_drop(
                    source.delayed,
                    plan.operator.labels(),
                    run.control,
                    run.account,
                )?;
            }
            run.smoothing_units(order, units);
            run.annotations(&result, Some(window.parameters[0]), typed.metric())?;
            if result.value.is_some()
                && let Some(check) = &mut self.check
            {
                self.duplicate |=
                    check.duplicate(&mut source.rows, ordinal, run.control, run.account)?;
            }
            let typed = &mut source.rows[ordinal];
            let produced = run.value(
                ordinal,
                time,
                result.value.as_ref().map(OwnedValue::as_ref),
                units,
                typed.metric(),
                None,
                |_| Ok(Bytes::Borrowed(typed.metric())),
            )?;
            if let Some(value) = produced {
                let parts = match value {
                    SelectorValue::Owned(parts) => parts,
                    SelectorValue::Borrowed(_) if run.map_effects.is_empty() => ValueParts {
                        value: result.value.take().expect("computed numeric value"),
                        float_samples: result.float_samples.take(),
                    },
                    SelectorValue::Borrowed(value) => {
                        let value = OwnedValue::from_sample_with(
                            value,
                            run.account,
                            MemoryKind::Workspace,
                            crate::histogram::work::HistogramWork::streaming(row),
                        )?;
                        let float_samples =
                            crate::base::statistics::hold_float(run.account, value.as_ref());
                        ValueParts {
                            value,
                            float_samples,
                        }
                    }
                };
                let mut sample = super::graph::TickSample::computed_value(ordinal, parts, time);
                sample.drop_name =
                    typed.drop_name || plan.operator.labels() != LabelProjection::All;
                output.samples.push(sample);
            }
            if let Some(scanned) = typed.input.scanned_to() {
                let through = if plan.fixed.is_some() || time == plan.last {
                    Some(scanned)
                } else {
                    (!clock.fixed)
                        .then(|| physical.checked_add(plan.schedule.step_ms))
                        .flatten()
                        .map(|next| (next - plan.schedule.width).min(scanned))
                };
                if let Some(through) = through {
                    typed.input.release_inclusive_row(through, row)?;
                }
            }
        }
        run.credit_smoothing_prefix();
        if self.duplicate {
            output.samples.clear();
        }
        output.set_computed_time(time);
        self.output = Some(output);
        self.fixed_complete = plan.fixed.is_some();
        Ok(())
    }

    pub(super) fn output(&self) -> &super::graph::TickVector {
        self.output.as_ref().expect("computed window output")
    }
    pub(super) fn output_mut(&mut self) -> &mut super::graph::TickVector {
        self.output.as_mut().expect("computed window output")
    }
    pub(super) fn take_output(&mut self) -> super::graph::TickVector {
        self.output.take().expect("computed window output")
    }
    pub(super) fn restore_output(&mut self, output: super::graph::TickVector) {
        self.output = Some(output);
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{
        base::accounting::EngineAccounting, eval::series::Row, histogram::FloatHistogram,
        model::annotations::AnnotationKind, model::value::SampleValueRef,
    };

    #[test]
    fn computed_tallies_expire_both_lanes_at_the_same_left_edge() {
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let row = Row::new(&control, &account);
        let histogram = FloatHistogram {
            count: 4.0,
            zero_count: 4.0,
            ..Default::default()
        };
        let companion = SampleRef {
            time_ms: 2_000,
            start_time_ms: 0,
            value: SampleValueRef::FloatHistogram(histogram.as_ref()),
        };
        let float = |time| SampleRef {
            time_ms: time,
            start_time_ms: 0,
            value: SampleValueRef::Float(1.0),
        };
        let scan = MovingScan {
            ticks: TimeBounds {
                start_ms: 2_000,
                end_ms: 4_000,
            },
            schedule: WindowSchedule {
                width: 2_000,
                step_ms: 1_000,
                range_ns: 2_000_000_000,
                max_windows: 2,
            },
            statistics_only: false,
        };
        for operator in [WindowOperator::Count, WindowOperator::Present] {
            let forward = ForwardWindow {
                scan,
                operator: Operator::Window(operator),
            };
            let mut state = forward.state().unwrap();
            let mut work = WindowWork::default();
            forward
                .receive(
                    &mut state,
                    2_000,
                    2_000,
                    [float(1_000)].into_iter(),
                    &row,
                    &mut work,
                )
                .unwrap();
            forward
                .receive(
                    &mut state,
                    2_000,
                    2_000,
                    [float(2_000), companion].into_iter(),
                    &row,
                    &mut work,
                )
                .unwrap();
            // Go engine.go:3120–3165 stops at the first lane at 2s. At 3s the
            // 11-unit histogram joins the two floats. At 4s only the 3s float remains.
            for (tick, expected, count) in [(2_000, 2, 2.0), (3_000, 13, 3.0), (4_000, 1, 1.0)] {
                if tick == 3_000 {
                    forward
                        .receive(
                            &mut state,
                            tick,
                            tick,
                            [float(tick)].into_iter(),
                            &row,
                            &mut work,
                        )
                        .unwrap();
                }
                let WindowState::Fold(fold) = &mut state else {
                    unreachable!()
                };
                let (out, units) = fold.settle_computed(operator, tick == 4_000, &row).unwrap();
                let expected_value = if matches!(operator, WindowOperator::Count) {
                    count
                } else {
                    1.0
                };
                assert!(
                    matches!(out.value, Some(OwnedValue::Float(value)) if value == expected_value)
                );
                assert_eq!(units, expected);
            }
            assert_eq!(work.folds, 6);
        }
        account.snapshot().assert_memory_released();
    }

    #[test]
    fn computed_instant_tail_defers_the_exact_upper_histogram() {
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let row = Row::new(&control, &account);
        let histogram = FloatHistogram {
            count: 4.0,
            zero_count: 4.0,
            ..Default::default()
        };
        let companion = SampleRef {
            time_ms: 2_000,
            start_time_ms: 0,
            value: SampleValueRef::FloatHistogram(histogram.as_ref()),
        };
        let float = |time| SampleRef {
            time_ms: time,
            start_time_ms: 0,
            value: SampleValueRef::Float(time as f64 / 1000.0),
        };
        let scan = MovingScan {
            ticks: TimeBounds {
                start_ms: 2_000,
                end_ms: 3_000,
            },
            schedule: WindowSchedule {
                width: 2_000,
                step_ms: 1_000,
                range_ns: 2_000_000_000,
                max_windows: 2,
            },
            statistics_only: false,
        };
        for counter in [false, true] {
            let forward = ForwardWindow {
                scan,
                operator: Operator::Window(WindowOperator::Instant {
                    counter,
                    start_timestamps: false,
                }),
            };
            let mut state = forward.state().unwrap();
            let mut work = WindowWork::default();
            let accept = forward
                .receive(
                    &mut state,
                    2_000,
                    2_000,
                    [float(1_000)].into_iter(),
                    &row,
                    &mut work,
                )
                .unwrap();
            assert_eq!(accept, Some(1_000));
            let retain = forward
                .receive(
                    &mut state,
                    2_000,
                    2_000,
                    [float(2_000), companion].into_iter(),
                    &row,
                    &mut work,
                )
                .unwrap();
            assert_eq!(retain, None);
            let WindowState::Instant(Some(tail)) = &mut state else {
                unreachable!()
            };
            let (first, units) = tail
                .settle(&scan, 2_000, false, Some(companion), &row, &mut work)
                .unwrap();
            // Go engine.go:3120–3165 takes only the float at the exact upper edge.
            assert!(matches!(first.value, Some(OwnedValue::Float(1.0))));
            assert_eq!(units, 2);
            forward
                .receive(
                    &mut state,
                    3_000,
                    3_000,
                    [float(3_000)].into_iter(),
                    &row,
                    &mut work,
                )
                .unwrap();
            let WindowState::Instant(Some(tail)) = &mut state else {
                unreachable!()
            };
            let (second, units) = tail
                .settle(&scan, 3_000, true, None, &row, &mut work)
                .unwrap();
            // Go functions.go:851–896 replaces the earlier equal-time float with the histogram.
            assert!(second.value.is_none());
            assert_eq!(
                second.annotations[0],
                Some(AnnotationKind::MixedFloatsHistograms)
            );
            assert_eq!(units, 2 + 11);
            // One membership at 1s, two at 2s, then the deferred companion and one at 3s.
            assert_eq!(work.folds, 5);
        }
        account.snapshot().assert_memory_released();
    }
}
