// SPDX-License-Identifier: GPL-3.0-or-later
use super::*;
use crate::{
    matrix_reader::window_value,
    range_step::{Kernel, Output, Pass},
    statistics::{add_units, weight},
    streaming::{Point, Row, SeriesReader, SeriesSource, Vector},
};

#[derive(Clone, Copy, PartialEq)]
pub(super) struct NumericWindow {
    pub(super) kind: NumericRangeFunction,
    pub(super) parameters: [f64; 2],
}

fn at_time(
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
        query: &impl QueryProvider,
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
            let reader = crate::streaming::open_cursor(series, bounds, control, account)?;
            return self.reduce_windows(
                window,
                reader,
                bounds,
                control,
                account,
                range_operands,
                work,
                emit,
                query,
            );
        }
        let reader = crate::streaming::open_cursor(series, bounds, control, account)?;
        self.rank_windows(
            window,
            reader,
            query,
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
        query: &impl QueryProvider,
    ) -> Result<(), ExecutionError> {
        self.rank_windows(
            window,
            reader,
            query,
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
        query: &impl QueryProvider,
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
                    window,
                    &mut reader,
                    query,
                    grid,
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

struct NumericMember<'a, S: SeriesSource> {
    ordinal: usize,
    name: &'a [u8],
    first_label: Option<&'a [u8]>,
    rewritten: std::cell::OnceCell<crate::result::OwnedLabels>,
    views: Option<AccountedVec<crate::storage::LabelRef<'a>>>,
    reader: SeriesReader<S>,
}

impl Plan {
    #[allow(clippy::too_many_arguments)]
    pub(super) fn run_numeric_members<Q: QueryProvider, O: OutputSink>(
        &self,
        window: NumericWindow,
        catalog: &Catalog<'_, Q>,
        bounds: TimeBounds,
        series_labels: SeriesLabels<'_>,
        missing: &mut Option<Absence>,
        range_operands: &mut RangeOperands,
        run: &mut FoldRun<'_>,
        sink: &mut O,
    ) -> Result<(), ExecutionError> {
        let (control, account) = (run.control, run.account);
        catalog.with_roster(self.selector, |roster| {
            let workspace = AllocationContext::new(account, MemoryKind::Workspace);
            let mut members = AccountedVec::new_in(Some(&workspace));
            if bounds.start_ms <= bounds.end_ms.min(self.last) {
                for (ordinal, row) in roster.iter().enumerate() {
                    control.check()?;
                    let series = &row.value;
                    let (name, views) = match series_labels {
                        SeriesLabels::Projected(projection) if missing.is_none() => {
                            let (name, labels) =
                                projected_labels(series, projection, control, account)?;
                            (name, Some(labels))
                        }
                        _ => (
                            maps::series_label(series, b"__name__", control, account)?
                                .unwrap_or_default(),
                            None,
                        ),
                    };
                    let reader = crate::streaming::open_cursor(series, bounds, control, account)?;
                    members.push(NumericMember {
                        ordinal,
                        name,
                        first_label: (series.label_count() != 0).then(|| series.label(0).name),
                        rewritten: std::cell::OnceCell::new(),
                        views,
                        reader,
                    });
                }
            }
            let mut tick = self.first;
            let mut row = Row::new(control, account);
            loop {
                row.begin()?;
                let tick_result: Result<(), ExecutionError> = (|| {
                    let at = at_time(window, tick, range_operands, control, account)?;
                    let quantile = at.parameters[0];
                    let range = TimeBounds {
                        start_ms: (tick - self.schedule.width + 1).max(bounds.start_ms),
                        end_ms: tick.min(bounds.end_ms),
                    };
                    for member in &mut *members {
                        if range.start_ms > range.end_ms {
                            continue;
                        }
                        let grid = Grid {
                            start_ms: self.first,
                            end_ms: tick,
                            interval_ms: self.schedule.step_ms,
                        };
                        let (mut result, units) = ranked_window(
                            at,
                            &mut member.reader,
                            catalog.query(),
                            grid,
                            range,
                            &mut row,
                            control,
                            account,
                            &mut run.work,
                            &mut run.rank_bits,
                        )?;
                        run.annotations(&result, Some(quantile), member.name)?;
                        if result.nonempty {
                            let series = &roster[member.ordinal].value;
                            let produced = run.value(
                                member.ordinal,
                                tick,
                                result.value.as_ref().map(|value| value.as_ref()),
                                units,
                                member.name,
                                member.first_label,
                                |vector| series_labels.metric_at(series, vector, control, account),
                            )?;
                            if let Some(value) = produced {
                                if let Some(absence) = missing.as_mut() {
                                    absence.present(tick, control, account)?;
                                } else {
                                    let _sample = result.float_samples.take().or_else(|| {
                                        crate::statistics::hold_float(account, value.as_ref())
                                    });
                                    let owned_views;
                                    let labels = if let Some(views) = &member.views {
                                        views
                                    } else {
                                        owned_views = series_labels.views(
                                            series,
                                            &member.rewritten,
                                            control,
                                            account,
                                        )?;
                                        &owned_views
                                    };
                                    scheduled_output::emit_point(
                                        sink,
                                        member.ordinal,
                                        labels,
                                        SampleRef {
                                            time_ms: tick,
                                            start_time_ms: 0,
                                            value: value.as_ref(),
                                        },
                                        control,
                                        account,
                                    )?;
                                    account.output(1);
                                }
                            }
                        }
                        let next = tick.checked_add(self.schedule.step_ms);
                        if let Some(scanned) = member.reader.scanned_to() {
                            let through = next
                                .map_or(scanned, |next| (next - self.schedule.width).min(scanned));
                            if member
                                .reader
                                .keep_from()
                                .is_some_and(|first| first <= through)
                            {
                                member.reader.release(through.saturating_add(1), &mut row)?;
                            }
                        }
                    }
                    if let Some(absence) = missing.as_mut() {
                        absence.publish_tick(tick, run.compiled, false, sink, control, account)?;
                    }
                    Ok(())
                })();
                for member in &mut *members {
                    member.reader.sync_resources();
                }
                row.end();
                tick_result?;
                let Some(next) = tick
                    .checked_add(self.schedule.step_ms)
                    .filter(|next| *next <= self.last)
                else {
                    break;
                };
                tick = next;
            }
            Ok(())
        })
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
    let first_tick = crate::range_rolling::first_window_tick(
        sample.time_ms,
        grid.start_ms,
        grid.end_ms,
        grid.interval_ms,
    );
    at_tick(sample, first_tick)
}

#[allow(clippy::too_many_arguments)]
pub(super) fn ranked_window(
    window: NumericWindow,
    reader: &mut SeriesReader<impl SeriesSource>,
    query: &impl QueryProvider,
    grid: Grid,
    range: TimeBounds,
    row: &mut Row,
    control: &Control,
    account: &QueryAccounting,
    work: &mut WindowWork,
    scratch: &mut AccountedVec<u64>,
) -> Result<(Output, u64), ExecutionError> {
    let tick = grid.end_ms;
    let mut step = Kernel::numeric_current(window.kind, window.parameters, tick, account);
    let mut units = 0;
    let mut distinct = 0;
    let arithmetic = Row::new(control, account);
    let outcome = (|| -> Result<(Output, u64), ExecutionError> {
        while reader.scanned_to().is_none_or(|last| last < range.end_ms) {
            let Some(point) = reader.next_until(range.end_ms, row)? else {
                break;
            };
            let sample = first_window_view(point.sample, grid);
            if !sample.value.is_stale() {
                add_units(&mut distinct, weight(sample.value), account);
            }
        }
        let mut member = |point: Point<'_>| -> Result<ControlFlow<()>, ExecutionError> {
            let sample = first_window_view(point.sample, grid);
            if !sample.value.is_stale() {
                add_units(&mut units, weight(sample.value), account);
                work.max_windows = work.max_windows.max(1);
                work.folds = work.folds.saturating_add(1);
            }
            step.receive_with(
                sample,
                crate::histogram_work::HistogramWork::streaming(&arithmetic),
            )?;
            Ok(ControlFlow::Continue(()))
        };
        reader.window(range.start_ms, row, &mut member)?;
        row.samples_read(distinct);
        let output = finish_window(
            &mut step,
            query,
            control,
            account,
            work,
            scratch,
            &arithmetic,
            |visit| {
                reader.window(range.start_ms, row, &mut |point| {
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
    _query: &impl QueryProvider,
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
                let value = crate::temporary_float_bits::quantile_ram(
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
                                let value = center
                                    .map_or(value, |median| crate::mad::deviation(value, median));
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
                Ok(step
                    .receive_with(sample, crate::histogram_work::HistogramWork::streaming(row))?)
            })?,
            Pass::Backing(_) => unreachable!("one RAM backing pass completes each median stage"),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::streaming::{Point, Row, checked_point};
    use crate::{
        annotations::AnnotationKind,
        histogram::FloatHistogram,
        result::OwnedValue,
        storage::{CursorNext, Interrupted, ProviderResources},
        test_storage::{GeneratedSeries, NoTemporary},
        value::{Sample, SampleValue},
    };
    use std::{cell::Cell, ops::ControlFlow, sync::atomic::Ordering};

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
            statistics_only: false,
            projection: LabelProjection::DropReserved,
            maps: AccountedVec::new(account, MemoryKind::Workspace),
            parameter_nodes: [None; 2],
            aggregate: None,
            fixed: None,
            outer: None,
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
                    &NoTemporary,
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
                    value: SampleValue::Float(f64::from_bits(crate::value::STALE_NAN_BITS)),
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
                        &NoTemporary,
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
                    &NoTemporary,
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
                sample.value = SampleValue::Float(f64::from_bits(crate::value::STALE_NAN_BITS));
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
                &NoTemporary,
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
                MEDIAN,
                &mut reader,
                &NoTemporary,
                Grid {
                    start_ms: bounds.end_ms,
                    end_ms: bounds.end_ms,
                    interval_ms: 1,
                },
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
        let mut reader = crate::streaming::open_cursor(&input, bounds, &control, &account).unwrap();
        let mut row = Row::new(&control, &account);
        let result = ranked_window(
            MEDIAN,
            &mut reader,
            &NoTemporary,
            Grid {
                start_ms: bounds.end_ms,
                end_ms: bounds.end_ms,
                interval_ms: 1,
            },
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
        let mut reader = crate::streaming::open_cursor(&input, bounds, &control, &account).unwrap();
        let mut row = Row::new(&control, &account);
        let result = ranked_window(
            NumericWindow {
                kind: NumericRangeFunction::Mad,
                parameters: [0.0; 2],
            },
            &mut reader,
            &NoTemporary,
            Grid {
                start_ms: bounds.end_ms,
                end_ms: bounds.end_ms,
                interval_ms: 1,
            },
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
