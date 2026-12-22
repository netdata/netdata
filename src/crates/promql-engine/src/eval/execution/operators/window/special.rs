// SPDX-License-Identifier: GPL-3.0-or-later
use super::super::{
    window::{LiveSlots, NativeSuffix},
    *,
};
use crate::{
    base::statistics::{add_units, weight},
    eval::series::{Row, SeriesReader, SeriesSource},
    functions::range::extended::{ForwardRange, ForwardSmooth, smooth_input},
    functions::range::float::RateInput,
    functions::range::rates::RateOutput,
    functions::range::step::Output,
};
use std::ops::ControlFlow;

enum Reducer {
    Rate(ForwardRange),
    Smooth(ForwardSmooth),
}

impl Reducer {
    fn new(
        scan: &MovingScan,
        operator: WindowOperator,
        tick: i64,
        range_clock: Option<(i64, i64)>,
        account: &QueryAccounting,
    ) -> Self {
        match operator {
            WindowOperator::Rolling(RollingOperator::Extended { kind, smoothed }) => {
                let window = scan.schedule.extended_window(tick, smoothed);
                let input = range_clock.map_or_else(
                    || window.into(),
                    |(request, offset)| RateInput::for_offset(window, request, offset),
                );
                Self::Rate(ForwardRange::new(input, kind, smoothed, account))
            }
            WindowOperator::SmoothedSelector => {
                let center = tick - scan.schedule.width / 2;
                let input = smooth_input(center, scan.schedule.range_ns, None);
                Self::Smooth(ForwardSmooth::new(input, account))
            }
            _ => unreachable!("special clock"),
        }
    }

    fn receive(&mut self, sample: SampleRef<'_>) {
        match self {
            Self::Rate(rate) => rate.receive(sample),
            Self::Smooth(smooth) => smooth.receive(sample),
        }
    }
}

struct Pending {
    reducer: Reducer,
    units: u64,
}

struct Seed {
    time_ms: i64,
    start_time_ms: i64,
    float: Option<f64>,
    units: u64,
}

pub(in super::super) enum MovingSpecial {
    Disjoint(window::fold::PrimedWindow),
    Overlap(Overlap),
}

impl MovingSpecial {
    pub(in super::super) fn disjoint(scan: &MovingScan) -> bool {
        scan.ticks.start_ms == scan.ticks.end_ms || scan.schedule.step_ms >= scan.schedule.width
    }

    pub(in super::super) fn new(scan: &MovingScan) -> Self {
        if Self::disjoint(scan) {
            Self::Disjoint(window::fold::PrimedWindow::new(scan.statistics_only))
        } else {
            Self::Overlap(Overlap::default())
        }
    }

    pub(in super::super) fn seed(&mut self, sample: SampleRef<'_>, scan: &MovingScan, row: &Row) {
        match self {
            Self::Disjoint(input) => input.seed(sample, scan, row),
            Self::Overlap(overlap) => overlap.seed(sample, scan),
        }
    }

    pub(in super::super) fn advance<S: SeriesSource>(
        &mut self,
        scan: &MovingScan,
        operator: WindowOperator,
        reader: &mut SeriesReader<S>,
        tick: i64,
        range_clock: Option<(i64, i64)>,
        row: &mut Row,
        work: &mut WindowWork,
    ) -> Result<(Output, u64, Option<i64>), ExecutionError> {
        let input = match self {
            Self::Overlap(overlap) => {
                return overlap.advance(scan, operator, reader, tick, range_clock, row, work);
            }
            Self::Disjoint(input) => input,
        };
        // At most one physical window can own each point, including lookback.
        // Keep only this tick's native operands and release the raw position.
        let mut reducer = Reducer::new(scan, operator, tick, range_clock, row.account);
        let mut native = crate::functions::range::extended::NativeRange::default();
        let mut neighbors = crate::functions::range::extended::SmoothNeighbors::default();
        let mut units = 0;
        input.visit(
            scan,
            reader,
            tick,
            operator.credits_reads(),
            row,
            |sample, row| {
                if sample.time_ms <= tick - scan.schedule.width || sample.value.is_stale() {
                    return Ok(());
                }
                add_units(&mut units, weight(sample.value), row.account);
                match &mut reducer {
                    Reducer::Rate(rate) => rate.capture(&mut native, sample, row),
                    Reducer::Smooth(smooth) => {
                        smooth.capture_neighbors(&mut neighbors, sample, row)?
                    }
                }
                work.folds = work.folds.saturating_add(1);
                work.max_windows = work.max_windows.max(1);
                Ok(())
            },
        )?;
        let output = match reducer {
            Reducer::Rate(rate) => rate.finish_captured(row, native)?,
            Reducer::Smooth(smooth) => smooth.finish_captured(row, neighbors)?,
        };
        Ok((output.into(), units, None))
    }
}

#[derive(Default)]
pub(in super::super) struct Overlap {
    slots: Option<LiveSlots<Option<Pending>>>,
    seed: Option<Seed>,
    native: NativeSuffix,
}

impl Overlap {
    pub(in super::super) fn seed(&mut self, sample: SampleRef<'_>, scan: &MovingScan) {
        if sample.time_ms > scan.ticks.end_ms || sample.value.is_stale() {
            return;
        }
        let sample = numeric::first_window_view(
            sample,
            Grid {
                start_ms: scan.ticks.start_ms,
                end_ms: scan.ticks.end_ms,
                interval_ms: scan.schedule.step_ms,
            },
        );
        self.seed = Some(Seed {
            time_ms: sample.time_ms,
            start_time_ms: sample.start_time_ms,
            float: match sample.value {
                SampleValueRef::Float(value) => Some(value),
                _ => None,
            },
            units: weight(sample.value),
        });
    }

    #[allow(clippy::too_many_arguments)]
    fn receive(
        &mut self,
        scan: &MovingScan,
        operator: WindowOperator,
        tick: i64,
        range_clock: Option<(i64, i64)>,
        sample: SampleRef<'_>,
        units: u64,
        row: &Row,
        work: &mut WindowWork,
    ) -> Result<(), ExecutionError> {
        let lower = tick - scan.schedule.width;
        if sample.time_ms <= lower {
            return Ok(());
        }
        self.native.receive(sample);
        let capacity = scan.live_capacity(tick);
        if self.slots.is_none() {
            self.slots = Some(LiveSlots::new(capacity, || None, row.account)?);
        }
        let live = scan.live_memberships(sample.time_ms, lower, capacity);
        let slots = self.slots.as_mut().expect("special clock slots");
        for (index, slot) in slots.live_mut(live).enumerate() {
            let time = index as i64 * scan.schedule.step_ms;
            let pending = slot.get_or_insert_with(|| Pending {
                reducer: Reducer::new(
                    scan,
                    operator,
                    tick + time,
                    range_clock.map(|(request, offset)| (request.wrapping_add(time), offset)),
                    row.account,
                ),
                units: 0,
            });
            pending.reducer.receive(sample);
            add_units(&mut pending.units, units, row.account);
        }
        work.max_windows = work.max_windows.max(live as u64);
        work.folds = work.folds.saturating_add(live as u64);
        Ok(())
    }

    pub(in super::super) fn advance<S: SeriesSource>(
        &mut self,
        scan: &MovingScan,
        operator: WindowOperator,
        reader: &mut SeriesReader<S>,
        tick: i64,
        range_clock: Option<(i64, i64)>,
        row: &mut Row,
        work: &mut WindowWork,
    ) -> Result<(Output, u64, Option<i64>), ExecutionError> {
        let mut failure = None;
        let mut prime = None;
        if let Some(seed) = self.seed.take_if(|seed| seed.time_ms <= tick) {
            // The raw native operand stays on the reader for a possible replay.
            // These float reducers use only its kind and time during classification.
            let empty = crate::histogram::FloatHistogram::default();
            let value = seed.float.map_or_else(
                || SampleValueRef::FloatHistogram(empty.as_ref()),
                SampleValueRef::Float,
            );
            let sample = SampleRef {
                time_ms: seed.time_ms,
                start_time_ms: seed.start_time_ms,
                value,
            };
            failure = self
                .receive(
                    scan,
                    operator,
                    tick,
                    range_clock,
                    sample,
                    seed.units,
                    row,
                    work,
                )
                .err();
            prime = Some(seed.time_ms);
        }
        let credit_reads = operator.credits_reads();
        scan.advance_forward(reader, tick, row, |&sample, lower, grid, row| {
            let sample = numeric::first_window_view(sample, grid);
            if sample.time_ms > lower && !sample.value.is_stale() {
                let units = weight(sample.value);
                if credit_reads {
                    row.samples_read(units);
                }
                if failure.is_none() {
                    failure = self
                        .receive(scan, operator, tick, range_clock, sample, units, row, work)
                        .err();
                }
            }
            Ok(Some(self.native.release(sample.time_ms)))
        })?;
        if let Some(prime) = prime
            && let Some(through) = reader.scanned_to()
            && prime <= through
        {
            reader.release_inclusive_row(self.native.release(prime).min(prime), row)?;
        }
        row.control.check()?;
        if let Some(error) = failure {
            return Err(error);
        }
        let Some(pending) = self.slots.as_mut().and_then(|slots| slots.settle(None)) else {
            if tick == scan.ticks.end_ms {
                self.slots = None;
            }
            return Ok((Output::default(), 0, None));
        };
        if tick == scan.ticks.end_ms {
            self.slots = None;
        }
        let grid = Grid {
            start_ms: scan.ticks.start_ms,
            end_ms: tick,
            interval_ms: scan.schedule.step_ms,
        };
        let arithmetic = Row::new(row.control, row.account);
        let lower = tick - scan.schedule.width;
        let result: Result<RateOutput, ExecutionError> = match pending.reducer {
            Reducer::Rate(rate) => rate.finish_with(&arithmetic, |consume| {
                replay(reader, lower, tick, grid, row, work, consume)
            }),
            Reducer::Smooth(smooth) => smooth.finish_with(&arithmetic, |consume| {
                replay(reader, lower, tick, grid, row, work, consume)
            }),
        };
        row.absorb(&arithmetic);
        Ok((result?.into(), pending.units, None))
    }
}

fn replay<S: SeriesSource>(
    reader: &mut SeriesReader<S>,
    lower: i64,
    tick: i64,
    grid: Grid,
    row: &mut Row,
    work: &mut WindowWork,
    consume: &mut dyn for<'a> FnMut(u64, SampleRef<'a>) -> Result<(), StorageError>,
) -> Result<(), ExecutionError> {
    let start = (lower + 1).max(reader.keep_from().expect("native special window"));
    let mut index = 0;
    reader.window_row(start, tick, row, &mut |point| {
        let sample = numeric::first_window_view(point.sample, grid);
        if !sample.value.is_stale() {
            consume(index, sample)?;
            work.folds = work.folds.saturating_add(1);
            index += 1;
        }
        Ok(ControlFlow::Continue(()))
    })
}
