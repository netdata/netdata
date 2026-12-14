// SPDX-License-Identifier: GPL-3.0-or-later
//! Feed range kernels from the forward cursor or the remaining live interval.
use super::*;
use crate::{
    accounting::AccountedBox,
    histogram_work::HistogramWork,
    range_float::{RateInput, RateKind},
    range_rates::InstantPoint,
    range_reduce::{FoldStep, NumericalFold},
    range_step::{Kernel, Output, Pass},
    statistics::{OwnedSamples, add_units, weight},
    streaming::{Row, SeriesReader, SeriesSource},
};

fn numerical_member<'a>(
    step: &'a mut FoldStep,
    work: HistogramWork<'a>,
    mut add: impl FnMut(f64) + 'a,
) -> impl FnMut(&SampleRef<'_>) -> bool + 'a {
    move |sample| {
        if let Some(value) = step.observe_live(sample, work) {
            add(value);
        }
        true
    }
}

pub(super) struct LiveSlots<T> {
    slots: AccountedVec<T>,
    head: usize,
}

impl<T> LiveSlots<T> {
    pub(super) fn new(
        capacity: usize,
        mut init: impl FnMut() -> T,
        account: &QueryAccounting,
    ) -> Result<Self, ExecutionError> {
        let context = AllocationContext::new(account, MemoryKind::Workspace);
        let mut slots = AccountedVec::try_with_capacity_in(capacity, Some(&context))
            .map_err(|_| StorageError::Invalid("cannot allocate moving window workspace"))?;
        for _ in 0..capacity {
            slots.push(init());
        }
        Ok(Self { slots, head: 0 })
    }

    pub(super) fn is_single(&self) -> bool {
        self.slots.len() == 1
    }

    pub(super) fn live_mut(&mut self, live: usize) -> impl Iterator<Item = &mut T> {
        let (before_head, after_head) = self.slots.split_at_mut(self.head);
        after_head.iter_mut().chain(before_head).take(live)
    }

    pub(super) fn at_mut(&mut self, offset: usize) -> &mut T {
        let length = self.slots.len();
        debug_assert!(offset < length);
        let index = self.head + offset;
        &mut self.slots[if index < length { index } else { index - length }]
    }

    // Every member in [start, end) expires just after end - 1. Only a
    // computed companion at the exact upper edge can start at offset one.
    pub(super) fn credit(
        &mut self,
        total: &mut u64,
        offsets: std::ops::Range<usize>,
        amount: u64,
        account: &QueryAccounting,
        field: impl Fn(&mut T) -> &mut u64,
    ) {
        debug_assert!(offsets.start <= 1 && !offsets.is_empty());
        if offsets.start == 0 {
            add_units(total, amount, account);
        } else {
            // This row excludes the companion. Its net expiry can be
            // negative. Encode the delta modulo 2^64, never the total.
            let head = field(&mut self.slots[self.head]);
            let mut next = total.wrapping_sub(*head);
            add_units(&mut next, amount, account);
            *head = total.wrapping_sub(next);
        }
        let expiry = field(self.at_mut(offsets.end - 1));
        *expiry = expiry.saturating_add(amount);
    }

    // Called after rotating out the completed slot. An overflowing total
    // loses its excess, so recover from the still-live buckets in that case.
    pub(super) fn expire(
        &self,
        total: &mut u64,
        expired: u64,
        field: impl Fn(&T) -> u64,
    ) -> u64 {
        let done = *total;
        *total = if done == u64::MAX {
            self.slots.iter().map(field).fold(0, u64::saturating_add)
        } else {
            done.wrapping_sub(expired)
        };
        done
    }

    pub(super) fn settle(&mut self, initial: T) -> T {
        let current = self.head;
        self.head = if current + 1 == self.slots.len() { 0 } else { current + 1 };
        std::mem::replace(&mut self.slots[current], initial)
    }
}

// Count tracks both points and weighted units. Presence and instant rates
// need only the units, so their count field takes no space.
pub(super) struct WindowUnits<const COUNT: usize = 0> {
    expiries: LiveSlots<(u64, [u64; COUNT])>,
    units: u64,
    count: [u64; COUNT],
}

impl<const COUNT: usize> WindowUnits<COUNT> {
    pub(super) fn new(capacity: usize, account: &QueryAccounting) -> Result<Self, ExecutionError> {
        Ok(Self {
            expiries: LiveSlots::new(capacity, || (0, [0; COUNT]), account)?,
            units: 0,
            count: [0; COUNT],
        })
    }

    pub(super) fn receive(
        &mut self, units: u64, offsets: std::ops::Range<usize>, account: &QueryAccounting,
    ) {
        self.expiries.credit(&mut self.units, offsets.clone(), units, account, |n| &mut n.0);
        if let Some(count) = self.count.first_mut() {
            self.expiries.credit(count, offsets, 1, account, |n| &mut n.1[0]);
        }
    }

    pub(super) fn settle(&mut self) -> (u64, Option<u64>) {
        let expired = self.expiries.settle((0, [0; COUNT]));
        let units = self.expiries.expire(&mut self.units, expired.0, |n| n.0);
        let count = self.count.first_mut().map(|count| {
            self.expiries.expire(count, expired.1[0], |n| n.1[0])
        });
        (units, count)
    }
}

#[derive(Default)]
pub(super) struct NativeSuffix(Option<i64>);

impl NativeSuffix {
    pub(super) fn receive(&mut self, sample: SampleRef<'_>) {
        // Every future window containing an older histogram also contains this float.
        if matches!(sample.value, SampleValueRef::Float(_)) {
            self.0 = None;
        } else {
            self.0.get_or_insert(sample.time_ms);
        }
    }

    pub(super) fn release(&self, time: i64) -> i64 {
        self.0.map_or(time, |first| first.saturating_sub(1))
    }
}

impl MovingScan {
    pub(super) fn grid(&self, tick: i64) -> Grid {
        Grid {
            start_ms: self.ticks.start_ms,
            end_ms: tick,
            interval_ms: self.schedule.step_ms,
        }
    }

    pub(super) fn live_capacity(&self, tick: i64) -> usize {
        let later = (self.ticks.end_ms - tick) / self.schedule.step_ms;
        self.schedule.max_windows
            .min(usize::try_from(later).unwrap_or(usize::MAX).saturating_add(1))
    }

    pub(super) fn live_memberships(&self, time: i64, lower: i64, capacity: usize) -> usize {
        // A point belongs to ticks T with sample <= T < sample + width.
        // After the initial fill, most points reach the last possible opening.
        let distance = time - lower;
        if capacity <= 1 || distance > (capacity - 1) as i64 * self.schedule.step_ms {
            return capacity;
        }
        ((distance - 1) / self.schedule.step_ms + 1) as usize
    }

    #[allow(clippy::too_many_arguments)]
    pub(super) fn advance_tick<S: SeriesSource>(
        &self,
        reader: &mut SeriesReader<S>,
        tick: i64,
        decoder: &mut Option<crate::histogram_stats::StatisticsDecoder>,
        row: &mut Row,
    ) -> Result<(), ExecutionError> {
        self.advance_forward(reader, tick, row, |&sample, lower, grid, row| {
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
            Ok(None)
        })
    }

    pub(super) fn advance_forward<S: SeriesSource>(
        &self,
        reader: &mut SeriesReader<S>,
        tick: i64,
        row: &mut Row,
        mut member: impl FnMut(&SampleRef<'_>, i64, Grid, &Row) -> Result<Option<i64>, ExecutionError>,
    ) -> Result<(), ExecutionError> {
        // Matrix priming can tighten the opening bounds; never retain the caller's stale pair.
        let bounds = reader.bounds();
        let through = tick.min(bounds.end_ms);
        if through < bounds.start_ms {
            return Ok(());
        }
        let lower = tick - self.schedule.width;
        let grid = self.grid(tick);
        reader.visit_until(through, row, |sample, row| member(sample, lower, grid, row))
    }

    // These consumers discard every stale marker and release each point before the
    // next read. In particular no pending histogram replay can need an earlier point.
    pub(super) fn advance_live<S: SeriesSource>(
        &self,
        reader: &mut SeriesReader<S>,
        tick: i64,
        row: &mut Row,
        member: impl FnMut(&SampleRef<'_>, i64, Grid, &Row) -> Result<Option<i64>, ExecutionError>,
    ) -> Result<(), ExecutionError> {
        #[cfg(feature = "netdata-provider")]
        row.callback.released_through.set(0);
        let result = self.advance_forward(reader, tick, row, member);
        #[cfg(feature = "netdata-provider")]
        {
            let through = row.callback.released_through.replace(-1);
            if through > 0 {
                reader.acknowledge_release(through);
            }
        }
        result
    }

    pub(super) fn advance_members<S: SeriesSource>(
        &self,
        reader: &mut SeriesReader<S>,
        tick: i64,
        row: &mut Row,
        may_replay_native: bool,
        mut consume: impl FnMut(&SampleRef<'_>, u64, i64, &Row) -> bool,
    ) -> Result<(), ExecutionError> {
        let mut release = true;
        let visit = |sample: &SampleRef<'_>, lower, grid, row: &Row| {
            if sample.time_ms > lower && !sample.value.is_stale() {
                // Borrow a float through every live slot. Only histograms need
                // a projected view at the first tick that admits this point.
                let projected;
                let (member, units) = if let SampleValueRef::Float(_) = sample.value {
                    (sample, 1)
                } else {
                    projected = numeric::first_window_view(*sample, grid);
                    (&projected, weight(projected.value))
                };
                release = consume(member, units, lower, row);
            }
            // Stale markers cannot end an earlier member's need for replay.
            Ok(release.then_some(sample.time_ms))
        };
        if may_replay_native {
            self.advance_forward(reader, tick, row, visit)?;
        } else {
            self.advance_live(reader, tick, row, visit)?;
        }
        row.control.check()?;
        Ok(())
    }

    fn disjoint_members<S: SeriesSource>(
        &self,
        reader: &mut SeriesReader<S>,
        tick: i64,
        row: &mut Row,
        work: &mut WindowWork,
        may_replay_native: bool,
        mut consume: impl FnMut(&SampleRef<'_>) -> bool,
    ) -> Result<u64, ExecutionError> {
        // Each live read belongs to exactly this window. Isolate its weight from
        // earlier reads (which may already be saturated), even on error or unwind.
        struct PriorReads<'a, 'b> {
            row: &'a mut Row<'b>,
            units: u64,
        }
        impl Drop for PriorReads<'_, '_> {
            fn drop(&mut self) {
                self.row.samples_read(self.units);
            }
        }

        let prior = PriorReads {
            units: row.samples_read.take(),
            row,
        };
        work.max_windows = work.max_windows.max(1);
        self.advance_members(
            reader,
            tick,
            prior.row,
            may_replay_native,
            |member, read, _, row| {
                let mut units = row.samples_read.get();
                add_units(&mut units, read, row.account);
                row.samples_read.set(units);
                work.folds = work.folds.saturating_add(1);
                consume(member)
            },
        )?;
        Ok(prior.row.samples_read.get())
    }

    pub(super) fn advance_disjoint_window<S: SeriesSource>(
        &self,
        operator: WindowOperator,
        reader: &mut SeriesReader<S>,
        tick: i64,
        range_clock: Option<(i64, i64)>,
        row: &mut Row,
        work: &mut WindowWork,
    ) -> Result<Option<(Output, u64, Option<i64>)>, ExecutionError> {
        let lower = tick - self.schedule.width;
        if matches!(
            operator,
            WindowOperator::Rolling(
                RollingOperator::Extrapolated {
                    kind: RateKind::Rate | RateKind::Increase,
                    ..
                } | RollingOperator::Extended { .. }
            ) | WindowOperator::SmoothedSelector
                | WindowOperator::Transitions { anchored: true, .. }
        ) {
            return Ok(None);
        }
        if reader.scanned_to().is_some_and(|through| through > lower) {
            // Some window members must still come from replay, for example after a prime.
            return Ok(None);
        }
        let function = window_function(operator);
        let may_replay_native = matches!(
            function,
            RangeFunction::Rate(RateFunction::Extrapolated(RateKind::Delta))
        );
        let window = self.schedule.rate_window(tick, source_starts(operator));
        let input = range_clock.map_or_else(
            || window.into(),
            |(request, offset)| RateInput::for_offset(window, request, offset),
        );
        let arithmetic = Row::new(row.control, row.account);
        let outcome = (|| {
            let mut kernel = Kernel::new(function, [0.0; 2], tick, input, row.account);
            let histograms = HistogramWork::streaming(&arithmetic);
            let units = if let Kernel::Fold(step) = &mut kernel
                && let Some(mut number) = step.numerical.take()
            {
                // Bind once for the scan. Native prefixes are still folded in source order
                // and their errors only become visible for a histogram-only result.
                step.consume_native();
                let units = match &mut number {
                    NumericalFold::Sum(sum) => self.disjoint_members(
                        reader, tick, row, work, false, numerical_member(step, histograms, |v| sum.add(v)),
                    ),
                    NumericalFold::Average(avg) => self.disjoint_members(
                        reader, tick, row, work, false, numerical_member(step, histograms, |v| avg.add(v)),
                    ),
                    NumericalFold::Variance(var) => self.disjoint_members(
                        reader, tick, row, work, false, numerical_member(step, histograms, |v| var.add(v)),
                    ),
                }?;
                step.numerical = Some(number);
                units
            } else {
                let mut failure = None;
                let mut seen_float = false;
                let units = self.disjoint_members(reader, tick, row, work, may_replay_native, |sample| {
                    seen_float |= matches!(sample.value, SampleValueRef::Float(_));
                    if failure.is_none() {
                        failure = kernel.receive_with(sample, histograms).err();
                    }
                    // A later float makes a native-only second pass unnecessary.
                    !may_replay_native || seen_float
                })?;
                if let Some(error) = failure {
                    return Err(error.into());
                }
                units
            };
            let grid = Grid {
                start_ms: self.ticks.start_ms,
                end_ms: tick,
                interval_ms: self.schedule.step_ms,
            };
            loop {
                match kernel.finish_pass(row.control, row.account)? {
                    Pass::Complete(result) => return Ok(Some((result, units, None))),
                    Pass::Replay => {}
                    Pass::Backing(_) => {
                        unreachable!("ordinary range kernels need no backing store")
                    }
                }
                let start = reader.keep_from().expect("native window prefix");
                reader.window_row(start, tick, row, &mut |point| {
                    let sample = numeric::first_window_view(point.sample, grid);
                    kernel.receive_with(
                        &sample,
                        crate::histogram_work::HistogramWork::streaming(&arithmetic),
                    )?;
                    work.folds = work.folds.saturating_add(1);
                    Ok(ControlFlow::Continue(()))
                })?;
            }
        })();
        row.absorb(&arithmetic);
        outcome
    }

    pub(super) fn advance_instant_tail<S: SeriesSource>(
        &self,
        state: &mut Option<AccountedBox<InstantTail>>,
        operator: WindowOperator,
        reader: &mut SeriesReader<S>,
        tick: i64,
        row: &mut Row,
        work: &mut WindowWork,
    ) -> Result<(Output, u64, Option<i64>), ExecutionError> {
        let WindowOperator::Instant { counter, start_timestamps } = operator else {
            unreachable!("moving instant rate");
        };
        let arithmetic = Row::new(row.control, row.account);
        let mut failure = None;
        let scan = self.advance_live(reader, tick, row, |&sample, lower, grid, row| {
            let sample = numeric::first_window_view(sample, grid);
            if sample.time_ms > lower && !sample.value.is_stale() {
                row.samples_read(weight(sample.value));
                if failure.is_none() {
                    failure = InstantTail::receive(
                        state, self, tick, sample, start_timestamps, &arithmetic, work,
                    ).err();
                }
            }
            Ok(Some(sample.time_ms))
        });
        row.absorb(&arithmetic);
        scan?;
        row.control.check()?;
        if let Some(error) = failure {
            return Err(error);
        }
        InstantTail::settle(state, self, tick, counter, row)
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
        let start_timestamps = source_starts(operator);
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
            reader.window_row(
                replay_start,
                tick,
                row,
                &mut |point| {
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
                },
            )?;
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
                    input, kind, smoothed, account,
                ))
            }
            WindowOperator::SmoothedSelector => {
                let center = tick - self.schedule.width / 2;
                Reducer::Smooth(crate::range_extended::ForwardSmooth::new(
                    crate::range_extended::smooth_input(center, self.schedule.range_ns, None),
                    account,
                ))
            }
            _ => Reducer::Kernel(Kernel::new(
                window_function(operator),
                [0.0; 2],
                tick,
                input,
                account,
            )),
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
                                &sample,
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

pub(super) struct InstantTail {
    points: [Option<InstantPoint>; 2],
    units: WindowUnits,
    float_samples: OwnedSamples,
}

impl InstantTail {
    fn new(capacity: usize, account: &QueryAccounting) -> Result<Self, ExecutionError> {
        Ok(Self {
            points: [None, None],
            units: WindowUnits::new(capacity, account)?,
            float_samples: OwnedSamples::new(account, 0),
        })
    }

    pub(super) fn receive(
        state: &mut Option<AccountedBox<Self>>,
        scan: &MovingScan,
        tick: i64,
        sample: SampleRef<'_>,
        start_timestamps: bool,
        row: &Row,
        work: &mut WindowWork,
    ) -> Result<(), ExecutionError> {
        let lower = tick - scan.schedule.width;
        if sample.time_ms <= lower || sample.value.is_stale() {
            return Ok(());
        }
        let capacity = scan.live_capacity(tick);
        let tail = match state {
            Some(tail) => tail,
            None => state.insert(AccountedBox::new(
                Self::new(capacity, row.account)?,
                &AllocationContext::new(row.account, MemoryKind::Workspace),
            )),
        };
        let live = scan.live_memberships(sample.time_ms, lower, capacity);
        tail.observe(sample, weight(sample.value), live, start_timestamps, row)?;
        work.max_windows = work.max_windows.max(live as u64);
        work.folds = work.folds.saturating_add(live as u64);
        Ok(())
    }

    pub(super) fn settle(
        state: &mut Option<AccountedBox<Self>>,
        scan: &MovingScan,
        tick: i64,
        counter: bool,
        row: &Row,
    ) -> Result<(Output, u64, Option<i64>), ExecutionError> {
        let Some(tail) = state else {
            return Ok((Output::default(), 0, None));
        };
        let (units, _) = tail.units.settle();
        let next_lower = (tick != scan.ticks.end_ms)
            .then(|| tick + scan.schedule.step_ms - scan.schedule.width);
        let mut result = if let [Some(first), Some(last)] = &mut tail.points {
            let take_last = next_lower.is_none_or(|lower| last.time_ms() <= lower);
            let last_is_float = last.is_float();
            let result = first.evaluate(last, counter, take_last, row.control, row.account)?;
            // A consumed histogram becomes a placeholder which has no float lease.
            if take_last && !last_is_float {
                tail.points[1] = None;
            }
            result.into()
        } else {
            Output::default()
        };
        result.nonempty = units != 0;
        if let Some(lower) = next_lower {
            tail.expire(lower);
        } else {
            *state = None;
        }
        Ok((result, units, None))
    }

    fn expire(&mut self, lower: i64) {
        for point in &mut self.points {
            if let Some(point) = point.take_if(|point| point.time_ms() <= lower)
                && point.is_float()
            {
                self.float_samples.resize(self.float_samples.units() - 1);
            }
        }
    }

    fn observe(
        &mut self, sample: SampleRef<'_>, units: u64, live: usize, start_timestamps: bool, row: &Row,
    ) -> Result<(), StorageError> {
        let expired = self.points[0].take();
        let removed_float = expired.as_ref().is_some_and(InstantPoint::is_float);
        let current = InstantPoint::capture_with(
            &sample, start_timestamps, expired, HistogramWork::streaming(row),
        )?;
        if current.is_float() != removed_float {
            self.float_samples.resize(
                self.float_samples.units() + u64::from(current.is_float()) - u64::from(removed_float),
            );
        }
        // A later window containing an older point necessarily contains these two.
        self.points[0] = self.points[1].take();
        self.points[1] = Some(current);
        self.units.receive(units, 0..live, row.account);
        Ok(())
    }
}

fn source_starts(operator: WindowOperator) -> bool {
    match operator {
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
    }
}

#[cfg(test)]
mod expiry_tests {
    use super::*;
    use crate::accounting::EngineAccounting;

    #[test]
    fn disjoint_scan_preserves_reached_reads_and_isolates_the_window_weight() {
        use crate::test_storage::{FixtureProvider, counter};
        use crate::value::{STALE_NAN_BITS, SampleValue};
        use std::panic::{AssertUnwindSafe, catch_unwind};

        let scan = MovingScan {
            ticks: TimeBounds {
                start_ms: 4000,
                end_ms: 8000,
            },
            schedule: WindowSchedule {
                width: 4000,
                step_ms: 4000,
                range_ns: 4_000_000_000,
                max_windows: 1,
            },
            statistics_only: false,
        };
        for stop in ["failure", "cancel", "unwind", "saturated"] {
            let mut provider = FixtureProvider::new(4, 1, 1);
            let source = &mut provider.series[0].source;
            source.sample = |index| {
                let mut sample = counter(index);
                match index {
                    1 => sample.value = SampleValue::Float(f64::from_bits(STALE_NAN_BITS)),
                    2 => sample.value = SampleValue::FloatHistogram(Default::default()),
                    _ => {}
                }
                sample
            };
            source.fail_position = (stop == "failure").then_some(3);
            source.cancel_position = (stop == "cancel").then_some(3);
            let control = Control::default();
            let account = EngineAccounting::default().query();
            let bounds = TimeBounds {
                start_ms: 1,
                end_ms: 4000,
            };
            let mut reader =
                crate::streaming::open_cursor(source, bounds, &control, &account).unwrap();
            let mut row = Row::new(&control, &account);
            row.samples_read(if stop == "saturated" { u64::MAX } else { 7 });
            let mut work = WindowWork::default();
            let result = catch_unwind(AssertUnwindSafe(|| {
                scan.disjoint_members(&mut reader, 4000, &mut row, &mut work, false, |member| {
                    if stop == "unwind" && member.time_ms == 3000 {
                        panic!("interrupted consumer");
                    }
                    true
                })
            }));
            match (stop, result) {
                // Both floats and the 11-unit histogram still weigh 13 in this window.
                ("saturated", Ok(Ok(units))) => assert_eq!(units, 13),
                (
                    "failure",
                    Ok(Err(ExecutionError::Evaluation(EvaluationError::Storage(
                        StorageError::Provider(message),
                    )))),
                ) => assert_eq!(message.as_ref(), b"injected page failure"),
                (
                    "cancel",
                    Ok(Err(ExecutionError::Evaluation(EvaluationError::Storage(
                        StorageError::Interrupted(Interrupted::Cancelled),
                    )))),
                ) => {}
                ("unwind", Err(payload)) => {
                    assert_eq!(
                        payload.downcast_ref::<&str>(),
                        Some(&"interrupted consumer")
                    );
                }
                (stop, result) => panic!("unexpected {stop} result: {result:?}"),
            }
            drop((reader, row));
            let stats = account.snapshot();
            assert_eq!(stats.counter_overflowed, stop == "saturated");
            if stop == "saturated" {
                assert_eq!(stats.statistics.samples.samples_read, u64::MAX);
                assert_eq!(work.folds, 3);
            } else {
                // Seven prior units, one float and the histogram. The stale marker
                // contributes nothing and the fourth point is never consumed.
                assert_eq!(stats.statistics.samples.samples_read, 7 + 1 + 11);
                assert_eq!(work.folds, 2);
            }
            stats.assert_memory_released();
        }
    }

    #[test]
    fn membership_clips_at_the_last_opening_and_the_end_of_the_grid() {
        for (width, step) in [(1, 3), (3, 3), (4, 3), (15, 3), (16, 3), (300, 1)] {
            let scan = MovingScan {
                ticks: TimeBounds { start_ms: -900, end_ms: 0 },
                schedule: WindowSchedule {
                    width,
                    step_ms: step,
                    range_ns: width * 1_000_000,
                    max_windows: ((width - 1) / step + 1) as usize,
                },
                statistics_only: false,
            };
            for tick in [-900, -step * 2, -step, 0] {
                let capacity = scan.live_capacity(tick);
                for time in tick - width + 1..=tick {
                    let expected = (tick..=0).step_by(step as usize)
                        .take_while(|end| time > end - width).count();
                    assert_eq!(scan.live_memberships(time, tick - width, capacity), expected);
                }
            }
        }
    }

    #[test]
    fn expiry_recovers_after_saturation_and_exact_edge_deferral() {
        let account = EngineAccounting::default().query();
        {
            let mut credits = WindowUnits::<1>::new(3, &account).unwrap();
            credits.receive(u64::MAX - 3, 0..1, &account);
            credits.receive(3, 0..2, &account);
            // Only 3 survive to the next tick. The companion adds 11 there.
            credits.receive(11, 1..3, &account);
            assert!(!account.snapshot().counter_overflowed);
            assert_eq!(credits.settle(), (u64::MAX, Some(2)));
            assert_eq!(credits.settle(), (14, Some(2)));
            credits.receive(u64::MAX, 0..2, &account);
            assert!(account.snapshot().counter_overflowed);
            assert_eq!(credits.settle(), (u64::MAX, Some(2)));
            credits.receive(5, 0..2, &account);
            assert_eq!(credits.settle(), (u64::MAX, Some(2)));
            assert_eq!(credits.settle(), (5, Some(1)));
            assert_eq!(credits.settle(), (0, Some(0)));
        }
        account.snapshot().assert_memory_released();
    }
}

pub(super) fn window_function(operator: WindowOperator) -> RangeFunction {
    match operator {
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
        | WindowOperator::SmoothedSelector => {
            unreachable!("extended or smoothed input needs its boundary reducer")
        }
    }
}
