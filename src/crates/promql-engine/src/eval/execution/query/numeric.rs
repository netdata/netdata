// SPDX-License-Identifier: GPL-3.0-or-later
use super::*;
use crate::{
    base::accounting::AccountedBox,
    base::statistics::add_units,
    eval::matrix_reader::window_value,
    eval::streaming::{Row, SeriesReader, SeriesSource},
    functions::range::numeric::{NumericRangeOutput, Regression},
    functions::range::step::{Kernel, Output, Pass},
    model::annotations::AnnotationKind,
};

#[derive(Default)]
struct RegressionSlot {
    fit: Regression,
    units: u64,
    histograms: bool,
}

pub(super) struct MovingRegression(super::window::LiveSlots<RegressionSlot>);

impl MovingRegression {
    #[allow(clippy::too_many_arguments)]
    pub(super) fn receive(
        state: &mut Option<AccountedBox<Self>>,
        scan: &MovingScan,
        window: NumericWindow,
        tick: i64,
        request_time: i64,
        sample: SampleRef<'_>,
        skip: usize,
        row: &Row,
        work: &mut WindowWork,
    ) -> Result<(), ExecutionError> {
        let lower = tick - scan.schedule.width;
        if sample.time_ms <= lower || sample.value.is_stale() {
            return Ok(());
        }
        let capacity = scan.live_capacity(tick);
        let live = scan.live_memberships(sample.time_ms, lower, capacity);
        if skip >= live {
            return Ok(());
        }
        if state.is_none() {
            let slots =
                super::window::LiveSlots::new(capacity, RegressionSlot::default, row.account)?;
            *state = Some(AccountedBox::new(
                Self(slots),
                &AllocationContext::new(row.account, MemoryKind::Workspace),
            ));
        }
        let units = crate::base::statistics::weight(sample.value);
        let state = state.as_mut().expect("active regression");
        let predict = window.kind == NumericRangeFunction::PredictLinear;
        for (offset, slot) in state.0.live_mut(live).enumerate().skip(skip) {
            add_units(&mut slot.units, units, row.account);
            if let SampleValueRef::Float(value) = sample.value {
                // Acquisition uses the physical clock. The fit uses the request clock.
                let origin = predict.then(|| request_time + offset as i64 * scan.schedule.step_ms);
                slot.fit.add(sample.time_ms, value, origin);
            } else {
                slot.histograms = true;
            }
        }
        let folded = (live - skip) as u64;
        row.work(folded);
        work.max_windows = work.max_windows.max(live as u64);
        work.folds = work.folds.saturating_add(folded);
        Ok(())
    }

    pub(super) fn advance<S: SeriesSource>(
        state: &mut Option<AccountedBox<Self>>,
        scan: &MovingScan,
        window: NumericWindow,
        reader: &mut SeriesReader<S>,
        tick: i64,
        request_time: i64,
        row: &mut Row,
        work: &mut WindowWork,
    ) -> Result<(Output, u64), ExecutionError> {
        let mut allocation_failure = None;
        scan.advance_live(reader, tick, row, |&sample, _, grid, row| {
            let sample = first_window_view(sample, grid);
            if !sample.value.is_stale() {
                row.samples_read(crate::base::statistics::weight(sample.value));
                if allocation_failure.is_none() {
                    allocation_failure = Self::receive(
                        state,
                        scan,
                        window,
                        tick,
                        request_time,
                        sample,
                        0,
                        row,
                        work,
                    )
                    .err();
                }
            }
            Ok(Some(sample.time_ms))
        })?;
        row.control.check()?;
        if let Some(error) = allocation_failure {
            return Err(error);
        }
        Ok(Self::settle(state, window, tick == scan.ticks.end_ms, row))
    }

    pub(super) fn settle(
        state: &mut Option<AccountedBox<Self>>,
        window: NumericWindow,
        final_tick: bool,
        row: &Row,
    ) -> (Output, u64) {
        let Some(slots) = state else {
            return (Output::default(), 0);
        };
        let completed = slots.0.settle(RegressionSlot::default());
        if final_tick {
            *state = None;
        }
        let seen_float = completed.fit.count() > 0;
        let value = completed.fit.value(window.kind, window.parameters[0]);
        let result = NumericRangeOutput {
            float_samples: value
                .map(|_| crate::base::statistics::OwnedSamples::new(row.account, 1)),
            value,
            nonempty: completed.units != 0,
            annotation: (seen_float && completed.histograms)
                .then_some(AnnotationKind::HistogramIgnoredInMixedRange),
            invalid_quantile: false,
            progress: None,
        };
        (result.into(), completed.units)
    }
}

#[derive(Clone, Copy, PartialEq)]
pub(super) struct NumericWindow {
    pub(super) kind: NumericRangeFunction,
    pub(super) parameters: [f64; 2],
}

/// A raw range call evaluates its parameters first, then each series across the request.
/// The root tick loop can discover a later series' error first.
pub(super) struct RangeFailure {
    pub(super) ordinal: usize,
    pub(super) tick: i64,
    pub(super) error: ExecutionError,
}

impl Plan {
    pub(super) fn dynamic_smoothing(&self) -> bool {
        self.parameter_nodes.iter().any(Option::is_some)
            && match self.operator {
                Operator::Numeric(window) => window.kind == NumericRangeFunction::Smoothing,
                Operator::Single(window) => {
                    window.function == RangeFunction::Numeric(NumericRangeFunction::Smoothing)
                }
                _ => false,
            }
    }
}

impl FoldRun<'_> {
    pub(super) fn smoothing_units(&mut self, ordinal: usize, units: u64) {
        if self.plan.dynamic_smoothing() {
            // Smoothing needs no rank scratch. Use the same allocation for completed credits.
            if ordinal >= self.numeric_scratch.len() {
                self.numeric_scratch.resize(ordinal + 1, 0);
            }
            add_units(&mut self.numeric_scratch[ordinal], units, self.account);
        }
    }

    pub(super) fn credit_smoothing_prefix(&self) {
        if let Some(failure) = &self.range_failure {
            let mut credits = 0;
            for &units in self
                .numeric_scratch
                .iter()
                .take(failure.ordinal.saturating_add(1))
            {
                add_units(&mut credits, units, self.account);
            }
            self.progress.fail(credits);
        }
    }

    pub(super) fn visit_range_member(&self, ordinal: usize) -> bool {
        self.range_failure
            .as_ref()
            .is_none_or(|failure| ordinal < failure.ordinal)
    }

    pub(super) fn range_error(
        &mut self,
        ordinal: usize,
        tick: i64,
        error: ExecutionError,
    ) -> Result<(), ExecutionError> {
        if !self.plan.dynamic_smoothing() || !deferrable(&error) {
            return Err(error);
        }
        if self
            .range_failure
            .as_ref()
            .is_none_or(|prior| (ordinal, tick) < (prior.ordinal, prior.tick))
        {
            self.range_failure = Some(AccountedBox::new(
                RangeFailure {
                    ordinal,
                    tick,
                    error,
                },
                &AllocationContext::new(self.account, MemoryKind::Workspace),
            ));
        }
        Ok(())
    }
}

pub(super) fn deferrable(error: &ExecutionError) -> bool {
    matches!(
        error,
        ExecutionError::Evaluation(
            EvaluationError::Runtime(_)
                | EvaluationError::WrappedRuntime(_)
                | EvaluationError::Expansion(_)
                | EvaluationError::Invalid(_)
                | EvaluationError::Storage(
                    StorageError::Provider(_)
                        | StorageError::Invalid(_)
                        | StorageError::Runtime { .. }
                )
        )
    )
}

pub(super) fn at_time(
    mut window: NumericWindow,
    tick: i64,
    operands: &mut RangeOperands,
    control: &Control,
    account: &QueryAccounting,
) -> Result<NumericWindow, ExecutionError> {
    for (slot, operand) in operands {
        window.parameters[*slot] = operand.evaluate(tick, control, account)?;
    }
    Ok(window)
}

impl Plan {
    #[cfg(test)]
    #[allow(clippy::too_many_arguments)]
    pub(super) fn scan_numeric(
        &self,
        window: NumericWindow,
        series: &impl Series,
        bounds: TimeBounds,
        control: &Control,
        account: &QueryAccounting,
        range_operands: &mut RangeOperands,
        work: &mut WindowWork,
        emit: &mut impl FnMut(i64, Output, u64, Option<f64>) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        if !matches!(
            window.kind,
            NumericRangeFunction::Mad | NumericRangeFunction::Quantile
        ) {
            let reader = crate::eval::streaming::open_cursor(series, bounds, control, account)?;
            return self.reduce_windows(
                window,
                reader,
                bounds,
                control,
                account,
                range_operands,
                work,
                emit,
            );
        }
        let reader = crate::eval::streaming::open_cursor(series, bounds, control, account)?;
        self.rank_windows(
            window,
            reader,
            bounds,
            control,
            account,
            range_operands,
            work,
            emit,
        )
    }

    #[cfg(test)]
    #[allow(clippy::too_many_arguments)]
    fn reduce_windows(
        &self,
        window: NumericWindow,
        reader: SeriesReader<impl SeriesSource>,
        bounds: TimeBounds,
        control: &Control,
        account: &QueryAccounting,
        range_operands: &mut RangeOperands,
        work: &mut WindowWork,
        emit: &mut impl FnMut(i64, Output, u64, Option<f64>) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        self.rank_windows(
            window,
            reader,
            bounds,
            control,
            account,
            range_operands,
            work,
            emit,
        )
    }

    #[cfg(test)]
    #[allow(clippy::too_many_arguments)]
    fn rank_windows(
        &self,
        window: NumericWindow,
        mut reader: SeriesReader<impl SeriesSource>,
        bounds: TimeBounds,
        control: &Control,
        account: &QueryAccounting,
        range_operands: &mut RangeOperands,
        work: &mut WindowWork,
        emit: &mut impl FnMut(i64, Output, u64, Option<f64>) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        let mut tick = self.first;
        let mut row = Row::new(control, account);
        let mut scratch = AccountedVec::new(account, MemoryKind::Workspace);
        loop {
            row.begin()?;
            let range = TimeBounds {
                start_ms: (tick - self.schedule.width + 1).max(bounds.start_ms),
                end_ms: tick.min(bounds.end_ms),
            };
            if range.start_ms <= range.end_ms {
                let window = at_time(window, tick, range_operands, control, account)?;
                let quantile = window.parameters[0];
                let grid = Grid {
                    start_ms: self.first,
                    end_ms: tick,
                    interval_ms: self.schedule.step_ms,
                };
                let (result, units) = ranked_window(
                    self.statistics_only,
                    Input::stored(self),
                    window,
                    &mut reader,
                    grid,
                    tick,
                    range,
                    &mut row,
                    control,
                    account,
                    work,
                    &mut scratch,
                )?;
                emit(tick, result, units, Some(quantile))?;
            }
            let next = tick
                .checked_add(self.schedule.step_ms)
                .filter(|&t| t <= self.last);
            if let Some(scanned) = reader.scanned_to() {
                let through = next.map_or(scanned, |t| (t - self.schedule.width).min(scanned));
                if reader.keep_from().is_some_and(|first| first <= through) {
                    reader.release_through(through, control, account)?;
                }
            }
            row.end();
            let Some(t) = next else {
                break;
            };
            tick = t;
        }
        Ok(())
    }
}

pub(super) fn at_tick(sample: SampleRef<'_>, tick: i64) -> SampleRef<'_> {
    SampleRef {
        value: window_value(sample.value, sample.time_ms, tick),
        ..sample
    }
}

pub(super) fn first_window_view(sample: SampleRef<'_>, grid: Grid) -> SampleRef<'_> {
    if !matches!(sample.value, SampleValueRef::FloatHistogram(_)) {
        return sample;
    }
    // A replay sees the representation retained at the first evaluation that admitted this point.
    let first_tick = crate::functions::range::rolling::first_window_tick(
        sample.time_ms,
        grid.start_ms,
        grid.end_ms,
        grid.interval_ms,
    );
    at_tick(sample, first_tick)
}

pub(super) enum Input {
    Stored { disjoint: bool },
    Computed,
}

impl Input {
    pub(super) fn stored(plan: &Plan) -> Self {
        Self::Stored {
            disjoint: plan.fixed.is_none()
                && plan.schedule.width > 0
                && plan.schedule.step_ms >= plan.schedule.width,
        }
    }
}

#[allow(clippy::too_many_arguments)]
pub(super) fn ranked_window(
    headers_only: bool,
    input: Input,
    window: NumericWindow,
    reader: &mut SeriesReader<impl SeriesSource>,
    grid: Grid,
    evaluation_time: i64,
    range: TimeBounds,
    row: &mut Row,
    control: &Control,
    account: &QueryAccounting,
    work: &mut WindowWork,
    scratch: &mut AccountedVec<u64>,
) -> Result<(Output, u64), ExecutionError> {
    let mut step =
        Kernel::numeric_current(window.kind, window.parameters, evaluation_time, account);
    let mut units = 0;
    let mut distinct = 0;
    let arithmetic = Row::new(control, account);
    let outcome = (|| -> Result<(Output, u64), ExecutionError> {
        // A fresh stored interval supplies its own membership pass. A computed
        // interval may have a second lane available only through window_row.
        let ranked = matches!(
            window.kind,
            NumericRangeFunction::Quantile | NumericRangeFunction::Mad
        );
        let consume_forward = matches!(input, Input::Stored { disjoint } if disjoint || ranked)
            && reader.scanned_to().is_none_or(|last| last < range.start_ms);
        let mut member = |sample: SampleRef<'_>| -> Result<(), ExecutionError> {
            if !sample.value.is_stale() {
                add_units(
                    &mut units,
                    crate::base::statistics::numeric_input_weight(sample.value, headers_only),
                    account,
                );
                work.max_windows = work.max_windows.max(1);
                work.folds = work.folds.saturating_add(1);
            }
            Ok(step.receive_with(
                &sample,
                crate::histogram::work::HistogramWork::streaming(&arithmetic),
            )?)
        };
        let mut failure = None;
        while reader.scanned_to().is_none_or(|last| last < range.end_ms) {
            let Some(point) = reader.next_until(range.end_ms, row)? else {
                break;
            };
            let sample = first_window_view(point.sample, grid);
            if !sample.value.is_stale() {
                add_units(
                    &mut distinct,
                    crate::base::statistics::numeric_input_weight(sample.value, headers_only),
                    account,
                );
            }
            if consume_forward {
                let time = sample.time_ms;
                if time >= range.start_ms && failure.is_none() {
                    failure = member(sample).err();
                }
                // Ranks still need the live interval for narrower passes.
                if !ranked || time < range.start_ms {
                    reader.release_inclusive_row(time, row)?;
                }
            }
        }
        if let Some(error) = failure {
            return Err(error);
        }
        if !consume_forward {
            reader.window_row(range.start_ms, grid.end_ms, row, &mut |point| {
                member(first_window_view(point.sample, grid))?;
                Ok(ControlFlow::Continue(()))
            })?;
        }
        row.samples_read(distinct);
        let output = finish_window(
            &mut step,
            control,
            account,
            work,
            scratch,
            &arithmetic,
            |visit| {
                reader.window_row(range.start_ms, grid.end_ms, row, &mut |point| {
                    visit(first_window_view(point.sample, grid))?;
                    Ok(ControlFlow::Continue(()))
                })
            },
        )?;
        Ok((output, units))
    })();
    row.absorb(&arithmetic);
    outcome
}

/// A kernel can request another visit to its own window, including a pass for exact float bits.
pub(super) fn finish_window(
    step: &mut Kernel,
    control: &Control,
    account: &QueryAccounting,
    work: &mut WindowWork,
    scratch: &mut AccountedVec<u64>,
    row: &Row,
    mut replay: impl FnMut(
        &mut dyn FnMut(SampleRef<'_>) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError>,
) -> Result<Output, ExecutionError> {
    loop {
        let pass = match step.finish_pass(control, account)? {
            Pass::Backing(backing) => {
                let center = match step {
                    Kernel::Mad(step) => step.backing_center(),
                    _ => None,
                };
                let value = crate::support::temporary_float_bits::quantile_ram(
                    backing.count,
                    backing.plan,
                    row,
                    account,
                    scratch,
                    |writer| {
                        replay(&mut |sample| {
                            if let SampleValueRef::Float(value) = sample.value
                                && !sample.value.is_stale()
                            {
                                let value = center.map_or(value, |median| {
                                    crate::functions::mad::deviation(value, median)
                                });
                                writer.push_with(value.to_bits(), row)?;
                            }
                            Ok(())
                        })
                    },
                )?;
                step.backed_pass(value, account)
            }
            pass => pass,
        };
        match pass {
            Pass::Complete(result) => return Ok(result),
            Pass::Replay => replay(&mut |sample| {
                work.folds = work
                    .folds
                    .saturating_add(u64::from(!sample.value.is_stale()));
                Ok(step.receive_with(
                    &sample,
                    crate::histogram::work::HistogramWork::streaming(row),
                )?)
            })?,
            Pass::Backing(_) => unreachable!("one RAM backing pass completes each median stage"),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::eval::streaming::{Row, checked_point};
    use crate::{
        histogram::FloatHistogram,
        model::annotations::AnnotationKind,
        model::result::OwnedValue,
        model::value::{Sample, SampleValue},
        storage::{CursorNext, Interrupted, ProviderResources},
        testing::test_storage::GeneratedSeries,
    };
    use std::{cell::Cell, sync::atomic::Ordering};

    const MEDIAN: NumericWindow = NumericWindow {
        kind: NumericRangeFunction::Quantile,
        parameters: [0.5, 0.],
    };

    fn plan(window: NumericWindow, first: i64, last: i64, account: &QueryAccounting) -> Plan {
        Plan {
            selector: NodeId(0),
            argument: NodeId(0),
            root: SeriesRoot::Values,
            fold: NodeId(0),
            operator: Operator::Numeric(window),
            matrix_call: MatrixCall::Window,
            statistics_only: false,
            projection: LabelProjection::DropReserved,
            maps: AccountedVec::new(account, MemoryKind::Workspace),
            parameter_nodes: [None; 2],
            aggregate: None,
            fixed: None,
            map_grid: Grid {
                start_ms: first,
                end_ms: last,
                interval_ms: 1000,
            },
            schedule: WindowSchedule {
                step_ms: 1000,
                width: 3000,
                range_ns: 3_000_000_000,
                max_windows: 3,
            },
            first,
            last,
        }
    }

    fn linear(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(9. + index as f64 * 2.),
        }
    }

    #[test]
    fn fresh_ranked_windows_count_the_first_digit_on_delivery() {
        // 1 and 2 have different high digits. A second pass proves the
        // selected classes are singletons. Both deviations are exactly 0.5.
        for (kind, expected, passes) in [
            (NumericRangeFunction::Quantile, 1.5, 2),
            (NumericRangeFunction::Mad, 0.5, 3),
        ] {
            for page in [1, 17] {
                let account = EngineAccounting::default().query();
                let window = NumericWindow {
                    kind,
                    parameters: [0.5, 0.],
                };
                let source = GeneratedSeries::new(2, page, crate::testing::test_storage::counter);
                let mut results = Vec::new();
                plan(window, 2000, 2000, &account)
                    .scan_numeric(
                        window,
                        &source,
                        TimeBounds {
                            start_ms: 1,
                            end_ms: 2000,
                        },
                        &Control::default(),
                        &account,
                        &mut AccountedVec::new(&account, MemoryKind::Workspace),
                        &mut WindowWork::default(),
                        &mut |_, result, units, _| {
                            let Some(OwnedValue::Float(value)) = result.value else {
                                panic!("expected numeric window");
                            };
                            results.push((value, units));
                            Ok(())
                        },
                    )
                    .unwrap();
                assert_eq!(results, [(expected, 2)]);
                assert_eq!(
                    source.counters.samples_returned.load(Ordering::Relaxed),
                    2 * passes
                );
                assert_eq!(account.snapshot().statistics.samples.samples_read, 2);
                account.snapshot().assert_memory_released();
            }
        }
    }

    #[test]
    fn overlapping_numeric_windows_keep_the_first_admitted_histogram_weight() {
        fn sample(i: usize) -> Sample {
            if i == 1 {
                return Sample {
                    value: SampleValue::FloatHistogram(FloatHistogram {
                        custom_values: Some(vec![1., 2.].into()),
                        ..Default::default()
                    }),
                    ..linear(i)
                };
            }
            linear(i)
        }
        for kind in [NumericRangeFunction::Deriv, NumericRangeFunction::Quantile] {
            let account = EngineAccounting::default().query();
            let window = NumericWindow {
                kind,
                parameters: [0.5, 0.],
            };
            let source = GeneratedSeries::new(5, 1, sample);
            let mut memberships = Vec::new();
            plan(window, 2000, 5000, &account)
                .scan_numeric(
                    window,
                    &source,
                    TimeBounds {
                        start_ms: 0,
                        end_ms: 5000,
                    },
                    &Control::default(),
                    &account,
                    &mut AccountedVec::new(&account, MemoryKind::Workspace),
                    &mut WindowWork::default(),
                    &mut |_, _, units, _| {
                        memberships.push(units);
                        Ok(())
                    },
                )
                .unwrap();
            // The histogram at tick 2000 weighs twelve across all three windows that use it.
            assert_eq!(memberships, [13, 14, 14, 3]);
            assert_eq!(account.snapshot().statistics.samples.samples_read, 16);
            account.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn overlapping_numeric_windows_keep_tick_local_results_and_unique_reads() {
        fn sample(index: usize) -> Sample {
            if index < 3 {
                linear(index)
            } else {
                Sample {
                    value: SampleValue::Float(f64::from_bits(crate::model::value::STALE_NAN_BITS)),
                    ..linear(index)
                }
            }
        }
        for (kind, parameters, values, replay) in [
            (
                NumericRangeFunction::Quantile,
                [0.25, 0.],
                [10., 11.5],
                true,
            ),
            (
                NumericRangeFunction::Quantile,
                [0.75, 0.],
                [12., 12.5],
                true,
            ),
            (NumericRangeFunction::Mad, [0.; 2], [2., 1.], true),
            (NumericRangeFunction::Deriv, [0.; 2], [2., 2.], false),
            (
                NumericRangeFunction::PredictLinear,
                [15., 0.],
                [43., 45.],
                false,
            ),
            (NumericRangeFunction::Smoothing, [0.5; 2], [13., 13.], false),
        ] {
            for page in [1, 17, 1024] {
                let account = EngineAccounting::default().query();
                let window = NumericWindow { kind, parameters };
                let source = GeneratedSeries::new(4, page, sample);
                let mut work = WindowWork::default();
                let mut actual = Vec::new();
                plan(window, 3000, 4000, &account)
                    .scan_numeric(
                        window,
                        &source,
                        TimeBounds {
                            start_ms: 1,
                            end_ms: 4000,
                        },
                        &Control::default(),
                        &account,
                        &mut AccountedVec::new(&account, MemoryKind::Workspace),
                        &mut work,
                        &mut |tick, result, units, _| {
                            let Some(OwnedValue::Float(value)) = result.value else {
                                panic!("expected numeric window result");
                            };
                            assert_eq!(result.float_samples.unwrap().units(), 1);
                            assert!(result.annotations.iter().all(Option::is_none));
                            actual.push((tick, value, units));
                            Ok(())
                        },
                    )
                    .unwrap();
                assert_eq!(actual, [(3000, values[0], 3), (4000, values[1], 2)]);
                assert_eq!(source.counters.opened.load(Ordering::Relaxed), 1);
                assert_eq!(source.counters.active.load(Ordering::Relaxed), 0);
                if !replay {
                    // Forward points are delivered exactly once regardless of the provider page size.
                    assert_eq!(source.counters.samples_returned.load(Ordering::Relaxed), 10);
                    assert_eq!(work.folds, 5);
                    assert_eq!(work.max_windows, 1);
                }
                let snapshot = account.snapshot();
                assert_eq!(snapshot.statistics.samples.samples_read, 3);
                assert_eq!(account.current_samples(), 0);
                snapshot.assert_memory_released();
            }
        }
    }

    #[test]
    fn exact_tick_and_historical_histograms_keep_mixed_effects_and_distinct_weights() {
        fn mixed(index: usize) -> Sample {
            if index == 1 {
                Sample {
                    value: SampleValue::FloatHistogram(FloatHistogram {
                        custom_values: Some(vec![1., 2., 3., 4.].into()),
                        ..FloatHistogram::default()
                    }),
                    ..linear(index)
                }
            } else {
                linear(index)
            }
        }
        for (kind, values) in [
            (NumericRangeFunction::Mad, [Some(0.), Some(2.)]),
            (NumericRangeFunction::Deriv, [None, Some(2.)]),
        ] {
            let account = EngineAccounting::default().query();
            let window = NumericWindow {
                kind,
                parameters: [0.; 2],
            };
            let source = GeneratedSeries::new(3, 1, mixed);
            let mut actual = Vec::new();
            plan(window, 2000, 3000, &account)
                .scan_numeric(
                    window,
                    &source,
                    TimeBounds {
                        start_ms: 1,
                        end_ms: 3000,
                    },
                    &Control::default(),
                    &account,
                    &mut AccountedVec::new(&account, MemoryKind::Workspace),
                    &mut WindowWork::default(),
                    &mut |tick, result, units, _| {
                        let value = result.value.map(|value| match value {
                            OwnedValue::Float(value) => value,
                            _ => panic!("expected numeric window result"),
                        });
                        assert_eq!(
                            result.annotations.into_iter().flatten().collect::<Vec<_>>(),
                            [AnnotationKind::HistogramIgnoredInMixedRange]
                        );
                        actual.push((tick, value, units));
                        Ok(())
                    },
                )
                .unwrap();
            // Both windows retain the histogram as it entered at 2000, including its custom bounds.
            assert_eq!(actual, [(2000, values[0], 14), (3000, values[1], 15)]);
            assert_eq!(account.snapshot().statistics.samples.samples_read, 15);
            account.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn smoothing_observes_a_source_error_only_when_the_window_needs_another_read() {
        fn third_is_stale(index: usize) -> Sample {
            let mut sample = linear(index);
            if index == 2 {
                sample.value =
                    SampleValue::Float(f64::from_bits(crate::model::value::STALE_NAN_BITS));
            }
            sample
        }
        let window = NumericWindow {
            kind: NumericRangeFunction::Smoothing,
            parameters: [-0., 0.5],
        };
        for (first, last, source_sample, parameter_error) in [
            (3000, 3000, linear as fn(usize) -> Sample, true),
            (3001, 3001, linear, false),
            (3000, 4000, third_is_stale, true),
            (3001, 4001, third_is_stale, false),
        ] {
            let account = EngineAccounting::default().query();
            let mut source = GeneratedSeries::new(3, 1, source_sample);
            // The point contract faults at the first call that needs the failing point, so the
            // injected position names an existing point and never precedes parameter validation.
            source.fail_position = if parameter_error { None } else { Some(2) };
            let result = plan(window, first, last, &account).scan_numeric(
                window,
                &source,
                TimeBounds {
                    start_ms: 1,
                    end_ms: last,
                },
                &Control::default(),
                &account,
                &mut AccountedVec::new(&account, MemoryKind::Workspace),
                &mut WindowWork::default(),
                &mut |_, _, _, _| panic!("the unfinished window emitted"),
            );
            if parameter_error {
                assert!(
                    matches!(&result, Err(ExecutionError::Evaluation(EvaluationError::Runtime(message)))
                    if message.starts_with(b"invalid smoothing factor"))
                );
            } else {
                assert!(
                    matches!(&result, Err(ExecutionError::Evaluation(EvaluationError::Storage(
                    StorageError::Provider(message)
                ))) if &message[..] == b"injected page failure")
                );
            }
            drop(result);
            assert_eq!(source.counters.active.load(Ordering::Relaxed), 0);
            assert_eq!(account.current_samples(), 0);
            account.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn a_partial_rank_replay_closes_the_failed_source() {
        struct InterruptedRank<'a> {
            cancelled: bool,
            replayed: &'a Cell<usize>,
            replay_at: i64,
        }
        impl SeriesSource for InterruptedRank<'_> {
            type Owner = crate::storage::TrackResources;
            fn resources(&self) -> ProviderResources {
                ProviderResources {
                    held_bytes: 32,
                    shared_cache_bytes: 4096,
                }
            }
            fn next_point(
                &mut self,
                bounds: TimeBounds,
                _row: &mut Row,
            ) -> Result<CursorNext<'_>, ExecutionError> {
                if bounds.start_ms > bounds.end_ms {
                    return Ok(CursorNext::BeforeNext);
                }
                checked_point(
                    SampleRef {
                        time_ms: bounds.start_ms,
                        start_time_ms: 0,
                        value: SampleValueRef::Float(bounds.start_ms as f64),
                    },
                    0,
                )
                .map(CursorNext::Point)
            }
            fn release(&mut self, _: i64, _: &mut Row) -> Result<(), ExecutionError> {
                Ok(())
            }
            fn window(&mut self, first_ms: i64, _: &mut Row) -> Result<(), ExecutionError> {
                self.replay_at = first_ms;
                Ok(())
            }
            fn window_next(
                &mut self,
                until_ms: i64,
                row: &mut Row,
            ) -> Result<CursorNext<'_>, ExecutionError> {
                if self.replayed.get() != 0 {
                    if self.cancelled {
                        row.control.cancellation.cancel();
                        row.control.check()?;
                    }
                    return Err(StorageError::Invalid("retained promise expired").into());
                }
                self.replayed.set(1);
                if self.replay_at > until_ms {
                    return Ok(CursorNext::End);
                }
                checked_point(
                    SampleRef {
                        time_ms: self.replay_at,
                        start_time_ms: 0,
                        value: SampleValueRef::Float(self.replay_at as f64),
                    },
                    0,
                )
                .map(CursorNext::Point)
            }
        }
        for cancelled in [false, true] {
            let account = EngineAccounting::default().query();
            let control = Control::default();
            let replayed = Cell::new(0);
            let bounds = TimeBounds {
                start_ms: 1,
                end_ms: 13,
            };
            let mut reader = SeriesReader::new(
                InterruptedRank {
                    cancelled,
                    replayed: &replayed,
                    replay_at: 0,
                },
                bounds,
                &account,
            )
            .unwrap();
            let mut row = Row::new(&control, &account);
            let result = ranked_window(
                false,
                Input::Stored { disjoint: true },
                MEDIAN,
                &mut reader,
                Grid {
                    start_ms: bounds.end_ms,
                    end_ms: bounds.end_ms,
                    interval_ms: 1,
                },
                bounds.end_ms,
                bounds,
                &mut row,
                &control,
                &account,
                &mut WindowWork::default(),
                &mut AccountedVec::new(&account, MemoryKind::Workspace),
            );
            let expected = if cancelled {
                EvaluationError::Interrupted(Interrupted::Cancelled)
            } else {
                EvaluationError::Storage(StorageError::Invalid("retained promise expired"))
            };
            assert!(matches!(result, Err(ExecutionError::Evaluation(e)) if e == expected));
            assert_eq!(replayed.get(), 1);
            assert!(matches!(
                reader.replay(bounds, &Control::default(), &account, |_, _| Ok(())),
                Err(ExecutionError::Evaluation(EvaluationError::Storage(
                    StorageError::Invalid("stream closed after failure")
                )))
            ));
            account.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn an_exceptional_window_uses_active_window_ram_and_closes_its_only_cursor() {
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let bounds = TimeBounds {
            start_ms: 1,
            end_ms: 13,
        };
        let input = GeneratedSeries::new(13, 3, |i| {
            let t = i as i64 + 1;
            let v = if t % 2 == 0 {
                t as f64
            } else {
                f64::from_bits(0x7ff8_0000_000f_c000 + t as u64)
            };
            Sample {
                time_ms: t,
                start_time_ms: 0,
                value: SampleValue::Float(v),
            }
        });
        let mut reader =
            crate::eval::streaming::open_cursor(&input, bounds, &control, &account).unwrap();
        let mut row = Row::new(&control, &account);
        let result = ranked_window(
            false,
            Input::Stored { disjoint: true },
            MEDIAN,
            &mut reader,
            Grid {
                start_ms: bounds.end_ms,
                end_ms: bounds.end_ms,
                interval_ms: 1,
            },
            bounds.end_ms,
            bounds,
            &mut row,
            &control,
            &account,
            &mut WindowWork::default(),
            &mut AccountedVec::new(&account, MemoryKind::Workspace),
        );
        let (output, units) = result.unwrap();
        assert_eq!(units, 13);
        let Some(OwnedValue::Float(value)) = output.value else {
            panic!("float quantile result")
        };
        assert!(value.is_nan());
        drop(reader);
        assert_eq!(input.counters.opened.load(Ordering::Relaxed), 1);
        assert_eq!(input.counters.active.load(Ordering::Relaxed), 0);
        let snapshot = account.snapshot();
        assert_eq!(snapshot.temporary_storage.stores.peak, 0);
        assert_eq!(snapshot.temporary_storage.extent.peak, 0);
        assert!(
            snapshot.memory[MemoryKind::Workspace as usize].peak >= 13 * 8,
            "the active-window bit scratch is accounted"
        );
        snapshot.assert_memory_released();
    }

    #[test]
    fn mad_sorts_an_ambiguous_median_in_accounted_window_ram() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let control = Control::default();
        let bounds = TimeBounds {
            start_ms: 1,
            end_ms: 13,
        };
        let input = GeneratedSeries::new(13, 3, |i| Sample {
            time_ms: i as i64 + 1,
            start_time_ms: 0,
            value: SampleValue::Float(match i {
                0..=5 => -1.0,
                6 => -0.0,
                7 => 0.0,
                _ => 1.0,
            }),
        });
        let mut reader =
            crate::eval::streaming::open_cursor(&input, bounds, &control, &account).unwrap();
        let mut row = Row::new(&control, &account);
        let mut scratch = AccountedVec::new(&account, MemoryKind::Workspace);
        let (output, units) = ranked_window(
            false,
            Input::Stored { disjoint: true },
            NumericWindow {
                kind: NumericRangeFunction::Mad,
                parameters: [0.0; 2],
            },
            &mut reader,
            Grid {
                start_ms: bounds.end_ms,
                end_ms: bounds.end_ms,
                interval_ms: 1,
            },
            bounds.end_ms,
            bounds,
            &mut row,
            &control,
            &account,
            &mut WindowWork::default(),
            &mut scratch,
        )
        .unwrap();
        // Either signed zero at the center gives two zero deviations and eleven ones.
        let Some(OwnedValue::Float(value)) = &output.value else {
            panic!("expected a float MAD");
        };
        assert_eq!(value.to_bits(), 1.0_f64.to_bits());
        assert_eq!(units, 13);
        assert_eq!(scratch.len(), 13);
        drop((output, reader, row));
        let snapshot = account.snapshot();
        assert_eq!(
            snapshot.memory[MemoryKind::Workspace as usize].current,
            13 * size_of::<u64>() as u64
        );
        assert_eq!(snapshot.temporary_storage, Default::default());
        drop(scratch);
        account.snapshot().assert_memory_released();
        drop(account);
        engine.snapshot().assert_memory_released();
    }

    #[test]
    fn exceptional_mad_preserves_exact_nan_without_provider_backing() {
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let bounds = TimeBounds {
            start_ms: 1,
            end_ms: 13,
        };
        let input = GeneratedSeries::new(13, 3, |i| {
            let value = if i < 6 { i as f64 } else { f64::INFINITY };
            Sample {
                time_ms: i as i64 + 1,
                start_time_ms: 0,
                value: SampleValue::Float(value),
            }
        });
        let mut reader =
            crate::eval::streaming::open_cursor(&input, bounds, &control, &account).unwrap();
        let mut row = Row::new(&control, &account);
        let result = ranked_window(
            false,
            Input::Stored { disjoint: true },
            NumericWindow {
                kind: NumericRangeFunction::Mad,
                parameters: [0.0; 2],
            },
            &mut reader,
            Grid {
                start_ms: bounds.end_ms,
                end_ms: bounds.end_ms,
                interval_ms: 1,
            },
            bounds.end_ms,
            bounds,
            &mut row,
            &control,
            &account,
            &mut WindowWork::default(),
            &mut AccountedVec::new(&account, MemoryKind::Workspace),
        );
        let (output, units) = result.unwrap();
        assert_eq!(units, 13);
        let Some(OwnedValue::Float(value)) = output.value else {
            panic!("float MAD result")
        };
        assert!(value.is_nan());
        drop(reader);
        assert_eq!(input.counters.active.load(Ordering::Relaxed), 0);
        let snapshot = account.snapshot();
        assert_eq!(snapshot.temporary_storage.stores.peak, 0);
        assert_eq!(snapshot.temporary_storage.extent.peak, 0);
        snapshot.assert_memory_released();
    }
}
