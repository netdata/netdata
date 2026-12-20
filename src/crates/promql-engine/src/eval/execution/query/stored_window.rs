// SPDX-License-Identifier: GPL-3.0-or-later
//! Evaluate one physical matrix window on the independent request clock.
use super::*;
use crate::{
    base::statistics::{ValueParts, add_units, weight},
    eval::streaming::selector::{SelectorPoint, SelectorValue},
    eval::streaming::{
        CursorSource, MatrixInterval, MatrixStream, Read, Row, SeriesSource, open_matrix,
        open_matrix_observed,
    },
    functions::range::extended::ForwardRange,
    functions::range::float::{RateKind, RateWindow},
    functions::range::step::{Kernel, Output},
    model::result::OwnedValue,
};

#[derive(Clone, Copy, PartialEq)]
pub(super) struct StoredWindow {
    pub(super) function: RangeFunction,
    pub(super) parameters: [f64; 2],
    pub(super) output: Grid,
    pub(super) invariant: bool,
    pub(super) request_maps: usize,
    pub(super) request_graph_maps: usize,
    pub(super) value_time_ms: i64,
    pub(super) source_end_ms: i64,
    pub(super) matrix: MatrixInterval,
    pub(super) anchored_transition: bool,
    pub(super) extended_rate: Option<(RateKind, bool)>,
}

pub(super) fn matrix_interval(
    end: i64,
    range_ns: i64,
    lookback_ns: i64,
    smoothed: bool,
) -> Option<MatrixInterval> {
    // Go truncates each duration before widening the physical matrix.
    let lower = end
        .checked_sub(range_ns / 1_000_000)?
        .checked_sub(lookback_ns / 1_000_000)?;
    if !smoothed {
        return Some(MatrixInterval::new(lower, end));
    }
    let end_ms = end.checked_add(lookback_ns / 1_000_000)?;
    // The pinned iterator rounds the doubled duration after multiplication only for its seek.
    let buffer_ms = (range_ns / 1_000_000).checked_add(lookback_ns.checked_mul(2)? / 1_000_000)?;
    Some(MatrixInterval {
        lower_ms: lower,
        end_ms,
        seek_ms: end_ms.checked_sub(buffer_ms)?,
    })
}

impl StoredWindow {
    pub(super) fn changing(self) -> bool {
        !self.invariant && self.output.start_ms + self.output.interval_ms <= self.output.end_ms
    }

    pub(super) fn labels(self) -> LabelProjection {
        if matches!(self.function, RangeFunction::Fold(kind) if kind.preserves_name()) {
            LabelProjection::All
        } else {
            LabelProjection::DropReserved
        }
    }
}

fn at_time(
    mut window: StoredWindow,
    operands: &mut RangeOperands,
    control: &Control,
    account: &QueryAccounting,
) -> Result<StoredWindow, ExecutionError> {
    for (slot, operand) in operands {
        window.parameters[*slot] = operand.evaluate(window.value_time_ms, control, account)?;
    }
    Ok(window)
}

type StoredReader<'r, 'q, Q> = MatrixStream<
    CursorSource<<crate::plan::query_catalog::SelectedSeries<'q, Q> as Series>::Vector<'r>>,
>;

struct StoredMember<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::plan::query_catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    ordinal: usize,
    reader: StoredReader<'r, 'q, Q>,
}

pub(super) struct StoredState<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::plan::query_catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    members: AccountedVec<StoredMember<'r, 'q, Q>>,
    collisions: super::graph::CollisionState,
    pub(super) label_checks: Option<super::group::LabelChecks>,
    defer_duplicates: bool,
    pub(super) operands: RangeOperands,
    pub(super) output: Option<super::graph::TickVector>,
    len: usize,
    changing: bool,
    first: bool,
    complete: bool,
}

impl<'r, 'q, Q> StoredState<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::plan::query_catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    pub(super) fn new(
        roster: &'r [crate::plan::query_catalog::OwnedSeries<'q, Q>],
        spec: &super::graph::StoredSpec,
        defer_duplicates: bool,
        run: &mut FoldRun<'r>,
    ) -> Result<Self, ExecutionError> {
        let changing = spec.window.changing();
        let workspace = AllocationContext::new(run.account, MemoryKind::Workspace);
        let mut members = AccountedVec::new_in(Some(&workspace));
        if changing {
            for (ordinal, row) in roster.iter().enumerate() {
                run.control.check()?;
                let reader = match open_matrix(
                    &row.value,
                    run.scope.data_bounds,
                    spec.window.matrix,
                    run.control,
                    run.account,
                ) {
                    Ok(Some(reader)) => reader,
                    Ok(None) => continue,
                    Err(error) => {
                        run.range_error(ordinal, i64::MIN, error)?;
                        break;
                    }
                };
                members.push(StoredMember {
                    ordinal,
                    reader: reader.with_statistics(spec.plan.statistics_only),
                });
            }
        }
        let (collisions, label_checks) =
            super::group::window_collisions::<Q>(roster, &spec.plan, run)?;
        Ok(Self {
            members,
            collisions,
            label_checks,
            defer_duplicates,
            operands: spec.operands.clone(),
            output: Some(super::graph::TickVector::with_capacity(
                0,
                roster.len(),
                run.account,
            )),
            len: roster.len(),
            changing,
            first: true,
            complete: false,
        })
    }

    pub(super) fn len(&self) -> usize {
        self.len
    }

    pub(super) fn has_deferred_collisions(&self) -> bool {
        self.defer_duplicates && self.collisions.has_collisions()
    }

    fn physical(spec: &super::graph::StoredSpec, run: &FoldRun<'_>) -> RateWindow {
        spec.plan.schedule.rate_window(
            spec.window.source_end_ms,
            run.compiled.options.start_timestamps,
        )
    }

    /// The mapped value and how many maps produced a value.
    fn map_value(
        effects: &mut MapEffects<'_>,
        value: ValueParts,
        time: i64,
        ordinal: usize,
        series: &impl Series,
        control: &Control,
        account: &QueryAccounting,
        row: &mut crate::eval::streaming::Row,
    ) -> Result<(Option<ValueParts>, usize), ExecutionError> {
        let point = SelectorPoint {
            time_ms: time,
            start_time_ms: 0,
            value: SelectorValue::Owned(value),
        };
        let (value, reached) = effects.apply_reaching(point, time, ordinal, |_| {
            Ok(crate::frontend::bytes::Bytes::Borrowed(
                maps::series_label(series, b"__name__", control, account)?.unwrap_or_default(),
            ))
        })?;
        let Some(value) = value else {
            return Ok((None, reached));
        };
        match value {
            SelectorValue::Owned(parts) => Ok((Some(parts), reached)),
            SelectorValue::Borrowed(value) => {
                let value = OwnedValue::from_sample_with(
                    value,
                    account,
                    MemoryKind::Workspace,
                    crate::histogram::work::HistogramWork::streaming(row),
                )?;
                let float_samples = crate::base::statistics::hold_float(account, value.as_ref());
                Ok((
                    Some(ValueParts {
                        value,
                        float_samples,
                    }),
                    reached,
                ))
            }
        }
    }

    fn evaluate_once(
        &mut self,
        spec: &super::graph::StoredSpec,
        roster: &[crate::plan::query_catalog::OwnedSeries<'_, Q>],
        run: &mut FoldRun<'_>,
        row: &mut crate::eval::streaming::Row,
    ) -> Result<super::graph::TickVector, ExecutionError> {
        let physical = Self::physical(spec, run);
        let window = at_time(spec.window, &mut self.operands, run.control, run.account)?;
        let mut output = super::graph::TickVector::with_capacity(
            window.value_time_ms,
            roster.len(),
            run.account,
        );
        // Go checks the function's matrix, then each map's output, before a later map filters it.
        let check = !self.defer_duplicates && self.collisions.has_collisions();
        self.collisions.begin();
        let mut duplicate = false;
        if let Some(checks) = &mut self.label_checks {
            checks.begin();
        }
        let mut repeated: Option<usize> = None;
        for (ordinal, series_row) in roster.iter().enumerate() {
            run.control.check()?;
            let series = &series_row.value;
            let value = if let Some((kind, smoothed)) = window.extended_rate {
                let (request, offset) = run.rate_clock(&spec.plan, physical.end_ms);
                let input = crate::functions::range::float::RateInput::for_offset(
                    physical, request, offset,
                );
                let mut rate = ForwardRange::new(input, kind, smoothed, run.account);
                let mut native = crate::functions::range::extended::NativeRange::default();
                let mut units = 0;
                let Some(reader) = crate::eval::streaming::visit_extended_once(
                    series,
                    run.scope.data_bounds,
                    window.matrix,
                    spec.plan.statistics_only,
                    row,
                    |sample, row| {
                        add_units(&mut units, weight(sample.value), row.account);
                        rate.capture(&mut native, sample, row);
                        Ok(())
                    },
                )?
                else {
                    continue;
                };
                if !window.invariant {
                    row.samples_read(units);
                }
                if units != 0 {
                    run.scope.prepared.sample_statistics_time(
                        spec.plan.fold,
                        window.value_time_ms,
                        run.control,
                        run.account,
                    )?;
                }
                let output = rate.finish_captured(row, native)?;
                reader.release(row)?;
                run.stored_output(window, series, output.into(), units)?
            } else if spec.plan.statistics_only
                && let RangeFunction::Rate(RateFunction::Instant { counter }) = window.function
                && let Some(width) = window
                    .matrix
                    .end_ms
                    .checked_sub(window.matrix.lower_ms)
                    .filter(|width| *width > 0)
            {
                let operator = WindowOperator::Instant {
                    counter,
                    start_timestamps: physical.start_timestamps,
                };
                run.evaluate_header_instant(window, operator, width, series, row)?
            } else {
                let Some(reader) = open_matrix(
                    series,
                    run.scope.data_bounds,
                    window.matrix,
                    run.control,
                    run.account,
                )?
                else {
                    continue;
                };
                run.evaluate_stored(
                    window,
                    physical,
                    series,
                    reader.with_statistics(spec.plan.statistics_only),
                    row,
                )?
            };
            let Some(value) = value else {
                continue;
            };
            if check {
                duplicate |= self.collisions.duplicate(ordinal, run.control)?;
            }
            let (value, reached) = Self::map_value(
                &mut run.map_effects,
                value,
                window.value_time_ms,
                ordinal,
                series,
                run.control,
                run.account,
                row,
            )?;
            if let Some(checks) = &mut self.label_checks
                && let Some(depth) = checks.duplicate(ordinal, reached, run.control)?
            {
                repeated = Some(repeated.map_or(depth, |first| first.min(depth)));
            }
            let Some(value) = value else {
                continue;
            };
            let mut sample =
                super::graph::TickSample::computed_value(ordinal, value, window.value_time_ms);
            sample.drop_name = spec.plan.marks_name_drop();
            output.samples.push(sample);
        }
        if window.invariant {
            row.samples_read(run.progress.units());
        }
        if duplicate {
            return Err(
                EvaluationError::Invalid(crate::histogram::call::DUPLICATE_LABELSET).into(),
            );
        }
        if let Some(depth) = repeated {
            return Err(super::group::LabelChecks::failure(
                depth,
                window.value_time_ms,
                run,
            ));
        }
        Ok(output)
    }

    fn evaluate_changing(
        &mut self,
        spec: &super::graph::StoredSpec,
        roster: &[crate::plan::query_catalog::OwnedSeries<'_, Q>],
        time: i64,
        run: &mut FoldRun<'_>,
        row: &mut crate::eval::streaming::Row,
    ) -> Result<(), ExecutionError> {
        let physical = Self::physical(spec, run);
        let mut window = spec.window;
        window.value_time_ms = time;
        window = at_time(window, &mut self.operands, run.control, run.account)?;
        let final_tick = time.wrapping_add(window.output.interval_ms) > window.output.end_ms;
        let read = if self.first {
            Read::Forward
        } else {
            Read::Replay
        };
        let mut output = self.output.take().expect("stored output");
        output.samples.clear();
        let check = !self.defer_duplicates && self.collisions.has_collisions();
        self.collisions.begin();
        let mut duplicate = false;
        if let Some(checks) = &mut self.label_checks {
            checks.begin();
        }
        let mut repeated: Option<usize> = None;
        for member in &mut *self.members {
            if !run.visit_range_member(member.ordinal) {
                break;
            }
            let series = &roster[member.ordinal].value;
            let reduced = run
                .reduce_stored(window, physical, &mut member.reader, read, false, row)
                .and_then(|result| {
                    if final_tick {
                        member.reader.close(row)?;
                    }
                    Ok(result)
                });
            let (result, units) = match reduced {
                Ok(reduced) => reduced,
                Err(error) => {
                    run.range_error(member.ordinal, time, error)?;
                    break;
                }
            };
            run.smoothing_units(member.ordinal, units);
            let Some(value) = run.stored_output(window, series, result, units)? else {
                continue;
            };
            if check {
                duplicate |= self.collisions.duplicate(member.ordinal, run.control)?;
            }
            let (value, reached) = Self::map_value(
                &mut run.map_effects,
                value,
                time,
                member.ordinal,
                series,
                run.control,
                run.account,
                row,
            )?;
            if let Some(checks) = &mut self.label_checks
                && let Some(depth) = checks.duplicate(member.ordinal, reached, run.control)?
            {
                repeated = Some(repeated.map_or(depth, |first| first.min(depth)));
            }
            let Some(value) = value else {
                continue;
            };
            let mut sample = super::graph::TickSample::computed_value(member.ordinal, value, time);
            sample.drop_name = spec.plan.marks_name_drop();
            output.samples.push(sample);
        }
        run.credit_smoothing_prefix();
        self.first = false;
        output.set_computed_time(time);
        if duplicate {
            return Err(
                EvaluationError::Invalid(crate::histogram::call::DUPLICATE_LABELSET).into(),
            );
        }
        if let Some(depth) = repeated
            && run.range_failure.is_none()
        {
            return Err(super::group::LabelChecks::failure(depth, time, run));
        }
        self.output = Some(output);
        Ok(())
    }

    pub(super) fn evaluate(
        &mut self,
        spec: &super::graph::StoredSpec,
        roster: &[crate::plan::query_catalog::OwnedSeries<'_, Q>],
        time: i64,
        run: &mut FoldRun<'_>,
        row: &mut crate::eval::streaming::Row,
    ) -> Result<(), ExecutionError> {
        if self.changing {
            return self.evaluate_changing(spec, roster, time, run, row);
        }
        if !self.complete {
            let output = self.evaluate_once(spec, roster, run, row)?;
            self.output = Some(output);
            self.complete = true;
        }
        let output = self.output.as_mut().expect("stored output");
        output.set_computed_time(time);
        Ok(())
    }

    pub(super) fn sync_resources(&mut self) {
        for member in &mut *self.members {
            member.reader.sync_resources();
        }
    }
}

impl FoldRun<'_> {
    fn evaluate_header_instant(
        &mut self,
        window: StoredWindow,
        operator: WindowOperator,
        width: i64,
        series: &impl Series,
        row: &mut Row,
    ) -> Result<Option<ValueParts>, ExecutionError> {
        let mut header = window_fold::HeaderWindow::new(operator).expect("instant header window");
        let Some(reader) = open_matrix_observed(
            series,
            self.scope.data_bounds,
            window.matrix,
            self.control,
            self.account,
            |sample, row| {
                header.seed(sample, row);
                Ok(())
            },
        )?
        else {
            return Ok(None);
        };
        let mut reader = reader.into_reader();
        let tick = window.matrix.end_ms;
        let scan = MovingScan {
            ticks: TimeBounds {
                start_ms: tick,
                end_ms: tick,
            },
            schedule: WindowSchedule {
                width,
                step_ms: width,
                range_ns: 0,
                max_windows: 1,
            },
            statistics_only: true,
        };
        let (output, units, _) = header.advance(
            &scan,
            operator,
            &mut reader,
            tick,
            None,
            false,
            row,
            &mut self.work,
        )?;
        if !window.invariant {
            row.samples_read(units);
        }
        if units != 0 {
            self.scope.prepared.sample_statistics_time(
                self.plan.fold,
                window.value_time_ms,
                self.control,
                self.account,
            )?;
        }
        reader.close(row)?;
        self.stored_output(window, series, output, units)
    }

    pub(super) fn rate_clock(&self, plan: &Plan, physical_end: i64) -> (i64, i64) {
        let Expr::Selector(selector) = &self.compiled.expression.arena[plan.selector].expression
        else {
            unreachable!("stored rate requires a selector");
        };
        let prepared = self.scope.prepared;
        let scope = prepared.scope_header(plan.selector, prepared.evaluator_header());
        let offset = prepared.adjusted_offset(plan.selector, &selector.modifiers, scope.start_ms);
        (physical_end.wrapping_add(offset / 1_000_000), offset)
    }

    fn evaluate_stored(
        &mut self,
        window: StoredWindow,
        physical: RateWindow,
        series: &impl Series,
        reader: MatrixStream<impl SeriesSource>,
        row: &mut crate::eval::streaming::Row,
    ) -> Result<Option<ValueParts>, ExecutionError> {
        let mut reader = reader;
        let (result, units) =
            self.reduce_stored(window, physical, &mut reader, Read::Forward, true, row)?;
        reader.release(row)?;
        self.stored_output(window, series, result, units)
    }

    fn reduce_stored(
        &mut self,
        window: StoredWindow,
        physical: RateWindow,
        reader: &mut MatrixStream<impl SeriesSource>,
        read: Read,
        consume_input: bool,
        row: &mut crate::eval::streaming::Row,
    ) -> Result<(Output, u64), ExecutionError> {
        if consume_input
            && !self.plan.statistics_only
            && window.extended_rate.is_none()
            && let RangeFunction::Rate(RateFunction::Extrapolated(kind)) = window.function
            && let Some(width) = physical
                .end_ms
                .checked_sub(physical.start_ms)
                .filter(|width| *width > 0)
            && physical.start_ms == window.matrix.lower_ms
            && physical.end_ms == window.matrix.end_ms
        {
            let time = physical.end_ms;
            let scan = MovingScan {
                ticks: TimeBounds {
                    start_ms: time,
                    end_ms: time,
                },
                schedule: WindowSchedule {
                    width,
                    step_ms: width,
                    range_ns: physical.range_ns,
                    max_windows: 1,
                },
                statistics_only: false,
            };
            let operator = WindowOperator::Rolling(RollingOperator::Extrapolated {
                kind,
                start_timestamps: physical.start_timestamps,
            });
            let mut accumulator = window_rate::MovingRate::new(physical.start_timestamps);
            let mut fault = None;
            let mut units = 0;
            reader.visit_consuming_members(row, kind != RateKind::Delta, |sample| {
                add_units(&mut units, weight(sample.value), row.account);
                if fault.is_none() {
                    fault = accumulator
                        .receive_computed(&scan, operator, time, sample, None, row, &mut self.work)
                        .err();
                }
                true
            })?;
            if !window.invariant {
                row.samples_read(units);
            }
            if let Some(error) = fault {
                return Err(error);
            }
            if units != 0 {
                self.scope.prepared.sample_statistics_time(
                    self.plan.fold,
                    window.value_time_ms,
                    self.control,
                    self.account,
                )?;
            }
            let clock = Some(self.rate_clock(self.plan, time));
            let (result, logical, _) = accumulator.settle_at(&scan, operator, time, clock, row)?;
            debug_assert_eq!(units, logical);
            return Ok((result, units));
        }
        let (control, account) = (self.control, self.account);
        let arithmetic = crate::eval::streaming::Row::new(control, account);
        let outcome = (|| -> Result<(Output, u64), ExecutionError> {
            enum Reducer {
                Window(Kernel),
                Extended(ForwardRange),
            }
            let input = if window.anchored_transition
                || matches!(
                    window.function,
                    RangeFunction::Rate(RateFunction::Extrapolated(_))
                ) {
                let (mut request, offset) = self.rate_clock(self.plan, physical.end_ms);
                if window.changing() {
                    // Go keeps the first tick's matrix but measures the range from each tick.
                    request = window.value_time_ms;
                }
                crate::functions::range::float::RateInput::for_offset(physical, request, offset)
            } else {
                physical.into()
            };
            let mut reducer = match window.extended_rate {
                Some((kind, smoothed)) => {
                    Reducer::Extended(ForwardRange::new(input, kind, smoothed, account))
                }
                None => Reducer::Window(Kernel::new(
                    window.function,
                    window.parameters,
                    window.value_time_ms,
                    input,
                    account,
                )),
            };
            if consume_input
                && !self.plan.statistics_only
                && let Reducer::Window(Kernel::Fold(fold)) = &mut reducer
            {
                fold.consume_native();
            }
            let mut units = 0;
            let mut kernel_error = None;
            // Finish this member's matrix before surfacing an arithmetic error.
            let mut receive = |sample: SampleRef<'_>| {
                add_units(&mut units, weight(sample.value), account);
                if kernel_error.is_none() {
                    match &mut reducer {
                        Reducer::Extended(rate) => rate.receive(sample),
                        Reducer::Window(Kernel::Fold(step))
                            if window.anchored_transition
                                && sample.time_ms <= input.range_start_ms =>
                        {
                            kernel_error = step
                                .replace_transition_anchor_with(
                                    sample,
                                    crate::histogram::work::HistogramWork::streaming(&arithmetic),
                                )
                                .err()
                                .map(Into::into);
                        }
                        Reducer::Window(kernel) => {
                            kernel_error = kernel
                                .receive_with(
                                    &sample,
                                    crate::histogram::work::HistogramWork::streaming(&arithmetic),
                                )
                                .err()
                        }
                    }
                }
            };
            let needs_input_replay = matches!(
                window.function,
                RangeFunction::Numeric(NumericRangeFunction::Quantile | NumericRangeFunction::Mad)
                    | RangeFunction::Rate(RateFunction::Extrapolated(
                        RateKind::Rate | RateKind::Increase
                    ))
            );
            if consume_input
                && !needs_input_replay
                && !self.plan.statistics_only
                && window.extended_rate.is_none()
            {
                let native_replay = matches!(
                    window.function,
                    RangeFunction::Rate(RateFunction::Extrapolated(RateKind::Delta))
                );
                let end = window.matrix.end_ms;
                let mut seen_float = false;
                let mut retain = false;
                reader.visit_consuming(row, |sample| {
                    if !sample.value.is_stale() {
                        seen_float |= matches!(sample.value, SampleValueRef::Float(_));
                        retain = native_replay && !seen_float;
                        receive(numeric::at_tick(sample, end));
                    }
                    Ok(!retain)
                })?;
            } else {
                reader.visit_members(read, row, |_, sample| {
                    receive(sample);
                    Ok(())
                })?;
            }
            if read == Read::Forward && !window.invariant {
                row.samples_read(units);
            }
            if let Some(error) = kernel_error {
                return Err(error.into());
            }
            if units == 0 {
                return Ok((Output::default(), 0));
            }
            self.scope.prepared.sample_statistics_time(
                self.plan.fold,
                window.value_time_ms,
                control,
                account,
            )?;
            let result = match reducer {
                Reducer::Extended(rate) => rate
                    .finish_with(&arithmetic, |consume| {
                        reader.visit_members(Read::Replay, row, |index, sample| {
                            Ok(consume(index, sample)?)
                        })
                    })?
                    .into(),
                Reducer::Window(mut kernel) => numeric::finish_window(
                    &mut kernel,
                    control,
                    account,
                    &mut self.work,
                    &mut self.numeric_scratch,
                    &arithmetic,
                    |consume| {
                        reader.visit(Read::Replay, row, |sample| {
                            consume(numeric::at_tick(sample, window.matrix.end_ms))
                        })
                    },
                )?,
            };
            Ok((result, units))
        })();
        row.absorb(&arithmetic);
        outcome
    }

    fn stored_output(
        &mut self,
        window: StoredWindow,
        series: &impl Series,
        mut result: Output,
        units: u64,
    ) -> Result<Option<ValueParts>, ExecutionError> {
        let (control, account) = (self.control, self.account);
        if units == 0 {
            return Ok(None);
        }
        self.progress.add(units);
        if result.invalid_quantile
            || result.annotations.iter().any(Option::is_some)
            || matches!(window.function, RangeFunction::Rate(kind) if kind.checks_counter_name())
        {
            let name = projected_labels(series, LabelProjection::All, control, account)?.0;
            result.check_counter_name(window.function, name);
            self.annotations(&result, Some(window.parameters[0]), name)?;
        }
        if let Some(value) = result.value {
            if window.labels() != LabelProjection::All {
                let first = (series.label_count() != 0).then(|| series.label(0).name);
                crate::plan::evaluator::check_reserved_name(first, account, control)?;
            }
            return Ok(Some(ValueParts {
                value,
                float_samples: result.float_samples,
            }));
        }
        Ok(None)
    }
}
