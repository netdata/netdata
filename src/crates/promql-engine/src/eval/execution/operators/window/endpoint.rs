// SPDX-License-Identifier: GPL-3.0-or-later
use super::super::{
    window::{LiveSlots, WindowUnits},
    *,
};
use crate::{
    base::accounting::AccountedBox,
    base::shared::Strong,
    base::statistics::{OwnedSamples, ValueParts, weight},
    eval::series::{Row, SeriesReader, SeriesSource},
    functions::range::reduce::SelectedEndpoint,
    functions::range::step::Output,
    histogram::work::HistogramWork,
    model::result::{OwnedHistogram, OwnedValue},
};

pub(in super::super) enum MovingEndpoint {
    First(Option<AccountedBox<First>>),
    Last(Option<AccountedBox<Last>>),
}

impl MovingEndpoint {
    pub(in super::super) fn receive_computed(
        &mut self,
        scan: &MovingScan,
        tick: i64,
        first: SampleRef<'_>,
        companion: Option<SampleRef<'_>>,
        row: &Row,
        work: &mut WindowWork,
    ) -> Result<Option<ValueParts>, ExecutionError> {
        let lower = tick - scan.schedule.width;
        if first.time_ms <= lower {
            return Ok(None);
        }
        let capacity = scan.live_capacity(tick);
        let live = scan.live_memberships(first.time_ms, lower, capacity);
        let skip = usize::from(first.time_ms == tick);
        let companion = companion.filter(|sample| skip < live && !sample.value.is_stale());
        let mut current = None;
        match self {
            Self::First(state) => {
                // At the exact edge only the float belongs to the head. Finish
                // its credit before deferring either lane to the next tick.
                let mut start = 0;
                if let Some(histogram) = companion {
                    if skip != 0 {
                        receive(state, capacity, first, 0, 1, row, work)?;
                        start = 1;
                    }
                    // The histogram wins the tie wherever both lanes belong.
                    receive(state, capacity, histogram, skip, live, row, work)?;
                }
                receive(state, capacity, first, start, live, row, work)?;
            }
            Self::Last(state) => {
                receive(state, capacity, first, 0, live, row, work)?;
                if let Some(histogram) = companion {
                    if skip != 0 {
                        current = state.as_mut().and_then(|state| state.last.take_value());
                    }
                    receive(state, capacity, histogram, skip, live, row, work)?;
                }
            }
        }
        Ok(current)
    }

    pub(in super::super) fn settle_computed(
        &mut self,
        scan: &MovingScan,
        tick: i64,
        current: Option<ValueParts>,
        row: &Row,
    ) -> Result<(Output, u64), ExecutionError> {
        let next = next_lower(scan, tick);
        match self {
            Self::First(state) => settle(state, next, row),
            Self::Last(state) => {
                if let Some(current) = current {
                    let state = state.as_mut().expect("mixed last endpoint");
                    let (units, _) = state.units.settle();
                    Ok((
                        endpoint_output((units != 0).then_some(current), units),
                        units,
                    ))
                } else {
                    settle(state, next, row)
                }
            }
        }
    }

    pub(in super::super) fn advance<S: SeriesSource>(
        &mut self,
        scan: &MovingScan,
        reader: &mut SeriesReader<S>,
        tick: i64,
        row: &mut Row,
        work: &mut WindowWork,
    ) -> Result<(Output, u64, Option<i64>), ExecutionError> {
        match self {
            Self::First(state) => advance(state, scan, reader, tick, row, work),
            Self::Last(state) => advance(state, scan, reader, tick, row, work),
        }
    }
}

trait Endpoint {
    fn new(capacity: usize, account: &QueryAccounting) -> Result<Self, ExecutionError>
    where
        Self: Sized;
    fn receive(
        &mut self,
        sample: SampleRef<'_>,
        units: u64,
        skip: usize,
        live: usize,
        row: &Row,
    ) -> Result<(), ExecutionError>;
    fn settle(
        &mut self,
        next_lower: Option<i64>,
        row: &Row,
    ) -> Result<(Option<ValueParts>, u64), ExecutionError>;
}

#[derive(Clone)]
enum FirstValue {
    Float(f64),
    Histogram(Strong<Option<OwnedHistogram>>),
}

impl FirstValue {
    fn capture(sample: SampleRef<'_>, row: &Row) -> Result<Self, ExecutionError> {
        Ok(
            match OwnedValue::copy_from_with(
                sample.value,
                row.account,
                MemoryKind::Workspace,
                HistogramWork::streaming(row),
            )? {
                OwnedValue::Float(value) => Self::Float(value),
                OwnedValue::Histogram(value) => {
                    let context = AllocationContext::new(row.account, MemoryKind::Workspace);
                    Self::Histogram(Strong::new_in(Some(value), Some(&context)))
                }
            },
        )
    }

    fn finish(self, row: &Row) -> Result<ValueParts, ExecutionError> {
        let value = match self {
            Self::Float(value) => OwnedValue::Float(value),
            Self::Histogram(mut value) => {
                if let Some(unique) = value.get_mut() {
                    OwnedValue::Histogram(unique.take().expect("selected histogram"))
                } else {
                    let histogram = value.as_ref().expect("shared first histogram").as_ref();
                    OwnedValue::copy_from_with(
                        SampleValueRef::FloatHistogram(histogram),
                        row.account,
                        MemoryKind::Workspace,
                        HistogramWork::streaming(row),
                    )?
                }
            }
        };
        Ok(ValueParts::new(value, row.account))
    }
}

#[derive(Default)]
struct FirstSlot {
    first: Option<FirstValue>,
    expiry: u64,
}

pub(in super::super) struct First {
    slots: LiveSlots<FirstSlot>,
    floats: OwnedSamples,
    units: u64,
}

impl Endpoint for First {
    fn new(capacity: usize, account: &QueryAccounting) -> Result<Self, ExecutionError> {
        Ok(Self {
            slots: LiveSlots::new(capacity, FirstSlot::default, account)?,
            floats: OwnedSamples::new(account, 0),
            units: 0,
        })
    }

    fn receive(
        &mut self,
        sample: SampleRef<'_>,
        units: u64,
        skip: usize,
        live: usize,
        row: &Row,
    ) -> Result<(), ExecutionError> {
        self.slots
            .credit(&mut self.units, skip..live, units, row.account, |s| {
                &mut s.expiry
            });
        // A point that filled a future window also filled every earlier
        // future window. Only the head can differ on an exact-edge tie.
        let head = skip == 0 && self.slots.at_mut(0).first.is_none();
        if !head && self.slots.at_mut(live - 1).first.is_some() {
            return Ok(());
        }
        let first = FirstValue::capture(sample, row)?;
        let mut count = u64::from(head);
        for index in (1..live).rev() {
            let slot = self.slots.at_mut(index);
            if slot.first.is_some() {
                break;
            }
            slot.first = Some(first.clone());
            count += 1;
        }
        if matches!(first, FirstValue::Float(_)) {
            self.floats.add(count);
        }
        if head {
            self.slots.at_mut(0).first = Some(first);
        }
        Ok(())
    }

    fn settle(
        &mut self,
        _: Option<i64>,
        row: &Row,
    ) -> Result<(Option<ValueParts>, u64), ExecutionError> {
        let slot = self.slots.settle(FirstSlot::default());
        let units = self
            .slots
            .expire(&mut self.units, slot.expiry, |s| s.expiry);
        if matches!(slot.first, Some(FirstValue::Float(_))) {
            self.floats.resize(self.floats.units() - 1);
        }
        Ok((
            slot.first.map(|value| value.finish(row)).transpose()?,
            units,
        ))
    }
}

pub(in super::super) struct Last {
    units: WindowUnits,
    last: SelectedEndpoint,
}

impl Endpoint for Last {
    fn new(capacity: usize, account: &QueryAccounting) -> Result<Self, ExecutionError> {
        Ok(Self {
            units: WindowUnits::new(capacity, account)?,
            last: SelectedEndpoint::default(),
        })
    }

    fn receive(
        &mut self,
        sample: SampleRef<'_>,
        units: u64,
        skip: usize,
        live: usize,
        row: &Row,
    ) -> Result<(), ExecutionError> {
        self.last
            .update_with(FoldKind::Last, sample, HistogramWork::streaming(row))?;
        self.units.receive(units, skip..live, row.account);
        Ok(())
    }

    fn settle(
        &mut self,
        next_lower: Option<i64>,
        row: &Row,
    ) -> Result<(Option<ValueParts>, u64), ExecutionError> {
        let (units, _) = self.units.settle();
        if units == 0 {
            return Ok((None, 0));
        }
        let time = self.last.time_ms().expect("productive last window");
        let value = if next_lower.is_some_and(|lower| time > lower) {
            let value = OwnedValue::copy_from_with(
                self.last.value().expect("selected last value"),
                row.account,
                MemoryKind::Workspace,
                HistogramWork::streaming(row),
            )?;
            Some(ValueParts::new(value, row.account))
        } else {
            self.last.take_value()
        };
        Ok((value, units))
    }
}

fn receive<T: Endpoint>(
    state: &mut Option<AccountedBox<T>>,
    capacity: usize,
    sample: SampleRef<'_>,
    skip: usize,
    live: usize,
    row: &Row,
    work: &mut WindowWork,
) -> Result<(), ExecutionError> {
    if sample.value.is_stale() {
        return Ok(());
    }
    if state.is_none() {
        let context = AllocationContext::new(row.account, MemoryKind::Workspace);
        *state = Some(AccountedBox::new(T::new(capacity, row.account)?, &context));
    }
    work.max_windows = work.max_windows.max(live as u64);
    work.folds = work.folds.saturating_add((live - skip) as u64);
    state
        .as_mut()
        .expect("endpoint slots")
        .receive(sample, weight(sample.value), skip, live, row)
}

#[cfg(test)]
#[test]
fn computed_first_defers_both_lanes_without_wrapping_the_next_tick() {
    use crate::{base::accounting::EngineAccounting, histogram::FloatHistogram};
    let account = EngineAccounting::default().query();
    {
        let control = Control::default();
        let row = Row::new(&control, &account);
        let scan = MovingScan {
            ticks: TimeBounds {
                start_ms: 2_000,
                end_ms: 3_000,
            },
            schedule: WindowSchedule {
                width: 2_000,
                step_ms: 1_000,
                range_ns: 2_000_000_000,
                max_windows: 2,
            },
            statistics_only: false,
        };
        let first = SampleRef {
            time_ms: 2_000,
            start_time_ms: 0,
            value: SampleValueRef::Float(1.0),
        };
        let histogram = FloatHistogram {
            count: 4.0,
            zero_count: 4.0,
            ..Default::default()
        };
        let companion = SampleRef {
            value: SampleValueRef::FloatHistogram(histogram.as_ref()),
            ..first
        };
        let extra = u64::MAX - weight(companion.value);
        for prior in [0, extra] {
            let mut work = WindowWork::default();
            let mut state = First::new(2, &account).unwrap();
            state
                .slots
                .credit(&mut state.units, 0..2, prior, &account, |s| &mut s.expiry);
            let context = AllocationContext::new(&account, MemoryKind::Workspace);
            let mut endpoint = MovingEndpoint::First(Some(AccountedBox::new(state, &context)));
            endpoint
                .receive_computed(&scan, 2_000, first, Some(companion), &row, &mut work)
                .unwrap();
            // The head sees the float. One tick later both lanes enter the
            // total, including the last unit beyond MAX in the second case.
            let (head, units) = endpoint.settle_computed(&scan, 2_000, None, &row).unwrap();
            assert_eq!(units, prior + 1);
            assert!(matches!(head.value, Some(OwnedValue::Float(1.0))));
            let (next, units) = endpoint.settle_computed(&scan, 3_000, None, &row).unwrap();
            assert_eq!(units, prior.saturating_add(12));
            assert!(matches!(next.value, Some(OwnedValue::Histogram(_))));
            assert_eq!(account.snapshot().counter_overflowed, prior != 0);
            assert_eq!(work.folds, 3);
        }
    }
    account.snapshot().assert_memory_released();
}

fn next_lower(scan: &MovingScan, tick: i64) -> Option<i64> {
    (tick != scan.ticks.end_ms).then(|| tick + scan.schedule.step_ms - scan.schedule.width)
}

fn endpoint_output(value: Option<ValueParts>, units: u64) -> Output {
    let mut output = Output {
        nonempty: units != 0,
        ..Output::default()
    };
    if let Some(parts) = value {
        output.value = Some(parts.value);
        output.float_samples = parts.float_samples;
    }
    output
}

fn settle<T: Endpoint>(
    state: &mut Option<AccountedBox<T>>,
    next_lower: Option<i64>,
    row: &Row,
) -> Result<(Output, u64), ExecutionError> {
    let Some(endpoints) = state else {
        return Ok((Output::default(), 0));
    };
    let (value, units) = endpoints.settle(next_lower, row)?;
    if next_lower.is_none() {
        *state = None;
    }
    Ok((endpoint_output(value, units), units))
}

fn advance<S: SeriesSource, T: Endpoint>(
    state: &mut Option<AccountedBox<T>>,
    scan: &MovingScan,
    reader: &mut SeriesReader<S>,
    tick: i64,
    row: &mut Row,
    work: &mut WindowWork,
) -> Result<(Output, u64, Option<i64>), ExecutionError> {
    let capacity = scan.live_capacity(tick);
    let arithmetic = Row::new(row.control, row.account);
    let mut failure = None;
    let result = scan.advance_live(reader, tick, row, |&sample, lower, grid, row| {
        let sample = numeric::first_window_view(sample, grid);
        if sample.time_ms > lower && !sample.value.is_stale() {
            let units = weight(sample.value);
            row.samples_read(units);
            if failure.is_none() {
                let live = scan.live_memberships(sample.time_ms, lower, capacity);
                failure = receive(state, capacity, sample, 0, live, &arithmetic, work).err();
            }
        }
        Ok(Some(sample.time_ms))
    });
    row.absorb(&arithmetic);
    result?;
    row.control.check()?;
    if let Some(error) = failure {
        return Err(error);
    }
    let (output, units) = settle(state, next_lower(scan, tick), row)?;
    Ok((output, units, None))
}
