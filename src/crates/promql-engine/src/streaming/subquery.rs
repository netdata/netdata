// SPDX-License-Identifier: GPL-3.0-or-later
//! Feed completed group ticks through computed-series readers to an independent outer clock.
use super::graph::graph_run::{self, GraphRun};
use super::*;
use crate::{
    result::{OwnedLabels, OwnedValue},
    statistics::ValueParts,
    storage::LabelRef,
    streaming::{DirectValueReader, direct_values},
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

#[derive(Clone, Copy)]
pub(super) struct ComputedRange {
    pub(super) node: NodeId,
    pub(super) root: SeriesRoot,
    pub(super) function: RangeFunction,
    pub(super) parameters: [f64; 2],
    pub(super) parameter_nodes: [Option<NodeId>; 2],
    pub(super) schedule: WindowSchedule,
    pub(super) ring_capacity: usize,
    pub(super) inner: Grid,
    pub(super) clock: Clock,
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
        let ring_capacity =
            computed_ring_capacity(schedule.width, inner.interval_ms).ok_or_else(unsupported)?;
        Ok(Self {
            node,
            root,
            function,
            parameters,
            parameter_nodes,
            inner,
            clock,
            last,
            schedule,
            ring_capacity,
        })
    }
}

pub(super) struct TypedRow {
    input: DirectValueReader,
    labels: OwnedLabels,
    metric_index: usize,
    representative: usize,
    drop_name: bool,
    decoder: Option<crate::histogram_stats::StatisticsDecoder>,
}

impl TypedRow {
    fn metric(&self) -> &[u8] {
        self.labels
            .0
            .get(self.metric_index)
            .map_or(&[], |label| &label.value[..])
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
    OutsideWindow,
    Member(i64, ValueParts),
}

pub(super) struct SubqueryState<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::query_catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    child: AccountedBox<GraphRun<'r, 'q, Q>>,
    inner: Grid,
    next_inner: i64,
    pub(super) blocked: bool,
    ring_capacity: Option<usize>,
    outer_width_ms: i64,
    clock: Clock,
    bare: bool,
    delayed: bool,
    rows: AccountedVec<TypedRow>,
    window_names: Option<AccountedBox<WindowNames>>,
    bindings: AccountedVec<usize>,
    identities: crate::position_index::PositionIndex,
    hashes: AccountedVec<u64>,
    values: AccountedVec<Option<InnerValue>>,
    output: Option<super::graph::TickVector>,
}

impl<'r, 'q, Q> SubqueryState<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::query_catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    pub(super) fn new(
        spec: &'r mut super::graph::SubquerySpec<'q>,
        compiled: &'q CompiledQuery,
        catalog: &'r Catalog<'q, Q>,
        scope: EvaluationScope<'r>,
        control: &'r Control,
        account: &'r QueryAccounting,
        resources: &mut std::slice::IterMut<'r, graph_run::ChainResources>,
        tables: &mut std::slice::IterMut<'r, graph_run::ChainTables<'r>>,
    ) -> Result<Self, ExecutionError> {
        let child = GraphRun::new(
            &mut spec.child,
            compiled,
            catalog,
            scope,
            control,
            account,
            resources,
            tables,
            true,
        )?;
        child.set_progress_publish(spec.bare);
        Ok(Self {
            inner: spec.inner,
            blocked: false,
            next_inner: spec.inner.start_ms,
            ring_capacity: spec.ring_capacity,
            outer_width_ms: spec.outer_width_ms,
            clock: spec.clock,
            bare: spec.bare,
            delayed: compiled.options.delayed_name_removal,
            child: AccountedBox::new(
                child,
                &AllocationContext::new(account, MemoryKind::Workspace),
            ),
            rows: AccountedVec::new(account, MemoryKind::Workspace),
            window_names: None,
            bindings: AccountedVec::new(account, MemoryKind::Workspace),
            identities: crate::position_index::PositionIndex::new(account),
            hashes: AccountedVec::new(account, MemoryKind::Workspace),
            values: AccountedVec::new(account, MemoryKind::Workspace),
            output: Some(super::graph::TickVector::with_capacity(0, 0, account)),
        })
    }

    pub(super) fn len(&self) -> usize {
        if self.bare {
            self.child.cardinality()
        } else {
            self.rows.len()
        }
    }

    pub(super) fn labels(
        &mut self,
        ordinal: usize,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<AccountedVec<LabelRef<'_>>, ExecutionError> {
        if self.bare {
            self.child.labels(ordinal, control, account)
        } else {
            self.rows[ordinal]
                .labels
                .views_checked(account, control)
                .map_err(Into::into)
        }
    }

    pub(super) fn child_mark_may_change(&self) -> bool {
        self.child.mark_may_change()
    }

    pub(super) fn final_drop_name(&self, ordinal: usize, fallback: bool) -> bool {
        let source = if self.bare {
            ordinal
        } else {
            self.rows[ordinal].representative
        };
        self.child.final_drop_name(source, fallback)
    }

    fn bind(
        &mut self,
        ordinal: usize,
        drop_name: bool,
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
        let source = self.child.labels(ordinal, control, account)?;
        let labels =
            OwnedLabels::copy_from_checked(&source, account, MemoryKind::Workspace, control)?;
        let metric_index = source
            .iter()
            .position(|label| label.name == b"__name__")
            .unwrap_or(usize::MAX);
        drop(source);
        let hash = crate::label_hash::full(&labels, control, account)?;
        let row = if let Some(row) = self.identities.find(
            hash,
            |prior| Ok(self.rows[prior].labels.same(&labels)),
            control,
            account,
        )? {
            row
        } else {
            control.check()?;
            let row = self.rows.len();
            let bounds = TimeBounds {
                start_ms: self.inner.start_ms,
                end_ms: self.inner.end_ms,
            };
            self.rows.push(TypedRow {
                input: direct_values(
                    bounds,
                    self.ring_capacity.expect("outer subquery ring"),
                    account,
                )?,
                labels,
                metric_index,
                representative: ordinal,
                drop_name,
                decoder: None,
            });
            self.values.push(None);
            self.hashes.push(hash);
            self.identities.insert_new(
                hash,
                row,
                |prior| Ok(self.hashes[prior]),
                control,
                account,
            )?;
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
                .any(|label| crate::evaluator::metadata(&label.name))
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

    pub(super) fn window_len(&self, projection: LabelProjection) -> usize {
        if projection == LabelProjection::All
            && let Some(names) = &self.window_names
        {
            names.rows.len()
        } else {
            self.rows.len()
        }
    }

    fn stage(
        &mut self,
        inner_time: i64,
        outer_time: i64,
        retain: bool,
        vector: &super::graph::TickVector,
        run: &mut FoldRun<'_>,
        row: &mut crate::streaming::Row,
    ) -> Result<(), ExecutionError> {
        for sample in &vector.samples {
            let binding = self.bind(sample.ordinal, sample.drop_name, run.control, run.account)?;
            if self.values[binding].is_some() {
                run.control.check()?;
                return Err(EvaluationError::Invalid(
                    "vector cannot contain metrics with the same labelset",
                )
                .into());
            }
            if !retain {
                // The matrix still checks duplicate rows on producer ticks after its fixed end.
                self.values[binding] = Some(InnerValue::OutsideWindow);
                continue;
            }
            let mut value = OwnedValue::from_sample_checked(
                sample.value.as_ref(),
                run.control,
                run.account,
                MemoryKind::Workspace,
            )?;
            value.clear_subquery_reset_hint();
            let float_samples = crate::statistics::hold_float(run.account, value.as_ref());
            self.values[binding] = Some(InnerValue::Member(
                sample.value.start_ms(),
                ValueParts {
                    value,
                    float_samples,
                },
            ));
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
                Some(InnerValue::OutsideWindow) => unreachable!("membership checked at this tick"),
            };
            // A failed consumer can leave its previous window full while the producer
            // still owes later errors. Expire the old prefix before adding a live point.
            if retain_from > self.inner.start_ms && retain_from <= inner_time {
                crate::streaming::Vector::release(&mut typed.input, retain_from, row)?;
            }
            typed.input.produce(inner_time, start, value, row)?;
            if retain_from > inner_time {
                crate::streaming::Vector::release(&mut typed.input, retain_from, row)?;
            }
        }
        Ok(())
    }

    pub(super) fn evaluate(
        &mut self,
        outer_time: i64,
        run: &mut FoldRun<'_>,
        row: &mut crate::streaming::Row,
    ) -> Result<(), ExecutionError> {
        let edge = self.clock.end(outer_time);
        // Go finishes the producer even when a fixed window consumes only its prefix.
        // Later child errors and annotations still belong to this matrix argument.
        let through = if !self.bare && self.clock.fixed {
            self.inner.end_ms
        } else {
            edge.min(self.inner.end_ms)
        };
        while self.next_inner <= through {
            let inner_time = self.next_inner;
            let result = self.child.evaluate_tick(inner_time, row);
            let notes = self.child.merge_notes(run);
            let produced = result?;
            notes?;
            self.next_inner = inner_time
                .checked_add(self.inner.interval_ms)
                .ok_or(ExecutionError::Internal)?;
            if matches!(produced, super::graph::Produced::Blocked) {
                self.blocked = true;
                continue;
            }
            let super::graph::Produced::Vector(owner) = produced else {
                return Err(ExecutionError::Internal);
            };
            let vector = self.child.take_output(owner);
            let result = if self.bare {
                self.output = Some(super::graph::TickVector::copy_checked(
                    &vector,
                    run.control,
                    run.account,
                )?);
                Ok(())
            } else {
                self.stage(inner_time, edge, inner_time <= edge, &vector, run, row)
            };
            self.child.restore_output(owner, vector);
            result?;
        }
        Ok(())
    }

    pub(super) fn rows(&mut self) -> &mut [TypedRow] {
        &mut self.rows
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
        self.child.sync_resources();
        for row in &mut *self.rows {
            row.input.sync_resources();
        }
    }
    pub(super) fn finish(&mut self, parent: &mut FoldRun<'_>) -> Result<(), ExecutionError> {
        let bare = self.bare;
        let result = self.child.finish_evaluation(bare);
        let notes = self.child.merge_notes(parent);
        result?;
        notes
    }
}

pub(super) struct ComputedWindowState {
    fixed_complete: bool,
    pub(super) operands: RangeOperands,
    output: Option<super::graph::TickVector>,
}

impl ComputedWindowState {
    pub(super) fn new(spec: &super::graph::WindowSpec, account: &QueryAccounting) -> Self {
        Self {
            fixed_complete: false,
            operands: spec.operands.clone(),
            output: Some(super::graph::TickVector::with_capacity(0, 0, account)),
        }
    }

    pub(super) fn evaluate<Q: QueryProvider>(
        &mut self,
        source: &mut SubqueryState<'_, '_, Q>,
        spec: &super::graph::WindowSpec,
        time: i64,
        run: &mut FoldRun<'_>,
        row: &mut crate::streaming::Row,
    ) -> Result<(), ExecutionError> {
        let plan = &spec.plan;
        let fixed = plan.fixed.is_some();
        if fixed && self.fixed_complete {
            self.output
                .as_mut()
                .expect("computed window output")
                .set_computed_time(time);
            return Ok(());
        }
        if matches!(plan.operator, Operator::Numeric(_)) {
            return self.evaluate_numeric(source, spec, time, run, row);
        }
        let Operator::Window(operator) = plan.operator else {
            return Err(EvaluationError::Unsupported(
                "streaming evaluator does not cover this computed window",
            )
            .into());
        };
        let physical = source.clock.end(time);
        let at = source.clock;
        let scan = MovingScan {
            ticks: TimeBounds {
                start_ms: at.end(at.parent.start_ms),
                end_ms: at.end(plan.last),
            },
            ..plan.series_scan()
        };
        let mut output = self.output.take().expect("computed window output");
        output.samples.clear();
        for (ordinal, typed) in source.rows().iter_mut().enumerate() {
            if plan.statistics_only && typed.decoder.is_none() {
                typed.decoder = Some(crate::histogram_stats::StatisticsDecoder::default());
            }
            scan.advance_tick(&mut typed.input, physical, &mut typed.decoder, row)?;
            let next = (!at.fixed)
                .then(|| physical.checked_add(plan.schedule.step_ms))
                .flatten();
            let released = next.and_then(|next| {
                typed
                    .input
                    .scanned_to()
                    .map(|scanned| (next - plan.schedule.width).min(scanned))
            });
            let (mut result, units, release_from) = scan.evaluate_tick(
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
            run.window_notes(&result.annotations, typed.metric())?;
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
                            crate::histogram_work::HistogramWork::streaming(row),
                        )?;
                        let float_samples =
                            crate::statistics::hold_float(run.account, value.as_ref());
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
                crate::streaming::Vector::release(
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
        output.set_computed_time(time);
        self.output = Some(output);
        self.fixed_complete = fixed;
        Ok(())
    }

    fn evaluate_numeric<Q: QueryProvider>(
        &mut self,
        source: &mut SubqueryState<'_, '_, Q>,
        spec: &super::graph::WindowSpec,
        time: i64,
        run: &mut FoldRun<'_>,
        row: &mut crate::streaming::Row,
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
        for (ordinal, typed) in source.rows.iter_mut().enumerate() {
            let order = source.child.matrix_ordinal(typed.representative);
            if !run.visit_range_member(order) {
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
            let reduced = numeric::ranked_window(
                false,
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
            );
            let (mut result, units) = match reduced {
                Ok(result) => result,
                Err(error) => {
                    run.range_error(order, time, error)?;
                    continue;
                }
            };
            run.smoothing_units(order, units);
            run.annotations(&result, Some(window.parameters[0]), typed.metric())?;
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
                            crate::histogram_work::HistogramWork::streaming(row),
                        )?;
                        let float_samples =
                            crate::statistics::hold_float(run.account, value.as_ref());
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
            let next = (!clock.fixed)
                .then(|| physical.checked_add(plan.schedule.step_ms))
                .flatten();
            if let (Some(next), Some(scanned)) = (next, typed.input.scanned_to()) {
                let through = (next - plan.schedule.width).min(scanned);
                if typed
                    .input
                    .keep_from()
                    .is_some_and(|first| first <= through)
                {
                    crate::streaming::Vector::release(
                        &mut typed.input,
                        through.saturating_add(1),
                        row,
                    )?;
                }
            }
        }
        run.credit_smoothing_prefix();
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
