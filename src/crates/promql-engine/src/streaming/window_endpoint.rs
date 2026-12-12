// SPDX-License-Identifier: GPL-3.0-or-later
use super::{window::LiveSlots, *};
use crate::{
    accounting::AccountedBox,
    histogram_work::HistogramWork,
    range_reduce::SelectedEndpoint,
    range_step::Output,
    result::{OwnedHistogram, OwnedValue},
    shared::Strong,
    statistics::{OwnedSamples, ValueParts, add_units, weight},
    streaming::{Row, SeriesReader, SeriesSource},
};

pub(super) enum MovingEndpoint {
    First(Option<AccountedBox<First>>),
    Last(Option<AccountedBox<Last>>),
}

impl MovingEndpoint {
    pub(super) fn advance<S: SeriesSource>(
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
    units: u64,
}

pub(super) struct First {
    slots: LiveSlots<FirstSlot>,
    floats: OwnedSamples,
}

impl Endpoint for First {
    fn new(capacity: usize, account: &QueryAccounting) -> Result<Self, ExecutionError> {
        Ok(Self {
            slots: LiveSlots::new(capacity, FirstSlot::default, account)?,
            floats: OwnedSamples::new(account, 0),
        })
    }

    fn receive(
        &mut self,
        sample: SampleRef<'_>,
        units: u64,
        live: usize,
        row: &Row,
    ) -> Result<(), ExecutionError> {
        let mut captured = None;
        let mut floats = 0;
        for slot in self.slots.live_mut(live) {
            add_units(&mut slot.units, units, row.account);
            if slot.first.is_none() {
                if captured.is_none() {
                    captured = Some(FirstValue::capture(sample, row)?);
                }
                floats += u64::from(matches!(captured, Some(FirstValue::Float(_))));
                // Several newly occupied windows can have the same first histogram.
                slot.first = captured.clone();
            }
        }
        if floats != 0 {
            self.floats.add(floats);
        }
        Ok(())
    }

    fn settle(
        &mut self,
        _: Option<i64>,
        row: &Row,
    ) -> Result<(Option<ValueParts>, u64), ExecutionError> {
        let slot = self.slots.settle(FirstSlot::default());
        if matches!(slot.first, Some(FirstValue::Float(_))) {
            self.floats.resize(self.floats.units() - 1);
        }
        Ok((
            slot.first.map(|value| value.finish(row)).transpose()?,
            slot.units,
        ))
    }
}

pub(super) struct Last {
    units: LiveSlots<u64>,
    last: SelectedEndpoint,
}

impl Endpoint for Last {
    fn new(capacity: usize, account: &QueryAccounting) -> Result<Self, ExecutionError> {
        Ok(Self {
            units: LiveSlots::new(capacity, || 0, account)?,
            last: SelectedEndpoint::default(),
        })
    }

    fn receive(
        &mut self,
        sample: SampleRef<'_>,
        units: u64,
        live: usize,
        row: &Row,
    ) -> Result<(), ExecutionError> {
        self.last
            .update_with(FoldKind::Last, sample, HistogramWork::streaming(row))?;
        for credit in self.units.live_mut(live) {
            add_units(credit, units, row.account);
        }
        Ok(())
    }

    fn settle(
        &mut self,
        next_lower: Option<i64>,
        row: &Row,
    ) -> Result<(Option<ValueParts>, u64), ExecutionError> {
        let units = self.units.settle(0);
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
    let result = scan.advance_forward(reader, tick, row, |sample, lower, grid, row| {
        let sample = numeric::first_window_view(sample, grid);
        if sample.time_ms > lower && !sample.value.is_stale() {
            let units = weight(sample.value);
            row.samples_read(units);
            if failure.is_none() {
                let receive = (|| {
                    if state.is_none() {
                        let context = AllocationContext::new(row.account, MemoryKind::Workspace);
                        *state = Some(AccountedBox::new(T::new(capacity, row.account)?, &context));
                    }
                    let live = scan.live_memberships(sample.time_ms, lower, capacity);
                    work.max_windows = work.max_windows.max(live as u64);
                    work.folds = work.folds.saturating_add(live as u64);
                    state.as_mut().expect("endpoint slots").receive(
                        sample,
                        units,
                        live,
                        &arithmetic,
                    )
                })();
                failure = receive.err();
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
    let Some(endpoints) = state else {
        return Ok((Output::default(), 0, None));
    };
    let next_lower =
        (tick != scan.ticks.end_ms).then(|| tick + scan.schedule.step_ms - scan.schedule.width);
    let (value, units) = endpoints.settle(next_lower, row)?;
    if next_lower.is_none() {
        *state = None;
    }
    let mut output = Output {
        nonempty: units != 0,
        ..Output::default()
    };
    if let Some(parts) = value {
        output.value = Some(parts.value);
        output.float_samples = parts.float_samples;
    }
    Ok((output, units, None))
}
