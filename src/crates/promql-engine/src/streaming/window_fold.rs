// SPDX-License-Identifier: GPL-3.0-or-later
use super::{
    window::{LiveSlots, NativeSuffix, window_function},
    *,
};
use crate::{
    accounting::AccountedBox,
    annotations::AnnotationKind,
    range_reduce::{NumericalFold, last_timestamp_seconds},
    range_step::Output,
    result::OwnedValue,
    statistics::{add_units, hold_float, weight},
    streaming::{Row, SeriesReader, SeriesSource},
};

pub(super) enum MovingFold {
    Count(Option<AccountedBox<FoldSlots<Tally<1>>>>),
    Present(Option<AccountedBox<FoldSlots<Tally<0>>>>),
    Number(Option<AccountedBox<FoldSlots<Number>>>),
    Extremum(Option<AccountedBox<FoldSlots<Extremum>>>),
    Timestamp(Option<AccountedBox<FoldSlots<Timestamp>>>),
}

impl MovingFold {
    pub(super) fn new(operator: WindowOperator) -> Option<Self> {
        Some(match operator {
            WindowOperator::Count => Self::Count(None),
            WindowOperator::Present => Self::Present(None),
            WindowOperator::Rolling(RollingOperator::Numeric(_)) => Self::Number(None),
            WindowOperator::Select(
                FoldKind::Min | FoldKind::Max | FoldKind::TsMin | FoldKind::TsMax,
            ) => Self::Extremum(None),
            WindowOperator::Select(FoldKind::TsFirst | FoldKind::TsLast) => Self::Timestamp(None),
            _ => return None,
        })
    }

    pub(super) fn advance<S: SeriesSource>(
        &mut self,
        scan: &MovingScan,
        operator: WindowOperator,
        reader: &mut SeriesReader<S>,
        tick: i64,
        row: &mut Row,
        work: &mut WindowWork,
    ) -> Result<(Output, u64, Option<i64>), ExecutionError> {
        match self {
            Self::Count(slots) => advance(slots, scan, operator, reader, tick, row, work),
            Self::Present(slots) => advance(slots, scan, operator, reader, tick, row, work),
            Self::Number(slots) => advance(slots, scan, operator, reader, tick, row, work),
            Self::Extremum(slots) => advance(slots, scan, operator, reader, tick, row, work),
            Self::Timestamp(slots) => advance(slots, scan, operator, reader, tick, row, work),
        }
    }
}

pub(super) struct FoldSlots<T> {
    windows: LiveSlots<T>,
    native: NativeSuffix,
}

trait Slot {
    fn new(kind: FoldKind) -> Self;
    fn receive(
        &mut self,
        kind: FoldKind,
        sample: SampleRef<'_>,
        units: u64,
        account: &QueryAccounting,
    );
    fn finish(self, kind: FoldKind, account: &QueryAccounting) -> Option<(Output, u64)>;
}

fn output(
    value: Option<f64>,
    units: u64,
    note: Option<AnnotationKind>,
    account: &QueryAccounting,
) -> (Output, u64) {
    let value = value.map(OwnedValue::Float);
    let float_samples = value
        .as_ref()
        .and_then(|value| hold_float(account, value.as_ref()));
    (
        Output {
            value,
            float_samples,
            nonempty: units != 0,
            annotations: [note, None, None, None, None, None],
            ..Output::default()
        },
        units,
    )
}

pub(super) struct Tally<const COUNT: usize> {
    units: u64,
    count: [u64; COUNT],
}

impl<const COUNT: usize> Slot for Tally<COUNT> {
    fn new(_: FoldKind) -> Self {
        Self {
            units: 0,
            count: [0; COUNT],
        }
    }

    fn receive(&mut self, _: FoldKind, _: SampleRef<'_>, units: u64, account: &QueryAccounting) {
        add_units(&mut self.units, units, account);
        if let Some(count) = self.count.first_mut() {
            add_units(count, 1, account);
        }
    }

    fn finish(self, _: FoldKind, account: &QueryAccounting) -> Option<(Output, u64)> {
        let value = (self.units != 0).then(|| self.count.first().copied().unwrap_or(1) as f64);
        Some(output(value, self.units, None, account))
    }
}

pub(super) struct Number {
    fold: NumericalFold,
    units: u64,
    floats: bool,
    histograms: bool,
}

impl Slot for Number {
    fn new(kind: FoldKind) -> Self {
        Self {
            fold: NumericalFold::new(kind).expect("numerical window"),
            units: 0,
            floats: false,
            histograms: false,
        }
    }

    fn receive(
        &mut self,
        _: FoldKind,
        sample: SampleRef<'_>,
        units: u64,
        account: &QueryAccounting,
    ) {
        add_units(&mut self.units, units, account);
        if let SampleValueRef::Float(value) = sample.value {
            self.floats = true;
            self.fold.add(value);
        } else {
            self.histograms = true;
        }
    }

    fn finish(self, kind: FoldKind, account: &QueryAccounting) -> Option<(Output, u64)> {
        let mixed = self.floats && self.histograms;
        let sum_or_avg = matches!(kind, FoldKind::Sum | FoldKind::Avg);
        if sum_or_avg && self.histograms {
            return mixed.then(|| {
                output(
                    None,
                    self.units,
                    Some(AnnotationKind::MixedFloatsHistograms),
                    account,
                )
            });
        }
        let value = self.floats.then(|| self.fold.finish(kind));
        Some(output(
            value,
            self.units,
            mixed.then_some(AnnotationKind::HistogramIgnoredInMixedRange),
            account,
        ))
    }
}

pub(super) struct Extremum {
    point: Option<(f64, i64)>,
    units: u64,
    histograms: bool,
}

impl Slot for Extremum {
    fn new(_: FoldKind) -> Self {
        Self {
            point: None,
            units: 0,
            histograms: false,
        }
    }

    fn receive(
        &mut self,
        kind: FoldKind,
        sample: SampleRef<'_>,
        units: u64,
        account: &QueryAccounting,
    ) {
        add_units(&mut self.units, units, account);
        if let SampleValueRef::Float(value) = sample.value {
            if self
                .point
                .is_none_or(|(old, _)| kind.replaces_extremum(old, value))
            {
                self.point = Some((value, sample.time_ms));
            }
        } else {
            self.histograms = true;
        }
    }

    fn finish(self, kind: FoldKind, account: &QueryAccounting) -> Option<(Output, u64)> {
        let note = (self.point.is_some() && self.histograms)
            .then_some(AnnotationKind::HistogramIgnoredInMixedRange);
        let value = self.point.map(|(value, time)| match kind {
            FoldKind::TsMin | FoldKind::TsMax => time as f64 / 1000.0,
            _ => value,
        });
        Some(output(value, self.units, note, account))
    }
}

pub(super) struct Timestamp {
    float_or_first: Option<i64>,
    histogram_last: Option<i64>,
    units: u64,
}

impl Slot for Timestamp {
    fn new(_: FoldKind) -> Self {
        Self {
            float_or_first: None,
            histogram_last: None,
            units: 0,
        }
    }

    fn receive(
        &mut self,
        kind: FoldKind,
        sample: SampleRef<'_>,
        units: u64,
        account: &QueryAccounting,
    ) {
        add_units(&mut self.units, units, account);
        if kind == FoldKind::TsFirst {
            self.float_or_first.get_or_insert(sample.time_ms);
        } else if matches!(sample.value, SampleValueRef::Float(_)) {
            self.float_or_first = Some(sample.time_ms);
        } else {
            self.histogram_last = Some(sample.time_ms);
        }
    }

    fn finish(self, kind: FoldKind, account: &QueryAccounting) -> Option<(Output, u64)> {
        let value = (self.units != 0).then(|| {
            if kind == FoldKind::TsFirst {
                self.float_or_first.expect("first timestamp") as f64 / 1000.0
            } else {
                last_timestamp_seconds(self.float_or_first, self.histogram_last)
            }
        });
        Some(output(value, self.units, None, account))
    }
}

fn advance<S: SeriesSource, T: Slot>(
    state: &mut Option<AccountedBox<FoldSlots<T>>>,
    scan: &MovingScan,
    operator: WindowOperator,
    reader: &mut SeriesReader<S>,
    tick: i64,
    row: &mut Row,
    work: &mut WindowWork,
) -> Result<(Output, u64, Option<i64>), ExecutionError> {
    let RangeFunction::Fold(kind) = window_function(operator) else {
        unreachable!("compact moving fold");
    };
    let capacity = scan.live_capacity(tick);
    let native_replay = matches!(kind, FoldKind::Sum | FoldKind::Avg);
    let mut allocation_failure = None;
    scan.advance_forward(reader, tick, row, |sample, lower, grid, row| {
        let sample = numeric::first_window_view(sample, grid);
        if sample.time_ms > lower && !sample.value.is_stale() {
            let units = weight(sample.value);
            row.samples_read(units);
            if state.is_none() && allocation_failure.is_none() {
                match LiveSlots::new(capacity, || T::new(kind), row.account) {
                    Ok(windows) => {
                        *state = Some(AccountedBox::new(
                            FoldSlots {
                                windows,
                                native: NativeSuffix::default(),
                            },
                            &AllocationContext::new(row.account, MemoryKind::Workspace),
                        ))
                    }
                    Err(error) => allocation_failure = Some(error),
                }
            }
            if let Some(state) = state {
                let live = scan.live_memberships(sample.time_ms, lower, capacity);
                for slot in state.windows.live_mut(live) {
                    slot.receive(kind, sample, units, row.account);
                }
                if native_replay {
                    state.native.receive(sample);
                }
                work.max_windows = work.max_windows.max(live as u64);
                work.folds = work.folds.saturating_add(live as u64);
            }
        }
        Ok(Some(state.as_ref().map_or(sample.time_ms, |state| {
            state.native.release(sample.time_ms)
        })))
    })?;
    row.control.check()?;
    if let Some(error) = allocation_failure {
        return Err(error);
    }
    let Some(slots) = state else {
        return Ok((Output::default(), 0, None));
    };
    let completed = slots.windows.settle(T::new(kind));
    if tick == scan.ticks.end_ms {
        *state = None;
    }
    if let Some((result, units)) = completed.finish(kind, row.account) {
        return Ok((result, units, None));
    }
    scan.evaluate_tick(
        operator,
        reader,
        tick,
        None,
        None,
        None,
        row,
        row.control,
        row.account,
        work,
    )
}
