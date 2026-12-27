// SPDX-License-Identifier: GPL-3.0-or-later
use super::super::{
    window::{InstantTail, LiveSlots, WindowUnits, window_function},
    *,
};
use crate::{
    base::statistics::{add_units, hold_float, weight},
    eval::series::{Row, SeriesReader, SeriesSource},
    functions::range::reduce::{HistogramCandidate, NumericalFold, last_timestamp_seconds},
    functions::range::step::{Output, fold_error},
    histogram::work::HistogramWork,
    model::annotations::AnnotationKind,
    model::result::OwnedValue,
};

use crate::histogram::stats::{Projection, StatisticsDecoder};
use std::ops::Range;

enum HeaderKernel {
    Fold(MovingFold),
    Rate(window::rate::MovingRate),
    Endpoint(window::endpoint::MovingEndpoint),
    Instant(Option<Box<InstantTail>>),
}

impl HeaderKernel {
    fn receive(
        &mut self,
        scan: &MovingScan,
        operator: WindowOperator,
        tick: i64,
        sample: SampleRef<'_>,
        row: &Row,
        work: &mut WindowWork,
    ) -> Result<(), ExecutionError> {
        match self {
            Self::Fold(fold) => {
                fold.receive_computed(scan, operator, tick, sample, false, row, work)
            }
            Self::Rate(rate) => {
                let sample = numeric::first_window_view(sample, scan.grid(tick));
                rate.receive_computed(scan, operator, tick, sample, None, row, work)
                    .map(|_| ())
            }
            Self::Endpoint(endpoint) => {
                let sample = numeric::first_window_view(sample, scan.grid(tick));
                endpoint
                    .receive_computed(scan, tick, sample, None, row, work)
                    .map(|_| ())
            }
            Self::Instant(tail) => {
                let WindowOperator::Instant {
                    start_timestamps, ..
                } = operator
                else {
                    unreachable!("instant header window");
                };
                let sample = numeric::first_window_view(sample, scan.grid(tick));
                InstantTail::receive(tail, scan, tick, sample, start_timestamps, row, work)
            }
        }
    }
}

pub(in super::super) struct HeaderWindow {
    kernel: HeaderKernel,
    input: PrimedWindow,
}

enum Prime {
    Full(OwnedValue),
    Header(Projection),
    Position,
}

/// A consumed prime owns its operand until the first eligible tick. Header
/// decoding and full decoding have the same release and end-probe rules.
pub(in super::super) struct PrimedWindow {
    acquisition: Option<StatisticsDecoder>,
    initial_epoch: Option<StatisticsDecoder>,
    initial: Option<(i64, i64, Result<Prime, StorageError>)>,
    /// Header windows follow the seeks of Go's buffered matrix iterator: whether the
    /// last sample read sits at the previous tick. Its statistics iterator derives an
    /// unknown reset hint from the previous histogram it read, and forgets that
    /// histogram when it seeks, that is when the next window starts after the sample
    /// it stands on (storage/buffer.go and promql/histogram_stats_iterator.go Seek).
    seeks: Option<bool>,
}

impl HeaderWindow {
    pub(in super::super) fn new(operator: WindowOperator) -> Option<Self> {
        let kernel = match operator {
            WindowOperator::Rolling(RollingOperator::Extrapolated {
                start_timestamps, ..
            }) => HeaderKernel::Rate(window::rate::MovingRate::new(start_timestamps)),
            WindowOperator::Select(FoldKind::First) => {
                HeaderKernel::Endpoint(window::endpoint::MovingEndpoint::First(None))
            }
            WindowOperator::Last => {
                HeaderKernel::Endpoint(window::endpoint::MovingEndpoint::Last(None))
            }
            WindowOperator::Instant { .. } => HeaderKernel::Instant(None),
            _ => HeaderKernel::Fold(MovingFold::new(operator)?),
        };
        let mut input = PrimedWindow::new(true);
        // A plain selector's buffer is its range wide, as the scan's width.
        input.seeks = Some(false);
        Some(Self { kernel, input })
    }

    pub(in super::super) fn seed(&mut self, sample: SampleRef<'_>, row: &Row) {
        self.input.seed_header(sample, row);
    }

    pub(in super::super) fn advance<S: SeriesSource>(
        &mut self,
        scan: &MovingScan,
        operator: WindowOperator,
        reader: &mut SeriesReader<S>,
        tick: i64,
        range_clock: Option<(i64, i64)>,
        credit_reads: bool,
        row: &mut Row,
        work: &mut WindowWork,
    ) -> Result<(Output, u64, Option<i64>), ExecutionError> {
        self.input
            .visit(scan, reader, tick, credit_reads, row, |sample, row| {
                self.kernel.receive(scan, operator, tick, sample, row, work)
            })?;
        let (output, units) = match &mut self.kernel {
            HeaderKernel::Fold(fold) => {
                fold.settle_computed(operator, tick == scan.ticks.end_ms, row)?
            }
            HeaderKernel::Rate(rate) => {
                return rate.settle_at(scan, operator, tick, range_clock, row);
            }
            HeaderKernel::Endpoint(endpoint) => endpoint.settle_computed(scan, tick, None, row)?,
            HeaderKernel::Instant(tail) => {
                let WindowOperator::Instant { counter, .. } = operator else {
                    unreachable!("instant header window");
                };
                return InstantTail::settle(tail, scan, tick, counter, row);
            }
        };
        Ok((output, units, None))
    }
}

impl PrimedWindow {
    pub(in super::super) fn new(headers: bool) -> Self {
        Self {
            acquisition: headers.then(StatisticsDecoder::default),
            initial_epoch: None,
            initial: None,
            seeks: None,
        }
    }

    fn seed_header(&mut self, sample: SampleRef<'_>, row: &Row) {
        let mut decoder = StatisticsDecoder::default();
        let projected = decoder
            .next_with(sample.value, HistogramWork::streaming(row))
            .map(|(projection, _)| Prime::Header(projection));
        if !sample.value.is_stale() && !matches!(sample.value, SampleValueRef::Float(_)) {
            self.initial_epoch = Some(decoder);
        }
        self.initial = Some((sample.time_ms, sample.start_time_ms, projected));
    }

    pub(in super::super) fn seed(&mut self, sample: SampleRef<'_>, scan: &MovingScan, row: &Row) {
        if sample.time_ms > scan.ticks.end_ms {
            return;
        }
        if self.acquisition.is_some() {
            return self.seed_header(sample, row);
        }
        let tick = crate::functions::range::rolling::first_window_tick(
            sample.time_ms,
            scan.ticks.start_ms,
            scan.ticks.end_ms,
            scan.schedule.step_ms,
        );
        // A gap or stale prime still establishes the reader position.
        let value = if sample.time_ms <= tick - scan.schedule.width || sample.value.is_stale() {
            Ok(Prime::Position)
        } else {
            let sample = numeric::at_tick(sample, tick);
            Ok(Prime::Full(OwnedValue::from_sample_with(
                sample.value,
                HistogramWork::streaming(row),
            )))
        };
        self.initial = Some((sample.time_ms, sample.start_time_ms, value));
    }

    pub(in super::super) fn visit<S: SeriesSource>(
        &mut self,
        scan: &MovingScan,
        reader: &mut SeriesReader<S>,
        tick: i64,
        credit_reads: bool,
        row: &mut Row,
        mut receive: impl FnMut(SampleRef<'_>, &Row) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        let mut fault = None;
        let mut released_seed = None;
        let lower = tick - scan.schedule.width;
        // Ticks advance by one step: a sample at the previous tick is before this window.
        let mut forget = self.seeks == Some(true) && tick - scan.schedule.step_ms < lower;
        // A read at the previous tick stopped the reader there.
        debug_assert!(
            self.seeks != Some(true) || reader.scanned_to() == Some(tick - scan.schedule.step_ms)
        );
        let mut last_read = None;
        if let Some((time_ms, start_time_ms, value)) = self.initial.take_if(|seed| seed.0 <= tick) {
            released_seed = Some(time_ms);
            // Go seeks past a prime before the window; a later prime is read first.
            forget = time_ms < lower;
            last_read = Some(time_ms);
            let mut offer = |value: SampleValueRef<'_>| {
                receive(
                    SampleRef {
                        time_ms,
                        start_time_ms,
                        value,
                    },
                    row,
                )
                .err()
            };
            fault = match value {
                Ok(Prime::Full(value)) => offer(value.as_ref()),
                Ok(Prime::Header(value)) => offer(value.as_ref()),
                Ok(Prime::Position) => None,
                Err(error) => Some(error.into()),
            };
        }
        if let Some(seed) = released_seed
            && seed < tick.min(reader.bounds().end_ms)
        {
            reader.set_scanned_to(Some(seed));
            reader.release_inclusive_row(seed, row)?;
            released_seed = None;
        }
        scan.advance_forward(reader, tick, row, |&sample, lower, grid, row| {
            let Some(acquisition) = &mut self.acquisition else {
                let sample = numeric::first_window_view(sample, grid);
                if credit_reads && sample.time_ms > lower && !sample.value.is_stale() {
                    row.samples_read(weight(sample.value));
                }
                if fault.is_none() {
                    fault = receive(sample, row).err();
                }
                return Ok(Some(sample.time_ms));
            };
            if self.seeks.is_some() {
                // Go skips every sample before the window after a seek and reads the next
                // one without a predecessor.
                if sample.time_ms < lower {
                    forget = true;
                } else if std::mem::take(&mut forget) {
                    acquisition.clear();
                    self.initial_epoch = None;
                }
                last_read = Some(sample.time_ms);
            }
            let histogram = !matches!(sample.value, SampleValueRef::Float(_));
            let (acquired, _acquired_samples) =
                acquisition.next_with(sample.value, HistogramWork::streaming(row))?;
            if credit_reads && sample.time_ms > lower && !sample.value.is_stale() {
                row.samples_read(weight(acquired.as_ref()));
            }
            if fault.is_none() {
                // Acquisition starts at the successor. The logical epoch includes the
                // prime until both decoders have the same previous live histogram.
                let projected = if histogram
                    && !sample.value.is_stale()
                    && let Some(mut decoder) = self.initial_epoch.take()
                {
                    decoder
                        .next_with(sample.value, HistogramWork::streaming(row))
                        .map(|(value, _)| value)
                } else {
                    Ok(acquired)
                };
                fault = match projected {
                    Ok(value) => receive(
                        SampleRef {
                            value: value.as_ref(),
                            ..sample
                        },
                        row,
                    )
                    .err(),
                    Err(error) => Some(error.into()),
                };
            }
            Ok(Some(sample.time_ms))
        })?;
        if let Some(at_tick) = &mut self.seeks {
            // Go's seek has already passed this window; its next read has no predecessor.
            if forget {
                if let Some(acquisition) = &mut self.acquisition {
                    acquisition.clear();
                }
                self.initial_epoch = None;
            }
            *at_tick = last_read == Some(tick);
        }
        // A seed at the exact upper edge still needs the provider's end proof.
        if let Some(seed) = released_seed
            && reader.scanned_to().is_some_and(|through| seed <= through)
        {
            reader.release_inclusive_row(seed, row)?;
        }
        if let Some(error) = fault {
            return Err(error);
        }
        Ok(())
    }
}

pub(in super::super) enum MovingFold {
    Count(Option<Box<WindowUnits<1>>>),
    Present(Option<Box<WindowUnits>>),
    Number(Option<Box<LiveSlots<Number>>>),
    Extremum(Option<Box<Extrema>>),
    Timestamp(Option<Box<LiveSlots<Timestamp>>>),
}

impl MovingFold {
    pub(in super::super) fn new(operator: WindowOperator) -> Option<Self> {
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

    pub(in super::super) fn receive_computed(
        &mut self,
        scan: &MovingScan,
        operator: WindowOperator,
        tick: i64,
        sample: SampleRef<'_>,
        companion: bool,
        row: &Row,
        work: &mut WindowWork,
    ) -> Result<(), ExecutionError> {
        let lower = tick - scan.schedule.width;
        if sample.time_ms <= lower || sample.value.is_stale() {
            return Ok(());
        }
        let sample = numeric::first_window_view(
            sample,
            Grid {
                start_ms: scan.ticks.start_ms,
                end_ms: tick,
                interval_ms: scan.schedule.step_ms,
            },
        );
        let kind = fold_kind(operator);
        let capacity = scan.live_capacity(tick);
        let live = scan.live_memberships(sample.time_ms, lower, capacity);
        // Go's matrix iterator stops on the first lane at the exact endpoint.
        let skip = usize::from(companion && sample.time_ms == tick);
        if skip >= live {
            return Ok(());
        }
        let units = weight(sample.value);

        macro_rules! feed {
            ($state:expr) => {
                receive(
                    $state, capacity, kind, &sample, units, skip, live, row, work,
                )
            };
        }

        match self {
            Self::Count(slots) => feed!(slots),
            Self::Present(slots) => feed!(slots),
            Self::Number(slots) => feed!(slots),
            Self::Extremum(slots) => feed!(slots),
            Self::Timestamp(slots) => feed!(slots),
        }
    }

    pub(in super::super) fn settle_computed(
        &mut self,
        operator: WindowOperator,
        final_tick: bool,
        row: &Row,
    ) -> Result<(Output, u64), ExecutionError> {
        let kind = fold_kind(operator);
        match self {
            Self::Count(slots) => settle(slots, kind, final_tick, row),
            Self::Present(slots) => settle(slots, kind, final_tick, row),
            Self::Number(slots) => settle(slots, kind, final_tick, row),
            Self::Extremum(slots) => settle(slots, kind, final_tick, row),
            Self::Timestamp(slots) => settle(slots, kind, final_tick, row),
        }
    }

    pub(in super::super) fn advance<S: SeriesSource>(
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

trait FoldSlots: Sized {
    type Completed;

    fn open(capacity: usize, kind: FoldKind) -> Result<Self, ExecutionError>;

    fn feed(
        &mut self,
        offsets: Range<usize>,
        kind: FoldKind,
        sample: &SampleRef<'_>,
        units: u64,
        row: &Row,
    );

    fn close(&mut self, kind: FoldKind) -> Self::Completed;

    fn finish(
        done: Self::Completed,
        kind: FoldKind,
        row: &Row,
    ) -> Result<(Output, u64), ExecutionError>;
}

impl<T: Slot> FoldSlots for LiveSlots<T> {
    type Completed = T;

    fn open(capacity: usize, kind: FoldKind) -> Result<Self, ExecutionError> {
        Self::new(capacity, || T::new(kind))
    }

    fn feed(
        &mut self,
        offsets: Range<usize>,
        kind: FoldKind,
        sample: &SampleRef<'_>,
        units: u64,
        row: &Row,
    ) {
        for slot in self.live_mut(offsets.end).skip(offsets.start) {
            slot.receive(kind, sample, units, row);
        }
    }

    fn close(&mut self, kind: FoldKind) -> T {
        self.settle(T::new(kind))
    }

    fn finish(done: T, kind: FoldKind, row: &Row) -> Result<(Output, u64), ExecutionError> {
        done.finish(kind, row)
    }
}

trait Slot {
    fn new(kind: FoldKind) -> Self;
    fn receive(&mut self, kind: FoldKind, sample: &SampleRef<'_>, units: u64, row: &Row);
    fn finish(self, kind: FoldKind, row: &Row) -> Result<(Output, u64), ExecutionError>;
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

impl<const COUNT: usize> FoldSlots for WindowUnits<COUNT> {
    type Completed = (u64, Option<u64>);

    fn open(capacity: usize, _: FoldKind) -> Result<Self, ExecutionError> {
        Self::new(capacity)
    }

    fn feed(
        &mut self,
        offsets: Range<usize>,
        _: FoldKind,
        _: &SampleRef<'_>,
        units: u64,
        row: &Row,
    ) {
        self.receive(units, offsets, row.account);
    }

    fn close(&mut self, _: FoldKind) -> Self::Completed {
        self.settle()
    }

    fn finish(
        (units, count): Self::Completed,
        _: FoldKind,
        row: &Row,
    ) -> Result<(Output, u64), ExecutionError> {
        let value = (units != 0).then(|| count.unwrap_or(1) as f64);
        Ok(output(value, units, None, row.account))
    }
}

pub(in super::super) struct Number {
    fold: NumericalFold,
    units: u64,
    floats: bool,
    histograms: bool,
    native: Option<Box<HistogramCandidate>>,
}

impl Slot for Number {
    fn new(kind: FoldKind) -> Self {
        Self {
            fold: NumericalFold::new(kind).expect("numerical window"),
            units: 0,
            floats: false,
            histograms: false,
            native: None,
        }
    }

    fn receive(&mut self, kind: FoldKind, sample: &SampleRef<'_>, units: u64, row: &Row) {
        add_units(&mut self.units, units, row.account);
        if let SampleValueRef::Float(value) = sample.value {
            self.floats = true;
            self.native = None;
            self.fold.add(value);
        } else {
            self.histograms = true;
            if !self.floats && matches!(kind, FoldKind::Sum | FoldKind::Avg) {
                let state = self
                    .native
                    .get_or_insert_with(|| Box::new(HistogramCandidate::default()));
                state.receive(kind, sample.value, HistogramWork::streaming(row));
            }
        }
    }

    fn finish(mut self, kind: FoldKind, row: &Row) -> Result<(Output, u64), ExecutionError> {
        let mixed = self.floats && self.histograms;
        if let Some(native) = &mut self.native {
            let result = native.finish(row.account).map_err(fold_error)?;
            return Ok((result.into(), self.units));
        }
        let mixed_sum_or_avg = mixed && matches!(kind, FoldKind::Sum | FoldKind::Avg);
        let value = (self.floats && !mixed_sum_or_avg).then(|| self.fold.finish(kind));
        let note = if mixed_sum_or_avg {
            Some(AnnotationKind::MixedFloatsHistograms)
        } else {
            mixed.then_some(AnnotationKind::HistogramIgnoredInMixedRange)
        };
        Ok(output(value, self.units, note, row.account))
    }
}

/// The extremum of each open window. An older window holds every float that a newer one holds, so a float that
/// beats the extremum of an older window beats those of all newer ones, and neighbours can share one.
pub(in super::super) struct Extrema {
    slots: LiveSlots<ExtremumSlot>,
    units: u64,
    /// The slot of the first shared extremum, which is that of the oldest window.
    first: u32,
    /// The number of shared extrema: from the first on, one in each slot.
    shared: u32,
}

/// An open window and, beside it, a shared extremum of any window: there are never more of these than windows,
/// and one ring takes less memory than two.
#[derive(Clone, Copy, Default)]
struct ExtremumSlot {
    expiry: u64,
    histogram: bool,
    /// The slot of the newest window that has the extremum.
    last: u32,
    value: f64,
    time_ms: i64,
}

#[cfg(target_pointer_width = "64")]
const _: () = assert!(size_of::<Extrema>() == 40 && size_of::<ExtremumSlot>() == 32);

impl Extrema {
    fn newest(&self) -> Option<&ExtremumSlot> {
        let older = self.shared.checked_sub(1)?;
        Some(&self.slots.slots[self.slots.after(self.first as usize, older as usize)])
    }
}

impl FoldSlots for Extrema {
    type Completed = (Option<(f64, i64)>, u64, bool);

    fn open(capacity: usize, _: FoldKind) -> Result<Self, ExecutionError> {
        if u32::try_from(capacity).is_err() {
            return Err(StorageError::Invalid("cannot allocate moving window workspace").into());
        }
        Ok(Self {
            slots: LiveSlots::new(capacity, ExtremumSlot::default)?,
            units: 0,
            first: 0,
            shared: 0,
        })
    }

    fn feed(
        &mut self,
        offsets: Range<usize>,
        kind: FoldKind,
        sample: &SampleRef<'_>,
        units: u64,
        row: &Row,
    ) {
        self.slots.credit(
            &mut self.units,
            offsets.clone(),
            units,
            row.account,
            |slot| &mut slot.expiry,
        );
        let SampleValueRef::Float(value) = sample.value else {
            for slot in self.slots.live_mut(offsets.end).skip(offsets.start) {
                slot.histogram = true;
            }
            return;
        };
        debug_assert_eq!(offsets.start, 0, "a companion is a histogram");
        while let Some(newest) = self.newest() {
            #[cfg(test)]
            crate::testing::test_storage::stretched(1);
            if !kind.replaces_extremum(newest.value, value) {
                break;
            }
            self.shared -= 1;
        }
        let last = self.slots.after(self.slots.head, offsets.end - 1) as u32;
        if self.newest().is_none_or(|newest| newest.last != last) {
            let slot = self.slots.after(self.first as usize, self.shared as usize);
            let slot = &mut self.slots.slots[slot];
            (slot.value, slot.time_ms, slot.last) = (value, sample.time_ms, last);
            self.shared += 1;
        }
    }

    fn close(&mut self, _: FoldKind) -> Self::Completed {
        let head = self.slots.head;
        let first = self.slots.slots[self.first as usize];
        let point = (self.shared != 0).then_some((first.value, first.time_ms));
        if self.shared != 0 && first.last as usize == head {
            self.first = self.slots.after(self.first as usize, 1) as u32;
            self.shared -= 1;
        }
        // The extremum beside the closed window can belong to an open one.
        let closed = self.slots.slots[head];
        self.slots.settle(ExtremumSlot {
            expiry: 0,
            histogram: false,
            ..closed
        });
        let units = self
            .slots
            .expire(&mut self.units, closed.expiry, |slot| slot.expiry);
        (point, units, closed.histogram)
    }

    fn finish(
        (point, units, histograms): Self::Completed,
        kind: FoldKind,
        row: &Row,
    ) -> Result<(Output, u64), ExecutionError> {
        let note =
            (point.is_some() && histograms).then_some(AnnotationKind::HistogramIgnoredInMixedRange);
        let value = point.map(|(value, time)| match kind {
            FoldKind::TsMin | FoldKind::TsMax => time as f64 / 1000.0,
            _ => value,
        });
        Ok(output(value, units, note, row.account))
    }
}

pub(in super::super) struct Timestamp {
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

    fn receive(&mut self, kind: FoldKind, sample: &SampleRef<'_>, units: u64, row: &Row) {
        add_units(&mut self.units, units, row.account);
        if kind == FoldKind::TsFirst {
            self.float_or_first.get_or_insert(sample.time_ms);
        } else if matches!(sample.value, SampleValueRef::Float(_)) {
            self.float_or_first = Some(sample.time_ms);
        } else {
            self.histogram_last = Some(sample.time_ms);
        }
    }

    fn finish(self, kind: FoldKind, row: &Row) -> Result<(Output, u64), ExecutionError> {
        let value = (self.units != 0).then(|| {
            if kind == FoldKind::TsFirst {
                self.float_or_first.expect("first timestamp") as f64 / 1000.0
            } else {
                last_timestamp_seconds(self.float_or_first, self.histogram_last)
            }
        });
        Ok(output(value, self.units, None, row.account))
    }
}

fn fold_kind(operator: WindowOperator) -> FoldKind {
    let RangeFunction::Fold(kind) = window_function(operator) else {
        unreachable!("compact moving fold");
    };
    kind
}

#[allow(clippy::too_many_arguments)]
fn receive<T: FoldSlots>(
    state: &mut Option<Box<T>>,
    capacity: usize,
    kind: FoldKind,
    sample: &SampleRef<'_>,
    units: u64,
    skip: usize,
    live: usize,
    row: &Row,
    work: &mut WindowWork,
) -> Result<(), ExecutionError> {
    if state.is_none() {
        *state = Some(Box::new(T::open(capacity, kind)?));
    }
    row.tick_windows(live)?;
    let state = state.as_mut().expect("active fold");
    state.feed(skip..live, kind, sample, units, row);
    work.max_windows = work.max_windows.max(live as u64);
    work.folds = work.folds.saturating_add((live - skip) as u64);
    Ok(())
}

fn settle<T: FoldSlots>(
    state: &mut Option<Box<T>>,
    kind: FoldKind,
    final_tick: bool,
    row: &Row,
) -> Result<(Output, u64), ExecutionError> {
    let Some(slots) = state else {
        return Ok((Output::default(), 0));
    };
    let completed = slots.close(kind);
    if final_tick {
        *state = None;
    }
    T::finish(completed, kind, row)
}

fn advance<S: SeriesSource, T: FoldSlots>(
    state: &mut Option<Box<T>>,
    scan: &MovingScan,
    operator: WindowOperator,
    reader: &mut SeriesReader<S>,
    tick: i64,
    row: &mut Row,
    work: &mut WindowWork,
) -> Result<(Output, u64, Option<i64>), ExecutionError> {
    let kind = fold_kind(operator);
    let capacity = scan.live_capacity(tick);
    let mut allocation_failure = None;
    scan.advance_members(reader, tick, row, false, |member, units, lower, row| {
        if allocation_failure.is_none() {
            let live = scan.live_memberships(member.time_ms, lower, capacity);
            allocation_failure =
                receive(state, capacity, kind, member, units, 0, live, row, work).err();
        }
        true
    })?;
    if let Some(error) = allocation_failure {
        return Err(error);
    }
    let (result, units) = settle(state, kind, tick == scan.ticks.end_ms, row)?;
    Ok((result, units, None))
}

#[cfg(test)]
mod extrema_tests {
    use super::*;
    use crate::{base::accounting::QueryAccounting, histogram::FloatHistogram};

    const KINDS: [FoldKind; 4] = [
        FoldKind::Min,
        FoldKind::Max,
        FoldKind::TsMin,
        FoldKind::TsMax,
    ];

    fn scan(start_ms: i64, end_ms: i64, step_ms: i64, width: i64) -> MovingScan {
        MovingScan {
            ticks: TimeBounds { start_ms, end_ms },
            schedule: WindowSchedule {
                width,
                step_ms,
                range_ns: width * 1_000_000,
                max_windows: ((width - 1) / step_ms + 1) as usize,
            },
            statistics_only: false,
        }
    }

    /// What a window gives: the bits of its value, its units and whether it has the note.
    type Seen = (Option<u64>, u64, bool);

    /// Each window by itself, from all of its samples. `None` is a histogram, and `true` a companion.
    fn alone(
        kind: FoldKind,
        points: &[(i64, Option<f64>, bool)],
        tick: i64,
        width: i64,
        histogram_units: u64,
    ) -> Seen {
        let mut best: Option<(f64, i64)> = None;
        let (mut units, mut histograms) = (0, false);
        for &(time, value, companion) in points {
            if time <= tick - width || time > tick || (companion && time == tick) {
                continue;
            }
            let Some(value) = value else {
                units += histogram_units;
                histograms = true;
                continue;
            };
            units += 1;
            if best.is_none_or(|(old, _)| kind.replaces_extremum(old, value)) {
                best = Some((value, time));
            }
        }
        let value = best.map(|(value, time)| match kind {
            FoldKind::TsMin | FoldKind::TsMax => time as f64 / 1000.0,
            _ => value,
        });
        (value.map(f64::to_bits), units, best.is_some() && histograms)
    }

    #[test]
    fn shared_extrema_equal_those_of_each_window_alone() {
        let account = QueryAccounting::default();
        let control = Control::default();
        let row = Row::new(&control, &account);
        let histogram = FloatHistogram::default();
        let histogram = SampleValueRef::FloatHistogram(histogram.as_ref());
        let nan = |payload: u64| f64::from_bits(0x7ff8_0000_0000_0000 + payload);
        let pools: [&[f64]; 4] = [
            &[0.0, -0.0, 1.0],
            &[0.0, -0.0, nan(0), nan(1), nan(3)],
            &[1.0, 2.0, 3.0, f64::INFINITY, f64::NEG_INFINITY, nan(1)],
            &[1.0, 2.0, 3.0, 4.0, 5.0, 6.0, 7.0, 8.0],
        ];
        let mut state = 1_u64;
        let mut random = |below: u64| {
            state = state
                .wrapping_mul(6_364_136_223_846_793_005)
                .wrapping_add(1_442_695_040_888_963_407);
            (state >> 33) % below
        };
        let (mut edges, mut notes) = (0, 0);
        for case in 0..4000 {
            let step = 1 + random(8) as i64;
            let width = 1 + random(40) as i64;
            let end = step * random(13) as i64;
            let scan = scan(0, end, step, width);
            let pool = pools[case % pools.len()];
            let histograms = random(3);
            let mut points = Vec::new();
            for time in 1 - width..=end {
                if random(3) == 0 {
                    continue;
                }
                let value = pool[random(pool.len() as u64) as usize];
                let native = random(8) < histograms;
                points.push((time, (!native).then_some(value), false));
                if !native && random(8) < histograms {
                    points.push((time, None, true));
                }
            }
            for kind in KINDS {
                let operator = WindowOperator::Select(kind);
                let mut fold = MovingFold::new(operator).unwrap();
                let mut work = WindowWork::default();
                let mut next = points.iter().peekable();
                let mut members = 0;
                for tick in (0..=end).step_by(step as usize) {
                    while let Some(&(time_ms, value, companion)) =
                        next.next_if(|(time, ..)| *time <= tick)
                    {
                        edges += u64::from(companion && time_ms == tick);
                        let sample = SampleRef {
                            time_ms,
                            start_time_ms: 0,
                            value: value.map_or(histogram, SampleValueRef::Float),
                        };
                        fold.receive_computed(
                            &scan, operator, tick, sample, companion, &row, &mut work,
                        )
                        .unwrap();
                    }
                    let (output, units) =
                        fold.settle_computed(operator, tick == end, &row).unwrap();
                    let value = output.value.map(|value| match value {
                        OwnedValue::Float(value) => value.to_bits(),
                        OwnedValue::Histogram(_) => panic!("an extremum is a float"),
                    });
                    let note = output.annotations[0].is_some();
                    let expected = alone(kind, &points, tick, width, weight(histogram));
                    assert_eq!((value, units, note), expected, "{kind:?} {tick} {points:?}");
                    assert_eq!(output.nonempty, units != 0);
                    notes += u64::from(note);
                    members += points
                        .iter()
                        .filter(|(time, _, companion)| {
                            *time > tick - width && *time <= tick && !(*companion && *time == tick)
                        })
                        .count() as u64;
                }
                assert_eq!(work.folds, members);
            }
        }
        assert!(edges > 100 && notes > 100, "{edges} {notes}");
    }

    #[test]
    fn a_sample_is_not_compared_in_each_open_window() {
        let account = QueryAccounting::default();
        let control = Control::default();
        let row = Row::new(&control, &account);
        // Each sample is in 1,000 windows, so the row looks at its control for almost each one.
        let scan = scan(0, 4_000, 1, 1_000);
        for (name, value) in [
            ("rising", (|time| time as f64) as fn(i64) -> f64),
            ("falling", |time| -time as f64),
            ("equal", |_| 1.0),
        ] {
            for kind in KINDS {
                let operator = WindowOperator::Select(kind);
                let mut fold = MovingFold::new(operator).unwrap();
                let mut work = WindowWork::default();
                let ((), longest) = crate::testing::test_storage::longest_stretch(|| {
                    for tick in 0..=2_000 {
                        let sample = SampleRef {
                            time_ms: tick,
                            start_time_ms: 0,
                            value: SampleValueRef::Float(value(tick)),
                        };
                        fold.receive_computed(
                            &scan, operator, tick, sample, false, &row, &mut work,
                        )
                        .unwrap();
                        fold.settle_computed(operator, false, &row).unwrap();
                    }
                });
                assert_eq!(work.folds, 2_001 * 1_000);
                assert!((1..=4).contains(&longest), "{name} {kind:?}: {longest}");
            }
        }
    }
}
