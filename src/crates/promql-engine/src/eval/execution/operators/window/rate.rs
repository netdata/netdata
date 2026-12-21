// SPDX-License-Identifier: GPL-3.0-or-later
use super::super::window::LiveSlots;
use super::super::*;
use crate::{
    base::accounting::AccountedBox,
    base::statistics::{add_units, weight},
    eval::series::{Row, SeriesReader, SeriesSource},
    functions::range::float::{
        Extrapolation, Point as FloatPoint, RateInput, RateKind, RateResult, RateValue,
        extrapolated_float, start_time_overlap,
    },
    functions::range::rates::{HistogramPoint, NativeRateEvents, NativeRateWindow, RateOutput},
    functions::range::step::Output,
    histogram::work::HistogramWork,
    support::numerical::{source_add, source_sub},
};

pub(in super::super) enum MovingRate {
    Plain(Option<AccountedBox<RateSlots<0>>>),
    Started(Option<AccountedBox<RateSlots<1>>>),
}

impl MovingRate {
    pub(in super::super) fn new(start_timestamps: bool) -> Self {
        if start_timestamps {
            Self::Started(None)
        } else {
            Self::Plain(None)
        }
    }

    #[allow(clippy::too_many_arguments)]
    pub(in super::super) fn receive_computed(
        &mut self,
        scan: &MovingScan,
        operator: WindowOperator,
        tick: i64,
        first: SampleRef<'_>,
        companion: Option<SampleRef<'_>>,
        row: &Row,
        work: &mut WindowWork,
    ) -> Result<i64, ExecutionError> {
        let lower = tick - scan.schedule.width;
        let capacity = scan.live_capacity(tick);
        if first.time_ms <= lower {
            return Ok(first.time_ms);
        }
        let live = scan.live_memberships(first.time_ms, lower, capacity);
        let kind = rate_kind(operator);
        let first_live = !first.value.is_stale();
        let first_is_float = first_live && matches!(first.value, SampleValueRef::Float(_));
        macro_rules! feed {
            ($state:expr) => {{
                if first_live {
                    receive(
                        $state,
                        scan,
                        tick,
                        capacity,
                        &first,
                        weight(first.value),
                        0,
                        live,
                        lower,
                        kind,
                        true,
                        row,
                        work,
                    )?;
                }
                if let Some(companion) = companion {
                    let skip = usize::from(companion.time_ms == tick);
                    if skip < live && !companion.value.is_stale() {
                        receive(
                            $state,
                            scan,
                            tick,
                            capacity,
                            &companion,
                            weight(companion.value),
                            skip,
                            live,
                            lower,
                            kind,
                            !first_is_float,
                            row,
                            work,
                        )?;
                    }
                }
                first.time_ms
            }};
        }
        Ok(match self {
            Self::Plain(state) => feed!(state),
            Self::Started(state) => feed!(state),
        })
    }

    pub(in super::super) fn settle_at(
        &mut self,
        scan: &MovingScan,
        operator: WindowOperator,
        tick: i64,
        range_clock: Option<(i64, i64)>,
        row: &Row,
    ) -> Result<(Output, u64, Option<i64>), ExecutionError> {
        let kind = rate_kind(operator);
        match self {
            Self::Plain(state) => settle(state, scan, kind, tick, range_clock, row),
            Self::Started(state) => settle(state, scan, kind, tick, range_clock, row),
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

impl<const STARTS: usize> Default for RateSlot<STARTS> {
    fn default() -> Self {
        Self {
            first_time: 0,
            first_value: 0.0,
            float_count: 0,
            units: 0,
            first_start: [0; STARTS],
        }
    }
}

pub(in super::super) struct RateSlots<const STARTS: usize> {
    slots: LiveSlots<RateSlot<STARTS>>,
    units: u64,
    float_count: u64,
    last: FloatPoint,
    overlap_at: i64,
    native: Option<AccountedBox<NativeWindows>>,
    resets: AccountedVec<(i64, f64)>,
    reset_head: usize,
}

struct NativeWindows {
    windows: LiveSlots<NativeRateWindow>,
    history: NativeRateEvents,
}

fn allocation_error() -> ExecutionError {
    // This path must also work when allocating a diagnostic would fail.
    StorageError::Invalid("cannot allocate moving rate workspace").into()
}

impl<const STARTS: usize> RateSlots<STARTS> {
    fn new(capacity: usize, account: &QueryAccounting) -> Result<Self, ExecutionError> {
        Ok(Self {
            slots: LiveSlots::new(capacity, RateSlot::default, account)?,
            units: 0,
            float_count: 0,
            last: FloatPoint::default(),
            // No open left edge can admit this time.
            overlap_at: i64::MIN,
            native: None,
            resets: AccountedVec::new(account, MemoryKind::Workspace),
            reset_head: 0,
        })
    }

    fn receive(
        &mut self,
        sample: &SampleRef<'_>,
        scan: &MovingScan,
        tick: i64,
        capacity: usize,
        units: u64,
        live: usize,
        skip: usize,
        lower: i64,
        kind: RateKind,
        track_native: bool,
        row: &Row,
        work: &mut WindowWork,
    ) -> Result<(), ExecutionError> {
        let account = row.account;
        if track_native {
            if matches!(sample.value, SampleValueRef::Float(_)) {
                // Any later window retaining an older histogram also retains this float.
                self.native = None;
            } else {
                if self.native.is_none() {
                    self.native = Some(AccountedBox::new(
                        NativeWindows {
                            windows: LiveSlots::new(capacity, NativeRateWindow::default, account)?,
                            history: NativeRateEvents::new(account),
                        },
                        &AllocationContext::new(account, MemoryKind::Workspace),
                    ));
                }
                let native = self.native.as_mut().expect("native rate windows");
                let histogram = HistogramPoint::shared(
                    *sample,
                    scan.schedule.rate_window(tick, STARTS != 0),
                    HistogramWork::streaming(row),
                )?;
                native
                    .history
                    .receive(&histogram, lower, kind, HistogramWork::streaming(row))?;
                for window in native.windows.live_mut(live).skip(skip) {
                    window.receive(&histogram, kind);
                }
            }
        }
        if let SampleValueRef::Float(value) = sample.value {
            let current = FloatPoint::from_sample(*sample, value, STARTS != 0);
            // The float total still describes the current window before credit.
            let previous = (self.float_count != 0 && self.last.time > lower).then_some(self.last);
            if kind != RateKind::Delta
                && let Some(previous) = previous
            {
                if start_time_overlap(previous.start, previous.time, current.start) {
                    self.overlap_at = previous.time;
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
            // Exactly the openings that exclude the previous float need
            // a new first operand. A gap may start several at once.
            let filled = previous.map_or(0, |p| scan.live_memberships(p.time, lower, capacity));
            for offset in filled.max(skip)..live {
                let slot = self.slots.at_mut(offset);
                slot.first_time = current.time;
                slot.first_value = current.value;
                if let Some(start) = slot.first_start.first_mut() {
                    *start = current.start;
                }
            }
            self.last = current;
        }
        // A single slot expires in full. An overlapping ring may also have
        // live == 1 during its initial fill, so use the allocated capacity.
        let float = matches!(sample.value, SampleValueRef::Float(_));
        if self.slots.is_single() {
            if float {
                add_units(&mut self.float_count, 1, account);
            }
            add_units(&mut self.units, units, account);
        } else {
            if float {
                self.slots
                    .credit(&mut self.float_count, skip..live, 1, account, |slot| {
                        &mut slot.float_count
                    });
            }
            self.slots
                .credit(&mut self.units, skip..live, units, account, |slot| {
                    &mut slot.units
                });
        }
        work.max_windows = work.max_windows.max(live as u64);
        work.folds = work.folds.saturating_add((live - skip) as u64);
        Ok(())
    }

    fn settle(
        &mut self,
        input: RateInput,
        kind: RateKind,
        row: &Row,
    ) -> Result<(RateResult, u64), ExecutionError> {
        let slot = self.slots.settle(RateSlot::default());
        let (units, float_count) = if self.slots.is_single() {
            (
                std::mem::take(&mut self.units),
                std::mem::take(&mut self.float_count),
            )
        } else {
            (
                self.slots
                    .expire(&mut self.units, slot.units, |slot| slot.units),
                self.slots
                    .expire(&mut self.float_count, slot.float_count, |slot| {
                        slot.float_count
                    }),
            )
        };
        let lower = input.window.start_ms;
        let mut overlap = false;
        let value = match (units, float_count) {
            (0, _) => RateValue::Empty,
            (_, 0) => RateValue::Histogram,
            _ if units != float_count => RateValue::Mixed,
            _ => {
                let last = self.last;
                let mut value = source_sub(last.value, slot.first_value);
                for &(_, addend) in &self.resets[self.reset_head..] {
                    row.control.check()?;
                    row.work(1);
                    value = source_add(value, addend);
                }
                overlap = self.overlap_at > lower;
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

fn rate_kind(operator: WindowOperator) -> RateKind {
    let WindowOperator::Rolling(RollingOperator::Extrapolated { kind, .. }) = operator else {
        unreachable!("moving counter rate state")
    };
    kind
}

#[allow(clippy::too_many_arguments)]
fn receive<const STARTS: usize>(
    state: &mut Option<AccountedBox<RateSlots<STARTS>>>,
    scan: &MovingScan,
    tick: i64,
    capacity: usize,
    sample: &SampleRef<'_>,
    units: u64,
    skip: usize,
    live: usize,
    lower: i64,
    kind: RateKind,
    track_native: bool,
    row: &Row,
    work: &mut WindowWork,
) -> Result<(), ExecutionError> {
    debug_assert!(skip < live && !sample.value.is_stale());
    if state.is_none() {
        *state = Some(AccountedBox::new(
            RateSlots::new(capacity, row.account)?,
            &AllocationContext::new(row.account, MemoryKind::Workspace),
        ));
    }
    state.as_mut().expect("rated window slots").receive(
        sample,
        scan,
        tick,
        capacity,
        units,
        live,
        skip,
        lower,
        kind,
        track_native,
        row,
        work,
    )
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
    let kind = rate_kind(operator);
    let capacity = scan.live_capacity(tick);
    let mut failure = None;
    scan.advance_members(reader, tick, row, false, |sample, units, lower, row| {
        if failure.is_none() {
            let live = scan.live_memberships(sample.time_ms, lower, capacity);
            failure = receive(
                state, scan, tick, capacity, sample, units, 0, live, lower, kind, true, row, work,
            )
            .err();
        }
        true
    })?;
    if let Some(error) = failure {
        return Err(error);
    }
    settle(state, scan, kind, tick, range_clock, row)
}

fn settle<const STARTS: usize>(
    state: &mut Option<AccountedBox<RateSlots<STARTS>>>,
    scan: &MovingScan,
    kind: RateKind,
    tick: i64,
    range_clock: Option<(i64, i64)>,
    row: &Row,
) -> Result<(Output, u64, Option<i64>), ExecutionError> {
    let Some(slots) = state else {
        return Ok((Output::default(), 0, None));
    };
    let window = scan.schedule.rate_window(tick, STARTS != 0);
    let input = range_clock.map_or_else(
        || window.into(),
        |(request, offset)| RateInput::for_offset(window, request, offset),
    );
    let (result, units) = slots.settle(input, kind, row)?;
    let mut output = if let Some(native) = &mut slots.native {
        let window = native.windows.settle(NativeRateWindow::default());
        let output = if result.value == RateValue::Histogram {
            let mut output = window.finish(input, kind, &mut native.history, row)?;
            output.nonempty = units != 0;
            output
        } else {
            RateOutput::from_float(result, units != 0)
        };
        if tick != scan.ticks.end_ms {
            native.history.expire(
                tick + scan.schedule.step_ms - scan.schedule.width,
                row.account,
            );
        }
        output
    } else {
        RateOutput::from_float(result, units != 0)
    };
    if tick == scan.ticks.end_ms {
        *state = None;
    } else {
        slots.expire_resets(
            tick + scan.schedule.step_ms - scan.schedule.width,
            row.account,
        );
    }
    output.account_value(row.account);
    Ok((output.into(), units, None))
}

#[cfg(target_pointer_width = "64")]
const _: () = {
    assert!(std::mem::size_of::<RateSlot<0>>() == 32);
    assert!(std::mem::size_of::<RateSlot<1>>() == 40);
};

#[cfg(all(test, target_pointer_width = "64"))]
mod tests {
    use super::*;
    use crate::base::accounting::EngineAccounting;

    fn monotone_workspace<const STARTS: usize>(capacity: usize, expected: u64) {
        let account = EngineAccounting::default().query();
        let context = AllocationContext::new(&account, MemoryKind::Workspace);
        let mut state = AccountedBox::new(
            RateSlots::<STARTS>::new(capacity, &account).unwrap(),
            &context,
        );
        let control = Control::default();
        let row = Row::new(&control, &account);
        let step_ms = 300_000 / capacity as i64;
        let grid = Grid {
            start_ms: 300_000,
            end_ms: 600_000,
            interval_ms: step_ms,
        };
        let (schedule, _) = window_schedule(grid, 300_000_000_000, 0).unwrap();
        let scan = MovingScan {
            ticks: TimeBounds {
                start_ms: grid.start_ms,
                end_ms: grid.end_ms,
            },
            schedule,
            statistics_only: false,
        };
        let mut work = WindowWork::default();
        for (time_ms, value) in [(299_000, 1.0), (300_000, 2.0)] {
            state
                .receive(
                    &SampleRef {
                        time_ms,
                        start_time_ms: 0,
                        value: SampleValueRef::Float(value),
                    },
                    &scan,
                    300_000,
                    capacity,
                    1,
                    capacity,
                    0,
                    0,
                    RateKind::Rate,
                    true,
                    &row,
                    &mut work,
                )
                .unwrap();
        }
        assert_eq!(state.resets.capacity(), 0);
        assert_eq!(work.max_windows, capacity as u64);
        assert_eq!(
            account.snapshot().memory[MemoryKind::Workspace as usize].peak,
            expected
        );
        drop(state);
        account.snapshot().assert_memory_released();
    }

    #[test]
    fn monotone_five_minute_rate_workspace_binds_both_steps_and_start_modes() {
        // The 192-byte owner is shared by the 32-byte or 40-byte window slots.
        monotone_workspace::<0>(20, 192 + 20 * 32);
        monotone_workspace::<0>(5, 192 + 5 * 32);
        monotone_workspace::<1>(20, 192 + 20 * 40);
        monotone_workspace::<1>(5, 192 + 5 * 40);
    }

    #[test]
    fn moving_rate_rejects_an_unrepresentable_slot_allocation() {
        let account = EngineAccounting::default().query();
        let Err(error) = RateSlots::<0>::new(usize::MAX, &account) else {
            panic!("unrepresentable window allocation succeeded");
        };
        assert!(matches!(
            error,
            ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Invalid(
                "cannot allocate moving window workspace"
            )))
        ));
        account.snapshot().assert_memory_released();
    }
}
