// SPDX-License-Identifier: GPL-3.0-or-later
//! Feed completed group ticks through computed-series readers to an independent outer clock.
use super::graph::graph_run::{self, GraphRun};
use super::*;
use crate::{
    evaluator_roster::GroupDescriptor,
    result::{OwnedLabels, OwnedValue},
    sample_labels::SampleLabels,
    statistics::ValueParts,
    storage::LabelRef,
    streaming::{DirectFloatReader, DirectValueReader, direct_floats, direct_values},
};

#[derive(Clone, Copy)]
pub(super) struct Average {
    pub(super) node: NodeId,
    pub(super) function: RangeFunction,
    pub(super) parameters: [f64; 2],
    pub(super) parameter_nodes: [Option<NodeId>; 2],
    pub(super) schedule: WindowSchedule,
    pub(super) ring_capacity: usize,
    pub(super) first: i64,
    pub(super) last: i64,
}

struct Row<'a> {
    input: DirectFloatReader,
    labels: SampleLabels<'a>,
    projected: bool,
}

struct Dynamic {
    bounds: TimeBounds,
    // Cache ordinal -> stable consumer row. Several raw identities may alias after projection.
    bindings: AccountedVec<usize>,
    identities: crate::position_index::PositionIndex,
    hashes: AccountedVec<u64>,
    // One value per consumer row for the current inner tick; cleared as each row advances.
    values: AccountedVec<Option<f64>>,
}

pub(super) struct Consumer<'a> {
    spec: Average,
    rows: AccountedVec<Row<'a>>,
    prepared: &'a Prepared<'a>,
    account: &'a QueryAccounting,
    control: &'a Control,
    progress: PrimaryProgress<'a>,
    next: Option<i64>,
    dynamic: Option<Dynamic>,
    pub(super) work: WindowWork,
}

impl Average {
    pub(super) fn open<'a>(
        self,
        child: TimeBounds,
        groups: &'a [GroupDescriptor],
        scope: EvaluationScope<'a>,
        control: &'a Control,
        account: &'a QueryAccounting,
    ) -> Result<Consumer<'a>, ExecutionError> {
        let allocation = AllocationContext::new(account, MemoryKind::Workspace);
        // The range function consumes normalized aggregate labels and checks its own output key.
        let keys = projection_collisions(
            &[],
            LabelProjection::All,
            None,
            LabelProjection::DropReserved,
            false,
            |projection| {
                if groups.len() < 2 {
                    return Ok(false);
                }
                let mut hashes = AccountedVec::with_capacity_in(groups.len(), Some(&allocation));
                for group in groups {
                    hashes.push(crate::label_hash::full_filtered(
                        &group.labels,
                        control,
                        account,
                        |label| Ok(!label.value.is_empty() && projection.keeps(&label.name)),
                    )?);
                }
                Ok(!MergeGuard::new(hashes, control, account)?.is_empty())
            },
        )?;
        if keys.output {
            return Err(EvaluationError::Unsupported(
                "streaming groups have overlapping output labels",
            )
            .into());
        }
        let mut rows = AccountedVec::with_capacity_in(groups.len(), Some(&allocation));
        for group in groups {
            control.check()?;
            rows.push(Row {
                input: direct_floats(child, self.ring_capacity, account)?,
                labels: SampleLabels::aggregate(&group.labels, account, control)?,
                projected: false,
            });
        }
        Ok(Consumer::new(
            self, rows, child, scope, control, account, false,
        ))
    }

    pub(super) fn open_dynamic<'a>(
        self,
        child: TimeBounds,
        scope: EvaluationScope<'a>,
        control: &'a Control,
        account: &'a QueryAccounting,
    ) -> Consumer<'a> {
        Consumer::new(
            self,
            AccountedVec::new(account, MemoryKind::Workspace),
            child,
            scope,
            control,
            account,
            true,
        )
    }
}

impl<'a> Consumer<'a> {
    fn new(
        spec: Average,
        rows: AccountedVec<Row<'a>>,
        child: TimeBounds,
        scope: EvaluationScope<'a>,
        control: &'a Control,
        account: &'a QueryAccounting,
        dynamic: bool,
    ) -> Self {
        let dynamic = dynamic.then(|| Dynamic {
            bounds: child,
            bindings: AccountedVec::new(account, MemoryKind::Workspace),
            identities: crate::position_index::PositionIndex::new(account),
            hashes: AccountedVec::new(account, MemoryKind::Workspace),
            values: AccountedVec::new(account, MemoryKind::Workspace),
        });
        Self {
            spec,
            rows,
            prepared: scope.prepared,
            account,
            control,
            progress: PrimaryProgress::new(account, 0, true),
            next: Some(spec.first),
            dynamic,
            work: WindowWork::default(),
        }
    }

    pub(super) fn receive(
        &mut self,
        index: usize,
        time: i64,
        value: Option<f64>,
        vector_row: &mut crate::streaming::Row,
    ) -> Result<(), ExecutionError> {
        self.rows[index].input.produce(time, value, vector_row)
    }

    /// Bind one generated input identity without retaining a reference into its cache.
    pub(super) fn stage_dynamic<'s>(
        &mut self,
        ordinal: usize,
        value: Option<f64>,
        source: impl FnOnce() -> Result<AccountedVec<LabelRef<'s>>, ExecutionError>,
    ) -> Result<(), ExecutionError> {
        let control = self.control;
        let account = self.account;
        let Self { rows, dynamic, .. } = self;
        let dynamic = dynamic.as_mut().expect("dynamic consumer");
        while dynamic.bindings.len() <= ordinal {
            dynamic.bindings.push(usize::MAX);
        }
        let row = if dynamic.bindings[ordinal] != usize::MAX {
            dynamic.bindings[ordinal]
        } else {
            let source = source()?;
            let mut labels =
                OwnedLabels::copy_from_checked(&source, account, MemoryKind::Workspace, control)?;
            crate::evaluator::drop_reserved(&mut labels, false, account, control)?;
            let hash = crate::label_hash::full(&labels, control, account)?;
            let found = dynamic.identities.find(
                hash,
                |prior| {
                    crate::binary_labels::same(
                        rows[prior].labels.as_ref(),
                        &labels,
                        control,
                        account,
                    )
                },
                control,
                account,
            )?;
            let row = if let Some(row) = found {
                row
            } else {
                // First-appearance allocation retains the existing constructor control boundary.
                control.check()?;
                let row = rows.len();
                rows.push(Row {
                    input: direct_floats(dynamic.bounds, self.spec.ring_capacity, account)?,
                    labels: SampleLabels::Owned(labels),
                    projected: true,
                });
                dynamic.values.push(None);
                dynamic.hashes.push(hash);
                dynamic.identities.insert_new(
                    hash,
                    row,
                    |prior| Ok(dynamic.hashes[prior]),
                    control,
                    account,
                )?;
                row
            };
            dynamic.bindings[ordinal] = row;
            row
        };
        if let Some(value) = value {
            if dynamic.values[row].is_some() {
                control.check()?;
                return Err(EvaluationError::Invalid(
                    "vector cannot contain metrics with the same labelset",
                )
                .into());
            }
            dynamic.values[row] = Some(value);
        }
        Ok(())
    }

    /// Produce every known row once, including absent series and post-projection aliases.
    pub(super) fn finish_dynamic_tick(
        &mut self,
        time: i64,
        vector_row: &mut crate::streaming::Row,
    ) -> Result<(), ExecutionError> {
        let dynamic = self.dynamic.as_mut().expect("dynamic consumer");
        for (ordinal, row) in self.rows.iter_mut().enumerate() {
            row.input
                .produce(time, dynamic.values[ordinal].take(), vector_row)?;
        }
        Ok(())
    }

    pub(super) fn sync_resources(&mut self) {
        for row in &mut *self.rows {
            row.input.sync_resources();
        }
    }

    pub(super) fn finish_before(
        &mut self,
        until: i64,
        _parent_row: &mut crate::streaming::Row,
        sink: &mut impl OutputSink,
    ) -> Result<(), ExecutionError> {
        while let Some(tick) = self.next.filter(|t| *t < until) {
            let mut vector_row = crate::streaming::Row::new(self.control, self.account);
            vector_row.begin()?;
            let tick_result: Result<(), ExecutionError> = (|| {
                for (id, row) in self.rows.iter_mut().enumerate() {
                    let lower = tick - self.spec.schedule.width + 1;
                    let start = lower.max(row.input.bounds().start_ms);
                    let mut fold = crate::range_reduce::NumericalFold::new(FoldKind::Avg)
                        .expect("average numerical fold");
                    let mut count = 0_u64;
                    crate::streaming::Vector::window(
                        &mut row.input,
                        start,
                        &mut vector_row,
                        &mut |point| {
                            let SampleValueRef::Float(value) = point.sample.value else {
                                unreachable!("computed group is a float")
                            };
                            fold.add(value);
                            count = count.saturating_add(1);
                            self.work.folds = self.work.folds.saturating_add(1);
                            Ok(std::ops::ControlFlow::Continue(()))
                        },
                    )?;
                    self.work.max_windows = self.work.max_windows.max(1);
                    if count != 0 {
                        let value = fold.finish(FoldKind::Avg);
                        self.progress.add(count);
                        self.prepared.sample_statistics_time(
                            self.spec.node,
                            tick,
                            self.control,
                            self.account,
                        )?;
                        if !row.projected {
                            row.labels
                                .drop_reserved(false, self.account, self.control)?;
                            row.projected = true;
                        }
                        let labels = row
                            .labels
                            .as_ref()
                            .views_checked(self.account, self.control)?;
                        let _sample = OwnedSamples::new(self.account, 1);
                        scheduled_output::emit_point(
                            sink,
                            id,
                            &labels,
                            SampleRef {
                                time_ms: tick,
                                start_time_ms: 0,
                                value: SampleValueRef::Float(value),
                            },
                            self.control,
                            self.account,
                        )?;
                        self.account.output(1);
                    }
                    let next = tick.checked_add(self.spec.schedule.step_ms);
                    if let (Some(next), Some(scanned)) = (next, row.input.scanned_to()) {
                        let released = (next - self.spec.schedule.width).min(scanned);
                        if row.input.keep_from().is_some_and(|first| first <= released) {
                            crate::streaming::Vector::release(
                                &mut row.input,
                                released.saturating_add(1),
                                &mut vector_row,
                            )?;
                        }
                    }
                }
                Ok(())
            })();
            for row in &mut *self.rows {
                row.input.sync_resources();
            }
            vector_row.end();
            tick_result?;
            self.next = tick
                .checked_add(self.spec.schedule.step_ms)
                .filter(|t| *t <= self.spec.last);
        }
        Ok(())
    }

    pub(super) fn finish(&mut self, sink: &mut impl OutputSink) -> Result<(), ExecutionError> {
        let mut row = crate::streaming::Row::new(self.control, self.account);
        self.finish_before(self.spec.last.saturating_add(1), &mut row, sink)
    }
}

pub(super) struct TypedRow {
    input: DirectValueReader,
    labels: OwnedLabels,
    metric: AccountedVec<u8>,
    decoder: Option<crate::histogram_stats::StatisticsDecoder>,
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
    ring_capacity: Option<usize>,
    outer_width_ms: i64,
    bare: bool,
    rows: AccountedVec<TypedRow>,
    bindings: AccountedVec<usize>,
    identities: crate::position_index::PositionIndex,
    hashes: AccountedVec<u64>,
    values: AccountedVec<Option<(i64, ValueParts)>>,
    output: Option<super::graph::TickVector>,
}

impl<'r, 'q, Q> SubqueryState<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::query_catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    pub(super) fn new<'a>(
        spec: &'r mut super::graph::SubquerySpec<'q>,
        compiled: &'r CompiledQuery,
        catalog: &'r Catalog<'q, Q>,
        scope: EvaluationScope<'r>,
        control: &'r Control,
        account: &'r QueryAccounting,
        resources: &mut std::slice::IterMut<'r, graph_run::ChainResources<'a>>,
        tables: &mut std::slice::IterMut<'r, graph_run::ChainTables<'r>>,
        rosters: &mut std::slice::Iter<'r, crate::query_catalog::RosterView<'r, 'q, Q>>,
    ) -> Result<Self, ExecutionError>
    where
        'a: 'r,
    {
        let child = GraphRun::new(
            &mut spec.child,
            compiled,
            catalog,
            scope,
            control,
            account,
            resources,
            tables,
            rosters,
            true,
        )?;
        child.set_progress_publish(spec.bare);
        Ok(Self {
            inner: spec.inner,
            next_inner: spec.inner.start_ms,
            ring_capacity: spec.ring_capacity,
            outer_width_ms: spec.outer_width_ms,
            bare: spec.bare,
            child: AccountedBox::new(
                child,
                &AllocationContext::new(account, MemoryKind::Workspace),
            ),
            rows: AccountedVec::new(account, MemoryKind::Workspace),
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

    fn bind(
        &mut self,
        ordinal: usize,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<usize, ExecutionError> {
        while self.bindings.len() <= ordinal {
            self.bindings.push(usize::MAX);
        }
        if self.bindings[ordinal] != usize::MAX {
            return Ok(self.bindings[ordinal]);
        }
        let source = self.child.labels(ordinal, control, account)?;
        let mut labels =
            OwnedLabels::copy_from_checked(&source, account, MemoryKind::Workspace, control)?;
        let mut metric = AccountedVec::new(account, MemoryKind::Workspace);
        if let Some(label) = source.iter().find(|label| label.name == b"__name__") {
            crate::result::append_bytes_checked(&mut metric, label.value, account, control)?;
        }
        drop(source);
        crate::evaluator::drop_reserved(&mut labels, false, account, control)?;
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
                metric,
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
        Ok(row)
    }

    fn stage(
        &mut self,
        inner_time: i64,
        outer_time: i64,
        vector: &super::graph::TickVector,
        run: &mut FoldRun<'_>,
        row: &mut crate::streaming::Row,
    ) -> Result<(), ExecutionError> {
        for sample in &vector.samples {
            let binding = self.bind(sample.ordinal, run.control, run.account)?;
            if self.values[binding].is_some() {
                run.control.check()?;
                return Err(EvaluationError::Invalid(
                    "vector cannot contain metrics with the same labelset",
                )
                .into());
            }
            let value = OwnedValue::from_sample_checked(
                sample.value.as_ref(),
                run.control,
                run.account,
                MemoryKind::Workspace,
            )?;
            let float_samples = crate::statistics::hold_float(run.account, value.as_ref());
            self.values[binding] = Some((
                sample.source_start_time_ms,
                ValueParts {
                    value,
                    float_samples,
                },
            ));
        }
        let retain_from = outer_time - self.outer_width_ms + 1;
        for (ordinal, typed) in self.rows.iter_mut().enumerate() {
            let (start, value) = self.values[ordinal]
                .take()
                .map_or((0, None), |(start, value)| (start, Some(value)));
            typed.input.produce(inner_time, start, value, row)?;
            if retain_from > self.inner.start_ms {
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
        while self.next_inner <= outer_time && self.next_inner <= self.inner.end_ms {
            let inner_time = self.next_inner;
            let result = self.child.evaluate_tick(inner_time, row);
            let notes = self.child.merge_notes(run);
            let produced = result?;
            notes?;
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
                self.stage(inner_time, outer_time, &vector, run, row)
            };
            self.child.restore_output(owner, vector);
            result?;
            self.next_inner = inner_time
                .checked_add(self.inner.interval_ms)
                .ok_or(ExecutionError::Internal)?;
        }
        Ok(())
    }

    pub(super) fn rows(&mut self) -> &mut [TypedRow] {
        &mut self.rows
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
        let result = self.child.finish_nested(bare);
        let notes = self.child.merge_notes(parent);
        result?;
        notes
    }
}

pub(super) struct ComputedWindowState {
    fixed_complete: bool,
    operands: RangeOperands,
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
        let scan = plan.series_scan();
        let mut output = self.output.take().expect("computed window output");
        output.samples.clear();
        for (ordinal, typed) in source.rows().iter_mut().enumerate() {
            if plan.statistics_only && typed.decoder.is_none() {
                typed.decoder = Some(crate::histogram_stats::StatisticsDecoder::default());
            }
            scan.advance_tick(&mut typed.input, time, &mut typed.decoder, row)?;
            let next = time.checked_add(plan.schedule.step_ms);
            let released = next.and_then(|next| {
                typed
                    .input
                    .scanned_to()
                    .map(|scanned| (next - plan.schedule.width).min(scanned))
            });
            let (mut result, units, release_from) = scan.evaluate_tick(
                operator,
                &mut typed.input,
                time,
                released,
                row,
                run.control,
                run.account,
                &mut run.work,
            )?;
            run.window_notes(&result.annotations, &typed.metric)?;
            let produced = run.value(
                ordinal,
                time,
                result.value.as_ref().map(OwnedValue::as_ref),
                units,
                &typed.metric,
                None,
                |_| Ok(Bytes::Borrowed(&typed.metric)),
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
                output
                    .samples
                    .push(super::graph::TickSample::computed_value(
                        ordinal, parts, time,
                    ));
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
        output.set_computed_time(time);
        self.output = Some(output);
        self.fixed_complete = fixed && spec.repeat;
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
        let mut output = self.output.take().expect("computed numeric output");
        output.samples.clear();
        for (ordinal, typed) in source.rows().iter_mut().enumerate() {
            let range = TimeBounds {
                start_ms: (time - plan.schedule.width + 1).max(typed.input.bounds().start_ms),
                end_ms: time.min(typed.input.bounds().end_ms),
            };
            if range.start_ms > range.end_ms {
                continue;
            }
            let grid = Grid {
                start_ms: plan.first,
                end_ms: time,
                interval_ms: plan.schedule.step_ms,
            };
            let (mut result, units) = numeric::ranked_window(
                window,
                &mut typed.input,
                grid,
                range,
                row,
                run.control,
                run.account,
                &mut run.work,
                &mut run.rank_bits,
            )?;
            run.annotations(&result, Some(window.parameters[0]), &typed.metric)?;
            let produced = run.value(
                ordinal,
                time,
                result.value.as_ref().map(OwnedValue::as_ref),
                units,
                &typed.metric,
                None,
                |_| Ok(Bytes::Borrowed(&typed.metric)),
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
                output
                    .samples
                    .push(super::graph::TickSample::computed_value(
                        ordinal, parts, time,
                    ));
            }
            let next = time.checked_add(plan.schedule.step_ms);
            if let Some(scanned) = typed.input.scanned_to() {
                let through =
                    next.map_or(scanned, |next| (next - plan.schedule.width).min(scanned));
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
        output.set_computed_time(time);
        self.output = Some(output);
        self.fixed_complete = plan.fixed.is_some() && spec.repeat;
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
