// SPDX-License-Identifier: GPL-3.0-or-later
use super::*;
use crate::{
    accounting::AccountedBox,
    numerical::{source_add, source_sub},
    range_float::{
        Extrapolation, Point as FloatPoint, RateInput, RateKind, RateResult, RateValue,
        extrapolated_float, start_time_overlap,
    },
    range_rates::RateOutput,
    range_step::Output,
    statistics::{add_units, weight},
    streaming::{Row, SeriesReader, SeriesSource},
};

pub(super) enum MovingRate {
    Plain(Option<AccountedBox<RateSlots<0>>>),
    Started(Option<AccountedBox<RateSlots<1>>>),
}

impl MovingRate {
    pub(super) fn new(start_timestamps: bool) -> Self {
        if start_timestamps {
            Self::Started(None)
        } else {
            Self::Plain(None)
        }
    }

    pub(super) fn advance<S: SeriesSource>(
        &mut self,
        scan: &MovingScan,
        operator: WindowOperator,
        reader: &mut SeriesReader<S>,
        tick: i64,
        range_clock: Option<(i64, i64)>,
        row: &mut Row,
        work: &mut WindowWork,
    ) -> Result<(Output, u64, Option<i64>), ExecutionError> {
        match self {
            Self::Plain(slots) => {
                advance(slots, scan, operator, reader, tick, range_clock, row, work)
            }
            Self::Started(slots) => {
                advance(slots, scan, operator, reader, tick, range_clock, row, work)
            }
        }
    }
}

#[derive(Clone, Copy)]
struct RateSlot<const STARTS: usize> {
    first_time: i64,
    first_value: f64,
    float_count: u64,
    units: u64,
    first_start: [i64; STARTS],
}

pub(super) struct RateSlots<const STARTS: usize> {
    slots: AccountedVec<RateSlot<STARTS>>,
    head: usize,
    last: Option<FloatPoint>,
    overlap_at: Option<i64>,
    native_from: Option<i64>,
    resets: AccountedVec<(i64, f64)>,
    reset_head: usize,
}

fn allocation_error() -> ExecutionError {
    // This path must also work when allocating a diagnostic would fail.
    StorageError::Invalid("cannot allocate moving rate workspace").into()
}

impl<const STARTS: usize> RateSlots<STARTS> {
    fn new(capacity: usize, account: &QueryAccounting) -> Result<Self, ExecutionError> {
        let context = AllocationContext::new(account, MemoryKind::Workspace);
        let mut slots = AccountedVec::try_with_capacity_in(capacity, Some(&context))
            .map_err(|_| allocation_error())?;
        slots.resize(
            capacity,
            RateSlot {
                first_time: 0,
                first_value: 0.0,
                float_count: 0,
                units: 0,
                first_start: [0; STARTS],
            },
        );
        Ok(Self {
            slots,
            head: 0,
            last: None,
            overlap_at: None,
            native_from: None,
            resets: AccountedVec::new(account, MemoryKind::Workspace),
            reset_head: 0,
        })
    }

    fn receive(
        &mut self,
        sample: SampleRef<'_>,
        units: u64,
        live: usize,
        lower: i64,
        account: &QueryAccounting,
        work: &mut WindowWork,
    ) -> Result<(), ExecutionError> {
        let float = match sample.value {
            SampleValueRef::Float(value) => {
                let current = FloatPoint::from_sample(sample, value, STARTS != 0);
                if let Some(previous) = self.last.filter(|previous| previous.time > lower) {
                    if start_time_overlap(previous.start, previous.time, current.start) {
                        self.overlap_at = Some(previous.time);
                    }
                    if previous.resets_at(current) {
                        self.resets
                            .try_push((previous.time, previous.value))
                            .map_err(|_| allocation_error())?;
                        work.max_resets = work
                            .max_resets
                            .max((self.resets.len() - self.reset_head) as u64);
                    }
                }
                // Every future window containing an older histogram also contains this float.
                self.native_from = None;
                self.last = Some(current);
                Some(current)
            }
            _ => {
                self.native_from.get_or_insert(sample.time_ms);
                None
            }
        };
        let (before_head, after_head) = self.slots.split_at_mut(self.head);
        for slot in after_head.iter_mut().chain(before_head).take(live) {
            add_units(&mut slot.units, units, account);
            if let Some(point) = float {
                if slot.float_count == 0 {
                    slot.first_time = point.time;
                    slot.first_value = point.value;
                    if let Some(start) = slot.first_start.first_mut() {
                        *start = point.start;
                    }
                }
                add_units(&mut slot.float_count, 1, account);
            }
        }
        work.max_windows = work.max_windows.max(live as u64);
        work.folds = work.folds.saturating_add(live as u64);
        Ok(())
    }

    fn settle(
        &mut self,
        input: RateInput,
        kind: RateKind,
        row: &Row,
    ) -> Result<(RateResult, u64), ExecutionError> {
        let current = self.head;
        self.head = (current + 1) % self.slots.len();
        let slot = &mut self.slots[current];
        let units = std::mem::take(&mut slot.units);
        let float_count = std::mem::take(&mut slot.float_count);
        let lower = input.window.start_ms;
        let mut overlap = false;
        let value = match (units, float_count) {
            (0, _) => RateValue::Empty,
            (_, 0) => RateValue::Histogram,
            _ if units != float_count => RateValue::Mixed,
            _ => {
                let last = self.last.expect("productive float rate window");
                let mut value = source_sub(last.value, slot.first_value);
                for &(_, addend) in &self.resets[self.reset_head..] {
                    row.control.check()?;
                    row.work(1);
                    value = source_add(value, addend);
                }
                overlap = self.overlap_at.is_some_and(|time| time > lower);
                let points = Extrapolation {
                    first_time: slot.first_time,
                    last_time: last.time,
                    first_start: slot.first_start.first().copied().unwrap_or_default(),
                    count: float_count,
                    first_value: slot.first_value,
                    result_value: value,
                };
                extrapolated_float(input, kind, points).map_or(RateValue::Empty, RateValue::Float)
            }
        };
        Ok((
            RateResult {
                value,
                start_time_overlap: overlap,
            },
            units,
        ))
    }

    fn expire_resets(&mut self, lower: i64, account: &QueryAccounting) {
        self.reset_head += self.resets[self.reset_head..].partition_point(|reset| reset.0 <= lower);
        if self.reset_head == 0 {
            return;
        }
        if self.reset_head == self.resets.len() {
            self.resets = AccountedVec::new(account, MemoryKind::Workspace);
        } else if self.reset_head < self.resets.len() - self.reset_head {
            return;
        } else {
            self.resets.drain(..self.reset_head);
        }
        self.reset_head = 0;
    }
}

fn advance<S: SeriesSource, const STARTS: usize>(
    state: &mut Option<AccountedBox<RateSlots<STARTS>>>,
    scan: &MovingScan,
    operator: WindowOperator,
    reader: &mut SeriesReader<S>,
    tick: i64,
    range_clock: Option<(i64, i64)>,
    row: &mut Row,
    work: &mut WindowWork,
) -> Result<(Output, u64, Option<i64>), ExecutionError> {
    let WindowOperator::Rolling(RollingOperator::Extrapolated { kind, .. }) = operator else {
        unreachable!("moving counter rate state")
    };
    let remaining_ticks = (scan.ticks.end_ms - tick) / scan.schedule.step_ms;
    let capacity = scan.schedule.max_windows.min(
        usize::try_from(remaining_ticks)
            .unwrap_or(usize::MAX)
            .saturating_add(1),
    );
    let mut failure = None;
    scan.advance_forward(reader, tick, row, |sample, lower, grid, row| {
        let sample = numeric::first_window_view(sample, grid);
        if sample.time_ms > lower && !sample.value.is_stale() {
            let units = weight(sample.value);
            row.samples_read(units);
            if failure.is_none() {
                let receive = (|| {
                    if state.is_none() {
                        *state = Some(AccountedBox::new(
                            RateSlots::new(capacity, row.account)?,
                            &AllocationContext::new(row.account, MemoryKind::Workspace),
                        ));
                    }
                    // A point belongs to ticks T with sample <= T < sample + width.
                    let live = ((sample.time_ms - lower - 1) / scan.schedule.step_ms)
                        .min(remaining_ticks)
                        + 1;
                    state.as_mut().expect("rated window slots").receive(
                        sample,
                        units,
                        live as usize,
                        lower,
                        row.account,
                        work,
                    )
                })();
                failure = receive.err();
            }
        }
        let release = state
            .as_ref()
            .and_then(|state| state.native_from)
            .map_or(Some(sample.time_ms), |first| first.checked_sub(1));
        Ok(release)
    })?;
    row.control.check()?;
    if let Some(error) = failure {
        return Err(error);
    }
    let Some(slots) = state else {
        return Ok((Output::default(), 0, None));
    };
    let window = scan.schedule.rate_window(tick, STARTS != 0);
    let input = range_clock.map_or_else(
        || window.into(),
        |(request, offset)| RateInput::for_offset(window, request, offset),
    );
    let (result, units) = slots.settle(input, kind, row)?;
    if tick == scan.ticks.end_ms {
        *state = None;
    } else {
        slots.expire_resets(
            tick + scan.schedule.step_ms - scan.schedule.width,
            row.account,
        );
    }
    if result.value == RateValue::Histogram {
        return scan.evaluate_tick(
            operator,
            reader,
            tick,
            None,
            range_clock,
            None,
            row,
            row.control,
            row.account,
            work,
        );
    }
    let mut output = RateOutput::from_float(result, units != 0);
    output.account_value(row.account);
    Ok((output.into(), units, None))
}

#[cfg(target_pointer_width = "64")]
const _: () = {
    assert!(std::mem::size_of::<RateSlot<0>>() == 32);
    assert!(std::mem::size_of::<RateSlot<1>>() == 40);
};
