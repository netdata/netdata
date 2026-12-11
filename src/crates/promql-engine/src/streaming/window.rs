// SPDX-License-Identifier: GPL-3.0-or-later
//! Rebuild one range window from its retained vector on every evaluation tick.
use super::*;
use crate::{
    range_reduce::NumericalFold,
    range_step::{Kernel, Output, Pass},
    result::OwnedValue,
    statistics::{add_units, weight},
    streaming::{Row, SeriesReader, SeriesSource},
};

impl MovingScan {
    #[allow(clippy::too_many_arguments)]
    pub(super) fn advance_tick<S: SeriesSource>(
        &self,
        reader: &mut SeriesReader<S>,
        tick: i64,
        decoder: &mut Option<crate::histogram_stats::StatisticsDecoder>,
        row: &mut Row,
    ) -> Result<(), ExecutionError> {
        self.advance_forward(reader, tick, row, |sample, lower, grid, row| {
            let projected = decoder
                .as_mut()
                .map(|decoder| {
                    decoder.next_with(
                        sample.value,
                        crate::histogram_work::HistogramWork::streaming(row),
                    )
                })
                .transpose()?;
            let sample = projected.as_ref().map_or(sample, |(value, _)| SampleRef {
                value: value.as_ref(),
                ..sample
            });
            let sample = numeric::first_window_view(sample, grid);
            if sample.time_ms > lower && !sample.value.is_stale() {
                row.samples_read(weight(sample.value));
            }
            Ok(())
        })
    }

    fn advance_forward<S: SeriesSource>(
        &self,
        reader: &mut SeriesReader<S>,
        tick: i64,
        row: &mut Row,
        mut member: impl FnMut(SampleRef<'_>, i64, Grid, &Row) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        // Matrix priming can tighten the opening bounds; never retain the caller's stale pair.
        let bounds = reader.bounds();
        let through = tick.min(bounds.end_ms);
        if through < bounds.start_ms {
            return Ok(());
        }
        let lower = tick - self.schedule.width;
        let grid = Grid {
            start_ms: self.ticks.start_ms,
            end_ms: tick,
            interval_ms: self.schedule.step_ms,
        };
        while reader.scanned_to() != Some(through) {
            let Some(result) = reader.map_next_until(through, row, |point, row| {
                member(point.sample, lower, grid, row)
            })? else {
                break;
            };
            result?;
        }
        Ok(())
    }

    pub(super) fn advance_disjoint_fold<S: SeriesSource>(
        &self,
        kind: FoldKind,
        reader: &mut SeriesReader<S>,
        tick: i64,
        row: &mut Row,
        work: &mut WindowWork,
    ) -> Result<Option<(Output, u64, Option<i64>)>, ExecutionError> {
        let lower = tick - self.schedule.width;
        if reader.scanned_to().is_some_and(|through| through > lower) {
            // A prime or earlier scan already consumed some members of this window.
            self.advance_tick(reader, tick, &mut None, row)?;
            return Ok(None);
        }
        let mut numerical = NumericalFold::new(kind).expect("numerical forward fold");
        let mut floats_only = true;
        let mut units = 0;
        self.advance_forward(reader, tick, row, |sample, lower, grid, row| {
            if sample.time_ms > lower {
                match sample.value {
                    SampleValueRef::Float(value) => {
                        if value.to_bits() != crate::value::STALE_NAN_BITS {
                            row.samples_read(1);
                            if floats_only {
                                numerical.add(value);
                                units += 1;
                            }
                        }
                    }
                    _ => {
                        let value = numeric::first_window_view(sample, grid).value;
                        if !value.is_stale() {
                            row.samples_read(weight(value));
                            floats_only = false;
                        }
                    }
                }
            }
            Ok(())
        })?;
        if !floats_only {
            return Ok(None);
        }
        // The vector contract gives replay identical bits. The forward scan has every member
        // on this disjoint grid. Check cancellation before carrying the completed result out.
        row.control.check()?;
        let result = if units == 0 {
            Output::default()
        } else {
            let value = OwnedValue::Float(numerical.finish(kind));
            Output {
                float_samples: crate::statistics::hold_float(row.account, value.as_ref()),
                value: Some(value),
                nonempty: true,
                ..Output::default()
            }
        };
        work.max_windows = work.max_windows.max(1);
        work.folds = work.folds.saturating_add(units);
        Ok(Some((result, units, None)))
    }

    pub(super) fn evaluate_tick<S: SeriesSource>(
        &self,
        operator: WindowOperator,
        reader: &mut SeriesReader<S>,
        tick: i64,
        range_clock: Option<(i64, i64)>,
        released: Option<i64>,
        row: &mut Row,
        control: &Control,
        account: &QueryAccounting,
        work: &mut WindowWork,
    ) -> Result<(Output, u64, Option<i64>), ExecutionError> {
        let anchored = matches!(operator, WindowOperator::Transitions { anchored: true, .. });
        let lower = tick - self.schedule.width;
        let start_timestamps = match operator {
            WindowOperator::Rolling(RollingOperator::Extrapolated {
                start_timestamps, ..
            })
            | WindowOperator::Instant {
                start_timestamps, ..
            }
            | WindowOperator::Transitions {
                start_timestamps, ..
            } => start_timestamps,
            _ => false,
        };
        let window = match operator {
            WindowOperator::Rolling(RollingOperator::Extended { smoothed, .. }) => {
                self.schedule.extended_window(tick, smoothed)
            }
            _ => self.schedule.rate_window(tick, start_timestamps),
        };
        let input = range_clock.map_or_else(
            || window.into(),
            |(request, offset)| crate::range_float::RateInput::for_offset(window, request, offset),
        );
        let start = (lower + 1).max(reader.keep_from().expect("retained vector lower bound"));
        let replay_start = if self.statistics_only {
            start.min(reader.keep_from().expect("retained vector lower bound"))
        } else {
            start
        };
        let mut release_from = if self.statistics_only {
            released.and_then(|released| reader.keep_from().filter(|first| *first <= released))
        } else {
            None
        };
        let grid = Grid {
            start_ms: self.ticks.start_ms,
            end_ms: tick,
            interval_ms: self.schedule.step_ms,
        };
        let mut units = 0;
        let mut measure = true;
        let arithmetic = Row::new(control, account);
        let mut visit = |consume: &mut dyn FnMut(
            u64,
            SampleRef<'_>,
            bool,
        ) -> Result<(), ExecutionError>|
         -> Result<(), ExecutionError> {
            let mut decoder = self
                .statistics_only
                .then(crate::histogram_stats::StatisticsDecoder::default);
            let mut index = 0;
            reader.window_row(replay_start, tick, row, &mut |point| {
                let sample = point.sample;
                if self.statistics_only
                    && !sample.value.is_stale()
                    && !matches!(sample.value, SampleValueRef::Float(_))
                    && released.is_some_and(|released| sample.time_ms <= released)
                {
                    release_from = Some(sample.time_ms);
                }
                let projected = decoder
                    .as_mut()
                    .map(|decoder| {
                        decoder.next_with(
                            sample.value,
                            crate::histogram_work::HistogramWork::streaming(&arithmetic),
                        )
                    })
                    .transpose()?;
                // A retained predecessor primes hint inference but is not a window member.
                if sample.time_ms < start {
                    return Ok(ControlFlow::Continue(()));
                }
                let sample = projected.as_ref().map_or(sample, |(value, _)| SampleRef {
                    value: value.as_ref(),
                    ..sample
                });
                let sample = numeric::first_window_view(sample, grid);
                if sample.value.is_stale() {
                    return Ok(ControlFlow::Continue(()));
                }
                let widened = sample.time_ms > lower;
                let member = if anchored {
                    sample.time_ms > input.range_start_ms
                } else {
                    widened
                };
                if widened && measure {
                    add_units(&mut units, weight(sample.value), account);
                }
                consume(index, sample, member)?;
                index += u64::from(member);
                Ok(ControlFlow::Continue(()))
            })?;
            measure = false;
            Ok(())
        };

        enum Reducer {
            Kernel(Kernel),
            Extended(crate::range_extended::ForwardRange),
            Smooth(crate::range_extended::ForwardSmooth),
        }
        let reducer = match operator {
            WindowOperator::Rolling(RollingOperator::Extended { kind, smoothed }) => {
                Reducer::Extended(crate::range_extended::ForwardRange::new(
                    input,
                    kind,
                    smoothed,
                    account,
                ))
            }
            WindowOperator::SmoothedSelector => {
                let center = tick - self.schedule.width / 2;
                Reducer::Smooth(crate::range_extended::ForwardSmooth::new(
                    crate::range_extended::smooth_input(center, self.schedule.range_ns, None),
                    account,
                ))
            }
            _ => {
                let function = match operator {
                    WindowOperator::Rolling(RollingOperator::Numeric(kind))
                    | WindowOperator::Select(kind)
                    | WindowOperator::Transitions { kind, .. } => RangeFunction::Fold(kind),
                    WindowOperator::Rolling(RollingOperator::Extrapolated { kind, .. }) => {
                        RangeFunction::Rate(RateFunction::Extrapolated(kind))
                    }
                    WindowOperator::Instant { counter, .. } => {
                        RangeFunction::Rate(RateFunction::Instant { counter })
                    }
                    WindowOperator::Count => RangeFunction::Fold(FoldKind::Count),
                    WindowOperator::Present => RangeFunction::Fold(FoldKind::Present),
                    WindowOperator::Last => RangeFunction::Fold(FoldKind::Last),
                    WindowOperator::Rolling(RollingOperator::Extended { .. })
                    | WindowOperator::SmoothedSelector => unreachable!(),
                };
                Reducer::Kernel(Kernel::new(function, [0.0; 2], tick, input, account))
            }
        };
        work.max_windows = work.max_windows.max(1);
        let outcome = (|| -> Result<Output, ExecutionError> {
            let result = match reducer {
                Reducer::Extended(mut rate) => {
                    visit(&mut |_, sample, member| {
                        debug_assert!(member);
                        work.folds = work.folds.saturating_add(1);
                        rate.receive(sample);
                        Ok(())
                    })?;
                    rate.finish_with(&arithmetic, |consume| {
                        visit(&mut |index, sample, member| {
                            debug_assert!(member);
                            work.folds = work.folds.saturating_add(1);
                            Ok(consume(index, sample)?)
                        })
                    })?
                    .into()
                }
                Reducer::Smooth(mut smooth) => {
                    visit(&mut |_, sample, member| {
                        debug_assert!(member);
                        work.folds = work.folds.saturating_add(1);
                        smooth.receive(sample);
                        Ok(())
                    })?;
                    smooth
                        .finish_with(&arithmetic, |consume| {
                            visit(&mut |index, sample, member| {
                                debug_assert!(member);
                                work.folds = work.folds.saturating_add(1);
                                Ok(consume(index, sample)?)
                            })
                        })?
                        .into()
                }
                Reducer::Kernel(mut kernel) => loop {
                    visit(&mut |_, sample, member| {
                        if member {
                            work.folds = work.folds.saturating_add(1);
                            kernel.receive_with(
                                sample,
                                crate::histogram_work::HistogramWork::streaming(&arithmetic),
                            )?;
                        } else if let Kernel::Fold(step) = &mut kernel {
                            step.replace_transition_anchor_with(
                                sample,
                                crate::histogram_work::HistogramWork::streaming(&arithmetic),
                            )?;
                        }
                        Ok(())
                    })?;
                    match kernel.finish_pass(control, account)? {
                        Pass::Complete(result) => break result,
                        Pass::Replay => {}
                        Pass::Backing(_) => {
                            unreachable!("ordinary range folds and rates need no backing store")
                        }
                    }
                },
            };
            Ok(result)
        })();
        row.absorb(&arithmetic);
        let result = outcome?;
        Ok((result, units, release_from))
    }
}
